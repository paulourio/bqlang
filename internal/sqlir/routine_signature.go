package sqlir

import (
	"slices"
	"strings"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/syntax"
)

// RoutineFromDeclaration reads the routine that a CREATE FUNCTION, CREATE
// TABLE FUNCTION or CREATE PROCEDURE statement declares from its parse tree,
// for a statement whose analysis failed: later calls then resolve against
// the declared signature instead of reporting the routine as missing.
//
// declared analyzes a declared type. A parameter whose type does not analyze
// is taken as ANY TYPE, a function without a RETURNS type that analyzes is
// opaque, and a table function without a RETURNS TABLE schema forwards its
// input like one with ANY TABLE arguments. ok is false for other statements.
func RoutineFromDeclaration(a *FlatAST, declared func(name, typeSQL string) (catalog.ColumnMeta, bool)) (catalog.ScriptRoutine, bool) {
	if a == nil || len(a.Nodes) == 0 {
		return catalog.ScriptRoutine{}, false
	}

	const root = uint32(0)

	var (
		r      catalog.ScriptRoutine
		params uint32
	)

	switch a.Kind(root) {
	case googlesql.ASTNodeKindAstCreateFunctionStatement, googlesql.ASTNodeKindAstCreateTableFunctionStatement:
		decl := a.Nodes[root].FirstChild
		if decl == InvalidNode || a.Kind(decl) != googlesql.ASTNodeKindAstFunctionDeclaration {
			return catalog.ScriptRoutine{}, false
		}

		name := a.Nodes[decl].FirstChild
		if name == InvalidNode || a.Kind(name) != googlesql.ASTNodeKindAstPathExpression {
			return catalog.ScriptRoutine{}, false
		}

		r.Name = a.PathParts(name)
		params = a.Nodes[name].NextSibling
		r.Kind = functionKind(a, root, decl)
		readReturns(a, decl, &r, declared)
	case googlesql.ASTNodeKindAstCreateProcedureStatement:
		name := a.Nodes[root].FirstChild
		if name == InvalidNode || a.Kind(name) != googlesql.ASTNodeKindAstPathExpression {
			return catalog.ScriptRoutine{}, false
		}

		r.Kind = catalog.RoutineProcedure
		r.Name = a.PathParts(name)
		params = a.Nodes[name].NextSibling
	default:
		return catalog.ScriptRoutine{}, false
	}

	if params != InvalidNode && a.Kind(params) == googlesql.ASTNodeKindAstFunctionParameters {
		r.Args = declaredArgs(a, params, declared)
	}

	return r, len(r.Name) > 0
}

// functionKind tells a table function, an aggregate function and a scalar
// function apart.
func functionKind(a *FlatAST, root, decl uint32) catalog.RoutineKind {
	if a.Kind(root) == googlesql.ASTNodeKindAstCreateTableFunctionStatement {
		return catalog.RoutineTableFunction
	}

	// The parse tree does not mark AGGREGATE; it precedes the declaration.
	head := a.SQL[a.Nodes[root].Start:a.Nodes[decl].Start]
	if slices.Contains(strings.Fields(strings.ToUpper(head)), "AGGREGATE") {
		return catalog.RoutineAggregateFunction
	}

	return catalog.RoutineScalarFunction
}

// readReturns fills the RETURNS type of a function or the RETURNS TABLE
// schema of a table function, from the node after the declaration.
func readReturns(a *FlatAST, decl uint32, r *catalog.ScriptRoutine, declared func(string, string) (catalog.ColumnMeta, bool)) {
	ret := a.Nodes[decl].NextSibling
	if ret == InvalidNode {
		return
	}

	if a.Kind(ret) == googlesql.ASTNodeKindAstTvfSchema {
		var cols []catalog.ColumnMeta

		for c := a.Nodes[ret].FirstChild; c != InvalidNode; c = a.Nodes[c].NextSibling {
			name, typ := namedTypeChild(a, c)
			col, ok := declared(name, typ)
			if !ok || name == "" {
				return
			}

			cols = append(cols, col)
		}

		r.Columns = cols

		return
	}

	if r.Kind != catalog.RoutineTableFunction && isTypeNode(a.Kind(ret)) {
		if col, ok := declared("", a.Text(ret)); ok {
			r.Returns = &col
		}
	}
}

func declaredArgs(a *FlatAST, params uint32, declared func(string, string) (catalog.ColumnMeta, bool)) []catalog.RoutineArg {
	var args []catalog.RoutineArg

	for p := a.Nodes[params].FirstChild; p != InvalidNode; p = a.Nodes[p].NextSibling {
		if a.Kind(p) != googlesql.ASTNodeKindAstFunctionParameter {
			continue
		}

		name, typ := namedTypeChild(a, p)
		arg := catalog.RoutineArg{Name: name}
		upper := strings.ToUpper(strings.Join(strings.Fields(typ), " "))

		switch {
		case upper == "ANY TABLE" || strings.HasPrefix(upper, "TABLE<") || strings.HasPrefix(upper, "TABLE <"):
			arg.IsTable = true
		case upper == "ANY TYPE" || typ == "":
		default:
			if col, ok := declared(name, typ); ok {
				arg.Type = &col
			}
		}

		args = append(args, arg)
	}

	return args
}

// namedTypeChild returns the identifier and the type text of a parameter or
// a schema column.
func namedTypeChild(a *FlatAST, id uint32) (string, string) {
	var name, typ string

	for c := a.Nodes[id].FirstChild; c != InvalidNode; c = a.Nodes[c].NextSibling {
		switch k := a.Kind(c); {
		case k == googlesql.ASTNodeKindAstIdentifier && name == "":
			if p := a.Payload(c); p != "" {
				name = p
			} else {
				name, _ = syntax.UnquoteBacktick(a.Text(c))
			}
		case isTypeNode(k) || k == googlesql.ASTNodeKindAstTemplatedParameterType || k == googlesql.ASTNodeKindAstTvfSchema:
			typ = a.Text(c)
		default:
		}
	}

	return name, typ
}

func isTypeNode(k googlesql.ASTNodeKind) bool {
	switch k {
	case googlesql.ASTNodeKindAstSimpleType, googlesql.ASTNodeKindAstArrayType, googlesql.ASTNodeKindAstStructType,
		googlesql.ASTNodeKindAstRangeType:
		return true
	default:
		return false
	}
}
