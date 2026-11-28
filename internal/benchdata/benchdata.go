// Package benchdata generates deterministic GoogleSQL inputs shared by the
// extraction, linter, and CLI benchmarks so every layer measures the same
// best-case, typical, and adversarial workloads.
package benchdata

import (
	"fmt"
	"strings"
)

// Case is a named benchmark input.
type Case struct {
	Name     string
	Filename string
	SQL      string
}

// Small returns a single trivial statement (best case).
func Small() string {
	return "SELECT user_id, country FROM `proj.ds.users` WHERE user_id = 1;\n"
}

// Typical returns a realistic dbt-style model: CTEs, joins, a window,
// CASE, aggregates, and a QUALIFY filter.
func Typical() string {
	return typicalN(0)
}

func typicalN(n int) string {
	return fmt.Sprintf(`WITH orders_%[1]d AS (
  SELECT order_id, user_id, amount, status, created_ts
    FROM `+"`proj.ds.orders`"+`
   WHERE created_ts >= TIMESTAMP '2026-01-01'
),
users_%[1]d AS (
  SELECT user_id, country, signup_dt
    FROM `+"`proj.ds.users`"+`
),
ranked_%[1]d AS (
  SELECT o.order_id,
         o.user_id,
         u.country,
         o.amount,
         CASE WHEN o.status = 'paid' THEN 'P'
              WHEN o.status = 'refunded' THEN 'R'
              ELSE 'O'
         END AS status_cd,
         ROW_NUMBER() OVER (PARTITION BY o.user_id ORDER BY o.created_ts DESC) AS rn
    FROM orders_%[1]d AS o
    LEFT JOIN users_%[1]d AS u
      ON o.user_id = u.user_id
)
SELECT r.country,
       r.status_cd,
       COUNT(*) AS order_cnt,
       COUNTIF(r.amount > 100) AS big_order_cnt,
       ROUND(SUM(r.amount), 2) AS total_amt,
       ROUND(AVG(r.amount), 2) AS avg_amt
  FROM ranked_%[1]d AS r
 WHERE r.rn <= 10
 GROUP BY r.country, r.status_cd
HAVING COUNT(*) > 1
 ORDER BY total_amt DESC
 LIMIT 100;
`, n)
}

// Script returns n distinct typical statements in one file (large-file case).
// Statements differ by CTE suffix so per-statement caches cannot dedupe them.
func Script(n int) string {
	var b strings.Builder
	for i := range n {
		b.WriteString(typicalN(i))
		b.WriteByte('\n')
	}

	return b.String()
}

// DeepNesting returns a statement with a depth-deep nested function-call
// pyramid (adversarial for recursive walkers and chained-call rules).
func DeepNesting(depth int) string {
	expr := "user_id"
	for i := range depth {
		if i%2 == 0 {
			expr = "IFNULL(" + expr + ", 0)"
		} else {
			expr = "ABS(" + expr + ")"
		}
	}

	return "SELECT " + expr + " AS v FROM `proj.ds.users`;\n"
}

// WideSelect returns a statement projecting n computed columns (adversarial
// for per-column alias, duplicate, and qualification rules).
func WideSelect(n int) string {
	var b strings.Builder
	b.WriteString("SELECT\n")
	for i := range n {
		if i > 0 {
			b.WriteString(",\n")
		}
		fmt.Fprintf(&b, "  CASE WHEN o.amount > %d THEN o.amount * %d ELSE NULL END AS c%d", i, i+1, i)
	}
	b.WriteString("\n  FROM `proj.ds.orders` AS o\n  JOIN `proj.ds.users` AS u ON o.user_id = u.user_id;\n")

	return b.String()
}

// JinjaHeavy returns a dbt template with n Jinja expressions, tags, and
// comments interleaved with SQL (adversarial for projection and OffsetMap).
func JinjaHeavy(n int) string {
	var b strings.Builder
	b.WriteString("{{ config(materialized='table') }}\n{# model header #}\nSELECT\n")
	for i := range n {
		if i > 0 {
			b.WriteString(",\n")
		}
		fmt.Fprintf(&b, "  {%% if var('flag_%d', true) %%}{{ adapter.quote('col_%d') }}{%% else %%}NULL{%% endif %%} AS c%d", i, i, i)
	}
	b.WriteString("\n  FROM {{ ref('orders') }}\n WHERE created_ts >= '{{ var(\"start\") }}';\n")

	return b.String()
}

// Cases returns the canonical benchmark matrix: best, typical, and
// adversarial inputs.
func Cases() []Case {
	return []Case{
		{Name: "small", Filename: "small.sql", SQL: Small()},
		{Name: "typical", Filename: "typical.sql", SQL: Typical()},
		{Name: "script50", Filename: "script50.sql", SQL: Script(50)},
		{Name: "deep150", Filename: "deep150.sql", SQL: DeepNesting(150)},
		{Name: "wide500", Filename: "wide500.sql", SQL: WideSelect(500)},
		{Name: "jinja200", Filename: "jinja200.sql.j2", SQL: JinjaHeavy(200)},
	}
}
