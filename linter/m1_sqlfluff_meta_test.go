package linter_test

import (
	"fmt"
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
	"github.com/paulourio/bqlang/linter"
)

func TestM1SQLFluffAndMetaRegistryProperties(t *testing.T) {
	t.Parallel()

	all := linter.Rules()
	impl := 0
	for _, m := range all {
		if m.Implemented {
			impl++
		}
	}
	assert.GreaterOrEqual(t, impl, 36, "3 M0 + 16 M1.1 + 17 M1.2 = 36 rules must stay implemented; later milestones add more")

	al04, ok := linter.LookupRule("AL04")
	require.True(t, ok)
	assert.True(t, al04.Implemented)
	assert.Equal(t, bqconfig.SeverityError, al04.DefaultSeverity)

	cv05, ok := linter.LookupRule("CV05")
	require.True(t, ok)
	assert.True(t, cv05.Implemented)
	assert.Equal(t, bqconfig.SeverityError, cv05.DefaultSeverity)

	for _, code := range []string{"BQL001", "BQL002"} {
		m, found := linter.LookupRule(code)
		require.True(t, found, code)
		assert.True(t, m.Implemented, code)
		assert.True(t, m.DefaultEnabled, code)
		assert.NotZero(t, m.RequiredTokens, code)
	}

	bql1, _ := linter.LookupRule("BQL001")
	assert.Contains(t, bql1.Tags, linter.TagUnnecessary)
	assert.Equal(t, linter.ApplicabilitySafe, bql1.Fixability)

	bql2, _ := linter.LookupRule("BQL002")
	assert.Equal(t, linter.ApplicabilityNone, bql2.Fixability)
}

func TestBQL001AndBQL002DirectivesAndFixCleanup(t *testing.T) {
	t.Parallel()

	l, err := linter.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })

	t.Run("mixed known unused and unknown codes emit BQL001 and BQL002 without self-suppression", func(t *testing.T) {
		t.Parallel()

		sql := "SELECT user_id FROM users -- noqa: BQP004, FAKE999, BQL001, BQL002\n"
		diags, checkErr := l.Check(t.Context(), sql, linter.CheckOptions{Filename: "mixed_noqa.sql"})
		require.NoError(t, checkErr)

		var bql1, bql2 []linter.Diagnostic
		for _, d := range diags {
			switch d.Code {
			case "BQL001":
				bql1 = append(bql1, d)
			case "BQL002":
				bql2 = append(bql2, d)
			}
		}

		require.Len(t, bql2, 1)
		assert.Nil(t, bql2[0].NoqaEdit)
		assert.Empty(t, bql2[0].Fixes)

		// BQP004, BQL001, BQL002 are all unused (BQL001/BQL002 are non-suppressible).
		require.Len(t, bql1, 3)
		for _, d := range bql1 {
			assert.Contains(t, d.RuleTags, linter.TagUnnecessary)
			assert.Nil(t, d.NoqaEdit)
			require.Len(t, d.Fixes, 1)
			assert.Equal(t, linter.ApplicabilitySafe, d.Fixes[0].Applicability)
		}
	})

	t.Run("statement and script suppressions are marked used and do not emit BQL001", func(t *testing.T) {
		t.Parallel()

		sql := strings.Join([]string{
			"-- bqlint: ignore-next-line CV04",
			"SELECT COUNT(1) AS cnt FROM users;",
			"-- noqa: disable=CV05",
			"SELECT user_id FROM users WHERE country = NULL;",
			"-- noqa: enable=CV05",
		}, "\n") + "\n"

		diags, checkErr := l.Check(t.Context(), sql, linter.CheckOptions{Filename: "used_noqa.sql"})
		require.NoError(t, checkErr)
		assert.Empty(t, diags)
	})

	t.Run("malformed noqa directives do not crash", func(t *testing.T) {
		t.Parallel()

		sql := strings.Join([]string{
			"SELECT user_id FROM users; -- noqa:",
			"SELECT * FROM users; -- noqa: BQP004,",
			"SELECT user_id FROM users; -- noqa: , FAKE123",
		}, "\n") + "\n"

		diags, checkErr := l.Check(t.Context(), sql, linter.CheckOptions{Filename: "malformed_noqa.sql"})
		require.NoError(t, checkErr)
		assert.Equal(t, 0, countDiagCode(diags, "syntax"))
		assert.Equal(t, 0, countDiagCode(diags, "BQP004"))
		assert.GreaterOrEqual(t, countDiagCode(diags, "BQL001"), 1)
		assert.Equal(t, 1, countDiagCode(diags, "BQL002"))
	})

	t.Run("Fix removes unused noqa and fixes ST01, ST12, AL09, CV04, JJ01 safely", func(t *testing.T) {
		t.Parallel()

		sql := "SELECT COUNT(1) AS c, user_id AS user_id, CASE WHEN user_id > 0 THEN 1 ELSE NULL END AS f FROM {{ref('users')}}; -- noqa: BQP004\nSELECT 1;;\n"
		res, fixErr := l.Fix(t.Context(), sql, linter.FixOptions{
			CheckOptions: linter.CheckOptions{Filename: "fix_m12.sql.j2"},
		})
		require.NoError(t, fixErr)
		assert.True(t, res.Changed)
		assert.NotContains(t, res.Source, "noqa")
		assert.NotContains(t, res.Source, "COUNT(1)")
		assert.NotContains(t, res.Source, "user_id AS user_id")
		assert.NotContains(t, res.Source, "ELSE NULL")
		assert.NotContains(t, res.Source, ";;")
		assert.Contains(t, res.Source, "{{ ref('users') }}")
		assert.Empty(t, res.Remaining)
	})

	t.Run("Fix with UnsafeFixes removes multi-CTE ST03 and converts CV05", func(t *testing.T) {
		t.Parallel()

		sql := "WITH u1 AS (SELECT 1 AS a), u2 AS (SELECT 2 AS b) SELECT user_id FROM users WHERE country = NULL;\n"
		res, fixErr := l.Fix(t.Context(), sql, linter.FixOptions{
			CheckOptions: linter.CheckOptions{Filename: "unsafe_m12.sql"},
			UnsafeFixes:  true,
		})
		require.NoError(t, fixErr)
		assert.True(t, res.Changed)
		assert.NotContains(t, res.Source, "WITH")
		assert.Contains(t, res.Source, "country IS NULL")
		assert.Empty(t, res.Remaining)
	})
}

func TestTierHybridPerSpanMonotonicityM12(t *testing.T) {
	t.Parallel()

	store := setupLinterTestStore(t)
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

	lUnres, err := linter.New(linter.WithResolve(bqconfig.ResolveModeFalse))
	require.NoError(t, err)
	t.Cleanup(func() { _ = lUnres.Close() })

	lRes, err := linter.New(linter.WithStore(store), linter.WithResolve(bqconfig.ResolveModeTrue))
	require.NoError(t, err)
	t.Cleanup(func() { _ = lRes.Close() })

	queries := []string{
		"SELECT 1 AS c FROM req_orders AS o;",
		"FROM req_orders AS o |> SELECT 1 AS c;",
		"SELECT o.order_id, user_id FROM orders_tbl AS o INNER JOIN req_orders AS r ON o.order_id = r.order_id WHERE r.order_ts >= TIMESTAMP '2026-01-01';",
		"SELECT o.order_id FROM orders_tbl AS o INNER JOIN req_orders AS r ON o.order_id = r.order_id WHERE r.order_ts >= TIMESTAMP '2026-01-01' ORDER BY order_ts;",
		"SELECT o.order_id FROM orders_tbl AS o INNER JOIN req_orders AS r ON o.order_id = r.order_id WHERE r.order_ts >= TIMESTAMP '2026-01-01' QUALIFY ROW_NUMBER() OVER (ORDER BY order_ts) = 1;",
		"SELECT o.order_id FROM orders_tbl AS o INNER JOIN req_orders AS r ON o.order_id = r.order_id WHERE r.order_ts >= TIMESTAMP '2026-01-01' QUALIFY ROW_NUMBER() OVER (PARTITION BY user_id ORDER BY order_ts) = 1;",
		"SELECT o.order_id, ROW_NUMBER() OVER w AS rn FROM orders_tbl AS o INNER JOIN req_orders AS r ON o.order_id = r.order_id WHERE r.order_ts >= TIMESTAMP '2026-01-01' WINDOW w AS (PARTITION BY user_id ORDER BY order_ts);",
		"FROM orders_tbl AS o |> JOIN req_orders AS r ON o.order_id = r.order_id |> WHERE r.order_ts >= TIMESTAMP '2026-01-01' |> EXTEND ROW_NUMBER() OVER (PARTITION BY user_id ORDER BY order_ts) AS rn |> SELECT o.order_id, rn;",
		"SELECT 1 AS dup, 2 AS DUP FROM req_orders WHERE order_ts >= TIMESTAMP '2026-01-01';",
		"SELECT o.order_id, o.order_id FROM orders_tbl AS o INNER JOIN req_orders AS r ON o.order_id = r.order_id WHERE r.order_ts >= TIMESTAMP '2026-01-01';",
	}

	hybridCodes := []string{"AL05", "AL08", "RF02"}
	for _, sql := range queries {
		dAST, errAST := lUnres.Check(t.Context(), sql, linter.CheckOptions{Filename: "hyb_m12.sql"})
		require.NoError(t, errAST)

		dRes, errRes := lRes.Check(t.Context(), sql, linter.CheckOptions{Filename: "hyb_m12.sql"})
		require.NoError(t, errRes)

		for _, code := range hybridCodes {
			astSpans := diagSpansForCode(dAST, code)
			resSpans := diagSpansForCode(dRes, code)
			assert.LessOrEqual(t, len(resSpans), len(astSpans), "count monotonicity violated for %s on %s", code, sql)
			for _, rs := range resSpans {
				assert.True(t, spanIncludedInAny(rs, astSpans), "per-span monotonicity violated for %s: resolved %+v not in AST %+v", code, rs, astSpans)
			}
		}
	}
}

func diagSpansForCode(diags []linter.Diagnostic, code string) []linter.Range {
	var out []linter.Range
	for _, d := range diags {
		if d.Code == code {
			out = append(out, d.Range)
		}
	}

	return out
}

func spanIncludedInAny(sub linter.Range, supers []linter.Range) bool {
	for _, sup := range supers {
		startsAfter := sub.Start.Line > sup.Start.Line ||
			(sub.Start.Line == sup.Start.Line && sub.Start.Character >= sup.Start.Character)
		endsBefore := sub.End.Line < sup.End.Line ||
			(sub.End.Line == sup.End.Line && sub.End.Character <= sup.End.Character)
		if startsAfter && endsBefore {
			return true
		}
	}

	return false
}

func setupM12RegressionStore(t *testing.T) *catalog.Store {
	t.Helper()

	store := setupLinterTestStore(t)

	usersMeta := &catalog.TableMeta{
		Ref:  catalog.TableRef{Project: "proj", Dataset: "ds", Table: "users"},
		Type: catalog.TableTypeTable,
		Schema: []catalog.ColumnMeta{
			{Name: "user_id", Type: "INT64", Mode: catalog.ModeRequired},
			{Name: "country", Type: "STRING", Mode: catalog.ModeNullable},
			{Name: "tags", Type: "STRING", Mode: catalog.ModeRepeated},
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
			{Name: "status", Type: "STRING", Mode: catalog.ModeNullable},
		},
	}
	ordersMeta.Normalize(ordersMeta.Ref)
	store.PutTable(ordersMeta)

	return store
}

func TestM12Wave1Regressions(t *testing.T) {
	t.Parallel()

	store := setupM12RegressionStore(t)

	lUnres, err := linter.New(linter.WithResolve(bqconfig.ResolveModeFalse))
	require.NoError(t, err)
	t.Cleanup(func() { _ = lUnres.Close() })

	lRes, err := linter.New(linter.WithStore(store), linter.WithResolve(bqconfig.ResolveModeTrue))
	require.NoError(t, err)
	t.Cleanup(func() { _ = lRes.Close() })

	t.Run("Bug1 AL05 UNNEST(alias.arr) is not flagged in AST or Resolved mode", func(t *testing.T) {
		t.Parallel()

		queries := []string{
			"SELECT tag FROM users AS u, UNNEST(u.tags) AS tag;\n",
			"SELECT tag FROM users AS u CROSS JOIN UNNEST(u.tags) AS tag;\n",
			"SELECT tag FROM users AS u JOIN UNNEST(u.tags) AS tag;\n",
			"FROM users AS u |> JOIN UNNEST(u.tags) AS tag |> SELECT tag;\n",
		}

		for _, sql := range queries {
			dAST, errAST := lUnres.Check(t.Context(), sql, linter.CheckOptions{Filename: "al05_unnest.sql"})
			require.NoError(t, errAST)
			assert.Equal(t, 0, countDiagCode(dAST, "AL05"), "unexpected AL05 (AST) on %s", sql)

			dRes, errRes := lRes.Check(t.Context(), sql, linter.CheckOptions{Filename: "al05_unnest.sql"})
			require.NoError(t, errRes)
			assert.Equal(t, 0, countDiagCode(dRes, "AL05"), "unexpected AL05 (Resolved) on %s", sql)
		}
	})

	t.Run("Bug2 RF02 does not attach wrong-scope alias on correlated outer ref", func(t *testing.T) {
		t.Parallel()

		sql := "WITH u_sub AS (SELECT user_id FROM users)\n" +
			"SELECT a.user_id FROM users AS a\n" +
			"WHERE EXISTS (SELECT 1 FROM u_sub AS users JOIN orders_tbl AS b ON users.user_id = b.user_id WHERE b.status = country);\n"

		diags, checkErr := lRes.Check(t.Context(), sql, linter.CheckOptions{Filename: "rf02_corr.sql"})
		require.NoError(t, checkErr)
		var rf02 []linter.Diagnostic
		for _, d := range diags {
			if d.Code == "RF02" {
				rf02 = append(rf02, d)
			}
		}
		require.Len(t, rf02, 1)
		assert.Empty(t, rf02[0].Fixes, "correlated outer ref must not attach inner alias fix")
	})

	t.Run("Bug3 I1 downgrades Safe fixes overlapping SQL or Jinja comments while keeping JJ01 and BQL001 Safe", func(t *testing.T) {
		t.Parallel()

		commentQueries := []struct {
			code string
			sql  string
			want linter.Applicability
		}{
			{code: "AL09", sql: "SELECT user_id /* keep */ AS user_id FROM users;\n", want: linter.ApplicabilityUnsafe},
			{code: "AL09", sql: "SELECT user_id AS /* keep */ user_id FROM users;\n", want: linter.ApplicabilityUnsafe},
			{code: "AL05", sql: "SELECT 1 AS c FROM users AS /* keep */ u;\n", want: linter.ApplicabilityUnsafe},
			{code: "ST01", sql: "SELECT CASE WHEN user_id > 0 THEN 1 ELSE /* keep */ NULL END AS f FROM users;\n", want: linter.ApplicabilityUnsafe},
			// Jinja comments are projected to blank spaces, so I2 blocks fixes overlapping them as DisplayOnly.
			{code: "ST01", sql: "SELECT CASE WHEN user_id > 0 THEN 1 ELSE {# keep #} NULL END AS f FROM users;\n", want: linter.ApplicabilityDisplayOnly},
		}

		for _, tc := range commentQueries {
			diags, checkErr := lRes.Check(t.Context(), tc.sql, linter.CheckOptions{Filename: "i1_comment.sql.j2"})
			require.NoError(t, checkErr)

			var matched *linter.Diagnostic
			for i := range diags {
				if diags[i].Code == tc.code {
					matched = &diags[i]

					break
				}
			}
			require.NotNil(t, matched, "expected %s on %s", tc.code, tc.sql)
			require.NotEmpty(t, matched.Fixes)
			assert.Equal(t, tc.want, matched.Fixes[0].Applicability, "expected %v for %s on %s", tc.want, tc.code, tc.sql)

			res, fixErr := lRes.Fix(t.Context(), tc.sql, linter.FixOptions{
				CheckOptions: linter.CheckOptions{Filename: "i1_comment.sql.j2"},
				UnsafeFixes:  false,
			})
			require.NoError(t, fixErr)
			assert.Contains(t, res.Source, "keep", "safe Fix must preserve comment on %s", tc.sql)
		}

		// JJ01 inside {# ... #} and BQL001 removing -- noqa remain Safe.
		jjAndNoqa := "SELECT {#bad#} user_id FROM users; -- noqa: BQP004\n"
		res, fixErr := lRes.Fix(t.Context(), jjAndNoqa, linter.FixOptions{
			CheckOptions: linter.CheckOptions{Filename: "jj01_bql001.sql.j2"},
		})
		require.NoError(t, fixErr)
		assert.True(t, res.Changed)
		assert.Contains(t, res.Source, "{# bad #}")
		assert.NotContains(t, res.Source, "noqa")
	})

	t.Run("Bug4 RF02 preserves ORDER BY and OVER (ORDER BY) under resolve=true", func(t *testing.T) {
		t.Parallel()

		sql1 := "SELECT a.user_id, country FROM users AS a INNER JOIN orders_tbl AS b ON a.user_id = b.user_id ORDER BY status;\n"
		dAST1, err := lUnres.Check(t.Context(), sql1, linter.CheckOptions{Filename: "rf02_ord1.sql"})
		require.NoError(t, err)
		dRes1, err := lRes.Check(t.Context(), sql1, linter.CheckOptions{Filename: "rf02_ord1.sql"})
		require.NoError(t, err)
		assert.Equal(t, 2, countDiagCode(dAST1, "RF02"))
		assert.Equal(t, 2, countDiagCode(dRes1, "RF02"))

		resFix, err := lRes.Fix(t.Context(), sql1, linter.FixOptions{CheckOptions: linter.CheckOptions{Filename: "rf02_ord1.sql"}})
		require.NoError(t, err)
		assert.True(t, resFix.Changed)
		assert.Contains(t, resFix.Source, "a.country")
		assert.Contains(t, resFix.Source, "ORDER BY b.status")

		sql2 := "SELECT a.user_id FROM users AS a INNER JOIN orders_tbl AS b ON a.user_id = b.user_id QUALIFY ROW_NUMBER() OVER (ORDER BY status) = 1;\n"
		dAST2, err := lUnres.Check(t.Context(), sql2, linter.CheckOptions{Filename: "rf02_ord2.sql"})
		require.NoError(t, err)
		dRes2, err := lRes.Check(t.Context(), sql2, linter.CheckOptions{Filename: "rf02_ord2.sql"})
		require.NoError(t, err)
		assert.Equal(t, 1, countDiagCode(dAST2, "RF02"))
		assert.Equal(t, 1, countDiagCode(dRes2, "RF02"))

		resFix2, err := lRes.Fix(t.Context(), sql2, linter.FixOptions{CheckOptions: linter.CheckOptions{Filename: "rf02_ord2.sql"}})
		require.NoError(t, err)
		assert.True(t, resFix2.Changed)
		assert.Contains(t, resFix2.Source, "OVER (ORDER BY b.status)")
	})

	t.Run("Bug5 RF02 AST mode exempts implicit WITH OFFSET", func(t *testing.T) {
		t.Parallel()

		for _, sql := range []string{
			"SELECT u.user_id, el, offset FROM users AS u, UNNEST(u.tags) AS el WITH OFFSET;\n",
			"SELECT u.user_id, el, offset FROM users AS u CROSS JOIN UNNEST(u.tags) AS el WITH OFFSET;\n",
		} {
			dAST, err := lUnres.Check(t.Context(), sql, linter.CheckOptions{Filename: "rf02_offset.sql"})
			require.NoError(t, err)
			assert.Equal(t, 0, countDiagCode(dAST, "RF02"), "unexpected RF02 (AST) on %s", sql)

			dRes, err := lRes.Check(t.Context(), sql, linter.CheckOptions{Filename: "rf02_offset.sql"})
			require.NoError(t, err)
			assert.Equal(t, 0, countDiagCode(dRes, "RF02"), "unexpected RF02 (Resolved) on %s", sql)
		}
	})

	t.Run("Bug6 AL04 catches MERGE, UPDATE ... FROM, and WITH OFFSET duplicate aliases", func(t *testing.T) {
		t.Parallel()

		for _, sql := range []string{
			"MERGE users AS a USING orders_tbl AS a ON a.user_id = a.order_id WHEN MATCHED THEN DELETE;\n",
			"UPDATE users AS a SET country = 'US' FROM orders_tbl AS a WHERE a.user_id = a.order_id;\n",
			"SELECT 1 FROM users AS off, UNNEST([1, 2]) AS u WITH OFFSET AS off;\n",
			"SELECT 1 FROM users AS offset, UNNEST([1, 2]) AS u WITH OFFSET;\n",
			"SELECT 1 FROM UNNEST([1, 2]) AS off WITH OFFSET AS off;\n",
		} {
			dAST, err := lUnres.Check(t.Context(), sql, linter.CheckOptions{Filename: "al04_dup.sql"})
			require.NoError(t, err)
			assert.Equal(t, 1, countDiagCode(dAST, "AL04"), "expected 1 AL04 on %s", sql)
		}

		// Valid non-duplicate MERGE / UPDATE / WITH OFFSET must remain 0 AL04.
		for _, okSQL := range []string{
			"MERGE users AS a USING (SELECT user_id FROM orders_tbl AS a) AS s ON a.user_id = s.user_id WHEN MATCHED THEN DELETE;\n",
			"UPDATE users AS a SET country = 'US' FROM orders_tbl AS b WHERE a.user_id = b.user_id;\n",
			"SELECT u.user_id, el, off FROM users AS u, UNNEST(u.tags) AS el WITH OFFSET AS off;\n",
		} {
			dAST, err := lUnres.Check(t.Context(), okSQL, linter.CheckOptions{Filename: "al04_ok.sql"})
			require.NoError(t, err)
			assert.Equal(t, 0, countDiagCode(dAST, "AL04"), "unexpected AL04 on %s", okSQL)
		}
	})
}

func TestM12Wave2Regressions(t *testing.T) {
	t.Parallel()

	store := setupM12RegressionStore(t)

	lUnres, err := linter.New(linter.WithResolve(bqconfig.ResolveModeFalse))
	require.NoError(t, err)
	t.Cleanup(func() { _ = lUnres.Close() })

	lRes, err := linter.New(linter.WithStore(store), linter.WithResolve(bqconfig.ResolveModeTrue))
	require.NoError(t, err)
	t.Cleanup(func() { _ = lRes.Close() })

	t.Run("RF02 preserves PARTITION BY in OVER, WINDOW, and Pipe EXTEND under resolve=true", func(t *testing.T) {
		t.Parallel()

		queries := []string{
			"SELECT a.user_id FROM users AS a INNER JOIN orders_tbl AS b ON a.user_id = b.user_id QUALIFY ROW_NUMBER() OVER (PARTITION BY country ORDER BY status) = 1;\n",
			"SELECT a.user_id, ROW_NUMBER() OVER w AS rn FROM users AS a INNER JOIN orders_tbl AS b ON a.user_id = b.user_id WINDOW w AS (PARTITION BY country ORDER BY status);\n",
			"FROM users AS a |> JOIN orders_tbl AS b ON a.user_id = b.user_id |> EXTEND ROW_NUMBER() OVER (PARTITION BY country ORDER BY status) AS rn |> SELECT a.user_id, rn;\n",
		}

		for _, sql := range queries {
			dAST, errAST := lUnres.Check(t.Context(), sql, linter.CheckOptions{Filename: "rf02_part.sql"})
			require.NoError(t, errAST)
			assert.Equal(t, 2, countDiagCode(dAST, "RF02"), "AST RF02 count mismatch on %s", sql)

			dRes, errRes := lRes.Check(t.Context(), sql, linter.CheckOptions{Filename: "rf02_part.sql"})
			require.NoError(t, errRes)
			assert.Equal(t, 2, countDiagCode(dRes, "RF02"), "Resolved RF02 count mismatch on %s", sql)

			resFix, fixErr := lRes.Fix(t.Context(), sql, linter.FixOptions{CheckOptions: linter.CheckOptions{Filename: "rf02_part.sql"}})
			require.NoError(t, fixErr)
			assert.True(t, resFix.Changed)
			assert.Contains(t, resFix.Source, "PARTITION BY a.country ORDER BY b.status")
			assert.Equal(t, 0, countDiagCode(resFix.Remaining, "syntax"), "syntax regression on %s -> %s", sql, resFix.Source)
			assert.Equal(t, 0, countDiagCode(resFix.Remaining, "RF02"))
		}
	})

	t.Run("RF02 exempts script DECLARE variables and Jinja expression placeholders", func(t *testing.T) {
		t.Parallel()

		scriptSQL := "DECLARE target_status STRING DEFAULT 'paid';\nSELECT a.user_id, b.order_id FROM users AS a INNER JOIN orders_tbl AS b ON a.user_id = b.user_id WHERE b.status = target_status;\n"
		dAST, errAST := lUnres.Check(t.Context(), scriptSQL, linter.CheckOptions{Filename: "rf02_script_var.sql"})
		require.NoError(t, errAST)
		assert.Equal(t, 0, countDiagCode(dAST, "RF02"))

		dRes, errRes := lRes.Check(t.Context(), scriptSQL, linter.CheckOptions{Filename: "rf02_script_var.sql"})
		require.NoError(t, errRes)
		assert.Equal(t, 0, countDiagCode(dRes, "RF02"))

		jinjaSQL := "SELECT a.user_id, {{ metric_expr }} AS m FROM users AS a INNER JOIN orders_tbl AS b ON a.user_id = b.user_id WHERE b.status = {{ target_status }};\n"
		dJAST, errJAST := lUnres.Check(t.Context(), jinjaSQL, linter.CheckOptions{Filename: "rf02_jinja_expr.sql.j2"})
		require.NoError(t, errJAST)
		assert.Equal(t, 0, countDiagCode(dJAST, "RF02"))

		dJRes, errJRes := lRes.Check(t.Context(), jinjaSQL, linter.CheckOptions{Filename: "rf02_jinja_expr.sql.j2"})
		require.NoError(t, errJRes)
		assert.Equal(t, 0, countDiagCode(dJRes, "RF02"))
	})

	t.Run("AL05 flags standalone Pipe FROM tbl AS alias without pipe AS or pipe JOIN", func(t *testing.T) {
		t.Parallel()

		for _, sql := range []string{
			"FROM users AS u |> SELECT 1 AS c;\n",
			"FROM users AS u |> WHERE user_id > 0 |> SELECT 1 AS c;\n",
		} {
			dAST, errAST := lUnres.Check(t.Context(), sql, linter.CheckOptions{Filename: "al05_pipe_from.sql"})
			require.NoError(t, errAST)
			assert.Equal(t, 1, countDiagCode(dAST, "AL05"), "expected AST AL05 on %s", sql)

			dRes, errRes := lRes.Check(t.Context(), sql, linter.CheckOptions{Filename: "al05_pipe_from.sql"})
			require.NoError(t, errRes)
			assert.Equal(t, 1, countDiagCode(dRes, "AL05"), "expected Resolved AL05 on %s", sql)

			var al05Diag *linter.Diagnostic
			for i := range dRes {
				if dRes[i].Code == "AL05" {
					al05Diag = &dRes[i]

					break
				}
			}
			require.NotNil(t, al05Diag)
			require.NotEmpty(t, al05Diag.Fixes)
			assert.Equal(t, linter.ApplicabilitySafe, al05Diag.Fixes[0].Applicability)

			resFix, fixErr := lRes.Fix(t.Context(), sql, linter.FixOptions{CheckOptions: linter.CheckOptions{Filename: "al05_pipe_from.sql"}})
			require.NoError(t, fixErr)
			assert.True(t, resFix.Changed)
			assert.Contains(t, resFix.Source, "FROM users |>")
			assert.Equal(t, 0, countDiagCode(resFix.Remaining, "syntax"))
			assert.Equal(t, 0, countDiagCode(resFix.Remaining, "AL05"))
		}

		// Pipe FROM alias used inside FROM (UNNEST/JOIN) or downstream stages must remain exempt.
		for _, okSQL := range []string{
			"FROM users AS u |> SELECT u.user_id;\n",
			"FROM users AS u, UNNEST(u.tags) AS tag |> SELECT tag;\n",
			"FROM users AS u JOIN orders_tbl AS b ON u.user_id = b.user_id |> SELECT b.order_id;\n",
		} {
			dRes, errRes := lRes.Check(t.Context(), okSQL, linter.CheckOptions{Filename: "al05_pipe_from_ok.sql"})
			require.NoError(t, errRes)
			assert.Equal(t, 0, countDiagCode(dRes, "AL05"), "unexpected AL05 on %s", okSQL)
		}
	})

	t.Run("FlagParenthesized fixes preserve valid SQL syntax across CV05, AL09, ST01, and CV04", func(t *testing.T) {
		t.Parallel()

		cases := []struct {
			name     string
			sql      string
			wantSafe string
			wantAll  string
		}{
			{
				name:     "CV05 parenthesized LHS",
				sql:      "SELECT user_id FROM users WHERE (country) = NULL;\n",
				wantSafe: "WHERE (country) = NULL",
				wantAll:  "WHERE (country) IS NULL",
			},
			{
				name:     "CV05 parenthesized NULL RHS",
				sql:      "SELECT user_id FROM users WHERE country = (NULL);\n",
				wantSafe: "WHERE country = (NULL)",
				wantAll:  "WHERE country IS NULL",
			},
			{
				name:     "CV05 NULL = parenthesized binary RHS",
				sql:      "SELECT user_id FROM users WHERE NULL = (country || 'x');\n",
				wantSafe: "WHERE NULL = (country || 'x')",
				wantAll:  "WHERE (country || 'x') IS NULL",
			},
			{
				name:     "AL09 parenthesized expr preserves explicit alias",
				sql:      "SELECT (user_id) AS user_id FROM users;\n",
				wantSafe: "SELECT (user_id) AS user_id FROM users;",
				wantAll:  "SELECT (user_id) AS user_id FROM users;",
			},
			{
				name:     "ST01 ELSE (NULL)",
				sql:      "SELECT CASE WHEN user_id > 0 THEN 1 ELSE (NULL) END AS f FROM users;\n",
				wantSafe: "THEN 1 END AS f",
				wantAll:  "THEN 1 END AS f",
			},
			{
				name:     "CV04 COUNT((1))",
				sql:      "SELECT COUNT((1)) AS n FROM users;\n",
				wantSafe: "SELECT COUNT(*) AS n FROM users;",
				wantAll:  "SELECT COUNT(*) AS n FROM users;",
			},
			{
				name:     "CV04 nested COUNT(((1)))",
				sql:      "SELECT COUNT(((1))) AS n FROM users;\n",
				wantSafe: "SELECT COUNT(*) AS n FROM users;",
				wantAll:  "SELECT COUNT(*) AS n FROM users;",
			},
		}

		for _, tc := range cases {
			safeRes, safeErr := lRes.Fix(t.Context(), tc.sql, linter.FixOptions{
				CheckOptions: linter.CheckOptions{Filename: "paren_fix.sql"},
				UnsafeFixes:  false,
			})
			require.NoError(t, safeErr, tc.name)
			assert.Contains(t, safeRes.Source, tc.wantSafe, tc.name)
			assert.Equal(t, 0, countDiagCode(safeRes.Remaining, "syntax"), "%s safe fix produced syntax error: %s", tc.name, safeRes.Source)

			unsafeRes, unsafeErr := lRes.Fix(t.Context(), tc.sql, linter.FixOptions{
				CheckOptions: linter.CheckOptions{Filename: "paren_fix.sql"},
				UnsafeFixes:  true,
			})
			require.NoError(t, unsafeErr, tc.name)
			assert.Contains(t, unsafeRes.Source, tc.wantAll, tc.name)
			assert.Equal(t, 0, countDiagCode(unsafeRes.Remaining, "syntax"), "%s unsafe fix produced syntax error: %s", tc.name, unsafeRes.Source)
		}

		// I1 comment safety holds on parenthesized COUNT(( /* keep */ 1 )).
		cmtSQL := "SELECT COUNT(( /* keep */ 1 )) AS n FROM users;\n"
		cmtRes, cmtErr := lRes.Fix(t.Context(), cmtSQL, linter.FixOptions{
			CheckOptions: linter.CheckOptions{Filename: "paren_cmt.sql"},
			UnsafeFixes:  false,
		})
		require.NoError(t, cmtErr)
		assert.False(t, cmtRes.Changed)
		assert.Contains(t, cmtRes.Source, "keep")
	})

	t.Run("CheckPrepared scans Tokens fallback when input.Tokens is nil for I1 comment protection", func(t *testing.T) {
		t.Parallel()

		require.NoError(t, wasm.Init())

		src := "SELECT user_id /* keep */ AS user_id FROM users;\n"
		pOpts, pErr := wasm.NewParserOptions()
		require.NoError(t, pErr)

		var flatAST *sqlir.FlatAST
		wasm.WithLock(func() {
			out, pErr := googlesql.ParseStatement(src, pOpts)
			require.NoError(t, pErr)
			stmt, sErr := out.Statement()
			require.NoError(t, sErr)
			tokens, mask := syntax.ScanWithFlags(src)
			flatAST, pErr = sqlir.ExtractFlatASTLocked(src, stmt, tokens, mask)
			require.NoError(t, pErr)
		})

		diags, checkErr := lUnres.CheckPrepared(t.Context(), linter.PreparedInput{
			Filename: "tokens_nil.sql",
			Source:   src,
			Statements: []linter.PreparedStatement{
				{
					ShadowSpan: syntax.ByteSpan{Start: 0, End: len(src)},
					OrigSpan:   syntax.ByteSpan{Start: 0, End: len(src)},
					SQL:        src,
					FlatAST:    flatAST,
				},
			},
		})
		require.NoError(t, checkErr)

		var al09 *linter.Diagnostic
		for i := range diags {
			if diags[i].Code == "AL09" {
				al09 = &diags[i]

				break
			}
		}
		require.NotNil(t, al09)
		require.NotEmpty(t, al09.Fixes)
		assert.Equal(t, linter.ApplicabilityUnsafe, al09.Fixes[0].Applicability, "CheckPrepared with Tokens: nil must still enforce I1 comment downgrade")
	})
}

func TestM12Wave3Regressions(t *testing.T) {
	t.Parallel()

	store := setupM12RegressionStore(t)

	lUnres, err := linter.New(linter.WithResolve(bqconfig.ResolveModeFalse))
	require.NoError(t, err)
	t.Cleanup(func() { _ = lUnres.Close() })

	lRes, err := linter.New(linter.WithStore(store), linter.WithResolve(bqconfig.ResolveModeTrue))
	require.NoError(t, err)
	t.Cleanup(func() { _ = lRes.Close() })

	t.Run("AL05 pipe and self-join collisions never corrupt SQL under Fix(UnsafeFixes: false)", func(t *testing.T) {
		t.Parallel()

		reproducers := []struct {
			name         string
			sql          string
			wantAL05Cnt  int
			wantChanged  bool
			wantContains string
		}{
			{
				name:        "pipe FROM alias colliding with downstream JOIN alias",
				sql:         "FROM users AS u |> JOIN orders_tbl AS users ON 1 = 1 |> SELECT users.order_id;\n",
				wantAL05Cnt: 1,
				wantChanged: false,
			},
			{
				name:        "pipe FROM alias colliding past WHERE with downstream JOIN alias",
				sql:         "FROM users AS u |> WHERE user_id > 0 |> JOIN orders_tbl AS users ON 1 = 1 |> SELECT users.order_id;\n",
				wantAL05Cnt: 1,
				wantChanged: false,
			},
			{
				name:        "classic self-join with both aliases unused",
				sql:         "SELECT 1 AS c FROM users AS a JOIN users AS b ON 1 = 1;\n",
				wantAL05Cnt: 2,
				wantChanged: false,
			},
			{
				name:        "pipe self-join with both aliases unused",
				sql:         "FROM users AS a |> JOIN users AS b ON 1 = 1 |> SELECT 1 AS c;\n",
				wantAL05Cnt: 2,
				wantChanged: false,
			},
			{
				name:        "symmetric pipe JOIN unused alias colliding with upstream FROM alias",
				sql:         "FROM orders_tbl AS users |> JOIN users AS u ON 1 = 1 |> SELECT users.order_id;\n",
				wantAL05Cnt: 1,
				wantChanged: false,
			},
			{
				name:        "symmetric pipe JOIN unused alias colliding with unaliased upstream FROM",
				sql:         "FROM users |> JOIN users AS b ON 1 = 1 |> SELECT users.user_id;\n",
				wantAL05Cnt: 1,
				wantChanged: false,
			},
			{
				name:        "pipe AS unused colliding with downstream JOIN",
				sql:         "FROM users |> AS u |> JOIN orders_tbl AS users ON 1 = 1 |> SELECT users.order_id;\n",
				wantAL05Cnt: 1,
				wantChanged: false,
			},
		}

		for _, tc := range reproducers {
			dAST, errAST := lUnres.Check(t.Context(), tc.sql, linter.CheckOptions{Filename: "al05_coll.sql"})
			require.NoError(t, errAST, tc.name)

			diags, checkErr := lRes.Check(t.Context(), tc.sql, linter.CheckOptions{Filename: "al05_coll.sql"})
			require.NoError(t, checkErr, tc.name)
			assert.Equal(t, 0, countDiagCode(diags, "AL04"), "%s baseline AL04", tc.name)
			assert.Equal(t, 0, countDiagCode(diags, "semantic"), "%s baseline semantic", tc.name)
			assert.Equal(t, tc.wantAL05Cnt, countDiagCode(diags, "AL05"), "%s AL05 count", tc.name)

			for _, code := range []string{"AL05", "AL08", "RF02"} {
				astSpans := diagSpansForCode(dAST, code)
				resSpans := diagSpansForCode(diags, code)
				assert.LessOrEqual(t, len(resSpans), len(astSpans), "%s %s count monotonicity", tc.name, code)
				for _, rs := range resSpans {
					assert.True(t, spanIncludedInAny(rs, astSpans), "%s %s span monotonicity", tc.name, code)
				}
			}

			for _, d := range diags {
				if d.Code == "AL05" {
					require.NotEmpty(t, d.Fixes, tc.name)
					assert.Equal(t, linter.ApplicabilityUnsafe, d.Fixes[0].Applicability, "%s must remain Unsafe", tc.name)
				}
			}

			fixRes, fixErr := lRes.Fix(t.Context(), tc.sql, linter.FixOptions{
				CheckOptions: linter.CheckOptions{Filename: "al05_coll.sql"},
				UnsafeFixes:  false,
			})
			require.NoError(t, fixErr, tc.name)
			assert.Equal(t, tc.wantChanged, fixRes.Changed, "%s Fix.Changed mismatch -> %s", tc.name, fixRes.Source)
			assert.Equal(t, 0, countDiagCode(fixRes.Remaining, "AL04"), "%s produced AL04: %s", tc.name, fixRes.Source)
			assert.Equal(t, 0, countDiagCode(fixRes.Remaining, "semantic"), "%s produced semantic: %s", tc.name, fixRes.Source)
			assert.Equal(t, 0, countDiagCode(fixRes.Remaining, "syntax"), "%s produced syntax: %s", tc.name, fixRes.Source)
		}
	})

	t.Run("AL05 non-colliding self-join and multi-stage pipe aliases remain Safe", func(t *testing.T) {
		t.Parallel()

		validCases := []struct {
			name    string
			sql     string
			wantSrc string
		}{
			{
				name:    "self-join where b is used allows Safe removal of AS a",
				sql:     "SELECT b.user_id FROM users AS a JOIN users AS b ON 1 = 1;\n",
				wantSrc: "SELECT b.user_id FROM users JOIN users AS b ON 1 = 1;\n",
			},
			{
				name:    "pipe FROM and WHERE and JOIN with distinct tables safely removes both aliases",
				sql:     "FROM users AS u |> WHERE user_id > 0 |> JOIN orders_tbl AS b ON 1 = 1 |> SELECT 1 AS c;\n",
				wantSrc: "FROM users |> WHERE user_id > 0 |> JOIN orders_tbl ON 1 = 1 |> SELECT 1 AS c;\n",
			},
			{
				name:    "pipe FROM and JOIN with distinct tables safely removes both unused aliases",
				sql:     "FROM users AS u |> JOIN orders_tbl AS b ON 1 = 1 |> SELECT 1 AS c;\n",
				wantSrc: "FROM users |> JOIN orders_tbl ON 1 = 1 |> SELECT 1 AS c;\n",
			},
			{
				name:    "pipe FROM before SELECT scope reset allows Safe removal while later JOIN uses alias users",
				sql:     "FROM users AS u |> SELECT user_id AS c |> AS s |> JOIN orders_tbl AS users ON s.c = users.user_id |> SELECT users.order_id;\n",
				wantSrc: "FROM users |> SELECT user_id AS c |> AS s |> JOIN orders_tbl AS users ON s.c = users.user_id |> SELECT users.order_id;\n",
			},
		}

		// When both pipe aliases are used in JOIN ON, 0 AL05 diagnostics are emitted.
		usedPipeJoin := "FROM users AS u |> JOIN orders_tbl AS b ON u.user_id = b.user_id |> SELECT 1 AS c;\n"
		usedDiags, usedErr := lRes.Check(t.Context(), usedPipeJoin, linter.CheckOptions{Filename: "al05_used.sql"})
		require.NoError(t, usedErr)
		assert.Equal(t, 0, countDiagCode(usedDiags, "AL05"))

		for _, tc := range validCases {
			fixRes, fixErr := lRes.Fix(t.Context(), tc.sql, linter.FixOptions{
				CheckOptions: linter.CheckOptions{Filename: "al05_safe.sql"},
				UnsafeFixes:  false,
			})
			require.NoError(t, fixErr, tc.name)
			assert.True(t, fixRes.Changed, tc.name)
			assert.Equal(t, tc.wantSrc, fixRes.Source, tc.name)
			assert.Equal(t, 0, countDiagCode(fixRes.Remaining, "AL04"), tc.name)
			assert.Equal(t, 0, countDiagCode(fixRes.Remaining, "AL05"), tc.name)
			assert.Equal(t, 0, countDiagCode(fixRes.Remaining, "semantic"), tc.name)
			assert.Equal(t, 0, countDiagCode(fixRes.Remaining, "syntax"), tc.name)
		}
	})
}

func TestM12Wave4Regressions(t *testing.T) {
	t.Parallel()

	store := setupM12RegressionStore(t)

	lUnres, err := linter.New(linter.WithResolve(bqconfig.ResolveModeFalse))
	require.NoError(t, err)
	t.Cleanup(func() { _ = lUnres.Close() })

	lRes, err := linter.New(linter.WithStore(store), linter.WithResolve(bqconfig.ResolveModeTrue))
	require.NoError(t, err)
	t.Cleanup(func() { _ = lRes.Close() })

	t.Run("AL05 and RF02 never apply conflicting fixes in the same pass under Safe or UnsafeFixes", func(t *testing.T) {
		t.Parallel()

		cases := []struct {
			name    string
			sql     string
			wantSrc string
		}{
			{
				name:    "two-table ON 1=1 with both columns unqualified",
				sql:     "SELECT country, status FROM users AS a JOIN orders_tbl AS b ON 1 = 1;\n",
				wantSrc: "SELECT a.country, b.status FROM users AS a JOIN orders_tbl AS b ON 1 = 1;\n",
			},
			{
				name:    "two-table USING(user_id) with both columns unqualified",
				sql:     "SELECT country, status FROM users AS a JOIN orders_tbl AS b USING (user_id);\n",
				wantSrc: "SELECT a.country, b.status FROM users AS a JOIN orders_tbl AS b USING (user_id);\n",
			},
			{
				name:    "two-table ON 1=1 with one qualified and one unqualified column",
				sql:     "SELECT b.order_id, country FROM users AS a JOIN orders_tbl AS b ON 1 = 1;\n",
				wantSrc: "SELECT b.order_id, a.country FROM users AS a JOIN orders_tbl AS b ON 1 = 1;\n",
			},
			{
				name:    "pipe two-table USING(user_id) with both columns unqualified",
				sql:     "FROM users AS a |> JOIN orders_tbl AS b USING (user_id) |> SELECT country, status;\n",
				wantSrc: "FROM users AS a |> JOIN orders_tbl AS b USING (user_id) |> SELECT a.country, b.status;\n",
			},
			{
				name:    "two-table USING(user_id) with three unqualified columns",
				sql:     "SELECT user_id, country, status FROM users AS a JOIN orders_tbl AS b USING (user_id);\n",
				wantSrc: "SELECT a.user_id, a.country, b.status FROM users AS a JOIN orders_tbl AS b USING (user_id);\n",
			},
			{
				name:    "three-table partial RF02 with unused 3rd alias AS c on distinct telemetry table",
				sql:     "SELECT country, status FROM users AS a JOIN orders_tbl AS b USING (user_id) JOIN telemetry AS c ON 1 = 1;\n",
				wantSrc: "SELECT a.country, b.status FROM users AS a JOIN orders_tbl AS b USING (user_id) JOIN telemetry ON 1 = 1;\n",
			},
			{
				name:    "three-table partial RF02 with unused 3rd derived subquery alias AS c",
				sql:     "SELECT country, status FROM users AS a JOIN orders_tbl AS b USING (user_id) JOIN (SELECT 1 AS x) AS c ON 1 = 1;\n",
				wantSrc: "SELECT a.country, b.status FROM users AS a JOIN orders_tbl AS b USING (user_id) JOIN (SELECT 1 AS x) ON 1 = 1;\n",
			},
		}

		for _, tc := range cases {
			dAST, errAST := lUnres.Check(t.Context(), tc.sql, linter.CheckOptions{Filename: "al05_rf02.sql"})
			require.NoError(t, errAST, tc.name)

			dRes, errRes := lRes.Check(t.Context(), tc.sql, linter.CheckOptions{Filename: "al05_rf02.sql"})
			require.NoError(t, errRes, tc.name)
			assert.Equal(t, 0, countDiagCode(dRes, "semantic"), "%s baseline semantic", tc.name)
			assert.Equal(t, 0, countDiagCode(dRes, "syntax"), "%s baseline syntax", tc.name)

			// Verify Check downgrades conflicting AL05 fixes to Unsafe while keeping TierHybrid monotonicity.
			for _, code := range []string{"AL05", "AL08", "RF02"} {
				astSpans := diagSpansForCode(dAST, code)
				resSpans := diagSpansForCode(dRes, code)
				assert.LessOrEqual(t, len(resSpans), len(astSpans), "%s %s count monotonicity", tc.name, code)
				for _, rs := range resSpans {
					assert.True(t, spanIncludedInAny(rs, astSpans), "%s %s span monotonicity", tc.name, code)
				}
			}

			rf02Aliases := make(map[string]struct{})
			for _, d := range dRes {
				if d.Code == "RF02" && len(d.Fixes) > 0 {
					for _, ed := range d.Fixes[0].Edits {
						if base, ok := strings.CutSuffix(ed.NewText, "."); ok && base != "" {
							rf02Aliases[strings.ToLower(base)] = struct{}{}
						}
					}
				}
			}
			for _, d := range dRes {
				if d.Code == "AL05" && len(d.Fixes) > 0 {
					for alias := range rf02Aliases {
						if strings.Contains(strings.ToLower(d.Message), fmt.Sprintf("%q", alias)) {
							assert.Equal(t, linter.ApplicabilityUnsafe, d.Fixes[0].Applicability, "%s AL05 for %q must be Unsafe in Check when RF02 emits %s.", tc.name, alias, alias)
						}
					}
				}
			}

			for _, unsafeFixes := range []bool{false, true} {
				fixRes, fixErr := lRes.Fix(t.Context(), tc.sql, linter.FixOptions{
					CheckOptions: linter.CheckOptions{Filename: "al05_rf02.sql"},
					UnsafeFixes:  unsafeFixes,
				})
				require.NoError(t, fixErr, "%s unsafeFixes=%v", tc.name, unsafeFixes)
				assert.True(t, fixRes.Changed, "%s unsafeFixes=%v", tc.name, unsafeFixes)
				assert.Equal(t, tc.wantSrc, fixRes.Source, "%s unsafeFixes=%v", tc.name, unsafeFixes)
				assert.Equal(t, 0, countDiagCode(fixRes.Remaining, "RF02"), "%s unsafeFixes=%v remaining RF02", tc.name, unsafeFixes)
				assert.Equal(t, 0, countDiagCode(fixRes.Remaining, "AL05"), "%s unsafeFixes=%v remaining AL05", tc.name, unsafeFixes)
				assert.Equal(t, 0, countDiagCode(fixRes.Remaining, "AL04"), "%s unsafeFixes=%v remaining AL04", tc.name, unsafeFixes)
				assert.Equal(t, 0, countDiagCode(fixRes.Remaining, "semantic"), "%s unsafeFixes=%v remaining semantic", tc.name, unsafeFixes)
				assert.Equal(t, 0, countDiagCode(fixRes.Remaining, "syntax"), "%s unsafeFixes=%v remaining syntax", tc.name, unsafeFixes)
			}
		}
	})

	t.Run("AL05 remains Safe when RF02 is disabled via config", func(t *testing.T) {
		t.Parallel()

		sql := "SELECT country, status FROM users AS a JOIN orders_tbl AS b USING (user_id);\n"
		opts := linter.CheckOptions{
			Filename:  "al05_rf02_disabled.sql",
			Overrides: &bqconfig.LintOverrides{Ignore: []string{"RF02"}},
		}

		dRes, checkErr := lRes.Check(t.Context(), sql, opts)
		require.NoError(t, checkErr)
		assert.Equal(t, 0, countDiagCode(dRes, "RF02"))
		require.Equal(t, 2, countDiagCode(dRes, "AL05"))
		for _, d := range dRes {
			if d.Code == "AL05" {
				require.NotEmpty(t, d.Fixes)
				assert.Equal(t, linter.ApplicabilitySafe, d.Fixes[0].Applicability)
			}
		}

		fixRes, fixErr := lRes.Fix(t.Context(), sql, linter.FixOptions{
			CheckOptions: opts,
			UnsafeFixes:  false,
		})
		require.NoError(t, fixErr)
		assert.True(t, fixRes.Changed)
		assert.Equal(t, "SELECT country, status FROM users JOIN orders_tbl USING (user_id);\n", fixRes.Source)
		assert.Equal(t, 0, countDiagCode(fixRes.Remaining, "AL05"))
		assert.Equal(t, 0, countDiagCode(fixRes.Remaining, "semantic"))
		assert.Equal(t, 0, countDiagCode(fixRes.Remaining, "syntax"))
	})

	t.Run("chained unused pipe AS stages never collide with downstream JOIN", func(t *testing.T) {
		t.Parallel()

		cases := []struct {
			name        string
			sql         string
			wantAL05Cnt int
			wantChanged bool
			wantSrc     string
		}{
			{
				name:        "chained AS s1 AS s2 re-exposing aliased FROM into matching JOIN alias",
				sql:         "FROM users AS u |> WHERE u.user_id > 0 |> AS s1 |> AS s2 |> JOIN orders_tbl AS u ON 1 = 1 |> SELECT u.order_id;\n",
				wantAL05Cnt: 2,
				wantChanged: false,
				wantSrc:     "FROM users AS u |> WHERE u.user_id > 0 |> AS s1 |> AS s2 |> JOIN orders_tbl AS u ON 1 = 1 |> SELECT u.order_id;\n",
			},
			{
				name:        "chained AS s1 AS s2 re-exposing unaliased FROM into matching JOIN alias",
				sql:         "FROM users |> AS s1 |> AS s2 |> JOIN orders_tbl AS users ON 1 = 1 |> SELECT users.order_id;\n",
				wantAL05Cnt: 2,
				wantChanged: false,
				wantSrc:     "FROM users |> AS s1 |> AS s2 |> JOIN orders_tbl AS users ON 1 = 1 |> SELECT users.order_id;\n",
			},
			{
				name:        "non-colliding chained AS s1 AS s2 removes both cleanly",
				sql:         "FROM users |> AS s1 |> AS s2 |> JOIN orders_tbl AS b ON 1 = 1 |> SELECT b.order_id;\n",
				wantAL05Cnt: 2,
				wantChanged: true,
				wantSrc:     "FROM users |> JOIN orders_tbl AS b ON 1 = 1 |> SELECT b.order_id;\n",
			},
			{
				name:        "unused AS s1 before used AS s2 removes s1 safely",
				sql:         "FROM users |> AS s1 |> AS s2 |> WHERE s2.user_id > 0 |> JOIN orders_tbl AS users ON 1 = 1 |> SELECT users.order_id;\n",
				wantAL05Cnt: 1,
				wantChanged: true,
				wantSrc:     "FROM users |> AS s2 |> WHERE s2.user_id > 0 |> JOIN orders_tbl AS users ON 1 = 1 |> SELECT users.order_id;\n",
			},
		}

		for _, tc := range cases {
			dAST, errAST := lUnres.Check(t.Context(), tc.sql, linter.CheckOptions{Filename: "pipe_as_chain.sql"})
			require.NoError(t, errAST, tc.name)

			dRes, errRes := lRes.Check(t.Context(), tc.sql, linter.CheckOptions{Filename: "pipe_as_chain.sql"})
			require.NoError(t, errRes, tc.name)
			assert.Equal(t, 0, countDiagCode(dRes, "AL04"), tc.name)
			assert.Equal(t, 0, countDiagCode(dRes, "semantic"), tc.name)
			assert.Equal(t, tc.wantAL05Cnt, countDiagCode(dRes, "AL05"), tc.name)

			for _, code := range []string{"AL05", "AL08", "RF02"} {
				astSpans := diagSpansForCode(dAST, code)
				resSpans := diagSpansForCode(dRes, code)
				assert.LessOrEqual(t, len(resSpans), len(astSpans), "%s %s count monotonicity", tc.name, code)
				for _, rs := range resSpans {
					assert.True(t, spanIncludedInAny(rs, astSpans), "%s %s span monotonicity", tc.name, code)
				}
			}

			fixRes, fixErr := lRes.Fix(t.Context(), tc.sql, linter.FixOptions{
				CheckOptions: linter.CheckOptions{Filename: "pipe_as_chain.sql"},
				UnsafeFixes:  false,
			})
			require.NoError(t, fixErr, tc.name)
			assert.Equal(t, tc.wantChanged, fixRes.Changed, "%s -> %s", tc.name, fixRes.Source)
			assert.Equal(t, tc.wantSrc, fixRes.Source, tc.name)
			assert.Equal(t, 0, countDiagCode(fixRes.Remaining, "AL04"), "%s produced AL04: %s", tc.name, fixRes.Source)
			assert.Equal(t, 0, countDiagCode(fixRes.Remaining, "semantic"), "%s produced semantic: %s", tc.name, fixRes.Source)
			assert.Equal(t, 0, countDiagCode(fixRes.Remaining, "syntax"), "%s produced syntax: %s", tc.name, fixRes.Source)
		}
	})

	t.Run("multi-statement AL05+RF02 reconciliation is scoped per statement", func(t *testing.T) {
		t.Parallel()

		sql := "SELECT country, status FROM users AS a JOIN orders_tbl AS b USING (user_id);\nSELECT 1 AS c FROM users AS a;\n"
		dRes, checkErr := lRes.Check(t.Context(), sql, linter.CheckOptions{Filename: "multi_stmt_al05_rf02.sql"})
		require.NoError(t, checkErr)
		require.Equal(t, 3, countDiagCode(dRes, "AL05"))

		var line1Safe, line2Safe int
		for _, d := range dRes {
			if d.Code != "AL05" || len(d.Fixes) == 0 {
				continue
			}
			if d.Range.Start.Line == 0 && d.Fixes[0].Applicability == linter.ApplicabilityUnsafe {
				line1Safe++
			}
			if d.Range.Start.Line == 1 && d.Fixes[0].Applicability == linter.ApplicabilitySafe {
				line2Safe++
			}
		}
		assert.Equal(t, 2, line1Safe, "stmt 1 AL05 aliases conflicting with RF02 must be Unsafe")
		assert.Equal(t, 1, line2Safe, "stmt 2 AL05 alias without RF02 must remain Safe")

		for _, unsafeFixes := range []bool{false, true} {
			fixRes, fixErr := lRes.Fix(t.Context(), sql, linter.FixOptions{
				CheckOptions: linter.CheckOptions{Filename: "multi_stmt_al05_rf02.sql"},
				UnsafeFixes:  unsafeFixes,
			})
			require.NoError(t, fixErr)
			assert.True(t, fixRes.Changed)
			assert.Equal(t, "SELECT a.country, b.status FROM users AS a JOIN orders_tbl AS b USING (user_id);\nSELECT 1 AS c FROM users;\n", fixRes.Source)
			assert.Empty(t, fixRes.Remaining)
		}
	})
}

func TestM12Wave5Regressions(t *testing.T) {
	t.Parallel()

	store := setupM12RegressionStore(t)

	lUnres, err := linter.New(linter.WithResolve(bqconfig.ResolveModeFalse))
	require.NoError(t, err)
	t.Cleanup(func() { _ = lUnres.Close() })

	lRes, err := linter.New(linter.WithStore(store), linter.WithResolve(bqconfig.ResolveModeTrue))
	require.NoError(t, err)
	t.Cleanup(func() { _ = lRes.Close() })

	t.Run("RF02 emits active pipe AS qualifier instead of shadowed pre-pipe FROM alias", func(t *testing.T) {
		t.Parallel()

		cases := []struct {
			name    string
			sql     string
			wantSrc string
		}{
			{
				name:    "used upstream alias AS a followed by used pipe AS s1",
				sql:     "FROM users AS a |> WHERE a.user_id > 0 |> AS s1 |> WHERE s1.user_id > 0 |> JOIN orders_tbl AS b ON s1.user_id = b.user_id |> SELECT country, status;\n",
				wantSrc: "FROM users AS a |> WHERE a.user_id > 0 |> AS s1 |> WHERE s1.user_id > 0 |> JOIN orders_tbl AS b ON s1.user_id = b.user_id |> SELECT s1.country, b.status;\n",
			},
			{
				name:    "unused upstream alias AS a followed by used pipe AS s1",
				sql:     "FROM users AS a |> AS s1 |> WHERE s1.user_id > 0 |> JOIN orders_tbl AS b ON s1.user_id = b.user_id |> SELECT country, status;\n",
				wantSrc: "FROM users |> AS s1 |> WHERE s1.user_id > 0 |> JOIN orders_tbl AS b ON s1.user_id = b.user_id |> SELECT s1.country, b.status;\n",
			},
			{
				name:    "unused AS a followed by colliding unused pipe AS s1 and RF02",
				sql:     "FROM users AS a |> AS s1 |> JOIN orders_tbl AS users ON 1 = 1 |> SELECT country, status;\n",
				wantSrc: "FROM users |> AS s1 |> JOIN orders_tbl AS users ON 1 = 1 |> SELECT s1.country, users.status;\n",
			},
			{
				name:    "unused AS a followed by chained pipe AS s1 AS s2 and RF02",
				sql:     "FROM users AS a |> AS s1 |> AS s2 |> JOIN orders_tbl AS b ON 1 = 1 |> SELECT country, status;\n",
				wantSrc: "FROM users |> AS s2 |> JOIN orders_tbl AS b ON 1 = 1 |> SELECT s2.country, b.status;\n",
			},
			{
				name:    "unused AS a followed by colliding chained pipe AS s1 AS s2 and RF02",
				sql:     "FROM users AS a |> AS s1 |> AS s2 |> JOIN orders_tbl AS users ON 1 = 1 |> SELECT country, status;\n",
				wantSrc: "FROM users |> AS s2 |> JOIN orders_tbl AS users ON 1 = 1 |> SELECT s2.country, users.status;\n",
			},
			{
				name:    "quoted case-preserving pipe AS qualifier",
				sql:     "FROM users AS a |> WHERE a.user_id > 0 |> AS `S 1` |> JOIN orders_tbl AS b ON `S 1`.user_id = b.user_id |> SELECT country, status;\n",
				wantSrc: "FROM users AS a |> WHERE a.user_id > 0 |> AS `S 1` |> JOIN orders_tbl AS b ON `S 1`.user_id = b.user_id |> SELECT `S 1`.country, b.status;\n",
			},
		}

		for _, tc := range cases {
			dAST, errAST := lUnres.Check(t.Context(), tc.sql, linter.CheckOptions{Filename: "pipe_as_rf02.sql"})
			require.NoError(t, errAST, tc.name)

			dRes, errRes := lRes.Check(t.Context(), tc.sql, linter.CheckOptions{Filename: "pipe_as_rf02.sql"})
			require.NoError(t, errRes, tc.name)
			assert.Equal(t, 0, countDiagCode(dRes, "AL04"), "%s baseline AL04", tc.name)
			assert.Equal(t, 0, countDiagCode(dRes, "semantic"), "%s baseline semantic", tc.name)
			assert.Equal(t, 0, countDiagCode(dRes, "syntax"), "%s baseline syntax", tc.name)

			for _, code := range []string{"AL05", "AL08", "RF02"} {
				astSpans := diagSpansForCode(dAST, code)
				resSpans := diagSpansForCode(dRes, code)
				assert.LessOrEqual(t, len(resSpans), len(astSpans), "%s %s count monotonicity", tc.name, code)
				for _, rs := range resSpans {
					assert.True(t, spanIncludedInAny(rs, astSpans), "%s %s span monotonicity", tc.name, code)
				}
			}

			for _, unsafeFixes := range []bool{false, true} {
				fixRes, fixErr := lRes.Fix(t.Context(), tc.sql, linter.FixOptions{
					CheckOptions: linter.CheckOptions{Filename: "pipe_as_rf02.sql"},
					UnsafeFixes:  unsafeFixes,
				})
				require.NoError(t, fixErr, "%s unsafeFixes=%v", tc.name, unsafeFixes)
				assert.True(t, fixRes.Changed, "%s unsafeFixes=%v", tc.name, unsafeFixes)
				assert.Equal(t, tc.wantSrc, fixRes.Source, "%s unsafeFixes=%v", tc.name, unsafeFixes)
				assert.Equal(t, 0, countDiagCode(fixRes.Remaining, "AL05"), "%s unsafeFixes=%v remaining AL05", tc.name, unsafeFixes)
				assert.Equal(t, 0, countDiagCode(fixRes.Remaining, "RF02"), "%s unsafeFixes=%v remaining RF02", tc.name, unsafeFixes)
				assert.Equal(t, 0, countDiagCode(fixRes.Remaining, "AL04"), "%s unsafeFixes=%v remaining AL04", tc.name, unsafeFixes)
				assert.Equal(t, 0, countDiagCode(fixRes.Remaining, "semantic"), "%s unsafeFixes=%v remaining semantic", tc.name, unsafeFixes)
				assert.Equal(t, 0, countDiagCode(fixRes.Remaining, "syntax"), "%s unsafeFixes=%v remaining syntax", tc.name, unsafeFixes)
			}
		}
	})

	t.Run("RF02 preserves SELECT pass-through columns under QUALIFY and OVER () in Resolved mode", func(t *testing.T) {
		t.Parallel()

		cases := []struct {
			name        string
			sql         string
			wantRF02Cnt int
			wantSrc     string
		}{
			{
				name:        "QUALIFY with pass-through user_id, country, status and ORDER BY order_id",
				sql:         "SELECT user_id, country, status FROM users AS a JOIN orders_tbl AS b USING (user_id) QUALIFY ROW_NUMBER() OVER (PARTITION BY country ORDER BY order_id) = 1;\n",
				wantRF02Cnt: 4,
				wantSrc:     "SELECT a.user_id, a.country, b.status FROM users AS a JOIN orders_tbl AS b USING (user_id) QUALIFY ROW_NUMBER() OVER (PARTITION BY country ORDER BY b.order_id) = 1;\n",
			},
			{
				name:        "OVER () with parenthesized pass-through (country) AS country and CASE status",
				sql:         "SELECT COUNT((1)) OVER () AS cnt, (country) AS country, CASE WHEN status = 'ok' THEN 1 END FROM users AS a JOIN orders_tbl AS b USING (user_id);\n",
				wantRF02Cnt: 2,
				wantSrc:     "SELECT COUNT(*) OVER () AS cnt, (a.country) AS country, CASE WHEN b.status = 'ok' THEN 1 END FROM users AS a JOIN orders_tbl AS b USING (user_id);\n",
			},
			{
				name:        "Pipe EXTEND ROW_NUMBER() OVER () followed by SELECT pass-through columns",
				sql:         "FROM users AS a |> JOIN orders_tbl AS b USING (user_id) |> EXTEND ROW_NUMBER() OVER () AS rn |> SELECT country, status;\n",
				wantRF02Cnt: 2,
				wantSrc:     "FROM users AS a |> JOIN orders_tbl AS b USING (user_id) |> EXTEND ROW_NUMBER() OVER () AS rn |> SELECT a.country, b.status;\n",
			},
			{
				name:        "Subquery with QUALIFY pass-through columns",
				sql:         "SELECT x.country, x.status FROM (SELECT user_id, country, status FROM users AS a JOIN orders_tbl AS b USING (user_id) QUALIFY ROW_NUMBER() OVER (PARTITION BY country ORDER BY order_id) = 1) AS x;\n",
				wantRF02Cnt: 4,
				wantSrc:     "SELECT x.country, x.status FROM (SELECT a.user_id, a.country, b.status FROM users AS a JOIN orders_tbl AS b USING (user_id) QUALIFY ROW_NUMBER() OVER (PARTITION BY country ORDER BY b.order_id) = 1) AS x;\n",
			},
			{
				name:        "CTE source with QUALIFY pass-through columns",
				sql:         "WITH u AS (SELECT user_id, country FROM users) SELECT user_id, country, status FROM u AS a JOIN orders_tbl AS b USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1;\n",
				wantRF02Cnt: 3,
				wantSrc:     "WITH u AS (SELECT user_id, country FROM users) SELECT a.user_id, a.country, b.status FROM u AS a JOIN orders_tbl AS b USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1;\n",
			},
			{
				name:        "Derived subquery renamed column with QUALIFY",
				sql:         "SELECT cty, status FROM (SELECT country AS cty, user_id FROM users) AS a JOIN orders_tbl AS b USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1;\n",
				wantRF02Cnt: 2,
				wantSrc:     "SELECT a.cty, b.status FROM (SELECT country AS cty, user_id FROM users) AS a JOIN orders_tbl AS b USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1;\n",
			},
			{
				name:        "RIGHT JOIN USING with QUALIFY disambiguates user_id to b.",
				sql:         "SELECT user_id, status FROM users AS a RIGHT JOIN orders_tbl AS b USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1;\n",
				wantRF02Cnt: 2,
				wantSrc:     "SELECT b.user_id, b.status FROM users RIGHT JOIN orders_tbl AS b USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1;\n",
			},
			{
				name:        "CURRENT_DATE niladic function with QUALIFY does not emit RF02 in Resolved mode",
				sql:         "SELECT CURRENT_DATE AS dt, country, status FROM users AS a JOIN orders_tbl AS b USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1;\n",
				wantRF02Cnt: 2,
				wantSrc:     "SELECT CURRENT_DATE AS dt, a.country, b.status FROM users AS a JOIN orders_tbl AS b USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1;\n",
			},
			{
				name:        "Scalar UNNEST column with QUALIFY remains exempt from RF02 in multi-table query",
				sql:         "SELECT tag, country, status FROM users AS a JOIN orders_tbl AS b USING (user_id) CROSS JOIN UNNEST(a.tags) AS tag QUALIFY ROW_NUMBER() OVER () = 1;\n",
				wantRF02Cnt: 2,
				wantSrc:     "SELECT tag, a.country, b.status FROM users AS a JOIN orders_tbl AS b USING (user_id) CROSS JOIN UNNEST(a.tags) AS tag QUALIFY ROW_NUMBER() OVER () = 1;\n",
			},
			{
				name:        "Pipe AS + OVER () + SELECT pass-through columns emits active pipe AS qualifier",
				sql:         "FROM users AS a |> AS s1 |> JOIN orders_tbl AS b USING (user_id) |> EXTEND ROW_NUMBER() OVER () AS rn |> SELECT country, status;\n",
				wantRF02Cnt: 2,
				wantSrc:     "FROM users |> AS s1 |> JOIN orders_tbl AS b USING (user_id) |> EXTEND ROW_NUMBER() OVER () AS rn |> SELECT s1.country, b.status;\n",
			},
		}

		for _, tc := range cases {
			dAST, errAST := lUnres.Check(t.Context(), tc.sql, linter.CheckOptions{Filename: "qualify_rf02.sql"})
			require.NoError(t, errAST, tc.name)

			dRes, errRes := lRes.Check(t.Context(), tc.sql, linter.CheckOptions{Filename: "qualify_rf02.sql"})
			require.NoError(t, errRes, tc.name)
			assert.Equal(t, 0, countDiagCode(dRes, "semantic"), "%s baseline semantic", tc.name)
			assert.Equal(t, 0, countDiagCode(dRes, "syntax"), "%s baseline syntax", tc.name)
			assert.Equal(t, tc.wantRF02Cnt, countDiagCode(dRes, "RF02"), "%s RF02 count", tc.name)

			for _, code := range []string{"AL05", "AL08", "RF02"} {
				astSpans := diagSpansForCode(dAST, code)
				resSpans := diagSpansForCode(dRes, code)
				assert.LessOrEqual(t, len(resSpans), len(astSpans), "%s %s count monotonicity", tc.name, code)
				for _, rs := range resSpans {
					assert.True(t, spanIncludedInAny(rs, astSpans), "%s %s span monotonicity", tc.name, code)
				}
			}

			for _, unsafeFixes := range []bool{false, true} {
				fixRes, fixErr := lRes.Fix(t.Context(), tc.sql, linter.FixOptions{
					CheckOptions: linter.CheckOptions{Filename: "qualify_rf02.sql"},
					UnsafeFixes:  unsafeFixes,
				})
				require.NoError(t, fixErr, "%s unsafeFixes=%v", tc.name, unsafeFixes)
				assert.True(t, fixRes.Changed, "%s unsafeFixes=%v", tc.name, unsafeFixes)
				assert.Equal(t, tc.wantSrc, fixRes.Source, "%s unsafeFixes=%v", tc.name, unsafeFixes)
				assert.Equal(t, 0, countDiagCode(fixRes.Remaining, "AL05"), "%s unsafeFixes=%v remaining AL05", tc.name, unsafeFixes)
				assert.Equal(t, 0, countDiagCode(fixRes.Remaining, "RF02"), "%s unsafeFixes=%v remaining RF02", tc.name, unsafeFixes)
				assert.Equal(t, 0, countDiagCode(fixRes.Remaining, "AL04"), "%s unsafeFixes=%v remaining AL04", tc.name, unsafeFixes)
				assert.Equal(t, 0, countDiagCode(fixRes.Remaining, "semantic"), "%s unsafeFixes=%v remaining semantic", tc.name, unsafeFixes)
				assert.Equal(t, 0, countDiagCode(fixRes.Remaining, "syntax"), "%s unsafeFixes=%v remaining syntax", tc.name, unsafeFixes)
			}
		}

		// FULL JOIN USING suppresses RF02 on coalesced user_id (no unsafe a.user_id rewrite) while qualifying country and status.
		fullJoinSQL := "SELECT user_id, country, status FROM users AS a FULL JOIN orders_tbl AS b USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1;\n"
		fullFix, fullErr := lRes.Fix(t.Context(), fullJoinSQL, linter.FixOptions{
			CheckOptions: linter.CheckOptions{Filename: "full_join_qualify.sql"},
			UnsafeFixes:  false,
		})
		require.NoError(t, fullErr)
		assert.True(t, fullFix.Changed)
		assert.Equal(t, "SELECT user_id, a.country, b.status FROM users AS a FULL JOIN orders_tbl AS b USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1;\n", fullFix.Source)
		assert.Equal(t, 0, countDiagCode(fullFix.Remaining, "RF02"))
		assert.Equal(t, 0, countDiagCode(fullFix.Remaining, "AL05"))
		assert.Equal(t, 0, countDiagCode(fullFix.Remaining, "semantic"))
		assert.Equal(t, 0, countDiagCode(fullFix.Remaining, "syntax"))

		// Mixed FULL JOIN + LEFT JOIN USING subqueries with QUALIFY stay isolated (LEFT JOIN still gets a.user_id).
		mixedSubSQL := "SELECT l.user_id, l.country, r.status FROM (SELECT user_id, country FROM users AS a FULL JOIN orders_tbl AS b USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1) AS l JOIN (SELECT user_id, status FROM users AS a LEFT JOIN orders_tbl AS b USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1) AS r USING (user_id);\n"
		mixedFix, mixedErr := lRes.Fix(t.Context(), mixedSubSQL, linter.FixOptions{
			CheckOptions: linter.CheckOptions{Filename: "mixed_sub_qualify.sql"},
			UnsafeFixes:  false,
		})
		require.NoError(t, mixedErr)
		assert.True(t, mixedFix.Changed)
		assert.Equal(t, "SELECT l.user_id, l.country, r.status FROM (SELECT user_id, a.country FROM users AS a FULL JOIN orders_tbl USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1) AS l JOIN (SELECT a.user_id, b.status FROM users AS a LEFT JOIN orders_tbl AS b USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1) AS r USING (user_id);\n", mixedFix.Source)
		assert.Equal(t, 0, countDiagCode(mixedFix.Remaining, "RF02"))
		assert.Equal(t, 0, countDiagCode(mixedFix.Remaining, "AL05"))
		assert.Equal(t, 0, countDiagCode(mixedFix.Remaining, "semantic"))
		assert.Equal(t, 0, countDiagCode(mixedFix.Remaining, "syntax"))
	})
}

func TestM12Wave6Regressions(t *testing.T) {
	t.Parallel()

	store := setupM12RegressionStore(t)
	for _, extra := range []*catalog.TableMeta{
		{
			Ref:  catalog.TableRef{Project: "proj", Dataset: "ds", Table: "telemetry"},
			Type: catalog.TableTypeTable,
			Schema: []catalog.ColumnMeta{
				{Name: "event_id", Type: "INT64", Mode: catalog.ModeRequired},
				{Name: "user_id", Type: "INT64", Mode: catalog.ModeRequired},
			},
		},
		{
			Ref:  catalog.TableRef{Project: "proj", Dataset: "ds", Table: "t1"},
			Type: catalog.TableTypeTable,
			Schema: []catalog.ColumnMeta{
				{Name: "id", Type: "INT64", Mode: catalog.ModeRequired},
				{Name: "left_only", Type: "STRING", Mode: catalog.ModeNullable},
				{Name: "shared_col", Type: "STRING", Mode: catalog.ModeNullable},
			},
		},
		{
			Ref:  catalog.TableRef{Project: "proj", Dataset: "ds", Table: "t2"},
			Type: catalog.TableTypeTable,
			Schema: []catalog.ColumnMeta{
				{Name: "id", Type: "INT64", Mode: catalog.ModeRequired},
				{Name: "right_only", Type: "STRING", Mode: catalog.ModeNullable},
				{Name: "shared_col", Type: "STRING", Mode: catalog.ModeNullable},
			},
		},
	} {
		extra.Normalize(extra.Ref)
		store.PutTable(extra)
	}

	lUnres, err := linter.New(linter.WithResolve(bqconfig.ResolveModeFalse))
	require.NoError(t, err)
	t.Cleanup(func() { _ = lUnres.Close() })

	lRes, err := linter.New(linter.WithStore(store), linter.WithResolve(bqconfig.ResolveModeTrue))
	require.NoError(t, err)
	t.Cleanup(func() { _ = lRes.Close() })

	assertMonotonicAndFixed := func(t *testing.T, name, sql, wantSrc string, wantRemRF02 int) {
		t.Helper()

		dAST, errAST := lUnres.Check(t.Context(), sql, linter.CheckOptions{Filename: "wave6_reg.sql"})
		require.NoError(t, errAST, name)

		dRes, errRes := lRes.Check(t.Context(), sql, linter.CheckOptions{Filename: "wave6_reg.sql"})
		require.NoError(t, errRes, name)
		assert.Equal(t, 0, countDiagCode(dRes, "semantic"), "%s baseline semantic", name)
		assert.Equal(t, 0, countDiagCode(dRes, "syntax"), "%s baseline syntax", name)

		for _, code := range []string{"AL05", "AL08", "RF02"} {
			astSpans := diagSpansForCode(dAST, code)
			resSpans := diagSpansForCode(dRes, code)
			assert.LessOrEqual(t, len(resSpans), len(astSpans), "%s %s count monotonicity", name, code)
			for _, rs := range resSpans {
				assert.True(t, spanIncludedInAny(rs, astSpans), "%s %s span monotonicity", name, code)
			}
		}

		for _, unsafeFixes := range []bool{false, true} {
			fixRes, fixErr := lRes.Fix(t.Context(), sql, linter.FixOptions{
				CheckOptions: linter.CheckOptions{Filename: "wave6_reg.sql"},
				UnsafeFixes:  unsafeFixes,
			})
			require.NoError(t, fixErr, "%s unsafeFixes=%v", name, unsafeFixes)
			assert.True(t, fixRes.Changed, "%s unsafeFixes=%v", name, unsafeFixes)
			assert.Equal(t, wantSrc, fixRes.Source, "%s unsafeFixes=%v", name, unsafeFixes)
			assert.Equal(t, wantRemRF02, countDiagCode(fixRes.Remaining, "RF02"), "%s unsafeFixes=%v remaining RF02", name, unsafeFixes)
			assert.Equal(t, 0, countDiagCode(fixRes.Remaining, "AL05"), "%s unsafeFixes=%v remaining AL05", name, unsafeFixes)
			assert.Equal(t, 0, countDiagCode(fixRes.Remaining, "AL04"), "%s unsafeFixes=%v remaining AL04", name, unsafeFixes)
			assert.Equal(t, 0, countDiagCode(fixRes.Remaining, "semantic"), "%s unsafeFixes=%v remaining semantic", name, unsafeFixes)
			assert.Equal(t, 0, countDiagCode(fixRes.Remaining, "syntax"), "%s unsafeFixes=%v remaining syntax", name, unsafeFixes)
		}
	}

	t.Run("Finding 1: 3-way multi-join USING inside subqueries and CTEs", func(t *testing.T) {
		t.Parallel()

		cases := []struct {
			name        string
			sql         string
			wantSrc     string
			wantRemRF02 int
		}{
			{
				name:        "subquery INNER->FULL USING preserves coalesced user_id",
				sql:         "SELECT x.user_id, x.country, x.status, x.event_id FROM (SELECT user_id, country, status, event_id FROM users AS a INNER JOIN orders_tbl AS b USING (user_id) FULL JOIN telemetry AS c USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1) AS x;\n",
				wantSrc:     "SELECT x.user_id, x.country, x.status, x.event_id FROM (SELECT user_id, a.country, b.status, c.event_id FROM users AS a INNER JOIN orders_tbl AS b USING (user_id) FULL JOIN telemetry AS c USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1) AS x;\n",
				wantRemRF02: 0,
			},
			{
				name:        "CTE INNER->FULL USING preserves coalesced user_id",
				sql:         "WITH q AS (SELECT user_id, country, status, event_id FROM users AS a INNER JOIN orders_tbl AS b USING (user_id) FULL JOIN telemetry AS c USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1) SELECT q.user_id, q.country, q.status, q.event_id FROM q;\n",
				wantSrc:     "WITH q AS (SELECT user_id, a.country, b.status, c.event_id FROM users AS a INNER JOIN orders_tbl AS b USING (user_id) FULL JOIN telemetry AS c USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1) SELECT q.user_id, q.country, q.status, q.event_id FROM q;\n",
				wantRemRF02: 0,
			},
			{
				name:        "subquery LEFT->FULL USING preserves coalesced user_id",
				sql:         "SELECT x.user_id FROM (SELECT user_id, country, status, event_id FROM users AS a LEFT JOIN orders_tbl AS b USING (user_id) FULL JOIN telemetry AS c USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1) AS x;\n",
				wantSrc:     "SELECT x.user_id FROM (SELECT user_id, a.country, b.status, c.event_id FROM users AS a LEFT JOIN orders_tbl AS b USING (user_id) FULL JOIN telemetry AS c USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1) AS x;\n",
				wantRemRF02: 0,
			},
			{
				name:        "subquery LEFT->RIGHT USING qualifies user_id with c.",
				sql:         "SELECT x.user_id FROM (SELECT user_id, country, status, event_id FROM users AS a LEFT JOIN orders_tbl AS b USING (user_id) RIGHT JOIN telemetry AS c USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1) AS x;\n",
				wantSrc:     "SELECT x.user_id FROM (SELECT c.user_id, a.country, b.status, c.event_id FROM users AS a LEFT JOIN orders_tbl AS b USING (user_id) RIGHT JOIN telemetry AS c USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1) AS x;\n",
				wantRemRF02: 0,
			},
			{
				name:        "subquery FULL->LEFT USING preserves coalesced user_id",
				sql:         "SELECT x.user_id FROM (SELECT user_id, country, status, event_id FROM users AS a FULL JOIN orders_tbl AS b USING (user_id) LEFT JOIN telemetry AS c USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1) AS x;\n",
				wantSrc:     "SELECT x.user_id FROM (SELECT user_id, a.country, b.status, c.event_id FROM users AS a FULL JOIN orders_tbl AS b USING (user_id) LEFT JOIN telemetry AS c USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1) AS x;\n",
				wantRemRF02: 0,
			},
			{
				name:        "subquery INNER->FULL and sibling INNER->LEFT with identical aliases stay isolated",
				sql:         "SELECT l.user_id, r.user_id AS r_uid FROM (SELECT user_id, country, status, event_id FROM users AS a INNER JOIN orders_tbl AS b USING (user_id) FULL JOIN telemetry AS c USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1) AS l JOIN (SELECT user_id, country, status, event_id FROM users AS a INNER JOIN orders_tbl AS b USING (user_id) LEFT JOIN telemetry AS c USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1) AS r USING (user_id);\n",
				wantSrc:     "SELECT l.user_id, r.user_id AS r_uid FROM (SELECT user_id, a.country, b.status, c.event_id FROM users AS a INNER JOIN orders_tbl AS b USING (user_id) FULL JOIN telemetry AS c USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1) AS l JOIN (SELECT a.user_id, a.country, b.status, c.event_id FROM users AS a INNER JOIN orders_tbl AS b USING (user_id) LEFT JOIN telemetry AS c USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1) AS r USING (user_id);\n",
				wantRemRF02: 0,
			},
		}

		for _, tc := range cases {
			assertMonotonicAndFixed(t, tc.name, tc.sql, tc.wantSrc, tc.wantRemRF02)
		}
	})

	t.Run("Finding 2: duplicate column names in OutputColumns do not hijack USING pass-through", func(t *testing.T) {
		t.Parallel()

		cases := []struct {
			name        string
			sql         string
			wantSrc     string
			wantRemRF02 int
		}{
			{
				name:        "FULL JOIN USING with a.user_id before bare user_id",
				sql:         "SELECT a.user_id, user_id, country, status FROM users AS a FULL JOIN orders_tbl AS b USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1;\n",
				wantSrc:     "SELECT a.user_id, user_id, a.country, b.status FROM users AS a FULL JOIN orders_tbl AS b USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1;\n",
				wantRemRF02: 0,
			},
			{
				name:        "FULL JOIN USING with b.user_id before bare user_id",
				sql:         "SELECT b.user_id, user_id, country, status FROM users AS a FULL JOIN orders_tbl AS b USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1;\n",
				wantSrc:     "SELECT b.user_id, user_id, a.country, b.status FROM users AS a FULL JOIN orders_tbl AS b USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1;\n",
				wantRemRF02: 0,
			},
			{
				name:        "LEFT JOIN USING with b.user_id before bare user_id and QUALIFY",
				sql:         "SELECT b.user_id, user_id, country, status FROM users AS a LEFT JOIN orders_tbl AS b USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1;\n",
				wantSrc:     "SELECT b.user_id, a.user_id, a.country, b.status FROM users AS a LEFT JOIN orders_tbl AS b USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1;\n",
				wantRemRF02: 0,
			},
			{
				name:        "RIGHT JOIN USING with a.user_id before bare user_id and QUALIFY",
				sql:         "SELECT a.user_id, user_id, status FROM users AS a RIGHT JOIN orders_tbl AS b USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1;\n",
				wantSrc:     "SELECT a.user_id, b.user_id, b.status FROM users AS a RIGHT JOIN orders_tbl AS b USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1;\n",
				wantRemRF02: 0,
			},
			{
				name:        "LEFT JOIN USING with b.user_id before bare user_id and OVER ()",
				sql:         "SELECT COUNT((1)) OVER () AS cnt, b.user_id, user_id, country FROM users AS a LEFT JOIN orders_tbl AS b USING (user_id);\n",
				wantSrc:     "SELECT COUNT(*) OVER () AS cnt, b.user_id, a.user_id, a.country FROM users AS a LEFT JOIN orders_tbl AS b USING (user_id);\n",
				wantRemRF02: 0,
			},
		}

		for _, tc := range cases {
			assertMonotonicAndFixed(t, tc.name, tc.sql, tc.wantSrc, tc.wantRemRF02)
		}
	})

	t.Run("Finding 3: Pipe SELECT, AGGREGATE, and EXTEND before AS s1 JOIN", func(t *testing.T) {
		t.Parallel()

		cases := []struct {
			name    string
			sql     string
			wantSrc string
		}{
			{
				name:    "Pipe SELECT before AS s1 JOIN ON s1.user_id",
				sql:     "FROM users AS a |> SELECT a.user_id, a.country |> AS s1 |> JOIN orders_tbl AS b ON s1.user_id = b.user_id |> SELECT country, status;\n",
				wantSrc: "FROM users AS a |> SELECT a.user_id, a.country |> AS s1 |> JOIN orders_tbl AS b ON s1.user_id = b.user_id |> SELECT s1.country, b.status;\n",
			},
			{
				name:    "Pipe SELECT before AS s1 JOIN ON 1 = 1 preserves AS s1",
				sql:     "FROM users AS a |> SELECT a.user_id, a.country |> AS s1 |> JOIN orders_tbl AS b ON 1 = 1 |> SELECT country, status;\n",
				wantSrc: "FROM users AS a |> SELECT a.user_id, a.country |> AS s1 |> JOIN orders_tbl AS b ON 1 = 1 |> SELECT s1.country, b.status;\n",
			},
			{
				name:    "Pipe AGGREGATE before AS s1 JOIN ON 1 = 1 preserves AS s1",
				sql:     "FROM users AS a |> AGGREGATE COUNT(*) AS cnt GROUP BY a.country |> AS s1 |> JOIN orders_tbl AS b ON 1 = 1 |> SELECT cnt, status;\n",
				wantSrc: "FROM users AS a |> AGGREGATE COUNT(*) AS cnt GROUP BY a.country |> AS s1 |> JOIN orders_tbl AS b ON 1 = 1 |> SELECT s1.cnt, b.status;\n",
			},
			{
				name:    "Pipe EXTEND before AS s1 JOIN qualifies uid2 with s1.",
				sql:     "FROM users AS a |> EXTEND a.user_id + 1 AS uid2 |> AS s1 |> JOIN orders_tbl AS b ON s1.user_id = b.user_id |> SELECT country, status, uid2;\n",
				wantSrc: "FROM users AS a |> EXTEND a.user_id + 1 AS uid2 |> AS s1 |> JOIN orders_tbl AS b ON s1.user_id = b.user_id |> SELECT s1.country, b.status, s1.uid2;\n",
			},
			{
				name:    "Pipe SELECT before AS s1 JOIN with OVER () pass-through",
				sql:     "FROM users AS a |> SELECT a.user_id, a.country |> AS s1 |> JOIN orders_tbl AS b ON 1 = 1 |> EXTEND ROW_NUMBER() OVER () AS rn |> SELECT country, status;\n",
				wantSrc: "FROM users AS a |> SELECT a.user_id, a.country |> AS s1 |> JOIN orders_tbl AS b ON 1 = 1 |> EXTEND ROW_NUMBER() OVER () AS rn |> SELECT s1.country, b.status;\n",
			},
		}

		for _, tc := range cases {
			assertMonotonicAndFixed(t, tc.name, tc.sql, tc.wantSrc, 0)
		}
	})

	t.Run("Finding 4 and 5: SELECT * EXCEPT and pipe-suffixed derived subqueries under QUALIFY and OVER ()", func(t *testing.T) {
		t.Parallel()

		cases := []struct {
			name    string
			sql     string
			wantSrc string
		}{
			{
				name:    "SELECT * EXCEPT(shared_col) subquery with QUALIFY",
				sql:     "SELECT left_only, right_only FROM (SELECT * EXCEPT(shared_col) FROM t1) AS a JOIN t2 AS b USING (id) QUALIFY ROW_NUMBER() OVER () = 1;\n",
				wantSrc: "SELECT a.left_only, b.right_only FROM (SELECT * EXCEPT(shared_col) FROM t1) AS a JOIN t2 AS b USING (id) QUALIFY ROW_NUMBER() OVER () = 1;\n",
			},
			{
				name:    "SELECT * EXCEPT(shared_col) subquery with OVER ()",
				sql:     "SELECT left_only, right_only, ROW_NUMBER() OVER () AS rn FROM (SELECT * EXCEPT(shared_col) FROM t1) AS a JOIN t2 AS b USING (id);\n",
				wantSrc: "SELECT a.left_only, b.right_only, ROW_NUMBER() OVER () AS rn FROM (SELECT * EXCEPT(shared_col) FROM t1) AS a JOIN t2 AS b USING (id);\n",
			},
			{
				name:    "SELECT * EXCEPT(shared_col) qualifies shared_col with b. under QUALIFY",
				sql:     "SELECT left_only, shared_col FROM (SELECT * EXCEPT(shared_col) FROM t1) AS a JOIN t2 AS b USING (id) QUALIFY ROW_NUMBER() OVER () = 1;\n",
				wantSrc: "SELECT a.left_only, b.shared_col FROM (SELECT * EXCEPT(shared_col) FROM t1) AS a JOIN t2 AS b USING (id) QUALIFY ROW_NUMBER() OVER () = 1;\n",
			},
			{
				name:    "Derived subquery with trailing |> EXTEND under QUALIFY",
				sql:     "SELECT x, status FROM (SELECT country FROM users |> EXTEND 1 AS x) AS a JOIN orders_tbl AS b ON 1 = 1 QUALIFY ROW_NUMBER() OVER () = 1;\n",
				wantSrc: "SELECT a.x, b.status FROM (SELECT country FROM users |> EXTEND 1 AS x) AS a JOIN orders_tbl AS b ON 1 = 1 QUALIFY ROW_NUMBER() OVER () = 1;\n",
			},
			{
				name:    "Derived subquery with trailing |> EXTEND under OVER ()",
				sql:     "SELECT x, status, ROW_NUMBER() OVER () AS rn FROM (SELECT country FROM users |> EXTEND 1 AS x) AS a JOIN orders_tbl AS b ON 1 = 1;\n",
				wantSrc: "SELECT a.x, b.status, ROW_NUMBER() OVER () AS rn FROM (SELECT country FROM users |> EXTEND 1 AS x) AS a JOIN orders_tbl AS b ON 1 = 1;\n",
			},
		}

		for _, tc := range cases {
			assertMonotonicAndFixed(t, tc.name, tc.sql, tc.wantSrc, 0)
		}
	})
}

func TestM12Wave7Regressions(t *testing.T) {
	t.Parallel()

	store := setupM12RegressionStore(t)
	for _, extra := range []*catalog.TableMeta{
		{
			Ref:  catalog.TableRef{Project: "proj", Dataset: "ds", Table: "telemetry"},
			Type: catalog.TableTypeTable,
			Schema: []catalog.ColumnMeta{
				{Name: "event_id", Type: "INT64", Mode: catalog.ModeRequired},
				{Name: "user_id", Type: "INT64", Mode: catalog.ModeRequired},
			},
		},
		{
			Ref:  catalog.TableRef{Project: "proj", Dataset: "ds", Table: "t1"},
			Type: catalog.TableTypeTable,
			Schema: []catalog.ColumnMeta{
				{Name: "id", Type: "INT64", Mode: catalog.ModeRequired},
				{Name: "left_only", Type: "STRING", Mode: catalog.ModeNullable},
				{Name: "shared_col", Type: "STRING", Mode: catalog.ModeNullable},
			},
		},
		{
			Ref:  catalog.TableRef{Project: "proj", Dataset: "ds", Table: "t2"},
			Type: catalog.TableTypeTable,
			Schema: []catalog.ColumnMeta{
				{Name: "id", Type: "INT64", Mode: catalog.ModeRequired},
				{Name: "right_only", Type: "STRING", Mode: catalog.ModeNullable},
				{Name: "shared_col", Type: "STRING", Mode: catalog.ModeNullable},
			},
		},
		{
			Ref:  catalog.TableRef{Project: "proj", Dataset: "ds", Table: "t3"},
			Type: catalog.TableTypeTable,
			Schema: []catalog.ColumnMeta{
				{Name: "id", Type: "INT64", Mode: catalog.ModeRequired},
				{Name: "extra_col", Type: "STRING", Mode: catalog.ModeNullable},
			},
		},
		{
			Ref:  catalog.TableRef{Project: "proj", Dataset: "ds", Table: "t4"},
			Type: catalog.TableTypeTable,
			Schema: []catalog.ColumnMeta{
				{Name: "id", Type: "INT64", Mode: catalog.ModeRequired},
				{Name: "tail_col", Type: "STRING", Mode: catalog.ModeNullable},
			},
		},
	} {
		extra.Normalize(extra.Ref)
		store.PutTable(extra)
	}

	lUnres, err := linter.New(linter.WithResolve(bqconfig.ResolveModeFalse))
	require.NoError(t, err)
	t.Cleanup(func() { _ = lUnres.Close() })

	lRes, err := linter.New(linter.WithStore(store), linter.WithResolve(bqconfig.ResolveModeTrue))
	require.NoError(t, err)
	t.Cleanup(func() { _ = lRes.Close() })

	assertWave7 := func(t *testing.T, name, sql, wantSrc string, wantRemRF02 int, forbidSubstrings ...string) {
		t.Helper()

		dAST, errAST := lUnres.Check(t.Context(), sql, linter.CheckOptions{Filename: "wave7_reg.sql"})
		require.NoError(t, errAST, name)

		dRes, errRes := lRes.Check(t.Context(), sql, linter.CheckOptions{Filename: "wave7_reg.sql"})
		require.NoError(t, errRes, name)
		assert.Equal(t, 0, countDiagCode(dRes, "semantic"), "%s baseline semantic", name)
		assert.Equal(t, 0, countDiagCode(dRes, "syntax"), "%s baseline syntax", name)

		for _, code := range []string{"AL05", "AL08", "RF02"} {
			astSpans := diagSpansForCode(dAST, code)
			resSpans := diagSpansForCode(dRes, code)
			assert.LessOrEqual(t, len(resSpans), len(astSpans), "%s %s count monotonicity", name, code)
			for _, rs := range resSpans {
				assert.True(t, spanIncludedInAny(rs, astSpans), "%s %s span monotonicity", name, code)
			}
		}

		for _, unsafeFixes := range []bool{false, true} {
			fixRes, fixErr := lRes.Fix(t.Context(), sql, linter.FixOptions{
				CheckOptions: linter.CheckOptions{Filename: "wave7_reg.sql"},
				UnsafeFixes:  unsafeFixes,
			})
			require.NoError(t, fixErr, "%s unsafeFixes=%v", name, unsafeFixes)
			assert.True(t, fixRes.Changed, "%s unsafeFixes=%v", name, unsafeFixes)
			assert.Equal(t, wantSrc, fixRes.Source, "%s unsafeFixes=%v", name, unsafeFixes)
			for _, bad := range forbidSubstrings {
				assert.NotContains(t, fixRes.Source, bad, "%s unsafeFixes=%v must never emit %s", name, unsafeFixes, bad)
			}
			assert.Equal(t, wantRemRF02, countDiagCode(fixRes.Remaining, "RF02"), "%s unsafeFixes=%v remaining RF02", name, unsafeFixes)
			assert.Equal(t, 0, countDiagCode(fixRes.Remaining, "AL05"), "%s unsafeFixes=%v remaining AL05", name, unsafeFixes)
			assert.Equal(t, 0, countDiagCode(fixRes.Remaining, "AL04"), "%s unsafeFixes=%v remaining AL04", name, unsafeFixes)
			assert.Equal(t, 0, countDiagCode(fixRes.Remaining, "semantic"), "%s unsafeFixes=%v remaining semantic", name, unsafeFixes)
			assert.Equal(t, 0, countDiagCode(fixRes.Remaining, "syntax"), "%s unsafeFixes=%v remaining syntax", name, unsafeFixes)
		}
	}

	t.Run("Subquery USING on LEFT, RIGHT, and LEFT->INNER JOIN never falls through to nullable side", func(t *testing.T) {
		t.Parallel()

		cases := []struct {
			name        string
			sql         string
			wantSrc     string
			wantRemRF02 int
			forbid      []string
		}{
			{
				name:    "scalar subquery LEFT JOIN USING QUALIFY",
				sql:     "SELECT user_id, event_id FROM (SELECT 1 AS user_id) AS a LEFT JOIN telemetry AS c USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1;\n",
				wantSrc: "SELECT a.user_id, c.event_id FROM (SELECT 1 AS user_id) AS a LEFT JOIN telemetry AS c USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1;\n",
				forbid:  []string{"c.user_id"},
			},
			{
				name:    "UNION ALL subquery LEFT JOIN USING QUALIFY",
				sql:     "SELECT user_id, event_id FROM (SELECT user_id FROM users UNION ALL SELECT user_id FROM orders_tbl) AS a LEFT JOIN telemetry AS c USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1;\n",
				wantSrc: "SELECT a.user_id, c.event_id FROM (SELECT user_id FROM users UNION ALL SELECT user_id FROM orders_tbl) AS a LEFT JOIN telemetry AS c USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1;\n",
				forbid:  []string{"c.user_id"},
			},
			{
				name:        "FULL JOIN subquery LEFT JOIN USING QUALIFY",
				sql:         "SELECT user_id, country, event_id FROM (SELECT user_id, country FROM users AS a FULL JOIN orders_tbl AS b USING (user_id)) AS a LEFT JOIN telemetry AS c USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1;\n",
				wantSrc:     "SELECT a.user_id, a.country, c.event_id FROM (SELECT user_id, a.country FROM users AS a FULL JOIN orders_tbl USING (user_id)) AS a LEFT JOIN telemetry AS c USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1;\n",
				wantRemRF02: 0,
				forbid:      []string{"c.user_id"},
			},
			{
				name:    "scalar subquery RIGHT JOIN USING QUALIFY",
				sql:     "SELECT user_id, country FROM users AS a RIGHT JOIN (SELECT 1 AS user_id) AS b USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1;\n",
				wantSrc: "SELECT b.user_id, a.country FROM users AS a RIGHT JOIN (SELECT 1 AS user_id) AS b USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1;\n",
				forbid:  []string{"a.user_id"},
			},
			{
				name:    "UNION ALL subquery RIGHT JOIN USING QUALIFY",
				sql:     "SELECT user_id, event_id FROM telemetry AS a RIGHT JOIN (SELECT user_id FROM users UNION ALL SELECT user_id FROM orders_tbl) AS b USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1;\n",
				wantSrc: "SELECT b.user_id, a.event_id FROM telemetry AS a RIGHT JOIN (SELECT user_id FROM users UNION ALL SELECT user_id FROM orders_tbl) AS b USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1;\n",
				forbid:  []string{"a.user_id"},
			},
			{
				name:    "scalar subquery LEFT JOIN INNER JOIN USING QUALIFY",
				sql:     "SELECT user_id, country, event_id FROM (SELECT 1 AS user_id) AS a LEFT JOIN users AS b USING (user_id) INNER JOIN telemetry AS c USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1;\n",
				wantSrc: "SELECT a.user_id, b.country, c.event_id FROM (SELECT 1 AS user_id) AS a LEFT JOIN users AS b USING (user_id) INNER JOIN telemetry AS c USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1;\n",
				forbid:  []string{"b.user_id"},
			},
			{
				name:        "scalar subquery FULL JOIN USING preserves coalesced user_id",
				sql:         "SELECT user_id, event_id FROM (SELECT 1 AS user_id) AS a FULL JOIN telemetry AS c USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1;\n",
				wantSrc:     "SELECT user_id, c.event_id FROM (SELECT 1 AS user_id) FULL JOIN telemetry AS c USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1;\n",
				wantRemRF02: 0,
				forbid:      []string{"a.user_id", "c.user_id"},
			},
			{
				name:        "unaliased scalar subquery LEFT JOIN USING stays unfixed instead of c.user_id",
				sql:         "SELECT user_id, event_id FROM (SELECT 1 AS user_id) LEFT JOIN telemetry AS c USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1;\n",
				wantSrc:     "SELECT user_id, c.event_id FROM (SELECT 1 AS user_id) LEFT JOIN telemetry AS c USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1;\n",
				wantRemRF02: 1,
				forbid:      []string{"c.user_id"},
			},
		}

		for _, tc := range cases {
			assertWave7(t, tc.name, tc.sql, tc.wantSrc, tc.wantRemRF02, tc.forbid...)
		}
	})

	t.Run("Nested RIGHT JOIN and 3-way/4-way JOIN USING chains recurse accurately", func(t *testing.T) {
		t.Parallel()

		cases := []struct {
			name        string
			sql         string
			wantSrc     string
			wantRemRF02 int
			forbid      []string
		}{
			{
				name:    "top-level RIGHT->LEFT USING + QUALIFY",
				sql:     "SELECT user_id, country, status, event_id FROM users AS a RIGHT JOIN orders_tbl AS b USING (user_id) LEFT JOIN telemetry AS c USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1;\n",
				wantSrc: "SELECT b.user_id, a.country, b.status, c.event_id FROM users AS a RIGHT JOIN orders_tbl AS b USING (user_id) LEFT JOIN telemetry AS c USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1;\n",
				forbid:  []string{"a.user_id", "c.user_id"},
			},
			{
				name:    "subquery RIGHT->LEFT USING + QUALIFY",
				sql:     "SELECT x.user_id FROM (SELECT user_id, country, status, event_id FROM users AS a RIGHT JOIN orders_tbl AS b USING (user_id) LEFT JOIN telemetry AS c USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1) AS x;\n",
				wantSrc: "SELECT x.user_id FROM (SELECT b.user_id, a.country, b.status, c.event_id FROM users AS a RIGHT JOIN orders_tbl AS b USING (user_id) LEFT JOIN telemetry AS c USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1) AS x;\n",
				forbid:  []string{"a.user_id", "c.user_id"},
			},
			{
				name:    "top-level RIGHT->LEFT USING + OVER ()",
				sql:     "SELECT user_id, country, status, event_id, ROW_NUMBER() OVER () AS rn FROM users AS a RIGHT JOIN orders_tbl AS b USING (user_id) LEFT JOIN telemetry AS c USING (user_id);\n",
				wantSrc: "SELECT b.user_id, a.country, b.status, c.event_id, ROW_NUMBER() OVER () AS rn FROM users AS a RIGHT JOIN orders_tbl AS b USING (user_id) LEFT JOIN telemetry AS c USING (user_id);\n",
				forbid:  []string{"a.user_id", "c.user_id"},
			},
			{
				name:    "subquery RIGHT->INNER USING + QUALIFY",
				sql:     "SELECT x.user_id FROM (SELECT user_id, country, status, event_id FROM users AS a RIGHT JOIN orders_tbl AS b USING (user_id) INNER JOIN telemetry AS c USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1) AS x;\n",
				wantSrc: "SELECT x.user_id FROM (SELECT b.user_id, a.country, b.status, c.event_id FROM users AS a RIGHT JOIN orders_tbl AS b USING (user_id) INNER JOIN telemetry AS c USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1) AS x;\n",
				forbid:  []string{"a.user_id"},
			},
			{
				name:    "top-level c RIGHT JOIN (a RIGHT JOIN b USING) USING + QUALIFY",
				sql:     "SELECT user_id, event_id, country, status FROM telemetry AS c RIGHT JOIN (users AS a RIGHT JOIN orders_tbl AS b USING (user_id)) USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1;\n",
				wantSrc: "SELECT b.user_id, c.event_id, a.country, b.status FROM telemetry AS c RIGHT JOIN (users AS a RIGHT JOIN orders_tbl AS b USING (user_id)) USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1;\n",
				forbid:  []string{"a.user_id", "c.user_id"},
			},
			{
				name:    "Pipe RIGHT->LEFT USING + SELECT OVER ()",
				sql:     "FROM users AS a |> RIGHT JOIN orders_tbl AS b USING (user_id) |> LEFT JOIN telemetry AS c USING (user_id) |> SELECT user_id, country, status, event_id, ROW_NUMBER() OVER () AS rn;\n",
				wantSrc: "FROM users AS a |> RIGHT JOIN orders_tbl AS b USING (user_id) |> LEFT JOIN telemetry AS c USING (user_id) |> SELECT b.user_id, a.country, b.status, c.event_id, ROW_NUMBER() OVER () AS rn;\n",
				forbid:  []string{"a.user_id", "c.user_id"},
			},
			{
				name:    "Pipe RIGHT->WHERE->LEFT USING + SELECT OVER ()",
				sql:     "FROM users AS a |> RIGHT JOIN orders_tbl AS b USING (user_id) |> WHERE b.status = 'ok' |> LEFT JOIN telemetry AS c USING (user_id) |> SELECT user_id, country, status, event_id, ROW_NUMBER() OVER () AS rn;\n",
				wantSrc: "FROM users AS a |> RIGHT JOIN orders_tbl AS b USING (user_id) |> WHERE b.status = 'ok' |> LEFT JOIN telemetry AS c USING (user_id) |> SELECT b.user_id, a.country, b.status, c.event_id, ROW_NUMBER() OVER () AS rn;\n",
				forbid:  []string{"a.user_id", "c.user_id"},
			},
			{
				name:    "FULL->INNER USING qualifies from non-FULL right branch",
				sql:     "SELECT user_id, country, status, event_id FROM users AS a FULL JOIN orders_tbl AS b USING (user_id) INNER JOIN telemetry AS c USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1;\n",
				wantSrc: "SELECT c.user_id, a.country, b.status, c.event_id FROM users AS a FULL JOIN orders_tbl AS b USING (user_id) INNER JOIN telemetry AS c USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1;\n",
				forbid:  []string{"a.user_id", "b.user_id"},
			},
			{
				name:    "FULL->INNER with nested RIGHT on right branch picks d.id not c.id",
				sql:     "SELECT id, left_only, right_only, extra_col, tail_col FROM (t1 AS a FULL JOIN t2 AS b USING (id)) INNER JOIN (t3 AS c RIGHT JOIN t4 AS d USING (id)) USING (id) QUALIFY ROW_NUMBER() OVER () = 1;\n",
				wantSrc: "SELECT d.id, a.left_only, b.right_only, c.extra_col, d.tail_col FROM (t1 AS a FULL JOIN t2 AS b USING (id)) INNER JOIN (t3 AS c RIGHT JOIN t4 AS d USING (id)) USING (id) QUALIFY ROW_NUMBER() OVER () = 1;\n",
				forbid:  []string{"a.id", "b.id", "c.id"},
			},
			{
				name:        "c RIGHT JOIN (a FULL JOIN b USING) preserves coalesced user_id",
				sql:         "SELECT user_id, event_id, country, status FROM telemetry AS c RIGHT JOIN (users AS a FULL JOIN orders_tbl AS b USING (user_id)) USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1;\n",
				wantSrc:     "SELECT user_id, c.event_id, a.country, b.status FROM telemetry AS c RIGHT JOIN (users AS a FULL JOIN orders_tbl AS b USING (user_id)) USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1;\n",
				wantRemRF02: 0,
				forbid:      []string{"a.user_id", "b.user_id", "c.user_id"},
			},
			{
				name:    "(a FULL JOIN b USING) RIGHT JOIN c USING qualifies c.user_id",
				sql:     "SELECT user_id, country, status, event_id FROM (users AS a FULL JOIN orders_tbl AS b USING (user_id)) RIGHT JOIN telemetry AS c USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1;\n",
				wantSrc: "SELECT c.user_id, a.country, b.status, c.event_id FROM (users AS a FULL JOIN orders_tbl AS b USING (user_id)) RIGHT JOIN telemetry AS c USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1;\n",
				forbid:  []string{"a.user_id", "b.user_id"},
			},
			{
				name:        "(t1 FULL JOIN t2) INNER JOIN (t3 FULL JOIN t4) preserves coalesced id",
				sql:         "SELECT id, left_only, right_only, extra_col, tail_col FROM (t1 AS a FULL JOIN t2 AS b USING (id)) INNER JOIN (t3 AS c FULL JOIN t4 AS d USING (id)) USING (id) QUALIFY ROW_NUMBER() OVER () = 1;\n",
				wantSrc:     "SELECT id, a.left_only, b.right_only, c.extra_col, d.tail_col FROM (t1 AS a FULL JOIN t2 AS b USING (id)) INNER JOIN (t3 AS c FULL JOIN t4 AS d USING (id)) USING (id) QUALIFY ROW_NUMBER() OVER () = 1;\n",
				wantRemRF02: 0,
				forbid:      []string{"a.id", "b.id", "c.id", "d.id"},
			},
			{
				name:    "non-USING inner LEFT JOIN ON inside INNER JOIN USING resolves non-nullable branch",
				sql:     "SELECT id, left_only, tail_col FROM t1 AS a LEFT JOIN (SELECT extra_col FROM t3) AS b ON a.left_only = b.extra_col INNER JOIN t4 AS c USING (id) QUALIFY ROW_NUMBER() OVER () = 1;\n",
				wantSrc: "SELECT a.id, a.left_only, c.tail_col FROM t1 AS a LEFT JOIN (SELECT extra_col FROM t3) AS b ON a.left_only = b.extra_col INNER JOIN t4 AS c USING (id) QUALIFY ROW_NUMBER() OVER () = 1;\n",
				forbid:  []string{"b.id"},
			},
			{
				name:    "non-USING inner LEFT JOIN ON with USING col only on right inside outer LEFT JOIN USING",
				sql:     "SELECT id, left_only, tail_col FROM (SELECT left_only FROM t1) AS a LEFT JOIN t3 AS b ON a.left_only = b.extra_col LEFT JOIN t4 AS c USING (id) QUALIFY ROW_NUMBER() OVER () = 1;\n",
				wantSrc: "SELECT b.id, a.left_only, c.tail_col FROM (SELECT left_only FROM t1) AS a LEFT JOIN t3 AS b ON a.left_only = b.extra_col LEFT JOIN t4 AS c USING (id) QUALIFY ROW_NUMBER() OVER () = 1;\n",
				forbid:  []string{"c.id"},
			},
		}

		for _, tc := range cases {
			assertWave7(t, tc.name, tc.sql, tc.wantSrc, tc.wantRemRF02, tc.forbid...)
		}
	})
}
