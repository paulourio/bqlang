package catalog

import (
	"context"
	"database/sql"
	"strings"
	"time"
)

const (
	indexerLeaseTTL       = 60 * time.Second
	indexerLeaseHeartbeat = 15 * time.Second
)

// acquireOrRenewLease atomically claims or renews the singleton cross-process
// indexer_lease row in cache.db (C2). Ownership is verified strictly via
// RowsAffected() == 1.
func (c *diskCache) acquireOrRenewLease(ownerID string, now time.Time, ttl time.Duration) bool {
	if ownerID == "" || ttl <= 0 || !c.canPersistProjects() {
		return false
	}

	db, release, err := c.acquireDB(true)
	if err != nil {
		return false
	}

	ctx, cancel := context.WithTimeout(context.Background(), diskCacheOpTimeout)
	nowNS := now.UnixNano()
	expNS := now.Add(ttl).UnixNano()

	res, execErr := db.ExecContext(
		ctx,
		`INSERT INTO indexer_lease (id, owner_id, expires_at)
		 VALUES (1, ?, ?)
		 ON CONFLICT(id) DO UPDATE SET
		     owner_id   = excluded.owner_id,
		     expires_at = excluded.expires_at
		 WHERE indexer_lease.owner_id = excluded.owner_id
		    OR indexer_lease.expires_at <= ?`,
		ownerID,
		expNS,
		nowNS,
	)
	cancel()
	release()

	if execErr != nil {
		c.resetIfCorrupt(db, execErr)

		return false
	}

	affected, affErr := res.RowsAffected()

	return affErr == nil && affected == 1
}

// releaseLease deletes the singleton indexer_lease row if it is currently
// owned by ownerID. Called during Store.Close() and when indexing is disabled.
func (c *diskCache) releaseLease(ownerID string) {
	if ownerID == "" {
		return
	}

	c.withExistingDB(func(ctx context.Context, db *sql.DB) {
		_, _ = db.ExecContext(ctx, `DELETE FROM indexer_lease WHERE id = 1 AND owner_id = ?`, ownerID)
	})
}

func (c *diskCache) deleteIndexMeta(project string) {
	projLower := strings.ToLower(strings.TrimSpace(project))
	c.withExistingDB(func(ctx context.Context, db *sql.DB) {
		if projLower == "" {
			_, _ = db.ExecContext(ctx, `DELETE FROM index_meta`)

			return
		}

		_, _ = db.ExecContext(ctx, `DELETE FROM index_meta WHERE project_lower = ?`, projLower)
	})
	c.markCoverageDirty()
}

func (c *diskCache) listCachedProjectSummaries(limit int) []ProjectSummary {
	if limit <= 0 {
		limit = maxDiskCacheProjects
	}

	db, release, err := c.acquireDB(false)
	if err != nil {
		return nil
	}
	defer release()

	rows, err := db.QueryContext(
		diskReadContext(),
		`SELECT project, friendly_name
		   FROM project_cache
		  ORDER BY project_lower ASC
		  LIMIT ?`,
		limit,
	)
	if err != nil {
		return nil
	}
	defer func() { _ = rows.Close() }()

	var out []ProjectSummary
	for rows.Next() {
		var p ProjectSummary
		if scanErr := rows.Scan(&p.ID, &p.FriendlyName); scanErr == nil && p.ID != "" {
			out = append(out, p)
		}
	}

	if rows.Err() != nil {
		return nil
	}

	return out
}

func (c *diskCache) listCachedDatasetSummariesForProject(project string, limit int) []DatasetSummary {
	if project == "" {
		return nil
	}

	if limit <= 0 {
		limit = maxIndexedDatasetsPerProject
	}

	db, release, err := c.acquireDB(false)
	if err != nil {
		return nil
	}
	defer release()

	rows, err := db.QueryContext(
		diskReadContext(),
		`SELECT project, dataset, friendly_name, location, dataset_type
		   FROM dataset_list_entry_cache
		  WHERE project_lower = ?
		    AND dataset_lower NOT LIKE '\_%' ESCAPE '\'
		  ORDER BY dataset_lower ASC
		  LIMIT ?`,
		strings.ToLower(project),
		limit,
	)
	if err != nil {
		return nil
	}
	defer func() { _ = rows.Close() }()

	var out []DatasetSummary
	for rows.Next() {
		var ds DatasetSummary
		if scanErr := rows.Scan(&ds.Ref.Project, &ds.Ref.Dataset, &ds.FriendlyName, &ds.Location, &ds.Type); scanErr == nil && ds.Ref.Dataset != "" {
			out = append(out, ds)
		}
	}

	if rows.Err() != nil {
		return nil
	}

	return out
}

func (c *diskCache) queryProjectUsageScores() map[string]float64 {
	db, release, err := c.acquireDB(false)
	if err != nil {
		return nil
	}
	defer release()

	rows, err := db.QueryContext(
		diskReadContext(),
		`SELECT project_lower, MAX(hit_score)
		   FROM dataset_usage
		  GROUP BY project_lower`,
	)
	if err != nil {
		return nil
	}
	defer func() { _ = rows.Close() }()

	out := make(map[string]float64)
	for rows.Next() {
		var (
			proj  string
			score float64
		)
		if scanErr := rows.Scan(&proj, &score); scanErr == nil && proj != "" {
			out[proj] = score
		}
	}

	if rows.Err() != nil {
		return nil
	}

	return out
}

func (c *diskCache) queryDatasetUsageScores() map[string]float64 {
	db, release, err := c.acquireDB(false)
	if err != nil {
		return nil
	}
	defer release()

	rows, err := db.QueryContext(
		diskReadContext(),
		`SELECT project_lower, dataset_lower, hit_score
		   FROM dataset_usage`,
	)
	if err != nil {
		return nil
	}
	defer func() { _ = rows.Close() }()

	out := make(map[string]float64)
	for rows.Next() {
		var (
			proj, ds string
			score    float64
		)
		if scanErr := rows.Scan(&proj, &ds, &score); scanErr == nil && proj != "" && ds != "" {
			out[proj+"."+ds] = score
		}
	}

	if rows.Err() != nil {
		return nil
	}

	return out
}
