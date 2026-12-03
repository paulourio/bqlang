package bqconfig

import (
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// keyPos is a 1-based line and column.
type keyPos struct{ line, col int }

// unsetEntryKey is the keyPositions key of an unset entry's string.
func unsetEntryKey(entry string) string { return "unset\x00" + entry }

// keyPositions maps the dotted path of each key and table in a TOML document
// to its first occurrence, and each string of the top-level unset array to
// its own position (unsetEntryKey). BurntSushi/toml records these positions
// but does not export them. The document must already parse; the scanner
// follows strings, arrays and inline tables only far enough to skip them.
func keyPositions(src string) map[string]keyPos {
	s := newKeyScanner(src)
	s.document()

	return s.out
}

func newKeyScanner(src string) *keyScanner {
	s := &keyScanner{src: src, out: map[string]keyPos{}, arrayCounts: map[string]int{}}
	for i := range len(src) {
		if src[i] == '\n' {
			s.lineStarts = append(s.lineStarts, i+1)
		}
	}

	return s
}

type keyScanner struct {
	src         string
	i           int
	lineStarts  []int // offsets of the lines after the first
	out         map[string]keyPos
	arrayCounts map[string]int
}

func (s *keyScanner) pos(i int) keyPos {
	line := sort.SearchInts(s.lineStarts, i+1) // lines that start at or before i
	start := 0
	if line > 0 {
		start = s.lineStarts[line-1]
	}

	return keyPos{line: line + 1, col: i - start + 1}
}

func (s *keyScanner) record(path []string, at int) {
	for n := 1; n <= len(path); n++ {
		k := strings.Join(path[:n], ".")
		if _, ok := s.out[k]; !ok {
			s.out[k] = s.pos(at)
		}
	}
}

func (s *keyScanner) peek() byte {
	if s.i < len(s.src) {
		return s.src[s.i]
	}

	return 0
}

func (s *keyScanner) skipBlank(newlines bool) {
	for s.i < len(s.src) {
		switch ch := s.src[s.i]; {
		case ch == ' ' || ch == '\t' || ch == '\r':
			s.i++
		case ch == '\n' && newlines:
			s.i++
		case ch == '#':
			for s.i < len(s.src) && s.src[s.i] != '\n' {
				s.i++
			}
		default:
			return
		}
	}
}

func (s *keyScanner) document() {
	var (
		table       []string
		arrayTable  []string
		arrayPrefix string
	)

	for {
		s.skipBlank(true)

		if s.i >= len(s.src) {
			return
		}

		if s.src[s.i] == '[' {
			table, arrayTable, arrayPrefix = s.scanTableHeader(arrayTable, arrayPrefix)

			continue
		}

		at := s.i
		relKey := s.key()
		path := append(append([]string(nil), table...), relKey...)
		s.record(path, at)

		valPath := s.recordIndexedKey(arrayPrefix, arrayTable, table, relKey, at, path)

		s.skipBlank(false)

		if s.peek() == '=' {
			s.i++
		}

		s.value(valPath)
		s.skipToNewline()
	}
}

func (s *keyScanner) scanTableHeader(arrayTable []string, arrayPrefix string) (table, nextArrayTable []string, nextArrayPrefix string) {
	at := s.i
	s.i++

	isArray := false
	if s.peek() == '[' {
		isArray = true
		s.i++
	}

	s.skipBlank(false)
	table = s.key()
	s.record(table, at)

	switch {
	case isArray && len(table) > 0:
		joined := strings.Join(table, ".")
		idx := s.arrayCounts[joined]
		s.arrayCounts[joined] = idx + 1
		nextArrayPrefix = fmt.Sprintf("%s[%d]", joined, idx)
		nextArrayTable = slices.Clone(table)
		s.out[nextArrayPrefix] = s.pos(at)
	case !isArray && arrayPrefix != "" && len(table) > len(arrayTable) && slices.Equal(table[:len(arrayTable)], arrayTable):
		nextArrayTable = arrayTable
		nextArrayPrefix = arrayPrefix
		s.record(append([]string{arrayPrefix}, table[len(arrayTable):]...), at)
	}

	s.skipToNewline()

	return table, nextArrayTable, nextArrayPrefix
}

func (s *keyScanner) recordIndexedKey(
	arrayPrefix string,
	arrayTable, table, relKey []string,
	at int,
	fallback []string,
) []string {
	if arrayPrefix == "" || len(table) < len(arrayTable) || !slices.Equal(table[:len(arrayTable)], arrayTable) {
		return fallback
	}

	indexed := append([]string{arrayPrefix}, table[len(arrayTable):]...)
	indexed = append(indexed, relKey...)
	s.record(indexed, at)

	return indexed
}

func (s *keyScanner) skipToNewline() {
	for s.i < len(s.src) && s.src[s.i] != '\n' {
		s.i++
	}
}

// key reads a dotted key and stops before "=", "]" or the end of the line.
func (s *keyScanner) key() []string {
	var segs []string

	for {
		s.skipBlank(false)

		switch s.peek() {
		case '"', '\'':
			text := s.str()
			segs = append(segs, text)
		default:
			start := s.i
			for s.i < len(s.src) && isBareKeyChar(s.src[s.i]) {
				s.i++
			}

			if s.i == start {
				return segs
			}

			segs = append(segs, s.src[start:s.i])
		}

		s.skipBlank(false)

		if s.peek() != '.' {
			return segs
		}

		s.i++
	}
}

func isBareKeyChar(ch byte) bool {
	return ch == '_' || ch == '-' || ('0' <= ch && ch <= '9') || ('a' <= ch && ch <= 'z') || ('A' <= ch && ch <= 'Z')
}

// value skips one value. The strings of the top-level unset array are
// recorded.
func (s *keyScanner) value(path []string) {
	s.skipBlank(false)

	switch s.peek() {
	case '"', '\'':
		s.str()
	case '[':
		s.i++
		s.array(path)
	case '{':
		s.i++
		s.inlineTable(path)
	default:
		for s.i < len(s.src) && !strings.ContainsRune(",]}#\n", rune(s.src[s.i])) {
			s.i++
		}
	}
}

func (s *keyScanner) array(path []string) {
	unset := len(path) == 1 && path[0] == "unset"

	for {
		s.skipBlank(true)

		switch s.peek() {
		case ']', 0:
			s.i++

			return
		case ',':
			s.i++
		case '"', '\'':
			at := s.i
			if text := s.str(); unset {
				if _, ok := s.out[unsetEntryKey(text)]; !ok {
					s.out[unsetEntryKey(text)] = s.pos(at)
				}
			}
		default:
			s.value(nil)
		}
	}
}

func (s *keyScanner) inlineTable(path []string) {
	for {
		s.skipBlank(true)

		switch s.peek() {
		case '}', 0:
			s.i++

			return
		case ',':
			s.i++
		default:
			at := s.i
			sub := append(append([]string(nil), path...), s.key()...)
			s.record(sub, at)
			s.skipBlank(false)

			if s.peek() == '=' {
				s.i++
			}

			s.value(sub)
		}
	}
}

// str reads a basic, literal or multi-line TOML string and returns its
// decoded text so key lookups match BurntSushi/toml's unescaped keys.
func (s *keyScanner) str() string {
	q := s.src[s.i]
	delim := string(q)
	multiline := false

	if strings.HasPrefix(s.src[s.i:], strings.Repeat(delim, 3)) {
		delim = strings.Repeat(delim, 3)
		multiline = true
	}

	s.i += len(delim)
	start := s.i

	for s.i < len(s.src) {
		if q == '"' && s.src[s.i] == '\\' {
			if s.i+1 < len(s.src) {
				s.i += 2
			} else {
				s.i++
			}

			continue
		}

		if strings.HasPrefix(s.src[s.i:], delim) {
			end := s.i
			s.i += len(delim)

			// A multi-line string may end with up to two extra quotes that
			// belong to the string content right before the closing triple quote.
			if multiline {
				extra := 0
				for extra < 2 && s.peek() == q {
					s.i++
					extra++
				}

				end += extra
			}

			return decodeTOMLString(s.src[start:end], q == '"', multiline)
		}

		s.i++
	}

	return decodeTOMLString(s.src[start:], q == '"', multiline)
}

func decodeTOMLString(raw string, basic, multiline bool) string {
	if multiline {
		raw = strings.TrimPrefix(raw, "\r\n")
		raw = strings.TrimPrefix(raw, "\n")
	}

	if !basic || !strings.ContainsRune(raw, '\\') {
		return raw
	}

	var b strings.Builder
	b.Grow(len(raw))

	for i := 0; i < len(raw); i++ {
		if raw[i] != '\\' || i+1 >= len(raw) {
			b.WriteByte(raw[i])

			continue
		}

		i = writeTOMLEscape(&b, raw, i+1, multiline)
	}

	return b.String()
}

func writeTOMLEscape(b *strings.Builder, raw string, i int, multiline bool) int {
	switch raw[i] {
	case 'b':
		b.WriteByte('\b')
	case 't':
		b.WriteByte('\t')
	case 'n':
		b.WriteByte('\n')
	case 'f':
		b.WriteByte('\f')
	case 'r':
		b.WriteByte('\r')
	case 'e':
		b.WriteByte('\x1b')
	case '"', '\\':
		b.WriteByte(raw[i])
	case 'x', 'u', 'U':
		return writeTOMLHexEscape(b, raw, i)
	case ' ', '\t', '\r', '\n':
		if multiline {
			if next, ok := skipLineEndingBackslash(raw, i); ok {
				return next - 1
			}
		}

		b.WriteByte('\\')
		b.WriteByte(raw[i])
	default:
		b.WriteByte('\\')
		b.WriteByte(raw[i])
	}

	return i
}

func writeTOMLHexEscape(b *strings.Builder, raw string, i int) int {
	digits := 4
	switch raw[i] {
	case 'x':
		digits = 2
	case 'U':
		digits = 8
	}

	if r, n, ok := parseHexEscape(raw[i+1:], digits); ok {
		b.WriteRune(r)

		return i + n
	}

	b.WriteByte('\\')
	b.WriteByte(raw[i])

	return i
}

func parseHexEscape(s string, digits int) (rune, int, bool) {
	if len(s) < digits {
		return 0, 0, false
	}

	v, err := strconv.ParseUint(s[:digits], 16, 32)
	if err != nil || v > utf8.MaxRune {
		return 0, 0, false
	}

	r := rune(v)
	if !utf8.ValidRune(r) {
		return 0, 0, false
	}

	return r, digits, true
}

func skipLineEndingBackslash(raw string, i int) (int, bool) {
	j := i
	for j < len(raw) && (raw[j] == ' ' || raw[j] == '\t') {
		j++
	}

	if j >= len(raw) || (raw[j] != '\n' && raw[j] != '\r') {
		return 0, false
	}

	for j < len(raw) && (raw[j] == ' ' || raw[j] == '\t' || raw[j] == '\r' || raw[j] == '\n') {
		j++
	}

	return j, true
}
