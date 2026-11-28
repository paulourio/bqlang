-- Corrected Form (Translates condition into an explicit theta join)
SELECT o.order_id, p.promotion_cd
  FROM `retail_sales_04_anl.order_fact` AS o
       INNER JOIN
       `retail_promo_04_anl.promotion_dim` AS p
       ON o.order_amt >= p.min_order_amt;
