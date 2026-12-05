package catalog

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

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
	hits := store.SearchCached(SearchRequest{Query: "ds1."}).Hits
	require.Len(t, hits, 2)
	assert.Equal(t, SearchKindModel, hits[0].Kind)
	assert.Empty(t, store.SearchCached(SearchRequest{Query: "ds2.three"}).Hits)
	clock.Advance(time.Second)
	store.PutModelList("p", "ds2", atCap)
	assertObjectListCounts(t, store, 2, 2, 2)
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
	store.PutModelList("p", "ds", []ObjectSummary{{Name: "model", Type: strings.Repeat("x", 128<<10)}})
	clock.Advance(time.Second)
	store.PutRoutineList("p", "ds", []ObjectSummary{{Name: "routine"}})
	db, release, err := store.disk.acquireDB(false)
	require.NoError(t, err)
	defer release()
	_, err = db.ExecContext(t.Context(), `INSERT INTO table_cache
		(project_lower, dataset_lower, table_lower, project, dataset, table_name, payload, fetched_at)
		VALUES ('p','ds','heavy','p','ds','heavy',zeroblob(262144),?)`, clock.Now().UnixNano())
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
			reader.PutRoutineList("p", "ds", single)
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
	// Fill the entry budget with two complete lists, each under the dataset cap.
	items := make([]ObjectSummary, maxMemTables/2)
	for i := range items {
		items[i].Name = fmt.Sprintf("object_%d", i)
	}
	store.PutModelList("p", "old", items)
	store.PutRoutineList("p", "next", items)
	hits := func(dataset string) []SearchHit {
		return store.SearchCached(SearchRequest{Query: dataset + "." + items[len(items)-1].Name}).Hits
	}
	assert.Len(t, hits("old"), 1)
	assert.Len(t, hits("next"), 1)
	store.PutModelList("p", "new", items[:1])
	assert.Empty(t, hits("old"))
	assert.Len(t, hits("next"), 1)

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
