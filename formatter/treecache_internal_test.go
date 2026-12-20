package formatter

import (
	"testing"

	"github.com/goccy/go-googlesql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang"
	"github.com/paulourio/bqlang/extensions"
)

func parseRoot(t *testing.T, sql string) googlesql.ASTNode {
	t.Helper()

	out, err := googlesql.ParseScript(sql, bqlang.DefaultParserOptions(), bqlang.DefaultErrorMessageOptions())
	require.NoError(t, err)

	root, err := out.Script()
	require.NoError(t, err)
	require.True(t, nodeDefined(root))

	return root
}

func mustAddress(t *testing.T, n googlesql.ASTNode) uint64 {
	t.Helper()

	addr, ok := nodeAddress(n)
	require.True(t, ok, "the address field of %T is not found", n)

	return addr
}

// TestNodeAddressIdentifiesNodes checks the key of the tree cache: two
// wrappers of one node have one address, other nodes have others, and a
// nil node has none. A go-googlesql change that renames the address field
// fails here; treeCache would then ask the parser every time, which is
// slower but correct.
func TestNodeAddressIdentifiesNodes(t *testing.T) {
	root := parseRoot(t, "SELECT a, b FROM t WHERE a > 1;")

	child := wasmChild(root, 0)
	require.True(t, nodeDefined(child))

	again := wasmParent(child)
	require.NotSame(t, root, again, "the bindings return a new wrapper")
	require.Equal(t, mustAddress(t, root), mustAddress(t, again), "two wrappers of one node")
	require.NotEqual(t, mustAddress(t, root), mustAddress(t, child))

	seen := map[uint64]bool{}
	_ = (*treeCache)(nil).walk(root, func(n googlesql.ASTNode) error {
		addr := mustAddress(t, n)
		require.False(t, seen[addr], "two nodes share address %d", addr)
		seen[addr] = true

		return nil
	})

	var none *googlesql.ASTSelect
	_, ok := nodeAddress(none)
	require.False(t, ok, "a nil node")
}

// TestTreeCacheAnswersOncePerNode checks that two wrappers of one node share
// one entry and get the same answers, down to the same child wrapper, and
// that distinct nodes get distinct entries.
func TestTreeCacheAnswersOncePerNode(t *testing.T) {
	root := parseRoot(t, "SELECT a, b FROM t WHERE a > 1;")
	stmt := wasmChild(wasmChild(root, 0), 0) // Script > StatementList > QueryStatement
	stmtAgain := wasmChild(wasmChild(root, 0), 0)
	require.NotSame(t, stmt, stmtAgain)

	tree := newTreeCache()

	s1, e1 := tree.span(stmt)
	s2, e2 := tree.span(stmtAgain)
	require.Equal(t, [2]int{s1, e1}, [2]int{s2, e2})

	ws, we := nodeByteRange(stmt)
	require.Equal(t, [2]int{ws, we}, [2]int{s1, e1})
	require.Len(t, tree.m, 1, "the second wrapper hits the cached entry")

	require.Equal(t, googlesql.ASTNodeKindAstQueryStatement, tree.kind(stmt))
	require.Equal(t, googlesql.ASTNodeKindAstQueryStatement, tree.kind(stmtAgain))

	require.Equal(t, wasmNumChildren(stmt), tree.numChildren(stmtAgain))
	query := tree.child(stmt, 0)
	require.Same(t, query, tree.child(stmtAgain, 0), "the cached child wrapper")
	require.Nil(t, tree.child(stmt, tree.numChildren(stmt)), "past the last child")
	require.Nil(t, tree.child(stmt, -1))

	require.Same(t, stmtAgain, tree.parent(query), "the parent recorded when its children were read")
	require.NotEqual(t, mustAddress(t, stmt), mustAddress(t, query))
	require.NotSame(t, tree.facts(stmt), tree.facts(query), "distinct nodes, distinct entries")
	require.Equal(t, googlesql.ASTNodeKindAstQuery, tree.kind(query))

	list := tree.parent(stmtAgain)
	require.Equal(t, mustAddress(t, wasmChild(root, 0)), mustAddress(t, list))
	require.Same(t, list, tree.parent(stmt), "the cached parent wrapper")
	require.Equal(t, googlesql.ASTNodeKindAstStatementList, tree.kind(list))
}

// TestTreeCacheKeepsOperatorAnswers checks that the precedence and the
// parentheses decision are stored once per node, whichever wrapper asks.
func TestTreeCacheKeepsOperatorAnswers(t *testing.T) {
	root := parseRoot(t, "SELECT (a + 1) * 2, b + c * d;")
	tree := newTreeCache()

	var sums []*googlesql.ASTBinaryExpression

	_ = (*treeCache)(nil).walk(root, func(n googlesql.ASTNode) error {
		if b, ok := n.(*googlesql.ASTBinaryExpression); ok {
			if op, _ := b.Op(); op == googlesql.ASTBinaryExpressionEnums_OpPlus {
				sums = append(sums, b)
			}
		}

		return nil
	})
	require.Len(t, sums, 2)

	written, plain := sums[0], sums[1]
	require.True(t, tree.parenNeeded(written), "(a + 1) is written with parentheses")
	require.False(t, tree.parenNeeded(plain), "b + c * d needs none")
	require.Equal(t, 10, tree.precedence(written))

	again, ok := wasmChild(wasmParent(written), 0).(*googlesql.ASTBinaryExpression)
	require.True(t, ok)
	require.NotSame(t, written, again)

	f := tree.facts(again)
	require.NotZero(t, f.known&knowParen)
	require.NotZero(t, f.known&knowPrecedence)
	require.True(t, tree.parenNeeded(again))
	require.Equal(t, 10, tree.precedence(again))
	require.Equal(t, 12, tree.precedence(wasmParent(written)), "the product")
	require.False(t, (*treeCache)(nil).parenNeeded(plain), "a nil cache computes")
}

// opaqueNode wraps a node in a type that holds no address field, as a
// go-googlesql change could leave every node.
type opaqueNode struct {
	googlesql.ASTNode
}

// TestTreeCacheWithoutAddress checks that a node without a readable
// address is answered by the parser and leaves the cache empty.
func TestTreeCacheWithoutAddress(t *testing.T) {
	root := parseRoot(t, "SELECT a, b FROM t WHERE a > 1;")
	stmt := opaqueNode{wasmChild(wasmChild(root, 0), 0)}

	_, ok := nodeAddress(stmt)
	require.False(t, ok)

	tree := newTreeCache()
	ws, we := nodeByteRange(stmt)
	s, e := tree.span(stmt)
	require.Equal(t, [2]int{ws, we}, [2]int{s, e})
	require.Positive(t, e)
	require.Equal(t, googlesql.ASTNodeKindAstQueryStatement, tree.kind(stmt))
	require.Equal(t, mustAddress(t, wasmChild(root, 0)), mustAddress(t, tree.parent(stmt)))
	require.Equal(t, 1, tree.numChildren(stmt))
	require.Equal(t, googlesql.ASTNodeKindAstQuery, tree.kind(tree.child(stmt, 0)))
	require.Len(t, tree.children(stmt), 1)

	visited := 0
	_ = tree.walk(stmt, func(googlesql.ASTNode) error {
		visited++

		return nil
	})
	require.Greater(t, visited, 5)

	_, cached := tree.m[mustAddress(t, stmt.ASTNode)]
	require.False(t, cached, "the opaque node was cached")
}

// TestTreeCacheMatchesParser checks, for every node of every formatter
// fixture and benchmark input, that after one walk the cache knows each
// node's parent and children without asking again, and that its answers,
// including the stored precedence and parentheses, are the uncached ones.
func TestTreeCacheMatchesParser(t *testing.T) {
	t.Parallel()

	opts := bqlang.DefaultParserOptions()
	parsed, nodes, parens := 0, 0, 0

	for _, in := range fixtureInputs(t) {
		out, err := googlesql.ParseScript(in, opts, bqlang.DefaultErrorMessageOptions())
		if err != nil {
			continue // Jinja templates parse only after the formatter's preprocessing.
		}

		root, err := out.Script()
		if err != nil || !nodeDefined(root) {
			continue
		}

		parsed++

		tree := newTreeCache()
		comms, _, _ := extensions.ExtractAll(in)
		tree.erasedInput = extensions.EraseComments(in, comms)
		_ = tree.walk(root, func(n googlesql.ASTNode) error {
			_, _ = tree.span(n)
			_ = tree.precedence(n)
			if pn, ok := n.(parenthesizableNode); ok {
				_ = tree.parenNeeded(pn)
			}

			return nil
		})

		_ = (*treeCache)(nil).walk(root, func(n googlesql.ASTNode) error {
			nodes++

			f := tree.facts(n)
			require.NotNil(t, f)
			require.NotZero(t, f.known&knowChildren, "the walk left the children of %T unknown", n)

			if n != root {
				require.NotZero(t, f.known&knowParent, "the walk left the parent of %T unknown", n)
			}

			assert.Equal(t, addressOrZero(wasmParent(n)), addressOrZero(tree.parent(n)), "parent of %T", n)
			assert.Equal(t, wasmKind(n), tree.kind(n))
			assert.Equal(t, wasmNumChildren(n), tree.numChildren(n), "children of %T", n)

			for i := range wasmNumChildren(n) {
				assert.Equal(t, addressOrZero(wasmChild(n, i)), addressOrZero(tree.child(n, i)), "child %d of %T", i, n)
			}

			ws, we := nodeByteRange(n)
			s, e := tree.span(n)
			assert.Equal(t, [2]int{ws, we}, [2]int{s, e}, "span of %T", n)
			assert.Equal(t, computePrecedence(nil, n), tree.precedence(n), "precedence of %T", n)

			if pn, ok := n.(parenthesizableNode); ok {
				parens++

				assert.Equal(t, computeParenNeeded(nil, pn), tree.parenNeeded(pn), "parentheses of %T", n)
			}

			return nil
		})
	}

	t.Logf("parsed=%d nodes=%d parenthesizable=%d", parsed, nodes, parens)
	require.Greater(t, parsed, 500)
	require.Greater(t, nodes, 50000)
	require.Greater(t, parens, 10000)
}

func addressOrZero(n googlesql.ASTNode) uint64 {
	addr, _ := nodeAddress(n)

	return addr
}

// TestLocationTrackerDebugStringMatchesWalk checks that the 1-RPC DebugString
// start-position extractor agrees exactly with a full AST walk across all
// formatter fixtures (and falls back cleanly on multi-line literal payloads).
func TestLocationTrackerDebugStringMatchesWalk(t *testing.T) {
	t.Parallel()

	opts := bqlang.DefaultParserOptions()
	parsed, debugHits, fallbacks := 0, 0, 0

	for _, in := range fixtureInputs(t) {
		out, err := googlesql.ParseScript(in, opts, bqlang.DefaultErrorMessageOptions())
		if err != nil {
			continue
		}

		root, err := out.Script()
		if err != nil || !nodeDefined(root) {
			continue
		}

		parsed++

		want := &locationTracker{Lines: NewLineTracker(in)}
		want.initNodePosByWalk(root, newTreeCache())

		if got, ok := nodeStartPositionsFromDebugString(root, len(in)); ok {
			debugHits++
			require.Equal(t, want.Pos, got, "DebugString positions diverged on input:\n%s", in)
		} else {
			fallbacks++
		}

		lazy := newStartLocationTracker(in, root, newTreeCache())
		lazy.ensurePos()
		require.Equal(t, want.Pos, lazy.Pos, "lazy tracker diverged on input:\n%s", in)
	}

	t.Logf("parsed=%d debugHits=%d fallbacks=%d", parsed, debugHits, fallbacks)
	require.Greater(t, parsed, 500)
	require.Greater(t, debugHits, 500)
}

func TestLocationTrackerMultilineLeafFallback(t *testing.T) {
	t.Parallel()

	opts := bqlang.DefaultParserOptions()

	cases := []string{
		"SELECT '''line1 [10-12]\n  Fake [40-41]\n''' -- keep\n",
		"SELECT \"\"\"line1) [10-12]\n  Query(x) [40-41]\"\"\" -- keep\n",
		"SELECT b'''line1 [10-12]\n  Fake [40-41]\n''' -- keep\n",
	}

	for _, in := range cases {
		out, err := googlesql.ParseScript(in, opts, bqlang.DefaultErrorMessageOptions())
		require.NoError(t, err)

		root, err := out.Script()
		require.NoError(t, err)

		// Multi-line triple-quoted string/bytes literals must fall back to walk.
		_, ok := nodeStartPositionsFromDebugString(root, len(in))
		require.False(t, ok, "expected DebugString fast path to fall back on:\n%s", in)

		want := &locationTracker{Lines: NewLineTracker(in)}
		want.initNodePosByWalk(root, newTreeCache())

		lazy := newStartLocationTracker(in, root, newTreeCache())
		lazy.ensurePos()
		require.Equal(t, want.Pos, lazy.Pos)
	}

	// Direct parseDebugStringStartPositions checks for MacroBody and unclosed parens.
	_, ok := parseDebugStringStartPositions("Script [0-50]\n  MacroBody(a) [10-20]\n", 50)
	require.False(t, ok)

	_, ok = parseDebugStringStartPositions("Script [0-50]\n  StringLiteralComponent('unclosed [10-20]\n", 50)
	require.False(t, ok)
}

func TestNodeRegistryInvariants(t *testing.T) {
	t.Parallel()

	reg := getNodeRegistry()
	require.Len(t, reg.kindByType, 499)
	require.Len(t, reg.abstractVisitors, 3)

	seenKinds := make(map[googlesql.ASTNodeKind]bool, len(reg.kindByType))
	registeredVisitors := 0

	for typ, kind := range reg.kindByType {
		require.Positive(t, int(kind), "invalid kind for %v", typ)
		require.LessOrEqual(t, int(kind), maxASTNodeKind, "out-of-range kind for %v", typ)
		require.False(t, seenKinds[kind], "duplicate kind %v for %v", kind, typ)
		seenKinds[kind] = true

		if reg.visitorByKind[kind] != nil {
			registeredVisitors++
		}
	}

	require.Equal(t, 432, registeredVisitors)
}

func TestChainedCallWhitespace(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		expr, path string
		chained    bool
	}{
		{"( x).LOWER()", "LOWER", true},
		{"(\u00a0x).LOWER()", "LOWER", true},
		{"(\u2003x).LOWER()", "LOWER", true},
		{"(\u3000x).LOWER()", "LOWER", true},
		{"( \u2003\t x).LOWER()", "LOWER", true},
		{"x.LOWER()", "x.LOWER", false},
	} {
		sql := "SELECT " + tc.expr + " FROM UNNEST(['Hi']) AS x"
		formatted, err := Format(sql, nil)
		require.NoError(t, err)
		for _, src := range []string{sql, formatted} {
			var calls int
			err := (*treeCache)(nil).walk(parseRoot(t, src), func(n googlesql.ASTNode) error {
				call, ok := n.(*googlesql.ASTFunctionCall)
				if !ok {
					return nil
				}
				calls++
				chained, err := call.IsChainedCall()
				require.NoError(t, err)
				assert.Equal(t, tc.chained, chained, src)
				fn, err := call.Function()
				require.NoError(t, err)
				path, err := fn.ToIdentifierPathString(10)
				require.NoError(t, err)
				assert.Equal(t, tc.path, path, src)
				args := functionCallArgs(nil, call)
				if !tc.chained {
					assert.Empty(t, args, src)
					return nil
				}
				require.Len(t, args, 1, src)
				receiver, ok := args[0].(*googlesql.ASTPathExpression)
				require.True(t, ok)
				name, err := receiver.ToIdentifierPathString(10)
				require.NoError(t, err)
				assert.Equal(t, "x", name, src)
				return nil
			})
			require.NoError(t, err)
			require.Equal(t, 1, calls, src)
		}
	}
}
