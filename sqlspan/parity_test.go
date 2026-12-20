package sqlspan_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/paulourio/bqlang/internal/analysis"
	"github.com/paulourio/bqlang/internal/jinjacorpus"
	"github.com/paulourio/bqlang/internal/syntax"
	"github.com/paulourio/bqlang/sqlspan"
)

// parityInputs returns the table inputs and the Jinja corpus.
func parityInputs() []jinjacorpus.Case {
	var out []jinjacorpus.Case
	for _, tc := range scanCases {
		out = append(out, jinjacorpus.Case{Name: tc.name, SQL: tc.src})
	}
	out = append(out, jinjacorpus.Curated()...)
	out = append(out, jinjacorpus.Random(7, 50)...)

	return out
}

// TestStatementsMatchLanguageServer checks that Scan's statements equal the
// engine's bqpls/statements reply for the same text. The engine gets the text
// through an incremental edit, so its rescanned tokens are compared too.
func TestStatementsMatchLanguageServer(t *testing.T) {
	eng, err := analysis.NewEngine(nil, nil)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	const tail = "\n-- tail; SELECT 0;\n"
	for i, c := range parityInputs() {
		t.Run(c.Name, func(t *testing.T) {
			uri := fmt.Sprintf("file:///parity/%d.sql", i)
			if err := eng.OpenDocument(uri, c.SQL+tail, 1, nil); err != nil {
				t.Fatalf("OpenDocument: %v", err)
			}
			defer eng.CloseDocument(uri)

			li := syntax.NewLineIndex(c.SQL + tail)
			r := li.RangeAt(len(c.SQL), len(c.SQL)+len(tail))
			cut := []syntax.TextChange{{Range: &r, Text: ""}}
			if err := eng.ChangeDocument(uri, 2, cut); err != nil {
				t.Fatalf("ChangeDocument: %v", err)
			}

			want, err := eng.Statements(context.Background(), uri)
			if err != nil {
				t.Fatalf("Statements: %v", err)
			}

			lay, err := sqlspan.Scan(c.SQL)
			if err != nil {
				t.Fatalf("Scan: %v", err)
			}

			if len(lay.Statements) != len(want) {
				t.Fatalf("Scan found %d statements, the engine %d\nsrc %q\nScan %s", len(lay.Statements), len(want), c.SQL, describe(c.SQL, lay.Statements))
			}

			for j, s := range lay.Statements {
				if got := c.SQL[s.Start:s.End]; got != want[j].Text {
					t.Errorf("statement %d = %q, engine %q", j, got, want[j].Text)
				}
			}
		})
	}
}
