package formatter

import (
	"sort"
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
	n := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\n':
			n++
		case '\r':
			n++
			if i+1 < len(s) && s[i+1] == '\n' {
				i++
			}
		}
	}

	t.StartPos = make([]int, 0, n)
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\n':
			t.StartPos = append(t.StartPos, i)
		case '\r':
			if i+1 < len(s) && s[i+1] == '\n' {
				i++
			}
			t.StartPos = append(t.StartPos, i)
		}
	}
}
