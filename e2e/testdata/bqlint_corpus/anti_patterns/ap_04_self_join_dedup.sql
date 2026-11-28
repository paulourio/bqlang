-- Non-Compliant Form (Two table scans plus distributed hash join)
SELECT o.order_id, o.customer_id, o.order_amt
  FROM `retail_sales_04_anl.order_fact` AS o
       INNER JOIN
       (
         SELECT customer_id, MAX(order_ts) AS latest_order_ts
           FROM `retail_sales_04_anl.order_fact`
          GROUP BY customer_id
       ) AS m
       ON  o.customer_id = m.customer_id
       AND o.order_ts    = m.latest_order_ts;
