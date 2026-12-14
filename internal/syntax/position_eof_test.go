package syntax

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestEOFChunkBoundary(t *testing.T) {
	for _, sep := range []string{"\n", "\r", "\r\n"} {
		for _, n := range []int{255, 256, 257, 511, 512, 513} {
			t.Run(fmt.Sprintf("%q/%d", sep, n), func(t *testing.T) {
				text := strings.Repeat("😀"+sep, n)
				check := func(idx *LineIndex) {
					t.Helper()
					require.Equal(t, n+1, idx.LineCount())
					eof := Position{Line: n}
					require.Equal(t, eof, idx.PositionAt(len(text)))
					require.Equal(t, len(text), idx.ByteOffset(eof))
				}
				check(NewLineIndex(text))
				prefix := strings.TrimSuffix(text, sep)
				check(NewLineIndex(prefix).Edit(text, len(prefix), len(prefix), len(sep)))
				check(NewLineIndex(text+"x").Edit(text, len(text), len(text)+1, 0))
			})
		}
	}
}
