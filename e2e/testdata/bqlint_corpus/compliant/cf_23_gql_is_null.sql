-- Corrected Form (Checks nullness explicitly)
SELECT *
  FROM GRAPH_TABLE (
         `fin_network_04_anl.fin_network_graph`
         MATCH (n:Account)
         WHERE n.credit_tier_cd IS NULL
         RETURN n.account_id
       );
