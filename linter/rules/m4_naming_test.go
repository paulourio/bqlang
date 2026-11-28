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
