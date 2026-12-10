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
	"github.com/paulourio/bqlang/internal/tokscan"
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

	defProj, defDS := storeDefaultProjectDataset(snap)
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
	temps := make(map[string]struct{})
	seen := make(map[string]struct{})

	for _, st := range snap.Statements {
		if st == nil {
			continue
		}

		var tables []statementTable
		switch {
		case st.FlatAST != nil:
			tables = statementTables(st.FlatAST, temps)
			addFlatASTTempTables(st.FlatAST, temps)
		case st.SQL != "":
			tables = statementTablesFromTokens(st.SQL, temps)
			addUnparsedTempTables(st.SQL, temps)
		default:
			continue
		}

		idx := statementIndexAt(starts, st.OrigSpan.Start)
		for _, t := range tables {
			ref := tableRefFromPath(t.parts, defProj, defDS)
			key := fmt.Sprintf("%d\x00%s\x00%s", idx, t.role, casePreservingTableKey(ref))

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

func casePreservingTableKey(ref catalog.TableRef) string {
	return catalog.TableRef{
		Project: strings.ToLower(ref.Project),
		Dataset: ref.Dataset,
		Table:   ref.Table,
	}.FullName()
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
	lo, hi := 0, len(starts)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if starts[mid] <= offset {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo == 0 {
		return 0
	}

	return lo - 1
}

type statementTable struct {
	parts []string
	role  TableRole
}

type localTempEvent struct {
	name    string
	nodeID  uint32
	dropped bool
}

// statementTables classifies the table paths of one statement's AST. Nested
// statements, such as those inside a BEGIN ... END block, are classified too.
func statementTables(a *sqlir.FlatAST, temps map[string]struct{}) []statementTable {
	var out []statementTable

	scope := a.Scope()
	localEvents := collectLocalTempEvents(a)

	// The scope's table refs include statement targets. Their roles come
	// from the statement kind below, so they are skipped here.
	targets := make(map[uint32]struct{})
	for i := range a.Nodes {
		id := uint32(i)
		if pathNode := statementTargetPathNode(a, id); pathNode != sqlir.InvalidNode {
			targets[pathNode] = struct{}{}
		}
	}

	for i := range a.Nodes {
		id := uint32(i)

		switch a.Kind(id) {
		case googlesql.ASTNodeKindAstInsertStatement, googlesql.ASTNodeKindAstTruncateStatement,
			googlesql.ASTNodeKindAstAlterTableStatement, googlesql.ASTNodeKindAstCreateSnapshotTableStatement,
			googlesql.ASTNodeKindAstCreateExternalTableStatement, googlesql.ASTNodeKindAstCloneDataStatement,
			googlesql.ASTNodeKindAstCreateIndexStatement, googlesql.ASTNodeKindAstAlterIndexStatement,
			googlesql.ASTNodeKindAstCreateRowAccessPolicyStatement, googlesql.ASTNodeKindAstAlterRowAccessPolicyStatement,
			googlesql.ASTNodeKindAstDropRowAccessPolicyStatement, googlesql.ASTNodeKindAstDropAllRowAccessPoliciesStatement:
			out = appendWriteTarget(out, a, temps, localEvents, id, false)
		case googlesql.ASTNodeKindAstUpdateStatement, googlesql.ASTNodeKindAstDeleteStatement,
			googlesql.ASTNodeKindAstMergeStatement:
			out = appendWriteTarget(out, a, temps, localEvents, id, true)
		case googlesql.ASTNodeKindAstCreateTableStatement, googlesql.ASTNodeKindAstCreateViewStatement,
			googlesql.ASTNodeKindAstCreateMaterializedViewStatement, googlesql.ASTNodeKindAstAuxLoadDataStatement:
			if a.Nodes[id].Flags&sqlir.FlagTemp == 0 {
				out = appendWriteTarget(out, a, temps, localEvents, id, false)
			}
		default:
		}
	}

	for _, tr := range scope.TableRefs() {
		_, isTarget := targets[tr.PathNode]
		if !isTarget && isDocumentTableRead(a, scope, tr, temps, localEvents) {
			out = append(out, statementTable{parts: tr.Parts, role: TableRoleRead})
		}
	}

	for i := range a.Nodes {
		id := uint32(i)
		if a.Kind(id) == googlesql.ASTNodeKindAstTableClause {
			out = appendTableClauseRead(out, a, scope, temps, localEvents, id)
		}
	}

	return out
}

func statementTargetPathNode(a *sqlir.FlatAST, stmt uint32) uint32 {
	switch a.Kind(stmt) {
	case googlesql.ASTNodeKindAstInsertStatement, googlesql.ASTNodeKindAstTruncateStatement,
		googlesql.ASTNodeKindAstUpdateStatement, googlesql.ASTNodeKindAstDeleteStatement,
		googlesql.ASTNodeKindAstMergeStatement, googlesql.ASTNodeKindAstCreateTableStatement,
		googlesql.ASTNodeKindAstCreateViewStatement, googlesql.ASTNodeKindAstCreateMaterializedViewStatement,
		googlesql.ASTNodeKindAstAlterTableStatement, googlesql.ASTNodeKindAstAuxLoadDataStatement,
		googlesql.ASTNodeKindAstCreateSnapshotTableStatement, googlesql.ASTNodeKindAstCreateExternalTableStatement,
		googlesql.ASTNodeKindAstCloneDataStatement:
		if c := a.Nodes[stmt].FirstChild; c != sqlir.InvalidNode && a.Kind(c) == googlesql.ASTNodeKindAstPathExpression {
			return c
		}
	case googlesql.ASTNodeKindAstCreateRowAccessPolicyStatement,
		googlesql.ASTNodeKindAstAlterRowAccessPolicyStatement,
		googlesql.ASTNodeKindAstDropRowAccessPolicyStatement,
		googlesql.ASTNodeKindAstDropAllRowAccessPoliciesStatement:
		return a.ChildByKind(stmt, googlesql.ASTNodeKindAstPathExpression)
	case googlesql.ASTNodeKindAstCreateIndexStatement,
		googlesql.ASTNodeKindAstAlterIndexStatement:
		first := a.ChildByKind(stmt, googlesql.ASTNodeKindAstPathExpression)
		if first == sqlir.InvalidNode {
			return sqlir.InvalidNode
		}
		for c := a.Nodes[first].NextSibling; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
			if a.Kind(c) == googlesql.ASTNodeKindAstPathExpression {
				return c
			}
		}
	default:
	}

	return sqlir.InvalidNode
}

func appendTableClauseRead(
	out []statementTable,
	a *sqlir.FlatAST,
	scope *sqlir.ScopeIndex,
	temps map[string]struct{},
	localEvents []localTempEvent,
	id uint32,
) []statementTable {
	p := firstChildPath(a, id)
	if p == nil || isTempPathAt(temps, localEvents, p, id) {
		return out
	}

	if len(p) == 1 {
		if _, isCTE := scope.LookupCTE(p[0], id); isCTE {
			return out
		}
	}

	return append(out, statementTable{parts: p, role: TableRoleRead})
}

func appendWriteTarget(
	out []statementTable,
	a *sqlir.FlatAST,
	temps map[string]struct{},
	localEvents []localTempEvent,
	stmt uint32,
	reads bool,
) []statementTable {
	pathNode := statementTargetPathNode(a, stmt)
	if pathNode == sqlir.InvalidNode {
		return out
	}

	p := a.PathParts(pathNode)
	if len(p) == 0 || isTempPathAt(temps, localEvents, p, stmt) {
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
// CTE, a temp table, and a path starting with a preceding table alias in scope,
// such as the correlated array path u.tags.
func isDocumentTableRead(
	a *sqlir.FlatAST,
	scope *sqlir.ScopeIndex,
	tr sqlir.TableRefEntry,
	temps map[string]struct{},
	localEvents []localTempEvent,
) bool {
	if len(tr.Parts) == 0 || isTempPathAt(temps, localEvents, tr.Parts, tr.Node) {
		return false
	}

	if len(tr.Parts) == 1 {
		if _, isCTE := scope.LookupCTE(tr.Parts[0], tr.Node); isCTE {
			return false
		}
	}

	if len(tr.Parts) > 1 && isPrecedingTableAlias(a, scope, tr) {
		return false
	}

	return true
}

func isPrecedingTableAlias(a *sqlir.FlatAST, scope *sqlir.ScopeIndex, tr sqlir.TableRefEntry) bool {
	if a == nil || scope == nil || len(tr.Parts) == 0 {
		return false
	}

	target := strings.ToLower(tr.Parts[0])
	for cur := tr.ScopeNode; cur != sqlir.InvalidNode && int(cur) < len(a.Nodes); cur = a.Nodes[cur].Parent {
		sameScope := cur == tr.ScopeNode
		if !sameScope && inScopeDerivedTable(a, tr.Node, cur) {
			continue
		}

		if matchesDocumentTableAliasEntries(a, scope.FromTables(cur), tr, target, sameScope) {
			return true
		}

		if matchesDocumentPipeFromChildAlias(a, scope, cur, tr, target) {
			return true
		}
	}

	return false
}

func matchesDocumentTableAliasEntries(
	a *sqlir.FlatAST,
	entries []sqlir.FromTableEntry,
	tr sqlir.TableRefEntry,
	target string,
	sameScope bool,
) bool {
	for _, entry := range entries {
		if entry.LowerAlias != target || entry.Node == tr.Node || a.Contains(entry.Node, tr.Node) {
			continue
		}

		if entry.Node < tr.Node {
			return true
		}

		// In SQL SELECT, FROM aliases appear after the SELECT list in pre-order
		// AST numbering, so correlated subqueries in SELECT/WHERE/HAVING inside
		// a strict descendant scope still see enclosing FROM aliases.
		if !sameScope && !inScopeFromClause(a, tr.Node, entry.ScopeNode) {
			return true
		}
	}

	return false
}

func matchesDocumentPipeFromChildAlias(
	a *sqlir.FlatAST,
	scope *sqlir.ScopeIndex,
	cur uint32,
	tr sqlir.TableRefEntry,
	target string,
) bool {
	k := a.Kind(cur)
	if k != googlesql.ASTNodeKindAstQuery && k != googlesql.ASTNodeKindAstSubpipeline {
		return false
	}

	for ch := a.Nodes[cur].FirstChild; ch != sqlir.InvalidNode; ch = a.Nodes[ch].NextSibling {
		if a.Kind(ch) == googlesql.ASTNodeKindAstFromQuery &&
			matchesDocumentTableAliasEntries(a, scope.FromTables(ch), tr, target, ch == tr.ScopeNode) {
			return true
		}
	}

	return false
}

func inScopeFromClause(a *sqlir.FlatAST, nodeID, scopeNode uint32) bool {
	for cur := nodeID; cur != sqlir.InvalidNode && cur != scopeNode && int(cur) < len(a.Nodes); cur = a.Nodes[cur].Parent {
		if a.Nodes[cur].Parent == scopeNode {
			return a.Kind(cur) == googlesql.ASTNodeKindAstFromClause
		}
	}

	return false
}

// inScopeDerivedTable reports whether nodeID sits inside a derived table
// (ASTTableSubquery) directly in scopeNode's FROM/JOIN/PIPE_JOIN/FROM_QUERY,
// where sibling FROM aliases of scopeNode are not visible in GoogleSQL.
func inScopeDerivedTable(a *sqlir.FlatAST, nodeID, scopeNode uint32) bool {
	sawTableSubquery := false
	for cur := nodeID; cur != sqlir.InvalidNode && cur != scopeNode && int(cur) < len(a.Nodes); cur = a.Nodes[cur].Parent {
		switch a.Kind(cur) {
		case googlesql.ASTNodeKindAstTableSubquery:
			sawTableSubquery = true
		case googlesql.ASTNodeKindAstOnClause,
			googlesql.ASTNodeKindAstUsingClause,
			googlesql.ASTNodeKindAstWhereClause,
			googlesql.ASTNodeKindAstSelectList,
			googlesql.ASTNodeKindAstHaving,
			googlesql.ASTNodeKindAstQualify,
			googlesql.ASTNodeKindAstExpressionSubquery,
			googlesql.ASTNodeKindAstInExpression:
			sawTableSubquery = false
		default:
		}
	}

	return sawTableSubquery
}

func isTempPathAt(temps map[string]struct{}, localEvents []localTempEvent, parts []string, nodeID uint32) bool {
	name, isSession, ok := tempDeclName(parts)
	if !ok {
		return false
	}
	// _SESSION-qualified paths always refer to session temporary tables, never
	// physical catalog tables, even without a CREATE TEMP TABLE in the file.
	if isSession {
		return true
	}

	_, active := temps[name]

	for _, ev := range localEvents {
		if ev.name == name && nodeID >= ev.nodeID {
			active = !ev.dropped
		}
	}

	return active
}

// tempDeclName extracts the lowercased temp table name when parts names an
// unqualified table or a _SESSION-qualified table (including single-backtick
// `_SESSION.events`, `proj._SESSION.events`, and `proj._SESSION`.events).
func tempDeclName(parts []string) (name string, isSession, ok bool) {
	if len(parts) == 0 {
		return "", false, false
	}

	var raw catalog.TableRef
	if len(parts) == 2 && strings.IndexByte(parts[0], '.') >= 0 {
		raw = catalog.TableRefFromPath(parts, "", "")
	} else {
		raw = tableRefFromPath(parts, "", "")
	}
	if raw.Table == "" {
		return "", false, false
	}

	if raw.Project == "" && raw.Dataset == "" {
		return strings.ToLower(raw.Table), false, true
	}

	if strings.EqualFold(raw.Dataset, "_SESSION") {
		return strings.ToLower(raw.Table), true, true
	}

	return "", false, false
}

func isDropTablePayload(payload string) bool {
	kind, _, _ := strings.Cut(strings.TrimSpace(payload), "|")

	return strings.EqualFold(kind, "TABLE")
}

func collectLocalTempEvents(a *sqlir.FlatAST) []localTempEvent {
	var out []localTempEvent

	for i := range a.Nodes {
		id := uint32(i)
		k := a.Kind(id)
		switch k {
		case googlesql.ASTNodeKindAstCreateTableStatement, googlesql.ASTNodeKindAstAuxLoadDataStatement:
			isTempFlag := a.Nodes[id].Flags&sqlir.FlagTemp != 0
			name, isSession, ok := tempDeclName(firstChildPath(a, id))
			if !ok || (!isTempFlag && !isSession) {
				continue
			}

			out = append(out, localTempEvent{
				name:   name,
				nodeID: a.Nodes[id].SubtreeEnd,
			})
		case googlesql.ASTNodeKindAstDropStatement:
			if !isDropTablePayload(a.Payload(id)) {
				continue
			}

			if name, _, ok := tempDeclName(firstChildPath(a, id)); ok {
				out = append(out, localTempEvent{
					name:    name,
					nodeID:  id,
					dropped: true,
				})
			}
		default:
		}
	}

	return out
}

func addFlatASTTempTables(a *sqlir.FlatAST, temps map[string]struct{}) {
	for _, ev := range collectLocalTempEvents(a) {
		if ev.dropped {
			delete(temps, ev.name)
		} else {
			temps[ev.name] = struct{}{}
		}
	}
}

// addUnparsedTempTables scans an unparsed statement for CREATE [OR REPLACE]
// (TEMP|TEMPORARY) TABLE [IF NOT EXISTS] <name> and DROP TABLE [IF EXISTS]
// <name>, updating temps so subsequent statements track live temp tables.
func addUnparsedTempTables(sql string, temps map[string]struct{}) {
	nonTrivia := tokscan.NonTrivia(syntax.Scan(sql))
	for i := 0; i < len(nonTrivia); i++ {
		if name, nextIdx, ok := matchCreateTempTableName(sql, nonTrivia, i); ok {
			temps[name] = struct{}{}
			if nextIdx > i {
				i = nextIdx - 1
			}

			continue
		}

		if name, nextIdx, ok := matchDropTempTableName(sql, nonTrivia, i); ok {
			delete(temps, name)
			if nextIdx > i {
				i = nextIdx - 1
			}
		}
	}
}

func matchDropTempTableName(sql string, nonTrivia []syntax.Token, i int) (string, int, bool) {
	if !isTokenKeyword(sql, nonTrivia, i, "DROP") {
		return "", i, false
	}

	j := i + 1
	if !isTokenKeyword(sql, nonTrivia, j, "TABLE") {
		return "", i, false
	}
	j++

	if isTokenKeyword(sql, nonTrivia, j, "IF") && isTokenKeyword(sql, nonTrivia, j+1, "EXISTS") {
		j += 2
	}

	parts, nextIdx, _ := tokscan.ReadTablePath(sql, nonTrivia, j, isNonTableKeyword)
	if name, _, ok := tempDeclName(parts); ok {
		return name, nextIdx, true
	}

	return "", nextIdx, false
}

func isTokenKeyword(sql string, nonTrivia []syntax.Token, idx int, kw string) bool {
	return idx < len(nonTrivia) &&
		nonTrivia[idx].Kind == syntax.TokenIdent &&
		strings.EqualFold(nonTrivia[idx].Text(sql), kw)
}

func matchCreateTempTableName(sql string, nonTrivia []syntax.Token, i int) (string, int, bool) {
	if !isTokenKeyword(sql, nonTrivia, i, "CREATE") {
		return "", i, false
	}

	j := i + 1
	if isTokenKeyword(sql, nonTrivia, j, "OR") && isTokenKeyword(sql, nonTrivia, j+1, "REPLACE") {
		j += 2
	}

	hasTempKW := isTokenKeyword(sql, nonTrivia, j, "TEMP") || isTokenKeyword(sql, nonTrivia, j, "TEMPORARY")
	if hasTempKW {
		j++
	}

	if !isTokenKeyword(sql, nonTrivia, j, "TABLE") {
		return "", i, false
	}
	j++

	if isTokenKeyword(sql, nonTrivia, j, "IF") &&
		isTokenKeyword(sql, nonTrivia, j+1, "NOT") &&
		isTokenKeyword(sql, nonTrivia, j+2, "EXISTS") {
		j += 3
	}

	parts, nextIdx, _ := tokscan.ReadTablePath(sql, nonTrivia, j, isNonTableKeyword)
	if name, isSession, ok := tempDeclName(parts); ok && (hasTempKW || isSession) {
		return name, nextIdx, true
	}

	return "", nextIdx, false
}

type withParseState uint8

const (
	withNone withParseState = iota
	withExpectName
	withExpectColList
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
	parenIdx  tokscan.ParenScopeIndex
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
	nonTrivia := tokscan.NonTrivia(syntax.Scan(sql))
	if len(nonTrivia) == 0 {
		return nil
	}

	s := tokenTableScanner{
		sql:       sql,
		nonTrivia: nonTrivia,
		parenIdx:  tokscan.BuildParenScopeIndex(sql, nonTrivia),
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

	switch s.withState[s.depth] {
	case withExpectColList:
		s.withState[s.depth] = withAfterBody
		return
	case withAfterBody:
		if i+1 < len(s.nonTrivia) && s.nonTrivia[i+1].Kind == syntax.TokenPunct && s.nonTrivia[i+1].Text(s.sql) == "," {
			s.withState[s.depth] = withExpectComma
		} else {
			delete(s.withState, s.depth)
		}
	case withNone, withExpectName, withExpectComma:
	}
}

func (s *tokenTableScanner) stepWithExpectName(i int, tok syntax.Token) bool {
	if tok.Kind == syntax.TokenIdent && strings.EqualFold(tok.Text(s.sql), "RECURSIVE") {
		return true
	}

	if cteName, ok := tokscan.IdentValue(s.sql, tok); ok {
		if isCTE, hasColList := s.isCTEHeader(i); isCTE {
			s.ctes = append(s.ctes, scopedCTE{name: strings.ToLower(cteName), depth: s.depth})
			if hasColList {
				s.withState[s.depth] = withExpectColList
			} else {
				s.withState[s.depth] = withAfterBody
			}

			return true
		}
	}

	delete(s.withState, s.depth)

	return false
}

func (s *tokenTableScanner) isCTEHeader(i int) (ok, hasColList bool) {
	j := i + 1
	if j >= len(s.nonTrivia) {
		return false, false
	}

	if s.nonTrivia[j].Kind == syntax.TokenPunct && s.nonTrivia[j].Text(s.sql) == "(" {
		closeIdx, closed := s.parenIdx.CloseIdx(j)
		if !closed {
			return false, false
		}
		j = closeIdx + 1
		hasColList = true
	}

	if j+1 >= len(s.nonTrivia) {
		return false, false
	}

	isAS := s.nonTrivia[j].Kind == syntax.TokenIdent && strings.EqualFold(s.nonTrivia[j].Text(s.sql), "AS")
	isOpen := s.nonTrivia[j+1].Kind == syntax.TokenPunct && s.nonTrivia[j+1].Text(s.sql) == "("

	return isAS && isOpen, hasColList
}

func (s *tokenTableScanner) recordTableAt(start int) {
	parts, nextIdx, quoted := tokscan.ReadTablePath(s.sql, s.nonTrivia, start, isNonTableKeyword)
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

	if isTempPathAt(s.temps, nil, parts, 0) {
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

		if isDistinctFromKeyword(sql, nonTrivia, i) {
			return false
		}

		return true
	case "JOIN":
		return true
	case "TABLE":
		if i > 0 && nonTrivia[i-1].Kind == syntax.TokenIdent {
			switch strings.ToUpper(nonTrivia[i-1].Text(sql)) {
			case "CREATE", "REPLACE", "TEMP", "TEMPORARY", "EXTERNAL", "SNAPSHOT", "CLONE", "DROP", "ALTER", "TRUNCATE", "UNDROP", "ON":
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

func isDistinctFromKeyword(sql string, nonTrivia []syntax.Token, fromIdx int) bool {
	if fromIdx < 2 || nonTrivia[fromIdx-1].Kind != syntax.TokenIdent || !strings.EqualFold(nonTrivia[fromIdx-1].Text(sql), "DISTINCT") {
		return false
	}

	if nonTrivia[fromIdx-2].Kind == syntax.TokenIdent && strings.EqualFold(nonTrivia[fromIdx-2].Text(sql), "IS") {
		return true
	}

	return fromIdx >= 3 &&
		nonTrivia[fromIdx-2].Kind == syntax.TokenIdent && strings.EqualFold(nonTrivia[fromIdx-2].Text(sql), "NOT") &&
		nonTrivia[fromIdx-3].Kind == syntax.TokenIdent && strings.EqualFold(nonTrivia[fromIdx-3].Text(sql), "IS")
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
