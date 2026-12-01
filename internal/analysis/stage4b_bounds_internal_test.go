package analysis

import (
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/syntax"
)

func newStage4BEngine(t *testing.T) *Engine {
	t.Helper()

	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = ""
	opts.BigQueryAPIEnabled = false
	opts.DefaultProject = "proj"
	opts.DefaultDataset = "ds"

	store, err := catalog.NewStore(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	store.PutTable(&catalog.TableMeta{
		Ref:  catalog.TableRef{Project: "proj", Dataset: "ds", Table: "orders"},
		Type: catalog.TableTypeTable,
		Schema: []catalog.ColumnMeta{
			{Name: "order_id", Type: "INT64"},
			{Name: "prompt", Type: "STRING"},
		},
	})

	eng, err := NewEngine(store, opts)
	require.NoError(t, err)

	return eng
}

// TestDocumentTablesExcludesCTEInTableClause checks CA12: a CTE passed as
// TABLE my_cte to a TVF or (TABLE my_cte) is not misclassified as a physical
// catalog table, while a real table in TABLE orders still is.
func TestDocumentTablesExcludesCTEInTableClause(t *testing.T) {
	t.Parallel()

	eng := newStage4BEngine(t)

	const uri = "untitled:table_clause_cte.sql"
	sql := strings.Join([]string{
		"WITH my_cte AS (SELECT order_id FROM orders)",
		"SELECT * FROM ML.PREDICT(MODEL ds.m, TABLE my_cte);",
		"WITH other_cte AS (SELECT 1 AS x)",
		"(TABLE other_cte) UNION ALL (TABLE orders);",
	}, "\n")
	require.NoError(t, eng.OpenDocument(uri, sql, 1, nil))

	res, err := eng.DocumentTables(t.Context(), uri, nil)
	require.NoError(t, err)

	var refs []string
	for _, entry := range res.Tables {
		refs = append(refs, fmt.Sprintf("%d:%s:%s", entry.Statement, entry.Role, entry.Ref.FullName()))
	}

	assert.Equal(t, []string{
		"0:read:proj.ds.orders",
		"1:read:proj.ds.orders",
	}, refs)
}

// TestProceduralInnerStatementsProcedureStubAndNamedArgs checks CB13b: inner
// statements inside BEGIN...END, IF, FOR, WHILE, and LOOP receive their own
// masked stmtSQL and FlatAST so CALL procedure stubs and RetryWithoutStubNames
// (e.g. AI.GENERATE with named arguments) work properly.
func TestProceduralInnerStatementsProcedureStubAndNamedArgs(t *testing.T) {
	eng := newStage4BEngine(t)

	semanticErrors := func(uri, sql string) []string {
		require.NoError(t, eng.OpenDocument(uri, sql, 1, nil))
		diags, err := eng.Diagnostics(t.Context(), uri)
		require.NoError(t, err)

		var msgs []string
		for _, d := range diags {
			if d.Code == DiagCodeSemantic || d.Code == DiagCodeSyntax {
				msgs = append(msgs, d.Message)
			}
		}

		return msgs
	}

	// 1. CALL stored procedure stub inside procedural blocks.
	for name, sql := range map[string]string{
		"BEGIN_END": "BEGIN\n  CALL ds.my_proc(1, 2);\nEND;\n",
		"IF_THEN":   "IF TRUE THEN\n  CALL ds.my_proc(1, 2);\nEND IF;\n",
		"WHILE_DO":  "WHILE FALSE DO\n  CALL ds.my_proc(1, 2);\nEND WHILE;\n",
		"LOOP":      "LOOP\n  CALL ds.my_proc(1, 2);\n  LEAVE;\nEND LOOP;\n",
		"FOR_IN":    "FOR r IN (SELECT order_id FROM orders) DO\n  CALL ds.my_proc(r.order_id, 2);\nEND FOR;\n",
	} {
		assert.Empty(t, semanticErrors("untitled:cb13_call_"+name+".sql", sql), name)
	}

	// 2. Valid AI.GENERATE with named argument inside BEGIN...END must emit zero errors.
	validAI := "BEGIN\n  SELECT AI.GENERATE(prompt, connection_id => 'us.conn') FROM orders;\nEND;\n"
	assert.Empty(t, semanticErrors("untitled:cb13_ai_valid.sql", validAI))

	// 3. Invalid column in AI.GENERATE inside BEGIN...END must report the real
	// unrecognized column error rather than a bogus "Expected end of input".
	badAI := "BEGIN\n  SELECT AI.GENERATE(bogus_col, connection_id => 'us.conn') FROM orders;\nEND;\n"
	msgs := semanticErrors("untitled:cb13_ai_bad.sql", badAI)
	require.Len(t, msgs, 1)
	assert.Contains(t, msgs[0], "bogus_col")
	assert.NotContains(t, msgs[0], "Expected end of input")
}

// TestEngineDocumentByteSizeBounds checks QA5: OpenDocument, ChangeDocument,
// and ApplyChanges accept documents at MaxDocumentBytes and reject documents
// exceeding it with ErrDocumentTooLarge naming the cap without corrupting state.
func TestEngineDocumentByteSizeBounds(t *testing.T) {
	t.Parallel()

	eng := newStage4BEngine(t)

	// Under/at the real 16 MiB cap (single comment scans quickly).
	atLimit := "-- " + strings.Repeat("a", MaxDocumentBytes-3)
	require.Len(t, atLimit, MaxDocumentBytes)

	const uriOK = "untitled:at_limit.sql"
	require.NoError(t, eng.OpenDocument(uriOK, atLimit, 1, nil))

	gotText, ok := eng.DocumentText(uriOK)
	require.True(t, ok)
	assert.Len(t, gotText, MaxDocumentBytes)

	// One byte over the real 16 MiB cap fails cleanly and names the limit.
	overLimit := atLimit + "x"
	const uriBig = "untitled:over_limit.sql"
	err := eng.OpenDocument(uriBig, overLimit, 1, nil)
	require.ErrorIs(t, err, ErrDocumentTooLarge)
	assert.Contains(t, err.Error(), strconv.Itoa(MaxDocumentBytes))
	_, opened := eng.DocumentText(uriBig)
	assert.False(t, opened, "rejected document must not be registered")

	// Incremental ChangeDocument and ApplyChanges crossing the cap must reject
	// atomically without mutating the document's existing content.
	const uriEdit = "untitled:edit_limit.sql"
	eng.maxDocBytes = 32
	require.NoError(t, eng.OpenDocument(uriEdit, "SELECT 1;", 1, nil))

	// Exact 32 bytes succeeds via ChangeDocument.
	pad := strings.Repeat(" ", 32-len("SELECT 1;"))
	endPos := syntax.Position{Line: 0, Character: len("SELECT 1;")}
	require.NoError(t, eng.ChangeDocument(uriEdit, 2, []syntax.TextChange{
		{Range: &syntax.Range{Start: endPos, End: endPos}, Text: pad},
	}))
	cur, ok := eng.DocumentText(uriEdit)
	require.True(t, ok)
	assert.Len(t, cur, 32)

	// Adding 1 byte via ChangeDocument fails and keeps existing 32-byte text.
	end32 := syntax.Position{Line: 0, Character: 32}
	err = eng.ChangeDocument(uriEdit, 3, []syntax.TextChange{
		{Range: &syntax.Range{Start: end32, End: end32}, Text: "x"},
	})
	require.ErrorIs(t, err, ErrDocumentTooLarge)
	assert.Contains(t, err.Error(), "32")
	curAfter, _ := eng.DocumentText(uriEdit)
	assert.Equal(t, cur, curAfter)

	// Adding 1 byte via ApplyChanges also fails atomically.
	err = eng.ApplyChanges(uriEdit, 4, []syntax.TextChange{{Text: strings.Repeat("a", 33)}})
	require.ErrorIs(t, err, ErrDocumentTooLarge)
	assert.Contains(t, err.Error(), "32")
	curAfterApply, _ := eng.DocumentText(uriEdit)
	assert.Equal(t, cur, curAfterApply)
}

// TestEnginePinnedWASMAndStatementLimitBounds checks QA5 paired under/over
// bounds for pinned WASM statement handles and parsed statements per document.
func TestEnginePinnedWASMAndStatementLimitBounds(t *testing.T) {
	eng := newStage4BEngine(t)
	assert.Equal(t, maxPinnedWASMHandlesPerDoc, eng.maxPinnedWASMHandles())
	assert.Equal(t, maxParsedStatementsPerDoc, eng.maxParsedStatements())

	eng.maxPinnedWASM = 3
	eng.maxParsedStmts = 6

	makeDoc := func(n int) string {
		var b strings.Builder
		for i := range n {
			fmt.Fprintf(&b, "SELECT %d AS c%d;\n", i, i)
		}

		return b.String()
	}

	// Control: 3 statements (at pinned cap) keep WASM handles on all 3 and do not truncate.
	const uriUnder = "untitled:pinned_under.sql"
	require.NoError(t, eng.OpenDocument(uriUnder, makeDoc(3), 1, nil))
	entryUnder, snapUnder, err := eng.ensureSnapshot(uriUnder)
	require.NoError(t, err)
	assert.False(t, snapUnder.StatementsTruncated)
	require.Len(t, snapUnder.Statements, 3)

	entryUnder.mu.Lock()
	pinnedAST, pinnedRes := 0, 0
	for _, c := range entryUnder.astCache {
		if c.hasWASM() {
			pinnedAST++
		}
	}
	for _, r := range entryUnder.resolvedCache {
		if r.hasWASM() {
			pinnedRes++
		}
	}
	entryUnder.mu.Unlock()
	assert.Equal(t, 3, pinnedAST)
	assert.Equal(t, 3, pinnedRes)

	// Over pinned cap (5 statements > 3 pinned, <= 6 max parsed):
	// all 5 parse and retain pure-Go FlatAST/FlatResolved, while pinned WASM handles <= 3.
	const uriOverPin = "untitled:pinned_over.sql"
	require.NoError(t, eng.OpenDocument(uriOverPin, makeDoc(5), 1, nil))
	entryOver, snapOver, err := eng.ensureSnapshot(uriOverPin)
	require.NoError(t, err)
	assert.False(t, snapOver.StatementsTruncated)
	require.Len(t, snapOver.Statements, 5)
	for i, st := range snapOver.Statements {
		assert.NotNil(t, st.FlatAST, "statement %d retains FlatAST", i)
		assert.NotEmpty(t, st.FlatResolved, "statement %d retains FlatResolved", i)
	}

	entryOver.mu.Lock()
	pinnedAST, pinnedRes = 0, 0
	for _, c := range entryOver.astCache {
		if c.hasWASM() {
			pinnedAST++
		}
	}
	for _, r := range entryOver.resolvedCache {
		if r.hasWASM() {
			pinnedRes++
		}
	}
	entryOver.mu.Unlock()
	assert.LessOrEqual(t, pinnedAST, 3, "pinned AST WASM handles capped")
	assert.LessOrEqual(t, pinnedRes, 3, "pinned Resolved WASM handles capped")

	// Over maxParsedStmts (8 statements > 6): stops at 6 and emits visible warning naming the cap.
	const uriOverStmts = "untitled:stmts_over.sql"
	require.NoError(t, eng.OpenDocument(uriOverStmts, makeDoc(8), 1, nil))
	_, snapTrunc, err := eng.ensureSnapshot(uriOverStmts)
	require.NoError(t, err)
	assert.True(t, snapTrunc.StatementsTruncated)
	assert.Len(t, snapTrunc.Statements, 6)

	diags, err := eng.Diagnostics(t.Context(), uriOverStmts)
	require.NoError(t, err)
	var foundLimitDiag bool
	for _, d := range diags {
		if d.Code == DiagCodeStatementLimit {
			foundLimitDiag = true
			assert.Equal(t, SeverityWarning, d.Severity)
			assert.Contains(t, d.Message, "6")
		}
	}
	assert.True(t, foundLimitDiag, "expected visible warning diagnostic naming the statement limit")
}
