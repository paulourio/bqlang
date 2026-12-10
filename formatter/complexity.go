package formatter

import (
	"sort"
	"strings"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/extensions"
)

func isSimpleType(tree *treeCache, n googlesql.ASTTypeNode) bool {
	if !nodeDefined(n) {
		return true
	}

	switch tree.kind(n) {
	case googlesql.ASTNodeKindAstArrayType,
		googlesql.ASTNodeKindAstStructType,
		googlesql.ASTNodeKindAstRangeType,
		googlesql.ASTNodeKindAstMapType,
		googlesql.ASTNodeKindAstFunctionType:
		return false
	case googlesql.ASTNodeKindAstSimpleType:
		if b, ok := n.(*googlesql.ASTSimpleType); ok {
			tp, _ := b.TypeParameters()

			return !nodeDefined(tp)
		}

		return true
	default:
		return true
	}
}

const maxComplexityDepth = 512

// isSimpleExpr determines whether an expression fits cleanly on a single line.
func (p *printer) isSimpleExpr(n googlesql.ASTExpressionNode) bool {
	if !nodeDefined(n) || isSimpleAtomKind(p.tree.kind(n)) {
		return true
	}

	if p.exprCheckDepth >= maxComplexityDepth {
		return false
	}

	p.exprCheckDepth++
	defer func() { p.exprCheckDepth-- }()

	switch b := n.(type) {
	case *googlesql.ASTAndExpr:
		return p.isSimpleAndExpr(b)
	case *googlesql.ASTOrExpr:
		return p.isSimpleOrExpr(b)
	case *googlesql.ASTBytesLiteral, *googlesql.ASTStringLiteral:
		return !strings.ContainsAny(p.nodeInput(n), "\r\n")
	case *googlesql.ASTExtractExpression:
		lhs, _ := b.LhsExpr()
		rhs, _ := b.RhsExpr()

		return p.isSimpleExpr(lhs) && p.isSimpleExpr(rhs)
	case *googlesql.ASTBinaryExpression:
		lhs, rhs := p.tree.binaryOperands(b)

		return p.isSimpleExpr2(lhs) && p.isSimpleExpr(rhs)
	case *googlesql.ASTConcatExpr:
		ops := selectChildrenOfType[googlesql.ASTExpressionNode](p.tree, n)

		return p.areSimpleExprs2(ops)
	case *googlesql.ASTUnaryExpression:
		op, _ := b.Operand()

		return p.isSimpleExpr2(op)
	case *googlesql.ASTIntervalExpr:
		val, _ := b.IntervalValue()

		return p.isSimpleExpr2(val)
	case *googlesql.ASTFunctionCall:
		return p.isSimpleFunctionCall(b, 4)
	case *googlesql.ASTCastExpression:
		return p.isSimpleCast(b)
	case *googlesql.ASTNamedArgument:
		expr, _ := b.Expr()

		return p.isSimpleExpr2(expr)
	case *googlesql.ASTExpressionWithAlias:
		expr, _ := b.Expression()

		return p.isSimpleExpr2(expr)
	default:
		return false
	}
}

// isSimpleCast reports whether a CAST or SAFE_CAST converts a simple operand
// to a scalar type without a FORMAT clause, as in CAST(x AS FLOAT64).
func (p *printer) isSimpleCast(n *googlesql.ASTCastExpression) bool {
	expr, _ := n.Expr()
	typ, _ := n.Type()
	fc, _ := n.Format()

	return !nodeDefined(fc) && isScalarType(p.tree, typ) && p.isSimpleExpr2(expr)
}

// isScalarType reports whether a type names a scalar, with or without type
// parameters: INT64, STRING(10) and NUMERIC(10, 2) are scalar; ARRAY, STRUCT,
// RANGE, MAP and function types are not.
func isScalarType(tree *treeCache, n googlesql.ASTTypeNode) bool {
	return nodeDefined(n) && tree.kind(n) == googlesql.ASTNodeKindAstSimpleType
}

func isSimpleAtomKind(k googlesql.ASTNodeKind) bool {
	switch k {
	case googlesql.ASTNodeKindAstPathExpression,
		googlesql.ASTNodeKindAstStar,
		googlesql.ASTNodeKindAstBignumericLiteral,
		googlesql.ASTNodeKindAstBooleanLiteral,
		googlesql.ASTNodeKindAstDateOrTimeLiteral,
		googlesql.ASTNodeKindAstFloatLiteral,
		googlesql.ASTNodeKindAstIntLiteral,
		googlesql.ASTNodeKindAstJsonLiteral,
		googlesql.ASTNodeKindAstNullLiteral,
		googlesql.ASTNodeKindAstNumericLiteral,
		googlesql.ASTNodeKindAstParameterExpr,
		googlesql.ASTNodeKindAstSystemVariableExpr,
		googlesql.ASTNodeKindAstIdentifier,
		googlesql.ASTNodeKindAstDefaultLiteral,
		googlesql.ASTNodeKindAstMaxLiteral,
		googlesql.ASTNodeKindAstInputTableArgument,
		googlesql.ASTNodeKindAstSequenceArg:
		return true
	default:
		return false
	}
}

// isSimpleExpr2 applies a stricter single-line complexity check for nested operands.
func (p *printer) isSimpleExpr2(n googlesql.ASTExpressionNode) bool {
	if !nodeDefined(n) {
		return true
	}

	k := p.tree.kind(n)
	if isSimpleAtomKind(k) {
		return true
	}

	if p.exprCheckDepth >= maxComplexityDepth {
		return false
	}

	p.exprCheckDepth++
	defer func() { p.exprCheckDepth-- }()

	switch k {
	case googlesql.ASTNodeKindAstBytesLiteral, googlesql.ASTNodeKindAstStringLiteral:
		return !strings.ContainsAny(p.nodeInput(n), "\r\n")
	case googlesql.ASTNodeKindAstBinaryExpression, googlesql.ASTNodeKindAstConcatExpr:
		parent := p.tree.parent(n)
		if nodeDefined(parent) && isBinaryOrConcatKind(p.tree.kind(parent)) {
			return false
		}

		return p.hasSimpleOperands(n)
	case googlesql.ASTNodeKindAstUnaryExpression:
		if e, ok := n.(*googlesql.ASTUnaryExpression); ok {
			op, _ := e.Operand()

			return p.isSimpleExpr2(op)
		}
	case googlesql.ASTNodeKindAstFunctionCall:
		if f, ok := n.(*googlesql.ASTFunctionCall); ok {
			return p.isSimpleFunctionCall(f, 2)
		}
	default:
		return false
	}

	return false
}

// hasSimpleOperands reports whether every operand of an operator chain is
// simple. Nested binary, concatenation and unary operators are looked
// through, so x + y * z is judged by x, y and z alone.
func (p *printer) hasSimpleOperands(n googlesql.ASTExpressionNode) bool {
	if p.exprCheckDepth >= maxComplexityDepth {
		return false
	}

	p.exprCheckDepth++
	defer func() { p.exprCheckDepth-- }()

	switch b := n.(type) {
	case *googlesql.ASTBinaryExpression:
		lhs, rhs := p.tree.binaryOperands(b)

		return p.hasSimpleOperands(lhs) && p.hasSimpleOperands(rhs)
	case *googlesql.ASTConcatExpr:
		return allMatch(selectChildrenOfType[googlesql.ASTExpressionNode](p.tree, n), p.hasSimpleOperands)
	case *googlesql.ASTUnaryExpression:
		op, _ := b.Operand()

		return p.hasSimpleOperands(op)
	default:
		return p.isSimpleExpr2(n)
	}
}

func (p *printer) isSimpleFunctionCall(n *googlesql.ASTFunctionCall, maxArgs int) bool {
	f := p.tree.facts(n)
	if f == nil {
		return p.computeSimpleFunctionCall(n, maxArgs)
	}

	var knowBit factMask
	var valBit factFlags

	switch maxArgs {
	case 2:
		knowBit, valBit = knowSimpleCall2, flagSimpleCall2
	case 4:
		knowBit, valBit = knowSimpleCall4, flagSimpleCall4
	default:
		return p.computeSimpleFunctionCall(n, maxArgs)
	}

	if f.known&knowBit != 0 {
		return f.flags&valBit != 0
	}

	v := p.computeSimpleFunctionCall(n, maxArgs)
	if v {
		f.flags |= valBit
	}

	f.known |= knowBit

	return v
}

func (p *printer) spanHasLineComment(n googlesql.ASTNode) bool {
	if !p.hasComments() || !nodeDefined(n) {
		return false
	}

	start, end := p.tree.span(n)

	return p.rangeHasLineComment(start, end)
}

func (p *printer) rangeHasLineComment(start, end int) bool {
	if !p.hasComments() || end <= start {
		return false
	}

	comms := p.fmt.comments.comments
	idx := sort.Search(len(comms), func(i int) bool {
		return comms[i].Start >= start
	})
	for i := idx; i < len(comms); i++ {
		if comms[i].Start >= end {
			break
		}
		if isLineCommentKind(comms[i].Kind) {
			return true
		}
	}

	return false
}

func (p *printer) computeSimpleFunctionCall(n *googlesql.ASTFunctionCall, maxArgs int) bool {
	args := functionCallArgs(p.tree, n)
	if len(args) > maxArgs {
		return false
	}

	mods := p.tree.funcCallInfo(n).mods

	return mods.count() <= 1 &&
		p.areSimpleExprs2(args) &&
		!p.hasComplexFunctionModifier(mods) &&
		!p.spanHasLineComment(n)
}

func isBinaryOrConcatKind(k googlesql.ASTNodeKind) bool {
	return k == googlesql.ASTNodeKindAstBinaryExpression || k == googlesql.ASTNodeKindAstConcatExpr
}

func (p *printer) isSimpleAndExpr(n *googlesql.ASTAndExpr) bool {
	conjuncts := selectChildrenOfType[googlesql.ASTExpressionNode](p.tree, n)

	parent := p.tree.parent(n)
	if nodeDefined(parent) {
		switch p.tree.kind(parent) {
		case googlesql.ASTNodeKindAstMergeStatement,
			googlesql.ASTNodeKindAstMergeWhenClause,
			googlesql.ASTNodeKindAstDeleteStatement,
			googlesql.ASTNodeKindAstUpdateStatement:
			return false
		case googlesql.ASTNodeKindAstWhereClause:
			if p.tree.kind(p.tree.parent(parent)) != googlesql.ASTNodeKindAstFunctionCall {
				return false
			}
		default:
			// Continue complexity check.
		}
	}

	return len(conjuncts) <= 4 && p.areSimpleExprs2(conjuncts)
}

func (p *printer) isSimpleOrExpr(n *googlesql.ASTOrExpr) bool {
	disjuncts := selectChildrenOfType[googlesql.ASTExpressionNode](p.tree, n)

	parent := p.tree.parent(n)
	if nodeDefined(parent) {
		switch p.tree.kind(parent) {
		case googlesql.ASTNodeKindAstMergeStatement, googlesql.ASTNodeKindAstMergeWhenClause:
			return false
		default:
			// Continue complexity check.
		}
	}

	return len(disjuncts) <= 4 && p.areSimpleExprs2(disjuncts)
}

func isSimpleColumnSchema(tree *treeCache, n googlesql.ASTColumnSchemaNode) bool {
	return isSimpleColumnSchemaDepth(tree, n, 0)
}

func isSimpleColumnSchemaDepth(tree *treeCache, n googlesql.ASTColumnSchemaNode, depth int) bool {
	if !nodeDefined(n) {
		return true
	}

	if depth >= maxComplexityDepth {
		return false
	}

	switch tree.kind(n) {
	case googlesql.ASTNodeKindAstArrayColumnSchema,
		googlesql.ASTNodeKindAstRangeColumnSchema,
		googlesql.ASTNodeKindAstStructColumnSchema:
		if tree.numChildren(n) > 1 {
			return false
		}

		return isSimpleColumnSchema2Depth(tree, tree.child(n, 0), depth+1)
	case googlesql.ASTNodeKindAstInferredTypeColumnSchema, googlesql.ASTNodeKindAstMapColumnSchema:
		return false
	case googlesql.ASTNodeKindAstSimpleColumnSchema:
		return true
	default:
		return false
	}
}

func isSimpleColumnSchema2Depth(tree *treeCache, n googlesql.ASTNode, depth int) bool {
	if !nodeDefined(n) || depth >= maxComplexityDepth {
		return false
	}

	switch cs := n.(type) {
	case *googlesql.ASTArrayColumnSchema,
		*googlesql.ASTRangeColumnSchema,
		*googlesql.ASTMapColumnSchema,
		*googlesql.ASTInferredTypeColumnSchema:
		return false
	case *googlesql.ASTSimpleColumnSchema:
		return true
	case *googlesql.ASTStructColumnField:
		schema, _ := cs.Schema()

		return isSimpleColumnSchemaDepth(tree, schema, depth+1)
	case *googlesql.ASTStructColumnSchema:
		if tree.numChildren(n) > 1 {
			return false
		}

		return isSimpleColumnSchema2Depth(tree, tree.child(cs, 0), depth+1)
	default:
		return false
	}
}

// maybeSingleLineColumns inspects a SELECT to determine whether its columns may
// be rendered on a single line.
func (p *printer) maybeSingleLineColumns(n *googlesql.ASTSelect, sl *googlesql.ASTSelectList) bool {
	if !nodeDefined(sl) {
		return false
	}

	cols := p.tree.selectColumns(sl)
	if len(cols) > p.fmt.opts.MaxColumnsForSingleLineSelect {
		return false
	}

	if p.hasComments() {
		_, e := p.tree.span(n)
		if e > 0 {
			if lhs, _ := extensions.SplitComments(p.fmt.comments.comments, e-1); len(lhs) > 0 {
				return false
			}
		}
	}

	functions := 0
	aliases := 0

	for _, c := range cols {
		parts := p.tree.selectColumnParts(c)
		if !nodeDefined(parts.expr) {
			continue
		}

		if p.tree.kind(parts.expr) == googlesql.ASTNodeKindAstFunctionCall {
			functions++
		}

		if nodeDefined(parts.alias) {
			aliases++
		}

		if functions > 1 || aliases > 1 || !p.isSimpleExpr2(parts.expr) {
			return false
		}
	}

	return true
}

func (p *printer) areAlignable(exprs []googlesql.ASTExpressionNode) bool {
	return allMatch(exprs, func(e googlesql.ASTExpressionNode) bool {
		switch p.tree.kind(e) {
		case googlesql.ASTNodeKindAstBinaryExpression, googlesql.ASTNodeKindAstConcatExpr:
			return p.isSimpleExpr(e)
		case googlesql.ASTNodeKindAstUnaryExpression:
			return true
		default:
			return false
		}
	})
}

func isSimpleFunctionParameters(tree *treeCache, params *googlesql.ASTFunctionParameters, maxParams int) bool {
	if !nodeDefined(params) {
		return true
	}

	if maxParams <= 0 {
		maxParams = 2
	}

	entries := selectChildrenOfType[*googlesql.ASTFunctionParameter](tree, params)

	return len(entries) <= maxParams && areSimpleFunctionParameters(tree, entries)
}

func areSimpleFunctionParameters(tree *treeCache, params []*googlesql.ASTFunctionParameter) bool {
	return allMatch(params, func(param *googlesql.ASTFunctionParameter) bool {
		if typ, _ := param.Type(); nodeDefined(typ) {
			return isSimpleType(tree, typ)
		}

		tpt, _ := param.TemplatedParameterType()

		return nodeDefined(tpt)
	})
}

func areSimpleTVFSchemaColumns(tree *treeCache, cols []*googlesql.ASTTVFSchemaColumn) bool {
	return allMatch(cols, func(c *googlesql.ASTTVFSchemaColumn) bool {
		typ, _ := c.Type()

		return isSimpleType(tree, typ)
	})
}

func (p *printer) isSimpleOptionsList(n *googlesql.ASTOptionsList) bool {
	entries := selectChildrenOfType[*googlesql.ASTOptionsEntry](p.tree, n)

	return allMatch(entries, func(e *googlesql.ASTOptionsEntry) bool {
		val, _ := e.Value()

		return p.isSimpleExpr(val)
	})
}

func (p *printer) isSimplePivotExpressionList(n *googlesql.ASTPivotExpressionList) bool {
	exprs := selectChildrenOfType[*googlesql.ASTPivotExpression](p.tree, n)

	return allMatch(exprs, func(a *googlesql.ASTPivotExpression) bool {
		expr, _ := a.Expression()
		alias, _ := a.Alias()

		return p.isSimpleExpr(expr) && !nodeDefined(alias)
	})
}

func (p *printer) isSimplePivotValueList(n *googlesql.ASTPivotValueList) bool {
	if !nodeDefined(n) {
		return true
	}

	exprs := selectChildrenOfType[*googlesql.ASTPivotValue](p.tree, n)

	return allMatch(exprs, func(a *googlesql.ASTPivotValue) bool {
		val, _ := a.Value()
		alias, _ := a.Alias()

		return p.isSimpleExpr(val) && !nodeDefined(alias)
	})
}

func (p *printer) areSimpleStructConstructorArgs(args []*googlesql.ASTStructConstructorArg) bool {
	return allMatch(args, func(a *googlesql.ASTStructConstructorArg) bool {
		expr, _ := a.Expression()

		return p.isSimpleExpr(expr)
	})
}

func (p *printer) areSimpleNewConstructorArgs(args []*googlesql.ASTNewConstructorArg) bool {
	return allMatch(args, func(a *googlesql.ASTNewConstructorArg) bool {
		expr, _ := a.Expression()

		return p.isSimpleExpr(expr)
	})
}

func areSimpleStructFields(tree *treeCache, fields []*googlesql.ASTStructField) bool {
	return allMatch(fields, func(f *googlesql.ASTStructField) bool {
		typ, _ := f.Type()

		return isSimpleType(tree, typ)
	})
}

func (p *printer) areSimpleTVFArguments(args []*googlesql.ASTTVFArgument) bool {
	return allMatch(args, p.isSimpleTVFArgument)
}

func isSimpleUnpivotInItemList(tree *treeCache, n *googlesql.ASTUnpivotInItemList) bool {
	items := selectChildrenOfType[*googlesql.ASTUnpivotInItem](tree, n)

	return allMatch(items, func(item *googlesql.ASTUnpivotInItem) bool {
		alias, _ := item.Alias()

		return !nodeDefined(alias)
	})
}

func (p *printer) isSimpleTVFArgument(n *googlesql.ASTTVFArgument) bool {
	if expr, _ := n.Expr(); nodeDefined(expr) && !p.isSimpleExpr(expr) {
		return false
	}

	if tc, _ := n.TableClause(); nodeDefined(tc) {
		return false
	}

	if mc, _ := n.ModelClause(); nodeDefined(mc) {
		return false
	}

	if cc, _ := n.ConnectionClause(); nodeDefined(cc) {
		return false
	}

	if desc, _ := n.Descriptor(); nodeDefined(desc) {
		return false
	}

	return true
}

func (p *printer) areSimpleExprs(exprs []googlesql.ASTExpressionNode) bool {
	return allMatch(exprs, p.isSimpleExpr)
}

func (p *printer) areSimpleExprs2(exprs []googlesql.ASTExpressionNode) bool {
	return allMatch(exprs, p.isSimpleExpr2)
}

// callModifiers holds the optional parts of a function call that follow
// its arguments. Each is one parser call to read, and a call is checked for
// simplicity and then printed, so they are read once for each and passed
// along.
type callModifiers struct {
	nullHandling googlesql.ASTFunctionCallEnums_NullHandlingModifier
	where        *googlesql.ASTWhereClause
	havingMod    *googlesql.ASTHavingModifier
	groupBy      *googlesql.ASTGroupBy
	having       *googlesql.ASTHaving
	clamped      *googlesql.ASTClampedBetweenModifier
	withReport   *googlesql.ASTWithReportModifier
	orderBy      *googlesql.ASTOrderBy
	limitOffset  *googlesql.ASTLimitOffset
}

func readCallModifiers(n *googlesql.ASTFunctionCall) callModifiers {
	var m callModifiers

	m.nullHandling, _ = n.NullHandlingModifier()
	m.where, _ = n.WhereExpr()
	m.havingMod, _ = n.HavingModifier()
	m.groupBy, _ = n.GroupBy()
	m.having, _ = n.HavingExpr()
	m.clamped, _ = n.ClampedBetweenModifier()
	m.withReport, _ = n.WithReportModifier()
	m.orderBy, _ = n.OrderBy()
	m.limitOffset, _ = n.LimitOffset()

	return m
}

// count returns how many modifiers the call has.
func (m callModifiers) count() int {
	elems := 0

	if m.nullHandling != googlesql.ASTFunctionCallEnums_NullHandlingModifierDefaultNullHandling {
		elems++
	}

	for _, mod := range [...]googlesql.ASTNode{
		m.havingMod, m.clamped, m.orderBy, m.limitOffset, m.groupBy, m.where, m.having, m.withReport,
	} {
		if nodeDefined(mod) {
			elems++
		}
	}

	return elems
}

func (p *printer) hasComplexFunctionModifier(m callModifiers) bool {
	if we := m.where; nodeDefined(we) {
		if expr, _ := we.Expression(); !p.isSimpleExpr(expr) {
			return true
		}
	}

	if he := m.having; nodeDefined(he) {
		if expr, _ := he.Expression(); !p.isSimpleExpr(expr) {
			return true
		}
	}

	if gb := m.groupBy; nodeDefined(gb) && p.isComplexGroupByModifier(gb) {
		return true
	}

	if wr := m.withReport; nodeDefined(wr) {
		if ol, _ := wr.OptionsList(); nodeDefined(ol) {
			entries := selectChildrenOfType[*googlesql.ASTOptionsEntry](p.tree, ol)
			if len(entries) > 1 || !p.isSimpleOptionsList(ol) {
				return true
			}
		}
	}

	return false
}

func (p *printer) isComplexGroupByModifier(gb *googlesql.ASTGroupBy) bool {
	items := selectChildrenOfType[*googlesql.ASTGroupingItem](p.tree, gb)
	if len(items) > 4 {
		return true
	}

	for _, item := range items {
		if gsl, _ := item.GroupingSetList(); nodeDefined(gsl) {
			return true
		}

		if expr, _ := item.Expression(); nodeDefined(expr) && !p.isSimpleExpr(expr) {
			return true
		}
	}

	return false
}

func countWindowSpecElems(n *googlesql.ASTWindowSpecification) int {
	if !nodeDefined(n) {
		return 0
	}

	elems := 0

	if wn, _ := n.BaseWindowName(); nodeDefined(wn) {
		elems++
	}

	if pb, _ := n.PartitionBy(); nodeDefined(pb) {
		elems++
	}

	if ob, _ := n.OrderBy(); nodeDefined(ob) {
		elems++
	}

	if wf, _ := n.WindowFrame(); nodeDefined(wf) {
		elems++
	}

	return elems
}
