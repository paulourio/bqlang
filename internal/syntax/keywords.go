package syntax

import (
	"math"
	"strings"
)

const (
	asciiWordPackedLen = 8
	asciiCaseBit       = 'a' - 'A'
	asciiCaseBits      = 0x2020202020202020
	asciiHighBits      = 0x8080808080808080
)

// asciiWordEntry stores one uppercase ASCII word without Go pointers so
// []asciiWordEntry lives in a noscan span and adds zero work to GC root scans.
type asciiWordEntry struct {
	packed  uint64
	blobOff uint16
	n       uint8
}

type asciiBucketSpan struct {
	off uint16
	n   uint16
}

// asciiWordSet is a pointer-minimal case-insensitive lookup table for fixed
// uppercase ASCII word lists. All bucket and entry arrays are pointer-free
// value slices (noscan spans), backed by a single concatenated string blob.
type asciiWordSet struct {
	blob    string
	maxLen  int
	spans   [][32]asciiBucketSpan
	entries []asciiWordEntry
}

func buildASCIIWordSet(words []string) asciiWordSet {
	maxLen := 0
	totalBytes := 0
	for _, w := range words {
		if len(w) > maxLen {
			maxLen = len(w)
		}

		totalBytes += len(w)
	}

	spans := make([][32]asciiBucketSpan, maxLen+1)
	for _, w := range words {
		if w == "" {
			continue
		}

		spans[len(w)][w[0]&31].n++
	}

	var cur uint16
	for l := range spans {
		for b := range spans[l] {
			spans[l][b].off = cur
			cur += spans[l][b].n
		}
	}

	cursors := make([][32]uint16, maxLen+1)
	for l := range spans {
		for b := range spans[l] {
			cursors[l][b] = spans[l][b].off
		}
	}

	entries := make([]asciiWordEntry, int(cur))
	var blob strings.Builder
	blob.Grow(totalBytes)

	for _, w := range words {
		if w == "" {
			continue
		}

		blobOff := checkedUint16(blob.Len())
		blob.WriteString(w)

		var packed uint64
		if len(w) <= asciiWordPackedLen && isASCIILetters(w) {
			packed = packASCIIWord(w)
		}

		l := len(w)
		b := w[0] & 31
		pos := cursors[l][b]
		cursors[l][b] = pos + 1

		entries[pos] = asciiWordEntry{
			packed:  packed,
			blobOff: blobOff,
			n:       checkedUint8(l),
		}
	}

	return asciiWordSet{
		blob:    blob.String(),
		maxLen:  maxLen,
		spans:   spans,
		entries: entries,
	}
}

func (s *asciiWordSet) Has(key string) bool {
	_, ok := s.Lookup(key)

	return ok
}

func (s *asciiWordSet) Lookup(key string) (string, bool) {
	n := len(key)
	if n == 0 || n > s.maxLen {
		return "", false
	}

	if n > asciiWordPackedLen {
		return s.lookupLong(key)
	}

	var packed uint64
	for i := n - 1; i >= 0; i-- {
		packed = packed<<8 | uint64(key[i])
	}

	if packed&asciiHighBits != 0 {
		return "", false
	}

	sp := s.spans[n][key[0]&31]
	if sp.n == 0 {
		return "", false
	}

	packed |= asciiCaseBits >> (8 * (asciiWordPackedLen - n))
	for _, e := range s.entries[sp.off : sp.off+sp.n] {
		word := s.blob[e.blobOff : e.blobOff+uint16(e.n)]
		if e.packed == packed || (e.packed == 0 && equalUpperASCII(key, word)) {
			return word, true
		}
	}

	return "", false
}

func (s *asciiWordSet) lookupLong(key string) (string, bool) {
	if key[0] >= 0x80 {
		return "", false
	}

	sp := s.spans[len(key)][key[0]&31]
	if sp.n == 0 {
		return "", false
	}

	for _, e := range s.entries[sp.off : sp.off+sp.n] {
		word := s.blob[e.blobOff : e.blobOff+uint16(e.n)]
		if equalUpperASCII(key, word) {
			return word, true
		}
	}

	return "", false
}

func packASCIIWord(word string) uint64 {
	var packed uint64
	for i := range len(word) {
		packed |= uint64(word[i]|asciiCaseBit) << (8 * i)
	}

	return packed
}

func isASCIILetters(s string) bool {
	for i := range len(s) {
		if c := s[i] | asciiCaseBit; c < 'a' || c > 'z' {
			return false
		}
	}

	return true
}

func equalUpperASCII(key, upper string) bool {
	if len(key) != len(upper) {
		return false
	}

	for i := range len(key) {
		c := key[i]
		if 'a' <= c && c <= 'z' {
			c -= asciiCaseBit
		}

		if c != upper[i] {
			return false
		}
	}

	return true
}

func checkedUint16(v int) uint16 {
	if v < 0 || v > math.MaxUint16 {
		panic("syntax: asciiWordSet uint16 overflow")
	}

	return uint16(v)
}

func checkedUint8(v int) uint8 {
	if v < 0 || v > math.MaxUint8 {
		panic("syntax: asciiWordSet uint8 overflow")
	}

	return uint8(v)
}

// reservedKeywordSet lists GoogleSQL reserved keywords (plus conditionally
// reserved QUALIFY, MATCH_RECOGNIZE, and GRAPH_TABLE). Reserved keywords can
// only appear as identifiers when backtick-quoted.
var reservedKeywordSet = buildASCIIWordSet([]string{
	"ALL", "AND", "ANY", "ARRAY", "AS", "ASC", "ASSERT_ROWS_MODIFIED", "AT",
	"BETWEEN", "BY", "CASE", "CAST", "COLLATE", "CONTAINS", "CREATE", "CROSS",
	"CUBE", "CURRENT", "DEFAULT", "DEFINE", "DESC", "DISTINCT", "ELSE", "END",
	"ENUM", "ESCAPE", "EXCEPT", "EXCLUDE", "EXISTS", "EXTRACT", "FALSE",
	"FETCH", "FOLLOWING", "FOR", "FROM", "FULL", "GRAPH_TABLE", "GROUP",
	"GROUPING", "GROUPS", "HASH", "HAVING", "IF", "IGNORE", "IN", "INNER",
	"INTERSECT", "INTERVAL", "INTO", "IS", "JOIN", "LATERAL", "LEFT", "LIKE",
	"LIMIT", "LOOKUP", "MATCH_RECOGNIZE", "MERGE", "NATURAL", "NEW", "NO",
	"NOT", "NULL", "NULLS", "OF", "ON", "OR", "ORDER", "OUTER", "OVER",
	"PARTITION", "PRECEDING", "PROTO", "QUALIFY", "RANGE", "RECURSIVE",
	"RESPECT", "RIGHT", "ROLLUP", "ROWS", "SELECT", "SET", "SOME", "STRUCT",
	"TABLESAMPLE", "THEN", "TO", "TREAT", "TRUE", "UNBOUNDED", "UNION",
	"UNNEST", "USING", "WHEN", "WHERE", "WINDOW", "WITH", "WITHIN",
})

// nonReservedKeywordSet lists GoogleSQL non-reserved keywords and literal type
// prefixes that parse as identifiers when unquoted but read as keywords.
var nonReservedKeywordSet = buildASCIIWordSet([]string{
	"ABORT", "ACCESS", "ACTION", "ADD", "AGGREGATE", "ALTER", "ANALYZE",
	"ASSERT", "BATCH", "BEGIN", "BIGNUMERIC", "BREAK", "CALL", "CASCADE",
	"CHECK", "CLAMPED", "CLONE", "CLUSTER", "COLUMN", "COLUMNS", "COMMIT",
	"CONNECTION", "CONSTANT", "CONSTRAINT", "CONTINUE", "COPY",
	"CORRESPONDING", "DATA", "DATABASE", "DATE", "DATETIME", "DECIMAL",
	"DECLARE", "DEFINER", "DELETE", "DELETION", "DESCRIBE", "DESCRIPTOR",
	"DETERMINISTIC", "DO", "DROP", "ELSEIF", "ELSIF", "ENFORCED", "ERROR",
	"EXCEPTION", "EXECUTE", "EXPLAIN", "EXPORT", "EXTEND", "EXTERNAL",
	"FILES", "FILTER", "FILL", "FIRST", "FOREIGN", "FORK", "FORMAT",
	"FUNCTION", "GENERATED", "GRANT", "GRAPH", "HIDDEN", "IDENTITY",
	"IMMEDIATE", "IMMUTABLE", "IMPORT", "INCLUDE", "INDEX", "INOUT", "INPUT",
	"INSERT", "INVOKER", "ISOLATION", "ITERATE", "JSON", "KEY", "LANGUAGE",
	"LAST", "LEAVE", "LEVEL", "LOAD", "LOG", "LOOP", "MACRO", "MAP", "MATCH",
	"MATCHED", "MATERIALIZED", "MAX", "MEASURE", "MESSAGE", "MIN", "MODEL",
	"MODULE", "NEXT", "NUMERIC", "OFFSET", "ONLY", "OPTIONS", "OUT",
	"OUTPUT", "OVERWRITE", "PERCENT", "PIVOT", "POLICIES", "POLICY",
	"PREWHERE", "PRIMARY", "PRIVATE", "PRIVILEGE", "PRIVILEGES", "PROCEDURE",
	"PROJECT", "PUBLIC", "QUANTIFIER", "RAISE", "READ", "REFERENCES",
	"REMOTE", "REMOVE", "RENAME", "REPEAT", "REPEATABLE", "REPLACE",
	"REPLACE_FIELDS", "REPLICA", "REPORT", "RESTRICT", "RESTRICTION",
	"RETURN", "RETURNS", "REVOKE", "ROLLBACK", "ROW", "RUN", "SAFE_CAST",
	"SCHEMA", "SEARCH", "SECURITY", "SEQUENCE", "SETS", "SHOW", "SNAPSHOT",
	"SOURCE", "SQL", "STABLE", "START", "STATIC_DESCRIBE", "STORED",
	"STORING", "STRICT", "SYSTEM", "SYSTEM_TIME", "TABLE", "TABLES",
	"TARGET", "TEE", "TEMP", "TEMPORARY", "TIME", "TIMESTAMP", "TOP",
	"TRANSACTION", "TRANSFORM", "TRUNCATE", "TTL", "TYPE", "UNDROP",
	"UNIQUE", "UNKNOWN", "UNPIVOT", "UNTIL", "UPDATE", "VALUE", "VALUES",
	"VECTOR", "VIEW", "VIEWS", "VOLATILE", "WEIGHT", "WHILE", "WRITE",
	"ZONE",
})

// IsReservedKeyword reports whether word is a GoogleSQL reserved keyword
// (case-insensitive, zero allocations for ASCII inputs).
func IsReservedKeyword(word string) bool {
	return reservedKeywordSet.Has(word)
}

// IsNonReservedKeyword reports whether word is a GoogleSQL non-reserved keyword
// (case-insensitive, zero allocations for ASCII inputs).
func IsNonReservedKeyword(word string) bool {
	return nonReservedKeywordSet.Has(word)
}

// IsKeyword reports whether word is either a reserved or non-reserved GoogleSQL
// keyword (case-insensitive, zero allocations for ASCII inputs).
func IsKeyword(word string) bool {
	return reservedKeywordSet.Has(word) || nonReservedKeywordSet.Has(word)
}

// IsNiladicFunction reports whether word is a GoogleSQL niladic function name
// (case-insensitive, zero allocations for ASCII inputs).
func IsNiladicFunction(word string) bool {
	switch len(word) {
	case 12:
		return equalUpperASCII(word, "CURRENT_DATE") ||
			equalUpperASCII(word, "CURRENT_TIME") ||
			equalUpperASCII(word, "CURRENT_USER") ||
			equalUpperASCII(word, "SESSION_USER")
	case 16:
		return equalUpperASCII(word, "CURRENT_DATETIME")
	case 17:
		return equalUpperASCII(word, "CURRENT_TIMESTAMP")
	default:
		return false
	}
}

// IsPseudoColumn reports whether word is a BigQuery pseudo-column name
// (case-insensitive, zero allocations for ASCII inputs).
func IsPseudoColumn(word string) bool {
	if len(word) < 10 || word[0] != '_' {
		return false
	}

	switch len(word) {
	case 10:
		return equalUpperASCII(word, "_FILE_NAME")
	case 12:
		return equalUpperASCII(word, "_CHANGE_TYPE")
	case 13:
		return equalUpperASCII(word, "_TABLE_SUFFIX")
	case 14:
		return equalUpperASCII(word, "_PARTITIONTIME") ||
			equalUpperASCII(word, "_PARTITIONDATE")
	case 17:
		return equalUpperASCII(word, "_CHANGE_TIMESTAMP")
	case 23:
		return equalUpperASCII(word, "_CHANGE_SEQUENCE_NUMBER")
	default:
		return false
	}
}

// IsSimpleIdent reports whether s is a valid unquoted GoogleSQL identifier
// shape: [A-Za-z_][A-Za-z0-9_]*.
func IsSimpleIdent(s string) bool {
	if s == "" || !isASCIIIdentStart(s[0]) {
		return false
	}

	for i := 1; i < len(s); i++ {
		if !isASCIIIdentCont(s[i]) {
			return false
		}
	}

	return true
}
