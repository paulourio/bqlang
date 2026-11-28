-- Non-Compliant Form (Shuffles 16-byte NUMERIC values across 100M keys)
SELECT account_id,
       CAST(SUM(transaction_amt) AS FLOAT64).ROUND(2) AS transaction_tot_amt
  FROM `fin_ledger_04_anl.ledger_entry_fact`
 GROUP BY account_id;
