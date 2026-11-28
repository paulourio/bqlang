-- bqfmt: skip
-- Non-Compliant Form (Dispatches 50 million API calls over unpartitioned table)
SELECT customer_id,
       AI.GENERATE(feedback_txt, connection_id => 'us.vertex_conn').result AS sentiment_txt
  FROM `crm_care_04_anl.customer_feedback_fact`;
