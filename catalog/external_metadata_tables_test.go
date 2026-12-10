package catalog_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/catalog"
)

// extTablesFixture serves tables.get for base tables whose partitioning
// disagrees with the external INFORMATION_SCHEMA.COLUMNS snapshot.
type extTablesFixture struct {
	srv *httptest.Server
	// gate, when non-nil, holds the external snapshot query until closed.
	gate chan struct{}
}

var (
	extEventsRef    = catalog.TableRef{Project: "proj", Dataset: "raw", Table: "events"}
	extBucketsRef   = catalog.TableRef{Project: "proj", Dataset: "raw", Table: "buckets"}
	extClusteredRef = catalog.TableRef{Project: "proj", Dataset: "raw", Table: "clustered"}
	extLateRef      = catalog.TableRef{Project: "proj", Dataset: "raw", Table: "late"}
	extUntouchedRef = catalog.TableRef{Project: "proj", Dataset: "raw", Table: "untouched"}
	extSnapshotRef  = catalog.TableRef{Project: "meta-proj", Dataset: "meta_ds", Table: "columns_daily"}
)

func newExtTablesFixture(t *testing.T, gate chan struct{}) *extTablesFixture {
	t.Helper()

	f := &extTablesFixture{gate: gate}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/queries") {
			if f.gate != nil {
				<-f.gate
			}

			rows := []map[string]any{
				extMetaWireRow("proj", "raw", "events", "event_dt", "YES", nil),
				extMetaWireRow("proj", "raw", "events", "tenant_id", "NO", "1"),
				extMetaWireRow("proj", "raw", "buckets", "bucket", "YES", nil),
				extMetaWireRow("proj", "raw", "clustered", "customer_id", "NO", "1"),
				extMetaWireRow("proj", "raw", "late", "event_dt", "YES", nil),
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"jobComplete": true, "rows": rows})

			return
		}

		if strings.HasSuffix(r.URL.Path, "/tables/columns_daily") {
			w.WriteHeader(http.StatusNotFound)

			return
		}

		name := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		schema := []catalog.ColumnMeta{
			{Name: "event_dt", Type: "DATE"},
			{Name: "ingest_ts", Type: "TIMESTAMP"},
			{Name: "bucket", Type: "INT64"},
			{Name: "tenant_id", Type: "STRING"},
			{Name: "customer_id", Type: "STRING"},
		}
		// tables.get disagrees with the snapshot: every table claims ingest_ts.
		writeTableMetaJSON(w, &catalog.TableMeta{
			Ref:    catalog.TableRef{Project: "proj", Dataset: "raw", Table: name},
			Type:   catalog.TableTypeTable,
			Schema: schema,
			TimePartitioning: &catalog.TimePartitioning{
				Type:                   "HOUR",
				Field:                  "ingest_ts",
				RequirePartitionFilter: name == "events",
			},
			Clustering: &catalog.ClusteringInfo{Fields: []string{"bucket"}},
		})
	}))
	t.Cleanup(f.srv.Close)

	return f
}

func waitForExternalLayout(t *testing.T, store *catalog.Store, ref catalog.TableRef) {
	t.Helper()

	require.Eventually(t, func() bool {
		_, ok := store.LookupExternalTableLayout(ref)

		return ok
	}, 3*time.Second, 10*time.Millisecond)
}

func TestExternalMetadataOverridesBaseTableLayout(t *testing.T) {
	t.Parallel()

	fixedNow := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	clock := catalog.WithClock(func() time.Time { return fixedNow })
	cacheDir := t.TempDir()
	f := newExtTablesFixture(t, nil)

	// Session 1, without the setting, caches what tables.get reports.
	store1 := newViewProbeTestStore(t, f.srv.URL, cacheDir, clock)
	for _, ref := range []catalog.TableRef{extEventsRef, extBucketsRef, extClusteredRef} {
		meta, ok := store1.WaitForTable(t.Context(), ref, 3*time.Second)
		require.True(t, ok)
		require.True(t, meta.IsPartitionColumn("ingest_ts"))
	}
	require.NoError(t, store1.Close())

	// Session 2 enables the setting: the snapshot outranks the disk cache.
	store2 := newExternalMetaTestStore(t, f.srv.URL, cacheDir, extSnapshotRef.FullName(), "", true, clock)
	t.Cleanup(func() { _ = store2.Close() })
	waitForExternalLayout(t, store2, extEventsRef)

	events, ok := store2.GetTable(extEventsRef)
	require.True(t, ok, "events must load from the disk cache")
	part := events.EffectivePartitioning()
	require.NotNil(t, part)
	assert.Equal(t, catalog.PartitionKindTime, part.Kind)
	assert.Equal(t, "event_dt", part.Field)
	assert.Equal(t, "DAY", part.Type, "a DATE partition column is day-partitioned")
	assert.True(t, events.EffectiveRequirePartitionFilter(), "require_partition_filter comes from tables.get")
	require.NotNil(t, events.Clustering)
	assert.Equal(t, []string{"tenant_id"}, events.Clustering.Fields)
	assert.Equal(t, catalog.PartitionSourceExternal, events.PartitionSource)

	buckets, ok := store2.GetTable(extBucketsRef)
	require.True(t, ok)
	part = buckets.EffectivePartitioning()
	require.NotNil(t, part)
	assert.Equal(t, catalog.PartitionKindRange, part.Kind)
	assert.Equal(t, "bucket", part.Field)
	assert.Nil(t, buckets.Clustering, "the snapshot lists no clustering column for buckets")

	clustered, ok := store2.GetTable(extClusteredRef)
	require.True(t, ok)
	assert.Nil(t, clustered.EffectivePartitioning(), "a clustered-only snapshot entry clears the partition")
	assert.False(t, clustered.EffectiveRequirePartitionFilter())
	require.NotNil(t, clustered.Clustering)
	assert.Equal(t, []string{"customer_id"}, clustered.Clustering.Fields)

	// A fresh tables.get after the snapshot loaded is overlaid as well.
	untouched, ok := store2.WaitForTable(t.Context(), extUntouchedRef, 3*time.Second)
	require.True(t, ok)
	assert.True(t, untouched.IsPartitionColumn("ingest_ts"), "a table missing from the snapshot keeps tables.get")
	assert.Equal(t, catalog.PartitionSourceUnknown, untouched.PartitionSource)

	late, ok := store2.WaitForTable(t.Context(), extLateRef, 3*time.Second)
	require.True(t, ok)
	assert.True(t, late.IsPartitionColumn("event_dt"))
	assert.Equal(t, catalog.PartitionSourceExternal, late.PartitionSource)
}

func TestExternalMetadataReconcilesTablesCachedBeforeLoad(t *testing.T) {
	t.Parallel()

	gate := make(chan struct{})
	f := newExtTablesFixture(t, gate)
	updates := make(chan catalog.TableRef, 16)

	store := newExternalMetaTestStore(t, f.srv.URL, t.TempDir(), extSnapshotRef.FullName(), "", true,
		catalog.WithOnUpdate(func(ref catalog.TableRef) { updates <- ref }))
	t.Cleanup(func() {
		_ = store.Close()
	})

	before, ok := store.WaitForTable(t.Context(), extEventsRef, 3*time.Second)
	require.True(t, ok)
	require.True(t, before.IsPartitionColumn("ingest_ts"), "the snapshot is still loading")

	close(gate)
	waitForExternalLayout(t, store, extEventsRef)

	require.Eventually(t, func() bool {
		meta, found := store.PeekTable(extEventsRef)

		return found && meta.IsPartitionColumn("event_dt") && meta.PartitionSource == catalog.PartitionSourceExternal
	}, 3*time.Second, 10*time.Millisecond)

	require.Eventually(t, func() bool {
		for {
			select {
			case ref := <-updates:
				if ref.NormalizedKey() == extEventsRef.NormalizedKey() {
					return true
				}
			default:
				return false
			}
		}
	}, 3*time.Second, 10*time.Millisecond, "subscribers must hear of the reconciled table")
}

func TestExternalMetadataStaticTableKeepsItsLayout(t *testing.T) {
	t.Parallel()

	f := newExtTablesFixture(t, nil)
	store := newExternalMetaTestStore(t, f.srv.URL, t.TempDir(), extSnapshotRef.FullName(), "", true)
	t.Cleanup(func() { _ = store.Close() })
	waitForExternalLayout(t, store, extEventsRef)

	store.PutTable(&catalog.TableMeta{
		Ref:              extEventsRef,
		Schema:           []catalog.ColumnMeta{{Name: "event_dt", Type: "DATE"}, {Name: "ingest_ts", Type: "TIMESTAMP"}},
		TimePartitioning: &catalog.TimePartitioning{Type: "DAY", Field: "ingest_ts"},
	})

	meta, ok := store.GetTable(extEventsRef)
	require.True(t, ok)
	assert.True(t, meta.IsPartitionColumn("ingest_ts"), "a schema the user supplied is not cached metadata")
}

func TestExternalMetadataAppliesToUnprobedViewWhenStage1Rejected(t *testing.T) {
	t.Parallel()

	viewRef := catalog.TableRef{Project: "proj", Dataset: "views", Table: "v_events"}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/queries") {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jobComplete": true,
				"rows": []map[string]any{
					extMetaWireRow("proj", "raw", "events", "event_dt", "YES", nil),
					extMetaWireRow("proj", "raw", "events", "tenant_id", "NO", "1"),
				},
			})

			return
		}

		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/jobs") {
			// Stage 1 is rejected for a reason other than a partition filter.
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error": {"code": 400, "message": "Access Denied: Table proj:raw.events: User does not have permission to query table proj:raw.events."}}`))

			return
		}

		if strings.HasSuffix(r.URL.Path, "/tables/columns_daily") {
			w.WriteHeader(http.StatusNotFound)

			return
		}

		writeTableMetaJSON(w, &catalog.TableMeta{
			Ref:  viewRef,
			Type: catalog.TableTypeView,
			View: &catalog.ViewDefinition{Query: "SELECT event_dt, ingest_ts, tenant_id FROM `proj.raw.events`"},
			Schema: []catalog.ColumnMeta{
				{Name: "event_dt", Type: "DATE"},
				{Name: "ingest_ts", Type: "TIMESTAMP"},
				{Name: "tenant_id", Type: "STRING"},
			},
		})
	}))
	t.Cleanup(srv.Close)

	store := newExternalMetaTestStore(t, srv.URL, t.TempDir(), extSnapshotRef.FullName(), "", true)
	t.Cleanup(func() { _ = store.Close() })
	waitForExternalLayout(t, store, extEventsRef)

	meta, ok := store.WaitForViewPartition(t.Context(), viewRef, 5*time.Second)
	require.True(t, ok)
	require.NotNil(t, meta.EffectivePartitioning())
	assert.Equal(t, "event_dt", meta.EffectivePartitioning().Field)
	assert.Equal(t, catalog.PartitionSourceExternal, meta.PartitionSource)

	probed := waitUntilProbed(t, store, viewRef)
	require.NotNil(t, probed.EffectivePartitioning(), "the rejected Stage 1 must not drop the external partition")
	assert.Equal(t, "event_dt", probed.EffectivePartitioning().Field)
	assert.Equal(t, catalog.PartitionSourceExternal, probed.PartitionSource)
	require.NotNil(t, probed.Clustering)
	assert.Equal(t, []string{"tenant_id"}, probed.Clustering.Fields)
}

func TestExternalMetadataClearNegativeCacheDuringFailingLoadRetries(t *testing.T) {
	t.Parallel()

	var queries atomic.Int32
	firstArrived := make(chan struct{})
	release := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/queries") {
			if queries.Add(1) == 1 {
				close(firstArrived)
				<-release
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error": {"code": 503, "message": "temporary outage"}}`))

				return
			}

			_ = json.NewEncoder(w).Encode(map[string]any{
				"jobComplete": true,
				"rows":        []map[string]any{extMetaWireRow("proj", "raw", "events", "event_dt", "YES", nil)},
			})

			return
		}

		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)

	// A fixed clock keeps any failure backoff from ever expiring.
	fixedNow := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	store := newExternalMetaTestStore(t, srv.URL, t.TempDir(), extSnapshotRef.FullName(), "", true,
		catalog.WithClock(func() time.Time { return fixedNow }))
	t.Cleanup(func() { _ = store.Close() })

	<-firstArrived
	store.ClearNegativeCache() // the first load is still in flight
	close(release)

	waitForExternalLayout(t, store, extEventsRef)
	assert.Equal(t, int32(2), queries.Load())
}
