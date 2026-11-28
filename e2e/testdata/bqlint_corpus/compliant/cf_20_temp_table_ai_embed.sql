-- Corrected Form (Materializes embedding vectors once before pairwise comparison)
CREATE TEMP TABLE temp_item_embedding_stg
AS (
  SELECT item_id,
         AI.EMBED(
           item_desc,
           connection_id => 'us.vertex_conn',
           endpoint      => 'gemini-embedding-001'
         ).result AS embedding_vec
    FROM `ecom_catalog_04_anl.item_dim`
);

SELECT a.item_id AS src_item_id,
       b.item_id AS dst_item_id
  FROM temp_item_embedding_stg AS a
       INNER JOIN
       temp_item_embedding_stg AS b
       ON a.item_id < b.item_id
 WHERE COSINE_DISTANCE(a.embedding_vec, b.embedding_vec) < 0.15;
