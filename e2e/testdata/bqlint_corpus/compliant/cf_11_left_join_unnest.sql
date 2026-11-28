-- Corrected Form (LEFT JOIN preserves parent customer records lacking transactions)
SELECT c.customer_id, t.transaction_id, t.transaction_amt
  FROM `retail_sales_04_anl.customer_dim` AS c
       LEFT JOIN
       UNNEST(c.transactions) AS t;
