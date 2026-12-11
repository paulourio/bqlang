package catalog

import (
	"fmt"
	"sort"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
)

var windowTestNow = time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

// lastDay is the window used by most cases: [now-24h, now].
var lastDay = TimeWindow{Since: windowTestNow.Add(-24 * time.Hour), Until: windowTestNow}

func windowTestOld() time.Time { return windowTestNow.Add(-30 * 24 * time.Hour) }

type windowStores struct {
	name  string
	store *Store
}

// newWindowStores seeds one store and returns it as the warm store, a second
// store on the same cache dir as the cold store (disk SQL only), and a
// memory-only store seeded the same way.
func newWindowStores(t *testing.T) []windowStores {
	t.Helper()

	dir := t.TempDir()
	warm := newTimesTestStore(t, dir, windowTestNow)
	t.Cleanup(func() { _ = warm.Close() })
	seedWindowCatalog(warm)

	cold := newTimesTestStore(t, dir, windowTestNow)
	t.Cleanup(func() { _ = cold.Close() })

	mem, err := NewStore(&bqconfig.LSPOptions{}, WithClock(func() time.Time { return windowTestNow }))
	require.NoError(t, err)
	t.Cleanup(func() { _ = mem.Close() })
	seedWindowCatalog(mem)

	return []windowStores{{"warm", warm}, {"cold", cold}, {"memory", mem}}
}

func putOpenedTable(s *Store, meta *TableMeta) {
	s.PutTable(meta)
	if s.disk != nil {
		s.disk.putTable(meta, windowTestNow)
	}
}

func seedWindowCatalog(s *Store) {
	recent := windowTestNow.Add(-time.Hour)
	old := windowTestOld()

	s.PutProjects([]ProjectSummary{{ID: "proj"}})
	s.PutDatasetList("proj", []DatasetSummary{
		{Ref: DatasetRef{Project: "proj", Dataset: "ds_new"}, CreationTime: recent},
		{Ref: DatasetRef{Project: "proj", Dataset: "ds_old"}, CreationTime: old},
		{Ref: DatasetRef{Project: "proj", Dataset: "ds_none"}},
	})
	ref := func(name string) TableRef { return TableRef{Project: "proj", Dataset: "ds_new", Table: name} }
	s.PutTableList("proj", "ds_new", []TableSummary{
		{Ref: ref("t_created_in"), Type: TableTypeTable, CreationTime: windowTestNow.Add(-2 * time.Hour)},
		{Ref: ref("t_modified_in"), Type: TableTypeTable, CreationTime: old},
		{Ref: ref("t_old"), Type: TableTypeTable, CreationTime: old},
		{Ref: ref("t_none"), Type: TableTypeTable},
		{Ref: ref("ev_20260101"), Type: TableTypeTable, CreationTime: windowTestNow.Add(-3 * time.Hour)},
		{Ref: ref("ev_20260102"), Type: TableTypeTable, CreationTime: windowTestNow.Add(-4 * time.Hour)},
		{Ref: ref("ev_20260103"), Type: TableTypeTable, CreationTime: old},
	})
	putOpenedTable(s, &TableMeta{
		Ref:              ref("t_modified_in"),
		Type:             TableTypeTable,
		CreationTime:     FlexInt64(old.UnixMilli()),
		LastModifiedTime: FlexInt64(recent.UnixMilli()),
	})
	s.PutRoutineList("proj", "ds_new", []ObjectSummary{
		{Name: "fn_new", CreationTime: recent},
		{Name: "fn_old", CreationTime: old, ModifiedTime: old},
	})
	s.PutModelList("proj", "ds_new", []ObjectSummary{
		{Name: "m_new", CreationTime: old, ModifiedTime: recent},
		{Name: "m_none"},
	})
}

func windowHitIDs(hits []SearchHit) []string {
	out := make([]string, 0, len(hits))
	for _, h := range hits {
		id := string(h.Kind) + ":" + h.Name
		if h.Kind == SearchKindShardGroup {
			id += fmt.Sprintf("[%s,%d]", h.NewestShard, h.ShardCount)
		}
		out = append(out, id)
	}
	sort.Strings(out)

	return out
}

func findHit(hits []SearchHit, kind SearchObjectKind, name string) (SearchHit, bool) {
	for _, h := range hits {
		if h.Kind == kind && h.Name == name {
			return h, true
		}
	}

	return SearchHit{}, false
}

func windowSearch(s *Store, pred SearchPredicate) []SearchHit {
	return s.SearchCached(SearchRequest{Predicate: pred, Limit: 100}).Hits
}

func TestSearchWindowZeroKeepsEverything(t *testing.T) {
	t.Parallel()

	for _, st := range newWindowStores(t) {
		withZero := windowSearch(st.store, SearchPredicate{Dataset: TextFilter{Must: []string{"ds"}}, Window: TimeWindow{}})
		without := windowSearch(st.store, SearchPredicate{Dataset: TextFilter{Must: []string{"ds"}}})
		assert.Equal(t, windowHitIDs(without), windowHitIDs(withZero), st.name)
		assert.NotEmpty(t, withZero, st.name)
	}
}

func TestSearchWindowKeepsCreatedOrModifiedInWindow(t *testing.T) {
	t.Parallel()

	shardGroup := func(hits []SearchHit) string {
		for _, h := range hits {
			if h.Kind == SearchKindShardGroup {
				return h.Name
			}
		}

		return "?"
	}

	for _, st := range newWindowStores(t) {
		hits := windowSearch(st.store, SearchPredicate{Window: lastDay})
		want := []string{
			"dataset:ds_new",
			"model:m_new",
			"routine:fn_new",
			"shard_group:" + shardGroup(hits) + "[ev_20260102,2]",
			"table:t_created_in",
			"table:t_modified_in",
		}
		sort.Strings(want)
		assert.Equal(t, want, windowHitIDs(hits), st.name)

		h, ok := findHit(hits, SearchKindTable, "t_modified_in")
		require.True(t, ok, st.name)
		assert.Equal(t, windowTestNow.Add(-time.Hour), h.ModifiedTime, st.name)
		assert.Equal(t, windowTestOld(), h.CreationTime, st.name)

		h, ok = findHit(hits, SearchKindDataset, "ds_new")
		require.True(t, ok, st.name)
		assert.Equal(t, windowTestNow.Add(-time.Hour), h.CreationTime, st.name)

		h, ok = findHit(hits, SearchKindModel, "m_new")
		require.True(t, ok, st.name)
		assert.Equal(t, windowTestNow.Add(-time.Hour), h.ModifiedTime, st.name)

		for _, g := range hits {
			if g.Kind == SearchKindShardGroup {
				assert.Equal(t, windowTestNow.Add(-4*time.Hour), g.CreationTime, "%s: group carries its newest in-window shard's times", st.name)
			}
		}
	}
}

func TestSearchWindowBoundsAndInversion(t *testing.T) {
	t.Parallel()

	edge := windowTestNow.Add(-2 * time.Hour) // t_created_in's creation time
	cases := []struct {
		name   string
		window TimeWindow
		want   bool
	}{
		{"since only", TimeWindow{Since: edge}, true},
		{"since just after", TimeWindow{Since: edge.Add(time.Millisecond)}, false},
		{"until only", TimeWindow{Until: edge}, true},
		{"until just before", TimeWindow{Until: edge.Add(-time.Millisecond), Since: edge.Add(-time.Hour)}, false},
		{"exact edges", TimeWindow{Since: edge, Until: edge}, true},
	}
	for _, st := range newWindowStores(t) {
		for _, tc := range cases {
			hits := st.store.SearchCached(SearchRequest{
				Predicate: SearchPredicate{Leaf: TextFilter{Must: []string{"t_created_in"}}, Window: tc.window},
				Limit:     10,
			}).Hits
			_, ok := findHit(hits, SearchKindTable, "t_created_in")
			assert.Equal(t, tc.want, ok, "%s/%s", st.name, tc.name)
		}

		inverted := windowSearch(st.store, SearchPredicate{Window: TimeWindow{Since: windowTestNow, Until: windowTestNow.Add(-time.Hour)}})
		assert.Empty(t, inverted, st.name)
	}
}

func TestSearchWindowDropsProjects(t *testing.T) {
	t.Parallel()

	for _, st := range newWindowStores(t) {
		hits := st.store.SearchCached(SearchRequest{Query: "proj", Kinds: []SearchObjectKind{SearchKindProject}, Limit: 10}).Hits
		_, ok := findHit(hits, SearchKindProject, "proj")
		assert.True(t, ok, "%s: control", st.name)

		hits = st.store.SearchCached(SearchRequest{Query: "proj", Predicate: SearchPredicate{Window: lastDay}, Limit: 50}).Hits
		_, ok = findHit(hits, SearchKindProject, "proj")
		assert.False(t, ok, st.name)

		hits = st.store.SearchCached(SearchRequest{Kinds: []SearchObjectKind{SearchKindProject}, Predicate: SearchPredicate{Window: lastDay}, Limit: 10}).Hits
		assert.Empty(t, hits, st.name)
	}
}

func TestSearchWindowAppliesBeforeLimit(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	seed := newTimesTestStore(t, dir, windowTestNow)
	tables := make([]TableSummary, 0, 1101)
	for i := range 1100 {
		tables = append(tables, TableSummary{
			Ref: TableRef{Project: "proj", Dataset: "ds", Table: fmt.Sprintf("a_old_%04d", i)}, Type: TableTypeTable, CreationTime: windowTestOld(),
		})
	}
	tables = append(tables, TableSummary{Ref: TableRef{Project: "proj", Dataset: "ds", Table: "z_new"}, Type: TableTypeTable, CreationTime: windowTestNow.Add(-time.Hour)})
	seed.PutTableList("proj", "ds", tables)
	require.NoError(t, seed.Close())

	cold := newTimesTestStore(t, dir, windowTestNow)
	defer func() { _ = cold.Close() }()

	req := SearchRequest{Kinds: []SearchObjectKind{SearchKindTable}, Predicate: SearchPredicate{Dataset: TextFilter{Must: []string{"ds"}}}, Limit: 10}
	control := cold.SearchCached(req).Hits
	require.NotEmpty(t, control)
	_, ok := findHit(control, SearchKindTable, "z_new")
	assert.False(t, ok, "control: without the window the old tables fill the limit")

	req.Predicate.Window = lastDay
	hits := cold.SearchCached(req).Hits
	assert.Equal(t, []string{"table:z_new"}, windowHitIDs(hits))
}

func TestSearchWindowLabelsAndTextCombine(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	s := newTimesTestStore(t, dir, windowTestNow)
	defer func() { _ = s.Close() }()

	recent := windowTestNow.Add(-time.Hour)
	ref := func(name string) TableRef { return TableRef{Project: "proj", Dataset: "ds", Table: name} }
	s.PutTableList("proj", "ds", []TableSummary{
		{Ref: ref("sales_new"), CreationTime: recent, Labels: map[string]string{"env": "prod"}},
		{Ref: ref("sales_dev"), CreationTime: recent, Labels: map[string]string{"env": "dev"}},
		{Ref: ref("sales_old"), CreationTime: windowTestOld(), Labels: map[string]string{"env": "prod"}},
		{Ref: ref("costs_new"), CreationTime: recent, Labels: map[string]string{"env": "prod"}},
	})

	cold := newTimesTestStore(t, dir, windowTestNow)
	defer func() { _ = cold.Close() }()

	pred := SearchPredicate{
		Leaf:   TextFilter{Must: []string{"sales"}},
		Labels: []LabelFilter{{Key: "env", Value: "prod"}},
		Window: lastDay,
	}
	for _, st := range []windowStores{{"warm", s}, {"cold", cold}} {
		assert.Equal(t, []string{"table:sales_new"}, windowHitIDs(windowSearch(st.store, pred)), st.name)
	}
}

func TestPickerNamesAndWalkMetadataHonourWindow(t *testing.T) {
	t.Parallel()

	for _, st := range newWindowStores(t) {
		r, err := st.store.OpenPickerReader(t.Context())
		require.NoError(t, err)

		u := r.Names(t.Context(), SearchRequest{Predicate: SearchPredicate{Leaf: TextFilter{Must: []string{"t_"}}, Window: lastDay}, Limit: 50})
		require.NoError(t, u.Err)
		assert.Equal(t, []string{"table:t_created_in", "table:t_modified_in"}, windowHitIDs(u.Hits), st.name)
		h, ok := findHit(u.Hits, SearchKindTable, "t_modified_in")
		require.True(t, ok)
		assert.Equal(t, windowTestNow.Add(-time.Hour), h.ModifiedTime, st.name)

		var walked []string
		_, err = r.WalkMetadataFiltered(t.Context(), SearchPredicate{Window: lastDay}, func(m *TableMeta) bool {
			walked = append(walked, m.Ref.Table)
			return true
		})
		require.NoError(t, err)
		assert.Equal(t, []string{"t_modified_in"}, walked, st.name)

		walked = walked[:0]
		_, err = r.WalkMetadataFiltered(t.Context(), SearchPredicate{Window: TimeWindow{Until: windowTestOld().Add(-time.Hour)}}, func(m *TableMeta) bool {
			walked = append(walked, m.Ref.Table)
			return true
		})
		require.NoError(t, err)
		assert.Empty(t, walked, "%s: negative control", st.name)
		require.NoError(t, r.Close())
	}
}

func TestTimeWindowMatches(t *testing.T) {
	t.Parallel()

	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	w := TimeWindow{Since: at, Until: at.Add(time.Hour)}
	cases := []struct {
		name              string
		window            TimeWindow
		created, modified time.Time
		want              bool
	}{
		{"zero window, timeless", TimeWindow{}, time.Time{}, time.Time{}, true},
		{"timeless object", w, time.Time{}, time.Time{}, false},
		{"created at since", w, at, time.Time{}, true},
		{"modified at until", w, time.Time{}, at.Add(time.Hour), true},
		{"sub-ms past until still matches", w, time.Time{}, at.Add(time.Hour + 500*time.Microsecond), true},
		{"1ms past until", w, at.Add(time.Hour + time.Millisecond), time.Time{}, false},
		{"before since", w, at.Add(-time.Millisecond), at.Add(-time.Millisecond), false},
		{"inverted", TimeWindow{Since: at.Add(time.Hour), Until: at}, at, at, false},
		{"until before epoch", TimeWindow{Until: time.Unix(-10, 0)}, at, at, false},
	}
	for _, tc := range cases {
		assert.Equal(t, tc.want, tc.window.Matches(tc.created, tc.modified), tc.name)
	}
	assert.True(t, TimeWindow{}.Empty())
	assert.False(t, w.Empty())
	assert.False(t, SearchPredicate{Window: w}.Empty())
}

// Hits built from listings carry their times without a window too, for
// plain tables and for shard groups (their newest shard's times).
func TestSearchHitTimesWithoutWindow(t *testing.T) {
	t.Parallel()

	for _, st := range newWindowStores(t) {
		if st.name == "cold" {
			continue // disk hits carry times only for windowed searches (D3)
		}

		hits := st.store.SearchCached(SearchRequest{Query: "t_created_in", Limit: 10}).Hits
		h, ok := findHit(hits, SearchKindTable, "t_created_in")
		require.True(t, ok, st.name)
		assert.Equal(t, windowTestNow.Add(-2*time.Hour), h.CreationTime, st.name)
		for _, g := range st.store.SearchCached(SearchRequest{Query: "ev_", Limit: 10}).Hits {
			if g.Kind == SearchKindShardGroup {
				assert.Equal(t, windowTestOld(), g.CreationTime, "%s: newest shard (ev_20260103) time", st.name)
			}
		}
	}
}
