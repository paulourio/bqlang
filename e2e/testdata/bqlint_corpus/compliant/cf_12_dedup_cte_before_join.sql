-- Corrected Form (Explicitly deduplicates on primary key prior to joining)
WITH
  unique_customers AS (
     SELECT customer_id, customer_nm
       FROM `retail_sales_04_anl.customer_dim`
    QUALIFY ROW_NUMBER() OVER (
              PARTITION BY customer_id
                  ORDER BY update_ts DESC
            ) = 1
  )
SELECT o.order_id, c.customer_id, c.customer_nm
  FROM `retail_sales_04_anl.order_fact` AS o
       INNER JOIN
       unique_customers AS c
       ON o.customer_id = c.customer_id;
