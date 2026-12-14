package syntax

import (
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unsafe"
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

func TestRescanEditAtStartAndNoOpReuse(t *testing.T) {
	t.Parallel()

	var b strings.Builder
	for i := range 500 {
		fmt.Fprintf(&b, "SELECT col_%d, 'str_%d' FROM `proj.ds.t_%d` WHERE x > %d; -- note\n", i, i, i, i)
	}

	orig := b.String()
	old := Scan(orig)

	// Insert near byte 0 (prefix < rescanLookahead -> k == 0) must still sync early.
	editedStart := orig[:3] + "X" + orig[3:]
	p, s := commonAffixes(orig, editedStart)
	got, scanned, ok := rescanEdit(editedStart, old, p, s, 1)
	if !ok {
		t.Fatal("edit at byte 3 returned ok=false")
	}
	if want := Scan(editedStart); !slices.Equal(got, want) {
		t.Fatal("edit at byte 3 differs from full scan")
	}
	if scanned > 10 {
		t.Fatalf("edit at byte 3 scanned %d tokens, want <= 10", scanned)
	}

	// Same-length edit that preserves token boundaries reuses old slice directly.
	before, after, found := strings.Cut(orig, "col_250")
	if !found {
		t.Fatal("marker col_250 not found")
	}
	editedSame := before + "col_999" + after
	p2, s2 := commonAffixes(orig, editedSame)
	gotSame, _, ok := rescanEdit(editedSame, old, p2, s2, 0)
	if !ok {
		t.Fatal("same-length edit returned ok=false")
	}
	if want := Scan(editedSame); !slices.Equal(gotSame, want) {
		t.Fatal("same-length edit differs from full scan")
	}
	if len(gotSame) > 0 && &gotSame[0] != &old[0] {
		t.Fatal("same-length token-preserving edit should reuse old token slice")
	}
}

func TestLineIndexEditMatchesNewLineIndex(t *testing.T) {
	t.Parallel()

	var b strings.Builder
	for i := range 600 {
		switch i % 5 {
		case 0:
			fmt.Fprintf(&b, "SELECT col_%d, 'é😀' FROM t_%d;\r\n", i, i)
		case 1:
			fmt.Fprintf(&b, "SELECT %d;\r", i)
		default:
			fmt.Fprintf(&b, "SELECT a_%d + b_%d FROM tbl_%d;\n", i, i, i)
		}
	}

	orig := b.String()
	origIdx := NewLineIndex(orig)
	origSnapLine260 := origIdx.LineStart(260)
	origSnapCount := origIdx.LineCount()

	edits := []string{"", "x", "abc", "\n", "\r", "\r\n", "a\nb\rc\r\nd", "😀\n🎉", "   "}
	rng := rand.New(rand.NewPCG(42, 99))

	cur := orig
	curIdx := origIdx
	for step := range 400 {
		start := rng.IntN(len(cur) + 1)
		// Bias some edits right onto chunk boundaries (line 256, 512).
		if step%7 == 0 && curIdx.LineCount() > lineChunkTarget {
			start = curIdx.LineStart(lineChunkTarget)
			if start > 0 && step%14 == 0 {
				start--
			}
		}
		end := min(len(cur), start+rng.IntN(40))
		ins := edits[rng.IntN(len(edits))]

		next := cur[:start] + ins + cur[end:]
		nextIdx := curIdx.Edit(next, start, end, len(ins))
		checkIndexBytes(t, nextIdx)
		want := NewLineIndex(next)

		if nextIdx.LineCount() != want.LineCount() {
			t.Fatalf("step %d: LineCount=%d, want %d", step, nextIdx.LineCount(), want.LineCount())
		}

		// Verify every line start/end and sample PositionAt/PositionFrom/ByteOffset.
		for line := range want.LineCount() {
			if nextIdx.LineStart(line) != want.LineStart(line) || nextIdx.LineEnd(line) != want.LineEnd(line) {
				t.Fatalf("step %d line %d: got [%d,%d), want [%d,%d)",
					step, line, nextIdx.LineStart(line), nextIdx.LineEnd(line), want.LineStart(line), want.LineEnd(line))
			}
		}

		hint := 0
		for off := 0; off <= len(next); off += max(1, len(next)/37) {
			gotPos := nextIdx.PositionAt(off)
			wantPos := want.PositionAt(off)
			if gotPos != wantPos {
				t.Fatalf("step %d off %d: PositionAt=%v, want %v", step, off, gotPos, wantPos)
			}

			var fromPos Position
			fromPos, hint = nextIdx.PositionFrom(off, hint)
			if fromPos != wantPos {
				t.Fatalf("step %d off %d: PositionFrom=%v, want %v", step, off, fromPos, wantPos)
			}

			if nextIdx.ByteOffset(wantPos) != want.ByteOffset(wantPos) {
				t.Fatalf("step %d pos %v: ByteOffset=%d, want %d", step, wantPos, nextIdx.ByteOffset(wantPos), want.ByteOffset(wantPos))
			}
		}

		cur = next
		curIdx = nextIdx
	}

	// Original snapshot LineIndex must remain untouched across all edits.
	if origIdx.LineCount() != origSnapCount || origIdx.LineStart(260) != origSnapLine260 {
		t.Fatal("original LineIndex was mutated by Edit")
	}
}

// rescanEdit also reports how many tokens the scanner had to produce.
func rescanEdit(src string, old []Token, prefix, suffix, delta int) ([]Token, int, bool) {
	tokens, reused, ok := RescanEditBounds(src, old, prefix, suffix, delta)
	return tokens, len(tokens) - reused.Prefix - reused.Suffix, ok
}

func TestCompactTokenBounds(t *testing.T) {
	if TokenSize != 12 {
		t.Fatalf("token size = %d, want 12", TokenSize)
	}
	if err := CheckSourceSize(MaxSourceBytes); err != nil {
		t.Fatal(err)
	}
	if strconv.IntSize > 32 {
		limit := int64(MaxSourceBytes)
		if err := CheckSourceSize(int(limit + 1)); err == nil {
			t.Fatal("expected an oversized source error")
		}
	}
	for _, delta := range []int{math.MinInt, math.MaxInt} {
		if _, _, ok := RescanEditBounds("x", Scan("x"), 0, 1, delta); ok {
			t.Fatal("accepted invalid length delta", delta)
		}
	}
}

func checkIndexBytes(t *testing.T, idx *LineIndex) {
	t.Helper()

	want := int(unsafe.Sizeof(*idx)) + cap(idx.chunks)*int(unsafe.Sizeof(lineChunkRef{}))
	for _, ref := range idx.chunks {
		want += int(unsafe.Sizeof(*ref.chunk)) + cap(ref.chunk.lines)*int(unsafe.Sizeof(lineInfo{}))
	}
	if got := idx.EstimatedBytes(); got != want {
		t.Fatalf("EstimatedBytes = %d, want %d", got, want)
	}
}

func TestLineIndexBytes(t *testing.T) {
	t.Parallel()

	var empty *LineIndex
	if empty.EstimatedBytes() != 0 {
		t.Fatal("nil index retained bytes")
	}
	for _, src := range []string{"", strings.Repeat("\n", lineChunkTarget), strings.Repeat("x\r\n", 3*lineChunkTarget)} {
		idx := NewLineIndex(src)
		checkIndexBytes(t, idx)
		checkIndexBytes(t, idx.Edit(strings.Clone(src), 0, 0, 0))
		checkIndexBytes(t, idx.Edit(src, -1, 0, 0))
		checkIndexBytes(t, idx.Edit(src+"x", len(src), len(src), 1))
	}
}
