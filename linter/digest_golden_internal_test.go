package linter

import (
	"encoding/hex"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/formatter"
)

// TestCacheDigestsAreStable pins the cache-key digests. A change here makes
// every existing lint_cache.db entry miss once; update the constants only for
// an intended key-format change.
func TestCacheDigestsAreStable(t *testing.T) {
	t.Parallel()

	in := CacheConfigInput{
		Version:        "v1.2.3",
		Build:          [32]byte{1, 2, 3},
		Resolve:        true,
		DefaultProject: "proj",
		DefaultDataset: "ds",
		PrintOptions:   formatter.DefaultPrintOptions(),
		UnsafeFixes:    true,
		FormatAfterFix: bqconfig.FormatAfterFixMode("auto"),
		MaxFixIters:    7,
		RuleOptions: map[string]bqconfig.RuleOptions{
			"AL06": {"min_alias_length": int64(2), "max_alias_length": int64(30)},
			"CV01": {"preferred_not_equal_style": "c_style"},
		},
	}
	in.EnabledRules = in.EnabledRules.With(0).With(5).With(70)
	in.FixableRules = in.FixableRules.With(5)
	in.Severities[0] = bqconfig.SeverityError
	in.Severities[5] = bqconfig.SeverityWarning

	cfg := ComputeConfigDigest(in)
	assert.Equal(t, digestConfigGolden, hex.EncodeToString(cfg[:]))

	bld := buildFingerprintOf(nil, "build-info", "")
	assert.Equal(t, digestBuildGolden, hex.EncodeToString(bld[:]))
}

const (
	digestConfigGolden = "60b2a5a8d89b43dd8ba89b5c6c0a2ea34da34a3c8a263d77a850d51592212a81"
	digestBuildGolden  = "f0142f5857ca48efcd28768c7794db33ac175ad43f712e9546c89a991d23072b"
)
