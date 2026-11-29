package syntax_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/internal/syntax"
)

func TestStatementHead(t *testing.T) {
	t.Parallel()

	cases := map[string][]string{
		"|":                          {},
		"SELECT 1;\n|":               {},
		"CREATE OR |":                {"CREATE", "OR"},
		"create temp |":              {"CREATE", "TEMP"},
		"BEGIN\n  SELECT 1;\n  |":    {},
		"BEGIN\n  |x":                {},
		"IF x THEN\n  |":             {},
		"IF x THEN SELECT 1; ELSE |": {},
		"WHILE x DO\n  |":            {},
		"LOOP\n  |":                  {},
		"lbl: BEGIN |y":              {},
		"SELECT CASE WHEN x THEN |":  {"SELECT", "CASE", "WHEN", "X", "THEN"},
	}

	for src, want := range cases {
		off := strings.Index(src, "|")
		clean := strings.Replace(src, "|", "", 1)
		got, ok := syntax.StatementHead(clean, nil, off)
		require.True(t, ok, src)
		assert.Equal(t, want, append([]string{}, got...), src)
	}

	for _, src := range []string{"SELECT IF(x, 1, 2) |", "SELECT `a` |", "SELECT a.|"} {
		off := strings.Index(src, "|")
		_, ok := syntax.StatementHead(strings.Replace(src, "|", "", 1), nil, off)
		assert.False(t, ok, "%s: not plain words", src)
	}
}
