-- bqfmt: skip
-- Non-Compliant Form (Compilation error: cannot return raw graph node element directly)
SELECT *
  FROM GRAPH_TABLE (
         `fin_network_04_anl.fin_network_graph`
         MATCH (n:Account)
         RETURN n
       );
