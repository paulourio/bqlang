package rules

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/formatter"
	"github.com/paulourio/bqlang/internal/sqlir"
)

// m3BQPerfRuleBindings returns the BQP008-BQP020 deep BigQuery performance rules.
func m3BQPerfRuleBindings() []RuleBinding {
	return []RuleBinding{
		{
			Code:      "BQP008",
			CheckStmt: checkBQP008,
		},
		{
			Code:     "BQP009",
			ASTKinds: []googlesql.ASTNodeKind{googlesql.ASTNodeKindAstJoin},
			CheckASTNode: func(ctx *ASTContext, nodeIdx uint32) {
				checkBQP009Node(ctx, nodeIdx)
			},
		},
		{
			Code:     "BQP010",
			ASTKinds: []googlesql.ASTNodeKind{googlesql.ASTNodeKindAstJoin},
			CheckASTNode: func(ctx *ASTContext, nodeIdx uint32) {
				checkBQP010Node(ctx, nodeIdx)
			},
		},
		{
			Code:      "BQP011",
			CheckStmt: checkBQP011,
		},
		{
			Code: "BQP012",
			ASTKinds: []googlesql.ASTNodeKind{
				googlesql.ASTNodeKindAstSimpleType,
				googlesql.ASTNodeKindAstSimpleColumnSchema,
			},
			CheckASTNode: func(ctx *ASTContext, nodeIdx uint32) {
				checkBQP012Node(ctx, nodeIdx)
			},
		},
		{
			Code:     "BQP013",
			ASTKinds: []googlesql.ASTNodeKind{googlesql.ASTNodeKindAstFunctionCall},
			CheckASTNode: func(ctx *ASTContext, nodeIdx uint32) {
				checkBQP013Node(ctx, nodeIdx)
			},
		},
		{
			Code:          "BQP016",
			ASTKinds:      []googlesql.ASTNodeKind{googlesql.ASTNodeKindAstCreateTableStatement},
			RequiredKinds: []googlesql.ASTNodeKind{googlesql.ASTNodeKindAstPartitionBy},
			CheckASTNode: func(ctx *ASTContext, nodeIdx uint32) {
				checkBQP016Node(ctx, nodeIdx)
			},
		},
		{
			Code:     "BQP017",
			ASTKinds: []googlesql.ASTNodeKind{googlesql.ASTNodeKindAstClusterBy},
			CheckASTNode: func(ctx *ASTContext, nodeIdx uint32) {
				checkBQP017Node(ctx, nodeIdx)
			},
		},
		{
			Code:          "BQP018",
			ASTKinds:      []googlesql.ASTNodeKind{googlesql.ASTNodeKindAstTablePathExpression},
			RequiredKinds: []googlesql.ASTNodeKind{googlesql.ASTNodeKindAstUnnestExpression},
			CheckASTNode: func(ctx *ASTContext, nodeIdx uint32) {
				checkBQP018Node(ctx, nodeIdx)
			},
		},
		{
			Code: "BQP019",
			ASTKinds: []googlesql.ASTNodeKind{
				googlesql.ASTNodeKindAstOnClause,
				googlesql.ASTNodeKindAstMergeStatement,
			},
			CheckASTNode: func(ctx *ASTContext, nodeIdx uint32) {
				checkBQP019Node(ctx, nodeIdx)
			},
		},
		{
			Code:     "BQP020",
			ASTKinds: []googlesql.ASTNodeKind{googlesql.ASTNodeKindAstDeleteStatement},
			CheckASTNode: func(ctx *ASTContext, nodeIdx uint32) {
				checkBQP020Node(ctx, nodeIdx)
			},
		},
	}
}

// --- Shared AST helpers for the M3 performance pack ---

// typeNodeName returns the uppercased single-part type name of an
// ASTSimpleType or ASTSimpleColumnSchema node, or "" when the type is
// qualified, templated, or absent.
func typeNodeName(a *sqlir.FlatAST, typeID uint32) string {
	pathID := a.ChildByKind(typeID, googlesql.ASTNodeKindAstPathExpression)
	if pathID == sqlir.InvalidNode {
		return ""
	}

	parts := a.PathParts(pathID)
	if len(parts) != 1 {
		return ""
	}

	return strings.ToUpper(parts[0])
}

// isBoolLiteral reports whether id is a boolean literal with the given value.
func isBoolLiteral(a *sqlir.FlatAST, id uint32, want bool) bool {
	if a.Kind(id) != googlesql.ASTNodeKindAstBooleanLiteral {
		return false
	}

	return strings.EqualFold(strings.TrimSpace(a.Payload(id)), strconv.FormatBool(want))
}

// columnRefHead returns the lowercased first identifier of a column
// reference path, and whether the path is qualified (more than one part).
func columnRefHead(a *sqlir.FlatAST, pathID uint32) (head string, qualified bool) {
	parts := a.PathParts(pathID)
	if len(parts) == 0 {
		return "", false
	}

	return strings.ToLower(parts[0]), len(parts) > 1
}

// isFunctionNamePath reports whether pathID is the callee of a function call.
func isFunctionNamePath(a *sqlir.FlatAST, pathID uint32) bool {
	p := a.Nodes[pathID].Parent

	return p != sqlir.InvalidNode &&
		(a.Kind(p) == googlesql.ASTNodeKindAstFunctionCall || a.Kind(p) == googlesql.ASTNodeKindAstTvf) &&
		a.Nodes[p].FirstChild == pathID
}

// isDatePartArg reports whether pathID is a date/time part keyword passed as
// a function argument, as in DATE_TRUNC(d, MONTH), rather than a column.
func isDatePartArg(a *sqlir.FlatAST, pathID uint32) bool {
	p := a.Nodes[pathID].Parent
	if p == sqlir.InvalidNode || a.Kind(p) != googlesql.ASTNodeKindAstFunctionCall || a.Nodes[p].FirstChild == pathID {
		return false
	}

	parts := a.PathParts(pathID)

	return len(parts) == 1 && isDatePartName(parts[0])
}

// isDatePartName reports whether name is a date/time part keyword that
// parses as a path argument, as in DATE_TRUNC(d, MONTH).
func isDatePartName(name string) bool {
	switch strings.ToUpper(name) {
	case "MICROSECOND", "MILLISECOND", "SECOND", "MINUTE", "HOUR", "DAY", "DAYOFWEEK", "DAYOFYEAR",
		"WEEK", "ISOWEEK", "MONTH", "QUARTER", "YEAR", "ISOYEAR", "DATE", "TIME", "DATETIME":
		return true
	default:
		return false
	}
}

// exprColumnRefs collects column-reference path expressions inside rootID,
// skipping function names, type names, and nested subqueries or lambdas.
func exprColumnRefs(a *sqlir.FlatAST, rootID uint32) []uint32 {
	var out []uint32
	end := a.Nodes[rootID].SubtreeEnd
	for i := rootID; i < end; {
		switch a.Kind(i) {
		case googlesql.ASTNodeKindAstExpressionSubquery,
			googlesql.ASTNodeKindAstQuery,
			googlesql.ASTNodeKindAstLambda,
			googlesql.ASTNodeKindAstSimpleType,
			googlesql.ASTNodeKindAstArrayType,
			googlesql.ASTNodeKindAstStructType,
			googlesql.ASTNodeKindAstWindowSpecification:
			i = a.Nodes[i].SubtreeEnd

			continue
		case googlesql.ASTNodeKindAstPathExpression:
			if !isFunctionNamePath(a, i) && !isDatePartArg(a, i) {
				out = append(out, i)
			}

			i = a.Nodes[i].SubtreeEnd

			continue
		default:
		}

		i++
	}

	return out
}

// subtreeHasKind reports whether any node of the given kinds appears inside
// rootID (inclusive).
func subtreeHasKind(a *sqlir.FlatAST, rootID uint32, kinds ...googlesql.ASTNodeKind) bool {
	end := a.Nodes[rootID].SubtreeEnd
	for i := rootID; i < end; i++ {
		if slices.Contains(kinds, a.Kind(i)) {
			return true
		}
	}

	return false
}

// andConjuncts flattens top-level AND chains of exprID into their operands
// iteratively in left-to-right source order.
func andConjuncts(a *sqlir.FlatAST, exprID uint32) []uint32 {
	if exprID == sqlir.InvalidNode {
		return nil
	}

	if a.Kind(exprID) != googlesql.ASTNodeKindAstAndExpr {
		return []uint32{exprID}
	}

	var (
		out   []uint32
		stack = []uint32{exprID}
	)
	for len(stack) > 0 {
		cur := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if a.Kind(cur) != googlesql.ASTNodeKindAstAndExpr {
			out = append(out, cur)

			continue
		}

		base := len(stack)
		for c := a.Nodes[cur].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
			stack = append(stack, c)
		}

		slices.Reverse(stack[base:])
	}

	return out
}

// binaryOperands returns the two operands of a binary expression.
func binaryOperands(a *sqlir.FlatAST, id uint32) (lhs, rhs uint32, ok bool) {
	lhs = a.Nodes[id].FirstChild
	if lhs == sqlir.InvalidNode {
		return 0, 0, false
	}

	rhs = a.Nodes[lhs].NextSibling
	if rhs == sqlir.InvalidNode {
		return 0, 0, false
	}

	return lhs, rhs, true
}

// isEquiJoinOperator reports whether a binary operator is a hashable
// equality usable as a join key.
func isEquiJoinOperator(op string) bool {
	return op == "=" || op == "IS NOT DISTINCT FROM"
}

// --- BQP012: BIGNUMERIC overuse ---

// numericMaxIntegerDigits and numericMaxScale bound the values NUMERIC
// (16 bytes) represents exactly: 29 integer digits and 9 fractional digits.
const (
	numericMaxIntegerDigits = 29
	numericMaxScale         = 9
)

func checkBQP012Node(ctx *ASTContext, nodeIdx uint32) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	name := typeNodeName(a, nodeIdx)
	if name != "BIGNUMERIC" && name != "BIGDECIMAL" {
		return
	}

	if bigNumericParamsNeedPrecision(a, nodeIdx) {
		return
	}

	ctx.Report(Finding{
		Code: "BQP012",
		Span: nodeSpan(a, nodeIdx),
		Message: fmt.Sprintf(
			"%s stores 32 bytes per value versus 16 for NUMERIC; use NUMERIC unless values need more than %d integer digits or %d decimal places",
			name, numericMaxIntegerDigits, numericMaxScale,
		),
	})
}

// bigNumericParamsNeedPrecision reports whether a parameterized
// BIGNUMERIC(P[, S]) type declares precision or scale beyond NUMERIC's range.
// Non-literal parameters are treated as a deliberate requirement.
func bigNumericParamsNeedPrecision(a *sqlir.FlatAST, typeID uint32) bool {
	paramsID := a.ChildByKind(typeID, googlesql.ASTNodeKindAstTypeParameterList)
	if paramsID == sqlir.InvalidNode {
		return false
	}

	var vals []int
	needs := false
	a.ForEachChild(paramsID, func(c uint32) bool {
		if a.Kind(c) != googlesql.ASTNodeKindAstIntLiteral {
			needs = true

			return false
		}

		v, err := strconv.Atoi(strings.TrimSpace(a.Payload(c)))
		if err != nil {
			needs = true

			return false
		}

		vals = append(vals, v)

		return true
	})

	if needs || len(vals) == 0 || len(vals) > 2 {
		return true
	}

	precision, scale := vals[0], 0
	if len(vals) == 2 {
		scale = vals[1]
	}

	return scale > numericMaxScale || precision-scale > numericMaxIntegerDigits
}

// --- BQP013: Prefer APPROX_COUNT_DISTINCT ---

func checkBQP013Node(ctx *ASTContext, nodeIdx uint32) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	n := a.Nodes[nodeIdx]
	if n.Flags&sqlir.FlagDistinct == 0 || n.Flags&sqlir.FlagChainedCall != 0 {
		return
	}

	if p := n.Parent; p != sqlir.InvalidNode && a.Kind(p) == googlesql.ASTNodeKindAstAnalyticFunctionCall {
		// APPROX_COUNT_DISTINCT does not support an OVER clause.
		return
	}

	fnName, args := functionCallNameAndArgs(a, nodeIdx)
	if fnName != "COUNT" || len(args) != 1 || !isApproxCountDistinctArg(a, args[0]) {
		return
	}

	arg := nodeSpan(a, args[0])
	sp := nodeSpan(a, nodeIdx)
	newText := formatter.FormatFunction("APPROX_COUNT_DISTINCT", ctx.PrintOpts) + "(" + ctx.StmtSQL[arg.Start:arg.End] + ")"

	ctx.Report(Finding{
		Code:    "BQP013",
		Span:    sp,
		Message: "COUNT(DISTINCT ...) shuffles every distinct value; consider APPROX_COUNT_DISTINCT (HyperLogLog++, ~1% error) for high-cardinality counts",
		Fixes: []FixSpec{{
			Description:   "Replace COUNT(DISTINCT ...) with APPROX_COUNT_DISTINCT(...)",
			Applicability: ApplicabilityUnsafe,
			Edits:         []EditSpec{{Start: sp.Start, End: sp.End, NewText: newText}},
		}},
	})
}

// isApproxCountDistinctArg reports whether argID is a plain expression that
// APPROX_COUNT_DISTINCT accepts: no STRUCT construction, star, or modifiers.
func isApproxCountDistinctArg(a *sqlir.FlatAST, argID uint32) bool {
	switch a.Kind(argID) {
	case googlesql.ASTNodeKindAstStar,
		googlesql.ASTNodeKindAstStructConstructorWithParens,
		googlesql.ASTNodeKindAstStructConstructorWithKeyword,
		googlesql.ASTNodeKindAstArrayConstructor,
		googlesql.ASTNodeKindAstNamedArgument,
		googlesql.ASTNodeKindAstHavingModifier,
		googlesql.ASTNodeKindAstOrderBy,
		googlesql.ASTNodeKindAstLimitOffset,
		googlesql.ASTNodeKindAstClampedBetweenModifier,
		googlesql.ASTNodeKindAstWithReportModifier:
		return false
	default:
		return true
	}
}

// --- BQP016: Partitioned DDL missing require_partition_filter ---

func checkBQP016Node(ctx *ASTContext, nodeIdx uint32) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	if a.Nodes[nodeIdx].Flags&sqlir.FlagTemp != 0 {
		return
	}

	partID := a.ChildByKind(nodeIdx, googlesql.ASTNodeKindAstPartitionBy)
	if partID == sqlir.InvalidNode {
		return
	}

	optsID := a.ChildByKind(nodeIdx, googlesql.ASTNodeKindAstOptionsList)
	valueID, found := optionsEntryValue(a, optsID, "require_partition_filter")
	if found {
		if !isBoolLiteral(a, valueID, false) {
			// TRUE satisfies the rule; non-literal values are left to the author.
			return
		}

		ctx.Report(Finding{
			Code:    "BQP016",
			Span:    nodeSpan(a, valueID),
			Message: "partitioned table explicitly sets require_partition_filter = FALSE; queries without a partition filter will scan every partition",
		})

		return
	}

	var fixes []FixSpec
	if edit, ok := bqp016InsertEdit(ctx, nodeIdx, optsID); ok {
		fixes = []FixSpec{{
			Description:   "Add OPTIONS(require_partition_filter = TRUE)",
			Applicability: ApplicabilityUnsafe,
			Edits:         []EditSpec{edit},
		}}
	}

	ctx.Report(Finding{
		Code:    "BQP016",
		Span:    nodeSpan(a, partID),
		Message: "partitioned table lacks OPTIONS(require_partition_filter = TRUE); queries without a partition filter will scan every partition",
		Fixes:   fixes,
	})
}

// optionsEntryValue returns the value node of OPTIONS entry key in optsID.
func optionsEntryValue(a *sqlir.FlatAST, optsID uint32, key string) (uint32, bool) {
	if optsID == sqlir.InvalidNode {
		return sqlir.InvalidNode, false
	}

	value := sqlir.InvalidNode
	found := false
	a.ForEachChild(optsID, func(entry uint32) bool {
		if a.Kind(entry) != googlesql.ASTNodeKindAstOptionsEntry {
			return true
		}

		nameID := a.Nodes[entry].FirstChild
		if nameID == sqlir.InvalidNode || !strings.EqualFold(identValue(a, nameID), key) {
			return true
		}

		value = a.Nodes[nameID].NextSibling
		found = value != sqlir.InvalidNode

		return !found
	})

	return value, found
}

func bqp016InsertEdit(ctx *ASTContext, createID, optsID uint32) (EditSpec, bool) {
	a := ctx.FlatAST
	entry := "require_partition_filter = " + formatter.FormatBool("TRUE", ctx.PrintOpts)

	if optsID != sqlir.InvalidNode {
		start := int(a.Nodes[optsID].Start)
		if start >= len(ctx.StmtSQL) || ctx.StmtSQL[start] != '(' {
			return EditSpec{}, false
		}

		text := entry
		if a.Nodes[optsID].FirstChild != sqlir.InvalidNode {
			text += ", "
		}

		return EditSpec{Start: start + 1, End: start + 1, NewText: text}, true
	}

	insertAt := -1
	a.ForEachChild(createID, func(c uint32) bool {
		switch a.Kind(c) {
		case googlesql.ASTNodeKindAstPartitionBy,
			googlesql.ASTNodeKindAstClusterBy,
			googlesql.ASTNodeKindAstWithConnectionClause,
			googlesql.ASTNodeKindAstCollate:
			insertAt = max(insertAt, int(a.Nodes[c].End))
		default:
		}

		return true
	})

	if insertAt < 0 {
		return EditSpec{}, false
	}

	text := " " + formatter.FormatKeyword("OPTIONS", ctx.PrintOpts) + " (" + entry + ")"

	return EditSpec{Start: insertAt, End: insertAt, NewText: text}, true
}

// --- BQP017: Low-cardinality leading cluster key or too many cluster columns ---

// bigQueryMaxClusterColumns is the BigQuery limit on CLUSTER BY columns.
const bigQueryMaxClusterColumns = 4

func checkBQP017Node(ctx *ASTContext, nodeIdx uint32) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	ddlID := a.Nodes[nodeIdx].Parent
	if ddlID == sqlir.InvalidNode {
		return
	}

	switch a.Kind(ddlID) {
	case googlesql.ASTNodeKindAstCreateTableStatement,
		googlesql.ASTNodeKindAstCreateMaterializedViewStatement:
	default:
		return
	}

	var keys []uint32
	a.ForEachChild(nodeIdx, func(c uint32) bool {
		keys = append(keys, c)

		return true
	})

	if len(keys) == 0 {
		return
	}

	if len(keys) > bigQueryMaxClusterColumns {
		ctx.Report(Finding{
			Code:    "BQP017",
			Span:    nodeSpan(a, nodeIdx),
			Message: fmt.Sprintf("CLUSTER BY declares %d columns; BigQuery allows at most %d clustering columns", len(keys), bigQueryMaxClusterColumns),
		})
	}

	lead := keys[0]
	if a.Kind(lead) != googlesql.ASTNodeKindAstPathExpression {
		return
	}

	parts := a.PathParts(lead)
	if len(parts) != 1 {
		return
	}

	name := parts[0]
	var reason string
	switch {
	case ddlColumnIsBool(a, ddlID, name):
		reason = "is BOOL"
	case isIndicatorColumnName(name):
		reason = "looks like a boolean indicator"
	default:
		return
	}

	ctx.Report(Finding{
		Code: "BQP017",
		Span: nodeSpan(a, lead),
		Message: fmt.Sprintf(
			"leading cluster key %s %s; a low-cardinality first key barely prunes storage blocks, so lead with a selective, frequently filtered column",
			name, reason,
		),
	})
}

// isIndicatorColumnName reports whether name follows a boolean-indicator
// naming convention (is_*, has_*, *_ind, *_flag, *_flg).
func isIndicatorColumnName(name string) bool {
	lower := strings.ToLower(name)

	return strings.HasPrefix(lower, "is_") ||
		strings.HasPrefix(lower, "has_") ||
		strings.HasSuffix(lower, "_ind") ||
		strings.HasSuffix(lower, "_flag") ||
		strings.HasSuffix(lower, "_flg")
}

// ddlColumnIsBool reports whether column name is declared BOOL in the DDL
// column list, or projected as a provably boolean expression by a CTAS query.
func ddlColumnIsBool(a *sqlir.FlatAST, ddlID uint32, name string) bool {
	if listID := a.ChildByKind(ddlID, googlesql.ASTNodeKindAstTableElementList); listID != sqlir.InvalidNode {
		isBool := false
		a.ForEachChild(listID, func(col uint32) bool {
			if a.Kind(col) != googlesql.ASTNodeKindAstColumnDefinition {
				return true
			}

			nameID := a.Nodes[col].FirstChild
			if nameID == sqlir.InvalidNode || !strings.EqualFold(identValue(a, nameID), name) {
				return true
			}

			schemaID := a.ChildByKind(col, googlesql.ASTNodeKindAstSimpleColumnSchema)
			if schemaID != sqlir.InvalidNode {
				t := typeNodeName(a, schemaID)
				isBool = t == "BOOL" || t == "BOOLEAN"
			}

			return false
		})

		return isBool
	}

	queryID := a.ChildByKind(ddlID, googlesql.ASTNodeKindAstQuery)
	if queryID == sqlir.InvalidNode {
		return false
	}

	selID := a.ChildByKind(queryID, googlesql.ASTNodeKindAstSelect)
	if selID == sqlir.InvalidNode {
		return false
	}

	for _, entry := range a.Scope().SelectAliases(selID) {
		if strings.EqualFold(entry.Alias, name) {
			return isBooleanExprAST(a, entry.ExprNode)
		}
	}

	return false
}

// isBooleanExprAST reports whether exprID always yields BOOL by construction.
func isBooleanExprAST(a *sqlir.FlatAST, exprID uint32) bool {
	switch a.Kind(exprID) {
	case googlesql.ASTNodeKindAstBooleanLiteral,
		googlesql.ASTNodeKindAstAndExpr,
		googlesql.ASTNodeKindAstOrExpr,
		googlesql.ASTNodeKindAstInExpression,
		googlesql.ASTNodeKindAstBetweenExpression,
		googlesql.ASTNodeKindAstLikeExpression:
		return true
	case googlesql.ASTNodeKindAstUnaryExpression:
		return strings.EqualFold(a.Payload(exprID), "NOT")
	case googlesql.ASTNodeKindAstBinaryExpression:
		return isComparisonOperator(a.Payload(exprID)) || strings.HasPrefix(a.Payload(exprID), "IS")
	case googlesql.ASTNodeKindAstCastExpression:
		_, t, ok := castInnerAndType(a, exprID)

		return ok && (t == "BOOL" || t == "BOOLEAN")
	default:
		return false
	}
}

// --- BQP020: DELETE ... WHERE TRUE instead of TRUNCATE TABLE ---

func checkBQP020Node(ctx *ASTContext, nodeIdx uint32) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	if p := a.Nodes[nodeIdx].Parent; p != sqlir.InvalidNode && a.Kind(p) == googlesql.ASTNodeKindAstUpdateItem {
		// Nested DML on an array field, not a table-wide delete.
		return
	}

	targetID := a.Nodes[nodeIdx].FirstChild
	if targetID == sqlir.InvalidNode || a.Kind(targetID) != googlesql.ASTNodeKindAstPathExpression {
		return
	}

	whereID := dmlWhereExpr(a, nodeIdx)
	if whereID == sqlir.InvalidNode || !isBoolLiteral(a, whereID, true) {
		return
	}

	hasHint := false
	for c := a.Nodes[nodeIdx].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		switch a.Kind(c) {
		case googlesql.ASTNodeKindAstAssertRowsModified, googlesql.ASTNodeKindAstReturningClause:
			// TRUNCATE TABLE supports neither ASSERT_ROWS_MODIFIED nor THEN RETURN.
			return
		case googlesql.ASTNodeKindAstHint:
			hasHint = true
		default:
		}
	}

	var fixes []FixSpec
	if !hasHint {
		target := nodeSpan(a, targetID)
		sp := nodeSpan(a, nodeIdx)
		fixes = []FixSpec{{
			Description:   "Replace with TRUNCATE TABLE",
			Applicability: ApplicabilityDisplayOnly,
			Edits: []EditSpec{{
				Start:   sp.Start,
				End:     sp.End,
				NewText: formatter.FormatKeyword("TRUNCATE TABLE", ctx.PrintOpts) + " " + ctx.StmtSQL[target.Start:target.End],
			}},
		}}
	}

	ctx.Report(Finding{
		Code:    "BQP020",
		Span:    nodeSpan(a, nodeIdx),
		Message: "DELETE ... WHERE TRUE runs a full-table DML job; TRUNCATE TABLE removes every row as a free metadata operation (check its row-level security and permission constraints first)",
		Fixes:   fixes,
	})
}
