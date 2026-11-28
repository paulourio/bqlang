-- Non-Compliant Form (Nested derived tables force bottom-up reading)
SELECT c.tier_cd, AVG(cust_agg.order_tot_amt).ROUND(2) AS avg_tier_spend_amt
  FROM (
         SELECT customer_id, SUM(order_amt) AS order_tot_amt
           FROM `retail_sales_04_anl.order_fact`
          WHERE order_dt >= '2026-01-01'
            AND order_status_cd = 'COMPLETED'
          GROUP BY customer_id
       ) AS cust_agg
       INNER JOIN
       (
         SELECT customer_id, tier_cd
           FROM `retail_sales_04_anl.customer_dim`
          WHERE is_active_ind = TRUE
       ) AS c
       ON cust_agg.customer_id = c.customer_id
 GROUP BY c.tier_cd;
