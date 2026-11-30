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
	return alignCells(s, flags, indentCodec{})
}

// alignTabwriterIndent is alignTabwriter on encoded text (see indent.go): it
// reads each indent marker as the spaces it stands for, and writes the
// padding that opens each line as one marker. Expanding its result gives
// alignTabwriter of the expanded input.
func alignTabwriterIndent(s string, flags uint, codec indentCodec) string {
	return alignCells(s, flags, codec)
}

func alignCells(s string, flags uint, codec indentCodec) string {
	if !strings.ContainsAny(s, "\t\v") {
		return strings.Trim(s, "\n")
	}

	// A form feed flushes column blocks and an Escape byte (0xff) starts a
	// literal section in text/tabwriter; leave those rare inputs to it.
	if strings.IndexByte(s, '\f') >= 0 || strings.IndexByte(s, tabwriter.Escape) >= 0 {
		if codec.head != "" {
			s = codec.expand(s)
		}

		return alignWithTabwriter(s, flags)
	}

	a := newCellAligner(s, flags&tabwriter.AlignRight != 0, codec)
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
	// encoded marks encoded text, read and written with codec: cell widths
	// read markers as spaces, and the padding that opens a line is counted
	// in lead until the line's first other character, then written as one
	// marker. The zero codec marks plain text.
	codec   indentCodec
	encoded bool
	// leading is true while the current line holds nothing but padding.
	leading bool
	lead    int
}

func newCellAligner(s string, alignRight bool, codec indentCodec) *cellAligner {
	lines := strings.Count(s, "\n") + 1
	a := &cellAligner{
		src:        s,
		alignRight: alignRight,
		cells:      make([]alignCell, 0, lines+strings.Count(s, "\v")+strings.Count(s, "\t")),
		lineEnds:   make([]int, 0, lines),
		codec:      codec,
		encoded:    codec.head != "",
		leading:    true,
	}
	a.out.Grow(len(s))

	// markers is the width the current cell's markers add to its rune
	// count: each stands for its spaces, not for its bytes. Their bytes are
	// none of '\t', '\v' or '\n'.
	start, markers := 0, 0
	for i := range len(s) {
		switch s[i] {
		case '\t', '\v':
			width := utf8.RuneCountInString(s[start:i]) + markers
			a.cells = append(a.cells, alignCell{start: start, end: i, width: width})
			start, markers = i+1, 0
		case '\n':
			// The last cell of a line is kept even when empty.
			a.cells = append(a.cells, alignCell{start: start, end: i})
			a.lineEnds = append(a.lineEnds, len(a.cells))
			start, markers = i+1, 0
		case sentinelLead:
			if n, ok := codec.markerAt(s, i); ok {
				markers += n - codec.markerLen()
			}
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
			padded := j < len(a.widths)
			if padded && a.alignRight {
				a.writePadding(a.widths[j] - c.width)
			}

			if text := a.src[c.start:c.end]; a.encoded && a.leading {
				a.writeLeadingText(text)
			} else {
				a.out.WriteString(text)
			}

			if padded && !a.alignRight {
				a.writePadding(a.widths[j] - c.width)
			}
		}

		a.endLine()

		if i+1 < len(a.lineEnds) {
			a.out.WriteByte('\n')
		}
	}
}

// writeLeadingText writes text to a line that holds nothing but padding so
// far, adding the spaces and markers that open it to that padding.
func (a *cellAligner) writeLeadingText(text string) {
	text = a.takeLead(text)
	if text == "" {
		return
	}

	a.codec.writeSpaces(&a.out, a.lead)
	a.leading = false
	a.lead = 0
	a.out.WriteString(text)
}

// takeLead adds the spaces and markers that open text to a.lead and returns
// the rest of text.
func (a *cellAligner) takeLead(text string) string {
	for text != "" {
		if text[0] == ' ' {
			a.lead++
			text = text[1:]

			continue
		}

		if text[0] != a.codec.head[0] {
			break
		}

		n, ok := a.codec.markerAt(text, 0)
		if !ok {
			break
		}

		a.lead += n
		text = text[a.codec.markerLen():]
	}

	return text
}

// endLine writes the padding of a line that holds nothing else, so that the
// line keeps its width and stays nonempty, as it would with spaces.
// Plain text never counts lead, which stays 0.
func (a *cellAligner) endLine() {
	if a.lead > 0 {
		a.codec.writeSpaces(&a.out, a.lead)
		a.lead = 0
	}

	a.leading = true
}

func (a *cellAligner) writePadding(n int) {
	if a.encoded && a.leading {
		a.lead += n

		return
	}

	writeSpaces(&a.out, n)
}
