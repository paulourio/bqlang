-- Non-Compliant Form (Inside-out nested pyramid separates functions from trailing parameters)
SELECT customer_id,
       ROUND(MAX(order_amt), 2)                                                                     AS max_order_amt,
       ROUND(GREATEST(IFNULL(SAFE_DIVIDE(SUM(order_amt - cost_amt), SUM(order_amt)), 0.0), 0.0), 4) AS margin_rt
  FROM `retail_sales_04_anl.order_fact`
 WHERE order_dt >= '2026-01-01'
 GROUP BY customer_id;
