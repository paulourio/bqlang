-- Corrected Form 2: Anti-join via LEFT JOIN ... WHERE IS NULL
SELECT c.customer_id, c.customer_nm
  FROM `retail_sales_04_anl.customer_dim` AS c
       LEFT JOIN
       `crm_intel_04_anl.churned_customer_dim` AS ch
       ON c.customer_id = ch.customer_id
 WHERE ch.customer_id IS NULL;
