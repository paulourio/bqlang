package linter_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/internal/rulegen"
)

// TestGeneratedRuleArtifactsCurrent regenerates the rule reference docs and
// the [lint] JSON Schema in memory and fails when the checked-in copies
// differ, so the registry and its derived artifacts cannot drift.
func TestGeneratedRuleArtifactsCurrent(t *testing.T) {
	t.Parallel()

	const root = ".."

	files, err := rulegen.Generate(root)
	require.NoError(t, err)

	stale, err := rulegen.Stale(root, files)
	require.NoError(t, err)

	if len(stale) > 0 {
		t.Fatalf("generated rule artifacts are stale; run `%s` from the repository root and commit the result:\n  %s",
			rulegen.GenerateCommand, strings.Join(stale, "\n  "))
	}
}
