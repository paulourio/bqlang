-- Corrected Form (Enforces strict point-in-time cutoffs on standardized entity_id/time columns)
SELECT entity_id,
       time                 AS cutoff_ts,
       credit_scorecard_val
  FROM ML.ENTITY_FEATURES_AT_TIME(
         TABLE `risk_scoring_05_feat.customer_daily_feat`,
         (
           SELECT CAST(customer_id AS STRING) AS entity_id,
                  transaction_ts              AS time
             FROM `fin_ledger_04_anl.transaction_fact`
            WHERE transaction_dt >= DATE '2026-03-01'
         ),
         num_rows             => 1,
         ignore_feature_nulls => TRUE
       );
