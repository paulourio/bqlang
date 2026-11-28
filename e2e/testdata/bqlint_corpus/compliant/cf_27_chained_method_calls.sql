-- Corrected Form (Left-to-right chained calls on post-aggregate and scalar expressions)
SELECT customer_id,
       MAX(order_amt).ROUND(2)                                                                   AS max_order_amt,
       SAFE_DIVIDE(SUM(order_amt - cost_amt), SUM(order_amt)).IFNULL(0.0).GREATEST(0.0).ROUND(4) AS margin_rt
  FROM `retail_sales_04_anl.order_fact`
 WHERE order_dt >= '2026-01-01'
 GROUP BY customer_id;
