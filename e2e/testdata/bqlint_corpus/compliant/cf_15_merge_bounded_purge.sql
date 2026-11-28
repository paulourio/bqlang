-- Corrected Form (Bounds purge scope explicitly on the match clause)
MERGE INTO `telem_traffic_01_lnd.daily_event_jnl` AS target
USING `telem_traffic_02_str.event_delta_stg` AS source
   ON     target.event_dt = source.event_dt
      AND target.event_id = source.event_id
 WHEN MATCHED THEN
      UPDATE SET
        target.payload_txt = source.payload_txt
 WHEN NOT MATCHED BY SOURCE AND target.event_dt = '2026-03-24' THEN
      DELETE;
