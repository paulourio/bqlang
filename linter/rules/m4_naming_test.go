package rules_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBQN004ResolvedNeverAddsLocations(t *testing.T) {
	t.Parallel()

	store := setupM1TestStore(t)

	t.Run("resolved-only mismatch on an AST-untyped CTAS column stays silent", func(t *testing.T) {
		t.Parallel()

		// users.country is STRING in the catalog, contradicting _ts, but the AST
		// carries no type evidence, so neither mode may report it.
		sql := "CREATE TABLE proj.ds.users_dim AS SELECT country AS country_ts FROM proj.ds.users"
		assert.Empty(t, runSingleRuleOnSQL(t, "BQN004", sql, nil, nil, nil))
		assert.Empty(t, runSingleRuleOnSQL(t, "BQN004", sql, store, nil, nil))
	})

	t.Run("AST mismatch confirmed by the resolved output type", func(t *testing.T) {
		t.Parallel()

		sql := "CREATE TABLE proj.ds.users_dim AS SELECT CAST(user_id AS STRING) AS user_cnt FROM proj.ds.users"
		astFindings := runSingleRuleOnSQL(t, "BQN004", sql, nil, nil, nil)
		resFindings := runSingleRuleOnSQL(t, "BQN004", sql, store, nil, nil)
		require.Len(t, astFindings, 1)
		require.Len(t, resFindings, 1)
		assert.Equal(t, astFindings[0].Span, resFindings[0].Span)
		assert.Contains(t, resFindings[0].Message, "STRING")
	})
}

func TestBQN004RenamedColumns(t *testing.T) {
	t.Parallel()

	store := setupM1TestStore(t)

	t.Run("rename across incompatible class words is an AST candidate confirmed by resolution", func(t *testing.T) {
		t.Parallel()

		sql := "CREATE TABLE proj.ds.orders_fact AS SELECT o.order_id, o.order_ts AS created_dt FROM proj.ds.req_orders AS o"
		astFindings := runSingleRuleOnSQL(t, "BQN004", sql, nil, nil, nil)
		resFindings := runSingleRuleOnSQL(t, "BQN004", sql, store, nil, nil)
		require.Len(t, astFindings, 1)
		require.Len(t, resFindings, 1)
		assert.Equal(t, astFindings[0].Span, resFindings[0].Span)
		assert.Equal(t, "created_dt", sql[astFindings[0].Span.Start:astFindings[0].Span.End])
		assert.Contains(t, astFindings[0].Message, `renames "order_ts", whose class word "_ts" implies TIMESTAMP`)
		assert.Contains(t, resFindings[0].Message, "its type is TIMESTAMP")
	})

	t.Run("resolution drops a rename whose misnamed source has the expected type", func(t *testing.T) {
		t.Parallel()

		sql := "CREATE TABLE proj.ds.orders_fact AS WITH s AS (SELECT DATE(order_ts) AS odd_ts FROM proj.ds.req_orders) " +
			"SELECT odd_ts AS created_dt FROM s"
		require.Len(t, runSingleRuleOnSQL(t, "BQN004", sql, nil, nil, nil), 1)
		assert.Empty(t, runSingleRuleOnSQL(t, "BQN004", sql, store, nil, nil))
	})

	t.Run("pipe rename chains keep the original source", func(t *testing.T) {
		t.Parallel()

		// order_ts -> x_dt -> created_ts: the persisted name matches the source.
		chain := "CREATE TABLE proj.ds.orders_fact AS FROM proj.ds.req_orders " +
			"|> SELECT order_ts AS x_dt |> SELECT x_dt |> RENAME x_dt AS created_ts"
		assert.Empty(t, runSingleRuleOnSQL(t, "BQN004", chain, nil, nil, nil))

		renamed := "CREATE TABLE proj.ds.orders_fact AS FROM proj.ds.req_orders |> SELECT order_ts |> RENAME order_ts AS created_dt"
		findings := runSingleRuleOnSQL(t, "BQN004", renamed, nil, nil, nil)
		require.Len(t, findings, 1)
		assert.Contains(t, findings[0].Message, `renames "order_ts"`)
	})

	t.Run("renames sharing a type, untyped class words, and non-path expressions stay silent", func(t *testing.T) {
		t.Parallel()

		for _, sql := range []string{
			"CREATE TABLE proj.ds.f AS SELECT ratio_pct AS ratio_qty FROM proj.ds.t",
			"CREATE TABLE proj.ds.f AS SELECT order_id AS order_cd FROM proj.ds.t",
			"CREATE TABLE proj.ds.f AS SELECT order_ts AS created_ts FROM proj.ds.t",
			"CREATE TABLE proj.ds.f AS SELECT order_val AS created_dt FROM proj.ds.t",
			"CREATE TABLE proj.ds.f AS SELECT customer_bk AS created_dt FROM proj.ds.t",
			"CREATE TABLE proj.ds.f AS SELECT order_ts AS order_val FROM proj.ds.t",
			"CREATE TABLE proj.ds.f AS SELECT order_ts AS created FROM proj.ds.t",
			"CREATE TABLE proj.ds.f AS SELECT DATE(order_ts) AS created_dt FROM proj.ds.t",
			"CREATE TABLE proj.ds.f AS SELECT IFNULL(order_ts, ship_ts) AS created_dt FROM proj.ds.t",
			"CREATE TEMP TABLE f AS SELECT order_ts AS created_dt FROM proj.ds.t",
		} {
			assert.Empty(t, runSingleRuleOnSQL(t, "BQN004", sql, nil, nil, nil), sql)
		}
	})
}
