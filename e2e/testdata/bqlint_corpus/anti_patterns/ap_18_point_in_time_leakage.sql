-- bqfmt: skip
-- Non-Compliant Form (Joins future feature values to historic events)
SELECT t.transaction_id, f.credit_scorecard_val
  FROM `fin_ledger_04_anl.transaction_fact` AS t
       INNER JOIN
       `risk_scoring_05_feat.customer_daily_feat` AS f
       ON t.customer_id = f.customer_id;
