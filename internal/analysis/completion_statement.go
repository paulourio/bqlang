package analysis

import (
	"slices"
	"strings"

	"github.com/paulourio/bqlang/internal/syntax"
)

// Statement keyword completion offers the statements that may start at a
// statement start, and the next keywords of a statement head such as
// CREATE OR REPLACE TEMP. The heads follow BigQuery's syntax pages for each
// statement: which object kinds accept OR REPLACE, TEMP, IF NOT EXISTS or
// IF EXISTS. GoogleSQL rejects OR REPLACE together with IF NOT EXISTS, so no
// head has both.

// statementStarters are offered at a statement start, in this order.
var statementStarters = []string{
	"SELECT", "WITH", "FROM",
	"INSERT INTO", "UPDATE", "DELETE FROM", "MERGE INTO", "TRUNCATE TABLE",
	"CREATE", "CREATE OR REPLACE", "CREATE TEMP TABLE", "CREATE TEMP FUNCTION",
	"CREATE TABLE", "CREATE VIEW", "CREATE FUNCTION", "CREATE PROCEDURE",
	"ALTER TABLE", "ALTER VIEW", "ALTER SCHEMA", "DROP TABLE", "DROP VIEW", "UNDROP SCHEMA",
	"DECLARE", "SET", "BEGIN", "BEGIN TRANSACTION", "COMMIT TRANSACTION", "ROLLBACK TRANSACTION",
	"IF", "CASE", "LOOP", "WHILE", "FOR", "REPEAT", "CALL", "EXECUTE IMMEDIATE",
	"RAISE", "RETURN", "ASSERT", "EXPORT DATA", "LOAD DATA", "GRANT", "REVOKE",
}

// statementKind is an object kind of CREATE, DROP or ALTER and the
// modifiers its statement accepts.
type statementKind struct {
	kind                     string
	orReplace, temp, ifCheck bool
}

// createKinds follows the CREATE statement pages of BigQuery's DDL
// reference; ifCheck is IF NOT EXISTS.
var createKinds = []statementKind{
	{kind: "TABLE", orReplace: true, temp: true, ifCheck: true},
	{kind: "EXTERNAL TABLE", orReplace: true, ifCheck: true},
	{kind: "SNAPSHOT TABLE", ifCheck: true},
	{kind: "VIEW", orReplace: true, ifCheck: true},
	{kind: "MATERIALIZED VIEW", orReplace: true, ifCheck: true},
	{kind: "FUNCTION", orReplace: true, temp: true, ifCheck: true},
	{kind: "AGGREGATE FUNCTION", orReplace: true, temp: true, ifCheck: true},
	{kind: "TABLE FUNCTION", orReplace: true, temp: true, ifCheck: true},
	{kind: "PROCEDURE", orReplace: true, ifCheck: true},
	{kind: "SCHEMA", ifCheck: true},
	{kind: "EXTERNAL SCHEMA", ifCheck: true},
	{kind: "MODEL", orReplace: true, ifCheck: true},
	{kind: "ROW ACCESS POLICY", orReplace: true, ifCheck: true},
	{kind: "SEARCH INDEX", ifCheck: true},
	{kind: "VECTOR INDEX", orReplace: true, ifCheck: true},
	{kind: "PROPERTY GRAPH", orReplace: true, ifCheck: true},
	{kind: "DATA_POLICY", orReplace: true, ifCheck: true},
	{kind: "CONNECTION", ifCheck: true},
	{kind: "CAPACITY"},
	{kind: "RESERVATION"},
	{kind: "ASSIGNMENT"},
}

// dropKinds follows the DROP statement pages; ifCheck is IF EXISTS.
var dropKinds = []statementKind{
	{kind: "TABLE", ifCheck: true},
	{kind: "EXTERNAL TABLE", ifCheck: true},
	{kind: "SNAPSHOT TABLE", ifCheck: true},
	{kind: "VIEW", ifCheck: true},
	{kind: "MATERIALIZED VIEW", ifCheck: true},
	{kind: "FUNCTION", ifCheck: true},
	{kind: "TABLE FUNCTION", ifCheck: true},
	{kind: "PROCEDURE", ifCheck: true},
	{kind: "SCHEMA", ifCheck: true},
	{kind: "EXTERNAL SCHEMA", ifCheck: true},
	{kind: "MODEL", ifCheck: true},
	{kind: "ROW ACCESS POLICY", ifCheck: true},
	{kind: "ALL ROW ACCESS POLICIES"},
	{kind: "SEARCH INDEX", ifCheck: true},
	{kind: "VECTOR INDEX", ifCheck: true},
	{kind: "PROPERTY GRAPH", ifCheck: true},
	{kind: "DATA_POLICY", ifCheck: true},
	{kind: "CONNECTION", ifCheck: true},
	{kind: "CAPACITY", ifCheck: true},
	{kind: "RESERVATION", ifCheck: true},
	{kind: "ASSIGNMENT", ifCheck: true},
}

// alterKinds follows the ALTER statement pages; ifCheck is IF EXISTS.
var alterKinds = []statementKind{
	{kind: "TABLE", ifCheck: true},
	{kind: "VIEW", ifCheck: true},
	{kind: "MATERIALIZED VIEW", ifCheck: true},
	{kind: "SCHEMA", ifCheck: true},
	{kind: "MODEL", ifCheck: true},
	{kind: "SEARCH INDEX", ifCheck: true},
	{kind: "VECTOR INDEX", ifCheck: true},
	{kind: "DATA_POLICY", ifCheck: true},
	{kind: "CONNECTION", ifCheck: true},
	{kind: "ORGANIZATION"},
	{kind: "PROJECT"},
	{kind: "BI_CAPACITY"},
	{kind: "CAPACITY"},
	{kind: "RESERVATION"},
}

// otherHeads are the remaining statement heads that span several words.
// A head that may stop early, as INSERT [INTO] may, is listed both ways.
var otherHeads = [][]string{
	{"INSERT"},
	{"INSERT", "INTO"},
	{"DELETE"},
	{"DELETE", "FROM"},
	{"MERGE"},
	{"MERGE", "INTO"},
	{"TRUNCATE", "TABLE"},
	{"BEGIN"},
	{"BEGIN", "TRANSACTION"},
	{"COMMIT"},
	{"COMMIT", "TRANSACTION"},
	{"ROLLBACK"},
	{"ROLLBACK", "TRANSACTION"},
	{"EXECUTE", "IMMEDIATE"},
	{"EXPORT", "DATA"},
	{"LOAD", "DATA"},
	{"UNDROP", "SCHEMA"},
	{"UNDROP", "SCHEMA", "IF NOT EXISTS"},
}

// statementHeads lists every head as a sequence of units, each unit a
// keyword phrase offered as one completion item.
var statementHeads = buildStatementHeads()

func buildStatementHeads() [][]string {
	heads := append([][]string(nil), otherHeads...)

	for _, k := range createKinds {
		heads = append(heads, createHeads(k)...)
	}

	for _, verb := range []struct {
		name  string
		kinds []statementKind
	}{{"DROP", dropKinds}, {"ALTER", alterKinds}} {
		for _, k := range verb.kinds {
			heads = append(heads, []string{verb.name, k.kind})
			if k.ifCheck {
				heads = append(heads, []string{verb.name, k.kind, "IF EXISTS"})
			}
		}
	}

	return heads
}

// createHeads returns the CREATE heads of one kind: with and without OR
// REPLACE, TEMP or TEMPORARY, and IF NOT EXISTS, as the kind accepts them.
func createHeads(k statementKind) [][]string {
	orReplaces := []bool{false}
	if k.orReplace {
		orReplaces = append(orReplaces, true)
	}

	temps := []string{""}
	if k.temp {
		temps = append(temps, "TEMP", "TEMPORARY")
	}

	var heads [][]string

	for _, orReplace := range orReplaces {
		for _, temp := range temps {
			head := []string{"CREATE"}
			if orReplace {
				head = append(head, "OR REPLACE")
			}

			if temp != "" {
				head = append(head, temp)
			}

			head = append(head, k.kind)
			heads = append(heads, head)

			if k.ifCheck && !orReplace {
				heads = append(heads, append(slices.Clone(head), "IF NOT EXISTS"))
			}
		}
	}

	return heads
}

// nextHeadKeywords returns the keyword phrases that may follow words in a
// statement head, and whether words already form a whole head, after which
// a name may follow as well. A phrase that words leave half typed, as OR
// in CREATE OR, is completed to its end.
func nextHeadKeywords(words []string) (next []string, whole bool) {
	seen := make(map[string]bool)

	for _, head := range statementHeads {
		var flat []string

		unitEnd := make([]int, 0, len(head)) // index in flat after each unit
		for _, unit := range head {
			flat = append(flat, strings.Fields(unit)...)
			unitEnd = append(unitEnd, len(flat))
		}

		if len(words) > len(flat) || !equalWords(flat[:len(words)], words) {
			continue
		}

		if len(words) == len(flat) {
			whole = true

			continue
		}

		var phrase string
		for _, end := range unitEnd {
			if end > len(words) {
				phrase = strings.Join(flat[len(words):end], " ")

				break
			}
		}

		if !seen[phrase] {
			seen[phrase] = true
			next = append(next, phrase)
		}
	}

	slices.SortStableFunc(next, func(a, b string) int { return headPhraseRank(a) - headPhraseRank(b) })

	return next, whole
}

// headPhraseRank orders the next phrases: modifiers first, then object
// kinds in table order, and the IF [NOT] EXISTS check last.
func headPhraseRank(phrase string) int {
	switch phrase {
	case "OR REPLACE", "OR", "REPLACE":
		return 0
	case "TEMP", "TEMPORARY":
		return 1
	case "IF NOT EXISTS", "IF EXISTS":
		return 3
	default:
		return 2
	}
}

func equalWords(a, b []string) bool {
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}

	return true
}

// statementCursorPlaceholder stands for the word being typed, so the
// statement splitter's lookahead sees a word after a bare BEGIN, as it would
// once the user types one.
const statementCursorPlaceholder = "bqpls_cursor"

// completeStatementKeywords returns statement keyword items for the cursor
// at localOff in stmtSQL. exclusive reports that only these items fit, at a
// statement start or inside a statement head; otherwise the items join the
// usual completions, as after a whole head such as CREATE TABLE, where a
// name may follow. ok is false when the cursor is not in a statement head.
func completeStatementKeywords(stmtSQL string, localOff int) (items []CompletionItem, exclusive, ok bool) {
	if localOff < 0 || localOff > len(stmtSQL) {
		return nil, false, false
	}

	start := localOff
	for start > 0 && isIdentChar(stmtSQL[start-1]) {
		start--
	}

	if start > 0 && (stmtSQL[start-1] == '.' || stmtSQL[start-1] == '`') {
		return nil, false, false
	}

	end := localOff
	for end < len(stmtSQL) && isIdentChar(stmtSQL[end]) {
		end++
	}

	spliced := stmtSQL[:start] + statementCursorPlaceholder + stmtSQL[end:]

	words, ok := syntax.StatementHead(spliced, nil, start)
	if !ok {
		return nil, false, false
	}

	if len(words) == 0 {
		starters := statementStarters
		// A word after BEGIN starts its block, unless it is TRANSACTION.
		if prev := strings.Fields(stmtSQL[:start]); len(prev) > 0 && strings.EqualFold(prev[len(prev)-1], "BEGIN") {
			starters = append([]string{"TRANSACTION"}, starters...)
		}

		return keywordItems(starters, "Statement"), true, true
	}

	next, whole := nextHeadKeywords(words)
	if len(next) == 0 {
		return nil, false, false
	}

	return keywordItems(next, "Statement keyword"), !whole, true
}

func keywordItems(phrases []string, detail string) []CompletionItem {
	items := make([]CompletionItem, 0, len(phrases))
	for i, p := range phrases {
		items = append(items, CompletionItem{
			Label:    p,
			Kind:     CompletionKindKeyword,
			Detail:   detail,
			SortText: "0_" + string(rune('A'+i/26)) + string(rune('a'+i%26)),
		})
	}

	return items
}
