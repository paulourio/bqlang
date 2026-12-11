package catalog

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goccy/go-googlesql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/internal/wasm"
)

func explainQueryPlanLines(t *testing.T, db *sql.DB, query string, args ...any) string {
	t.Helper()

	rows, err := db.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+query, args...)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()

	var lines []string
	for rows.Next() {
		var (
			id, parent, notused int
			detail              string
		)
		require.NoError(t, rows.Scan(&id, &parent, &notused, &detail))
		lines = append(lines, detail)
	}
	require.NoError(t, rows.Err())

	return strings.Join(lines, "\n")
}

func collectHitKeysSorted(resp SearchUpdate) []string {
	out := make([]string, 0, len(resp.Hits))
	for _, h := range resp.Hits {
		out = append(out, fmt.Sprintf("%s:%s/%s/%s", h.Kind, h.Project, h.Dataset, h.Name))
	}
	slices.Sort(out)

	return out
}

func TestZeroBaseTTLWithPinnedProjectTTLNoIndexerLoopAndUsageRetained(t *testing.T) {
	t.Parallel()

	cacheDir := t.TempDir()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	var (
		pinnedDatasetCalls    atomic.Int32
		ephemeralDatasetCalls atomic.Int32
		pinnedTableCalls      atomic.Int32
		ephemeralTableCalls   atomic.Int32
		ephemeralQueryCalls   atomic.Int32
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch path := r.URL.Path; {
		case path == "/projects":
			w.Header().Set("ETag", `"proj-etag"`)
			_, _ = w.Write([]byte(`{
				"etag": "\"proj-etag\"",
				"projects": [
					{"id": "pinned-proj", "projectReference": {"projectId": "pinned-proj"}, "friendlyName": "Pinned Project"},
					{"id": "ephemeral-proj", "projectReference": {"projectId": "ephemeral-proj"}, "friendlyName": "Ephemeral Project"}
				]
			}`))
		case path == "/projects/pinned-proj/datasets":
			pinnedDatasetCalls.Add(1)
			w.Header().Set("ETag", `"pinned-ds-etag"`)
			_, _ = w.Write([]byte(`{
				"etag": "\"pinned-ds-etag\"",
				"datasets": [{"datasetReference": {"projectId": "pinned-proj", "datasetId": "ds1"}, "location": "US"}]
			}`))
		case path == "/projects/ephemeral-proj/datasets":
			ephemeralDatasetCalls.Add(1)
			w.Header().Set("ETag", `"eph-ds-etag"`)
			_, _ = w.Write([]byte(`{
				"etag": "\"eph-ds-etag\"",
				"datasets": [{"datasetReference": {"projectId": "ephemeral-proj", "datasetId": "eph_ds"}, "location": "US"}]
			}`))
		case path == "/projects/pinned-proj/datasets/ds1/tables":
			pinnedTableCalls.Add(1)
			w.Header().Set("ETag", `"pinned-tbl-etag"`)
			_, _ = w.Write([]byte(`{
				"etag": "\"pinned-tbl-etag\"",
				"tables": [{"tableReference": {"projectId": "pinned-proj", "datasetId": "ds1", "tableId": "t1"}, "type": "TABLE"}]
			}`))
		case path == "/projects/ephemeral-proj/datasets/eph_ds/tables":
			ephemeralTableCalls.Add(1)
			w.Header().Set("ETag", `"eph-tbl-etag"`)
			_, _ = w.Write([]byte(`{
				"etag": "\"eph-tbl-etag\"",
				"tables": [{"tableReference": {"projectId": "ephemeral-proj", "datasetId": "eph_ds", "tableId": "et1"}, "type": "TABLE"}]
			}`))
		case strings.HasSuffix(path, "/queries"):
			var body [4096]byte
			n, _ := r.Body.Read(body[:])
			if strings.Contains(string(body[:n]), "ephemeral-proj") {
				ephemeralQueryCalls.Add(1)
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":{"code":403,"message":"Access Denied","errors":[{"reason":"accessDenied","message":"Access Denied"}]}}`))

				return
			}
			_, _ = w.Write([]byte(`{"jobComplete": true, "rows": []}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	idxCfg := DefaultIndexConfig()
	idxCfg.Enabled = true
	idxCfg.UseInformationSchema = true
	idxCfg.InfoSchemaLocations = []string{"US"}
	idxCfg.MaxRequestsPerSecond = 1000

	s, err := NewStore(
		&bqconfig.LSPOptions{
			CacheDir:               cacheDir,
			CacheTTLSeconds:        0,
			ProjectCacheTTLSeconds: map[string]int{"pinned-proj": 86400},
			DefaultProject:         "pinned-proj",
			BigQueryAPIEnabled:     true,
		},
		WithClock(func() time.Time { return now }),
		WithIndexConfig(idxCfg),
		WithRestOptions(
			WithBaseURL(srv.URL),
			WithTokenProvider(func(context.Context) (string, error) { return "tok", nil }),
		),
	)
	require.NoError(t, err)

	// Populate both projects and record usage hits, then flush.
	s.PutProjects([]ProjectSummary{
		{ID: "pinned-proj", FriendlyName: "Pinned"},
		{ID: "ephemeral-proj", FriendlyName: "Ephemeral"},
	})
	s.PutDatasetList("ephemeral-proj", []DatasetSummary{{Ref: DatasetRef{Project: "ephemeral-proj", Dataset: "eph_ds"}, Location: "US"}})
	s.PutTableList("ephemeral-proj", "eph_ds", []TableSummary{{Ref: TableRef{Project: "ephemeral-proj", Dataset: "eph_ds", Table: "et1"}, Type: TableTypeTable}})
	ephMeta := &TableMeta{
		Ref:    TableRef{Project: "ephemeral-proj", Dataset: "eph_ds", Table: "et_meta"},
		Type:   TableTypeTable,
		Schema: []ColumnMeta{{Name: "id", Type: "INT64"}},
	}
	s.PutTable(ephMeta)
	s.disk.putTable(ephMeta, now)
	s.PutRoutineList("ephemeral-proj", "eph_ds", []ObjectSummary{{Name: "efn"}})

	s.RecordDatasetHit("ephemeral-proj", "eph_ds")
	s.RecordDatasetHit("pinned-proj", "ds1")
	s.usage.flush()

	// V2-5: ephemeral-proj (TTL=0) usage must survive usage.flush() in memory.
	dsScores := s.datasetUsageScoresAt(now)
	projScores := s.projectUsageScoresAt(now)
	assert.Greater(t, dsScores["ephemeral-proj.eph_ds"], 0.0, "TTL=0 dataset usage must survive flush() in memory")
	assert.Greater(t, dsScores["pinned-proj.ds1"], 0.0, "pinned-proj dataset usage must persist across flush()")
	assert.Greater(t, projScores["ephemeral-proj"], 0.0, "TTL=0 project usage must survive flush() in memory")
	assert.Greater(t, projScores["pinned-proj"], 0.0, "pinned-proj project usage must persist across flush()")

	// V2-1: run 3 consecutive background indexer cycles at the same timestamp.
	require.True(t, s.indexer.ensureLease(now, true))
	s.indexer.runCycle(s.currentIndexConfig())
	s.indexer.runCycle(s.currentIndexConfig())
	s.indexer.runCycle(s.currentIndexConfig())

	assert.Equal(t, int32(1), pinnedDatasetCalls.Load(), "pinned-proj datasets.list must run once")
	assert.Equal(t, int32(1), pinnedTableCalls.Load(), "pinned-proj tables.list must run once")
	assert.Equal(t, int32(0), ephemeralDatasetCalls.Load(), "background indexer must not crawl TTL=0 projects")
	assert.Equal(t, int32(0), ephemeralTableCalls.Load(), "background indexer must not crawl TTL=0 tables")
	assert.Equal(t, int32(0), ephemeralQueryCalls.Load(), "background indexer must not query INFORMATION_SCHEMA for TTL=0 projects")

	// Also verify explicit refreshes & tombstones for TTL=0 projects stay bounded in memory (<= 1 call per session).
	cfg := s.currentIndexConfig()
	require.True(t, s.indexer.refreshProjectDatasets(t.Context(), cfg, "ephemeral-proj", false))
	require.True(t, s.indexer.refreshProjectDatasets(t.Context(), cfg, "ephemeral-proj", false))
	assert.Equal(t, int32(1), ephemeralDatasetCalls.Load(), "explicit TTL=0 datasets refresh must reuse in-memory freshness")

	require.True(t, s.indexer.refreshDatasetTables(t.Context(), cfg, "ephemeral-proj", "eph_ds", false))
	require.True(t, s.indexer.refreshDatasetTables(t.Context(), cfg, "ephemeral-proj", "eph_ds", false))
	assert.Equal(t, int32(1), ephemeralTableCalls.Load(), "explicit TTL=0 tables refresh must reuse in-memory freshness")

	// 403 tombstone for TTL=0 project is tracked in memory and respected across checks.
	s.indexer.putIndexMetaScope(infoSchemaColumnsScope, "pinned-proj", "ephemeral-proj", "US", ErrUnauthorized, now)
	assert.True(t, s.indexer.hasIndexMetaScope(infoSchemaColumnsScope, "pinned-proj", "ephemeral-proj", "US", now))

	// VPC-SC tombstone for TTL=0 project works in memory and resets via ResetIndexState.
	s.disk.markVPCBlocked("ephemeral-proj", "vpc-sc", now)
	assert.True(t, s.disk.isVPCBlocked("ephemeral-proj", now))
	s.ResetIndexState("ephemeral-proj")
	assert.False(t, s.disk.isVPCBlocked("ephemeral-proj", now))
	assert.False(t, s.indexer.hasIndexMetaScope(infoSchemaColumnsScope, "pinned-proj", "ephemeral-proj", "US", now))

	require.NoError(t, s.Close())

	// Inspect cache.db directly to verify ephemeral-proj NEVER persisted to any disk table.
	rawDB, err := sql.Open(sqliteDriverName, filepath.Join(cacheDir, DiskCacheFilename))
	require.NoError(t, err)
	defer func() { _ = rawDB.Close() }()

	for _, tbl := range []string{
		"project_cache",
		"dataset_list_cache",
		"dataset_list_entry_cache",
		"table_list_cache",
		"table_list_entry_cache",
		"table_cache",
		"object_list_cache",
		"index_meta",
		"dataset_usage",
		"external_table_metadata",
	} {
		var cnt int
		q := fmt.Sprintf("SELECT COUNT(*) FROM %s WHERE project_lower = 'ephemeral-proj'", tbl)
		require.NoError(t, rawDB.QueryRowContext(t.Context(), q).Scan(&cnt))
		assert.Equal(t, 0, cnt, "TTL=0 project leaked into cache.db table %s", tbl)
	}
}

func TestScriptOverlayQualifiedPermanentDropPreservesTempTable(t *testing.T) {
	t.Parallel()

	tf, err := googlesql.NewTypeFactory()
	require.NoError(t, err)
	intType, err := tf.GetInt64()
	require.NoError(t, err)
	strType, err := tf.GetString()
	require.NoError(t, err)

	ov, err := NewScriptOverlay(tf)
	require.NoError(t, err)

	// Temp table stored under normalized default dataset key (proj.demo.events) with IsTemp=true.
	require.NoError(t, ov.AddTempTable(
		TableRef{Project: "proj", Dataset: "demo", Table: "events"},
		[]OverlayColumn{{Name: "temp_c1", Type: intType}},
	))
	// Temp table stored under _SESSION key.
	require.NoError(t, ov.AddTempTable(
		TableRef{Project: "proj", Dataset: "_SESSION", Table: "sess_events"},
		[]OverlayColumn{{Name: "temp_c2", Type: strType}},
	))
	// Permanent overlay table (IsTemp=false).
	require.NoError(t, ov.AddTableMeta(NewOverlayTableMeta(
		TableRef{Project: "proj", Dataset: "demo", Table: "perm_only"},
		[]OverlayColumn{{Name: "perm_c1", Type: intType}},
		false,
	)))

	// Qualified permanent DROP TABLE demo.events and proj.demo.events must NEVER delete temp entries.
	assert.False(t, ov.RemoveTable([]string{"demo", "events"}, "proj", "demo"))
	assert.False(t, ov.RemoveTable([]string{"proj", "demo", "events"}, "proj", "demo"))
	e, ok := ov.lookup([]string{"events"}, "proj", "demo")
	require.True(t, ok, "temp table events must remain live after qualified permanent DROP TABLE demo.events")
	assert.True(t, e.meta.IsTemp)

	assert.False(t, ov.RemoveTable([]string{"demo", "sess_events"}, "proj", "demo"))
	assert.False(t, ov.RemoveTable([]string{"proj", "demo", "sess_events"}, "proj", "demo"))
	e, ok = ov.lookup([]string{"_SESSION", "sess_events"}, "proj", "demo")
	require.True(t, ok, "_SESSION.sess_events must remain live after qualified permanent DROP TABLE demo.sess_events")
	assert.True(t, e.meta.IsTemp)

	// Qualified permanent DROP TABLE demo.perm_only MUST still delete non-temp overlay entries.
	assert.True(t, ov.RemoveTable([]string{"demo", "perm_only"}, "proj", "demo"))
	_, ok = ov.lookup([]string{"demo", "perm_only"}, "proj", "demo")
	assert.False(t, ok)

	// Unqualified DROP TABLE events and _SESSION-qualified DROP TABLE _SESSION.sess_events delete temp tables cleanly.
	assert.True(t, ov.RemoveTable([]string{"events"}, "proj", "demo"))
	_, ok = ov.lookup([]string{"events"}, "proj", "demo")
	assert.False(t, ok)

	assert.True(t, ov.RemoveTable([]string{"_SESSION", "sess_events"}, "proj", "demo"))
	_, ok = ov.lookup([]string{"_SESSION", "sess_events"}, "proj", "demo")
	assert.False(t, ok)
}

func TestScriptOverlayLookupZeroAllocs(t *testing.T) {
	require.NoError(t, wasm.Init())

	var (
		emptyAllocs      float64
		activeMissAllocs float64
		activeHitAllocs  float64
		sessionHitAllocs float64
		threePartAllocs  float64
	)

	wasm.WithLock(func() {
		ov, err := NewScriptOverlay(nil)
		require.NoError(t, err)

		partsMiss := []string{"orders_fact_0001"}
		emptyAllocs = testing.AllocsPerRun(50, func() {
			_, _ = ov.lookup(partsMiss, "corp-proj-00", "sales_00")
		})

		require.NoError(t, ov.AddTempTable(
			TableRef{Project: "corp-proj-00", Dataset: "_SESSION", Table: "tmp_stage"},
			[]OverlayColumn{{Name: "id"}},
		))

		activeMissAllocs = testing.AllocsPerRun(50, func() {
			_, _ = ov.lookup(partsMiss, "corp-proj-00", "sales_00")
		})

		partsHit := []string{"tmp_stage"}
		activeHitAllocs = testing.AllocsPerRun(50, func() {
			if _, ok := ov.lookup(partsHit, "corp-proj-00", "sales_00"); !ok {
				t.Fatal("expected temp table hit")
			}
		})

		partsSess := []string{"_SESSION", "tmp_stage"}
		sessionHitAllocs = testing.AllocsPerRun(50, func() {
			if _, ok := ov.lookup(partsSess, "corp-proj-00", "sales_00"); !ok {
				t.Fatal("expected _SESSION temp table hit")
			}
		})

		partsThree := []string{"corp-proj-00", "_SESSION", "tmp_stage"}
		threePartAllocs = testing.AllocsPerRun(50, func() {
			if _, ok := ov.lookup(partsThree, "corp-proj-00", "sales_00"); !ok {
				t.Fatal("expected 3-part _SESSION temp table hit")
			}
		})
	})

	assert.Zero(t, emptyAllocs, "empty overlay lookup must not allocate")
	assert.Zero(t, activeMissAllocs, "active overlay miss lookup must not allocate")
	assert.Zero(t, activeHitAllocs, "active overlay unqualified hit lookup must not allocate")
	assert.Zero(t, sessionHitAllocs, "active overlay _SESSION hit lookup must not allocate")
	assert.Zero(t, threePartAllocs, "active overlay 3-part _SESSION hit lookup must not allocate")
}

func TestV5ToV6BackfillFriendlyLowerChunkedAcrossBoundary(t *testing.T) {
	t.Parallel()

	cacheDir := t.TempDir()
	dbPath := filepath.Join(cacheDir, DiskCacheFilename)
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	// Build a real v5 schema database (without friendly_lower columns) containing
	// > 2x maxBulkWriteChunkRows (1,250 rows in table_list_entry_cache and 600 in table_cache).
	rawDB, err := sql.Open(sqliteDriverName, dbPath)
	require.NoError(t, err)
	_, err = rawDB.ExecContext(t.Context(), `
		CREATE TABLE project_cache (
			project_lower TEXT PRIMARY KEY,
			project       TEXT NOT NULL,
			friendly_name TEXT NOT NULL DEFAULT '',
			fetched_at    INTEGER NOT NULL
		);
		CREATE TABLE dataset_list_cache (
			project_lower TEXT PRIMARY KEY,
			project       TEXT NOT NULL,
			payload       BLOB NOT NULL,
			fetched_at    INTEGER NOT NULL,
			is_empty      INTEGER NOT NULL DEFAULT 0,
			is_partial    INTEGER NOT NULL DEFAULT 0
		);
		CREATE TABLE dataset_list_entry_cache (
			project_lower TEXT NOT NULL,
			dataset_lower TEXT NOT NULL,
			project       TEXT NOT NULL,
			dataset       TEXT NOT NULL,
			friendly_name TEXT NOT NULL DEFAULT '',
			location      TEXT NOT NULL DEFAULT '',
			dataset_type  TEXT NOT NULL DEFAULT '',
			fetched_at    INTEGER NOT NULL,
			PRIMARY KEY (project_lower, dataset_lower)
		);
		CREATE TABLE table_list_cache (
			project_lower TEXT NOT NULL,
			dataset_lower TEXT NOT NULL,
			project       TEXT NOT NULL,
			dataset       TEXT NOT NULL,
			payload       BLOB NOT NULL,
			fetched_at    INTEGER NOT NULL,
			is_empty      INTEGER NOT NULL DEFAULT 0,
			is_partial    INTEGER NOT NULL DEFAULT 0,
			entry_count   INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (project_lower, dataset_lower)
		);
		CREATE TABLE table_list_entry_cache (
			project_lower    TEXT NOT NULL,
			dataset_lower    TEXT NOT NULL,
			table_lower      TEXT NOT NULL,
			project          TEXT NOT NULL,
			dataset          TEXT NOT NULL,
			table_name       TEXT NOT NULL,
			table_type       TEXT NOT NULL DEFAULT '',
			friendly_name    TEXT NOT NULL DEFAULT '',
			shard_base_lower TEXT NOT NULL DEFAULT '',
			fetched_at       INTEGER NOT NULL,
			PRIMARY KEY (project_lower, dataset_lower, table_lower)
		);
		CREATE TABLE table_cache (
			project_lower    TEXT NOT NULL,
			dataset_lower    TEXT NOT NULL,
			table_lower      TEXT NOT NULL,
			project          TEXT NOT NULL,
			dataset          TEXT NOT NULL,
			table_name       TEXT NOT NULL,
			table_type       TEXT NOT NULL DEFAULT '',
			friendly_name    TEXT NOT NULL DEFAULT '',
			shard_base_lower TEXT NOT NULL DEFAULT '',
			payload          BLOB NOT NULL,
			fetched_at       INTEGER NOT NULL,
			PRIMARY KEY (project_lower, dataset_lower, table_lower)
		);
		CREATE TABLE object_label_cache (
			kind          TEXT NOT NULL,
			project_lower TEXT NOT NULL,
			dataset_lower TEXT NOT NULL,
			name_lower    TEXT NOT NULL,
			key_lower     TEXT NOT NULL,
			value_lower   TEXT NOT NULL,
			PRIMARY KEY (kind, project_lower, dataset_lower, name_lower, key_lower)
		) WITHOUT ROWID;
		CREATE INDEX idx_object_label_kv ON object_label_cache (key_lower, value_lower);
		PRAGMA user_version = 5;
	`)
	require.NoError(t, err)

	const totalListRows = maxBulkWriteChunkRows*2 + 250 // 1,250 rows across 3 chunks
	const totalCacheRows = maxBulkWriteChunkRows + 100  // 600 rows across 2 chunks

	tx, err := rawDB.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	func() {
		listStmt, pErr := tx.PrepareContext(t.Context(), `
			INSERT INTO table_list_entry_cache (
				project_lower, dataset_lower, table_lower, project, dataset, table_name, table_type, friendly_name, shard_base_lower, fetched_at
			) VALUES (?, ?, ?, ?, ?, ?, 'TABLE', ?, '', ?)
		`)
		require.NoError(t, pErr)
		defer func() { require.NoError(t, listStmt.Close()) }()

		for i := range totalListRows {
			tbl := fmt.Sprintf("tbl_%04d", i)
			friendly := ""
			switch i % 3 {
			case 0:
				friendly = fmt.Sprintf("Événements Mensuels %04d", i)
			case 1:
				friendly = fmt.Sprintf("Revenue Ledger %04d", i)
			}
			_, eErr := listStmt.ExecContext(t.Context(), "acme-prod", "ds_bulk", tbl, "acme-prod", "ds_bulk", tbl, friendly, now.UnixNano())
			require.NoError(t, eErr)
		}
	}()

	func() {
		cacheStmt, pErr := tx.PrepareContext(t.Context(), `
			INSERT INTO table_cache (
				project_lower, dataset_lower, table_lower, project, dataset, table_name, table_type, friendly_name, shard_base_lower, payload, fetched_at
			) VALUES (?, ?, ?, ?, ?, ?, 'TABLE', ?, '', X'00', ?)
		`)
		require.NoError(t, pErr)
		defer func() { require.NoError(t, cacheStmt.Close()) }()

		for i := range totalCacheRows {
			tbl := fmt.Sprintf("full_%04d", i)
			friendly := fmt.Sprintf("Über Meta %04d", i)
			_, eErr := cacheStmt.ExecContext(t.Context(), "acme-prod", "ds_meta", tbl, "acme-prod", "ds_meta", tbl, friendly, now.UnixNano())
			require.NoError(t, eErr)
		}
	}()
	require.NoError(t, tx.Commit())
	require.NoError(t, rawDB.Close())

	// Opening via NewStore must migrate v5 -> v6 using chunked backfill and create partial indexes.
	store, err := NewStore(&bqconfig.LSPOptions{
		CacheDir:        cacheDir,
		CacheTTLSeconds: 86400,
	}, WithClock(func() time.Time { return now }))
	require.NoError(t, err)
	defer func() { _ = store.Close() }()

	// Verify hits from chunk 1 (0000), chunk 2 (0600), and chunk 3 (1248).
	for _, want := range []struct {
		query string
		hit   string
	}{
		{query: "événements mensuels 0000", hit: "table:acme-prod/ds_bulk/tbl_0000"},
		{query: "événements mensuels 0600", hit: "table:acme-prod/ds_bulk/tbl_0600"},
		{query: "événements mensuels 1248", hit: "table:acme-prod/ds_bulk/tbl_1248"},
		{query: "über meta 0599", hit: "table:acme-prod/ds_meta/full_0599"},
	} {
		res := store.SearchCached(SearchRequest{Query: want.query, Limit: 10})
		assert.Contains(t, collectHitKeysSorted(res), want.hit, "chunked v5->v6 backfill missed %s", want.hit)
	}

	// Verify SQLite state directly: zero unbackfilled rows and both partial indexes exist.
	db, release, err := store.disk.acquireDB(false)
	require.NoError(t, err)
	defer release()

	var uv int
	require.NoError(t, db.QueryRowContext(t.Context(), `PRAGMA user_version`).Scan(&uv))
	assert.Equal(t, catalogIndexSchemaVersion, uv)

	for _, tbl := range []string{"table_list_entry_cache", "table_cache"} {
		var unbackfilled int
		q := fmt.Sprintf(`SELECT COUNT(*) FROM %s WHERE friendly_name != '' AND friendly_lower = ''`, tbl)
		require.NoError(t, db.QueryRowContext(t.Context(), q).Scan(&unbackfilled))
		assert.Equal(t, 0, unbackfilled, "%s must have 0 unbackfilled friendly_lower rows", tbl)
	}

	for _, idxName := range []string{"idx_table_list_entry_friendly", "idx_table_cache_friendly"} {
		var exists int
		require.NoError(t, db.QueryRowContext(
			t.Context(),
			`SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = ?`,
			idxName,
		).Scan(&exists))
		assert.Equal(t, 1, exists, "partial index %s must exist after v5->v6 upgrade", idxName)
	}
}

func TestSearchCachedCoveringIndexAndPartialFriendlyIndexPlans(t *testing.T) {
	t.Parallel()

	cacheDir := t.TempDir()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	store, err := NewStore(&bqconfig.LSPOptions{
		CacheDir:        cacheDir,
		CacheTTLSeconds: 86400,
	}, WithClock(func() time.Time { return now }))
	require.NoError(t, err)
	defer func() { _ = store.Close() }()

	// Seed enough rows (5,000) so SQLite's planner uses indexes cleanly.
	for d := range 10 {
		ds := fmt.Sprintf("sales_%02d", d)
		tables := make([]TableSummary, 0, 500)
		for i := range 500 {
			name := fmt.Sprintf("orders_fact_%04d", i)
			if i < 50 {
				name = "events_" + now.AddDate(0, 0, -i).Format("20060102")
			}
			friendly := ""
			if i == 0 {
				friendly = fmt.Sprintf("Événements Sales %02d", d)
			}
			tables = append(tables, TableSummary{
				Ref:          TableRef{Project: "corp-proj", Dataset: ds, Table: name},
				Type:         TableTypeTable,
				FriendlyName: friendly,
			})
		}
		store.disk.putTableList("corp-proj", ds, tables, now)
	}
	store.disk.putTable(&TableMeta{
		Ref:          TableRef{Project: "corp-proj", Dataset: "sales_00", Table: "meta_only"},
		Type:         TableTypeTable,
		FriendlyName: "Événements Meta",
		Schema:       []ColumnMeta{{Name: "id", Type: "INT64"}},
	}, now)

	db, release, err := store.disk.acquireDB(false)
	require.NoError(t, err)
	defer release()

	cutoff := now.Add(-24 * time.Hour).UnixNano()

	// 1-seg plain prefix must use idx_table_list_entry_table without TEMP B-TREE.
	plan1SegPlain := explainQueryPlanLines(t, db, `
		SELECT project, dataset, table_name, table_type, friendly_name, fetched_at
		  FROM table_list_entry_cache
		 WHERE table_lower >= ? AND table_lower < ?
		   AND +shard_base_lower = ''
		   AND fetched_at >= ?
		   AND dataset_lower NOT LIKE '\_%' ESCAPE '\'
		 ORDER BY table_lower ASC
		 LIMIT 64`, "orders_fact_04", "orders_fact_05", cutoff)
	assert.Contains(t, plan1SegPlain, "idx_table_list_entry_table", "1-seg plain prefix lost table_lower index: %s", plan1SegPlain)
	assert.NotContains(t, plan1SegPlain, "TEMP B-TREE", "1-seg plain prefix must not materialize temp B-tree: %s", plan1SegPlain)

	// 1-seg shard substring must use idx_table_list_entry_shard.
	plan1SegShard := explainQueryPlanLines(t, db, `
		SELECT project, dataset, shard_base_lower,
		       SUBSTR(MAX(SUBSTR(table_name, -8) || table_name), 9),
		       MAX(table_type), MAX(friendly_name), COUNT(*), MAX(fetched_at)
		  FROM table_list_entry_cache
		 WHERE shard_base_lower != ''
		   AND instr(shard_base_lower, ?) > 1
		   AND fetched_at >= ?
		   AND dataset_lower NOT LIKE '\_%' ESCAPE '\'
		 GROUP BY shard_base_lower, project_lower, dataset_lower
		 LIMIT 64`, "vents", cutoff)
	assert.Contains(t, plan1SegShard, "idx_table_list_entry_shard", "1-seg shard substring lost partial shard index: %s", plan1SegShard)

	// 1-seg friendly-name query must use covering partial idx_table_list_entry_friendly without INDEXED BY.
	plan1SegFriendly := explainQueryPlanLines(t, db, `
		SELECT `+collapsedMixedSelectCols+`
		  FROM table_list_entry_cache
		 WHERE rowid IN (SELECT rowid FROM table_list_entry_cache WHERE friendly_lower != '' AND instr(friendly_lower, ?) > 0)
		   AND (shard_base_lower = '' OR instr(shard_base_lower, ?) = 0)
		   AND fetched_at >= ?
		   AND dataset_lower NOT LIKE '\_%' ESCAPE '\'
		 GROUP BY project_lower, dataset_lower, shard_base_lower,
		          CASE WHEN shard_base_lower != '' THEN '' ELSE table_lower END
		 LIMIT 64`, "événements", "événements", cutoff)
	assert.Contains(t, plan1SegFriendly, "COVERING INDEX idx_table_list_entry_friendly", "1-seg friendly query lost partial friendly index: %s", plan1SegFriendly)

	// 2-seg substring must use idx_table_list_entry_ds_table (covering filter on table_lower).
	plan2SegSub := explainQueryPlanLines(t, db, `
		SELECT `+collapsedMixedSelectCols+`
		  FROM table_list_entry_cache
		 WHERE dataset_lower = ?
		   AND instr(table_lower, ?) > 1
		   AND (shard_base_lower = '' OR instr(shard_base_lower, ?) > 1)
		   AND fetched_at >= ?
		 GROUP BY project_lower, dataset_lower, shard_base_lower,
		          CASE WHEN shard_base_lower != '' THEN '' ELSE table_lower END
		 LIMIT 64`, "sales_05", "orders_fact_04", "orders_fact_04", cutoff)
	assert.Contains(t, plan2SegSub, "idx_table_list_entry_ds_table (dataset_lower=?)", "2-seg substring lost covering ds_table index: %s", plan2SegSub)

	// 2-seg friendly-name query must seek dataset_lower inside partial idx_table_list_entry_friendly without INDEXED BY.
	plan2SegFriendly := explainQueryPlanLines(t, db, `
		SELECT `+collapsedMixedSelectCols+`
		  FROM table_list_entry_cache
		 WHERE dataset_lower = ?
		   AND friendly_lower != ''
		   AND friendly_lower > ''
		   AND instr(friendly_lower, ?) > 0
		   AND (shard_base_lower = '' OR instr(shard_base_lower, ?) = 0)
		   AND fetched_at >= ?
		 GROUP BY project_lower, dataset_lower, shard_base_lower,
		          CASE WHEN shard_base_lower != '' THEN '' ELSE table_lower END
		 LIMIT 64`, "sales_05", "événements", "événements", cutoff)
	assert.Contains(t, plan2SegFriendly, "idx_table_list_entry_friendly (dataset_lower=? AND friendly_lower>?)", "2-seg friendly query lost partial friendly index: %s", plan2SegFriendly)

	// 3-seg friendly-name query must use covering partial idx_table_list_entry_friendly without INDEXED BY.
	plan3SegFriendly := explainQueryPlanLines(t, db, `
		SELECT `+collapsedMixedSelectCols+`
		  FROM table_list_entry_cache
		 WHERE rowid IN (SELECT rowid FROM table_list_entry_cache WHERE dataset_lower = ? AND project_lower = ? AND friendly_lower != '' AND friendly_lower > '' AND instr(friendly_lower, ?) > 0)
		   AND (shard_base_lower = '' OR instr(shard_base_lower, ?) = 0)
		   AND fetched_at >= ?
		 GROUP BY project_lower, dataset_lower, shard_base_lower,
		          CASE WHEN shard_base_lower != '' THEN '' ELSE table_lower END
		 LIMIT 64`, "sales_05", "corp-proj", "événements", "événements", cutoff)
	assert.Contains(t, plan3SegFriendly, "COVERING INDEX idx_table_list_entry_friendly (dataset_lower=? AND friendly_lower>?)", "3-seg friendly query lost partial friendly index: %s", plan3SegFriendly)

	// table_cache friendly-name query must seek dataset_lower inside partial idx_table_cache_friendly without INDEXED BY.
	planTableCacheFriendly := explainQueryPlanLines(t, db, `
		SELECT project, dataset, table_name, table_type, friendly_name, fetched_at
		  FROM table_cache
		 WHERE dataset_lower = ?
		   AND friendly_lower != ''
		   AND friendly_lower > ''
		   AND instr(friendly_lower, ?) > 0
		   AND fetched_at >= ?
		 LIMIT 64`, "sales_00", "événements", cutoff)
	assert.Contains(t, planTableCacheFriendly, "idx_table_cache_friendly (dataset_lower=? AND friendly_lower>?)", "table_cache friendly query lost partial friendly index: %s", planTableCacheFriendly)
}

func TestSearchCachedGracefulFallbackWhenFriendlyIndexesMissing(t *testing.T) {
	t.Parallel()

	cacheDir := t.TempDir()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	seedStore, err := NewStore(&bqconfig.LSPOptions{
		CacheDir:        cacheDir,
		CacheTTLSeconds: 86400,
	}, WithClock(func() time.Time { return now }))
	require.NoError(t, err)
	seedStore.PutProjects([]ProjectSummary{{ID: "corp-proj", FriendlyName: "Corp"}})
	seedStore.PutDatasetList("corp-proj", []DatasetSummary{{Ref: DatasetRef{Project: "corp-proj", Dataset: "sales"}}})
	seedStore.PutTableList("corp-proj", "sales", []TableSummary{
		{Ref: TableRef{Project: "corp-proj", Dataset: "sales", Table: "orders_daily"}, Type: TableTypeTable, FriendlyName: "Daily Orders"},
	})
	meta := &TableMeta{
		Ref:          TableRef{Project: "corp-proj", Dataset: "sales", Table: "invoices_meta"},
		Type:         TableTypeTable,
		FriendlyName: "Invoices Meta",
		Schema:       []ColumnMeta{{Name: "id", Type: "INT64"}},
	}
	seedStore.PutTable(meta)
	seedStore.disk.putTable(meta, now)
	seedStore.PutRoutineList("corp-proj", "sales", []ObjectSummary{{Name: "calc_orders_tax", Type: "SCALAR_FUNCTION"}})
	require.NoError(t, seedStore.Close())

	// Reopen cold store and drop both partial friendly indexes on the open handle
	// to simulate openAndInitSQLite continuing after an incomplete/timed-out migration.
	partialStore, err := NewStore(&bqconfig.LSPOptions{
		CacheDir:        cacheDir,
		CacheTTLSeconds: 86400,
	}, WithClock(func() time.Time { return now }))
	require.NoError(t, err)
	t.Cleanup(func() { _ = partialStore.Close() })

	db, release, err := partialStore.disk.acquireDB(false)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `
		DROP INDEX idx_table_list_entry_friendly;
		DROP INDEX idx_table_cache_friendly;
	`)
	release()
	require.NoError(t, err)

	// Ordinary 1/2/3-seg, table_cache, routine, fuzzy, and predicate searches must all succeed.
	assert.Contains(t, collectHitKeysSorted(partialStore.SearchCached(SearchRequest{Query: "daily", Limit: 20})), "table:corp-proj/sales/orders_daily")
	assert.Contains(t, collectHitKeysSorted(partialStore.SearchCached(SearchRequest{Query: "sales.daily", Limit: 20})), "table:corp-proj/sales/orders_daily")
	assert.Contains(t, collectHitKeysSorted(partialStore.SearchCached(SearchRequest{Query: "corp-proj.sales.daily", Limit: 20})), "table:corp-proj/sales/orders_daily")
	assert.Contains(t, collectHitKeysSorted(partialStore.SearchCached(SearchRequest{Query: "invoices", Limit: 20})), "table:corp-proj/sales/invoices_meta")
	assert.Contains(t, collectHitKeysSorted(partialStore.SearchCached(SearchRequest{Query: "sales.invoices", Limit: 20})), "table:corp-proj/sales/invoices_meta")
	assert.Contains(t, collectHitKeysSorted(partialStore.SearchCached(SearchRequest{Query: "corp-proj.sales.invoices", Limit: 20})), "table:corp-proj/sales/invoices_meta")

	ordersHits := collectHitKeysSorted(partialStore.SearchCached(SearchRequest{Query: "orders", Limit: 20}))
	assert.Contains(t, ordersHits, "table:corp-proj/sales/orders_daily")
	assert.Contains(t, ordersHits, "routine:corp-proj/sales/calc_orders_tax")

	fuzzyHits := collectHitKeysSorted(partialStore.SearchCached(SearchRequest{Query: "orddly", Limit: 20}))
	assert.Contains(t, fuzzyHits, "table:corp-proj/sales/orders_daily")

	predHits := collectHitKeysSorted(partialStore.SearchCached(SearchRequest{
		Query:     "orders",
		Predicate: SearchPredicate{Project: TextFilter{MustNot: []string{"none"}}},
		Limit:     20,
	}))
	assert.Contains(t, predHits, "table:corp-proj/sales/orders_daily")
	assert.Contains(t, predHits, "routine:corp-proj/sales/calc_orders_tax")

	// Also assert queryOrdinaryCatalog and queryPredicateCatalog return nil errors directly.
	db2, release2, err := partialStore.disk.acquireDB(false)
	require.NoError(t, err)
	defer release2()

	err = withSearchSnapshot(t.Context(), db2, func(conn *sql.Conn) error {
		var hasTC bool
		for _, q := range []string{"daily", "sales.daily", "corp-proj.sales.daily"} {
			req := SearchRequest{Query: q, Limit: 20}
			parsed := parseSearchQuery(req.Query)
			flt := buildSearchFilter(req, parsed, compiledSearchPredicate{}, "")
			acc := partialStore.newSearchAccumulator(flt, 20)
			require.NoError(t, partialStore.queryOrdinaryCatalog(t.Context(), conn, acc, parsed, flt, 0, 20, now, 24*time.Hour, &hasTC, true))
		}

		reqP := SearchRequest{Query: "orders", Predicate: SearchPredicate{Project: TextFilter{MustNot: []string{"none"}}}, Limit: 20}
		parsedP := parseSearchQuery(reqP.Query)
		predP := compileSearchPredicate(reqP.Predicate)
		fltP := buildSearchFilter(reqP, parsedP, predP, "")
		accP := partialStore.newSearchAccumulator(fltP, 20)
		require.NoError(t, partialStore.queryPredicateCatalog(t.Context(), conn, accP, parsedP, fltP, 0, 20, now, 24*time.Hour, &hasTC, true, true))

		return nil
	})
	require.NoError(t, err)
}

func TestSearchCachedFriendlyNameAllVariantsUnicodeEquivalence(t *testing.T) {
	t.Parallel()

	cacheDir := t.TempDir()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	populate := func(s *Store) {
		s.PutProjects([]ProjectSummary{
			{ID: "proj-alpha", FriendlyName: "Équipe Alpha"},
			{ID: "proj-beta", FriendlyName: "Über Operations"},
		})
		s.PutDatasetList("proj-alpha", []DatasetSummary{
			{Ref: DatasetRef{Project: "proj-alpha", Dataset: "ds_one"}, FriendlyName: "Événements Clients"},
			{Ref: DatasetRef{Project: "proj-alpha", Dataset: "ds_two"}, FriendlyName: "Revenue Ledger DS"},
		})
		s.PutTableList("proj-alpha", "ds_one", []TableSummary{
			{Ref: TableRef{Project: "proj-alpha", Dataset: "ds_one", Table: "t_list_ev"}, FriendlyName: "Événements Mensuels", Type: TableTypeTable},
			{Ref: TableRef{Project: "proj-alpha", Dataset: "ds_one", Table: "t_list_led"}, FriendlyName: "Revenue Ledger", Type: TableTypeTable},
			// Shard group where only 1 shard has friendly name matching query:
			{Ref: TableRef{Project: "proj-alpha", Dataset: "ds_one", Table: "sh_ev_20260101"}, FriendlyName: "Événements Sharded", Type: TableTypeTable},
			{Ref: TableRef{Project: "proj-alpha", Dataset: "ds_one", Table: "sh_ev_20260102"}, FriendlyName: "", Type: TableTypeTable},
			// Shard group where BOTH shards have friendly name matching query:
			{Ref: TableRef{Project: "proj-alpha", Dataset: "ds_one", Table: "sh_both_20260101"}, FriendlyName: "Événements Groupe", Type: TableTypeTable},
			{Ref: TableRef{Project: "proj-alpha", Dataset: "ds_one", Table: "sh_both_20260102"}, FriendlyName: "Événements Groupe", Type: TableTypeTable},
			// Shard group matching BOTH table name AND friendly name (must not emit duplicate table + shard_group):
			{Ref: TableRef{Project: "proj-alpha", Dataset: "ds_one", Table: "sh_overlap_20260101"}, FriendlyName: "Overlap Summary", Type: TableTypeTable},
			{Ref: TableRef{Project: "proj-alpha", Dataset: "ds_one", Table: "sh_overlap_20260102"}, FriendlyName: "", Type: TableTypeTable},
		})
		metaEV := &TableMeta{
			Ref:          TableRef{Project: "proj-alpha", Dataset: "ds_two", Table: "t_meta_ev"},
			Type:         TableTypeTable,
			FriendlyName: "Événements Directs",
			Schema:       []ColumnMeta{{Name: "id", Type: "INT64"}},
		}
		s.PutTable(metaEV)
		if s.disk != nil {
			s.disk.putTable(metaEV, now)
		}
		metaLed := &TableMeta{
			Ref:          TableRef{Project: "proj-alpha", Dataset: "ds_two", Table: "t_meta_led"},
			Type:         TableTypeTable,
			FriendlyName: "General Ledger Meta",
			Schema:       []ColumnMeta{{Name: "id", Type: "INT64"}},
		}
		s.PutTable(metaLed)
		if s.disk != nil {
			s.disk.putTable(metaLed, now)
		}
		s.PutRoutineList("proj-alpha", "ds_one", []ObjectSummary{
			{Name: "fn_Événements", Type: "SCALAR_FUNCTION"},
			{Name: "fn_plain", Type: "SCALAR_FUNCTION"},
		})
		s.PutModelList("proj-alpha", "ds_one", []ObjectSummary{
			{Name: "mdl_Événements", Type: "BOOSTED_TREE_CLASSIFIER"},
			{Name: "mdl_plain", Type: "BOOSTED_TREE_CLASSIFIER"},
		})
	}

	memStore, err := NewStore(&bqconfig.LSPOptions{}, WithClock(func() time.Time { return now }))
	require.NoError(t, err)
	populate(memStore)
	t.Cleanup(func() { _ = memStore.Close() })

	writerStore, err := NewStore(&bqconfig.LSPOptions{
		CacheDir:        cacheDir,
		CacheTTLSeconds: 3600,
	}, WithClock(func() time.Time { return now }))
	require.NoError(t, err)
	populate(writerStore)
	require.NoError(t, writerStore.Close())

	coldStore, err := NewStore(&bqconfig.LSPOptions{
		CacheDir:        cacheDir,
		CacheTTLSeconds: 3600,
	}, WithClock(func() time.Time { return now }))
	require.NoError(t, err)
	t.Cleanup(func() { _ = coldStore.Close() })

	cases := []struct {
		name string
		req  SearchRequest
	}{
		{name: "1-seg ascii friendly", req: SearchRequest{Query: "ledger", Limit: 20}},
		{name: "1-seg unicode friendly", req: SearchRequest{Query: "Événements", Limit: 20}},
		{name: "1-seg flat shards unicode friendly", req: SearchRequest{Query: "Événements", DisableShardCollapse: true, Limit: 20}},
		{name: "1-seg overlap shard name and friendly", req: SearchRequest{Query: "overlap", Limit: 20}},
		{name: "2-seg ds.ledger", req: SearchRequest{Query: "ds_one.ledger", Limit: 20}},
		{name: "2-seg ds.ledger meta", req: SearchRequest{Query: "ds_two.ledger", Limit: 20}},
		{name: "2-seg ds.unicode", req: SearchRequest{Query: "ds_one.Événements", Limit: 20}},
		{name: "2-seg ds.unicode flat", req: SearchRequest{Query: "ds_one.Événements", DisableShardCollapse: true, Limit: 20}},
		{name: "2-seg ds.overlap", req: SearchRequest{Query: "ds_one.overlap", Limit: 20}},
		{name: "2-seg proj.dataset_friendly", req: SearchRequest{Query: "proj-alpha.Événements", Limit: 20}},
		{name: "2-seg proj.dataset_friendly_ascii", req: SearchRequest{Query: "proj-alpha.ledger", Limit: 20}},
		{name: "3-seg proj.ds.ledger", req: SearchRequest{Query: "proj-alpha.ds_one.ledger", Limit: 20}},
		{name: "3-seg proj.ds.ledger meta", req: SearchRequest{Query: "proj-alpha.ds_two.ledger", Limit: 20}},
		{name: "3-seg proj.ds.unicode", req: SearchRequest{Query: "proj-alpha.ds_one.Événements", Limit: 20}},
		{name: "3-seg proj.ds.unicode flat", req: SearchRequest{Query: "proj-alpha.ds_one.Événements", DisableShardCollapse: true, Limit: 20}},
		{name: "3-seg proj.ds.unicode meta", req: SearchRequest{Query: "proj-alpha.ds_two.Événements", Limit: 20}},
		{name: "3-seg proj.ds.overlap", req: SearchRequest{Query: "proj-alpha.ds_one.overlap", Limit: 20}},
		{name: "pred Any Must unicode", req: SearchRequest{Predicate: SearchPredicate{Any: TextFilter{Must: []string{"Événements"}}}, Limit: 20}},
		{name: "pred Any MustNot unicode", req: SearchRequest{Predicate: SearchPredicate{Any: TextFilter{MustNot: []string{"Événements"}}}, Limit: 20}},
		{name: "pred Project Must unicode", req: SearchRequest{Predicate: SearchPredicate{Project: TextFilter{Must: []string{"Über"}}}, Kinds: []SearchObjectKind{SearchKindProject}, Limit: 20}},
		{name: "pred Project MustNot unicode", req: SearchRequest{Predicate: SearchPredicate{Project: TextFilter{MustNot: []string{"Équipe"}}}, Kinds: []SearchObjectKind{SearchKindProject}, Limit: 20}},
		{name: "pred Dataset Must unicode", req: SearchRequest{Predicate: SearchPredicate{Dataset: TextFilter{Must: []string{"Événements"}}}, Kinds: []SearchObjectKind{SearchKindDataset}, Limit: 20}},
		{name: "pred Dataset MustNot unicode", req: SearchRequest{Predicate: SearchPredicate{Dataset: TextFilter{MustNot: []string{"Événements"}}}, Kinds: []SearchObjectKind{SearchKindDataset}, Limit: 20}},
		{name: "pred Leaf MustNot + Query unicode", req: SearchRequest{Query: "Événements", Predicate: SearchPredicate{Leaf: TextFilter{MustNot: []string{"t_list"}}}, Kinds: []SearchObjectKind{SearchKindTable, SearchKindShardGroup}, Limit: 20}},
		{name: "routines MustNot unicode", req: SearchRequest{Predicate: SearchPredicate{Any: TextFilter{MustNot: []string{"Événements"}}}, Kinds: []SearchObjectKind{SearchKindRoutine, SearchKindModel}, Limit: 20}},
		{name: "routines Must unicode", req: SearchRequest{Predicate: SearchPredicate{Any: TextFilter{Must: []string{"Événements"}}}, Kinds: []SearchObjectKind{SearchKindRoutine, SearchKindModel}, Limit: 20}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			memHits := collectHitKeysSorted(memStore.SearchCached(tc.req))
			coldHits := collectHitKeysSorted(coldStore.SearchCached(tc.req))
			assert.Equal(t, memHits, coldHits, "warm memory vs cold SQLite mismatch for %s", tc.name)
		})
	}
}
