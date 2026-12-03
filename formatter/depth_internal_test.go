package formatter

import (
	"strings"
	"testing"

	"github.com/goccy/go-googlesql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang"
)

func TestCountJoinsIterative(t *testing.T) {
	t.Parallel()
	require.NoError(t, bqlang.Init())

	var sb strings.Builder
	sb.WriteString("SELECT 1 FROM t0")
	const joins = 40
	for i := 1; i <= joins; i++ {
		sb.WriteString(" CROSS JOIN t")
	}

	parsed, err := googlesql.ParseScript(sb.String(), defaultParserOptions(), bqlang.DefaultErrorMessageOptions())
	require.NoError(t, err)

	root, err := parsed.Script()
	require.NoError(t, err)

	tree := newTreeCache()
	var fromExpr googlesql.ASTNode
	_ = tree.walk(root, func(n googlesql.ASTNode) error {
		if fc, ok := n.(*googlesql.ASTFromClause); ok {
			fromExpr, _ = fc.TableExpression()
		}

		return nil
	})

	require.NotNil(t, fromExpr)
	assert.Equal(t, joins, countJoins(tree, fromExpr))
}

func TestPrinterVisitDepthGuard(t *testing.T) {
	t.Parallel()
	require.NoError(t, bqlang.Init())

	parsed, err := googlesql.ParseScript("SELECT 1", defaultParserOptions(), bqlang.DefaultErrorMessageOptions())
	require.NoError(t, err)

	root, err := parsed.Script()
	require.NoError(t, err)

	errs := &errorQueue{}
	p := &printer{
		fmt: &formatterState{
			opts:      DefaultPrintOptions(),
			comments:  &commentsQueue{},
			sentinels: newFormatSentinels("SELECT 1", 0),
			maxLength: 80,
		},
		input:      "SELECT 1",
		errs:       errs,
		tree:       newTreeCache(),
		visitDepth: maxVisitDepth,
	}

	p.accept(root, printerData{})
	require.Error(t, errs.err)
	assert.Contains(t, errs.err.Error(), "maximum depth")
}
