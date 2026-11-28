-- Non-Compliant Form (Relies on non-enforced primary key; fans out on duplicates)
SELECT o.order_id, c.customer_id, c.customer_nm
  FROM `retail_sales_04_anl.order_fact` AS o
       INNER JOIN
       `retail_sales_04_anl.customer_dim` AS c
       ON o.customer_id = c.customer_id;
