-- Anti-Pattern: Self-Join for Deduplication (High Slot MS, Heavy Shuffle)
SELECT o.*
  FROM `retail_sales_04_anl.order_fact` AS o
       INNER JOIN
       (
         SELECT customer_id, MAX(order_ts) AS max_order_ts
           FROM `retail_sales_04_anl.order_fact`
          GROUP BY customer_id
       ) AS latest
       ON  o.customer_id = latest.customer_id
       AND o.order_ts    = latest.max_order_ts
