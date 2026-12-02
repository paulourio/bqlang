package analysis

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/sqlir"
	"github.com/paulourio/bqlang/internal/syntax"
)

// Bounds of DocumentTables. Documents and extra refs come from the user, so
// the result is capped; past a cap the result is truncated, not failed.
const (
	// MaxDocumentTableEntries caps DocumentTablesResult.Tables.
	MaxDocumentTableEntries = 256
	// MaxDocumentExtraRefs caps the extra refs one request may name.
	MaxDocumentExtraRefs = 64
)

// ErrTooManyExtraRefs reports a request naming more than MaxDocumentExtraRefs
// extra refs.
var ErrTooManyExtraRefs = errors.New("too many extra table refs")

// TableRole says whether a statement reads or writes a table.
type TableRole string

// Table roles.
const (
	TableRoleRead  TableRole = "read"
	TableRoleWrite TableRole = "write"
)

// DocumentTable is one table a statement reads or writes, with its cached
// metadata, or nil when the catalog cache does not hold it.
type DocumentTable struct {
	Ref  catalog.TableRef
	Role TableRole
	// Statement indexes the statements that Statements returns.
	Statement int
	Meta      *catalog.TableMeta
}

// ExtraTable is a table the caller named outside the document, resolved
// with the document's default project and dataset.
type ExtraTable struct {
	Ref  catalog.TableRef
	Meta *catalog.TableMeta
}

// DocumentTablesResult lists the tables of a document in statement order.
type DocumentTablesResult struct {
	Tables []DocumentTable
	Extra  []ExtraTable
	// Truncated reports that Tables stopped at MaxDocumentTableEntries.
	Truncated bool
}

// DocumentTables lists, per statement, the tables the open document uri
// reads and writes, and resolves extraRefs. Metadata comes from the catalog
// cache only: the call never waits on the network, and a cache miss returns
// nil metadata while the store fetches the table in the background.
//
// Reads are table paths in FROM, JOIN, subqueries and TABLE arguments of
// table functions; CTE names, temp tables, UNNEST and paths that start with a
// table alias are not tables. Writes are the targets of INSERT, UPDATE,
// DELETE, MERGE, TRUNCATE TABLE and the persistent CREATE TABLE, CREATE VIEW
// and CREATE MATERIALIZED VIEW statements. UPDATE, DELETE and MERGE also
// read their target, so it gets one entry per role. When a statement does not
// parse, a token-based fallback lists its read tables after FROM, JOIN and
// TABLE, skipping temp tables and CTE names declared earlier in the same
// statement.
func (e *Engine) DocumentTables(ctx context.Context, uri string, extraRefs []string) (DocumentTablesResult, error) {
	if len(extraRefs) > MaxDocumentExtraRefs {
		return DocumentTablesResult{}, fmt.Errorf("%w: %d extra refs, the limit is %d",
			ErrTooManyExtraRefs, len(extraRefs), MaxDocumentExtraRefs)
	}

	if err := ctx.Err(); err != nil {
		return DocumentTablesResult{}, err
	}

	snap, err := e.Snapshot(uri)
	if err != nil {
		return DocumentTablesResult{}, err
	}

	return snap.DocumentTables(ctx, extraRefs)
}

// DocumentTables lists, per statement, the tables this snapshot reads and
// writes, and resolves extraRefs using only the catalog cache.
func (s *Snapshot) DocumentTables(ctx context.Context, extraRefs []string) (DocumentTablesResult, error) {
	if len(extraRefs) > MaxDocumentExtraRefs {
		return DocumentTablesResult{}, fmt.Errorf("%w: %d extra refs, the limit is %d",
			ErrTooManyExtraRefs, len(extraRefs), MaxDocumentExtraRefs)
	}

	if err := ctx.Err(); err != nil {
		return DocumentTablesResult{}, err
	}

	if !s.valid() {
		return DocumentTablesResult{}, ErrDocumentNotOpen
	}

	snap := s.snap

	defProj, defDS := snapshotDefaults(snap)
	lookup := func(ref catalog.TableRef) *catalog.TableMeta {
		if snap.Store == nil {
			return nil
		}

		meta, _ := snap.Store.GetTable(ref)

		return meta
	}

	out := documentStatementTables(snap, defProj, defDS, lookup)

	for _, raw := range extraRefs {
		ref, err := catalog.ParseTableRef(raw)
		if err != nil {
			continue
		}

		ref = ref.WithDefaults(defProj, defDS)
		out.Extra = append(out.Extra, ExtraTable{Ref: ref, Meta: lookup(ref)})
	}

	return out, nil
}

// documentStatementTables lists the tables of every statement, once per
// statement and role, up to MaxDocumentTableEntries.
func documentStatementTables(
	snap *DocumentSnapshot,
	defProj, defDS string,
	lookup func(catalog.TableRef) *catalog.TableMeta,
) DocumentTablesResult {
	var out DocumentTablesResult

	starts := statementStarts(snap)
	temps := scriptTempTables(snap.Statements)
	seen := make(map[string]struct{})

	for _, st := range snap.Statements {
		if st == nil {
			continue
		}

		var tables []statementTable
		switch {
		case st.FlatAST != nil:
			tables = statementTables(st.FlatAST, temps)
		case st.SQL != "":
			tables = statementTablesFromTokens(st.SQL, temps)
		default:
			continue
		}

		idx := statementIndexAt(starts, st.OrigSpan.Start)
		for _, t := range tables {
			ref := tableRefFromPath(t.parts, defProj, defDS)
			key := fmt.Sprintf("%d\x00%s\x00%s", idx, t.role, ref.NormalizedKey())

			if _, dup := seen[key]; dup || ref.Table == "" {
				continue
			}

			if len(out.Tables) == MaxDocumentTableEntries {
				out.Truncated = true

				return out
			}

			seen[key] = struct{}{}
			out.Tables = append(out.Tables, DocumentTable{Ref: ref, Role: t.role, Statement: idx, Meta: lookup(ref)})
		}
	}

	return out
}

func snapshotDefaults(snap *DocumentSnapshot) (string, string) {
	if snap.Store != nil {
		return snap.Store.DefaultProject(), snap.Store.DefaultDataset()
	}

	if snap.Options != nil {
		return snap.Options.DefaultProject, snap.Options.DefaultDataset
	}

	return "", ""
}

// statementStarts returns the start offsets of the statements Statements
// reports, so a table's statement index matches bqpls/statements.
func statementStarts(snap *DocumentSnapshot) []int {
	bounds := statementBounds(snap)
	out := make([]int, 0, len(bounds))

	for _, b := range bounds {
		out = append(out, b[0])
	}

	return out
}

// statementIndexAt returns the index of the last statement starting at or
// before offset.
func statementIndexAt(starts []int, offset int) int {
	idx := 0
	for i, s := range starts {
		if s > offset {
			break
		}

		idx = i
	}

	return idx
}

type statementTable struct {
	parts []string
	role  TableRole
}

// statementTables classifies the table paths of one statement's AST. Nested
// statements, such as those inside a BEGIN ... END block, are classified too.
func statementTables(a *sqlir.FlatAST, temps map[string]struct{}) []statementTable {
	var out []statementTable

	scope := a.Scope()

	// The scope's table refs include statement targets. Their roles come
	// from the statement kind below, so they are skipped here.
	targets := make(map[uint32]struct{})
	for i := range a.Nodes {
		if isTargetStatement(a.Kind(uint32(i))) {
			if c := a.Nodes[i].FirstChild; c != sqlir.InvalidNode {
				targets[c] = struct{}{}
			}
		}
	}

	for _, tr := range scope.TableRefs() {
		_, isTarget := targets[tr.PathNode]
		if !isTarget && isDocumentTableRead(scope, tr, temps) {
			out = append(out, statementTable{parts: tr.Parts, role: TableRoleRead})
		}
	}

	for i := range a.Nodes {
		id := uint32(i)

		switch a.Kind(id) {
		case googlesql.ASTNodeKindAstTableClause:
			out = appendTableClauseRead(out, a, scope, temps, id)
		case googlesql.ASTNodeKindAstInsertStatement, googlesql.ASTNodeKindAstTruncateStatement:
			out = appendWriteTarget(out, a, scope, temps, id, false)
		case googlesql.ASTNodeKindAstUpdateStatement, googlesql.ASTNodeKindAstDeleteStatement,
			googlesql.ASTNodeKindAstMergeStatement:
			out = appendWriteTarget(out, a, scope, temps, id, true)
		case googlesql.ASTNodeKindAstCreateTableStatement, googlesql.ASTNodeKindAstCreateViewStatement,
			googlesql.ASTNodeKindAstCreateMaterializedViewStatement:
			if a.Nodes[id].Flags&sqlir.FlagTemp == 0 {
				out = appendWriteTarget(out, a, scope, temps, id, false)
			}
		default:
		}
	}

	return out
}

func isTargetStatement(k googlesql.ASTNodeKind) bool {
	switch k {
	case googlesql.ASTNodeKindAstInsertStatement, googlesql.ASTNodeKindAstTruncateStatement,
		googlesql.ASTNodeKindAstUpdateStatement, googlesql.ASTNodeKindAstDeleteStatement,
		googlesql.ASTNodeKindAstMergeStatement, googlesql.ASTNodeKindAstCreateTableStatement,
		googlesql.ASTNodeKindAstCreateViewStatement, googlesql.ASTNodeKindAstCreateMaterializedViewStatement:
		return true
	default:
		return false
	}
}

func appendTableClauseRead(out []statementTable, a *sqlir.FlatAST, scope *sqlir.ScopeIndex, temps map[string]struct{}, id uint32) []statementTable {
	p := firstChildPath(a, id)
	if p == nil || isTempPath(scope, temps, p) {
		return out
	}

	if len(p) == 1 {
		if _, isCTE := scope.LookupCTE(p[0], id); isCTE {
			return out
		}
	}

	return append(out, statementTable{parts: p, role: TableRoleRead})
}

func appendWriteTarget(out []statementTable, a *sqlir.FlatAST, scope *sqlir.ScopeIndex, temps map[string]struct{}, stmt uint32, reads bool) []statementTable {
	p := firstChildPath(a, stmt)
	if p == nil || isTempPath(scope, temps, p) {
		return out
	}

	out = append(out, statementTable{parts: p, role: TableRoleWrite})
	if reads {
		out = append(out, statementTable{parts: p, role: TableRoleRead})
	}

	return out
}

func firstChildPath(a *sqlir.FlatAST, id uint32) []string {
	c := a.Nodes[id].FirstChild
	if c == sqlir.InvalidNode || a.Kind(c) != googlesql.ASTNodeKindAstPathExpression {
		return nil
	}

	return a.PathParts(c)
}

// isDocumentTableRead rejects the table paths that name no catalog table: a
// CTE, a temp table, and a path starting with a table alias in scope, such
// as the correlated array path u.tags.
func isDocumentTableRead(scope *sqlir.ScopeIndex, tr sqlir.TableRefEntry, temps map[string]struct{}) bool {
	if len(tr.Parts) == 0 || isTempPath(scope, temps, tr.Parts) {
		return false
	}

	if len(tr.Parts) == 1 {
		if _, isCTE := scope.LookupCTE(tr.Parts[0], tr.Node); isCTE {
			return false
		}
	}

	if len(tr.Parts) > 1 {
		if _, isAlias := scope.LookupTableAlias(tr.Parts[0], tr.ScopeNode); isAlias {
			return false
		}
	}

	return true
}

func isTempPath(scope *sqlir.ScopeIndex, temps map[string]struct{}, parts []string) bool {
	if scope != nil && scope.IsTempTable(parts) {
		return true
	}

	name := strings.ToLower(parts[len(parts)-1])
	switch {
	case len(parts) == 1:
	case len(parts) == 2 && strings.EqualFold(parts[0], "_SESSION"):
	default:
		return false
	}

	_, ok := temps[name]

	return ok
}

// scriptTempTables collects the names of the temp tables any statement of
// the script creates, so later statements do not report them as tables.
func scriptTempTables(stmts []*AnalyzedStatement) map[string]struct{} {
	out := make(map[string]struct{})

	for _, st := range stmts {
		if st == nil || st.FlatAST == nil {
			continue
		}

		a := st.FlatAST
		for i := range a.Nodes {
			id := uint32(i)
			if a.Kind(id) != googlesql.ASTNodeKindAstCreateTableStatement || a.Nodes[id].Flags&sqlir.FlagTemp == 0 {
				continue
			}

			if p := firstChildPath(a, id); len(p) > 0 {
				out[strings.ToLower(p[len(p)-1])] = struct{}{}
			}
		}
	}

	return out
}

type withParseState uint8

const (
	withNone withParseState = iota
	withExpectName
	withAfterBody
	withExpectComma
)

type scopedCTE struct {
	name  string
	depth int
}

type tokenTableScanner struct {
	sql       string
	nonTrivia []syntax.Token
	temps     map[string]struct{}
	ctes      []scopedCTE
	parenFunc []string
	withState map[int]withParseState
	depth     int
	out       []statementTable
}

// statementTablesFromTokens extracts read table paths from an unparsed
// statement's token stream after FROM, JOIN and TABLE, skipping CTE names
// declared earlier in scope, script temp tables, TVF calls and DDL targets.
func statementTablesFromTokens(sql string, temps map[string]struct{}) []statementTable {
	nonTrivia := collectNonTriviaTokens(syntax.Scan(sql))
	if len(nonTrivia) == 0 {
		return nil
	}

	s := tokenTableScanner{
		sql:       sql,
		nonTrivia: nonTrivia,
		temps:     temps,
		withState: make(map[int]withParseState),
	}

	for i := range nonTrivia {
		s.step(i)
	}

	return s.out
}

func (s *tokenTableScanner) step(i int) {
	tok := s.nonTrivia[i]
	if tok.Kind == syntax.TokenPunct {
		s.stepPunct(i, tok.Text(s.sql))

		return
	}

	if s.withState[s.depth] == withExpectName && s.stepWithExpectName(i, tok) {
		return
	}

	if tok.Kind != syntax.TokenIdent {
		return
	}

	kw := strings.ToUpper(tok.Text(s.sql))
	if kw == "WITH" {
		if i+1 < len(s.nonTrivia) && isWithCTEStart(s.sql, s.nonTrivia[i+1]) {
			s.withState[s.depth] = withExpectName
		}

		return
	}

	if !isReadTableIntroducer(s.sql, s.nonTrivia, i, kw, s.parenFunc) {
		return
	}

	s.recordTableAt(i + 1)
}

func (s *tokenTableScanner) stepPunct(i int, text string) {
	switch text {
	case "(":
		fn := ""
		if i > 0 && s.nonTrivia[i-1].Kind == syntax.TokenIdent {
			fn = strings.ToUpper(s.nonTrivia[i-1].Text(s.sql))
		}

		s.parenFunc = append(s.parenFunc, fn)
		s.depth++
	case ")":
		s.stepCloseParen(i)
	case ",":
		if s.withState[s.depth] == withExpectComma {
			s.withState[s.depth] = withExpectName
		}
	}
}

func (s *tokenTableScanner) stepCloseParen(i int) {
	if s.depth > 0 {
		for len(s.ctes) > 0 && s.ctes[len(s.ctes)-1].depth >= s.depth {
			s.ctes = s.ctes[:len(s.ctes)-1]
		}

		delete(s.withState, s.depth)
		s.depth--
	}

	if len(s.parenFunc) > 0 {
		s.parenFunc = s.parenFunc[:len(s.parenFunc)-1]
	}

	if s.withState[s.depth] != withAfterBody {
		return
	}

	if i+1 < len(s.nonTrivia) && s.nonTrivia[i+1].Kind == syntax.TokenPunct && s.nonTrivia[i+1].Text(s.sql) == "," {
		s.withState[s.depth] = withExpectComma
	} else {
		delete(s.withState, s.depth)
	}
}

func (s *tokenTableScanner) stepWithExpectName(i int, tok syntax.Token) bool {
	if tok.Kind == syntax.TokenIdent && strings.EqualFold(tok.Text(s.sql), "RECURSIVE") {
		return true
	}

	if cteName, ok := tokenIdentValue(s.sql, tok); ok && s.isCTEHeader(i) {
		s.ctes = append(s.ctes, scopedCTE{name: strings.ToLower(cteName), depth: s.depth})
		s.withState[s.depth] = withAfterBody

		return true
	}

	delete(s.withState, s.depth)

	return false
}

func (s *tokenTableScanner) isCTEHeader(i int) bool {
	return i+2 < len(s.nonTrivia) &&
		s.nonTrivia[i+1].Kind == syntax.TokenIdent && strings.EqualFold(s.nonTrivia[i+1].Text(s.sql), "AS") &&
		s.nonTrivia[i+2].Kind == syntax.TokenPunct && s.nonTrivia[i+2].Text(s.sql) == "("
}

func (s *tokenTableScanner) recordTableAt(start int) {
	parts, nextIdx, quoted := readTablePathFromTokens(s.sql, s.nonTrivia, start)
	if len(parts) == 0 {
		return
	}

	// A path followed by '(' is a TVF or UNNEST call, not a table.
	if nextIdx < len(s.nonTrivia) && s.nonTrivia[nextIdx].Kind == syntax.TokenPunct && s.nonTrivia[nextIdx].Text(s.sql) == "(" {
		return
	}

	if !quoted && len(parts) == 1 && isNonTableKeyword(parts[0]) {
		return
	}

	if isTempPath(nil, s.temps, parts) {
		return
	}

	if len(parts) == 1 && hasScopedCTE(s.ctes, parts[0]) {
		return
	}

	s.out = append(s.out, statementTable{parts: parts, role: TableRoleRead})
}

func isWithCTEStart(sql string, next syntax.Token) bool {
	if next.Kind == syntax.TokenPunct {
		return false
	}

	if next.Kind == syntax.TokenIdent {
		switch strings.ToUpper(next.Text(sql)) {
		case "OFFSET", "PARTITION", "CONNECTION", "OPTIONS", "GROUP":
			return false
		}
	}

	return true
}

func isReadTableIntroducer(sql string, nonTrivia []syntax.Token, i int, kw string, parenFunc []string) bool {
	switch kw {
	case "FROM":
		if len(parenFunc) > 0 {
			switch parenFunc[len(parenFunc)-1] {
			case "EXTRACT", "TRIM", "SUBSTRING", "OVERLAY":
				return false
			}
		}

		return true
	case "JOIN":
		return true
	case "TABLE":
		if i > 0 && nonTrivia[i-1].Kind == syntax.TokenIdent {
			switch strings.ToUpper(nonTrivia[i-1].Text(sql)) {
			case "CREATE", "REPLACE", "TEMP", "TEMPORARY", "EXTERNAL", "SNAPSHOT", "CLONE", "DROP", "ALTER", "TRUNCATE", "UNDROP":
				return false
			}
		}

		if i+1 < len(nonTrivia) && nonTrivia[i+1].Kind == syntax.TokenIdent {
			switch strings.ToUpper(nonTrivia[i+1].Text(sql)) {
			case "FUNCTION", "IF":
				return false
			}
		}

		return true
	default:
		return false
	}
}

func tokenIdentValue(sql string, tok syntax.Token) (string, bool) {
	switch tok.Kind {
	case syntax.TokenIdent:
		return tok.Text(sql), true
	case syntax.TokenBacktickIdent:
		raw := tok.Text(sql)
		if len(raw) < 2 || !strings.HasSuffix(raw, "`") {
			return "", false
		}

		return raw[1 : len(raw)-1], true
	default:
		return "", false
	}
}

// readTablePathFromTokens reads a dotted BigQuery table path starting at start,
// supporting backtick-quoted multi-part names (`proj.ds.tbl`), separately
// quoted segments (`proj`.`ds`.`tbl`), and contiguous unquoted hyphenated
// project IDs (my-proj.ds.tbl).
func readTablePathFromTokens(sql string, nonTrivia []syntax.Token, start int) (parts []string, next int, firstQuoted bool) {
	idx := start
	for idx < len(nonTrivia) {
		segParts, nextIdx, quoted, ok := readTablePathSegment(sql, nonTrivia, idx)
		if !ok {
			if idx == start {
				return nil, start, false
			}

			return parts, idx, firstQuoted
		}

		if idx == start {
			firstQuoted = quoted
		}

		parts = append(parts, segParts...)
		idx = nextIdx

		if idx < len(nonTrivia) && nonTrivia[idx].Kind == syntax.TokenPunct && nonTrivia[idx].Text(sql) == "." {
			idx++

			continue
		}

		break
	}

	return parts, idx, firstQuoted
}

func readTablePathSegment(sql string, nonTrivia []syntax.Token, idx int) (parts []string, next int, quoted, ok bool) {
	tok := nonTrivia[idx]
	switch tok.Kind {
	case syntax.TokenBacktickIdent:
		inner, valid := tokenIdentValue(sql, tok)
		if !valid || inner == "" {
			return nil, idx, false, false
		}

		return strings.Split(inner, "."), idx + 1, true, true
	case syntax.TokenIdent:
		seg, nextIdx := readHyphenatedIdent(sql, nonTrivia, idx)

		return []string{seg}, nextIdx, false, true
	default:
		return nil, idx, false, false
	}
}

func readHyphenatedIdent(sql string, nonTrivia []syntax.Token, idx int) (string, int) {
	end := nonTrivia[idx].End
	nextIdx := idx + 1
	if !hasContiguousHyphenTail(sql, nonTrivia, nextIdx, end) {
		return nonTrivia[idx].Text(sql), nextIdx
	}

	var b strings.Builder
	b.WriteString(nonTrivia[idx].Text(sql))

	for hasContiguousHyphenTail(sql, nonTrivia, nextIdx, end) {
		b.WriteByte('-')
		b.WriteString(nonTrivia[nextIdx+1].Text(sql))
		end = nonTrivia[nextIdx+1].End
		nextIdx += 2
	}

	return b.String(), nextIdx
}

func hasContiguousHyphenTail(sql string, nonTrivia []syntax.Token, idx, prevEnd int) bool {
	if idx+1 >= len(nonTrivia) {
		return false
	}

	dash := nonTrivia[idx]
	tail := nonTrivia[idx+1]

	return (dash.Kind == syntax.TokenOperator || dash.Kind == syntax.TokenPunct) &&
		dash.Text(sql) == "-" &&
		dash.Start == prevEnd &&
		(tail.Kind == syntax.TokenIdent || tail.Kind == syntax.TokenNumber) &&
		tail.Start == dash.End
}

func hasScopedCTE(ctes []scopedCTE, name string) bool {
	lower := strings.ToLower(name)
	for _, cte := range slices.Backward(ctes) {
		if cte.name == lower {
			return true
		}
	}

	return false
}

func isNonTableKeyword(ident string) bool {
	switch strings.ToUpper(ident) {
	case "SELECT", "WHERE", "GROUP", "ORDER", "HAVING", "LIMIT", "OFFSET",
		"UNION", "EXCEPT", "INTERSECT", "QUALIFY", "WINDOW", "SET", "VALUES",
		"CASE", "WHEN", "THEN", "ELSE", "END", "ON", "USING", "AS", "BY",
		"AND", "OR", "NOT", "IN", "IS", "NULL", "TRUE", "FALSE",
		"INNER", "LEFT", "RIGHT", "FULL", "CROSS", "OUTER", "JOIN", "FROM",
		"WITH", "INTO", "TABLE", "MODEL", "UNNEST", "LATERAL", "IF", "ALL",
		"DISTINCT", "FOR", "FUNCTION", "RECURSIVE":
		return true
	default:
		return false
	}
}
