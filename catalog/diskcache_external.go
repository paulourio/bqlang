package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"strings"
	"time"
)

const diskExternalMetaTimeout = 15 * time.Second

func (c *diskCache) getExternalMetadata(
	sourceKey string,
	now time.Time,
	ttl time.Duration,
	maxTables int,
) (layouts map[string]ExternalTableLayout, fetchedAt time.Time, truncated, ok bool) {
	if c == nil || sourceKey == "" || ttl <= 0 {
		return nil, time.Time{}, false, false
	}

	if maxTables <= 0 {
		maxTables = maxExternalMetaTables
	}

	db, release, err := c.acquireDB(false)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, errDiskCacheClosed) {
			c.logger.Debug("disk cache open failed for external metadata read", slog.Any("error", err))
		}

		return nil, time.Time{}, false, false
	}
	defer release()

	ctx, cancel := context.WithTimeout(context.Background(), diskExternalMetaTimeout)
	defer cancel()

	var (
		fetchedAtNS  int64
		rowCount     int
		truncatedInt int
	)

	err = db.QueryRowContext(
		ctx,
		`SELECT fetched_at, row_count, truncated
		   FROM external_metadata_state
		  WHERE source_key = ?`,
		sourceKey,
	).Scan(&fetchedAtNS, &rowCount, &truncatedInt)
	if err != nil {
		return nil, time.Time{}, false, false
	}

	if isCacheExpired(now, fetchedAtNS, ttl) {
		return nil, time.Time{}, false, false
	}

	rows, err := db.QueryContext(
		ctx,
		`SELECT project_lower, dataset_lower, table_lower, partition_column, clustering_json
		   FROM external_table_metadata
		  WHERE source_key = ?
		    AND dataset_lower NOT LIKE '\_%' ESCAPE '\'
		  LIMIT ?`,
		sourceKey,
		maxTables,
	)
	if err != nil {
		c.logger.Debug("disk cache external metadata query failed", slog.Any("error", err))

		return nil, time.Time{}, false, false
	}
	defer func() { _ = rows.Close() }()

	layouts, ok = c.decodeExternalMetadataRows(rows, max(0, min(rowCount, maxTables)))
	if !ok {
		return nil, time.Time{}, false, false
	}

	return layouts, time.Unix(0, fetchedAtNS).UTC(), truncatedInt != 0, true
}

func (c *diskCache) decodeExternalMetadataRows(rows *sql.Rows, initCap int) (map[string]ExternalTableLayout, bool) {
	layouts := make(map[string]ExternalTableLayout, initCap)

	for rows.Next() {
		var (
			proj, ds, tbl string
			partCol       string
			clusterJSON   string
		)
		if scanErr := rows.Scan(&proj, &ds, &tbl, &partCol, &clusterJSON); scanErr != nil {
			c.logger.Debug("disk cache external metadata scan failed", slog.Any("error", scanErr))

			return nil, false
		}

		if proj == "" || ds == "" || tbl == "" || isTempDataset(ds) {
			continue
		}

		var clustering []string
		if clusterJSON != "" {
			if unmarshalErr := json.Unmarshal([]byte(clusterJSON), &clustering); unmarshalErr != nil {
				c.logger.Debug("disk cache external metadata clustering decode failed", slog.Any("error", unmarshalErr))

				continue
			}
		}

		ref := TableRef{Project: proj, Dataset: ds, Table: tbl}
		key := proj + "." + ds + "." + tbl
		layouts[key] = ExternalTableLayout{
			Ref:             ref,
			PartitionColumn: partCol,
			Clustering:      clustering,
		}
	}

	if rowsErr := rows.Err(); rowsErr != nil {
		c.logger.Debug("disk cache external metadata rows error", slog.Any("error", rowsErr))

		return nil, false
	}

	return layouts, true
}

func (c *diskCache) putExternalMetadata(
	sourceKey string,
	layouts map[string]ExternalTableLayout,
	fetchedAt time.Time,
	truncated bool,
	maxTables int,
) {
	if c == nil || sourceKey == "" {
		return
	}

	if maxTables <= 0 {
		maxTables = maxExternalMetaTables
	}

	db, release, err := c.acquireDB(true)
	if err != nil {
		if !errors.Is(err, errDiskCacheClosed) {
			c.logger.Warn("disk cache open failed for external metadata write", slog.Any("error", err))
		}

		return
	}
	defer release()

	ctx, cancel := context.WithTimeout(context.Background(), diskExternalMetaTimeout)
	defer cancel()

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		c.logger.Warn("disk cache begin external metadata tx failed", slog.Any("error", err))

		return
	}
	defer func() { _ = tx.Rollback() }()

	if _, err = tx.ExecContext(ctx, `DELETE FROM external_metadata_state WHERE source_key = ?`, sourceKey); err != nil {
		c.logger.Warn("disk cache clear old external metadata failed", slog.Any("error", err))

		return
	}

	written, capped, err := writeExternalMetadataRows(ctx, tx, sourceKey, layouts, maxTables)
	if err != nil {
		c.logger.Warn("disk cache write external metadata rows failed", slog.Any("error", err))

		return
	}

	truncInt := 0
	if truncated || capped {
		truncInt = 1
	}

	if _, err = tx.ExecContext(
		ctx,
		`INSERT INTO external_metadata_state (source_key, fetched_at, row_count, truncated)
		 VALUES (?, ?, ?, ?)`,
		sourceKey,
		fetchedAt.UnixNano(),
		written,
		truncInt,
	); err != nil {
		c.logger.Warn("disk cache write external metadata state failed", slog.Any("error", err))

		return
	}

	if err = tx.Commit(); err != nil {
		c.logger.Warn("disk cache commit external metadata tx failed", slog.Any("error", err))

		return
	}

	c.maybePruneOnWrite(ctx, db, c.now())
}

func writeExternalMetadataRows(
	ctx context.Context,
	tx *sql.Tx,
	sourceKey string,
	layouts map[string]ExternalTableLayout,
	maxTables int,
) (written int, capped bool, err error) {
	stmt, err := tx.PrepareContext(
		ctx,
		`INSERT OR REPLACE INTO external_table_metadata (
			source_key, project_lower, dataset_lower, table_lower, partition_column, clustering_json
		) VALUES (?, ?, ?, ?, ?, ?)`,
	)
	if err != nil {
		return 0, false, err
	}
	defer func() { _ = stmt.Close() }()

	for _, layout := range layouts {
		if written >= maxTables {
			return written, true, nil
		}

		proj := strings.ToLower(strings.TrimSpace(layout.Ref.Project))
		ds := strings.ToLower(strings.TrimSpace(layout.Ref.Dataset))
		tbl := strings.ToLower(strings.TrimSpace(layout.Ref.Table))
		if proj == "" || ds == "" || tbl == "" || isTempDataset(ds) {
			continue
		}

		clusterJSON := encodeClusteringJSON(layout.Clustering)
		if _, execErr := stmt.ExecContext(ctx, sourceKey, proj, ds, tbl, layout.PartitionColumn, clusterJSON); execErr != nil {
			return written, false, execErr
		}
		written++
	}

	return written, false, nil
}

// listLiveColumnsKeys returns the source keys of regional
// INFORMATION_SCHEMA.COLUMNS results fetched within ttl, newest first, at
// most maxDiskLiveColumnsStates of them.
func (c *diskCache) listLiveColumnsKeys(now time.Time, ttl time.Duration) []string {
	if c == nil || ttl <= 0 {
		return nil
	}

	db, release, err := c.acquireDB(false)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, errDiskCacheClosed) {
			c.logger.Debug("disk cache open failed for INFORMATION_SCHEMA.COLUMNS list", slog.Any("error", err))
		}

		return nil
	}
	defer release()

	ctx, cancel := context.WithTimeout(context.Background(), diskExternalMetaTimeout)
	defer cancel()

	rows, err := db.QueryContext(
		ctx,
		`SELECT source_key
		   FROM external_metadata_state
		  WHERE substr(source_key, 1, 1) = char(1)
		    AND fetched_at >= ?
		  ORDER BY fetched_at DESC
		  LIMIT ?`,
		now.Add(-ttl).UnixNano(),
		maxDiskLiveColumnsStates,
	)
	if err != nil {
		c.logger.Debug("disk cache INFORMATION_SCHEMA.COLUMNS list failed", slog.Any("error", err))

		return nil
	}
	defer func() { _ = rows.Close() }()

	var keys []string
	for rows.Next() {
		var key string
		if rows.Scan(&key) == nil && strings.HasPrefix(key, liveColumnsKeyPrefix) {
			keys = append(keys, key)
		}
	}

	if rows.Err() != nil {
		return nil
	}

	return keys
}

func encodeClusteringJSON(fields []string) string {
	if len(fields) == 0 {
		return ""
	}

	raw, err := json.Marshal(fields)
	if err != nil {
		return ""
	}

	return string(raw)
}
