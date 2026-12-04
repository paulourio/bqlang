package analysis_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/formatter"
	"github.com/paulourio/bqlang/internal/analysis"
	"github.com/paulourio/bqlang/internal/syntax"
)

// applyCompletionEdit returns src with the item's text edit applied, as a
// client accepting the item would.
func applyCompletionEdit(t *testing.T, src string, it analysis.CompletionItem) string {
	t.Helper()
	require.NotNil(t, it.TextEdit, "item %q has no textEdit", it.Label)

	start, end := syntax.NewLineIndex(src).ByteRange(it.TextEdit.Range)

	return src[:start] + it.TextEdit.NewText + src[end:]
}

func findCompletionItem(t *testing.T, list *analysis.CompletionList, label string) analysis.CompletionItem {
	t.Helper()
	require.NotNil(t, list)

	for _, it := range list.Items {
		if it.Label == label {
			return it
		}
	}

	t.Fatalf("no completion item %q in %v", label, completionLabels(list))

	return analysis.CompletionItem{}
}

// TestCompletionTextEditReplacesTypedPrefix accepts one item after a typed
// prefix in each completion context and checks the resulting document text.
// Without a text edit the client guesses the word to replace, which produced
// "SELSELECT" after typing "SEL".
func TestCompletionTextEditReplacesTypedPrefix(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		doc    string // "|" marks the cursor
		accept string
		want   string
		typed  string // text the range must cover
	}{
		{name: "keyword after prefix", doc: "SEL|", accept: "SELECT", want: "SELECT", typed: "SEL"},
		{name: "empty prefix", doc: "SELECT event_date FROM events WHERE |", accept: "tenant_id", want: "SELECT event_date FROM events WHERE tenant_id", typed: ""},
		{name: "cursor on second line", doc: "SELECT\n  ten| FROM events", accept: "tenant_id", want: "SELECT\n  tenant_id FROM events", typed: "ten"},
		{name: "alias path keeps qualifier", doc: "SELECT e.ten| FROM events e", accept: "tenant_id", want: "SELECT e.tenant_id FROM events e", typed: "ten"},
		{name: "function namespace", doc: "SELECT ML.PRE|", accept: "PREDICT", want: "SELECT ML.PREDICT", typed: "PRE"},
		{name: "SAFE prefix", doc: "SELECT SAFE.DI|", accept: "DIV", want: "SELECT SAFE.DIV", typed: "DI"},
		{name: "SAFE dotted label", doc: "SELECT SAFE.NE|", accept: "NET.HOST", want: "SELECT SAFE.NET.HOST", typed: "NE"},
		{name: "SAFE namespace", doc: "SELECT SAFE.NET.HO|", accept: "HOST", want: "SELECT SAFE.NET.HOST", typed: "HO"},
		{name: "table after dataset", doc: "SELECT 1 FROM analytics.ev|", accept: "events", want: "SELECT 1 FROM analytics.events", typed: "ev"},
		{name: "unquoted project with dash", doc: "SELECT 1 FROM my-pr|", accept: "my-proj", want: "SELECT 1 FROM my-proj", typed: "my-pr"},
		{name: "backtick project with dash", doc: "SELECT 1 FROM `my-pr|", accept: "my-proj", want: "SELECT 1 FROM `my-proj", typed: "my-pr"},
		{name: "backtick last segment", doc: "SELECT 1 FROM `my-proj.analytics.ev|`", accept: "events", want: "SELECT 1 FROM `my-proj.analytics.events`", typed: "ev"},
		{name: "alias unclosed backtick after dot", doc: "SELECT e.`ten| FROM events e", accept: "tenant_id", want: "SELECT e.`tenant_id` FROM events e", typed: "ten"},
		{name: "alias auto-closed backtick after dot", doc: "SELECT e.`ten|` FROM events e", accept: "tenant_id", want: "SELECT e.`tenant_id` FROM events e", typed: "ten"},
		{name: "alias unclosed dotted backtick", doc: "SELECT `e.ten| FROM events e", accept: "tenant_id", want: "SELECT `e`.`tenant_id` FROM events e", typed: "`e.ten"},
		{name: "alias auto-closed dotted backtick", doc: "SELECT `e.ten|` FROM events e", accept: "tenant_id", want: "SELECT `e`.`tenant_id` FROM events e", typed: "`e.ten"},
		{name: "astral character before prefix", doc: "SELECT '\U0001F600', ten| FROM events", accept: "tenant_id", want: "SELECT '\U0001F600', tenant_id FROM events", typed: "ten"},
		{name: "jinja expression", doc: "{% set my_var = 1 %}\nSELECT {{ my_v| }}", accept: "my_var", want: "{% set my_var = 1 %}\nSELECT {{ my_var }}", typed: "my_v"},
		{name: "jinja loop property", doc: "{% for x in items %}{{ loop.ind| }}{% endfor %}", accept: "index", want: "{% for x in items %}{{ loop.index }}{% endfor %}", typed: "ind"},
		{name: "multi-word keyword", doc: "SELECT tenant_id FROM events ORDER B|", accept: "ORDER BY", want: "SELECT tenant_id FROM events ORDER BY", typed: "ORDER B"},
		{name: "multi-word keyword after first word", doc: "SELECT tenant_id FROM events GROUP |", accept: "GROUP BY", want: "SELECT tenant_id FROM events GROUP BY", typed: "GROUP "},
	}

	_, eng := newTestStoreAndEngine(t)

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			cursor := strings.Index(tc.doc, "|")
			require.GreaterOrEqual(t, cursor, 0)
			src := tc.doc[:cursor] + tc.doc[cursor+1:]
			uri := fmt.Sprintf("file:///completion_edit_%d.sql", i)
			if strings.Contains(src, "{%") {
				uri += ".j2"
			}

			eng.OpenDocument(uri, src, 1, nil)
			li := syntax.NewLineIndex(src)
			pos := li.PositionAt(cursor)

			list, err := eng.Complete(t.Context(), uri, pos)
			require.NoError(t, err)

			for _, it := range list.Items {
				require.NotNil(t, it.TextEdit, "item %q has no textEdit", it.Label)
				r := it.TextEdit.Range
				assert.Equal(t, r.Start.Line, r.End.Line, "item %q range spans lines", it.Label)
				assert.Equal(t, pos, r.End, "item %q range must end at the cursor", it.Label)
			}

			it := findCompletionItem(t, list, tc.accept)
			start, end := li.ByteRange(it.TextEdit.Range)
			assert.Equal(t, tc.typed, src[start:end])
			assert.Equal(t, tc.want, applyCompletionEdit(t, src, it))
		})
	}
}

// TestCompletionTextEditInsertsCasedLabel checks that the text edit inserts
// the label as cased by the document's style options.
func TestCompletionTextEditInsertsCasedLabel(t *testing.T) {
	t.Parallel()

	store, eng := newTestStoreAndEngine(t)
	lower := formatter.DefaultPrintOptions()
	lower.KeywordStyle = formatter.LowerCase
	lower.BuiltinFunctionNameStyle = formatter.LowerCase
	cfg := &analysis.DocumentConfig{Store: store, PrintOptions: lower}

	cases := []struct {
		doc, accept, want string
	}{
		{doc: "SEL|", accept: "select", want: "select"},
		{doc: "SELECT ML.PRE|", accept: "predict", want: "SELECT ML.predict"},
		{doc: "SELECT tenant_id FROM events order b|", accept: "order by", want: "SELECT tenant_id FROM events order by"},
	}

	for i, tc := range cases {
		cursor := strings.Index(tc.doc, "|")
		src := tc.doc[:cursor] + tc.doc[cursor+1:]
		uri := fmt.Sprintf("file:///completion_edit_cased_%d.sql", i)
		eng.OpenDocument(uri, src, 1, cfg)

		list, err := eng.Complete(t.Context(), uri, syntax.NewLineIndex(src).PositionAt(cursor))
		require.NoError(t, err)

		it := findCompletionItem(t, list, tc.accept)
		assert.Equal(t, tc.accept, it.TextEdit.NewText)
		assert.Equal(t, tc.want, applyCompletionEdit(t, src, it))
	}
}
