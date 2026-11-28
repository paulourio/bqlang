-- Non-Compliant Form (Places partition boundary in ON clause, purging historical partitions)
MERGE INTO `telem_traffic_01_lnd.daily_event_jnl` AS target
USING `telem_traffic_02_str.event_delta_stg` AS source
   ON     target.event_dt >= '2026-03-24'
      AND target.event_id = source.event_id
 WHEN MATCHED THEN
      UPDATE SET
        target.payload_txt = source.payload_txt
 WHEN NOT MATCHED BY SOURCE THEN
      DELETE;
