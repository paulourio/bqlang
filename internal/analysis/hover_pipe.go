package analysis

import (
	"fmt"
	"strings"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/internal/syntax"
)

// A pipe query is valid when cut after any operator, and a FROM clause is a
// valid query on its own, so the rows at a pipe operator or a FROM keyword
// are the output of analyzing that prefix. The resolved tree cannot give
// them: the scans between pipe operators carry no parse range, and DROP and
// RENAME change visible names without a scan.

// queryPrefixAt returns the query text whose output is the row shape at
// the hovered pipe operator or FROM keyword, with a label for the card.
// The text keeps the WITH entries it may reference: a query's own WITH
// clause, or the statement's WITH entries that end before a nested query,
// since BigQuery allows WITH only on the outermost query.
func queryPrefixAt(root googlesql.ASTNode, sql string, off int) (prefix, label string, s int, ok bool) {
	if op, os, oe, found := pipeOperatorAt(root, sql, off); found {
		q, err := op.Parent()
		if err != nil || isNilNode(q) {
			return "", "", 0, false
		}

		qs, qe, has := astNodeByteRange(q)
		if !has || qs > os {
			return "", "", 0, false
		}

		// A parenthesized query, such as a CTE body, spans its "(" and
		// ")", and the prefix leaves the ")" out.
		if wrapsInParens(sql, qs, qe) {
			qs++
		}

		return withEntriesBefore(q, sql, qs) + sql[qs:oe], pipeOperatorLabel(sql[os:oe]), os, true
	}

	if from, fs, fe, found := fromKeywordAt(root, sql, off); found {
		return withEntriesBefore(from, sql, fs) + sql[fs:fe], "FROM", fs, true
	}

	// A SELECT that pipe operators follow: its scan has no parse range of
	// its own, so only its text, analyzed alone, gives its rows.
	if sel, ss, se, found := selectAtKeyword(root, sql, off); found && followedByPipes(sel) {
		return withEntriesBefore(sel, sql, ss) + sql[ss:se], "SELECT", ss, true
	}

	return "", "", 0, false
}

// followedByPipes reports whether sel is the query expression of a query
// with pipe operators.
func followedByPipes(sel *googlesql.ASTSelect) bool {
	parent, err := sel.Parent()
	if err != nil || isNilNode(parent) {
		return false
	}

	if _, ok := parent.(*googlesql.ASTQuery); !ok {
		return false
	}

	for i := range astNumChildren(parent) {
		if strings.HasPrefix(fmt.Sprintf("%T", astChild(parent, i)), "*googlesql.ASTPipe") {
			return true
		}
	}

	return false
}

// wrapsInParens reports whether sql[s:e] is "(...)" with the first "("
// closed by the last ")". Quoted text and comments are skipped.
func wrapsInParens(sql string, s, e int) bool {
	if e-s < 2 || sql[s] != '(' || sql[e-1] != ')' {
		return false
	}

	depth := 0
	for i := s; i < e; i++ {
		next, ok := skipNonCode(sql, i, e)
		if !ok {
			return false
		}

		if next != i {
			i = next

			continue
		}

		switch sql[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return i == e-1
			}
		}
	}

	return false
}

// skipNonCode returns the index of the last byte of the string literal or
// comment that starts at i, or i when none does. It reports false for a
// block comment left open before e.
func skipNonCode(sql string, i, e int) (int, bool) {
	switch c := sql[i]; {
	case c == '\'' || c == '"' || c == '`':
		for j := i + 1; j < e; j++ {
			switch sql[j] {
			case '\\':
				j++
			case c:
				return j, true
			}
		}

		return e, true
	case c == '#' || (c == '-' && i+1 < e && sql[i+1] == '-'):
		if nl := strings.IndexByte(sql[i:e], '\n'); nl >= 0 {
			return i + nl, true
		}

		return e, true
	case c == '/' && i+1 < e && sql[i+1] == '*':
		end := strings.Index(sql[i+2:e], "*/")

		return i + 2 + end + 1, end >= 0
	default:
		return i, true
	}
}

// pipeOperatorAt returns the pipe operator whose "|>" or first keyword
// covers off.
func pipeOperatorAt(root googlesql.ASTNode, sql string, off int) (googlesql.ASTNode, int, int, bool) {
	var (
		found      googlesql.ASTNode
		start, end int
	)

	walkASTNodes(root, func(n googlesql.ASTNode) bool {
		if found != nil {
			return false
		}

		s, e, ok := astNodeByteRange(n)
		if !ok {
			return true
		}

		if off < s || off >= e {
			return false // a node not covering off holds no operator that does
		}

		if !strings.HasPrefix(fmt.Sprintf("%T", n), "*googlesql.ASTPipe") || !strings.HasPrefix(sql[s:e], "|>") {
			return true
		}

		if off < s+pipeOperatorHeadLen(sql[s:e]) {
			found, start, end = n, s, e
		}

		return true
	})

	return found, start, end, found != nil
}

// pipeOperatorHeadLen is the length of "|>" and the operator's first word.
func pipeOperatorHeadLen(text string) int {
	i := len("|>")
	for i < len(text) && (text[i] == ' ' || text[i] == '\t' || text[i] == '\n' || text[i] == '\r') {
		i++
	}

	for i < len(text) && isIdentByte(text[i]) {
		i++
	}

	return i
}

func isIdentByte(c byte) bool {
	return c == '_' || ('a' <= c && c <= 'z') || ('A' <= c && c <= 'Z') || ('0' <= c && c <= '9')
}

// pipeOperatorLabel names an operator by its keywords: "|> WHERE",
// "|> ORDER BY", "|> LEFT OUTER JOIN".
func pipeOperatorLabel(text string) string {
	words := strings.Fields(strings.ToUpper(strings.TrimPrefix(text, "|>")))
	if len(words) == 0 {
		return "|>"
	}

	label := words[:1]

	switch {
	case (words[0] == "ORDER" || words[0] == "GROUP") && len(words) > 1 && words[1] == "BY":
		label = words[:2]
	case isJoinKindWord(words[0]):
		for i := 1; i < len(words) && isJoinKindWord(words[i-1]) && words[i-1] != "JOIN"; i++ {
			label = words[:i+1]
		}
	}

	return "|> " + strings.Join(label, " ")
}

func isJoinKindWord(w string) bool {
	switch w {
	case "LEFT", "RIGHT", "FULL", "INNER", "CROSS", "NATURAL", "OUTER", "JOIN":
		return true
	default:
		return false
	}
}

// fromKeywordAt returns the FROM clause whose FROM keyword covers off.
func fromKeywordAt(root googlesql.ASTNode, sql string, off int) (*googlesql.ASTFromClause, int, int, bool) {
	var (
		found      *googlesql.ASTFromClause
		start, end int
	)

	walkASTNodes(root, func(n googlesql.ASTNode) bool {
		if found != nil {
			return false
		}

		if s, e, has := astNodeByteRange(n); has && (off < s || off >= e) {
			return false
		}

		from, ok := n.(*googlesql.ASTFromClause)
		if !ok {
			return true
		}

		s, e, has := astNodeByteRange(from)
		if has && s <= off && off < s+len("FROM") && s+len("FROM") <= len(sql) && strings.EqualFold(sql[s:s+len("FROM")], "FROM") {
			found, start, end = from, s, e
		}

		return true
	})

	return found, start, end, found != nil
}

// withEntriesBefore returns "WITH <entries> " for the WITH clauses of the
// queries enclosing n, keeping the entries that end before pos, or "" when
// there are none. A query whose own text from pos includes its WITH clause
// needs nothing more.
func withEntriesBefore(n googlesql.ASTNode, sql string, pos int) string {
	var (
		entries   []string
		recursive bool
	)

	cur := n
	for range 64 {
		parent, err := cur.Parent()
		if err != nil || isNilNode(parent) {
			break
		}

		cur = parent

		if q, ok := parent.(*googlesql.ASTQuery); ok {
			kept, rec := withEntriesOf(q, sql, pos)
			entries = append(kept, entries...)
			recursive = recursive || rec
		}
	}

	if len(entries) == 0 {
		return ""
	}

	head := "WITH "
	if recursive {
		head = "WITH RECURSIVE "
	}

	return head + strings.Join(entries, ", ") + " "
}

// withEntriesOf returns the text of the entries of q's WITH clause that end
// before pos, and whether the clause is recursive. A clause at or after pos
// is part of the prefix already.
func withEntriesOf(q *googlesql.ASTQuery, sql string, pos int) ([]string, bool) {
	with, err := q.WithClause()
	if err != nil || isNilNode(with) {
		return nil, false
	}

	if ws, _, has := astNodeByteRange(with); has && ws >= pos {
		return nil, false
	}

	recursive, err := with.Recursive()
	if err != nil {
		recursive = false
	}

	var kept []string
	for i := range astNumChildren(with) {
		if es, ee, has := astNodeByteRange(astChild(with, i)); has && ee <= pos {
			kept = append(kept, sql[es:ee])
		}
	}

	return kept, recursive && len(kept) > 0
}

// hoverQueryPrefixWASM shows the row shape at a pipe operator or FROM
// keyword, from an analysis of the query prefix there. It returns nil when
// the cursor is elsewhere or the prefix does not analyze on its own, as a
// correlated subquery does not.
func (e *Engine) hoverQueryPrefixWASM(snap *DocumentSnapshot, st *AnalyzedStatement, localOff int) *Hover {
	if isNilNode(st.ASTStmt) {
		return nil
	}

	prefix, label, s, ok := queryPrefixAt(st.ASTStmt, st.SQL, localOff)
	if !ok {
		return nil
	}

	cols := e.analyzePipePrefixColumnsWASM(snap, prefix)
	if len(cols) == 0 {
		return nil
	}

	fields := make([]selectHoverField, len(cols))
	for i, c := range cols {
		fields[i] = selectHoverField(c)
	}

	noun := "columns"
	if len(fields) == 1 {
		noun = "column"
	}

	var b strings.Builder
	fmt.Fprintf(&b, "**`%s`** → %d %s per row\n", label, len(fields), noun)
	writeSelectFields(&b, fields)

	head := len(label)
	if label != "FROM" {
		head = pipeOperatorHeadLen(st.SQL[s:])
	}

	return makeHoverAtLocalSpan(snap, st, b.String(), s, s+head)
}

// isQueryPrefixHoverToken reports whether a hover on tok may show a query
// prefix's rows: tok is "|>", FROM, SELECT, or the word right after "|>". It saves
// the AST walk, one WASM call per node, on every other token.
func isQueryPrefixHoverToken(text string, tok syntax.Token) bool {
	word := tok.Text(text)
	if word == "|>" || strings.EqualFold(word, "FROM") || strings.EqualFold(word, "SELECT") {
		return true
	}

	return strings.HasSuffix(strings.TrimRight(text[:tok.Start], " \t\r\n"), "|>")
}
