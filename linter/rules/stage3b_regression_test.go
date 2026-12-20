package rules_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/goccy/go-googlesql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/sqlir"
	"github.com/paulourio/bqlang/internal/syntax"
	"github.com/paulourio/bqlang/internal/wasm"
	"github.com/paulourio/bqlang/linter/rules"
)

func setupStage3BTestStore(t *testing.T) *catalog.Store {
	t.Helper()

	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "proj"
	opts.DefaultDataset = "ds"
	opts.BigQueryAPIEnabled = false

	store, err := catalog.NewStore(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	usersMeta := &catalog.TableMeta{
		Ref:  catalog.TableRef{Project: "proj", Dataset: "ds", Table: "users"},
		Type: catalog.TableTypeTable,
		Schema: []catalog.ColumnMeta{
			{Name: "user_id", Type: "INT64", Mode: catalog.ModeRequired},
			{Name: "users", Type: "STRING", Mode: catalog.ModeNullable},
			{Name: "country", Type: "STRING", Mode: catalog.ModeNullable},
			{
				Name: "info",
				Type: "STRUCT",
				Mode: catalog.ModeNullable,
				Fields: []catalog.ColumnMeta{
					{Name: "country", Type: "STRING", Mode: catalog.ModeNullable},
				},
			},
		},
	}
	usersMeta.Normalize(usersMeta.Ref)
	store.PutTable(usersMeta)

	ordersMeta := &catalog.TableMeta{
		Ref:  catalog.TableRef{Project: "proj", Dataset: "ds", Table: "orders_tbl"},
		Type: catalog.TableTypeTable,
		Schema: []catalog.ColumnMeta{
			{Name: "order_id", Type: "INT64", Mode: catalog.ModeRequired},
			{Name: "user_id", Type: "INT64", Mode: catalog.ModeRequired},
		},
	}
	ordersMeta.Normalize(ordersMeta.Ref)
	store.PutTable(ordersMeta)

	return store
}

func runSingleRuleWithScriptVars(
	t *testing.T,
	code, stmtSQL string,
	store *catalog.Store,
	opts bqconfig.RuleOptions,
	scriptVars map[string]struct{},
) []rules.Finding {
	t.Helper()

	require.NoError(t, wasm.Init())
	po, err := wasm.NewParserOptions()
	require.NoError(t, err)

	var (
		ao *googlesql.AnalyzerOptions
		tf *googlesql.TypeFactory
	)
	if store != nil {
		ao, tf, err = wasm.NewAnalyzerOptions()
		require.NoError(t, err)
	}

	tokens, mask := syntax.ScanWithFlags(stmtSQL)

	type irPair struct {
		flatAST *sqlir.FlatAST
		fr      *sqlir.FlatResolved
	}

	ir, err := wasm.WithLockErr(func() (irPair, error) {
		resLoc, rErr := googlesql.NewParseResumeLocationFromString(stmtSQL)
		if rErr != nil {
			return irPair{}, rErr
		}

		pOut, pErr := googlesql.ParseNextScriptStatement(resLoc, po)
		if pErr != nil {
			return irPair{}, pErr
		}

		astStmt, sErr := pOut.Statement()
		if sErr != nil {
			return irPair{}, sErr
		}

		flatAST, fErr := sqlir.ExtractFlatASTLocked(stmtSQL, astStmt, tokens, mask)
		if fErr != nil {
			return irPair{}, fErr
		}

		var fr *sqlir.FlatResolved
		if store != nil {
			cat, catErr := catalog.NewCatalogForAnalysis(store, nil, nil)
			if catErr != nil {
				return irPair{}, catErr
			}

			aOut, aErr := googlesql.AnalyzeStatementFromParserAST(astStmt, ao, stmtSQL, cat.GoogleSQLCatalog(), tf)
			if aErr == nil && aOut != nil {
				fr, _ = sqlir.ExtractFlatResolvedOutputLocked(stmtSQL, flatAST, aOut, cat)
			}
		}

		return irPair{flatAST: flatAST, fr: fr}, nil
	})
	wasm.MaybeNudgeGC()
	require.NoError(t, err, "SQL: %s", stmtSQL)

	var binding rules.RuleBinding
	found := false
	for _, b := range rules.BuiltinRules() {
		if b.Code == code {
			binding = b
			found = true

			break
		}
	}
	require.True(t, found)
	require.NotNil(t, binding.CheckASTNode)

	var findings []rules.Finding
	astCtx := rules.NewASTContext(stmtSQL, ir.flatAST, ir.fr, nil, func(c string) bqconfig.RuleOptions {
		if strings.EqualFold(c, code) {
			return opts
		}

		return nil
	}, func(f rules.Finding) {
		if f.Code == "" {
			f.Code = code
		}

		findings = append(findings, f)
	})
	astCtx.ScriptVars = scriptVars
	astCtx.SetCurrentCode(code)

	for i := range ir.flatAST.Nodes {
		if slices.Contains(binding.ASTKinds, ir.flatAST.Kind(uint32(i))) {
			binding.CheckASTNode(astCtx, uint32(i))
		}
	}

	return findings
}

func runScriptRuleOnSrc(t *testing.T, code, src string) []rules.Finding {
	t.Helper()

	require.NoError(t, wasm.Init())
	po, err := wasm.NewParserOptions()
	require.NoError(t, err)

	tokens, _ := syntax.ScanWithFlags(src)
	spans := syntax.SplitStatements(src, tokens)

	stmts := make([]rules.ScriptStmt, 0, len(spans))
	for _, sp := range spans {
		stmtSQL := src[sp.Start:sp.End]
		if strings.TrimSpace(stmtSQL) == "" {
			continue
		}

		stTokens, stMask := syntax.ScanWithFlags(stmtSQL)
		flat, pErr := wasm.WithLockErr(func() (*sqlir.FlatAST, error) {
			loc, lErr := googlesql.NewParseResumeLocationFromString(stmtSQL)
			if lErr != nil {
				return nil, lErr
			}

			out, err := googlesql.ParseNextScriptStatement(loc, po)
			if err != nil {
				return nil, err
			}

			stmt, sErr := out.Statement()
			if sErr != nil {
				return nil, sErr
			}

			return sqlir.ExtractFlatASTLocked(stmtSQL, stmt, stTokens, stMask)
		})
		wasm.MaybeNudgeGC()
		require.NoError(t, pErr, "stmtSQL: %s", stmtSQL)

		bSpan := syntax.ByteSpan{Start: sp.Start, End: sp.End}
		stmts = append(stmts, rules.ScriptStmt{
			SQL:        stmtSQL,
			ShadowSpan: bSpan,
			OrigSpan:   bSpan,
			FlatAST:    flat,
		})
	}

	var binding rules.RuleBinding
	found := false
	for _, b := range rules.BuiltinRules() {
		if b.Code == code {
			binding = b
			found = true

			break
		}
	}
	require.True(t, found)
	require.NotNil(t, binding.CheckScript)

	var findings []rules.Finding
	ctx := &rules.ScriptContext{
		FilePath:    "script.sql",
		Source:      src,
		Statements:  stmts,
		CurrentCode: code,
		RuleOptsFn:  func(string) bqconfig.RuleOptions { return nil },
		ReportFn: func(f rules.Finding) {
			if f.Code == "" {
				f.Code = code
			}

			findings = append(findings, f)
		},
	}
	binding.CheckScript(ctx)

	return findings
}

func applyEditsToSQL(src string, edits []rules.EditSpec) string {
	sorted := slices.Clone(edits)
	slices.SortFunc(sorted, func(a, b rules.EditSpec) int {
		if a.Start != b.Start {
			return b.Start - a.Start
		}

		return b.End - a.End
	})

	out := src
	for _, e := range sorted {
		out = out[:e.Start] + e.NewText + out[e.End:]
	}

	return out
}

func TestStage3B_CB1_BacktickedMultiPartTablePaths(t *testing.T) {
	t.Parallel()

	store := setupStage3BTestStore(t)

	t.Run("AL05 does not mark dropping alias Safe when column matches table tail", func(t *testing.T) {
		t.Parallel()

		sql := "SELECT users FROM `proj.ds.users` AS u;"
		f := runSingleRuleOnSQL(t, "AL05", sql, store, nil, nil)
		require.Len(t, f, 1)
		require.Len(t, f[0].Fixes, 1)
		assert.Equal(t, rules.ApplicabilityUnsafe, f[0].Fixes[0].Applicability,
			"dropping AS u would expose `users` range variable and shadow STRING column `users`")
	})

	t.Run("RF02 emits trailing table segment qualifier instead of full backticked path", func(t *testing.T) {
		t.Parallel()

		sql := "SELECT country, o.order_id FROM `proj.ds.users`, `proj.ds.orders_tbl` AS o;"
		f := runSingleRuleOnSQL(t, "RF02", sql, store, nil, nil)
		require.Len(t, f, 1)
		require.Len(t, f[0].Fixes, 1)
		require.Len(t, f[0].Fixes[0].Edits, 1)
		assert.Equal(t, "users.", f[0].Fixes[0].Edits[0].NewText)
	})

	t.Run("AL04 detects duplicate implicit alias across backticked multi-part paths", func(t *testing.T) {
		t.Parallel()

		sql := "SELECT 1 FROM `proj1.ds.users`, `proj2.ds.users`;"
		f := runSingleRuleOnSQL(t, "AL04", sql, nil, nil, nil)
		assert.Len(t, f, 1)
	})

	t.Run("ST09 recognizes implicit alias of backticked multi-part table path", func(t *testing.T) {
		t.Parallel()

		sql := "SELECT users.user_id, o.order_id FROM `proj.ds.users` JOIN `proj.ds.orders_tbl` AS o ON o.user_id = users.user_id;"
		f := runSingleRuleOnSQL(t, "ST09", sql, nil, nil, nil)
		assert.Len(t, f, 1)
	})
}

func TestStage3B_CB2a_ST02PreservesOuterParens(t *testing.T) {
	t.Parallel()

	t.Run("parenthesized CASE null-check preserves outer parens in multiplication", func(t *testing.T) {
		t.Parallel()

		sql := "SELECT (CASE WHEN a + b IS NOT NULL THEN a + b END) * 2 FROM t;"
		f := runSingleRuleOnSQL(t, "ST02", sql, nil, nil, nil)
		require.Len(t, f, 1)
		require.Len(t, f[0].Fixes, 1)
		assert.Equal(t, rules.ApplicabilitySafe, f[0].Fixes[0].Applicability)
		assert.Equal(t, "SELECT (a + b) * 2 FROM t;", applyEditsToSQL(sql, f[0].Fixes[0].Edits))
	})

	t.Run("parenthesized CASE boolean preserves outer parens in comparison", func(t *testing.T) {
		t.Parallel()

		sql := "SELECT (CASE WHEN c THEN FALSE ELSE TRUE END) < flag FROM t;"
		f := runSingleRuleOnSQL(t, "ST02", sql, nil, nil, nil)
		require.Len(t, f, 1)
		require.Len(t, f[0].Fixes, 1)
		assert.Equal(t, rules.ApplicabilitySafe, f[0].Fixes[0].Applicability)
		assert.Equal(t, "SELECT (NOT COALESCE(c, FALSE)) < flag FROM t;", applyEditsToSQL(sql, f[0].Fixes[0].Edits))
	})

	t.Run("case-sensitive JSON dot access is not equated", func(t *testing.T) {
		t.Parallel()

		sql := "SELECT CASE WHEN j.Foo IS NOT NULL THEN j.foo END FROM t;"
		assert.Empty(t, runSingleRuleOnSQL(t, "ST02", sql, nil, nil, nil))
	})
}

func TestStage3B_CB3_ParenthesizedExprHasNoImplicitAlias(t *testing.T) {
	t.Parallel()

	store := setupStage3BTestStore(t)

	t.Run("AL09 does not strip alias from parenthesized expression", func(t *testing.T) {
		t.Parallel()

		assert.Empty(t, runSingleRuleOnSQL(t, "AL09", "CREATE VIEW ds.v AS SELECT (user_id) AS user_id FROM proj.ds.users;", store, nil, nil))
		assert.Empty(t, runSingleRuleOnSQL(t, "AL09", "SELECT (u.user_id) AS user_id FROM proj.ds.users AS u;", store, nil, nil))
	})

	t.Run("AL08 does not treat parenthesized expression as duplicate alias", func(t *testing.T) {
		t.Parallel()

		assert.Empty(t, runSingleRuleOnSQL(t, "AL08", "SELECT user_id, (user_id) FROM proj.ds.users;", store, nil, nil))
		assert.Empty(t, runSingleRuleOnSQL(t, "AL08", "SELECT (user_id), (user_id) FROM proj.ds.users;", store, nil, nil))
	})

	t.Run("AL03 flags unaliased parenthesized expression as anonymous", func(t *testing.T) {
		t.Parallel()

		f := runSingleRuleOnSQL(t, "AL03", "SELECT (user_id), country FROM proj.ds.users;", store, nil, nil)
		assert.Len(t, f, 1)
	})
}

func TestStage3B_CB4_RF03Shadows(t *testing.T) {
	t.Parallel()

	store := setupStage3BTestStore(t)
	unqualOpts := bqconfig.RuleOptions{"single_table_references": "unqualified"}

	t.Run("TVF parameter shadows column name", func(t *testing.T) {
		t.Parallel()

		sql := "CREATE TABLE FUNCTION ds.f(country STRING) AS SELECT u.user_id, u.country FROM proj.ds.users AS u WHERE u.country = country;"
		f := runSingleRuleOnSQL(t, "RF03", sql, store, unqualOpts, nil)
		require.NotEmpty(t, f)
		for _, diag := range f {
			if strings.Contains(diag.Message, `"country"`) {
				require.Len(t, diag.Fixes, 1)
				assert.Equal(t, rules.ApplicabilityUnsafe, diag.Fixes[0].Applicability)
			}
		}
	})

	t.Run("script DECLARE variable shadows column name", func(t *testing.T) {
		t.Parallel()

		sql := "SELECT u.user_id, u.country FROM proj.ds.users AS u;"
		f := runSingleRuleWithScriptVars(t, "RF03", sql, store, unqualOpts, map[string]struct{}{"country": {}})
		require.Len(t, f, 2)
		for _, diag := range f {
			require.Len(t, diag.Fixes, 1)
			if strings.Contains(diag.Message, `"country"`) {
				assert.Equal(t, rules.ApplicabilityUnsafe, diag.Fixes[0].Applicability)
			} else {
				assert.Equal(t, rules.ApplicabilitySafe, diag.Fixes[0].Applicability)
			}
		}
	})

	t.Run("implicit SELECT struct-field alias shadows ORDER BY column", func(t *testing.T) {
		t.Parallel()

		sql := "SELECT info.country, u.user_id FROM proj.ds.users AS u ORDER BY u.country;"
		f := runSingleRuleOnSQL(t, "RF03", sql, store, unqualOpts, nil)
		require.NotEmpty(t, f)
		foundCountry := false
		for _, diag := range f {
			if strings.Contains(diag.Message, `"country"`) {
				foundCountry = true
				require.Len(t, diag.Fixes, 1)
				assert.Equal(t, rules.ApplicabilityUnsafe, diag.Fixes[0].Applicability)
			}
		}
		assert.True(t, foundCountry)
	})

	t.Run("FOR IN loop variable shadows column name", func(t *testing.T) {
		t.Parallel()

		sql := "FOR country IN (SELECT 'US') DO SELECT u.user_id, u.country FROM proj.ds.users AS u; END FOR;"
		f := runSingleRuleOnSQL(t, "RF03", sql, nil, unqualOpts, nil)
		require.NotEmpty(t, f)
		for _, diag := range f {
			if strings.Contains(diag.Message, `"country"`) {
				require.Len(t, diag.Fixes, 1)
				assert.Equal(t, rules.ApplicabilityUnsafe, diag.Fixes[0].Applicability)
			}
		}
	})

	t.Run("outer correlated scope keeps unqualify Unsafe", func(t *testing.T) {
		t.Parallel()

		sql := "SELECT * FROM proj.ds.users AS o, (SELECT u.user_id FROM proj.ds.users AS u) AS sub;"
		f := runSingleRuleOnSQL(t, "RF03", sql, store, unqualOpts, nil)
		require.Len(t, f, 1)
		require.Len(t, f[0].Fixes, 1)
		assert.Equal(t, rules.ApplicabilityUnsafe, f[0].Fixes[0].Applicability)
	})
}

func TestStage3B_CB5_BQI004RequiresLocalColumnRef(t *testing.T) {
	t.Parallel()

	t.Run("constant DATE_TRUNC with date-part keyword does not trigger BQI004", func(t *testing.T) {
		t.Parallel()

		sql := "SELECT DATE_TRUNC(CURRENT_DATE(), MONTH) AS report_month, COUNT(*) AS cnt FROM proj.ds.users WHERE FALSE GROUP BY 1;"
		assert.Empty(t, runSingleRuleOnSQL(t, "BQI004", sql, nil, nil, nil))
	})

	t.Run("constant CAST and EXTRACT do not trigger BQI004", func(t *testing.T) {
		t.Parallel()

		assert.Empty(t, runSingleRuleOnSQL(t, "BQI004", "SELECT CAST(1 AS INT64) AS one, COUNT(*) AS cnt FROM t GROUP BY 1;", nil, nil, nil))
		assert.Empty(t, runSingleRuleOnSQL(t, "BQI004", "SELECT EXTRACT(YEAR FROM CURRENT_DATE()) AS yr, COUNT(*) AS cnt FROM t GROUP BY 1;", nil, nil, nil))
		assert.Empty(t, runSingleRuleOnSQL(t, "BQI004", "SELECT DATE_DIFF(CURRENT_DATE(), DATE '2020-01-01', DAY) AS d, COUNT(*) AS cnt FROM t GROUP BY 1;", nil, nil, nil))
	})

	t.Run("routine param and FOR loop var keep BQI004 fix Unsafe", func(t *testing.T) {
		t.Parallel()

		tvfSQL := "CREATE TABLE FUNCTION ds.f(p STRING) AS SELECT p, COUNT(*) AS cnt FROM proj.ds.users GROUP BY 1;"
		f1 := runSingleRuleOnSQL(t, "BQI004", tvfSQL, nil, nil, nil)
		for _, d := range f1 {
			for _, fx := range d.Fixes {
				assert.Equal(t, rules.ApplicabilityUnsafe, fx.Applicability)
			}
		}

		forSQL := "FOR p IN (SELECT 'a') DO SELECT p, COUNT(*) AS cnt FROM proj.ds.users GROUP BY 1; END FOR;"
		f2 := runSingleRuleOnSQL(t, "BQI004", forSQL, nil, nil, nil)
		for _, d := range f2 {
			for _, fx := range d.Fixes {
				assert.Equal(t, rules.ApplicabilityUnsafe, fx.Applicability)
			}
		}
	})

	t.Run("real column with date-part or column named month still gets Safe fix", func(t *testing.T) {
		t.Parallel()

		f1 := runSingleRuleOnSQL(t, "BQI004", "SELECT DATE_TRUNC(created_at, MONTH) AS m, COUNT(*) AS cnt FROM t GROUP BY 1;", nil, nil, nil)
		require.Len(t, f1, 1)
		assert.Equal(t, rules.ApplicabilitySafe, f1[0].Fixes[0].Applicability)

		f2 := runSingleRuleOnSQL(t, "BQI004", "SELECT month, COUNT(*) AS cnt FROM t GROUP BY 1;", nil, nil, nil)
		require.Len(t, f2, 1)
		assert.Equal(t, rules.ApplicabilitySafe, f2[0].Fixes[0].Applicability)
	})
}

func TestStage3B_CB6_BQI005RejectsParenlessFunctionRoots(t *testing.T) {
	t.Parallel()

	t.Run("paren-less CURRENT_TIMESTAMP is not turned into schema-qualified call", func(t *testing.T) {
		t.Parallel()

		sql := "SELECT STRING(TIMESTAMP_ADD(TIMESTAMP_TRUNC(CURRENT_TIMESTAMP, DAY), INTERVAL 1 HOUR)) AS ts_str;"
		f := runSingleRuleOnSQL(t, "BQI005", sql, nil, nil, nil)
		require.Len(t, f, 1)
		require.Len(t, f[0].Fixes, 1)
		fixed := applyEditsToSQL(sql, f[0].Fixes[0].Edits)
		assert.NotContains(t, fixed, "CURRENT_TIMESTAMP.TIMESTAMP_TRUNC")
		assert.Equal(t, "SELECT TIMESTAMP_TRUNC(CURRENT_TIMESTAMP, DAY).TIMESTAMP_ADD(INTERVAL 1 HOUR).STRING() AS ts_str;", fixed)
	})

	t.Run("paren-less CURRENT_DATE is not turned into schema-qualified call", func(t *testing.T) {
		t.Parallel()

		sql := "SELECT UPPER(STRING(DATE_TRUNC(CURRENT_DATE, MONTH))) AS s;"
		f := runSingleRuleOnSQL(t, "BQI005", sql, nil, nil, nil)
		require.Len(t, f, 1)
		require.Len(t, f[0].Fixes, 1)
		fixed := applyEditsToSQL(sql, f[0].Fixes[0].Edits)
		assert.NotContains(t, fixed, "CURRENT_DATE.DATE_TRUNC")
		assert.Equal(t, "SELECT DATE_TRUNC(CURRENT_DATE, MONTH).STRING().UPPER() AS s;", fixed)
	})

	t.Run("parenthesized CURRENT_TIMESTAMP() remains valid chain root", func(t *testing.T) {
		t.Parallel()

		sql := "SELECT STRING(TIMESTAMP_ADD(TIMESTAMP_TRUNC(CURRENT_TIMESTAMP(), DAY), INTERVAL 1 HOUR)) AS ts_str;"
		f := runSingleRuleOnSQL(t, "BQI005", sql, nil, nil, nil)
		require.Len(t, f, 1)
		require.Len(t, f[0].Fixes, 1)
		fixed := applyEditsToSQL(sql, f[0].Fixes[0].Edits)
		assert.Equal(t, "SELECT CURRENT_TIMESTAMP().TIMESTAMP_TRUNC(DAY).TIMESTAMP_ADD(INTERVAL 1 HOUR).STRING() AS ts_str;", fixed)
	})
}

func TestStage3B_CB22_PipeSyntaxRules(t *testing.T) {
	t.Parallel()

	store := setupStage3BTestStore(t)

	t.Run("RF02 checks pipe FROM JOIN without pipe JOIN stage", func(t *testing.T) {
		t.Parallel()

		sql := "FROM proj.ds.users AS u JOIN proj.ds.orders_tbl AS o ON u.user_id = o.user_id |> SELECT country, o.order_id;"
		f := runSingleRuleOnSQL(t, "RF02", sql, store, nil, nil)
		require.Len(t, f, 1)
		assert.Contains(t, f[0].Message, "country")
	})

	t.Run("ST11 flags unused LEFT JOIN in pipe FROM query", func(t *testing.T) {
		t.Parallel()

		sql := "FROM proj.ds.users AS u LEFT JOIN proj.ds.orders_tbl AS o ON u.user_id = o.user_id |> SELECT u.user_id;"
		f := runSingleRuleOnSQL(t, "ST11", sql, store, nil, nil)
		assert.Len(t, f, 1)

		// Without a projection stage, the joined columns flow into the output.
		noProj := "FROM proj.ds.users AS u LEFT JOIN proj.ds.orders_tbl AS o ON u.user_id = o.user_id;"
		assert.Empty(t, runSingleRuleOnSQL(t, "ST11", noProj, store, nil, nil))
	})

	t.Run("AL08 is not falsely suppressed by trailing pipe AGGREGATE under resolve", func(t *testing.T) {
		t.Parallel()

		sql := "SELECT user_id AS id, country AS ID FROM proj.ds.users |> AGGREGATE COUNT(*) AS n;"
		f := runSingleRuleOnSQL(t, "AL08", sql, store, nil, nil)
		assert.Len(t, f, 1)
	})
}

func TestStage3B_CB23_ST05AndST06(t *testing.T) {
	t.Parallel()

	t.Run("ST05 does not hoist CTE colliding with TABLE clause", func(t *testing.T) {
		t.Parallel()

		sql := "SELECT * FROM (SELECT 1 AS id) AS sub UNION ALL (TABLE sub);"
		f := runSingleRuleOnSQL(t, "ST05", sql, nil, nil, nil)
		require.Len(t, f, 1)
		assert.Empty(t, f[0].Fixes, "hoisting CTE `sub` would hijack (TABLE sub)")
	})

	t.Run("ST05 does not hoist across pipe WITH or WITH RECURSIVE self/forward refs", func(t *testing.T) {
		t.Parallel()

		recSQL := "WITH RECURSIVE a AS (SELECT 1 AS id UNION ALL SELECT id + 1 FROM (SELECT id FROM a WHERE id < 5) AS sub) SELECT * FROM a;"
		fRec := runSingleRuleOnSQL(t, "ST05", recSQL, nil, nil, nil)
		require.Len(t, fRec, 1)
		assert.Empty(t, fRec[0].Fixes, "hoisting recursive self-ref would create invalid mutual recursion")

		pipeWithSQL := "FROM t |> WITH c AS (SELECT 1 AS id) |> JOIN (SELECT * FROM c) AS sub ON TRUE;"
		fPipe := runSingleRuleOnSQL(t, "ST05", pipeWithSQL, nil, nil, nil)
		require.Len(t, fPipe, 1)
		assert.Empty(t, fPipe[0].Fixes, "hoisting across |> WITH would move subquery before CTE `c`")
	})

	t.Run("ST06 skips GROUP BY ROLLUP/CUBE/GROUPING SETS ordinals and positional DDL", func(t *testing.T) {
		t.Parallel()

		for _, sql := range []string{
			"SELECT UPPER(country) AS c, user_id FROM users GROUP BY ROLLUP(1, 2);",
			"SELECT UPPER(country) AS c, user_id FROM users GROUP BY CUBE(1, 2);",
			"SELECT UPPER(country) AS c, user_id FROM users GROUP BY GROUPING SETS((1, 2), (1));",
			"CREATE VIEW ds.v (c1, c2) AS SELECT UPPER(country), user_id FROM users;",
			"CREATE TABLE ds.t (c1 STRING, c2 INT64) AS SELECT UPPER(country), user_id FROM users;",
		} {
			assert.Empty(t, runSingleRuleOnSQL(t, "ST06", sql, nil, nil, nil), "unexpected ST06 on %s", sql)
		}
	})
}

func TestStage3B_CB24_GraphScriptAndJinja(t *testing.T) {
	t.Parallel()

	t.Run("BQG003 resets element bindings across NEXT when re-projected as scalar", func(t *testing.T) {
		t.Parallel()

		okSQL := "GRAPH g MATCH (n:Person) RETURN n.id AS n NEXT RETURN n;"
		assert.Empty(t, runSingleRuleOnSQL(t, "BQG003", okSQL, nil, nil, nil))

		badSQL := "GRAPH g MATCH (n:Person) RETURN n AS x NEXT RETURN x;"
		f := runSingleRuleOnSQL(t, "BQG003", badSQL, nil, nil, nil)
		assert.Len(t, f, 1)
	})

	t.Run("BQG004 handles escaped backticks in DECLARE variable names", func(t *testing.T) {
		t.Parallel()

		sql := "DECLARE `min\\`amt` INT64 DEFAULT 1;\nSELECT `min\\`amt`;\n"
		assert.Empty(t, runScriptRuleOnSrc(t, "BQG004", sql))
	})

	t.Run("BQC005 preserves open transaction across conditional branches", func(t *testing.T) {
		t.Parallel()

		ifSQL := "BEGIN TRANSACTION;\nIF should_abort THEN ROLLBACK TRANSACTION; END IF;\nCREATE TABLE ds.t (id INT64);\nCOMMIT TRANSACTION;\n"
		assert.Len(t, runScriptRuleOnSrc(t, "BQC005", ifSQL), 1)

		caseSQL := "BEGIN TRANSACTION;\nCASE x WHEN 1 THEN ROLLBACK TRANSACTION; END CASE;\nCREATE TABLE ds.t (id INT64);\nCOMMIT TRANSACTION;\n"
		assert.Len(t, runScriptRuleOnSrc(t, "BQC005", caseSQL), 1)

		whileSQL := "BEGIN TRANSACTION;\nWHILE cond DO ROLLBACK TRANSACTION; END WHILE;\nCREATE TABLE ds.t (id INT64);\nCOMMIT TRANSACTION;\n"
		assert.Len(t, runScriptRuleOnSrc(t, "BQC005", whileSQL), 1)

		exhaustiveIfSQL := "BEGIN TRANSACTION;\nIF cond THEN COMMIT TRANSACTION; ELSE ROLLBACK TRANSACTION; END IF;\nCREATE TABLE ds.t (id INT64);\n"
		assert.Empty(t, runScriptRuleOnSrc(t, "BQC005", exhaustiveIfSQL))
	})

	t.Run("JJ01 flags 1-char modifier-only Jinja comments", func(t *testing.T) {
		t.Parallel()

		for _, tc := range []struct {
			in   string
			want string
		}{
			{in: "{#-#}", want: "{#- #}"},
			{in: "{#+#}", want: "{#+ #}"},
		} {
			f := runLexicalRuleOnSrc(t, "JJ01", tc.in)
			require.Len(t, f, 1, "input=%s", tc.in)
			require.Len(t, f[0].Fixes, 1)
			assert.Equal(t, tc.want, applyEditsToSQL(tc.in, f[0].Fixes[0].Edits))
		}
	})
}

func TestStage3B_CB29_CRLFDeleteLineOrSpan(t *testing.T) {
	t.Parallel()

	sql := "WITH sorted AS (\r\n  SELECT user_id\r\n  FROM users\r\n  ORDER BY user_id\r\n)\r\nSELECT user_id FROM sorted;\r\n"
	f := runSingleRuleOnSQL(t, "BQP014", sql, nil, nil, nil)
	require.Len(t, f, 1)
	require.Len(t, f[0].Fixes, 1)
	fixed := applyEditsToSQL(sql, f[0].Fixes[0].Edits)
	assert.NotContains(t, fixed, "\r\r\n")
	assert.Equal(t, "WITH sorted AS (\r\n  SELECT user_id\r\n  FROM users\r\n)\r\nSELECT user_id FROM sorted;\r\n", fixed)
}

func TestCaseOperandIdentity(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		left, right string
		match       bool
	}{
		{"FIRST_VALUE(x IGNORE NULLS) OVER (ORDER BY y)", "FIRST_VALUE(x RESPECT NULLS) OVER (ORDER BY y)", false},
		{"FIRST_VALUE(x IGNORE NULLS) OVER (ORDER BY y)", "FIRST_VALUE(x  IGNORE NULLS) OVER (ORDER BY y)", true},
		{"JSON_VALUE(j.Foo)", "JSON_VALUE(j.foo)", false},
		{"JSON_VALUE(j.Foo)", "JSON_VALUE(j.Foo)", true},
		{"?", "?", false},
	} {
		for rule, sql := range map[string]string{
			"ST02": "SELECT CASE WHEN " + tc.left + " IS NULL THEN 0 ELSE " + tc.right + " END AS n",
			"ST04": "SELECT CASE " + tc.left + " WHEN 1 THEN 2 ELSE CASE " + tc.right + " WHEN 3 THEN 4 END END AS n",
		} {
			got := runSingleRuleOnSQL(t, rule, sql, nil, nil, nil)
			if !tc.match {
				assert.Empty(t, got, sql)
				continue
			}
			require.Len(t, got, 1, sql)
			require.Len(t, got[0].Fixes, 1, sql)
			assert.Equal(t, rules.ApplicabilitySafe, got[0].Fixes[0].Applicability, sql)
		}
	}
}

func TestST02OrdinalPosition(t *testing.T) {
	t.Parallel()

	for _, expr := range []string{"+1", "-1", "+(1)", "+(+1)", "'abc'", "b'abc'", "1.2", "TRUE", "NULL"} {
		key := "CASE WHEN " + expr + " IS NOT NULL THEN " + expr + " END"
		for _, sql := range []string{
			"SELECT x FROM t ORDER BY " + key,
			"SELECT COUNT(*) FROM t GROUP BY " + key,
			"SELECT ARRAY_AGG(x ORDER BY " + key + ") FROM t",
		} {
			assert.Empty(t, runSingleRuleOnSQL(t, "ST02", sql, nil, nil, nil), sql)
		}
	}

	const key = "CASE WHEN 1 IS NOT NULL THEN 1 END"
	for _, sql := range []string{
		"SELECT x FROM t ORDER BY +" + key + ", x DESC LIMIT 1",
		"SELECT x FROM UNNEST([2, 1]) AS x ORDER BY " + key + ", x DESC LIMIT 1",
		"SELECT x FROM t ORDER BY CASE WHEN 2 IS NOT NULL THEN 2 END",
		"SELECT COUNT(*) FROM t GROUP BY " + key,
		"SELECT COUNT(*) FROM t GROUP BY CASE WHEN 1 IS NULL THEN NULL ELSE 1 END",
		"SELECT COUNT(*) FROM t GROUP BY ROLLUP(" + key + ")",
	} {
		assert.Empty(t, runSingleRuleOnSQL(t, "ST02", sql, nil, nil, nil), sql)
	}

	for _, sql := range []string{
		"SELECT " + key,
		"SELECT x FROM t ORDER BY x + " + key,
		"SELECT x FROM t ORDER BY CASE WHEN 1 IS NOT NULL THEN 1 ELSE 0 END",
	} {
		got := runSingleRuleOnSQL(t, "ST02", sql, nil, nil, nil)
		require.Len(t, got, 1, sql)
		require.Len(t, got[0].Fixes, 1, sql)
		assert.Equal(t, rules.ApplicabilitySafe, got[0].Fixes[0].Applicability, sql)
	}
}

func TestCaseOpaqueCalls(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		expr string
		want rules.Applicability
	}{
		{"x", rules.ApplicabilitySafe},
		{"SAFE.ABS(x)", rules.ApplicabilitySafe},
		{"abs(x)", rules.ApplicabilitySafe},
		{"SQRT(x)", rules.ApplicabilitySafe},
		{"FARM_FINGERPRINT(x)", rules.ApplicabilitySafe},
		{"NET.HOST(x)", rules.ApplicabilitySafe},
		{"DATE_TRUNC(x, DAY)", rules.ApplicabilitySafe},
		{"`ABſ`(x)", rules.ApplicabilityUnsafe},
		{"`ABS`(x)", rules.ApplicabilityUnsafe},
		{"SAFE.`ABS`(x)", rules.ApplicabilityUnsafe},
		{"sampleValue()", rules.ApplicabilityUnsafe},
		{"SAFE.sampleValue()", rules.ApplicabilityUnsafe},
		{"NET.unknown(x)", rules.ApplicabilityUnsafe},
		{"ABS(sampleValue())", rules.ApplicabilityUnsafe},
		{"RAND()", rules.ApplicabilityUnsafe},
		{"GENERATE_UUID()", rules.ApplicabilityUnsafe},
		{"KEYS.NEW_KEYSET('AEAD_AES_GCM_256')", rules.ApplicabilityUnsafe},
		{"AI.GENERATE(x)", rules.ApplicabilityUnsafe},
		{"ML.PREDICT(x)", rules.ApplicabilityUnsafe},
		{"ANY_VALUE(x)", rules.ApplicabilityUnsafe},
		{"OBJ.GET_ACCESS_URL(x, 'r')", rules.ApplicabilityUnsafe},
		{"OBJ.FETCH_METADATA(x)", rules.ApplicabilityUnsafe},
		{"KEYS.NEW_WRAPPED_KEYSET('kms', 'AEAD_AES_GCM_256')", rules.ApplicabilityUnsafe},
		{"KEYS.ROTATE_WRAPPED_KEYSET('kms', x, 'AEAD_AES_GCM_256')", rules.ApplicabilityUnsafe},
		{"KEYS.REWRAP_KEYSET('kms', 'kms2', x)", rules.ApplicabilityUnsafe},
		{"KEYS.ADD_KEY_FROM_RAW_BYTES(x, 'AES_CBC_PKCS', b'k')", rules.ApplicabilityUnsafe},
		{"SAFE.ANY_VALUE(x)", rules.ApplicabilityUnsafe},
		{"APPROX_QUANTILES(x, 4)", rules.ApplicabilityUnsafe},
		{"APPROX_TOP_COUNT(x, 2)", rules.ApplicabilityUnsafe},
		{"APPROX_TOP_SUM(x, 1, 2)", rules.ApplicabilityUnsafe},
		{"ARRAY_AGG(x)", rules.ApplicabilityUnsafe},
		{"STRING_AGG(x)", rules.ApplicabilityUnsafe},
		{"ARRAY_CONCAT_AGG(x)", rules.ApplicabilityUnsafe},
		{"ARRAY_AGG(x ORDER BY x)", rules.ApplicabilitySafe},
		{"STRING_AGG(x, ',' ORDER BY x)", rules.ApplicabilitySafe},
		{"ARRAY_CONCAT_AGG(x ORDER BY x)", rules.ApplicabilitySafe},
		// Insensitive to row order.
		{"APPROX_COUNT_DISTINCT(x)", rules.ApplicabilitySafe},
		{"HLL_COUNT.MERGE(x)", rules.ApplicabilitySafe},
		{"HLL_COUNT.EXTRACT(x)", rules.ApplicabilitySafe},
		// One value per statement in BigQuery.
		{"CURRENT_TIMESTAMP()", rules.ApplicabilitySafe},
		{"CURRENT_DATE()", rules.ApplicabilitySafe},
		{"SESSION_USER()", rules.ApplicabilitySafe},
	} {
		for rule, sql := range map[string]string{
			"ST02": "SELECT CASE WHEN " + tc.expr + " IS NULL THEN 2 ELSE " + tc.expr + " END",
			"ST04": "SELECT CASE " + tc.expr + " WHEN 1 THEN 0 ELSE CASE " + tc.expr + " WHEN 1 THEN 1 ELSE 2 END END",
		} {
			got := runSingleRuleOnSQL(t, rule, sql, nil, nil, nil)
			require.Len(t, got, 1, sql)
			require.Len(t, got[0].Fixes, 1, sql)
			assert.Equal(t, tc.want, got[0].Fixes[0].Applicability, sql)
		}
	}
}

// TestCaseTempFunctionShadowsBuiltin checks that a call to a temporary
// function of the script that shadows a built-in name gets no safe fix.
func TestCaseTempFunctionShadowsBuiltin(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		temps map[string]struct{}
		want  rules.Applicability
	}{
		{map[string]struct{}{rules.TempFunctionKey("ABS"): {}}, rules.ApplicabilityUnsafe},
		// Controls: another temporary function, a temporary table named abs,
		// and no script context leave ABS built-in.
		{map[string]struct{}{rules.TempFunctionKey("OTHER"): {}}, rules.ApplicabilitySafe},
		{map[string]struct{}{"abs": {}}, rules.ApplicabilitySafe},
		{nil, rules.ApplicabilitySafe},
	} {
		for rule, sql := range map[string]string{
			"ST02": "SELECT CASE WHEN abs(1) IS NULL THEN 2 ELSE abs(1) END",
			"ST04": "SELECT CASE ABS(1) WHEN 1 THEN 0 ELSE CASE ABS(1) WHEN 1 THEN 1 ELSE 2 END END",
		} {
			got := runSingleRuleOnSQL(t, rule, sql, nil, nil, tc.temps)
			require.Len(t, got, 1, sql)
			require.Len(t, got[0].Fixes, 1, sql)
			assert.Equal(t, tc.want, got[0].Fixes[0].Applicability, "%s %v", sql, tc.temps)
		}
	}
}
