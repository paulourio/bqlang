package analysis

import (
	"fmt"
	"strings"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/internal/sqlir"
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
func queryPrefixAt(flat *sqlir.FlatAST, sql string, off int) (prefix, label string, s int, ok bool) {
	if flat == nil || len(flat.Nodes) == 0 {
		return "", "", 0, false
	}

	if op, os, oe, found := pipeOperatorAtFlat(flat, sql, off); found {
		q := flat.Nodes[op].Parent
		if q == sqlir.InvalidNode {
			return "", "", 0, false
		}

		qs, qe, has := flat.NodeSpan(q)
		if !has || qs > os {
			return "", "", 0, false
		}

		// A parenthesized query, such as a CTE body, spans its "(" and
		// ")", and the prefix leaves the ")" out.
		if wrapsInParens(sql, qs, qe) {
			qs++
		}

		return withEntriesBeforeFlat(flat, q, sql, qs) + sql[qs:oe], pipeOperatorLabel(sql[os:oe]), os, true
	}

	if from, fs, fe, found := fromKeywordAtFlat(flat, sql, off); found {
		return withEntriesBeforeFlat(flat, from, sql, fs) + sql[fs:fe], "FROM", fs, true
	}

	// A SELECT that pipe operators follow: its scan has no parse range of
	// its own, so only its text, analyzed alone, gives its rows.
	if sel, ss, se, found := selectAtKeywordFlat(flat, sql, off); found && followedByPipesFlat(flat, sel) {
		return withEntriesBeforeFlat(flat, sel, sql, ss) + sql[ss:se], "SELECT", ss, true
	}

	return "", "", 0, false
}

// followedByPipesFlat reports whether sel is the query expression of a query
// with pipe operators.
func followedByPipesFlat(flat *sqlir.FlatAST, sel uint32) bool {
	parent := flat.Nodes[sel].Parent
	if parent == sqlir.InvalidNode || flat.Kind(parent) != googlesql.ASTNodeKindAstQuery {
		return false
	}

	for c := flat.Nodes[parent].FirstChild; c != sqlir.InvalidNode; c = flat.Nodes[c].NextSibling {
		if sqlir.IsPipeOperatorKind(flat.Kind(c)) {
			return true
		}
	}

	return false
}

// wrapsInParens reports whether sql[s:e] is "(...)" with the first "("
// closed by the last ")". Quoted text, comments, and Jinja blocks are
// tokenized by syntax.Scan so triple-quoted strings, raw strings, and
// comments do not confuse bracket matching.
func wrapsInParens(sql string, s, e int) bool {
	if e-s < 2 || sql[s] != '(' || sql[e-1] != ')' {
		return false
	}

	sub := sql[s:e]
	depth := 0
	for _, tok := range syntax.Scan(sub) {
		if tok.Mode != syntax.ModeSQL || tok.Kind != syntax.TokenPunct {
			continue
		}

		switch tok.Text(sub) {
		case "(":
			depth++
		case ")":
			depth--
			if depth == 0 {
				return int(tok.Start) == len(sub)-1
			}
		}
	}

	return false
}

// pipeOperatorAtFlat returns the pipe operator whose "|>" or first keyword
// covers off.
func pipeOperatorAtFlat(flat *sqlir.FlatAST, sql string, off int) (uint32, int, int, bool) {
	for i := uint32(0); int(i) < len(flat.Nodes); {
		n := flat.Nodes[i]
		if n.Start < n.End {
			s, e := int(n.Start), int(n.End)
			if off < s || off >= e {
				i = n.SubtreeEnd
				continue
			}

			if sqlir.IsPipeOperatorKind(googlesql.ASTNodeKind(n.Kind)) &&
				e <= len(sql) && strings.HasPrefix(sql[s:e], "|>") &&
				off < s+pipeOperatorHeadLen(sql[s:e]) {
				return i, s, e, true
			}
		}
		i++
	}

	return sqlir.InvalidNode, 0, 0, false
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

// fromKeywordAtFlat returns the FROM clause whose FROM keyword covers off.
func fromKeywordAtFlat(flat *sqlir.FlatAST, sql string, off int) (uint32, int, int, bool) {
	if !flat.HasKind(googlesql.ASTNodeKindAstFromClause) {
		return sqlir.InvalidNode, 0, 0, false
	}

	for i := uint32(0); int(i) < len(flat.Nodes); {
		n := flat.Nodes[i]
		if n.Start < n.End {
			s, e := int(n.Start), int(n.End)
			if off < s || off >= e {
				i = n.SubtreeEnd
				continue
			}

			if googlesql.ASTNodeKind(n.Kind) == googlesql.ASTNodeKindAstFromClause &&
				s <= off && off < s+len("FROM") && s+len("FROM") <= len(sql) &&
				strings.EqualFold(sql[s:s+len("FROM")], "FROM") {
				return i, s, e, true
			}
		}
		i++
	}

	return sqlir.InvalidNode, 0, 0, false
}

// selectAtKeywordFlat returns the ASTSelect node whose SELECT keyword covers off.
func selectAtKeywordFlat(flat *sqlir.FlatAST, sql string, off int) (uint32, int, int, bool) {
	if flat == nil || !flat.HasKind(googlesql.ASTNodeKindAstSelect) {
		return sqlir.InvalidNode, 0, 0, false
	}

	for i := uint32(0); int(i) < len(flat.Nodes); {
		n := flat.Nodes[i]
		if n.Start < n.End {
			s, e := int(n.Start), int(n.End)
			if off < s || off >= e {
				i = n.SubtreeEnd
				continue
			}

			if googlesql.ASTNodeKind(n.Kind) == googlesql.ASTNodeKindAstSelect &&
				s <= off && off < s+len("SELECT") && s+len("SELECT") <= len(sql) &&
				strings.EqualFold(sql[s:s+len("SELECT")], "SELECT") {
				return i, s, e, true
			}
		}
		i++
	}

	return sqlir.InvalidNode, 0, 0, false
}

// withEntriesBeforeFlat returns "WITH <entries> " for the WITH clauses of the
// queries enclosing nodeID, keeping the entries that end before pos, or "" when
// there are none.
func withEntriesBeforeFlat(flat *sqlir.FlatAST, nodeID uint32, sql string, pos int) string {
	var (
		entries   []string
		recursive bool
	)

	cur := nodeID
	for range 64 {
		parent := flat.Nodes[cur].Parent
		if parent == sqlir.InvalidNode {
			break
		}

		cur = parent

		if flat.Kind(parent) == googlesql.ASTNodeKindAstQuery {
			kept, rec := withEntriesOfFlat(flat, parent, sql, pos)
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

// withEntriesOfFlat returns the text of the entries of qID's WITH clause that end
// before pos, and whether the clause is recursive.
func withEntriesOfFlat(flat *sqlir.FlatAST, qID uint32, sql string, pos int) ([]string, bool) {
	with := flat.ChildByKind(qID, googlesql.ASTNodeKindAstWithClause)
	if with == sqlir.InvalidNode {
		return nil, false
	}

	if ws, _, has := flat.NodeSpan(with); has && ws >= pos {
		return nil, false
	}

	recursive := flat.Nodes[with].Flags&sqlir.FlagRecursive != 0

	var kept []string
	for c := flat.Nodes[with].FirstChild; c != sqlir.InvalidNode; c = flat.Nodes[c].NextSibling {
		if es, ee, has := flat.NodeSpan(c); has && ee <= pos {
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
	if st.FlatAST == nil {
		return nil
	}

	prefix, label, s, ok := queryPrefixAt(st.FlatAST, st.SQL, localOff)
	if !ok {
		return nil
	}

	cols := e.analyzePipePrefixColumnsWASM(snap, prefix)
	if len(cols) == 0 {
		return nil
	}

	fields := make([]selectHoverField, len(cols))
	for i, c := range cols {
		fields[i] = selectHoverField{name: c.name, typ: c.typ}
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
// prefix's rows: tok is "|>", FROM, SELECT, or the word right after "|>".
func isQueryPrefixHoverToken(text string, tok syntax.Token) bool {
	word := tok.Text(text)
	if word == "|>" || strings.EqualFold(word, "FROM") || strings.EqualFold(word, "SELECT") {
		return true
	}

	return strings.HasSuffix(strings.TrimRight(text[:tok.Start], " \t\r\n"), "|>")
}
