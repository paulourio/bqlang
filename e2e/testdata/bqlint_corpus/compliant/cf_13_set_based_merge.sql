-- Corrected Form (Single atomic set-based MERGE)
MERGE INTO `retail_sales_04_anl.order_fact` AS target
USING `retail_sales_02_str.order_update_stg` AS source
   ON target.order_id = source.order_id
 WHEN MATCHED THEN
      UPDATE SET
        target.order_status_cd = source.new_status_cd;
