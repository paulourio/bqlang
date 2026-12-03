package extensions_test

import (
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/extensions"
)

func TestComments(t *testing.T) {
	t.Parallel()

	tests := MustReadTest(t, "testdata/extract.toml")

	for i, tc := range tests.Cases {
		name := fmt.Sprintf("case_%d", i+1)

		t.Run(name, func(t *testing.T) {
			t.Parallel()

			cmts, err := extensions.ExtractComments(tc.Input)
			require.NoError(t, err)

			r := newCaseComments(cmts)

			if !assert.Equal(t, tc.Comments, r) {
				if assert.Len(t, r, len(tc.Comments)) {
					for j := range r {
						assert.Equal(t, tc.Comments[j], r[j])
					}
				}
			}

			erased := extensions.EraseComments(tc.Input, cmts)
			assert.Equal(
				t,
				strings.ReplaceAll(tc.Erased, " ", "~"),
				strings.ReplaceAll(erased, " ", "~"),
			)
		})
	}
}

func TestCommentEdgeCasesAndExtractAll(t *testing.T) {
	t.Parallel()

	_, err := extensions.NewComment(0, 1, "/", "/")
	require.ErrorIs(t, err, extensions.ErrInvalidComment)

	_, err = extensions.NewComment(0, 0, "", "")
	require.ErrorIs(t, err, extensions.ErrInvalidComment)

	clamped, err := extensions.NewComment(-5, 999, "/* block */", "/* block */")
	require.NoError(t, err)
	assert.True(t, clamped.AtLineBegin())
	assert.True(t, clamped.AtLineEnd())

	input := strings.Join([]string{
		"{# header #}",
		"{% if a %}",
		"SELECT 1 % 2, a != 1, x:y, $foo, a -> b",
		"{% elif b %}",
		"SELECT 2 |> WHERE true",
		"{% else %}",
		"SELECT 3 FROM t",
		"{% endif %}",
	}, "\n")

	comms, elems, err := extensions.ExtractAll(input)
	require.NoError(t, err)
	require.Len(t, comms, 1)
	assert.Equal(t, extensions.Jinja2Comment, comms[0].Kind)
	assert.Equal(t, "JINJA2_COMMENT", comms[0].Kind.String())
	require.Len(t, elems, 2)
}

func TestExtractAllRegressions(t *testing.T) {
	t.Parallel()

	t.Run("CRIT-01 non-ASCII backtick identifiers and formfeed/vtab/bs whitespace", func(t *testing.T) {
		t.Parallel()

		input := "-- Header comment\nSELECT `café` FROM `proj.ds.tbl` -- inline note\n"
		comms, elems, err := extensions.ExtractAll(input)
		require.NoError(t, err)
		require.Empty(t, elems)
		require.Len(t, comms, 2)
		assert.Equal(t, "-- Header comment\n", comms[0].Image)
		assert.Equal(t, "-- inline note\n", comms[1].Image)

		wsInput := "SELECT\f\v\b1 -- note\n"
		wsComms, _, err := extensions.ExtractAll(wsInput)
		require.NoError(t, err)
		require.Len(t, wsComms, 1)
		assert.Equal(t, "-- note\n", wsComms[0].Image)
	})

	t.Run("MAJ-11 indented standalone Jinja tag AtLineBegin", func(t *testing.T) {
		t.Parallel()

		input := "BEGIN\n  {% set cutoff = '2025-01-01' %}\n  SELECT 1;\nEND;\n"
		_, elems, err := extensions.ExtractAll(input)
		require.NoError(t, err)
		require.Len(t, elems, 1)
		assert.True(t, elems[0].AtLineBegin())
		assert.True(t, elems[0].AtLineEnd())
	})

	t.Run("MAJ-11 Jinja floor division is not lexed as SQL comment", func(t *testing.T) {
		t.Parallel()

		cases := []string{
			"SELECT {{ 10 // 3 }} FROM t",
			"{% set x = 10 // 3 %}\nSELECT {{ x }}",
			"SELECT 1 {% if a // b == 1 %} + 2 {% endif %}",
		}
		for _, tc := range cases {
			comms, elems, err := extensions.ExtractAll(tc)
			require.NoError(t, err, "input: %s", tc)
			assert.Empty(t, comms, "input: %s", tc)
			assert.NotEmpty(t, elems, "input: %s", tc)
		}
	})

	t.Run("MAJ-11 raw block parsed as opaque text", func(t *testing.T) {
		t.Parallel()

		input := "{% raw %}{% if literal_jinja %}{% endraw %}"
		comms, elems, err := extensions.ExtractAll(input)
		require.NoError(t, err)
		assert.Empty(t, comms)
		require.Len(t, elems, 1)
		assert.Equal(t, input, elems[0].Image)

		multi := "{% raw %}{{ unclosed -- not comment {% endraw %} SELECT 1 {%- raw -%} 'unclosed {%- endraw -%}"
		comms, elems, err = extensions.ExtractAll(multi)
		require.NoError(t, err)
		assert.Empty(t, comms)
		require.Len(t, elems, 2)
		assert.Equal(t, "{% raw %}{{ unclosed -- not comment {% endraw %}", elems[0].Image)
		assert.Equal(t, "{%- raw -%} 'unclosed {%- endraw -%}", elems[1].Image)
	})

	t.Run("Minor 11b keyword args in block-set filters", func(t *testing.T) {
		t.Parallel()

		input := "{% set q | replace(old='a', new='b') %}\n  SELECT 1\n{% endset %}\nSELECT 2;"
		_, elems, err := extensions.ExtractAll(input)
		require.NoError(t, err)
		require.Len(t, elems, 1)
		assert.True(t, strings.HasPrefix(elems[0].Image, "{% set q | replace(old='a', new='b') %}"))
		assert.True(t, strings.HasSuffix(elems[0].Image, "{% endset %}"))
	})

	t.Run("M13 Jinja2 plus trim markers, standard tags, quoted delimiters, and NUL in comments", func(t *testing.T) {
		t.Parallel()

		cases := []struct {
			name      string
			input     string
			wantComms int
			wantElems int
		}{
			{
				name:      "plus trim markers",
				input:     "{%+ if cond +%}SELECT {{+ col }} FROM t{%+ endif +%}",
				wantComms: 0,
				wantElems: 1,
			},
			{
				name:      "standard block and standalone tags",
				input:     "{% import 'macros.sql' as m %}\n{% with x = 1 %}\n  {% block content %}\n    {% filter upper %}SELECT 1{% endfilter %}\n  {% endblock %}\n{% endwith %}\nSELECT 2",
				wantComms: 0,
				wantElems: 2,
			},
			{
				name:      "quoted close delimiter inside Jinja tag",
				input:     "SELECT a {% if delim == '%}' %}, b{% endif %} FROM t",
				wantComms: 0,
				wantElems: 1,
			},
			{
				name:      "NUL byte inside SQL comments",
				input:     "-- comment\x00with nul\nSELECT /* block\x00nul */ 1\n",
				wantComms: 2,
				wantElems: 0,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				comms, elems, err := extensions.ExtractAll(tc.input)
				require.NoError(t, err)
				assert.Len(t, comms, tc.wantComms)
				assert.Len(t, elems, tc.wantElems)
			})
		}
	})
}

type TestDataFile struct {
	Cases []*Case `toml:"cases"`
}

type Case struct {
	Input    string         `toml:"input"`
	Erased   string         `toml:"erased"`
	Comments []*CaseComment `toml:"comments"`
}

type CaseComment struct {
	Image       string `toml:"image"`
	Kind        string `toml:"kind"`
	Multiline   bool   `toml:"multiline"`
	Oneline     bool   `toml:"oneline"`
	AtLineBegin bool   `toml:"at_line_begin"`
	AtLineEnd   bool   `toml:"at_line_end"`
}

func newCaseComments(cs []*extensions.Comment) []*CaseComment {
	r := make([]*CaseComment, 0, len(cs))

	for _, c := range cs {
		r = append(r, newCaseComment(c))
	}

	return r
}

func newCaseComment(c *extensions.Comment) *CaseComment {
	return &CaseComment{
		Image:       c.Image,
		Kind:        c.Kind.String(),
		Multiline:   c.IsMultiline(),
		Oneline:     c.IsOneline(),
		AtLineBegin: c.AtLineBegin(),
		AtLineEnd:   c.AtLineEnd(),
	}
}

func MustReadTest(tb testing.TB, p string) *TestDataFile {
	tb.Helper()

	f, err := os.Open(p)
	require.NoError(tb, err)

	defer func() {
		_ = f.Close()
	}()

	var td TestDataFile

	_, err = toml.NewDecoder(f).Decode(&td)
	require.NoError(tb, err)

	return &td
}
