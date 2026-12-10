package analysis_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/analysis"
	"github.com/paulourio/bqlang/internal/syntax"
)

func newReproEngine(t *testing.T, apiEnabled bool) (*catalog.Store, *analysis.Engine) {
	t.Helper()

	opts := bqconfig.DefaultLSPOptions()
	opts.BigQueryAPIEnabled = apiEnabled
	opts.DefaultProject = "my-proj"
	opts.DefaultDataset = "analytics"
	opts.CacheDir = ""

	store, err := catalog.NewStore(opts)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	store.PutTable(&catalog.TableMeta{
		Ref:  catalog.TableRef{Project: "my-proj", Dataset: "analytics", Table: "orders"},
		Type: catalog.TableTypeTable,
		Schema: []catalog.ColumnMeta{
			{Name: "id", Type: "INT64"},
			{Name: "user_id", Type: "INT64"},
			{Name: "amount", Type: "NUMERIC"},
		},
	})
	store.PutTable(&catalog.TableMeta{
		Ref:  catalog.TableRef{Project: "my-proj", Dataset: "analytics", Table: "customers"},
		Type: catalog.TableTypeTable,
		Schema: []catalog.ColumnMeta{
			{Name: "cid", Type: "INT64"},
			{Name: "cname", Type: "STRING"},
		},
	})
	store.PutTable(&catalog.TableMeta{
		Ref:  catalog.TableRef{Project: "my-proj", Dataset: "analytics", Table: "dst"},
		Type: catalog.TableTypeTable,
		Schema: []catalog.ColumnMeta{
			{Name: "id", Type: "INT64"},
		},
	})
	store.PutTable(&catalog.TableMeta{
		Ref:  catalog.TableRef{Project: "ext-proj", Dataset: "prod", Table: "events"},
		Type: catalog.TableTypeTable,
		Schema: []catalog.ColumnMeta{
			{Name: "prod_event_id", Type: "STRING"},
			{Name: "prod_ts", Type: "TIMESTAMP"},
		},
	})

	eng, err := analysis.NewEngine(store, opts)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	return store, eng
}

func reproPosAfter(t *testing.T, src, needle string) syntax.Position {
	t.Helper()
	idx := strings.Index(src, needle)
	if idx < 0 {
		t.Fatalf("needle %q not found", needle)
	}

	return syntax.NewLineIndex(src).PositionAt(idx + len(needle))
}

func reproPosAt(t *testing.T, src, needle string) syntax.Position {
	t.Helper()
	idx := strings.Index(src, needle)
	if idx < 0 {
		t.Fatalf("needle %q not found", needle)
	}

	return syntax.NewLineIndex(src).PositionAt(idx)
}

func reproLabels(cl *analysis.CompletionList) []string {
	if cl == nil {
		return nil
	}
	out := make([]string, 0, len(cl.Items))
	for _, it := range cl.Items {
		out = append(out, it.Label)
	}

	return out
}

func reproFieldLabels(cl *analysis.CompletionList) []string {
	if cl == nil {
		return nil
	}
	var out []string
	for _, it := range cl.Items {
		if it.Kind == analysis.CompletionKindField {
			out = append(out, it.Label)
		}
	}

	return out
}

func TestRepro_A2_InlineCompleteUnescapedBacktickAndBackslashColumns(t *testing.T) {
	store, eng := newReproEngine(t, false)
	store.PutTable(&catalog.TableMeta{
		Ref:  catalog.TableRef{Project: "my-proj", Dataset: "analytics", Table: "special_cols"},
		Type: catalog.TableTypeTable,
		Schema: []catalog.ColumnMeta{
			{Name: "id", Type: "INT64"},
			{Name: "a`b", Type: "STRING"},
			{Name: `c\z`, Type: "STRING"},
		},
	})

	const prefix = "INSERT INTO special_cols ("
	const uri = "file:///repro_a2.sql"
	if err := eng.OpenDocument(uri, prefix, 1, nil); err != nil {
		t.Fatalf("OpenDocument: %v", err)
	}

	suggs, err := eng.InlineComplete(t.Context(), uri, reproPosAfter(t, prefix, "("))
	if err != nil || len(suggs) == 0 {
		t.Fatalf("InlineComplete: err=%v suggs=%v", err, suggs)
	}

	completed := prefix + suggs[0].Text + " VALUES (1, 'x', 'y');"
	const checkURI = "file:///repro_a2_check.sql"
	if openErr := eng.OpenDocument(checkURI, completed, 1, nil); openErr != nil {
		t.Fatalf("OpenDocument check: %v", openErr)
	}

	diags, err := eng.Diagnostics(t.Context(), checkURI)
	if err != nil {
		t.Fatalf("Diagnostics: %v", err)
	}
	for _, d := range diags {
		if d.Code == "syntax" {
			t.Fatalf("InlineComplete suggested %q producing invalid SQL %q: %s", suggs[0].Text, completed, d.Message)
		}
	}
}

func TestRepro_A3_CompletionTempTableHijackAndStaleSchema(t *testing.T) {
	_, eng := newReproEngine(t, false)
	ctx := t.Context()

	// 1. 3-part permanent catalog table hijacked by a temp table declared AFTER the query.
	const hijackSQL = "SELECT e. FROM `ext-proj`.prod.events AS e;\nCREATE TEMP TABLE events (only_temp INT64);"
	const hijackURI = "file:///repro_a3_hijack.sql"
	if err := eng.OpenDocument(hijackURI, hijackSQL, 1, nil); err != nil {
		t.Fatalf("OpenDocument: %v", err)
	}
	clHijack, err := eng.Complete(ctx, hijackURI, reproPosAfter(t, hijackSQL, "SELECT e."))
	if err != nil {
		t.Fatalf("Complete hijack: %v", err)
	}
	gotHijack := reproLabels(clHijack)

	// 2. CREATE OR REPLACE TEMP TABLE serves stale old_col instead of new_col.
	const replaceSQL = "CREATE TEMP TABLE tmp (old_col INT64);\nCREATE OR REPLACE TEMP TABLE tmp (new_col STRING);\nSELECT t. FROM tmp AS t;"
	const replaceURI = "file:///repro_a3_replace.sql"
	if openErr := eng.OpenDocument(replaceURI, replaceSQL, 1, nil); openErr != nil {
		t.Fatalf("OpenDocument: %v", openErr)
	}
	clReplace, err := eng.Complete(ctx, replaceURI, reproPosAfter(t, replaceSQL, "SELECT t."))
	if err != nil {
		t.Fatalf("Complete replace: %v", err)
	}
	gotReplace := reproLabels(clReplace)

	// 3. ALTER TABLE ADD COLUMN serves stale schema missing col_b.
	const alterSQL = "CREATE TEMP TABLE tmp (col_a INT64);\nALTER TABLE tmp ADD COLUMN col_b STRING;\nSELECT t. FROM tmp AS t;"
	const alterURI = "file:///repro_a3_alter.sql"
	if openErr := eng.OpenDocument(alterURI, alterSQL, 1, nil); openErr != nil {
		t.Fatalf("OpenDocument: %v", openErr)
	}
	clAlter, err := eng.Complete(ctx, alterURI, reproPosAfter(t, alterSQL, "SELECT t."))
	if err != nil {
		t.Fatalf("Complete alter: %v", err)
	}
	gotAlter := reproLabels(clAlter)

	if !slices.Contains(gotHijack, "prod_event_id") || slices.Contains(gotHijack, "only_temp") {
		t.Errorf("3-part permanent table ext-proj.prod.events hijacked by later temp table: got %v, want [prod_event_id prod_ts]", gotHijack)
	}
	if !slices.Contains(gotReplace, "new_col") || slices.Contains(gotReplace, "old_col") {
		t.Errorf("CREATE OR REPLACE TEMP TABLE returned stale schema: got %v, want [new_col]", gotReplace)
	}
	if !slices.Contains(gotAlter, "col_b") {
		t.Errorf("ALTER TABLE ADD COLUMN omitted added column col_b: got %v, want [col_a col_b]", gotAlter)
	}
}

func TestRepro_A4_PipeCompletionScopeBugs(t *testing.T) {
	_, eng := newReproEngine(t, false)
	ctx := t.Context()

	// 1. Subquery inside pipe stage loses inner FROM table columns.
	const subqSQL = "FROM orders\n|> RENAME user_id AS uid\n|> WHERE EXISTS (SELECT  FROM customers)"
	_ = eng.OpenDocument("file:///a4_subq.sql", subqSQL, 1, nil)
	clSubq, _ := eng.Complete(ctx, "file:///a4_subq.sql", reproPosAfter(t, subqSQL, "EXISTS (SELECT "))
	if got := reproFieldLabels(clSubq); !slices.Contains(got, "cid") {
		t.Errorf("pipe subquery lost inner table customers columns: got %v, want cid and cname", got)
	}

	// 2. |> JOIN rhs ON | loses joined RHS table columns.
	const joinSQL = "FROM orders\n|> JOIN customers AS c ON "
	_ = eng.OpenDocument("file:///a4_join.sql", joinSQL, 1, nil)
	clJoin, _ := eng.Complete(ctx, "file:///a4_join.sql", reproPosAfter(t, joinSQL, "ON "))
	if got := reproFieldLabels(clJoin); !slices.Contains(got, "cid") {
		t.Errorf("pipe JOIN ON omitted joined table customers columns: got %v", got)
	}

	// 3. |> AS aliased |> SELECT aliased.| returns empty.
	const asSQL = "FROM orders\n|> EXTEND id + 1 AS next_id\n|> AS aliased\n|> SELECT aliased."
	_ = eng.OpenDocument("file:///a4_as.sql", asSQL, 1, nil)
	clAs, _ := eng.Complete(ctx, "file:///a4_as.sql", reproPosAfter(t, asSQL, "SELECT aliased."))
	if got := reproLabels(clAs); !slices.Contains(got, "next_id") {
		t.Errorf("pipe |> AS aliased |> SELECT aliased. returned %v, want [id user_id amount next_id]", got)
	}

	// 4. Qualified alias after |> RENAME / |> DROP returns dropped/unrenamed columns.
	const qualSQL = "FROM orders AS o\n|> RENAME user_id AS uid\n|> DROP amount\n|> SELECT o."
	_ = eng.OpenDocument("file:///a4_qual.sql", qualSQL, 1, nil)
	clQual, _ := eng.Complete(ctx, "file:///a4_qual.sql", reproPosAfter(t, qualSQL, "SELECT o."))
	if got := reproLabels(clQual); !slices.Contains(got, "uid") || slices.Contains(got, "amount") {
		t.Errorf("qualified alias after |> RENAME / |> DROP returned stale columns %v, want [id uid]", got)
	}

	// 5. Pipe inside CTE and CREATE TEMP TABLE AS fails prefix analysis and misses renamed uid.
	const cteSQL = "WITH c AS (\n  FROM orders\n  |> RENAME user_id AS uid\n  |> SELECT \n)\nSELECT * FROM c"
	_ = eng.OpenDocument("file:///a4_cte.sql", cteSQL, 1, nil)
	clCTE, _ := eng.Complete(ctx, "file:///a4_cte.sql", reproPosAfter(t, cteSQL, "|> SELECT "))
	if got := reproFieldLabels(clCTE); !slices.Contains(got, "uid") {
		t.Errorf("pipe inside CTE missed renamed column uid: got %v", got)
	}
}

func TestRepro_A5_ForLoopRecordDotCompletionBroken(t *testing.T) {
	_, eng := newReproEngine(t, false)

	const sql = "FOR rec IN (SELECT id AS loop_id, 'ok' AS loop_tag FROM orders) DO\n  SELECT rec.\nEND FOR;"
	const uri = "file:///repro_a5.sql"
	if err := eng.OpenDocument(uri, sql, 1, nil); err != nil {
		t.Fatalf("OpenDocument: %v", err)
	}

	cl, err := eng.Complete(t.Context(), uri, reproPosAfter(t, sql, "SELECT rec."))
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	got := reproLabels(cl)
	if !slices.Contains(got, "loop_id") || !slices.Contains(got, "loop_tag") || slices.Contains(got, "ABS") || slices.Contains(got, "SELECT") {
		t.Fatalf("FOR loop record dot-completion rec. returned %d items (has loop_id=%v, loop_tag=%v, ABS=%v, SELECT=%v), want only [loop_id loop_tag]",
			len(got),
			slices.Contains(got, "loop_id"),
			slices.Contains(got, "loop_tag"),
			slices.Contains(got, "ABS"),
			slices.Contains(got, "SELECT"),
		)
	}
}

func TestRepro_A6_DocumentTablesAlterLoadDataAndSnapshotRoles(t *testing.T) {
	_, eng := newReproEngine(t, false)
	ctx := t.Context()

	doc := "ALTER TABLE dst ADD COLUMN extra STRING;\n" +
		"LOAD DATA INTO dst FROM FILES (format = 'CSV', uris = ['gs://bucket/f.csv']);\n" +
		"CREATE SNAPSHOT TABLE snap_dst CLONE orders;\n"

	const uri = "file:///repro_a6.sql"
	if err := eng.OpenDocument(uri, doc, 1, nil); err != nil {
		t.Fatalf("OpenDocument: %v", err)
	}

	res, err := eng.DocumentTables(ctx, uri, nil)
	if err != nil {
		t.Fatalf("DocumentTables: %v", err)
	}

	var got []string
	for _, e := range res.Tables {
		got = append(got, fmt.Sprintf("stmt=%d role=%s ref=%s", e.Statement, e.Role, e.Ref.FullName()))
	}

	want := []string{
		"stmt=0 role=write ref=my-proj.analytics.dst",
		"stmt=1 role=write ref=my-proj.analytics.dst",
		"stmt=2 role=write ref=my-proj.analytics.snap_dst",
		"stmt=2 role=read ref=my-proj.analytics.orders",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("DocumentTables mismatch:\n got: %v\nwant: %v", got, want)
	}
}

func TestRepro_A7_DryRunTargetsStripsTempFunctionsAndTVFs(t *testing.T) {
	_, eng := newReproEngine(t, true)

	const sql = "CREATE TEMP FUNCTION add_one(x INT64) RETURNS INT64 AS (x + 1);\nSELECT add_one(id) FROM orders;"
	const uri = "file:///repro_a7.sql"
	if err := eng.OpenDocument(uri, sql, 1, nil); err != nil {
		t.Fatalf("OpenDocument: %v", err)
	}

	_, _, targets, ok := eng.DryRunTargetSpecs(uri)
	if !ok || len(targets) == 0 {
		t.Fatalf("DryRunTargetSpecs returned ok=%v targets=%v", ok, targets)
	}

	if !strings.Contains(targets[0].SQL, "CREATE TEMP FUNCTION") {
		t.Fatalf("DryRunTargetSpecs stripped CREATE TEMP FUNCTION declaration, sending standalone query %q that BigQuery rejects with Function not found: add_one", targets[0].SQL)
	}
}

func TestRepro_A8_ErrorSystemVariableAllowedOutsideExceptionHandler(t *testing.T) {
	_, eng := newReproEngine(t, false)

	const sql = "SELECT @@error.message AS msg;"
	const uri = "file:///repro_a8.sql"
	if err := eng.OpenDocument(uri, sql, 1, nil); err != nil {
		t.Fatalf("OpenDocument: %v", err)
	}

	diags, err := eng.Diagnostics(t.Context(), uri)
	if err != nil {
		t.Fatalf("Diagnostics: %v", err)
	}
	for _, d := range diags {
		if d.Code == "semantic" {
			return
		}
	}
	t.Fatalf("expected semantic error diagnostic for @@error.message outside EXCEPTION WHEN ERROR THEN handler, got diagnostics=%v", diags)
}

func TestRepro_A9_WithExpressionVariablesHoverDefinitionCompletion(t *testing.T) {
	_, eng := newReproEngine(t, false)
	ctx := t.Context()

	const sql = "SELECT WITH(x AS id + 1, y AS x * 2, y + x) AS res FROM orders;"
	const uri = "file:///repro_a9.sql"
	if err := eng.OpenDocument(uri, sql, 1, nil); err != nil {
		t.Fatalf("OpenDocument: %v", err)
	}

	posXRef := reproPosAt(t, sql, "x * 2")
	defs, err := eng.Definition(ctx, uri, posXRef)
	if err != nil {
		t.Fatalf("Definition: %v", err)
	}
	if len(defs) == 0 {
		t.Errorf("Definition on WITH() variable x in 'x * 2' returned no location")
	}

	hov, err := eng.Hover(ctx, uri, posXRef)
	if err != nil {
		t.Fatalf("Hover: %v", err)
	}
	if hov == nil || strings.Contains(hov.Contents.Value, "Function `*`") {
		val := "<nil>"
		if hov != nil {
			val = hov.Contents.Value
		}
		t.Errorf("Hover on WITH() variable x in 'x * 2' returned operator card %q instead of variable x INT64", val)
	}

	const compSQL = "SELECT WITH(x AS id + 1, y AS ) FROM orders;"
	const compURI = "file:///repro_a9_comp.sql"
	_ = eng.OpenDocument(compURI, compSQL, 1, nil)
	cl, _ := eng.Complete(ctx, compURI, reproPosAfter(t, compSQL, "y AS "))
	if !slices.Contains(reproLabels(cl), "x") {
		t.Errorf("Complete inside WITH(x AS id + 1, y AS |) omitted bound variable x")
	}
}

func TestRepro_A10_TableFunctionCompletionDocumentSymbolsAndDefinition(t *testing.T) {
	_, eng := newReproEngine(t, false)
	ctx := t.Context()

	// 1. Exclusive statement completion after "CREATE TEMP " omits "TABLE FUNCTION".
	const headSQL = "CREATE TEMP "
	_ = eng.OpenDocument("file:///repro_a10_head.sql", headSQL, 1, nil)
	clHead, _ := eng.Complete(ctx, "file:///repro_a10_head.sql", reproPosAfter(t, headSQL, "CREATE TEMP "))
	if got := reproLabels(clHead); !slices.Contains(got, "TABLE FUNCTION") {
		t.Errorf("Complete after 'CREATE TEMP ' omitted 'TABLE FUNCTION': got %v", got)
	}

	// 2. DocumentSymbols omits CREATE TEMP TABLE FUNCTION (while leaking internal CTEs),
	// and Go to Definition returns [] on calls to local UDFs and TVFs.
	const scriptSQL = "CREATE TEMP FUNCTION add_one(x INT64) RETURNS INT64 AS (x + 1);\n" +
		"CREATE TEMP TABLE FUNCTION my_tvf(y INT64) AS (\n" +
		"  WITH internal_cte AS (SELECT id FROM orders)\n" +
		"  SELECT id, y AS bonus FROM internal_cte\n" +
		");\n" +
		"SELECT add_one(id) AS a, bonus FROM my_tvf(10);"
	const scriptURI = "file:///repro_a10_script.sql"
	_ = eng.OpenDocument(scriptURI, scriptSQL, 1, nil)

	syms, _ := eng.DocumentSymbols(ctx, scriptURI)
	var symNames []string
	for _, s := range syms {
		symNames = append(symNames, s.Name)
	}
	if !slices.Contains(symNames, "my_tvf") {
		t.Errorf("DocumentSymbols omitted CREATE TEMP TABLE FUNCTION my_tvf (and leaked internal CTEs): got top-level symbols %v", symNames)
	}

	defFn, _ := eng.Definition(ctx, scriptURI, reproPosAt(t, scriptSQL, "add_one(id)"))
	defTVF, _ := eng.Definition(ctx, scriptURI, reproPosAt(t, scriptSQL, "my_tvf(10)"))
	if len(defFn) == 0 || len(defTVF) == 0 {
		t.Errorf("Definition on local routines returned defFn=%v, defTVF=%v (want declaration locations for both)", defFn, defTVF)
	}
}

func TestRepro_A11_DocumentTablesIgnoresDocumentOptionsDefaultsOnSharedStore(t *testing.T) {
	sharedOpts := bqconfig.DefaultLSPOptions()
	sharedOpts.BigQueryAPIEnabled = false
	sharedOpts.DefaultProject = ""
	sharedOpts.DefaultDataset = ""

	sharedStore, err := catalog.NewStore(sharedOpts)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	t.Cleanup(func() { _ = sharedStore.Close() })

	sharedStore.PutTable(&catalog.TableMeta{
		Ref:    catalog.TableRef{Project: "doc-proj", Dataset: "doc_ds", Table: "orders"},
		Type:   catalog.TableTypeTable,
		Schema: []catalog.ColumnMeta{{Name: "order_col", Type: "INT64"}},
	})

	eng, err := analysis.NewEngine(sharedStore, sharedOpts)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	docOpts := bqconfig.DefaultLSPOptions()
	docOpts.BigQueryAPIEnabled = false
	docOpts.DefaultProject = "doc-proj"
	docOpts.DefaultDataset = "doc_ds"

	const sql = "SELECT o. FROM orders AS o;"
	const uri = "file:///repro_a11.sql"
	if openErr := eng.OpenDocument(uri, sql, 1, &analysis.DocumentConfig{
		Store:   sharedStore,
		Options: docOpts,
	}); openErr != nil {
		t.Fatalf("OpenDocument: %v", openErr)
	}

	cl, _ := eng.Complete(t.Context(), uri, reproPosAfter(t, sql, "SELECT o."))
	dt, err := eng.DocumentTables(t.Context(), uri, nil)
	if err != nil {
		t.Fatalf("DocumentTables: %v", err)
	}

	if len(dt.Tables) != 1 || dt.Tables[0].Ref.FullName() != "doc-proj.doc_ds.orders" || dt.Tables[0].Meta == nil {
		gotRef := "<empty>"
		hasMeta := false
		if len(dt.Tables) > 0 {
			gotRef = dt.Tables[0].Ref.FullName()
			hasMeta = dt.Tables[0].Meta != nil
		}
		t.Fatalf("Complete(o.) resolved doc-proj.doc_ds.orders columns %v, but DocumentTables ignored DocumentConfig.Options defaults and returned ref=%q meta=%v",
			reproLabels(cl), gotRef, hasMeta)
	}
}
