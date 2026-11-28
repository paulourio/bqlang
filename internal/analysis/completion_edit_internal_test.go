package analysis

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/paulourio/bqlang/internal/syntax"
)

func TestCompletionPrefixStart(t *testing.T) {
	t.Parallel()

	cases := []struct {
		doc   string // "|" marks the cursor
		typed string
	}{
		{doc: "SELECT ten|", typed: "ten"},
		{doc: "SELECT |", typed: ""},
		{doc: "SELECT t.ten|", typed: "ten"},
		{doc: "SELECT\nten|", typed: "ten"},
		// Inside backticks the word holds any character up to the opening
		// backtick, but only the last segment of a dotted path.
		{doc: "SELECT `first n|", typed: "first n"},
		{doc: "SELECT `first n|`", typed: "first n"},
		{doc: "SELECT `my-proj.data set.ta|`", typed: "ta"},
		{doc: "SELECT `a b`|", typed: ""},
		{doc: "SELECT `a b` c|", typed: "c"},
	}

	for _, tc := range cases {
		cursor := strings.Index(tc.doc, "|")
		src := tc.doc[:cursor] + tc.doc[cursor+1:]
		start := completionPrefixStart(src, syntax.Scan(src), cursor)
		assert.Equal(t, tc.typed, src[start:cursor], "doc %q", tc.doc)
	}
}

func TestTypedLeadingWordsStart(t *testing.T) {
	t.Parallel()

	cases := []struct {
		before string // text before the typed word
		text   string
		want   string // text the range covers before the typed word
	}{
		{before: "x ORDER ", text: "ORDER BY", want: "ORDER "},
		{before: "x order\t", text: "ORDER BY", want: "order\t"},
		{before: "x IS NOT ", text: "IS NOT NULL", want: "IS NOT "},
		{before: "x NOT ", text: "IS NOT NULL", want: ""},
		{before: "x REORDER ", text: "ORDER BY", want: ""},
		{before: "x ORDER", text: "ORDER BY", want: ""},
		{before: "ORDER\n", text: "ORDER BY", want: ""},
		{before: "x ", text: "SELECT", want: ""},
	}

	for _, tc := range cases {
		src := tc.before + "B"
		start := len(tc.before)
		got := typedLeadingWordsStart(src, start, tc.text)
		assert.Equal(t, tc.want, src[got:start], "before %q text %q", tc.before, tc.text)
	}
}
