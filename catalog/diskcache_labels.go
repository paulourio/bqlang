package catalog

import (
	"context"
	"database/sql"
	"fmt"
	"maps"
	"slices"
	"strings"
)

const (
	labelKindDataset = "dataset"
	labelKindTable   = "table"

	maxLabelsPerObject   = 128
	maxLabelKeyBytes     = 128
	maxLabelValueBytes   = 256
	objectLabelColCount  = 6
	objectLabelTuple     = "(?,?,?,?,?,?)"
	maxDeleteNamesPerSQL = 64
)

var objectLabelBatch64SQL = buildObjectLabelInsertSQL(maxMultiRowInsertBatch)

func buildObjectLabelInsertSQL(rows int) string {
	return `INSERT INTO object_label_cache (
			kind, project_lower, dataset_lower, name_lower, key_lower, value_lower
		) VALUES ` + repeatSQLValueTuples(objectLabelTuple, rows) + `
		ON CONFLICT(kind, project_lower, dataset_lower, name_lower, key_lower) DO UPDATE SET
			value_lower = excluded.value_lower`
}

// normalizeLabels returns a bounded, defensively cloned copy of labels with
// whitespace-trimmed non-empty keys. Empty values are preserved because
// BigQuery allows empty label values.
func normalizeLabels(labels map[string]string) map[string]string {
	if len(labels) == 0 {
		return nil
	}

	if len(labels) <= maxLabelsPerObject {
		var out map[string]string
		for rawK, rawV := range labels {
			k := clampUTF8Bytes(strings.TrimSpace(rawK), maxLabelKeyBytes)
			if k == "" {
				continue
			}
			v := clampUTF8Bytes(strings.TrimSpace(rawV), maxLabelValueBytes)
			if out == nil {
				out = make(map[string]string, len(labels))
			}
			out[k] = v
		}

		return out
	}

	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	out := make(map[string]string, maxLabelsPerObject)
	for _, rawK := range keys {
		k := clampUTF8Bytes(strings.TrimSpace(rawK), maxLabelKeyBytes)
		if k == "" {
			continue
		}
		if _, exists := out[k]; !exists && len(out) >= maxLabelsPerObject {
			break
		}
		out[k] = clampUTF8Bytes(strings.TrimSpace(labels[rawK]), maxLabelValueBytes)
	}

	if len(out) == 0 {
		return nil
	}

	return out
}

func cloneLabels(labels map[string]string) map[string]string {
	if len(labels) == 0 {
		return nil
	}

	return maps.Clone(labels)
}

func ensureCurrentV5Schema(ctx context.Context, db *sql.DB) error {
	if err := ensureCurrentV4Schema(ctx, db); err != nil {
		return err
	}

	var hasTbl, hasIdx int
	_ = db.QueryRowContext(ctx, `SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'object_label_cache'`).Scan(&hasTbl)
	_ = db.QueryRowContext(ctx, `SELECT 1 FROM sqlite_master WHERE type = 'index' AND name = 'idx_object_label_kv'`).Scan(&hasIdx)
	if hasTbl == 1 && hasIdx == 1 {
		return nil
	}

	return ensureV5ObjectLabelSchema(ctx, db)
}

func ensureSchemaV5(ctx context.Context, db *sql.DB) error {
	if err := ensureV5ObjectLabelSchema(ctx, db); err != nil {
		return err
	}

	if _, err := db.ExecContext(ctx, `PRAGMA user_version = 5`); err != nil {
		return fmt.Errorf("set user_version = 5: %w", err)
	}

	return nil
}

func ensureV5ObjectLabelSchema(ctx context.Context, db *sql.DB) error {
	if _, err := db.ExecContext(
		ctx,
		`CREATE TABLE IF NOT EXISTS object_label_cache (
			kind          TEXT NOT NULL,
			project_lower TEXT NOT NULL,
			dataset_lower TEXT NOT NULL,
			name_lower    TEXT NOT NULL,
			key_lower     TEXT NOT NULL,
			value_lower   TEXT NOT NULL,
			PRIMARY KEY (kind, project_lower, dataset_lower, name_lower, key_lower)
		) WITHOUT ROWID`,
	); err != nil {
		return fmt.Errorf("create object_label_cache: %w", err)
	}

	if _, err := db.ExecContext(
		ctx,
		`CREATE INDEX IF NOT EXISTS idx_object_label_kv
		   ON object_label_cache (key_lower, value_lower)`,
	); err != nil {
		return fmt.Errorf("create idx_object_label_kv: %w", err)
	}

	return nil
}

func (c *diskCache) loadDatasetTableLabels(project, dataset string) map[string]map[string]string {
	if c == nil || project == "" || dataset == "" {
		return nil
	}

	db, release, err := c.acquireDB(false)
	if err != nil {
		return nil
	}
	defer release()

	rows, err := db.QueryContext(
		diskReadContext(),
		`SELECT name_lower, key_lower, value_lower
		   FROM object_label_cache
		  WHERE kind = ? AND project_lower = ? AND dataset_lower = ?`,
		labelKindTable,
		strings.ToLower(project),
		strings.ToLower(dataset),
	)
	if err != nil {
		return nil
	}
	defer func() { _ = rows.Close() }()

	var out map[string]map[string]string
	for rows.Next() {
		var tblLow, k, v string
		if scanErr := rows.Scan(&tblLow, &k, &v); scanErr != nil || tblLow == "" || k == "" {
			continue
		}
		if out == nil {
			out = make(map[string]map[string]string)
		}
		if out[tblLow] == nil {
			out[tblLow] = make(map[string]string)
		}
		out[tblLow][k] = v
	}
	if rows.Err() != nil {
		return nil
	}

	return out
}

func replaceSingleObjectLabelsTx(
	ctx context.Context,
	tx *sql.Tx,
	kind, projLower, dsLower, nameLower string,
	labels map[string]string,
) error {
	if _, err := tx.ExecContext(
		ctx,
		`DELETE FROM object_label_cache
		  WHERE kind = ? AND project_lower = ? AND dataset_lower = ? AND name_lower = ?`,
		kind,
		projLower,
		dsLower,
		nameLower,
	); err != nil {
		return fmt.Errorf("clear object_label_cache: %w", err)
	}

	clean := normalizeLabels(labels)
	if len(clean) == 0 {
		return nil
	}

	b := newMultiRowInsertBatcher(
		tx,
		"object_label_cache",
		objectLabelBatch64SQL,
		buildObjectLabelInsertSQL,
		len(clean),
		objectLabelColCount,
	)
	defer b.close()

	for k, v := range clean {
		if err := b.add(ctx, kind, projLower, dsLower, nameLower, strings.ToLower(k), strings.ToLower(v)); err != nil {
			return err
		}
	}

	return b.flush(ctx)
}

func replaceDatasetBatchLabelsTx(
	ctx context.Context,
	tx *sql.Tx,
	projLower string,
	batch []DatasetSummary,
	deleteAllForProject bool,
) error {
	if err := clearDatasetBatchLabelsTx(ctx, tx, projLower, batch, deleteAllForProject); err != nil {
		return err
	}

	return insertDatasetBatchLabelsTx(ctx, tx, projLower, batch)
}

func clearDatasetBatchLabelsTx(
	ctx context.Context,
	tx *sql.Tx,
	projLower string,
	batch []DatasetSummary,
	deleteAllForProject bool,
) error {
	if deleteAllForProject {
		if _, err := tx.ExecContext(
			ctx,
			`DELETE FROM object_label_cache WHERE kind = ? AND project_lower = ?`,
			labelKindDataset,
			projLower,
		); err != nil {
			return fmt.Errorf("clear dataset object_label_cache: %w", err)
		}

		return nil
	}

	if len(batch) == 0 {
		return nil
	}

	dsLowers := make([]string, 0, len(batch))
	for _, ds := range batch {
		if name := strings.TrimSpace(ds.Ref.Dataset); name != "" && !isTempDataset(name) {
			dsLowers = append(dsLowers, strings.ToLower(name))
		}
	}

	return deleteDatasetLabelsByNamesTx(ctx, tx, projLower, dsLowers)
}

func insertDatasetBatchLabelsTx(ctx context.Context, tx *sql.Tx, projLower string, batch []DatasetSummary) error {
	var total int
	for _, ds := range batch {
		total += len(ds.Labels)
	}
	if total == 0 {
		return nil
	}

	b := newMultiRowInsertBatcher(
		tx,
		"object_label_cache",
		objectLabelBatch64SQL,
		buildObjectLabelInsertSQL,
		total,
		objectLabelColCount,
	)
	defer b.close()

	for _, ds := range batch {
		name := strings.TrimSpace(ds.Ref.Dataset)
		if name == "" || isTempDataset(name) || len(ds.Labels) == 0 {
			continue
		}
		dsLower := strings.ToLower(name)
		for k, v := range normalizeLabels(ds.Labels) {
			if err := b.add(ctx, labelKindDataset, projLower, dsLower, "", strings.ToLower(k), strings.ToLower(v)); err != nil {
				return err
			}
		}
	}

	return b.flush(ctx)
}

func deleteDatasetLabelsByNamesTx(ctx context.Context, tx *sql.Tx, projLower string, dsLowers []string) error {
	for start := 0; start < len(dsLowers); start += maxDeleteNamesPerSQL {
		chunk := dsLowers[start:min(start+maxDeleteNamesPerSQL, len(dsLowers))]
		args := make([]any, 0, len(chunk)+2)
		args = append(args, labelKindDataset, projLower)
		for _, d := range chunk {
			args = append(args, d)
		}
		//nolint:gosec // sqlPlaceholders emits only "?" tokens.
		q := `DELETE FROM object_label_cache
			   WHERE kind = ? AND project_lower = ? AND name_lower = ''
			     AND dataset_lower IN (` + sqlPlaceholders(len(chunk)) + `)`
		if _, err := tx.ExecContext(ctx, q, args...); err != nil {
			return fmt.Errorf("delete dataset labels batch: %w", err)
		}
	}

	return nil
}

func pruneStaleProjectDatasetLabelsTx(ctx context.Context, tx *sql.Tx, projLower string) error {
	if _, err := tx.ExecContext(
		ctx,
		`DELETE FROM object_label_cache
		  WHERE kind = ? AND project_lower = ?
		    AND NOT EXISTS (
		        SELECT 1 FROM dataset_list_entry_cache d
		         WHERE d.project_lower = object_label_cache.project_lower
		           AND d.dataset_lower = object_label_cache.dataset_lower
		    )`,
		labelKindDataset,
		projLower,
	); err != nil {
		return fmt.Errorf("prune stale dataset labels: %w", err)
	}

	return nil
}

func tableSummaryMatchesScope(ts TableSummary, project, dataset string) bool {
	if ts.Ref.Table == "" {
		return false
	}
	if ts.Ref.Project != "" && !strings.EqualFold(ts.Ref.Project, project) {
		return false
	}

	return ts.Ref.Dataset == "" || strings.EqualFold(ts.Ref.Dataset, dataset)
}

func replaceTableBatchLabelsTx(
	ctx context.Context,
	tx *sql.Tx,
	project, dataset string,
	batch []TableSummary,
	deleteScopeAll bool,
) error {
	projLower := strings.ToLower(project)
	dsLower := strings.ToLower(dataset)

	if err := clearTableBatchLabelsTx(ctx, tx, project, dataset, projLower, dsLower, batch, deleteScopeAll); err != nil {
		return err
	}

	return insertTableBatchLabelsTx(ctx, tx, project, dataset, projLower, dsLower, batch)
}

func clearTableBatchLabelsTx(
	ctx context.Context,
	tx *sql.Tx,
	project, dataset, projLower, dsLower string,
	batch []TableSummary,
	deleteScopeAll bool,
) error {
	if deleteScopeAll {
		if _, err := tx.ExecContext(
			ctx,
			`DELETE FROM object_label_cache
			  WHERE kind = ? AND project_lower = ? AND dataset_lower = ?
			    AND (
			        EXISTS (
			            SELECT 1 FROM table_list_entry_cache t
			             WHERE t.project_lower = object_label_cache.project_lower
			               AND t.dataset_lower = object_label_cache.dataset_lower
			               AND t.table_lower = object_label_cache.name_lower
			        )
			        OR NOT EXISTS (
			            SELECT 1 FROM table_cache tc
			             WHERE tc.project_lower = object_label_cache.project_lower
			               AND tc.dataset_lower = object_label_cache.dataset_lower
			               AND tc.table_lower = object_label_cache.name_lower
			        )
			    )`,
			labelKindTable,
			projLower,
			dsLower,
		); err != nil {
			return fmt.Errorf("clear table object_label_cache: %w", err)
		}

		return nil
	}

	if len(batch) == 0 {
		return nil
	}

	tblLowers := make([]string, 0, len(batch))
	for _, ts := range batch {
		if tableSummaryMatchesScope(ts, project, dataset) {
			tblLowers = append(tblLowers, strings.ToLower(ts.Ref.Table))
		}
	}

	return deleteTableLabelsByNamesTx(ctx, tx, projLower, dsLower, tblLowers)
}

func insertTableBatchLabelsTx(
	ctx context.Context,
	tx *sql.Tx,
	project, dataset, projLower, dsLower string,
	batch []TableSummary,
) error {
	var total int
	for _, ts := range batch {
		total += len(ts.Labels)
	}
	if total == 0 {
		return nil
	}

	b := newMultiRowInsertBatcher(
		tx,
		"object_label_cache",
		objectLabelBatch64SQL,
		buildObjectLabelInsertSQL,
		total,
		objectLabelColCount,
	)
	defer b.close()

	for _, ts := range batch {
		if len(ts.Labels) == 0 || !tableSummaryMatchesScope(ts, project, dataset) {
			continue
		}
		tblLower := strings.ToLower(ts.Ref.Table)
		for k, v := range normalizeLabels(ts.Labels) {
			if err := b.add(ctx, labelKindTable, projLower, dsLower, tblLower, strings.ToLower(k), strings.ToLower(v)); err != nil {
				return err
			}
		}
	}

	return b.flush(ctx)
}

func deleteTableLabelsByNamesTx(ctx context.Context, tx *sql.Tx, projLower, dsLower string, tblLowers []string) error {
	for start := 0; start < len(tblLowers); start += maxDeleteNamesPerSQL {
		chunk := tblLowers[start:min(start+maxDeleteNamesPerSQL, len(tblLowers))]
		args := make([]any, 0, len(chunk)+3)
		args = append(args, labelKindTable, projLower, dsLower)
		for _, t := range chunk {
			args = append(args, t)
		}
		//nolint:gosec // sqlPlaceholders emits only "?" tokens.
		q := `DELETE FROM object_label_cache
			   WHERE kind = ? AND project_lower = ? AND dataset_lower = ?
			     AND name_lower IN (` + sqlPlaceholders(len(chunk)) + `)`
		if _, err := tx.ExecContext(ctx, q, args...); err != nil {
			return fmt.Errorf("delete table labels batch: %w", err)
		}
	}

	return nil
}

func pruneStaleDatasetTableLabelsTx(ctx context.Context, tx *sql.Tx, projLower, dsLower string) error {
	if _, err := tx.ExecContext(
		ctx,
		`DELETE FROM object_label_cache
		  WHERE kind = ? AND project_lower = ? AND dataset_lower = ?
		    AND NOT EXISTS (
		        SELECT 1 FROM table_list_entry_cache t
		         WHERE t.project_lower = object_label_cache.project_lower
		           AND t.dataset_lower = object_label_cache.dataset_lower
		           AND t.table_lower = object_label_cache.name_lower
		    )
		    AND NOT EXISTS (
		        SELECT 1 FROM table_cache tc
		         WHERE tc.project_lower = object_label_cache.project_lower
		           AND tc.dataset_lower = object_label_cache.dataset_lower
		           AND tc.table_lower = object_label_cache.name_lower
		    )`,
		labelKindTable,
		projLower,
		dsLower,
	); err != nil {
		return fmt.Errorf("prune stale table labels: %w", err)
	}

	return nil
}

type sqlExecer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func pruneOrphanObjectLabels(ctx context.Context, exec sqlExecer) {
	_, _ = exec.ExecContext(
		ctx,
		`DELETE FROM object_label_cache
		  WHERE kind = 'dataset'
		    AND NOT EXISTS (
		        SELECT 1 FROM dataset_list_entry_cache d
		         WHERE d.project_lower = object_label_cache.project_lower
		           AND d.dataset_lower = object_label_cache.dataset_lower
		    )`,
	)
	_, _ = exec.ExecContext(
		ctx,
		`DELETE FROM object_label_cache
		  WHERE kind = 'table'
		    AND NOT EXISTS (
		        SELECT 1 FROM table_list_entry_cache t
		         WHERE t.project_lower = object_label_cache.project_lower
		           AND t.dataset_lower = object_label_cache.dataset_lower
		           AND t.table_lower = object_label_cache.name_lower
		    )
		    AND NOT EXISTS (
		        SELECT 1 FROM table_cache tc
		         WHERE tc.project_lower = object_label_cache.project_lower
		           AND tc.dataset_lower = object_label_cache.dataset_lower
		           AND tc.table_lower = object_label_cache.name_lower
		    )`,
	)
}

// hydrateSearchHitLabels loads labels from object_label_cache for the returned
// <= capLimit hits that do not already carry labels from memory.
func hydrateSearchHitLabels(ctx context.Context, db *sql.DB, hits []SearchHit) {
	if db == nil || !hitsNeedDiskLabels(hits) {
		return
	}

	var hasLabels bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM object_label_cache)`).Scan(&hasLabels); err != nil || !hasLabels {
		return
	}

	stmt, err := db.PrepareContext(
		ctx,
		`SELECT key_lower, value_lower
		   FROM object_label_cache
		  WHERE kind = ? AND project_lower = ? AND dataset_lower = ? AND name_lower = ?`,
	)
	if err != nil {
		return
	}
	defer func() { _ = stmt.Close() }()

	for i := range hits {
		if len(hits[i].Labels) > 0 {
			continue
		}
		kind, nameLow := searchHitLabelKey(hits[i])
		if kind == "" {
			continue
		}
		if labels := queryObjectLabels(ctx, stmt, kind, strings.ToLower(hits[i].Project), strings.ToLower(hits[i].Dataset), nameLow); len(labels) > 0 {
			hits[i].Labels = labels
		}
	}
}

func hitsNeedDiskLabels(hits []SearchHit) bool {
	for i := range hits {
		if len(hits[i].Labels) == 0 && searchHitLabelTarget(hits[i]) != "" {
			return true
		}
	}

	return false
}

func searchHitLabelKey(h SearchHit) (kind, nameLow string) {
	kind = searchHitLabelTarget(h)
	if kind != labelKindTable {
		return kind, ""
	}
	targetName := h.Name
	if h.Kind == SearchKindShardGroup && h.NewestShard != "" {
		targetName = h.NewestShard
	}

	return kind, strings.ToLower(targetName)
}

func queryObjectLabels(ctx context.Context, stmt *sql.Stmt, kind, projLow, dsLow, nameLow string) map[string]string {
	rows, err := stmt.QueryContext(ctx, kind, projLow, dsLow, nameLow)
	if err != nil {
		return nil
	}
	defer func() { _ = rows.Close() }()

	var labels map[string]string
	for rows.Next() {
		var k, v string
		if scanErr := rows.Scan(&k, &v); scanErr == nil && k != "" {
			if labels == nil {
				labels = make(map[string]string)
			}
			labels[k] = v
		}
	}
	if rows.Err() != nil {
		return nil
	}

	return labels
}

func searchHitLabelTarget(h SearchHit) string {
	switch h.Kind {
	case SearchKindDataset:
		return labelKindDataset
	case SearchKindTable, SearchKindShardGroup:
		return labelKindTable
	default:
		return ""
	}
}
