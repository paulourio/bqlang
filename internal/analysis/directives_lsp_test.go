package analysis_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/formatter"
	"github.com/paulourio/bqlang/internal/analysis"
	"github.com/paulourio/bqlang/internal/syntax"
)

func TestDirectiveCompletionAndHover(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	eng, err := analysis.NewEngine(nil, bqconfig.DefaultLSPOptions())
	require.NoError(t, err)

	t.Run("complete_bqlang_prefix_and_keys_and_values", func(t *testing.T) {
		t.Parallel()

		// Prefix completion (`-- bql`).
		uri1 := "file:///dir_prefix.sql"
		require.NoError(t, eng.OpenDocument(uri1, "-- bql\nSELECT 1\n", 1, nil))
		list1, cerr := eng.Complete(ctx, uri1, syntax.Position{Line: 0, Character: 6})
		require.NoError(t, cerr)
		require.NotEmpty(t, list1.Items)
		assert.Equal(t, "bqlang:", list1.Items[0].Label)

		// Keys and verbs after `-- bqlang: format.`.
		uri2 := "file:///dir_keys.sql"
		require.NoError(t, eng.OpenDocument(uri2, "-- bqlang: format.\nSELECT 1\n", 1, nil))
		list2, cerr := eng.Complete(ctx, uri2, syntax.Position{Line: 0, Character: 18})
		require.NoError(t, cerr)
		labels2 := make([]string, 0, len(list2.Items))
		for _, it := range list2.Items {
			labels2 = append(labels2, it.Label)
		}
		assert.Contains(t, labels2, "format.identifier_style")
		assert.Contains(t, labels2, "format.soft_max_cols")
		assert.NotContains(t, labels2, "format.styles")

		// Enum values after `format.identifier_style = `.
		uri3 := "file:///dir_vals.sql"
		require.NoError(t, eng.OpenDocument(uri3, "-- bqlang: format.identifier_style = \nSELECT 1\n", 1, nil))
		list3, cerr := eng.Complete(ctx, uri3, syntax.Position{Line: 0, Character: 37})
		require.NoError(t, cerr)
		labels3 := make([]string, 0, len(list3.Items))
		for _, it := range list3.Items {
			labels3 = append(labels3, it.Label)
		}
		assert.Equal(t, []string{"AS_IS", "LOWER_CASE", "UPPER_CASE"}, labels3)

		// Lint rule selectors after `-- bqlang: lint disable=`.
		uri4 := "file:///dir_lint.sql"
		require.NoError(t, eng.OpenDocument(uri4, "-- bqlang: lint disable=BQP00\nSELECT 1\n", 1, nil))
		list4, cerr := eng.Complete(ctx, uri4, syntax.Position{Line: 0, Character: 29})
		require.NoError(t, cerr)
		labels4 := make([]string, 0, len(list4.Items))
		for _, it := range list4.Items {
			labels4 = append(labels4, it.Label)
		}
		assert.Contains(t, labels4, "BQP001")
		assert.Contains(t, labels4, "BQP004")
	})

	t.Run("hover_on_prefix_verb_key_and_rule", func(t *testing.T) {
		t.Parallel()

		uri := "file:///dir_hover.sql"
		src := "-- bqlang: format.identifier_style = AS_IS\n-- bqlang: format skip\n-- bqlang: lint disable=BQP004\nSELECT 1\n"
		require.NoError(t, eng.OpenDocument(uri, src, 1, nil))

		// Hover on `bqlang:`.
		hPrefix, herr := eng.Hover(ctx, uri, syntax.Position{Line: 0, Character: 4})
		require.NoError(t, herr)
		require.NotNil(t, hPrefix)
		assert.Contains(t, hPrefix.Contents.Value, "bqlang:")

		// Hover on `format.identifier_style`.
		hKey, herr := eng.Hover(ctx, uri, syntax.Position{Line: 0, Character: 18})
		require.NoError(t, herr)
		require.NotNil(t, hKey)
		assert.Contains(t, hKey.Contents.Value, "format.identifier_style")
		assert.Contains(t, hKey.Contents.Value, "AS_IS")

		// Hover on `format skip`.
		hVerb, herr := eng.Hover(ctx, uri, syntax.Position{Line: 1, Character: 13})
		require.NoError(t, herr)
		require.NotNil(t, hVerb)
		assert.Contains(t, hVerb.Contents.Value, "format skip")

		// Hover on `BQP004`.
		hRule, herr := eng.Hover(ctx, uri, syntax.Position{Line: 2, Character: 25})
		require.NoError(t, herr)
		require.NotNil(t, hRule)
		assert.Contains(t, hRule.Contents.Value, "BQP004")
	})

	t.Run("live_format_directive_changes_completion_keyword_case", func(t *testing.T) {
		t.Parallel()

		cfg := bqconfig.DefaultLoadedConfig()
		cfg.PrintOptions.KeywordStyle = formatter.UpperCase

		uri := "file:///dir_case.sql"
		require.NoError(t, eng.OpenDocument(uri, "-- bqlang: format.keyword_style = LOWER_CASE\nSEL", 1, &analysis.DocumentConfig{
			LoadedConfig: cfg,
			PrintOptions: cfg.PrintOptions,
		}))

		list, cerr := eng.Complete(ctx, uri, syntax.Position{Line: 1, Character: 3})
		require.NoError(t, cerr)
		var labels []string
		for _, it := range list.Items {
			labels = append(labels, it.Label)
		}
		assert.Contains(t, labels, "select")
	})

	t.Run("minimal_semantic_token_highlighting_for_directives", func(t *testing.T) {
		t.Parallel()

		uri := "file:///dir_sem.sql"
		src := "-- bqlang: format.identifier_style = AS_IS\nSELECT 1\n"
		require.NoError(t, eng.OpenDocument(uri, src, 1, nil))

		res, serr := eng.SemanticTokensFull(ctx, uri)
		require.NoError(t, serr)
		require.NotNil(t, res)

		// Decode line 0 tokens from LSP relative encoding (5 uint32s per token).
		type decoded struct {
			line, col, length uint32
			typ               analysis.SemanticTokenType
		}
		var line0 []decoded
		var curLine, curCol uint32
		for i := 0; i+4 < len(res.Data); i += 5 {
			dLine := res.Data[i]
			dStart := res.Data[i+1]
			length := res.Data[i+2]
			typ := analysis.SemanticTokenType(res.Data[i+3])
			curLine += dLine
			if dLine > 0 {
				curCol = dStart
			} else {
				curCol += dStart
			}
			if curLine == 0 {
				line0 = append(line0, decoded{line: curLine, col: curCol, length: length, typ: typ})
			}
		}

		// Expect: "-- " (comment), "bqlang:" (macro), " " (comment),
		// "format.identifier_style" (property), " = AS_IS" (comment).
		require.Len(t, line0, 5)
		assert.Equal(t, analysis.TokenComment, line0[0].typ)
		assert.Equal(t, analysis.TokenMacro, line0[1].typ)
		assert.Equal(t, "bqlang:", src[line0[1].col:line0[1].col+line0[1].length])
		assert.Equal(t, analysis.TokenComment, line0[2].typ)
		assert.Equal(t, analysis.TokenProperty, line0[3].typ)
		assert.Equal(t, "format.identifier_style", src[line0[3].col:line0[3].col+line0[3].length])
		assert.Equal(t, analysis.TokenComment, line0[4].typ)
	})
}
