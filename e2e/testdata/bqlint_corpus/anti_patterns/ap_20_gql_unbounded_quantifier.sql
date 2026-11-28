-- bqfmt: skip
-- Non-Compliant Form (Unbounded traversal causes combinatorial explosion)
SELECT *
  FROM GRAPH_TABLE (
         `fin_network_04_anl.fin_network_graph`
         MATCH (src:Account)-[e:Transfers]->*(dst:Account)
         RETURN src.account_id AS src_account_id, dst.account_id AS dst_account_id
       );
