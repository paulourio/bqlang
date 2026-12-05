package analysis

import (
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/paulourio/bqlang/internal/syntax"
)

func TestScannerWindowMatchesFullTokenComparison(t *testing.T) {
	text := strings.Repeat("SELECT 19, a.123, '{{x}}';\r\n{% set v=10 %}\n", 350)
	rng := rand.New(rand.NewPCG(91, 37))
	old := syntax.Scan(text)
	changes := []string{"", ",", "{", "\r", "\n", "/*", "*/", "'", "😀", "\x00", "{% raw %}", "{% endraw %}"}
	checked := 0
	for i := range 750 {
		a := rng.IntN(len(text) + 1)
		b := a + rng.IntN(min(29, len(text)-a)+1)
		ins := changes[rng.IntN(len(changes))]
		next := text[:a] + ins + text[b:]
		delta := len(next) - len(text)
		suffix := len(text) - b
		ts, reused, ok := syntax.RescanEditBounds(next, old, a, suffix, delta)
		if ok {
			x, y := scannerWindow(old, ts, a, len(next)-suffix, delta, len(next), 0, 0)
			u, v := scannerWindow(old, ts, a, len(next)-suffix, delta, len(next), reused.Prefix, reused.Suffix)
			if u != x || v != y {
				t.Fatalf("edit %d: [%d,%d) != [%d,%d)", i, u, v, x, y)
			}
			checked++
		} else {
			ts = syntax.Scan(next)
		}
		old, text = ts, next
	}
	if checked < 500 {
		t.Fatal(checked)
	}
}

func TestSemanticWindowIgnoresDifferentBase(t *testing.T) {
	before, after := "SELECT a; SELECT b;", "SELECT changed; SELECT b;"
	old := &semanticTokenCache{textLen: len(before), tokens: syntax.Scan(before), scanRevision: 17}
	snap := &DocumentSnapshot{Text: after, Tokens: syntax.Scan(after)}
	want := old.window(snap, semanticInputs{}, 7, 11)
	// An intervening scan may have a completely different token count.
	snap.scannerChange = lexicalChange{base: 18, reused: syntax.TokenReuse{Prefix: 999999, Suffix: 999999}}
	got := old.window(snap, semanticInputs{}, 7, 11)
	if got != want {
		t.Fatalf("different-base cache reused: %v != %v", got, want)
	}
}
