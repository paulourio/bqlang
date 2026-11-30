package syntax

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
)

// commonAffixes returns the lengths of the longest common prefix and of the
// longest common suffix of a and b that do not overlap in either.
func commonAffixes(a, b string) (int, int) {
	p := 0
	for p < len(a) && p < len(b) && a[p] == b[p] {
		p++
	}

	s := 0
	for s < len(a)-p && s < len(b)-p && a[len(a)-1-s] == b[len(b)-1-s] {
		s++
	}

	return p, s
}

// checkRescan requires RescanEdit to give the tokens and trigger mask of a
// full scan of edited, for the exact unchanged prefix and suffix and for
// shorter ones, as a burst of edits reports them.
func checkRescan(t *testing.T, orig, edited string, rng *rand.Rand) {
	t.Helper()

	old := Scan(orig)
	want, wantMask := ScanWithFlags(edited)
	p, s := commonAffixes(orig, edited)

	for _, ps := range [][2]int{{p, s}, {rng.IntN(p + 1), rng.IntN(s + 1)}} {
		got, ok := RescanEdit(edited, old, ps[0], ps[1], len(edited)-len(orig))
		if !ok {
			continue
		}

		if !slices.Equal(got, want) {
			t.Fatalf("tokens differ (prefix %d, suffix %d)\norig:   %q\nedited: %q", ps[0], ps[1], orig, edited)
		}

		if mask := ComputeTriggerMask(edited, got); mask != wantMask {
			t.Fatalf("mask %b, want %b\nedited: %q", mask, wantMask, edited)
		}
	}
}

var rescanPieces = []string{
	"SELECT", " ", "\n", "\r\n", "\t", "a", "b1", "1", "1e5", "0x1F", ",", ";", "*", "(", ")", "[", "]", ".", "-", "/", "#",
	"-- c\n", "# c\n", "/* c */", "/*", "*/", "'s'", "'", `"d"`, `"`, "'''t'''", "`q`", "`", "r'x'", "b'y'",
	"{{ x }}", "{{", "}}", "{% if a %}", "{% endif %}", "{%", "%}", "{# j #}", "{#", "#}", "{% raw %}", "{% endraw %}",
	"é", "NOT", "IN", "MERGE", "UNNEST", "!=", "|>", UTF8BOM,
}

func randomRescanText(rng *rand.Rand, n int) string {
	var b strings.Builder
	for range n {
		b.WriteString(rescanPieces[rng.IntN(len(rescanPieces))])
	}

	return b.String()
}

func TestRescanEditMatchesFullScan(t *testing.T) {
	t.Parallel()

	rng := rand.New(rand.NewPCG(9, 10))
	for range 20_000 {
		orig := randomRescanText(rng, 1+rng.IntN(60))

		at := rng.IntN(len(orig) + 1)
		cut := min(len(orig), at+rng.IntN(6))
		edited := orig[:at] + randomRescanText(rng, rng.IntN(3)) + orig[cut:]

		checkRescan(t, orig, edited, rng)
	}
}

// TestRescanEditScansOnlyNearTheEdit checks that a one-byte edit in the
// middle of a large document scans a few tokens, that an unclosed quote,
// which ends at the line break, scans to the end of its line, and that an
// unclosed block comment, which changes every later token, scans to the end.
func TestRescanEditScansOnlyNearTheEdit(t *testing.T) {
	t.Parallel()

	var b strings.Builder
	for i := range 3000 {
		fmt.Fprintf(&b, "SELECT col_%d, SUM(x) AS s FROM `proj.ds.table_%d` WHERE y > %d GROUP BY 1; -- note\n", i, i, i)
	}

	orig := b.String()
	old := Scan(orig)
	at := strings.Index(orig, "col_1500,") + len("col_1500")

	for _, tc := range []struct {
		insert  string
		maxScan int
		minScan int
	}{
		{"x", 4, 1},
		{"'", 4, 1},
		{"/*", len(old), 1},
	} {
		edited := orig[:at] + tc.insert + orig[at:]
		p, s := commonAffixes(orig, edited)

		got, scanned, ok := rescanEdit(edited, old, p, s, len(tc.insert))
		if !ok {
			t.Fatalf("insert %q: no restart point", tc.insert)
		}

		if want := Scan(edited); !slices.Equal(got, want) {
			t.Fatalf("insert %q: tokens differ from a full scan", tc.insert)
		}

		if scanned > tc.maxScan || scanned < tc.minScan {
			t.Errorf("insert %q: scanned %d of %d tokens, want %d to %d", tc.insert, scanned, len(old), tc.minScan, tc.maxScan)
		}
	}
}

func FuzzRescanEdit(f *testing.F) {
	for _, s := range [][3]string{
		{"SELECT 1", "x", "4"}, {"SELECT a -- c\nFROM t", "'", "9"}, {"{{ x }} SELECT", "{%", "3"}, {"/* c */ SELECT 1;", "*", "2"},
	} {
		f.Add(s[0], s[1], uint16(len(s[0])/2), uint8(1))
	}

	f.Fuzz(func(t *testing.T, orig, insert string, at uint16, cut uint8) {
		pos := int(at) % (len(orig) + 1)
		end := min(len(orig), pos+int(cut%8))

		checkRescan(t, orig, orig[:pos]+insert+orig[end:], rand.New(rand.NewPCG(uint64(at), uint64(cut))))
	})
}
