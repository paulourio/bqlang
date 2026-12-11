package catalog

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Each test here crosses one bound of the object times code (bqlang AGENTS.md
// › Bounded resources) and keeps a control just under it.

func TestResolveViewTimeNodeBound(t *testing.T) {
	t.Parallel()

	view := tableKey{"p", "d", "v"}
	bases := map[tableKey][]tableKey{view: {{"p", "d", "a"}, {"p", "d", "b"}, {"p", "d", "c"}, {"p", "d", "z"}}}
	own := map[tableKey]int64{{"p", "d", "a"}: 1, {"p", "d", "b"}: 2, {"p", "d", "c"}: 3, {"p", "d", "z"}: 9}
	read := 0
	resolve := func(maxNodes int) int64 {
		read = 0

		return resolveViewTime(view, maxNodes, func(k tableKey) []tableKey { return bases[k] },
			func(k tableKey) int64 { read++; return own[k] })
	}

	assert.Equal(t, int64(9), resolve(4), "control: exactly the cap reads every base")
	assert.Equal(t, 4, read)
	assert.Equal(t, int64(3), resolve(3), "one base past the cap is not read")
	assert.Equal(t, 3, read)
}

// threeViewsOverBase lists base table t and views v1..v3 reading it.
func threeViewsOverBase(t *testing.T, s *Store) {
	t.Helper()

	s.PutTableList("corp-prod", "ds_a", []TableSummary{
		{Ref: viewRef("t"), Type: TableTypeTable, CreationTime: timesOld},
		{Ref: viewRef("v1"), Type: TableTypeView},
		{Ref: viewRef("v2"), Type: TableTypeView},
		{Ref: viewRef("v3"), Type: TableTypeView},
	})
	for _, v := range []string{"v1", "v2", "v3"} {
		putView(s, viewRef(v), "SELECT * FROM `corp-prod.ds_a.t`", time.Time{})
	}
}

func viewBasesAt(t *testing.T, s *Store, ns int64) int {
	t.Helper()

	n := 0
	for _, v := range []string{"v1", "v2", "v3"} {
		if _, base := lineageStatus(t, s, viewRef(v)); base == ns {
			n++
		}
	}

	return n
}

func TestViewRecomputeBounds(t *testing.T) {
	t.Parallel()

	recent := timesNow.Add(-time.Hour)

	t.Run("dependents of one tables.get", func(t *testing.T) {
		t.Parallel()

		for _, tc := range []struct{ limit, want int }{{3, 3}, {2, 2}} {
			logs := &safeLogBuffer{}
			s := timesStore(t, newTimesFake(t), newTimesClock(), timesStoreOpts{cacheDir: t.TempDir(), useIS: true, logs: logs})
			threeViewsOverBase(t, s)
			s.disk.viewLimits.putTableDependents = tc.limit

			s.disk.putTable(&TableMeta{
				Ref: viewRef("t"), Type: TableTypeTable,
				CreationTime: FlexInt64(timesOld.UnixMilli()), LastModifiedTime: FlexInt64(recent.UnixMilli()),
			}, timesNow)

			assert.Equal(t, tc.want, viewBasesAt(t, s, timeNS(recent)), "limit %d", tc.limit)
			assert.Equal(t, tc.limit < 3, strings.Contains(logs.String(), "too many views to recompute"), "limit %d", tc.limit)
		}
	})

	t.Run("views of one refresh", func(t *testing.T) {
		t.Parallel()

		for _, tc := range []struct{ limit, want int }{{3, 3}, {2, 2}} {
			f := newTimesFake(t)
			s := defaultTimesStore(t, f, newTimesClock())
			threeViewsOverBase(t, s)
			s.disk.viewLimits.recomputes = tc.limit
			f.set(func(f *timesFake) {
				f.storage = []timesFakeRow{{ds: "ds_a", tbl: "t", created: timesOld, modified: recent}}
			})

			_, err := s.RefreshObjectTimes(t.Context(), ObjectTimesRequest{})
			require.NoError(t, err)
			assert.Equal(t, tc.want, viewBasesAt(t, s, timeNS(recent)), "limit %d", tc.limit)
		}
	})
}

func TestViewLineageEviction(t *testing.T) {
	t.Parallel()

	for _, views := range []int{2, 3} {
		clock := newTimesClock()
		s := timesStore(t, newTimesFake(t), clock, timesStoreOpts{cacheDir: t.TempDir(), useIS: true})
		s.disk.viewLimits.lineageViews = 2
		for i := range views {
			clock.advance(time.Second)
			putView(s, viewRef(fmt.Sprintf("v%d", i)), "SELECT * FROM `corp-prod.ds_a.t1`", time.Time{})
		}
		s.disk.pruneNow(clock.now())

		db := openRawCacheDB(t, s.opts.CacheDir)
		var states, lineage int
		require.NoError(t, db.QueryRowContext(t.Context(), `SELECT count(*) FROM view_lineage_state`).Scan(&states))
		require.NoError(t, db.QueryRowContext(t.Context(), `SELECT count(*) FROM view_lineage`).Scan(&lineage))
		assert.Equal(t, 2, states, "%d views", views)
		assert.Equal(t, 2, lineage, "%d views: the evicted view's lineage goes too", views)

		var oldest int
		require.NoError(t, db.QueryRowContext(t.Context(), `SELECT count(*) FROM view_lineage_state WHERE view_table_lower = 'v0'`).Scan(&oldest))
		assert.Equal(t, views == 2, oldest == 1, "%d views: the least recently computed view goes first", views)
	}
}

func TestViewsPerRunBound(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ views, perRun int }{{2, 2}, {3, 2}} {
		f := newTimesFake(t)
		defs := map[string]string{}
		listing := []TableSummary{{Ref: viewRef("t1"), Type: TableTypeTable, CreationTime: timesOld}}
		for i := range tc.views {
			name := fmt.Sprintf("v%d", i)
			defs["ds_a."+name] = "SELECT * FROM `corp-prod.ds_a.t1`"
			listing = append(listing, TableSummary{Ref: viewRef(name), Type: TableTypeView, CreationTime: timesOld})
		}
		f.set(func(f *timesFake) { f.viewDefs = defs })
		clock := newTimesClock()
		s := defaultTimesStore(t, f, clock)
		s.objectTimes.maxViewsPerRun = tc.perRun
		s.PutTableList("corp-prod", "ds_a", listing)

		_, err := s.RefreshObjectTimes(t.Context(), ObjectTimesRequest{})
		require.NoError(t, err)
		q := f.queries(viewViews)
		require.Len(t, q, 1)
		assert.Len(t, keysParam(q[0]), min(tc.views, tc.perRun))

		clock.advance(24*time.Hour + time.Second)
		_, err = s.RefreshObjectTimes(t.Context(), ObjectTimesRequest{})
		require.NoError(t, err)
		q = f.queries(viewViews)
		if tc.views <= tc.perRun {
			assert.Len(t, q, 1, "control: every view read in one run")
		} else {
			require.Len(t, q, 2)
			assert.Equal(t, []string{"ds_a.v2"}, keysParam(q[1]), "the next run reads the rest")
		}
	}
}

// Past the changed-tables cap a run recomputes every view with lineage,
// including one whose base changed outside the run.
func TestChangedTablesOverflow(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		limit    int
		overflow bool
	}{{1, false}, {-1, true}} { // -1: any change overflows
		f := newTimesFake(t)
		recent := timesNow.Add(-time.Hour)
		f.set(func(f *timesFake) {
			f.storage = []timesFakeRow{{ds: "ds_a", tbl: "t1", created: timesOld, modified: recent}}
		})
		s := defaultTimesStore(t, f, newTimesClock())
		s.PutTableList("corp-prod", "ds_a", []TableSummary{
			{Ref: viewRef("t1"), Type: TableTypeTable, CreationTime: timesOld},
			{Ref: viewRef("tx"), Type: TableTypeTable, CreationTime: timesOld},
			{Ref: viewRef("vx"), Type: TableTypeView},
		})
		putView(s, viewRef("vx"), "SELECT * FROM `corp-prod.ds_a.tx`", time.Time{})
		_, base := lineageStatus(t, s, viewRef("vx"))
		require.Equal(t, timeNS(timesOld), base)

		// tx changes behind the run's back.
		_, err := openRawCacheDB(t, s.opts.CacheDir).ExecContext(t.Context(),
			`UPDATE table_list_entry_cache SET modified_ns = ? WHERE table_lower = 'tx'`, timeNS(recent))
		require.NoError(t, err)

		s.objectTimes.maxChangedTables = tc.limit
		_, err = s.RefreshObjectTimes(t.Context(), ObjectTimesRequest{})
		require.NoError(t, err)

		_, base = lineageStatus(t, s, viewRef("vx"))
		if tc.overflow {
			assert.Equal(t, timeNS(recent), base, "overflow recomputes every view")
		} else {
			assert.Equal(t, timeNS(timesOld), base, "control: one changed table fits, only its readers are recomputed")
		}
	}
}

func TestViewDefinitionSizeBound(t *testing.T) {
	t.Parallel()

	const head = "SELECT * FROM `corp-prod.ds_a.t1` -- "
	for _, tc := range []struct {
		size   int
		status string
	}{{maxViewDefinitionBytes, lineageStatusOK}, {maxViewDefinitionBytes + 1, lineageStatusUnknown}} {
		f := newTimesFake(t)
		def := head + strings.Repeat("x", tc.size-len(head))
		f.set(func(f *timesFake) { f.viewDefs = map[string]string{"ds_a.v": def} })
		s := defaultTimesStore(t, f, newTimesClock())
		s.PutTableList("corp-prod", "ds_a", []TableSummary{
			{Ref: viewRef("t1"), Type: TableTypeTable, CreationTime: timesOld},
			{Ref: viewRef("v"), Type: TableTypeView, CreationTime: timesOld},
		})

		_, err := s.RefreshObjectTimes(t.Context(), ObjectTimesRequest{})
		require.NoError(t, err)
		assert.Contains(t, f.queries(viewViews)[0].Query, fmt.Sprintf("LENGTH(view_definition) <= %d", maxViewDefinitionBytes))
		status, _ := lineageStatus(t, s, viewRef("v"))
		assert.Equal(t, tc.status, status, "%d bytes", tc.size)
	}
}

func TestHydrateTimesBatchBound(t *testing.T) {
	t.Parallel()

	for _, n := range []int{hydrateTimesBatch, hydrateTimesBatch + 1} {
		s := newTimesTestStore(t, t.TempDir(), timesNow)
		listing := make([]TableSummary, n)
		hits := make([]SearchHit, n)
		for i := range n {
			name := fmt.Sprintf("t%03d", i)
			listing[i] = TableSummary{Ref: TableRef{Project: "p", Dataset: "d", Table: name}, CreationTime: timesOld.Add(time.Duration(i) * time.Minute)}
			hits[i] = SearchHit{Kind: SearchKindTable, Project: "p", Dataset: "d", Name: name}
		}
		s.PutTableList("p", "d", listing)

		db, release, err := s.disk.acquireDB(false)
		require.NoError(t, err)
		hydrateSearchHitTimes(t.Context(), db, hits)
		release()

		for i, h := range hits {
			assert.Equal(t, listing[i].CreationTime, h.CreationTime, "%d hits: hit %d", n, i)
		}
		require.NoError(t, s.Close())
	}
}

func TestViewsDatasetBatchBound(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ datasets, queries int }{{2, 1}, {3, 2}} {
		f := newTimesFake(t)
		defs := map[string]string{}
		var dss []DatasetSummary
		for i := range tc.datasets {
			ds := fmt.Sprintf("dv%d", i)
			defs[ds+".v"] = "SELECT 1"
			dss = append(dss, DatasetSummary{Ref: DatasetRef{Project: "corp-prod", Dataset: ds}, Location: "US"})
		}
		f.set(func(f *timesFake) {
			f.viewDefs = defs
			f.status[viewViews+"_region"] = http.StatusForbidden
		})
		s := defaultTimesStore(t, f, newTimesClock())
		s.objectTimes.viewsDatasetBatch = 2
		s.PutDatasetList("corp-prod", dss)
		for _, ds := range dss {
			s.PutTableList("corp-prod", ds.Ref.Dataset, []TableSummary{{Ref: TableRef{Project: "corp-prod", Dataset: ds.Ref.Dataset, Table: "v"}, Type: TableTypeView}})
		}

		_, err := s.RefreshObjectTimes(t.Context(), ObjectTimesRequest{})
		require.NoError(t, err)
		assert.Len(t, f.queries(viewViews), 1+tc.queries, "%d datasets: the regional query, then the batches", tc.datasets)
	}
}

func TestStoredDatasetTimesCap(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		rows    int
		evicted bool
	}{{3, false}, {4, true}} {
		f := newTimesFake(t)
		f.set(func(f *timesFake) {
			for i := range tc.rows {
				at := timesOld.Add(time.Duration(i) * time.Hour)
				f.schemata = append(f.schemata, timesFakeRow{ds: fmt.Sprintf("ds_%c", 'a'+i), created: at, modified: at})
			}
		})
		logs := &safeLogBuffer{}
		s := timesStore(t, f, newTimesClock(), timesStoreOpts{cacheDir: t.TempDir(), useIS: true, logs: logs})
		s.disk.maxStoredDatasetTimes = 3

		_, err := s.RefreshObjectTimes(t.Context(), ObjectTimesRequest{})
		require.NoError(t, err)

		var n, oldest int
		db := openRawCacheDB(t, s.opts.CacheDir)
		require.NoError(t, db.QueryRowContext(t.Context(), `SELECT count(*) FROM stored_dataset_times`).Scan(&n))
		require.NoError(t, db.QueryRowContext(t.Context(), `SELECT count(*) FROM stored_dataset_times WHERE dataset_lower = 'ds_a'`).Scan(&oldest))
		assert.Equal(t, 3, n, "%d rows", tc.rows)
		assert.Equal(t, !tc.evicted, oldest == 1, "%d rows: the oldest goes first", tc.rows)
		assert.Equal(t, tc.evicted, strings.Contains(logs.String(), "table=stored_dataset_times"), "%d rows", tc.rows)
	}
}
