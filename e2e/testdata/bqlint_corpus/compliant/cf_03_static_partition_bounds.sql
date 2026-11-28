-- Corrected Form (Static bounds enable compilation-time partition pruning)
SELECT COUNT(*) AS action_qty
  FROM `telem_traffic_04_anl.user_action_fact`
 WHERE event_ts >= '2026-03-01 00:00:00 UTC'
   AND event_ts < '2026-04-01 00:00:00 UTC';
