package formatter

import (
	"io"
	"strings"
	"text/tabwriter"
	"unicode/utf8"
)

// alignTabwriter aligns the '\t'/'\v'-terminated cells of s into columns and
// trims surrounding newlines. Output is byte-identical to text/tabwriter with
// minwidth, tabwidth, and padding 0, padchar ' ', and the given flags.
//
// Nested printers realign their whole subtree at every nesting level, so on
// deep nesting this runs on O(depth) strings of O(depth) lines each.
// text/tabwriter allocates per line and re-scans every byte for widths; this
// version allocates a fixed number of buffers per call and counts runes only
// in terminated cells, the only ones whose width is used.
func alignTabwriter(s string, flags uint) string {
	if !strings.ContainsAny(s, "\t\v") {
		return strings.Trim(s, "\n")
	}

	// A form feed flushes column blocks and an Escape byte (0xff) starts a
	// literal section in text/tabwriter; leave those rare inputs to it.
	if strings.IndexByte(s, '\f') >= 0 || strings.IndexByte(s, tabwriter.Escape) >= 0 {
		return alignWithTabwriter(s, flags)
	}

	a := newCellAligner(s, flags&tabwriter.AlignRight != 0)
	a.format(0, len(a.lineEnds))

	return strings.Trim(a.out.String(), "\n")
}

func alignWithTabwriter(s string, flags uint) string {
	var buf strings.Builder

	w := tabwriter.NewWriter(&buf, 0, 0, 0, ' ', flags)
	_, _ = io.WriteString(w, s)
	_ = w.Flush()

	return strings.Trim(buf.String(), "\n")
}

// alignCell is a cell of the source string: s[start:end], with its rune
// width when it is terminated by '\t' or '\v'.
type alignCell struct {
	start, end, width int
}

// cellAligner mirrors text/tabwriter's format and writeLines over one buffer
// of cells. Line i holds cells[lineStart(i):lineEnds[i]]; within a line, all
// cells but the last are terminated, and only terminated cells form columns.
type cellAligner struct {
	src        string
	alignRight bool
	cells      []alignCell
	lineEnds   []int
	widths     []int
	out        strings.Builder
}

func newCellAligner(s string, alignRight bool) *cellAligner {
	lines := strings.Count(s, "\n") + 1
	a := &cellAligner{
		src:        s,
		alignRight: alignRight,
		cells:      make([]alignCell, 0, lines+strings.Count(s, "\v")+strings.Count(s, "\t")),
		lineEnds:   make([]int, 0, lines),
	}
	a.out.Grow(len(s))

	start := 0
	for i := range len(s) {
		switch s[i] {
		case '\t', '\v':
			a.cells = append(a.cells, alignCell{start: start, end: i, width: utf8.RuneCountInString(s[start:i])})
			start = i + 1
		case '\n':
			// The last cell of a line is kept even when empty.
			a.cells = append(a.cells, alignCell{start: start, end: i})
			a.lineEnds = append(a.lineEnds, len(a.cells))
			start = i + 1
		}
	}

	// text/tabwriter's Flush adds the trailing cell only when it is non-empty.
	if start < len(s) {
		a.cells = append(a.cells, alignCell{start: start, end: len(s)})
	}
	a.lineEnds = append(a.lineEnds, len(a.cells))

	return a
}

func (a *cellAligner) line(i int) []alignCell {
	start := 0
	if i > 0 {
		start = a.lineEnds[i-1]
	}

	return a.cells[start:a.lineEnds[i]]
}

// format is text/tabwriter's (*Writer).format: it splits lines [line0,
// line1) into blocks of consecutive lines that have a terminated cell in the
// current column, sizes the column to its widest cell, and recurses into the
// next column.
func (a *cellAligner) format(line0, line1 int) {
	column := len(a.widths)

	for this := line0; this < line1; this++ {
		if column >= len(a.line(this))-1 {
			continue
		}

		a.writeLines(line0, this)
		line0 = this

		width := 0
		for ; this < line1; this++ {
			line := a.line(this)
			if column >= len(line)-1 {
				break
			}

			width = max(width, line[column].width)
		}

		a.widths = append(a.widths, width)
		a.format(line0, this)
		a.widths = a.widths[:len(a.widths)-1]
		line0 = this
	}

	a.writeLines(line0, line1)
}

func (a *cellAligner) writeLines(line0, line1 int) {
	for i := line0; i < line1; i++ {
		for j, c := range a.line(i) {
			text := a.src[c.start:c.end]
			if j >= len(a.widths) {
				a.out.WriteString(text)

				continue
			}

			if a.alignRight {
				a.writePadding(a.widths[j] - c.width)
				a.out.WriteString(text)
			} else {
				a.out.WriteString(text)
				a.writePadding(a.widths[j] - c.width)
			}
		}

		if i+1 < len(a.lineEnds) {
			a.out.WriteByte('\n')
		}
	}
}

const alignSpaces = "                                                                "

func (a *cellAligner) writePadding(n int) {
	for n > len(alignSpaces) {
		a.out.WriteString(alignSpaces)
		n -= len(alignSpaces)
	}

	a.out.WriteString(alignSpaces[:n])
}
