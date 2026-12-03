package catalog

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
)

// TestCRIT04_PendingRoutineVisibilityAnd403Notify verifies CRIT-04:
// (1) MissedRefs, PendingRefs, and HasPendingTables report pending routines,
// (2) pending routine stubs are NOT recorded in UnresolvedRefs (so CALL
//
//	argument errors are not suppressed),
//
// (3) non-canceled routines.get failures (403/500) notify subscribers, and
// (4) Store.MarkRoutineNotFound marks absent routines for offline workers.
func TestCRIT04_PendingRoutineVisibilityAnd403Notify(t *testing.T) {
	t.Parallel()

	gate := make(chan struct{})
	var statusCode atomic.Int32
	statusCode.Store(http.StatusForbidden)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		<-gate
		w.WriteHeader(int(statusCode.Load()))
	}))
	t.Cleanup(srv.Close)

	rest := NewRestClient(
		WithBaseURL(srv.URL+"/"),
		WithHTTPClient(srv.Client()),
		WithTokenProvider(func(context.Context) (string, error) { return "tok", nil }),
	)

	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "def-proj"
	opts.DefaultDataset = "def_ds"
	opts.BigQueryAPIEnabled = true
	opts.CacheDir = ""

	store, err := NewStore(opts, WithRestClient(rest))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	notified := make(chan TableRef, 4)
	store.Subscribe(func(ref TableRef) {
		notified <- ref
	})

	cat, err := NewCatalogForAnalysis(store, nil, nil)
	require.NoError(t, err)
	cat.SetCallArguments(1)

	mark := cat.Mark()
	procRef := TableRef{Project: "def-proj", Dataset: "def_ds", Table: "remote_proc"}

	// Trigger async routine fetch via callback lookup.
	proc, handled, lookupErr := cat.state.lookupStoredProcedure(
		[]string{"def_ds", "remote_proc"},
		[]string{"def_ds", "remote_proc"},
		"DEF_DS.REMOTE_PROC",
	)
	require.NoError(t, lookupErr)
	assert.False(t, handled)
	assert.Nil(t, proc)

	// Pending routine must be visible in IsAnyPending, PendingRefs,
	// HasPendingTables, and MissedRefs — and NOT in UnresolvedRefs.
	assert.True(t, store.IsRoutinePending(procRef))
	assert.True(t, store.IsAnyPending(procRef))
	assert.True(t, cat.HasPendingTables())
	assert.Equal(t, []TableRef{procRef}, cat.PendingRefs())
	assert.Empty(t, cat.UnresolvedRefs(), "pending stubbed routine must not pollute UnresolvedRefs")

	unresolved, pending := cat.MissedRefs(mark, nil)
	assert.Empty(t, unresolved)
	assert.Equal(t, []TableRef{procRef}, pending)

	// Unblock HTTP 403 response: subscribers must still be notified so analysis
	// never strands stale pending state.
	close(gate)

	select {
	case gotRef := <-notified:
		assert.Equal(t, procRef.NormalizedKey(), gotRef.NormalizedKey())
	case <-time.After(3 * time.Second):
		t.Fatal("expected update subscriber notification on HTTP 403 routines.get")
	}

	assert.False(t, store.IsAnyPending(procRef))
	assert.False(t, cat.HasPendingTables())
	assert.Empty(t, cat.PendingRefs())

	// Offline worker seeding via MarkRoutineNotFound.
	offlineOpts := bqconfig.DefaultLSPOptions()
	offlineOpts.DefaultProject = "def-proj"
	offlineOpts.DefaultDataset = "def_ds"
	offlineOpts.BigQueryAPIEnabled = false
	offlineOpts.CacheDir = ""

	offlineStore, err := NewStore(offlineOpts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = offlineStore.Close() })

	missingRef := TableRef{Dataset: "def_ds", Table: "does_not_exist"}
	assert.False(t, offlineStore.IsRoutineNotFound(missingRef))

	offlineStore.MarkRoutineNotFound(missingRef)
	assert.True(t, offlineStore.IsRoutineNotFound(missingRef))

	// PutRoutine clears the not-found marker.
	offlineStore.PutRoutine(&RoutineMeta{Ref: missingRef, RoutineType: "PROCEDURE"})
	assert.False(t, offlineStore.IsRoutineNotFound(missingRef))
}

// TestMAJ03_ScriptRoutineFingerprintIncludesArgNames verifies MAJ-03.
func TestMAJ03_ScriptRoutineFingerprintIncludesArgNames(t *testing.T) {
	t.Parallel()

	r1 := ScriptRoutine{
		Kind: RoutineTableFunction,
		Name: []string{"my_tvf"},
		Args: []RoutineArg{{Name: "other_param", IsTable: true}},
		Body: "SELECT * FROM src",
	}
	r2 := ScriptRoutine{
		Kind: RoutineTableFunction,
		Name: []string{"my_tvf"},
		Args: []RoutineArg{{Name: "src", IsTable: true}},
		Body: "SELECT * FROM src",
	}

	assert.NotEqual(t, r1.Fingerprint(), r2.Fingerprint(), "renaming TVF parameter must change Fingerprint")
}

// TestMAJ06_StandardSQLTypeRangeAndUnspecified verifies MAJ-06.
func TestMAJ06_StandardSQLTypeRangeAndUnspecified(t *testing.T) {
	t.Parallel()

	ref := TableRef{Project: "p", Dataset: "d", Table: "proc_range"}
	routinePayload := []byte(`{
		"routineType": "PROCEDURE",
		"arguments": [
			{"name": "r", "dataType": {"typeKind": "range", "rangeElementType": {"typeKind": "timestamp"}}},
			{"name": "u", "dataType": {"typeKind": "TYPE_KIND_UNSPECIFIED"}},
			{"name": "a", "dataType": {"typeKind": "ARRAY"}}
		]
	}`)

	meta, err := DecodeRoutineJSON(routinePayload, ref)
	require.NoError(t, err)
	require.Len(t, meta.Args, 3)

	require.NotNil(t, meta.Args[0].Type)
	assert.Equal(t, "RANGE", meta.Args[0].Type.Type)
	require.NotNil(t, meta.Args[0].Type.RangeElementType)
	assert.Equal(t, "TIMESTAMP", meta.Args[0].Type.RangeElementType.Type)
	assert.Equal(t, "RANGE<TIMESTAMP>", meta.Args[0].Type.SQLType())

	assert.Nil(t, meta.Args[1].Type, "TYPE_KIND_UNSPECIFIED must map to ANY TYPE (nil)")
	assert.Nil(t, meta.Args[2].Type, "untyped ARRAY without arrayElementType must map to ANY TYPE (nil)")

	modelPayload := []byte(`{
		"modelType": "LINEAR_REGRESSION",
		"featureColumns": [
			{"name": "win", "type": {"typeKind": "RANGE", "rangeElementType": {"typeKind": "DATETIME"}}}
		]
	}`)
	modelMeta, err := DecodeModelJSON(modelPayload, ref)
	require.NoError(t, err)
	require.Len(t, modelMeta.FeatureColumns, 1)
	require.NotNil(t, modelMeta.FeatureColumns[0].RangeElementType)
	assert.Equal(t, "DATETIME", modelMeta.FeatureColumns[0].RangeElementType.Type)
	assert.Equal(t, "RANGE<DATETIME>", modelMeta.FeatureColumns[0].SQLType())
}

// TestMAJ07_WaitForTableWildcardAndPruneConcurrency verifies MAJ-07.
func TestMAJ07_WaitForTableWildcardAndPruneConcurrency(t *testing.T) {
	t.Parallel()

	t.Run("WaitForTable resolves cold wildcard ref", func(t *testing.T) {
		t.Parallel()

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case strings.HasSuffix(r.URL.Path, "/tables"):
				_, _ = w.Write([]byte(`{"tables":[{"tableReference":{"projectId":"p","datasetId":"d","tableId":"events_20260101"},"type":"TABLE"}]}`))
			case strings.HasSuffix(r.URL.Path, "/tables/events_20260101"):
				_, _ = w.Write([]byte(`{"tableReference":{"projectId":"p","datasetId":"d","tableId":"events_20260101"},"type":"TABLE","schema":{"fields":[{"name":"id","type":"INT64"}]}}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(srv.Close)

		rest := NewRestClient(
			WithBaseURL(srv.URL+"/"),
			WithHTTPClient(srv.Client()),
			WithTokenProvider(func(context.Context) (string, error) { return "tok", nil }),
		)

		opts := bqconfig.DefaultLSPOptions()
		opts.DefaultProject = "p"
		opts.DefaultDataset = "d"
		opts.BigQueryAPIEnabled = true
		opts.CacheDir = ""

		store, err := NewStore(opts, WithRestClient(rest))
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close() })

		meta, ok := store.WaitForTable(context.Background(), TableRef{Project: "p", Dataset: "d", Table: "events_*"}, 3*time.Second)
		require.True(t, ok, "WaitForTable must resolve cold wildcard ref")
		require.NotNil(t, meta)
		assert.Equal(t, "events_20260101", meta.Ref.Table)
	})

	t.Run("concurrent pruneExpired preserves extended-TTL project rows", func(t *testing.T) {
		t.Parallel()

		now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
		dc := newDiskCache(t.TempDir(), cacheTTLPolicy{
			baseTTL:     time.Hour,
			projectTTLs: map[string]time.Duration{"ext-proj": 24 * time.Hour},
		}, nil, func() time.Time { return now })
		t.Cleanup(func() { _ = dc.Close() })

		ref := TableRef{Project: "ext-proj", Dataset: "ds", Table: "tbl"}
		dc.putTable(&TableMeta{Ref: ref, Type: TableTypeTable}, now.Add(-6*time.Hour))

		db, release, err := dc.acquireDB(false)
		require.NoError(t, err)
		defer release()

		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				for range 5 {
					dc.pruneExpired(context.Background(), db, now)
				}
			})
		}
		wg.Wait()

		got, _, ok := dc.getTable(ref, now)
		assert.True(t, ok, "extended-TTL project row must survive concurrent pruneExpired")
		assert.NotNil(t, got)
	})
}

// TestMAJ08_DryRun403DoesNotHijackADC verifies MAJ-08.
func TestMAJ08_DryRun403DoesNotHijackADC(t *testing.T) {
	t.Parallel()

	var statusCode atomic.Int32
	statusCode.Store(http.StatusForbidden)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(int(statusCode.Load()))
		_, _ = w.Write([]byte(`{"error":{"message":"Access Denied: BigQuery BigQuery: Permission bigquery.jobs.create denied"}}`))
	}))
	t.Cleanup(srv.Close)

	// Fake gcloud binary that writes a marker file if ever invoked.
	binDir := t.TempDir()
	marker := filepath.Join(binDir, "gcloud_called")
	fakeGcloud := filepath.Join(binDir, "gcloud")
	script := "#!/bin/sh\ntouch " + marker + "\necho fake-gcloud-token\n"
	require.NoError(t, os.WriteFile(fakeGcloud, []byte(script), 0o700))

	client := NewRestClient(
		WithBaseURL(srv.URL+"/"),
		WithHTTPClient(srv.Client()),
		WithGcloudPath(fakeGcloud),
	)
	// Override defaultAuth's token acquisition by passing a custom provider via
	// doPOST directly while keeping customAuth=false so fallback path is tested.
	_, err := client.doPOST(
		context.Background(),
		srv.URL+"/projects/p/jobs",
		[]byte(`{}`),
		func(context.Context) (string, error) { return "working-adc-token", nil },
	)
	require.ErrorIs(t, err, ErrUnauthorized)
	assert.NoFileExists(t, marker, "HTTP 403 IAM denial on DryRunQuery must NOT invoke gcloud fallback")

	// Control: HTTP 401 DOES invoke gcloud fallback.
	statusCode.Store(http.StatusUnauthorized)
	_, err = client.doPOST(
		context.Background(),
		srv.URL+"/projects/p/jobs",
		[]byte(`{}`),
		func(context.Context) (string, error) { return "expired-adc-token", nil },
	)
	require.ErrorIs(t, err, ErrUnauthorized)
	assert.FileExists(t, marker, "HTTP 401 on DryRunQuery must still invoke gcloud fallback")
}

// TestMinor6_CatalogCacheConsistencyEdges verifies Minor #6 and MAJ-10 (schema_dirs symlink).
func TestMinor6_CatalogCacheConsistencyEdges(t *testing.T) {
	t.Parallel()

	t.Run("PutModel deep copy and RefreshAll preservation and isStaleFetch", func(t *testing.T) {
		t.Parallel()

		now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
		opts := bqconfig.DefaultLSPOptions()
		opts.DefaultProject = "p"
		opts.DefaultDataset = "d"
		opts.BigQueryAPIEnabled = true
		opts.CacheDir = ""
		opts.CacheTTLSeconds = 3600

		store, err := NewStore(opts, WithClock(func() time.Time { return now }))
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close() })

		// Static PutModel deep-copies nested STRUCT fields and survives RefreshAll.
		in := &ModelMeta{
			Ref:       TableRef{Project: "p", Dataset: "d", Table: "static_m"},
			ModelType: "LINEAR_REGRESSION",
			FeatureColumns: []ColumnMeta{{
				Name:   "s",
				Type:   "STRUCT",
				Fields: []ColumnMeta{{Name: "inner", Type: "INT64"}},
			}},
		}
		store.PutModel(in)
		in.FeatureColumns[0].Fields[0].Name = "mutated"

		got, ok := store.GetModel(in.Ref)
		require.True(t, ok)
		assert.Equal(t, "inner", got.FeatureColumns[0].Fields[0].Name, "PutModel must deep-copy nested STRUCT fields")

		// Dynamic model entry is marked stale by RefreshAll via isStaleFetch.
		dynRef := TableRef{Project: "p", Dataset: "d", Table: "dyn_m"}
		store.mu.Lock()
		store.models.putLocked(store, strings.ToLower(dynRef.FullName()), dynRef, &ModelMeta{Ref: dynRef, ModelType: "KMEANS"}, now, false)
		store.mu.Unlock()

		now = now.Add(time.Second)
		store.RefreshAll()

		_, ok = store.GetModel(in.Ref)
		assert.True(t, ok, "static PutModel must survive RefreshAll")

		store.mu.RLock()
		assert.True(t, store.models.isExpired(store, entityCacheEntry[*ModelMeta]{
			meta:      &ModelMeta{Ref: dynRef},
			project:   dynRef.Project,
			fetchedAt: now.Add(-time.Second),
		}, now), "models.isExpired must respect isStaleFetch after RefreshAll")
		store.mu.RUnlock()
	})

	t.Run("case-folded pending and negCache", func(t *testing.T) {
		t.Parallel()

		opts := bqconfig.DefaultLSPOptions()
		opts.DefaultProject = "MyProj"
		opts.DefaultDataset = "MyDS"
		opts.BigQueryAPIEnabled = false
		opts.CacheDir = ""

		store, err := NewStore(opts)
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close() })

		store.mu.Lock()
		store.pending[strings.ToLower("MyProj.MyDS.MyTbl")] = struct{}{}
		store.mu.Unlock()

		assert.True(t, store.IsPending(TableRef{Project: "myproj", Dataset: "myds", Table: "mytbl"}))
		assert.True(t, store.IsPending(TableRef{Project: "MYPROJ", Dataset: "MYDS", Table: "MYTBL"}))
	})

	t.Run("replaceTableListEntriesTx scopes inserts to parent dataset", func(t *testing.T) {
		t.Parallel()

		now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
		dc := newDiskCache(t.TempDir(), cacheTTLPolicy{baseTTL: time.Hour}, nil, func() time.Time { return now })
		t.Cleanup(func() { _ = dc.Close() })

		dc.putTableList("p", "ds_a", []TableSummary{
			{Ref: TableRef{Project: "p", Dataset: "ds_a", Table: "good_tbl"}, Type: TableTypeTable},
			{Ref: TableRef{Project: "p", Dataset: "ds_b", Table: "foreign_tbl"}, Type: TableTypeTable},
		}, now)

		matches := dc.searchTables("foreign_tbl", 10, false, now, 0)
		assert.Empty(t, matches, "mismatched dataset entries must not be inserted into table_list_entry_cache")

		goodMatches := dc.searchTables("good_tbl", 10, false, now, 0)
		require.Len(t, goodMatches, 1)
		assert.Equal(t, "good_tbl", goodMatches[0].Ref.Table)
	})

	t.Run("walkSchemaDir ignores symlinked JSON files", func(t *testing.T) {
		t.Parallel()

		outside := t.TempDir()
		secretSchema := filepath.Join(outside, "secret.json")
		require.NoError(t, os.WriteFile(secretSchema, []byte(`[{"name":"id","type":"INT64"}]`), 0o600))

		schemaDir := t.TempDir()
		dsDir := filepath.Join(schemaDir, "p", "d")
		require.NoError(t, os.MkdirAll(dsDir, 0o750))
		require.NoError(t, os.Symlink(secretSchema, filepath.Join(dsDir, "leaked.json")))
		require.NoError(t, os.WriteFile(filepath.Join(dsDir, "regular.json"), []byte(`[{"name":"ok","type":"STRING"}]`), 0o600))

		opts := bqconfig.DefaultLSPOptions()
		opts.DefaultProject = "p"
		opts.DefaultDataset = "d"
		opts.BigQueryAPIEnabled = false
		opts.CacheDir = ""
		opts.SchemaDirs = []string{schemaDir}

		store, err := NewStore(opts)
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close() })

		_, leaked := store.GetTable(TableRef{Project: "p", Dataset: "d", Table: "leaked"})
		assert.False(t, leaked, "walkSchemaDir must not follow symlinked JSON files")

		_, regular := store.GetTable(TableRef{Project: "p", Dataset: "d", Table: "regular"})
		assert.True(t, regular, "walkSchemaDir must still load regular JSON files")
	})
}
