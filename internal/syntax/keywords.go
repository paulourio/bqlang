package syntax

import "github.com/paulourio/bqlang/internal/foldkey"

// reservedKeywordSet lists GoogleSQL reserved keywords (plus conditionally
// reserved QUALIFY, MATCH_RECOGNIZE, and GRAPH_TABLE). Reserved keywords can
// only appear as identifiers when backtick-quoted.
var reservedKeywordSet = foldkey.NewUpperSet([]string{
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
var nonReservedKeywordSet = foldkey.NewUpperSet([]string{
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

// niladicFunctionSet lists identifiers that GoogleSQL parses as niladic
// function calls when unquoted, so backticks around them change semantics.
var niladicFunctionSet = foldkey.NewUpperSet([]string{
	"CURRENT_DATE", "CURRENT_DATETIME", "CURRENT_TIME", "CURRENT_TIMESTAMP",
	"CURRENT_USER", "SESSION_USER",
})

// pseudoColumnSet lists BigQuery pseudo-columns whose quoting is preserved.
var pseudoColumnSet = foldkey.NewUpperSet([]string{
	"_PARTITIONTIME", "_PARTITIONDATE", "_TABLE_SUFFIX", "_FILE_NAME",
	"_CHANGE_TYPE", "_CHANGE_TIMESTAMP", "_CHANGE_SEQUENCE_NUMBER",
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
	return niladicFunctionSet.Has(word)
}

// IsPseudoColumn reports whether word is a BigQuery pseudo-column name
// (case-insensitive, zero allocations for ASCII inputs).
func IsPseudoColumn(word string) bool {
	return pseudoColumnSet.Has(word)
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
