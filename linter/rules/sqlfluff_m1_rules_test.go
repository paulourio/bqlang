package rules_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/syntax"
	"github.com/paulourio/bqlang/linter/rules"
)

func runLexicalRuleOnSrc(t *testing.T, code, src string) []rules.Finding {
	t.Helper()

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
	require.NotNil(t, binding.CheckLexical)

	tokens, mask := syntax.ScanWithFlags(src)
	if !mask.Has(binding.RequiredTokens) {
		return nil
	}

	var out []rules.Finding
	ctx := &rules.LexicalContext{
		FilePath:    "test.sql.j2",
		Source:      src,
		Tokens:      tokens,
		TriggerMask: mask,
		CurrentCode: code,
		RuleOptsFn: func(string) bqconfig.RuleOptions {
			return nil
		},
		ReportFn: func(f rules.Finding) {
			if f.Code == "" {
				f.Code = code
			}

			out = append(out, f)
		},
	}
	binding.CheckLexical(ctx)

	return out
}

func setupSQLFluffM1TestStore(t *testing.T) *catalog.Store {
	t.Helper()

	store := setupM1TestStore(t)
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

func TestAliasingM1Rules(t *testing.T) {
	t.Parallel()

	store := setupSQLFluffM1TestStore(t)

	t.Run("AL04 duplicate table alias in classic FROM and Pipe JOIN", func(t *testing.T) {
		t.Parallel()

		assert.Len(t, runSingleRuleOnSQL(t, "AL04", "SELECT a.user_id FROM users AS a INNER JOIN orders_tbl AS a ON a.user_id = a.order_id;", nil, nil, nil), 1)
		assert.Len(t, runSingleRuleOnSQL(t, "AL04", "SELECT users.user_id FROM users JOIN users ON TRUE;", nil, nil, nil), 1)
		assert.Len(t, runSingleRuleOnSQL(t, "AL04", "FROM users AS a |> JOIN orders_tbl AS a ON TRUE;", nil, nil, nil), 1)
		assert.Empty(t, runSingleRuleOnSQL(t, "AL04", "SELECT a.user_id FROM users AS a INNER JOIN orders_tbl AS b ON a.user_id = b.user_id;", nil, nil, nil))
		assert.Empty(t, runSingleRuleOnSQL(t, "AL04", "SELECT 1 FROM UNNEST([1]) JOIN UNNEST([2]);", nil, nil, nil))
		assert.Len(t, runSingleRuleOnSQL(t, "AL04", "MERGE users AS a USING orders_tbl AS a ON a.user_id = a.order_id WHEN MATCHED THEN DELETE;", nil, nil, nil), 1)
		assert.Len(t, runSingleRuleOnSQL(t, "AL04", "UPDATE users AS a SET country = 'US' FROM orders_tbl AS a WHERE a.user_id = a.order_id;", nil, nil, nil), 1)
		assert.Len(t, runSingleRuleOnSQL(t, "AL04", "SELECT 1 FROM users AS off, UNNEST([1, 2]) AS u WITH OFFSET AS off;", nil, nil, nil), 1)
		assert.Len(t, runSingleRuleOnSQL(t, "AL04", "SELECT 1 FROM users AS offset, UNNEST([1, 2]) AS u WITH OFFSET;", nil, nil, nil), 1)
		assert.Empty(t, runSingleRuleOnSQL(t, "AL04", "MERGE users AS a USING (SELECT user_id FROM orders_tbl AS a) AS s ON a.user_id = s.user_id WHEN MATCHED THEN DELETE;", nil, nil, nil))
	})

	t.Run("AL05 unused table alias honors BQ row-STRUCT, Pipe AS, case mode, and upgrades Safe when resolved", func(t *testing.T) {
		t.Parallel()

		// Unused alias emits Unsafe in AST mode, Safe when resolved without collision.
		sql := "SELECT 1 AS c FROM users AS u;"
		astF := runSingleRuleOnSQL(t, "AL05", sql, nil, nil, nil)
		require.Len(t, astF, 1)
		assert.Contains(t, astF[0].Tags, rules.TagUnnecessary)
		require.Len(t, astF[0].Fixes, 1)
		assert.Equal(t, rules.ApplicabilityUnsafe, astF[0].Fixes[0].Applicability)

		resF := runSingleRuleOnSQL(t, "AL05", sql, store, nil, nil)
		require.Len(t, resF, 1)
		require.Len(t, resF[0].Fixes, 1)
		assert.Equal(t, rules.ApplicabilitySafe, resF[0].Fixes[0].Applicability)
		validateRewrittenSQLParsesAndAnalyzes(t, sql, resF[0].Fixes[0], store, true)

		// Collision keeps Unsafe even when resolved.
		for _, collSQL := range []string{
			"SELECT users.user_id FROM users JOIN users AS u ON TRUE;",
			"FROM users AS u |> JOIN orders_tbl AS users ON 1 = 1 |> SELECT users.order_id;",
			"FROM users AS u |> WHERE user_id > 0 |> JOIN orders_tbl AS users ON 1 = 1 |> SELECT users.order_id;",
			"SELECT 1 AS c FROM users AS a JOIN users AS b ON 1 = 1;",
			"FROM users AS a |> JOIN users AS b ON 1 = 1 |> SELECT 1 AS c;",
			"FROM orders_tbl AS users |> JOIN users AS u ON 1 = 1 |> SELECT users.order_id;",
			"FROM users |> JOIN users AS b ON 1 = 1 |> SELECT users.user_id;",
			"FROM users AS u |> WHERE u.user_id > 0 |> AS s1 |> AS s2 |> JOIN orders_tbl AS u ON 1 = 1 |> SELECT u.order_id;",
			"FROM users |> AS s1 |> AS s2 |> JOIN orders_tbl AS users ON 1 = 1 |> SELECT users.order_id;",
		} {
			collF := runSingleRuleOnSQL(t, "AL05", collSQL, store, nil, nil)
			require.NotEmpty(t, collF, "expected AL05 on %s", collSQL)
			for _, f := range collF {
				require.Len(t, f.Fixes, 1)
				assert.Equal(t, rules.ApplicabilityUnsafe, f.Fixes[0].Applicability, "expected Unsafe on %s", collSQL)
			}
		}

		// Non-colliding self-join (other alias used) and non-colliding multi-stage pipe remain Safe.
		for _, safeSQL := range []string{
			"SELECT b.user_id FROM users AS a JOIN users AS b ON 1 = 1;",
			"FROM users AS u |> WHERE user_id > 0 |> JOIN orders_tbl AS b ON 1 = 1 |> SELECT 1 AS c;",
			"FROM users |> AS s1 |> AS s2 |> JOIN orders_tbl AS b ON 1 = 1 |> SELECT b.order_id;",
			"FROM users |> AS s1 |> AS s2 |> WHERE s2.user_id > 0 |> JOIN orders_tbl AS users ON 1 = 1 |> SELECT users.order_id;",
		} {
			safeF := runSingleRuleOnSQL(t, "AL05", safeSQL, store, nil, nil)
			require.NotEmpty(t, safeF, "expected AL05 on %s", safeSQL)
			for _, f := range safeF {
				require.Len(t, f.Fixes, 1)
				assert.Equal(t, rules.ApplicabilitySafe, f.Fixes[0].Applicability, "expected Safe on %s", safeSQL)
				validateRewrittenSQLParsesAndAnalyzes(t, safeSQL, f.Fixes[0], store, true)
			}
		}

		// Pipe |> AS unused vs used, plus standalone Pipe FROM tbl AS alias.
		pipeUnused := "FROM users |> AS u |> SELECT 1;"
		pipeF := runSingleRuleOnSQL(t, "AL05", pipeUnused, store, nil, nil)
		require.Len(t, pipeF, 1)
		assert.Equal(t, rules.ApplicabilitySafe, pipeF[0].Fixes[0].Applicability)
		validateRewrittenSQLParsesAndAnalyzes(t, pipeUnused, pipeF[0].Fixes[0], store, true)

		pipeFromUnused := "FROM users AS u |> SELECT 1 AS c;"
		pipeFromF := runSingleRuleOnSQL(t, "AL05", pipeFromUnused, store, nil, nil)
		require.Len(t, pipeFromF, 1)
		assert.Equal(t, rules.ApplicabilitySafe, pipeFromF[0].Fixes[0].Applicability)
		validateRewrittenSQLParsesAndAnalyzes(t, pipeFromUnused, pipeFromF[0].Fixes[0], store, true)

		// BQ row-STRUCT & UNNEST exemptions.
		for _, okSQL := range []string{
			"SELECT a FROM users AS a;",
			"SELECT TO_JSON(a) AS doc FROM users AS a;",
			"SELECT STRUCT(a) AS s FROM users AS a;",
			"SELECT a.* FROM users AS a;",
			"SELECT a.* EXCEPT(country) FROM users AS a;",
			"FROM users |> AS u |> SELECT u.user_id;",
			"SELECT 1 FROM users, UNNEST([1, 2]) AS el;",
			"SELECT tag FROM users AS u, UNNEST(u.tags) AS tag;",
			"SELECT tag FROM users AS u CROSS JOIN UNNEST(u.tags) AS tag;",
			"SELECT tag FROM users AS u JOIN UNNEST(u.tags) AS tag;",
			"FROM users AS u |> JOIN UNNEST(u.tags) AS tag |> SELECT tag;",
		} {
			assert.Empty(t, runSingleRuleOnSQL(t, "AL05", okSQL, nil, nil, nil), "unexpected AL05 for %s", okSQL)
		}

		// alias_case_check = quoted_cs_sensitive flags mismatched quoted case.
		csSQL := "SELECT `A`.user_id FROM users AS `a`;"
		assert.Empty(t, runSingleRuleOnSQL(t, "AL05", csSQL, nil, nil, nil))
		assert.Len(t, runSingleRuleOnSQL(t, "AL05", csSQL, nil, bqconfig.RuleOptions{"alias_case_check": "quoted_cs_sensitive"}, nil), 1)
	})

	t.Run("AL08 duplicate column alias excludes WITH() and SELECT AS VALUE", func(t *testing.T) {
		t.Parallel()

		assert.Len(t, runSingleRuleOnSQL(t, "AL08", "SELECT 1 AS dup, 2 AS DUP;", nil, nil, nil), 1)
		assert.Len(t, runSingleRuleOnSQL(t, "AL08", "SELECT u.user_id, o.user_id FROM users AS u JOIN orders_tbl AS o ON TRUE;", store, nil, nil), 1)
		assert.Len(t, runSingleRuleOnSQL(t, "AL08", "FROM users |> SELECT 1 AS a, 2 AS A;", nil, nil, nil), 1)
		assert.Len(t, runSingleRuleOnSQL(t, "AL08", "SELECT * FROM GRAPH_TABLE (g MATCH (n:Account) RETURN n.id AS x, n.id AS X);", nil, nil, nil), 1)

		for _, okSQL := range []string{
			"SELECT 1 AS a, 2 AS b;",
			"SELECT WITH(x AS 1, x + 1) AS y, WITH(x AS 2, x + 2) AS z;",
			"SELECT AS VALUE STRUCT(1 AS a, 2 AS b);",
			"SELECT *, * FROM users;",
		} {
			assert.Empty(t, runSingleRuleOnSQL(t, "AL08", okSQL, nil, nil, nil), "unexpected AL08 for %s", okSQL)
		}
	})

	t.Run("AL09 self-alias column exact case, Safe fix, and comment downgrade", func(t *testing.T) {
		t.Parallel()

		sql := "SELECT t.user_id AS user_id, country AS COUNTRY FROM users AS t;"
		f := runSingleRuleOnSQL(t, "AL09", sql, store, nil, nil)
		require.Len(t, f, 1)
		assert.Contains(t, f[0].Tags, rules.TagUnnecessary)
		require.Len(t, f[0].Fixes, 1)
		assert.Equal(t, rules.ApplicabilitySafe, f[0].Fixes[0].Applicability)
		validateRewrittenSQLParsesAndAnalyzes(t, sql, f[0].Fixes[0], store, true)

		// Comment in removal span downgrades to Unsafe.
		cmtF := runSingleRuleOnSQL(t, "AL09", "SELECT user_id /* keep */ AS user_id FROM users;", nil, nil, nil)
		require.Len(t, cmtF, 1)
		assert.Equal(t, rules.ApplicabilityUnsafe, cmtF[0].Fixes[0].Applicability)

		// WITH() expression binding is exempt.
		assert.Empty(t, runSingleRuleOnSQL(t, "AL09", "SELECT WITH(x AS x, x + 1) AS y;", nil, nil, nil))

		// Parenthesized expressions have no implicit output alias in GoogleSQL,
		// so (user_id) AS user_id is not a redundant self-alias.
		assert.Empty(t, runSingleRuleOnSQL(t, "AL09", "SELECT (user_id) AS user_id FROM users;", store, nil, nil))
	})
}

func TestAmbiguousAndConventionM1Rules(t *testing.T) {
	t.Parallel()

	store := setupSQLFluffM1TestStore(t)

	t.Run("AM06 mixed GROUP/ORDER refs and style options", func(t *testing.T) {
		t.Parallel()

		assert.Len(t, runSingleRuleOnSQL(t, "AM06", "SELECT user_id, country, COUNT(*) FROM users GROUP BY 1, country;", nil, nil, nil), 1)
		assert.Len(t, runSingleRuleOnSQL(t, "AM06", "SELECT user_id, country FROM users ORDER BY 1, country DESC;", nil, nil, nil), 1)
		assert.Len(t, runSingleRuleOnSQL(t, "AM06", "FROM users |> ORDER BY 1, country;", nil, nil, nil), 1)

		assert.Empty(t, runSingleRuleOnSQL(t, "AM06", "SELECT user_id, country, COUNT(*) FROM users GROUP BY ALL;", nil, nil, nil))
		assert.Empty(t, runSingleRuleOnSQL(t, "AM06", "SELECT user_id, country, COUNT(*) FROM users GROUP BY 1, 2;", nil, nil, nil))
		assert.Empty(t, runSingleRuleOnSQL(t, "AM06", "SELECT user_id, country, COUNT(*) FROM users GROUP BY user_id, country;", nil, nil, nil))

		assert.Len(t, runSingleRuleOnSQL(t, "AM06", "SELECT user_id FROM users GROUP BY 1;", nil, bqconfig.RuleOptions{"group_by_and_order_by_style": "explicit"}, nil), 1)
		assert.Len(t, runSingleRuleOnSQL(t, "AM06", "SELECT user_id FROM users GROUP BY user_id;", nil, bqconfig.RuleOptions{"group_by_and_order_by_style": "implicit"}, nil), 1)
	})

	t.Run("AM08 implicit cross join skips UNNEST", func(t *testing.T) {
		t.Parallel()

		commaSQL := "SELECT a.user_id, b.order_id FROM users AS a, orders_tbl AS b;"
		f := runSingleRuleOnSQL(t, "AM08", commaSQL, store, nil, nil)
		require.Len(t, f, 1)
		require.Len(t, f[0].Fixes, 1)
		assert.Equal(t, rules.ApplicabilityUnsafe, f[0].Fixes[0].Applicability)
		validateRewrittenSQLParsesAndAnalyzes(t, commaSQL, f[0].Fixes[0], store, true)

		assert.Len(t, runSingleRuleOnSQL(t, "AM08", "SELECT a.user_id FROM users AS a JOIN orders_tbl AS b;", nil, nil, nil), 1)

		for _, okSQL := range []string{
			"SELECT a.user_id, el FROM users AS a, UNNEST([1, 2]) AS el;",
			"SELECT a.user_id, el FROM users AS a LEFT JOIN UNNEST([1, 2]) AS el;",
			"SELECT a.user_id, b.order_id FROM users AS a CROSS JOIN orders_tbl AS b;",
			"SELECT user_id FROM users NATURAL JOIN orders_tbl;",
		} {
			assert.Empty(t, runSingleRuleOnSQL(t, "AM08", okSQL, nil, nil, nil), "unexpected AM08 for %s", okSQL)
		}
	})

	t.Run("AM09 LIMIT/OFFSET across classic, Pipe, GQL, and ARRAY_AGG", func(t *testing.T) {
		t.Parallel()

		assert.Len(t, runSingleRuleOnSQL(t, "AM09", "SELECT user_id FROM users LIMIT 10 OFFSET 5;", nil, nil, nil), 1)
		assert.Len(t, runSingleRuleOnSQL(t, "AM09", "FROM users |> LIMIT 10 OFFSET 5;", nil, nil, nil), 1)
		assert.Len(t, runSingleRuleOnSQL(t, "AM09", "SELECT * FROM GRAPH_TABLE (g MATCH (a:Account) RETURN a.id OFFSET 5 LIMIT 10);", nil, nil, nil), 1)

		// Option require_order_by_without_offset flags LIMIT without OFFSET too.
		assert.Len(t, runSingleRuleOnSQL(t, "AM09", "SELECT user_id FROM users LIMIT 10;", nil, bqconfig.RuleOptions{"require_order_by_without_offset": true}, nil), 1)

		for _, okSQL := range []string{
			"SELECT user_id FROM users ORDER BY user_id LIMIT 10 OFFSET 5;",
			"FROM users |> ORDER BY user_id |> LIMIT 10 OFFSET 5;",
			"SELECT * FROM GRAPH_TABLE (g MATCH (a:Account) RETURN a.id AS id ORDER BY id OFFSET 5 LIMIT 10);",
			"SELECT ARRAY_AGG(user_id LIMIT 10) FROM users;",
		} {
			assert.Empty(t, runSingleRuleOnSQL(t, "AM09", okSQL, nil, nil, nil), "unexpected AM09 for %s", okSQL)
		}
	})

	t.Run("CV04 COUNT(1)/COUNT(0) -> COUNT(*) and options", func(t *testing.T) {
		t.Parallel()

		for _, sql := range []string{
			"SELECT COUNT(1) AS c FROM users;",
			"SELECT COUNT(0) AS c FROM users;",
			"SELECT COUNT((1)) AS c FROM users;",
		} {
			f := runSingleRuleOnSQL(t, "CV04", sql, store, nil, nil)
			require.Len(t, f, 1)
			require.Len(t, f[0].Fixes, 1)
			assert.Equal(t, rules.ApplicabilitySafe, f[0].Fixes[0].Applicability)
			assert.Equal(t, "*", f[0].Fixes[0].Edits[0].NewText)
			validateRewrittenSQLParsesAndAnalyzes(t, sql, f[0].Fixes[0], store, true)
		}

		assert.Empty(t, runSingleRuleOnSQL(t, "CV04", "SELECT COUNT(DISTINCT 1) FROM users;", nil, nil, nil))
		assert.Empty(t, runSingleRuleOnSQL(t, "CV04", "SELECT COUNT(user_id) FROM users;", nil, nil, nil))
		assert.Len(t, runSingleRuleOnSQL(t, "CV04", "SELECT COUNT(*) FROM users;", nil, bqconfig.RuleOptions{"prefer_count": "1"}, nil), 1)
		assert.Len(t, runSingleRuleOnSQL(t, "CV04", "SELECT COUNT(*) FROM users;", nil, bqconfig.RuleOptions{"prefer_count_0": true}, nil), 1)
	})

	t.Run("CV05 NULL comparison in SQL, Pipe, and GQL", func(t *testing.T) {
		t.Parallel()

		for _, tc := range []struct {
			sql  string
			want string
		}{
			{sql: "SELECT user_id FROM users WHERE country = NULL;", want: "IS NULL"},
			{sql: "SELECT user_id FROM users WHERE country != NULL;", want: "IS NOT NULL"},
			{sql: "SELECT user_id FROM users WHERE NULL <> country;", want: "IS NOT NULL"},
			{sql: "SELECT user_id FROM users WHERE (country) = NULL;", want: "IS NULL"},
			{sql: "SELECT user_id FROM users WHERE country = (NULL);", want: "IS NULL"},
			{sql: "SELECT user_id FROM users WHERE NULL = (country || 'x');", want: "(country || 'x') IS NULL"},
			{sql: "FROM users |> WHERE country = NULL |> SELECT user_id;", want: "IS NULL"},
			{sql: "SELECT * FROM GRAPH_TABLE (g MATCH (n:Account) WHERE n.tier = NULL RETURN n.id);", want: "IS NULL"},
		} {
			f := runSingleRuleOnSQL(t, "CV05", tc.sql, nil, nil, nil)
			require.Len(t, f, 1, "expected CV05 for %s", tc.sql)
			require.Len(t, f[0].Fixes, 1)
			assert.Equal(t, rules.ApplicabilityUnsafe, f[0].Fixes[0].Applicability)
			assert.Contains(t, f[0].Fixes[0].Edits[0].NewText, tc.want)
			validateRewrittenSQLParsesAndAnalyzes(t, tc.sql, f[0].Fixes[0], nil, false)
		}

		for _, okSQL := range []string{
			"SELECT user_id FROM users WHERE country IS NULL;",
			"UPDATE users SET country = NULL WHERE user_id = 1;",
			"SELECT AI.GENERATE(txt, connection_id => NULL) FROM users;",
		} {
			assert.Empty(t, runSingleRuleOnSQL(t, "CV05", okSQL, nil, nil, nil), "unexpected CV05 for %s", okSQL)
		}
	})
}

func TestJinjaReferencesAndStructureM1Rules(t *testing.T) {
	t.Parallel()

	store := setupSQLFluffM1TestStore(t)

	t.Run("JJ01 single-space padding and unclosed/multiline skips", func(t *testing.T) {
		t.Parallel()

		src := "SELECT {{ref('users')}}, {{-  x  -}} FROM t {%if true%} {#bad#} {%endif%}"
		f := runLexicalRuleOnSrc(t, "JJ01", src)
		require.Len(t, f, 5)
		for _, item := range f {
			require.Len(t, item.Fixes, 1)
			assert.Equal(t, rules.ApplicabilitySafe, item.Fixes[0].Applicability)
		}

		// Multi-line & unclosed tags do not emit or crash.
		assert.Empty(t, runLexicalRuleOnSrc(t, "JJ01", "{{\n  ref('users')\n}}\n{#\n  multiline\n#}"))
		assert.Empty(t, runLexicalRuleOnSrc(t, "JJ01", "SELECT {{ ref('users')\n{# unclosed"))
		assert.Empty(t, runLexicalRuleOnSrc(t, "JJ01", "SELECT {{ ref('users') }} {% if x %}"))
	})

	t.Run("RF02 multi-table unqualified columns, exemptions, and TierHybrid Safe fix", func(t *testing.T) {
		t.Parallel()

		sql := "SELECT a.user_id, country FROM users AS a INNER JOIN orders_tbl AS b ON a.user_id = b.user_id;"
		astF := runSingleRuleOnSQL(t, "RF02", sql, nil, nil, nil)
		require.Len(t, astF, 1)
		assert.Empty(t, astF[0].Fixes)

		resF := runSingleRuleOnSQL(t, "RF02", sql, store, nil, nil)
		require.Len(t, resF, 1)
		require.Len(t, resF[0].Fixes, 1)
		assert.Equal(t, rules.ApplicabilitySafe, resF[0].Fixes[0].Applicability)
		assert.Equal(t, "a.", resF[0].Fixes[0].Edits[0].NewText)
		validateRewrittenSQLParsesAndAnalyzes(t, sql, resF[0].Fixes[0], store, true)

		// Exemptions: USING, single-table + UNNEST (classic & pipe), multi-table UNNEST scalar/WITH OFFSET, WITH(), lambda, SELECT alias in GROUP BY/ORDER BY, _TABLE_SUFFIX, pipe EXTEND.
		for _, okSQL := range []string{
			"SELECT a.user_id, b.order_id FROM users AS a JOIN orders_tbl AS b USING (user_id);",
			"SELECT user_id, country, tag FROM users LEFT JOIN UNNEST(tags) AS tag WHERE country = 'US';",
			"SELECT user_id, country, el FROM users, UNNEST([1, 2]) AS el WHERE country = 'US';",
			"SELECT u.user_id, item_id FROM users AS u LEFT JOIN UNNEST([STRUCT(1 AS item_id)]);",
			"FROM users |> LEFT JOIN UNNEST(tags) AS tag |> WHERE country = 'US' |> SELECT user_id, tag;",
			"SELECT u.user_id, o.order_id, el, off FROM users AS u JOIN orders_tbl AS o ON u.user_id = o.user_id, UNNEST([1, 2]) AS el WITH OFFSET AS off;",
			"SELECT u.user_id, o.order_id, el, offset FROM users AS u JOIN orders_tbl AS o ON u.user_id = o.user_id, UNNEST([1, 2]) AS el WITH OFFSET;",
			"SELECT a.user_id, WITH(x AS a.user_id, x + 1) AS y FROM users AS a JOIN orders_tbl AS b ON a.user_id = b.user_id;",
			"SELECT a.user_id, ARRAY_TRANSFORM([1, 2], x -> x + 1) FROM users AS a JOIN orders_tbl AS b ON a.user_id = b.user_id;",
			"SELECT a.country AS cty, COUNT(*) AS cnt FROM users AS a JOIN orders_tbl AS b ON a.user_id = b.user_id GROUP BY cty ORDER BY cty;",
			"FROM users AS a |> JOIN orders_tbl AS b ON a.user_id = b.user_id |> EXTEND a.country AS cty |> WHERE cty = 'US';",
			"SELECT a.user_id FROM `p.d.ev_*` AS a JOIN orders_tbl AS b ON a.user_id = b.user_id WHERE _TABLE_SUFFIX = '2026';",
		} {
			assert.Empty(t, runSingleRuleOnSQL(t, "RF02", okSQL, nil, nil, nil), "unexpected AST RF02 for %s", okSQL)
		}

		// Single-table + UNNEST also stays clean in resolved mode, while 2-table + UNNEST still flags unqualified table columns.
		assert.Empty(t, runSingleRuleOnSQL(t, "RF02", "SELECT user_id, country, tag FROM users LEFT JOIN UNNEST(tags) AS tag WHERE country = 'US';", store, nil, nil))
		twoTblUnnest := "SELECT a.user_id, b.order_id, country, el FROM users AS a JOIN orders_tbl AS b ON a.user_id = b.user_id CROSS JOIN UNNEST([1, 2]) AS el;"
		assert.Len(t, runSingleRuleOnSQL(t, "RF02", twoTblUnnest, nil, nil, nil), 1)
		twoTblRes := runSingleRuleOnSQL(t, "RF02", twoTblUnnest, store, nil, nil)
		require.Len(t, twoTblRes, 1)
		require.Len(t, twoTblRes[0].Fixes, 1)
		assert.Equal(t, "a.", twoTblRes[0].Fixes[0].Edits[0].NewText)

		// Correlated outer ref must not attach inner alias fix.
		corrSQL := "WITH u_sub AS (SELECT user_id FROM users) SELECT a.user_id FROM users AS a WHERE EXISTS (SELECT 1 FROM u_sub AS users JOIN orders_tbl AS b ON users.user_id = b.user_id WHERE b.status = country);"
		corrF := runSingleRuleOnSQL(t, "RF02", corrSQL, store, nil, nil)
		require.Len(t, corrF, 1)
		assert.Empty(t, corrF[0].Fixes)

		// ORDER BY and OVER (ORDER BY) preserved with Safe fix under resolved mode.
		ordSQL := "SELECT a.user_id FROM users AS a INNER JOIN orders_tbl AS b ON a.user_id = b.user_id ORDER BY status;"
		ordF := runSingleRuleOnSQL(t, "RF02", ordSQL, store, nil, nil)
		require.Len(t, ordF, 1)
		require.Len(t, ordF[0].Fixes, 1)
		assert.Equal(t, rules.ApplicabilitySafe, ordF[0].Fixes[0].Applicability)
		assert.Equal(t, "b.", ordF[0].Fixes[0].Edits[0].NewText)

		winOrdSQL := "SELECT a.user_id FROM users AS a INNER JOIN orders_tbl AS b ON a.user_id = b.user_id QUALIFY ROW_NUMBER() OVER (ORDER BY status) = 1;"
		winOrdF := runSingleRuleOnSQL(t, "RF02", winOrdSQL, store, nil, nil)
		require.Len(t, winOrdF, 1)
		require.Len(t, winOrdF[0].Fixes, 1)
		assert.Equal(t, rules.ApplicabilitySafe, winOrdF[0].Fixes[0].Applicability)
		assert.Equal(t, "b.", winOrdF[0].Fixes[0].Edits[0].NewText)

		for _, partSQL := range []string{
			"SELECT a.user_id FROM users AS a INNER JOIN orders_tbl AS b ON a.user_id = b.user_id QUALIFY ROW_NUMBER() OVER (PARTITION BY country ORDER BY status) = 1;",
			"SELECT a.user_id, ROW_NUMBER() OVER w AS rn FROM users AS a INNER JOIN orders_tbl AS b ON a.user_id = b.user_id WINDOW w AS (PARTITION BY country ORDER BY status);",
			"FROM users AS a |> JOIN orders_tbl AS b ON a.user_id = b.user_id |> EXTEND ROW_NUMBER() OVER (PARTITION BY country ORDER BY status) AS rn |> SELECT a.user_id, rn;",
		} {
			partF := runSingleRuleOnSQL(t, "RF02", partSQL, store, nil, nil)
			require.Len(t, partF, 2, "expected 2 RF02 on %s", partSQL)
			for _, item := range partF {
				require.Len(t, item.Fixes, 1)
				assert.Equal(t, rules.ApplicabilitySafe, item.Fixes[0].Applicability)
			}
		}

		assert.Empty(t, runSingleRuleOnSQL(t, "RF02", sql, nil, bqconfig.RuleOptions{"ignore_words": []string{"country"}}, nil))
		assert.Empty(t, runSingleRuleOnSQL(t, "RF02", sql, nil, bqconfig.RuleOptions{"ignore_words_regex": "^coun"}, nil))

		// Pipe |> AS overrides shadowed upstream FROM alias when formatting RF02 qualifiers.
		for _, tc := range []struct {
			sql      string
			wantText []string
		}{
			{
				sql:      "FROM users AS a |> WHERE a.user_id > 0 |> AS s1 |> WHERE s1.user_id > 0 |> JOIN orders_tbl AS b ON s1.user_id = b.user_id |> SELECT country, status;",
				wantText: []string{"s1.", "b."},
			},
			{
				sql:      "FROM users AS a |> AS s1 |> WHERE s1.user_id > 0 |> JOIN orders_tbl AS b ON s1.user_id = b.user_id |> SELECT country, status;",
				wantText: []string{"s1.", "b."},
			},
			{
				sql:      "FROM users AS a |> AS s1 |> JOIN orders_tbl AS users ON 1 = 1 |> SELECT country, status;",
				wantText: []string{"s1.", "users."},
			},
		} {
			got := runSingleRuleOnSQL(t, "RF02", tc.sql, store, nil, nil)
			require.Len(t, got, len(tc.wantText), "RF02 count mismatch on %s", tc.sql)
			for i, want := range tc.wantText {
				require.Len(t, got[i].Fixes, 1)
				assert.Equal(t, rules.ApplicabilitySafe, got[i].Fixes[0].Applicability)
				assert.Equal(t, want, got[i].Fixes[0].Edits[0].NewText)
			}
		}

		// QUALIFY & OVER () preserve pass-through SELECT RF02 diagnostics and Safe fixes in Resolved mode.
		qualifySQL := "SELECT user_id, country, status FROM users AS a JOIN orders_tbl AS b USING (user_id) QUALIFY ROW_NUMBER() OVER (PARTITION BY country ORDER BY order_id) = 1;"
		qualifyF := runSingleRuleOnSQL(t, "RF02", qualifySQL, store, nil, nil)
		require.Len(t, qualifyF, 4)
		for i, want := range []string{"a.", "a.", "b.", "b."} {
			require.Len(t, qualifyF[i].Fixes, 1)
			assert.Equal(t, want, qualifyF[i].Fixes[0].Edits[0].NewText)
		}

		overSQL := "SELECT COUNT((1)) OVER () AS cnt, (country) AS country, CASE WHEN status = 'ok' THEN 1 END FROM users AS a JOIN orders_tbl AS b USING (user_id);"
		overF := runSingleRuleOnSQL(t, "RF02", overSQL, store, nil, nil)
		require.Len(t, overF, 2)
		assert.Equal(t, "a.", overF[0].Fixes[0].Edits[0].NewText)
		assert.Equal(t, "b.", overF[1].Fixes[0].Edits[0].NewText)

		// Correlated pass-through column in subquery with QUALIFY attaches no inner alias fix and obeys subqueries_ignore_external_references.
		corrQualifySQL := "SELECT (SELECT country FROM orders_tbl AS b JOIN orders_tbl AS c ON b.order_id = c.order_id QUALIFY ROW_NUMBER() OVER () = 1) FROM users AS a;"
		corrQualifyF := runSingleRuleOnSQL(t, "RF02", corrQualifySQL, store, nil, nil)
		require.Len(t, corrQualifyF, 1)
		assert.Empty(t, corrQualifyF[0].Fixes)
		assert.Empty(t, runSingleRuleOnSQL(t, "RF02", corrQualifySQL, store, bqconfig.RuleOptions{"subqueries_ignore_external_references": true}, nil))

		// Wave 6 unit regressions: positional OutputColumns, 3-way FULL JOIN USING, pipe SELECT/AGGREGATE/EXTEND |> AS, * EXCEPT, and trailing pipe subquery.
		leftDupF := runSingleRuleOnSQL(t, "RF02", "SELECT b.user_id, user_id, country FROM users AS a LEFT JOIN orders_tbl AS b USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1;", store, nil, nil)
		require.Len(t, leftDupF, 2)
		assert.Equal(t, "a.", leftDupF[0].Fixes[0].Edits[0].NewText)
		assert.Equal(t, "a.", leftDupF[1].Fixes[0].Edits[0].NewText)

		fullDupF := runSingleRuleOnSQL(t, "RF02", "SELECT a.user_id, user_id, country FROM users AS a FULL JOIN orders_tbl AS b USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1;", store, nil, nil)
		require.Len(t, fullDupF, 2)
		assert.Empty(t, fullDupF[0].Fixes)
		assert.Equal(t, "a.", fullDupF[1].Fixes[0].Edits[0].NewText)

		rightDupF := runSingleRuleOnSQL(t, "RF02", "SELECT a.user_id, user_id, status FROM users AS a RIGHT JOIN orders_tbl AS b USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1;", store, nil, nil)
		require.Len(t, rightDupF, 2)
		assert.Equal(t, "b.", rightDupF[0].Fixes[0].Edits[0].NewText)
		assert.Equal(t, "b.", rightDupF[1].Fixes[0].Edits[0].NewText)

		for _, tc := range []struct {
			sql      string
			wantText []string
		}{
			{
				sql:      "FROM users AS a |> SELECT a.user_id, a.country |> AS s1 |> JOIN orders_tbl AS b ON s1.user_id = b.user_id |> SELECT country, status;",
				wantText: []string{"s1.", "b."},
			},
			{
				sql:      "FROM users AS a |> AGGREGATE COUNT(*) AS cnt GROUP BY a.country |> AS s1 |> JOIN orders_tbl AS b ON 1 = 1 |> SELECT cnt, status;",
				wantText: []string{"s1.", "b."},
			},
			{
				sql:      "FROM users AS a |> EXTEND a.user_id + 1 AS uid2 |> AS s1 |> JOIN orders_tbl AS b ON s1.user_id = b.user_id |> SELECT country, status, uid2;",
				wantText: []string{"s1.", "b.", "s1."},
			},
			{
				sql:      "SELECT x, status FROM (SELECT country FROM users |> EXTEND 1 AS x) AS a JOIN orders_tbl AS b ON 1 = 1 QUALIFY ROW_NUMBER() OVER () = 1;",
				wantText: []string{"a.", "b."},
			},
		} {
			got := runSingleRuleOnSQL(t, "RF02", tc.sql, store, nil, nil)
			require.Len(t, got, len(tc.wantText), "RF02 count mismatch on %s", tc.sql)
			for i, want := range tc.wantText {
				require.Len(t, got[i].Fixes, 1)
				assert.Equal(t, rules.ApplicabilitySafe, got[i].Fixes[0].Applicability)
				assert.Equal(t, want, got[i].Fixes[0].Edits[0].NewText)
			}
		}

		// Wave 7 unit regressions: subquery USING on LEFT/RIGHT/INNER JOIN and nested RIGHT JOIN branch recursion.
		wave7Store := setupSQLFluffM1TestStore(t)
		telemetryMeta := &catalog.TableMeta{
			Ref:  catalog.TableRef{Project: "proj", Dataset: "ds", Table: "telemetry"},
			Type: catalog.TableTypeTable,
			Schema: []catalog.ColumnMeta{
				{Name: "event_id", Type: "INT64", Mode: catalog.ModeRequired},
				{Name: "user_id", Type: "INT64", Mode: catalog.ModeRequired},
			},
		}
		telemetryMeta.Normalize(telemetryMeta.Ref)
		wave7Store.PutTable(telemetryMeta)

		for _, tc := range []struct {
			sql      string
			wantText []string
		}{
			{
				sql:      "SELECT user_id, event_id FROM (SELECT 1 AS user_id) AS a LEFT JOIN telemetry AS c USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1;",
				wantText: []string{"a.", "c."},
			},
			{
				sql:      "SELECT user_id, event_id FROM (SELECT user_id FROM users UNION ALL SELECT user_id FROM orders_tbl) AS a LEFT JOIN telemetry AS c USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1;",
				wantText: []string{"a.", "c."},
			},
			{
				sql:      "SELECT user_id, country FROM users AS a RIGHT JOIN (SELECT 1 AS user_id) AS b USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1;",
				wantText: []string{"b.", "a."},
			},
			{
				sql:      "SELECT user_id, country, event_id FROM (SELECT 1 AS user_id) AS a LEFT JOIN users AS b USING (user_id) INNER JOIN telemetry AS c USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1;",
				wantText: []string{"a.", "b.", "c."},
			},
			{
				sql:      "SELECT user_id, country, status, event_id FROM users AS a RIGHT JOIN orders_tbl AS b USING (user_id) LEFT JOIN telemetry AS c USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1;",
				wantText: []string{"b.", "a.", "b.", "c."},
			},
			{
				sql:      "SELECT user_id, event_id, country, status FROM telemetry AS c RIGHT JOIN (users AS a RIGHT JOIN orders_tbl AS b USING (user_id)) USING (user_id) QUALIFY ROW_NUMBER() OVER () = 1;",
				wantText: []string{"b.", "c.", "a.", "b."},
			},
			{
				sql:      "FROM users AS a |> RIGHT JOIN orders_tbl AS b USING (user_id) |> LEFT JOIN telemetry AS c USING (user_id) |> SELECT user_id, country, status, event_id, ROW_NUMBER() OVER () AS rn;",
				wantText: []string{"b.", "a.", "b.", "c."},
			},
		} {
			got := runSingleRuleOnSQL(t, "RF02", tc.sql, wave7Store, nil, nil)
			require.Len(t, got, len(tc.wantText), "RF02 count mismatch on %s", tc.sql)
			for i, want := range tc.wantText {
				require.Len(t, got[i].Fixes, 1, "expected Safe fix on %s[%d]", tc.sql, i)
				assert.Equal(t, rules.ApplicabilitySafe, got[i].Fixes[0].Applicability)
				assert.Equal(t, want, got[i].Fixes[0].Edits[0].NewText)
			}
		}

		// Correlated implicit UNNEST, unaliased struct UNNEST, date/time parts, non-column path args,
		// routine params, pseudo-columns, and pipe |> AS collapse must not false-positive in AST or Resolved mode.
		unnestStore := setupSQLFluffM1TestStore(t)
		eventsUserMeta := &catalog.TableMeta{
			Ref:  catalog.TableRef{Project: "proj", Dataset: "ds", Table: "users_nested"},
			Type: catalog.TableTypeTable,
			Schema: []catalog.ColumnMeta{
				{Name: "user_id", Type: "INT64", Mode: catalog.ModeRequired},
				{Name: "country", Type: "STRING", Mode: catalog.ModeNullable},
				{Name: "signup_date", Type: "DATE", Mode: catalog.ModeNullable},
				{Name: "created_at", Type: "TIMESTAMP", Mode: catalog.ModeNullable},
				{Name: "tags", Type: "STRING", Mode: catalog.ModeRepeated},
				{Name: "profile", Type: "RECORD", Fields: []catalog.ColumnMeta{
					{Name: "city", Type: "STRING"},
					{Name: "badges", Type: "STRING", Mode: catalog.ModeRepeated},
				}},
				{Name: "events", Type: "RECORD", Mode: catalog.ModeRepeated, Fields: []catalog.ColumnMeta{
					{Name: "event_id", Type: "INT64"},
					{Name: "event_type", Type: "STRING"},
					{Name: "sub_tags", Type: "STRING", Mode: catalog.ModeRepeated},
				}},
			},
		}
		eventsUserMeta.Normalize(eventsUserMeta.Ref)
		unnestStore.PutTable(eventsUserMeta)

		for _, okSQL := range []string{
			// Implicit correlated UNNEST (comma, CROSS JOIN, LEFT JOIN, chained, struct-nested, CTE, subquery, pipe).
			"SELECT user_id, e.event_id FROM users_nested AS u, u.events AS e;",
			"SELECT user_id, event_id FROM users_nested AS u, u.events;",
			"SELECT user_id, e.event_id FROM users_nested AS u CROSS JOIN u.events AS e;",
			"SELECT user_id, e.event_id FROM users_nested AS u LEFT JOIN u.events AS e;",
			"SELECT user_id, e.event_id FROM users_nested, users_nested.events AS e;",
			"SELECT user_id, st FROM users_nested AS u, u.events AS e, e.sub_tags AS st;",
			"SELECT user_id, b FROM users_nested AS u, u.profile.badges AS b;",
			"WITH base AS (SELECT user_id, events FROM users_nested) SELECT user_id, e.event_id FROM base, base.events AS e;",
			"SELECT u.user_id, (SELECT ARRAY_AGG(status) FROM u.events AS e JOIN orders_tbl AS o ON e.event_id = o.order_id) AS st FROM users_nested AS u;",
			"SELECT u.user_id, (SELECT COUNT(*) FROM u.events AS e, e.sub_tags AS st WHERE event_type = 'click' AND st = 'a') AS c FROM users_nested AS u;",
			"FROM users_nested AS u |> CROSS JOIN u.events AS e |> SELECT user_id, e.event_id;",
			"FROM users_nested AS u, u.tags AS t |> SELECT user_id, t;",
			"FROM users_nested AS u |> SELECT u.user_id, (SELECT ARRAY_AGG(status) FROM u.events AS e JOIN orders_tbl AS o ON e.event_id = o.order_id) AS st;",

			// Unaliased struct UNNEST and UNNEST(ARRAY(SELECT AS STRUCT ...)) in multi-table queries (including OVER/ORDER BY/WINDOW/QUALIFY).
			"SELECT u.user_id, o.order_id, event_id, event_type FROM users_nested AS u JOIN orders_tbl AS o ON u.user_id = o.user_id CROSS JOIN UNNEST(u.events) WHERE event_type = 'click';",
			"SELECT u.user_id, o.order_id, event_id FROM users_nested AS u JOIN orders_tbl AS o ON u.user_id = o.user_id CROSS JOIN UNNEST(u.events) QUALIFY ROW_NUMBER() OVER (PARTITION BY u.user_id ORDER BY event_id DESC) = 1;",
			"SELECT u.user_id, o.order_id, COUNT(*) OVER (PARTITION BY event_type) AS c FROM users_nested AS u JOIN orders_tbl AS o ON u.user_id = o.user_id CROSS JOIN UNNEST(u.events);",
			"SELECT u.user_id, o.order_id, ROW_NUMBER() OVER w AS rn FROM users_nested AS u JOIN orders_tbl AS o ON u.user_id = o.user_id CROSS JOIN UNNEST(u.events) WINDOW w AS (PARTITION BY event_type ORDER BY event_id);",
			"SELECT u.user_id, o.order_id, st FROM users_nested AS u JOIN orders_tbl AS o ON u.user_id = o.user_id CROSS JOIN UNNEST(ARRAY(SELECT AS STRUCT o2.status AS st FROM orders_tbl AS o2 WHERE o2.user_id = u.user_id)) ORDER BY st;",
			"SELECT u.user_id, o.order_id, label FROM users_nested AS u JOIN orders_tbl AS o ON u.user_id = o.user_id CROSS JOIN UNNEST([STRUCT('a' AS label, 1 AS w)]) WHERE w > 0;",

			// Outer UNNEST alias referenced in correlated multi-table subquery.
			"SELECT u.user_id, (SELECT COUNT(*) FROM orders_tbl AS o JOIN users AS u2 ON o.user_id = u2.user_id WHERE o.status = tag) AS c FROM users_nested AS u, UNNEST(u.tags) AS tag;",

			// Pipe |> AS collapses joined sources to one alias in scope.
			"FROM users_nested AS u |> JOIN orders_tbl AS o ON u.user_id = o.user_id |> AS j |> WHERE country = 'US' |> SELECT j.order_id;",

			// Date/time parts, EXTRACT, NORMALIZE, REPLACE_FIELDS, FILTER_FIELDS, routine params, pseudo-columns.
			"SELECT DATE_DIFF(u.signup_date, DATE '2026-01-01', DAY), DATE_TRUNC(u.signup_date, MONTH), DATE_TRUNC(u.signup_date, WEEK(MONDAY)), LAST_DAY(u.signup_date, QUARTER) FROM users_nested AS u JOIN orders_tbl AS o ON u.user_id = o.user_id;",
			"SELECT SAFE.DATE_DIFF(u.signup_date, DATE '2026-01-01', DAY), (u.signup_date).DATE_TRUNC(MONTH), TIMESTAMP_TRUNC(u.created_at, HOUR, 'UTC') FROM users_nested AS u JOIN orders_tbl AS o ON u.user_id = o.user_id;",
			"SELECT EXTRACT(YEAR FROM u.signup_date), EXTRACT(DATE FROM u.created_at AT TIME ZONE 'UTC'), EXTRACT(WEEK(SUNDAY) FROM u.signup_date) FROM users_nested AS u JOIN orders_tbl AS o ON u.user_id = o.user_id;",
			"SELECT NORMALIZE(u.country, NFC), NORMALIZE_AND_CASEFOLD(o.status, NFKC) FROM users_nested AS u JOIN orders_tbl AS o ON u.user_id = o.user_id;",
			"SELECT REPLACE_FIELDS(u.profile, 'NYC' AS city), FILTER_FIELDS(u.profile, -city) FROM users_nested AS u JOIN orders_tbl AS o ON u.user_id = o.user_id;",
			"SELECT u.user_id FROM users_nested AS u JOIN orders_tbl AS o ON u.user_id = o.user_id WHERE _PARTITIONDATE = DATE '2026-01-01';",
			"CREATE TEMP FUNCTION fn_cnt(min_id INT64) AS ((SELECT COUNT(*) FROM users_nested AS u JOIN orders_tbl AS o ON u.user_id = o.user_id WHERE o.order_id > min_id));",
			"CREATE TEMP TABLE FUNCTION tvf_cnt(target_status STRING) AS (SELECT u.user_id FROM users_nested AS u JOIN orders_tbl AS o ON u.user_id = o.user_id WHERE o.status = target_status);",
			"CREATE PROCEDURE proj.ds.proc_cnt(IN cutoff DATE) BEGIN SELECT u.user_id FROM users_nested AS u JOIN orders_tbl AS o ON u.user_id = o.user_id WHERE u.signup_date >= cutoff; END;",
		} {
			assert.Empty(t, runSingleRuleOnSQL(t, "RF02", okSQL, nil, nil, nil), "unexpected AST RF02 for %s", okSQL)
			assert.Empty(t, runSingleRuleOnSQL(t, "RF02", okSQL, unnestStore, nil, nil), "unexpected Resolved RF02 for %s", okSQL)
		}

		// Positive controls: real unqualified columns inside special functions, inspectable UNNEST,
		// multi-table + implicit UNNEST, and pipe |> AS followed by another |> JOIN must still be flagged.
		for _, tc := range []struct {
			sql      string
			wantCnt  int
			wantText []string
		}{
			{
				sql:      "SELECT DATE_DIFF(signup_date, DATE '2026-01-01', DAY), EXTRACT(YEAR FROM signup_date), NORMALIZE(status, NFC) FROM users_nested AS u JOIN orders_tbl AS o ON u.user_id = o.user_id;",
				wantCnt:  3,
				wantText: []string{"u.", "u.", "o."},
			},
			{
				sql:      "SELECT REPLACE_FIELDS(u.profile, status AS city) FROM users_nested AS u JOIN orders_tbl AS o ON u.user_id = o.user_id;",
				wantCnt:  1,
				wantText: []string{""},
			},
			{
				sql:      "SELECT u.user_id, o.order_id, country, e.event_id FROM users_nested AS u JOIN orders_tbl AS o ON u.user_id = o.user_id, u.events AS e;",
				wantCnt:  1,
				wantText: []string{"u."},
			},
			{
				sql:      "SELECT u.user_id, o.order_id, country, label FROM users_nested AS u JOIN orders_tbl AS o ON u.user_id = o.user_id CROSS JOIN UNNEST([STRUCT('a' AS label)]);",
				wantCnt:  1,
				wantText: []string{"u."},
			},
			{
				sql:      "SELECT u.user_id, o.order_id, country, st FROM users_nested AS u JOIN orders_tbl AS o ON u.user_id = o.user_id CROSS JOIN UNNEST(ARRAY(SELECT AS STRUCT o2.status AS st FROM orders_tbl AS o2 WHERE o2.user_id = u.user_id));",
				wantCnt:  1,
				wantText: []string{"u."},
			},
			{
				sql:      "FROM users_nested AS u |> JOIN orders_tbl AS o ON u.user_id = o.user_id |> AS j |> JOIN ext_raw AS e2 ON j.order_id = e2.id |> SELECT status, payload;",
				wantCnt:  2,
				wantText: []string{"j.", "e2."},
			},
		} {
			astGot := runSingleRuleOnSQL(t, "RF02", tc.sql, nil, nil, nil)
			require.Len(t, astGot, tc.wantCnt, "AST RF02 count mismatch on %s", tc.sql)

			resGot := runSingleRuleOnSQL(t, "RF02", tc.sql, unnestStore, nil, nil)
			require.Len(t, resGot, tc.wantCnt, "Resolved RF02 count mismatch on %s", tc.sql)
			for i, want := range tc.wantText {
				if want == "" {
					continue
				}

				require.Len(t, resGot[i].Fixes, 1, "expected Safe fix on %s[%d]", tc.sql, i)
				assert.Equal(t, rules.ApplicabilitySafe, resGot[i].Fixes[0].Applicability)
				assert.Equal(t, want, resGot[i].Fixes[0].Edits[0].NewText)
			}
		}
	})

	t.Run("RF05 backticked identifiers vs GCP project/wildcard paths", func(t *testing.T) {
		t.Parallel()

		assert.Len(t, runSingleRuleOnSQL(t, "RF05", "SELECT 1 AS `bad col`;", nil, nil, nil), 1)
		assert.Len(t, runSingleRuleOnSQL(t, "RF05", "SELECT `my-col` FROM users;", nil, nil, nil), 1)
		assert.Empty(t, runSingleRuleOnSQL(t, "RF05", "SELECT 1 AS `ok col`;", nil, bqconfig.RuleOptions{"allow_space_in_identifier": true}, nil))
		assert.Empty(t, runSingleRuleOnSQL(t, "RF05", "SELECT `my-col` FROM users;", nil, bqconfig.RuleOptions{"additional_allowed_characters": "-"}, nil))

		for _, okSQL := range []string{
			"SELECT tenant_id FROM `my-proj.analytics.events_*` WHERE _TABLE_SUFFIX = '2026';",
			"SELECT `user_id` FROM `my-proj.analytics.users`;",
			"CREATE TABLE `my-proj.analytics.orders_fact` (order_id INT64);",
			"CREATE OR REPLACE FUNCTION `my-proj.analytics.fn_x`(x INT64) RETURNS INT64 AS (x);",
		} {
			assert.Empty(t, runSingleRuleOnSQL(t, "RF05", okSQL, nil, nil, nil), "unexpected RF05 for %s", okSQL)
		}
	})

	t.Run("ST01 ELSE NULL Safe fix and ASTCaseStatement exemption", func(t *testing.T) {
		t.Parallel()

		for _, sql := range []string{
			"SELECT CASE WHEN user_id > 0 THEN 1 ELSE NULL END AS f FROM users;",
			"SELECT CASE user_id WHEN 1 THEN 'a' ELSE NULL END AS f FROM users;",
			"SELECT CASE WHEN user_id > 0 THEN 1 ELSE (NULL) END AS f FROM users;",
		} {
			f := runSingleRuleOnSQL(t, "ST01", sql, store, nil, nil)
			require.Len(t, f, 1)
			assert.Contains(t, f[0].Tags, rules.TagUnnecessary)
			require.Len(t, f[0].Fixes, 1)
			assert.Equal(t, rules.ApplicabilitySafe, f[0].Fixes[0].Applicability)
			validateRewrittenSQLParsesAndAnalyzes(t, sql, f[0].Fixes[0], store, true)
		}

		// Comment in removal span downgrades to Unsafe.
		cmtST01 := runSingleRuleOnSQL(t, "ST01", "SELECT CASE WHEN user_id > 0 THEN 1 ELSE /* keep */ NULL END AS f FROM users;", nil, nil, nil)
		require.Len(t, cmtST01, 1)
		assert.Equal(t, rules.ApplicabilityUnsafe, cmtST01[0].Fixes[0].Applicability)

		// Procedural CASE ... END CASE; is exempt.
		assert.Empty(t, runSingleRuleOnSQL(t, "ST01", "BEGIN CASE WHEN TRUE THEN SELECT 1; ELSE SELECT NULL; END CASE; END;", nil, nil, nil))
		assert.Empty(t, runSingleRuleOnSQL(t, "ST01", "SELECT CASE WHEN user_id > 0 THEN 1 ELSE CAST(NULL AS INT64) END FROM users;", nil, nil, nil))
	})

	t.Run("ST03 unused CTE classic, multi-CTE, recursive, TABLE(), and Pipe |> WITH", func(t *testing.T) {
		t.Parallel()

		singleSQL := "WITH unused_cte AS (SELECT 1 AS x) SELECT user_id FROM users;"
		fSingle := runSingleRuleOnSQL(t, "ST03", singleSQL, store, nil, nil)
		require.Len(t, fSingle, 1)
		assert.Contains(t, fSingle[0].Tags, rules.TagUnnecessary)
		assert.Equal(t, rules.ApplicabilityUnsafe, fSingle[0].Fixes[0].Applicability)
		validateRewrittenSQLParsesAndAnalyzes(t, singleSQL, fSingle[0].Fixes[0], store, true)

		pipeSQL := "FROM users |> WITH unused_cte AS (SELECT 1 AS x) |> SELECT user_id;"
		fPipe := runSingleRuleOnSQL(t, "ST03", pipeSQL, store, nil, nil)
		require.Len(t, fPipe, 1)
		validateRewrittenSQLParsesAndAnalyzes(t, pipeSQL, fPipe[0].Fixes[0], store, true)

		multiSQL := "WITH a AS (SELECT 1 AS x), b AS (SELECT user_id FROM users) SELECT user_id FROM b;"
		fMulti := runSingleRuleOnSQL(t, "ST03", multiSQL, store, nil, nil)
		require.Len(t, fMulti, 1)
		validateRewrittenSQLParsesAndAnalyzes(t, multiSQL, fMulti[0].Fixes[0], store, true)

		// Recursive self-ref alone is still unused.
		recSQL := "WITH RECURSIVE r AS (SELECT 1 AS n UNION ALL SELECT n + 1 FROM r WHERE n < 3) SELECT user_id FROM users;"
		assert.Len(t, runSingleRuleOnSQL(t, "ST03", recSQL, nil, nil, nil), 1)

		// TABLE(cte) counts as a reference.
		assert.Empty(t, runSingleRuleOnSQL(t, "ST03", "WITH c AS (SELECT 1 AS x) SELECT * FROM ML.PREDICT(MODEL m, TABLE c);", nil, nil, nil))
	})

	t.Run("ST12 consecutive semicolons preserve comments", func(t *testing.T) {
		t.Parallel()

		f := runLexicalRuleOnSrc(t, "ST12", "SELECT 1;; /* c */;")
		require.Len(t, f, 2)
		for _, item := range f {
			assert.Contains(t, item.Tags, rules.TagUnnecessary)
			require.Len(t, item.Fixes, 1)
			assert.Equal(t, rules.ApplicabilitySafe, item.Fixes[0].Applicability)
		}

		assert.Empty(t, runLexicalRuleOnSrc(t, "ST12", "SELECT 1; SELECT 2;"))
	})
}
