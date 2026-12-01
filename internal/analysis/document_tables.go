package analysis

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/sqlir"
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
// read their target, so it gets one entry per role. A statement that does
// not parse contributes no tables.
func (e *Engine) DocumentTables(ctx context.Context, uri string, extraRefs []string) (DocumentTablesResult, error) {
	if len(extraRefs) > MaxDocumentExtraRefs {
		return DocumentTablesResult{}, fmt.Errorf("%w: %d extra refs, the limit is %d",
			ErrTooManyExtraRefs, len(extraRefs), MaxDocumentExtraRefs)
	}

	if err := ctx.Err(); err != nil {
		return DocumentTablesResult{}, err
	}

	_, snap, err := e.ensureSnapshot(uri)
	if err != nil {
		return DocumentTablesResult{}, err
	}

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
		if st == nil || st.FlatAST == nil {
			continue
		}

		idx := statementIndexAt(starts, st.OrigSpan.Start)
		for _, t := range statementTables(st.FlatAST, temps) {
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
	if scope.IsTempTable(parts) {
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
