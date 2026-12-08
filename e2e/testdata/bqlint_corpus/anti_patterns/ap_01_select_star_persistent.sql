-- Anti-Pattern 1: Unnecessary column scan on wide persistent table (columns discarded downstream)
WITH
  raw_events AS (
    SELECT *
      FROM `telem_traffic_01_lnd.raw_event_jnl`
     WHERE event_dt = CURRENT_DATE()
  )
SELECT event_id, user_id
  FROM raw_events;
