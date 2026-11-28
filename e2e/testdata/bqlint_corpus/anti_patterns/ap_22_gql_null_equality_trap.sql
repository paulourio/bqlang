-- bqfmt: skip
-- Non-Compliant Form (Drops nodes where credit_tier_cd property is missing)
SELECT *
  FROM GRAPH_TABLE (
         `fin_network_04_anl.fin_network_graph`
         MATCH (n:Account)
         WHERE n.credit_tier_cd = NULL
         RETURN n.account_id
       );
