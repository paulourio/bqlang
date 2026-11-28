-- bqfmt: skip
-- ============================================================================
-- GOOGLESQL MULTI-LEVEL AGGREGATION PATTERNS
-- ============================================================================
-- Demonstrates multi-level aggregation using the inner GROUP BY modifier within
-- aggregate function calls. Includes canonical queries from official GoogleSQL
-- documentation as well as production patterns for risk, retail, and telemetry.
-- Note: Protected with '-- bqfmt: skip' because bqfmt silently strips inner
-- GROUP BY and HAVING modifiers inside outer aggregate function arguments.
-- ============================================================================
-- ----------------------------------------------------------------------------
-- 1. OFFICIAL DOCUMENTATION CANONICAL EXAMPLES
-- ----------------------------------------------------------------------------
-- Example 1.1: Canonical Multi-Level Aggregation (Average Daily Sales)
-- Computes the average of daily sales sums per product in a single SELECT step.
WITH
  sales AS (
    SELECT 'Apples'                        AS product_nm,
           100                             AS revenue_amt,
           TIMESTAMP '2026-01-01 10:00:00' AS sale_ts
     UNION ALL
    SELECT 'Apples', 150, TIMESTAMP '2026-01-01 12:00:00'
     UNION ALL
    SELECT 'Apples', 200, TIMESTAMP '2026-01-02 10:00:00'
     UNION ALL
    SELECT 'Oranges', 50, TIMESTAMP '2026-01-01 10:00:00'
     UNION ALL
    SELECT 'Oranges', 60, TIMESTAMP '2026-01-02 10:00:00'
     UNION ALL
    SELECT 'Oranges', 70, TIMESTAMP '2026-01-02 12:00:00'
  )
SELECT product_nm,
       ROUND(AVG(SUM(revenue_amt) GROUP BY DATE(sale_ts)), 2) AS avg_daily_sales_amt
  FROM sales
 GROUP BY product_nm
 ORDER BY product_nm;

-- Example 1.2: Classic Subquery Equivalent of Example 1.1
-- Demonstrates the two-stage aggregation pattern replaced by multi-level syntax.
WITH
  sales AS (
    SELECT 'Apples'                        AS product_nm,
           100                             AS revenue_amt,
           TIMESTAMP '2026-01-01 10:00:00' AS sale_ts
     UNION ALL
    SELECT 'Apples', 150, TIMESTAMP '2026-01-01 12:00:00'
     UNION ALL
    SELECT 'Apples', 200, TIMESTAMP '2026-01-02 10:00:00'
     UNION ALL
    SELECT 'Oranges', 50, TIMESTAMP '2026-01-01 10:00:00'
     UNION ALL
    SELECT 'Oranges', 60, TIMESTAMP '2026-01-02 10:00:00'
     UNION ALL
    SELECT 'Oranges', 70, TIMESTAMP '2026-01-02 12:00:00'
  )
SELECT product_nm, ROUND(AVG(daily_sales_amt), 2) AS avg_daily_sales_amt
  FROM (
         SELECT product_nm, SUM(revenue_amt) AS daily_sales_amt
           FROM sales
          GROUP BY product_nm,
                   DATE(sale_ts)
       )
 GROUP BY product_nm
 ORDER BY product_nm;

-- Example 1.3: Avoiding Overcounting in One-to-Many Joins
-- Parent salary duplicated across child records is evaluated exactly once per employee.
WITH
  employees AS (
    SELECT 101       AS employee_id,
           'Alice'   AS employee_nm,
           120000.00 AS salary_amt
     UNION ALL
    SELECT 102, 'Bob', 95000.00
     UNION ALL
    SELECT 103, 'Carol', 110000.00
  ),
  dependents AS (
    SELECT 101     AS employee_id,
           'Child' AS relationship_cd
     UNION ALL
    SELECT 101, 'Child'
     UNION ALL
    SELECT 102, 'Spouse'
     UNION ALL
    SELECT 102, 'Child'
     UNION ALL
    SELECT 103, 'Child'
  )
SELECT ROUND(AVG(ANY_VALUE(e.salary_amt) GROUP BY e.employee_id), 2) AS avg_salary_amt
  FROM employees AS e
       INNER JOIN
       dependents AS d
       USING (employee_id)
 WHERE d.relationship_cd = 'Child';

-- Example 1.4: Classic Subquery Equivalent of Example 1.3
-- Collapses duplicated salary rows in a subquery before the outer average.
WITH
  employees AS (
    SELECT 101       AS employee_id,
           'Alice'   AS employee_nm,
           120000.00 AS salary_amt
     UNION ALL
    SELECT 102, 'Bob', 95000.00
     UNION ALL
    SELECT 103, 'Carol', 110000.00
  ),
  dependents AS (
    SELECT 101     AS employee_id,
           'Child' AS relationship_cd
     UNION ALL
    SELECT 101, 'Child'
     UNION ALL
    SELECT 102, 'Spouse'
     UNION ALL
    SELECT 102, 'Child'
     UNION ALL
    SELECT 103, 'Child'
  )
SELECT ROUND(AVG(salary_per_emp_amt), 2) AS avg_salary_amt
  FROM (
         SELECT ANY_VALUE(e.salary_amt) AS salary_per_emp_amt
           FROM employees AS e
                INNER JOIN
                dependents AS d
                USING (employee_id)
          WHERE d.relationship_cd = 'Child'
          GROUP BY e.employee_id
       );

-- Example 1.5: Filtering Intermediate Groups with Inner HAVING
-- The inner HAVING clause prunes daily totals below 120 before computing product average.
WITH
  sales AS (
    SELECT 'Apples'                        AS product_nm,
           100                             AS revenue_amt,
           TIMESTAMP '2026-01-01 10:00:00' AS sale_ts
     UNION ALL
    SELECT 'Apples', 150, TIMESTAMP '2026-01-01 12:00:00'
     UNION ALL
    SELECT 'Apples', 200, TIMESTAMP '2026-01-02 10:00:00'
     UNION ALL
    SELECT 'Oranges', 50, TIMESTAMP '2026-01-01 10:00:00'
     UNION ALL
    SELECT 'Oranges', 60, TIMESTAMP '2026-01-02 10:00:00'
     UNION ALL
    SELECT 'Oranges', 70, TIMESTAMP '2026-01-02 12:00:00'
  )
SELECT product_nm,
       ROUND(
         AVG(SUM(revenue_amt) GROUP BY DATE(sale_ts) HAVING SUM(revenue_amt) >= 120),
         2
       ) AS avg_qualifying_daily_sales_amt
  FROM sales
 GROUP BY product_nm
 ORDER BY product_nm;

-- ----------------------------------------------------------------------------
-- 2. PRODUCTION-GRADE ADVANCED ANALYTICAL PATTERNS
-- ----------------------------------------------------------------------------
-- Pattern 2.1: Retail Basket Depth (Average Distinct Categories per Session)
-- Evaluates the diversity of category browsing per session across acquisition channels.
SELECT acquisition_channel_cd,
       COUNT(DISTINCT session_id)                                     AS session_tot_qty,
       ROUND(AVG(COUNT(DISTINCT category_id) GROUP BY session_id), 2) AS category_avg_qty,
       ROUND(MAX(COUNT(DISTINCT category_id) GROUP BY session_id), 0) AS category_max_qty
  FROM `enterprise.retail_traffic_04_anl.web_event_fact`
 WHERE event_dt >= DATE_SUB(CURRENT_DATE(), INTERVAL 30 DAY)
 GROUP BY acquisition_channel_cd;

-- Pattern 2.2: Financial Velocity & Surge Spike Detection
-- Calculates peak hourly transaction volume and compares against the daily mean.
SELECT merchant_id,
       merchant_category_cd,
       ROUND(MAX(SUM(transaction_amt) GROUP BY TIMESTAMP_TRUNC(transaction_ts, HOUR)), 2) AS peak_hourly_vol_amt,
       ROUND(AVG(SUM(transaction_amt) GROUP BY TIMESTAMP_TRUNC(transaction_ts, HOUR)), 2) AS avg_hourly_vol_amt,
       ROUND(
         SAFE_DIVIDE(
           MAX(SUM(transaction_amt) GROUP BY TIMESTAMP_TRUNC(transaction_ts, HOUR)),
           AVG(SUM(transaction_amt) GROUP BY TIMESTAMP_TRUNC(transaction_ts, HOUR))
         ),
         2
       )                                                                                  AS surge_rt
  FROM `enterprise.fin_card_04_anl.card_transaction_fact`
 WHERE transaction_dt = CURRENT_DATE()
 GROUP BY merchant_id, merchant_category_cd
HAVING surge_rt >= 3.0;

-- Pattern 2.3: Telemetry SLA Monitoring (P95 Hourly Ingestion Peak)
-- Computes the 95th percentile of hourly event ingest across distinct microservices.
SELECT service_nm,
       deployment_environment_cd,
       APPROX_QUANTILES(
         SUM(event_qty),
         100
         GROUP BY TIMESTAMP_TRUNC(event_ts, HOUR)
       )[OFFSET(95)] AS p95_hourly_event_qty
  FROM `enterprise.telem_service_08_met.service_metric_met`
 WHERE metric_dt >= DATE_SUB(CURRENT_DATE(), INTERVAL 7 DAY)
 GROUP BY service_nm, deployment_environment_cd;

-- Pattern 2.4: Multi-Level Aggregation in Pipe Query Syntax (|>)
-- Composes multi-level reduction linearly within the |> AGGREGATE operator.
FROM `enterprise.retail_sales_04_anl.order_fact`
|> WHERE order_dt >= DATE_SUB(CURRENT_DATE(), INTERVAL 90 DAY)
   AND   order_status_cd = 'COMPLETED'
|> AGGREGATE
     ROUND(AVG(SUM(order_amt) GROUP BY order_dt), 2) AS avg_daily_revenue_amt,
     ROUND(MAX(SUM(order_amt) GROUP BY order_dt), 2) AS max_daily_revenue_amt,
     COUNT(DISTINCT customer_id)                     AS customer_tot_qty
   GROUP BY region_cd
|> WHERE avg_daily_revenue_amt >= 5000.00
|> ORDER BY avg_daily_revenue_amt DESC;
