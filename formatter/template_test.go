package formatter_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/formatter"
)

func TestTemplateRegressionsC2AndM13(t *testing.T) {
	t.Parallel()

	t.Run("collision-free placeholder prefix preserves literal __bqfmt_tmpl_1__", func(t *testing.T) {
		t.Parallel()

		in := "SELECT __bqfmt_tmpl_1__, __BQFMT_TMPL_2__, {{ col }} FROM t\n"
		got, err := formatter.Format(in, formatter.DefaultPrintOptions())
		require.NoError(t, err)
		assert.Contains(t, got, "__bqfmt_tmpl_1__")
		assert.Contains(t, got, "__BQFMT_TMPL_2__")
		assert.Contains(t, got, "{{ col }}")

		got2, err := formatter.Format(got, formatter.DefaultPrintOptions())
		require.NoError(t, err)
		assert.Equal(t, got, got2)
	})

	t.Run("leading comma Jinja block adjacent to trailing SQL comment is lossless and idempotent", func(t *testing.T) {
		t.Parallel()

		in := "SELECT\n  a -- keep a\n  {% if include_b %}, b{% endif %}\nFROM t\n"
		got, err := formatter.Format(in, formatter.DefaultPrintOptions())
		require.NoError(t, err)
		assert.Contains(t, got, "-- keep a")
		assert.Contains(t, got, "{% if include_b %}, b{% endif %}")
		assert.NotContains(t, got, "__bqfmt_tmpl_")

		got2, err := formatter.Format(got, formatter.DefaultPrintOptions())
		require.NoError(t, err)
		assert.Equal(t, got, got2)
	})

	t.Run("leading and trailing comma blocks with inline block comments preserve both", func(t *testing.T) {
		t.Parallel()

		cases := []struct {
			name string
			in   string
			want []string
		}{
			{
				name: "leading comma after block comment",
				in:   "SELECT a /* keep a */\n  {% if include_b %}, b{% endif %}\nFROM t\n",
				want: []string{"/* keep a */", "{% if include_b %}, b{% endif %}"},
			},
			{
				name: "trailing comma before line comment",
				in:   "SELECT {% if include_a %}a, {% endif %} -- keep a\n  b\nFROM t\n",
				want: []string{"-- keep a", "{% if include_a %}a, {% endif %}"},
			},
			{
				name: "multi-keyword GROUP BY block adjacent to comment",
				in:   "SELECT a FROM t -- keep t\n{% if grp %} GROUP BY a {% endif %}\n",
				want: []string{"-- keep t", "{% if grp %} GROUP BY a {% endif %}"},
			},
			{
				name: "multi-keyword UNION ALL block adjacent to comment",
				in:   "SELECT a FROM t -- keep t\n{% if more %} UNION ALL SELECT b FROM t2 {% endif %}\n",
				want: []string{"-- keep t", "{% if more %} UNION ALL SELECT b FROM t2 {% endif %}"},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				got, err := formatter.Format(tc.in, formatter.DefaultPrintOptions())
				require.NoError(t, err)
				assert.NotContains(t, got, "__bqfmt_tmpl_")
				for _, substr := range tc.want {
					assert.Contains(t, got, substr)
				}

				got2, err := formatter.Format(got, formatter.DefaultPrintOptions())
				require.NoError(t, err)
				assert.Equal(t, got, got2)
			})
		}
	})

	t.Run("col-0 standalone expression inside multi-line query stays inline", func(t *testing.T) {
		t.Parallel()

		in := "SELECT\n{{ my_cols() }}\nFROM orders\n"
		got, err := formatter.Format(in, formatter.DefaultPrintOptions())
		require.NoError(t, err)
		assert.Equal(t, "SELECT {{ my_cols() }}\n  FROM orders\n", got)
		assert.NotContains(t, got, "__bqfmt_tmpl_")

		got2, err := formatter.Format(got, formatter.DefaultPrintOptions())
		require.NoError(t, err)
		assert.Equal(t, got, got2)
	})

	t.Run("stripLeadingTrivia handles // comments and string literals containing %} inside Jinja tags", func(t *testing.T) {
		t.Parallel()

		cases := []struct {
			name string
			in   string
			want string
		}{
			{
				name: "double-slash comment before leading comma",
				in:   "SELECT a\n{% if cond %}\n// leading slash comment\n, b\n{% endif %}\nFROM t\n",
				want: "{% if cond %}\n// leading slash comment\n, b\n{% endif %}",
			},
			{
				name: "string literal containing close tag inside if header",
				in:   "SELECT a\n{% if delim == '%}' %}, b{% endif %}\nFROM t\n",
				want: "{% if delim == '%}' %}, b{% endif %}",
			},
			{
				name: "string literal containing close tag inside set before comma",
				in:   "SELECT a\n{% if cond %}{% set d = '%}' %}, b{% endif %}\nFROM t\n",
				want: "{% if cond %}{% set d = '%}' %}, b{% endif %}",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				got, err := formatter.Format(tc.in, formatter.DefaultPrintOptions())
				require.NoError(t, err)
				assert.Contains(t, got, tc.want)
				assert.NotContains(t, got, "__bqfmt_tmpl_")

				got2, err := formatter.Format(got, formatter.DefaultPrintOptions())
				require.NoError(t, err)
				assert.Equal(t, got, got2)
			})
		}
	})

	t.Run("Jinja2 plus trim markers, standard tags, and NUL in SQL comments", func(t *testing.T) {
		t.Parallel()

		cases := []struct {
			name string
			in   string
			want []string
		}{
			{
				name: "plus trim markers on if block",
				in:   "SELECT a\n{%+ if cond +%}, b{%+ endif +%}\nFROM t\n",
				want: []string{"{%+ if cond +%}, b{%+ endif +%}"},
			},
			{
				name: "import and with/block/filter tags",
				in:   "{% import 'macros.sql' as m %}\n{% with x = 1 %}\n  {% block content %}SELECT 1{% endblock %}\n{% endwith %}\nSELECT {% filter upper %}'hi'{% endfilter %} FROM t\n",
				want: []string{
					"{% import 'macros.sql' as m %}",
					"{% with x = 1 %}",
					"{% filter upper %}'hi'{% endfilter %}",
				},
			},
			{
				name: "NUL byte inside SQL line comment",
				in:   "-- note\x00nul\nSELECT 1\n",
				want: []string{"-- note\x00nul", "SELECT 1"},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				got, err := formatter.Format(tc.in, formatter.DefaultPrintOptions())
				require.NoError(t, err)
				for _, substr := range tc.want {
					assert.Contains(t, got, substr)
				}

				got2, err := formatter.Format(got, formatter.DefaultPrintOptions())
				require.NoError(t, err)
				assert.Equal(t, got, got2)
			})
		}
	})
}
