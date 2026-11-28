-- Non-Compliant Form (Silently drops customers who have placed zero orders)
SELECT c.customer_id, t.transaction_id, t.transaction_amt
  FROM `retail_sales_04_anl.customer_dim` AS c,
       UNNEST(c.transactions) AS t;
