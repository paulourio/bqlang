package tokscan_test

import (
	"reflect"
	"testing"

	"github.com/paulourio/bqlang/internal/syntax"
	"github.com/paulourio/bqlang/internal/tokscan"
)

func TestRepro_B11_TokscanEscapedAndUnclosedBackticks(t *testing.T) {
	// 1. Unclosed backtick ending with an escaped backtick (`foo\`) must NOT be
	// accepted as a complete backtick identifier by IdentValue.
	srcUnclosed := "SELECT `foo\\`"
	toks := syntax.Scan(srcUnclosed)
	lastTok := toks[len(toks)-1]
	if !lastTok.Unclosed {
		t.Fatalf("expected unclosed token, got %+v", lastTok)
	}
	if val, ok := tokscan.IdentValue(srcUnclosed, lastTok); ok {
		t.Errorf("IdentValue accepted unclosed backtick token %q (Unclosed=true) as (%q, true)",
			lastTok.Text(srcUnclosed), val)
	}

	// 2. Closed backtick with escaped backtick (`a\`b`) should unescape like syntax.UnquoteBacktick.
	srcEsc := "`a\\`b`"
	tokEsc := syntax.Scan(srcEsc)[0]
	gotVal, ok := tokscan.IdentValue(srcEsc, tokEsc)
	wantVal, _ := syntax.UnquoteBacktick(srcEsc)
	if !ok || gotVal != wantVal {
		t.Errorf("IdentValue(%s) = (%q, %v), want (%q, true)", srcEsc, gotVal, ok, wantVal)
	}

	// 3. ReadDottedPath on `foo\`` strips both trailing backticks via strings.Trim(..., "`").
	srcTrail := "`foo\\``"
	cur := tokscan.NewCursor(srcTrail, tokscan.NonTrivia(syntax.Scan(srcTrail)))
	dp, ok := tokscan.ReadDottedPath(&cur, nil)
	wantTrail, _ := syntax.UnquoteBacktick(srcTrail)
	if !ok || !reflect.DeepEqual(dp.Parts, []string{wantTrail}) {
		t.Errorf("ReadDottedPath(%s) Parts = %q, want [%q]", srcTrail, dp.Parts, wantTrail)
	}
}
