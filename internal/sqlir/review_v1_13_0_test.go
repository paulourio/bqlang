package sqlir

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestReviewMinor10aLosslessUpcastPairInt64Float64(t *testing.T) {
	t.Parallel()

	assert.False(t, isLosslessUpcastPair("INT64", "FLOAT64"), "INT64 -> FLOAT64 loses precision above 2^53")
	assert.True(t, isLosslessUpcastPair("INT32", "FLOAT64"))
	assert.True(t, isLosslessUpcastPair("INT64", "NUMERIC"))
	assert.True(t, isLosslessUpcastPair("INT64", "BIGNUMERIC"))
	assert.True(t, isLosslessUpcastPair("DATE", "DATETIME"))
}
