-- bqfmt: skip
-- Non-Compliant Form (Subquery cannot access internal path variable p)
SELECT g.src_account_id,
       (SELECT COUNT(*) FROM UNNEST(NODES(p))) AS node_qty
  FROM GRAPH_TABLE (
         `fin_network_04_anl.fin_network_graph`
         MATCH p = (src:Account)-[e:Transfers]->{1, 3}(dst:Account)
         RETURN src.account_id AS src_account_id
       ) AS g;
