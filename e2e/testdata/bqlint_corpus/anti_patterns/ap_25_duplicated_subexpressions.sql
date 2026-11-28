-- Non-Compliant Form (Duplicates aggregate subexpressions across numerator, denominator, and reserve)
SELECT merchant_id,
       ROUND(SAFE_DIVIDE((SUM(order_amt) - SUM(refund_amt)) - SUM(fee_amt), SUM(order_amt) - SUM(refund_amt)), 4) AS net_margin_rt,
       ROUND(((SUM(order_amt) - SUM(refund_amt)) - SUM(fee_amt)) * 0.10, 2)                                       AS reserve_hold_amt
  FROM `fin_ledger_04_anl.merchant_settlement_fact`
 WHERE settlement_dt >= '2026-01-01'
 GROUP BY merchant_id;
