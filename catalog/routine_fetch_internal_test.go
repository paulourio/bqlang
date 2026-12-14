package catalog

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goccy/go-googlesql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/internal/wasm"
)

func TestDecodeRoutineJSON(t *testing.T) {
	t.Parallel()

	raw := []byte(`{
		"routineType": "PROCEDURE",
		"arguments": [
			{"name": "user_id", "argumentKind": "FIXED_TYPE", "mode": "IN", "dataType": {"typeKind": "INT64"}},
			{"name": "tags", "argumentKind": "FIXED_TYPE", "mode": "IN", "dataType": {"typeKind": "ARRAY", "arrayElementType": {"typeKind": "STRING"}}},
			{"name": "payload", "argumentKind": "ANY_TYPE", "mode": "INOUT"}
		]
	}`)

	ref := TableRef{Project: "p", Dataset: "d", Table: "upsert_user"}
	meta, err := DecodeRoutineJSON(raw, ref)
	require.NoError(t, err)
	assert.Equal(t, ref, meta.Ref)
	assert.Equal(t, "PROCEDURE", meta.RoutineType)
	require.Len(t, meta.Args, 3)
	require.NotNil(t, meta.Args[0].Type)
	assert.Equal(t, "INT64", meta.Args[0].Type.SQLType())
	require.NotNil(t, meta.Args[1].Type)
	assert.Equal(t, "ARRAY<STRING>", meta.Args[1].Type.SQLType())
	assert.Nil(t, meta.Args[2].Type, "ANY_TYPE argument must map to nil Type")
}

func TestStoreRoutineFetchAndCallValidation(t *testing.T) {
	t.Parallel()

	var (
		mu      sync.Mutex
		fetches = make(map[string]int)
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		fetches[r.URL.Path]++
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/projects/p1/datasets/d1/routines/adjust_balance":
			_, _ = w.Write([]byte(`{
				"routineType": "PROCEDURE",
				"arguments": [
					{"name": "account_id", "argumentKind": "FIXED_TYPE", "mode": "IN", "dataType": {"typeKind": "INT64"}},
					{"name": "reason", "argumentKind": "FIXED_TYPE", "mode": "IN", "dataType": {"typeKind": "STRING"}}
				]
			}`))
		case "/projects/p1/datasets/d1/routines/scalar_fn":
			_, _ = w.Write([]byte(`{
				"routineType": "SCALAR_FUNCTION",
				"arguments": [
					{"name": "x", "argumentKind": "FIXED_TYPE", "dataType": {"typeKind": "INT64"}}
				]
			}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	rest := NewRestClient(
		WithBaseURL(srv.URL),
		WithTokenProvider(func(_ context.Context) (string, error) { return "tok", nil }),
	)

	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "p1"
	opts.DefaultDataset = "d1"
	opts.BigQueryAPIEnabled = true
	opts.CacheDir = ""

	// The parallel subtests can resume after the 404 backoff expires.
	// Keep the prefetched catalog at the instant this test is checking.
	now := time.Now()
	store, err := NewStore(opts, WithRestClient(rest), WithClock(func() time.Time { return now }))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	// Pre-fetch existing procedure, non-procedure routine, and missing procedure.
	procRef := TableRef{Project: "p1", Dataset: "d1", Table: "adjust_balance"}
	meta, ok := store.WaitForRoutine(t.Context(), procRef, 5*time.Second)
	require.True(t, ok)
	require.NotNil(t, meta)
	assert.Len(t, meta.Args, 2)

	missingRef := TableRef{Project: "p1", Dataset: "d1", Table: "misspelled_proc"}
	_, ok = store.WaitForRoutine(t.Context(), missingRef, 5*time.Second)
	assert.False(t, ok)
	assert.True(t, store.IsRoutineNotFound(missingRef))

	scalarRef := TableRef{Project: "p1", Dataset: "d1", Table: "scalar_fn"}
	_, ok = store.WaitForRoutine(t.Context(), scalarRef, 5*time.Second)
	require.True(t, ok)

	lang := DefaultLSPLanguageOptions()
	analyzerOpts, err := googlesql.NewAnalyzerOptions(lang)
	require.NoError(t, err)

	cat, err := NewCatalogForAnalysis(store, lang, nil)
	require.NoError(t, err)

	analyzeCall := func(sql string, arity int) error {
		var analyzeErr error
		wasm.WithLock(func() {
			cat.SetCallArguments(arity)
			defer cat.SetCallArguments(-1)

			_, analyzeErr = googlesql.AnalyzeStatement(sql, analyzerOpts, cat.GoogleSQLCatalog(), cat.TypeFactory())
		})

		return analyzeErr
	}

	t.Run("valid call matches declared signature", func(t *testing.T) {
		t.Parallel()
		require.NoError(t, analyzeCall("CALL adjust_balance(42, 'refund')", 2))
		require.NoError(t, analyzeCall("CALL d1.adjust_balance(42, 'refund')", 2))
		require.NoError(t, analyzeCall("CALL p1.d1.adjust_balance(42, 'refund')", 2))
	})

	t.Run("missing procedure reported after 404", func(t *testing.T) {
		t.Parallel()
		err := analyzeCall("CALL d1.misspelled_proc(1)", 1)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "procedure not found")
	})

	t.Run("non-procedure routine reported as not found for CALL", func(t *testing.T) {
		t.Parallel()
		err := analyzeCall("CALL d1.scalar_fn(1)", 1)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "procedure not found")
	})

	t.Run("wrong argument count reported", func(t *testing.T) {
		t.Parallel()
		err := analyzeCall("CALL d1.adjust_balance(42)", 1)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "No matching signature for procedure")

		err = analyzeCall("CALL d1.adjust_balance(42, 'refund', TRUE)", 3)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "No matching signature for procedure")
	})

	t.Run("wrong argument type reported", func(t *testing.T) {
		t.Parallel()
		err := analyzeCall("CALL d1.adjust_balance('not_an_int', 'refund')", 2)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "No matching signature for procedure")

		err = analyzeCall("CALL d1.adjust_balance(42, 999)", 2)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "No matching signature for procedure")
	})

	mu.Lock()
	assert.Equal(t, 1, fetches["/projects/p1/datasets/d1/routines/adjust_balance"])
	assert.Equal(t, 1, fetches["/projects/p1/datasets/d1/routines/misspelled_proc"])
	mu.Unlock()
}

func TestStoreRoutineCacheBoundsAndRefresh(t *testing.T) {
	t.Parallel()

	now := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "p"
	opts.DefaultDataset = "d"
	opts.BigQueryAPIEnabled = false
	opts.CacheDir = ""
	opts.CacheTTLSeconds = 60

	store, err := NewStore(opts, WithClock(func() time.Time { return now }))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	// Under-limit control: up to maxCachedRoutines dynamic entries are cached.
	putDynamic := func(ref TableRef) {
		store.mu.Lock()
		defer store.mu.Unlock()

		store.routines.putLocked(store, strings.ToLower(ref.FullName()), ref, &RoutineMeta{
			Ref:         ref,
			RoutineType: "PROCEDURE",
		}, now, false)
	}

	for i := range maxCachedRoutines {
		putDynamic(TableRef{Project: "p", Dataset: "d", Table: fmt.Sprintf("proc_%03d", i)})
	}

	assert.Len(t, store.routines.entries, maxCachedRoutines)

	// Over-limit crossing while all entries are fresh: keeps existing, does not grow.
	overRef := TableRef{Project: "p", Dataset: "d", Table: "proc_over"}
	putDynamic(overRef)
	assert.Len(t, store.routines.entries, maxCachedRoutines)
	_, ok := store.GetRoutine(overRef)
	assert.False(t, ok, "full fresh routine cache must not exceed maxCachedRoutines")

	// Once dynamic entries expire, new routines are admitted again.
	now = now.Add(2 * time.Minute)
	putDynamic(overRef)
	_, ok = store.GetRoutine(overRef)
	assert.True(t, ok)

	// Static routines seeded via PutRoutine survive RefreshAll, while dynamic
	// routines are cleared.
	staticRef := TableRef{Project: "p", Dataset: "d", Table: "proc_static"}
	store.PutRoutine(&RoutineMeta{Ref: staticRef, RoutineType: "PROCEDURE"})

	store.RefreshAll()
	_, ok = store.GetRoutine(overRef)
	assert.False(t, ok, "RefreshAll clears dynamic routines")
	_, ok = store.GetRoutine(staticRef)
	assert.True(t, ok, "RefreshAll preserves static PutRoutine entries")
}

func TestStoredUDFsTVFsInfoSchemaAndExternalPseudoCols(t *testing.T) {
	t.Parallel()

	// Verify DecodeRoutineJSON reads returnType and returnTableType.
	scalarJSON := []byte(`{
		"routineType": "SCALAR_FUNCTION",
		"arguments": [{"name": "x", "argumentKind": "FIXED_TYPE", "dataType": {"typeKind": "INT64"}}],
		"returnType": {"typeKind": "INT64"}
	}`)
	scalarMeta, err := DecodeRoutineJSON(scalarJSON, TableRef{Project: "p1", Dataset: "d1", Table: "double_it"})
	require.NoError(t, err)
	require.NotNil(t, scalarMeta.ReturnType)
	assert.Equal(t, "INT64", scalarMeta.ReturnType.SQLType())

	tvfJSON := []byte(`{
		"routineType": "TABLE_VALUED_FUNCTION",
		"arguments": [{"name": "min_id", "argumentKind": "FIXED_TYPE", "dataType": {"typeKind": "INT64"}}],
		"returnTableType": {"columns": [
			{"name": "id", "type": {"typeKind": "INT64"}},
			{"name": "label", "type": {"typeKind": "STRING"}}
		]}
	}`)
	tvfMeta, err := DecodeRoutineJSON(tvfJSON, TableRef{Project: "p1", Dataset: "d1", Table: "fetch_items"})
	require.NoError(t, err)
	require.Len(t, tvfMeta.ReturnColumns, 2)
	assert.Equal(t, "id", tvfMeta.ReturnColumns[0].Name)
	assert.Equal(t, "STRING", tvfMeta.ReturnColumns[1].SQLType())

	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "p1"
	opts.DefaultDataset = "d1"
	opts.BigQueryAPIEnabled = false
	opts.CacheDir = ""

	store, err := NewStore(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	store.PutTable(&TableMeta{
		Ref:  TableRef{Project: "p1", Dataset: "d1", Table: "users"},
		Type: TableTypeTable,
		Schema: []ColumnMeta{
			{Name: "user_id", Type: "INT64"},
			{Name: "created_ts", Type: "TIMESTAMP"},
		},
	})
	store.PutTable(&TableMeta{
		Ref:  TableRef{Project: "p1", Dataset: "d1", Table: "ext_logs"},
		Type: TableTypeExternal,
		Schema: []ColumnMeta{
			{Name: "id", Type: "INT64"},
		},
	})
	store.PutRoutine(scalarMeta)
	store.PutRoutine(tvfMeta)
	store.MarkRoutineNotFound(TableRef{Project: "p1", Dataset: "d1", Table: "gone_udf"})
	store.MarkRoutineNotFound(TableRef{Project: "p1", Dataset: "d1", Table: "gone_tvf"})

	lang := DefaultLSPLanguageOptions()
	ao, err := googlesql.NewAnalyzerOptions(lang)
	require.NoError(t, err)

	cat, err := NewCatalogForAnalysis(store, lang, nil)
	require.NoError(t, err)

	analyze := func(sql string) error {
		var aErr error
		wasm.WithLock(func() {
			_, aErr = googlesql.AnalyzeStatement(sql, ao, cat.GoogleSQLCatalog(), cat.TypeFactory())
		})

		return aErr
	}

	// Fetched stored UDF & TVF validate return types and signatures.
	require.NoError(t, analyze("SELECT d1.double_it(user_id) + 1 FROM users"))
	require.ErrorContains(t, analyze("SELECT STARTS_WITH(d1.double_it(user_id), 'a') FROM users"), "STARTS_WITH")
	require.NoError(t, analyze("SELECT id, label FROM d1.fetch_items(10)"))
	require.ErrorContains(t, analyze("SELECT nope FROM d1.fetch_items(10)"), "Unrecognized name: nope")

	// Confirmed-404 stored UDF & TVF still report not found.
	require.ErrorContains(t, analyze("SELECT d1.gone_udf(1)"), "function not found")
	require.ErrorContains(t, analyze("SELECT * FROM d1.gone_tvf(1)"), "table-valued function not found")

	// Unprefetched dataset-qualified UDF & TVF stub cleanly while unknown built-ins still error.
	require.NoError(t, analyze("SELECT d1.unfetched_udf(user_id) FROM users"))
	require.NoError(t, analyze("SELECT `p1.d1.unfetched_udf`(user_id) FROM users"))
	require.NoError(t, analyze("SELECT * FROM d1.unfetched_tvf(1)"))
	require.ErrorContains(t, analyze("SELECT totally_unknown_scalar(1)"), "function not found")
	require.ErrorContains(t, analyze("SELECT ML.NO_SUCH_ML_FN(1)"), "function not found")

	// Built-in BigQuery TVFs: EXTERNAL_QUERY, APPENDS, CHANGES, GAP_FILL, ML.*.
	for _, q := range []string{
		"SELECT * FROM EXTERNAL_QUERY('p1.us.conn', 'SELECT 1')",
		"SELECT * FROM APPENDS(TABLE users, TIMESTAMP '2026-01-01 00:00:00 UTC', NULL)",
		"SELECT * FROM CHANGES(TABLE users, TIMESTAMP '2026-01-01 00:00:00 UTC', NULL)",
		"SELECT * FROM GAP_FILL(TABLE users, 'created_ts', INTERVAL 1 HOUR)",
		"SELECT * FROM ML.WEIGHTS(MODEL d1.m1)",
		"SELECT * FROM ML.TRAINING_INFO(MODEL d1.m1)",
		"SELECT * FROM ML.EXPLAIN_PREDICT(MODEL d1.m1, TABLE users)",
		"SELECT * FROM ML.GENERATE_EMBEDDING(MODEL d1.m1, TABLE users)",
	} {
		require.NoError(t, analyze(q), "query: %s", q)
	}

	// External table _FILE_NAME pseudo-column, connections, and sequences.
	require.NoError(t, analyze("SELECT id, _FILE_NAME FROM ext_logs"))
	connMark := cat.Mark()
	connErr := analyze("CREATE FUNCTION d1.pyf(x INT64) RETURNS INT64 REMOTE WITH CONNECTION `p1.us.conn` OPTIONS (endpoint = 'https://example.com')")
	if connErr != nil {
		assert.True(t, cat.IsApproximationError(connMark, connErr, func() ApproximationContext { return ApproximationContext{} }),
			"unexpected connection error: %v", connErr)
	}

	// 4-part INFORMATION_SCHEMA paths record an unresolved miss so semantic errors suppress them
	// even across repeated statements in the same script.
	for _, tc := range []struct {
		sql   string
		parts []string
	}{
		{"SELECT table_name FROM p1.d1.INFORMATION_SCHEMA.TABLES", []string{"p1", "d1", "INFORMATION_SCHEMA", "TABLES"}},
		{"SELECT table_name FROM `p1.d1.INFORMATION_SCHEMA.TABLES`", []string{"`p1.d1.INFORMATION_SCHEMA.TABLES`"}},
	} {
		mark := cat.Mark()
		err := analyze(tc.sql)
		require.Error(t, err, "query: %s", tc.sql)
		ref := TableRefFromPath(tc.parts, "p1", "d1")
		unresolved, _ := cat.MissedRefs(mark, map[string]struct{}{ref.NormalizedKey(): {}})
		assert.NotEmpty(t, unresolved, "INFORMATION_SCHEMA query must record unresolved ref: %s", tc.sql)
	}
}
