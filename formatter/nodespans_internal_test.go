package formatter

import (
	"testing"

	"github.com/goccy/go-googlesql"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang"
)

// TestNodeAddressIdentifiesNodes checks the key of the range cache: two
// wrappers of one node have one address, other nodes have others, and a
// nil node has none. A go-googlesql change that renames the address field
// fails here; nodeSpans would then compute every range, which is slower
// but correct.
func TestNodeAddressIdentifiesNodes(t *testing.T) {
	out, err := googlesql.ParseScript("SELECT a, b FROM t WHERE a > 1;", bqlang.DefaultParserOptions(), bqlang.DefaultErrorMessageOptions())
	require.NoError(t, err)

	root, err := out.Script()
	require.NoError(t, err)

	child := nodeChild(root, 0)
	require.True(t, nodeDefined(child))

	again := nodeParent(child)
	require.NotSame(t, root, again, "the bindings return a new wrapper")

	rootAddr, ok := nodeAddress(root)
	require.True(t, ok, "the address field of %T is not found", root)

	againAddr, ok := nodeAddress(again)
	require.True(t, ok)
	require.Equal(t, rootAddr, againAddr, "two wrappers of one node")

	childAddr, ok := nodeAddress(child)
	require.True(t, ok)
	require.NotEqual(t, rootAddr, childAddr)

	seen := map[uint64]bool{}
	_ = walkAST(root, func(n googlesql.ASTNode) error {
		addr, found := nodeAddress(n)
		require.True(t, found, "%T", n)
		require.False(t, seen[addr], "two nodes share address %d", addr)
		seen[addr] = true

		return nil
	})

	var none *googlesql.ASTSelect
	_, ok = nodeAddress(none)
	require.False(t, ok, "a nil node")

	spans := newNodeSpans()
	s1, e1 := spans.of(child)
	s2, e2 := spans.of(nodeChild(root, 0))
	require.Equal(t, [2]int{s1, e1}, [2]int{s2, e2})
	require.Len(t, spans.m, 1, "the second wrapper hits the cached range")
}
