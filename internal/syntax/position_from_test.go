package syntax

import (
	"math/rand/v2"
	"strings"
	"testing"
)

// TestPositionFromMatchesPositionAt checks that PositionFrom gives
// PositionAt's answer for any hint: the previous offset's line when walking
// forward, a hint past the offset, and hints out of range, on text with
// every line terminator and non-ASCII runes.
func TestPositionFromMatchesPositionAt(t *testing.T) {
	t.Parallel()

	pieces := []string{"a", "bc", " ", "\n", "\r\n", "\r", "é", "😀", "\t", "x\n\n"}
	rng := rand.New(rand.NewPCG(15, 16))

	for range 2000 {
		var b strings.Builder
		for range rng.IntN(40) {
			b.WriteString(pieces[rng.IntN(len(pieces))])
		}

		src := b.String()
		li := NewLineIndex(src)

		hint := 0
		for off := -2; off <= len(src)+2; off += 1 + rng.IntN(3) {
			want := li.PositionAt(off)

			got, next := li.PositionFrom(off, hint)
			if got != want {
				t.Fatalf("PositionFrom(%d, %d) = %+v, want %+v in %q", off, hint, got, want, src)
			}

			if next != want.Line {
				t.Fatalf("PositionFrom(%d, %d) returned hint %d, want line %d", off, hint, next, want.Line)
			}

			for _, h := range []int{-1, 0, rng.IntN(li.LineCount() + 2), li.LineCount() + 5} {
				if got, _ := li.PositionFrom(off, h); got != want {
					t.Fatalf("PositionFrom(%d, %d) = %+v, want %+v in %q", off, h, got, want, src)
				}
			}

			hint = next
		}
	}
}
