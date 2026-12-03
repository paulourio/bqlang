package formatter

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/extensions"
	"github.com/paulourio/bqlang/extensions/ast"
)

func TestRevertAllInterveningComments(t *testing.T) {
	t.Parallel()

	t.Run("trailing comma with inline block comment before comma", func(t *testing.T) {
		t.Parallel()

		ph := newTemplatePlaceholders("")
		elem := extensions.NewTemplateElement(ast.TemplateIfBlock, 0, 22, "{% if a %}a, {% endif %}", "{% if a %}a, {% endif %}")
		info := ph.newWithInput(elem, "")
		info.Original = elem.Image

		formatted := "SELECT " + info.Token + " /* note */,\n       b\n  FROM t\n"
		got := ph.RevertAll(formatted)
		assert.Equal(t, "SELECT {% if a %}a, {% endif %} /* note */\n       b\n  FROM t\n", got)
		assert.NotContains(t, got, info.Token)
	})

	t.Run("multi-keyword GROUP BY with intervening comment", func(t *testing.T) {
		t.Parallel()

		ph := newTemplatePlaceholders("")
		orig := "{% if grp %} GROUP BY a {% endif %}"
		elem := extensions.NewTemplateElement(ast.TemplateIfBlock, 0, len(orig), orig, orig)
		info := ph.newWithInput(elem, "")
		info.Original = orig
		require.Equal(t, revertPrefixKeywords, info.RevertKind)

		formatted := "SELECT a\n  FROM t\n GROUP -- keep\n    BY " + info.Token + "\n"
		got := ph.RevertAll(formatted)
		assert.Contains(t, got, "-- keep")
		assert.Contains(t, got, orig)
		assert.NotContains(t, got, info.Token)
		assert.NotContains(t, got, "GROUP -- keep")
	})

	t.Run("UNION ALL SELECT with intervening line comment", func(t *testing.T) {
		t.Parallel()

		ph := newTemplatePlaceholders("")
		orig := "{% if more %} UNION ALL SELECT b FROM t2 {% endif %}"
		elem := extensions.NewTemplateElement(ast.TemplateIfBlock, 0, len(orig), orig, orig)
		info := ph.newWithInput(elem, "")
		info.Original = orig
		require.Equal(t, revertPrefixKeywords, info.RevertKind)

		formatted := "SELECT a\n  FROM t\n UNION ALL -- keep\nSELECT " + info.Token + "\n"
		got := ph.RevertAll(formatted)
		assert.Contains(t, got, "-- keep")
		assert.Contains(t, got, orig)
		assert.NotContains(t, got, info.Token)
	})

	t.Run("WHEN THEN with intervening comment", func(t *testing.T) {
		t.Parallel()

		ph := newTemplatePlaceholders("")
		orig := "{% if flag %} WHEN x = 1 THEN 'y' {% endif %}"
		elem := extensions.NewTemplateElement(ast.TemplateIfBlock, 0, len(orig), orig, orig)
		info := ph.newWithInput(elem, "")
		info.Original = orig
		require.Equal(t, revertWhenThen, info.RevertKind)

		formatted := "SELECT CASE\n         WHEN " + info.Token + " /* note */ THEN " + info.Token + "\n       END\n"
		got := ph.RevertAll(formatted)
		assert.Contains(t, got, "/* note */")
		assert.Contains(t, got, orig)
		assert.NotContains(t, got, info.Token)
	})
}
