package linter_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/linter"
)

func TestM1BQRegistryCountAndBQP006ResolutionMode(t *testing.T) {
	t.Parallel()

	all := linter.Rules()
	impl := 0
	for _, m := range all {
		if m.Implemented {
			impl++
		}
	}

	assert.GreaterOrEqual(t, impl, 36, "3 M0 + 16 M1.1 + 17 M1.2 = 36 rules must stay implemented; later milestones add more")

	bqp6, ok := linter.LookupRule("BQP006")
	require.True(t, ok)
	assert.True(t, bqp6.Implemented)
	assert.Equal(t, linter.ResolutionUpgradable, bqp6.ResolutionMode)
}

func TestLinterM1CrossStatementTempTablesAndClientLintMerge(t *testing.T) {
	t.Parallel()

	t.Run("cross-statement CREATE TEMP TABLE exempts BQP004 in resolve=false and resolve=true", func(t *testing.T) {
		t.Parallel()

		store := setupLinterTestStore(t)
		sql := strings.Join([]string{
			"CREATE TEMP TABLE tmp_orders AS SELECT order_id FROM req_orders WHERE order_ts >= TIMESTAMP '2026-01-01';",
			"SELECT * FROM tmp_orders;",
			"SELECT * FROM _SESSION.tmp_orders;",
		}, "\n")

		for _, resolve := range []bqconfig.ResolveMode{bqconfig.ResolveModeFalse, bqconfig.ResolveModeTrue} {
			l, err := linter.New(
				linter.WithStore(store),
				linter.WithResolve(resolve),
			)
			require.NoError(t, err)
			t.Cleanup(func() { _ = l.Close() })

			diags, err := l.Check(t.Context(), sql, linter.CheckOptions{Filename: "temp.sql"})
			require.NoError(t, err)
			for _, d := range diags {
				assert.NotEqual(t, "BQP004", d.Code, "resolve=%v unexpected BQP004: %+v", resolve, d)
			}
		}
	})

	t.Run("ClientLint rule options override defaults when no .bqlang/config.toml is present", func(t *testing.T) {
		t.Parallel()

		clientLint := bqconfig.DefaultLintOptions()
		clientLint.Rules = map[string]bqconfig.RuleOptions{
			"bqp004": {"allow_select_star_except": false},
			"bqg001": {"max_quantifier_bound": 3},
		}
		clientDef := bqconfig.LintDefinedFields{Rules: true}

		l, err := linter.New(linter.WithClientConfig(clientLint, clientDef, nil, bqconfig.LSPDefinedFields{}))
		require.NoError(t, err)
		t.Cleanup(func() { _ = l.Close() })

		sql := strings.Join([]string{
			"CREATE TABLE proj.ds.dst AS SELECT * EXCEPT(country) FROM users;",
			"SELECT * FROM GRAPH_TABLE (g MATCH (a)-[e]->{1, 4}(b) RETURN a.id AS id);",
		}, "\n")

		diags, err := l.Check(t.Context(), sql, linter.CheckOptions{Filename: "client_opts.sql"})
		require.NoError(t, err)

		var codes []string
		for _, d := range diags {
			codes = append(codes, d.Code)
		}
		assert.Contains(t, codes, "BQP004")
		assert.Contains(t, codes, "BQG001")
	})
}

func TestLinterM1JinjaNoqaAndTierHybridMonotonicity(t *testing.T) {
	t.Parallel()

	store := setupLinterTestStore(t)

	// Add external table and nullable-column table for TierHybrid monotonicity tests.
	extMeta := &catalog.TableMeta{
		Ref:  catalog.TableRef{Project: "proj", Dataset: "ds", Table: "ext_events"},
		Type: catalog.TableTypeExternal,
		ExternalDataConfig: &catalog.ExternalDataConfiguration{
			SourceFormat: "PARQUET",
			SourceUris:   []string{"gs://b/*.parquet"},
		},
		Schema: []catalog.ColumnMeta{
			{Name: "id", Type: "INT64", Mode: catalog.ModeRequired},
		},
	}
	extMeta.Normalize(extMeta.Ref)
	store.PutTable(extMeta)

	usersMeta := &catalog.TableMeta{
		Ref:  catalog.TableRef{Project: "proj", Dataset: "ds", Table: "users_req"},
		Type: catalog.TableTypeTable,
		Schema: []catalog.ColumnMeta{
			{Name: "user_id", Type: "INT64", Mode: catalog.ModeRequired},
		},
	}
	usersMeta.Normalize(usersMeta.Ref)
	store.PutTable(usersMeta)

	t.Run("Jinja .sql.j2 OffsetMap preserves coordinates and noqa suppresses M1.1 rules", func(t *testing.T) {
		t.Parallel()

		l, err := linter.New()
		require.NoError(t, err)
		t.Cleanup(func() { _ = l.Close() })

		j2 := strings.Join([]string{
			"CREATE TABLE proj.ds.dst AS SELECT * -- noqa: BQP004",
			"  FROM {{ ref('users') }};",
			"SELECT id",
			"  FROM {{ ref('events') }}",
			" WHERE FORMAT_DATE('%Y%m', event_dt) = '202603';",
		}, "\n")

		diags, err := l.Check(t.Context(), j2, linter.CheckOptions{Filename: "model.sql.j2"})
		require.NoError(t, err)
		require.Len(t, diags, 1)
		assert.Equal(t, "BQP006", diags[0].Code)
		assert.Equal(t, 4, diags[0].Range.Start.Line)
	})

	t.Run("TierHybrid monotonicity locations(resolved) <= locations(ast)", func(t *testing.T) {
		t.Parallel()

		queries := []string{
			"SELECT * FROM ext_events;",
			"SELECT order_id FROM req_orders WHERE UNIX_SECONDS(order_ts) >= 1700000000;",
			"SELECT order_id FROM req_orders WHERE order_ts >= TIMESTAMP '2026-01-01' AND order_id NOT IN (SELECT user_id FROM users_req);",
			"MERGE INTO req_orders AS t USING users_req AS s ON t.order_ts >= TIMESTAMP '2026-01-01' AND t.order_id = s.user_id WHEN NOT MATCHED BY SOURCE THEN DELETE;",
			"SELECT order_id, AI.GENERATE(status).result FROM req_orders;",
		}

		resFalse := bqconfig.ResolveModeFalse
		resTrue := bqconfig.ResolveModeTrue

		lUnres, err := linter.New(linter.WithResolve(resFalse))
		require.NoError(t, err)
		t.Cleanup(func() { _ = lUnres.Close() })

		lRes, err := linter.New(linter.WithStore(store), linter.WithResolve(resTrue))
		require.NoError(t, err)
		t.Cleanup(func() { _ = lRes.Close() })

		hybridCodes := []string{"BQP004", "BQP006", "BQC001", "BQC003", "BQM002"}
		for _, sql := range queries {
			dAST, err := lUnres.Check(t.Context(), sql, linter.CheckOptions{Filename: "hyb.sql"})
			require.NoError(t, err)

			dRes, err := lRes.Check(t.Context(), sql, linter.CheckOptions{Filename: "hyb.sql"})
			require.NoError(t, err)

			for _, code := range hybridCodes {
				astCount := countDiagCode(dAST, code)
				resCount := countDiagCode(dRes, code)
				assert.LessOrEqual(t, resCount, astCount, "TierHybrid monotonicity violated for %s on %q: resolved=%d > ast=%d", code, sql, resCount, astCount)
			}
		}
	})
}

func countDiagCode(diags []linter.Diagnostic, code string) int {
	n := 0
	for _, d := range diags {
		if d.Code == code {
			n++
		}
	}

	return n
}

func TestM1LinterIteration2RegressionsAndCompliantCorpus(t *testing.T) {
	t.Parallel()

	t.Run("persistent CREATE TABLE is not marked IsTemp under resolve=true", func(t *testing.T) {
		t.Parallel()

		store := setupLinterTestStore(t)
		sql := strings.Join([]string{
			"CREATE TABLE proj.ds.perm_tbl (id INT64, txt STRING);",
			"CREATE TABLE proj.ds.perm_copy AS SELECT * FROM proj.ds.perm_tbl;",
		}, "\n")

		for _, resolve := range []bqconfig.ResolveMode{bqconfig.ResolveModeFalse, bqconfig.ResolveModeTrue} {
			l, err := linter.New(linter.WithStore(store), linter.WithResolve(resolve))
			require.NoError(t, err)
			t.Cleanup(func() { _ = l.Close() })

			diags, err := l.Check(t.Context(), sql, linter.CheckOptions{Filename: "perm.sql"})
			require.NoError(t, err)
			assert.Equal(t, 1, countDiagCode(diags, "BQP004"), "resolve=%v expected BQP004 on persistent CREATE TABLE", resolve)
		}
	})

	t.Run("single-statement BEGIN END _SESSION temp table aliases emit zero BQP004", func(t *testing.T) {
		t.Parallel()

		store := setupLinterTestStore(t)
		queries := []string{
			"BEGIN CREATE TEMP TABLE tmp AS SELECT order_id FROM req_orders WHERE order_ts >= TIMESTAMP '2026-01-01'; SELECT * FROM _SESSION.tmp; END;",
			"BEGIN CREATE TEMP TABLE _SESSION.tmp AS SELECT order_id FROM req_orders WHERE order_ts >= TIMESTAMP '2026-01-01'; SELECT * FROM tmp; END;",
		}

		for _, resolve := range []bqconfig.ResolveMode{bqconfig.ResolveModeFalse, bqconfig.ResolveModeTrue} {
			l, err := linter.New(linter.WithStore(store), linter.WithResolve(resolve))
			require.NoError(t, err)
			t.Cleanup(func() { _ = l.Close() })

			for _, q := range queries {
				diags, err := l.Check(t.Context(), q, linter.CheckOptions{Filename: "proc_tmp.sql"})
				require.NoError(t, err)
				assert.Equal(t, 0, countDiagCode(diags, "BQP004"), "resolve=%v unexpected BQP004 for %s: %+v", resolve, q, diags)
			}
		}
	})

	t.Run("compliant corpus and examples emit zero false positives under default bqlint", func(t *testing.T) {
		t.Parallel()

		corpusRoot := filepath.Join("..", "e2e", "testdata", "bqlint_corpus")
		loader := loadCorpusConfig(t, filepath.Join(corpusRoot, "dot_bqfmt.toml"))

		l, err := linter.New(
			linter.WithResolve(bqconfig.ResolveModeFalse),
			linter.WithConfigLoader(loader),
		)
		require.NoError(t, err)
		t.Cleanup(func() { _ = l.Close() })

		var files []string
		for _, dir := range []string{"compliant", "examples"} {
			matches, globErr := filepath.Glob(filepath.Join(corpusRoot, dir, "*.sql"))
			require.NoError(t, globErr)
			files = append(files, matches...)
		}
		require.NotEmpty(t, files)

		for _, path := range files {
			raw, readErr := os.ReadFile(path)
			require.NoError(t, readErr)

			diags, checkErr := l.Check(t.Context(), string(raw), linter.CheckOptions{Filename: path})
			require.NoError(t, checkErr, "file: %s", path)
			if filepath.Base(path) == "graph_and_gql_patterns.sql" {
				// Upstream go-googlesql parser rejects COST ... WHERE on line 165, and the file uses t.transfer_amt AS transfer_amt (AL09).
				for _, d := range diags {
					assert.Contains(t, []string{"syntax", "AL09"}, d.Code, "unexpected diagnostic in %s: %+v", path, d)
				}

				continue
			}

			diags = dropContractFindings(filepath.Base(path), diags)
			assert.Empty(t, diags, "unexpected diagnostics in compliant corpus file %s: %+v", path, diags)
		}
	})

	t.Run("BQC001 same-qualifier suppression and BQM002 temp-table, pipe CALL, and correlated scalar checks", func(t *testing.T) {
		t.Parallel()

		l, err := linter.New(linter.WithResolve(bqconfig.ResolveModeFalse))
		require.NoError(t, err)
		t.Cleanup(func() { _ = l.Close() })

		// 1. BQC001 emits 0 fixes for same-qualifier / inner-alias-collision queries,
		//    while preserving valid NOT EXISTS fix for distinct qualifiers.
		for _, noFixSQL := range []string{
			"SELECT u.user_id FROM users_req AS u WHERE u.user_id NOT IN (SELECT u.user_id FROM opt_orders AS u);",
			"SELECT u.user_id FROM users_req AS u WHERE u.user_id NOT IN (SELECT u.user_id FROM OPT_ORDERS AS u);",
			"SELECT a.id FROM tbl_a AS a WHERE a.id NOT IN (SELECT a.id FROM tbl_a AS a JOIN tbl_b AS b ON a.b_id = b.id WHERE b.id IS NOT NULL);",
		} {
			diags, checkErr := l.Check(t.Context(), noFixSQL, linter.CheckOptions{Filename: "bqc001_nofix.sql"})
			require.NoError(t, checkErr)
			require.Equal(t, 1, countDiagCode(diags, "BQC001"), "expected BQC001 for %s", noFixSQL)
			for _, d := range diags {
				if d.Code == "BQC001" {
					assert.Empty(t, d.Fixes, "expected 0 fixes for %s", noFixSQL)
				}
			}
		}

		distinctSQL := "SELECT u.user_id FROM users_req AS u WHERE u.user_id NOT IN (SELECT o.user_id FROM opt_orders AS o);"
		distinctDiags, err := l.Check(t.Context(), distinctSQL, linter.CheckOptions{Filename: "bqc001_fix.sql"})
		require.NoError(t, err)
		require.Equal(t, 1, countDiagCode(distinctDiags, "BQC001"))
		require.Len(t, distinctDiags[0].Fixes, 1)
		assert.Contains(t, distinctDiags[0].Fixes[0].Edits[0].NewText, "o.user_id = u.user_id")

		// 2. BQM002 emits 0 findings on temp-table consumer queries under --resolve=false.
		for _, tempConsumerSQL := range []string{
			"CREATE TEMP TABLE tmp AS SELECT * FROM feedback WHERE id > 0;\nSELECT AI.GENERATE(txt).result FROM tmp;",
			"CREATE TEMP TABLE tmp AS SELECT * FROM feedback WHERE id > 0;\nFROM tmp |> EXTEND AI.GENERATE(txt).result AS g;",
			"BEGIN CREATE TEMP TABLE tmp AS SELECT * FROM feedback WHERE id > 0; SELECT AI.GENERATE(txt).result FROM tmp; END;",
		} {
			diags, checkErr := l.Check(t.Context(), tempConsumerSQL, linter.CheckOptions{Filename: "bqm002_tmp.sql"})
			require.NoError(t, checkErr)
			assert.Equal(t, 0, countDiagCode(diags, "BQM002"), "unexpected BQM002 for %s: %+v", tempConsumerSQL, diags)
		}

		// 3. BQM002 emits 1 finding on pipe CALL, pipe EXTEND correlated subquery, and correlated scalar subquery,
		//    and 0 findings when filtered before pipe CALL or top-level scalar no-FROM.
		for _, emitSQL := range []string{
			"FROM feedback |> CALL AI.GENERATE_TEXT(MODEL proj.ds.m);",
			"FROM feedback |> EXTEND (SELECT AI.GENERATE(txt).result) AS g;",
			"SELECT (SELECT AI.GENERATE(txt).result) AS g FROM feedback;",
		} {
			diags, checkErr := l.Check(t.Context(), emitSQL, linter.CheckOptions{Filename: "bqm002_emit.sql"})
			require.NoError(t, checkErr)
			assert.Equal(t, 1, countDiagCode(diags, "BQM002"), "expected 1 BQM002 for %s: %+v", emitSQL, diags)
		}

		for _, okSQL := range []string{
			"FROM feedback |> WHERE id > 0 |> CALL AI.GENERATE_TEXT(MODEL proj.ds.m);",
			"SELECT AI.EMBED('hello');",
		} {
			diags, checkErr := l.Check(t.Context(), okSQL, linter.CheckOptions{Filename: "bqm002_ok.sql"})
			require.NoError(t, checkErr)
			assert.Equal(t, 0, countDiagCode(diags, "BQM002"), "unexpected BQM002 for %s: %+v", okSQL, diags)
		}
	})

	t.Run("Iteration 4 holistic BQC001 and BQM002 across resolve=false and resolve=true", func(t *testing.T) {
		t.Parallel()

		store := setupLinterTestStore(t)
		addTbl := func(name string, cols []catalog.ColumnMeta, partField string) {
			meta := &catalog.TableMeta{
				Ref:    catalog.TableRef{Project: "proj", Dataset: "ds", Table: name},
				Type:   catalog.TableTypeTable,
				Schema: cols,
			}
			if partField != "" {
				meta.TimePartitioning = &catalog.TimePartitioning{Type: "DAY", Field: partField}
			}
			meta.Normalize(meta.Ref)
			store.PutTable(meta)
		}
		addTbl("users_req", []catalog.ColumnMeta{
			{Name: "user_id", Type: "INT64", Mode: catalog.ModeNullable},
			{Name: "other_col", Type: "INT64", Mode: catalog.ModeNullable},
			{Name: "flag", Type: "INT64", Mode: catalog.ModeNullable},
		}, "")
		addTbl("opt_orders", []catalog.ColumnMeta{
			{Name: "user_id", Type: "INT64", Mode: catalog.ModeNullable},
			{Name: "other_id", Type: "INT64", Mode: catalog.ModeNullable},
			{Name: "flag", Type: "INT64", Mode: catalog.ModeNullable},
			{Name: "active", Type: "BOOL", Mode: catalog.ModeNullable},
		}, "")
		addTbl("feedback", []catalog.ColumnMeta{
			{Name: "id", Type: "INT64", Mode: catalog.ModeNullable},
			{Name: "txt", Type: "STRING", Mode: catalog.ModeNullable},
			{Name: "txt2", Type: "STRING", Mode: catalog.ModeNullable},
		}, "")
		addTbl("other_tbl", []catalog.ColumnMeta{
			{Name: "id", Type: "INT64", Mode: catalog.ModeNullable},
			{Name: "x", Type: "INT64", Mode: catalog.ModeNullable},
			{Name: "txt", Type: "STRING", Mode: catalog.ModeNullable},
			{Name: "o_only_col", Type: "INT64", Mode: catalog.ModeNullable},
		}, "")
		addTbl("other_tbl2", []catalog.ColumnMeta{
			{Name: "id", Type: "INT64", Mode: catalog.ModeNullable},
			{Name: "txt", Type: "STRING", Mode: catalog.ModeNullable},
			{Name: "b", Type: "BOOL", Mode: catalog.ModeNullable},
		}, "")
		addTbl("part_other", []catalog.ColumnMeta{
			{Name: "id", Type: "INT64", Mode: catalog.ModeNullable},
			{Name: "txt", Type: "STRING", Mode: catalog.ModeNullable},
			{Name: "dt", Type: "DATE", Mode: catalog.ModeNullable},
		}, "dt")

		lUnres, err := linter.New(linter.WithResolve(bqconfig.ResolveModeFalse))
		require.NoError(t, err)
		t.Cleanup(func() { _ = lUnres.Close() })

		lRes, err := linter.New(linter.WithStore(store), linter.WithResolve(bqconfig.ResolveModeTrue))
		require.NoError(t, err)
		t.Cleanup(func() { _ = lRes.Close() })

		// 1. BQC001: 0 fixes for unqualified / compound-shadowed / multi-part; 1 paren-preserving fix for distinct.
		for _, noFixSQL := range []string{
			"SELECT user_id FROM users_req WHERE user_id NOT IN (SELECT o.user_id FROM opt_orders AS o);",
			"SELECT u.user_id FROM users_req AS u WHERE CAST(u.user_id AS STRING) NOT IN (SELECT CAST(u.user_id AS STRING) FROM opt_orders AS u);",
			"SELECT u.user_id FROM users_req AS u WHERE COALESCE(u.user_id, 0) NOT IN (SELECT u.other_id FROM opt_orders AS u);",
		} {
			for _, l := range []*linter.Linter{lUnres, lRes} {
				diags, cErr := l.Check(t.Context(), noFixSQL, linter.CheckOptions{Filename: "bqc001_r4.sql"})
				require.NoError(t, cErr)
				require.Equal(t, 1, countDiagCode(diags, "BQC001"), "sql=%s", noFixSQL)
				for _, d := range diags {
					if d.Code == "BQC001" {
						assert.Empty(t, d.Fixes, "expected 0 fixes for %s", noFixSQL)
					}
				}
			}
		}

		parenSQL := "SELECT u.user_id FROM users_req AS u WHERE (u.user_id = 1 OR u.user_id = 2) NOT IN (SELECT o.flag = 1 FROM opt_orders AS o);"
		dParenAST, err := lUnres.Check(t.Context(), parenSQL, linter.CheckOptions{Filename: "bqc001_paren.sql"})
		require.NoError(t, err)
		dParenRes, err := lRes.Check(t.Context(), parenSQL, linter.CheckOptions{Filename: "bqc001_paren.sql"})
		require.NoError(t, err)
		require.Equal(t, 1, countDiagCode(dParenAST, "BQC001"))
		require.Equal(t, 1, countDiagCode(dParenRes, "BQC001"))
		require.Len(t, dParenAST[0].Fixes, 1)
		require.Len(t, dParenRes[0].Fixes, 1)
		assert.Contains(t, dParenAST[0].Fixes[0].Edits[0].NewText, "(o.flag = 1) = (u.user_id = 1 OR u.user_id = 2)")
		assert.Equal(t, dParenAST[0].Fixes[0].Edits[0].NewText, dParenRes[0].Fixes[0].Edits[0].NewText)

		// 2. BQM002: cross-statement temp TABLE / UNION ALL (0 BQM002) and correlated temp over unfiltered outer (1 BQM002).
		type bqmScript struct {
			name string
			sql  string
			want int
		}
		scripts := []bqmScript{
			{
				name: "cross-stmt TABLE tmp and UNION ALL",
				sql: strings.Join([]string{
					"CREATE TEMP TABLE tmp AS SELECT id, txt FROM feedback WHERE id > 0;",
					"WITH c AS (TABLE tmp) SELECT AI.GENERATE(txt).result FROM c;",
					"WITH u AS (SELECT * FROM tmp UNION ALL SELECT * FROM tmp) SELECT AI.GENERATE(txt).result FROM u;",
					"(SELECT AI.GENERATE(txt).result FROM feedback) LIMIT 10;",
				}, "\n"),
				want: 0,
			},
			{
				name: "correlated temp table over unfiltered outer feedback",
				sql: strings.Join([]string{
					"CREATE TEMP TABLE t2 AS SELECT id, txt FROM feedback WHERE id > 0;",
					"SELECT (SELECT AI.GENERATE(t2.txt).result FROM t2 WHERE t2.id = f.id) FROM feedback AS f;",
				}, "\n"),
				want: 1,
			},
			{
				name: "correlated partitioned table over unfiltered outer feedback",
				sql:  "SELECT (SELECT AI.GENERATE(t2.txt).result FROM part_other AS t2 WHERE t2.id = f.id AND t2.dt = DATE '2026-01-01') FROM feedback AS f;",
				want: 1,
			},
			{
				name: "no-FROM correlated LIMIT 1 and SQL WHERE AI.GENERATE_BOOL",
				sql: strings.Join([]string{
					"SELECT (SELECT AI.GENERATE(txt).result LIMIT 1) AS g FROM feedback;",
					"SELECT * FROM feedback WHERE AI.GENERATE_BOOL(txt).result;",
				}, "\n"),
				want: 2,
			},
			{
				name: "pipe WHERE then unbounded JOIN then EXTEND",
				sql:  "FROM feedback |> WHERE id > 0 |> JOIN other_tbl ON feedback.id = other_tbl.id |> EXTEND AI.GENERATE(txt).result AS g;",
				want: 1,
			},
			{
				name: "Iteration 5 pipe FROM UNNEST and JOIN ON AI calls",
				sql: strings.Join([]string{
					"CREATE TEMP TABLE tmp AS SELECT id, txt FROM feedback WHERE id > 0;",
					"FROM feedback AS f, UNNEST([AI.GENERATE(f.txt).result]) AS g;",
					"FROM feedback AS f, UNNEST([AI.GENERATE(f.txt).result]) AS g |> LIMIT 10;",
					"FROM feedback AS f JOIN other_tbl AS o ON f.id = o.id AND AI.GENERATE_BOOL(f.txt).result;",
					"FROM tmp AS f, UNNEST([AI.GENERATE(f.txt).result]) AS g;",
				}, "\n"),
				want: 3,
			},
			{
				name: "Iteration 5 correlated ASTTableSubquery inside scalar subquery",
				sql: strings.Join([]string{
					"SELECT (SELECT x FROM (SELECT AI.GENERATE(f.txt).result AS x)) FROM feedback AS f;",
					"SELECT (SELECT x FROM (SELECT AI.GENERATE(f.txt).result AS x)) FROM feedback AS f WHERE f.id > 0;",
					"SELECT (SELECT x FROM (SELECT 1 AS x WHERE AI.GENERATE_BOOL('a').result)) FROM feedback AS f;",
				}, "\n"),
				want: 1,
			},
			{
				name: "Iteration 5 AI-only ASTExpressionSubquery in SQL and pipe WHERE",
				sql: strings.Join([]string{
					"SELECT * FROM feedback WHERE (SELECT AI.GENERATE_BOOL(txt).result) AND AI.GENERATE_BOOL(txt2).result;",
					"FROM feedback |> WHERE (SELECT AI.GENERATE_BOOL(txt).result) AND AI.GENERATE_BOOL(txt2).result;",
					"SELECT * FROM feedback WHERE (SELECT MAX(x) FROM other_tbl) > 0 AND AI.GENERATE_BOOL(txt).result;",
				}, "\n"),
				want: 4,
			},
			{
				name: "Iteration 6 AI-backed FROM-source WHERE b and UNNEST/derived-table correlation",
				sql: strings.Join([]string{
					"SELECT * FROM feedback WHERE (SELECT b FROM (SELECT AI.GENERATE_BOOL(txt).result AS b) WHERE b) AND AI.GENERATE_BOOL(txt2).result;",
					"FROM feedback |> WHERE (SELECT b FROM (SELECT AI.GENERATE_BOOL(txt).result AS b) WHERE b) AND AI.GENERATE_BOOL(txt2).result;",
					"SELECT * FROM feedback WHERE EXISTS (SELECT 1 FROM (SELECT AI.GENERATE_BOOL(txt).result AS b) WHERE b) AND AI.GENERATE_BOOL(txt2).result;",
					"SELECT * FROM feedback WHERE (SELECT b FROM UNNEST([AI.GENERATE_BOOL(txt).result]) AS b WHERE b) AND AI.GENERATE_BOOL(txt2).result;",
					"SELECT * FROM feedback AS f WHERE (SELECT b FROM UNNEST([AI.GENERATE_BOOL(f.txt).result]) AS b WHERE b) AND AI.GENERATE_BOOL(f.txt2).result;",
					"SELECT * FROM feedback WHERE EXISTS (SELECT 1 FROM UNNEST([1]) WHERE AI.GENERATE_BOOL(txt).result);",
					"SELECT (SELECT AI.GENERATE(txt).result FROM UNNEST([1]) AS u) FROM feedback;",
					"SELECT (SELECT AI.GENERATE(txt).result FROM (SELECT 1 AS one)) FROM feedback;",
					"SELECT (SELECT AI.GENERATE(u).result FROM UNNEST(['a', 'b']) AS u LIMIT 1) FROM feedback;",
					"SELECT * FROM feedback WHERE EXISTS (SELECT 1 FROM UNNEST([STRUCT('a' AS txt)]) WHERE AI.GENERATE_BOOL(txt).result);",
				}, "\n"),
				want: 13,
			},
			{
				name: "Iteration 7 ASTOrderBy, ASTTableSubquery, pipe AGGREGATE, DROP/RENAME/EXCEPT/AS VALUE, and JOIN ON",
				sql: strings.Join([]string{
					"SELECT (SELECT AI.GENERATE(o.txt).result FROM other_tbl AS o WHERE o.id > 0 ORDER BY o_only_col LIMIT 1) FROM feedback;",
					"SELECT (SELECT AI.GENERATE(o.txt).result FROM other_tbl AS o WHERE o.id > 0 ORDER BY txt LIMIT 1) FROM feedback;",
					"SELECT (SELECT o.id FROM other_tbl AS o WHERE o.id > 0 |> ORDER BY AI.GENERATE(txt).result |> LIMIT 1) FROM feedback;",
					"SELECT (SELECT DISTINCT o.id FROM other_tbl AS o WHERE o.id > 0 ORDER BY AI.GENERATE(txt).result LIMIT 1) FROM feedback;",
					"SELECT (SELECT 1 FROM (SELECT 'a' AS txt) AS d WHERE EXISTS (SELECT 1 FROM (SELECT AI.GENERATE(txt).result AS x))) FROM feedback;",
					"SELECT (SELECT AI.GENERATE(CAST(one AS STRING)) FROM (FROM (SELECT 1 AS one) |> AGGREGATE COUNT(*) AS cnt GROUP BY one)) FROM feedback;",
					"SELECT (SELECT AI.GENERATE(txt).result FROM UNNEST([STRUCT('a' AS txt)]) AS u LIMIT 1) FROM feedback;",
					"SELECT (SELECT AI.GENERATE(txt).result FROM (FROM (SELECT 'a' AS txt, 1 AS one) |> DROP txt)) FROM feedback;",
					"SELECT (SELECT AI.GENERATE(txt).result FROM (FROM (SELECT 'a' AS txt) |> RENAME txt AS other)) FROM feedback;",
					"SELECT (SELECT AI.GENERATE(txt).result FROM (SELECT * EXCEPT(txt) FROM other_tbl LIMIT 1)) FROM feedback;",
					"SELECT (SELECT AI.GENERATE(txt).result FROM (SELECT AS VALUE 'a') LIMIT 1) FROM feedback;",
					"SELECT * FROM feedback WHERE EXISTS (SELECT 1 FROM (SELECT 1 AS id) AS o JOIN (SELECT TRUE AS b) AS d ON d.b = AI.GENERATE_BOOL(txt).result WHERE d.b) AND AI.GENERATE_BOOL(txt2).result;",
					"SELECT * FROM feedback WHERE (FROM (SELECT 1 AS one) |> JOIN (SELECT TRUE AS b) AS d ON d.b = AI.GENERATE_BOOL(txt).result |> WHERE d.b |> SELECT d.b) AND AI.GENERATE_BOOL(txt2).result;",
				}, "\n"),
				want: 10,
			},
		}

		for _, sc := range scripts {
			dAST, cErr := lUnres.Check(t.Context(), sc.sql, linter.CheckOptions{Filename: "bqm002_r4.sql"})
			require.NoError(t, cErr, sc.name)
			dRes, cErr := lRes.Check(t.Context(), sc.sql, linter.CheckOptions{Filename: "bqm002_r4.sql"})
			require.NoError(t, cErr, sc.name)

			astCnt := countDiagCode(dAST, "BQM002")
			resCnt := countDiagCode(dRes, "BQM002")
			assert.Equal(t, sc.want, astCnt, "AST BQM002 mismatch (%s): %+v", sc.name, dAST)
			assert.Equal(t, sc.want, resCnt, "Resolved BQM002 mismatch (%s): %+v", sc.name, dRes)
			assert.LessOrEqual(t, resCnt, astCnt, "TierHybrid monotonicity violated (%s)", sc.name)
		}
	})
}

func TestM1LinterIteration8Regressions(t *testing.T) {
	t.Parallel()

	t.Run("ddl_and_dml_patterns.sql emits zero BQP002 and zero non-semantic warnings under resolve=true", func(t *testing.T) {
		t.Parallel()

		corpusRoot := filepath.Join("..", "e2e", "testdata", "bqlint_corpus")
		loader := loadCorpusConfig(t, filepath.Join(corpusRoot, "dot_bqfmt.toml"))

		lspOpts := bqconfig.DefaultLSPOptions()
		lspOpts.DefaultProject = "corp-prod"
		lspOpts.SchemaDirs = []string{filepath.Join(corpusRoot, "schemas")}
		lspOpts.BigQueryAPIEnabled = false

		store, err := catalog.NewStore(lspOpts)
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close() })

		lUnres, err := linter.New(
			linter.WithResolve(bqconfig.ResolveModeFalse),
			linter.WithConfigLoader(loader),
		)
		require.NoError(t, err)
		t.Cleanup(func() { _ = lUnres.Close() })

		lRes, err := linter.New(
			linter.WithStore(store),
			linter.WithResolve(bqconfig.ResolveModeTrue),
			linter.WithConfigLoader(loader),
		)
		require.NoError(t, err)
		t.Cleanup(func() { _ = lRes.Close() })

		ddlPath := filepath.Join(corpusRoot, "examples", "ddl_and_dml_patterns.sql")
		raw, err := os.ReadFile(ddlPath)
		require.NoError(t, err)

		dAST, err := lUnres.Check(t.Context(), string(raw), linter.CheckOptions{Filename: ddlPath})
		require.NoError(t, err)
		dRes, err := lRes.Check(t.Context(), string(raw), linter.CheckOptions{Filename: ddlPath})
		require.NoError(t, err)

		// Script overlay preserves DDL PARTITION BY / CLUSTER BY / require_partition_filter
		// from earlier CREATE OR REPLACE TABLE statements in ddl_and_dml_patterns.sql,
		// so only the genuinely unpruned downstream queries emit BQP002/BQP003 while
		// CLONE, SNAPSHOT, MATERIALIZED VIEW, SEARCH INDEX, INSERT, and TRUNCATE emit zero BQP001-BQP003.
		for _, d := range dRes {
			assert.NotEqual(t, "BQP001", d.Code, "unexpected BQP001 on %s: %+v", ddlPath, d)
			if d.Severity == bqconfig.SeverityWarning || d.Severity == bqconfig.SeverityError {
				assert.Contains(t, []string{"semantic", "BQP002", "BQP003"}, d.Code, "unexpected non-semantic lint diagnostic on %s: %+v", ddlPath, d)
			}
		}

		for _, code := range []string{"BQP004", "BQP006", "BQC001", "BQC003", "BQM002"} {
			assert.LessOrEqual(t, countDiagCode(dRes, code), countDiagCode(dAST, code), "TierHybrid violated for %s", code)
		}
	})

	t.Run("end-to-end TierHybrid monotonicity across Iteration 8 queries", func(t *testing.T) {
		t.Parallel()

		store := setupLinterTestStore(t)
		addTbl := func(name string, cols []catalog.ColumnMeta, partField string) {
			meta := &catalog.TableMeta{
				Ref:    catalog.TableRef{Project: "proj", Dataset: "ds", Table: name},
				Type:   catalog.TableTypeTable,
				Schema: cols,
			}
			if partField != "" {
				meta.TimePartitioning = &catalog.TimePartitioning{Type: "DAY", Field: partField}
			}
			meta.Normalize(meta.Ref)
			store.PutTable(meta)
		}
		addTbl("feedback", []catalog.ColumnMeta{
			{Name: "id", Type: "INT64", Mode: catalog.ModeNullable},
			{Name: "txt", Type: "STRING", Mode: catalog.ModeNullable},
		}, "")
		addTbl("other_tbl", []catalog.ColumnMeta{
			{Name: "id", Type: "INT64", Mode: catalog.ModeNullable},
			{Name: "user_id", Type: "INT64", Mode: catalog.ModeNullable},
			{Name: "txt", Type: "STRING", Mode: catalog.ModeNullable},
		}, "")
		addTbl("other_no_txt", []catalog.ColumnMeta{
			{Name: "id", Type: "INT64", Mode: catalog.ModeNullable},
		}, "")
		addTbl("other_tbl2", []catalog.ColumnMeta{
			{Name: "id", Type: "INT64", Mode: catalog.ModeNullable},
			{Name: "txt", Type: "STRING", Mode: catalog.ModeNullable},
			{Name: "b", Type: "BOOL", Mode: catalog.ModeNullable},
		}, "")
		addTbl("users_req", []catalog.ColumnMeta{
			{Name: "user_id", Type: "INT64", Mode: catalog.ModeNullable},
		}, "")
		addTbl("opt_orders", []catalog.ColumnMeta{
			{Name: "req_id", Type: "INT64", Mode: catalog.ModeRequired},
			{Name: "order_ts", Type: "TIMESTAMP", Mode: catalog.ModeRequired},
			{Name: "status", Type: "STRING", Mode: catalog.ModeNullable},
		}, "order_ts")

		lUnres, err := linter.New(linter.WithResolve(bqconfig.ResolveModeFalse))
		require.NoError(t, err)
		t.Cleanup(func() { _ = lUnres.Close() })

		lRes, err := linter.New(linter.WithStore(store), linter.WithResolve(bqconfig.ResolveModeTrue))
		require.NoError(t, err)
		t.Cleanup(func() { _ = lRes.Close() })

		cases := []struct {
			sql     string
			code    string
			wantAST int
			wantRes int
		}{
			{
				sql:     "TRUNCATE TABLE opt_orders;",
				code:    "BQP002",
				wantAST: 0,
				wantRes: 0,
			},
			{
				sql:     "TRUNCATE TABLE req_orders;",
				code:    "BQP001",
				wantAST: 0,
				wantRes: 0,
			},
			{
				sql:     "SELECT x.user_id FROM other_tbl AS x WHERE x.user_id NOT IN (SELECT u.user_id FROM users_req AS u WHERE u.user_id NOT IN (SELECT o.req_id FROM opt_orders AS o));",
				code:    "BQC001",
				wantAST: 2,
				wantRes: 1,
			},
			{
				sql:     "WITH c AS (SELECT id FROM other_tbl) FROM c |> JOIN feedback AS f ON c.id = f.id |> SELECT * |> SELECT txt;",
				code:    "BQP004",
				wantAST: 1,
				wantRes: 1,
			},
			{
				sql:     "CREATE TABLE proj.ds.dst AS (FROM feedback |> SELECT id, txt |> SELECT *);",
				code:    "BQP004",
				wantAST: 0,
				wantRes: 0,
			},
			{
				sql:     "SELECT (SELECT 1 FROM (SELECT AI.GENERATE(d.txt).result AS x) AS d) FROM feedback AS d;",
				code:    "BQM002",
				wantAST: 1,
				wantRes: 1,
			},
			{
				sql:     "SELECT (SELECT AI.GENERATE(txt).result FROM (FROM (SELECT 'a' AS one) |> AS d |> SELECT d.*)) FROM feedback;",
				code:    "BQM002",
				wantAST: 1,
				wantRes: 1,
			},
			{
				sql:     "CREATE TABLE proj.ds.dst AS (FROM other_tbl |> IF TRUE THEN (|> SELECT id, txt) ELSE (|> SELECT id, txt) |> SELECT *);",
				code:    "BQP004",
				wantAST: 0,
				wantRes: 0,
			},
			{
				sql:     "WITH c AS (SELECT 1 AS id) FROM c |> IF TRUE THEN (|> JOIN feedback ON TRUE) ELSE (|> JOIN feedback ON TRUE) |> SELECT * |> SELECT txt;",
				code:    "BQP004",
				wantAST: 1,
				wantRes: 1,
			},
			{
				sql:     "SELECT (FROM (SELECT 'a' AS one, 'b' AS txt) |> IF TRUE THEN (|> DROP txt) ELSE (|> DROP txt) |> SELECT AI.GENERATE(txt).result) FROM feedback;",
				code:    "BQM002",
				wantAST: 1,
				wantRes: 1,
			},
			{
				sql:     "SELECT (FROM (SELECT 'a' AS txt, 1 AS one) |> IF TRUE THEN (|> DROP txt |> SELECT AI.GENERATE(txt).result) ELSE (|> SELECT 'ok')) FROM feedback;",
				code:    "BQM002",
				wantAST: 1,
				wantRes: 1,
			},
			{
				sql:     "SELECT (FROM (SELECT 'a' AS txt) |> AS d |> IF TRUE THEN (|> SELECT 1 AS one |> SELECT AI.GENERATE(d.txt).result) ELSE (|> SELECT 'ok')) FROM feedback AS d;",
				code:    "BQM002",
				wantAST: 1,
				wantRes: 1,
			},
			{
				sql:     "SELECT * FROM feedback WHERE EXISTS (FROM other_tbl |> WHERE id > 0 |> IF TRUE THEN (|> JOIN (SELECT AI.GENERATE_BOOL(txt).result AS b FROM other_tbl2) ON TRUE) ELSE (|> SELECT 1 AS one)) AND AI.GENERATE_BOOL(txt2).result;",
				code:    "BQM002",
				wantAST: 2,
				wantRes: 2,
			},
			{
				sql:     "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> IF TRUE THEN (|> WHERE creation_time >= TIMESTAMP '2026-01-01') ELSE (|> WHERE creation_time >= TIMESTAMP '2026-01-02') |> SELECT job_id;",
				code:    "BQP007",
				wantAST: 0,
				wantRes: 0,
			},
			{
				sql:     "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> IF TRUE THEN (|> WHERE creation_time >= TIMESTAMP '2026-01-01') ELSEIF FALSE THEN (|> WHERE job_creation_time >= TIMESTAMP '2026-01-02') ELSE (|> WHERE period_start >= TIMESTAMP '2026-01-03') |> SELECT job_id;",
				code:    "BQP007",
				wantAST: 0,
				wantRes: 0,
			},
			{
				sql:     "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> IF TRUE THEN (|> WHERE creation_time >= TIMESTAMP '2026-01-01') |> SELECT job_id;",
				code:    "BQP007",
				wantAST: 1,
				wantRes: 1,
			},
			{
				sql:     "FROM `proj.ds.events_*` |> IF TRUE THEN (|> WHERE _TABLE_SUFFIX = '20260101') ELSE (|> WHERE _TABLE_SUFFIX = '20260102') |> SELECT id;",
				code:    "BQP021",
				wantAST: 0,
				wantRes: 0,
			},
			{
				sql:     "FROM `proj.ds.events_*` |> IF TRUE THEN (|> WHERE _TABLE_SUFFIX = '20260101') ELSEIF FALSE THEN (|> WHERE _TABLE_SUFFIX = '20260102') ELSE (|> WHERE _TABLE_SUFFIX = '20260103') |> SELECT id;",
				code:    "BQP021",
				wantAST: 0,
				wantRes: 0,
			},
			{
				sql:     "FROM `proj.ds.events_*` |> IF TRUE THEN (|> WHERE _TABLE_SUFFIX = '20260101') |> SELECT id;",
				code:    "BQP021",
				wantAST: 1,
				wantRes: 1,
			},
			{
				sql:     "CREATE TABLE proj.ds.dst AS (FROM feedback |> IF TRUE THEN (|> WHERE id > 0 |> AS d) ELSE (|> WHERE id < 10 |> AS d) |> SELECT d.*);",
				code:    "BQP004",
				wantAST: 1,
				wantRes: 1,
			},
			{
				sql:     "FROM other_tbl |> WHERE creation_time >= TIMESTAMP '2026-01-01' |> TEE (|> JOIN `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT AS j ON TRUE |> SELECT j.job_id) |> SELECT id;",
				code:    "BQP007",
				wantAST: 1,
				wantRes: 1,
			},
			{
				sql:     "FROM other_tbl |> TEE (|> JOIN `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT AS j ON TRUE |> SELECT j.job_id) |> WHERE creation_time >= TIMESTAMP '2026-01-01' |> SELECT id;",
				code:    "BQP007",
				wantAST: 1,
				wantRes: 1,
			},
			{
				sql:     "FROM `proj.ds.other_*` |> WHERE _TABLE_SUFFIX = '20260101' |> FORK (|> JOIN `proj.ds.events_*` AS e ON TRUE |> SELECT e.id), (|> SELECT id);",
				code:    "BQP021",
				wantAST: 1,
				wantRes: 1,
			},
			{
				sql:     "FROM other_tbl |> WHERE creation_time >= TIMESTAMP '2026-01-01' |> JOIN `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT AS j ON TRUE |> SELECT j.job_id;",
				code:    "BQP007",
				wantAST: 1,
				wantRes: 1,
			},
			{
				sql:     "FROM `proj.ds.other_*` |> IF TRUE THEN (|> WHERE _TABLE_SUFFIX = '20260101') ELSE (|> WHERE _TABLE_SUFFIX = '20260102') |> JOIN `proj.ds.events_*` AS e ON TRUE |> SELECT e.id;",
				code:    "BQP021",
				wantAST: 1,
				wantRes: 1,
			},
			{
				sql:     "FROM other_tbl |> WHERE creation_time >= TIMESTAMP '2026-01-01' |> IF TRUE THEN (|> JOIN `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT AS j ON TRUE |> SELECT j.job_id) ELSE (|> SELECT 'ok' AS job_id);",
				code:    "BQP007",
				wantAST: 1,
				wantRes: 1,
			},
			{
				sql:     "FROM other_tbl |> TEE (|> JOIN `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT AS j ON TRUE |> WHERE j.creation_time >= TIMESTAMP '2026-01-01' |> SELECT j.job_id) |> SELECT id;",
				code:    "BQP007",
				wantAST: 0,
				wantRes: 0,
			},
			{
				sql:     "FROM other_tbl |> JOIN `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT AS j ON TRUE |> WHERE j.creation_time >= TIMESTAMP '2026-01-01' |> SELECT j.job_id;",
				code:    "BQP007",
				wantAST: 0,
				wantRes: 0,
			},
			{
				sql:     "FROM other_tbl |> JOIN `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT AS j ON TRUE |> IF TRUE THEN (|> WHERE j.creation_time >= TIMESTAMP '2026-01-01') ELSE (|> WHERE j.creation_time >= TIMESTAMP '2026-01-02') |> SELECT j.job_id;",
				code:    "BQP007",
				wantAST: 0,
				wantRes: 0,
			},
			{
				sql:     "FROM (SELECT 1 AS id, 'a' AS txt) |> RECURSIVE UNION ALL (|> WHERE id < 2 |> JOIN other_tbl2 AS o ON TRUE |> SELECT o.id, o.txt) |> SELECT AI.GENERATE(txt).result;",
				code:    "BQM002",
				wantAST: 1,
				wantRes: 1,
			},
			{
				sql:     "SELECT (FROM (SELECT 'a' AS txt, 1 AS n) |> RECURSIVE UNION ALL (|> WHERE n < 2 |> SELECT AI.GENERATE(txt).result AS txt, n + 1 AS n) |> SELECT txt) FROM feedback;",
				code:    "BQM002",
				wantAST: 0,
				wantRes: 0,
			},
			{
				sql:     "SELECT (FROM (SELECT 'a' AS txt, 1 AS n) |> RECURSIVE UNION ALL (|> WHERE n < 2 |> DROP txt |> WHERE AI.GENERATE_BOOL(txt).result) |> SELECT 1) FROM feedback;",
				code:    "BQM002",
				wantAST: 1,
				wantRes: 1,
			},
			{
				sql:     "FROM (SELECT 1 AS id, 'a' AS txt) |> RECURSIVE UNION ALL (|> WHERE id < 2 |> JOIN other_tbl2 AS o ON TRUE |> WHERE o.id > 0 |> SELECT o.id, o.txt) |> SELECT AI.GENERATE(txt).result;",
				code:    "BQM002",
				wantAST: 0,
				wantRes: 0,
			},
			{
				sql:     "FROM (SELECT 1 AS id, 'a' AS txt) |> RECURSIVE UNION ALL (SELECT o.id, o.txt FROM r JOIN other_tbl2 AS o ON TRUE) AS r |> SELECT AI.GENERATE(txt).result;",
				code:    "BQM002",
				wantAST: 1,
				wantRes: 1,
			},
			{
				sql:     "FROM (SELECT 1 AS id, 'a' AS txt) |> RECURSIVE UNION ALL (SELECT id, txt FROM other_tbl2) |> SELECT AI.GENERATE(txt).result;",
				code:    "BQM002",
				wantAST: 1,
				wantRes: 1,
			},
		}

		hybrid := map[string]bool{"BQP004": true, "BQP006": true, "BQC001": true, "BQC003": true, "BQM002": true}
		for _, tc := range cases {
			dAST, cErr := lUnres.Check(t.Context(), tc.sql, linter.CheckOptions{Filename: "iter8.sql"})
			require.NoError(t, cErr, tc.sql)
			dRes, cErr := lRes.Check(t.Context(), tc.sql, linter.CheckOptions{Filename: "iter8.sql"})
			require.NoError(t, cErr, tc.sql)

			assert.Equal(t, tc.wantAST, countDiagCode(dAST, tc.code), "AST %s mismatch for %s", tc.code, tc.sql)
			assert.Equal(t, tc.wantRes, countDiagCode(dRes, tc.code), "Resolved %s mismatch for %s", tc.code, tc.sql)
			if hybrid[tc.code] {
				assert.LessOrEqual(t, countDiagCode(dRes, tc.code), countDiagCode(dAST, tc.code), "TierHybrid violated for %s on %s", tc.code, tc.sql)
			}
		}

		dFix, cErr := lRes.Check(t.Context(), "CREATE TABLE proj.ds.dst AS (FROM feedback |> IF TRUE THEN (|> WHERE id > 0 |> AS d) ELSE (|> WHERE id < 10 |> AS d) |> SELECT d.*);", linter.CheckOptions{Filename: "iter11_fix.sql"})
		require.NoError(t, cErr)
		var bqp4 []linter.Diagnostic
		for _, d := range dFix {
			if d.Code == "BQP004" {
				bqp4 = append(bqp4, d)
			}
		}
		require.Len(t, bqp4, 1)
		require.Len(t, bqp4[0].Fixes, 1)
		assert.Equal(t, linter.ApplicabilityDisplayOnly, bqp4[0].Fixes[0].Applicability)
		assert.Equal(t, "d.id, d.txt", bqp4[0].Fixes[0].Edits[0].NewText)

		dNoFix, cErr := lRes.Check(t.Context(), "CREATE TABLE proj.ds.dst AS (FROM feedback |> IF TRUE THEN (|> EXTEND 1 AS x |> AS d) ELSE (|> WHERE id < 10 |> AS d) |> SELECT d.*);", linter.CheckOptions{Filename: "iter11_nofix.sql"})
		require.NoError(t, cErr)
		var bqp4NoFix []linter.Diagnostic
		for _, d := range dNoFix {
			if d.Code == "BQP004" {
				bqp4NoFix = append(bqp4NoFix, d)
			}
		}
		require.Len(t, bqp4NoFix, 1)
		assert.Empty(t, bqp4NoFix[0].Fixes)
	})
}

func TestM1LinterBQP007AndBQP021StageOrderRegressions(t *testing.T) {
	t.Parallel()

	store := setupLinterTestStore(t)
	addTbl := func(ref catalog.TableRef, cols []catalog.ColumnMeta) {
		meta := &catalog.TableMeta{
			Ref:    ref,
			Type:   catalog.TableTypeTable,
			Schema: cols,
		}
		meta.Normalize(meta.Ref)
		store.PutTable(meta)
	}
	addTbl(
		catalog.TableRef{Project: "proj", Dataset: "ds", Table: "other_tbl2"},
		[]catalog.ColumnMeta{
			{Name: "id", Type: "INT64", Mode: catalog.ModeNullable},
			{Name: "creation_time", Type: "TIMESTAMP", Mode: catalog.ModeNullable},
		},
	)
	addTbl(
		catalog.TableRef{Project: "region-us", Dataset: "INFORMATION_SCHEMA", Table: "JOBS_BY_PROJECT"},
		[]catalog.ColumnMeta{
			{Name: "job_id", Type: "STRING", Mode: catalog.ModeNullable},
			{Name: "creation_time", Type: "TIMESTAMP", Mode: catalog.ModeNullable},
		},
	)

	lUnres, err := linter.New(linter.WithResolve(bqconfig.ResolveModeFalse))
	require.NoError(t, err)
	t.Cleanup(func() { _ = lUnres.Close() })

	lRes, err := linter.New(linter.WithStore(store), linter.WithResolve(bqconfig.ResolveModeTrue))
	require.NoError(t, err)
	t.Cleanup(func() { _ = lRes.Close() })

	cases := []struct {
		name string
		code string
		sql  string
		want int
	}{
		{
			name: "bqp007_recursive_union_then_outer_where",
			code: "BQP007",
			sql:  "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> SELECT job_id, creation_time |> RECURSIVE UNION ALL (|> WHERE FALSE |> SELECT job_id, creation_time) |> WHERE creation_time >= TIMESTAMP '2026-01-01' |> SELECT job_id;",
			want: 1,
		},
		{
			name: "bqp007_union_all_then_outer_where",
			code: "BQP007",
			sql:  "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> SELECT job_id, creation_time |> UNION ALL (SELECT 'x' AS job_id, TIMESTAMP '2026-01-01' AS creation_time) |> WHERE creation_time >= TIMESTAMP '2026-01-01' |> SELECT job_id;",
			want: 1,
		},
		{
			name: "bqp007_select_drops_then_extend_shadow_where",
			code: "BQP007",
			sql:  "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> SELECT job_id |> EXTEND TIMESTAMP '2026-01-01' AS creation_time |> WHERE creation_time >= TIMESTAMP '2026-01-01' |> SELECT job_id;",
			want: 1,
		},
		{
			name: "bqp007_select_drops_then_join_other_where_o_creation_time",
			code: "BQP007",
			sql:  "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> SELECT job_id |> JOIN other_tbl2 AS o ON TRUE |> WHERE o.creation_time >= TIMESTAMP '2026-01-01' |> SELECT job_id;",
			want: 1,
		},
		{
			name: "bqp007_drop_then_extend_shadow_where",
			code: "BQP007",
			sql:  "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> DROP creation_time |> EXTEND TIMESTAMP '2026-01-01' AS creation_time |> WHERE creation_time >= TIMESTAMP '2026-01-01' |> SELECT job_id;",
			want: 1,
		},
		{
			name: "bqp007_aggregate_then_extend_shadow_where",
			code: "BQP007",
			sql:  "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> AGGREGATE COUNT(*) AS cnt GROUP BY job_id |> EXTEND TIMESTAMP '2026-01-01' AS creation_time |> WHERE creation_time >= TIMESTAMP '2026-01-01' |> SELECT job_id;",
			want: 1,
		},
		{
			name: "bqp007_if_branch_select_shadow_where",
			code: "BQP007",
			sql:  "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> IF TRUE THEN (|> SELECT job_id, TIMESTAMP '2026-01-01' AS creation_time |> WHERE creation_time >= TIMESTAMP '2026-01-01') ELSE (|> WHERE creation_time >= TIMESTAMP '2026-01-01') |> SELECT job_id;",
			want: 1,
		},
		{
			name: "bqp021_select_drops_then_extend_shadow_where",
			code: "BQP021",
			sql:  "FROM `proj.ds.events_*` |> SELECT id |> EXTEND '20260101' AS _TABLE_SUFFIX |> WHERE _TABLE_SUFFIX = '20260101';",
			want: 1,
		},
		{
			name: "bqp021_recursive_union_then_outer_where",
			code: "BQP021",
			sql:  "FROM `proj.ds.events_*` |> SELECT id, _TABLE_SUFFIX AS suf |> RECURSIVE UNION ALL (|> WHERE FALSE |> SELECT id, suf) |> EXTEND suf AS _TABLE_SUFFIX |> WHERE _TABLE_SUFFIX = '20260101';",
			want: 1,
		},
		{
			name: "bqp021_union_all_then_outer_where",
			code: "BQP021",
			sql:  "FROM `proj.ds.events_*` |> SELECT id, _TABLE_SUFFIX AS _TABLE_SUFFIX |> UNION ALL (SELECT 1 AS id, '20260101' AS _TABLE_SUFFIX) |> WHERE _TABLE_SUFFIX = '20260101';",
			want: 1,
		},
		{
			name: "bqp007_positive_select_preserves_creation_time",
			code: "BQP007",
			sql:  "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> SELECT job_id, creation_time |> WHERE creation_time >= TIMESTAMP '2026-01-01' |> SELECT job_id;",
			want: 0,
		},
		{
			name: "bqp007_positive_extend_then_where",
			code: "BQP007",
			sql:  "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> EXTEND 1 AS x |> WHERE creation_time >= TIMESTAMP '2026-01-01' |> SELECT job_id;",
			want: 0,
		},
		{
			name: "bqp007_positive_pipe_as_j_then_where",
			code: "BQP007",
			sql:  "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> AS j |> WHERE j.creation_time >= TIMESTAMP '2026-01-01' |> SELECT j.job_id;",
			want: 0,
		},
	}

	hybrid := []string{"BQP004", "BQP006", "BQC001", "BQC003", "BQM002"}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dAST, cErr := lUnres.Check(t.Context(), tc.sql, linter.CheckOptions{Filename: "bqp007_021.sql"})
			require.NoError(t, cErr, tc.sql)
			dRes, cErr := lRes.Check(t.Context(), tc.sql, linter.CheckOptions{Filename: "bqp007_021.sql"})
			require.NoError(t, cErr, tc.sql)

			assert.Equal(t, tc.want, countDiagCode(dAST, tc.code), "AST %s mismatch for %s: %+v", tc.code, tc.sql, dAST)
			assert.Equal(t, tc.want, countDiagCode(dRes, tc.code), "Resolved %s mismatch for %s: %+v", tc.code, tc.sql, dRes)

			for _, hCode := range hybrid {
				assert.LessOrEqual(t, countDiagCode(dRes, hCode), countDiagCode(dAST, hCode), "TierHybrid violated for %s on %s", hCode, tc.sql)
			}
		})
	}
}

func TestM1LinterWave14Regressions(t *testing.T) {
	t.Parallel()

	store := setupLinterTestStore(t)
	addTbl := func(ref catalog.TableRef, cols []catalog.ColumnMeta) {
		meta := &catalog.TableMeta{
			Ref:    ref,
			Type:   catalog.TableTypeTable,
			Schema: cols,
		}
		meta.Normalize(meta.Ref)
		store.PutTable(meta)
	}
	addTbl(
		catalog.TableRef{Project: "proj", Dataset: "ds", Table: "feedback"},
		[]catalog.ColumnMeta{
			{Name: "id", Type: "INT64", Mode: catalog.ModeNullable},
			{Name: "txt", Type: "STRING", Mode: catalog.ModeNullable},
		},
	)
	addTbl(
		catalog.TableRef{Project: "region-us", Dataset: "INFORMATION_SCHEMA", Table: "JOBS_BY_PROJECT"},
		[]catalog.ColumnMeta{
			{Name: "job_id", Type: "STRING", Mode: catalog.ModeNullable},
			{Name: "creation_time", Type: "TIMESTAMP", Mode: catalog.ModeNullable},
		},
	)

	lUnres, err := linter.New(linter.WithResolve(bqconfig.ResolveModeFalse))
	require.NoError(t, err)
	t.Cleanup(func() { _ = lUnres.Close() })

	lRes, err := linter.New(linter.WithStore(store), linter.WithResolve(bqconfig.ResolveModeTrue))
	require.NoError(t, err)
	t.Cleanup(func() { _ = lRes.Close() })

	cases := []struct {
		name string
		code string
		sql  string
		want int
	}{
		{
			name: "bqm002_multi_ref_cte_join",
			code: "BQM002",
			sql:  "WITH c AS (SELECT id, txt FROM feedback WHERE id > 0), d AS (SELECT a.id, a.txt FROM c AS a JOIN c AS b ON a.id = b.id) SELECT AI.GENERATE(txt).result FROM d;",
			want: 0,
		},
		{
			name: "bqm002_multi_ref_cte_union_all",
			code: "BQM002",
			sql:  "WITH c AS (SELECT id, txt FROM feedback WHERE id > 0), d AS (SELECT id, txt FROM c UNION ALL SELECT id, txt FROM c) SELECT AI.GENERATE(txt).result FROM d;",
			want: 0,
		},
		{
			name: "bqm002_multi_ref_cte_tvf_subquery",
			code: "BQM002",
			sql:  "WITH c AS (SELECT id, txt FROM feedback WHERE id > 0) SELECT * FROM AI.GENERATE_TEXT(MODEL proj.ds.m, (SELECT a.id, a.txt FROM c AS a JOIN c AS b ON a.id = b.id));",
			want: 0,
		},
		{
			name: "bqm002_recursive_cte_cycle_flagged",
			code: "BQM002",
			sql:  "WITH RECURSIVE c AS (TABLE c) SELECT AI.GENERATE(txt).result FROM c;",
			want: 1,
		},
		{
			name: "bqp007_pipe_limit_before_where",
			code: "BQP007",
			sql:  "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> LIMIT 10 |> WHERE creation_time >= TIMESTAMP '2026-01-01';",
			want: 1,
		},
		{
			name: "bqp007_classic_limit_before_pipe_where",
			code: "BQP007",
			sql:  "SELECT job_id, creation_time FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT LIMIT 10 |> WHERE creation_time >= TIMESTAMP '2026-01-01';",
			want: 1,
		},
		{
			name: "bqp007_pipe_tablesample_before_where",
			code: "BQP007",
			sql:  "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> TABLESAMPLE SYSTEM (10 PERCENT) |> WHERE creation_time >= TIMESTAMP '2026-01-01';",
			want: 1,
		},
		{
			name: "bqp007_classic_qualify_before_pipe_where",
			code: "BQP007",
			sql:  "SELECT job_id, creation_time FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT QUALIFY ROW_NUMBER() OVER (PARTITION BY job_id ORDER BY creation_time DESC) = 1 |> WHERE creation_time >= TIMESTAMP '2026-01-01';",
			want: 1,
		},
		{
			name: "bqp007_where_with_expr_shadowing",
			code: "BQP007",
			sql:  "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> WHERE WITH(creation_time AS TIMESTAMP '2026-01-01', creation_time >= TIMESTAMP '2026-01-01');",
			want: 1,
		},
		{
			name: "bqp021_limit_tablesample_with_expr_regressions",
			code: "BQP021",
			sql:  "FROM `proj.ds.events_*` |> LIMIT 10 |> WHERE _TABLE_SUFFIX = '20260101';",
			want: 1,
		},
		{
			name: "bqp021_where_with_expr_shadowing",
			code: "BQP021",
			sql:  "FROM `proj.ds.events_*` |> WHERE WITH(_TABLE_SUFFIX AS '20260101', _TABLE_SUFFIX = '20260101');",
			want: 1,
		},
		{
			name: "bqp007_positive_with_expr_reads_column",
			code: "BQP007",
			sql:  "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> WHERE WITH(x AS creation_time, x >= TIMESTAMP '2026-01-01');",
			want: 0,
		},
		{
			name: "bqp007_positive_classic_where_before_limit",
			code: "BQP007",
			sql:  "SELECT job_id, creation_time FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT WHERE creation_time >= TIMESTAMP '2026-01-01' LIMIT 10;",
			want: 0,
		},
	}

	hybrid := []string{"BQP004", "BQP006", "BQC001", "BQC003", "BQM002"}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dAST, cErr := lUnres.Check(t.Context(), tc.sql, linter.CheckOptions{Filename: "wave14.sql"})
			require.NoError(t, cErr, tc.sql)
			dRes, cErr := lRes.Check(t.Context(), tc.sql, linter.CheckOptions{Filename: "wave14.sql"})
			require.NoError(t, cErr, tc.sql)

			assert.Equal(t, tc.want, countDiagCode(dAST, tc.code), "AST %s mismatch for %s: %+v", tc.code, tc.sql, dAST)
			assert.Equal(t, tc.want, countDiagCode(dRes, tc.code), "Resolved %s mismatch for %s: %+v", tc.code, tc.sql, dRes)

			for _, hCode := range hybrid {
				assert.LessOrEqual(t, countDiagCode(dRes, hCode), countDiagCode(dAST, hCode), "TierHybrid violated for %s on %s", hCode, tc.sql)
			}
		})
	}
}

func TestM1LinterWave15WindowAndRollupRegressions(t *testing.T) {
	t.Parallel()

	store := setupLinterTestStore(t)
	addTbl := func(ref catalog.TableRef, cols []catalog.ColumnMeta) {
		meta := &catalog.TableMeta{
			Ref:    ref,
			Type:   catalog.TableTypeTable,
			Schema: cols,
		}
		meta.Normalize(meta.Ref)
		store.PutTable(meta)
	}
	addTbl(
		catalog.TableRef{Project: "region-us", Dataset: "INFORMATION_SCHEMA", Table: "JOBS_BY_PROJECT"},
		[]catalog.ColumnMeta{
			{Name: "job_id", Type: "STRING", Mode: catalog.ModeNullable},
			{Name: "creation_time", Type: "TIMESTAMP", Mode: catalog.ModeNullable},
		},
	)

	lUnres, err := linter.New(linter.WithResolve(bqconfig.ResolveModeFalse))
	require.NoError(t, err)
	t.Cleanup(func() { _ = lUnres.Close() })

	lRes, err := linter.New(linter.WithStore(store), linter.WithResolve(bqconfig.ResolveModeTrue))
	require.NoError(t, err)
	t.Cleanup(func() { _ = lRes.Close() })

	cases := []struct {
		name string
		code string
		sql  string
		want int
	}{
		{
			name: "bqp007_pipe_window_row_number_before_where",
			code: "BQP007",
			sql:  "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> WINDOW ROW_NUMBER() OVER (ORDER BY job_id) AS rn |> WHERE creation_time >= TIMESTAMP '2026-01-01';",
			want: 1,
		},
		{
			name: "bqp021_pipe_window_before_where",
			code: "BQP021",
			sql:  "FROM `proj.ds.events_*` |> WINDOW COUNT(*) OVER () AS total_events |> WHERE _TABLE_SUFFIX = '20260101';",
			want: 1,
		},
		{
			name: "bqp007_pipe_if_branch_window_before_where",
			code: "BQP007",
			sql:  "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> IF TRUE THEN (|> WINDOW COUNT(*) OVER () AS total_jobs) ELSE (|> WHERE creation_time >= TIMESTAMP '2026-01-01') |> WHERE creation_time >= TIMESTAMP '2026-01-01';",
			want: 1,
		},
		{
			name: "bqp007_pipe_extend_analytic_before_where",
			code: "BQP007",
			sql:  "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> EXTEND COUNT(*) OVER () AS total_jobs |> WHERE creation_time >= TIMESTAMP '2026-01-01';",
			want: 1,
		},
		{
			name: "bqp007_pipe_select_analytic_before_where",
			code: "BQP007",
			sql:  "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> SELECT job_id, creation_time, COUNT(*) OVER () AS total_jobs |> WHERE creation_time >= TIMESTAMP '2026-01-01';",
			want: 1,
		},
		{
			name: "bqp007_classic_select_analytic_before_pipe_where",
			code: "BQP007",
			sql:  "SELECT job_id, creation_time, COUNT(*) OVER () AS total_jobs FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> WHERE creation_time >= TIMESTAMP '2026-01-01';",
			want: 1,
		},
		{
			name: "bqp021_classic_select_analytic_before_pipe_where",
			code: "BQP021",
			sql:  "SELECT id, _TABLE_SUFFIX, COUNT(*) OVER () AS total_events FROM `proj.ds.events_*` |> WHERE _TABLE_SUFFIX = '20260101';",
			want: 1,
		},
		{
			name: "bqp007_classic_named_window_clause_before_pipe_where",
			code: "BQP007",
			sql:  "SELECT job_id, creation_time, ROW_NUMBER() OVER w AS rn FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT WINDOW w AS (PARTITION BY job_id ORDER BY creation_time DESC) |> WHERE creation_time >= TIMESTAMP '2026-01-01';",
			want: 1,
		},
		{
			name: "bqp007_classic_group_by_rollup_before_pipe_where_is_null",
			code: "BQP007",
			sql:  "SELECT job_id, creation_time FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT GROUP BY ROLLUP(job_id, creation_time) |> WHERE creation_time IS NULL;",
			want: 1,
		},
		{
			name: "bqp007_positive_pipe_where_before_window",
			code: "BQP007",
			sql:  "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> WHERE creation_time >= TIMESTAMP '2026-01-01' |> WINDOW ROW_NUMBER() OVER (ORDER BY job_id) AS rn;",
			want: 0,
		},
		{
			name: "bqp007_positive_pipe_where_before_extend_analytic",
			code: "BQP007",
			sql:  "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> WHERE creation_time >= TIMESTAMP '2026-01-01' |> EXTEND COUNT(*) OVER () AS total_jobs;",
			want: 0,
		},
		{
			name: "bqp007_positive_classic_where_with_group_by_rollup",
			code: "BQP007",
			sql:  "SELECT job_id, creation_time FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT WHERE creation_time >= TIMESTAMP '2026-01-01' GROUP BY ROLLUP(job_id, creation_time);",
			want: 0,
		},
		{
			name: "bqp007_positive_pipe_distinct_before_where",
			code: "BQP007",
			sql:  "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> DISTINCT |> WHERE creation_time >= TIMESTAMP '2026-01-01';",
			want: 0,
		},
		{
			name: "bqp007_positive_classic_distinct_before_pipe_where",
			code: "BQP007",
			sql:  "SELECT DISTINCT job_id, creation_time FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> WHERE creation_time >= TIMESTAMP '2026-01-01';",
			want: 0,
		},
	}

	hybrid := []string{"BQP004", "BQP006", "BQC001", "BQC003", "BQM002"}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dAST, cErr := lUnres.Check(t.Context(), tc.sql, linter.CheckOptions{Filename: "wave15.sql"})
			require.NoError(t, cErr, tc.sql)
			dRes, cErr := lRes.Check(t.Context(), tc.sql, linter.CheckOptions{Filename: "wave15.sql"})
			require.NoError(t, cErr, tc.sql)

			assert.Equal(t, tc.want, countDiagCode(dAST, tc.code), "AST %s mismatch for %s: %+v", tc.code, tc.sql, dAST)
			assert.Equal(t, tc.want, countDiagCode(dRes, tc.code), "Resolved %s mismatch for %s: %+v", tc.code, tc.sql, dRes)

			for _, hCode := range hybrid {
				assert.LessOrEqual(t, countDiagCode(dRes, hCode), countDiagCode(dAST, hCode), "TierHybrid violated for %s on %s", hCode, tc.sql)
			}
		})
	}
}

func TestM1LinterWave16Regressions(t *testing.T) {
	t.Parallel()

	store := setupLinterTestStore(t)
	addTbl := func(ref catalog.TableRef, cols []catalog.ColumnMeta) {
		meta := &catalog.TableMeta{
			Ref:    ref,
			Type:   catalog.TableTypeTable,
			Schema: cols,
		}
		meta.Normalize(meta.Ref)
		store.PutTable(meta)
	}
	addTbl(
		catalog.TableRef{Project: "region-us", Dataset: "INFORMATION_SCHEMA", Table: "JOBS_BY_PROJECT"},
		[]catalog.ColumnMeta{
			{Name: "job_id", Type: "STRING", Mode: catalog.ModeNullable},
			{Name: "creation_time", Type: "TIMESTAMP", Mode: catalog.ModeNullable},
		},
	)
	addTbl(
		catalog.TableRef{Project: "proj", Dataset: "ds", Table: "feedback"},
		[]catalog.ColumnMeta{
			{Name: "id", Type: "INT64", Mode: catalog.ModeNullable},
			{Name: "txt", Type: "STRING", Mode: catalog.ModeNullable},
		},
	)
	addTbl(
		catalog.TableRef{Project: "proj", Dataset: "ds", Table: "other_tbl"},
		[]catalog.ColumnMeta{
			{Name: "id", Type: "INT64", Mode: catalog.ModeNullable},
			{Name: "txt", Type: "STRING", Mode: catalog.ModeNullable},
		},
	)

	lUnres, err := linter.New(linter.WithResolve(bqconfig.ResolveModeFalse))
	require.NoError(t, err)
	t.Cleanup(func() { _ = lUnres.Close() })

	lRes, err := linter.New(linter.WithStore(store), linter.WithResolve(bqconfig.ResolveModeTrue))
	require.NoError(t, err)
	t.Cleanup(func() { _ = lRes.Close() })

	cases := []struct {
		name string
		code string
		sql  string
		want int
	}{
		{
			name: "bqp007_pipe_set_row_number_over_before_where",
			code: "BQP007",
			sql:  "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> SET job_id = CAST(ROW_NUMBER() OVER () AS STRING) |> WHERE creation_time >= TIMESTAMP '2026-01-01';",
			want: 1,
		},
		{
			name: "bqp021_pipe_set_count_over_before_where",
			code: "BQP021",
			sql:  "FROM `proj.ds.events_*` |> SET id = COUNT(*) OVER () |> WHERE _TABLE_SUFFIX = '20260101';",
			want: 1,
		},
		{
			name: "bqp007_pipe_if_branch_pipe_set_analytic_before_where",
			code: "BQP007",
			sql:  "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> IF TRUE THEN (|> SET job_id = CAST(COUNT(*) OVER () AS STRING)) ELSE (|> WHERE creation_time >= TIMESTAMP '2026-01-01') |> WHERE creation_time >= TIMESTAMP '2026-01-01';",
			want: 1,
		},
		{
			name: "bqp007_pipe_where_analytic_before_pipe_where",
			code: "BQP007",
			sql:  "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> WHERE ROW_NUMBER() OVER (ORDER BY job_id) = 1 |> WHERE creation_time >= TIMESTAMP '2026-01-01';",
			want: 1,
		},
		{
			name: "bqp021_pipe_where_analytic_before_pipe_where",
			code: "BQP021",
			sql:  "FROM `proj.ds.events_*` |> WHERE ROW_NUMBER() OVER (ORDER BY id) = 1 |> WHERE _TABLE_SUFFIX = '20260101';",
			want: 1,
		},
		{
			name: "bqp007_classic_select_order_by_analytic_before_pipe_where",
			code: "BQP007",
			sql:  "SELECT job_id, creation_time FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT ORDER BY ROW_NUMBER() OVER (ORDER BY job_id) |> WHERE creation_time >= TIMESTAMP '2026-01-01';",
			want: 1,
		},
		{
			name: "bqp007_pipe_order_by_analytic_before_where",
			code: "BQP007",
			sql:  "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> ORDER BY ROW_NUMBER() OVER (ORDER BY job_id) |> WHERE creation_time >= TIMESTAMP '2026-01-01';",
			want: 1,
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
			name: "bqp007_positive_pipe_where_before_set_analytic",
			code: "BQP007",
			sql:  "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> WHERE creation_time >= TIMESTAMP '2026-01-01' |> SET job_id = CAST(COUNT(*) OVER () AS STRING);",
			want: 0,
		},
		{
			name: "bqp007_positive_pipe_where_before_where_analytic",
			code: "BQP007",
			sql:  "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> WHERE creation_time >= TIMESTAMP '2026-01-01' |> WHERE ROW_NUMBER() OVER (ORDER BY job_id) = 1;",
			want: 0,
		},
		{
			name: "bqp007_positive_pipe_order_by_non_analytic_before_where",
			code: "BQP007",
			sql:  "FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT |> ORDER BY job_id |> WHERE creation_time >= TIMESTAMP '2026-01-01';",
			want: 0,
		},
		{
			name: "bqm002_pipe_extend_struct_d_shadows_outer_d",
			code: "BQM002",
			sql:  "SELECT (FROM (SELECT 'a' AS txt) |> EXTEND STRUCT('b' AS x) AS d |> SELECT AI.GENERATE(d.x).result) FROM feedback AS d;",
			want: 0,
		},
		{
			name: "bqm002_pipe_select_struct_d_shadows_outer_d",
			code: "BQM002",
			sql:  "SELECT (FROM (SELECT 'a' AS txt) |> SELECT STRUCT('b' AS x) AS d |> SELECT AI.GENERATE(d.x).result) FROM feedback AS d;",
			want: 0,
		},
		{
			name: "bqm002_classic_select_struct_d_shadows_outer_d",
			code: "BQM002",
			sql:  "SELECT (SELECT AI.GENERATE(d.x).result FROM (SELECT STRUCT('b' AS x) AS d)) FROM feedback AS d;",
			want: 0,
		},
		{
			name: "bqm002_positive_correlates_to_outer_d",
			code: "BQM002",
			sql:  "SELECT (FROM (SELECT 'a' AS txt) |> SELECT 1 AS one |> SELECT AI.GENERATE(d.txt).result) FROM feedback AS d;",
			want: 1,
		},
	}

	hybrid := []string{"BQP004", "BQP006", "BQC001", "BQC003", "BQM002"}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dAST, cErr := lUnres.Check(t.Context(), tc.sql, linter.CheckOptions{Filename: "wave16.sql"})
			require.NoError(t, cErr, tc.sql)
			dRes, cErr := lRes.Check(t.Context(), tc.sql, linter.CheckOptions{Filename: "wave16.sql"})
			require.NoError(t, cErr, tc.sql)

			assert.Equal(t, tc.want, countDiagCode(dAST, tc.code), "AST %s mismatch for %s: %+v", tc.code, tc.sql, dAST)
			assert.Equal(t, tc.want, countDiagCode(dRes, tc.code), "Resolved %s mismatch for %s: %+v", tc.code, tc.sql, dRes)

			for _, hCode := range hybrid {
				assert.LessOrEqual(t, countDiagCode(dRes, hCode), countDiagCode(dAST, hCode), "TierHybrid violated for %s on %s", hCode, tc.sql)
			}
		})
	}
}

func TestM1LinterWave17Regressions(t *testing.T) {
	t.Parallel()

	store := setupLinterTestStore(t)
	addTbl := func(ref catalog.TableRef, cols []catalog.ColumnMeta) {
		meta := &catalog.TableMeta{
			Ref:    ref,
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
	addTbl(
		catalog.TableRef{Project: "proj", Dataset: "ds", Table: "feedback"},
		[]catalog.ColumnMeta{
			{Name: "id", Type: "INT64", Mode: catalog.ModeNullable},
			{Name: "txt", Type: "STRING", Mode: catalog.ModeNullable},
		},
	)
	addTbl(
		catalog.TableRef{Project: "proj", Dataset: "ds", Table: "other_tbl"},
		[]catalog.ColumnMeta{
			{Name: "id", Type: "INT64", Mode: catalog.ModeNullable},
			{Name: "x", Type: "INT64", Mode: catalog.ModeNullable},
			{Name: "txt", Type: "STRING", Mode: catalog.ModeNullable},
		},
	)
	addTbl(
		catalog.TableRef{Project: "proj", Dataset: "ds", Table: "struct_tbl"},
		[]catalog.ColumnMeta{
			{Name: "id", Type: "INT64", Mode: catalog.ModeNullable},
			{Name: "txt", Type: "STRING", Mode: catalog.ModeNullable},
			structDCol,
		},
	)
	addTbl(
		catalog.TableRef{Project: "proj", Dataset: "ds", Table: "t_with_d"},
		[]catalog.ColumnMeta{
			{Name: "id", Type: "INT64", Mode: catalog.ModeNullable},
			{Name: "other", Type: "STRING", Mode: catalog.ModeNullable},
			structDCol,
		},
	)

	lUnres, err := linter.New(linter.WithResolve(bqconfig.ResolveModeFalse))
	require.NoError(t, err)
	t.Cleanup(func() { _ = lUnres.Close() })

	lRes, err := linter.New(linter.WithStore(store), linter.WithResolve(bqconfig.ResolveModeTrue))
	require.NoError(t, err)
	t.Cleanup(func() { _ = lRes.Close() })

	cases := []struct {
		name string
		sql  string
		want int
	}{
		// reviewer_r17_2 Finding 1 (6 reproducers -> 1 BQM002)
		{
			name: "edge_pipe_as_d_then_pipe_select_star_correlates",
			sql:  "SELECT (FROM (SELECT 'a' AS y) |> AS d |> SELECT * |> SELECT AI.GENERATE(d.txt).result) FROM feedback AS d;",
			want: 1,
		},
		{
			name: "edge_derived_as_d_select_star_correlates",
			sql:  "SELECT (SELECT AI.GENERATE(d.txt).result FROM (SELECT * FROM (SELECT 'a' AS y) AS d)) FROM feedback AS d;",
			want: 1,
		},
		{
			name: "edge_cte_filtered_other_as_d_select_star_correlates",
			sql:  "WITH c AS (SELECT * FROM other_tbl AS d WHERE d.id > 0) SELECT (SELECT AI.GENERATE(d.txt).result FROM c) FROM feedback AS d;",
			want: 1,
		},
		{
			name: "edge_pipe_filtered_other_as_d_select_star_correlates",
			sql:  "SELECT (FROM other_tbl AS d |> WHERE d.id > 0 |> SELECT * |> SELECT AI.GENERATE(d.txt).result) FROM feedback AS d;",
			want: 1,
		},
		{
			name: "edge_unnest_struct_select_star_correlates",
			sql:  "SELECT (SELECT AI.GENERATE(d.txt).result FROM (SELECT * FROM UNNEST([STRUCT('b' AS y)]) AS d)) FROM feedback AS d;",
			want: 1,
		},
		{
			name: "pipe_join_as_d_then_pipe_select_star_correlates",
			sql:  "SELECT (FROM (SELECT 'a' AS y) |> JOIN (SELECT 'b' AS z) AS d ON TRUE |> SELECT * |> SELECT AI.GENERATE(d.txt).result) FROM feedback AS d;",
			want: 1,
		},
		// reviewer_r17_2 Finding 2 (3 reproducers -> 0 BQM002)
		{
			name: "filtered_pipe_set_id_struct_from_opaque_tbl",
			sql:  "SELECT (FROM other_tbl |> WHERE id > 0 |> SET id = STRUCT('b' AS x) |> SELECT AI.GENERATE(id.x).result) FROM feedback AS id;",
			want: 0,
		},
		{
			name: "filtered_select_star_replace_id_struct_from_opaque_tbl",
			sql:  "SELECT (SELECT AI.GENERATE(id.x).result FROM (SELECT * REPLACE (STRUCT('b' AS x) AS id) FROM other_tbl WHERE id > 0)) FROM feedback AS id;",
			want: 0,
		},
		{
			name: "filtered_join_using_d_with_t_with_d",
			sql:  "SELECT (SELECT AI.GENERATE(d.x).result FROM t_with_d AS a JOIN t_with_d AS b USING (d) WHERE a.id > 0 AND b.id > 0) FROM feedback AS d;",
			want: 0,
		},
		// challenger_r17_2 Findings 1-4 (8 reproducers -> 0 BQM002)
		{
			name: "pipe_set_struct_d_on_filtered_base_table",
			sql:  "SELECT (FROM struct_tbl |> WHERE id > 0 |> SET d = STRUCT('b' AS x) |> SELECT AI.GENERATE(d.x).result) FROM feedback AS d;",
			want: 0,
		},
		{
			name: "pipe_select_star_replace_struct_d_on_filtered_base_table",
			sql:  "SELECT (FROM struct_tbl |> WHERE id > 0 |> SELECT * REPLACE(STRUCT('c' AS x) AS d) |> SELECT AI.GENERATE(d.x).result) FROM feedback AS d;",
			want: 0,
		},
		{
			name: "classic_select_star_replace_struct_d_on_filtered_base_table",
			sql:  "SELECT (SELECT AI.GENERATE(d.x).result FROM (SELECT * REPLACE(STRUCT('c' AS x) AS d) FROM struct_tbl WHERE id > 0)) FROM feedback AS d;",
			want: 0,
		},
		{
			name: "classic_dot_star_replace_struct_d_on_filtered_base_table",
			sql:  "SELECT (SELECT AI.GENERATE(d.x).result FROM (SELECT s.* REPLACE(STRUCT('c' AS x) AS d) FROM struct_tbl AS s WHERE s.id > 0)) FROM feedback AS d;",
			want: 0,
		},
		{
			name: "pipe_pivot_produces_struct_d",
			sql:  "SELECT (FROM (SELECT 'a' AS k, STRUCT('b' AS x) AS s) |> PIVOT(ANY_VALUE(s) FOR k IN ('a' AS d)) |> SELECT AI.GENERATE(d.x).result) FROM feedback AS d;",
			want: 0,
		},
		{
			name: "pipe_unpivot_produces_struct_d",
			sql:  "SELECT (FROM (SELECT STRUCT('b' AS x) AS s1, STRUCT('c' AS x) AS s2) |> UNPIVOT(d FOR k IN (s1, s2)) |> SELECT AI.GENERATE(d.x).result) FROM feedback AS d;",
			want: 0,
		},
		{
			name: "classic_pivot_produces_struct_d",
			sql:  "SELECT (SELECT AI.GENERATE(d.x).result FROM (SELECT 'a' AS k, STRUCT('b' AS x) AS s) PIVOT(ANY_VALUE(s) FOR k IN ('a' AS d))) FROM feedback AS d;",
			want: 0,
		},
		{
			name: "classic_unpivot_produces_struct_d",
			sql:  "SELECT (SELECT AI.GENERATE(d.x).result FROM (SELECT STRUCT('b' AS x) AS s1, STRUCT('c' AS x) AS s2) UNPIVOT(d FOR k IN (s1, s2))) FROM feedback AS d;",
			want: 0,
		},
		// Positive controls (-> 1 BQM002)
		{
			name: "positive_pipe_pivot_other_correlates",
			sql:  "SELECT (FROM (SELECT 'a' AS k, STRUCT('b' AS x) AS s) |> PIVOT(ANY_VALUE(s) FOR k IN ('a' AS other)) |> SELECT AI.GENERATE(d.txt).result) FROM feedback AS d;",
			want: 1,
		},
		{
			name: "positive_pipe_unpivot_other_correlates",
			sql:  "SELECT (FROM (SELECT STRUCT('b' AS x) AS s1, STRUCT('c' AS x) AS s2) |> UNPIVOT(val FOR k IN (s1, s2)) |> SELECT AI.GENERATE(d.txt).result) FROM feedback AS d;",
			want: 1,
		},
		{
			name: "positive_pipe_set_other_correlates",
			sql:  "SELECT (FROM other_tbl |> WHERE id > 0 |> SET x = 9 |> SELECT AI.GENERATE(d.txt).result) FROM feedback AS d;",
			want: 1,
		},
		{
			name: "positive_select_star_replace_other_correlates",
			sql:  "SELECT (SELECT AI.GENERATE(d.txt).result FROM (SELECT * REPLACE(9 AS x) FROM other_tbl WHERE id > 0)) FROM feedback AS d;",
			want: 1,
		},
		{
			name: "positive_join_using_other_correlates",
			sql:  "SELECT (SELECT AI.GENERATE(d.txt).result FROM other_tbl AS a JOIN other_tbl AS b USING (x) WHERE a.id > 0 AND b.id > 0) FROM feedback AS d;",
			want: 1,
		},
	}

	hybrid := []string{"BQP004", "BQP006", "BQC001", "BQC003", "BQM002"}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dAST, cErr := lUnres.Check(t.Context(), tc.sql, linter.CheckOptions{Filename: "wave17.sql"})
			require.NoError(t, cErr, tc.sql)
			dRes, cErr := lRes.Check(t.Context(), tc.sql, linter.CheckOptions{Filename: "wave17.sql"})
			require.NoError(t, cErr, tc.sql)

			assert.Equal(t, tc.want, countDiagCode(dAST, "BQM002"), "AST BQM002 mismatch for %s: %+v", tc.sql, dAST)
			assert.Equal(t, tc.want, countDiagCode(dRes, "BQM002"), "Resolved BQM002 mismatch for %s: %+v", tc.sql, dRes)

			for _, hCode := range hybrid {
				assert.LessOrEqual(t, countDiagCode(dRes, hCode), countDiagCode(dAST, hCode), "TierHybrid violated for %s on %s", hCode, tc.sql)
			}
		})
	}
}

func TestM1LinterWave20DMLWhereRegressions(t *testing.T) {
	t.Parallel()

	store := setupLinterTestStore(t)
	addTbl := func(name string, cols []catalog.ColumnMeta, partField string) {
		meta := &catalog.TableMeta{
			Ref:    catalog.TableRef{Project: "proj", Dataset: "ds", Table: name},
			Type:   catalog.TableTypeTable,
			Schema: cols,
		}
		if partField != "" {
			meta.TimePartitioning = &catalog.TimePartitioning{Type: "DAY", Field: partField}
		}
		meta.Normalize(meta.Ref)
		store.PutTable(meta)
	}
	addTbl("opt_orders", []catalog.ColumnMeta{
		{Name: "order_id", Type: "INT64", Mode: catalog.ModeRequired},
		{Name: "order_ts", Type: "TIMESTAMP", Mode: catalog.ModeRequired},
		{Name: "order_date", Type: "STRING", Mode: catalog.ModeNullable},
		{Name: "status", Type: "STRING", Mode: catalog.ModeNullable},
	}, "order_ts")
	addTbl("other_tbl", []catalog.ColumnMeta{
		{Name: "id", Type: "INT64", Mode: catalog.ModeNullable},
		{Name: "txt", Type: "STRING", Mode: catalog.ModeNullable},
	}, "")

	lUnres, err := linter.New(linter.WithResolve(bqconfig.ResolveModeFalse))
	require.NoError(t, err)
	t.Cleanup(func() { _ = lUnres.Close() })

	lRes, err := linter.New(linter.WithStore(store), linter.WithResolve(bqconfig.ResolveModeTrue))
	require.NoError(t, err)
	t.Cleanup(func() { _ = lRes.Close() })

	cases := []struct {
		name    string
		sql     string
		code    string
		wantAST int
		wantRes int
	}{
		{
			name:    "bqp006_truncate_where_non_sargable",
			sql:     "TRUNCATE TABLE proj.ds.opt_orders WHERE UNIX_SECONDS(order_ts) > 1700000000;",
			code:    "BQP006",
			wantAST: 1,
			wantRes: 0,
		},
		{
			name:    "bqp002_truncate_where_non_sargable",
			sql:     "TRUNCATE TABLE proj.ds.opt_orders WHERE UNIX_SECONDS(order_ts) > 1700000000;",
			code:    "BQP002",
			wantAST: 0,
			wantRes: 1,
		},
		{
			name:    "bqp006_delete_where_non_sargable",
			sql:     "DELETE FROM proj.ds.opt_orders WHERE UNIX_SECONDS(order_ts) > 1700000000;",
			code:    "BQP006",
			wantAST: 1,
			wantRes: 0,
		},
		{
			name:    "bqp002_delete_where_non_sargable",
			sql:     "DELETE FROM proj.ds.opt_orders WHERE UNIX_SECONDS(order_ts) > 1700000000;",
			code:    "BQP002",
			wantAST: 0,
			wantRes: 1,
		},
		{
			name:    "bqp006_update_where_non_sargable",
			sql:     "UPDATE proj.ds.opt_orders SET status = 'X' WHERE UNIX_SECONDS(order_ts) > 1700000000;",
			code:    "BQP006",
			wantAST: 1,
			wantRes: 0,
		},
		{
			name:    "bqp002_update_where_non_sargable",
			sql:     "UPDATE proj.ds.opt_orders SET status = 'X' WHERE UNIX_SECONDS(order_ts) > 1700000000;",
			code:    "BQP002",
			wantAST: 0,
			wantRes: 1,
		},
		{
			name:    "bqp006_merge_on_non_sargable",
			sql:     "MERGE INTO proj.ds.opt_orders AS t USING proj.ds.other_tbl AS s ON UNIX_SECONDS(t.order_ts) > 1700000000 AND t.order_id = s.id WHEN MATCHED THEN UPDATE SET status = s.txt;",
			code:    "BQP006",
			wantAST: 1,
			wantRes: 0,
		},
		{
			name:    "bqp006_truncate_where_sargable",
			sql:     "TRUNCATE TABLE proj.ds.opt_orders WHERE DATE(order_ts) = DATE '2026-03-01';",
			code:    "BQP006",
			wantAST: 0,
			wantRes: 0,
		},
		{
			name:    "bqp006_delete_where_sargable",
			sql:     "DELETE FROM proj.ds.opt_orders WHERE DATE(order_ts) = DATE '2026-03-01';",
			code:    "BQP006",
			wantAST: 0,
			wantRes: 0,
		},
		{
			name:    "bqp006_update_set_non_sargable_where_sargable",
			sql:     "UPDATE proj.ds.opt_orders SET status = CAST(UNIX_SECONDS(order_ts) AS STRING) WHERE DATE(order_ts) = DATE '2026-03-01';",
			code:    "BQP006",
			wantAST: 0,
			wantRes: 0,
		},
		{
			name:    "bqm002_truncate_where_unbounded_ai",
			sql:     "TRUNCATE TABLE proj.ds.opt_orders WHERE AI.GENERATE_BOOL(status).result;",
			code:    "BQM002",
			wantAST: 1,
			wantRes: 1,
		},
		{
			name:    "bqm002_delete_where_unbounded_ai",
			sql:     "DELETE FROM proj.ds.opt_orders WHERE AI.GENERATE_BOOL(status).result;",
			code:    "BQM002",
			wantAST: 1,
			wantRes: 1,
		},
		{
			name:    "bqm002_update_where_unbounded_ai",
			sql:     "UPDATE proj.ds.opt_orders SET status = 'X' WHERE AI.GENERATE_BOOL(status).result;",
			code:    "BQM002",
			wantAST: 1,
			wantRes: 1,
		},
		{
			name:    "bqm002_update_set_and_where_unbounded_ai",
			sql:     "UPDATE proj.ds.opt_orders SET status = AI.GENERATE(status).result WHERE AI.GENERATE_BOOL(status).result;",
			code:    "BQM002",
			wantAST: 2,
			wantRes: 2,
		},
		{
			name:    "bqm002_delete_where_bounded_ai",
			sql:     "DELETE FROM proj.ds.opt_orders WHERE order_date = '2025-01-01' AND AI.GENERATE_BOOL(status).result;",
			code:    "BQM002",
			wantAST: 0,
			wantRes: 0,
		},
		{
			name:    "bqm002_update_where_bounded_ai",
			sql:     "UPDATE proj.ds.opt_orders SET status = 'X' WHERE order_date = '2025-01-01' AND AI.GENERATE_BOOL(status).result;",
			code:    "BQM002",
			wantAST: 0,
			wantRes: 0,
		},
		{
			name:    "bqm002_update_set_ai_with_bounded_where",
			sql:     "UPDATE proj.ds.opt_orders SET status = AI.GENERATE(status).result WHERE order_date = '2025-01-01';",
			code:    "BQM002",
			wantAST: 0,
			wantRes: 0,
		},
		{
			name:    "bqm002_merge_when_not_matched_by_source_unbounded_ai",
			sql:     "MERGE INTO proj.ds.opt_orders AS t USING proj.ds.other_tbl AS s ON t.order_id = s.id WHEN NOT MATCHED BY SOURCE AND AI.GENERATE_BOOL(t.status).result THEN DELETE;",
			code:    "BQM002",
			wantAST: 1,
			wantRes: 1,
		},
		{
			name:    "bqm002_merge_matched_update_set_ai_bounded",
			sql:     "MERGE INTO proj.ds.opt_orders AS t USING proj.ds.other_tbl AS s ON t.order_id = s.id WHEN MATCHED THEN UPDATE SET status = AI.GENERATE(t.status).result;",
			code:    "BQM002",
			wantAST: 0,
			wantRes: 0,
		},
		{
			name:    "bqm002_merge_when_not_matched_insert_ai_unfiltered_source",
			sql:     "MERGE INTO proj.ds.opt_orders AS t USING proj.ds.other_tbl AS s ON t.order_id = s.id WHEN NOT MATCHED THEN INSERT (order_id, status) VALUES (s.id, AI.GENERATE(s.txt).result);",
			code:    "BQM002",
			wantAST: 1,
			wantRes: 1,
		},
		{
			name:    "bqm002_merge_when_not_matched_by_target_and_ai_unfiltered_source",
			sql:     "MERGE INTO proj.ds.opt_orders AS t USING proj.ds.other_tbl AS s ON t.order_id = s.id WHEN NOT MATCHED BY TARGET AND AI.GENERATE_BOOL(s.txt).result THEN INSERT (order_id, status) VALUES (s.id, s.txt);",
			code:    "BQM002",
			wantAST: 1,
			wantRes: 1,
		},
		{
			name:    "bqm002_merge_when_not_matched_bounded_subquery_source",
			sql:     "MERGE INTO proj.ds.opt_orders AS t USING (SELECT id, txt FROM proj.ds.other_tbl WHERE id > 0) AS s ON t.order_id = s.id WHEN NOT MATCHED THEN INSERT (order_id, status) VALUES (s.id, AI.GENERATE(s.txt).result);",
			code:    "BQM002",
			wantAST: 0,
			wantRes: 0,
		},
		{
			name:    "bqm002_merge_when_not_matched_by_target_bounded_guard",
			sql:     "MERGE INTO proj.ds.opt_orders AS t USING proj.ds.other_tbl AS s ON t.order_id = s.id WHEN NOT MATCHED BY TARGET AND s.id > 0 AND AI.GENERATE_BOOL(s.txt).result THEN INSERT (order_id, status) VALUES (s.id, s.txt);",
			code:    "BQM002",
			wantAST: 0,
			wantRes: 0,
		},
		{
			name:    "bqm002_merge_when_not_matched_bounded_guard_insert_ai",
			sql:     "MERGE INTO proj.ds.opt_orders AS t USING proj.ds.other_tbl AS s ON t.order_id = s.id WHEN NOT MATCHED AND s.id > 0 THEN INSERT (order_id, status) VALUES (s.id, AI.GENERATE(s.txt).result);",
			code:    "BQM002",
			wantAST: 0,
			wantRes: 0,
		},
	}

	hybrid := []string{"BQP004", "BQP006", "BQC001", "BQC003", "BQM002"}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dAST, cErr := lUnres.Check(t.Context(), tc.sql, linter.CheckOptions{Filename: "wave20.sql"})
			require.NoError(t, cErr, tc.sql)
			dRes, cErr := lRes.Check(t.Context(), tc.sql, linter.CheckOptions{Filename: "wave20.sql"})
			require.NoError(t, cErr, tc.sql)

			assert.Equal(t, tc.wantAST, countDiagCode(dAST, tc.code), "AST %s mismatch for %s: %+v", tc.code, tc.sql, dAST)
			assert.Equal(t, tc.wantRes, countDiagCode(dRes, tc.code), "Resolved %s mismatch for %s: %+v", tc.code, tc.sql, dRes)

			for _, hCode := range hybrid {
				astLocs := diagLocationSet(dAST, hCode)
				resLocs := diagLocationSet(dRes, hCode)
				assert.LessOrEqual(t, len(resLocs), len(astLocs), "TierHybrid count violated for %s on %s", hCode, tc.sql)
				for loc := range resLocs {
					assert.Contains(t, astLocs, loc, "TierHybrid location-set inclusion violated for %s on %s", hCode, tc.sql)
				}
			}
		})
	}
}

func diagLocationSet(diags []linter.Diagnostic, code string) map[[4]int]struct{} {
	out := make(map[[4]int]struct{})
	for _, d := range diags {
		if d.Code == code {
			key := [4]int{d.Range.Start.Line, d.Range.Start.Character, d.Range.End.Line, d.Range.End.Character}
			out[key] = struct{}{}
		}
	}

	return out
}
