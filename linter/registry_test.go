package linter_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/linter"
)

func TestRegistryAll108RulesAndLookups(t *testing.T) {
	t.Parallel()

	all := linter.Rules()
	require.Len(t, all, 108)

	seenCodes := make(map[string]bool, len(all))
	seenSlugs := make(map[string]bool, len(all))
	for i, m := range all {
		assert.Equal(t, linter.RuleID(i), m.ID)
		assert.NotEmpty(t, m.Code)
		assert.NotEmpty(t, m.Slug)
		assert.NotEmpty(t, m.Category)
		assert.NotEmpty(t, m.DocURL)
		assert.False(t, seenCodes[m.Code], "duplicate code %s", m.Code)
		assert.False(t, seenSlugs[m.Slug], "duplicate slug %s", m.Slug)
		seenCodes[m.Code] = true
		seenSlugs[m.Slug] = true

		// Ensure bqconfig recognizes every canonical rule code.
		assert.Equal(t, m.Code, bqconfig.CanonicalRuleCode(m.Code))
	}

	// Mutating returned slice or nested slices must not affect global registry.
	all[0].Code = "MUTATED"
	all[0].Aliases = append(all[0].Aliases, "mutated-alias")
	fresh := linter.Rules()
	assert.Equal(t, "AL01", fresh[0].Code)
	assert.Empty(t, fresh[0].Aliases)

	// BQP001-BQP003 must be implemented and resolvable by code, hyphenated slug, and legacy underscore slug.
	cases := []struct {
		query string
		want  string
	}{
		{"BQP001", "BQP001"},
		{"bqp001", "BQP001"},
		{"require-partition-filter", "BQP001"},
		{"require_partition_filter", "BQP001"},
		{"BQP002", "BQP002"},
		{"missing-partition-filter", "BQP002"},
		{"missing_partition_filter", "BQP002"},
		{"BQP003", "BQP003"},
		{"clustering-filter", "BQP003"},
		{"clustering_filter", "BQP003"},
	}

	for _, tc := range cases {
		m, ok := linter.LookupRule(tc.query)
		require.True(t, ok, "LookupRule(%q)", tc.query)
		assert.Equal(t, tc.want, m.Code)
		assert.True(t, m.Implemented)
		assert.True(t, m.DefaultEnabled)
		assert.Equal(t, linter.ResolutionRequired, m.ResolutionMode)
	}

	_, ok := linter.LookupRule("FAKE999")
	assert.False(t, ok)
}

func TestRegistrySelectorsAndPrefixIsolation(t *testing.T) {
	t.Parallel()

	// BQ prefix must ONLY match BQ01 (strictly isolated from BQP/BQC/BQM/BQG/BQI/BQN/BQL).
	bqRules, ok := linter.LookupRules("BQ")
	require.True(t, ok)
	require.Len(t, bqRules, 1)
	assert.Equal(t, "BQ01", bqRules[0].Code)

	prefixCounts := map[string]int{
		"AL":  8,
		"AM":  8,
		"BQ":  1,
		"CV":  9,
		"JJ":  1,
		"RF":  7,
		"ST":  12,
		"BQP": 21,
		"BQC": 14,
		"BQM": 5,
		"BQG": 4,
		"BQI": 11,
		"BQN": 4,
		"BQL": 3,
	}
	total := 0
	for prefix, wantCount := range prefixCounts {
		matched, found := linter.LookupRules(prefix)
		require.True(t, found, "prefix %s", prefix)
		assert.Len(t, matched, wantCount, "prefix %s count", prefix)
		total += len(matched)
	}
	assert.Equal(t, 108, total)

	allSet, ok := linter.ResolveSelector("ALL")
	require.True(t, ok)
	assert.Equal(t, 108, allSet.Count())

	defSet, ok := linter.ResolveSelector("DEFAULT")
	require.True(t, ok)
	assert.Greater(t, defSet.Count(), 60)
	assert.Less(t, defSet.Count(), 108)

	// Opt-in BQN rules must not be in DEFAULT.
	bqnSet, ok := linter.ResolveSelector("BQN")
	require.True(t, ok)
	assert.False(t, defSet.Intersects(bqnSet))

	_, ok = linter.ResolveSelector("NONEXISTENT")
	assert.False(t, ok)
}
