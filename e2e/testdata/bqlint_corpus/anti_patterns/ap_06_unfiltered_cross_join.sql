-- Non-Compliant Form (Emits billions of synthetic tuples into shuffle)
SELECT o.order_id, p.promotion_cd
  FROM `retail_sales_04_anl.order_fact` AS o
       CROSS JOIN
       `retail_promo_04_anl.promotion_dim` AS p
 WHERE o.order_amt >= p.min_order_amt;
