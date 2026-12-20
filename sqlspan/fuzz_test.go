package sqlspan_test

import (
	"slices"
	"testing"

	"github.com/paulourio/bqlang/internal/jinjacorpus"
	"github.com/paulourio/bqlang/internal/syntax"
	"github.com/paulourio/bqlang/sqlspan"
)

func FuzzScan(f *testing.F) {
	for _, tc := range scanCases {
		f.Add(tc.src)
	}
	for _, c := range jinjacorpus.Curated() {
		f.Add(c.SQL)
	}

	f.Fuzz(func(t *testing.T, src string) {
		lay, err := sqlspan.Scan(src)
		if err != nil {
			if len(src) <= sqlspan.MaxBytes {
				t.Fatalf("Scan(%d bytes): %v", len(src), err)
			}

			return
		}

		checkSpans(t, src, "Tokens", lay.Tokens, func(k sqlspan.Kind) bool {
			return k == sqlspan.Comment || k == sqlspan.Literal || k == sqlspan.QuotedIdent || k == sqlspan.JinjaRaw
		})
		checkSpans(t, src, "Statements", lay.Statements, func(k sqlspan.Kind) bool { return k == sqlspan.Statement })

		for _, s := range lay.Statements {
			if s.Unclosed {
				t.Fatalf("statement %+v is Unclosed", s)
			}

			for _, tk := range lay.Tokens {
				if strictlyInside(s.Start, tk) || strictlyInside(s.End, tk) {
					t.Fatalf("statement %+v cuts token %+v in %q", s, tk, src)
				}
				if tk.Kind == sqlspan.Comment && tk.Start == s.Start {
					t.Fatalf("statement %+v starts at comment %+v in %q", s, tk, src)
				}
			}
		}

		// At most one statement slot per two bytes, plus one.
		if c := cap(lay.Statements); c > len(src)/2+1 {
			t.Fatalf("statement capacity %d for %d bytes", c, len(src))
		}

		var each [][2]int
		syntax.EachStatementBound(src, nil, func(start, end int) { each = append(each, [2]int{start, end}) })

		bounds := syntax.StatementBounds(src, nil)
		if len(each) != len(bounds) {
			t.Fatalf("EachStatementBound yields %d bounds, StatementBounds %d, in %q", len(each), len(bounds), src)
		}
		if len(bounds) != len(lay.Statements) {
			t.Fatalf("%d statements, StatementBounds %d, in %q", len(lay.Statements), len(bounds), src)
		}
		for i, b := range bounds {
			if s := lay.Statements[i]; s.Start != b[0] || s.End != b[1] {
				t.Fatalf("statement %d = %+v, StatementBounds %v, in %q", i, s, b, src)
			}
		}

		again, err := sqlspan.Scan(src)
		if err != nil || !slices.Equal(again.Tokens, lay.Tokens) || !slices.Equal(again.Statements, lay.Statements) {
			t.Fatalf("second Scan differs: %+v, %v; first %+v", again, err, lay)
		}
	})
}

func strictlyInside(off int, s sqlspan.Span) bool {
	return s.Start < off && off < s.End
}

// checkSpans checks that spans lie in src, are not empty, have an allowed
// kind and are sorted without overlap.
func checkSpans(t *testing.T, src, name string, spans []sqlspan.Span, kindOK func(sqlspan.Kind) bool) {
	t.Helper()

	prevEnd := 0
	for i, s := range spans {
		if s.Start < 0 || s.End > len(src) || s.Start >= s.End {
			t.Fatalf("%s[%d] = %+v outside [0, %d) or empty in %q", name, i, s, len(src), src)
		}
		if !kindOK(s.Kind) {
			t.Fatalf("%s[%d] = %+v has kind %s", name, i, s, s.Kind)
		}
		if s.Start < prevEnd {
			t.Fatalf("%s[%d] = %+v overlaps or precedes the previous span (end %d) in %q", name, i, s, prevEnd, src)
		}
		prevEnd = s.End
	}
}
