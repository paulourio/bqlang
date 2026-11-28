-- Anti-Pattern 2: Wildcard scan on external table with uncontrolled schema drift
SELECT *
  FROM `ext_partner_01_lnd.partner_event_raw`;
