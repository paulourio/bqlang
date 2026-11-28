-- Corrected Form (Flattened top-level CTEs execute identically while reading top-to-bottom)
WITH
  customer_spend AS (
    SELECT customer_id, SUM(order_amt) AS order_tot_amt
      FROM `retail_sales_04_anl.order_fact`
     WHERE order_dt >= '2026-01-01'
       AND order_status_cd = 'COMPLETED'
     GROUP BY customer_id
  ),
  active_customers AS (
    SELECT customer_id, tier_cd
      FROM `retail_sales_04_anl.customer_dim`
     WHERE is_active_ind = TRUE
  )
SELECT c.tier_cd, AVG(s.order_tot_amt).ROUND(2) AS avg_tier_spend_amt
  FROM customer_spend AS s
       INNER JOIN
       active_customers AS c
       ON s.customer_id = c.customer_id
 GROUP BY c.tier_cd;
