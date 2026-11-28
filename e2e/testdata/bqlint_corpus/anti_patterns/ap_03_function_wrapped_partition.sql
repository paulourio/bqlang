-- Non-Compliant Form (Evaluates function on every row; scans entire table)
SELECT COUNT(*) AS action_qty
  FROM `telem_traffic_04_anl.user_action_fact`
 WHERE EXTRACT(YEAR FROM event_ts) = 2026
   AND EXTRACT(MONTH FROM event_ts) = 3;
