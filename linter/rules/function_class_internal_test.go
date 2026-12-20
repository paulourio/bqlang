package rules

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestFunctionClassPredicates pins how the idiom rules classify functions
// that are built-ins in the formatter catalog. A built-in that is really an
// aggregate or non-deterministic must say so, or BQI004 and BQI006 treat it
// as a plain deterministic expression.
func TestFunctionClassPredicates(t *testing.T) {
	t.Parallel()

	aggregates := []string{"SUM", "AI.AGG", "KLL_QUANTILES.INIT_INT64", "HLL_COUNT.MERGE", "APPROX_COUNT_DISTINCT"}
	for _, name := range aggregates {
		assert.True(t, isAggregateFunctionName(name), "%s is an aggregate", name)
	}

	assert.False(t, isAggregateFunctionName("AI.CLASSIFY"))
	assert.False(t, isAggregateFunctionName("ABS"))

	volatile := []string{
		"RAND", "SAFE.RAND", "GENERATE_UUID", "AI.GENERATE", "AI.CLASSIFY", "AI.IF", "AI.SCORE", "SAFE.AI.GENERATE",
		"ML.BUCKETIZE", "OBJ.GET_ACCESS_URL", "KEYS.NEW_WRAPPED_KEYSET", "ANY_VALUE", "EXTERNAL_QUERY",
	}
	for _, name := range volatile {
		assert.True(t, isVolatileFunctionName(name), "%s is volatile", name)
	}

	for _, name := range []string{"ABS", "SAFE.ABS", "NET.HOST", "DATE_BUCKET", "CURRENT_TIMESTAMP", "SESSION_USER", "DETERMINISTIC_ENCRYPT"} {
		assert.False(t, isVolatileFunctionName(name), "%s is deterministic", name)
	}
}
