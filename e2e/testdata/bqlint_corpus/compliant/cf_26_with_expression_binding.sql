-- Corrected Form (Binds local variables once inside WITH() and chains output rounding)
SELECT merchant_id,
       WITH(
         net_sales_amt AS SUM(order_amt) - SUM(refund_amt),
         fee_tot_amt   AS SUM(fee_amt),
         SAFE_DIVIDE(net_sales_amt - fee_tot_amt, net_sales_amt).IFNULL(0.0).ROUND(4)
       ) AS net_margin_rt,
       WITH(
         net_sales_amt AS SUM(order_amt) - SUM(refund_amt),
         fee_tot_amt   AS SUM(fee_amt),
         ((net_sales_amt - fee_tot_amt) * 0.10).GREATEST(0.0).ROUND(2)
       ) AS reserve_hold_amt
  FROM `fin_ledger_04_anl.merchant_settlement_fact`
 WHERE settlement_dt >= '2026-01-01'
 GROUP BY merchant_id;
