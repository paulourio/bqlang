-- Anti-Pattern 1: Unnecessary column scan on wide persistent table (85 columns read)
SELECT *
  FROM `telem_traffic_01_lnd.raw_event_jnl`
 WHERE event_dt = CURRENT_DATE();
