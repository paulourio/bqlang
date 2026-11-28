-- Corrected Form (Computes path metric inside GRAPH_TABLE RETURN clause)
SELECT g.src_account_id, g.node_qty
  FROM GRAPH_TABLE (
         `fin_network_04_anl.fin_network_graph`
         MATCH p = (src:Account)-[e:Transfers]->{1, 3}(dst:Account)
         RETURN src.account_id     AS src_account_id,
                PATH_LENGTH(p) + 1 AS node_qty
       ) AS g;
