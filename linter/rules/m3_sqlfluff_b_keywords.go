package rules

import (
	"strings"

	"github.com/paulourio/bqlang/internal/foldkey"
)

// m3bReservedKeywords lists the GoogleSQL reserved keywords (plus the
// conditionally reserved QUALIFY, MATCH_RECOGNIZE, and GRAPH_TABLE). Reserved
// keywords can only appear as identifiers when backtick-quoted.
var m3bReservedKeywords = m3bWordSet(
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
)

// m3bNonReservedKeywords lists GoogleSQL non-reserved keywords and literal
// type prefixes that parse as identifiers when unquoted but read as keywords.
var m3bNonReservedKeywords = m3bWordSet(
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
)

// m3bNiladicFunctions lists identifiers that GoogleSQL parses as function
// calls when unquoted, so backticks around them change semantics.
var m3bNiladicFunctions = m3bWordSet(
	"CURRENT_DATE", "CURRENT_DATETIME", "CURRENT_TIME", "CURRENT_TIMESTAMP",
	"CURRENT_USER", "SESSION_USER",
)

// m3bPseudoColumns lists BigQuery pseudo-columns whose quoting is kept as
// written.
var m3bPseudoColumns = m3bWordSet(
	"_PARTITIONTIME", "_PARTITIONDATE", "_TABLE_SUFFIX", "_FILE_NAME",
	"_CHANGE_TYPE", "_CHANGE_TIMESTAMP", "_CHANGE_SEQUENCE_NUMBER",
)

func m3bWordSet(words ...string) map[string]struct{} {
	out := make(map[string]struct{}, len(words))
	for _, w := range words {
		out[w] = struct{}{}
	}

	return out
}

func m3bInSet(set map[string]struct{}, word string) bool {
	_, ok := foldkey.Upper(set, word)

	return ok
}

// m3bIsKeyword reports whether word is a reserved or non-reserved GoogleSQL
// keyword (case-insensitive).
func m3bIsKeyword(word string) bool {
	return m3bInSet(m3bReservedKeywords, word) || m3bInSet(m3bNonReservedKeywords, word)
}

// m3bIsSimpleIdentifier reports whether s is a valid unquoted GoogleSQL
// identifier shape: [A-Za-z_][A-Za-z0-9_]*.
func m3bIsSimpleIdentifier(s string) bool {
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

// m3bQuoteIdentIfNeeded renders name as an identifier, backtick-quoting it
// when it is not a simple identifier or is a keyword.
func m3bQuoteIdentIfNeeded(name string) string {
	if m3bIsSimpleIdentifier(name) && !m3bIsKeyword(name) && !m3bInSet(m3bNiladicFunctions, name) {
		return name
	}

	return "`" + strings.ReplaceAll(name, "`", "\\`") + "`"
}
