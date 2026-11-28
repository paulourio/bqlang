-- bqfmt: skip
-- ============================================================================
-- GOOGLESQL PROPERTY GRAPHS AND GRAPH QUERY LANGUAGE (GQL) PATTERNS
-- ============================================================================
-- Production patterns for declaring property graphs, querying topological paths
-- using GRAPH_TABLE, performing bounded multi-hop traversals, calculating
-- weighted cheapest paths, filtering cycles, and integrating graph pattern
-- matches into Pipe Syntax pipelines.
-- Conforms strictly to <domain>_<subdomain>_<layer>, Kimball suffixes, and ISO 11179.
-- ============================================================================

-- ----------------------------------------------------------------------------
-- 1. Base Relational Schema Setup
-- ----------------------------------------------------------------------------

CREATE SCHEMA IF NOT EXISTS `fin_network_04_anl`
OPTIONS (
  location    = 'us-east4',
  description = 'Financial network analytical dimensions and transfer facts'
);

-- Customer Node Dimension Table
CREATE OR REPLACE TABLE `fin_network_04_anl.customer_dim`
(
  customer_id INT64 NOT NULL,
  customer_nm STRING NOT NULL,
  city_nm     STRING,
  tax_bk      STRING,
  PRIMARY KEY (customer_id) NOT ENFORCED
);

-- Account Node Dimension Table
CREATE OR REPLACE TABLE `fin_network_04_anl.account_dim`
(
  account_id      INT64 NOT NULL,
  account_type_cd STRING NOT NULL,
  balance_amt     NUMERIC(14, 2) NOT NULL,
  is_blocked_ind  BOOL NOT NULL,
  PRIMARY KEY (account_id) NOT ENFORCED
);

-- Account Ownership Bridge Edge Table
CREATE OR REPLACE TABLE `fin_network_04_anl.account_ownership_brdg`
(
  ownership_id INT64 NOT NULL,
  customer_id  INT64 NOT NULL,
  account_id   INT64 NOT NULL,
  assigned_ts  TIMESTAMP NOT NULL,
  PRIMARY KEY (ownership_id) NOT ENFORCED,
  CONSTRAINT fk_customer FOREIGN KEY (customer_id)
    REFERENCES `fin_network_04_anl.customer_dim` (customer_id) NOT ENFORCED,
  CONSTRAINT fk_account FOREIGN KEY (account_id)
    REFERENCES `fin_network_04_anl.account_dim` (account_id) NOT ENFORCED
);

-- Transfer Edge Fact Table
CREATE OR REPLACE TABLE `fin_network_04_anl.transfer_fact`
(
  transfer_id    INT64 NOT NULL,
  src_account_id INT64 NOT NULL,
  dst_account_id INT64 NOT NULL,
  transfer_amt   NUMERIC(14, 2) NOT NULL,
  transfer_ts    TIMESTAMP NOT NULL,
  PRIMARY KEY (transfer_id) NOT ENFORCED,
  CONSTRAINT fk_src FOREIGN KEY (src_account_id)
    REFERENCES `fin_network_04_anl.account_dim` (account_id) NOT ENFORCED,
  CONSTRAINT fk_dst FOREIGN KEY (dst_account_id)
    REFERENCES `fin_network_04_anl.account_dim` (account_id) NOT ENFORCED
);

-- ----------------------------------------------------------------------------
-- 2. Property Graph DDL Declaration
-- ----------------------------------------------------------------------------

CREATE OR REPLACE PROPERTY GRAPH `fin_network_04_anl.fin_network_graph`
  NODE TABLES (
    `fin_network_04_anl.customer_dim`
      KEY (customer_id)
      LABEL Customer
      PROPERTIES (customer_id, customer_nm, city_nm),
    `fin_network_04_anl.account_dim`
      KEY (account_id)
      LABEL Account
      PROPERTIES (account_id, account_type_cd, balance_amt, is_blocked_ind)
  )
  EDGE TABLES (
    `fin_network_04_anl.account_ownership_brdg`
      KEY (ownership_id)
      SOURCE KEY (customer_id) REFERENCES `fin_network_04_anl.customer_dim` (customer_id)
      DESTINATION KEY (account_id) REFERENCES `fin_network_04_anl.account_dim` (account_id)
      LABEL Owns
      NO PROPERTIES,
    `fin_network_04_anl.transfer_fact`
      KEY (transfer_id)
      SOURCE KEY (src_account_id) REFERENCES `fin_network_04_anl.account_dim` (account_id)
      DESTINATION KEY (dst_account_id) REFERENCES `fin_network_04_anl.account_dim` (account_id)
      LABEL Transfers
      PROPERTIES (transfer_id, transfer_amt, transfer_ts)
  );

-- ----------------------------------------------------------------------------
-- 3. Basic Pattern Matching with GRAPH_TABLE
-- ----------------------------------------------------------------------------

-- Identify direct account-to-account transfers above 10,000 USD
SELECT src_account_id, dst_account_id, transfer_amt, transfer_ts
  FROM GRAPH_TABLE (
    `fin_network_04_anl.fin_network_graph`
    MATCH (src:Account)-[t:Transfers]->(dst:Account)
    WHERE t.transfer_amt >= 10000.00
      AND src.account_id != dst.account_id
    RETURN src.account_id AS src_account_id,
           dst.account_id AS dst_account_id,
           t.transfer_amt AS transfer_amt,
           t.transfer_ts  AS transfer_ts
  )
 ORDER BY transfer_amt DESC
 LIMIT 50;

-- ----------------------------------------------------------------------------
-- 4. Bounded Multi-Hop Traversals and Path Functions
-- ----------------------------------------------------------------------------

-- Detect multi-hop money transfers between 2 and 4 hops with cycle filtering
SELECT initial_account_id,
       terminal_account_id,
       hop_qty,
       is_cycle_free_ind,
       first_vertex_id,
       last_vertex_id
  FROM GRAPH_TABLE (
    `fin_network_04_anl.fin_network_graph`
    MATCH p = (a:Account)-[t:Transfers]->{2, 4}(b:Account)
    WHERE a.account_id != b.account_id
      AND IS_ACYCLIC(p)
    RETURN a.account_id              AS initial_account_id,
           b.account_id              AS terminal_account_id,
           PATH_LENGTH(p)            AS hop_qty,
           IS_ACYCLIC(p)             AS is_cycle_free_ind,
           ELEMENT_ID(PATH_FIRST(p)) AS first_vertex_id,
           ELEMENT_ID(PATH_LAST(p))  AS last_vertex_id
  )
 ORDER BY hop_qty, initial_account_id;

-- ----------------------------------------------------------------------------
-- 5. Shortest and Cheapest Path Search Modes
-- ----------------------------------------------------------------------------

-- Find any shortest path connecting two specific accounts using group edge count
SELECT start_account_id, end_account_id, shortest_hop_qty
  FROM GRAPH_TABLE (
    `fin_network_04_anl.fin_network_graph`
    MATCH ANY SHORTEST (src:Account)-[t:Transfers]->{1, 5}(dst:Account)
    WHERE src.account_id = 1001 AND dst.account_id = 2005
    LET shortest_hop_qty = COUNT(t)
    RETURN src.account_id   AS start_account_id,
           dst.account_id   AS end_account_id,
           shortest_hop_qty AS shortest_hop_qty
  );

-- Find cheapest transfer route evaluating strictly positive edge costs via LET
SELECT src_account_id, dst_account_id, min_fee_tot_amt
  FROM GRAPH_TABLE (
    `fin_network_04_anl.fin_network_graph`
    MATCH ANY CHEAPEST (src:Account)-[t:Transfers COST t.transfer_amt WHERE t.transfer_amt > 0]->{1, 4}(dst:Account)
    WHERE src.account_id = 1001 AND dst.account_id = 2005
    LET min_fee_tot_amt = SUM(t.transfer_amt)
    RETURN src.account_id  AS src_account_id,
           dst.account_id  AS dst_account_id,
           min_fee_tot_amt AS min_fee_tot_amt
  );

-- ----------------------------------------------------------------------------
-- 6. Graph Predicates and Cycle Detection
-- ----------------------------------------------------------------------------

-- Identify triangular transfer loops where all three accounts are distinct
SELECT account_a_id, account_b_id, account_c_id
  FROM GRAPH_TABLE (
    `fin_network_04_anl.fin_network_graph`
    MATCH (a:Account)-[t1:Transfers]->(b:Account)-[t2:Transfers]->(c:Account)-[t3:Transfers]->(a)
    WHERE ALL_DIFFERENT(a, b, c)
      AND ALL_DIFFERENT(t1, t2, t3)
    RETURN a.account_id AS account_a_id,
           b.account_id AS account_b_id,
           c.account_id AS account_c_id
  );

-- ----------------------------------------------------------------------------
-- 7. GoogleSQL Pipe Syntax Integration
-- ----------------------------------------------------------------------------

-- Stream GRAPH_TABLE results into linear pipe aggregations
FROM GRAPH_TABLE (
  `fin_network_04_anl.fin_network_graph`
  MATCH (cust:Customer)-[:Owns]->(acct:Account)-[tx:Transfers]->(target:Account)
  WHERE cust.city_nm = 'New York'
  RETURN cust.customer_id AS customer_id,
         cust.customer_nm AS customer_nm,
         tx.transfer_amt  AS transfer_amt
)
|> WHERE transfer_amt >= 5000.00
|> AGGREGATE
     COUNT(*)          AS outbound_tx_qty,
     SUM(transfer_amt) AS outbound_tot_amt
   GROUP BY customer_id, customer_nm
|> WHERE outbound_tx_qty >= 3
|> ORDER BY outbound_tot_amt DESC;

-- ----------------------------------------------------------------------------
-- 8. Catalog Introspection via INFORMATION_SCHEMA
-- ----------------------------------------------------------------------------

SELECT property_graph_name,
       property_graph_catalog,
       property_graph_schema,
       last_modified_time
  FROM `fin_network_04_anl.INFORMATION_SCHEMA.PROPERTY_GRAPHS`
 WHERE property_graph_name = 'fin_network_graph';
