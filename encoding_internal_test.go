package bqlang

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDebugStringBoundedLeafAtMaxDepthDoesNotEmitSkipped(t *testing.T) {
	t.Parallel()

	// Root at depth 0 -> child at depth 1 (leaf) -> no "Subtree skipped".
	leafLines := []dumpLine{
		{depth: 0, text: "Root [0-5]", hasChildren: true},
		{depth: 1, text: "Leaf [0-5]", hasChildren: false},
	}

	got, n, err := debugStringBounded(leafLines, 0, 1, 1024)
	require.NoError(t, err)
	assert.Equal(t, len(got), n)
	assert.Equal(t, "Root [0-5]\n  Leaf [0-5]\n", got)
	assert.NotContains(t, got, "Subtree skipped")

	// Root at depth 0 -> child at depth 1 (non-leaf with depth-2 grandchild) -> emits "Subtree skipped".
	nonLeafLines := []dumpLine{
		{depth: 0, text: "Root [0-5]", hasChildren: true},
		{depth: 1, text: "Mid [0-5]", hasChildren: true},
		{depth: 2, text: "Leaf [0-5]", hasChildren: false},
	}

	got2, n2, err := debugStringBounded(nonLeafLines, 0, 1, 1024)
	require.NoError(t, err)
	assert.Equal(t, len(got2), n2)
	assert.Equal(t, "Root [0-5]\n  Mid [0-5]\n    Subtree skipped (reached max depth 1)\n", got2)
}

func TestDebugStringBoundedRejectsOverLimitBeforeAllocating(t *testing.T) {
	t.Parallel()

	lines := []dumpLine{
		{depth: 0, text: "Root [0-10]", hasChildren: true},
		{depth: 1, text: "Child [0-10]", hasChildren: false},
	}

	_, _, err := debugStringBounded(lines, 0, 10, 5)
	require.ErrorIs(t, err, ErrASTDebugStringLimitExceeded)
}

func TestWriteIndentChunked(t *testing.T) {
	t.Parallel()

	for _, n := range []int{0, 1, 7, 64, 65, 130} {
		var sb strings.Builder
		writeIndent(&sb, n)
		assert.Equal(t, strings.Repeat(" ", n), sb.String())
	}
}
