package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
)

// columnsFake serves one project, corp-prod, with a US dataset raw whose
// events table tables.get reports as partitioned by ingest_ts. The regional
// INFORMATION_SCHEMA.COLUMNS answer says event_dt; the external snapshot
// says snap_dt for events and, for corp-hidden.core.secret behind an
// authorized view, hidden_dt.
//
// regionStatus fails only the regional view; denied fails any dataset-view
// query that reads one of its datasets; datasets replaces the dataset list.
type columnsFake struct {
	mu            sync.Mutex
	columnsSQL    []string
	columnsLocs   []string
	columnsStatus int
	regionStatus  int
	denied        map[string]bool
	datasets      string
	srv           *httptest.Server
}

var (
	colEventsRef  = TableRef{Project: "corp-prod", Dataset: "raw", Table: "events"}
	colSecretRef  = TableRef{Project: "corp-hidden", Dataset: "core", Table: "secret"}
	colVEventsRef = TableRef{Project: "corp-prod", Dataset: "raw", Table: "v_events"}
	colVSecretRef = TableRef{Project: "corp-prod", Dataset: "raw", Table: "v_secret"}
)

func (f *columnsFake) columnsQueries() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return len(f.columnsSQL)
}

func columnsWireRow(proj, ds, tbl, col, isPart string, clusterPos any) string {
	pos := "null"
	if clusterPos != nil {
		pos = fmt.Sprintf("%q", fmt.Sprint(clusterPos))
	}

	return fmt.Sprintf(`{"f":[{"v":%q},{"v":%q},{"v":%q},{"v":%q},{"v":%q},{"v":%s}]}`, proj, ds, tbl, col, isPart, pos)
}

func newColumnsFake(t *testing.T) *columnsFake {
	t.Helper()

	f := &columnsFake{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/projects/bill-proj/datasets":
			_, _ = w.Write([]byte(`{"datasets":[]}`))

		case r.Method == http.MethodGet && r.URL.Path == "/projects/corp-prod/datasets":
			f.mu.Lock()
			datasets := f.datasets
			f.mu.Unlock()

			if datasets == "" {
				datasets = `{"datasetReference":{"projectId":"corp-prod","datasetId":"raw"},"location":"US","type":"DEFAULT"}`
			}

			_, _ = fmt.Fprintf(w, `{"datasets":[%s]}`, datasets)

		case r.Method == http.MethodPost && r.URL.Path == "/projects/bill-proj/queries":
			f.serveQuery(w, r)

		case r.Method == http.MethodPost && r.URL.Path == "/projects/bill-proj/jobs":
			_, _ = w.Write([]byte(`{"statistics":{"totalBytesProcessed":"10","query":{"totalBytesProcessed":"10","statementType":"SELECT"}}}`))

		case r.Method == http.MethodGet && r.URL.Path == "/projects/corp-prod/datasets/raw/tables":
			_, _ = w.Write([]byte(`{"tables":[{"tableReference":{"projectId":"corp-prod","datasetId":"raw","tableId":"events"},"type":"TABLE"}]}`))

		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/projects/corp-prod/datasets/raw/tables/"):
			f.serveTable(w, strings.TrimPrefix(r.URL.Path, "/projects/corp-prod/datasets/raw/tables/"))

		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/projects/corp-prod/datasets/") && strings.HasSuffix(r.URL.Path, "/tables"):
			_, _ = w.Write([]byte(`{"tables":[]}`))

		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.srv.Close)

	return f
}

func (f *columnsFake) serveQuery(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)

	var req bqInfoSchemaQueryRequest
	_ = json.Unmarshal(body, &req)

	switch {
	case strings.Contains(req.Query, "INFORMATION_SCHEMA.COLUMNS"):
		regional := strings.Contains(req.Query, "`region-")

		f.mu.Lock()
		f.columnsSQL = append(f.columnsSQL, req.Query)
		f.columnsLocs = append(f.columnsLocs, req.Location)
		status := f.columnsStatus
		if regional && f.regionStatus != 0 {
			status = f.regionStatus
		}
		for ds := range f.denied {
			if !regional && strings.Contains(req.Query, "`"+ds+"`") {
				status = http.StatusForbidden
			}
		}
		f.mu.Unlock()

		if status != 0 {
			w.WriteHeader(status)
			_, _ = fmt.Fprintf(w, `{"error":{"code":%d,"message":"Access Denied","errors":[{"reason":"accessDenied"}]}}`, status)

			return
		}

		rows := []string{
			columnsWireRow("corp-prod", "raw", "events", "event_dt", "YES", nil),
			columnsWireRow("corp-prod", "raw", "events", "tenant_id", "NO", 1),
		}
		if !regional && !strings.Contains(req.Query, "`raw`") {
			rows = nil
		}
		if !regional && strings.Contains(req.Query, "`sales`") {
			rows = append(rows, columnsWireRow("corp-prod", "sales", "orders", "order_dt", "YES", nil))
		}

		_, _ = fmt.Fprintf(w, `{"jobComplete":true,"rows":[%s]}`, strings.Join(rows, ","))

	case strings.Contains(req.Query, "columns_daily"):
		_, _ = fmt.Fprintf(w, `{"jobComplete":true,"rows":[%s,%s]}`,
			columnsWireRow("corp-prod", "raw", "events", "snap_dt", "YES", nil),
			columnsWireRow("corp-hidden", "core", "secret", "hidden_dt", "YES", nil))

	default: // INFORMATION_SCHEMA.TABLES
		_, _ = w.Write([]byte(`{"jobComplete":true,"rows":[{"f":[{"v":"raw"},{"v":"events"},{"v":"BASE TABLE"},{"v":"1"}]}]}`))
	}
}

func (f *columnsFake) serveTable(w http.ResponseWriter, name string) {
	schema := []ColumnMeta{
		{Name: "event_dt", Type: "DATE"},
		{Name: "snap_dt", Type: "DATE"},
		{Name: "hidden_dt", Type: "DATE"},
		{Name: "ingest_ts", Type: "TIMESTAMP"},
		{Name: "tenant_id", Type: "STRING"},
	}

	meta := &TableMeta{
		Ref:              TableRef{Project: "corp-prod", Dataset: "raw", Table: name},
		Type:             TableTypeTable,
		Schema:           schema,
		TimePartitioning: &TimePartitioning{Type: "DAY", Field: "ingest_ts"},
	}

	switch name {
	case "events":
	case "v_events":
		meta.Type, meta.TimePartitioning = TableTypeView, nil
		meta.View = &ViewDefinition{Query: "SELECT * FROM `corp-prod.raw.events`"}
	case "v_secret":
		meta.Type, meta.TimePartitioning = TableTypeView, nil
		meta.View = &ViewDefinition{Query: "SELECT * FROM `corp-hidden.core.secret`"}
	default:
		w.WriteHeader(http.StatusNotFound)

		return
	}

	data, _ := meta.MarshalJSON()
	_, _ = w.Write(data)
}

func columnsStore(t *testing.T, f *columnsFake, cacheDir string, useIS, indexOn bool) *Store {
	t.Helper()

	opts := bqconfig.DefaultLSPOptions()
	opts.BigQueryAPIEnabled = true
	opts.CacheDir = cacheDir
	opts.CacheTTLSeconds = 86400
	opts.DefaultProject = "bill-proj"
	opts.ExternalInfoSchemaColumnsID = "meta-proj.meta_ds.columns_daily"

	now := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)

	store, err := NewStore(
		opts,
		WithClock(func() time.Time { return now }),
		WithIndexConfig(IndexConfig{
			Enabled:                 indexOn,
			BillingProject:          "bill-proj",
			PriorityProjects:        []string{"corp-prod"},
			UseInformationSchema:    useIS,
			InfoSchemaLocations:     []string{"US"},
			InfoSchemaMaxPerDataset: 100,
			InfoSchemaMaxTotalRows:  50_000,
			MaxConcurrency:          2,
			MaxRequestsPerSecond:    1000,
		}),
		WithRestClient(NewRestClient(
			WithBaseURL(f.srv.URL),
			WithHTTPClient(f.srv.Client()),
			WithTokenProvider(func(context.Context) (string, error) { return "", nil }),
		)),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	// The snapshot is loaded before every test step.
	require.Eventually(t, func() bool {
		_, ok := store.LookupExternalTableLayout(colSecretRef)

		return ok
	}, 3*time.Second, 10*time.Millisecond)

	return store
}

func partitionField(t *testing.T, store *Store, ref TableRef) string {
	t.Helper()

	meta, ok := store.WaitForTable(t.Context(), ref, 3*time.Second)
	require.True(t, ok, "%s must load", ref.FullName())

	if part := meta.EffectivePartitioning(); part != nil {
		return part.Field
	}

	return ""
}

// Live COLUMNS beat both the snapshot and tables.get; the snapshot still
// serves the table behind an authorized view; with the setting off, the
// regional view is never queried.
func TestRefreshInformationSchemaLoadsColumnsAheadOfSnapshot(t *testing.T) {
	t.Parallel()

	t.Run("setting on", func(t *testing.T) {
		t.Parallel()

		f := newColumnsFake(t)
		store := columnsStore(t, f, t.TempDir(), true, false)

		out, err := store.RefreshInformationSchema(t.Context(), []string{"US"})
		require.NoError(t, err)
		assert.Equal(t, 1, out.ColumnQueries)

		f.mu.Lock()
		require.Len(t, f.columnsSQL, 1)
		assert.Contains(t, f.columnsSQL[0], "FROM `corp-prod`.`region-us`.INFORMATION_SCHEMA.COLUMNS")
		assert.Contains(t, f.columnsSQL[0], "is_partitioning_column = 'YES' OR clustering_ordinal_position IS NOT NULL")
		assert.Equal(t, "US", f.columnsLocs[0])
		f.mu.Unlock()

		layout, ok := store.LookupExternalTableLayout(colEventsRef)
		require.True(t, ok)
		assert.Equal(t, "event_dt", layout.PartitionColumn, "the live view outranks the day-old snapshot")
		assert.Equal(t, []string{"tenant_id"}, layout.Clustering)

		assert.Equal(t, "event_dt", partitionField(t, store, colEventsRef), "the live view outranks tables.get")
		assert.Equal(t, "event_dt", partitionField(t, store, colVEventsRef), "a view of the table takes its live layout")
		assert.Equal(t, "hidden_dt", partitionField(t, store, colVSecretRef), "an authorized view's hidden base table comes from the snapshot")
	})

	t.Run("setting off", func(t *testing.T) {
		t.Parallel()

		f := newColumnsFake(t)
		store := columnsStore(t, f, t.TempDir(), false, false)

		out, err := store.RefreshInformationSchema(t.Context(), []string{"US"})
		require.NoError(t, err)
		assert.Zero(t, out.ColumnQueries)
		assert.Zero(t, f.columnsQueries())
		assert.Equal(t, "snap_dt", partitionField(t, store, colEventsRef), "only the snapshot applies")
	})
}

// A new session loads the regional results from cache.db without querying,
// and only while the setting is on.
func TestLiveColumnsWarmLoadFromDisk(t *testing.T) {
	t.Parallel()

	f := newColumnsFake(t)
	cacheDir := t.TempDir()

	first := columnsStore(t, f, cacheDir, true, false)
	_, err := first.RefreshInformationSchema(t.Context(), []string{"US"})
	require.NoError(t, err)
	require.NoError(t, first.Close())
	require.Equal(t, 1, f.columnsQueries())

	second := columnsStore(t, f, cacheDir, true, false)
	require.Eventually(t, func() bool {
		layout, ok := second.LookupExternalTableLayout(colEventsRef)

		return ok && layout.PartitionColumn == "event_dt"
	}, 3*time.Second, 10*time.Millisecond)
	assert.Equal(t, "event_dt", partitionField(t, second, colEventsRef))
	assert.Equal(t, 1, f.columnsQueries(), "the warm load must not query BigQuery")
	require.NoError(t, second.Close())

	off := columnsStore(t, f, cacheDir, false, false)
	assert.Equal(t, "snap_dt", partitionField(t, off, colEventsRef), "with the setting off, cached regional results stay unused")
}

// The index stage queries each target once per TTL, again after RefreshAll,
// and never again for 24 hours after a permission failure.
func TestRunStageColumnsInfoSchemaFreshnessAndTombstone(t *testing.T) {
	t.Parallel()

	f := newColumnsFake(t)
	store := columnsStore(t, f, t.TempDir(), true, true)
	idx := store.indexer

	// The index lists datasets in its earlier stages; the fallback reads them.
	_, err := store.fetchMissingDatasetLists(t.Context(), []string{"corp-prod"})
	require.NoError(t, err)

	run := func() {
		t.Helper()

		_, ok := idx.runStageColumnsInfoSchema(t.Context(), store.currentIndexConfig(), []string{"corp-prod"})
		require.True(t, ok)
	}

	run()
	require.Equal(t, 1, f.columnsQueries())
	assert.Equal(t, "event_dt", partitionField(t, store, colEventsRef))

	run()
	assert.Equal(t, 1, f.columnsQueries(), "a fresh result is not queried again")

	store.RefreshAll()
	run()
	assert.Equal(t, 2, f.columnsQueries(), "RefreshAll makes the result stale")

	f.mu.Lock()
	f.columnsStatus = http.StatusUnauthorized
	f.mu.Unlock()

	store.RefreshAll()
	run()
	assert.Equal(t, 3, f.columnsQueries(), "a 401 reads no dataset views")

	store.RefreshAll()
	run()
	assert.Equal(t, 4, f.columnsQueries(), "a 401 says nothing about the view, so nothing is tombstoned")

	f.mu.Lock()
	f.columnsStatus = http.StatusForbidden
	f.mu.Unlock()

	store.RefreshAll()
	run()
	assert.Equal(t, 6, f.columnsQueries(), "a denied regional view falls back to the dataset view")

	store.RefreshAll()
	run()
	assert.Equal(t, 6, f.columnsQueries(), "the denied view and dataset are not queried again for 24 hours")
}

// The tables held across regions stay under the cap: the oldest region goes
// first. The control fills the cap exactly and keeps everything.
func TestLiveColumnsTableCap(t *testing.T) {
	t.Parallel()

	layouts := func(project string, names ...string) map[string]ExternalTableLayout {
		out := make(map[string]ExternalTableLayout, len(names))
		for _, n := range names {
			ref := TableRef{Project: project, Dataset: "ds", Table: n}
			out[ref.NormalizedKey()] = ExternalTableLayout{Ref: ref, PartitionColumn: "dt"}
		}

		return out
	}

	f := newColumnsFake(t)
	store := columnsStore(t, f, t.TempDir(), true, false)
	store.liveCols.maxTables = 3

	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	oldRef := TableRef{Project: "p-old", Dataset: "ds", Table: "a"}

	store.mu.Lock()
	store.commitLiveColumnsGroupLocked("p-old", "US", layouts("p-old", "a", "b"), t0, false)
	store.commitLiveColumnsGroupLocked("p-mid", "US", layouts("p-mid", "c"), t0.Add(time.Hour), false)
	atCap := store.liveCols.tables
	_, oldKept := store.lookupLiveLayoutLocked(oldRef)
	store.commitLiveColumnsGroupLocked("p-new", "EU", layouts("p-new", "d"), t0.Add(2*time.Hour), false)
	afterCap := store.liveCols.tables
	_, oldAfter := store.lookupLiveLayoutLocked(oldRef)
	_, newFound := store.lookupLiveLayoutLocked(TableRef{Project: "p-new", Dataset: "ds", Table: "d"})
	groups := len(store.liveCols.groups)
	store.mu.Unlock()

	assert.Equal(t, 3, atCap)
	assert.True(t, oldKept, "control: exactly at the cap nothing is dropped")
	assert.Equal(t, 2, afterCap)
	assert.False(t, oldAfter, "crossing the cap drops the oldest region")
	assert.True(t, newFound)
	assert.Equal(t, 2, groups)
}

// A denied regional view falls back to batches of dataset views: a denied
// batch is split until the dataset it cannot read is alone, which is then
// skipped; datasets in other locations and hidden ones are never read. The
// next load skips the regional view and the denied dataset.
func TestLiveColumnsFallsBackToDatasetViews(t *testing.T) {
	t.Parallel()

	ds := func(name, loc string) string {
		return fmt.Sprintf(`{"datasetReference":{"projectId":"corp-prod","datasetId":%q},"location":%q,"type":"DEFAULT"}`, name, loc)
	}

	f := newColumnsFake(t)
	f.regionStatus = http.StatusForbidden
	f.denied = map[string]bool{"locked": true}
	f.datasets = strings.Join([]string{ds("raw", "US"), ds("sales", "US"), ds("locked", "US"), ds("eu_only", "EU"), ds("_hidden", "US")}, ",")

	store := columnsStore(t, f, t.TempDir(), true, false)

	out, err := store.RefreshInformationSchema(t.Context(), []string{"US"})
	require.NoError(t, err)
	assert.Equal(t, 1, out.ColumnQueries)

	f.mu.Lock()
	sqls := slices.Clone(f.columnsSQL)
	f.mu.Unlock()

	// region, [locked raw sales], [locked], [raw sales]
	require.Len(t, sqls, 4)
	assert.Contains(t, sqls[0], "`region-us`")
	assert.Contains(t, sqls[1], "FROM `corp-prod`.`locked`.INFORMATION_SCHEMA.COLUMNS")
	assert.Contains(t, sqls[1], "UNION ALL")
	assert.NotContains(t, sqls[3], "`locked`")
	for _, q := range sqls {
		assert.NotContains(t, q, "eu_only")
		assert.NotContains(t, q, "_hidden")
	}

	assert.Equal(t, "event_dt", partitionField(t, store, colEventsRef), "dataset views outrank tables.get and the snapshot")
	layout, ok := store.LookupExternalTableLayout(TableRef{Project: "corp-prod", Dataset: "sales", Table: "orders"})
	require.True(t, ok)
	assert.Equal(t, "order_dt", layout.PartitionColumn)

	_, err = store.RefreshInformationSchema(t.Context(), []string{"US"})
	require.NoError(t, err)

	f.mu.Lock()
	again := slices.Clone(f.columnsSQL[4:])
	f.mu.Unlock()

	require.Len(t, again, 1, "the next load goes straight to the readable datasets")
	assert.NotContains(t, again[0], "`region-")
	assert.NotContains(t, again[0], "`locked`")
}

// The fallback stops at its query cap and marks the result truncated; the
// control, with room for every batch, reads them all.
func TestLiveColumnsDatasetFallbackQueryCap(t *testing.T) {
	t.Parallel()

	ds := func(name string) string {
		return fmt.Sprintf(`{"datasetReference":{"projectId":"corp-prod","datasetId":%q},"location":"US","type":"DEFAULT"}`, name)
	}

	for _, tc := range []struct {
		name       string
		maxQueries int
		queries    int
		truncated  bool
	}{
		{name: "control", maxQueries: 3, queries: 4, truncated: false},
		{name: "capped", maxQueries: 2, queries: 3, truncated: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			f := newColumnsFake(t)
			f.regionStatus = http.StatusForbidden
			f.datasets = strings.Join([]string{ds("a_ds"), ds("b_ds"), ds("raw")}, ",")

			store := columnsStore(t, f, t.TempDir(), true, false)
			store.liveCols.datasetBatch = 1
			store.liveCols.maxDatasetQueries = tc.maxQueries

			_, err := store.RefreshInformationSchema(t.Context(), []string{"US"})
			require.NoError(t, err)
			assert.Equal(t, tc.queries, f.columnsQueries(), "the regional query plus the dataset batches")

			store.mu.RLock()
			g := store.liveCols.groups[liveColumnsKey("corp-prod", "US")]
			store.mu.RUnlock()
			require.NotNil(t, g)
			assert.Equal(t, tc.truncated, g.truncated)

			layout, _ := store.LookupExternalTableLayout(colEventsRef)
			assert.Equal(t, !tc.truncated, layout.PartitionColumn == "event_dt", "raw sorts last, past the cap")
		})
	}
}
