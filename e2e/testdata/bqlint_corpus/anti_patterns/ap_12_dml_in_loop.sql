-- Non-Compliant Form (Iterative single-row updates consume massive slot quotas)
FOR row_rec IN (
  SELECT order_id, new_status_cd
    FROM `retail_sales_02_str.order_update_stg`
)
DO
  UPDATE `retail_sales_04_anl.order_fact`
     SET order_status_cd = row_rec.new_status_cd
   WHERE order_id = row_rec.order_id;
END FOR;
