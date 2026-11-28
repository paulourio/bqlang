-- Corrected Form (Bounded traversal with cycle prevention)
SELECT *
  FROM GRAPH_TABLE (
         `fin_network_04_anl.fin_network_graph`
         MATCH p = (src:Account)-[e:Transfers]->{1, 4}(dst:Account)
         WHERE IS_ACYCLIC(p)
         RETURN src.account_id AS src_account_id,
                dst.account_id AS dst_account_id,
                PATH_LENGTH(p) AS hop_qty
       );
