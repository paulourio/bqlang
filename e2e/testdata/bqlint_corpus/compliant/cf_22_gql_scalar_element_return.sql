-- Corrected Form (Projects scalar properties and element identifiers)
SELECT *
  FROM GRAPH_TABLE (
         `fin_network_04_anl.fin_network_graph`
         MATCH (n:Account)
         RETURN n.account_id,
                LABELS(n)     AS account_label_arr,
                ELEMENT_ID(n) AS node_id
       );
