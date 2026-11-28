-- Corrected Form (Filters recent unanalyzed records with explicit bounds)
SELECT customer_id,
       AI.GENERATE(feedback_txt, connection_id => 'us.vertex_conn').result AS sentiment_txt
  FROM `crm_care_04_anl.customer_feedback_fact`
 WHERE feedback_dt >= DATE_SUB(CURRENT_DATE(), INTERVAL 1 DAY)
   AND sentiment_status_cd = 'PENDING';
