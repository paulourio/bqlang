package syntax_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/internal/syntax"
)

func TestCursorMatchesScan(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		src      string
		wantMode syntax.ScannerMode
	}{
		{
			name:     "empty",
			src:      "",
			wantMode: syntax.ModeSQL,
		},
		{
			name:     "basic_sql",
			src:      "SELECT a, b + 1 AS c\n  FROM my_proj.ds.tbl\n WHERE x = 'hi' AND y = TRUE;",
			wantMode: syntax.ModeSQL,
		},
		{
			name:     "path_dots",
			src:      "SELECT a.1, (x).1, [y].0, `q`.2, @p.3, @@var.4, {{ expr }}.5, 1.2, .5 FROM t",
			wantMode: syntax.ModeSQL,
		},
		{
			name:     "comments_and_unclosed",
			src:      "-- line\n# hash\n// slash\n/* block\nmulti */ SELECT 'unclosed",
			wantMode: syntax.ModeSQL,
		},
		{
			name:     "unclosed_block_comment",
			src:      "SELECT /* unclosed",
			wantMode: syntax.ModeSQL,
		},
		{
			name:     "multiline_strings_and_bytes",
			src:      "SELECT '''a\nb''', \"\"\"c\nd\"\"\", b'ef', rb'gh', `back\ntick`",
			wantMode: syntax.ModeSQL,
		},
		{
			name:     "jinja_all_modes",
			src:      "{# comment #}\n{% if x %}SELECT {{ col }} FROM {{ ref('a') }}{% endif %}\n{% raw %}raw {{ body }}{% endraw %}",
			wantMode: syntax.ModeSQL,
		},
		{
			name:     "unclosed_jinja_raw",
			src:      "SELECT 1; {% raw %}unclosed",
			wantMode: syntax.ModeJinjaRaw,
		},
		{
			name:     "unclosed_jinja_expr",
			src:      "SELECT {{ col",
			wantMode: syntax.ModeJinjaExpr,
		},
		{
			name:     "unclosed_jinja_tag",
			src:      "{% if cond",
			wantMode: syntax.ModeJinjaTag,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			want := syntax.Scan(tc.src)

			cur := syntax.NewCursor(tc.src)
			var got []syntax.Token
			for {
				tok, ok := cur.Next()
				if !ok {
					break
				}
				got = append(got, tok)
			}

			assert.Equal(t, want, got)
			assert.Equal(t, tc.wantMode, cur.Mode())
		})
	}
}

func TestCursorZeroAllocs(t *testing.T) {
	var b strings.Builder
	b.WriteString("SELECT ")
	for i := range 700 {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString("col_name_012345")
	}
	b.WriteString("\n  FROM my_project.my_dataset.my_table\n WHERE a = 1 AND b = 'x';")
	src := b.String()
	require.Greater(t, len(src), 10<<10)

	allocs := testing.AllocsPerRun(10, func() {
		cur := syntax.NewCursor(src)
		for {
			if _, ok := cur.Next(); !ok {
				break
			}
		}
	})
	assert.Zero(t, allocs)
}
