-- Non-Compliant Form (Syntax error: scaler requires empty window specification)
CREATE OR REPLACE MODEL `risk_scoring_06_trn.mdl_loan_risk`
TRANSFORM (
  ML.STANDARD_SCALER(income_amt) AS scaled_income_val,
  is_defaulted_ind
)
OPTIONS (
  model_type       = 'LOGISTIC_REG',
  input_label_cols = ['is_defaulted_ind']
)
AS (
  SELECT income_amt, is_defaulted_ind
    FROM `lend_loan_04_anl.loan_application_fact`
);
