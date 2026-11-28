-- Compliant Form 2: Localized projection from an author-controlled CTE
WITH
  filtered_events AS (
    SELECT event_id, user_id, event_ts
      FROM `telem_traffic_01_lnd.raw_event_jnl`
     WHERE event_dt = CURRENT_DATE()
  )
SELECT *
  FROM filtered_events;
