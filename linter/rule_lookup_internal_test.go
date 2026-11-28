package linter

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestPerFindingCodeLookupsDoNotAllocate guards the rule-code lookups that
// run once per finding: folding the code must not allocate.
func TestPerFindingCodeLookupsDoNotAllocate(t *testing.T) {
	codes := []string{"CV02", "BQL001", "null-comparison"}
	allocs := testing.AllocsPerRun(100, func() {
		for _, code := range codes {
			_ = IsNonSuppressibleCode(code)
			_, _ = lookupRuleID(code)
		}
	})
	assert.Zero(t, allocs)
}

func TestLookupRuleIDFoldsCaseAndUnderscores(t *testing.T) {
	for _, key := range []string{"CV05", "cv05", " Cv05 ", "null-comparison", "NULL_COMPARISON", "Null_Comparison"} {
		id, ok := lookupRuleID(key)
		assert.True(t, ok, key)
		assert.Equal(t, "CV05", globalRegistry.rules[id].Code, key)
	}

	_, ok := lookupRuleID("no_such_rule")
	assert.False(t, ok)
	assert.True(t, IsNonSuppressibleCode(" Syntax "))
	assert.False(t, IsNonSuppressibleCode("CV02"))
}
