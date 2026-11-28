-- Corrected Form (Single table scan with in-memory window filter)
 SELECT order_id, customer_id, order_amt
   FROM `retail_sales_04_anl.order_fact`
QUALIFY ROW_NUMBER() OVER (
          PARTITION BY customer_id
              ORDER BY order_ts DESC
        ) = 1;
