package extensions_test

import (
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/extensions"
	"github.com/paulourio/bqlang/extensions/ast"
)

func TestRegressionBugFixesExtensions(t *testing.T) {
	t.Parallel()

	t.Run("P1-02 line comment closing Jinja block inside open control block", func(t *testing.T) {
		t.Parallel()

		cases := []struct {
			name string
			in   string
			kind ast.Kind
		}{
			{
				name: "if closed inside -- comment",
				in:   "SELECT a FROM tbl WHERE 1 = 1 {% if cond %}AND b = 1 -- inline note{% endif %}",
				kind: ast.TemplateIfBlock,
			},
			{
				name: "for closed inside # comment",
				in:   "SELECT {% for c in cols %}{{ c }}, # loop note{% endfor %} id FROM tbl",
				kind: ast.TemplateForBlock,
			},
			{
				name: "if with else and endif inside // comments",
				in:   "{% if a %}SELECT 1 // branch{% else %}SELECT 2 // close{% endif %}",
				kind: ast.TemplateIfBlock,
			},
			{
				name: "comment with unmatched quote before endif",
				in:   "{% if a %}SELECT 1 -- don't fail {% endif %}",
				kind: ast.TemplateIfBlock,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				comms, elems, err := extensions.ExtractAll(tc.in)
				require.NoError(t, err)
				assert.Empty(t, comms)
				require.Len(t, elems, 1)
				assert.Equal(t, tc.kind, elems[0].Kind)
			})
		}

		// Outside any Jinja block, line comments remain opaque SQL comments.
		comms, elems, err := extensions.ExtractAll("SELECT 1 -- {% endif %}\n")
		require.NoError(t, err)
		assert.Empty(t, elems)
		require.Len(t, comms, 1)
	})

	t.Run("P2-13 bare CR line endings in comments and template elements", func(t *testing.T) {
		t.Parallel()

		src := "SELECT 1 -- c1\r{% set x = 1 %}\r/* m1\rm2 */\rSELECT 2;"
		comms, elems, err := extensions.ExtractAll(src)
		require.NoError(t, err)
		require.Len(t, comms, 2)
		assert.Equal(t, "-- c1\r", comms[0].Image)
		assert.True(t, comms[1].IsMultiline())
		assert.True(t, comms[1].AtLineBegin())
		assert.True(t, comms[1].AtLineEnd())

		require.Len(t, elems, 1)
		assert.True(t, elems[0].AtLineBegin())
		assert.True(t, elems[0].AtLineEnd())

		erased := extensions.EraseComments(src, comms)
		assert.Equal(t, 4, countByte(erased, '\r'))
	})
}

func countByte(s string, target byte) int {
	n := 0
	for i := range len(s) {
		if s[i] == target {
			n++
		}
	}

	return n
}

func TestValidationFixes_V3_2_ExtractAllLineCommentLinearScaling(t *testing.T) {
	t.Run("1000 Jinja tags on a single line comment inside an open block stays O(N)", func(t *testing.T) {
		var sb strings.Builder
		sb.WriteString("{% if outer %}\n-- ")
		for range 1000 {
			sb.WriteString("{% if x %}{% endif %}")
		}
		sb.WriteString("\nSELECT 1;\n{% endif %}\n")
		src := sb.String()

		_, _, err := extensions.ExtractAll(src)
		require.NoError(t, err)

		var m0, m1 runtime.MemStats
		runtime.ReadMemStats(&m0)
		_, elems, err := extensions.ExtractAll(src)
		runtime.ReadMemStats(&m1)

		require.NoError(t, err)
		require.Len(t, elems, 1)
		assert.Equal(t, ast.TemplateIfBlock, elems[0].Kind)

		allocBytes := m1.TotalAlloc - m0.TotalAlloc
		assert.Less(t, allocBytes, uint64(2*1024*1024),
			"ExtractAll on 1000-tag comment line should stay O(N) (< 2 MiB), got %d B", allocBytes)
	})

	t.Run("malformed Jinja tags inside line comments in an open block return ErrParseExtension", func(t *testing.T) {
		badCases := []string{
			"{% if a %}\n-- {{ unclosed {% endif %}\n{% endif %}",
			"{% if a %}\n-- {% %} {% endif %}\n{% endif %}",
			"{% if a %}\n-- {% if unclosed\n{% endif %}",
		}
		for _, src := range badCases {
			_, _, err := extensions.ExtractAll(src)
			require.ErrorIs(t, err, extensions.ErrParseExtension, "src=%q", src)
		}
	})

	t.Run("raw block inside line comment skips unclosed braces and non-tags", func(t *testing.T) {
		cases := []string{
			"{% if outer %}\n-- {% raw %} {{ unclosed {% not_a_tag %} {% endraw %} {% endif %}\n",
			"{% if outer %}\n-- {% raw %}\nSELECT '{{ unclosed', '{% not_a_tag %}'\n-- {% endraw %}\n{% endif %}\n",
		}
		for _, src := range cases {
			comms, elems, err := extensions.ExtractAll(src)
			require.NoError(t, err, "src=%q", src)
			assert.Empty(t, comms)
			require.Len(t, elems, 1)
			assert.Equal(t, ast.TemplateIfBlock, elems[0].Kind)
		}
	})
}
