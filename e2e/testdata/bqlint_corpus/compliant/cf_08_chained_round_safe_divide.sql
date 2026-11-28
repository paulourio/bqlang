-- Corrected Form (Chains .ROUND() onto output fields calibrated to domain precision)
CREATE OR REPLACE TABLE `retail_sales_08_met.daily_order_metric_met`
AS (
  SELECT customer_id,
         AVG(order_amt).ROUND(2)                                                        AS avg_order_amt,
         SAFE_DIVIDE(SUM(order_amt * discount_rt), SUM(order_amt)).IFNULL(0.0).ROUND(4) AS effective_discount_rt
    FROM `retail_sales_04_anl.order_fact`
   GROUP BY customer_id
);
