-- Corrected Form 1: NOT EXISTS preserves correct set exclusion semantics
SELECT c.customer_id, c.customer_nm
  FROM `retail_sales_04_anl.customer_dim` AS c
 WHERE NOT EXISTS(
             SELECT 1
               FROM `crm_intel_04_anl.churned_customer_dim` AS ch
              WHERE ch.customer_id = c.customer_id
       );
