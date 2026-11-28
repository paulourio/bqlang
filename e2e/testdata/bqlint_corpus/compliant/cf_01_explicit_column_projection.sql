-- Compliant Form 1: Explicit column projection on persistent storage
SELECT event_id, user_id, event_ts
  FROM `telem_traffic_01_lnd.raw_event_jnl`
 WHERE event_dt = CURRENT_DATE();
