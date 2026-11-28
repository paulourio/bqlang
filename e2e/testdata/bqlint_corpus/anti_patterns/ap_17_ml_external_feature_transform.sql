-- Non-Compliant Form (Decoupled transforms force duplicate inference logic)
CREATE TEMP TABLE temp_prepped_feature_stg
AS (
  SELECT (age_qty - 35.0) / 12.0 AS scaled_age_val, target_val
    FROM `risk_scoring_06_trn.applicant_training_mtx`
);

CREATE MODEL `risk_scoring_06_trn.mdl_applicant_score`
OPTIONS (
  model_type       = 'LINEAR_REG',
  input_label_cols = ['target_val']
)
AS (
  SELECT *
    FROM temp_prepped_feature_stg
);
