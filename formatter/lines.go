package formatter

import (
	"sort"
	"strings"
)

// LineTracker indexes newline byte offsets to map byte positions to 0-based line numbers.
type LineTracker struct {
	StartPos []int
}

// NewLineTracker builds a LineTracker for input.
func NewLineTracker(input string) *LineTracker {
	t := &LineTracker{}
	t.initialize(input)

	return t
}

// LineOf returns the 0-based line index a specific byte offset is located in.
func (t *LineTracker) LineOf(b int) int {
	return sort.Search(len(t.StartPos), func(i int) bool {
		return t.StartPos[i] >= b
	})
}

// NextLineBreak returns the byte offset of the next line break or -1 if none.
func (t *LineTracker) NextLineBreak(offset int) int {
	i := t.LineOf(offset)

	if i < len(t.StartPos) {
		return t.StartPos[i]
	}

	return -1
}

func (t *LineTracker) initialize(s string) {
	n := strings.Count(s, "\n")
	t.StartPos = make([]int, n)
	offset := 0

	for i := range n {
		pos := strings.IndexByte(s, '\n')
		t.StartPos[i] = offset + pos
		s = s[pos+1:]
		offset += pos + 1
	}
}
