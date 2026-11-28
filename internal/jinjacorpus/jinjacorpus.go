// Package jinjacorpus provides Jinja/dbt templates with secondary
// {% elif %}/{% else %} branches for tests that compare branch checking
// strategies: hand-written adversarial cases and a seeded random generator.
package jinjacorpus

import (
	"fmt"
	"math/rand/v2"
	"strings"
)

// Case is a named template.
type Case struct {
	Name string
	SQL  string
}

// MaskedCombinationCase is a template whose second {% else %} branch has a
// syntax error when projected on its own that the first {% else %} branch
// repairs when both are projected together. Batched branch checking reports
// it clean; isolated checking reports the error.
const MaskedCombinationCase = "valid_only_in_combination"

// Curated returns hand-written adversarial templates.
func Curated() []Case {
	return []Case{
		{Name: "select_list_if_else", SQL: Heavy(5, -1)},
		{Name: "select_list_two_broken", SQL: Heavy(40, 7, 23)},
		{Name: "select_list_all_broken", SQL: Heavy(12, 0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11)},
		{
			Name: "where_elif_chain",
			SQL:  "SELECT {{ ref('events') }} FROM tbl {% if x %} WHERE 1=1 {% elif y %} WHERE 2=2 {% else %} WHERE 3=3 {% endif %}",
		},
		{
			Name: "macro_set_and_where",
			SQL:  "{# jinja comment #}\n{% macro m(a) %}{{ a }}{% endmacro %}\n{% set v = 1 %}\nSELECT {{ ref('events') }} FROM tbl {% if x %} WHERE 1=1 {% elif y %} WHERE 2=2 {% else %} WHERE 3=3 {% endif %}",
		},
		{
			Name: "script_where_elif",
			SQL: strings.Join([]string{
				"BEGIN",
				"  CREATE TEMP TABLE tmp_ev AS SELECT event_date, tenant_id FROM events WHERE tenant_id = 'a';",
				"  SELECT tenant_id FROM tmp_ev",
				"  {% if true %} WHERE tenant_id = 'a' {% elif false %} WHERE tenant_id = 'b' {% else %} WHERE tenant_id = 'c' {% endif %};",
				"END;",
			}, "\n"),
		},
		{
			Name: "statement_per_branch",
			SQL:  "WITH daily AS (SELECT 1 AS a)\n{% if x %}\nSELECT d. FROM daily d\n{% elif y %}\nSELECT m. FROM daily m\n{% else %}\nSELECT o.a FROM daily o\n{% endif %}",
		},
		{
			Name: "declare_then_branch",
			SQL:  "DECLARE v_x INT64 DEFAULT 1;\n{% if true %}SELECT v_x{% else %}SELECT v_x FROM events{% endif %}",
		},
		{
			Name: "branch_with_semicolon_primary",
			SQL:  "{% if var('x') %}\nSELECT 1;\n{% elif var('y') %}\nSELECT '😀', u.country FROM users u\n{% else %}\nSELECT 2;\n{% endif %}",
		},
		{
			Name: "nested_if_inside_else",
			SQL:  "SELECT a{% if x %}, b{% else %}, c{% if y %}, d{% else %}, e +{% endif %}{% endif %}, f{% if z %}, g{% else %}, h{% endif %} FROM t",
		},
		{
			Name: "nested_if_inside_primary",
			SQL:  "SELECT a{% if x %}{% if y %}, b{% else %}, (c{% endif %}{% if w %}, i{% else %}, j{% endif %}{% else %}, d{% endif %} FROM t",
		},
		{
			Name: "elif_chains_of_different_lengths",
			SQL: "SELECT {% if a %}1{% elif b %}2{% else %}3{% endif %} AS x, " +
				"{% if c %}4{% elif d %}5{% elif e %}(6{% elif f %}7{% else %}8 +{% endif %} AS y, " +
				"{% if g %}9{% else %}10{% endif %} AS z FROM t",
		},
		{
			Name: "for_else",
			SQL:  "SELECT {% for c in cols %}{{ c }}, {% else %}1 AS none, {% endfor %}{% if x %}2{% else %}3 3{% endif %} AS two FROM t",
		},
		{
			Name: "for_with_inner_if",
			SQL:  "SELECT 0 AS z{% for c in cols %}, {% if loop.first %}{{ c }}{% else %}{{ c }} +{% endif %} AS c{{ loop.index }}{% else %}, NULL AS none{% endfor %} FROM t",
		},
		{
			Name: "broken_branches_mixed",
			SQL:  "SELECT {% if x %}a{% else %}a +{% endif %} AS c1, {% if y %}b{% else %}(b{% endif %} AS c2, {% if z %}c{% else %}c{% endif %} AS c3 FROM t",
		},
		{
			Name: "broken_only_in_combination",
			SQL:  "SELECT {% if y %}1 AS a{% else %}2 AS a, {% endif %}{% if x %}, 3{% else %}FROM t{% endif %}",
		},
		{
			Name: MaskedCombinationCase,
			SQL:  "SELECT {% if y %}1 AS a{% else %}CAST(1 AS{% endif %} {% if x %}, 2{% else %}INT64) AS a{% endif %} FROM t",
		},
		{
			Name: "unclosed_if",
			SQL:  "SELECT a{% if x %}, b{% else %}, c FROM t",
		},
		{
			Name: "unclosed_nested",
			SQL:  "SELECT a{% if x %}, b{% else %}, c{% if y %}, d{% elif z %}, e FROM t{% endif %}",
		},
		{
			Name: "branches_span_statements",
			SQL:  "SELECT 1{% if x %};\nSELECT 2{% else %} UNION ALL SELECT 3;\nSELECT 4{% endif %};\nSELECT 5{% if y %} AS five{% else %};\nSELECT{% endif %};",
		},
		{
			Name: "branch_holds_whole_statements",
			SQL:  "{% if x %}SELECT 1;{% else %}SELECT 2; SELECT 3 +;{% endif %}\n{% if y %}SELECT 4;{% else %}SELECT 5;{% endif %}",
		},
		{
			Name: "wrapped_heavy",
			SQL:  "{% if outer %}\n" + Heavy(12, 5) + "{% else %}\nSELECT 1;\n{% endif %}\n",
		},
		{
			Name: "empty_branches",
			SQL:  "SELECT a{% if x %}, b{% else %}{% endif %}{% if y %}{% elif z %}{% else %}, c{% endif %} FROM t",
		},
		{
			Name: "blanked_macro_branches",
			SQL:  "{% macro m() %}{% if a %}x{% else %}y +{% endif %}{% endmacro %}\nSELECT {% if b %}1{% else %}2{% endif %} AS v FROM t",
		},
		{
			Name: "e2e_incremental_where",
			SQL:  "SELECT user_id\nFROM {{ ref('users') }}\n{% if is_incremental() %}\nWHERE signup_at >= DATE '2026-03-01'\n{% else %}\nWHERE user_id IN (SELECT COUNT(1) FROM {{ ref('orders') }})\n{% endif %}\n",
		},
		{
			Name: "e2e_elif_where",
			SQL:  "SELECT COUNT(1) AS c, CASE WHEN {{ cond }} THEN TRUE ELSE FALSE END AS flag\nFROM {{ref('users')}}\n{% if is_incremental() %}\nWHERE user_id > 0\n{% elif true %}\nWHERE country IS NOT NULL\n{% else %}\nWHERE CASE WHEN user_id > 0 THEN 1 ELSE NULL END = 1\n{% endif %}\n",
		},
		{
			Name: "e2e_for_then_if",
			SQL:  "select event_date\n{% for extra in ['event_type'] %}\n  , {{ extra }}\n{% endfor %}\nfrom events\n{% if is_incremental() %}\nwhere event_date >= date_sub(current_date(), interval {{ lookback_days }} day)\n{% else %}\nwhere event_date >= '2025-01-01'\n{% endif %}\n",
		},
		{
			Name: "lsp_parity_broken_else",
			SQL:  "{% if env == 'prod' %}\nSELECT {{col}}, COUNT(1) AS cnt\n  FROM {{ ref('orders') }}\n WHERE country = NULL\n{% else %}\nSELECT FROM\n{% endif %}\n",
		},
		{
			Name: "fuzz_seed_statement_branches",
			SQL:  "{% if flag %}\nSELECT COUNT(1) FROM users\n{% elif other %}\nSELECT COUNT(0) FROM users\n{% else %}\nSELECT 1\n{% endif %}\n",
		},
		{
			// Batched with the first else, the second else's expression
			// follows a ';' and would project as a standalone SELECT; on its
			// own it continues "SELECT 1".
			Name: "standalone_expr_after_selected_block",
			SQL:  "SELECT 1\n{% if a %}\n{% else %}\n;\n{% endif %}\n{% if b %}\n{% else %}\n{{ x }}\n{% endif %}\n",
		},
		{
			Name: "standalone_expr_before_selected_block",
			SQL:  "SELECT 1;\n{% if a %}{% else %}{{ x }}{% endif %} {% if b %}{% else %}2{% endif %}\nSELECT 3",
		},
		{
			Name: "expressions_in_branches",
			SQL:  "SELECT {% if x %}{{ col }}{% else %}{{ other }} + 1{% endif %} AS v FROM {{ ref('t') }} WHERE {% if y %}{{ a }} = 1{% else %}{{ b }} ={% endif %}",
		},
	}
}

// Heavy mirrors benchdata.JinjaHeavy with the {% else %} branch of each block
// index in broken made syntactically invalid at a token inside the branch.
func Heavy(n int, broken ...int) string {
	isBroken := make(map[int]bool, len(broken))
	for _, i := range broken {
		isBroken[i] = true
	}

	var b strings.Builder
	b.WriteString("{{ config(materialized='table') }}\nSELECT\n")
	for i := range n {
		if i > 0 {
			b.WriteString(",\n")
		}
		alt := "NULL"
		if isBroken[i] {
			alt = "NULL)"
		}
		fmt.Fprintf(&b, "  {%% if var('flag_%d', true) %%}{{ adapter.quote('col_%d') }}{%% else %%}%s{%% endif %%} AS c%d", i, i, alt, i)
	}
	b.WriteString("\n  FROM {{ ref('orders') }};\n")

	return b.String()
}

var (
	validExprs  = []string{"a", "b + 1", "{{ col }}", "CAST(c AS INT64)", "'x'", "NULL", "COUNT(*)", "IF(a, 1, 2)", "(d)"}
	brokenExprs = []string{"a +", "(b", "c)", "SELECT", "1 2", "CAST(c AS", "AS", ",", ""}
	validConds  = []string{"x = 1", "y > 2 AND z", "x IN (1, 2)", "{{ cond }}"}
	brokenConds = []string{"x =", "AND y", "(x = 1", "x IN"}
)

// Random returns n templates generated from seed. Roughly a quarter of the
// fragments are syntactically invalid, blocks nest up to two levels, and
// some blocks are left unclosed or carry statement separators.
func Random(seed uint64, n int) []Case {
	g := generator{rng: rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))} //nolint:gosec // reproducible test corpus, not security
	out := make([]Case, n)
	for i := range out {
		out[i] = Case{Name: fmt.Sprintf("random_%d_%d", seed, i), SQL: g.template()}
	}

	return out
}

type generator struct {
	rng *rand.Rand
}

func (g *generator) pick(valid, broken []string) string {
	if g.rng.IntN(4) == 0 {
		return broken[g.rng.IntN(len(broken))]
	}

	return valid[g.rng.IntN(len(valid))]
}

func (g *generator) template() string {
	var b strings.Builder
	stmts := 1 + g.rng.IntN(3)
	for s := range stmts {
		if s > 0 {
			b.WriteString(";\n")
		}
		if g.rng.IntN(5) == 0 {
			b.WriteString(g.block(1, func(int) string { return g.statement(2) }))

			continue
		}
		b.WriteString(g.statement(0))
	}
	if g.rng.IntN(2) == 0 {
		b.WriteString(";\n")
	}

	return b.String()
}

func (g *generator) statement(depth int) string {
	var b strings.Builder
	b.WriteString("SELECT ")
	items := 1 + g.rng.IntN(5)
	for i := range items {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(g.expr(depth))
		fmt.Fprintf(&b, " AS c%d", i)
	}
	b.WriteString(" FROM t")
	if g.rng.IntN(2) == 0 {
		b.WriteString(" WHERE ")
		if g.rng.IntN(2) == 0 {
			b.WriteString(g.block(depth, func(int) string { return g.pick(validConds, brokenConds) }))
		} else {
			b.WriteString(g.pick(validConds, brokenConds))
		}
	}

	return b.String()
}

func (g *generator) expr(depth int) string {
	if depth < 2 && g.rng.IntN(2) == 0 {
		return g.block(depth, g.expr)
	}

	return g.pick(validExprs, brokenExprs)
}

// block renders an {% if %} or {% for %} block whose bodies come from body.
func (g *generator) block(depth int, body func(int) string) string {
	var b strings.Builder
	inner := depth + 1
	if g.rng.IntN(6) == 0 {
		fmt.Fprintf(&b, "{%% for v in vs %%}%s{%% else %%}%s", body(inner), body(inner))
		if g.rng.IntN(12) != 0 {
			b.WriteString("{% endfor %}")
		}

		return b.String()
	}

	fmt.Fprintf(&b, "{%% if p%d %%}%s", g.rng.IntN(9), body(inner))
	for range g.rng.IntN(3) {
		fmt.Fprintf(&b, "{%% elif q%d %%}%s", g.rng.IntN(9), body(inner))
	}
	if g.rng.IntN(4) != 0 {
		b.WriteString("{% else %}")
		if g.rng.IntN(10) == 0 {
			b.WriteString("1; SELECT ")
		}
		b.WriteString(body(inner))
	}
	if g.rng.IntN(12) != 0 {
		b.WriteString("{% endif %}")
	}

	return b.String()
}
