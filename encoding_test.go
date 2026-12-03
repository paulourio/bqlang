package bqlang_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/goccy/go-googlesql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang"
)

// debugStringCorpus returns the formatter golden inputs plus cases with
// multi-line node text and deep nesting.
func debugStringCorpus(t *testing.T) []string {
	t.Helper()

	corpus := []string{
		"SELECT '''a\nb''', b'''c\n  d''', \"\"\"e\n\"\"\" AS `x\ny`",
		"SELECT " + strings.Repeat("CASE WHEN x = 1 THEN 1 ELSE ", 60) + "0" + strings.Repeat(" END", 60),
		"SELECT " + strings.Repeat("f(", 100) + "1" + strings.Repeat(")", 100),
		"BEGIN DECLARE x INT64 DEFAULT 1; IF x > 0 THEN SELECT x; END IF; END",
	}

	files, err := filepath.Glob(filepath.Join("formatter", "testdata", "*.toml"))
	require.NoError(t, err)
	require.NotEmpty(t, files)

	for _, path := range files {
		data, err := os.ReadFile(path)
		require.NoError(t, err)

		var tf struct {
			Cases []struct {
				Input string `toml:"input"`
			} `toml:"cases"`
		}
		if toml.Unmarshal(data, &tf) != nil {
			continue
		}

		for _, c := range tf.Cases {
			corpus = append(corpus, c.Input)
		}
	}

	return corpus
}

func parseScriptRoot(t *testing.T, sql string) googlesql.ASTNode {
	t.Helper()

	out, err := googlesql.ParseScript(sql, bqlang.DefaultParserOptions(), bqlang.DefaultErrorMessageOptions())
	if err != nil {
		return nil
	}

	script, err := out.Script()
	if err != nil || script == nil {
		return nil
	}

	return script
}

func assertDebugStringsMatch(t *testing.T, sql string, n googlesql.ASTNode, an *bqlang.ASTNode) int {
	t.Helper()

	base, ok := n.(interface {
		DebugString(maxDepth int32) (string, error)
	})
	require.True(t, ok)

	want, err := base.DebugString(10000)
	require.NoError(t, err)

	if want != an.DebugString {
		t.Fatalf("DebugString mismatch for %s node in %q:\n got %q\nwant %q", an.Kind, sql, an.DebugString, want)
	}

	count := 1

	for i, child := range an.Children {
		cn, err := n.Child(int32(i))
		require.NoError(t, err)

		count += assertDebugStringsMatch(t, sql, cn, child)
	}

	return count
}

// TestNewASTNodeDebugStringMatchesParser checks every node's DebugString,
// assembled from per-node lines, against the parser's DebugString(10000).
func TestNewASTNodeDebugStringMatchesParser(t *testing.T) {
	require.NoError(t, bqlang.Init())

	parsed, nodes := 0, 0

	for _, sql := range debugStringCorpus(t) {
		root := parseScriptRoot(t, sql)
		if root == nil {
			continue
		}

		an, err := bqlang.NewASTNode(root)
		require.NoError(t, err)

		parsed++
		nodes += assertDebugStringsMatch(t, sql, root, an)
	}

	t.Logf("compared %d nodes in %d scripts", nodes, parsed)
	assert.Greater(t, parsed, 500)
}

// countingNode counts parser DebugString calls on a node and its children.
type countingNode struct {
	googlesql.ASTNode

	calls *int
}

func (c countingNode) DebugString(maxDepth int32) (string, error) {
	*c.calls++

	base, _ := c.ASTNode.(interface {
		DebugString(maxDepth int32) (string, error)
	})

	return base.DebugString(maxDepth)
}

func (c countingNode) Child(i int32) (googlesql.ASTNode, error) {
	child, err := c.ASTNode.Child(i)
	if err != nil || child == nil {
		return child, err
	}

	return countingNode{ASTNode: child, calls: c.calls}, nil
}

// TestNewASTNodeAsksParserForNoDebugString guards against rendering each
// subtree inside the parser once per ancestor: a per-node DebugString call
// returns O(subtree) bytes, so a chain of n nodes cost O(n^2) parser work.
func TestNewASTNodeAsksParserForNoDebugString(t *testing.T) {
	require.NoError(t, bqlang.Init())

	root := parseScriptRoot(t, "SELECT "+strings.Repeat("(1 + ", 50)+"1"+strings.Repeat(")", 50))
	require.NotNil(t, root)

	calls := 0

	an, err := bqlang.NewASTNode(countingNode{ASTNode: root, calls: &calls})
	require.NoError(t, err)
	assert.Contains(t, an.DebugString, "IntLiteral(1)")
	assert.Zero(t, calls)
}

// TestNewASTNodeBoundsPreventCubicMemoryBlowup guards against M7: deeply
// nested SQL must return an explicit depth or byte-budget error instead of
// allocating cubic O(D^3) memory.
func TestNewASTNodeBoundsPreventCubicMemoryBlowup(t *testing.T) {
	require.NoError(t, bqlang.Init())

	// 400-deep left-recursive binary expression exceeds the 32 MiB cumulative
	// DebugString budget (~50 MiB uncapped) before hitting the depth cap.
	deepExpr := "SELECT " + strings.Repeat("1 + ", 400) + "1"
	root := parseScriptRoot(t, deepExpr)
	require.NotNil(t, root)

	_, err := bqlang.NewASTNode(root)
	require.ErrorIs(t, err, bqlang.ErrASTDebugStringLimitExceeded)

	_, err = bqlang.MarshalJSON(root)
	require.ErrorIs(t, err, bqlang.ErrASTDebugStringLimitExceeded)

	// 550-deep expression exceeds maxASTExportDepth (512).
	tooDeep := "SELECT " + strings.Repeat("1 + ", 550) + "1"
	rootDeep := parseScriptRoot(t, tooDeep)
	require.NotNil(t, rootDeep)

	_, err = bqlang.NewASTNode(rootDeep)
	require.ErrorIs(t, err, bqlang.ErrASTDepthExceeded)
}
