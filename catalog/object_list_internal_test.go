package catalog

import (
	"bytes"
	"database/sql"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
)

func objectListStore(t *testing.T, opts *bqconfig.LSPOptions, clock *testClock) *Store {
	t.Helper()
	store, err := NewStore(opts, WithClock(clock.Now), WithIndexConfig(IndexConfig{RetentionTTL: 48 * time.Hour}))
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, store.Close()) })

	return store
}

func TestObjectListSearchAfterRestart(t *testing.T) {
	t.Parallel()

	const project = "example.com:Prod"
	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = t.TempDir()
	opts.CacheTTLSeconds = 3600
	clock := &testClock{now: time.Now()}

	// Start with a populated v3 cache, before routine and model lists existed.
	db, err := sql.Open(sqliteDriverName, sqliteCacheDSN(filepath.Join(opts.CacheDir, DiskCacheFilename)))
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `CREATE TABLE project_cache (
		project_lower TEXT PRIMARY KEY, project TEXT NOT NULL, friendly_name TEXT NOT NULL, fetched_at INTEGER NOT NULL);
		PRAGMA user_version = 3`)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `INSERT INTO project_cache VALUES ('legacy', 'Legacy', '', ?)`, clock.Now().UnixNano())
	require.NoError(t, err)
	require.NoError(t, db.Close())

	seed := objectListStore(t, opts, clock)
	seed.PutRoutineList(project, "Ds", []ObjectSummary{{Name: "obsolete"}})
	seed.PutModelList(project, "Ds", []ObjectSummary{{Name: "Run_Score", Type: "PCA"}})
	seed.PutRoutineList(" "+project, "Ds ", []ObjectSummary{
		{Name: " Run_Score ", Type: " PROCEDURE "}, {Name: "RUN_SCORE", Type: "ignored"}, {},
	})
	seed.PutRoutineList("other", "Ds", []ObjectSummary{{Name: "Run_Score"}})
	seed.PutRoutineList(project, "_temp", []ObjectSummary{{Name: "private"}})
	require.NoError(t, seed.Close())

	cold := objectListStore(t, opts, clock)
	req := SearchRequest{Query: "ds.score", Projects: []string{project}}
	want := []SearchHit{
		{Kind: SearchKindRoutine, Project: project, Dataset: "Ds", Name: "Run_Score", RoutineType: "PROCEDURE", Source: SearchSourceDiskCache},
		{Kind: SearchKindModel, Project: project, Dataset: "Ds", Name: "Run_Score", ModelType: "PCA", Source: SearchSourceDiskCache},
	}
	require.Equal(t, want, cold.SearchCached(req).Hits)
	assert.Equal(t, want, cold.SearchCached(SearchRequest{Query: "`example.com:prod.DS.run`"}).Hits)
	assert.Len(t, cold.SearchCached(SearchRequest{Query: "run_score"}).Hits, 3)
	assert.Empty(t, cold.SearchCached(SearchRequest{Query: "obsolete"}).Hits)
	assert.Empty(t, cold.SearchCached(SearchRequest{Query: "private"}).Hits)
	assert.Len(t, cold.SearchCached(SearchRequest{Query: "legacy", Kinds: []SearchObjectKind{SearchKindProject}}).Hits, 1)

	ref := TableRef{Project: project, Dataset: "Ds", Table: "Run_Score"}
	_, ok := cold.GetRoutine(ref)
	assert.False(t, ok, "a listing must not impersonate a routine signature")
	_, ok = cold.GetModel(ref)
	assert.False(t, ok, "a listing must not impersonate model metadata")
	cold.PutRoutine(&RoutineMeta{Ref: ref})
	req.Kinds = []SearchObjectKind{SearchKindRoutine}
	hits := cold.SearchCached(req).Hits
	require.Len(t, hits, 1)
	assert.Equal(t, SearchSourceMemory, hits[0].Source)
	assert.Equal(t, "PROCEDURE", hits[0].RoutineType)

	cold.PutRoutineList(project, "DS", nil)
	require.NoError(t, cold.Close())
	reopened := objectListStore(t, opts, clock)
	req.Kinds = nil
	assert.Equal(t, want[1:], reopened.SearchCached(req).Hits)
}

func TestObjectListRetention(t *testing.T) {
	t.Parallel()

	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = t.TempDir()
	opts.CacheTTLSeconds = 3600
	opts.ProjectCacheTTLSeconds = map[string]int{"extended": 72 * 3600}
	clock := &testClock{now: time.Now()}
	store := objectListStore(t, opts, clock)
	store.PutRoutineList("ordinary", "ds", []ObjectSummary{{Name: "obj"}})
	store.PutModelList("extended", "ds", []ObjectSummary{{Name: "obj"}})
	req := SearchRequest{Query: "obj"}
	clock.Advance(48 * time.Hour)
	require.Len(t, store.SearchCached(req).Hits, 2)
	clock.Advance(time.Nanosecond)
	hits := store.SearchCached(req).Hits
	require.Len(t, hits, 1)
	assert.Equal(t, "extended", hits[0].Project)
	store.PruneExpired()
	assertObjectListCounts(t, store, 1, 0, 1)
	clock.Advance(24 * time.Hour)
	assert.Empty(t, store.SearchCached(req).Hits)
	store.PruneExpired()
	assertObjectListCounts(t, store, 0, 0, 0)
}

func TestObjectListCaps(t *testing.T) {
	t.Parallel()

	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = t.TempDir()
	opts.CacheTTLSeconds = 3600
	clock := &testClock{now: time.Now()}
	store := objectListStore(t, opts, clock)
	store.disk.maxIndexedTables = 2
	store.disk.maxLists = 2
	store.disk.pruneWriteInterval = 1
	atCap := []ObjectSummary{{Name: "one"}, {Name: "two"}}
	overCap := []ObjectSummary{{Name: "one"}, {Name: "ONE"}, {Name: "two"}, {Name: "three"}}
	store.PutRoutineList("p", "ds1", atCap)
	clock.Advance(time.Second)
	store.PutModelList("p", "ds1", overCap)
	assertObjectListCounts(t, store, 2, 2, 2)
	assert.Empty(t, store.SearchCached(SearchRequest{Query: "ds1.three"}).Hits)
	assert.Len(t, store.SearchCached(SearchRequest{Query: "ds1.two"}).Hits, 2)

	clock.Advance(time.Second)
	store.PutRoutineList("p", "ds2", overCap)
	assertObjectListCounts(t, store, 2, 2, 2)
	// RefreshAll drops memory lists so SearchCached verifies cache.db eviction.
	store.RefreshAll()
	hits := store.SearchCached(SearchRequest{Query: "ds1."}).Hits
	require.Len(t, hits, 2)
	assert.Equal(t, SearchKindModel, hits[0].Kind)
	assert.Empty(t, store.SearchCached(SearchRequest{Query: "ds2.three"}).Hits)
	clock.Advance(time.Second)
	store.PutModelList("p", "ds2", atCap)
	assertObjectListCounts(t, store, 2, 2, 2)
	store.RefreshAll()
	assert.Empty(t, store.SearchCached(SearchRequest{Query: "ds1."}).Hits)
	assert.Len(t, store.SearchCached(SearchRequest{Query: "ds2."}).Hits, 4)
}

func assertObjectListCounts(t *testing.T, store *Store, parents, routines, models int) {
	t.Helper()
	db, release, err := store.disk.acquireDB(false)
	require.NoError(t, err)
	defer release()
	var p, r, m int
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT
		(SELECT COUNT(*) FROM object_list_cache),
		(SELECT COUNT(*) FROM routine_list_entry_cache),
		(SELECT COUNT(*) FROM model_list_entry_cache)`).Scan(&p, &r, &m))
	assert.Equal(t, []int{parents, routines, models}, []int{p, r, m})
}

func TestObjectListByteCap(t *testing.T) {
	t.Parallel()

	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = t.TempDir()
	opts.CacheTTLSeconds = 3600
	clock := &testClock{now: time.Now()}
	store := objectListStore(t, opts, clock)
	modelList := make([]ObjectSummary, 200)
	for i := range modelList {
		modelList[i] = ObjectSummary{Name: fmt.Sprintf("model_%03d_%s", i, strings.Repeat("x", 800))}
	}
	store.PutModelList("p", "ds", modelList)
	clock.Advance(time.Second)
	store.PutRoutineList("p", "ds", []ObjectSummary{{Name: "routine"}})
	db, release, err := store.disk.acquireDB(false)
	require.NoError(t, err)
	defer release()
	_, err = db.ExecContext(t.Context(), `INSERT INTO table_cache
		(project_lower, dataset_lower, table_lower, project, dataset, table_name, payload, fetched_at)
		VALUES ('p','ds','heavy','p','ds','heavy',zeroblob(1048576),?)`, clock.Now().UnixNano())
	require.NoError(t, err)
	used, err := queryDiskCacheUsedBytes(t.Context(), db)
	require.NoError(t, err)
	store.disk.maxBytes = used
	assert.False(t, store.disk.enforceByteCap(t.Context(), db), "at the cap all rows survive")
	store.disk.maxBytes--
	require.True(t, store.disk.enforceByteCap(t.Context(), db))
	var heavy, parents int
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT (SELECT COUNT(*) FROM table_cache),
		(SELECT COUNT(*) FROM object_list_cache)`).Scan(&heavy, &parents))
	assert.Zero(t, heavy)
	assert.Equal(t, 2, parents, "heavy blobs are evicted before either listing")

	used, err = queryDiskCacheUsedBytes(t.Context(), db)
	require.NoError(t, err)
	store.disk.maxBytes = used - 1
	require.True(t, store.disk.enforceByteCap(t.Context(), db))
	var routines, models int
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT (SELECT COUNT(*) FROM routine_list_entry_cache),
		(SELECT COUNT(*) FROM model_list_entry_cache)`).Scan(&routines, &models))
	assert.Equal(t, 1, routines)
	assert.Zero(t, models, "byte eviction removes the oldest listing and all its entries")
}

func TestObjectListMemoryOnly(t *testing.T) {
	t.Parallel()

	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = t.TempDir()
	opts.CacheTTLSeconds = 0
	store := objectListStore(t, opts, &testClock{now: time.Now()})
	store.PutModelList("p", "ds", []ObjectSummary{{Name: "obj"}})
	req := SearchRequest{Query: "obj"}
	hits := store.SearchCached(req).Hits
	require.Len(t, hits, 1)
	assert.Equal(t, SearchSourceMemory, hits[0].Source)
	store.PutModelList("p", "ds", nil)
	assert.Empty(t, store.SearchCached(req).Hits)
	assert.NoFileExists(t, filepath.Join(opts.CacheDir, DiskCacheFilename))
}

func TestObjectListReplacementIsAtomic(t *testing.T) {
	t.Parallel()

	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = t.TempDir()
	opts.CacheTTLSeconds = 3600
	clock := &testClock{now: time.Now()}
	writer := objectListStore(t, opts, clock)
	reader := objectListStore(t, opts, clock)
	writer.PutRoutineList("p", "ds", []ObjectSummary{{Name: "original"}})

	// Force the final insert to fail after the first batch has been written.
	db, release, err := writer.disk.acquireDB(false)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `CREATE TRIGGER fail_test_entry BEFORE INSERT ON routine_list_entry_cache
		WHEN NEW.name = 'rejected' BEGIN SELECT RAISE(ABORT, 'test insert failure'); END`)
	release()
	require.NoError(t, err)
	batch := make([]ObjectSummary, maxMultiRowInsertBatch+1)
	for i := range batch {
		batch[i].Name = fmt.Sprintf("entry_%03d", i)
	}
	batch[len(batch)-1].Name = "rejected"
	writer.PutRoutineList("p", "ds", batch)
	req := SearchRequest{Query: "p.ds.", Kinds: []SearchObjectKind{SearchKindRoutine}, Limit: len(batch) + 1}
	hits := reader.SearchCached(req).Hits
	require.Len(t, hits, 1)
	assert.Equal(t, "original", hits[0].Name)

	batch[len(batch)-1].Name = "entry_retry"
	writer.PutRoutineList("p", "ds", batch)
	assert.Len(t, reader.SearchCached(req).Hits, len(batch))
	assertObjectListCounts(t, reader, 1, len(batch), 0)

	// Either writer can win. Each read must see a complete generation.
	writer2 := objectListStore(t, opts, clock)
	req.Query = "p.ds.entry"
	single := []ObjectSummary{{Name: "single_entry"}}
	var wg sync.WaitGroup
	wg.Go(func() {
		for range 8 {
			writer.PutRoutineList("p", "ds", batch)
		}
	})
	wg.Go(func() {
		for range 8 {
			writer2.PutRoutineList("p", "ds", single)
		}
	})
	for range 10 {
		hits = reader.SearchCached(req).Hits
		if len(hits) == 1 {
			assert.Equal(t, "single_entry", hits[0].Name)
		} else {
			assert.Len(t, hits, len(batch))
		}
	}
	wg.Wait()
}

func TestObjectListFiltersBeforeCandidateLimit(t *testing.T) {
	t.Parallel()

	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = t.TempDir()
	opts.CacheTTLSeconds = 3600
	opts.ProjectCacheTTLSeconds = map[string]int{"extended": 72 * 3600}
	clock := &testClock{now: time.Now()}
	store := objectListStore(t, opts, clock)
	many := make([]ObjectSummary, 300)
	for i := range many {
		many[i].Name = fmt.Sprintf("obj_%03d", i)
	}
	store.PutModelList("ordinary", "ds", many)
	store.PutModelList("extended", "ds", []ObjectSummary{{Name: "obj_z"}})

	projects := []string{"extended"}
	for i := range maxSQLProjectInFilter {
		projects = append(projects, fmt.Sprintf("other_%d", i))
	}
	req := SearchRequest{Query: "obj_", Kinds: []SearchObjectKind{SearchKindModel}, Projects: projects, Limit: 1}
	hits := store.SearchCached(req).Hits
	require.Len(t, hits, 1)
	assert.Equal(t, "extended", hits[0].Project)

	clock.Advance(48*time.Hour + time.Nanosecond)
	req.Projects = nil
	hits = store.SearchCached(req).Hits
	require.Len(t, hits, 1)
	assert.Equal(t, "extended", hits[0].Project)
}

func TestObjectListMemoryCaps(t *testing.T) {
	t.Parallel()

	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = ""
	store := objectListStore(t, opts, &testClock{now: time.Now()})
	// Fill the entry budget with complete lists, each under maxIndexedObjectListEntries.
	items := make([]ObjectSummary, maxIndexedObjectListEntries)
	for i := range items {
		items[i].Name = fmt.Sprintf("object_%d", i)
	}
	const fullLists = maxMemTables / maxIndexedObjectListEntries // 16 * 1000 = 16000
	for i := range fullLists {
		store.PutModelList("p", fmt.Sprintf("ds_full_%d", i), items)
	}
	rem := maxMemTables - fullLists*maxIndexedObjectListEntries
	if rem > 0 {
		store.PutRoutineList("p", "rem", items[:rem])
	}
	hits := func(dataset string) []SearchHit {
		return store.SearchCached(SearchRequest{Query: dataset + "." + items[len(items)-1].Name}).Hits
	}
	assert.Len(t, hits("ds_full_0"), 1)
	assert.Len(t, hits("ds_full_1"), 1)
	store.PutModelList("p", "new", items[:1])
	assert.Empty(t, hits("ds_full_0"))
	assert.Len(t, hits("ds_full_1"), 1)

	// Many small lists reach the parent bound before the entry budget.
	store.RefreshAll()
	for i := range maxListCacheEntries {
		store.PutModelList("p", fmt.Sprintf("ds_%d", i), items[:1])
	}
	req := SearchRequest{Query: "ds_0.object_0"}
	assert.Len(t, store.SearchCached(req).Hits, 1)
	store.PutRoutineList("p", "another", items[:1])
	assert.Empty(t, store.SearchCached(req).Hits)
	req.Query = "ds_1.object_0"
	assert.Len(t, store.SearchCached(req).Hits, 1)
}

func TestObjectListMemoryDurabilityAndDegradedDisk(t *testing.T) {
	t.Parallel()

	clock := &testClock{now: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)}

	t.Run("warm_hits_come_from_memory_and_heal_vpc", func(t *testing.T) {
		t.Parallel()

		opts := bqconfig.DefaultLSPOptions()
		opts.CacheDir = t.TempDir()
		opts.CacheTTLSeconds = 3600
		store := objectListStore(t, opts, clock)

		store.disk.markVPCBlocked("vpc_proj", "vpc", clock.Now())
		require.True(t, store.disk.isVPCBlocked("vpc_proj", clock.Now()))

		store.PutRoutineList("vpc_proj", "ds", []ObjectSummary{{Name: "score_fn", Type: " procedure "}})
		store.PutModelList("vpc_proj", "ds", []ObjectSummary{{Name: "churn_mod", Type: " pca "}})

		assert.False(t, store.disk.isVPCBlocked("vpc_proj", clock.Now()), "PutRoutineList must heal vpc_blocked tombstone")

		hits := store.SearchCached(SearchRequest{Query: "ds.score_fn"}).Hits
		require.Len(t, hits, 1)
		assert.Equal(t, SearchSourceMemory, hits[0].Source)
		assert.Equal(t, "PROCEDURE", hits[0].RoutineType)

		modelHits := store.SearchCached(SearchRequest{Query: "ds.churn_mod"}).Hits
		require.Len(t, modelHits, 1)
		assert.Equal(t, SearchSourceMemory, modelHits[0].Source)
		assert.Equal(t, "PCA", modelHits[0].ModelType)
	})

	t.Run("degraded_cache_dir_preserves_memory_listings", func(t *testing.T) {
		t.Parallel()

		blocker := filepath.Join(t.TempDir(), "not-a-dir")
		require.NoError(t, os.WriteFile(blocker, []byte("x"), 0o600))

		opts := bqconfig.DefaultLSPOptions()
		opts.CacheDir = blocker
		opts.CacheTTLSeconds = 3600
		store := objectListStore(t, opts, clock)

		store.PutRoutineList("p", "ds", []ObjectSummary{{Name: "degraded_routine", Type: "scalar_function"}})
		store.PutModelList("p", "ds", []ObjectSummary{{Name: "degraded_model", Type: "linear_reg"}})

		rHits := store.SearchCached(SearchRequest{Query: "degraded_routine"}).Hits
		require.Len(t, rHits, 1)
		assert.Equal(t, SearchSourceMemory, rHits[0].Source)
		assert.Equal(t, "SCALAR_FUNCTION", rHits[0].RoutineType)

		mHits := store.SearchCached(SearchRequest{Query: "degraded_model"}).Hits
		require.Len(t, mHits, 1)
		assert.Equal(t, SearchSourceMemory, mHits[0].Source)
		assert.Equal(t, "LINEAR_REG", mHits[0].ModelType)
	})
}

func TestObjectListPerProjectRetentionWithZeroBaseTTL(t *testing.T) {
	t.Parallel()

	clock := &testClock{now: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)}
	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = t.TempDir()
	opts.CacheTTLSeconds = 0
	opts.ProjectCacheTTLSeconds = map[string]int{"curated": 3600}

	seed := objectListStore(t, opts, clock)
	seed.PutRoutineList("curated", "ds", []ObjectSummary{{Name: "curated_proc"}})
	seed.PutModelList("curated", "ds", []ObjectSummary{{Name: "curated_model"}})
	require.NoError(t, seed.Close())

	cold := objectListStore(t, opts, clock)
	clock.Advance(3600*time.Second + time.Minute)
	hits := cold.SearchCached(SearchRequest{Query: "curated_"}).Hits
	require.Len(t, hits, 2, "48h index RetentionTTL must apply when CacheTTLSeconds == 0 and ProjectCacheTTLSeconds is set")
	for _, h := range hits {
		assert.Equal(t, SearchSourceDiskCache, h.Source)
	}

	clock.Advance(48 * time.Hour)
	assert.Empty(t, cold.SearchCached(SearchRequest{Query: "curated_"}).Hits)
	cold.PruneExpired()
	assertObjectListCounts(t, cold, 0, 0, 0)
}

func TestProjectRetentionPredicateOptOutAndOverrides(t *testing.T) {
	t.Parallel()

	now := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	db, err := sql.Open(sqliteDriverName, ":memory:")
	require.NoError(t, err)
	defer func() { _ = db.Close() }()

	_, err = db.ExecContext(t.Context(), `
		CREATE TABLE object_list_cache (
			id INTEGER PRIMARY KEY,
			project_lower TEXT NOT NULL,
			fetched_at INTEGER NOT NULL
		);
		INSERT INTO object_list_cache (id, project_lower, fetched_at) VALUES
			(1, 'ordinary', ?),
			(2, 'extended', ?),
			(3, 'optout', ?);`,
		now.Add(-2*time.Hour).UnixNano(),
		now.Add(-60*time.Hour).UnixNano(),
		now.UnixNano(),
	)
	require.NoError(t, err)

	queryMatching := func(pol cacheTTLPolicy, indexTTL time.Duration) []string {
		retention := max(pol.maxTTL(), indexTTL)
		oldestCutoff := now.Add(-retention).UnixNano()
		pred, args := pol.projectRetentionPredicate("p.", now, indexTTL, oldestCutoff)
		rows, qErr := db.QueryContext(t.Context(), `SELECT p.project_lower FROM object_list_cache p WHERE `+pred+` ORDER BY p.id`, args...)
		require.NoError(t, qErr)
		defer func() { _ = rows.Close() }()

		var got []string
		for rows.Next() {
			var proj string
			require.NoError(t, rows.Scan(&proj))
			got = append(got, proj)
		}
		require.NoError(t, rows.Err())
		return got
	}

	// Base TTL 1h, index TTL 48h, optout=0 must be excluded (not fall back via COALESCE),
	// extended=72h must survive at 60h, ordinary must survive at 2h (< 48h).
	polWithBase := cacheTTLPolicy{
		baseTTL: time.Hour,
		projectTTLs: map[string]time.Duration{
			"extended": 72 * time.Hour,
			"optout":   0,
		},
	}
	assert.Equal(t, []string{"ordinary", "extended"}, queryMatching(polWithBase, 48*time.Hour))

	// Base TTL 0: only positive overrides survive; ordinary and optout are excluded.
	polZeroBase := cacheTTLPolicy{
		baseTTL: 0,
		projectTTLs: map[string]time.Duration{
			"extended": 72 * time.Hour,
			"optout":   0,
		},
	}
	assert.Equal(t, []string{"extended"}, queryMatching(polZeroBase, 48*time.Hour))
}

func TestObjectListGreekFinalSigmaParity(t *testing.T) {
	t.Parallel()

	clock := &testClock{now: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)}

	memOpts := bqconfig.DefaultLSPOptions()
	memOpts.CacheDir = ""
	memStore := objectListStore(t, memOpts, clock)

	diskOpts := bqconfig.DefaultLSPOptions()
	diskOpts.CacheDir = t.TempDir()
	diskOpts.CacheTTLSeconds = 3600
	seedStore := objectListStore(t, diskOpts, clock)

	for _, s := range []*Store{memStore, seedStore} {
		s.PutRoutineList("p", "φως", []ObjectSummary{{Name: "r_lower"}})
		s.PutRoutineList("p", "ΦΩΣ", []ObjectSummary{{Name: "r_upper"}})
		s.PutRoutineList("p", "ds", []ObjectSummary{{Name: "r_old"}})
		s.PutRoutineList("p", "DS", []ObjectSummary{{Name: "r_new"}})
	}
	require.NoError(t, seedStore.Close())
	coldStore := objectListStore(t, diskOpts, clock)

	req := SearchRequest{Query: "r_", Kinds: []SearchObjectKind{SearchKindRoutine}, Limit: 10}
	memHits := memStore.SearchCached(req).Hits
	diskHits := coldStore.SearchCached(req).Hits

	namesOf := func(hits []SearchHit) []string {
		out := make([]string, len(hits))
		for i, h := range hits {
			out[i] = h.Dataset + ":" + h.Name
		}
		return out
	}

	assert.Equal(t, []string{"φως:r_lower", "DS:r_new", "ΦΩΣ:r_upper"}, namesOf(memHits))
	assert.Equal(t, namesOf(memHits), namesOf(diskHits), "memory and SQLite must share identical strings.ToLower replacement semantics")
}

func TestObjectListTempDatasetHygiene(t *testing.T) {
	t.Parallel()

	clock := &testClock{now: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)}
	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = t.TempDir()
	opts.CacheTTLSeconds = 3600

	store := objectListStore(t, opts, clock)
	store.PutRoutineList("p", "prod_ds", []ObjectSummary{{Name: "prod_proc"}})

	db, release, err := store.disk.acquireDB(false)
	require.NoError(t, err)
	nowNS := clock.Now().UnixNano()
	_, err = db.ExecContext(t.Context(), `
		INSERT INTO object_list_cache (id, kind, project_lower, dataset_lower, project, dataset, fetched_at)
		VALUES (901, 'routine', 'p', '_temp_ds', 'p', '_temp_ds', ?),
		       (902, 'model',   'p', '_temp_ds', 'p', '_temp_ds', ?);
		INSERT INTO routine_list_entry_cache (list_id, name_lower, name, object_type)
		VALUES (901, 'temp_obj_r', 'temp_obj_r', 'PROCEDURE');
		INSERT INTO model_list_entry_cache (list_id, name_lower, name, object_type)
		VALUES (902, 'temp_obj_m', 'temp_obj_m', 'PCA');`,
		nowNS, nowNS,
	)
	release()
	require.NoError(t, err)

	assert.Empty(t, store.SearchCached(SearchRequest{Query: "temp_obj"}).Hits)
	assert.Empty(t, store.SearchCached(SearchRequest{Query: "_temp_ds."}).Hits)

	store.PruneExpired()
	assertObjectListCounts(t, store, 1, 1, 0)
	require.Len(t, store.SearchCached(SearchRequest{Query: "prod_proc"}).Hits, 1)
}

func TestObjectListPriorityProjectsNotStarved(t *testing.T) {
	t.Parallel()

	clock := &testClock{now: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)}
	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = t.TempDir()
	opts.CacheTTLSeconds = 3600

	seed := objectListStore(t, opts, clock)
	many := make([]ObjectSummary, 300)
	for i := range many {
		many[i] = ObjectSummary{Name: fmt.Sprintf("r_%03d", i)}
	}
	seed.PutRoutineList("aaa-other", "ds", many)
	seed.PutRoutineList("zzz-prio", "ds", []ObjectSummary{{Name: "r_zzz"}})
	require.NoError(t, seed.Close())

	cold := objectListStore(t, opts, clock)
	hits := cold.SearchCached(SearchRequest{
		Query:            "r_",
		Kinds:            []SearchObjectKind{SearchKindRoutine},
		PriorityProjects: []string{"zzz-prio"},
		Limit:            5,
	}).Hits
	require.Len(t, hits, 5)
	assert.Equal(t, "zzz-prio", hits[0].Project)
	assert.Equal(t, "r_zzz", hits[0].Name)
}

func TestObjectListBoundsAndNormalization(t *testing.T) {
	t.Parallel()

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))
	clock := &testClock{now: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)}
	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = t.TempDir()
	opts.CacheTTLSeconds = 3600

	store, err := NewStore(opts, WithClock(clock.Now), WithLogger(logger), WithIndexConfig(IndexConfig{RetentionTTL: 48 * time.Hour}))
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, store.Close()) })

	tooLongName := strings.Repeat("a", maxObjectSummaryNameBytes+1)
	exactMaxName := strings.Repeat("b", maxObjectSummaryNameBytes)
	longType := "  scalar_function_" + strings.Repeat("x", maxObjectSummaryTypeBytes)
	utf8Type := strings.Repeat("é", 70) // 140 bytes; clamps cleanly <= 128

	store.PutRoutineList("p", "ds_caps", []ObjectSummary{
		{Name: tooLongName, Type: "PROCEDURE"},
		{Name: exactMaxName, Type: longType},
		{Name: "utf8_type_proc", Type: utf8Type},
	})

	logText := logBuf.String()
	assert.Contains(t, logText, "entries=3")
	assert.Contains(t, logText, fmt.Sprintf("max_indexed=%d", maxIndexedObjectListEntries))

	assert.Empty(t, store.SearchCached(SearchRequest{Query: "ds_caps." + tooLongName[:32]}).Hits)

	maxHits := store.SearchCached(SearchRequest{Query: "ds_caps." + exactMaxName[:32]}).Hits
	require.Len(t, maxHits, 1)
	assert.Equal(t, exactMaxName, maxHits[0].Name)
	assert.Len(t, maxHits[0].RoutineType, maxObjectSummaryTypeBytes)
	assert.True(t, strings.HasPrefix(maxHits[0].RoutineType, "SCALAR_FUNCTION_"))

	utf8Hits := store.SearchCached(SearchRequest{Query: "ds_caps.utf8_type_proc"}).Hits
	require.Len(t, utf8Hits, 1)
	assert.LessOrEqual(t, len(utf8Hits[0].RoutineType), maxObjectSummaryTypeBytes)
	assert.True(t, utf8.ValidString(utf8Hits[0].RoutineType))

	// Control at maxIndexedObjectListEntries vs overflow at maxIndexedObjectListEntries + 5.
	atCap := make([]ObjectSummary, maxIndexedObjectListEntries)
	for i := range atCap {
		atCap[i] = ObjectSummary{Name: fmt.Sprintf("item_%04d", i)}
	}
	store.PutModelList("p", "ds_exact", atCap)
	assertObjectListCounts(t, store, 2, 2, maxIndexedObjectListEntries)

	overCap := make([]ObjectSummary, maxIndexedObjectListEntries+5)
	for i := range overCap {
		overCap[i] = ObjectSummary{Name: fmt.Sprintf("over_%04d", i)}
	}
	store.PutModelList("p", "ds_over", overCap)
	assertObjectListCounts(t, store, 3, 2, 2*maxIndexedObjectListEntries)
}

func TestSchemaV4TableCacheShardBackfill(t *testing.T) {
	t.Parallel()

	nowNS := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC).UnixNano()

	runMigrationCase := func(t *testing.T, initialUserVersion int) {
		t.Helper()

		opts := bqconfig.DefaultLSPOptions()
		opts.CacheDir = t.TempDir()
		opts.CacheTTLSeconds = 3600

		dbPath := filepath.Join(opts.CacheDir, DiskCacheFilename)
		db, err := sql.Open(sqliteDriverName, sqliteCacheDSN(dbPath))
		require.NoError(t, err)
		_, err = db.ExecContext(t.Context(), fmt.Sprintf(`
			CREATE TABLE table_cache (
				project_lower TEXT NOT NULL,
				dataset_lower TEXT NOT NULL,
				table_lower   TEXT NOT NULL,
				project       TEXT NOT NULL,
				dataset       TEXT NOT NULL,
				table_name    TEXT NOT NULL,
				table_type    TEXT NOT NULL DEFAULT '',
				friendly_name TEXT NOT NULL DEFAULT '',
				payload       BLOB NOT NULL,
				fetched_at    INTEGER NOT NULL,
				PRIMARY KEY (project_lower, dataset_lower, table_lower)
			);
			INSERT INTO table_cache (project_lower, dataset_lower, table_lower, project, dataset, table_name, table_type, friendly_name, payload, fetched_at)
			VALUES
				('p', 'ds', 'events_20260501',  'p', 'ds', 'Events_20260501',  'TABLE', '', X'7b7d', %d),
				('p', 'ds', 'events_120260501', 'p', 'ds', 'events_120260501', 'TABLE', '', X'7b7d', %d),
				('p', 'ds', 'view_20260501',    'p', 'ds', 'view_20260501',    'VIEW',  '', X'7b7d', %d),
				('p', 'ds', 'plain_tbl',        'p', 'ds', 'plain_tbl',        'TABLE', '', X'7b7d', %d);
			PRAGMA user_version = %d;`, nowNS, nowNS, nowNS, nowNS, initialUserVersion))
		require.NoError(t, err)
		require.NoError(t, db.Close())

		store := objectListStore(t, opts, &testClock{now: time.Unix(0, nowNS)})
		migratedDB, release, err := store.disk.acquireDB(false)
		require.NoError(t, err)
		defer release()

		var ver int
		require.NoError(t, migratedDB.QueryRowContext(t.Context(), `PRAGMA user_version`).Scan(&ver))
		assert.Equal(t, catalogIndexSchemaVersion, ver)

		hasCol, err := tableHasColumn(t.Context(), migratedDB, "table_cache", "shard_base_lower")
		require.NoError(t, err)
		assert.True(t, hasCol)

		var hasIdx int
		require.NoError(t, migratedDB.QueryRowContext(t.Context(),
			`SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = 'idx_table_cache_shard'`).Scan(&hasIdx))
		assert.Equal(t, 1, hasIdx)

		checkShard := func(tblLower, want string) {
			var got string
			require.NoError(t, migratedDB.QueryRowContext(t.Context(),
				`SELECT shard_base_lower FROM table_cache WHERE table_lower = ?`, tblLower).Scan(&got))
			assert.Equal(t, want, got, tblLower)
		}
		checkShard("events_20260501", "events_")
		checkShard("events_120260501", "")
		checkShard("view_20260501", "")
		checkShard("plain_tbl", "")
	}

	t.Run("from_v3", func(t *testing.T) {
		t.Parallel()
		runMigrationCase(t, catalogIndexV3SchemaVersion)
	})

	t.Run("from_v4_missing_column", func(t *testing.T) {
		t.Parallel()
		runMigrationCase(t, catalogIndexSchemaVersion)
	})
}

// TestQueryDiskObjectListAllocsPerRun runs serially because testing.AllocsPerRun
// panics when called concurrently with parallel tests.
func TestQueryDiskObjectListAllocsPerRun(t *testing.T) {
	clock := &testClock{now: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)}
	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = t.TempDir()
	opts.CacheTTLSeconds = 3600

	store := objectListStore(t, opts, clock)
	const totalRows = 100
	entries := make([]ObjectSummary, totalRows)
	for i := range entries {
		entries[i] = ObjectSummary{Name: fmt.Sprintf("alloc_proc_%03d", i), Type: "PROCEDURE"}
	}
	store.PutRoutineList("p", "ds", entries)

	db, release, err := store.disk.acquireDB(false)
	require.NoError(t, err)
	defer release()

	conn, err := db.Conn(t.Context())
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	now := clock.Now()
	indexTTL := store.disk.effectiveRetentionTTL()
	cutoff := now.Add(-max(store.disk.policy.maxTTL(), indexTTL)).UnixNano()
	parsed := parseSearchQuery("alloc_proc_")
	filter := buildSearchFilter(SearchRequest{Query: "alloc_proc_", Kinds: []SearchObjectKind{SearchKindRoutine}, Limit: 5}, parsed, compiledSearchPredicate{collapseShards: true}, "")

	measure := func(limit int) float64 {
		return testing.AllocsPerRun(20, func() {
			acc := store.newSearchAccumulator(filter, 5)
			require.NoError(t, store.queryDiskObjectList(t.Context(), conn, acc, parsed, SearchKindRoutine, cutoff, limit, now, indexTTL))
		})
	}

	allocs1 := measure(1)
	allocs100 := measure(totalRows)
	marginalPerRow := (allocs100 - allocs1) / float64(totalRows-1)
	t.Logf("queryDiskObjectList allocs: limit=1 -> %.1f, limit=%d -> %.1f, marginal/row=%.2f", allocs1, totalRows, allocs100, marginalPerRow)
	assert.LessOrEqual(t, marginalPerRow, 6.0, "hoisted Scan vars should avoid extra per-row variable escapes")
}
