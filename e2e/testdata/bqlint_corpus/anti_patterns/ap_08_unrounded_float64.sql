-- Non-Compliant Form (Emits unrounded IEEE 754 floating-point noise)
CREATE OR REPLACE TABLE `retail_sales_08_met.daily_order_metric_met`
AS (
  SELECT customer_id,
         AVG(order_amt)                                AS avg_order_amt,
         SUM(order_amt * discount_rt) / SUM(order_amt) AS effective_discount_rt
    FROM `retail_sales_04_anl.order_fact`
   GROUP BY customer_id
);
