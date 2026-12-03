package syntax

import (
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/paulourio/bqlang/internal/foldkey"
)

// reservedIdentKeywords lists GoogleSQL reserved keywords (plus conditionally
// reserved QUALIFY, MATCH_RECOGNIZE, GRAPH_TABLE) and niladic functions that
// must be backtick-quoted when emitted as identifiers.
var reservedIdentKeywords = map[string]struct{}{
	"ALL": {}, "AND": {}, "ANY": {}, "ARRAY": {}, "AS": {}, "ASC": {},
	"ASSERT_ROWS_MODIFIED": {}, "AT": {}, "BETWEEN": {}, "BY": {}, "CASE": {},
	"CAST": {}, "COLLATE": {}, "CONTAINS": {}, "CREATE": {}, "CROSS": {},
	"CUBE": {}, "CURRENT": {}, "CURRENT_DATE": {}, "CURRENT_DATETIME": {},
	"CURRENT_TIME": {}, "CURRENT_TIMESTAMP": {}, "CURRENT_USER": {},
	"DEFAULT": {}, "DEFINE": {}, "DESC": {}, "DISTINCT": {}, "ELSE": {},
	"END": {}, "ENUM": {}, "ESCAPE": {}, "EXCEPT": {}, "EXCLUDE": {},
	"EXISTS": {}, "EXTRACT": {}, "FALSE": {}, "FETCH": {}, "FOLLOWING": {},
	"FOR": {}, "FROM": {}, "FULL": {}, "GRAPH_TABLE": {}, "GROUP": {},
	"GROUPING": {}, "GROUPS": {}, "HASH": {}, "HAVING": {}, "IF": {},
	"IGNORE": {}, "IN": {}, "INNER": {}, "INTERSECT": {}, "INTERVAL": {},
	"INTO": {}, "IS": {}, "JOIN": {}, "LATERAL": {}, "LEFT": {}, "LIKE": {},
	"LIMIT": {}, "LOOKUP": {}, "MATCH_RECOGNIZE": {}, "MERGE": {},
	"NATURAL": {}, "NEW": {}, "NO": {}, "NOT": {}, "NULL": {}, "NULLS": {},
	"OF": {}, "ON": {}, "OR": {}, "ORDER": {}, "OUTER": {}, "OVER": {},
	"PARTITION": {}, "PRECEDING": {}, "PROTO": {}, "QUALIFY": {}, "RANGE": {},
	"RECURSIVE": {}, "RESPECT": {}, "RIGHT": {}, "ROLLUP": {}, "ROWS": {},
	"SELECT": {}, "SESSION_USER": {}, "SET": {}, "SOME": {}, "STRUCT": {},
	"TABLESAMPLE": {}, "THEN": {}, "TO": {}, "TREAT": {}, "TRUE": {},
	"UNBOUNDED": {}, "UNION": {}, "UNNEST": {}, "USING": {}, "WHEN": {},
	"WHERE": {}, "WINDOW": {}, "WITH": {}, "WITHIN": {},
}

// QuoteBacktick encloses ident in backticks, escaping backslashes, backticks,
// line breaks, and ASCII control bytes so UnquoteBacktick round-trips ident
// losslessly.
func QuoteBacktick(ident string) string {
	needsEscape := false
	for i := range len(ident) {
		b := ident[i]
		if b == '\\' || b == '`' || b < 0x20 || b == 0x7f {
			needsEscape = true

			break
		}
	}

	if !needsEscape {
		return "`" + ident + "`"
	}

	const hexDigits = "0123456789abcdef"

	var b strings.Builder
	b.Grow(len(ident) + 4)
	b.WriteByte('`')
	for i := range len(ident) {
		c := ident[i]
		switch c {
		case '\\':
			b.WriteString(`\\`)
		case '`':
			b.WriteString("\\`")
		case '\a':
			b.WriteString(`\a`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		case '\v':
			b.WriteString(`\v`)
		default:
			if c < 0x20 || c == 0x7f {
				b.WriteString(`\x`)
				b.WriteByte(hexDigits[c>>4])
				b.WriteByte(hexDigits[c&0x0f])
			} else {
				b.WriteByte(c)
			}
		}
	}

	b.WriteByte('`')

	return b.String()
}

// QuoteIdentIfNeeded returns ident verbatim when it is a plain unquoted
// GoogleSQL identifier that is neither a reserved keyword nor a niladic
// function; otherwise it returns QuoteBacktick(ident).
func QuoteIdentIfNeeded(ident string) string {
	if isSimpleUnquotedIdent(ident) {
		if _, reserved := foldkey.Upper(reservedIdentKeywords, ident); !reserved {
			return ident
		}
	}

	return QuoteBacktick(ident)
}

func isSimpleUnquotedIdent(s string) bool {
	if s == "" {
		return false
	}

	for i := range len(s) {
		c := s[i]
		switch {
		case c == '_', c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z':
		case c >= '0' && c <= '9' && i > 0:
		default:
			return false
		}
	}

	return true
}

// UnquoteBacktick strips surrounding backticks and decodes GoogleSQL escape
// sequences when raw is a backtick-quoted identifier. If raw is not enclosed
// in backticks, it returns (raw, true).
func UnquoteBacktick(raw string) (string, bool) {
	if len(raw) >= 2 && raw[0] == '`' && raw[len(raw)-1] == '`' {
		return UnescapeGoogleSQL(raw[1 : len(raw)-1])
	}

	return raw, true
}

// UnescapeGoogleSQL decodes GoogleSQL C-escaped string/identifier contents
// matching googlesql::CUnescapeInternal in strings.cc.
func UnescapeGoogleSQL(s string) (string, bool) {
	return unescapeGoogleSQLInternal(s, false)
}

// UnescapeGoogleSQLBytes decodes GoogleSQL C-escaped bytes literal contents
// matching googlesql::CUnescapeInternal(..., /*is_bytes_literal=*/true),
// writing raw bytes for octal and hex escapes and rejecting \u/\U escapes.
func UnescapeGoogleSQLBytes(s string) (string, bool) {
	return unescapeGoogleSQLInternal(s, true)
}

func unescapeGoogleSQLInternal(s string, isBytes bool) (string, bool) {
	if !isBytes && !utf8.ValidString(s) {
		return "", false
	}

	if !strings.ContainsAny(s, "\\\r") {
		return s, true
	}

	var b strings.Builder
	b.Grow(len(s))

	for i := 0; i < len(s); {
		if s[i] != '\\' {
			if s[i] != '\r' {
				b.WriteByte(s[i])
				i++
			} else {
				b.WriteByte('\n')
				i++
				if i < len(s) && s[i] == '\n' {
					i++
				}
			}

			continue
		}

		next, ok := writeUnescapedSeq(&b, s, i, isBytes)
		if !ok {
			return "", false
		}

		i = next
	}

	return b.String(), true
}

func writeUnescapedSeq(b *strings.Builder, s string, backslashIdx int, isBytes bool) (int, bool) {
	if backslashIdx+1 >= len(s) {
		return 0, false
	}

	esc := s[backslashIdx+1]
	if simple, ok := simpleUnescapeByte(esc); ok {
		b.WriteByte(simple)

		return backslashIdx + 2, true
	}

	switch esc {
	case '0', '1', '2', '3':
		return writeByteOrRuneEscape(b, s, backslashIdx+1, backslashIdx+4, 8, isBytes)
	case 'x', 'X':
		return writeByteOrRuneEscape(b, s, backslashIdx+2, backslashIdx+4, 16, isBytes)
	case 'u':
		if isBytes {
			return 0, false
		}

		return writeUnicodeEscape(b, s, backslashIdx, 4)
	case 'U':
		if isBytes {
			return 0, false
		}

		return writeUnicodeEscape(b, s, backslashIdx, 8)
	default:
		return 0, false
	}
}

func writeByteOrRuneEscape(
	b *strings.Builder,
	s string,
	start, end, base int,
	isBytes bool,
) (int, bool) {
	if end > len(s) {
		return 0, false
	}

	val, err := strconv.ParseUint(s[start:end], base, 8)
	if err != nil {
		return 0, false
	}

	if isBytes {
		b.WriteByte(byte(val))
	} else {
		b.WriteRune(rune(val))
	}

	return end, true
}

func simpleUnescapeByte(esc byte) (byte, bool) {
	switch esc {
	case 'a':
		return '\a', true
	case 'b':
		return '\b', true
	case 'f':
		return '\f', true
	case 'n':
		return '\n', true
	case 'r':
		return '\r', true
	case 't':
		return '\t', true
	case 'v':
		return '\v', true
	case '\\':
		return '\\', true
	case '?':
		return '?', true
	case '\'':
		return '\'', true
	case '"':
		return '"', true
	case '`':
		return '`', true
	default:
		return 0, false
	}
}

func writeUnicodeEscape(b *strings.Builder, s string, backslashIdx, hexDigits int) (int, bool) {
	start := backslashIdx + 2
	end := start + hexDigits
	if end > len(s) {
		return 0, false
	}

	cp, err := strconv.ParseUint(s[start:end], 16, 32)
	if err != nil || cp > utf8.MaxRune || (cp >= 0xD800 && cp <= 0xDFFF) {
		return 0, false
	}

	b.WriteRune(rune(cp))

	return end, true
}
