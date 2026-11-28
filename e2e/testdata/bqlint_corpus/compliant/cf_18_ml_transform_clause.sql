-- Corrected Form (Embeds preprocessing into compiled model artifact)
CREATE MODEL `risk_scoring_06_trn.mdl_applicant_score`
TRANSFORM (
  ML.STANDARD_SCALER(age_qty) OVER () AS scaled_age_val,
  target_val
)
OPTIONS (
  model_type       = 'LINEAR_REG',
  input_label_cols = ['target_val']
)
AS (
  SELECT age_qty, target_val
    FROM `risk_scoring_06_trn.applicant_training_mtx`
);
