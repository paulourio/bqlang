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

func runSingleRuleOnSQL(
	t *testing.T,
	code string,
	stmtSQL string,
	store *catalog.Store,
	opts bqconfig.RuleOptions,
	scriptTemps map[string]struct{},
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

	flatAST := ir.flatAST
	fr := ir.fr

	var binding rules.RuleBinding
	found := false
	for _, b := range rules.BuiltinRules() {
		if b.Code == code {
			binding = b
			found = true

			break
		}
	}
	require.True(t, found, "rule %s not found in BuiltinRules()", code)

	var findings []rules.Finding
	ruleOptsFn := func(c string) bqconfig.RuleOptions {
		if strings.EqualFold(c, code) {
			return opts
		}

		return nil
	}

	if binding.CheckASTNode != nil && flatAST != nil && flatAST.TriggerMask.Has(binding.RequiredTokens) {
		astCtx := rules.NewASTContext(stmtSQL, flatAST, fr, nil, ruleOptsFn, func(f rules.Finding) {
			if f.Code == "" {
				f.Code = code
			}
			findings = append(findings, f)
		})
		astCtx.ScriptTempTables = scriptTemps
		astCtx.SetCurrentCode(code)
		for i := range flatAST.Nodes {
			if slices.Contains(binding.ASTKinds, flatAST.Kind(uint32(i))) {
				binding.CheckASTNode(astCtx, uint32(i))
			}
		}
	}

	if binding.CheckStmt != nil && (flatAST == nil || flatAST.TriggerMask.Has(binding.RequiredTokens)) {
		var resolved []*sqlir.FlatResolved
		if fr != nil {
			resolved = []*sqlir.FlatResolved{fr}
		}
		stmtCtx := &rules.StmtContext{
			StmtSQL:          stmtSQL,
			FlatAST:          flatAST,
			Resolved:         resolved,
			ScriptTempTables: scriptTemps,
			RuleOptsFn:       ruleOptsFn,
			CurrentCode:      code,
			ReportFn: func(f rules.Finding) {
				if f.Code == "" {
					f.Code = code
				}
				findings = append(findings, f)
			},
		}
		binding.CheckStmt(stmtCtx)
	}

	return findings
}

func setupM1TestStore(t *testing.T) *catalog.Store {
	t.Helper()

	store := setupPerfTestStore(t)

	extMeta := &catalog.TableMeta{
		Ref:  catalog.TableRef{Project: "proj", Dataset: "ds", Table: "ext_raw"},
		Type: catalog.TableTypeExternal,
		ExternalDataConfig: &catalog.ExternalDataConfiguration{
			SourceFormat: "PARQUET",
			SourceUris:   []string{"gs://bucket/raw/*.parquet"},
		},
		Schema: []catalog.ColumnMeta{
			{Name: "id", Type: "INT64", Mode: catalog.ModeRequired},
			{Name: "payload", Type: "STRING", Mode: catalog.ModeNullable},
		},
	}
	extMeta.Normalize(extMeta.Ref)
	store.PutTable(extMeta)

	usersMeta := &catalog.TableMeta{
		Ref:  catalog.TableRef{Project: "proj", Dataset: "ds", Table: "users"},
		Type: catalog.TableTypeTable,
		Schema: []catalog.ColumnMeta{
			{Name: "user_id", Type: "INT64", Mode: catalog.ModeRequired},
			{Name: "country", Type: "STRING", Mode: catalog.ModeNullable},
		},
	}
	usersMeta.Normalize(usersMeta.Ref)
	store.PutTable(usersMeta)

	return store
}

func TestBuiltinRulesCountIs34(t *testing.T) {
	t.Parallel()

	// 34 M0/M1 bindings (BQL001/BQL002 are emitted by the engine); later
	// milestones append more.
	all := rules.BuiltinRules()
	require.GreaterOrEqual(t, len(all), 34)
}

func TestBQP004AndBQP005SelectStarRules(t *testing.T) {
	t.Parallel()

	store := setupM1TestStore(t)

	t.Run("BQP004 flags persistent SELECT * when columns are discarded or persisted and attaches DisplayOnly fix", func(t *testing.T) {
		t.Parallel()

		// Top-level SELECT * returns all columns and is accepted.
		assert.Empty(t, runSingleRuleOnSQL(t, "BQP004", "SELECT * FROM users;", nil, nil, nil))
		assert.Empty(t, runSingleRuleOnSQL(t, "BQP004", "SELECT * FROM users;", store, nil, nil))

		// CTE narrowing discards unused columns and expands * to only used columns.
		astNarrow := runSingleRuleOnSQL(t, "BQP004", "WITH c AS (SELECT * FROM users) SELECT user_id FROM c;", nil, nil, nil)
		require.Len(t, astNarrow, 1)
		assert.Empty(t, astNarrow[0].Fixes)

		resNarrow := runSingleRuleOnSQL(t, "BQP004", "WITH c AS (SELECT * FROM users) SELECT user_id FROM c;", store, nil, nil)
		require.Len(t, resNarrow, 1)
		require.Len(t, resNarrow[0].Fixes, 1)
		assert.Equal(t, rules.ApplicabilityDisplayOnly, resNarrow[0].Fixes[0].Applicability)
		assert.Equal(t, "user_id", resNarrow[0].Fixes[0].Edits[0].NewText)

		// Persistent CTAS writes all columns and expands * to the full schema.
		astFindings := runSingleRuleOnSQL(t, "BQP004", "CREATE TABLE proj.ds.dst AS SELECT * FROM users;", nil, nil, nil)
		require.Len(t, astFindings, 1)
		assert.Empty(t, astFindings[0].Fixes)

		resFindings := runSingleRuleOnSQL(t, "BQP004", "CREATE TABLE proj.ds.dst AS SELECT * FROM users;", store, nil, nil)
		require.Len(t, resFindings, 1)
		require.Len(t, resFindings[0].Fixes, 1)
		assert.Equal(t, rules.ApplicabilityDisplayOnly, resFindings[0].Fixes[0].Applicability)
		assert.Equal(t, "user_id, country", resFindings[0].Fixes[0].Edits[0].NewText)
	})

	t.Run("BQP004 exemptions: CTE, ScriptTempTables, EXISTS, COUNT, EXCEPT, Pipe EXTEND, GRAPH_TABLE, UNNEST, INFORMATION_SCHEMA", func(t *testing.T) {
		t.Parallel()

		exemptQueries := []string{
			"WITH c AS (SELECT user_id FROM users) SELECT * FROM c;",
			"SELECT * FROM tmp_tbl;",
			"SELECT * FROM _SESSION.tmp_tbl;",
			"SELECT 1 FROM orgs WHERE EXISTS (SELECT * FROM users);",
			"SELECT COUNT(*) AS cnt FROM users;",
			"SELECT * EXCEPT(country) FROM users;",
			"SELECT u.* EXCEPT(country) FROM users AS u;",
			"FROM users |> SELECT *, UPPER(country) AS c_up;",
			"SELECT * FROM GRAPH_TABLE (g MATCH (n:Account) RETURN n.id AS id);",
			"SELECT * FROM UNNEST([1, 2, 3]) AS x;",
			"SELECT * FROM (SELECT user_id FROM users);",
			"SELECT * FROM `region-us`.INFORMATION_SCHEMA.TABLES;",
		}

		temps := map[string]struct{}{"tmp_tbl": {}}
		for _, q := range exemptQueries {
			assert.Empty(t, runSingleRuleOnSQL(t, "BQP004", q, nil, nil, temps), "expected no BQP004 for %s", q)
		}
	})

	t.Run("BQP004 honors allow_ctes=false, allow_select_star_except=false, exempt_tables", func(t *testing.T) {
		t.Parallel()

		assert.NotEmpty(t, runSingleRuleOnSQL(
			t, "BQP004", "CREATE TABLE proj.ds.dst AS WITH c AS (SELECT 1 AS a) SELECT * FROM c;",
			nil, bqconfig.RuleOptions{"allow_ctes": false}, nil,
		))
		assert.NotEmpty(t, runSingleRuleOnSQL(
			t, "BQP004", "CREATE TABLE proj.ds.dst AS SELECT * EXCEPT(country) FROM users;",
			nil, bqconfig.RuleOptions{"allow_select_star_except": false}, nil,
		))
		assert.Empty(t, runSingleRuleOnSQL(
			t, "BQP004", "CREATE TABLE proj.ds.dst AS SELECT * FROM proj.ds.users;",
			nil, bqconfig.RuleOptions{"exempt_tables": []string{"users"}}, nil,
		))
	})

	t.Run("BQP004 yields to BQP005 on EXTERNAL table when resolved", func(t *testing.T) {
		t.Parallel()

		sql := "CREATE TABLE proj.ds.dst AS SELECT * FROM ext_raw;"
		assert.Len(t, runSingleRuleOnSQL(t, "BQP004", sql, nil, nil, nil), 1)
		assert.Empty(t, runSingleRuleOnSQL(t, "BQP004", sql, store, nil, nil))

		bqp5 := runSingleRuleOnSQL(t, "BQP005", "SELECT * FROM ext_raw;", store, nil, nil)
		require.Len(t, bqp5, 1)
		require.Len(t, bqp5[0].Fixes, 1)
		assert.Equal(t, rules.ApplicabilityDisplayOnly, bqp5[0].Fixes[0].Applicability)
		assert.Equal(t, "id, payload", bqp5[0].Fixes[0].Edits[0].NewText)
	})
}

func TestBQP006ToBQP021Rules(t *testing.T) {
	t.Parallel()

	store := setupM1TestStore(t)

	t.Run("BQP006 AST fallback vs resolved yield", func(t *testing.T) {
		t.Parallel()

		for _, bad := range []string{
			"SELECT id FROM tbl WHERE FORMAT_DATE('%Y%m', event_dt) = '202603';",
			"SELECT id FROM tbl WHERE EXTRACT(YEAR FROM event_ts) = 2026;",
			"SELECT order_id FROM opt_orders WHERE UNIX_SECONDS(order_ts) >= 1700000000;",
			"SELECT order_id FROM opt_orders WHERE SAFE.DATE(order_ts) = DATE '2026-03-01';",
			"SELECT order_id FROM opt_orders WHERE DATETIME(order_ts) >= DATETIME '2026-03-01 00:00:00';",
		} {
			assert.NotEmpty(t, runSingleRuleOnSQL(t, "BQP006", bad, nil, nil, nil), "expected BQP006 on AST for %s", bad)
		}

		for _, okSQL := range []string{
			"SELECT id FROM tbl WHERE DATE(event_ts) >= DATE '2026-03-01';",
			"SELECT id FROM tbl WHERE TIMESTAMP_TRUNC(event_ts, DAY) >= TIMESTAMP '2026-03-01';",
			"SELECT id FROM tbl WHERE CAST(event_ts AS DATE) = DATE '2026-03-01';",
			"SELECT id FROM tbl WHERE EXTRACT(DATE FROM event_ts) = DATE '2026-03-01';",
			"SELECT id FROM tbl WHERE DATETIME(event_dt) >= DATETIME '2026-03-01 00:00:00';",
			"SELECT DATE(event_ts) AS d, EXTRACT(YEAR FROM event_ts) AS yr FROM tbl;",
		} {
			assert.Empty(t, runSingleRuleOnSQL(t, "BQP006", okSQL, nil, nil, nil), "unexpected BQP006 for %s", okSQL)
		}

		// Resolved mode yields to BQP001/BQP002.
		assert.Empty(t, runSingleRuleOnSQL(
			t, "BQP006",
			"SELECT order_id FROM opt_orders WHERE UNIX_SECONDS(order_ts) >= 1700000000;",
			store, nil, nil,
		))
	})

	t.Run("BQP007 INFORMATION_SCHEMA.JOBS*", func(t *testing.T) {
		t.Parallel()

		assert.Len(t, runSingleRuleOnSQL(t, "BQP007", "SELECT job_id FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT;", nil, nil, nil), 1)
		assert.Len(t, runSingleRuleOnSQL(t, "BQP007", "SELECT job_id FROM `region-us`.INFORMATION_SCHEMA.JOBS_TIMELINE_BY_PROJECT;", nil, nil, nil), 1)
		assert.Empty(t, runSingleRuleOnSQL(t, "BQP007", "SELECT job_id FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT WHERE creation_time >= TIMESTAMP_SUB(CURRENT_TIMESTAMP(), INTERVAL 1 DAY);", nil, nil, nil))
		assert.Empty(t, runSingleRuleOnSQL(t, "BQP007", "SELECT job_id FROM `region-us`.INFORMATION_SCHEMA.JOBS_TIMELINE_BY_PROJECT WHERE period_start >= TIMESTAMP_SUB(CURRENT_TIMESTAMP(), INTERVAL 1 DAY);", nil, nil, nil))
		assert.Empty(t, runSingleRuleOnSQL(t, "BQP007", "SELECT graph_name FROM `region-us`.INFORMATION_SCHEMA.PROPERTY_GRAPHS;", nil, nil, nil))
	})

	t.Run("BQP014 ORDER BY without LIMIT in nested/write queries", func(t *testing.T) {
		t.Parallel()

		for _, bad := range []string{
			"WITH s AS (SELECT user_id FROM users ORDER BY user_id) SELECT user_id FROM s;",
			"SELECT * FROM (SELECT user_id FROM users ORDER BY user_id) AS sub;",
			"CREATE VIEW ds.v AS SELECT user_id FROM users ORDER BY user_id;",
			"CREATE TABLE ds.t AS SELECT user_id FROM users ORDER BY user_id;",
			"INSERT INTO ds.t SELECT user_id FROM users ORDER BY user_id;",
			"FROM users |> ORDER BY user_id |> INSERT INTO ds.t;",
			"WITH s AS (FROM users |> ORDER BY user_id) SELECT * FROM s;",
		} {
			f := runSingleRuleOnSQL(t, "BQP014", bad, nil, nil, nil)
			require.Len(t, f, 1, "expected BQP014 for %s", bad)
			require.Len(t, f[0].Fixes, 1)
			assert.Equal(t, rules.ApplicabilityUnsafe, f[0].Fixes[0].Applicability)
			validateRewrittenSQLParsesAndAnalyzes(t, bad, f[0].Fixes[0], nil, false)
		}

		for _, okSQL := range []string{
			"SELECT user_id FROM users ORDER BY user_id;",
			"FROM users |> SELECT user_id |> ORDER BY user_id;",
			"WITH s AS (SELECT user_id FROM users ORDER BY user_id LIMIT 10) SELECT user_id FROM s;",
			"WITH s AS (SELECT ROW_NUMBER() OVER (ORDER BY user_id) AS rn FROM users) SELECT rn FROM s;",
			"WITH s AS (SELECT ARRAY_AGG(user_id ORDER BY user_id) AS ids FROM users) SELECT ids FROM s;",
			"WITH s AS (FROM users |> ORDER BY user_id |> LIMIT 10) SELECT * FROM s;",
			"FROM users |> ORDER BY user_id |> LIMIT 10 |> INSERT INTO ds.t;",
		} {
			assert.Empty(t, runSingleRuleOnSQL(t, "BQP014", okSQL, nil, nil, nil), "unexpected BQP014 for %s", okSQL)
		}
	})

	t.Run("BQP015 DML inside procedural loops", func(t *testing.T) {
		t.Parallel()

		for _, bad := range []string{
			"FOR r IN (SELECT user_id FROM users) DO UPDATE orders SET status = 'X' WHERE user_id = r.user_id; END FOR;",
			"WHILE x > 0 DO DELETE FROM orders WHERE TRUE; END WHILE;",
			"LOOP INSERT INTO orders (order_id) VALUES (1); END LOOP;",
			"REPEAT MERGE INTO t USING s ON t.id = s.id WHEN MATCHED THEN UPDATE SET x = 1; UNTIL x = 0 END REPEAT;",
		} {
			assert.Len(t, runSingleRuleOnSQL(t, "BQP015", bad, nil, nil, nil), 1, "expected BQP015 for %s", bad)
		}

		assert.Empty(t, runSingleRuleOnSQL(t, "BQP015", "UPDATE orders SET status = 'X' WHERE order_id IN (SELECT order_id FROM stg);", nil, nil, nil))
		assert.Empty(t, runSingleRuleOnSQL(t, "BQP015", "FOR r IN (SELECT user_id FROM users) DO SELECT r.user_id; END FOR;", nil, nil, nil))
	})

	t.Run("BQP021 wildcard table unbounded", func(t *testing.T) {
		t.Parallel()

		assert.Len(t, runSingleRuleOnSQL(t, "BQP021", "SELECT user_id FROM `my-proj.analytics.events_*`;", nil, nil, nil), 1)
		assert.Empty(t, runSingleRuleOnSQL(t, "BQP021", "SELECT user_id FROM `my-proj.analytics.events_*` WHERE _TABLE_SUFFIX BETWEEN '20260101' AND '20260131';", nil, nil, nil))
		assert.Empty(t, runSingleRuleOnSQL(t, "BQP021", "FROM `my-proj.analytics.events_*` |> WHERE _TABLE_SUFFIX = '20260101' |> SELECT user_id;", nil, nil, nil))
	})
}

func TestBQCorrectnessRules(t *testing.T) {
	t.Parallel()

	store := setupM1TestStore(t)

	t.Run("BQC001 NOT IN nullable subquery + TierHybrid + Unsafe NOT EXISTS fix", func(t *testing.T) {
		t.Parallel()

		// AST flags nullable subquery and proposes NOT EXISTS rewrite.
		f := runSingleRuleOnSQL(t, "BQC001", "SELECT c.user_id FROM users AS c WHERE c.user_id NOT IN (SELECT user_id FROM opt_orders);", nil, nil, nil)
		require.Len(t, f, 1)
		require.Len(t, f[0].Fixes, 1)
		assert.Equal(t, rules.ApplicabilityUnsafe, f[0].Fixes[0].Applicability)
		assert.Contains(t, f[0].Fixes[0].Edits[0].NewText, "NOT EXISTS")

		// AST suppresses when subquery filters IS NOT NULL in AND conjunct, but NOT inside OR.
		assert.Empty(t, runSingleRuleOnSQL(t, "BQC001", "SELECT c.user_id FROM users AS c WHERE c.user_id NOT IN (SELECT user_id FROM opt_orders WHERE user_id IS NOT NULL AND status = 'A');", nil, nil, nil))
		assert.Len(t, runSingleRuleOnSQL(t, "BQC001", "SELECT c.user_id FROM users AS c WHERE c.user_id NOT IN (SELECT user_id FROM opt_orders WHERE user_id IS NOT NULL OR status = 'A');", nil, nil, nil), 1)

		// Resolved suppresses when projected column is ModeRequired.
		assert.Empty(t, runSingleRuleOnSQL(t, "BQC001", "SELECT order_id FROM opt_orders WHERE order_id NOT IN (SELECT user_id FROM users);", store, nil, nil))
		// Resolved keeps when projected column (status) is ModeNullable.
		assert.Len(t, runSingleRuleOnSQL(t, "BQC001", "SELECT country FROM users WHERE country NOT IN (SELECT status FROM opt_orders);", store, nil, nil), 1)
	})

	t.Run("BQC002 comma UNNEST drops rows", func(t *testing.T) {
		t.Parallel()

		f := runSingleRuleOnSQL(t, "BQC002", "SELECT u.user_id, el FROM users AS u, UNNEST([1, 2]) AS el;", nil, nil, nil)
		require.Len(t, f, 1)
		require.Len(t, f[0].Fixes, 2)
		assert.Equal(t, rules.ApplicabilityUnsafe, f[0].Fixes[0].Applicability)
		assert.Contains(t, f[0].Fixes[0].Edits[0].NewText, "LEFT JOIN")

		assert.Empty(t, runSingleRuleOnSQL(t, "BQC002", "SELECT u.user_id, el FROM users AS u LEFT JOIN UNNEST([1, 2]) AS el;", nil, nil, nil))
		assert.Empty(t, runSingleRuleOnSQL(t, "BQC002", "SELECT u.user_id, el FROM users AS u CROSS JOIN UNNEST([1, 2]) AS el;", nil, nil, nil))
		assert.Empty(t, runSingleRuleOnSQL(t, "BQC002", "SELECT el FROM UNNEST([1, 2]) AS el;", nil, nil, nil))
		assert.Empty(t, runSingleRuleOnSQL(t, "BQC002", "SELECT a.id, b.id FROM tbl_a AS a, tbl_b AS b;", nil, nil, nil))
	})

	t.Run("BQC003 MERGE partition purge trap", func(t *testing.T) {
		t.Parallel()

		bad := "MERGE INTO orders AS t USING stg AS s ON t.order_dt >= DATE '2026-03-01' AND t.order_id = s.order_id WHEN NOT MATCHED BY SOURCE THEN DELETE;"
		f := runSingleRuleOnSQL(t, "BQC003", bad, nil, nil, nil)
		require.Len(t, f, 1)
		require.Len(t, f[0].Fixes, 1)
		assert.Equal(t, rules.ApplicabilityDisplayOnly, f[0].Fixes[0].Applicability)

		// Guarded NOT MATCHED BY SOURCE AND ... THEN DELETE is safe.
		assert.Empty(t, runSingleRuleOnSQL(t, "BQC003", "MERGE INTO orders AS t USING stg AS s ON t.order_id = s.order_id WHEN NOT MATCHED BY SOURCE AND t.order_dt >= DATE '2026-03-01' THEN DELETE;", nil, nil, nil))
		// No NOT MATCHED BY SOURCE THEN DELETE (e.g. only UPDATE/INSERT) is safe.
		assert.Empty(t, runSingleRuleOnSQL(t, "BQC003", "MERGE INTO orders AS t USING stg AS s ON t.order_dt >= DATE '2026-03-01' AND t.order_id = s.order_id WHEN MATCHED THEN UPDATE SET status = s.status;", nil, nil, nil))
		// Resolved mode confirms unguarded NOT MATCHED BY SOURCE THEN DELETE.
		resBad := "MERGE INTO opt_orders AS t USING orgs AS s ON t.order_ts >= TIMESTAMP '2026-03-01' AND t.order_id = s.org_id WHEN NOT MATCHED BY SOURCE THEN DELETE;"
		assert.Len(t, runSingleRuleOnSQL(t, "BQC003", resBad, store, nil, nil), 1)
	})

	t.Run("BQC004 unshielded ROLLBACK in EXCEPTION", func(t *testing.T) {
		t.Parallel()

		// Standard BigQuery transaction block with nothing fallible outside
		// BEGIN TRANSACTION ... COMMIT TRANSACTION always has an active
		// transaction on error.
		goodScoped := "BEGIN BEGIN TRANSACTION; UPDATE t SET x = 1 WHERE TRUE; COMMIT TRANSACTION; EXCEPTION WHEN ERROR THEN ROLLBACK TRANSACTION; END;"
		assert.Empty(t, runSingleRuleOnSQL(t, "BQC004", goodScoped, nil, nil, nil))

		bad := "BEGIN BEGIN TRANSACTION; UPDATE t SET x = 1 WHERE TRUE; COMMIT TRANSACTION; SELECT 1; EXCEPTION WHEN ERROR THEN ROLLBACK TRANSACTION; END;"
		f := runSingleRuleOnSQL(t, "BQC004", bad, nil, nil, nil)
		require.Len(t, f, 1)
		assert.Empty(t, f[0].Fixes, "the working rewrite edits far from the finding, so there is no autofix")

		// A nested BEGIN, with or without its own handler, does not catch
		// BigQuery's "no active transaction" error.
		badNested := "BEGIN SELECT 1; BEGIN TRANSACTION; COMMIT TRANSACTION; EXCEPTION WHEN ERROR THEN BEGIN ROLLBACK TRANSACTION; END; END;"
		assert.Len(t, runSingleRuleOnSQL(t, "BQC004", badNested, nil, nil, nil), 1)
		badShield := "BEGIN BEGIN TRANSACTION; COMMIT TRANSACTION; SELECT 1; EXCEPTION WHEN ERROR THEN BEGIN ROLLBACK TRANSACTION; EXCEPTION WHEN ERROR THEN END; END;"
		assert.Len(t, runSingleRuleOnSQL(t, "BQC004", badShield, nil, nil, nil), 1)

		// A script variable set around the transaction guards the rollback
		// even when statements run outside the transaction.
		good := "DECLARE in_tx BOOL DEFAULT FALSE; BEGIN SELECT 1; BEGIN TRANSACTION; SET in_tx = TRUE; COMMIT TRANSACTION; SET in_tx = FALSE; SELECT 2; EXCEPTION WHEN ERROR THEN IF in_tx THEN ROLLBACK TRANSACTION; END IF; END;"
		assert.Empty(t, runSingleRuleOnSQL(t, "BQC004", good, nil, nil, nil))
	})

	t.Run("BQC010 NOT IN list with NULL", func(t *testing.T) {
		t.Parallel()

		assert.Len(t, runSingleRuleOnSQL(t, "BQC010", "SELECT user_id FROM users WHERE country NOT IN ('US', NULL);", nil, nil, nil), 1)
		assert.Len(t, runSingleRuleOnSQL(t, "BQC010", "SELECT user_id FROM users WHERE country NOT IN ('US', CAST(NULL AS STRING));", nil, nil, nil), 1)
		assert.Empty(t, runSingleRuleOnSQL(t, "BQC010", "SELECT user_id FROM users WHERE country IN ('US', NULL);", nil, nil, nil))
		assert.Empty(t, runSingleRuleOnSQL(t, "BQC010", "SELECT user_id FROM users WHERE country NOT IN ('US', 'CA');", nil, nil, nil))
	})
}

func TestBQMLAndGraphRules(t *testing.T) {
	t.Parallel()

	t.Run("BQM001 windowed vs scalar ML transforms", func(t *testing.T) {
		t.Parallel()

		bad := "CREATE MODEL m TRANSFORM (ML.STANDARD_SCALER(x) AS sx, ML.ONE_HOT_ENCODER(c) AS ec, y) OPTIONS (model_type = 'LINEAR_REG') AS (SELECT x, c, y FROM t);"
		f := runSingleRuleOnSQL(t, "BQM001", bad, nil, nil, nil)
		require.Len(t, f, 2)
		require.Len(t, f[0].Fixes, 1)
		assert.Equal(t, rules.ApplicabilitySafe, f[0].Fixes[0].Applicability)
		assert.Equal(t, " OVER ()", f[0].Fixes[0].Edits[0].NewText)

		good := "CREATE MODEL m TRANSFORM (ML.STANDARD_SCALER(x) OVER () AS sx, ML.BUCKETIZE(x, [0, 10]) AS bx, ML.NORMALIZER(arr) AS narr, ML.HASH_BUCKETIZE(c, 10) AS hc, y) OPTIONS (model_type = 'LINEAR_REG') AS (SELECT x, c, arr, y FROM t);"
		assert.Empty(t, runSingleRuleOnSQL(t, "BQM001", good, nil, nil, nil))
	})

	t.Run("BQM002 unbounded AI/ML inference + exemptions", func(t *testing.T) {
		t.Parallel()

		assert.Len(t, runSingleRuleOnSQL(t, "BQM002", "SELECT id, AI.GENERATE(txt, connection_id => 'us.conn').result FROM feedback;", nil, nil, nil), 1)
		assert.Len(t, runSingleRuleOnSQL(t, "BQM002", "SELECT * FROM ML.GENERATE_TEXT(MODEL m, TABLE feedback);", nil, nil, nil), 1)
		assert.Len(t, runSingleRuleOnSQL(t, "BQM002", "SELECT * FROM AI.GENERATE_TEXT(MODEL m, (SELECT txt FROM feedback));", nil, nil, nil), 1)

		// Exemptions: WHERE, LIMIT, CREATE TEMP TABLE AS, scalar no-FROM, UNNEST, bounded CTE.
		for _, okSQL := range []string{
			"SELECT id, AI.GENERATE(txt, connection_id => 'us.conn').result FROM feedback WHERE dt >= DATE '2026-03-01';",
			"SELECT id, AI.EMBED(txt).result FROM feedback LIMIT 50;",
			"CREATE TEMP TABLE tmp_emb AS (SELECT id, AI.EMBED(txt).result AS v FROM item_dim);",
			"SELECT AI.EMBED('hello world').result;",
			"SELECT AI.GENERATE(txt).result FROM UNNEST(['a', 'b']) AS txt;",
			"SELECT * FROM ML.GENERATE_TEXT(MODEL m, (SELECT txt FROM feedback WHERE dt >= DATE '2026-03-01'));",
			"WITH f AS (SELECT txt FROM feedback WHERE dt >= DATE '2026-03-01') SELECT * FROM ML.GENERATE_TEXT(MODEL m, TABLE f);",
		} {
			assert.Empty(t, runSingleRuleOnSQL(t, "BQM002", okSQL, nil, nil, nil), "unexpected BQM002 for %s", okSQL)
		}
	})

	t.Run("BQG001 GQL path quantifiers", func(t *testing.T) {
		t.Parallel()

		for _, bad := range []string{
			"SELECT * FROM GRAPH_TABLE (g MATCH (a)-[e]->*(b) RETURN a.id);",
			"SELECT * FROM GRAPH_TABLE (g MATCH (a)-[e]->+(b) RETURN a.id);",
			"SELECT * FROM GRAPH_TABLE (g MATCH (a)-[e]->{1,}(b) RETURN a.id);",
			"SELECT * FROM GRAPH_TABLE (g MATCH (a)-[e]->{1, 11}(b) RETURN a.id);",
			"GRAPH g MATCH (a)-[e]->*(b) RETURN a.id;",
		} {
			f := runSingleRuleOnSQL(t, "BQG001", bad, nil, nil, nil)
			require.Len(t, f, 1, "expected BQG001 for %s", bad)
			require.Len(t, f[0].Fixes, 1)
			assert.Equal(t, rules.ApplicabilityDisplayOnly, f[0].Fixes[0].Applicability)
		}

		// Bound <= 10 is OK by default; custom bound 3 flags {1, 4}.
		assert.Empty(t, runSingleRuleOnSQL(t, "BQG001", "SELECT * FROM GRAPH_TABLE (g MATCH (a)-[e]->{1, 10}(b) RETURN a.id);", nil, nil, nil))
		assert.Len(t, runSingleRuleOnSQL(t, "BQG001", "SELECT * FROM GRAPH_TABLE (g MATCH (a)-[e]->{1, 4}(b) RETURN a.id);", nil, bqconfig.RuleOptions{"max_quantifier_bound": 3}, nil), 1)
	})

	t.Run("BQG003 GQL raw element return", func(t *testing.T) {
		t.Parallel()

		for _, bad := range []string{
			"SELECT * FROM GRAPH_TABLE (g MATCH (n:Account) RETURN n);",
			"SELECT * FROM GRAPH_TABLE (g MATCH (a)-[e:Tr]->(b) RETURN e);",
			"SELECT * FROM GRAPH_TABLE (g MATCH (n:Account) COLUMNS (n));",
			"GRAPH g MATCH (n:Account) RETURN n;",
		} {
			f := runSingleRuleOnSQL(t, "BQG003", bad, nil, nil, nil)
			require.Len(t, f, 1, "expected BQG003 for %s", bad)
			require.Len(t, f[0].Fixes, 1)
			assert.Equal(t, rules.ApplicabilityDisplayOnly, f[0].Fixes[0].Applicability)
		}

		for _, okSQL := range []string{
			"SELECT * FROM GRAPH_TABLE (g MATCH (n:Account) RETURN n.account_id, LABELS(n), ELEMENT_ID(n), TO_JSON(n));",
			"SELECT * FROM GRAPH_TABLE (g MATCH (n:Account) COLUMNS (n.account_id));",
			"SELECT * FROM GRAPH_TABLE (g MATCH p = (n:Account) RETURN IS_ACYCLIC(p) AS ok);",
		} {
			assert.Empty(t, runSingleRuleOnSQL(t, "BQG003", okSQL, nil, nil, nil), "unexpected BQG003 for %s", okSQL)
		}
	})
}

func TestM1BQIteration2Regressions(t *testing.T) {
	t.Parallel()

	store := setupM1TestStore(t)

	t.Run("BQP006 ignores QUALIFY window functions and scalar subqueries, deduplicates pipe WHERE", func(t *testing.T) {
		t.Parallel()

		for _, okSQL := range []string{
			"SELECT order_id, customer_id, order_amt FROM `retail_sales_04_anl.order_fact` QUALIFY ROW_NUMBER() OVER (PARTITION BY customer_id ORDER BY order_ts DESC) = 1;",
			"SELECT id FROM t1 WHERE col = (SELECT MAX(created_dt) FROM t2);",
			"SELECT id FROM t1 WHERE COALESCE(col, (SELECT MAX(created_dt) FROM t2)) = 1;",
		} {
			assert.Empty(t, runSingleRuleOnSQL(t, "BQP006", okSQL, nil, nil, nil), "unexpected BQP006 for %s", okSQL)
		}

		pipeFindings := runSingleRuleOnSQL(t, "BQP006", "FROM tbl |> WHERE EXTRACT(YEAR FROM event_ts) = 2026 |> SELECT id;", nil, nil, nil)
		assert.Len(t, pipeFindings, 1)
	})

	t.Run("BQP015 deduplicates pipe INSERT inside procedural loops", func(t *testing.T) {
		t.Parallel()

		f := runSingleRuleOnSQL(t, "BQP015", "LOOP FROM ds.s |> INSERT INTO ds.t; END LOOP;", nil, nil, nil)
		assert.Len(t, f, 1)
	})

	t.Run("Full backticked qualified paths handled in BQP004, BQP007, and exempt_tables", func(t *testing.T) {
		t.Parallel()

		assert.Empty(t, runSingleRuleOnSQL(t, "BQP004", "SELECT * FROM `region-us.INFORMATION_SCHEMA.TABLES`;", nil, nil, nil))
		assert.Empty(t, runSingleRuleOnSQL(t, "BQP004", "SELECT * FROM `region-us.INFORMATION_SCHEMA.TABLES`;", store, nil, nil))
		assert.Len(t, runSingleRuleOnSQL(t, "BQP007", "SELECT job_id FROM `region-us.INFORMATION_SCHEMA.JOBS_BY_PROJECT`;", nil, nil, nil), 1)
		assert.Empty(t, runSingleRuleOnSQL(
			t, "BQP004", "SELECT * FROM `proj.ds.exempt_ds_tbl`;",
			nil, bqconfig.RuleOptions{"exempt_tables": []string{"ds.exempt_ds_tbl"}}, nil,
		))
	})

	t.Run("BQP007 and BQP021 do not leak outer WHERE across subquery boundaries", func(t *testing.T) {
		t.Parallel()

		q7 := "SELECT id FROM tbl WHERE creation_time >= TIMESTAMP '2026-01-01' AND EXISTS (SELECT 1 FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT);"
		assert.Len(t, runSingleRuleOnSQL(t, "BQP007", q7, nil, nil, nil), 1)

		q21 := "SELECT id FROM tbl WHERE _TABLE_SUFFIX = '20260101' AND id IN (SELECT id FROM `p.d.events_*`);"
		assert.Len(t, runSingleRuleOnSQL(t, "BQP021", q21, nil, nil, nil), 1)
	})

	t.Run("BQC002 adds trailing space on comma UNNEST without whitespace", func(t *testing.T) {
		t.Parallel()

		sql := "SELECT u.user_id, el FROM users AS u,UNNEST([1, 2]) AS el;"
		f := runSingleRuleOnSQL(t, "BQC002", sql, nil, nil, nil)
		require.Len(t, f, 1)
		require.Len(t, f[0].Fixes, 2)

		po, err := wasm.NewParserOptions()
		require.NoError(t, err)
		for _, fx := range f[0].Fixes {
			ed := fx.Edits[0]
			rewritten := sql[:ed.Start] + ed.NewText + sql[ed.End:]
			assert.NotContains(t, rewritten, "JOINUNNEST")
			_, err = wasm.WithLockErr(func() (*googlesql.ParserOutput, error) {
				loc, lErr := googlesql.NewParseResumeLocationFromString(rewritten)
				if lErr != nil {
					return nil, lErr
				}

				return googlesql.ParseNextScriptStatement(loc, po)
			})
			assert.NoError(t, err, "rewritten SQL failed to parse: %s", rewritten)
		}
	})

	t.Run("BQC003 matches zero-span ResolvedMergeStmt inside BEGIN END", func(t *testing.T) {
		t.Parallel()

		bad := "BEGIN MERGE INTO opt_orders AS t USING orgs AS s ON t.order_ts >= TIMESTAMP '2026-03-01' AND t.order_id = s.org_id WHEN NOT MATCHED BY SOURCE THEN DELETE; END;"
		assert.Len(t, runSingleRuleOnSQL(t, "BQC003", bad, store, nil, nil), 1)

		good := "BEGIN MERGE INTO opt_orders AS t USING orgs AS s ON t.order_ts >= TIMESTAMP '2026-03-01' AND t.order_id = s.org_id WHEN NOT MATCHED BY SOURCE AND t.order_ts >= TIMESTAMP '2026-03-01' THEN DELETE; END;"
		assert.Empty(t, runSingleRuleOnSQL(t, "BQC003", good, store, nil, nil))
	})

	t.Run("BQC001 suppresses invalid NOT EXISTS fixes and qualified leaf collisions", func(t *testing.T) {
		t.Parallel()

		noFixQueries := []string{
			"SELECT order_id FROM opt_orders WHERE order_id NOT IN (SELECT MAX(order_id) FROM opt_orders);",
			"SELECT order_id FROM opt_orders WHERE order_id NOT IN (SELECT LAG(order_id) OVER (ORDER BY order_id) FROM opt_orders);",
			"SELECT user_id FROM users WHERE user_id NOT IN (SELECT * FROM opt_orders);",
			"SELECT user_id FROM users WHERE user_id NOT IN (SELECT user_id FROM opt_orders);",
			"SELECT u.user_id FROM users_req AS u WHERE u.user_id NOT IN (SELECT u.user_id FROM opt_orders AS u);",
			"SELECT u.user_id FROM users_req AS u WHERE u.user_id NOT IN (SELECT U.USER_ID FROM OPT_ORDERS AS U);",
			"SELECT u.user_id FROM users_req AS u WHERE (u.user_id) NOT IN (SELECT (u.user_id) FROM opt_orders AS u);",
			"SELECT u.user_id FROM users_req AS u WHERE u.user_id NOT IN (SELECT u.other_id FROM opt_orders AS u);",
		}
		for _, q := range noFixQueries {
			f := runSingleRuleOnSQL(t, "BQC001", q, nil, nil, nil)
			require.Len(t, f, 1, "expected BQC001 for %s", q)
			assert.Empty(t, f[0].Fixes, "expected no unsafe rewrite fix for %s", q)
		}

		// b.id IS NOT NULL must not suppress a.id NOT IN, and same-qualifier a.id = a.id fix must be suppressed.
		qCollision := "SELECT a.id FROM tbl_a AS a WHERE a.id NOT IN (SELECT a.id FROM tbl_a AS a JOIN tbl_b AS b ON a.b_id = b.id WHERE b.id IS NOT NULL);"
		fCollision := runSingleRuleOnSQL(t, "BQC001", qCollision, nil, nil, nil)
		require.Len(t, fCollision, 1)
		assert.Empty(t, fCollision[0].Fixes)

		// Distinct qualifiers still emit a valid NOT EXISTS fix.
		qDistinct := "SELECT u.user_id FROM users_req AS u WHERE u.user_id NOT IN (SELECT o.user_id FROM opt_orders AS o);"
		fDistinct := runSingleRuleOnSQL(t, "BQC001", qDistinct, nil, nil, nil)
		require.Len(t, fDistinct, 1)
		require.Len(t, fDistinct[0].Fixes, 1)
		assert.Contains(t, fDistinct[0].Fixes[0].Edits[0].NewText, "o.user_id = u.user_id")
	})

	t.Run("BQM002 handles Pipe EXTEND/SET/AGGREGATE and stage ordering", func(t *testing.T) {
		t.Parallel()

		for _, bad := range []string{
			"FROM feedback |> EXTEND AI.GENERATE(txt, connection_id => 'us.conn').result AS gen;",
			"FROM feedback |> SET txt = AI.GENERATE(txt, connection_id => 'us.conn').result;",
			"FROM feedback |> AGGREGATE MAX(AI.GENERATE(txt, connection_id => 'us.conn').result) AS m;",
			"FROM feedback |> SELECT id, AI.GENERATE(txt, connection_id => 'us.conn').result AS gen |> WHERE id > 0;",
			"FROM feedback |> EXTEND AI.GENERATE(txt, connection_id => 'us.conn').result AS gen |> WHERE id > 0;",
			"FROM feedback |> CALL AI.GENERATE_TEXT(MODEL proj.ds.m);",
			"FROM feedback |> EXTEND (SELECT AI.GENERATE(txt).result) AS g;",
			"SELECT (SELECT AI.GENERATE(txt).result) AS g FROM feedback;",
		} {
			assert.Len(t, runSingleRuleOnSQL(t, "BQM002", bad, nil, nil, nil), 1, "expected BQM002 for %s", bad)
		}

		for _, okSQL := range []string{
			"FROM feedback |> WHERE id > 0 |> EXTEND AI.GENERATE(txt, connection_id => 'us.conn').result AS gen;",
			"FROM feedback |> WHERE id > 0 |> SELECT id, AI.GENERATE(txt, connection_id => 'us.conn').result AS gen;",
			"SELECT id, txt FROM feedback WHERE id > 0 |> EXTEND AI.GENERATE(txt, connection_id => 'us.conn').result AS gen;",
			"FROM feedback |> WHERE id > 0 |> CALL AI.GENERATE_TEXT(MODEL proj.ds.m);",
			"SELECT AI.EMBED('hello');",
			"SELECT (SELECT AI.GENERATE(txt).result) AS g FROM feedback WHERE id > 0;",
		} {
			assert.Empty(t, runSingleRuleOnSQL(t, "BQM002", okSQL, nil, nil, nil), "unexpected BQM002 for %s", okSQL)
		}

		// Temp tables (via ScriptTempTables or single-statement BEGIN...END) suppress BQM002 in AST mode.
		scriptTemps := map[string]struct{}{"tmp": {}}
		for _, tmpSQL := range []string{
			"SELECT AI.GENERATE(txt).result FROM tmp;",
			"FROM tmp |> EXTEND AI.GENERATE(txt).result AS g;",
			"FROM tmp |> CALL AI.GENERATE_TEXT(MODEL proj.ds.m);",
			"SELECT * FROM AI.GENERATE_TEXT(MODEL proj.ds.m, TABLE tmp);",
		} {
			assert.Empty(t, runSingleRuleOnSQL(t, "BQM002", tmpSQL, nil, nil, scriptTemps), "unexpected BQM002 for temp consumer %s", tmpSQL)
		}
		assert.Empty(t, runSingleRuleOnSQL(t, "BQM002", "BEGIN CREATE TEMP TABLE tmp AS SELECT * FROM feedback WHERE id > 0; SELECT AI.GENERATE(txt).result FROM tmp; END;", nil, nil, nil))
	})

	t.Run("BQG003 flags raw GQL path variables", func(t *testing.T) {
		t.Parallel()

		for _, bad := range []string{
			"SELECT * FROM GRAPH_TABLE (g MATCH p = (n:Account) RETURN p);",
			"SELECT * FROM GRAPH_TABLE (g MATCH p = (n:Account) COLUMNS (p));",
		} {
			assert.Len(t, runSingleRuleOnSQL(t, "BQG003", bad, nil, nil, nil), 1, "expected BQG003 for %s", bad)
		}
	})
}

func setupM1R4TestStore(t *testing.T) *catalog.Store {
	t.Helper()

	store := setupM1TestStore(t)

	addTable := func(name string, cols []catalog.ColumnMeta, partField string) {
		meta := &catalog.TableMeta{
			Ref:    catalog.TableRef{Project: "proj", Dataset: "ds", Table: name},
			Type:   catalog.TableTypeTable,
			Schema: cols,
		}
		if partField != "" {
			meta.TimePartitioning = &catalog.TimePartitioning{
				Type:  "DAY",
				Field: partField,
			}
		}
		meta.Normalize(meta.Ref)
		store.PutTable(meta)
	}

	addTable("users_req", []catalog.ColumnMeta{
		{Name: "user_id", Type: "INT64", Mode: catalog.ModeNullable},
		{Name: "other_col", Type: "INT64", Mode: catalog.ModeNullable},
		{Name: "flag", Type: "BOOL", Mode: catalog.ModeNullable},
		{Name: "tags", Type: "STRING", Mode: catalog.ModeRepeated},
		{
			Name: "s",
			Type: "STRUCT",
			Mode: catalog.ModeNullable,
			Fields: []catalog.ColumnMeta{
				{Name: "id", Type: "INT64", Mode: catalog.ModeNullable},
			},
		},
	}, "")

	// Re-register opt_orders with columns needed by BQC001 rewrite semantic checks.
	addTable("opt_orders", []catalog.ColumnMeta{
		{Name: "order_id", Type: "INT64", Mode: catalog.ModeRequired},
		{Name: "order_ts", Type: "TIMESTAMP", Mode: catalog.ModeRequired},
		{Name: "ship_ts", Type: "TIMESTAMP", Mode: catalog.ModeNullable},
		{Name: "status", Type: "STRING", Mode: catalog.ModeNullable},
		{Name: "user_id", Type: "INT64", Mode: catalog.ModeNullable},
		{Name: "other_id", Type: "INT64", Mode: catalog.ModeNullable},
		{Name: "flag", Type: "INT64", Mode: catalog.ModeNullable},
		{Name: "active", Type: "BOOL", Mode: catalog.ModeNullable},
		{Name: "cnt", Type: "INT64", Mode: catalog.ModeNullable},
	}, "order_ts")

	addTable("feedback", []catalog.ColumnMeta{
		{Name: "id", Type: "INT64", Mode: catalog.ModeNullable},
		{Name: "txt", Type: "STRING", Mode: catalog.ModeNullable},
		{Name: "txt2", Type: "STRING", Mode: catalog.ModeNullable},
		{Name: "dt", Type: "DATE", Mode: catalog.ModeNullable},
	}, "")

	addTable("other_tbl", []catalog.ColumnMeta{
		{Name: "id", Type: "INT64", Mode: catalog.ModeNullable},
		{Name: "x", Type: "INT64", Mode: catalog.ModeNullable},
		{Name: "txt", Type: "STRING", Mode: catalog.ModeNullable},
	}, "")

	addTable("part_other", []catalog.ColumnMeta{
		{Name: "id", Type: "INT64", Mode: catalog.ModeNullable},
		{Name: "txt", Type: "STRING", Mode: catalog.ModeNullable},
		{Name: "dt", Type: "DATE", Mode: catalog.ModeNullable},
	}, "dt")

	return store
}

func validateRewrittenSQLParsesAndAnalyzes(t *testing.T, origSQL string, fx rules.FixSpec, store *catalog.Store, checkAnalyze bool) {
	t.Helper()

	require.Len(t, fx.Edits, 1)
	ed := fx.Edits[0]
	rewritten := origSQL[:ed.Start] + ed.NewText + origSQL[ed.End:]

	require.NoError(t, wasm.Init())
	po, err := wasm.NewParserOptions()
	require.NoError(t, err)

	var (
		ao *googlesql.AnalyzerOptions
		tf *googlesql.TypeFactory
	)
	if checkAnalyze && store != nil {
		ao, tf, err = wasm.NewAnalyzerOptions()
		require.NoError(t, err)
	}

	fr, err := wasm.WithLockErr(func() (*sqlir.FlatResolved, error) {
		loc, lErr := googlesql.NewParseResumeLocationFromString(rewritten)
		if lErr != nil {
			return nil, lErr
		}

		pOut, pErr := googlesql.ParseNextScriptStatement(loc, po)
		if pErr != nil {
			return nil, pErr
		}

		astStmt, sErr := pOut.Statement()
		if sErr != nil {
			return nil, sErr
		}

		if checkAnalyze && store != nil {
			cat, cErr := catalog.NewCatalogForAnalysis(store, nil, nil)
			if cErr != nil {
				return nil, cErr
			}

			tokens, mask := syntax.ScanWithFlags(rewritten)
			flatAST, fErr := sqlir.ExtractFlatASTLocked(rewritten, astStmt, tokens, mask)
			if fErr != nil {
				return nil, fErr
			}

			aOut, aErr := googlesql.AnalyzeStatementFromParserAST(astStmt, ao, rewritten, cat.GoogleSQLCatalog(), tf)
			if aErr != nil {
				return nil, aErr
			}

			return sqlir.ExtractFlatResolvedOutputLocked(rewritten, flatAST, aOut, cat)
		}

		return &sqlir.FlatResolved{}, nil
	})
	wasm.MaybeNudgeGC()
	require.NoError(t, err, "rewritten SQL failed parse/analyze: %s", rewritten)

	if fr != nil && len(fr.TableScans) > 0 {
		// Ensure NOT EXISTS rewrite did not collapse both sides of equality to opt_orders.
		hasUsersRef := false
		hasOrdersRef := false
		for _, cr := range fr.ColRefs {
			if cr.OriginScanID == 0 || int(cr.OriginScanID-1) >= len(fr.TableScans) {
				continue
			}

			tbl := fr.TableScans[cr.OriginScanID-1].TableRef.Table
			if strings.EqualFold(tbl, "users_req") {
				hasUsersRef = true
			}
			if strings.EqualFold(tbl, "opt_orders") {
				hasOrdersRef = true
			}
		}
		if strings.Contains(origSQL, "users_req") && strings.Contains(origSQL, "opt_orders") {
			assert.True(t, hasUsersRef && hasOrdersRef, "rewritten SQL lost outer/inner table reference split (%v/%v): %s", hasUsersRef, hasOrdersRef, rewritten)
		}
	}

	assert.Empty(t, runSingleRuleOnSQL(t, "BQC001", rewritten, nil, nil, nil), "rewritten SQL still triggers BQC001 (AST): %s", rewritten)
	if store != nil {
		assert.Empty(t, runSingleRuleOnSQL(t, "BQC001", rewritten, store, nil, nil), "rewritten SQL still triggers BQC001 (Resolved): %s", rewritten)
	}
}

func TestBQC001Iteration4HolisticSafetyAndParens(t *testing.T) {
	t.Parallel()

	store := setupM1R4TestStore(t)

	type bqcCase struct {
		name          string
		sql           string
		wantFixCount  int
		wantSubstr    string
		canAnalyzeFix bool
	}

	cases := []bqcCase{
		{
			name:         "unqualified LHS same col suppressed",
			sql:          "SELECT user_id FROM users_req WHERE user_id NOT IN (SELECT o.user_id FROM opt_orders AS o);",
			wantFixCount: 0,
		},
		{
			name:         "unqualified LHS diff col suppressed",
			sql:          "SELECT user_id FROM users_req WHERE user_id NOT IN (SELECT o.other_id FROM opt_orders AS o);",
			wantFixCount: 0,
		},
		{
			name:         "unqualified inside compound LHS suppressed",
			sql:          "SELECT u.user_id FROM users_req AS u WHERE COALESCE(u.user_id, other_col) NOT IN (SELECT o.user_id FROM opt_orders AS o);",
			wantFixCount: 0,
		},
		{
			name:         "unqualified struct base suppressed",
			sql:          "SELECT s.id FROM users_req WHERE s.id NOT IN (SELECT o.id FROM opt_orders AS o);",
			wantFixCount: 0,
		},
		{
			name:         "parenthesized unqualified struct base suppressed",
			sql:          "SELECT (s).id FROM users_req WHERE (s).id NOT IN (SELECT o.id FROM opt_orders AS o);",
			wantFixCount: 0,
		},
		{
			name:         "compound LHS plus 1 with inner alias collision suppressed",
			sql:          "SELECT u.user_id FROM users_req AS u WHERE (u.user_id + 1) NOT IN (SELECT u.user_id + 1 FROM opt_orders AS u);",
			wantFixCount: 0,
		},
		{
			name:         "CAST LHS with inner alias collision suppressed",
			sql:          "SELECT u.user_id FROM users_req AS u WHERE CAST(u.user_id AS STRING) NOT IN (SELECT CAST(u.user_id AS STRING) FROM opt_orders AS u);",
			wantFixCount: 0,
		},
		{
			name:         "LOWER LHS with inner alias collision suppressed",
			sql:          "SELECT u.user_id FROM users_req AS u WHERE LOWER(u.user_id) NOT IN (SELECT LOWER(u.user_id) FROM opt_orders AS u);",
			wantFixCount: 0,
		},
		{
			name:         "CAST LHS with shadowed JOIN alias suppressed",
			sql:          "SELECT u.user_id FROM users_req AS u WHERE CAST(u.user_id AS STRING) NOT IN (SELECT CAST(o.user_id AS STRING) FROM opt_orders AS o JOIN users_req AS u ON o.user_id = u.user_id);",
			wantFixCount: 0,
		},
		{
			name:         "COALESCE LHS diff proj with shadowed alias suppressed",
			sql:          "SELECT u.user_id FROM users_req AS u WHERE COALESCE(u.user_id, 0) NOT IN (SELECT u.other_id FROM opt_orders AS u);",
			wantFixCount: 0,
		},
		{
			name:         "multi-part unaliased inner FROM collision suppressed",
			sql:          "SELECT proj.ds.opt_orders.user_id FROM proj.ds.opt_orders WHERE proj.ds.opt_orders.user_id NOT IN (SELECT opt_orders.user_id FROM proj.ds.opt_orders);",
			wantFixCount: 0,
		},
		{
			name:         "analytic LHS in QUALIFY suppressed",
			sql:          "SELECT u.user_id FROM users_req AS u QUALIFY ROW_NUMBER() OVER (ORDER BY u.user_id) NOT IN (SELECT o.user_id FROM opt_orders AS o);",
			wantFixCount: 0,
		},
		{
			name:         "subquery inside LHS suppressed",
			sql:          "SELECT u.user_id FROM users_req AS u WHERE COALESCE(u.user_id, (SELECT MAX(x.id) FROM other_tbl AS x)) NOT IN (SELECT o.user_id FROM opt_orders AS o);",
			wantFixCount: 0,
		},
		{
			name:         "inner pipe LIMIT suppressed",
			sql:          "SELECT u.user_id FROM users_req AS u WHERE u.user_id NOT IN (SELECT o.user_id FROM opt_orders AS o |> LIMIT 5);",
			wantFixCount: 0,
		},
		{
			name:          "FlagParenthesized OR and binary projection preserve parens",
			sql:           "SELECT u.user_id FROM users_req AS u WHERE (u.user_id = 1 OR u.user_id = 2) NOT IN (SELECT o.flag = 1 FROM opt_orders AS o);",
			wantFixCount:  1,
			wantSubstr:    "(o.flag = 1) = (u.user_id = 1 OR u.user_id = 2)",
			canAnalyzeFix: true,
		},
		{
			name:          "unparenthesized NOT projection wrapped",
			sql:           "SELECT u.flag FROM users_req AS u WHERE u.flag NOT IN (SELECT NOT o.active FROM opt_orders AS o);",
			wantFixCount:  1,
			wantSubstr:    "(NOT o.active) = u.flag",
			canAnalyzeFix: true,
		},
		{
			name:          "distinct compound CAST emits valid rewrite",
			sql:           "SELECT u.user_id FROM users_req AS u WHERE CAST(u.user_id AS STRING) NOT IN (SELECT CAST(o.user_id AS STRING) FROM opt_orders AS o);",
			wantFixCount:  1,
			wantSubstr:    "CAST(o.user_id AS STRING) = CAST(u.user_id AS STRING)",
			canAnalyzeFix: true,
		},
		{
			name:          "distinct parenthesized dot-identifier ((u).user_id) preserves parens",
			sql:           "SELECT u.user_id FROM users_req AS u WHERE ((u).user_id) NOT IN (SELECT o.user_id FROM opt_orders AS o);",
			wantFixCount:  1,
			wantSubstr:    "o.user_id = ((u).user_id)",
			canAnalyzeFix: true,
		},
		{
			name:         "lambda parameter in LHS allowed when outer cols qualified",
			sql:          "SELECT u.user_id FROM users_req AS u WHERE ARRAY_LENGTH(ARRAY_FILTER(u.tags, t -> t != '')) NOT IN (SELECT o.cnt FROM opt_orders AS o);",
			wantFixCount: 1,
			wantSubstr:   "o.cnt = ARRAY_LENGTH(ARRAY_FILTER(u.tags, t -> t != ''))",
		},
		{
			name:         "lambda parameter with unqualified bad_col in body suppressed",
			sql:          "SELECT u.user_id FROM users_req AS u WHERE ARRAY_LENGTH(ARRAY_FILTER(u.tags, t -> t != bad_col)) NOT IN (SELECT o.cnt FROM opt_orders AS o);",
			wantFixCount: 0,
		},
		{
			name:         "NULL LHS fix suppressed",
			sql:          "SELECT u.user_id FROM users_req AS u WHERE NULL NOT IN (SELECT o.user_id FROM opt_orders AS o);",
			wantFixCount: 0,
		},
		{
			name:         "param LHS emits valid fix",
			sql:          "SELECT u.user_id FROM users_req AS u WHERE @p NOT IN (SELECT o.user_id FROM opt_orders AS o);",
			wantFixCount: 1,
			wantSubstr:   "o.user_id = @p",
		},
		{
			name:          "pipe outer FROM WHERE emits valid fix",
			sql:           "FROM users_req AS u |> WHERE u.user_id NOT IN (SELECT o.user_id FROM opt_orders AS o);",
			wantFixCount:  1,
			wantSubstr:    "o.user_id = u.user_id",
			canAnalyzeFix: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			astFindings := runSingleRuleOnSQL(t, "BQC001", tc.sql, nil, nil, nil)
			require.Len(t, astFindings, 1, "expected 1 AST BQC001 for %s", tc.sql)
			require.Len(t, astFindings[0].Fixes, tc.wantFixCount, "AST fix count mismatch for %s", tc.sql)

			resFindings := runSingleRuleOnSQL(t, "BQC001", tc.sql, store, nil, nil)
			assert.LessOrEqual(t, len(resFindings), len(astFindings), "TierHybrid monotonicity violated for %s", tc.sql)

			if len(resFindings) == 1 {
				require.Len(t, resFindings[0].Fixes, tc.wantFixCount, "Resolved fix count mismatch for %s", tc.sql)
				if tc.wantFixCount == 1 {
					assert.Equal(t, astFindings[0].Fixes[0].Edits[0].NewText, resFindings[0].Fixes[0].Edits[0].NewText)
				}
			}

			if tc.wantFixCount == 1 {
				fx := astFindings[0].Fixes[0]
				if tc.wantSubstr != "" {
					assert.Contains(t, fx.Edits[0].NewText, tc.wantSubstr)
				}
				var analyzeStore *catalog.Store
				if tc.canAnalyzeFix {
					analyzeStore = store
				}
				validateRewrittenSQLParsesAndAnalyzes(t, tc.sql, fx, analyzeStore, tc.canAnalyzeFix)
			}
		})
	}
}

func TestBQM002Iteration4HolisticBoundedness(t *testing.T) {
	t.Parallel()

	store := setupM1R4TestStore(t)
	scriptTemps := map[string]struct{}{
		"tmp":    {},
		"tmp2":   {},
		"tmp_t2": {},
	}

	type bqmCase struct {
		name          string
		sql           string
		want          int
		verifyAnalyze bool
	}

	cases := []bqmCase{
		// TABLE tmp & ASTTableClause / ASTSetOperation
		{name: "TABLE tmp CTE", sql: "WITH c AS (TABLE tmp) SELECT AI.GENERATE(txt).result FROM c;", want: 0},
		{name: "TABLE tmp subquery", sql: "SELECT AI.GENERATE(txt).result FROM (TABLE tmp);", want: 0},
		{name: "TABLE tmp pipe FROM", sql: "FROM (TABLE tmp) |> EXTEND AI.GENERATE(txt).result AS g;", want: 0},
		{name: "TABLE tmp pipe root", sql: "TABLE tmp |> EXTEND AI.GENERATE(txt).result AS g;", want: 0},
		{name: "TABLE feedback CTE unbounded", sql: "WITH c AS (TABLE feedback) SELECT AI.GENERATE(txt).result FROM c;", want: 1},
		{name: "TABLE feedback subquery unbounded", sql: "SELECT AI.GENERATE(txt).result FROM (TABLE feedback);", want: 1},
		{name: "UNION ALL temp CTE", sql: "WITH c AS (SELECT * FROM tmp UNION ALL SELECT * FROM tmp2) SELECT AI.GENERATE(txt).result FROM c;", want: 0},
		{name: "UNION ALL mixed CTE", sql: "WITH c AS (SELECT * FROM tmp UNION ALL SELECT * FROM feedback) SELECT AI.GENERATE(txt).result FROM c;", want: 1},
		{name: "UNION ALL outer LIMIT CTE", sql: "WITH c AS (SELECT * FROM feedback UNION ALL SELECT * FROM feedback LIMIT 10) SELECT AI.GENERATE(txt).result FROM c;", want: 0},
		{name: "pipe UNION ALL unbounded branch", sql: "FROM tmp |> UNION ALL (SELECT * FROM feedback) |> EXTEND AI.GENERATE(txt).result AS g;", want: 1},
		{name: "pipe UNION ALL bounded TABLE branch", sql: "FROM tmp |> UNION ALL (TABLE tmp2) |> EXTEND AI.GENERATE(txt).result AS g;", want: 0},
		// Parenthesized LIMIT / pipe LIMIT / WHERE
		{name: "parenthesized SELECT LIMIT", sql: "(SELECT AI.GENERATE(txt).result FROM feedback) LIMIT 10;", want: 0},
		{name: "double parenthesized SELECT LIMIT", sql: "((SELECT AI.GENERATE(txt).result FROM feedback)) LIMIT 10;", want: 0},
		{name: "parenthesized SELECT pipe LIMIT", sql: "(SELECT AI.GENERATE(txt).result FROM feedback) |> LIMIT 10;", want: 0},
		{name: "parenthesized SELECT pipe WHERE", sql: "(SELECT AI.GENERATE(txt).result FROM feedback) |> WHERE id > 0;", want: 1},
		{name: "outer LIMIT before pipe EXTEND", sql: "(SELECT * FROM feedback) LIMIT 10 |> EXTEND AI.GENERATE(txt).result AS g;", want: 0},
		{name: "UNION ALL branch with outer LIMIT", sql: "(SELECT AI.GENERATE(txt).result FROM feedback) UNION ALL (SELECT AI.GENERATE(txt).result FROM tmp) LIMIT 10;", want: 1},
		// SQL WHERE / QUALIFY AI.GENERATE_BOOL parity
		{name: "SQL WHERE AI.GENERATE_BOOL", sql: "SELECT * FROM feedback WHERE AI.GENERATE_BOOL(txt, connection_id => 'us.conn').result;", want: 1},
		{name: "SQL WHERE id > 0 OR AI.GENERATE_BOOL", sql: "SELECT * FROM feedback WHERE id > 0 OR AI.GENERATE_BOOL(txt).result;", want: 1},
		{name: "SQL WHERE id > 0 AND AI.GENERATE_BOOL", sql: "SELECT * FROM feedback WHERE id > 0 AND AI.GENERATE_BOOL(txt).result;", want: 0},
		{name: "pipe WHERE id > 0 AND AI.GENERATE_BOOL", sql: "FROM feedback |> WHERE id > 0 AND AI.GENERATE_BOOL(txt).result;", want: 0},
		{name: "SQL WHERE AI.GENERATE_BOOL with LIMIT", sql: "SELECT * FROM feedback WHERE AI.GENERATE_BOOL(txt).result LIMIT 10;", want: 0},
		{name: "temp table WHERE AI.GENERATE_BOOL", sql: "SELECT * FROM tmp WHERE AI.GENERATE_BOOL(txt).result;", want: 0},
		{name: "SQL QUALIFY AI.GENERATE_BOOL", sql: "SELECT * FROM feedback QUALIFY AI.GENERATE_BOOL(txt).result;", want: 1},
		{name: "SQL WHERE AI.GENERATE_BOOL AND AI.GENERATE_BOOL", sql: "SELECT * FROM feedback WHERE AI.GENERATE_BOOL(txt).result AND AI.GENERATE_BOOL(txt).result;", want: 2},
		// No-FROM & correlated scalar subqueries
		{name: "no-FROM correlated scalar LIMIT 1", sql: "SELECT (SELECT AI.GENERATE(txt).result LIMIT 1) AS g FROM feedback;", want: 1},
		{name: "no-FROM correlated scalar WHERE", sql: "SELECT (SELECT AI.GENERATE(txt).result WHERE txt IS NOT NULL) AS g FROM feedback;", want: 1},
		{name: "no-FROM correlated scalar bounded outer", sql: "SELECT (SELECT AI.GENERATE(txt).result LIMIT 1) AS g FROM feedback WHERE id > 0;", want: 0},
		{name: "no-FROM uncorrelated scalar inside outer", sql: "SELECT (SELECT AI.EMBED('hello') LIMIT 1) AS g FROM feedback;", want: 0},
		{name: "top-level no-FROM", sql: "SELECT AI.EMBED('hello');", want: 0},
		{name: "nested correlated FROM over unfiltered outer", sql: "SELECT (SELECT AI.GENERATE(t2.txt).result FROM other_tbl AS t2 WHERE t2.id = f.id) FROM feedback AS f;", want: 1},
		{name: "nested correlated FROM in pipe EXTEND", sql: "FROM feedback AS f |> EXTEND (SELECT AI.GENERATE(t2.txt).result FROM other_tbl AS t2 WHERE t2.id = f.id) AS g;", want: 1},
		{name: "nested correlated FROM with filtered outer", sql: "SELECT (SELECT AI.GENERATE(t2.txt).result FROM other_tbl AS t2 WHERE t2.id = f.id) FROM feedback AS f WHERE f.id > 0;", want: 0},
		{name: "nested unfiltered FROM inside filtered outer", sql: "SELECT (SELECT AI.GENERATE(t2.txt).result FROM other_tbl AS t2) FROM feedback AS f WHERE f.id > 0;", want: 1},
		{name: "uncorrelated temp subquery in unfiltered outer", sql: "SELECT (SELECT AI.GENERATE(t2.txt).result FROM tmp_t2 AS t2) FROM feedback AS f;", want: 0},
		{name: "correlated temp subquery in unfiltered outer", sql: "SELECT (SELECT AI.GENERATE(t2.txt).result FROM tmp_t2 AS t2 WHERE t2.id = f.id) FROM feedback AS f;", want: 1},
		{name: "correlated partitioned subquery in unfiltered outer", sql: "SELECT (SELECT AI.GENERATE(t2.txt).result FROM part_other AS t2 WHERE t2.id = f.id AND t2.dt = DATE '2026-01-01') FROM feedback AS f;", want: 1},
		{name: "uncorrelated bounded scalar subquery", sql: "SELECT (SELECT AI.GENERATE(t2.txt).result FROM other_tbl AS t2 WHERE t2.id = 1 LIMIT 1) FROM feedback AS f;", want: 0},
		{name: "shadowed alias in scalar subquery", sql: "SELECT (SELECT AI.GENERATE(f.txt).result FROM other_tbl AS f WHERE f.id = 1) FROM feedback AS f;", want: 0},
		// Pipe JOIN & cycle safety
		{name: "pipe WHERE then unbounded JOIN then EXTEND", sql: "FROM feedback |> WHERE id > 0 |> JOIN other_tbl ON feedback.id = other_tbl.id |> EXTEND AI.GENERATE(txt).result AS g;", want: 1},
		{name: "pipe WHERE then unbounded JOIN then LIMIT then EXTEND", sql: "FROM feedback |> WHERE id > 0 |> JOIN other_tbl ON feedback.id = other_tbl.id |> LIMIT 10 |> EXTEND AI.GENERATE(txt).result AS g;", want: 0},
		{name: "pipe WHERE then bounded temp JOIN then EXTEND", sql: "FROM feedback |> WHERE id > 0 |> JOIN tmp ON feedback.id = tmp.id |> EXTEND AI.GENERATE(txt).result AS g;", want: 0},
		{name: "recursive CTE cycle safety", sql: "WITH RECURSIVE c AS (TABLE c) SELECT AI.GENERATE(txt).result FROM c;", want: 1},
		// Iteration 5: ASTFromQuery, correlated ASTTableSubquery inside ASTExpressionSubquery, AI-only ASTExpressionSubquery in WHERE
		{name: "pipe FROM UNNEST AI.GENERATE", sql: "FROM feedback AS f, UNNEST([AI.GENERATE(f.txt).result]) AS g;", want: 1},
		{name: "pipe FROM UNNEST AI.GENERATE before LIMIT 10", sql: "FROM feedback AS f, UNNEST([AI.GENERATE(f.txt).result]) AS g |> LIMIT 10;", want: 1},
		{name: "pipe FROM JOIN ON AI.GENERATE_BOOL", sql: "FROM feedback AS f JOIN other_tbl AS o ON f.id = o.id AND AI.GENERATE_BOOL(f.txt).result;", want: 1},
		{name: "SQL FROM JOIN ON AI.GENERATE_BOOL parity", sql: "SELECT * FROM feedback AS f JOIN other_tbl AS o ON f.id = o.id AND AI.GENERATE_BOOL(f.txt).result;", want: 1},
		{name: "pipe FROM JOIN ON AI.GENERATE_BOOL before LIMIT 10", sql: "FROM feedback AS f JOIN other_tbl AS o ON f.id = o.id AND AI.GENERATE_BOOL(f.txt).result |> LIMIT 10;", want: 1},
		{name: "pipe FROM tmp UNNEST AI.GENERATE", sql: "FROM tmp AS f, UNNEST([AI.GENERATE(f.txt).result]) AS g;", want: 0},
		{name: "correlated ASTTableSubquery inside scalar subquery", sql: "SELECT (SELECT x FROM (SELECT AI.GENERATE(f.txt).result AS x)) FROM feedback AS f;", want: 1},
		{name: "correlated unqualified ASTTableSubquery inside scalar subquery", sql: "SELECT (SELECT x FROM (SELECT AI.GENERATE(txt).result AS x)) FROM feedback;", want: 1},
		{name: "correlated ASTTableSubquery inside scalar subquery with outer WHERE", sql: "SELECT (SELECT x FROM (SELECT AI.GENERATE(f.txt).result AS x)) FROM feedback AS f WHERE f.id > 0;", want: 0},
		{name: "correlated temp ASTTableSubquery inside scalar subquery over unfiltered outer", sql: "SELECT (SELECT x FROM (SELECT AI.GENERATE(t2.txt).result AS x FROM tmp_t2 AS t2 WHERE t2.id = f.id)) FROM feedback AS f;", want: 1},
		{name: "uncorrelated ASTTableSubquery inside scalar subquery", sql: "SELECT (SELECT x FROM (SELECT 1 AS x WHERE AI.GENERATE_BOOL('a').result)) FROM feedback AS f;", want: 0},
		{name: "uncorrelated top-level temp ASTTableSubquery", sql: "SELECT * FROM (SELECT AI.GENERATE(txt).result FROM tmp);", want: 0},
		{name: "SQL WHERE AI-only scalar subquery AND AI.GENERATE_BOOL", sql: "SELECT * FROM feedback WHERE (SELECT AI.GENERATE_BOOL(txt).result) AND AI.GENERATE_BOOL(txt2).result;", want: 2},
		{name: "pipe WHERE AI-only scalar subquery AND AI.GENERATE_BOOL", sql: "FROM feedback |> WHERE (SELECT AI.GENERATE_BOOL(txt).result) AND AI.GENERATE_BOOL(txt2).result;", want: 2},
		{name: "SQL WHERE non-AI scalar subquery AND AI.GENERATE_BOOL", sql: "SELECT * FROM feedback WHERE (SELECT MAX(x) FROM other_tbl) > 0 AND AI.GENERATE_BOOL(txt).result;", want: 0},
		{name: "SQL WHERE uncorrelated subquery with inner WHERE non-AI bound AND AI.GENERATE_BOOL", sql: "SELECT * FROM feedback WHERE (SELECT MAX(o.id) FROM other_tbl AS o WHERE o.id > 0 AND AI.GENERATE_BOOL(o.txt).result) > 0 AND AI.GENERATE_BOOL(feedback.txt).result;", want: 0},
		{name: "SQL WHERE correlated subquery with inner WHERE non-AI bound over unfiltered outer", sql: "SELECT * FROM feedback WHERE (SELECT TRUE FROM other_tbl AS o WHERE o.id = feedback.id AND o.id > 0 AND AI.GENERATE_BOOL(o.txt).result) AND AI.GENERATE_BOOL(feedback.txt).result;", want: 1},
		{name: "SQL WHERE subquery without WHERE clause AND AI.GENERATE_BOOL", sql: "SELECT * FROM feedback WHERE (SELECT id > 0 AND AI.GENERATE_BOOL(txt).result) AND AI.GENERATE_BOOL(txt2).result;", want: 2},
		{name: "SQL WHERE outer non-AI bound with AI scalar subquery AND AI.GENERATE_BOOL", sql: "SELECT * FROM feedback WHERE id > 0 AND (SELECT AI.GENERATE_BOOL(txt).result) AND AI.GENERATE_BOOL(txt2).result;", want: 0},
		// Iteration 6: AI-backed FROM-source WHERE b rejection + UNNEST/derived-table correlation
		{name: "SQL WHERE derived AI-only FROM WHERE b AND AI.GENERATE_BOOL", sql: "SELECT * FROM feedback WHERE (SELECT b FROM (SELECT AI.GENERATE_BOOL(txt).result AS b) WHERE b) AND AI.GENERATE_BOOL(txt2).result;", want: 2},
		{name: "SQL WHERE derived AI-only without dot-result WHERE b AND AI.GENERATE_BOOL", sql: "SELECT * FROM feedback WHERE (SELECT b FROM (SELECT AI.GENERATE_BOOL(txt).result AS b) WHERE b) AND AI.GENERATE_BOOL(txt2).result;", want: 2, verifyAnalyze: true},
		{name: "SQL WHERE qualified derived AI-only FROM WHERE b AND AI.GENERATE_BOOL", sql: "SELECT * FROM feedback AS f WHERE (SELECT b FROM (SELECT AI.GENERATE_BOOL(f.txt).result AS b) WHERE b) AND AI.GENERATE_BOOL(f.txt2).result;", want: 2},
		{name: "pipe WHERE derived AI-only FROM WHERE b AND AI.GENERATE_BOOL", sql: "FROM feedback |> WHERE (SELECT b FROM (SELECT AI.GENERATE_BOOL(txt).result AS b) WHERE b) AND AI.GENERATE_BOOL(txt2).result;", want: 2},
		{name: "EXISTS derived AI-only FROM WHERE b AND AI.GENERATE_BOOL", sql: "SELECT * FROM feedback WHERE EXISTS (SELECT 1 FROM (SELECT AI.GENERATE_BOOL(txt).result AS b) WHERE b) AND AI.GENERATE_BOOL(txt2).result;", want: 2},
		{name: "EXISTS qualified derived AI-only FROM WHERE b AND AI.GENERATE_BOOL", sql: "SELECT * FROM feedback AS f WHERE EXISTS (SELECT 1 FROM (SELECT AI.GENERATE_BOOL(f.txt).result AS b) WHERE b) AND AI.GENERATE_BOOL(f.txt2).result;", want: 2},
		{name: "UNNEST AI-only FROM WHERE b AND AI.GENERATE_BOOL", sql: "SELECT * FROM feedback WHERE (SELECT b FROM UNNEST([AI.GENERATE_BOOL(txt).result]) AS b WHERE b) AND AI.GENERATE_BOOL(txt2).result;", want: 2},
		{name: "qualified UNNEST AI-only FROM WHERE b AND AI.GENERATE_BOOL", sql: "SELECT * FROM feedback AS f WHERE (SELECT b FROM UNNEST([AI.GENERATE_BOOL(f.txt).result]) AS b WHERE b) AND AI.GENERATE_BOOL(f.txt2).result;", want: 2},
		{name: "pipe subquery EXTEND AI-only then WHERE b AND AI.GENERATE_BOOL", sql: "SELECT * FROM feedback WHERE (FROM (SELECT 1 AS one) |> EXTEND AI.GENERATE_BOOL(txt).result AS b |> WHERE b |> SELECT b) AND AI.GENERATE_BOOL(txt2).result;", want: 2, verifyAnalyze: true},
		{name: "pipe subquery FROM feedback EXTEND AI-only then WHERE b AND AI.GENERATE_BOOL", sql: "SELECT * FROM feedback WHERE (FROM feedback AS f2 |> EXTEND AI.GENERATE_BOOL(f2.txt).result AS b |> WHERE b |> SELECT b) AND AI.GENERATE_BOOL(txt2).result;", want: 2, verifyAnalyze: true},
		{name: "pipe subquery FROM UNNEST AI-only then WHERE b AND AI.GENERATE_BOOL", sql: "SELECT * FROM feedback WHERE (FROM UNNEST([AI.GENERATE_BOOL(txt).result]) AS b |> WHERE b |> SELECT b) AND AI.GENERATE_BOOL(txt2).result;", want: 2, verifyAnalyze: true},
		{name: "pipe subquery SELECT AI-only then WHERE b AND AI.GENERATE_BOOL", sql: "SELECT * FROM feedback WHERE (SELECT AI.GENERATE_BOOL(txt).result AS b |> WHERE b) AND AI.GENERATE_BOOL(txt2).result;", want: 2, verifyAnalyze: true},
		{name: "pipe subquery bounded WHERE before EXTEND AI-only then WHERE b", sql: "SELECT * FROM feedback WHERE (FROM other_tbl AS o |> WHERE o.id > 0 |> EXTEND AI.GENERATE_BOOL(o.txt).result AS b |> WHERE b |> SELECT b) AND AI.GENERATE_BOOL(txt2).result;", want: 0, verifyAnalyze: true},
		{name: "CTE AI-only inside subquery WHERE b AND AI.GENERATE_BOOL", sql: "WITH c AS (SELECT AI.GENERATE_BOOL(o.txt).result AS b FROM other_tbl AS o) SELECT * FROM feedback WHERE (SELECT b FROM c WHERE b) AND AI.GENERATE_BOOL(txt2).result;", want: 2, verifyAnalyze: true},
		{name: "EXISTS UNNEST([1]) unqualified outer txt", sql: "SELECT * FROM feedback WHERE EXISTS (SELECT 1 FROM UNNEST([1]) WHERE AI.GENERATE_BOOL(txt).result);", want: 1},
		{name: "scalar UNNEST([1]) AS u unqualified outer txt", sql: "SELECT (SELECT AI.GENERATE(txt).result FROM UNNEST([1]) AS u) FROM feedback;", want: 1, verifyAnalyze: true},
		{name: "scalar derived SELECT 1 AS one unqualified outer txt", sql: "SELECT (SELECT AI.GENERATE(txt).result FROM (SELECT 1 AS one)) FROM feedback;", want: 1, verifyAnalyze: true},
		{name: "EXISTS UNNEST([1]) AND AI.GENERATE_BOOL(txt2).result", sql: "SELECT * FROM feedback WHERE EXISTS (SELECT 1 FROM UNNEST([1]) WHERE AI.GENERATE_BOOL(txt).result) AND AI.GENERATE_BOOL(txt2).result;", want: 2},
		{name: "IN UNNEST([1]) unqualified id and txt AND AI.GENERATE_BOOL(txt2).result", sql: "SELECT * FROM feedback WHERE id IN (SELECT id FROM UNNEST([1]) WHERE AI.GENERATE_BOOL(txt).result) AND AI.GENERATE_BOOL(txt2).result;", want: 2},
		{name: "negative control UNNEST(['a','b']) AS u LIMIT 1", sql: "SELECT (SELECT AI.GENERATE(u).result FROM UNNEST(['a', 'b']) AS u LIMIT 1) FROM feedback;", want: 0, verifyAnalyze: true},
		{name: "negative control EXISTS UNNEST([STRUCT('a' AS txt)])", sql: "SELECT * FROM feedback WHERE EXISTS (SELECT 1 FROM UNNEST([STRUCT('a' AS txt)]) WHERE AI.GENERATE_BOOL(txt).result);", want: 0},
		{name: "negative control scalar UNNEST([STRUCT('a' AS txt)])", sql: "SELECT (SELECT AI.GENERATE(txt).result FROM UNNEST([STRUCT('a' AS txt)]) LIMIT 1) FROM feedback;", want: 0, verifyAnalyze: true},
		{name: "UNNEST([STRUCT('a' AS other)]) unqualified outer txt", sql: "SELECT (SELECT AI.GENERATE(txt).result FROM UNNEST([STRUCT('a' AS other)]) LIMIT 1) FROM feedback;", want: 1, verifyAnalyze: true},
		{name: "negative control UNNEST WITH OFFSET AS txt LIMIT 1", sql: "SELECT (SELECT AI.GENERATE(txt).result FROM UNNEST(['a', 'b']) AS u WITH OFFSET AS txt LIMIT 1) FROM feedback;", want: 0, verifyAnalyze: true},
		{name: "UNNEST WITH OFFSET default offset unqualified outer txt", sql: "SELECT (SELECT AI.GENERATE(txt).result FROM UNNEST(['a', 'b']) AS u WITH OFFSET LIMIT 1) FROM feedback;", want: 1, verifyAnalyze: true},
		{name: "negative control UNNEST WITH OFFSET default offset used", sql: "SELECT (SELECT AI.GENERATE(CAST(offset AS STRING)).result FROM UNNEST(['a', 'b']) AS u WITH OFFSET LIMIT 1) FROM feedback;", want: 0, verifyAnalyze: true},
		{name: "negative control UNNEST ARRAY<STRUCT<txt STRING>>", sql: "SELECT (SELECT AI.GENERATE(txt).result FROM UNNEST(ARRAY<STRUCT<txt STRING>>[STRUCT('a')]) LIMIT 1) FROM feedback;", want: 0, verifyAnalyze: true},
		{name: "UNNEST ARRAY<INT64> unqualified outer txt", sql: "SELECT (SELECT AI.GENERATE(txt).result FROM UNNEST(ARRAY<INT64>[1, 2]) LIMIT 1) FROM feedback;", want: 1, verifyAnalyze: true},
		{name: "UNNEST(SPLIT(txt, ',')) AS x outer txt in input", sql: "SELECT (SELECT AI.GENERATE(x).result FROM UNNEST(SPLIT(txt, ',')) AS x LIMIT 1) FROM feedback;", want: 1, verifyAnalyze: true},
		{name: "negative control UNNEST(SPLIT('a,b', ',')) AS x", sql: "SELECT (SELECT AI.GENERATE(x).result FROM UNNEST(SPLIT('a,b', ',')) AS x LIMIT 1) FROM feedback;", want: 0, verifyAnalyze: true},
		{name: "derived SELECT * FROM (SELECT 1 AS one) unqualified outer txt", sql: "SELECT (SELECT AI.GENERATE(txt).result FROM (SELECT * FROM (SELECT 1 AS one))) FROM feedback;", want: 1, verifyAnalyze: true},
		{name: "derived SELECT 1 AS one |> WHERE one = 1 unqualified outer txt", sql: "SELECT (SELECT AI.GENERATE(txt).result FROM (FROM (SELECT 1 AS one) |> WHERE one = 1)) FROM feedback;", want: 1, verifyAnalyze: true},
		{name: "negative control derived SELECT 'a' AS one", sql: "SELECT (SELECT AI.GENERATE(one).result FROM (SELECT 'a' AS one)) FROM feedback;", want: 0, verifyAnalyze: true},
		{name: "negative control other_tbl LIMIT 1 could own txt", sql: "SELECT (SELECT AI.GENERATE(txt).result FROM other_tbl LIMIT 1) FROM feedback;", want: 0, verifyAnalyze: true},
		{name: "negative control derived SELECT * FROM other_tbl LIMIT 1", sql: "SELECT (SELECT AI.GENERATE(txt).result FROM (SELECT * FROM other_tbl LIMIT 1)) FROM feedback;", want: 0, verifyAnalyze: true},
		{name: "negative control derived SELECT AS STRUCT", sql: "SELECT (SELECT AI.GENERATE(txt).result FROM (SELECT AS STRUCT 'a' AS txt)) FROM feedback;", want: 0, verifyAnalyze: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if tc.verifyAnalyze {
				assertAnalyzesCleanly(t, store, tc.sql)
			}

			astFindings := runSingleRuleOnSQL(t, "BQM002", tc.sql, nil, nil, scriptTemps)
			assert.Len(t, astFindings, tc.want, "AST BQM002 mismatch for %s", tc.sql)

			resFindings := runSingleRuleOnSQL(t, "BQM002", tc.sql, store, nil, scriptTemps)
			assert.Len(t, resFindings, tc.want, "Resolved BQM002 mismatch for %s", tc.sql)
			assert.LessOrEqual(t, len(resFindings), len(astFindings), "TierHybrid monotonicity violated for %s", tc.sql)
		})
	}
}

func assertAnalyzesCleanly(t *testing.T, store *catalog.Store, stmtSQL string) {
	t.Helper()

	require.NoError(t, wasm.Init())
	po, err := wasm.NewParserOptions()
	require.NoError(t, err)
	ao, tf, err := wasm.NewAnalyzerOptions()
	require.NoError(t, err)

	_, err = wasm.WithLockErr(func() (struct{}, error) {
		loc, lErr := googlesql.NewParseResumeLocationFromString(stmtSQL)
		if lErr != nil {
			return struct{}{}, lErr
		}
		pOut, pErr := googlesql.ParseNextScriptStatement(loc, po)
		if pErr != nil {
			return struct{}{}, pErr
		}
		astStmt, sErr := pOut.Statement()
		if sErr != nil {
			return struct{}{}, sErr
		}
		cat, cErr := catalog.NewCatalogForAnalysis(store, nil, nil)
		if cErr != nil {
			return struct{}{}, cErr
		}
		_, aErr := googlesql.AnalyzeStatementFromParserAST(astStmt, ao, stmtSQL, cat.GoogleSQLCatalog(), tf)

		return struct{}{}, aErr
	})
	wasm.MaybeNudgeGC()
	require.NoError(t, err, "SQL failed GoogleSQL analysis: %s", stmtSQL)
}

func TestBQM002Iteration7HolisticScopingAndJoinOn(t *testing.T) {
	t.Parallel()

	store := setupM1R4TestStore(t)
	addIter7Tbl := func(name string, cols []catalog.ColumnMeta) {
		meta := &catalog.TableMeta{
			Ref:    catalog.TableRef{Project: "proj", Dataset: "ds", Table: name},
			Type:   catalog.TableTypeTable,
			Schema: cols,
		}
		meta.Normalize(meta.Ref)
		store.PutTable(meta)
	}
	addIter7Tbl("other_tbl", []catalog.ColumnMeta{
		{Name: "id", Type: "INT64", Mode: catalog.ModeNullable},
		{Name: "x", Type: "INT64", Mode: catalog.ModeNullable},
		{Name: "txt", Type: "STRING", Mode: catalog.ModeNullable},
		{Name: "o_only_col", Type: "INT64", Mode: catalog.ModeNullable},
	})
	addIter7Tbl("other_tbl2", []catalog.ColumnMeta{
		{Name: "id", Type: "INT64", Mode: catalog.ModeNullable},
		{Name: "txt", Type: "STRING", Mode: catalog.ModeNullable},
		{Name: "b", Type: "BOOL", Mode: catalog.ModeNullable},
	})

	type iter7Case struct {
		name          string
		sql           string
		want          int
		verifyAnalyze bool
	}

	cases := []iter7Case{
		// Focus 1: ASTOrderBy vs ASTPipeOrderBy & SELECT DISTINCT
		{
			name:          "ORDER BY over UNNEST([1]) references outer txt",
			sql:           "SELECT (SELECT 1 FROM UNNEST([1]) AS u ORDER BY AI.GENERATE(txt).result LIMIT 1) FROM feedback;",
			want:          1,
			verifyAnalyze: true,
		},
		{
			name:          "ORDER BY over UNNEST([1]) sees SELECT alias txt",
			sql:           "SELECT (SELECT 1 AS txt FROM UNNEST([1]) AS u ORDER BY AI.GENERATE(txt).result LIMIT 1) FROM feedback;",
			want:          0,
			verifyAnalyze: true,
		},
		{
			name:          "ORDER BY unprojected o_only_col on bounded other_tbl",
			sql:           "SELECT (SELECT AI.GENERATE(o.txt).result FROM other_tbl AS o WHERE o.id > 0 ORDER BY o_only_col LIMIT 1) FROM feedback;",
			want:          0,
			verifyAnalyze: true,
		},
		{
			name:          "ORDER BY unprojected txt on bounded other_tbl",
			sql:           "SELECT (SELECT AI.GENERATE(o.txt).result FROM other_tbl AS o WHERE o.id > 0 ORDER BY txt LIMIT 1) FROM feedback;",
			want:          0,
			verifyAnalyze: true,
		},
		{
			name:          "ORDER BY AI call on unprojected txt on bounded other_tbl",
			sql:           "SELECT (SELECT 1 FROM other_tbl WHERE id > 0 ORDER BY AI.GENERATE(txt).result LIMIT 1) FROM feedback;",
			want:          0,
			verifyAnalyze: true,
		},
		{
			name:          "pipe ORDER BY cannot see unprojected o.txt",
			sql:           "SELECT (SELECT o.id FROM other_tbl AS o WHERE o.id > 0 |> ORDER BY AI.GENERATE(txt).result |> LIMIT 1) FROM feedback;",
			want:          1,
			verifyAnalyze: true,
		},
		{
			name:          "SELECT DISTINCT ORDER BY cannot see unprojected o.txt",
			sql:           "SELECT (SELECT DISTINCT o.id FROM other_tbl AS o WHERE o.id > 0 ORDER BY AI.GENERATE(txt).result LIMIT 1) FROM feedback;",
			want:          1,
			verifyAnalyze: false,
		},
		{
			name:          "SELECT DISTINCT ORDER BY over (SELECT 1 AS id) correlates to outer txt",
			sql:           "SELECT (SELECT DISTINCT o.id FROM (SELECT 1 AS id) AS o ORDER BY AI.GENERATE(txt).result LIMIT 1) FROM feedback;",
			want:          1,
			verifyAnalyze: true,
		},
		{
			name:          "pipe SELECT drops earlier SELECT alias before pipe ORDER BY",
			sql:           "SELECT (SELECT 'a' AS txt FROM UNNEST([1]) |> SELECT 1 AS one |> ORDER BY AI.GENERATE(txt).result) FROM feedback;",
			want:          1,
			verifyAnalyze: true,
		},
		{
			name:          "window OVER ORDER BY cannot see lateral SELECT alias",
			sql:           "SELECT (SELECT AS STRUCT 1 AS txt, ROW_NUMBER() OVER (ORDER BY AI.GENERATE(txt).result) AS rn FROM UNNEST([1])) FROM feedback;",
			want:          1,
			verifyAnalyze: true,
		},

		// Focus 2: ASTTableSubquery boundary propagation
		{
			name:          "EXISTS inner ASTTableSubquery sees enclosing d.txt",
			sql:           "SELECT (SELECT 1 FROM (SELECT 'a' AS txt) AS d WHERE EXISTS (SELECT 1 FROM (SELECT AI.GENERATE(txt).result AS x))) FROM feedback;",
			want:          0,
			verifyAnalyze: true,
		},
		{
			name:          "ASTTableSubquery directly in FROM cannot see outer scope",
			sql:           "SELECT (SELECT x FROM (SELECT AI.GENERATE(txt).result AS x)) FROM feedback;",
			want:          1,
			verifyAnalyze: true,
		},
		{
			name:          "non-lateral comma-join sibling ASTTableSubquery isolated from d",
			sql:           "SELECT (SELECT 1 FROM (SELECT 'a' AS txt) AS d, (SELECT AI.GENERATE(txt).result AS x)) FROM feedback;",
			want:          1,
			verifyAnalyze: true,
		},
		{
			name:          "IN subquery inner ASTTableSubquery sees enclosing d.txt",
			sql:           "SELECT (SELECT 1 FROM (SELECT 1 AS id, 'a' AS txt) AS d WHERE d.id IN (SELECT 1 FROM (SELECT AI.GENERATE(txt).result AS x))) FROM feedback;",
			want:          0,
			verifyAnalyze: true,
		},

		// Focus 3: ASTPipeAggregate GROUP BY exposure
		{
			name:          "pipe AGGREGATE GROUP BY unaliased column exposed",
			sql:           "SELECT (SELECT AI.GENERATE(CAST(one AS STRING)) FROM (FROM (SELECT 1 AS one) |> AGGREGATE COUNT(*) AS cnt GROUP BY one)) FROM feedback;",
			want:          0,
			verifyAnalyze: true,
		},
		{
			name:          "pipe AGGREGATE GROUP BY aliased column exposed via alias",
			sql:           "SELECT (SELECT AI.GENERATE(CAST(g1 AS STRING)) FROM (FROM (SELECT 1 AS one) |> AGGREGATE COUNT(*) AS cnt GROUP BY one AS g1)) FROM feedback;",
			want:          0,
			verifyAnalyze: true,
		},
		{
			name:          "pipe AGGREGATE GROUP BY aliased column does not expose old name",
			sql:           "SELECT (SELECT AI.GENERATE(txt) FROM (FROM (SELECT 'a' AS txt) |> AGGREGATE COUNT(*) AS cnt GROUP BY txt AS g1)) FROM feedback;",
			want:          1,
			verifyAnalyze: true,
		},
		{
			name:          "pipe AGGREGATE GROUP BY ROLLUP exposes inner column",
			sql:           "SELECT (SELECT AI.GENERATE(CAST(one AS STRING)) FROM (FROM (SELECT 1 AS one) |> AGGREGATE COUNT(*) AS cnt GROUP BY ROLLUP(one))) FROM feedback;",
			want:          0,
			verifyAnalyze: true,
		},

		// Focus 4: UNNEST STRUCT AS u preservation + DROP/RENAME/EXCEPT/SELECT AS VALUE/STRUCT/ASTPipeAs
		{
			name:          "UNNEST STRUCT AS u exposes struct fields unqualified per GoogleSQL",
			sql:           "SELECT (SELECT AI.GENERATE(txt).result FROM UNNEST([STRUCT('a' AS txt)]) AS u LIMIT 1) FROM feedback;",
			want:          0,
			verifyAnalyze: true,
		},
		{
			name:          "UNNEST STRUCT AS u without txt field correlates to outer feedback",
			sql:           "SELECT (SELECT AI.GENERATE(txt).result FROM UNNEST([STRUCT('a' AS other)]) AS u LIMIT 1) FROM feedback;",
			want:          1,
			verifyAnalyze: true,
		},
		{
			name:          "pipe DROP removes txt",
			sql:           "SELECT (SELECT AI.GENERATE(txt).result FROM (FROM (SELECT 'a' AS txt, 1 AS one) |> DROP txt)) FROM feedback;",
			want:          1,
			verifyAnalyze: true,
		},
		{
			name:          "pipe DROP other keeps txt",
			sql:           "SELECT (SELECT AI.GENERATE(txt).result FROM (FROM (SELECT 'a' AS txt, 1 AS one) |> DROP one)) FROM feedback;",
			want:          0,
			verifyAnalyze: true,
		},
		{
			name:          "pipe RENAME away removes txt",
			sql:           "SELECT (SELECT AI.GENERATE(txt).result FROM (FROM (SELECT 'a' AS txt) |> RENAME txt AS other)) FROM feedback;",
			want:          1,
			verifyAnalyze: true,
		},
		{
			name:          "pipe RENAME to exposes txt",
			sql:           "SELECT (SELECT AI.GENERATE(txt).result FROM (FROM (SELECT 'a' AS other) |> RENAME other AS txt)) FROM feedback;",
			want:          0,
			verifyAnalyze: true,
		},
		{
			name:          "pipe RENAME simultaneous swap exposes txt",
			sql:           "SELECT (SELECT AI.GENERATE(txt).result FROM (FROM (SELECT 'a' AS txt, 'b' AS other) |> RENAME txt AS other, other AS txt)) FROM feedback;",
			want:          0,
			verifyAnalyze: true,
		},
		{
			name:          "SELECT * EXCEPT(txt) excludes txt",
			sql:           "SELECT (SELECT AI.GENERATE(txt).result FROM (SELECT * EXCEPT(txt) FROM other_tbl LIMIT 1)) FROM feedback;",
			want:          1,
			verifyAnalyze: true,
		},
		{
			name:          "SELECT d.* EXCEPT(txt) excludes txt",
			sql:           "SELECT (SELECT AI.GENERATE(txt).result FROM (SELECT d.* EXCEPT(txt) FROM (SELECT 'a' AS txt, 'b' AS other) AS d)) FROM feedback;",
			want:          1,
			verifyAnalyze: true,
		},
		{
			name:          "SELECT s.* unpacks struct field txt",
			sql:           "SELECT (SELECT AI.GENERATE(txt).result FROM (SELECT s.* FROM (SELECT STRUCT('a' AS txt) AS s))) FROM feedback;",
			want:          0,
			verifyAnalyze: true,
		},
		{
			name:          "SELECT AS VALUE scalar literal does not expose txt",
			sql:           "SELECT (SELECT AI.GENERATE(txt).result FROM (SELECT AS VALUE 'a') LIMIT 1) FROM feedback;",
			want:          1,
			verifyAnalyze: true,
		},
		{
			name:          "SELECT AS VALUE ignores SQL column alias txt",
			sql:           "SELECT (SELECT AI.GENERATE(txt).result FROM (SELECT AS VALUE 'a' AS txt) LIMIT 1) FROM feedback;",
			want:          1,
			verifyAnalyze: true,
		},
		{
			name:          "SELECT AS VALUE STRUCT exposes txt field",
			sql:           "SELECT (SELECT AI.GENERATE(txt).result FROM (SELECT AS VALUE STRUCT('a' AS txt)) LIMIT 1) FROM feedback;",
			want:          0,
			verifyAnalyze: true,
		},
		{
			name:          "SELECT AS VALUE STRUCT without txt does not expose txt",
			sql:           "SELECT (SELECT AI.GENERATE(txt).result FROM (SELECT AS VALUE STRUCT('a' AS other)) LIMIT 1) FROM feedback;",
			want:          1,
			verifyAnalyze: true,
		},
		{
			name:          "SELECT AS STRUCT without txt does not expose txt",
			sql:           "SELECT (SELECT AI.GENERATE(txt).result FROM (SELECT AS STRUCT 'a' AS other) LIMIT 1) FROM feedback;",
			want:          1,
			verifyAnalyze: true,
		},
		{
			name:          "pipe AS binds range variable txt",
			sql:           "SELECT (SELECT AI.GENERATE(TO_JSON_STRING(txt)).result FROM (FROM (SELECT 'a' AS one) |> AS txt)) FROM feedback;",
			want:          0,
			verifyAnalyze: true,
		},

		// Focus 5: JOIN ... ON AI boundedness (SQL, ASTParenthesizedJoin, ASTFromQuery, ASTPipeJoin)
		{
			name:          "SQL JOIN ON AI with WHERE d.b",
			sql:           "SELECT * FROM feedback WHERE EXISTS (SELECT 1 FROM (SELECT 1 AS id) AS o JOIN (SELECT TRUE AS b) AS d ON d.b = AI.GENERATE_BOOL(txt).result WHERE d.b) AND AI.GENERATE_BOOL(txt2).result;",
			want:          2,
			verifyAnalyze: true,
		},
		{
			name:          "SQL JOIN ON AI with WHERE o.id > 0 AND d.b",
			sql:           "SELECT * FROM feedback WHERE EXISTS (SELECT 1 FROM (SELECT 1 AS id) AS o JOIN (SELECT TRUE AS b) AS d ON d.b = AI.GENERATE_BOOL(txt).result WHERE o.id > 0 AND d.b) AND AI.GENERATE_BOOL(txt2).result;",
			want:          2,
			verifyAnalyze: true,
		},
		{
			name:          "SQL JOIN ON compound o.id = d.id AND AI",
			sql:           "SELECT * FROM feedback WHERE EXISTS (SELECT 1 FROM (SELECT 1 AS id) AS o JOIN (SELECT 1 AS id, TRUE AS b) AS d ON o.id = d.id AND d.b = AI.GENERATE_BOOL(txt).result WHERE d.b) AND AI.GENERATE_BOOL(txt2).result;",
			want:          2,
			verifyAnalyze: true,
		},
		{
			name:          "SQL parenthesized JOIN ON AI with WHERE d.b",
			sql:           "SELECT * FROM feedback WHERE EXISTS (SELECT 1 FROM ((SELECT 1 AS id) AS o JOIN (SELECT TRUE AS b) AS d ON d.b = AI.GENERATE_BOOL(txt).result) WHERE d.b) AND AI.GENERATE_BOOL(txt2).result;",
			want:          2,
			verifyAnalyze: true,
		},
		{
			name:          "pipe JOIN ON AI with pipe WHERE d.b",
			sql:           "SELECT * FROM feedback WHERE (FROM (SELECT 1 AS one) |> JOIN (SELECT TRUE AS b) AS d ON d.b = AI.GENERATE_BOOL(txt).result |> WHERE d.b |> SELECT d.b) AND AI.GENERATE_BOOL(txt2).result;",
			want:          2,
			verifyAnalyze: true,
		},
		{
			name:          "pipe ASTFromQuery JOIN ON AI with pipe WHERE d.b",
			sql:           "SELECT * FROM feedback WHERE (FROM (SELECT 1 AS id) AS o JOIN (SELECT TRUE AS b) AS d ON d.b = AI.GENERATE_BOOL(txt).result |> WHERE d.b |> SELECT d.b) AND AI.GENERATE_BOOL(txt2).result;",
			want:          2,
			verifyAnalyze: true,
		},
		{
			name:          "pipe WHERE o.id > 0 before pipe JOIN ON AI",
			sql:           "SELECT * FROM feedback WHERE (FROM (SELECT 1 AS id) AS o |> WHERE o.id > 0 |> JOIN (SELECT TRUE AS b) AS d ON d.b = AI.GENERATE_BOOL(txt).result |> SELECT d.b) AND AI.GENERATE_BOOL(txt2).result;",
			want:          2,
			verifyAnalyze: true,
		},
		{
			name:          "nested bounded subquery inside JOIN ON negative control",
			sql:           "SELECT * FROM feedback WHERE EXISTS (SELECT 1 FROM other_tbl AS o JOIN other_tbl2 AS d ON o.id = d.id AND (SELECT TRUE FROM other_tbl AS o2 WHERE o2.id > 0 AND AI.GENERATE_BOOL(o2.txt).result) WHERE o.id > 0) AND AI.GENERATE_BOOL(txt2).result;",
			want:          0,
			verifyAnalyze: true,
		},
		{
			name:          "nested unbounded subquery inside JOIN ON positive control",
			sql:           "SELECT * FROM feedback WHERE EXISTS (SELECT 1 FROM (SELECT 1 AS id) AS o JOIN (SELECT 1 AS id, TRUE AS b) AS d ON o.id = d.id AND (SELECT AI.GENERATE_BOOL(txt).result) WHERE o.id > 0) AND AI.GENERATE_BOOL(txt2).result;",
			want:          2,
			verifyAnalyze: true,
		},
		{
			name:          "SQL non-AI JOIN ON negative control",
			sql:           "SELECT * FROM feedback WHERE EXISTS (SELECT 1 FROM other_tbl AS o JOIN other_tbl2 AS d ON o.id = d.id WHERE o.id > 0) AND AI.GENERATE_BOOL(txt).result;",
			want:          0,
			verifyAnalyze: true,
		},
		{
			name:          "pipe non-AI JOIN ON negative control",
			sql:           "SELECT * FROM feedback WHERE (FROM other_tbl AS o |> JOIN other_tbl2 AS d ON o.id = d.id |> WHERE o.id > 0 |> SELECT TRUE) AND AI.GENERATE_BOOL(txt).result;",
			want:          0,
			verifyAnalyze: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if tc.verifyAnalyze {
				assertAnalyzesCleanly(t, store, tc.sql)
			}

			astFindings := runSingleRuleOnSQL(t, "BQM002", tc.sql, nil, nil, nil)
			assert.Len(t, astFindings, tc.want, "AST BQM002 mismatch for %s", tc.sql)

			resFindings := runSingleRuleOnSQL(t, "BQM002", tc.sql, store, nil, nil)
			assert.Len(t, resFindings, tc.want, "Resolved BQM002 mismatch for %s", tc.sql)
			assert.LessOrEqual(t, len(resFindings), len(astFindings), "TierHybrid monotonicity violated for %s", tc.sql)
		})
	}
}

func TestIteration8BQCorrectnessPerfAndPipeScoping(t *testing.T) {
	t.Parallel()

	store := setupM1R4TestStore(t)
	addIter8Tbl := func(name string, cols []catalog.ColumnMeta) {
		meta := &catalog.TableMeta{
			Ref:    catalog.TableRef{Project: "proj", Dataset: "ds", Table: name},
			Type:   catalog.TableTypeTable,
			Schema: cols,
		}
		meta.Normalize(meta.Ref)
		store.PutTable(meta)
	}
	addIter8Tbl("persistent_tbl", []catalog.ColumnMeta{
		{Name: "id", Type: "INT64", Mode: catalog.ModeRequired},
		{Name: "txt", Type: "STRING", Mode: catalog.ModeNullable},
	})
	addIter8Tbl("persistent_tbl2", []catalog.ColumnMeta{
		{Name: "id", Type: "INT64", Mode: catalog.ModeRequired},
		{Name: "val", Type: "STRING", Mode: catalog.ModeNullable},
	})
	addIter8Tbl("users_req2", []catalog.ColumnMeta{
		{Name: "user_id", Type: "INT64", Mode: catalog.ModeNullable},
		{Name: "req_id", Type: "INT64", Mode: catalog.ModeRequired},
	})
	addIter8Tbl("opt_orders_req", []catalog.ColumnMeta{
		{Name: "req_id", Type: "INT64", Mode: catalog.ModeRequired},
		{Name: "user_id", Type: "INT64", Mode: catalog.ModeNullable},
	})
	addIter8Tbl("other_tbl", []catalog.ColumnMeta{
		{Name: "id", Type: "INT64", Mode: catalog.ModeNullable},
		{Name: "user_id", Type: "INT64", Mode: catalog.ModeNullable},
		{Name: "txt", Type: "STRING", Mode: catalog.ModeNullable},
	})

	t.Run("BQC001 nested NOT IN resolved span isolation", func(t *testing.T) {
		t.Parallel()

		cases := []struct {
			name        string
			sql         string
			wantAST     int
			wantRes     int
			wantSubstr  string
			analyzeStmt bool
		}{
			{
				name:        "nullable outer wrapping required inner NOT IN emits outer only",
				sql:         "SELECT x.user_id FROM other_tbl AS x WHERE x.user_id NOT IN (SELECT u.user_id FROM users_req2 AS u WHERE u.user_id NOT IN (SELECT o.req_id FROM opt_orders_req AS o));",
				wantAST:     2,
				wantRes:     1,
				wantSubstr:  "x.user_id NOT IN (SELECT u.user_id",
				analyzeStmt: true,
			},
			{
				name:        "required outer wrapping nullable inner NOT IN emits inner only",
				sql:         "SELECT x.user_id FROM other_tbl AS x WHERE x.user_id NOT IN (SELECT o.req_id FROM opt_orders_req AS o WHERE o.req_id NOT IN (SELECT u.user_id FROM users_req2 AS u));",
				wantAST:     2,
				wantRes:     1,
				wantSubstr:  "o.req_id NOT IN (SELECT u.user_id",
				analyzeStmt: true,
			},
			{
				name:        "required IN subquery on LHS does not suppress nullable RHS NOT IN",
				sql:         "SELECT x.user_id FROM other_tbl AS x WHERE (CASE WHEN x.user_id IN (SELECT o.req_id FROM opt_orders_req AS o) THEN 1 ELSE 2 END) NOT IN (SELECT u.user_id FROM users_req2 AS u);",
				wantAST:     1,
				wantRes:     1,
				wantSubstr:  "NOT IN (SELECT u.user_id",
				analyzeStmt: true,
			},
			{
				name:        "top-level CTE with required inner NOT IN referenced by nullable outer NOT IN",
				sql:         "WITH c AS (SELECT u.user_id FROM users_req2 AS u WHERE u.user_id NOT IN (SELECT o.req_id FROM opt_orders_req AS o)) SELECT x.user_id FROM other_tbl AS x WHERE x.user_id NOT IN (SELECT user_id FROM c);",
				wantAST:     2,
				wantRes:     1,
				wantSubstr:  "x.user_id NOT IN (SELECT user_id FROM c)",
				analyzeStmt: true,
			},
			{
				name:        "derived subquery inside NOT IN with required inner NOT IN does not suppress outer",
				sql:         "SELECT x.user_id FROM other_tbl AS x WHERE x.user_id NOT IN (SELECT u.user_id FROM (SELECT u2.user_id FROM users_req2 AS u2 WHERE u2.user_id NOT IN (SELECT o.req_id FROM opt_orders_req AS o)) AS u);",
				wantAST:     2,
				wantRes:     1,
				wantSubstr:  "x.user_id NOT IN (SELECT u.user_id FROM (",
				analyzeStmt: true,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				if tc.analyzeStmt {
					assertAnalyzesCleanly(t, store, tc.sql)
				}

				astF := runSingleRuleOnSQL(t, "BQC001", tc.sql, nil, nil, nil)
				assert.Len(t, astF, tc.wantAST, "AST BQC001 mismatch for %s", tc.sql)

				resF := runSingleRuleOnSQL(t, "BQC001", tc.sql, store, nil, nil)
				assert.Len(t, resF, tc.wantRes, "Resolved BQC001 mismatch for %s", tc.sql)
				assert.LessOrEqual(t, len(resF), len(astF), "TierHybrid monotonicity violated for %s", tc.sql)
				if tc.wantSubstr != "" && len(resF) == 1 {
					assert.Contains(t, tc.sql[resF[0].Span.Start:resF[0].Span.End], tc.wantSubstr)
				}
			})
		}
	})

	t.Run("BQP004 and BQP005 pipe chain source tracking", func(t *testing.T) {
		t.Parallel()

		bqp4Cases := []struct {
			name        string
			sql         string
			want        int
			wantFix     bool
			wantFixText string
		}{
			{
				name:    "CTE pipe JOIN persistent_tbl2 then SELECT *",
				sql:     "WITH c AS (SELECT id FROM persistent_tbl) FROM c |> JOIN persistent_tbl2 AS p2 ON c.id = p2.id |> SELECT * |> SELECT val;",
				want:    1,
				wantFix: false,
			},
			{
				name: "persistent_tbl pipe SELECT explicit cols then SELECT *",
				sql:  "CREATE TABLE proj.ds.dst AS (FROM persistent_tbl |> SELECT id, txt |> SELECT *);",
				want: 0,
			},
			{
				name: "persistent_tbl pipe SELECT * EXCEPT then SELECT *",
				sql:  "CREATE TABLE proj.ds.dst AS (FROM persistent_tbl |> SELECT * EXCEPT(txt) |> SELECT *);",
				want: 0,
			},
			{
				name: "persistent_tbl pipe AGGREGATE then SELECT *",
				sql:  "CREATE TABLE proj.ds.dst AS (FROM persistent_tbl |> AGGREGATE COUNT(*) AS cnt |> SELECT *);",
				want: 0,
			},
			{
				name:    "persistent_tbl pipe EXTEND then SELECT * suppresses incomplete fix",
				sql:     "CREATE TABLE proj.ds.dst AS (FROM persistent_tbl |> EXTEND 1 AS x |> SELECT *);",
				want:    1,
				wantFix: false,
			},
			{
				name:        "persistent_tbl pipe SELECT * then SELECT * flags first stage only",
				sql:         "CREATE TABLE proj.ds.dst AS (FROM persistent_tbl |> SELECT * |> SELECT *);",
				want:        1,
				wantFix:     true,
				wantFixText: "id, txt",
			},
			{
				name:        "persistent_tbl pipe AS d then SELECT d.*",
				sql:         "CREATE TABLE proj.ds.dst AS (FROM persistent_tbl |> AS d |> SELECT d.*);",
				want:        1,
				wantFix:     true,
				wantFixText: "d.id, d.txt",
			},
			{
				name: "persistent_tbl pipe SELECT cols then AS d then SELECT d.*",
				sql:  "CREATE TABLE proj.ds.dst AS (FROM persistent_tbl |> SELECT id, txt |> AS d |> SELECT d.*);",
				want: 0,
			},
			{
				name: "CTE pipe JOIN persistent_tbl2 then SELECT c.*",
				sql:  "CREATE TABLE proj.ds.dst AS (WITH c AS (SELECT id FROM persistent_tbl) FROM c |> JOIN persistent_tbl2 AS p2 ON c.id = p2.id |> SELECT c.*);",
				want: 0,
			},
			{
				name:        "CTE pipe JOIN persistent_tbl2 then SELECT p2.*",
				sql:         "CREATE TABLE proj.ds.dst AS (WITH c AS (SELECT id FROM persistent_tbl) FROM c |> JOIN persistent_tbl2 AS p2 ON c.id = p2.id |> SELECT p2.*);",
				want:        1,
				wantFix:     true,
				wantFixText: "p2.id, p2.val",
			},
		}

		for _, tc := range bqp4Cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				assertAnalyzesCleanly(t, store, tc.sql)

				astF := runSingleRuleOnSQL(t, "BQP004", tc.sql, nil, nil, nil)
				assert.Len(t, astF, tc.want, "AST BQP004 mismatch for %s", tc.sql)

				resF := runSingleRuleOnSQL(t, "BQP004", tc.sql, store, nil, nil)
				assert.Len(t, resF, tc.want, "Resolved BQP004 mismatch for %s", tc.sql)
				assert.LessOrEqual(t, len(resF), len(astF))

				if tc.want == 1 {
					if tc.wantFix {
						require.Len(t, resF[0].Fixes, 1)
						assert.Equal(t, tc.wantFixText, resF[0].Fixes[0].Edits[0].NewText)
					} else {
						assert.Empty(t, resF[0].Fixes)
					}
				}
			})
		}

		bqp5Cases := []struct {
			name        string
			sql         string
			wantBQP004  int
			wantBQP005  int
			wantFix     bool
			wantFixText string
		}{
			{
				name:        "pipe FROM ext_raw SELECT *",
				sql:         "FROM ext_raw |> SELECT *;",
				wantBQP004:  0,
				wantBQP005:  1,
				wantFix:     true,
				wantFixText: "id, payload",
			},
			{
				name:       "pipe FROM ext_raw SELECT cols then SELECT *",
				sql:        "FROM ext_raw |> SELECT id, payload |> SELECT *;",
				wantBQP004: 0,
				wantBQP005: 0,
			},
			{
				name:       "CTE pipe JOIN ext_raw then SELECT *",
				sql:        "WITH c AS (SELECT id FROM persistent_tbl) FROM c |> JOIN ext_raw AS e ON c.id = e.id |> SELECT *;",
				wantBQP004: 0,
				wantBQP005: 1,
				wantFix:    false,
			},
			{
				name:       "pipe FROM ext_raw EXTEND then SELECT *",
				sql:        "FROM ext_raw |> EXTEND 1 AS x |> SELECT *;",
				wantBQP004: 0,
				wantBQP005: 1,
				wantFix:    false,
			},
		}

		for _, tc := range bqp5Cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				assertAnalyzesCleanly(t, store, tc.sql)

				astBQP4 := runSingleRuleOnSQL(t, "BQP004", tc.sql, nil, nil, nil)
				resBQP4 := runSingleRuleOnSQL(t, "BQP004", tc.sql, store, nil, nil)
				assert.Len(t, resBQP4, tc.wantBQP004)
				assert.LessOrEqual(t, len(resBQP4), len(astBQP4))

				resBQP5 := runSingleRuleOnSQL(t, "BQP005", tc.sql, store, nil, nil)
				assert.Len(t, resBQP5, tc.wantBQP005)
				if tc.wantBQP005 == 1 {
					if tc.wantFix {
						require.Len(t, resBQP5[0].Fixes, 1)
						assert.Equal(t, tc.wantFixText, resBQP5[0].Fixes[0].Edits[0].NewText)
					} else {
						assert.Empty(t, resBQP5[0].Fixes)
					}
				}
			})
		}
	})

	t.Run("BQP007 and BQP021 nested subquery boundary isolation", func(t *testing.T) {
		t.Parallel()

		assert.Len(t, runSingleRuleOnSQL(t, "BQP007", "SELECT job_id FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT WHERE job_id IN (SELECT id FROM other_tbl WHERE creation_time IS NOT NULL);", nil, nil, nil), 1)
		assert.Empty(t, runSingleRuleOnSQL(t, "BQP007", "SELECT job_id FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT WHERE EXISTS (SELECT 1 FROM other_tbl) AND creation_time > TIMESTAMP_SUB(CURRENT_TIMESTAMP(), INTERVAL 1 DAY);", nil, nil, nil))
		assert.Len(t, runSingleRuleOnSQL(t, "BQP021", "SELECT id FROM `proj.ds.events_*` WHERE id IN (SELECT id FROM other_tbl WHERE _TABLE_SUFFIX = '20260101');", nil, nil, nil), 1)
		assert.Empty(t, runSingleRuleOnSQL(t, "BQP021", "SELECT id FROM `proj.ds.events_*` WHERE EXISTS (SELECT 1 FROM other_tbl) AND _TABLE_SUFFIX = '20260101';", nil, nil, nil))
	})
}

func TestBQM002Iteration8AdversarialScopingAndPipeDotStar(t *testing.T) {
	t.Parallel()

	store := setupM1R4TestStore(t)
	addTbl := func(name string, cols []catalog.ColumnMeta) {
		meta := &catalog.TableMeta{
			Ref:    catalog.TableRef{Project: "proj", Dataset: "ds", Table: name},
			Type:   catalog.TableTypeTable,
			Schema: cols,
		}
		meta.Normalize(meta.Ref)
		store.PutTable(meta)
	}
	addTbl("other_tbl", []catalog.ColumnMeta{
		{Name: "id", Type: "INT64", Mode: catalog.ModeNullable},
		{Name: "txt", Type: "STRING", Mode: catalog.ModeNullable},
	})
	addTbl("other_tbl2", []catalog.ColumnMeta{
		{Name: "id", Type: "INT64", Mode: catalog.ModeNullable},
		{Name: "txt", Type: "STRING", Mode: catalog.ModeNullable},
		{Name: "b", Type: "BOOL", Mode: catalog.ModeNullable},
	})
	addTbl("other_no_txt", []catalog.ColumnMeta{
		{Name: "id", Type: "INT64", Mode: catalog.ModeNullable},
	})

	cases := []struct {
		name          string
		sql           string
		want          int
		verifyAnalyze bool
	}{
		// challenger_r7_2 Finding 1 & explorer_r8_3 controls
		{
			name:          "ADV-TSUB-4 ASTTableSubquery self-alias isolated from qualified d.txt",
			sql:           "SELECT (SELECT 1 FROM (SELECT AI.GENERATE(d.txt).result AS x) AS d) FROM feedback AS d;",
			want:          1,
			verifyAnalyze: true,
		},
		{
			name:          "ADV-TSUB-5 non-lateral comma-join sibling ASTTableSubquery isolated from d.txt",
			sql:           "SELECT (SELECT 1 FROM (SELECT 1 AS txt) AS d, (SELECT AI.GENERATE(d.txt).result AS x)) FROM feedback AS d;",
			want:          1,
			verifyAnalyze: true,
		},
		{
			name:          "ADV-TSUB-6 non-lateral SQL JOIN RHS ASTTableSubquery isolated from o.txt",
			sql:           "SELECT (SELECT 1 FROM other_no_txt AS o JOIN (SELECT AI.GENERATE(o.txt).result AS x) AS d ON TRUE WHERE o.id > 0) FROM feedback AS o;",
			want:          1,
			verifyAnalyze: true,
		},
		{
			name:          "ADV-TSUB-7 non-lateral pipe JOIN RHS ASTTableSubquery isolated from d.txt",
			sql:           "SELECT (FROM (SELECT 1 AS txt) AS d |> JOIN (SELECT AI.GENERATE(d.txt).result AS x) ON TRUE |> SELECT 1) FROM feedback AS d;",
			want:          1,
			verifyAnalyze: true,
		},
		{
			name:          "ADV-TSUB-10 UNNEST self-alias isolated from d.txt",
			sql:           "SELECT (SELECT 1 FROM UNNEST([AI.GENERATE(d.txt).result]) AS d) FROM feedback AS d;",
			want:          1,
			verifyAnalyze: true,
		},
		{
			name:          "ADV-TSUB-11 lateral UNNEST sees preceding FROM alias d.txt",
			sql:           "SELECT (SELECT 1 FROM (SELECT 'a' AS txt) AS d, UNNEST([AI.GENERATE(d.txt).result]) AS u) FROM feedback AS d;",
			want:          0,
			verifyAnalyze: true,
		},
		{
			name:          "JOIN ON sees owning join LHS alias o.txt",
			sql:           "SELECT (SELECT 1 FROM other_tbl AS o JOIN (SELECT TRUE AS b) AS d ON d.b = AI.GENERATE_BOOL(o.txt).result WHERE o.id > 0) FROM feedback AS o;",
			want:          0,
			verifyAnalyze: true,
		},
		{
			name:          "EXISTS crosses ASTTableSubquery boundary to see enclosing d.txt",
			sql:           "SELECT (SELECT 1 FROM (SELECT 'a' AS txt) AS d WHERE EXISTS (SELECT 1 FROM (SELECT AI.GENERATE(d.txt).result AS x))) FROM feedback AS d;",
			want:          0,
			verifyAnalyze: true,
		},
		{
			name:          "pipe JOIN UNNEST is lateral to pipe LHS d.txt",
			sql:           "SELECT (FROM (SELECT 'a' AS txt) AS d |> JOIN UNNEST([AI.GENERATE(d.txt).result]) AS u ON TRUE |> SELECT 1) FROM feedback AS d;",
			want:          0,
			verifyAnalyze: true,
		},
		{
			name:          "pipe JOIN UNNEST self-alias u.txt correlates to outer feedback",
			sql:           "SELECT (FROM (SELECT 1 AS one) |> JOIN UNNEST([AI.GENERATE(u.txt).result]) AS u ON TRUE |> SELECT 1) FROM feedback AS u;",
			want:          1,
			verifyAnalyze: true,
		},
		{
			name:          "lateral UNNEST + UNNEST exposes preceding d.txt",
			sql:           "SELECT (SELECT 1 FROM UNNEST([STRUCT('a' AS txt)]) AS d, UNNEST([AI.GENERATE(d.txt).result]) AS u) FROM feedback AS d;",
			want:          0,
			verifyAnalyze: true,
		},
		{
			name:          "UNNEST STRUCT AS u qualified u.txt",
			sql:           "SELECT (SELECT AI.GENERATE(u.txt).result FROM UNNEST([STRUCT('a' AS txt)]) AS u) FROM feedback AS u;",
			want:          0,
			verifyAnalyze: true,
		},
		{
			name:          "ASTPipeAs exposes d.txt to pipe WHERE",
			sql:           "SELECT (FROM (SELECT 'a' AS txt) |> AS d |> WHERE AI.GENERATE_BOOL(d.txt).result |> SELECT 1) FROM feedback AS d;",
			want:          0,
			verifyAnalyze: true,
		},
		{
			name:          "ASTOrderBy sees bounded FROM alias o.txt",
			sql:           "SELECT (SELECT 1 FROM other_tbl AS o WHERE o.id > 0 ORDER BY AI.GENERATE(o.txt).result LIMIT 1) FROM feedback AS o;",
			want:          0,
			verifyAnalyze: true,
		},
		{
			name:          "pipe ORDER BY after SELECT cannot see dropped alias o.txt",
			sql:           "SELECT (SELECT o.id FROM other_tbl AS o WHERE o.id > 0 |> ORDER BY AI.GENERATE(o.txt).result |> LIMIT 1) FROM feedback AS o;",
			want:          1,
			verifyAnalyze: true,
		},
		{
			name:          "3-way JOIN ON cannot see subsequent join alias c.txt",
			sql:           "SELECT (SELECT 1 FROM other_tbl AS o JOIN other_tbl2 AS d ON o.id = d.id AND AI.GENERATE_BOOL(c.txt).result JOIN other_tbl AS c ON o.id = c.id WHERE o.id > 0 AND c.id > 0) FROM feedback AS c;",
			want:          1,
			verifyAnalyze: false,
		},
		{
			name:          "unaliased ASTTableSubquery propagates pipe AS d",
			sql:           "SELECT (SELECT AI.GENERATE(d.txt).result FROM (FROM (SELECT 'a' AS txt) |> AS d)) FROM feedback AS d;",
			want:          0,
			verifyAnalyze: true,
		},

		// challenger_r7_2 Finding 2 & explorer_r8_2 pipe d.* cases
		{
			name:          "ADV-PIPEAS-1 pipe AS d then SELECT d.* without txt",
			sql:           "SELECT (SELECT AI.GENERATE(txt).result FROM (FROM (SELECT 'a' AS one) |> AS d |> SELECT d.*)) FROM feedback;",
			want:          1,
			verifyAnalyze: true,
		},
		{
			name:          "ADV-PIPEAS-2 pipe JOIN AS d then SELECT d.* without txt",
			sql:           "SELECT (SELECT AI.GENERATE(txt).result FROM (FROM (SELECT 'a' AS one) |> JOIN (SELECT 1 AS two) AS d ON TRUE |> SELECT d.*)) FROM feedback;",
			want:          1,
			verifyAnalyze: true,
		},
		{
			name:          "pipe EXTEND txt then AS d then SELECT d.* exposes txt",
			sql:           "SELECT (SELECT AI.GENERATE(txt).result FROM (FROM (SELECT 'a' AS one) |> EXTEND 'b' AS txt |> AS d |> SELECT d.*)) FROM feedback;",
			want:          0,
			verifyAnalyze: true,
		},
		{
			name:          "pipe DROP txt then AS d then SELECT d.* excludes txt",
			sql:           "SELECT (SELECT AI.GENERATE(txt).result FROM (FROM (SELECT 1 AS id, 'a' AS txt) |> DROP txt |> AS d |> SELECT d.*)) FROM feedback;",
			want:          1,
			verifyAnalyze: true,
		},
		{
			name:          "pipe JOIN SELECT t.* checks t only, not d",
			sql:           "SELECT (SELECT AI.GENERATE(txt).result FROM (FROM (SELECT 'a' AS one) AS t |> JOIN (SELECT 'b' AS txt) AS d ON TRUE |> SELECT t.*)) FROM feedback;",
			want:          1,
			verifyAnalyze: true,
		},
		{
			name:          "pipe SELECT s.* unpacks struct field txt",
			sql:           "SELECT (SELECT AI.GENERATE(txt).result FROM (FROM (SELECT STRUCT('a' AS txt) AS s) |> SELECT s.*)) FROM feedback;",
			want:          0,
			verifyAnalyze: true,
		},
		{
			name:          "pipe AS d then SELECT d.* EXCEPT(txt) excludes txt",
			sql:           "SELECT (SELECT AI.GENERATE(txt).result FROM (FROM (SELECT 'a' AS txt, 1 AS one) |> AS d |> SELECT d.* EXCEPT(txt))) FROM feedback;",
			want:          1,
			verifyAnalyze: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if tc.verifyAnalyze {
				assertAnalyzesCleanly(t, store, tc.sql)
			}

			astF := runSingleRuleOnSQL(t, "BQM002", tc.sql, nil, nil, nil)
			assert.Len(t, astF, tc.want, "AST BQM002 mismatch for %s", tc.sql)

			resF := runSingleRuleOnSQL(t, "BQM002", tc.sql, store, nil, nil)
			assert.Len(t, resF, tc.want, "Resolved BQM002 mismatch for %s", tc.sql)
			assert.LessOrEqual(t, len(resF), len(astF), "TierHybrid monotonicity violated for %s", tc.sql)
		})
	}
}

func TestASTPipeIfScopingRegressions(t *testing.T) {
	t.Parallel()

	store := setupM1R4TestStore(t)
	addTbl := func(name string, cols []catalog.ColumnMeta) {
		meta := &catalog.TableMeta{
			Ref:    catalog.TableRef{Project: "proj", Dataset: "ds", Table: name},
			Type:   catalog.TableTypeTable,
			Schema: cols,
		}
		meta.Normalize(meta.Ref)
		store.PutTable(meta)
	}
	addTbl("persistent_tbl", []catalog.ColumnMeta{
		{Name: "id", Type: "INT64", Mode: catalog.ModeRequired},
		{Name: "txt", Type: "STRING", Mode: catalog.ModeNullable},
	})
	addTbl("persistent_tbl2", []catalog.ColumnMeta{
		{Name: "id", Type: "INT64", Mode: catalog.ModeRequired},
		{Name: "val", Type: "STRING", Mode: catalog.ModeNullable},
	})
	addTbl("other_tbl", []catalog.ColumnMeta{
		{Name: "id", Type: "INT64", Mode: catalog.ModeNullable},
		{Name: "txt", Type: "STRING", Mode: catalog.ModeNullable},
	})
	addTbl("other_tbl2", []catalog.ColumnMeta{
		{Name: "id", Type: "INT64", Mode: catalog.ModeNullable},
		{Name: "txt", Type: "STRING", Mode: catalog.ModeNullable},
	})

	t.Run("BQP004 ASTPipeIf source and fix tracking", func(t *testing.T) {
		t.Parallel()

		cases := []struct {
			name        string
			sql         string
			wantAST     int
			wantRes     int
			wantFix     bool
			wantFixText string
		}{
			{
				name:        "SELECT * inside THEN branch sees persistent_tbl",
				sql:         "CREATE TABLE proj.ds.dst AS (FROM persistent_tbl |> IF TRUE THEN (|> SELECT *) ELSE (|> SELECT 1));",
				wantAST:     1,
				wantRes:     1,
				wantFix:     true,
				wantFixText: "id, txt",
			},
			{
				name:        "SELECT * inside ELSE branch sees persistent_tbl",
				sql:         "CREATE TABLE proj.ds.dst AS (FROM persistent_tbl |> IF FALSE THEN (|> SELECT id) ELSE (|> SELECT *));",
				wantAST:     1,
				wantRes:     1,
				wantFix:     true,
				wantFixText: "id, txt",
			},
			{
				name:    "both branches project explicit columns before outer SELECT *",
				sql:     "CREATE TABLE proj.ds.dst AS (FROM persistent_tbl |> IF TRUE THEN (|> SELECT id, txt) ELSE (|> SELECT id, txt) |> SELECT *);",
				wantAST: 0,
				wantRes: 0,
			},
			{
				name:    "both branches project single id column before outer SELECT * emits zero findings and zero fixes",
				sql:     "CREATE TABLE proj.ds.dst AS (FROM persistent_tbl |> IF TRUE THEN (|> SELECT id) ELSE (|> SELECT id) |> SELECT *);",
				wantAST: 0,
				wantRes: 0,
			},
			{
				name:    "IF ELSEIF ELSE all project explicit columns before outer SELECT *",
				sql:     "CREATE TABLE proj.ds.dst AS (FROM persistent_tbl |> IF TRUE THEN (|> SELECT id) ELSEIF FALSE THEN (|> SELECT id) ELSE (|> SELECT id) |> SELECT *);",
				wantAST: 0,
				wantRes: 0,
			},
			{
				name:    "CTE then IF branches join persistent_tbl before outer SELECT *",
				sql:     "WITH c AS (SELECT 1 AS id) FROM c |> IF TRUE THEN (|> JOIN persistent_tbl ON TRUE) ELSE (|> JOIN persistent_tbl ON TRUE) |> SELECT * |> SELECT txt;",
				wantAST: 1,
				wantRes: 1,
				wantFix: false,
			},
			{
				name:    "divergent THEN SELECT id vs ELSE JOIN persistent_tbl2 preserves TierHybrid monotonicity and emits no bogus fix",
				sql:     "FROM persistent_tbl |> IF TRUE THEN (|> SELECT id) ELSE (|> JOIN persistent_tbl2 AS p2 ON TRUE) |> SELECT * |> SELECT id;",
				wantAST: 1,
				wantRes: 1,
				wantFix: false,
			},
			{
				name:    "CTE divergent THEN SELECT id vs ELSE JOIN persistent_tbl2 preserves TierHybrid monotonicity and emits no bogus fix",
				sql:     "WITH c AS (SELECT 1 AS id) FROM c |> IF TRUE THEN (|> SELECT id) ELSE (|> JOIN persistent_tbl2 AS p2 ON TRUE) |> SELECT * |> SELECT id;",
				wantAST: 1,
				wantRes: 1,
				wantFix: false,
			},
			{
				name:    "one branch EXTEND suppresses DisplayOnly fix even when ELSE preserves schema",
				sql:     "CREATE TABLE proj.ds.dst AS (FROM persistent_tbl |> IF TRUE THEN (|> EXTEND 1 AS x) ELSE (|> WHERE id > 0) |> SELECT *);",
				wantAST: 1,
				wantRes: 1,
				wantFix: false,
			},
			{
				name:        "both branches filter only preserves single persistent_tbl DisplayOnly fix",
				sql:         "CREATE TABLE proj.ds.dst AS (FROM persistent_tbl |> IF TRUE THEN (|> WHERE id > 0) ELSE (|> WHERE id < 10) |> SELECT *);",
				wantAST:     1,
				wantRes:     1,
				wantFix:     true,
				wantFixText: "id, txt",
			},
			{
				name:    "IF without ELSE preserves incoming persistent_tbl when branch drops it",
				sql:     "CREATE TABLE proj.ds.dst AS (FROM persistent_tbl |> IF FALSE THEN (|> SELECT id) |> SELECT *);",
				wantAST: 1,
				wantRes: 1,
				wantFix: false,
			},
			{
				name:    "IF without ELSE with EXTEND suppresses DisplayOnly fix",
				sql:     "CREATE TABLE proj.ds.dst AS (FROM persistent_tbl |> IF TRUE THEN (|> EXTEND 1 AS x) |> SELECT *);",
				wantAST: 1,
				wantRes: 1,
				wantFix: false,
			},
			{
				name:        "per-branch pipe AS d preserves single persistent_tbl DisplayOnly fix",
				sql:         "CREATE TABLE proj.ds.dst AS (FROM persistent_tbl |> IF TRUE THEN (|> WHERE id > 0 |> AS d) ELSE (|> WHERE id < 10 |> AS d) |> SELECT d.*);",
				wantAST:     1,
				wantRes:     1,
				wantFix:     true,
				wantFixText: "d.id, d.txt",
			},
			{
				name:    "per-branch pipe AS d with EXTEND in THEN suppresses DisplayOnly fix",
				sql:     "CREATE TABLE proj.ds.dst AS (FROM persistent_tbl |> IF TRUE THEN (|> EXTEND 1 AS x |> AS d) ELSE (|> WHERE id < 10 |> AS d) |> SELECT d.*);",
				wantAST: 1,
				wantRes: 1,
				wantFix: false,
			},
			{
				name:    "per-branch pipe AS d with EXTEND in ELSE suppresses DisplayOnly fix",
				sql:     "CREATE TABLE proj.ds.dst AS (FROM persistent_tbl |> IF TRUE THEN (|> WHERE id > 0 |> AS d) ELSE (|> EXTEND 1 AS x |> AS d) |> SELECT d.*);",
				wantAST: 1,
				wantRes: 1,
				wantFix: false,
			},
			{
				name:    "per-branch pipe AS d with unqualified SELECT * suppresses fix cleanly",
				sql:     "CREATE TABLE proj.ds.dst AS (FROM persistent_tbl |> IF TRUE THEN (|> WHERE id > 0 |> AS d) ELSE (|> WHERE id < 10 |> AS d) |> SELECT *);",
				wantAST: 1,
				wantRes: 1,
				wantFix: false,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				assertAnalyzesCleanly(t, store, tc.sql)

				astF := runSingleRuleOnSQL(t, "BQP004", tc.sql, nil, nil, nil)
				assert.Len(t, astF, tc.wantAST, "AST BQP004 mismatch for %s", tc.sql)

				resF := runSingleRuleOnSQL(t, "BQP004", tc.sql, store, nil, nil)
				assert.Len(t, resF, tc.wantRes, "Resolved BQP004 mismatch for %s", tc.sql)
				assert.LessOrEqual(t, len(resF), len(astF), "TierHybrid monotonicity violated for %s", tc.sql)

				if tc.wantRes == 1 {
					if tc.wantFix {
						require.Len(t, resF[0].Fixes, 1)
						assert.Equal(t, tc.wantFixText, resF[0].Fixes[0].Edits[0].NewText)
					} else {
						assert.Empty(t, resF[0].Fixes)
					}
				}
			})
		}
	})

	t.Run("BQP005 ASTPipeIf external table tracking", func(t *testing.T) {
		t.Parallel()

		sql := "WITH c AS (SELECT 1 AS id) FROM c |> IF TRUE THEN (|> JOIN ext_raw ON TRUE) ELSE (|> JOIN ext_raw ON TRUE) |> SELECT *;"
		assertAnalyzesCleanly(t, store, sql)

		astBQP4 := runSingleRuleOnSQL(t, "BQP004", sql, nil, nil, nil)
		resBQP4 := runSingleRuleOnSQL(t, "BQP004", sql, store, nil, nil)
		assert.Empty(t, resBQP4)
		assert.LessOrEqual(t, len(resBQP4), len(astBQP4))

		astBQP5 := runSingleRuleOnSQL(t, "BQP005", sql, nil, nil, nil)
		assert.Empty(t, astBQP5)

		resBQP5 := runSingleRuleOnSQL(t, "BQP005", sql, store, nil, nil)
		require.Len(t, resBQP5, 1)
		assert.Empty(t, resBQP5[0].Fixes)
	})

	t.Run("BQM002 ASTPipeIf column alias and boundedness symmetry", func(t *testing.T) {
		t.Parallel()

		cases := []struct {
			name    string
			sql     string
			wantAST int
			wantRes int
		}{
			{
				name:    "column exposed in all IF and ELSE branches",
				sql:     "SELECT (FROM (SELECT 'a' AS one) |> IF TRUE THEN (|> SELECT 'b' AS txt) ELSE (|> SELECT 'c' AS txt) |> SELECT AI.GENERATE(txt).result) FROM feedback;",
				wantAST: 0,
				wantRes: 0,
			},
			{
				name:    "column dropped in all IF and ELSE branches correlates to feedback",
				sql:     "SELECT (FROM (SELECT 'a' AS one, 'b' AS txt) |> IF TRUE THEN (|> DROP txt) ELSE (|> DROP txt) |> SELECT AI.GENERATE(txt).result) FROM feedback;",
				wantAST: 1,
				wantRes: 1,
			},
			{
				name:    "column dropped in ELSE branch correlates to feedback",
				sql:     "SELECT (FROM (SELECT 'a' AS one, 'b' AS txt) |> IF FALSE THEN (|> SELECT one) ELSE (|> DROP txt) |> SELECT AI.GENERATE(txt).result) FROM feedback;",
				wantAST: 1,
				wantRes: 1,
			},
			{
				name:    "derived FROM subquery with IF dropping txt",
				sql:     "SELECT (SELECT AI.GENERATE(txt).result FROM (FROM (SELECT 'a' AS one, 'b' AS txt) |> IF TRUE THEN (|> SELECT one) ELSE (|> SELECT one))) FROM feedback;",
				wantAST: 1,
				wantRes: 1,
			},
			{
				name:    "alias exposed in all IF and ELSE branches",
				sql:     "SELECT (FROM (SELECT 'a' AS txt) |> IF TRUE THEN (|> AS d) ELSE (|> AS d) |> WHERE AI.GENERATE_BOOL(d.txt).result |> SELECT 1) FROM feedback AS d;",
				wantAST: 0,
				wantRes: 0,
			},
			{
				name:    "alias dropped in IF and ELSE branches correlates to outer feedback",
				sql:     "SELECT (FROM (SELECT 'a' AS txt) |> AS d |> IF TRUE THEN (|> SELECT 1 AS one) ELSE (|> SELECT 2 AS two) |> WHERE AI.GENERATE_BOOL(d.txt).result |> SELECT 1) FROM feedback AS d;",
				wantAST: 1,
				wantRes: 1,
			},
			{
				name:    "d.* after IF where one branch omits txt flags BQM002",
				sql:     "SELECT (SELECT AI.GENERATE(txt).result FROM (FROM (SELECT 'a' AS txt) |> IF TRUE THEN (|> SELECT 1 AS one |> AS d) ELSE (|> SELECT 'b' AS txt |> AS d) |> SELECT d.*)) FROM feedback;",
				wantAST: 1,
				wantRes: 1,
			},
			{
				name:    "d.* after IF where all branches expose txt is clean",
				sql:     "SELECT (SELECT AI.GENERATE(txt).result FROM (FROM (SELECT 'a' AS txt) |> IF TRUE THEN (|> AS d) ELSE (|> SELECT 'b' AS txt |> AS d) |> SELECT d.*)) FROM feedback;",
				wantAST: 0,
				wantRes: 0,
			},
			{
				name:    "IF branches with WHERE bound pipe AI call",
				sql:     "FROM feedback |> IF TRUE THEN (|> WHERE id > 0) ELSE (|> WHERE id < 10) |> SELECT AI.GENERATE(txt).result;",
				wantAST: 0,
				wantRes: 0,
			},
			{
				name:    "IF branches joining unfiltered tables invalidate prior WHERE bound",
				sql:     "FROM feedback |> WHERE id > 0 |> IF TRUE THEN (|> JOIN other_tbl ON TRUE) ELSE (|> JOIN other_tbl2 ON TRUE) |> SELECT AI.GENERATE(feedback.txt).result;",
				wantAST: 1,
				wantRes: 1,
			},
			{
				name:    "EXISTS pipe IF with WHERE in all branches provides non-AI bound",
				sql:     "SELECT AI.GENERATE(txt).result FROM feedback WHERE EXISTS (FROM other_tbl |> IF TRUE THEN (|> WHERE id > 0) ELSE (|> WHERE id < 10));",
				wantAST: 0,
				wantRes: 0,
			},
			{
				name:    "UNNEST STRUCT AS u unqualified field exposure non-regression",
				sql:     "SELECT (SELECT AI.GENERATE(txt).result FROM UNNEST([STRUCT('a' AS txt)]) AS u) FROM feedback;",
				wantAST: 0,
				wantRes: 0,
			},
			{
				name:    "exists_where_before_if_with_branch_join_ai_subquery",
				sql:     "SELECT * FROM feedback WHERE EXISTS (FROM other_tbl |> WHERE id > 0 |> IF TRUE THEN (|> JOIN (SELECT AI.GENERATE_BOOL(txt).result AS b FROM other_tbl2) ON TRUE) ELSE (|> SELECT 1 AS one)) AND AI.GENERATE_BOOL(txt2).result;",
				wantAST: 2,
				wantRes: 2,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				assertAnalyzesCleanly(t, store, tc.sql)

				astF := runSingleRuleOnSQL(t, "BQM002", tc.sql, nil, nil, nil)
				assert.Len(t, astF, tc.wantAST, "AST BQM002 mismatch for %s", tc.sql)

				resF := runSingleRuleOnSQL(t, "BQM002", tc.sql, store, nil, nil)
				assert.Len(t, resF, tc.wantRes, "Resolved BQM002 mismatch for %s", tc.sql)
				assert.LessOrEqual(t, len(resF), len(astF), "TierHybrid monotonicity violated for %s", tc.sql)
			})
		}
	})

	t.Run("BQM002 intra-branch pipe drop scoping regressions", func(t *testing.T) {
		t.Parallel()

		cases := []struct {
			name          string
			sql           string
			wantAST       int
			wantRes       int
			verifyAnalyze bool
		}{
			{
				name:          "H1_unqual_drop_in_pipe_if_then",
				sql:           "SELECT (FROM (SELECT 'a' AS txt, 1 AS one) |> IF TRUE THEN (|> DROP txt |> SELECT AI.GENERATE(txt).result) ELSE (|> SELECT 'ok')) FROM feedback;",
				wantAST:       1,
				wantRes:       1,
				verifyAnalyze: true,
			},
			{
				name:          "H1_unqual_drop_in_pipe_if_else",
				sql:           "SELECT (FROM (SELECT 'a' AS txt, 1 AS one) |> IF FALSE THEN (|> SELECT 'ok') ELSE (|> DROP txt |> SELECT AI.GENERATE(txt).result)) FROM feedback;",
				wantAST:       1,
				wantRes:       1,
				verifyAnalyze: true,
			},
			{
				name:          "H1_nested_pipe_if_drop_before_ai",
				sql:           "SELECT (FROM (SELECT 'a' AS txt, 1 AS one) |> IF TRUE THEN (|> IF TRUE THEN (|> DROP txt |> SELECT AI.GENERATE(txt).result) ELSE (|> SELECT 'ok')) ELSE (|> SELECT 'ok')) FROM feedback;",
				wantAST:       1,
				wantRes:       1,
				verifyAnalyze: true,
			},
			{
				name:          "H1_unqual_select_in_pipe_if_then",
				sql:           "SELECT (FROM (SELECT 'a' AS txt) |> IF TRUE THEN (|> SELECT 1 AS one |> SELECT AI.GENERATE(txt).result) ELSE (|> SELECT 'ok')) FROM feedback;",
				wantAST:       1,
				wantRes:       1,
				verifyAnalyze: true,
			},
			{
				name:          "H1_unqual_rename_in_pipe_if_then",
				sql:           "SELECT (FROM (SELECT 'a' AS txt) |> IF TRUE THEN (|> RENAME txt AS other |> SELECT AI.GENERATE(txt).result) ELSE (|> SELECT 'ok')) FROM feedback;",
				wantAST:       1,
				wantRes:       1,
				verifyAnalyze: true,
			},
			{
				name:          "H1_unqual_aggregate_in_pipe_if_then",
				sql:           "SELECT (FROM (SELECT 'a' AS txt) |> IF TRUE THEN (|> AGGREGATE COUNT(*) AS c |> SELECT AI.GENERATE(txt).result) ELSE (|> SELECT 'ok')) FROM feedback;",
				wantAST:       1,
				wantRes:       1,
				verifyAnalyze: true,
			},
			{
				name:          "H1_qual_select_in_pipe_if_then",
				sql:           "SELECT (FROM (SELECT 'a' AS txt) AS d |> IF TRUE THEN (|> SELECT 1 AS one |> SELECT AI.GENERATE(d.txt).result) ELSE (|> SELECT 'ok')) FROM feedback AS d;",
				wantAST:       1,
				wantRes:       1,
				verifyAnalyze: true,
			},
			{
				name:          "H1_qual_pipe_as_select_in_pipe_if_then",
				sql:           "SELECT (FROM (SELECT 'a' AS txt) |> AS d |> IF TRUE THEN (|> SELECT 1 AS one |> SELECT AI.GENERATE(d.txt).result) ELSE (|> SELECT 'ok')) FROM feedback AS d;",
				wantAST:       1,
				wantRes:       1,
				verifyAnalyze: true,
			},
			{
				name:          "H1_select_then_where_ai_in_pipe_if_then",
				sql:           "SELECT (FROM (SELECT 'a' AS txt) |> IF TRUE THEN (|> SELECT 1 AS one |> WHERE AI.GENERATE_BOOL(txt).result) ELSE (|> SELECT 'ok')) FROM feedback;",
				wantAST:       1,
				wantRes:       1,
				verifyAnalyze: true,
			},
			{
				name:          "intra_branch_pipe_if_preserves_unqualified_txt_is_clean",
				sql:           "SELECT (FROM (SELECT 'a' AS txt, 1 AS one) |> IF TRUE THEN (|> WHERE one = 1 |> SELECT AI.GENERATE(txt).result) ELSE (|> SELECT 'ok')) FROM feedback;",
				wantAST:       0,
				wantRes:       0,
				verifyAnalyze: true,
			},
			{
				name:          "intra_branch_pipe_if_preserves_qualified_alias_is_clean",
				sql:           "SELECT (FROM (SELECT 'a' AS txt) |> AS d |> IF TRUE THEN (|> WHERE TRUE |> SELECT AI.GENERATE(d.txt).result) ELSE (|> SELECT 'ok')) FROM feedback AS d;",
				wantAST:       0,
				wantRes:       0,
				verifyAnalyze: true,
			},
			{
				name:          "intra_branch_pipe_union_all_cannot_see_lhs_col",
				sql:           "SELECT (FROM (SELECT 'a' AS txt) |> UNION ALL (SELECT AI.GENERATE(txt).result)) FROM feedback;",
				wantAST:       1,
				wantRes:       1,
				verifyAnalyze: true,
			},
			{
				name:    "intra_branch_pipe_tee_drop_unqual",
				sql:     "SELECT (FROM (SELECT 'a' AS txt, 1 AS one) |> TEE (|> DROP txt |> WHERE AI.GENERATE_BOOL(txt).result) |> SELECT 1) FROM feedback;",
				wantAST: 1,
				wantRes: 1,
			},
			{
				name:    "intra_branch_pipe_tee_drop_qual",
				sql:     "SELECT (FROM (SELECT 'a' AS txt) |> AS d |> TEE (|> SELECT 1 AS one |> WHERE AI.GENERATE_BOOL(d.txt).result) |> SELECT 1) FROM feedback AS d;",
				wantAST: 1,
				wantRes: 1,
			},
			{
				name:    "intra_branch_pipe_tee_preserved_is_clean",
				sql:     "SELECT (FROM (SELECT 'a' AS txt, 1 AS one) |> TEE (|> WHERE one = 1 |> WHERE AI.GENERATE_BOOL(txt).result) |> SELECT 1) FROM feedback;",
				wantAST: 0,
				wantRes: 0,
			},
			{
				name:    "intra_branch_pipe_fork_drop_unqual",
				sql:     "SELECT (FROM (SELECT 'a' AS txt, 1 AS one) |> FORK (|> DROP txt |> SELECT AI.GENERATE(txt).result), (|> SELECT 'ok')) FROM feedback;",
				wantAST: 1,
				wantRes: 1,
			},
			{
				name:    "intra_branch_pipe_fork_drop_qual",
				sql:     "SELECT (FROM (SELECT 'a' AS txt) |> AS d |> FORK (|> SELECT 1 AS one |> SELECT AI.GENERATE(d.txt).result), (|> SELECT 'ok')) FROM feedback AS d;",
				wantAST: 1,
				wantRes: 1,
			},
			{
				name:    "pipe_call_tvf_arg_cannot_see_lhs_col_ast",
				sql:     "SELECT (FROM (SELECT 'a' AS txt) |> CALL some_tvf(AI.GENERATE(txt).result)) FROM feedback;",
				wantAST: 1,
				wantRes: 1,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				if tc.verifyAnalyze {
					assertAnalyzesCleanly(t, store, tc.sql)
				}

				astF := runSingleRuleOnSQL(t, "BQM002", tc.sql, nil, nil, nil)
				assert.Len(t, astF, tc.wantAST, "AST BQM002 mismatch for %s", tc.sql)

				resF := runSingleRuleOnSQL(t, "BQM002", tc.sql, store, nil, nil)
				assert.Len(t, resF, tc.wantRes, "Resolved BQM002 mismatch for %s", tc.sql)
				assert.LessOrEqual(t, len(resF), len(astF), "TierHybrid monotonicity violated for %s", tc.sql)
			})
		}
	})

	t.Run("BQP007 and BQP021 ASTPipeIf branch filtering regressions", func(t *testing.T) {
		t.Parallel()

		cases := []struct {
			name string
			code string
			sql  string
			want int
		}{
			{
				name: "BQP007 IF ELSE both filter creation_time",
				code: "BQP007",
				sql:  "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> IF TRUE THEN (|> WHERE creation_time >= TIMESTAMP '2026-01-01') ELSE (|> WHERE creation_time >= TIMESTAMP '2026-01-02') |> SELECT job_id;",
				want: 0,
			},
			{
				name: "BQP007 IF ELSEIF ELSE all filter job time columns",
				code: "BQP007",
				sql:  "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> IF TRUE THEN (|> WHERE creation_time >= TIMESTAMP '2026-01-01') ELSEIF FALSE THEN (|> WHERE job_creation_time >= TIMESTAMP '2026-01-02') ELSE (|> WHERE period_start >= TIMESTAMP '2026-01-03') |> SELECT job_id;",
				want: 0,
			},
			{
				name: "BQP007 IF ELSEIF missing filter in middle branch",
				code: "BQP007",
				sql:  "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> IF TRUE THEN (|> WHERE creation_time >= TIMESTAMP '2026-01-01') ELSEIF FALSE THEN (|> WHERE state = 'DONE') ELSE (|> WHERE creation_time >= TIMESTAMP '2026-01-03') |> SELECT job_id;",
				want: 1,
			},
			{
				name: "BQP007 IF without ELSE does not satisfy filter",
				code: "BQP007",
				sql:  "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> IF TRUE THEN (|> WHERE creation_time >= TIMESTAMP '2026-01-01') |> SELECT job_id;",
				want: 1,
			},
			{
				name: "BQP007 IF without ELSE followed by outer WHERE creation_time",
				code: "BQP007",
				sql:  "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> IF TRUE THEN (|> WHERE state = 'DONE') |> WHERE creation_time >= TIMESTAMP '2026-01-01' |> SELECT job_id;",
				want: 0,
			},
			{
				name: "BQP007 nested IF inside ELSE branch",
				code: "BQP007",
				sql:  "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> IF TRUE THEN (|> WHERE creation_time >= TIMESTAMP '2026-01-01') ELSE (|> IF FALSE THEN (|> WHERE creation_time >= TIMESTAMP '2026-01-02') ELSE (|> WHERE creation_time >= TIMESTAMP '2026-01-03')) |> SELECT job_id;",
				want: 0,
			},
			{
				name: "BQP007 TEE does not filter outer JOBS_BY_PROJECT",
				code: "BQP007",
				sql:  "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> TEE (|> IF TRUE THEN (|> WHERE creation_time >= TIMESTAMP '2026-01-01') ELSE (|> WHERE creation_time >= TIMESTAMP '2026-01-02')) |> SELECT job_id;",
				want: 1,
			},
			{
				name: "BQP021 IF ELSE both filter _TABLE_SUFFIX",
				code: "BQP021",
				sql:  "FROM `proj.ds.events_*` |> IF TRUE THEN (|> WHERE _TABLE_SUFFIX = '20260101') ELSE (|> WHERE _TABLE_SUFFIX = '20260102') |> SELECT id;",
				want: 0,
			},
			{
				name: "BQP021 IF ELSEIF ELSE all filter _TABLE_SUFFIX",
				code: "BQP021",
				sql:  "FROM `proj.ds.events_*` |> IF TRUE THEN (|> WHERE _TABLE_SUFFIX = '20260101') ELSEIF FALSE THEN (|> WHERE _TABLE_SUFFIX = '20260102') ELSE (|> WHERE _TABLE_SUFFIX = '20260103') |> SELECT id;",
				want: 0,
			},
			{
				name: "BQP021 IF ELSEIF missing _TABLE_SUFFIX in one branch",
				code: "BQP021",
				sql:  "FROM `proj.ds.events_*` |> IF TRUE THEN (|> WHERE _TABLE_SUFFIX = '20260101') ELSEIF FALSE THEN (|> WHERE id > 0) ELSE (|> WHERE _TABLE_SUFFIX = '20260103') |> SELECT id;",
				want: 1,
			},
			{
				name: "BQP021 IF without ELSE does not satisfy filter",
				code: "BQP021",
				sql:  "FROM `proj.ds.events_*` |> IF TRUE THEN (|> WHERE _TABLE_SUFFIX = '20260101') |> SELECT id;",
				want: 1,
			},
			{
				name: "BQP021 nested IF inside THEN branch",
				code: "BQP021",
				sql:  "FROM `proj.ds.events_*` |> IF TRUE THEN (|> IF FALSE THEN (|> WHERE _TABLE_SUFFIX = '20260101') ELSE (|> WHERE _TABLE_SUFFIX = '20260102')) ELSE (|> WHERE _TABLE_SUFFIX = '20260103') |> SELECT id;",
				want: 0,
			},
			{
				name: "BQP021 JOIN inside TEE subpipeline filtered by IF",
				code: "BQP021",
				sql:  "FROM other_tbl |> TEE (|> JOIN `proj.ds.events_*` AS e ON other_tbl.id = e.id |> IF TRUE THEN (|> WHERE _TABLE_SUFFIX = '20260101') ELSE (|> WHERE _TABLE_SUFFIX = '20260102') |> SELECT e.id) |> SELECT id;",
				want: 0,
			},
			{
				name: "BQP021 JOIN inside FORK subpipeline filtered by IF",
				code: "BQP021",
				sql:  "FROM other_tbl |> FORK (|> JOIN `proj.ds.events_*` AS e ON other_tbl.id = e.id |> IF TRUE THEN (|> WHERE _TABLE_SUFFIX = '20260101') ELSE (|> WHERE _TABLE_SUFFIX = '20260102') |> SELECT e.id), (|> SELECT id);",
				want: 0,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				astF := runSingleRuleOnSQL(t, tc.code, tc.sql, nil, nil, nil)
				assert.Len(t, astF, tc.want, "AST %s mismatch for %s", tc.code, tc.sql)

				resF := runSingleRuleOnSQL(t, tc.code, tc.sql, store, nil, nil)
				assert.Len(t, resF, tc.want, "Resolved %s mismatch for %s", tc.code, tc.sql)
			})
		}
	})
}

func TestBQP007AndBQP021PipeBoundaryAndOrderRegressions(t *testing.T) {
	t.Parallel()

	store := setupPerfTestStore(t)
	addMeta := func(ref catalog.TableRef, cols []catalog.ColumnMeta) {
		meta := &catalog.TableMeta{
			Ref:    ref,
			Type:   catalog.TableTypeTable,
			Schema: cols,
		}
		meta.Normalize(meta.Ref)
		store.PutTable(meta)
	}
	addMeta(
		catalog.TableRef{Project: "proj", Dataset: "ds", Table: "other_tbl"},
		[]catalog.ColumnMeta{
			{Name: "id", Type: "INT64", Mode: catalog.ModeNullable},
			{Name: "creation_time", Type: "TIMESTAMP", Mode: catalog.ModeNullable},
		},
	)
	addMeta(
		catalog.TableRef{Project: "region-us", Dataset: "INFORMATION_SCHEMA", Table: "JOBS_BY_PROJECT"},
		[]catalog.ColumnMeta{
			{Name: "job_id", Type: "STRING", Mode: catalog.ModeNullable},
			{Name: "creation_time", Type: "TIMESTAMP", Mode: catalog.ModeNullable},
			{Name: "job_creation_time", Type: "TIMESTAMP", Mode: catalog.ModeNullable},
			{Name: "period_start", Type: "TIMESTAMP", Mode: catalog.ModeNullable},
		},
	)

	cases := []struct {
		name          string
		code          string
		sql           string
		want          int
		verifyAnalyze bool
	}{
		// All 6 challenger_r11_1 reproducers
		{
			name:          "BQP007 outer WHERE before TEE with unfiltered JOIN JOBS",
			code:          "BQP007",
			sql:           "FROM other_tbl |> WHERE creation_time >= TIMESTAMP '2026-01-01' |> TEE (|> JOIN `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT AS j ON TRUE |> SELECT j.job_id) |> SELECT id;",
			want:          1,
			verifyAnalyze: true,
		},
		{
			name:          "BQP007 TEE with unfiltered JOIN JOBS followed by outer WHERE",
			code:          "BQP007",
			sql:           "FROM other_tbl |> TEE (|> JOIN `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT AS j ON TRUE |> SELECT j.job_id) |> WHERE creation_time >= TIMESTAMP '2026-01-01' |> SELECT id;",
			want:          1,
			verifyAnalyze: true,
		},
		{
			name: "BQP021 outer WHERE before FORK with unfiltered JOIN events",
			code: "BQP021",
			sql:  "FROM `proj.ds.other_*` |> WHERE _TABLE_SUFFIX = '20260101' |> FORK (|> JOIN `proj.ds.events_*` AS e ON TRUE |> SELECT e.id), (|> SELECT id);",
			want: 1,
		},
		{
			name:          "BQP007 outer WHERE before JOIN JOBS in same pipeline",
			code:          "BQP007",
			sql:           "FROM other_tbl |> WHERE creation_time >= TIMESTAMP '2026-01-01' |> JOIN `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT AS j ON TRUE |> SELECT j.job_id;",
			want:          1,
			verifyAnalyze: true,
		},
		{
			name: "BQP021 IF before JOIN events in same pipeline",
			code: "BQP021",
			sql:  "FROM `proj.ds.other_*` |> IF TRUE THEN (|> WHERE _TABLE_SUFFIX = '20260101') ELSE (|> WHERE _TABLE_SUFFIX = '20260102') |> JOIN `proj.ds.events_*` AS e ON TRUE |> SELECT e.id;",
			want: 1,
		},
		{
			name:          "BQP007 outer WHERE before IF with JOIN JOBS in branch",
			code:          "BQP007",
			sql:           "FROM other_tbl |> WHERE creation_time >= TIMESTAMP '2026-01-01' |> IF TRUE THEN (|> JOIN `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT AS j ON TRUE |> SELECT j.job_id) ELSE (|> SELECT 'ok' AS job_id);",
			want:          1,
			verifyAnalyze: true,
		},
		// ASTPipeLog boundary isolation
		{
			name:          "BQP007 outer WHERE before LOG with unfiltered JOIN JOBS",
			code:          "BQP007",
			sql:           "FROM other_tbl |> WHERE creation_time >= TIMESTAMP '2026-01-01' |> LOG (|> JOIN `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT AS j ON TRUE |> SELECT j.job_id) |> SELECT id;",
			want:          1,
			verifyAnalyze: true,
		},
		{
			name:          "BQP007 LOG with unfiltered JOIN JOBS followed by outer WHERE",
			code:          "BQP007",
			sql:           "FROM other_tbl |> LOG (|> JOIN `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT AS j ON TRUE |> SELECT j.job_id) |> WHERE creation_time >= TIMESTAMP '2026-01-01' |> SELECT id;",
			want:          1,
			verifyAnalyze: true,
		},
		// Positive controls
		{
			name:          "BQP007 positive TEE JOIN then inner WHERE",
			code:          "BQP007",
			sql:           "FROM other_tbl |> TEE (|> JOIN `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT AS j ON TRUE |> WHERE j.creation_time >= TIMESTAMP '2026-01-01' |> SELECT j.job_id) |> SELECT id;",
			want:          0,
			verifyAnalyze: true,
		},
		{
			name:          "BQP007 positive JOIN then WHERE",
			code:          "BQP007",
			sql:           "FROM other_tbl |> JOIN `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT AS j ON TRUE |> WHERE j.creation_time >= TIMESTAMP '2026-01-01' |> SELECT j.job_id;",
			want:          0,
			verifyAnalyze: true,
		},
		{
			name:          "BQP007 positive JOIN then IF ELSE WHERE",
			code:          "BQP007",
			sql:           "FROM other_tbl |> JOIN `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT AS j ON TRUE |> IF TRUE THEN (|> WHERE j.creation_time >= TIMESTAMP '2026-01-01') ELSE (|> WHERE j.creation_time >= TIMESTAMP '2026-01-02') |> SELECT j.job_id;",
			want:          0,
			verifyAnalyze: true,
		},
		{
			name: "BQP021 positive FORK JOIN then inner WHERE",
			code: "BQP021",
			sql:  "FROM `proj.ds.other_*` |> WHERE _TABLE_SUFFIX = '20260101' |> FORK (|> JOIN `proj.ds.events_*` AS e ON TRUE |> WHERE _TABLE_SUFFIX = '20260101' |> SELECT e.id), (|> SELECT id);",
			want: 0,
		},
		{
			name:          "BQP007 positive LOG JOIN then inner WHERE",
			code:          "BQP007",
			sql:           "FROM other_tbl |> LOG (|> JOIN `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT AS j ON TRUE |> WHERE j.creation_time >= TIMESTAMP '2026-01-01' |> SELECT j.job_id) |> SELECT id;",
			want:          0,
			verifyAnalyze: true,
		},
		{
			name: "BQP021 positive IF then JOIN then WHERE",
			code: "BQP021",
			sql:  "FROM `proj.ds.other_*` |> IF TRUE THEN (|> WHERE _TABLE_SUFFIX = '20260101') ELSE (|> WHERE _TABLE_SUFFIX = '20260102') |> JOIN `proj.ds.events_*` AS e ON TRUE |> WHERE _TABLE_SUFFIX = '20260101' |> SELECT e.id;",
			want: 0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if tc.verifyAnalyze {
				assertAnalyzesCleanly(t, store, tc.sql)
			}

			astF := runSingleRuleOnSQL(t, tc.code, tc.sql, nil, nil, nil)
			assert.Len(t, astF, tc.want, "AST %s mismatch for %s", tc.code, tc.sql)

			resF := runSingleRuleOnSQL(t, tc.code, tc.sql, store, nil, nil)
			assert.Len(t, resF, tc.want, "Resolved %s mismatch for %s", tc.code, tc.sql)
		})
	}
}

func TestBQM002PipeRecursiveUnionScopingRegressions(t *testing.T) {
	t.Parallel()

	store := setupM1R4TestStore(t)
	addTbl := func(name string, cols []catalog.ColumnMeta) {
		meta := &catalog.TableMeta{
			Ref:    catalog.TableRef{Project: "proj", Dataset: "ds", Table: name},
			Type:   catalog.TableTypeTable,
			Schema: cols,
		}
		meta.Normalize(meta.Ref)
		store.PutTable(meta)
	}
	addTbl("other_tbl2", []catalog.ColumnMeta{
		{Name: "id", Type: "INT64", Mode: catalog.ModeNullable},
		{Name: "txt", Type: "STRING", Mode: catalog.ModeNullable},
		{Name: "b", Type: "BOOL", Mode: catalog.ModeNullable},
	})

	cases := []struct {
		name          string
		code          string
		sql           string
		want          int
		verifyAnalyze bool
	}{
		{
			name:          "reproducer_1_unbounded_join_in_subpipeline_then_outer_ai",
			code:          "BQM002",
			sql:           "FROM (SELECT 1 AS id, 'a' AS txt) |> RECURSIVE UNION ALL (|> WHERE id < 2 |> JOIN other_tbl2 AS o ON TRUE |> SELECT o.id, o.txt) |> SELECT AI.GENERATE(txt).result;",
			want:          1,
			verifyAnalyze: true,
		},
		{
			name:          "reproducer_2_bounded_anchor_local_col_in_subpipeline_clean",
			code:          "BQM002",
			sql:           "SELECT (FROM (SELECT 'a' AS txt, 1 AS n) |> RECURSIVE UNION ALL (|> WHERE n < 2 |> SELECT AI.GENERATE(txt).result AS txt, n + 1 AS n) |> SELECT txt) FROM feedback;",
			want:          0,
			verifyAnalyze: true,
		},
		{
			name: "adversarial_drop_txt_then_where_ai_in_subpipeline_flagged",
			code: "BQM002",
			sql:  "SELECT (FROM (SELECT 'a' AS txt, 1 AS n) |> RECURSIVE UNION ALL (|> WHERE n < 2 |> DROP txt |> WHERE AI.GENERATE_BOOL(txt).result) |> SELECT 1) FROM feedback;",
			want: 1,
		},
		{
			name:          "adversarial_join_then_where_in_subpipeline_clean",
			code:          "BQM002",
			sql:           "FROM (SELECT 1 AS id, 'a' AS txt) |> RECURSIVE UNION ALL (|> WHERE id < 2 |> JOIN other_tbl2 AS o ON TRUE |> WHERE o.id > 0 |> SELECT o.id, o.txt) |> SELECT AI.GENERATE(txt).result;",
			want:          0,
			verifyAnalyze: true,
		},
		{
			name:          "adversarial_subquery_join_other_tbl2_flagged",
			code:          "BQM002",
			sql:           "FROM (SELECT 1 AS id, 'a' AS txt) |> RECURSIVE UNION ALL (SELECT o.id, o.txt FROM r JOIN other_tbl2 AS o ON TRUE) AS r |> SELECT AI.GENERATE(txt).result;",
			want:          1,
			verifyAnalyze: true,
		},
		{
			name: "adversarial_subquery_from_other_tbl2_flagged",
			code: "BQM002",
			sql:  "FROM (SELECT 1 AS id, 'a' AS txt) |> RECURSIVE UNION ALL (SELECT id, txt FROM other_tbl2) |> SELECT AI.GENERATE(txt).result;",
			want: 1,
		},
		{
			name:          "qualified_recursive_alias_r_in_subpipeline_clean",
			code:          "BQM002",
			sql:           "SELECT (FROM (SELECT 'a' AS txt, 1 AS n) |> RECURSIVE UNION ALL (|> WHERE r.n < 2 |> SELECT AI.GENERATE(r.txt).result AS txt, r.n + 1 AS n) AS r |> SELECT txt) FROM feedback AS r;",
			want:          0,
			verifyAnalyze: true,
		},
		{
			name: "qualified_recursive_alias_d_reset_by_select_flagged",
			code: "BQM002",
			sql:  "SELECT (FROM (SELECT 'a' AS txt, 1 AS n) |> RECURSIVE UNION ALL (|> WHERE n < 2 |> SELECT 1 AS n |> WHERE AI.GENERATE_BOOL(d.txt).result) AS d |> SELECT 1) FROM feedback AS d;",
			want: 1,
		},
		{
			name:          "unfiltered_anchor_with_inner_where_still_flags_outer_ai",
			code:          "BQM002",
			sql:           "FROM feedback |> SELECT id, txt |> RECURSIVE UNION ALL (|> WHERE id < 2 |> SELECT id, txt) |> SELECT AI.GENERATE(txt).result;",
			want:          1,
			verifyAnalyze: true,
		},
		{
			name:          "unbounded_join_then_inner_ai_in_subpipeline_flagged",
			code:          "BQM002",
			sql:           "FROM (SELECT 1 AS id, 'a' AS txt) |> RECURSIVE UNION ALL (|> WHERE id < 2 |> JOIN other_tbl2 AS o ON TRUE |> SELECT o.id, AI.GENERATE(o.txt).result AS txt);",
			want:          1,
			verifyAnalyze: true,
		},
		{
			name: "with_depth_alias_exposed_after_recursive_union_clean",
			code: "BQM002",
			sql:  "SELECT (FROM (SELECT 'a' AS txt, 1 AS n) |> RECURSIVE UNION ALL WITH DEPTH AS d (|> WHERE n < 2 |> SELECT AI.GENERATE(txt).result AS txt, n + 1 AS n) |> SELECT AI.GENERATE(CAST(d AS STRING)).result) FROM feedback;",
			want: 0,
		},
		{
			name:          "bqp004_select_star_in_recursive_subpipeline_over_table_flagged",
			code:          "BQP004",
			sql:           "CREATE TABLE proj.ds.dst AS (FROM feedback |> RECURSIVE UNION ALL (|> WHERE id < 2 |> SELECT *));",
			want:          1,
			verifyAnalyze: true,
		},
		{
			name:          "bqp004_select_star_in_recursive_subpipeline_over_subquery_clean",
			code:          "BQP004",
			sql:           "CREATE TABLE proj.ds.dst AS (FROM (SELECT 1 AS id, 'a' AS txt) |> RECURSIVE UNION ALL (|> WHERE id < 2 |> SELECT *));",
			want:          0,
			verifyAnalyze: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if tc.verifyAnalyze {
				assertAnalyzesCleanly(t, store, tc.sql)
			}

			astF := runSingleRuleOnSQL(t, tc.code, tc.sql, nil, nil, nil)
			assert.Len(t, astF, tc.want, "AST %s mismatch for %s", tc.code, tc.sql)

			resF := runSingleRuleOnSQL(t, tc.code, tc.sql, store, nil, nil)
			assert.Len(t, resF, tc.want, "Resolved %s mismatch for %s", tc.code, tc.sql)
			assert.LessOrEqual(t, len(resF), len(astF), "TierHybrid monotonicity violated for %s", tc.sql)
		})
	}
}

func TestBQP007AndBQP021PipeStageOrderAndShadowingRegressions(t *testing.T) {
	t.Parallel()

	store := setupM1R4TestStore(t)
	addMeta := func(ref catalog.TableRef, cols []catalog.ColumnMeta) {
		meta := &catalog.TableMeta{
			Ref:    ref,
			Type:   catalog.TableTypeTable,
			Schema: cols,
		}
		meta.Normalize(meta.Ref)
		store.PutTable(meta)
	}
	addMeta(
		catalog.TableRef{Project: "proj", Dataset: "ds", Table: "other_tbl2"},
		[]catalog.ColumnMeta{
			{Name: "id", Type: "INT64", Mode: catalog.ModeNullable},
			{Name: "creation_time", Type: "TIMESTAMP", Mode: catalog.ModeNullable},
		},
	)
	addMeta(
		catalog.TableRef{Project: "region-us", Dataset: "INFORMATION_SCHEMA", Table: "JOBS_BY_PROJECT"},
		[]catalog.ColumnMeta{
			{Name: "job_id", Type: "STRING", Mode: catalog.ModeNullable},
			{Name: "creation_time", Type: "TIMESTAMP", Mode: catalog.ModeNullable},
		},
	)

	cases := []struct {
		name          string
		code          string
		sql           string
		want          int
		verifyAnalyze bool
	}{
		// All 10 challenger_r13_1 reproducers
		{
			name:          "bqp007_recursive_union_then_outer_where_creation_time",
			code:          "BQP007",
			sql:           "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> SELECT job_id, creation_time |> RECURSIVE UNION ALL (|> WHERE FALSE |> SELECT job_id, creation_time) |> WHERE creation_time >= TIMESTAMP '2026-01-01' |> SELECT job_id;",
			want:          1,
			verifyAnalyze: true,
		},
		{
			name:          "bqp007_union_all_then_outer_where_creation_time",
			code:          "BQP007",
			sql:           "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> SELECT job_id, creation_time |> UNION ALL (SELECT 'x' AS job_id, TIMESTAMP '2026-01-01' AS creation_time) |> WHERE creation_time >= TIMESTAMP '2026-01-01' |> SELECT job_id;",
			want:          1,
			verifyAnalyze: true,
		},
		{
			name:          "bqp007_select_drops_creation_time_then_extend_shadow_where",
			code:          "BQP007",
			sql:           "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> SELECT job_id |> EXTEND TIMESTAMP '2026-01-01' AS creation_time |> WHERE creation_time >= TIMESTAMP '2026-01-01' |> SELECT job_id;",
			want:          1,
			verifyAnalyze: true,
		},
		{
			name:          "bqp007_select_drops_creation_time_then_join_other_where_o_creation_time",
			code:          "BQP007",
			sql:           "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> SELECT job_id |> JOIN other_tbl2 AS o ON TRUE |> WHERE o.creation_time >= TIMESTAMP '2026-01-01' |> SELECT job_id;",
			want:          1,
			verifyAnalyze: true,
		},
		{
			name:          "bqp007_drop_creation_time_then_extend_shadow_where",
			code:          "BQP007",
			sql:           "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> DROP creation_time |> EXTEND TIMESTAMP '2026-01-01' AS creation_time |> WHERE creation_time >= TIMESTAMP '2026-01-01' |> SELECT job_id;",
			want:          1,
			verifyAnalyze: true,
		},
		{
			name:          "bqp007_aggregate_then_extend_shadow_where",
			code:          "BQP007",
			sql:           "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> AGGREGATE COUNT(*) AS cnt GROUP BY job_id |> EXTEND TIMESTAMP '2026-01-01' AS creation_time |> WHERE creation_time >= TIMESTAMP '2026-01-01' |> SELECT job_id;",
			want:          1,
			verifyAnalyze: true,
		},
		{
			name:          "bqp007_if_one_branch_selects_shadow_creation_time_flagged",
			code:          "BQP007",
			sql:           "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> IF TRUE THEN (|> SELECT job_id, TIMESTAMP '2026-01-01' AS creation_time |> WHERE creation_time >= TIMESTAMP '2026-01-01') ELSE (|> WHERE creation_time >= TIMESTAMP '2026-01-01') |> SELECT job_id;",
			want:          1,
			verifyAnalyze: true,
		},
		{
			name: "bqp021_select_drops_suffix_then_extend_shadow_where",
			code: "BQP021",
			sql:  "FROM `proj.ds.events_*` |> SELECT id |> EXTEND '20260101' AS _TABLE_SUFFIX |> WHERE _TABLE_SUFFIX = '20260101';",
			want: 1,
		},
		{
			name: "bqp021_recursive_union_then_outer_where_suffix",
			code: "BQP021",
			sql:  "FROM `proj.ds.events_*` |> SELECT id, _TABLE_SUFFIX AS suf |> RECURSIVE UNION ALL (|> WHERE FALSE |> SELECT id, suf) |> EXTEND suf AS _TABLE_SUFFIX |> WHERE _TABLE_SUFFIX = '20260101';",
			want: 1,
		},
		{
			name: "bqp021_union_all_then_outer_where_suffix",
			code: "BQP021",
			sql:  "FROM `proj.ds.events_*` |> SELECT id, _TABLE_SUFFIX AS _TABLE_SUFFIX |> UNION ALL (SELECT 1 AS id, '20260101' AS _TABLE_SUFFIX) |> WHERE _TABLE_SUFFIX = '20260101';",
			want: 1,
		},
		// Additional schema-modifying and non-pushdown boundaries
		{
			name:          "bqp007_rename_then_extend_shadow_where_flagged",
			code:          "BQP007",
			sql:           "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> RENAME creation_time AS ct |> EXTEND TIMESTAMP '2026-01-01' AS creation_time |> WHERE creation_time >= TIMESTAMP '2026-01-01' |> SELECT job_id;",
			want:          1,
			verifyAnalyze: true,
		},
		{
			name:          "bqp007_set_overwrites_creation_time_flagged",
			code:          "BQP007",
			sql:           "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> SET creation_time = TIMESTAMP '2026-01-01' |> WHERE creation_time >= TIMESTAMP '2026-01-01' |> SELECT job_id;",
			want:          1,
			verifyAnalyze: true,
		},
		{
			name:          "bqp007_join_other_where_o_creation_time_flagged",
			code:          "BQP007",
			sql:           "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT AS j |> JOIN other_tbl2 AS o ON TRUE |> WHERE o.creation_time >= TIMESTAMP '2026-01-01' |> SELECT j.job_id;",
			want:          1,
			verifyAnalyze: true,
		},
		{
			name:          "bqp007_select_star_except_then_extend_shadow_flagged",
			code:          "BQP007",
			sql:           "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> SELECT * EXCEPT(creation_time) |> EXTEND TIMESTAMP '2026-01-01' AS creation_time |> WHERE creation_time >= TIMESTAMP '2026-01-01' |> SELECT job_id;",
			want:          1,
			verifyAnalyze: true,
		},
		{
			name:          "bqp007_select_star_replace_creation_time_flagged",
			code:          "BQP007",
			sql:           "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> SELECT * REPLACE(TIMESTAMP '2026-01-01' AS creation_time) |> WHERE creation_time >= TIMESTAMP '2026-01-01' |> SELECT job_id;",
			want:          1,
			verifyAnalyze: true,
		},
		{
			name:          "bqp007_if_branch_shadows_before_outer_where_flagged",
			code:          "BQP007",
			sql:           "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> IF TRUE THEN (|> SELECT job_id, TIMESTAMP '2026-01-01' AS creation_time) ELSE (|> SELECT job_id, creation_time) |> WHERE creation_time >= TIMESTAMP '2026-01-01' |> SELECT job_id;",
			want:          1,
			verifyAnalyze: true,
		},
		{
			name:          "bqp007_classic_select_shadows_before_pipe_where_flagged",
			code:          "BQP007",
			sql:           "SELECT job_id, TIMESTAMP '2026-01-01' AS creation_time FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> WHERE creation_time >= TIMESTAMP '2026-01-01';",
			want:          1,
			verifyAnalyze: true,
		},
		{
			name: "bqp007_pipe_call_resets_before_where_flagged",
			code: "BQP007",
			sql:  "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> CALL some_tvf() |> WHERE creation_time >= TIMESTAMP '2026-01-01';",
			want: 1,
		},
		{
			name: "bqp007_pipe_pivot_resets_before_where_flagged",
			code: "BQP007",
			sql:  "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> PIVOT(COUNT(*) FOR job_id IN ('x')) |> EXTEND TIMESTAMP '2026-01-01' AS creation_time |> WHERE creation_time >= TIMESTAMP '2026-01-01';",
			want: 1,
		},
		{
			name: "bqp007_pipe_unpivot_resets_before_where_flagged",
			code: "BQP007",
			sql:  "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> UNPIVOT(v FOR k IN (job_id)) |> EXTEND TIMESTAMP '2026-01-01' AS creation_time |> WHERE creation_time >= TIMESTAMP '2026-01-01';",
			want: 1,
		},
		{
			name: "bqp007_pipe_match_recognize_resets_before_where_flagged",
			code: "BQP007",
			sql:  "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> MATCH_RECOGNIZE (ORDER BY job_id MEASURES COUNT(*) AS cnt PATTERN (A+) DEFINE A AS job_id IS NOT NULL) |> EXTEND TIMESTAMP '2026-01-01' AS creation_time |> WHERE creation_time >= TIMESTAMP '2026-01-01';",
			want: 1,
		},
		{
			name: "bqp021_drop_suffix_then_extend_shadow_flagged",
			code: "BQP021",
			sql:  "FROM `proj.ds.events_*` |> DROP _TABLE_SUFFIX |> EXTEND '20260101' AS _TABLE_SUFFIX |> WHERE _TABLE_SUFFIX = '20260101';",
			want: 1,
		},
		{
			name: "bqp021_if_one_branch_selects_shadow_suffix_flagged",
			code: "BQP021",
			sql:  "FROM `proj.ds.events_*` |> IF TRUE THEN (|> SELECT id, '20260101' AS _TABLE_SUFFIX |> WHERE _TABLE_SUFFIX = '20260101') ELSE (|> WHERE _TABLE_SUFFIX = '20260101') |> SELECT id;",
			want: 1,
		},
		// Positive controls
		{
			name:          "bqp007_positive_select_preserves_creation_time_then_where",
			code:          "BQP007",
			sql:           "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> SELECT job_id, creation_time |> WHERE creation_time >= TIMESTAMP '2026-01-01' |> SELECT job_id;",
			want:          0,
			verifyAnalyze: true,
		},
		{
			name:          "bqp007_positive_extend_then_where",
			code:          "BQP007",
			sql:           "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> EXTEND 1 AS x |> WHERE creation_time >= TIMESTAMP '2026-01-01' |> SELECT job_id;",
			want:          0,
			verifyAnalyze: true,
		},
		{
			name:          "bqp007_positive_pipe_as_j_then_where_j_creation_time",
			code:          "BQP007",
			sql:           "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> AS j |> WHERE j.creation_time >= TIMESTAMP '2026-01-01' |> SELECT j.job_id;",
			want:          0,
			verifyAnalyze: true,
		},
		{
			name:          "bqp007_positive_select_star_then_where",
			code:          "BQP007",
			sql:           "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> SELECT * |> WHERE creation_time >= TIMESTAMP '2026-01-01' |> SELECT job_id;",
			want:          0,
			verifyAnalyze: true,
		},
		{
			name:          "bqp007_positive_dot_star_then_where",
			code:          "BQP007",
			sql:           "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT AS j |> SELECT j.* |> WHERE creation_time >= TIMESTAMP '2026-01-01' |> SELECT job_id;",
			want:          0,
			verifyAnalyze: true,
		},
		{
			name:          "bqp007_positive_tee_then_outer_where",
			code:          "BQP007",
			sql:           "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> TEE (|> SELECT job_id) |> WHERE creation_time >= TIMESTAMP '2026-01-01' |> SELECT job_id;",
			want:          0,
			verifyAnalyze: true,
		},
		{
			name:          "bqp007_positive_log_then_outer_where",
			code:          "BQP007",
			sql:           "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> LOG (|> SELECT job_id) |> WHERE creation_time >= TIMESTAMP '2026-01-01' |> SELECT job_id;",
			want:          0,
			verifyAnalyze: true,
		},
		{
			name:          "bqp007_positive_rename_then_where_new_name",
			code:          "BQP007",
			sql:           "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> RENAME creation_time AS ct |> WHERE ct >= TIMESTAMP '2026-01-01' |> SELECT job_id;",
			want:          0,
			verifyAnalyze: true,
		},
		{
			name:          "bqp007_positive_set_other_col_then_where",
			code:          "BQP007",
			sql:           "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> SET job_id = 'x' |> WHERE creation_time >= TIMESTAMP '2026-01-01' |> SELECT job_id;",
			want:          0,
			verifyAnalyze: true,
		},
		{
			name:          "bqp007_positive_classic_select_preserves_then_pipe_where",
			code:          "BQP007",
			sql:           "SELECT job_id, creation_time FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> WHERE creation_time >= TIMESTAMP '2026-01-01';",
			want:          0,
			verifyAnalyze: true,
		},
		{
			name: "bqp021_positive_select_preserves_suffix_then_where",
			code: "BQP021",
			sql:  "FROM `proj.ds.events_*` |> SELECT id, _TABLE_SUFFIX |> WHERE _TABLE_SUFFIX = '20260101';",
			want: 0,
		},
		{
			name: "bqp021_positive_extend_then_where",
			code: "BQP021",
			sql:  "FROM `proj.ds.events_*` |> EXTEND 1 AS x |> WHERE _TABLE_SUFFIX = '20260101';",
			want: 0,
		},
	}

	hybridRules := []string{"BQP004", "BQP006", "BQC001", "BQC003", "BQM002"}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if tc.verifyAnalyze {
				assertAnalyzesCleanly(t, store, tc.sql)
			}

			astF := runSingleRuleOnSQL(t, tc.code, tc.sql, nil, nil, nil)
			assert.Len(t, astF, tc.want, "AST %s mismatch for %s", tc.code, tc.sql)

			resF := runSingleRuleOnSQL(t, tc.code, tc.sql, store, nil, nil)
			assert.Len(t, resF, tc.want, "Resolved %s mismatch for %s", tc.code, tc.sql)

			for _, hCode := range hybridRules {
				hAST := runSingleRuleOnSQL(t, hCode, tc.sql, nil, nil, nil)
				hRes := runSingleRuleOnSQL(t, hCode, tc.sql, store, nil, nil)
				assert.LessOrEqual(t, len(hRes), len(hAST), "TierHybrid monotonicity violated for %s on %s", hCode, tc.sql)
			}
		})
	}
}

func TestBQM002MultiRefBoundedCTERegressions(t *testing.T) {
	t.Parallel()

	store := setupM1R4TestStore(t)

	cases := []struct {
		name          string
		sql           string
		want          int
		verifyAnalyze bool
	}{
		{
			name:          "cte_d_joins_bounded_c_twice_then_ai",
			sql:           "WITH c AS (SELECT id, txt FROM feedback WHERE id > 0), d AS (SELECT a.id, a.txt FROM c AS a JOIN c AS b ON a.id = b.id) SELECT AI.GENERATE(txt).result FROM d;",
			want:          0,
			verifyAnalyze: true,
		},
		{
			name:          "cte_d_unions_bounded_c_twice_then_ai",
			sql:           "WITH c AS (SELECT id, txt FROM feedback WHERE id > 0), d AS (SELECT id, txt FROM c UNION ALL SELECT id, txt FROM c) SELECT AI.GENERATE(txt).result FROM d;",
			want:          0,
			verifyAnalyze: true,
		},
		{
			name:          "subquery_joins_bounded_c_twice_then_ai",
			sql:           "WITH c AS (SELECT id, txt FROM feedback WHERE id > 0) SELECT AI.GENERATE(txt).result FROM (SELECT a.id, a.txt FROM c AS a JOIN c AS b ON a.id = b.id);",
			want:          0,
			verifyAnalyze: true,
		},
		{
			name:          "cte_d_pipe_joins_bounded_c_twice_then_ai",
			sql:           "WITH c AS (SELECT id, txt FROM feedback WHERE id > 0), d AS (FROM c AS a |> JOIN c AS b ON a.id = b.id |> SELECT a.id, a.txt) SELECT AI.GENERATE(txt).result FROM d;",
			want:          0,
			verifyAnalyze: true,
		},
		{
			name:          "tvf_subquery_joins_bounded_c_twice",
			sql:           "WITH c AS (SELECT id, txt FROM feedback WHERE id > 0) SELECT * FROM AI.GENERATE_TEXT(MODEL proj.ds.m, (SELECT a.id, a.txt FROM c AS a JOIN c AS b ON a.id = b.id));",
			want:          0,
			verifyAnalyze: true,
		},
		{
			name:          "recursive_cte_self_cycle_terminates_and_flags",
			sql:           "WITH RECURSIVE c AS (TABLE c) SELECT AI.GENERATE(txt).result FROM c;",
			want:          1,
			verifyAnalyze: false,
		},
	}

	hybridRules := []string{"BQP004", "BQP006", "BQC001", "BQC003", "BQM002"}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if tc.verifyAnalyze {
				assertAnalyzesCleanly(t, store, tc.sql)
			}

			astF := runSingleRuleOnSQL(t, "BQM002", tc.sql, nil, nil, nil)
			assert.Len(t, astF, tc.want, "AST BQM002 mismatch for %s", tc.sql)

			resF := runSingleRuleOnSQL(t, "BQM002", tc.sql, store, nil, nil)
			assert.Len(t, resF, tc.want, "Resolved BQM002 mismatch for %s", tc.sql)

			for _, hCode := range hybridRules {
				hAST := runSingleRuleOnSQL(t, hCode, tc.sql, nil, nil, nil)
				hRes := runSingleRuleOnSQL(t, hCode, tc.sql, store, nil, nil)
				assert.LessOrEqual(t, len(hRes), len(hAST), "TierHybrid monotonicity violated for %s on %s", hCode, tc.sql)
			}
		})
	}
}

func TestBQP007AndBQP021LimitQualifyWithShadowingRegressions(t *testing.T) {
	t.Parallel()

	store := setupM1R4TestStore(t)
	addMeta := func(ref catalog.TableRef, cols []catalog.ColumnMeta) {
		meta := &catalog.TableMeta{
			Ref:    ref,
			Type:   catalog.TableTypeTable,
			Schema: cols,
		}
		meta.Normalize(meta.Ref)
		store.PutTable(meta)
	}
	addMeta(
		catalog.TableRef{Project: "region-us", Dataset: "INFORMATION_SCHEMA", Table: "JOBS_BY_PROJECT"},
		[]catalog.ColumnMeta{
			{Name: "job_id", Type: "STRING", Mode: catalog.ModeNullable},
			{Name: "creation_time", Type: "TIMESTAMP", Mode: catalog.ModeNullable},
		},
	)

	cases := []struct {
		name          string
		code          string
		sql           string
		want          int
		verifyAnalyze bool
	}{
		// Negative controls (must flag 1)
		{
			name:          "bqp007_pipe_where_with_expr_shadows_creation_time_str",
			code:          "BQP007",
			sql:           "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> WHERE WITH(creation_time AS 'abc', creation_time = 'abc');",
			want:          1,
			verifyAnalyze: true,
		},
		{
			name:          "bqp007_pipe_where_with_expr_shadows_creation_time_ts",
			code:          "BQP007",
			sql:           "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> WHERE WITH(creation_time AS TIMESTAMP '2026-01-01', creation_time >= TIMESTAMP '2026-01-01');",
			want:          1,
			verifyAnalyze: true,
		},
		{
			name:          "bqp007_classic_where_with_expr_shadows_creation_time",
			code:          "BQP007",
			sql:           "SELECT job_id FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT WHERE WITH(creation_time AS 'abc', creation_time = 'abc');",
			want:          1,
			verifyAnalyze: true,
		},
		{
			name: "bqp021_pipe_where_with_expr_shadows_suffix",
			code: "BQP021",
			sql:  "FROM `proj.ds.events_*` |> WHERE WITH(_TABLE_SUFFIX AS '20260101', _TABLE_SUFFIX = '20260101');",
			want: 1,
		},
		{
			name:          "bqp007_pipe_limit_before_where",
			code:          "BQP007",
			sql:           "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> LIMIT 10 |> WHERE creation_time >= TIMESTAMP '2026-01-01';",
			want:          1,
			verifyAnalyze: true,
		},
		{
			name:          "bqp007_classic_limit_before_pipe_where",
			code:          "BQP007",
			sql:           "SELECT job_id, creation_time FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT LIMIT 10 |> WHERE creation_time >= TIMESTAMP '2026-01-01';",
			want:          1,
			verifyAnalyze: true,
		},
		{
			name:          "bqp007_classic_order_by_limit_before_pipe_where",
			code:          "BQP007",
			sql:           "SELECT job_id, creation_time FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT ORDER BY job_id LIMIT 10 |> WHERE creation_time >= TIMESTAMP '2026-01-01';",
			want:          1,
			verifyAnalyze: true,
		},
		{
			name: "bqp021_pipe_limit_before_where",
			code: "BQP021",
			sql:  "FROM `proj.ds.events_*` |> LIMIT 10 |> WHERE _TABLE_SUFFIX = '20260101';",
			want: 1,
		},
		{
			name:          "bqp007_pipe_tablesample_before_where",
			code:          "BQP007",
			sql:           "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> TABLESAMPLE SYSTEM (10 PERCENT) |> WHERE creation_time >= TIMESTAMP '2026-01-01';",
			want:          1,
			verifyAnalyze: true,
		},
		{
			name: "bqp021_pipe_tablesample_before_where",
			code: "BQP021",
			sql:  "FROM `proj.ds.events_*` |> TABLESAMPLE SYSTEM (10 PERCENT) |> WHERE _TABLE_SUFFIX = '20260101';",
			want: 1,
		},
		{
			name:          "bqp007_classic_qualify_before_pipe_where",
			code:          "BQP007",
			sql:           "SELECT job_id, creation_time FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT QUALIFY ROW_NUMBER() OVER (ORDER BY job_id) = 1 |> WHERE creation_time >= TIMESTAMP '2026-01-01';",
			want:          1,
			verifyAnalyze: true,
		},
		{
			name:          "bqp007_classic_qualify_partition_before_pipe_where",
			code:          "BQP007",
			sql:           "SELECT job_id, creation_time FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT QUALIFY ROW_NUMBER() OVER (PARTITION BY job_id ORDER BY creation_time DESC) = 1 |> WHERE creation_time >= TIMESTAMP '2026-01-01';",
			want:          1,
			verifyAnalyze: true,
		},
		{
			name:          "bqp007_with_expr_shadows_range_alias_j",
			code:          "BQP007",
			sql:           "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT AS j |> WHERE WITH(j AS STRUCT(TIMESTAMP '2026-01-01' AS creation_time), j.creation_time >= TIMESTAMP '2026-01-01');",
			want:          1,
			verifyAnalyze: true,
		},
		{
			name: "bqp007_lambda_shadows_unqualified_creation_time",
			code: "BQP007",
			sql:  "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> WHERE ARRAY_LENGTH(ARRAY_FILTER(['a'], creation_time -> creation_time = 'a')) > 0;",
			want: 1,
		},
		// Positive controls (must emit 0)
		{
			name:          "bqp007_positive_with_expr_rhs_reads_creation_time",
			code:          "BQP007",
			sql:           "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> WHERE WITH(x AS creation_time, x >= TIMESTAMP '2026-01-01');",
			want:          0,
			verifyAnalyze: true,
		},
		{
			name:          "bqp007_positive_with_expr_unrelated_var_then_creation_time",
			code:          "BQP007",
			sql:           "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> WHERE WITH(x AS 1, creation_time >= TIMESTAMP '2026-01-01');",
			want:          0,
			verifyAnalyze: true,
		},
		{
			name:          "bqp007_positive_with_expr_shadow_unqual_allows_qualified_j",
			code:          "BQP007",
			sql:           "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT AS j |> WHERE WITH(creation_time AS 1, j.creation_time >= TIMESTAMP '2026-01-01');",
			want:          0,
			verifyAnalyze: true,
		},
		{
			name:          "bqp007_positive_with_expr_shadow_does_not_leak_to_sibling_conjunct",
			code:          "BQP007",
			sql:           "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> WHERE WITH(creation_time AS 1, creation_time = 1) AND creation_time >= TIMESTAMP '2026-01-01';",
			want:          0,
			verifyAnalyze: true,
		},
		{
			name:          "bqp007_positive_classic_where_before_limit",
			code:          "BQP007",
			sql:           "SELECT job_id, creation_time FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT WHERE creation_time >= TIMESTAMP '2026-01-01' LIMIT 10;",
			want:          0,
			verifyAnalyze: true,
		},
		{
			name:          "bqp007_positive_pipe_where_before_limit",
			code:          "BQP007",
			sql:           "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> WHERE creation_time >= TIMESTAMP '2026-01-01' |> LIMIT 10;",
			want:          0,
			verifyAnalyze: true,
		},
		{
			name:          "bqp007_positive_order_by_without_limit_before_pipe_where",
			code:          "BQP007",
			sql:           "SELECT job_id, creation_time FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT ORDER BY job_id |> WHERE creation_time >= TIMESTAMP '2026-01-01';",
			want:          0,
			verifyAnalyze: true,
		},
		{
			name: "bqp007_positive_lambda_allows_qualified_j_creation_time",
			code: "BQP007",
			sql:  "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT AS j |> WHERE ARRAY_LENGTH(ARRAY_FILTER(['a'], creation_time -> j.creation_time >= TIMESTAMP '2026-01-01' AND creation_time = 'a')) > 0;",
			want: 0,
		},
	}

	hybridRules := []string{"BQP004", "BQP006", "BQC001", "BQC003", "BQM002"}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if tc.verifyAnalyze {
				assertAnalyzesCleanly(t, store, tc.sql)
			}

			astF := runSingleRuleOnSQL(t, tc.code, tc.sql, nil, nil, nil)
			assert.Len(t, astF, tc.want, "AST %s mismatch for %s", tc.code, tc.sql)

			resF := runSingleRuleOnSQL(t, tc.code, tc.sql, store, nil, nil)
			assert.Len(t, resF, tc.want, "Resolved %s mismatch for %s", tc.code, tc.sql)

			for _, hCode := range hybridRules {
				hAST := runSingleRuleOnSQL(t, hCode, tc.sql, nil, nil, nil)
				hRes := runSingleRuleOnSQL(t, hCode, tc.sql, store, nil, nil)
				assert.LessOrEqual(t, len(hRes), len(hAST), "TierHybrid monotonicity violated for %s on %s", hCode, tc.sql)
			}
		})
	}
}

func TestBQP007AndBQP021WindowAndRollupRegressions(t *testing.T) {
	t.Parallel()

	store := setupM1R4TestStore(t)
	addMeta := func(ref catalog.TableRef, cols []catalog.ColumnMeta) {
		meta := &catalog.TableMeta{
			Ref:    ref,
			Type:   catalog.TableTypeTable,
			Schema: cols,
		}
		meta.Normalize(meta.Ref)
		store.PutTable(meta)
	}
	addMeta(
		catalog.TableRef{Project: "region-us", Dataset: "INFORMATION_SCHEMA", Table: "JOBS_BY_PROJECT"},
		[]catalog.ColumnMeta{
			{Name: "job_id", Type: "STRING", Mode: catalog.ModeNullable},
			{Name: "creation_time", Type: "TIMESTAMP", Mode: catalog.ModeNullable},
		},
	)

	cases := []struct {
		name          string
		code          string
		sql           string
		want          int
		verifyAnalyze bool
	}{
		// Negative controls (non-pushdown boundaries before WHERE / |> WHERE; must emit 1)
		{
			name:          "bqp007_pipe_window_row_number_before_where",
			code:          "BQP007",
			sql:           "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> WINDOW ROW_NUMBER() OVER (ORDER BY job_id) AS rn |> WHERE creation_time >= TIMESTAMP '2026-01-01';",
			want:          1,
			verifyAnalyze: true,
		},
		{
			name:          "bqp007_pipe_window_count_over_before_where",
			code:          "BQP007",
			sql:           "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> WINDOW COUNT(*) OVER () AS total_jobs |> WHERE creation_time >= TIMESTAMP '2026-01-01';",
			want:          1,
			verifyAnalyze: true,
		},
		{
			name: "bqp021_pipe_window_row_number_before_where",
			code: "BQP021",
			sql:  "FROM `proj.ds.events_*` |> WINDOW ROW_NUMBER() OVER (ORDER BY _TABLE_SUFFIX) AS rn |> WHERE _TABLE_SUFFIX = '20260101';",
			want: 1,
		},
		{
			name: "bqp021_pipe_window_count_over_before_where",
			code: "BQP021",
			sql:  "FROM `proj.ds.events_*` |> WINDOW COUNT(*) OVER () AS total_events |> WHERE _TABLE_SUFFIX = '20260101';",
			want: 1,
		},
		{
			name:          "bqp007_pipe_if_branch_window_before_where",
			code:          "BQP007",
			sql:           "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> IF TRUE THEN (|> WINDOW COUNT(*) OVER () AS total_jobs) ELSE (|> WHERE creation_time >= TIMESTAMP '2026-01-01') |> WHERE creation_time >= TIMESTAMP '2026-01-01';",
			want:          1,
			verifyAnalyze: true,
		},
		{
			name:          "bqp007_pipe_extend_analytic_before_where",
			code:          "BQP007",
			sql:           "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> EXTEND COUNT(*) OVER () AS total_jobs |> WHERE creation_time >= TIMESTAMP '2026-01-01';",
			want:          1,
			verifyAnalyze: true,
		},
		{
			name: "bqp021_pipe_extend_analytic_before_where",
			code: "BQP021",
			sql:  "FROM `proj.ds.events_*` |> EXTEND COUNT(*) OVER () AS total_events |> WHERE _TABLE_SUFFIX = '20260101';",
			want: 1,
		},
		{
			name:          "bqp007_pipe_select_analytic_before_where",
			code:          "BQP007",
			sql:           "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> SELECT job_id, creation_time, COUNT(*) OVER () AS total_jobs |> WHERE creation_time >= TIMESTAMP '2026-01-01';",
			want:          1,
			verifyAnalyze: true,
		},
		{
			name: "bqp021_pipe_select_analytic_before_where",
			code: "BQP021",
			sql:  "FROM `proj.ds.events_*` |> SELECT id, _TABLE_SUFFIX, COUNT(*) OVER () AS total_events |> WHERE _TABLE_SUFFIX = '20260101';",
			want: 1,
		},
		{
			name:          "bqp007_classic_select_analytic_before_pipe_where",
			code:          "BQP007",
			sql:           "SELECT job_id, creation_time, COUNT(*) OVER () AS total_jobs FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> WHERE creation_time >= TIMESTAMP '2026-01-01';",
			want:          1,
			verifyAnalyze: true,
		},
		{
			name: "bqp021_classic_select_analytic_before_pipe_where",
			code: "BQP021",
			sql:  "SELECT id, _TABLE_SUFFIX, COUNT(*) OVER () AS total_events FROM `proj.ds.events_*` |> WHERE _TABLE_SUFFIX = '20260101';",
			want: 1,
		},
		{
			name:          "bqp007_classic_named_window_clause_before_pipe_where",
			code:          "BQP007",
			sql:           "SELECT job_id, creation_time, ROW_NUMBER() OVER w AS rn FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT WINDOW w AS (PARTITION BY job_id ORDER BY creation_time DESC) |> WHERE creation_time >= TIMESTAMP '2026-01-01';",
			want:          1,
			verifyAnalyze: true,
		},
		{
			name:          "bqp007_classic_group_by_rollup_before_pipe_where_is_null",
			code:          "BQP007",
			sql:           "SELECT job_id, creation_time FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT GROUP BY ROLLUP(job_id, creation_time) |> WHERE creation_time IS NULL;",
			want:          1,
			verifyAnalyze: true,
		},
		{
			name:          "bqp007_classic_group_by_having_before_pipe_where",
			code:          "BQP007",
			sql:           "SELECT job_id, creation_time FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT GROUP BY job_id, creation_time HAVING COUNT(*) > 0 |> WHERE creation_time >= TIMESTAMP '2026-01-01';",
			want:          1,
			verifyAnalyze: true,
		},
		// Positive controls (must emit 0)
		{
			name:          "bqp007_positive_pipe_where_before_window",
			code:          "BQP007",
			sql:           "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> WHERE creation_time >= TIMESTAMP '2026-01-01' |> WINDOW ROW_NUMBER() OVER (ORDER BY job_id) AS rn;",
			want:          0,
			verifyAnalyze: true,
		},
		{
			name: "bqp021_positive_pipe_where_before_window",
			code: "BQP021",
			sql:  "FROM `proj.ds.events_*` |> WHERE _TABLE_SUFFIX = '20260101' |> WINDOW ROW_NUMBER() OVER (ORDER BY _TABLE_SUFFIX) AS rn;",
			want: 0,
		},
		{
			name:          "bqp007_positive_pipe_where_before_extend_analytic",
			code:          "BQP007",
			sql:           "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> WHERE creation_time >= TIMESTAMP '2026-01-01' |> EXTEND COUNT(*) OVER () AS total_jobs;",
			want:          0,
			verifyAnalyze: true,
		},
		{
			name:          "bqp007_positive_pipe_where_before_select_analytic",
			code:          "BQP007",
			sql:           "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> WHERE creation_time >= TIMESTAMP '2026-01-01' |> SELECT job_id, creation_time, COUNT(*) OVER () AS total_jobs;",
			want:          0,
			verifyAnalyze: true,
		},
		{
			name:          "bqp007_positive_classic_where_with_select_analytic",
			code:          "BQP007",
			sql:           "SELECT job_id, creation_time, COUNT(*) OVER () AS total_jobs FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT WHERE creation_time >= TIMESTAMP '2026-01-01';",
			want:          0,
			verifyAnalyze: true,
		},
		{
			name:          "bqp007_positive_classic_where_with_group_by_rollup",
			code:          "BQP007",
			sql:           "SELECT job_id, creation_time FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT WHERE creation_time >= TIMESTAMP '2026-01-01' GROUP BY ROLLUP(job_id, creation_time);",
			want:          0,
			verifyAnalyze: true,
		},
		{
			name:          "bqp007_positive_pipe_distinct_before_where",
			code:          "BQP007",
			sql:           "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> DISTINCT |> WHERE creation_time >= TIMESTAMP '2026-01-01';",
			want:          0,
			verifyAnalyze: true,
		},
		{
			name:          "bqp007_positive_classic_distinct_before_pipe_where",
			code:          "BQP007",
			sql:           "SELECT DISTINCT job_id, creation_time FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> WHERE creation_time >= TIMESTAMP '2026-01-01';",
			want:          0,
			verifyAnalyze: true,
		},
		{
			name: "bqp021_positive_classic_distinct_before_pipe_where",
			code: "BQP021",
			sql:  "SELECT DISTINCT id, _TABLE_SUFFIX FROM `proj.ds.events_*` |> WHERE _TABLE_SUFFIX = '20260101';",
			want: 0,
		},
		{
			name:          "bqp007_positive_scalar_subquery_analytic_does_not_block_outer_where",
			code:          "BQP007",
			sql:           "SELECT job_id, creation_time, (SELECT COUNT(*) OVER () FROM other_tbl LIMIT 1) AS x FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> WHERE creation_time >= TIMESTAMP '2026-01-01';",
			want:          0,
			verifyAnalyze: true,
		},
		{
			name:          "bqp007_positive_pipe_extend_scalar_subquery_analytic_before_where",
			code:          "BQP007",
			sql:           "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> EXTEND (SELECT COUNT(*) OVER () FROM other_tbl LIMIT 1) AS x |> WHERE creation_time >= TIMESTAMP '2026-01-01';",
			want:          0,
			verifyAnalyze: true,
		},
		{
			name:          "bqp007_positive_pipe_if_where_before_window_in_both_branches",
			code:          "BQP007",
			sql:           "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> IF TRUE THEN (|> WHERE creation_time >= TIMESTAMP '2026-01-01' |> WINDOW COUNT(*) OVER () AS c) ELSE (|> WHERE creation_time >= TIMESTAMP '2026-01-02' |> WINDOW COUNT(*) OVER () AS c);",
			want:          0,
			verifyAnalyze: true,
		},
	}

	hybridRules := []string{"BQP004", "BQP006", "BQC001", "BQC003", "BQM002"}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if tc.verifyAnalyze {
				assertAnalyzesCleanly(t, store, tc.sql)
			}

			astF := runSingleRuleOnSQL(t, tc.code, tc.sql, nil, nil, nil)
			assert.Len(t, astF, tc.want, "AST %s mismatch for %s", tc.code, tc.sql)

			resF := runSingleRuleOnSQL(t, tc.code, tc.sql, store, nil, nil)
			assert.Len(t, resF, tc.want, "Resolved %s mismatch for %s", tc.code, tc.sql)

			for _, hCode := range hybridRules {
				hAST := runSingleRuleOnSQL(t, hCode, tc.sql, nil, nil, nil)
				hRes := runSingleRuleOnSQL(t, hCode, tc.sql, store, nil, nil)
				assert.LessOrEqual(t, len(hRes), len(hAST), "TierHybrid monotonicity violated for %s on %s", hCode, tc.sql)
			}
		})
	}
}

func TestBQP007AndBQP021Wave16AnalyticBoundaryRegressions(t *testing.T) {
	t.Parallel()

	store := setupM1R4TestStore(t)
	meta := &catalog.TableMeta{
		Ref:  catalog.TableRef{Project: "region-us", Dataset: "INFORMATION_SCHEMA", Table: "JOBS_BY_PROJECT"},
		Type: catalog.TableTypeTable,
		Schema: []catalog.ColumnMeta{
			{Name: "job_id", Type: "STRING", Mode: catalog.ModeNullable},
			{Name: "creation_time", Type: "TIMESTAMP", Mode: catalog.ModeNullable},
		},
	}
	meta.Normalize(meta.Ref)
	store.PutTable(meta)

	cases := []struct {
		name          string
		code          string
		sql           string
		want          int
		verifyAnalyze bool
	}{
		// reviewer_r16_1: ASTPipeSet & ASTPipeWhere direct analytic call boundaries (must emit 1)
		{
			name:          "bqp007_pipe_set_row_number_over_before_where",
			code:          "BQP007",
			sql:           "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> SET job_id = CAST(ROW_NUMBER() OVER () AS STRING) |> WHERE creation_time >= TIMESTAMP '2026-01-01';",
			want:          1,
			verifyAnalyze: true,
		},
		{
			name:          "bqp007_pipe_set_count_over_before_where",
			code:          "BQP007",
			sql:           "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> SET job_id = CAST(COUNT(*) OVER () AS STRING) |> WHERE creation_time >= TIMESTAMP '2026-01-01';",
			want:          1,
			verifyAnalyze: true,
		},
		{
			name: "bqp021_pipe_set_count_over_before_where",
			code: "BQP021",
			sql:  "FROM `proj.ds.events_*` |> SET id = COUNT(*) OVER () |> WHERE _TABLE_SUFFIX = '20260101';",
			want: 1,
		},
		{
			name:          "bqp007_pipe_if_branch_pipe_set_analytic_before_where",
			code:          "BQP007",
			sql:           "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> IF TRUE THEN (|> SET job_id = CAST(COUNT(*) OVER () AS STRING)) ELSE (|> WHERE creation_time >= TIMESTAMP '2026-01-01') |> WHERE creation_time >= TIMESTAMP '2026-01-01';",
			want:          1,
			verifyAnalyze: true,
		},
		{
			name:          "bqp007_pipe_where_analytic_before_pipe_where",
			code:          "BQP007",
			sql:           "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> WHERE ROW_NUMBER() OVER (ORDER BY job_id) = 1 |> WHERE creation_time >= TIMESTAMP '2026-01-01';",
			want:          1,
			verifyAnalyze: true,
		},
		{
			name: "bqp021_pipe_where_analytic_before_pipe_where",
			code: "BQP021",
			sql:  "FROM `proj.ds.events_*` |> WHERE ROW_NUMBER() OVER (ORDER BY id) = 1 |> WHERE _TABLE_SUFFIX = '20260101';",
			want: 1,
		},
		{
			name:          "bqp007_pipe_where_mixed_analytic_and_partition_predicate",
			code:          "BQP007",
			sql:           "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> WHERE COUNT(*) OVER () > 10 AND creation_time >= TIMESTAMP '2026-01-01';",
			want:          1,
			verifyAnalyze: true,
		},
		// reviewer_r16_2 / challenger_r16_2: ASTOrderBy & ASTPipeOrderBy direct analytic call boundaries (must emit 1)
		{
			name:          "bqp007_classic_select_order_by_analytic_before_pipe_where",
			code:          "BQP007",
			sql:           "SELECT job_id, creation_time FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT ORDER BY ROW_NUMBER() OVER (ORDER BY job_id) |> WHERE creation_time >= TIMESTAMP '2026-01-01';",
			want:          1,
			verifyAnalyze: true,
		},
		{
			name:          "bqp007_pipe_order_by_analytic_before_where",
			code:          "BQP007",
			sql:           "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> ORDER BY ROW_NUMBER() OVER (ORDER BY job_id) |> WHERE creation_time >= TIMESTAMP '2026-01-01';",
			want:          1,
			verifyAnalyze: true,
		},
		{
			name: "bqp021_classic_order_by_analytic_before_pipe_where",
			code: "BQP021",
			sql:  "SELECT id, _TABLE_SUFFIX FROM `proj.ds.events_*` ORDER BY ROW_NUMBER() OVER (ORDER BY id) |> WHERE _TABLE_SUFFIX = '20260101';",
			want: 1,
		},
		{
			name: "bqp021_pipe_order_by_analytic_before_where",
			code: "BQP021",
			sql:  "FROM `proj.ds.events_*` |> ORDER BY ROW_NUMBER() OVER (ORDER BY id) |> WHERE _TABLE_SUFFIX = '20260101';",
			want: 1,
		},
		{
			name:          "bqp007_classic_order_by_count_over_before_pipe_where",
			code:          "BQP007",
			sql:           "SELECT job_id, creation_time FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT ORDER BY COUNT(*) OVER () |> WHERE creation_time >= TIMESTAMP '2026-01-01';",
			want:          1,
			verifyAnalyze: true,
		},
		// Positive controls (must emit 0)
		{
			name:          "bqp007_positive_pipe_where_before_set_analytic",
			code:          "BQP007",
			sql:           "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> WHERE creation_time >= TIMESTAMP '2026-01-01' |> SET job_id = CAST(COUNT(*) OVER () AS STRING);",
			want:          0,
			verifyAnalyze: true,
		},
		{
			name:          "bqp007_positive_pipe_where_before_where_analytic",
			code:          "BQP007",
			sql:           "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> WHERE creation_time >= TIMESTAMP '2026-01-01' |> WHERE ROW_NUMBER() OVER (ORDER BY job_id) = 1;",
			want:          0,
			verifyAnalyze: true,
		},
		{
			name:          "bqp007_positive_pipe_set_scalar_subquery_analytic_before_where",
			code:          "BQP007",
			sql:           "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> SET job_id = (SELECT CAST(COUNT(*) OVER () AS STRING) FROM other_tbl LIMIT 1) |> WHERE creation_time >= TIMESTAMP '2026-01-01';",
			want:          0,
			verifyAnalyze: true,
		},
		{
			name:          "bqp007_positive_pipe_where_partition_and_scalar_subquery_analytic",
			code:          "BQP007",
			sql:           "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> WHERE creation_time >= TIMESTAMP '2026-01-01' AND (SELECT COUNT(*) OVER () FROM other_tbl LIMIT 1) > 0;",
			want:          0,
			verifyAnalyze: true,
		},
		{
			name:          "bqp007_positive_pipe_order_by_non_analytic_before_where",
			code:          "BQP007",
			sql:           "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> ORDER BY job_id |> WHERE creation_time >= TIMESTAMP '2026-01-01';",
			want:          0,
			verifyAnalyze: true,
		},
		{
			name:          "bqp007_positive_classic_order_by_non_analytic_before_pipe_where",
			code:          "BQP007",
			sql:           "SELECT job_id, creation_time FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT ORDER BY job_id |> WHERE creation_time >= TIMESTAMP '2026-01-01';",
			want:          0,
			verifyAnalyze: true,
		},
		{
			name:          "bqp007_positive_pipe_order_by_scalar_subquery_analytic_before_where",
			code:          "BQP007",
			sql:           "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> ORDER BY (SELECT COUNT(*) OVER () FROM other_tbl LIMIT 1) |> WHERE creation_time >= TIMESTAMP '2026-01-01';",
			want:          0,
			verifyAnalyze: true,
		},
	}

	hybridRules := []string{"BQP004", "BQP006", "BQC001", "BQC003", "BQM002"}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if tc.verifyAnalyze {
				assertAnalyzesCleanly(t, store, tc.sql)
			}

			astF := runSingleRuleOnSQL(t, tc.code, tc.sql, nil, nil, nil)
			assert.Len(t, astF, tc.want, "AST %s mismatch for %s", tc.code, tc.sql)

			resF := runSingleRuleOnSQL(t, tc.code, tc.sql, store, nil, nil)
			assert.Len(t, resF, tc.want, "Resolved %s mismatch for %s", tc.code, tc.sql)

			for _, hCode := range hybridRules {
				hAST := runSingleRuleOnSQL(t, hCode, tc.sql, nil, nil, nil)
				hRes := runSingleRuleOnSQL(t, hCode, tc.sql, store, nil, nil)
				assert.LessOrEqual(t, len(hRes), len(hAST), "TierHybrid monotonicity violated for %s on %s", hCode, tc.sql)
			}
		})
	}
}

func TestBQM002InnerStructShadowingRegressions(t *testing.T) {
	t.Parallel()

	store := setupM1R4TestStore(t)

	cases := []struct {
		name          string
		sql           string
		wantAST       int
		wantRes       int
		verifyAnalyze bool
	}{
		// challenger_r16_2 Bug #2 reproducers (inner STRUCT column d shadows outer feedback AS d -> 0)
		{
			name:          "pipe_extend_struct_d_in_subquery_shadows_outer_d",
			sql:           "SELECT (FROM (SELECT 'a' AS txt) |> EXTEND STRUCT('b' AS x) AS d |> SELECT AI.GENERATE(d.x).result) FROM feedback AS d;",
			wantAST:       0,
			wantRes:       0,
			verifyAnalyze: true,
		},
		{
			name:          "pipe_select_struct_d_in_subquery_shadows_outer_d",
			sql:           "SELECT (FROM (SELECT 'a' AS txt) |> SELECT STRUCT('b' AS x) AS d |> SELECT AI.GENERATE(d.x).result) FROM feedback AS d;",
			wantAST:       0,
			wantRes:       0,
			verifyAnalyze: true,
		},
		{
			name:          "classic_select_struct_d_in_subquery_shadows_outer_d",
			sql:           "SELECT (SELECT AI.GENERATE(d.x).result FROM (SELECT STRUCT('b' AS x) AS d)) FROM feedback AS d;",
			wantAST:       0,
			wantRes:       0,
			verifyAnalyze: true,
		},
		{
			name:          "pipe_extend_struct_d_with_matching_outer_field_txt_shadows_outer_d",
			sql:           "SELECT (FROM (SELECT 'a' AS txt) |> EXTEND STRUCT('b' AS txt) AS d |> SELECT AI.GENERATE(d.txt).result) FROM feedback AS d;",
			wantAST:       0,
			wantRes:       0,
			verifyAnalyze: true,
		},
		{
			name:          "classic_select_struct_d_with_matching_outer_field_txt_shadows_outer_d",
			sql:           "SELECT (SELECT AI.GENERATE(d.txt).result FROM (SELECT STRUCT('b' AS txt) AS d)) FROM feedback AS d;",
			wantAST:       0,
			wantRes:       0,
			verifyAnalyze: true,
		},
		{
			name:          "cte_struct_d_in_subquery_shadows_outer_d",
			sql:           "WITH c AS (SELECT STRUCT('b' AS x) AS d) SELECT (SELECT AI.GENERATE(d.x).result FROM c) FROM feedback AS d;",
			wantAST:       0,
			wantRes:       0,
			verifyAnalyze: true,
		},
		// Positive controls (must still flag 1)
		{
			name:          "positive_pipe_select_1_drops_struct_and_correlates_to_outer_d",
			sql:           "SELECT (FROM (SELECT 'a' AS txt) |> SELECT 1 AS one |> SELECT AI.GENERATE(d.txt).result) FROM feedback AS d;",
			wantAST:       1,
			wantRes:       1,
			verifyAnalyze: true,
		},
		{
			name:          "positive_pipe_drop_struct_d_correlates_to_outer_d",
			sql:           "SELECT (FROM (SELECT 'a' AS txt) |> EXTEND STRUCT('b' AS x) AS d |> DROP d |> SELECT AI.GENERATE(d.txt).result) FROM feedback AS d;",
			wantAST:       1,
			wantRes:       1,
			verifyAnalyze: true,
		},
		{
			name:          "positive_opaque_filtered_inner_table_correlates_to_outer_d",
			sql:           "SELECT (SELECT AI.GENERATE(d.txt).result FROM other_tbl WHERE other_tbl.id > 0) FROM feedback AS d;",
			wantAST:       1,
			wantRes:       1,
			verifyAnalyze: true,
		},
	}

	hybridRules := []string{"BQP004", "BQP006", "BQC001", "BQC003", "BQM002"}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if tc.verifyAnalyze {
				assertAnalyzesCleanly(t, store, tc.sql)
			}

			astF := runSingleRuleOnSQL(t, "BQM002", tc.sql, nil, nil, nil)
			assert.Len(t, astF, tc.wantAST, "AST BQM002 mismatch for %s", tc.sql)

			resF := runSingleRuleOnSQL(t, "BQM002", tc.sql, store, nil, nil)
			assert.Len(t, resF, tc.wantRes, "Resolved BQM002 mismatch for %s", tc.sql)

			for _, hCode := range hybridRules {
				hAST := runSingleRuleOnSQL(t, hCode, tc.sql, nil, nil, nil)
				hRes := runSingleRuleOnSQL(t, hCode, tc.sql, store, nil, nil)
				assert.LessOrEqual(t, len(hRes), len(hAST), "TierHybrid monotonicity violated for %s on %s", hCode, tc.sql)
			}
		})
	}
}

func TestBQM002Wave17StrictExplicitScopingRegressions(t *testing.T) {
	t.Parallel()

	store := setupM1R4TestStore(t)
	addTbl := func(name string, cols []catalog.ColumnMeta) {
		meta := &catalog.TableMeta{
			Ref:    catalog.TableRef{Project: "proj", Dataset: "ds", Table: name},
			Type:   catalog.TableTypeTable,
			Schema: cols,
		}
		meta.Normalize(meta.Ref)
		store.PutTable(meta)
	}
	structDCol := catalog.ColumnMeta{
		Name: "d",
		Type: "STRUCT",
		Mode: catalog.ModeNullable,
		Fields: []catalog.ColumnMeta{
			{Name: "x", Type: "STRING", Mode: catalog.ModeNullable},
		},
	}
	addTbl("struct_tbl", []catalog.ColumnMeta{
		{Name: "id", Type: "INT64", Mode: catalog.ModeNullable},
		{Name: "txt", Type: "STRING", Mode: catalog.ModeNullable},
		structDCol,
	})
	addTbl("t_with_d", []catalog.ColumnMeta{
		{Name: "id", Type: "INT64", Mode: catalog.ModeNullable},
		{Name: "other", Type: "STRING", Mode: catalog.ModeNullable},
		structDCol,
	})

	cases := []struct {
		name          string
		sql           string
		wantAST       int
		wantRes       int
		verifyAnalyze bool
	}{
		// reviewer_r17_2 Finding 1: 6 range-variable alias leaks through SELECT * / |> SELECT * -> must emit 1
		{
			name:          "edge_pipe_as_d_then_pipe_select_star_correlates",
			sql:           "SELECT (FROM (SELECT 'a' AS y) |> AS d |> SELECT * |> SELECT AI.GENERATE(d.txt).result) FROM feedback AS d;",
			wantAST:       1,
			wantRes:       1,
			verifyAnalyze: true,
		},
		{
			name:          "edge_derived_as_d_select_star_correlates",
			sql:           "SELECT (SELECT AI.GENERATE(d.txt).result FROM (SELECT * FROM (SELECT 'a' AS y) AS d)) FROM feedback AS d;",
			wantAST:       1,
			wantRes:       1,
			verifyAnalyze: true,
		},
		{
			name:          "edge_cte_filtered_other_as_d_select_star_correlates",
			sql:           "WITH c AS (SELECT * FROM other_tbl AS d WHERE d.id > 0) SELECT (SELECT AI.GENERATE(d.txt).result FROM c) FROM feedback AS d;",
			wantAST:       1,
			wantRes:       1,
			verifyAnalyze: true,
		},
		{
			name:          "edge_pipe_filtered_other_as_d_select_star_correlates",
			sql:           "SELECT (FROM other_tbl AS d |> WHERE d.id > 0 |> SELECT * |> SELECT AI.GENERATE(d.txt).result) FROM feedback AS d;",
			wantAST:       1,
			wantRes:       1,
			verifyAnalyze: true,
		},
		{
			name:          "edge_unnest_struct_select_star_correlates",
			sql:           "SELECT (SELECT AI.GENERATE(d.txt).result FROM (SELECT * FROM UNNEST([STRUCT('b' AS y)]) AS d)) FROM feedback AS d;",
			wantAST:       1,
			wantRes:       1,
			verifyAnalyze: true,
		},
		{
			name:          "pipe_join_as_d_then_pipe_select_star_correlates",
			sql:           "SELECT (FROM (SELECT 'a' AS y) |> JOIN (SELECT 'b' AS z) AS d ON TRUE |> SELECT * |> SELECT AI.GENERATE(d.txt).result) FROM feedback AS d;",
			wantAST:       1,
			wantRes:       1,
			verifyAnalyze: true,
		},
		// Finding 1 unqualified & UNNEST/pipe edge cases & positive controls
		{
			name:          "unqualified_d_after_pipe_as_and_select_star_correlates",
			sql:           "SELECT (FROM (SELECT 'a' AS y) |> AS d |> SELECT * |> SELECT AI.GENERATE(TO_JSON_STRING(d)).result) FROM feedback AS d;",
			wantAST:       1,
			wantRes:       1,
			verifyAnalyze: true,
		},
		{
			name:          "unqualified_d_after_derived_select_star_correlates",
			sql:           "SELECT (SELECT AI.GENERATE(TO_JSON_STRING(d)).result FROM (SELECT * FROM (SELECT 'a' AS y) AS d)) FROM feedback AS d;",
			wantAST:       1,
			wantRes:       1,
			verifyAnalyze: true,
		},
		{
			name:          "unqualified_d_direct_from_subquery_alias_shadows_outer_d",
			sql:           "SELECT (SELECT AI.GENERATE(TO_JSON_STRING(d)).result FROM (SELECT 'a' AS y) AS d) FROM feedback AS d;",
			wantAST:       0,
			wantRes:       0,
			verifyAnalyze: true,
		},
		{
			name:          "scalar_unnest_pipe_as_d_select_star_exposes_column_d",
			sql:           "SELECT (FROM UNNEST(['a', 'b']) |> AS d |> SELECT * |> SELECT AI.GENERATE(d).result) FROM feedback AS d;",
			wantAST:       0,
			wantRes:       0,
			verifyAnalyze: true,
		},
		{
			name:          "unnest_struct_field_d_through_select_star_shadows_outer_d",
			sql:           "SELECT (SELECT AI.GENERATE(d.x).result FROM (SELECT * FROM UNNEST([STRUCT(STRUCT('b' AS x) AS d)]) AS u)) FROM feedback AS d;",
			wantAST:       0,
			wantRes:       0,
			verifyAnalyze: true,
		},
		{
			name:          "pipe_as_d_then_drop_d_correlates_to_outer_d",
			sql:           "SELECT (FROM (SELECT 'a' AS txt, 1 AS d) |> AS d |> DROP d |> SELECT AI.GENERATE(d.txt).result) FROM feedback AS d;",
			wantAST:       1,
			wantRes:       1,
			verifyAnalyze: true,
		},
		// reviewer_r17_2 Finding 2: 3 missing explicit column bindings under strictExplicit -> must emit 0
		{
			name:          "filtered_pipe_set_id_struct_from_opaque_tbl",
			sql:           "SELECT (FROM other_tbl |> WHERE id > 0 |> SET id = STRUCT('b' AS x) |> SELECT AI.GENERATE(id.x).result) FROM feedback AS id;",
			wantAST:       0,
			wantRes:       0,
			verifyAnalyze: true,
		},
		{
			name:          "filtered_select_star_replace_id_struct_from_opaque_tbl",
			sql:           "SELECT (SELECT AI.GENERATE(id.x).result FROM (SELECT * REPLACE (STRUCT('b' AS x) AS id) FROM other_tbl WHERE id > 0)) FROM feedback AS id;",
			wantAST:       0,
			wantRes:       0,
			verifyAnalyze: true,
		},
		{
			name:          "filtered_join_using_d_with_t_with_d",
			sql:           "SELECT (SELECT AI.GENERATE(d.x).result FROM t_with_d AS a JOIN t_with_d AS b USING (d) WHERE a.id > 0 AND b.id > 0) FROM feedback AS d;",
			wantAST:       0,
			wantRes:       0,
			verifyAnalyze: true,
		},
		// challenger_r17_2 Findings 1-4: 8 missing explicit column bindings under strictExplicit -> must emit 0
		{
			name:          "pipe_set_struct_d_on_filtered_base_table",
			sql:           "SELECT (FROM struct_tbl |> WHERE id > 0 |> SET d = STRUCT('b' AS x) |> SELECT AI.GENERATE(d.x).result) FROM feedback AS d;",
			wantAST:       0,
			wantRes:       0,
			verifyAnalyze: true,
		},
		{
			name:          "pipe_select_star_replace_struct_d_on_filtered_base_table",
			sql:           "SELECT (FROM struct_tbl |> WHERE id > 0 |> SELECT * REPLACE(STRUCT('c' AS x) AS d) |> SELECT AI.GENERATE(d.x).result) FROM feedback AS d;",
			wantAST:       0,
			wantRes:       0,
			verifyAnalyze: true,
		},
		{
			name:          "classic_select_star_replace_struct_d_on_filtered_base_table",
			sql:           "SELECT (SELECT AI.GENERATE(d.x).result FROM (SELECT * REPLACE(STRUCT('c' AS x) AS d) FROM struct_tbl WHERE id > 0)) FROM feedback AS d;",
			wantAST:       0,
			wantRes:       0,
			verifyAnalyze: true,
		},
		{
			name:          "classic_dot_star_replace_struct_d_on_filtered_base_table",
			sql:           "SELECT (SELECT AI.GENERATE(d.x).result FROM (SELECT s.* REPLACE(STRUCT('c' AS x) AS d) FROM struct_tbl AS s WHERE s.id > 0)) FROM feedback AS d;",
			wantAST:       0,
			wantRes:       0,
			verifyAnalyze: true,
		},
		{
			name:          "pipe_pivot_produces_struct_d",
			sql:           "SELECT (FROM (SELECT 'a' AS k, STRUCT('b' AS x) AS s) |> PIVOT(ANY_VALUE(s) FOR k IN ('a' AS d)) |> SELECT AI.GENERATE(d.x).result) FROM feedback AS d;",
			wantAST:       0,
			wantRes:       0,
			verifyAnalyze: true,
		},
		{
			name:          "pipe_unpivot_produces_struct_d",
			sql:           "SELECT (FROM (SELECT STRUCT('b' AS x) AS s1, STRUCT('c' AS x) AS s2) |> UNPIVOT(d FOR k IN (s1, s2)) |> SELECT AI.GENERATE(d.x).result) FROM feedback AS d;",
			wantAST:       0,
			wantRes:       0,
			verifyAnalyze: true,
		},
		{
			name:          "classic_pivot_produces_struct_d",
			sql:           "SELECT (SELECT AI.GENERATE(d.x).result FROM (SELECT 'a' AS k, STRUCT('b' AS x) AS s) PIVOT(ANY_VALUE(s) FOR k IN ('a' AS d))) FROM feedback AS d;",
			wantAST:       0,
			wantRes:       0,
			verifyAnalyze: true,
		},
		{
			name:          "classic_unpivot_produces_struct_d",
			sql:           "SELECT (SELECT AI.GENERATE(d.x).result FROM (SELECT STRUCT('b' AS x) AS s1, STRUCT('c' AS x) AS s2) UNPIVOT(d FOR k IN (s1, s2))) FROM feedback AS d;",
			wantAST:       0,
			wantRes:       0,
			verifyAnalyze: true,
		},
		// Additional positive controls and edge cases for SET / REPLACE / USING / PIVOT / UNPIVOT / MATCH_RECOGNIZE
		{
			name:          "positive_pipe_pivot_other_correlates_to_outer_d",
			sql:           "SELECT (FROM (SELECT 'a' AS k, STRUCT('b' AS x) AS s) |> PIVOT(ANY_VALUE(s) FOR k IN ('a' AS other)) |> SELECT AI.GENERATE(d.txt).result) FROM feedback AS d;",
			wantAST:       1,
			wantRes:       1,
			verifyAnalyze: true,
		},
		{
			name:          "positive_pipe_unpivot_other_correlates_to_outer_d",
			sql:           "SELECT (FROM (SELECT STRUCT('b' AS x) AS s1, STRUCT('c' AS x) AS s2) |> UNPIVOT(val FOR k IN (s1, s2)) |> SELECT AI.GENERATE(d.txt).result) FROM feedback AS d;",
			wantAST:       1,
			wantRes:       1,
			verifyAnalyze: true,
		},
		{
			name:          "positive_classic_pivot_other_correlates_to_outer_d",
			sql:           "SELECT (SELECT AI.GENERATE(d.txt).result FROM (SELECT 'a' AS k, STRUCT('b' AS x) AS s) PIVOT(ANY_VALUE(s) FOR k IN ('a' AS other))) FROM feedback AS d;",
			wantAST:       1,
			wantRes:       1,
			verifyAnalyze: true,
		},
		{
			name:          "positive_classic_unpivot_other_correlates_to_outer_d",
			sql:           "SELECT (SELECT AI.GENERATE(d.txt).result FROM (SELECT STRUCT('b' AS x) AS s1, STRUCT('c' AS x) AS s2) UNPIVOT(val FOR k IN (s1, s2))) FROM feedback AS d;",
			wantAST:       1,
			wantRes:       1,
			verifyAnalyze: true,
		},
		{
			name:          "positive_pipe_set_other_from_opaque_tbl_correlates_to_outer_d",
			sql:           "SELECT (FROM other_tbl |> WHERE id > 0 |> SET x = 9 |> SELECT AI.GENERATE(d.txt).result) FROM feedback AS d;",
			wantAST:       1,
			wantRes:       1,
			verifyAnalyze: true,
		},
		{
			name:          "positive_select_star_replace_other_from_opaque_tbl_correlates_to_outer_d",
			sql:           "SELECT (SELECT AI.GENERATE(d.txt).result FROM (SELECT * REPLACE(9 AS x) FROM other_tbl WHERE id > 0)) FROM feedback AS d;",
			wantAST:       1,
			wantRes:       1,
			verifyAnalyze: true,
		},
		{
			name:          "positive_join_using_other_correlates_to_outer_d",
			sql:           "SELECT (SELECT AI.GENERATE(d.txt).result FROM other_tbl AS a JOIN other_tbl AS b USING (x) WHERE a.id > 0 AND b.id > 0) FROM feedback AS d;",
			wantAST:       1,
			wantRes:       1,
			verifyAnalyze: true,
		},
		{
			name:          "positive_earlier_join_on_cannot_see_later_join_using_d",
			sql:           "SELECT (SELECT 1 FROM other_tbl AS a JOIN other_tbl AS b ON AI.GENERATE_BOOL(d.txt).result JOIN (t_with_d AS c JOIN t_with_d AS e USING (d)) ON a.id = c.id WHERE a.id > 0 AND b.id > 0 AND c.id > 0 AND e.id > 0) FROM feedback AS d;",
			wantAST:       1,
			wantRes:       1,
			verifyAnalyze: true,
		},
		{
			name:          "pipe_join_using_d_shadows_outer_d",
			sql:           "SELECT (FROM t_with_d AS a |> WHERE a.id > 0 |> JOIN (SELECT id, d FROM t_with_d WHERE id > 0) AS b USING (d) |> SELECT AI.GENERATE(d.x).result) FROM feedback AS d;",
			wantAST:       0,
			wantRes:       0,
			verifyAnalyze: true,
		},
		{
			name:          "pipe_pivot_implicit_string_literal_d_shadows_outer_d",
			sql:           "SELECT (FROM (SELECT 'd' AS k, STRUCT('b' AS x) AS s) |> PIVOT(ANY_VALUE(s) FOR k IN ('d')) |> SELECT AI.GENERATE(d.x).result) FROM feedback AS d;",
			wantAST:       0,
			wantRes:       0,
			verifyAnalyze: true,
		},
		{
			name:          "pipe_pivot_passthrough_grouping_col_d_shadows_outer_d",
			sql:           "SELECT (FROM (SELECT 'b' AS d, 'a' AS k, 1 AS v) |> PIVOT(SUM(v) FOR k IN ('a' AS a_cnt)) |> SELECT AI.GENERATE(d).result) FROM feedback AS d;",
			wantAST:       0,
			wantRes:       0,
			verifyAnalyze: true,
		},
		{
			name:          "pipe_unpivot_passthrough_non_in_col_d_shadows_outer_d",
			sql:           "SELECT (FROM (SELECT STRUCT('b' AS x) AS d, 1 AS s1, 2 AS s2) |> UNPIVOT(val FOR k IN (s1, s2)) |> SELECT AI.GENERATE(d.x).result) FROM feedback AS d;",
			wantAST:       0,
			wantRes:       0,
			verifyAnalyze: true,
		},
		{
			name:          "pipe_match_recognize_measures_d_shadows_outer_d",
			sql:           "SELECT (FROM (SELECT 1 AS k, STRUCT('b' AS x) AS s) |> MATCH_RECOGNIZE (ORDER BY k MEASURES ANY_VALUE(s) AS d PATTERN (A+) DEFINE A AS k > 0) |> SELECT AI.GENERATE(d.x).result) FROM feedback AS d;",
			wantAST:       0,
			wantRes:       0,
			verifyAnalyze: true,
		},
		{
			name:          "positive_pipe_match_recognize_measures_other_correlates_to_outer_d",
			sql:           "SELECT (FROM (SELECT 1 AS k, STRUCT('b' AS x) AS s) |> MATCH_RECOGNIZE (ORDER BY k MEASURES ANY_VALUE(s) AS other PATTERN (A+) DEFINE A AS k > 0) |> SELECT AI.GENERATE(d.txt).result) FROM feedback AS d;",
			wantAST:       1,
			wantRes:       1,
			verifyAnalyze: true,
		},
	}

	hybridRules := []string{"BQP004", "BQP006", "BQC001", "BQC003", "BQM002"}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if tc.verifyAnalyze {
				assertAnalyzesCleanly(t, store, tc.sql)
			}

			astF := runSingleRuleOnSQL(t, "BQM002", tc.sql, nil, nil, nil)
			assert.Len(t, astF, tc.wantAST, "AST BQM002 mismatch for %s", tc.sql)

			resF := runSingleRuleOnSQL(t, "BQM002", tc.sql, store, nil, nil)
			assert.Len(t, resF, tc.wantRes, "Resolved BQM002 mismatch for %s", tc.sql)

			for _, hCode := range hybridRules {
				hAST := runSingleRuleOnSQL(t, hCode, tc.sql, nil, nil, nil)
				hRes := runSingleRuleOnSQL(t, hCode, tc.sql, store, nil, nil)
				assert.LessOrEqual(t, len(hRes), len(hAST), "TierHybrid monotonicity violated for %s on %s", hCode, tc.sql)
			}
		})
	}
}

func TestM1BQP006AndBQM002DMLWhereRegressions(t *testing.T) {
	t.Parallel()

	store := setupM1R4TestStore(t)

	t.Run("BQP006 DML WHERE and MERGE ON/WHEN", func(t *testing.T) {
		t.Parallel()

		cases := []struct {
			name    string
			sql     string
			wantAST int
			wantRes int
		}{
			{
				name:    "truncate_where_non_sargable",
				sql:     "TRUNCATE TABLE proj.ds.opt_orders WHERE UNIX_SECONDS(order_ts) > 1700000000;",
				wantAST: 1,
				wantRes: 0,
			},
			{
				name:    "delete_where_non_sargable",
				sql:     "DELETE FROM proj.ds.opt_orders WHERE UNIX_SECONDS(order_ts) > 1700000000;",
				wantAST: 1,
				wantRes: 0,
			},
			{
				name:    "delete_alias_where_non_sargable",
				sql:     "DELETE FROM proj.ds.opt_orders AS o WHERE UNIX_SECONDS(o.order_ts) > 1700000000;",
				wantAST: 1,
				wantRes: 0,
			},
			{
				name:    "update_where_non_sargable",
				sql:     "UPDATE proj.ds.opt_orders SET status = 'X' WHERE UNIX_SECONDS(order_ts) > 1700000000;",
				wantAST: 1,
				wantRes: 0,
			},
			{
				name:    "update_from_where_non_sargable",
				sql:     "UPDATE proj.ds.opt_orders AS o SET status = s.txt FROM other_tbl AS s WHERE o.order_id = s.id AND UNIX_SECONDS(o.order_ts) > 1700000000;",
				wantAST: 1,
				// The analyzer resolves UPDATE ... FROM (FeatureDmlUpdateWithJoin), so the
				// resolved tier agrees with the plain UPDATE case above.
				wantRes: 0,
			},
			{
				name:    "merge_on_non_sargable",
				sql:     "MERGE INTO proj.ds.opt_orders AS t USING other_tbl AS s ON UNIX_SECONDS(t.order_ts) > 1700000000 AND t.order_id = s.id WHEN MATCHED THEN UPDATE SET status = s.txt;",
				wantAST: 1,
				wantRes: 0,
			},
			{
				name:    "merge_when_not_matched_by_source_non_sargable",
				sql:     "MERGE INTO proj.ds.opt_orders AS t USING other_tbl AS s ON t.order_id = s.id WHEN NOT MATCHED BY SOURCE AND UNIX_SECONDS(t.order_ts) > 1700000000 THEN DELETE;",
				wantAST: 1,
				wantRes: 0,
			},
			{
				name:    "begin_end_resolved_select_and_unresolved_truncate_where",
				sql:     "BEGIN SELECT order_id FROM opt_orders WHERE order_ts >= TIMESTAMP '2026-03-01'; TRUNCATE TABLE missing_tbl WHERE UNIX_SECONDS(order_ts) > 1700000000; END;",
				wantAST: 1,
				wantRes: 1,
			},
			{
				name:    "truncate_where_sargable_date",
				sql:     "TRUNCATE TABLE proj.ds.opt_orders WHERE DATE(order_ts) = DATE '2026-03-01';",
				wantAST: 0,
				wantRes: 0,
			},
			{
				name:    "delete_where_sargable_date",
				sql:     "DELETE FROM proj.ds.opt_orders WHERE DATE(order_ts) = DATE '2026-03-01';",
				wantAST: 0,
				wantRes: 0,
			},
			{
				name:    "delete_where_sargable_with_then_return_non_sargable_expr",
				sql:     "DELETE FROM proj.ds.opt_orders AS o WHERE DATE(o.order_ts) = DATE '2026-03-01' THEN RETURN CASE WHEN UNIX_SECONDS(o.order_ts) > 0 THEN 1 ELSE 0 END;",
				wantAST: 0,
				wantRes: 0,
			},
			{
				name:    "update_set_rhs_non_sargable_with_sargable_where",
				sql:     "UPDATE proj.ds.opt_orders SET status = CASE WHEN UNIX_SECONDS(order_ts) > 1700000000 THEN 'A' ELSE 'B' END WHERE DATE(order_ts) = DATE '2026-03-01';",
				wantAST: 0,
				wantRes: 0,
			},
			{
				name:    "update_where_true_clean",
				sql:     "UPDATE proj.ds.opt_orders SET status = 'X' WHERE TRUE;",
				wantAST: 0,
				wantRes: 0,
			},
			{
				name:    "merge_on_sargable_update_set_rhs_non_sargable_expr",
				sql:     "MERGE INTO proj.ds.opt_orders AS t USING other_tbl AS s ON DATE(t.order_ts) = DATE '2026-03-01' AND t.order_id = s.id WHEN MATCHED THEN UPDATE SET status = CASE WHEN UNIX_SECONDS(t.order_ts) > 0 THEN 'A' ELSE 'B' END;",
				wantAST: 0,
				wantRes: 0,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				astF := runSingleRuleOnSQL(t, "BQP006", tc.sql, nil, nil, nil)
				assert.Len(t, astF, tc.wantAST, "AST BQP006 mismatch for %s", tc.sql)

				resF := runSingleRuleOnSQL(t, "BQP006", tc.sql, store, nil, nil)
				assert.Len(t, resF, tc.wantRes, "Resolved BQP006 mismatch for %s", tc.sql)
				assert.LessOrEqual(t, len(resF), len(astF), "TierHybrid monotonicity violated for %s", tc.sql)
			})
		}
	})

	t.Run("BQM002 DML WHERE, UPDATE SET, and MERGE", func(t *testing.T) {
		t.Parallel()

		temps := map[string]struct{}{"tmp_orders": {}}
		cases := []struct {
			name        string
			sql         string
			scriptTemps map[string]struct{}
			wantAST     int
			wantRes     int
		}{
			{
				name:    "truncate_where_unbounded_ai",
				sql:     "TRUNCATE TABLE proj.ds.opt_orders WHERE AI.GENERATE_BOOL(status).result;",
				wantAST: 1,
				wantRes: 1,
			},
			{
				name:    "delete_where_unbounded_ai",
				sql:     "DELETE FROM proj.ds.opt_orders WHERE AI.GENERATE_BOOL(status).result;",
				wantAST: 1,
				wantRes: 1,
			},
			{
				name:    "update_where_unbounded_ai",
				sql:     "UPDATE proj.ds.opt_orders SET status = 'X' WHERE AI.GENERATE_BOOL(status).result;",
				wantAST: 1,
				wantRes: 1,
			},
			{
				name:    "update_set_and_where_unbounded_ai",
				sql:     "UPDATE proj.ds.opt_orders SET status = AI.GENERATE(status).result WHERE AI.GENERATE_BOOL(status).result;",
				wantAST: 2,
				wantRes: 2,
			},
			{
				name:    "delete_where_correlated_subquery_unbounded_ai",
				sql:     "DELETE FROM proj.ds.opt_orders WHERE order_id IN (SELECT AI.GENERATE_INT(opt_orders.status).result);",
				wantAST: 1,
				wantRes: 1,
			},
			{
				name:    "merge_on_unbounded_ai",
				sql:     "MERGE INTO proj.ds.opt_orders AS t USING other_tbl AS s ON AI.GENERATE_BOOL(t.status).result WHEN MATCHED THEN DELETE;",
				wantAST: 1,
				wantRes: 1,
			},
			{
				name:    "merge_when_not_matched_by_source_unbounded_ai",
				sql:     "MERGE INTO proj.ds.opt_orders AS t USING other_tbl AS s ON t.order_id = s.id WHEN NOT MATCHED BY SOURCE AND AI.GENERATE_BOOL(t.status).result THEN DELETE;",
				wantAST: 1,
				wantRes: 1,
			},
			{
				name:    "merge_when_not_matched_insert_ai_unfiltered_source",
				sql:     "MERGE INTO proj.ds.opt_orders AS t USING other_tbl AS s ON t.order_id = s.id WHEN NOT MATCHED THEN INSERT (order_id, status) VALUES (s.id, AI.GENERATE(s.txt).result);",
				wantAST: 1,
				wantRes: 1,
			},
			{
				name:    "merge_when_not_matched_by_target_and_ai_unfiltered_source",
				sql:     "MERGE INTO proj.ds.opt_orders AS t USING other_tbl AS s ON t.order_id = s.id WHEN NOT MATCHED BY TARGET AND AI.GENERATE_BOOL(s.txt).result THEN INSERT (order_id, status) VALUES (s.id, s.txt);",
				wantAST: 1,
				wantRes: 1,
			},
			{
				name:        "merge_when_not_matched_temp_target_unfiltered_source_ai",
				sql:         "MERGE INTO tmp_orders AS t USING other_tbl AS s ON t.order_id = s.id WHEN NOT MATCHED THEN INSERT (order_id, status) VALUES (s.id, AI.GENERATE(s.txt).result);",
				scriptTemps: temps,
				wantAST:     1,
				wantRes:     1,
			},
			{
				name:    "truncate_where_bounded_non_ai_and_ai",
				sql:     "TRUNCATE TABLE proj.ds.opt_orders WHERE status = 'A' AND AI.GENERATE_BOOL(status).result;",
				wantAST: 0,
				wantRes: 0,
			},
			{
				name:    "delete_where_bounded_non_ai_and_ai",
				sql:     "DELETE FROM proj.ds.opt_orders WHERE status = 'A' AND AI.GENERATE_BOOL(status).result;",
				wantAST: 0,
				wantRes: 0,
			},
			{
				name:    "update_where_bounded_non_ai_and_ai",
				sql:     "UPDATE proj.ds.opt_orders SET status = 'X' WHERE status = 'A' AND AI.GENERATE_BOOL(status).result;",
				wantAST: 0,
				wantRes: 0,
			},
			{
				name:    "update_set_ai_with_bounded_where",
				sql:     "UPDATE proj.ds.opt_orders SET status = AI.GENERATE(status).result WHERE order_id > 0;",
				wantAST: 0,
				wantRes: 0,
			},
			{
				name:    "delete_where_bounded_with_correlated_ai_subquery",
				sql:     "DELETE FROM proj.ds.opt_orders WHERE order_id > 0 AND order_id IN (SELECT AI.GENERATE_INT(opt_orders.status).result);",
				wantAST: 0,
				wantRes: 0,
			},
			{
				name:    "merge_matched_update_set_ai_with_on_join_bound",
				sql:     "MERGE INTO proj.ds.opt_orders AS t USING other_tbl AS s ON t.order_id = s.id WHEN MATCHED THEN UPDATE SET status = AI.GENERATE(t.status).result;",
				wantAST: 0,
				wantRes: 0,
			},
			{
				name:    "merge_when_not_matched_by_source_bounded_guard",
				sql:     "MERGE INTO proj.ds.opt_orders AS t USING other_tbl AS s ON t.order_id = s.id WHEN NOT MATCHED BY SOURCE AND t.status = 'A' AND AI.GENERATE_BOOL(t.status).result THEN DELETE;",
				wantAST: 0,
				wantRes: 0,
			},
			{
				name:    "merge_when_not_matched_bounded_subquery_source_ai",
				sql:     "MERGE INTO proj.ds.opt_orders AS t USING (SELECT id, txt FROM other_tbl WHERE id > 0) AS s ON t.order_id = s.id WHEN NOT MATCHED THEN INSERT (order_id, status) VALUES (s.id, AI.GENERATE(s.txt).result);",
				wantAST: 0,
				wantRes: 0,
			},
			{
				name:    "merge_when_not_matched_by_target_bounded_guard_and_ai",
				sql:     "MERGE INTO proj.ds.opt_orders AS t USING other_tbl AS s ON t.order_id = s.id WHEN NOT MATCHED BY TARGET AND s.id > 0 AND AI.GENERATE_BOOL(s.txt).result THEN INSERT (order_id, status) VALUES (s.id, s.txt);",
				wantAST: 0,
				wantRes: 0,
			},
			{
				name:    "merge_when_not_matched_bounded_guard_insert_ai",
				sql:     "MERGE INTO proj.ds.opt_orders AS t USING other_tbl AS s ON t.order_id = s.id WHEN NOT MATCHED AND s.id > 0 THEN INSERT (order_id, status) VALUES (s.id, AI.GENERATE(s.txt).result);",
				wantAST: 0,
				wantRes: 0,
			},
			{
				name:        "merge_when_not_matched_temp_source_ai",
				sql:         "MERGE INTO proj.ds.opt_orders AS t USING tmp_orders AS s ON t.order_id = s.order_id WHEN NOT MATCHED THEN INSERT (order_id, status) VALUES (s.order_id, AI.GENERATE(s.status).result);",
				scriptTemps: temps,
				wantAST:     0,
				wantRes:     0,
			},
			{
				name:        "delete_temp_table_exempt",
				sql:         "DELETE FROM tmp_orders WHERE AI.GENERATE_BOOL(status).result;",
				scriptTemps: temps,
				wantAST:     0,
				wantRes:     0,
			},
			{
				name:        "update_temp_table_exempt",
				sql:         "UPDATE tmp_orders SET status = AI.GENERATE(status).result WHERE AI.GENERATE_BOOL(status).result;",
				scriptTemps: temps,
				wantAST:     0,
				wantRes:     0,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				astF := runSingleRuleOnSQL(t, "BQM002", tc.sql, nil, nil, tc.scriptTemps)
				assert.Len(t, astF, tc.wantAST, "AST BQM002 mismatch for %s", tc.sql)

				resF := runSingleRuleOnSQL(t, "BQM002", tc.sql, store, nil, tc.scriptTemps)
				assert.Len(t, resF, tc.wantRes, "Resolved BQM002 mismatch for %s", tc.sql)
				assert.LessOrEqual(t, len(resF), len(astF), "TierHybrid monotonicity violated for %s", tc.sql)
			})
		}
	})
}
