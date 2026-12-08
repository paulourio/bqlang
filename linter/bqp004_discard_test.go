package linter_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/linter"
)

func setupBQP004DiscardStore(t *testing.T) *catalog.Store {
	t.Helper()

	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "proj"
	opts.DefaultDataset = "ds"
	opts.BigQueryAPIEnabled = false
	opts.CacheDir = ""

	store, err := catalog.NewStore(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	put := func(name string, tableType catalog.TableType, cols []catalog.ColumnMeta) {
		meta := &catalog.TableMeta{
			Ref:    catalog.TableRef{Project: "proj", Dataset: "ds", Table: name},
			Type:   tableType,
			Schema: cols,
		}
		if tableType == catalog.TableTypeExternal {
			meta.ExternalDataConfig = &catalog.ExternalDataConfiguration{
				SourceFormat: "PARQUET",
				SourceUris:   []string{"gs://bucket/raw/*.parquet"},
			}
		}
		meta.Normalize(meta.Ref)
		store.PutTable(meta)
	}

	put("wide_users", catalog.TableTypeTable, []catalog.ColumnMeta{
		{Name: "user_id", Type: "INT64", Mode: catalog.ModeRequired},
		{Name: "country", Type: "STRING", Mode: catalog.ModeNullable},
		{Name: "email", Type: "STRING", Mode: catalog.ModeNullable},
		{Name: "active", Type: "BOOL", Mode: catalog.ModeNullable},
		{Name: "tags", Type: "STRING", Mode: catalog.ModeRepeated},
	})

	put("two_col", catalog.TableTypeTable, []catalog.ColumnMeta{
		{Name: "a", Type: "INT64", Mode: catalog.ModeRequired},
		{Name: "b", Type: "STRING", Mode: catalog.ModeNullable},
	})

	put("orders", catalog.TableTypeTable, []catalog.ColumnMeta{
		{Name: "order_id", Type: "INT64", Mode: catalog.ModeRequired},
		{Name: "user_id", Type: "INT64", Mode: catalog.ModeRequired},
		{Name: "amount", Type: "FLOAT64", Mode: catalog.ModeNullable},
	})

	put("ext_raw", catalog.TableTypeExternal, []catalog.ColumnMeta{
		{Name: "id", Type: "INT64", Mode: catalog.ModeRequired},
		{Name: "payload", Type: "STRING", Mode: catalog.ModeNullable},
	})

	return store
}

func checkBQP004Only(t *testing.T, store *catalog.Store, resolve bqconfig.ResolveMode, sql string, opts bqconfig.RuleOptions) []linter.Diagnostic {
	t.Helper()

	lintOpts := bqconfig.DefaultLintOptions()
	lintOpts.Select = []string{"BQP004"}
	if opts != nil {
		lintOpts.Rules = map[string]bqconfig.RuleOptions{"BQP004": opts}
	}

	var lOpts []linter.Option
	if store != nil {
		lOpts = append(lOpts, linter.WithStore(store))
	}
	lOpts = append(lOpts,
		linter.WithResolve(resolve),
		linter.WithClientConfig(lintOpts, bqconfig.LintDefinedFields{Select: true, Rules: opts != nil}, nil, bqconfig.LSPDefinedFields{}),
	)

	l, err := linter.New(lOpts...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })

	diags, err := l.Check(t.Context(), sql, linter.CheckOptions{Filename: "bqp004_discard.sql"})
	require.NoError(t, err)

	var out []linter.Diagnostic
	for _, d := range diags {
		if d.Code == "BQP004" {
			out = append(out, d)
		}
	}

	return out
}

func TestBQP004DiscardedColumnsAndPersistedOutputs(t *testing.T) {
	t.Parallel()

	store := setupBQP004DiscardStore(t)

	type testCase struct {
		name        string
		sql         string
		wantAST     int
		wantRes     int
		wantFixText string // non-empty asserts resolved quick-fix NewText; "-" asserts no fix
	}

	cases := []testCase{
		// Top-level queries returning all columns: NOT flagged.
		{
			name:    "top-level SELECT * returns all columns",
			sql:     "SELECT * FROM wide_users;",
			wantAST: 0,
			wantRes: 0,
		},
		{
			name:    "top-level SELECT * with WHERE returns all columns",
			sql:     "SELECT * FROM wide_users WHERE active;",
			wantAST: 0,
			wantRes: 0,
		},
		{
			name:    "top-level qualified SELECT u.* returns all columns",
			sql:     "SELECT u.*, o.amount FROM wide_users AS u JOIN orders AS o ON u.user_id = o.user_id;",
			wantAST: 0,
			wantRes: 0,
		},
		{
			name:    "pass-through CTE returning all columns at top level",
			sql:     "WITH base AS (SELECT * FROM wide_users WHERE active) SELECT * FROM base;",
			wantAST: 0,
			wantRes: 0,
		},
		{
			name:    "pass-through derived table returning all columns at top level",
			sql:     "SELECT * FROM (SELECT * FROM wide_users WHERE active) AS u;",
			wantAST: 0,
			wantRes: 0,
		},
		{
			name:    "pass-through pipe returning all columns at top level",
			sql:     "FROM wide_users |> SELECT * |> WHERE active;",
			wantAST: 0,
			wantRes: 0,
		},
		{
			name:    "whole-row TO_JSON(u) reads every column",
			sql:     "WITH u AS (SELECT * FROM wide_users) SELECT TO_JSON(u) FROM u;",
			wantAST: 0,
			wantRes: 0,
		},
		{
			name:    "SELECT DISTINCT * uses every column for deduplication",
			sql:     "WITH u AS (SELECT DISTINCT * FROM wide_users) SELECT user_id FROM u;",
			wantAST: 0,
			wantRes: 0,
		},
		{
			name:    "UNION DISTINCT uses every column for set equality",
			sql:     "WITH u AS (SELECT * FROM wide_users UNION DISTINCT SELECT * FROM wide_users) SELECT user_id FROM u;",
			wantAST: 0,
			wantRes: 0,
		},

		// Persisted outputs: ALWAYS flagged (with full schema expansion).
		{
			name:        "CREATE TABLE AS SELECT * flagged with full expansion",
			sql:         "CREATE TABLE proj.ds.dst AS SELECT * FROM two_col;",
			wantAST:     1,
			wantRes:     1,
			wantFixText: "a, b",
		},
		{
			name:        "CREATE VIEW AS SELECT * flagged with full expansion",
			sql:         "CREATE VIEW proj.ds.v AS SELECT * FROM two_col;",
			wantAST:     1,
			wantRes:     1,
			wantFixText: "a, b",
		},
		{
			name:        "CREATE MATERIALIZED VIEW AS SELECT * flagged",
			sql:         "CREATE MATERIALIZED VIEW proj.ds.mv AS SELECT * FROM two_col;",
			wantAST:     1,
			wantRes:     1,
			wantFixText: "a, b",
		},
		{
			name:        "INSERT INTO SELECT * flagged",
			sql:         "INSERT INTO proj.ds.two_col SELECT * FROM two_col;",
			wantAST:     1,
			wantRes:     1,
			wantFixText: "a, b",
		},
		{
			name:        "CREATE TABLE AS pass-through CTE SELECT * flagged",
			sql:         "CREATE TABLE proj.ds.dst AS WITH base AS (SELECT * FROM two_col) SELECT * FROM base;",
			wantAST:     1,
			wantRes:     1,
			wantFixText: "a, b",
		},

		// Narrowed CTEs: flagged with narrowed quick-fix!
		{
			name:        "CTE SELECT * narrowed by outer SELECT expands to used columns only",
			sql:         "WITH base AS (SELECT * FROM wide_users) SELECT user_id, country FROM base;",
			wantAST:     1,
			wantRes:     1,
			wantFixText: "user_id, country",
		},
		{
			name:        "CTE SELECT * keeps columns referenced in outer WHERE and QUALIFY",
			sql:         "WITH base AS (SELECT * FROM wide_users) SELECT user_id FROM base WHERE active QUALIFY ROW_NUMBER() OVER (PARTITION BY country ORDER BY user_id) = 1;",
			wantAST:     1,
			wantRes:     1,
			wantFixText: "user_id, country, active",
		},
		{
			name:        "CTE SELECT * drops columns only used in CTE own WHERE clause",
			sql:         "WITH base AS (SELECT * FROM wide_users WHERE active) SELECT user_id FROM base;",
			wantAST:     1,
			wantRes:     1,
			wantFixText: "user_id",
		},
		{
			name:        "transitive CTE chain propagates used columns",
			sql:         "WITH a AS (SELECT * FROM wide_users), b AS (SELECT * FROM a) SELECT user_id FROM b;",
			wantAST:     1,
			wantRes:     1,
			wantFixText: "user_id",
		},
		{
			name:        "multi-consumer CTE unions used columns across all consumers",
			sql:         "WITH a AS (SELECT * FROM wide_users) SELECT CAST(user_id AS STRING) FROM a UNION ALL SELECT country FROM a;",
			wantAST:     1,
			wantRes:     1,
			wantFixText: "user_id, country",
		},
		{
			name:    "multi-consumer CTE where one consumer returns * is not flagged",
			sql:     "WITH a AS (SELECT * FROM wide_users) SELECT user_id FROM a UNION ALL SELECT user_id FROM (SELECT * FROM a);",
			wantAST: 1,
			wantRes: 1,
		},
		{
			name:    "whole-row select of CTE alias alongside another column is not flagged",
			sql:     "WITH u AS (SELECT * FROM two_col) SELECT u, b FROM u;",
			wantAST: 0,
			wantRes: 0,
		},
		{
			name:    "CTE with all schema columns used is flagged in AST and suppressed when resolved",
			sql:     "WITH base AS (SELECT * FROM two_col) SELECT a, b FROM base;",
			wantAST: 1,
			wantRes: 0,
		},
		{
			name:        "CTE narrowed with UNNEST keeps array column",
			sql:         "WITH a AS (SELECT * FROM wide_users) SELECT a.user_id, tag FROM a, UNNEST(a.tags) AS tag;",
			wantAST:     1,
			wantRes:     1,
			wantFixText: "user_id, tags",
		},
		{
			name:        "CTE with SELECT * REPLACE keeps replacement expression when used",
			sql:         "WITH a AS (SELECT * REPLACE(UPPER(country) AS country) FROM wide_users) SELECT user_id, country FROM a;",
			wantAST:     1,
			wantRes:     1,
			wantFixText: "user_id, UPPER(country) AS country",
		},
		{
			name:        "CTE with SELECT * REPLACE omits unused replaced column",
			sql:         "WITH a AS (SELECT * REPLACE(UPPER(country) AS country) FROM wide_users) SELECT user_id FROM a;",
			wantAST:     1,
			wantRes:     1,
			wantFixText: "user_id",
		},
		{
			name:        "CTE with qualified u.* in JOIN narrows to only used columns of u",
			sql:         "WITH j AS (SELECT u.*, o.amount FROM wide_users AS u JOIN orders AS o ON u.user_id = o.user_id) SELECT country, amount FROM j;",
			wantAST:     1,
			wantRes:     1,
			wantFixText: "u.country",
		},
		{
			name:        "CTE with downstream SELECT * EXCEPT flags without broken narrowing fix",
			sql:         "WITH a AS (SELECT * FROM wide_users) SELECT * EXCEPT(email) FROM a;",
			wantAST:     1,
			wantRes:     1,
			wantFixText: "-",
		},

		// Derived tables.
		{
			name:        "derived table SELECT * narrowed by outer SELECT",
			sql:         "SELECT u.user_id FROM (SELECT * FROM wide_users WHERE active) AS u;",
			wantAST:     1,
			wantRes:     1,
			wantFixText: "user_id",
		},
		{
			name:        "derived table SELECT * with COUNT(*) flags without empty fix",
			sql:         "SELECT COUNT(*) AS n FROM (SELECT * FROM wide_users);",
			wantAST:     1,
			wantRes:     1,
			wantFixText: "-",
		},

		// Pipe syntax.
		{
			name:        "pipe SELECT * followed by |> WHERE and |> SELECT narrows to used cols",
			sql:         "FROM wide_users |> WHERE email IS NOT NULL |> SELECT * |> WHERE active |> SELECT user_id;",
			wantAST:     1,
			wantRes:     1,
			wantFixText: "user_id, active",
		},
		{
			name:        "pipe SELECT * followed by |> AGGREGATE narrows to aggregated and grouped cols",
			sql:         "FROM wide_users |> SELECT * |> AGGREGATE COUNT(user_id) AS n GROUP BY country;",
			wantAST:     1,
			wantRes:     1,
			wantFixText: "user_id, country",
		},
		{
			name:        "pipe SELECT * followed by |> DROP flags without broken fix",
			sql:         "FROM wide_users |> SELECT * |> DROP email;",
			wantAST:     1,
			wantRes:     1,
			wantFixText: "-",
		},
		{
			name:        "pipe SELECT * followed by |> RENAME keeps renamed source column",
			sql:         "FROM wide_users |> SELECT * |> RENAME country AS region |> SELECT user_id, region;",
			wantAST:     1,
			wantRes:     1,
			wantFixText: "user_id, country",
		},
		{
			name:        "classic SELECT * followed by pipe |> SELECT narrows",
			sql:         "SELECT * FROM wide_users |> SELECT user_id;",
			wantAST:     1,
			wantRes:     1,
			wantFixText: "user_id",
		},

		// Script & BEGIN...END CREATE TEMP TABLE tracking.
		{
			name:        "script CREATE TEMP TABLE narrowed by later SELECT expands to used cols",
			sql:         "CREATE TEMP TABLE tmp AS SELECT * FROM wide_users;\nSELECT user_id FROM tmp;",
			wantAST:     1,
			wantRes:     1,
			wantFixText: "user_id",
		},
		{
			name:    "script CREATE TEMP TABLE returned in full by later SELECT * is clean",
			sql:     "CREATE TEMP TABLE tmp AS SELECT * FROM wide_users;\nSELECT * FROM tmp;",
			wantAST: 0,
			wantRes: 0,
		},
		{
			name:    "script CREATE TEMP TABLE where all schema columns are used suppresses in resolved",
			sql:     "CREATE TEMP TABLE tmp AS SELECT * FROM two_col;\nSELECT a, b FROM tmp;",
			wantAST: 1,
			wantRes: 0,
		},
		{
			name:        "standalone unreferenced CREATE TEMP TABLE AS SELECT * flagged like CTAS",
			sql:         "CREATE TEMP TABLE tmp AS SELECT * FROM two_col;",
			wantAST:     1,
			wantRes:     1,
			wantFixText: "a, b",
		},
		{
			name:        "BEGIN END block CREATE TEMP TABLE narrowed by later SELECT",
			sql:         "BEGIN CREATE TEMP TABLE tmp AS SELECT * FROM wide_users; SELECT user_id FROM tmp; END;",
			wantAST:     1,
			wantRes:     1,
			wantFixText: "user_id",
		},
		{
			name:    "BEGIN END block CREATE TEMP TABLE returned in full is clean",
			sql:     "BEGIN CREATE TEMP TABLE tmp AS SELECT * FROM wide_users; SELECT * FROM tmp; END;",
			wantAST: 0,
			wantRes: 0,
		},

		// External table yields to BQP005 when resolved.
		{
			name:    "external table in CTAS yields from BQP004 to BQP005 when resolved",
			sql:     "CREATE TABLE proj.ds.dst AS SELECT * FROM ext_raw;",
			wantAST: 1,
			wantRes: 0,
		},

		// Extra edge cases: sibling computed cols, intermediate narrowing, correlated subqueries,
		// pipe SET, MERGE, UPDATE, EXPORT DATA, unused CTE, and temp-table redefinition.
		{
			name:        "sibling computed column in CTE does not pull unused base column into fix",
			sql:         "WITH a AS (SELECT *, UPPER(country) AS c_up FROM wide_users) SELECT user_id, c_up FROM a;",
			wantAST:     1,
			wantRes:     1,
			wantFixText: "user_id",
		},
		{
			name:        "intermediate CTE narrowing keeps column required by intermediate CTE",
			sql:         "WITH a AS (SELECT * FROM wide_users), b AS (SELECT user_id FROM a) SELECT COUNT(*) FROM b;",
			wantAST:     1,
			wantRes:     1,
			wantFixText: "user_id",
		},
		{
			name:        "correlated subquery keeps outer referenced column",
			sql:         "WITH a AS (SELECT * FROM wide_users) SELECT a.user_id FROM a WHERE EXISTS (SELECT 1 FROM orders AS o WHERE o.user_id = a.user_id AND a.country = 'US');",
			wantAST:     1,
			wantRes:     1,
			wantFixText: "user_id, country",
		},
		{
			name:        "pipe |> SET keeps mutated column in upstream SELECT *",
			sql:         "FROM wide_users |> SELECT * |> SET country = UPPER(country) |> SELECT user_id;",
			wantAST:     1,
			wantRes:     1,
			wantFixText: "user_id, country",
		},
		{
			name:        "MERGE USING derived table expands to only referenced source columns",
			sql:         "MERGE INTO orders AS t USING (SELECT * FROM wide_users) AS s ON t.user_id = s.user_id WHEN MATCHED THEN UPDATE SET amount = 0;",
			wantAST:     1,
			wantRes:     1,
			wantFixText: "user_id",
		},
		{
			name:        "UPDATE FROM derived table expands to only referenced source columns",
			sql:         "UPDATE orders AS t SET amount = 0 FROM (SELECT * FROM wide_users) AS s WHERE t.user_id = s.user_id;",
			wantAST:     1,
			wantRes:     1,
			wantFixText: "user_id",
		},
		{
			name:        "EXPORT DATA AS SELECT * flagged with full expansion",
			sql:         "EXPORT DATA OPTIONS(uri='gs://b/*.parquet', format='PARQUET') AS SELECT * FROM two_col;",
			wantAST:     1,
			wantRes:     1,
			wantFixText: "a, b",
		},
		{
			name:        "unused CTE SELECT * flags without broken empty fix",
			sql:         "WITH a AS (SELECT * FROM wide_users) SELECT order_id FROM orders;",
			wantAST:     1,
			wantRes:     1,
			wantFixText: "-",
		},
		{
			name:        "temp table recreated before later SELECT * still flags first CREATE TEMP TABLE",
			sql:         "CREATE TEMP TABLE tmp AS SELECT * FROM two_col;\nCREATE OR REPLACE TEMP TABLE tmp AS SELECT 1 AS x;\nSELECT * FROM tmp;",
			wantAST:     1,
			wantRes:     1,
			wantFixText: "a, b",
		},
		{
			name:    "noqa suppresses script CREATE TEMP TABLE BQP004",
			sql:     "CREATE TEMP TABLE tmp AS SELECT * FROM wide_users; -- noqa: BQP004\nSELECT user_id FROM tmp;",
			wantAST: 0,
			wantRes: 0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			astDiags := checkBQP004Only(t, nil, bqconfig.ResolveModeFalse, tc.sql, nil)
			assert.Len(t, astDiags, tc.wantAST, "AST BQP004 mismatch for %s", tc.sql)

			resDiags := checkBQP004Only(t, store, bqconfig.ResolveModeTrue, tc.sql, nil)
			assert.Len(t, resDiags, tc.wantRes, "Resolved BQP004 mismatch for %s", tc.sql)

			// Hybrid monotonicity: resolved findings never exceed AST findings.
			assert.LessOrEqual(t, len(resDiags), len(astDiags), "Hybrid monotonicity violated for %s", tc.sql)

			if tc.wantRes == 1 && tc.wantFixText != "" {
				if tc.wantFixText == "-" {
					assert.Empty(t, resDiags[0].Fixes, "expected no quick-fix for %s", tc.sql)
				} else {
					require.Len(t, resDiags[0].Fixes, 1, "expected 1 quick-fix for %s", tc.sql)
					assert.Equal(t, linter.ApplicabilityDisplayOnly, resDiags[0].Fixes[0].Applicability)
					require.Len(t, resDiags[0].Fixes[0].Edits, 1)
					ed := resDiags[0].Fixes[0].Edits[0]
					assert.Equal(t, tc.wantFixText, ed.NewText)

					// Apply the quick-fix and verify the rewritten SQL has no syntax,
					// semantic, or BQP004 errors.
					rewritten := tc.sql[:ed.Start] + ed.NewText + tc.sql[ed.End:]
					afterDiags := checkBQP004AndCompiler(t, store, rewritten)
					assert.Empty(t, afterDiags, "rewritten SQL %q should be clean, got %+v", rewritten, afterDiags)
				}
			}
		})
	}
}

func checkBQP004AndCompiler(t *testing.T, store *catalog.Store, sql string) []linter.Diagnostic {
	t.Helper()

	lintOpts := bqconfig.DefaultLintOptions()
	lintOpts.Select = []string{"BQP004"}

	l, err := linter.New(
		linter.WithStore(store),
		linter.WithResolve(bqconfig.ResolveModeTrue),
		linter.WithClientConfig(lintOpts, bqconfig.LintDefinedFields{Select: true}, nil, bqconfig.LSPDefinedFields{}),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })

	diags, err := l.Check(t.Context(), sql, linter.CheckOptions{Filename: "rewritten.sql"})
	require.NoError(t, err)

	return diags
}
