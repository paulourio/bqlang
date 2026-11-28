-- Non-Compliant Form (May evaluate daily_totals twice across separate joins)
WITH
  daily_totals AS (
    SELECT customer_id, SUM(transaction_amt) AS spend_tot_amt
      FROM `fin_ledger_04_anl.transaction_fact`
     WHERE transaction_dt = CURRENT_DATE()
     GROUP BY customer_id
  )
SELECT a.customer_id, a.spend_tot_amt, b.credit_limit_amt
  FROM daily_totals AS a
       LEFT JOIN
       `fin_ledger_04_anl.credit_limit_dim` AS b
       ON a.customer_id = b.customer_id
 UNION ALL
SELECT c.customer_id, c.spend_tot_amt, 0
  FROM daily_totals AS c
 WHERE c.spend_tot_amt > 5000.00;
