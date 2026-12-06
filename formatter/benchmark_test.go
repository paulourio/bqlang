package formatter_test

import (
	"strings"
	"testing"

	"github.com/paulourio/bqlang/formatter"
)

const (
	benchSmallQuery = `select user_id, count(*) as total from analytics.events where event_date >= '2026-01-01' group by user_id order by total desc limit 100`

	benchComplexQuery = `
-- Monthly revenue cohort breakdown
with raw_orders as (
  select o.order_id, o.customer_id, date_trunc(o.created_at, month) as order_month,
         sum(oi.quantity * oi.unit_price) as gross_amount,
         countif(oi.discount_amount > 0) as discounted_items
  from sales.orders as o
  inner join sales.order_items as oi on o.order_id = oi.order_id
  left join sales.customers as c on o.customer_id = c.customer_id and c.is_active = true
  where o.status in ('PAID', 'SHIPPED') and o.created_at >= timestamp('2025-01-01')
  group by all
),
ranked as (
  select order_id, customer_id, order_month, gross_amount, discounted_items,
         row_number() over (partition by customer_id order by order_month desc) as rn,
         case when gross_amount >= 1000 then 'enterprise' when gross_amount >= 200 then 'mid' else 'smb' end as tier
  from raw_orders
)
select order_month, tier, count(distinct customer_id) as customers, sum(gross_amount) as revenue
from ranked
where rn <= 12
group by 1, 2
qualify rank() over (partition by order_month order by revenue desc) <= 5
order by order_month desc, revenue desc
`

	benchTemplatedQuery = `
{% set metrics = ['revenue', 'orders', 'refunds'] %}
{# Incremental daily rollup #}
select date_trunc(created_at, day) as event_day,
       region_code
       {% for m in metrics %}, sum({{ m }}) as total_{{ m }}{% endfor %}
  from {{ ref('stg_payments') }}
 where 1 = 1
{% if is_incremental() %}
   AND created_at > (SELECT MAX(event_day) FROM {{ this }})
{% endif %}
{% if include_test %} OR is_test = TRUE {% endif %}
 group by all
`
	benchHeavilyCommentedQuery = `
-- Cohort query with inline and trailing comments on every clause
with raw_orders as (
  select o.order_id, -- primary key
         o.customer_id, -- customer reference
         date_trunc(o.created_at, month) as order_month, -- rollup grain
         sum(oi.quantity * oi.unit_price) as gross_amount, -- gross revenue
         countif(oi.discount_amount > 0) as discounted_items -- discounted line count
  from sales.orders as o -- orders fact table
  inner join sales.order_items as oi on o.order_id = oi.order_id -- line items
  left join sales.customers as c on o.customer_id = c.customer_id and c.is_active = true -- active only
  where o.status in ('PAID', 'SHIPPED') -- settled statuses
    and o.created_at >= timestamp('2025-01-01') -- cutoff
  group by all -- group all non-aggregates
)
select order_month, -- month
       count(distinct customer_id) as customers, -- unique buyers
       sum(gross_amount) as revenue -- total revenue
from raw_orders
group by 1 -- month ordinal
order by order_month desc -- newest first
`

	benchTypesAndPipeQuery = `
CREATE TABLE analytics.metrics (
  id INT64,
  tags Array<String>,
  meta Struct<period Range<Date>, attrs Map<String, Int64>>
);

FROM analytics.orders
|> WHERE status = 'PAID' AND amount > 100 AND region IN ('US', 'EU') -- active filter
|> JOIN analytics.customers ON orders.customer_id = customers.id AND customers.is_active = TRUE -- join active
|> AGGREGATE COUNT(*) AS order_cnt, SUM(amount) AS total_amt GROUP BY region;

SELECT a.id, -- primary key
       b.customer_name, -- display name
       alpha_col + beta_col + gamma_col + delta_col + epsilon_col AS total_score -- combined score
  FROM analytics.orders AS a
  JOIN analytics.customers AS b ON a.customer_id = b.id
  JOIN analytics.regions AS c ON b.region_id = c.id
 GROUP BY a.id, b.customer_name, total_score
 ORDER BY total_score DESC;
`

	benchTypesAndPipeWithDirectives = `
-- bqlang: format.type_style = AS_IS, format.soft_max_cols = 30
CREATE TABLE analytics.metrics (
  id INT64,
  tags Array<String>,
  meta Struct<period Range<Date>, attrs Map<String, Int64>>
);

-- bqlang: format.align_logical_with_clauses = true, format.align_trailing_comments = false
FROM analytics.orders
|> WHERE status = 'PAID' AND amount > 100 AND region IN ('US', 'EU') -- active filter
|> JOIN analytics.customers ON orders.customer_id = customers.id AND customers.is_active = TRUE -- join active
|> AGGREGATE COUNT(*) AS order_cnt, SUM(amount) AS total_amt GROUP BY region;

-- bqlang: format.align_trailing_comments = true, format.min_joins_to_separate_in_blocks = 2
SELECT a.id, -- primary key
       b.customer_name, -- display name
       alpha_col + beta_col + gamma_col + delta_col + epsilon_col AS total_score -- combined score
  FROM analytics.orders AS a
  JOIN analytics.customers AS b ON a.customer_id = b.id
  JOIN analytics.regions AS c ON b.region_id = c.id
 GROUP BY a.id, b.customer_name, total_score
 ORDER BY total_score DESC;
`
)

func buildLargeBenchScript(repeats int) string {
	var b strings.Builder
	b.Grow(repeats * (len(benchComplexQuery) + 4))

	for range repeats {
		b.WriteString(benchComplexQuery)
		b.WriteString(";\n")
	}

	return b.String()
}

func BenchmarkFormatSmallQuery(b *testing.B) {
	opts := formatter.DefaultPrintOptions()
	if _, err := formatter.Format(benchSmallQuery, opts); err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		if _, err := formatter.Format(benchSmallQuery, opts); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkFormatComplexQuery(b *testing.B) {
	opts := formatter.DefaultPrintOptions()
	if _, err := formatter.Format(benchComplexQuery, opts); err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		if _, err := formatter.Format(benchComplexQuery, opts); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkFormatTemplatedQuery(b *testing.B) {
	opts := formatter.DefaultPrintOptions()
	if _, err := formatter.Format(benchTemplatedQuery, opts); err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		if _, err := formatter.Format(benchTemplatedQuery, opts); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkFormatLargeScript(b *testing.B) {
	script := buildLargeBenchScript(20)
	opts := formatter.DefaultPrintOptions()

	if _, err := formatter.Format(script, opts); err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		if _, err := formatter.Format(script, opts); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkFormatHeavilyCommentedQuery(b *testing.B) {
	opts := formatter.DefaultPrintOptions()
	if _, err := formatter.Format(benchHeavilyCommentedQuery, opts); err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		if _, err := formatter.Format(benchHeavilyCommentedQuery, opts); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkFormatIdempotentDoublePass(b *testing.B) {
	opts := formatter.DefaultPrintOptions()
	if _, err := formatter.Format(benchComplexQuery, opts); err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		out1, err := formatter.Format(benchComplexQuery, opts)
		if err != nil {
			b.Fatal(err)
		}

		out2, err := formatter.Format(out1, opts)
		if err != nil {
			b.Fatal(err)
		}

		if out1 != out2 {
			b.Fatal("formatting is not idempotent")
		}
	}
}

func BenchmarkFormatTypesAndPipeDefault(b *testing.B) {
	opts := formatter.DefaultPrintOptions()
	if _, err := formatter.Format(benchTypesAndPipeQuery, opts); err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		if _, err := formatter.Format(benchTypesAndPipeQuery, opts); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkFormatTypesAndPipeExplicitOpts(b *testing.B) {
	opts := formatter.DefaultPrintOptions()
	opts.TypeStyle = formatter.AsIs
	opts.SoftMaxColumns = 30
	opts.AlignLogicalWithClauses = true
	opts.AlignTrailingComments = false
	opts.MinJoinsToSeparateInBlocks = 1

	if _, err := formatter.Format(benchTypesAndPipeQuery, opts); err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		if _, err := formatter.Format(benchTypesAndPipeQuery, opts); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkFormatTypesAndPipeWithDirectives(b *testing.B) {
	opts := formatter.DefaultPrintOptions()
	if _, err := formatter.Format(benchTypesAndPipeWithDirectives, opts); err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		if _, err := formatter.Format(benchTypesAndPipeWithDirectives, opts); err != nil {
			b.Fatal(err)
		}
	}
}
