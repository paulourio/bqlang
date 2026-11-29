package sqlir

import (
	"strings"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/syntax"
)

// ApproximationContext describes the statement a in which analysis failed
// with an error at errLine:errCol (GoogleSQL's 1-based position in stmtSQL),
// for catalog.Catalog.IsApproximationError. opaque lists the name paths of
// the opaque script functions the statement called, and columns resolves a
// table path to its column names.
func ApproximationContext(
	a *FlatAST,
	stmtSQL string,
	errLine, errCol int,
	opaque [][]string,
	columns func(path []string) ([]string, bool),
) catalog.ApproximationContext {
	out := catalog.ApproximationContext{InputsKnown: true}
	if a == nil {
		// Without an AST nothing narrows the approximation.
		return catalog.ApproximationContext{ErrorBesideOpaqueCall: true}
	}

	for i := range a.Nodes {
		if a.Kind(uint32(i)) == googlesql.ASTNodeKindAstTvf {
			out.InputColumns, out.InputsKnown = tvfInputColumns(a, uint32(i), columns, out.InputColumns, out.InputsKnown)
		}
	}

	if len(opaque) > 0 {
		out.ErrorBesideOpaqueCall = errorBesideOpaqueCall(a, stmtSQL, errLine, errCol, opaque)
	}

	if errLine > 0 && a.HasKind(googlesql.ASTNodeKindAstNamedArgument) {
		off := syntax.NewLineIndex(stmtSQL).ByteOffsetFromGoogleSQL(errLine, errCol)
		out.ErrorAtNamedArgumentCall = callPassesNamedArguments(a, enclosingCall(a, deepestNodeAt(a, off)))
	}

	return out
}

// enclosingCall returns the innermost function or table-valued function
// call that contains id.
func enclosingCall(a *FlatAST, id uint32) uint32 {
	for cur := id; cur != InvalidNode; cur = a.Nodes[cur].Parent {
		if k := a.Kind(cur); k == googlesql.ASTNodeKindAstFunctionCall || k == googlesql.ASTNodeKindAstTvf {
			return cur
		}
	}

	return InvalidNode
}

// callPassesNamedArguments reports that the call passes an argument by name,
// directly or, for a table-valued function, inside a TVF argument.
func callPassesNamedArguments(a *FlatAST, call uint32) bool {
	if call == InvalidNode {
		return false
	}

	for arg := a.Nodes[call].FirstChild; arg != InvalidNode; arg = a.Nodes[arg].NextSibling {
		switch a.Kind(arg) {
		case googlesql.ASTNodeKindAstNamedArgument:
			return true
		case googlesql.ASTNodeKindAstTvfArgument:
			if c := a.Nodes[arg].FirstChild; c != InvalidNode && a.Kind(c) == googlesql.ASTNodeKindAstNamedArgument {
				return true
			}
		default:
		}
	}

	return false
}

// tvfInputColumns adds the columns of the table arguments of the TVF call id.
// A query argument, whose columns the AST alone does not show, or a table the
// catalog does not know, makes the inputs unknown.
func tvfInputColumns(a *FlatAST, id uint32, columns func([]string) ([]string, bool), acc []string, known bool) ([]string, bool) {
	for arg := a.Nodes[id].FirstChild; arg != InvalidNode; arg = a.Nodes[arg].NextSibling {
		if a.Kind(arg) != googlesql.ASTNodeKindAstTvfArgument {
			continue
		}

		c := a.Nodes[arg].FirstChild
		if c == InvalidNode {
			continue
		}

		switch a.Kind(c) {
		case googlesql.ASTNodeKindAstTableClause:
			path := a.Nodes[c].FirstChild
			if path == InvalidNode || a.Kind(path) != googlesql.ASTNodeKindAstPathExpression {
				known = false

				continue
			}

			cols, ok := columns(a.PathParts(path))
			if !ok {
				known = false
			}

			acc = append(acc, cols...)
		case googlesql.ASTNodeKindAstQuery, googlesql.ASTNodeKindAstExpressionSubquery:
			known = false
		default:
			if a.HasKind(googlesql.ASTNodeKindAstQuery) && subtreeHasKind(a, c, googlesql.ASTNodeKindAstQuery) {
				known = false
			}
		}
	}

	return acc, known
}

// opaqueClauseKinds are the clauses whose result an opaque call's placeholder
// type can make ill-typed: an error elsewhere has another cause.
var opaqueClauseKinds = map[googlesql.ASTNodeKind]bool{
	googlesql.ASTNodeKindAstSelectColumn:         true,
	googlesql.ASTNodeKindAstWhereClause:          true,
	googlesql.ASTNodeKindAstHaving:               true,
	googlesql.ASTNodeKindAstQualify:              true,
	googlesql.ASTNodeKindAstOnClause:             true,
	googlesql.ASTNodeKindAstGroupingItem:         true,
	googlesql.ASTNodeKindAstOrderingExpression:   true,
	googlesql.ASTNodeKindAstUpdateItem:           true,
	googlesql.ASTNodeKindAstWhenThenClause:       true,
	googlesql.ASTNodeKindAstSetOperation:         true,
	googlesql.ASTNodeKindAstInsertValuesRow:      true,
	googlesql.ASTNodeKindAstAssignmentFromStruct: true,
}

func errorBesideOpaqueCall(a *FlatAST, stmtSQL string, errLine, errCol int, opaque [][]string) bool {
	if errLine <= 0 {
		// An error without a position cannot be placed: keep dropping it.
		return true
	}

	off := syntax.NewLineIndex(stmtSQL).ByteOffsetFromGoogleSQL(errLine, errCol)
	clause := enclosingClause(a, deepestNodeAt(a, off))

	for i := range a.Nodes {
		id := uint32(i)
		if a.Kind(id) != googlesql.ASTNodeKindAstFunctionCall || !callsOpaque(a, id, opaque) {
			continue
		}

		if clause == InvalidNode || clause == id || a.Contains(clause, id) {
			return true
		}
	}

	return false
}

func callsOpaque(a *FlatAST, call uint32, opaque [][]string) bool {
	name := a.Nodes[call].FirstChild
	if name == InvalidNode || a.Kind(name) != googlesql.ASTNodeKindAstPathExpression {
		return false
	}

	got := strings.ToLower(strings.Join(a.PathParts(name), "."))
	for _, p := range opaque {
		if strings.ToLower(strings.Join(p, ".")) == got {
			return true
		}
	}

	return false
}

// deepestNodeAt returns the innermost node whose span holds off.
func deepestNodeAt(a *FlatAST, off int) uint32 {
	best := InvalidNode
	for i := range a.Nodes {
		n := a.Nodes[i]
		if int(n.Start) <= off && off < int(n.End) && n.End > n.Start {
			if best == InvalidNode || n.End-n.Start <= a.Nodes[best].End-a.Nodes[best].Start {
				best = uint32(i)
			}
		}
	}

	return best
}

// enclosingClause returns the nearest ancestor of id, or id itself, that is
// one of opaqueClauseKinds, or InvalidNode at statement level.
func enclosingClause(a *FlatAST, id uint32) uint32 {
	for cur := id; cur != InvalidNode; cur = a.Nodes[cur].Parent {
		if opaqueClauseKinds[a.Kind(cur)] {
			return cur
		}
	}

	return InvalidNode
}

func subtreeHasKind(a *FlatAST, root uint32, kind googlesql.ASTNodeKind) bool {
	for i := range a.Nodes {
		id := uint32(i)
		if a.Kind(id) == kind && (id == root || a.Contains(root, id)) {
			return true
		}
	}

	return false
}

// TVFTableInputs returns, keyed by upper-case function name, the columns of
// the TABLE arguments that the statement passes to table-valued functions,
// for catalog.Catalog.SetTVFInputs. Arguments the catalog does not know are
// left out.
func TVFTableInputs(a *FlatAST, columns func(path []string) ([]catalog.ColumnMeta, bool)) map[string][]catalog.ColumnMeta {
	if a == nil || !a.HasKind(googlesql.ASTNodeKindAstTvf) {
		return nil
	}

	var out map[string][]catalog.ColumnMeta

	for i := range a.Nodes {
		id := uint32(i)
		name := a.Nodes[id].FirstChild
		if a.Kind(id) != googlesql.ASTNodeKindAstTvf || name == InvalidNode || a.Kind(name) != googlesql.ASTNodeKindAstPathExpression {
			continue
		}

		key := strings.ToUpper(strings.Join(a.PathParts(name), "."))
		for _, path := range tvfTableArgPaths(a, id) {
			if cols, ok := columns(path); ok {
				if out == nil {
					out = make(map[string][]catalog.ColumnMeta)
				}

				out[key] = appendNewColumns(out[key], cols)
			}
		}
	}

	return out
}

// tvfTableArgPaths returns the table paths of the TABLE arguments of the TVF
// call id.
func tvfTableArgPaths(a *FlatAST, id uint32) [][]string {
	var out [][]string

	for arg := a.Nodes[id].FirstChild; arg != InvalidNode; arg = a.Nodes[arg].NextSibling {
		clause := a.Nodes[arg].FirstChild
		if a.Kind(arg) != googlesql.ASTNodeKindAstTvfArgument || clause == InvalidNode ||
			a.Kind(clause) != googlesql.ASTNodeKindAstTableClause {
			continue
		}

		if path := a.Nodes[clause].FirstChild; path != InvalidNode && a.Kind(path) == googlesql.ASTNodeKindAstPathExpression {
			out = append(out, a.PathParts(path))
		}
	}

	return out
}

func appendNewColumns(dst, add []catalog.ColumnMeta) []catalog.ColumnMeta {
	for _, col := range add {
		dup := false
		for _, have := range dst {
			if strings.EqualFold(have.Name, col.Name) {
				dup = true

				break
			}
		}

		if !dup {
			dst = append(dst, col)
		}
	}

	return dst
}
