package analysis

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/syntax"
	"github.com/paulourio/bqlang/linter"
)

func TestEnginePrunesStaleStatementCaches(t *testing.T) {
	t.Parallel()

	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = ""
	store, err := catalog.NewStore(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	store.PutTable(&catalog.TableMeta{
		Ref: catalog.TableRef{Project: "p", Dataset: "d", Table: "orders"},
		Schema: []catalog.ColumnMeta{
			{Name: "id", Type: "INT64"},
			{Name: "amount", Type: "FLOAT64"},
		},
	})

	eng, err := NewEngine(store, opts)
	require.NoError(t, err)

	uri := "untitled:cache_prune.sql"
	eng.OpenDocument(uri, "DECLARE x INT64 DEFAULT 0;\nSELECT id FROM p.d.orders WHERE id > x;", 1, nil)

	for i := 1; i <= 50; i++ {
		sql := fmt.Sprintf(
			"DECLARE x INT64 DEFAULT %d;\nCREATE TEMP TABLE tmp AS SELECT %d AS v;\nSELECT id, v FROM p.d.orders, tmp WHERE id > x;",
			i, i,
		)
		require.NoError(t, eng.ChangeDocument(uri, i+1, []syntax.TextChange{{Text: sql}}))
	}

	entry, ok := eng.lookupEntry(uri)
	require.True(t, ok)

	entry.mu.Lock()
	astLen := len(entry.astCache)
	resolvedLen := len(entry.resolvedCache)
	astOrderLen := len(entry.astOrder)
	resolvedOrderLen := len(entry.resolvedOrder)
	entry.mu.Unlock()

	// 3 active statements + at most maxIdleStmtCacheEntries (8) retained for undo.
	const maxExpected = 3 + maxIdleStmtCacheEntries
	assert.LessOrEqual(t, astLen, maxExpected)
	assert.LessOrEqual(t, resolvedLen, maxExpected)
	assert.Equal(t, astLen, astOrderLen)
	assert.Equal(t, resolvedLen, resolvedOrderLen)
}

func TestEngineFlatIRReuseOnChangeAndConfigUpdate(t *testing.T) {
	t.Parallel()

	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "p"
	opts.DefaultDataset = "d"
	opts.BigQueryAPIEnabled = false
	opts.CacheDir = ""
	store, err := catalog.NewStore(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	meta := &catalog.TableMeta{
		Ref:  catalog.TableRef{Project: "p", Dataset: "d", Table: "orders"},
		Type: catalog.TableTypeTable,
		TimePartitioning: &catalog.TimePartitioning{
			Type:  "DAY",
			Field: "order_ts",
		},
		Schema: []catalog.ColumnMeta{
			{Name: "id", Type: "INT64"},
			{Name: "order_ts", Type: "TIMESTAMP"},
		},
	}
	meta.Normalize(meta.Ref)
	store.PutTable(meta)

	eng, err := NewEngine(store, opts)
	require.NoError(t, err)

	uri := "file:///flat_ir_reuse.sql"
	eng.OpenDocument(uri, "SELECT id FROM orders;\nSELECT 1;", 1, nil)

	_, snap1, err := eng.ensureSnapshot(uri)
	require.NoError(t, err)
	require.Len(t, snap1.Statements, 2)
	ast0 := snap1.Statements[0].FlatAST
	require.NotNil(t, ast0)
	require.Len(t, snap1.Statements[0].FlatResolved, 1)
	fr0 := snap1.Statements[0].FlatResolved[0]
	require.NotNil(t, fr0)

	// Edit only statement 2; statement 1's FlatAST and FlatResolved pointers must be reused.
	require.NoError(t, eng.ChangeDocument(uri, 2, []syntax.TextChange{{Text: "SELECT id FROM orders;\nSELECT 2;"}}))
	_, snap2, err := eng.ensureSnapshot(uri)
	require.NoError(t, err)
	require.Len(t, snap2.Statements, 2)
	assert.Same(t, ast0, snap2.Statements[0].FlatAST)
	require.Len(t, snap2.Statements[0].FlatResolved, 1)
	assert.Same(t, fr0, snap2.Statements[0].FlatResolved[0])

	// UpdateDocumentConfig clears resolvedCache but preserves astCache, reusing FlatAST while refreshing diagnostics.
	customOpts := bqconfig.DefaultLSPOptions()
	customOpts.DefaultProject = "p"
	customOpts.DefaultDataset = "d"
	customOpts.BigQueryAPIEnabled = false
	customOpts.MissingPartitionFilterSeverity = bqconfig.SeverityError
	require.NoError(t, eng.UpdateDocumentConfig(uri, &DocumentConfig{Store: store, Options: customOpts}))

	_, snap3, err := eng.ensureSnapshot(uri)
	require.NoError(t, err)
	require.Len(t, snap3.Statements, 2)
	assert.Same(t, ast0, snap3.Statements[0].FlatAST)
	require.Len(t, snap3.Statements[0].FlatResolved, 1)
	require.Len(t, snap3.Diagnostics, 1)
	assert.Equal(t, DiagCodeMissingPartitionFilter, snap3.Diagnostics[0].Code)
	assert.Equal(t, SeverityError, snap3.Diagnostics[0].Severity)
}

func TestCloneAnalysisDiagnosticsDeepClonesTagsFixesAndNoqa(t *testing.T) {
	t.Parallel()

	assert.Empty(t, cloneAnalysisDiagnostics(nil))
	assert.NotNil(t, cloneAnalysisDiagnostics(nil))

	orig := []Diagnostic{
		{
			Code:     "BQP002",
			Severity: SeverityWarning,
			Tags:     []linter.DiagnosticTag{linter.TagUnnecessary},
			Fixes: []linter.Fix{
				{
					Description:   "Add filter",
					Applicability: linter.ApplicabilityDisplayOnly,
					Edits: []linter.Edit{
						{Start: 1, End: 2, NewText: "WHERE TRUE"},
					},
				},
			},
			NoqaEdit: &linter.Edit{Start: 10, End: 10, NewText: " -- noqa: BQP002"},
		},
	}

	cloned := cloneAnalysisDiagnostics(orig)
	require.Len(t, cloned, 1)

	cloned[0].Tags[0] = linter.TagDeprecated
	cloned[0].Fixes[0].Description = "MUTATED"
	cloned[0].Fixes[0].Edits[0].NewText = "MUTATED_EDIT"
	cloned[0].NoqaEdit.NewText = "MUTATED_NOQA"

	assert.Equal(t, linter.TagUnnecessary, orig[0].Tags[0])
	assert.Equal(t, "Add filter", orig[0].Fixes[0].Description)
	assert.Equal(t, "WHERE TRUE", orig[0].Fixes[0].Edits[0].NewText)
	assert.Equal(t, " -- noqa: BQP002", orig[0].NoqaEdit.NewText)
}
