package catalog

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func viewMeta(ref TableRef, query string, own time.Time) *TableMeta {
	m := &TableMeta{Ref: ref, Type: TableTypeView, View: &ViewDefinition{Query: query}}
	if !own.IsZero() {
		m.LastModifiedTime = FlexInt64(own.UnixMilli())
	}

	return m
}

// putView caches a tables.get answer for a view, in memory and in cache.db.
func putView(s *Store, ref TableRef, query string, own time.Time) {
	m := viewMeta(ref, query, own)
	s.PutTable(m)
	s.disk.putTable(m, s.now())
}

func viewRef(name string) TableRef {
	return TableRef{Project: "corp-prod", Dataset: "ds_a", Table: name}
}

func lineageStatus(t *testing.T, s *Store, ref TableRef) (status string, base int64) {
	t.Helper()

	db := openRawCacheDB(t, s.opts.CacheDir)
	err := db.QueryRowContext(t.Context(), `SELECT status, base_modified_ns FROM view_lineage_state
		  WHERE view_project_lower = ? AND view_dataset_lower = ? AND view_table_lower = ?`,
		strings.ToLower(ref.Project), strings.ToLower(ref.Dataset), strings.ToLower(ref.Table)).Scan(&status, &base)
	require.NoError(t, err)

	return status, base
}

// windowHasView reports whether a windowed search finds the view v.
func windowHasView(s *Store, w TimeWindow) (SearchHit, bool) {
	hits := s.SearchCached(SearchRequest{Predicate: SearchPredicate{Leaf: TextFilter{Must: []string{"v"}}, Window: w}, Limit: 20}).Hits

	return findHit(hits, SearchKindTable, "v")
}

func TestViewTimeFromBaseTables(t *testing.T) {
	t.Parallel()

	f := newTimesFake(t)
	clock := newTimesClock()
	s := defaultTimesStore(t, f, clock)

	vOwn := timesNow.Add(-10 * time.Hour)
	t2Time := timesNow.Add(-time.Hour)
	s.PutTableList("corp-prod", "ds_a", []TableSummary{
		{Ref: viewRef("t1"), Type: TableTypeTable},
		{Ref: viewRef("t2"), Type: TableTypeTable},
		{Ref: viewRef("v"), Type: TableTypeView},
	})
	putView(s, viewRef("v"), "SELECT * FROM `corp-prod.ds_a.t1` JOIN `corp-prod.ds_a.t2` USING (id)", vOwn)

	f.set(func(f *timesFake) { f.copyRows = []copyFakeRow{{viewRef("t2"), t2Time}} })
	_, err := s.RefreshObjectTimes(t.Context(), copyRequest())
	require.NoError(t, err)

	status, base := lineageStatus(t, s, viewRef("v"))
	assert.Equal(t, lineageStatusOK, status)
	assert.Equal(t, timeNS(t2Time), base)

	h, ok := windowHasView(s, TimeWindow{Since: t2Time.Add(-time.Minute), Until: t2Time.Add(time.Minute)})
	require.True(t, ok, "the view passes on its base table's time")
	assert.Equal(t, t2Time.Truncate(time.Millisecond), h.ModifiedTime)

	_, ok = windowHasView(s, TimeWindow{Since: vOwn.Add(-time.Minute), Until: vOwn.Add(time.Minute)})
	assert.False(t, ok, "control: the view's own older time alone does not pass a window that ends before t2's time")
}

func TestViewWithoutBaseTimesKeepsOwnTime(t *testing.T) {
	t.Parallel()

	s := defaultTimesStore(t, newTimesFake(t), newTimesClock())
	vOwn := timesNow.Add(-10 * time.Hour)
	s.PutTableList("corp-prod", "ds_a", []TableSummary{
		{Ref: viewRef("t9"), Type: TableTypeTable},
		{Ref: viewRef("v"), Type: TableTypeView},
	})
	putView(s, viewRef("v"), "SELECT * FROM `corp-prod.ds_a.t9`", vOwn)

	_, base := lineageStatus(t, s, viewRef("v"))
	assert.Zero(t, base)

	_, ok := windowHasView(s, TimeWindow{Since: vOwn.Add(-time.Minute), Until: vOwn.Add(time.Minute)})
	assert.True(t, ok, "the view passes on its own time")
	_, ok = windowHasView(s, TimeWindow{Since: vOwn.Add(time.Minute)})
	assert.False(t, ok, "and fails outside it")
}

func TestViewLineageCycleTerminates(t *testing.T) {
	t.Parallel()

	s := defaultTimesStore(t, newTimesFake(t), newTimesClock())
	tTime := timesNow.Add(-2 * time.Hour)
	s.PutTableList("corp-prod", "ds_a", []TableSummary{{Ref: viewRef("t"), Type: TableTypeTable, CreationTime: tTime}})

	putView(s, viewRef("v1"), "SELECT * FROM `corp-prod.ds_a.v2`", time.Time{})
	putView(s, viewRef("v2"), "SELECT * FROM `corp-prod.ds_a.v1` JOIN `corp-prod.ds_a.t` USING (id)", time.Time{})
	putView(s, viewRef("v3"), "SELECT * FROM `corp-prod.ds_a.v3`", time.Time{})
	s.disk.recomputeViewTimes(nil, extraViewsAll, maxViewRecomputes, timesNow)

	for _, v := range []string{"v1", "v2"} {
		_, base := lineageStatus(t, s, viewRef(v))
		assert.Equal(t, timeNS(tTime), base, v)
	}

	_, base := lineageStatus(t, s, viewRef("v3"))
	assert.Zero(t, base, "a view reading itself has no base")
}

func TestViewDepthAndBaseCaps(t *testing.T) {
	t.Parallel()

	s := defaultTimesStore(t, newTimesFake(t), newTimesClock())
	tTime := timesNow.Add(-2 * time.Hour)
	s.PutTableList("corp-prod", "ds_a", []TableSummary{{Ref: viewRef("t"), Type: TableTypeTable, CreationTime: tTime}})

	prev := "t"
	for i := 1; i <= 6; i++ {
		name := fmt.Sprintf("v%d", i)
		putView(s, viewRef(name), "SELECT * FROM `corp-prod.ds_a."+prev+"`", time.Time{})
		prev = name
	}

	_, base := lineageStatus(t, s, viewRef("v4"))
	assert.Equal(t, timeNS(tTime), base, "4 hops from t")
	_, base = lineageStatus(t, s, viewRef("v5"))
	assert.Zero(t, base, "5 hops from t")

	bases := func(n int) string {
		parts := make([]string, n)
		for i := range parts {
			parts[i] = fmt.Sprintf("SELECT id FROM `corp-prod.ds_a.b%02d`", i)
		}

		return strings.Join(parts, " UNION ALL ")
	}
	putView(s, viewRef("wide16"), bases(16), time.Time{})
	putView(s, viewRef("wide17"), bases(17), time.Time{})

	status, _ := lineageStatus(t, s, viewRef("wide16"))
	assert.Equal(t, lineageStatusOK, status, "control: 16 bases resolve")
	status, _ = lineageStatus(t, s, viewRef("wide17"))
	assert.Equal(t, lineageStatusUnknown, status, "17 bases pass the cap")
}

func TestAuthorizedViewUsesCopyTime(t *testing.T) {
	t.Parallel()

	shared := TableRef{Project: "corp-prod", Dataset: "shared", Table: "v"}
	private := TableRef{Project: "other", Dataset: "private", Table: "t"}
	recent := timesNow.Add(-time.Hour)
	window := TimeWindow{Since: recent.Add(-time.Minute), Until: recent.Add(time.Minute)}

	for _, withCopy := range []bool{true, false} {
		f := newTimesFake(t)
		if withCopy {
			f.set(func(f *timesFake) { f.copyRows = []copyFakeRow{{private, recent}} })
		}
		s := timesStore(t, f, newTimesClock(), timesStoreOpts{cacheDir: t.TempDir()})
		s.PutTableList("corp-prod", "shared", []TableSummary{{Ref: shared, Type: TableTypeView}})
		putView(s, shared, "SELECT * FROM `other.private.t`", timesOld)

		_, err := s.RefreshObjectTimes(t.Context(), copyRequest())
		require.NoError(t, err)

		_, ok := windowHasView(s, window)
		assert.Equal(t, withCopy, ok, "copy row present: %v", withCopy)
	}
}

func TestViewsQueryOnlyChanged(t *testing.T) {
	t.Parallel()

	f := newTimesFake(t)
	f.set(func(f *timesFake) {
		f.viewDefs = map[string]string{
			"ds_a.v":  "SELECT * FROM `corp-prod.ds_a.t1`",
			"ds_a.v2": "SELECT * FROM `corp-prod.ds_a.t1`",
		}
	})
	clock := newTimesClock()
	s := defaultTimesStore(t, f, clock)
	s.PutTableList("corp-prod", "ds_a", []TableSummary{
		{Ref: viewRef("t1"), Type: TableTypeTable, CreationTime: timesOld},
		{Ref: viewRef("v"), Type: TableTypeView, CreationTime: timesOld},
		{Ref: viewRef("v2"), Type: TableTypeView, CreationTime: timesOld},
	})

	out, err := s.RefreshObjectTimes(t.Context(), ObjectTimesRequest{})
	require.NoError(t, err)
	q := f.queries(viewViews)
	require.Len(t, q, 1)
	assert.Equal(t, []string{"ds_a.v", "ds_a.v2"}, sortedCopy(keysParam(q[0])), "views without lineage")
	assert.Equal(t, int64(viewsPageSize), q[0].MaxResults)
	assert.Equal(t, 1, out.ViewQueries)
	assert.Equal(t, 2, out.Views)
	status, _ := lineageStatus(t, s, viewRef("v"))
	assert.Equal(t, lineageStatusOK, status)

	clock.advance(24*time.Hour + time.Second)
	_, err = s.RefreshObjectTimes(t.Context(), ObjectTimesRequest{})
	require.NoError(t, err)
	assert.Len(t, f.queries(viewViews), 1, "nothing changed: no VIEWS query")

	// v's own time advances: only v is read again.
	f.set(func(f *timesFake) {
		f.storage = []timesFakeRow{{ds: "ds_a", tbl: "v", created: timesOld, modified: clock.now().Add(-time.Hour)}}
	})
	clock.advance(24*time.Hour + time.Second)
	_, err = s.RefreshObjectTimes(t.Context(), ObjectTimesRequest{})
	require.NoError(t, err)
	q = f.queries(viewViews)
	require.Len(t, q, 2)
	assert.Equal(t, []string{"ds_a.v"}, keysParam(q[1]))

	// A refused regional view falls back to the dataset views, and a
	// refused dataset is skipped for a day.
	f.set(func(f *timesFake) {
		f.status[viewViews+"_region"] = http.StatusForbidden
		f.badDS["ds_a"] = true
		f.storage = []timesFakeRow{{ds: "ds_a", tbl: "v", created: timesOld, modified: clock.now().Add(time.Hour)}}
	})
	clock.advance(24*time.Hour + time.Second)
	_, err = s.RefreshObjectTimes(t.Context(), ObjectTimesRequest{})
	require.NoError(t, err)
	q = f.queries(viewViews)
	require.Len(t, q, 4, "the regional query, then the dataset batch")
	assert.Contains(t, q[3].Query, "`corp-prod`.`ds_a`.INFORMATION_SCHEMA.VIEWS")
	assert.True(t, s.indexer.hasIndexMetaScope(viewsRegionScope, "bill-proj", "corp-prod", "US", clock.now()))
	assert.True(t, s.indexer.hasIndexMetaScope(viewsDatasetScope, "bill-proj", "corp-prod", "ds_a", clock.now()))
	assert.Empty(t, s.CatalogIndexStatus().LastError)
}

func sortedCopy(in []string) []string {
	out := slices.Clone(in)
	slices.Sort(out)

	return out
}

func TestViewLineageFromTablesGet(t *testing.T) {
	t.Parallel()

	s := defaultTimesStore(t, newTimesFake(t), newTimesClock())
	db := openRawCacheDB(t, s.opts.CacheDir)
	lineage := func() []string {
		rows, err := db.QueryContext(t.Context(), `SELECT base_table_lower FROM view_lineage WHERE view_table_lower = 'v' ORDER BY 1`)
		require.NoError(t, err)
		defer func() { _ = rows.Close() }()

		var out []string
		for rows.Next() {
			var b string
			require.NoError(t, rows.Scan(&b))
			out = append(out, b)
		}
		require.NoError(t, rows.Err())

		return out
	}

	const sqlA = "SELECT * FROM `corp-prod.ds_a.t1` JOIN `corp-prod.ds_a.t2` USING (id)"
	putView(s, viewRef("v"), sqlA, time.Time{})
	assert.Equal(t, []string{"t1", "t2"}, lineage())

	// The same SQL again skips the rewrite: a row removed behind its back
	// stays removed.
	_, err := db.ExecContext(t.Context(), `DELETE FROM view_lineage WHERE view_table_lower = 'v' AND base_table_lower = 't2'`)
	require.NoError(t, err)
	putView(s, viewRef("v"), sqlA, time.Time{})
	assert.Equal(t, []string{"t1"}, lineage())

	putView(s, viewRef("v"), "SELECT * FROM `corp-prod.ds_a.t3`", time.Time{})
	assert.Equal(t, []string{"t3"}, lineage(), "changed SQL replaces the lineage")

	m := viewMeta(viewRef("v"), "SELECT * FROM [corp-prod:ds_a.t4]", time.Time{})
	m.View.UseLegacySQL = true
	s.disk.putTable(m, timesNow)
	assert.Empty(t, lineage())
	status, _ := lineageStatus(t, s, viewRef("v"))
	assert.Equal(t, lineageStatusUnknown, status, "legacy SQL keeps the view's own time")
}

func TestViewWindowPushdownBeforeLimit(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	f := newTimesFake(t)
	clock := newTimesClock()
	seed := timesStore(t, f, clock, timesStoreOpts{cacheDir: dir, useIS: true})

	recent := timesNow.Add(-time.Hour)
	// ds_v, not ds_a: every timesStore lists ds_a afresh when it opens.
	dsvRef := func(name string) TableRef { return TableRef{Project: "corp-prod", Dataset: "ds_v", Table: name} }
	listing := make([]TableSummary, 0, 1102)
	for i := range 1100 {
		listing = append(listing, TableSummary{Ref: dsvRef(fmt.Sprintf("a_old_view_%04d", i)), Type: TableTypeView, CreationTime: timesOld})
	}
	listing = append(listing,
		TableSummary{Ref: dsvRef("z_new_view"), Type: TableTypeView, CreationTime: timesOld},
		TableSummary{Ref: dsvRef("base"), Type: TableTypeTable, CreationTime: recent},
	)
	seed.PutTableList("corp-prod", "ds_v", listing)
	putView(seed, dsvRef("z_new_view"), "SELECT * FROM `corp-prod.ds_v.base`", timesOld)
	require.NoError(t, seed.Close())

	// Only the listing row, with its derived base time, can match: the
	// tables.get row would rank the view first whatever the window.
	rawDB := openRawCacheDB(t, dir)
	_, err := rawDB.ExecContext(t.Context(), `DELETE FROM table_cache WHERE table_lower = 'z_new_view'`)
	require.NoError(t, err)
	got := readRowTimes(t, rawDB, `SELECT creation_ns, base_modified_ns FROM table_list_entry_cache WHERE table_lower = 'z_new_view'`)
	require.Equal(t, timeNS(recent), got.modified, "the listing row carries the base time")

	cold := timesStore(t, f, clock, timesStoreOpts{cacheDir: dir, useIS: true})
	req := SearchRequest{
		Kinds:     []SearchObjectKind{SearchKindTable},
		Predicate: SearchPredicate{Leaf: TextFilter{Must: []string{"view"}}, Window: TimeWindow{Since: recent.Add(-time.Minute)}},
		Limit:     10,
	}
	assert.Equal(t, []string{"table:z_new_view"}, windowHitIDs(cold.SearchCached(req).Hits))

	req.Predicate.Window = TimeWindow{}
	_, ok := findHit(cold.SearchCached(req).Hits, SearchKindTable, "z_new_view")
	assert.False(t, ok, "control: without the window the old views fill the limit")
}

func TestSchemaV8ToV9Migration(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	s := newTimesTestStore(t, dir, timesNow)
	s.PutTableList("p", "d", []TableSummary{{Ref: TableRef{Project: "p", Dataset: "d", Table: "t"}, CreationTime: timesOld}})
	require.NoError(t, s.Close())

	db := openRawCacheDB(t, dir)
	_, err := db.ExecContext(t.Context(), `
		DROP TABLE view_lineage; DROP TABLE view_lineage_state;
		ALTER TABLE table_cache DROP COLUMN base_modified_ns;
		ALTER TABLE table_list_entry_cache DROP COLUMN base_modified_ns;
		PRAGMA user_version = 8;`)
	require.NoError(t, err)

	for range 2 {
		s = newTimesTestStore(t, dir, timesNow)
		s.PutTableList("p", "d", []TableSummary{{Ref: TableRef{Project: "p", Dataset: "d", Table: "t"}, CreationTime: timesOld}})
		require.NoError(t, s.Close())

		var version int
		require.NoError(t, db.QueryRowContext(t.Context(), `PRAGMA user_version`).Scan(&version))
		assert.Equal(t, 9, version)
		for _, table := range baseTimeColumnTables {
			has, colErr := tableHasColumn(t.Context(), db, table, "base_modified_ns")
			require.NoError(t, colErr)
			assert.True(t, has, table)
		}
	}

	// A v8-style insert with an explicit column list still works.
	_, err = db.ExecContext(t.Context(), `INSERT INTO table_list_entry_cache (project_lower, dataset_lower, table_lower, project, dataset, table_name, fetched_at, creation_ns, modified_ns)
		VALUES ('p', 'd', 'u', 'p', 'd', 'u', 1, 0, 0)`)
	require.NoError(t, err)
}

// A view has one modification time, max(own, base tables), in every API
// that returns times.
func TestViewTimeSameInEveryAPI(t *testing.T) {
	t.Parallel()

	f := newTimesFake(t)
	clock := newTimesClock()
	s := defaultTimesStore(t, f, clock)
	vOwn := timesNow.Add(-10 * time.Hour)
	t2Time := timesNow.Add(-time.Hour)
	s.PutTableList("corp-prod", "ds_a", []TableSummary{
		{Ref: viewRef("t2"), Type: TableTypeTable},
		{Ref: viewRef("vv"), Type: TableTypeView},
	})
	putView(s, viewRef("vv"), "SELECT * FROM `corp-prod.ds_a.t2`", vOwn)
	f.set(func(f *timesFake) { f.copyRows = []copyFakeRow{{viewRef("t2"), t2Time}} })
	_, err := s.RefreshObjectTimes(t.Context(), copyRequest())
	require.NoError(t, err)

	want := t2Time.Truncate(time.Millisecond)
	cold := newTimesTestStore(t, s.opts.CacheDir, timesNow)
	t.Cleanup(func() { _ = cold.Close() })

	hitTime := func(name string, hits []SearchHit) {
		t.Helper()
		h, ok := findHit(hits, SearchKindTable, "vv")
		require.True(t, ok, name)
		assert.Equal(t, want, h.ModifiedTime, name)
	}
	summaryTime := func(name string, tables []TableSummary) {
		t.Helper()
		i := slices.IndexFunc(tables, func(ts TableSummary) bool { return ts.Ref.Table == "vv" })
		require.GreaterOrEqual(t, i, 0, name)
		assert.Equal(t, want, tables[i].ModifiedTime, name)
	}

	window := TimeWindow{Since: t2Time.Add(-time.Minute), Until: t2Time.Add(time.Minute)}
	for _, st := range []windowStores{{"warm", s}, {"cold", cold}} {
		hitTime(st.name+" SearchCached windowed", st.store.SearchCached(SearchRequest{
			Predicate: SearchPredicate{Leaf: TextFilter{Must: []string{"vv"}}, Window: window}, Limit: 20,
		}).Hits)
		hitTime(st.name+" SearchCached", st.store.SearchCached(SearchRequest{Query: "vv", Limit: 20}).Hits)
		summaryTime(st.name+" SearchCachedTables", st.store.SearchCachedTables("vv", 10))
		tables, _ := st.store.DiscoverTables(t.Context(), "corp-prod", "ds_a", 0)
		summaryTime(st.name+" DiscoverTables", tables)

		r, err := st.store.OpenPickerReader(t.Context())
		require.NoError(t, err)
		hitTime(st.name+" PickerReader.Names", r.Names(t.Context(), SearchRequest{Query: "vv", Limit: 20}).Hits)
		hitTime(st.name+" PickerReader.Names windowed", r.Names(t.Context(), SearchRequest{
			Predicate: SearchPredicate{Leaf: TextFilter{Must: []string{"vv"}}, Window: window}, Limit: 20,
		}).Hits)
		require.NoError(t, r.Close())
	}
}

// A hit returned under a window passes TimeWindow.Matches on the times it
// carries, even when only a stale source's time put it in the window.
func TestSearchWindowReturnedHitsPassMatches(t *testing.T) {
	t.Parallel()

	f := newTimesFake(t)
	f.set(func(f *timesFake) {
		f.storage = []timesFakeRow{{ds: "ds_a", tbl: "t1", created: timesOld, modified: timesRecent}}
	})
	s := defaultTimesStore(t, f, newTimesClock())
	mid := timesOld.Add(24 * time.Hour)
	s.PutTable(&TableMeta{
		Ref:  viewRef("t1"),
		Type: TableTypeTable, CreationTime: FlexInt64(timesOld.UnixMilli()), LastModifiedTime: FlexInt64(mid.UnixMilli()),
	})
	_, err := s.RefreshObjectTimes(t.Context(), ObjectTimesRequest{})
	require.NoError(t, err)

	stale := TimeWindow{Since: mid.Add(-time.Hour), Until: mid.Add(time.Hour)}
	for _, h := range s.SearchCached(SearchRequest{Predicate: SearchPredicate{Window: stale}, Limit: 10}).Hits {
		assert.True(t, stale.Matches(h.CreationTime, h.ModifiedTime), "%s %s", h.Kind, h.Name)
	}

	// Control: the current time still finds t1.
	current := TimeWindow{Since: timesRecent.Add(-time.Minute), Until: timesRecent.Add(time.Minute)}
	_, ok := findHit(s.SearchCached(SearchRequest{Predicate: SearchPredicate{Window: current}, Limit: 10}).Hits, SearchKindTable, "t1")
	assert.True(t, ok)
}

// A static view (public PutTable, schema_dirs) lives in memory only; it
// matches a window on its own time even with a cache dir, as a static table
// does.
func TestStaticViewMatchesWindow(t *testing.T) {
	t.Parallel()

	s := newTimesTestStore(t, t.TempDir(), timesNow)
	t.Cleanup(func() { _ = s.Close() })

	recent := timesNow.Add(-time.Hour)
	for _, m := range []*TableMeta{
		{
			Ref: TableRef{Project: "p", Dataset: "d", Table: "sv"}, Type: TableTypeView, View: &ViewDefinition{Query: "SELECT 1"},
			CreationTime: FlexInt64(recent.UnixMilli()), LastModifiedTime: FlexInt64(recent.UnixMilli()),
		},
		{
			Ref: TableRef{Project: "p", Dataset: "d", Table: "st"}, Type: TableTypeTable,
			CreationTime: FlexInt64(recent.UnixMilli()), LastModifiedTime: FlexInt64(recent.UnixMilli()),
		},
	} {
		s.PutTable(m)
	}

	in := TimeWindow{Since: timesNow.Add(-2 * time.Hour), Until: timesNow}
	assert.Equal(t, []string{"table:st", "table:sv"}, windowHitIDs(s.SearchCached(SearchRequest{Predicate: SearchPredicate{Window: in}, Limit: 20}).Hits))

	r, err := s.OpenPickerReader(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { _ = r.Close() })

	var walked []string
	_, err = r.WalkMetadataFiltered(t.Context(), SearchPredicate{Window: in}, func(m *TableMeta) bool {
		walked = append(walked, m.Ref.Table)
		return true
	})
	require.NoError(t, err)
	slices.Sort(walked)
	assert.Equal(t, []string{"st", "sv"}, walked)

	out := TimeWindow{Since: timesNow.Add(-10 * time.Minute)}
	assert.Empty(t, s.SearchCached(SearchRequest{Predicate: SearchPredicate{Window: out}, Limit: 20}).Hits, "control: outside the window")
}

// A view over a wildcard table takes the newest time of the tables the
// wildcard covers, and is recomputed when one of them changes.
func TestViewOverWildcardTable(t *testing.T) {
	t.Parallel()

	s := defaultTimesStore(t, newTimesFake(t), newTimesClock())
	day1, day2 := timesNow.Add(-48*time.Hour), timesNow.Add(-24*time.Hour)
	s.PutTableList("corp-prod", "ds_a", []TableSummary{
		{Ref: viewRef("events_20261201"), Type: TableTypeTable, CreationTime: day1},
		{Ref: viewRef("events_20261202"), Type: TableTypeTable, CreationTime: day2},
		{Ref: viewRef("eventsx"), Type: TableTypeTable, CreationTime: timesNow}, // control: no prefix match
		{Ref: viewRef("v"), Type: TableTypeView},
	})
	putView(s, viewRef("v"), "SELECT * FROM `corp-prod.ds_a.events_*`", time.Time{})

	_, base := lineageStatus(t, s, viewRef("v"))
	assert.Equal(t, timeNS(day2), base)

	recent := timesNow.Add(-time.Hour)
	rows := []tableTimeRow{{dataset: "ds_a", table: "events_20261202", times: objectTimes{created: timeNS(day2), modified: timeNS(recent)}}}
	require.True(t, s.disk.applyTableTimes("corp-prod", rows, timesNow))
	s.disk.recomputeViewTimes(tableRowRefs("corp-prod", rows), extraViewsNone, maxViewRecomputes, timesNow)

	_, base = lineageStatus(t, s, viewRef("v"))
	assert.Equal(t, timeNS(recent), base, "a changed shard reaches the view")
}

// A view's SQL is read again after viewSQLMaxAge even when its own time
// never moves (TABLE_STORAGE may not report views).
func TestViewsSQLReadAgainWhenOld(t *testing.T) {
	t.Parallel()

	f := newTimesFake(t)
	f.set(func(f *timesFake) { f.viewDefs = map[string]string{"ds_a.v": "SELECT * FROM `corp-prod.ds_a.t1`"} })
	clock := newTimesClock()
	s := defaultTimesStore(t, f, clock)
	s.PutTableList("corp-prod", "ds_a", []TableSummary{
		{Ref: viewRef("t1"), Type: TableTypeTable, CreationTime: timesOld},
		{Ref: viewRef("v"), Type: TableTypeView, CreationTime: timesOld},
	})

	_, err := s.RefreshObjectTimes(t.Context(), ObjectTimesRequest{})
	require.NoError(t, err)
	require.Len(t, f.queries(viewViews), 1)

	clock.advance(6 * 24 * time.Hour)
	_, err = s.RefreshObjectTimes(t.Context(), ObjectTimesRequest{})
	require.NoError(t, err)
	assert.Len(t, f.queries(viewViews), 1, "control: read 6 days ago")

	clock.advance(24*time.Hour + time.Second)
	_, err = s.RefreshObjectTimes(t.Context(), ObjectTimesRequest{})
	require.NoError(t, err)
	assert.Len(t, f.queries(viewViews), 2, "read again after 7 days")
}

// The window check runs before LIMIT: a candidate that only a stale source
// put in the window does not take the slot of one that matches.
func TestSearchWindowCheckBeforeLimit(t *testing.T) {
	t.Parallel()

	f := newTimesFake(t)
	f.set(func(f *timesFake) {
		f.storage = []timesFakeRow{{ds: "ds_a", tbl: "t1", created: timesOld, modified: timesRecent}}
	})
	s := defaultTimesStore(t, f, newTimesClock())
	mid := timesOld.Add(24 * time.Hour)
	s.PutTable(&TableMeta{
		Ref:  viewRef("t1"),
		Type: TableTypeTable, CreationTime: FlexInt64(timesOld.UnixMilli()), LastModifiedTime: FlexInt64(mid.UnixMilli()),
	})
	s.PutTableList("corp-prod", "ds_b", []TableSummary{
		{Ref: TableRef{Project: "corp-prod", Dataset: "ds_b", Table: "t2"}, Type: TableTypeTable, CreationTime: mid},
	})
	_, err := s.RefreshObjectTimes(t.Context(), ObjectTimesRequest{})
	require.NoError(t, err)

	w := TimeWindow{Since: mid.Add(-time.Hour), Until: mid.Add(time.Hour)}
	for _, limit := range []int{1, 2} {
		u := s.SearchCached(SearchRequest{Predicate: SearchPredicate{Window: w}, Limit: limit})
		assert.Equal(t, []string{"table:t2"}, windowHitIDs(u.Hits), "limit %d", limit)
		if limit > 1 {
			assert.False(t, u.Truncated, "limit %d", limit)
		}
	}

	r, err := s.OpenPickerReader(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { _ = r.Close() })
	u := r.Names(t.Context(), SearchRequest{Predicate: SearchPredicate{Window: w}, Limit: 1})
	require.NoError(t, u.Err)
	assert.Equal(t, []string{"table:t2"}, windowHitIDs(u.Hits), "PickerReader.Names")
}

// A v9 cache.db written by an earlier build of this schema (ee80b50: no
// view_lineage_state.read_at, an external_table_times table) opens and
// keeps working.
func TestSchemaV9FromEarlierBuild(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	s := newTimesTestStore(t, dir, timesNow)
	s.PutTableList("p", "d", []TableSummary{{Ref: TableRef{Project: "p", Dataset: "d", Table: "t"}, Type: TableTypeTable}})
	require.NoError(t, s.Close())

	db := openRawCacheDB(t, dir)
	_, err := db.ExecContext(t.Context(), `
		ALTER TABLE view_lineage_state DROP COLUMN read_at;
		CREATE TABLE external_table_times (
			project_lower TEXT NOT NULL, dataset_lower TEXT NOT NULL, table_lower TEXT NOT NULL,
			modified_ns INTEGER NOT NULL,
			PRIMARY KEY (project_lower, dataset_lower, table_lower)) WITHOUT ROWID;
		CREATE INDEX idx_external_table_times_modified ON external_table_times (modified_ns);
		PRAGMA user_version = 9;`)
	require.NoError(t, err)

	s = newTimesTestStore(t, dir, timesNow)
	t.Cleanup(func() { _ = s.Close() })

	ref := TableRef{Project: "p", Dataset: "d", Table: "v"}
	s.PutTableList("p", "d", []TableSummary{{Ref: ref, Type: TableTypeView}})
	putView(s, ref, "SELECT * FROM `p.d.t`", time.Time{})
	status, _ := lineageStatus(t, s, ref)
	assert.Equal(t, lineageStatusOK, status)
	_, err = s.disk.viewsNeedingLineage("p", []string{"d"}, timesWatermark{}, timesNow, 10)
	require.NoError(t, err)

	has, err := tableHasColumn(t.Context(), db, "view_lineage_state", "read_at")
	require.NoError(t, err)
	assert.True(t, has)
	var n int
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT count(*) FROM sqlite_master WHERE name LIKE '%external_table_times%'`).Scan(&n))
	assert.Zero(t, n, "the orphaned table and its index are dropped")
}

// More views than the per-run cap sharing one modification time all come
// back over runs: a capped run resumes after the last view it read.
func TestViewsTiedAtWatermarkResume(t *testing.T) {
	t.Parallel()

	f := newTimesFake(t)
	defs := map[string]string{}
	listing := []TableSummary{{Ref: viewRef("t1"), Type: TableTypeTable, CreationTime: timesOld}}
	for _, name := range []string{"v0", "v1", "v2"} {
		defs["ds_a."+name] = "SELECT * FROM `corp-prod.ds_a.t1`"
		listing = append(listing, TableSummary{Ref: viewRef(name), Type: TableTypeView, CreationTime: timesOld})
	}
	f.set(func(f *timesFake) { f.viewDefs = defs })
	clock := newTimesClock()
	s := defaultTimesStore(t, f, clock)
	s.PutTableList("corp-prod", "ds_a", listing)

	_, err := s.RefreshObjectTimes(t.Context(), ObjectTimesRequest{})
	require.NoError(t, err)
	require.Len(t, f.queries(viewViews), 1, "every view has lineage now")

	// All three views change at the same instant.
	_, err = openRawCacheDB(t, s.opts.CacheDir).ExecContext(t.Context(),
		`UPDATE table_list_entry_cache SET modified_ns = ? WHERE table_type = 'VIEW'`, timeNS(timesNow.Add(time.Hour)))
	require.NoError(t, err)
	s.objectTimes.maxViewsPerRun = 2

	for range 3 {
		clock.advance(24*time.Hour + time.Second)
		_, err = s.RefreshObjectTimes(t.Context(), ObjectTimesRequest{})
		require.NoError(t, err)
	}

	q := f.queries(viewViews)
	require.Len(t, q, 3, "two runs read the tied views; the third finds nothing new")
	assert.Equal(t, []string{"ds_a.v0", "ds_a.v1"}, sortedCopy(keysParam(q[1])))
	assert.Equal(t, []string{"ds_a.v2"}, keysParam(q[2]))
}
