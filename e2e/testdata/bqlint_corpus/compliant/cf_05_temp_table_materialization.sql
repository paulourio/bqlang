-- Corrected Form (Materializes intermediate state into a temporary table)
CREATE TEMP TABLE temp_daily_spend_agg
AS (
  SELECT customer_id, SUM(transaction_amt) AS spend_tot_amt
    FROM `fin_ledger_04_anl.transaction_fact`
   WHERE transaction_dt = CURRENT_DATE()
   GROUP BY customer_id
);

SELECT a.customer_id, a.spend_tot_amt, b.credit_limit_amt
  FROM temp_daily_spend_agg AS a
       LEFT JOIN
       `fin_ledger_04_anl.credit_limit_dim` AS b
       ON a.customer_id = b.customer_id
 UNION ALL
SELECT c.customer_id, c.spend_tot_amt, 0
  FROM temp_daily_spend_agg AS c
 WHERE c.spend_tot_amt > 5000.00;
