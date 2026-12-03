package analysis

import (
	"slices"
	"strings"

	"github.com/paulourio/bqlang/internal/syntax"
)

type sqlInsertEdit struct {
	origPos int
	length  int
}

// repairSQLForAST repairs common incomplete-SQL patterns (dangling dots,
// dangling trailing commas/clauses, and unclosed parentheses/brackets) so
// GoogleSQL's parser can produce a partial AST for Completion, Definition,
// and Hover without corrupting original byte spans.
func repairSQLForAST(stmtSQL string) (repaired string, edits []sqlInsertEdit, changed bool) {
	tokens := syntax.Scan(stmtSQL)
	nonTrivia := collectNonTriviaTokens(tokens)
	if len(nonTrivia) == 0 {
		return stmtSQL, nil, false
	}

	var inserts []sqlRepairInsert
	for i, t := range nonTrivia {
		if isDanglingDotForRepair(stmtSQL, nonTrivia, i, t) {
			inserts = append(inserts, sqlRepairInsert{
				origPos: t.End,
				text:    phantomCursorIdent,
			})
		} else if ins, ok := danglingClauseRepairAt(stmtSQL, nonTrivia, i, t); ok {
			inserts = append(inserts, ins)
		}
	}

	if len(inserts) == 0 {
		closed := closeOpenDelimiters(stmtSQL)

		return closed, nil, closed != stmtSQL
	}

	edits = make([]sqlInsertEdit, 0, len(inserts))
	totalAdd := 0
	for _, ins := range inserts {
		edits = append(edits, sqlInsertEdit{origPos: ins.origPos, length: len(ins.text)})
		totalAdd += len(ins.text)
	}

	var b strings.Builder
	b.Grow(len(stmtSQL) + totalAdd)

	cursor := 0
	for _, ins := range inserts {
		b.WriteString(stmtSQL[cursor:ins.origPos])
		b.WriteString(ins.text)
		cursor = ins.origPos
	}
	b.WriteString(stmtSQL[cursor:])

	closed := closeOpenDelimiters(b.String())

	return closed, edits, true
}

type sqlRepairInsert struct {
	origPos int
	text    string
}

func collectNonTriviaTokens(tokens []syntax.Token) []syntax.Token {
	nonTrivia := make([]syntax.Token, 0, len(tokens))
	for _, t := range tokens {
		if !t.IsTrivia() {
			nonTrivia = append(nonTrivia, t)
		}
	}

	return nonTrivia
}

func isDanglingDotForRepair(src string, nonTrivia []syntax.Token, i int, t syntax.Token) bool {
	if t.Kind != syntax.TokenPunct || t.Text(src) != "." || i == 0 {
		return false
	}

	if !isIdentOrBacktick(nonTrivia[i-1]) {
		return false
	}

	if i+1 >= len(nonTrivia) {
		return true
	}

	next := nonTrivia[i+1]
	if next.Kind == syntax.TokenOperator && next.Text(src) == "*" {
		return false
	}

	if !isIdentOrBacktick(next) {
		return true
	}

	if next.Start > t.End && next.Kind == syntax.TokenIdent {
		_, isKW := sqlKeywordSet[strings.ToUpper(next.Text(src))]

		return isKW
	}

	return false
}

// danglingClauseRepairAt detects a trailing comma before a clause keyword/EOF
// or an incomplete trailing clause keyword (SELECT, FROM, JOIN, WHERE, ON,
// HAVING, QUALIFY, AND, OR, GROUP BY, ORDER BY, PARTITION BY) right before
// EOF, `;`, or `)`, inserting a placeholder identifier so the surrounding
// statement can still parse cleanly.
func danglingClauseRepairAt(
	src string,
	nonTrivia []syntax.Token,
	i int,
	t syntax.Token,
) (sqlRepairInsert, bool) {
	atEnd := i+1 >= len(nonTrivia) || isClauseTerminator(src, nonTrivia[i+1])
	if t.Kind == syntax.TokenPunct && t.Text(src) == "," {
		if atEnd || (i+1 < len(nonTrivia) && isPostCommaClauseKeyword(src, nonTrivia[i+1])) {
			return sqlRepairInsert{origPos: t.End, text: " " + phantomCursorIdent}, true
		}

		return sqlRepairInsert{}, false
	}

	if !atEnd || t.Kind != syntax.TokenIdent {
		return sqlRepairInsert{}, false
	}

	upper := strings.ToUpper(t.Text(src))
	switch upper {
	case "WHERE":
		if i > 0 && isClauseBeforeWhere(src, nonTrivia[i-1]) {
			return sqlRepairInsert{}, false
		}

		return sqlRepairInsert{origPos: t.End, text: " " + phantomCursorIdent}, true
	case "SELECT", "FROM", "JOIN", "ON", "HAVING", "QUALIFY", "AND", "OR", "WHEN", "THEN", "ELSE", "SET":
		return sqlRepairInsert{origPos: t.End, text: " " + phantomCursorIdent}, true
	case "BY":
		if i > 0 && nonTrivia[i-1].Kind == syntax.TokenIdent {
			prev := strings.ToUpper(nonTrivia[i-1].Text(src))
			if prev == "GROUP" || prev == "ORDER" || prev == "PARTITION" {
				return sqlRepairInsert{origPos: t.End, text: " " + phantomCursorIdent}, true
			}
		}
	default:
	}

	return sqlRepairInsert{}, false
}

func isClauseBeforeWhere(src string, tok syntax.Token) bool {
	if tok.Kind != syntax.TokenIdent {
		return false
	}

	switch strings.ToUpper(tok.Text(src)) {
	case "RETURNING", "SELECT", "FROM", "JOIN", "WHERE", "HAVING", "QUALIFY", "SET", "VALUES", "INTO":
		return true
	default:
		return false
	}
}

func isClauseTerminator(src string, tok syntax.Token) bool {
	if tok.Kind != syntax.TokenPunct {
		return false
	}
	txt := tok.Text(src)

	return txt == ";" || txt == ")"
}

func isPostCommaClauseKeyword(src string, tok syntax.Token) bool {
	if tok.Kind != syntax.TokenIdent {
		return false
	}

	switch strings.ToUpper(tok.Text(src)) {
	case "FROM", "WHERE", "GROUP", "HAVING", "ORDER", "LIMIT", "WINDOW", "QUALIFY", "UNION", "INTERSECT", "EXCEPT":
		return true
	default:
		return false
	}
}

func closeOpenDelimiters(sql string) string {
	toks := syntax.Scan(sql)
	var stack []byte
	for _, t := range toks {
		if t.Kind != syntax.TokenPunct || t.End-t.Start != 1 {
			continue
		}

		switch sql[t.Start] {
		case '(':
			stack = append(stack, ')')
		case '[':
			stack = append(stack, ']')
		case ')', ']':
			if len(stack) > 0 && stack[len(stack)-1] == sql[t.Start] {
				stack = stack[:len(stack)-1]
			}
		default:
		}
	}

	if len(stack) == 0 {
		return sql
	}

	var b strings.Builder
	b.Grow(len(sql) + len(stack))
	b.WriteString(sql)
	for _, ch := range slices.Backward(stack) {
		b.WriteByte(ch)
	}

	return b.String()
}

func mapOrigToRepaired(localOff int, edits []sqlInsertEdit) int {
	repairedOff := localOff
	for _, ed := range edits {
		if ed.origPos <= localOff {
			repairedOff += ed.length
		}
	}

	return repairedOff
}

func makeRepairedSpanUnmapper(origLen int, edits []sqlInsertEdit) func(s, e int) (int, int, bool) {
	totalInserted := 0
	for _, ed := range edits {
		totalInserted += ed.length
	}
	baseLimit := origLen + totalInserted

	return func(repS, repE int) (int, int, bool) {
		if repS < 0 || repS >= repE || repE > baseLimit {
			return 0, 0, false
		}

		origS, origE := repS, repE
		cumShift := 0
		for _, ed := range edits {
			edStart := ed.origPos + cumShift
			edEnd := edStart + ed.length
			cumShift += ed.length

			if repS < edEnd && edStart < repE {
				return 0, 0, false
			}

			if edEnd <= repS {
				origS -= ed.length
				origE -= ed.length
			}
		}

		if origS < 0 || origS >= origE || origE > origLen {
			return 0, 0, false
		}

		return origS, origE, true
	}
}
