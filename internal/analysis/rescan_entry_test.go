package analysis

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/paulourio/bqlang/internal/syntax"
)

// TestRescanAfterEditsMatchesFullScan applies random bursts of ranged
// edits, and some full-text replacements, through ApplyChanges, and
// requires the entry's tokens and trigger mask after each rescan to equal
// a full scan of its text.
func TestRescanAfterEditsMatchesFullScan(t *testing.T) {
	t.Parallel()

	var b strings.Builder
	for i := range 200 {
		fmt.Fprintf(&b, "SELECT col_%d, t.%d, 'it''s' AS s FROM `p.d.t_%d` -- note %d\nWHERE x NOT IN (1, 2) /* c */;\n", i, i, i, i)
	}

	eng, err := NewEngine(nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	const uri = "untitled:rescan.sql"
	eng.OpenDocument(uri, b.String(), 1, nil)

	entry, ok := eng.lookupEntry(uri)
	if !ok {
		t.Fatal("document not open")
	}

	pieces := []string{"x", " ", "\n", ".", "1", "'", "--", "/*", "*/", "{{ v }}", "{%", "%}", ";", "NOT", "é", ""}
	rng := rand.New(rand.NewPCG(11, 12))
	version := 1

	for round := range 300 {
		entry.mu.Lock()
		text := entry.text
		entry.mu.Unlock()

		var changes []syntax.TextChange
		if rng.IntN(20) == 0 {
			at := rng.IntN(len(text) + 1)
			changes = append(changes, syntax.TextChange{Text: text[:at] + pieces[rng.IntN(len(pieces))] + text[at:]})
		} else {
			cur := text
			for range 1 + rng.IntN(3) {
				idx := syntax.NewLineIndex(cur)
				at := rng.IntN(len(cur) + 1)
				end := min(len(cur), at+rng.IntN(4))
				ins := pieces[rng.IntN(len(pieces))]
				r := syntax.Range{Start: idx.PositionAt(at), End: idx.PositionAt(end)}
				changes = append(changes, syntax.TextChange{Range: &r, Text: ins})
				cur = cur[:at] + ins + cur[end:]
			}
		}

		version++
		if err := eng.ApplyChanges(uri, version, changes); err != nil {
			t.Fatal(err)
		}

		entry.mu.Lock()
		entry.rescanIfDirtyLocked()
		got, mask, text := entry.tokens, entry.triggerMask, entry.text
		entry.mu.Unlock()

		want, wantMask := syntax.ScanWithFlags(text)
		if !slices.Equal(got, want) || mask != wantMask {
			t.Fatalf("round %d: the rescan differs from a full scan (mask %b, want %b)", round, mask, wantMask)
		}
	}
}
