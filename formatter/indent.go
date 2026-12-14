package formatter

import (
	"strings"
)

// Nested printers keep their leading padding as a count, not as spaces.
//
// Every nesting level aligns its subtree's text and prefixes each line with
// a cell that the parent pads, so a line at depth k is padded once per
// ancestor. Held as spaces, that padding is copied again by each level above
// it: the output grows with the square of the depth and the bytes copied
// with its cube. An indent marker stands for a run of spaces in a fixed
// number of bytes, so each level copies its subtree's lines and not their
// padding. The aligner merges the spaces and markers that open a line into
// one marker (alignTabwriterIndent); Format expands the markers once, at the
// end.
//
// Text that holds markers is encoded text. It flows only from a nested
// printer's unnest family through print into the parent's buffers. Every
// width the formatter measures on encoded text reads a marker as the spaces
// it stands for (indentCodec.width, newCellAligner), and
// printer.String expands it, so code that inspects a printer's text sees
// spaces.

const (
	// indentMarkerTag follows the sentinel prefix in a marker; the prefix
	// followed by "1" to "7" and "9" names the other sentinels.
	indentMarkerTag = "8"
	// indentMarkerDigits is the length of a marker's hexadecimal count.
	indentMarkerDigits = 4
	// indentMarkerMax is the largest count one marker holds; a longer run
	// is written as several markers.
	indentMarkerMax = 1<<(4*indentMarkerDigits) - 1
	// indentMarkerEnd closes a marker. It is neither alphanumeric nor a
	// space, so a scan for the word before a token stops at it.
	indentMarkerEnd = '\x1f'
)

// indentCodec writes and reads indent markers: the sentinel prefix, the tag,
// a fixed-width hexadecimal count and indentMarkerEnd.
type indentCodec struct {
	// head is the sentinel prefix followed by indentMarkerTag.
	head string
	// minRun is the shortest run of spaces written as a marker; shorter
	// runs stay spaces, which take fewer bytes.
	minRun int
}

func newIndentCodec(prefix string, minRun int) indentCodec {
	return indentCodec{head: prefix + indentMarkerTag, minRun: minRun}
}

// mayHold reports whether s may hold a marker, which starts with the
// sentinel prefix's first byte; a zero indentCodec holds none.
func (c indentCodec) mayHold(s string) bool {
	return c.head != "" && strings.IndexByte(s, sentinelLead) >= 0
}

func (c indentCodec) markerLen() int {
	return len(c.head) + indentMarkerDigits + 1
}

// defaultIndentMinRun returns the shortest run worth a marker: one longer
// than the marker itself.
func defaultIndentMinRun(prefix string) int {
	return newIndentCodec(prefix, 0).markerLen() + 1
}

// writeSpaces writes n columns of padding to b, as markers when n reaches
// minRun.
func (c indentCodec) writeSpaces(b *strings.Builder, n int) {
	if c.head == "" || n < c.minRun || n <= 0 {
		writeSpaces(b, n)

		return
	}

	var digits [indentMarkerDigits]byte

	for n > 0 {
		run := min(n, indentMarkerMax)
		n -= run

		b.WriteString(c.head)

		for i := indentMarkerDigits - 1; i >= 0; i-- {
			digits[i] = "0123456789abcdef"[run&0xf]
			run >>= 4
		}

		b.Write(digits[:])
		b.WriteByte(indentMarkerEnd)
	}
}

// markerAt returns the count of the marker that starts at s[i:].
func (c indentCodec) markerAt(s string, i int) (int, bool) {
	end := i + c.markerLen()
	if c.head == "" || end > len(s) || s[end-1] != indentMarkerEnd || s[i:i+len(c.head)] != c.head {
		return 0, false
	}

	n := 0

	for j := i + len(c.head); j < end-1; j++ {
		h := s[j]

		var v byte

		switch {
		case '0' <= h && h <= '9':
			v = h - '0'
		case 'a' <= h && h <= 'f':
			v = h - 'a' + 10
		default:
			return 0, false
		}

		n = n<<4 | int(v)
	}

	return n, true
}

// next returns the offset of the first marker in s[from:] and its count, or
// -1 when there is none.
func (c indentCodec) next(s string, from int) (int, int) {
	for from < len(s) {
		i := strings.Index(s[from:], c.head)
		if i < 0 {
			return -1, 0
		}

		i += from
		if n, ok := c.markerAt(s, i); ok {
			return i, n
		}

		from = i + 1
	}

	return -1, 0
}

// width returns the length of s in bytes, reading each marker as the spaces
// it stands for.
func (c indentCodec) width(s string) int {
	if !c.mayHold(s) {
		return len(s)
	}

	w := len(s)

	for i, n := c.next(s, 0); i >= 0; i, n = c.next(s, i+c.markerLen()) {
		w += n - c.markerLen()
	}

	return w
}

// endsWithMarker reports whether s ends with a marker, so that its last
// character is a space.
func (c indentCodec) endsWithMarker(s string) bool {
	if len(s) < c.markerLen() || s[len(s)-1] != indentMarkerEnd {
		return false
	}

	_, ok := c.markerAt(s, len(s)-c.markerLen())

	return ok
}

// consumeLead splits the spaces and markers that open text from the rest of
// text, returning the total leading width and the remaining suffix.
func (c indentCodec) consumeLead(text string) (int, string) {
	lead := 0

	for text != "" {
		if text[0] == ' ' {
			lead++
			text = text[1:]

			continue
		}

		if c.head == "" || text[0] != c.head[0] {
			break
		}

		n, ok := c.markerAt(text, 0)
		if !ok {
			break
		}

		lead += n
		text = text[c.markerLen():]
	}

	return lead, text
}

// indentLines prepends spaces to every non-empty line in s, merging them with
// any leading spaces or markers already on each line so each line keeps one
// leading run of padding. Whitespace-only lines become empty.
func (c indentCodec) indentLines(s string, spaces int) string {
	if spaces <= 0 || s == "" {
		return s
	}

	perLine := spaces
	if c.head != "" && c.markerLen() < perLine {
		perLine = c.markerLen()
	}

	var b strings.Builder

	b.Grow(len(s) + (strings.Count(s, "\n")+1)*perLine)

	for first := true; ; first = false {
		if !first {
			b.WriteByte('\n')
		}

		line, rest, hasNL := strings.Cut(s, "\n")

		lead, trimmed := c.consumeLead(line)
		if trimmed != "" {
			c.writeSpaces(&b, spaces+lead)
			b.WriteString(trimmed)
		}

		if !hasNL {
			break
		}

		s = rest
	}

	return b.String()
}

// expand replaces every marker in s with the spaces it stands for. It
// returns s itself when s holds no marker.
func (c indentCodec) expand(s string) string {
	if !c.mayHold(s) {
		return s
	}

	i, n := c.next(s, 0)
	if i < 0 {
		return s
	}

	var b strings.Builder

	width := c.width(s)
	checkOutputSize(0, width)
	b.Grow(width)

	start := 0
	for ; i >= 0; i, n = c.next(s, start) {
		b.WriteString(s[start:i])
		writeSpaces(&b, n)
		start = i + c.markerLen()
	}

	b.WriteString(s[start:])

	return b.String()
}

const spaces64 = "                                                                "

func writeSpaces(b *strings.Builder, n int) {
	checkOutputSize(b.Len(), n)
	for n > len(spaces64) {
		b.WriteString(spaces64)
		n -= len(spaces64)
	}

	if n > 0 {
		b.WriteString(spaces64[:n])
	}
}
