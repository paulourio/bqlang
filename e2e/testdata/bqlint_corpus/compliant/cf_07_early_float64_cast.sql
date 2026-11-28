-- Corrected Form (Converts to FLOAT64 before shuffle when approximate precision suffices)
SELECT account_id,
       SUM(
         CAST(transaction_amt AS FLOAT64)
       ).ROUND(2) AS transaction_tot_amt
  FROM `fin_ledger_04_anl.ledger_entry_fact`
 GROUP BY account_id;
