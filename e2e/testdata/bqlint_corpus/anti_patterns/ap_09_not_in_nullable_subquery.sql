-- Non-Compliant Form (Returns zero rows if churned_customer_dim contains any NULL customer_id)
SELECT c.customer_id, c.customer_nm
  FROM `retail_sales_04_anl.customer_dim` AS c
 WHERE c.customer_id NOT IN (
         SELECT customer_id
           FROM `crm_intel_04_anl.churned_customer_dim`
       );
