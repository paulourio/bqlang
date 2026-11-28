-- bqfmt: skip
-- Non-Compliant Form (Inlines CTE, invoking external embedding API multiple times)
WITH
  item_embeddings AS (
    SELECT item_id,
           AI.EMBED(
             item_desc,
             connection_id => 'us.vertex_conn',
             endpoint      => 'gemini-embedding-001'
           ).result AS embedding_vec
      FROM `ecom_catalog_04_anl.item_dim`
  )
SELECT a.item_id AS src_item_id,
       b.item_id AS dst_item_id
  FROM item_embeddings AS a
       INNER JOIN
       item_embeddings AS b
       ON a.item_id < b.item_id
 WHERE COSINE_DISTANCE(a.embedding_vec, b.embedding_vec) < 0.15;
