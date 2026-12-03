package rules

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/formatter"
	"github.com/paulourio/bqlang/internal/sqlir"
	"github.com/paulourio/bqlang/internal/syntax"
)

// --- BQC006: Division without SAFE_DIVIDE (TierHybrid) ---

func checkBQC006(ctx *StmtContext) {
	if ctx == nil || ctx.FlatAST == nil || !ctx.FlatAST.HasKind(googlesql.ASTNodeKindAstBinaryExpression) {
		return
	}

	a := ctx.FlatAST
	for i := range a.Nodes {
		id := uint32(i)
		if a.Kind(id) != googlesql.ASTNodeKindAstBinaryExpression || a.Payload(id) != "/" {
			continue
		}

		num := a.Nodes[id].FirstChild
		if num == sqlir.InvalidNode {
			continue
		}

		den := a.Nodes[num].NextSibling
		if den == sqlir.InvalidNode || bqc006SafeDivisor(a, den) || bqc006GuardedByCondition(a, id, den) {
			continue
		}

		// TierHybrid: resolution may only suppress (constant-folded non-zero divisor).
		if bqc006ResolvedConstantDivisor(ctx.Resolved, a, den) {
			continue
		}

		var fixes []FixSpec
		if fx, ok := bqc006SafeDivideFix(ctx, a, id, num, den); ok {
			fixes = []FixSpec{fx}
		}

		ctx.Report(Finding{
			Code:    "BQC006",
			Span:    nodeSpan(a, id),
			Message: "division by a non-constant divisor raises a division-by-zero error when it evaluates to 0; use SAFE_DIVIDE(a, b) or guard with NULLIF(b, 0)",
			Fixes:   fixes,
		})
	}
}

// bqc006SafeDivisor reports whether den can never evaluate to zero: non-zero
// numeric literals (optionally CAST), NULLIF(x, 0) guards, and GREATEST(x, k>0).
func bqc006SafeDivisor(a *sqlir.FlatAST, den uint32) bool {
	switch a.Kind(den) {
	case googlesql.ASTNodeKindAstIntLiteral,
		googlesql.ASTNodeKindAstFloatLiteral,
		googlesql.ASTNodeKindAstNumericLiteral,
		googlesql.ASTNodeKindAstBignumericLiteral,
		googlesql.ASTNodeKindAstUnaryExpression:
		return m3cIsNumericLiteral(a, den) && !m3cLiteralIsZero(a, den)

	case googlesql.ASTNodeKindAstCastExpression:
		inner, _ := m3cCastTarget(a, den)

		return inner != sqlir.InvalidNode && bqc006SafeDivisor(a, inner)

	case googlesql.ASTNodeKindAstFunctionCall:
		return bqc006SafeDivisorCall(a, den)

	default:
		return false
	}
}

func bqc006SafeDivisorCall(a *sqlir.FlatAST, den uint32) bool {
	args := m3cCallArgs(a, den)
	switch m3cCallName(a, den) {
	case "NULLIF", "SAFE.NULLIF":
		return len(args) == 2 && m3cIsNumericLiteral(a, args[1]) && m3cLiteralIsZero(a, args[1])
	case "GREATEST":
		return slices.ContainsFunc(args, func(arg uint32) bool {
			return m3cIsNumericLiteral(a, arg) && !m3cLiteralIsZero(a, arg) && !strings.HasPrefix(strings.TrimSpace(a.Text(arg)), "-")
		})
	case "IFNULL", "COALESCE":
		return len(args) > 0 && !slices.ContainsFunc(args, func(arg uint32) bool { return !bqc006SafeDivisor(a, arg) })
	default:
		return false
	}
}

// bqc006GuardedByCondition reports whether the division sits in a branch of
// IF(...) or CASE WHEN ... whose condition tests the divisor expression.
func bqc006GuardedByCondition(a *sqlir.FlatAST, divID, den uint32) bool {
	child := divID
	for cur := a.Nodes[divID].Parent; cur != sqlir.InvalidNode; child, cur = cur, a.Nodes[cur].Parent {
		switch a.Kind(cur) {
		case googlesql.ASTNodeKindAstQuery, googlesql.ASTNodeKindAstSelectColumn, googlesql.ASTNodeKindAstWhereClause:
			return false

		case googlesql.ASTNodeKindAstFunctionCall:
			name := m3cCallName(a, cur)
			if name != "IF" && name != "IFF" {
				continue
			}

			args := m3cCallArgs(a, cur)
			if len(args) == 3 && child != args[0] && bqc006SubtreeMentions(a, args[0], den) {
				return true
			}

		case googlesql.ASTNodeKindAstCaseNoValueExpression:
			if bqc006CaseConditionsMention(a, cur, child, den, 0) {
				return true
			}

		case googlesql.ASTNodeKindAstCaseValueExpression:
			if first := a.Nodes[cur].FirstChild; first != sqlir.InvalidNode && first != child && bqc006SubtreeMentions(a, first, den) {
				return true
			}

		default:
		}
	}

	return false
}

// bqc006CaseConditionsMention checks the WHEN conditions of a searched CASE.
// Children alternate WHEN condition, THEN result, with an optional trailing ELSE.
func bqc006CaseConditionsMention(a *sqlir.FlatAST, caseID, branch, den uint32, _ int) bool {
	var kids []uint32
	a.ForEachChild(caseID, func(c uint32) bool {
		kids = append(kids, c)

		return true
	})

	for i := 0; i+1 < len(kids); i += 2 {
		if kids[i] == branch {
			return false
		}

		if bqc006SubtreeMentions(a, kids[i], den) {
			return true
		}
	}

	return false
}

func bqc006SubtreeMentions(a *sqlir.FlatAST, rootID, target uint32) bool {
	end := a.Nodes[rootID].SubtreeEnd
	for i := rootID; i < end; i++ {
		if a.Kind(i) == a.Kind(target) && sqlir.EqualSubtree(a, i, target) {
			return true
		}
	}

	return false
}

func bqc006ResolvedConstantDivisor(resolved []*sqlir.FlatResolved, a *sqlir.FlatAST, den uint32) bool {
	sp := nodeSpan(a, den)
	for _, fr := range resolved {
		if fr == nil {
			continue
		}

		for _, lit := range fr.Literals {
			if int(lit.Start) != sp.Start || int(lit.End) != sp.End || lit.IsNull {
				continue
			}

			raw := strings.TrimSpace(lit.SQLLiteral)
			if raw == "" {
				continue
			}

			if isZeroNumericLiteralText(raw) {
				return false
			}

			return strings.IndexFunc(raw, func(r rune) bool { return r >= '1' && r <= '9' }) >= 0
		}
	}

	return false
}

func isZeroNumericLiteralText(raw string) bool {
	raw = strings.ToLower(strings.Trim(raw, "'\" "))
	raw = strings.TrimPrefix(strings.TrimPrefix(raw, "numeric "), "bignumeric ")
	raw = strings.Trim(raw, "'\" ")
	if e := strings.IndexByte(raw, 'e'); e >= 0 {
		raw = raw[:e]
	}

	raw = strings.TrimLeft(raw, "+-")
	if raw == "" {
		return false
	}

	return strings.Trim(raw, "0.") == ""
}

func bqc006SafeDivideFix(ctx *StmtContext, a *sqlir.FlatAST, divID, num, den uint32) (FixSpec, bool) {
	divSp := nodeSpan(a, divID)
	numSp := m3cParenSpan(a, num)
	denSp := m3cParenSpan(a, den)
	op, ok := syntax.FindSQLCodeToken(a.Tokens, a.SQL, numSp.End, denSp.Start, "/")
	if !ok || numSp.Start < divSp.Start || denSp.End > divSp.End {
		return FixSpec{}, false
	}

	numText := strings.TrimSpace(a.SQL[divSp.Start:op.Start])
	denText := strings.TrimSpace(a.SQL[op.End:divSp.End])
	if numText == "" || denText == "" {
		return FixSpec{}, false
	}

	fn := formatter.FormatFunction("SAFE_DIVIDE", ctx.PrintOpts)

	return FixSpec{
		Description:   "Replace with SAFE_DIVIDE (returns NULL instead of raising on zero divisors)",
		Applicability: ApplicabilityUnsafe,
		Edits: []EditSpec{{
			Start:   divSp.Start,
			End:     divSp.End,
			NewText: fn + "(" + numText + ", " + denText + ")",
		}},
	}, true
}

// --- BQC007: Aggregate/LAST_VALUE window with ORDER BY and implicit frame ---

func checkBQC007Node(ctx *ASTContext, id uint32) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	fnID := a.Nodes[id].FirstChild
	if a.Kind(fnID) != googlesql.ASTNodeKindAstFunctionCall {
		return
	}

	name := m3cCallName(a, fnID)
	isValueFn := name == "LAST_VALUE" || name == "NTH_VALUE"
	if !isValueFn && !isAggregateFunctionName(name) {
		return
	}

	specID := a.ChildByKind(id, googlesql.ASTNodeKindAstWindowSpecification)
	if specID == sqlir.InvalidNode {
		return
	}

	hasOrder, hasFrame, ok := bqc007WindowShape(a, specID, 0)
	if !ok || !hasOrder || hasFrame {
		return
	}

	// With a provably unique ORDER BY key there are no peers, so the default
	// RANGE frame equals ROWS ... CURRENT ROW: an intentional cumulative aggregate.
	if !isValueFn && bqc007OrderingIsUnique(a, id, specID) {
		return
	}

	frame := "ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW"
	msg := name + "(...) OVER (... ORDER BY ...) without an explicit frame defaults to RANGE BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW, a running aggregate that merges ORDER BY ties; state the frame explicitly"
	if isValueFn {
		frame = "ROWS BETWEEN UNBOUNDED PRECEDING AND UNBOUNDED FOLLOWING"
		msg = name + " with ORDER BY and no explicit frame only sees rows up to the current row's ORDER BY peers, not the whole partition; add ROWS BETWEEN UNBOUNDED PRECEDING AND UNBOUNDED FOLLOWING"
	}

	var fixes []FixSpec
	specSp := nodeSpan(a, specID)
	if specSp.End > specSp.Start && a.SQL[specSp.End-1] == ')' {
		insertAt := specSp.End - 1
		for insertAt > specSp.Start && isASCIISpaceByte(a.SQL[insertAt-1]) {
			insertAt--
		}

		fixes = []FixSpec{{
			Description:   "Add an explicit window frame",
			Applicability: ApplicabilityDisplayOnly,
			Edits:         []EditSpec{{Start: insertAt, End: insertAt, NewText: " " + formatter.FormatKeyword(frame, ctx.PrintOpts)}},
		}}
	}

	ctx.Report(Finding{
		Code:    "BQC007",
		Span:    nodeSpan(a, id),
		Message: msg,
		Fixes:   fixes,
	})
}

// bqc007WindowShape resolves ORDER BY / frame presence through named WINDOW
// references. ok is false when a referenced window cannot be resolved.
func bqc007WindowShape(a *sqlir.FlatAST, specID uint32, depth int) (hasOrder, hasFrame, ok bool) {
	if specID == sqlir.InvalidNode || depth > 8 {
		return false, false, false
	}

	hasOrder = a.ChildByKind(specID, googlesql.ASTNodeKindAstOrderBy) != sqlir.InvalidNode
	hasFrame = a.ChildByKind(specID, googlesql.ASTNodeKindAstWindowFrame) != sqlir.InvalidNode

	baseID := a.ChildByKind(specID, googlesql.ASTNodeKindAstIdentifier)
	if baseID == sqlir.InvalidNode {
		return hasOrder, hasFrame, true
	}

	selID := findAncestorKind(a, specID, googlesql.ASTNodeKindAstSelect)
	if selID == sqlir.InvalidNode {
		return false, false, false
	}

	baseName := identValue(a, baseID)
	for _, def := range a.Scope().WindowDefs(selID) {
		if !strings.EqualFold(def.Name, baseName) || def.SpecNode == specID {
			continue
		}

		bo, bf, bok := bqc007WindowShape(a, def.SpecNode, depth+1)
		if !bok {
			return false, false, false
		}

		return hasOrder || bo, hasFrame || bf, true
	}

	return false, false, false
}

type bqc007Key struct {
	qual string
	name string
}

// bqc007OrderingIsUnique reports whether the window's PARTITION BY and ORDER BY
// column keys cover a unique key of the rows being windowed: either the
// enclosing SELECT's own GROUP BY keys, or the GROUP BY keys of its single
// grouped FROM source when every other source is a single-row aggregate.
func bqc007OrderingIsUnique(a *sqlir.FlatAST, analyticID, specID uint32) bool {
	if a.ChildByKind(specID, googlesql.ASTNodeKindAstIdentifier) != sqlir.InvalidNode {
		return false
	}

	keys, ok := bqc007SpecKeys(a, specID)
	if !ok {
		return false
	}

	selID := findAncestorKind(a, analyticID, googlesql.ASTNodeKindAstSelect)
	if selID == sqlir.InvalidNode {
		return false
	}

	if a.ChildByKind(selID, googlesql.ASTNodeKindAstGroupBy) != sqlir.InvalidNode {
		groupKeys, gok := bqc007GroupByKeyNames(a, selID)

		return gok && bqc007KeysCover(keys, "", groupKeys)
	}

	fromID := a.ChildByKind(selID, googlesql.ASTNodeKindAstFromClause)
	if fromID == sqlir.InvalidNode || bqc007HasOuterExpandingJoin(a, fromID) {
		return false
	}

	var (
		groupedAlias string
		groupedKeys  []string
		groupedCount int
	)

	for _, src := range selectFromSources(a, selID) {
		bodySel := bqc007SourceBodySelect(a, src)
		if bodySel == sqlir.InvalidNode {
			return false
		}

		if a.ChildByKind(bodySel, googlesql.ASTNodeKindAstGroupBy) == sqlir.InvalidNode {
			if !bqc007IsSingleRowAggregate(a, bodySel) {
				return false
			}

			continue
		}

		gk, gok := bqc007GroupByKeyNames(a, bodySel)
		if !gok {
			return false
		}

		groupedCount++
		groupedAlias = strings.ToLower(src.alias)
		groupedKeys = gk
	}

	return groupedCount == 1 && bqc007KeysCover(keys, groupedAlias, groupedKeys)
}

func bqc007SpecKeys(a *sqlir.FlatAST, specID uint32) ([]bqc007Key, bool) {
	var keys []bqc007Key
	ok := true
	collect := func(clauseID uint32) {
		if clauseID == sqlir.InvalidNode {
			return
		}

		end := a.Nodes[clauseID].SubtreeEnd
		for i := clauseID + 1; i < end; i++ {
			switch a.Kind(i) {
			case googlesql.ASTNodeKindAstOrderingExpression:
				continue
			case googlesql.ASTNodeKindAstPathExpression:
				parts := a.PathParts(i)
				switch len(parts) {
				case 1:
					keys = append(keys, bqc007Key{name: strings.ToLower(parts[0])})
				case 2:
					keys = append(keys, bqc007Key{qual: strings.ToLower(parts[0]), name: strings.ToLower(parts[1])})
				default:
					ok = false
				}

				i = a.Nodes[i].SubtreeEnd - 1
			default:
				ok = false

				return
			}
		}
	}

	collect(a.ChildByKind(specID, googlesql.ASTNodeKindAstPartitionBy))
	collect(a.ChildByKind(specID, googlesql.ASTNodeKindAstOrderBy))

	return keys, ok && len(keys) > 0
}

// bqc007GroupByKeyNames returns the output names of plain-column GROUP BY keys.
func bqc007GroupByKeyNames(a *sqlir.FlatAST, selID uint32) ([]string, bool) {
	gbID := a.ChildByKind(selID, googlesql.ASTNodeKindAstGroupBy)
	if gbID == sqlir.InvalidNode {
		return nil, false
	}

	var names []string
	ok := true
	a.ForEachChild(gbID, func(item uint32) bool {
		if a.Kind(item) != googlesql.ASTNodeKindAstGroupingItem {
			ok = false

			return false
		}

		expr := a.Nodes[item].FirstChild
		if a.Kind(expr) != googlesql.ASTNodeKindAstPathExpression {
			ok = false

			return false
		}

		parts := a.PathParts(expr)
		if len(parts) == 0 || len(parts) > 2 {
			ok = false

			return false
		}

		names = append(names, strings.ToLower(parts[len(parts)-1]))

		return true
	})

	return names, ok && len(names) > 0
}

func bqc007KeysCover(keys []bqc007Key, alias string, required []string) bool {
	for _, req := range required {
		found := false
		for _, k := range keys {
			if k.name == req && (k.qual == "" || alias == "" || k.qual == alias) {
				found = true

				break
			}
		}

		if !found {
			return false
		}
	}

	return true
}

func bqc007HasOuterExpandingJoin(a *sqlir.FlatAST, fromID uint32) bool {
	end := a.Nodes[fromID].SubtreeEnd
	for i := fromID; i < end; i++ {
		if a.Kind(i) != googlesql.ASTNodeKindAstJoin {
			continue
		}

		p := strings.ToUpper(a.Payload(i))
		if strings.Contains(p, "RIGHT") || strings.Contains(p, "FULL") {
			return true
		}
	}

	return false
}

// bqc007SourceBodySelect returns the plain SELECT body of a CTE or derived
// table FROM source, or InvalidNode when the source is not analyzable.
func bqc007SourceBodySelect(a *sqlir.FlatAST, src fromSourceInfo) uint32 {
	var queryID uint32
	switch src.kind {
	case fromSourceTable:
		if len(src.parts) != 1 {
			return sqlir.InvalidNode
		}

		cte, ok := a.Scope().LookupCTE(src.parts[0], src.nodeID)
		if !ok || cte.IsRecursive {
			return sqlir.InvalidNode
		}

		queryID = cte.QueryNode
	case fromSourceSubquery:
		queryID = a.ChildByKind(src.nodeID, googlesql.ASTNodeKindAstQuery)
	default:
		return sqlir.InvalidNode
	}

	if queryID == sqlir.InvalidNode {
		return sqlir.InvalidNode
	}

	body := sqlir.InvalidNode
	a.ForEachChild(queryID, func(c uint32) bool {
		switch a.Kind(c) {
		case googlesql.ASTNodeKindAstWithClause:
			return true
		case googlesql.ASTNodeKindAstSelect:
			body = c
		default:
			body = sqlir.InvalidNode
		}

		return false
	})

	if body != sqlir.InvalidNode && a.ChildByKind(body, googlesql.ASTNodeKindAstSelectAs) != sqlir.InvalidNode {
		return sqlir.InvalidNode
	}

	return body
}

// bqc007IsSingleRowAggregate reports whether selID is an ungrouped aggregate
// SELECT (no GROUP BY, every column an aggregate), which yields at most one row.
func bqc007IsSingleRowAggregate(a *sqlir.FlatAST, selID uint32) bool {
	listID := a.ChildByKind(selID, googlesql.ASTNodeKindAstSelectList)
	if listID == sqlir.InvalidNode {
		return false
	}

	all := true
	a.ForEachChild(listID, func(col uint32) bool {
		expr := selectColumnExpr(a, col)
		if a.Kind(expr) != googlesql.ASTNodeKindAstFunctionCall || !isAggregateFunctionName(m3cCallName(a, expr)) {
			all = false
		}

		return all
	})

	return all
}

// --- BQC008: FLOAT64 equality comparison (TierHybrid) ---

func checkBQC008(ctx *StmtContext) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	if !a.HasKind(googlesql.ASTNodeKindAstFloatLiteral) && !a.HasKind(googlesql.ASTNodeKindAstCastExpression) {
		return
	}

	for i := range a.Nodes {
		id := uint32(i)
		switch a.Kind(id) {
		case googlesql.ASTNodeKindAstBinaryExpression:
			bqc008CheckComparison(ctx, a, id)
		case googlesql.ASTNodeKindAstGroupingItem:
			bqc008CheckGroupingItem(ctx, a, id)
		default:
		}
	}
}

func bqc008CheckComparison(ctx *StmtContext, a *sqlir.FlatAST, id uint32) {
	op := a.Payload(id)
	if op != "=" && op != "!=" && op != "<>" {
		return
	}

	l := a.Nodes[id].FirstChild
	if l == sqlir.InvalidNode || a.Nodes[l].NextSibling == sqlir.InvalidNode {
		return
	}

	r := a.Nodes[l].NextSibling
	if !bqc008KnownFloat(a, l) && !bqc008KnownFloat(a, r) {
		return
	}

	if bqc008ExactZeroTest(a, l, r) {
		return
	}

	// TierHybrid: resolution may only drop candidates whose operands the
	// analyzer coerced to a non-floating-point type.
	if bqc008ResolvedNotFloat(ctx.Resolved, a, id) {
		return
	}

	ctx.Report(Finding{
		Code:    "BQC008",
		Span:    nodeSpan(a, id),
		Message: "exact " + op + " comparison on FLOAT64 is unreliable under IEEE 754 rounding; compare within a tolerance that fits the data's scale, such as ABS(a - b) < 1e-9, or use NUMERIC",
	})
}

func bqc008CheckGroupingItem(ctx *StmtContext, a *sqlir.FlatAST, id uint32) {
	expr := a.Nodes[id].FirstChild
	if expr == sqlir.InvalidNode || a.Kind(expr) != googlesql.ASTNodeKindAstCastExpression || !bqc008KnownFloat(a, expr) {
		return
	}

	ctx.Report(Finding{
		Code:    "BQC008",
		Span:    nodeSpan(a, expr),
		Message: "grouping by a FLOAT64 key splits groups on IEEE 754 rounding noise; group by a NUMERIC, ROUNDed, or integer key instead",
	})
}

// bqc008ExactZeroTest reports whether the comparison tests a stored value
// against exact zero: one operand is a zero literal and the other a column or
// field reference, optionally cast to a floating-point type. Zero is exact in
// IEEE 754 and a stored zero compares equal to it, so division guards such as
// IF(d = 0.0, NULL, n / d) and sentinel checks are reliable. A computed
// operand, as in a - b = 0.0, keeps the finding: 0.3 - (0.1 + 0.2) is
// -5.55e-17 in BigQuery, not 0.
func bqc008ExactZeroTest(a *sqlir.FlatAST, l, r uint32) bool {
	return (bqc008ZeroLiteral(a, l) && bqc008StoredValue(a, r)) ||
		(bqc008ZeroLiteral(a, r) && bqc008StoredValue(a, l))
}

// bqc008ZeroLiteral matches 0, 0.0, -0.0, 0e0 and a cast of one of them.
func bqc008ZeroLiteral(a *sqlir.FlatAST, id uint32) bool {
	switch a.Kind(id) {
	case googlesql.ASTNodeKindAstFloatLiteral:
		f, err := strconv.ParseFloat(strings.TrimSpace(a.Text(id)), 64)

		return err == nil && f == 0
	case googlesql.ASTNodeKindAstIntLiteral:
		v, err := strconv.ParseInt(strings.TrimSpace(a.Text(id)), 0, 64)

		return err == nil && v == 0
	case googlesql.ASTNodeKindAstUnaryExpression:
		op := a.Payload(id)

		return (op == "-" || op == "+") && bqc008ZeroLiteral(a, a.Nodes[id].FirstChild)
	case googlesql.ASTNodeKindAstCastExpression:
		inner, _ := m3cCastTarget(a, id)

		return inner != sqlir.InvalidNode && bqc008ZeroLiteral(a, inner)
	default:
		return false
	}
}

// bqc008StoredValue matches a column or field reference, optionally cast to
// FLOAT64 or FLOAT32, whose value is read rather than computed.
func bqc008StoredValue(a *sqlir.FlatAST, id uint32) bool {
	switch a.Kind(id) {
	case googlesql.ASTNodeKindAstPathExpression:
		return true
	case googlesql.ASTNodeKindAstCastExpression:
		inner, typ := m3cCastTarget(a, id)

		return (typ == "FLOAT64" || typ == "FLOAT32") && inner != sqlir.InvalidNode && bqc008StoredValue(a, inner)
	default:
		return false
	}
}

func bqc008KnownFloat(a *sqlir.FlatAST, id uint32) bool {
	switch a.Kind(id) {
	case googlesql.ASTNodeKindAstFloatLiteral:
		return true
	case googlesql.ASTNodeKindAstUnaryExpression:
		return a.Payload(id) == "-" && bqc008KnownFloat(a, a.Nodes[id].FirstChild)
	case googlesql.ASTNodeKindAstCastExpression:
		_, typ := m3cCastTarget(a, id)

		return typ == "FLOAT64" || typ == "FLOAT32"
	default:
		return false
	}
}

// bqc008ResolvedNotFloat reports whether the analyzer coerced both comparison
// operands to a non-floating-point type (e.g. a float literal against NUMERIC).
func bqc008ResolvedNotFloat(resolved []*sqlir.FlatResolved, a *sqlir.FlatAST, cmpID uint32) bool {
	sp := nodeSpan(a, cmpID)
	fr, fc, ok := m3cResolvedFuncAt(resolved, sp.Start, sp.End)
	if !ok {
		return false
	}

	switch fr.ExprFunc(fc.ExprID) {
	case "$equal", "$not_equal":
	default:
		return false
	}

	sawArg := false
	isFloat := false
	fr.ForEachExprChild(fc.ExprID, func(c uint32) bool {
		bt := fr.ExprBaseType(c)
		if bt == "" {
			return true
		}

		sawArg = true
		if bt == "FLOAT64" || bt == "FLOAT32" || bt == "DOUBLE" || bt == "FLOAT" {
			isFloat = true

			return false
		}

		return true
	})

	return sawArg && !isFloat
}

// --- BQC015: FLOAT64 column equality (TierSemantic) ---

// bqc015MaxOperandText bounds the operand text quoted in a BQC015 message;
// longer operands are written as x and y.
const bqc015MaxOperandText = 40

// checkBQC015 reports exact equality between two FLOAT64 values that only
// the catalog reveals, as in a.score = b.score. BQC008 owns comparisons
// whose float type is visible in the AST (a float literal or a cast), so
// BQC015 skips those, and it skips literal and parameter operands, which are
// deliberate constants such as score = 0.
func checkBQC015(ctx *StmtContext) {
	if ctx == nil || ctx.FlatAST == nil || len(ctx.Resolved) == 0 {
		return
	}

	a := ctx.FlatAST
	if !a.HasKind(googlesql.ASTNodeKindAstBinaryExpression) {
		return
	}

	calls := bqc015EqualityCalls(ctx.Resolved)
	if len(calls) == 0 {
		return
	}

	for i := range a.Nodes {
		id := uint32(i)
		if a.Kind(id) != googlesql.ASTNodeKindAstBinaryExpression {
			continue
		}

		op := a.Payload(id)
		if op != "=" && op != "!=" && op != "<>" {
			continue
		}

		l := a.Nodes[id].FirstChild
		if l == sqlir.InvalidNode || a.Nodes[l].NextSibling == sqlir.InvalidNode {
			continue
		}

		r := a.Nodes[l].NextSibling
		if bqc008KnownFloat(a, l) || bqc008KnownFloat(a, r) {
			continue
		}

		sp := nodeSpan(a, id)
		if c, ok := calls[[2]int{sp.Start, sp.End}]; ok && bqc015FloatOperands(c.fr, c.exprID) {
			ctx.Report(Finding{Code: "BQC015", Span: sp, Message: bqc015Message(a, id, op, l, r)})
		}
	}
}

type bqc015Call struct {
	fr     *sqlir.FlatResolved
	exprID uint32
}

// bqc015EqualityCalls indexes the resolved = and != calls by source span,
// first arena first, so each AST comparison is looked up once.
func bqc015EqualityCalls(resolved []*sqlir.FlatResolved) map[[2]int]bqc015Call {
	out := make(map[[2]int]bqc015Call)
	for _, fr := range resolved {
		if fr == nil {
			continue
		}

		for _, fc := range fr.FunctionCalls {
			switch fr.ExprFunc(fc.ExprID) {
			case "$equal", "$not_equal":
			default:
				continue
			}

			if uint64(fc.ExprID) >= uint64(len(fr.Exprs)) {
				continue
			}

			e := fr.Exprs[fc.ExprID]
			key := [2]int{int(e.Start), int(e.End)}
			if _, seen := out[key]; !seen && e.Start < e.End {
				out[key] = bqc015Call{fr: fr, exprID: fc.ExprID}
			}
		}
	}

	return out
}

// bqc015FloatOperands reports whether both operands of the call have a
// floating-point type after coercion and neither is a literal or parameter.
func bqc015FloatOperands(fr *sqlir.FlatResolved, callID uint32) bool {
	n, ok := 0, true
	fr.ForEachExprChild(callID, func(c uint32) bool {
		n++
		switch fr.ExprKind(c) {
		case googlesql.ResolvedNodeKindResolvedLiteral, googlesql.ResolvedNodeKindResolvedParameter:
			ok = false

			return false
		default:
		}

		switch fr.ExprBaseType(c) {
		case "FLOAT64", "FLOAT32", "DOUBLE", "FLOAT":
			return true
		default:
			ok = false

			return false
		}
	})

	return ok && n == 2
}

func bqc015Message(a *sqlir.FlatAST, cmpID uint32, op string, l, r uint32) string {
	x, y := bqc015OperandText(a, l), bqc015OperandText(a, r)
	if x == "" || y == "" {
		x, y = "x", "y"
	}

	if bqc015InJoinCondition(a, cmpID) {
		return fmt.Sprintf("exact %s on FLOAT64 join keys is unreliable under IEEE 754 rounding; "+
			"join on ROUND(%s, 6) = ROUND(%s, 6) or NUMERIC keys, and add ABS(%s - %s) < 1e-8 as a filter if near matches matter",
			op, x, y, x, y)
	}

	cmp := "<"
	if op != "=" {
		cmp = ">="
	}

	return fmt.Sprintf("exact %s between FLOAT64 values is unreliable under IEEE 754 rounding unless both sides are copies of the same stored value; "+
		"a fix could look like ABS(%s - %s) %s 1e-8, with a tolerance that fits the data's scale",
		op, x, y, cmp)
}

// bqc015OperandText returns the operand's source on one line, or "" when it
// is longer than bqc015MaxOperandText.
func bqc015OperandText(a *sqlir.FlatAST, id uint32) string {
	text := strings.Join(strings.Fields(a.Text(id)), " ")
	if text == "" || len(text) > bqc015MaxOperandText {
		return ""
	}

	return text
}

// bqc015InJoinCondition reports whether the comparison sits in a JOIN's ON
// clause, where a tolerance would turn an equi-join into a non-equi join.
func bqc015InJoinCondition(a *sqlir.FlatAST, id uint32) bool {
	for cur := a.Nodes[id].Parent; cur != sqlir.InvalidNode; cur = a.Nodes[cur].Parent {
		switch a.Kind(cur) {
		case googlesql.ASTNodeKindAstOnClause:
			return true
		case googlesql.ASTNodeKindAstQuery, googlesql.ASTNodeKindAstSelect:
			return false
		default:
		}
	}

	return false
}

// --- BQC011: Implicit timezone in temporal call ---

var bqc011DateParts = map[string]struct{}{
	"DAY": {}, "WEEK": {}, "ISOWEEK": {}, "MONTH": {}, "QUARTER": {}, "YEAR": {}, "ISOYEAR": {},
}

func checkBQC011Node(ctx *ASTContext, id uint32) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	switch a.Kind(id) {
	case googlesql.ASTNodeKindAstFunctionCall:
		bqc011CheckCall(ctx, a, id)
	case googlesql.ASTNodeKindAstExtractExpression:
		bqc011CheckExtract(ctx, a, id)
	default:
	}
}

func bqc011TZLiteral(ctx *ASTContext) string {
	var style formatter.StringStyle
	if ctx.PrintOpts != nil {
		style = ctx.PrintOpts.StringStyle
	}

	if s, err := formatter.FormatString("'UTC'", style); err == nil && s != "" {
		return s
	}

	return "'UTC'"
}

func bqc011CheckCall(ctx *ASTContext, a *sqlir.FlatAST, id uint32) {
	if m3cIsChained(a, id) {
		return
	}

	name := m3cCallName(a, id)
	switch name {
	case "CURRENT_DATE", "CURRENT_DATETIME", "CURRENT_TIME",
		"DATE", "DATETIME", "TIME", "TIMESTAMP_TRUNC":
	default:
		return
	}

	args := m3cCallArgs(a, id)

	var (
		msg  string
		edit EditSpec
		sp   syntax.ByteSpan
	)

	switch name {
	case "CURRENT_DATE", "CURRENT_DATETIME", "CURRENT_TIME":
		if len(args) != 0 {
			return
		}

		sp = nodeSpan(a, id)
		tz := bqc011TZLiteral(ctx)
		msg = name + " without a time zone argument evaluates in UTC; pass the business time zone explicitly"
		if sp.End > sp.Start && a.SQL[sp.End-1] == ')' {
			edit = EditSpec{Start: sp.End - 1, End: sp.End - 1, NewText: tz}
		} else {
			edit = EditSpec{Start: sp.End, End: sp.End, NewText: "(" + tz + ")"}
		}

	case "DATE", "DATETIME", "TIME":
		if len(args) != 1 || !bqc011LooksTimestamp(a, args[0]) {
			return
		}

		sp = nodeSpan(a, id)
		msg = name + "(timestamp) without a time zone argument converts in UTC; pass the business time zone explicitly"
		argSp := m3cParenSpan(a, args[0])
		edit = EditSpec{Start: argSp.End, End: argSp.End, NewText: ", " + bqc011TZLiteral(ctx)}

	case "TIMESTAMP_TRUNC":
		if len(args) != 2 || !bqc011TruncPartNeedsTZ(a, args[1]) {
			return
		}

		sp = nodeSpan(a, id)
		msg = "TIMESTAMP_TRUNC to a date granularity without a time zone argument truncates at UTC boundaries; pass the business time zone explicitly"
		argSp := m3cParenSpan(a, args[1])
		edit = EditSpec{Start: argSp.End, End: argSp.End, NewText: ", " + bqc011TZLiteral(ctx)}
	}

	ctx.Report(Finding{
		Code:    "BQC011",
		Span:    sp,
		Message: msg,
		Fixes: []FixSpec{{
			Description:   "Make the UTC default time zone explicit",
			Applicability: ApplicabilityUnsafe,
			Edits:         []EditSpec{edit},
		}},
	})
}

func bqc011TruncPartNeedsTZ(a *sqlir.FlatAST, partID uint32) bool {
	var part string
	switch a.Kind(partID) {
	case googlesql.ASTNodeKindAstPathExpression:
		part = strings.ToUpper(strings.Join(a.PathParts(partID), "."))
	case googlesql.ASTNodeKindAstFunctionCall:
		part = m3cCallName(a, partID)
	default:
		return false
	}

	_, ok := bqc011DateParts[part]

	return ok
}

func bqc011CheckExtract(ctx *ASTContext, a *sqlir.FlatAST, id uint32) {
	first := a.Nodes[id].FirstChild
	if first == sqlir.InvalidNode {
		return
	}

	second := a.Nodes[first].NextSibling
	if second == sqlir.InvalidNode || a.Nodes[second].NextSibling != sqlir.InvalidNode {
		return
	}

	part := strings.ToUpper(strings.TrimSpace(a.Text(first)))
	if p := strings.IndexByte(part, '('); p >= 0 {
		part = strings.TrimSpace(part[:p])
	}

	switch part {
	case "MICROSECOND", "MILLISECOND", "SECOND":
		return
	default:
	}

	if !bqc011LooksTimestamp(a, second) {
		return
	}

	argSp := m3cParenSpan(a, second)
	ctx.Report(Finding{
		Code:    "BQC011",
		Span:    nodeSpan(a, id),
		Message: fmt.Sprintf("EXTRACT(%s FROM timestamp) without AT TIME ZONE evaluates in UTC; add AT TIME ZONE with the business time zone", part),
		Fixes: []FixSpec{{
			Description:   "Make the UTC default time zone explicit",
			Applicability: ApplicabilityUnsafe,
			Edits: []EditSpec{{
				Start:   argSp.End,
				End:     argSp.End,
				NewText: " " + formatter.FormatKeyword("AT TIME ZONE", ctx.PrintOpts) + " " + bqc011TZLiteral(ctx),
			}},
		}},
	})
}

// bqc011LooksTimestamp reports AST evidence that id is a TIMESTAMP value:
// TIMESTAMP literals, constructors, casts, and *_ts / *_at column naming.
func bqc011LooksTimestamp(a *sqlir.FlatAST, id uint32) bool {
	switch a.Kind(id) {
	case googlesql.ASTNodeKindAstDateOrTimeLiteral:
		return strings.HasPrefix(strings.ToUpper(strings.TrimSpace(a.Text(id))), "TIMESTAMP")

	case googlesql.ASTNodeKindAstFunctionCall:
		name := m3cCallName(a, id)
		switch name {
		case "CURRENT_TIMESTAMP", "TIMESTAMP", "PARSE_TIMESTAMP", "SAFE.PARSE_TIMESTAMP":
			return true
		default:
			return strings.HasPrefix(name, "TIMESTAMP_") && name != "TIMESTAMP_DIFF"
		}

	case googlesql.ASTNodeKindAstCastExpression:
		_, typ := m3cCastTarget(a, id)

		return typ == "TIMESTAMP"

	case googlesql.ASTNodeKindAstPathExpression:
		parts := a.PathParts(id)
		if len(parts) == 0 {
			return false
		}

		last := strings.ToLower(parts[len(parts)-1])
		if strings.HasPrefix(last, "_partition") {
			return false
		}

		return last == "ts" || strings.HasSuffix(last, "_ts") || strings.HasSuffix(last, "_at") ||
			strings.HasSuffix(last, "timestamp") || strings.HasSuffix(last, "_tstamp")

	default:
		return false
	}
}

// --- BQC012: CONCAT / || over nullable columns (TierSemantic) ---

func checkBQC012(ctx *StmtContext) {
	if ctx == nil || ctx.FlatAST == nil || len(ctx.Resolved) == 0 {
		return
	}

	seen := make(map[int]struct{})
	for _, fr := range ctx.Resolved {
		if fr != nil {
			bqc012CheckArena(ctx, ctx.FlatAST, fr, seen)
		}
	}
}

func bqc012CheckArena(ctx *StmtContext, a *sqlir.FlatAST, fr *sqlir.FlatResolved, seen map[int]struct{}) {
	for _, fc := range fr.FunctionCalls {
		if fr.ExprFunc(fc.ExprID) != "concat" {
			continue
		}

		bt := fr.ExprBaseType(fc.ExprID)
		if bt != "STRING" && bt != "BYTES" {
			continue
		}

		e := fr.Exprs[fc.ExprID]
		if _, dup := seen[int(e.Start)]; dup {
			continue
		}

		nullable := bqc012NullableArgs(fr, fc.ExprID)
		if len(nullable) == 0 {
			continue
		}

		astID := bqc012MatchAST(a, int(e.Start), int(e.End))
		if astID == sqlir.InvalidNode || bqc012HandledByOuterNullGuard(a, astID) {
			continue
		}

		seen[int(e.Start)] = struct{}{}
		bqc012Report(ctx, a, astID, nullable, bt)
	}
}

type bqc012Arg struct {
	span syntax.ByteSpan
	name string
}

func bqc012NullableArgs(fr *sqlir.FlatResolved, callID uint32) []bqc012Arg {
	var out []bqc012Arg
	fr.ForEachExprChild(callID, func(c uint32) bool {
		if fr.ExprKind(c) != googlesql.ResolvedNodeKindResolvedColumnRef {
			return true
		}

		for _, cr := range fr.ColRefs {
			if cr.ExprID != c {
				continue
			}

			if cr.Mode == catalog.ModeNullable && cr.Start < cr.End {
				out = append(out, bqc012Arg{span: syntax.ByteSpan{Start: int(cr.Start), End: int(cr.End)}, name: cr.Name})
			}

			break
		}

		return true
	})

	return out
}

func bqc012MatchAST(a *sqlir.FlatAST, start, end int) uint32 {
	for i := range a.Nodes {
		id := uint32(i)
		n := a.Nodes[id]
		switch a.Kind(id) {
		case googlesql.ASTNodeKindAstFunctionCall:
			if m3cIsChained(a, id) {
				continue
			}

			callee := n.FirstChild
			if callee != sqlir.InvalidNode && int(a.Nodes[callee].Start) == start && m3cCallName(a, id) == "CONCAT" {
				return id
			}
		case googlesql.ASTNodeKindAstBinaryExpression:
			if a.Payload(id) == "||" && int(n.Start) == start && int(n.End) == end {
				return id
			}
		default:
		}
	}

	return sqlir.InvalidNode
}

// bqc012HandledByOuterNullGuard reports whether the concatenation result is
// itself the first argument of IFNULL/COALESCE, which already handles NULL.
func bqc012HandledByOuterNullGuard(a *sqlir.FlatAST, id uint32) bool {
	parent := a.Nodes[id].Parent
	if a.Kind(parent) != googlesql.ASTNodeKindAstFunctionCall {
		return false
	}

	switch m3cCallName(a, parent) {
	case "IFNULL", "COALESCE":
		args := m3cCallArgs(a, parent)

		return len(args) >= 2 && args[0] == id
	default:
		return false
	}
}

func bqc012Report(ctx *StmtContext, a *sqlir.FlatAST, astID uint32, args []bqc012Arg, baseType string) {
	empty := "''"
	if baseType == "BYTES" {
		empty = "b''"
	}

	if baseType == "STRING" && ctx.PrintOpts != nil {
		if s, err := formatter.FormatString(empty, ctx.PrintOpts.StringStyle); err == nil && s != "" {
			empty = s
		}
	}

	fn := formatter.FormatFunction("IFNULL", ctx.PrintOpts)
	names := make([]string, 0, len(args))
	edits := make([]EditSpec, 0, len(args))
	for _, arg := range args {
		names = append(names, arg.name)
		if arg.span.End > len(a.SQL) {
			continue
		}

		edits = append(edits, EditSpec{
			Start:   arg.span.Start,
			End:     arg.span.End,
			NewText: fn + "(" + a.SQL[arg.span.Start:arg.span.End] + ", " + empty + ")",
		})
	}

	var fixes []FixSpec
	if len(edits) == len(args) {
		fixes = []FixSpec{{
			Description:   "Wrap nullable arguments in IFNULL(..., '')",
			Applicability: ApplicabilityUnsafe,
			Edits:         edits,
		}}
	}

	ctx.Report(Finding{
		Code:    "BQC012",
		Span:    nodeSpan(a, astID),
		Message: fmt.Sprintf("concatenation returns NULL when nullable column(s) %s are NULL; wrap them in IFNULL(col, '') if an empty string is intended", strings.Join(names, ", ")),
		Fixes:   fixes,
	})
}

// --- BQC014: Unrounded FLOAT64 projected into CTAS / CREATE VIEW (TierHybrid) ---

var bqc014FloatProducers = map[string]struct{}{
	"AVG": {}, "STDDEV": {}, "STDDEV_POP": {}, "STDDEV_SAMP": {}, "VARIANCE": {}, "VAR_POP": {}, "VAR_SAMP": {},
	"CORR": {}, "COVAR_POP": {}, "COVAR_SAMP": {}, "SAFE_DIVIDE": {}, "IEEE_DIVIDE": {}, "SQRT": {}, "SAFE.SQRT": {},
	"POW": {}, "POWER": {}, "SAFE.POW": {}, "EXP": {}, "LN": {}, "SAFE.LN": {}, "LOG": {}, "SAFE.LOG": {}, "LOG10": {},
	"CBRT": {}, "PERCENTILE_CONT": {},
}

var bqc014Passthrough = map[string]struct{}{
	"SUM": {}, "MIN": {}, "MAX": {}, "ANY_VALUE": {}, "IFNULL": {}, "COALESCE": {}, "NULLIF": {}, "GREATEST": {},
	"LEAST": {}, "ABS": {}, "IF": {}, "LAST_VALUE": {}, "FIRST_VALUE": {}, "LAG": {}, "LEAD": {}, "NTH_VALUE": {},
}

func checkBQC014(ctx *StmtContext) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	for i := range a.Nodes {
		id := uint32(i)
		switch a.Kind(id) {
		case googlesql.ASTNodeKindAstCreateTableStatement:
			if a.Nodes[id].Flags&sqlir.FlagTemp != 0 {
				continue
			}
		case googlesql.ASTNodeKindAstCreateViewStatement, googlesql.ASTNodeKindAstCreateMaterializedViewStatement:
		default:
			continue
		}

		queryID := a.ChildByKind(id, googlesql.ASTNodeKindAstQuery)
		listID := bqc014FinalSelectList(a, queryID, 0)
		if listID == sqlir.InvalidNode {
			continue
		}

		a.ForEachChild(listID, func(colID uint32) bool {
			if a.Kind(colID) != googlesql.ASTNodeKindAstSelectColumn {
				return true
			}

			expr := selectColumnExpr(a, colID)
			if expr == sqlir.InvalidNode || !bqc014TransformedFloat(a, expr, 0) || bqc014ResolvedNotFloat(ctx.Resolved, a, expr) {
				return true
			}

			bqc014Report(ctx, a, colID, expr)

			return true
		})
	}
}

// bqc014FinalSelectList returns the select list producing the query's output
// columns: the main SELECT body or the trailing pipe SELECT/AGGREGATE stage.
func bqc014FinalSelectList(a *sqlir.FlatAST, queryID uint32, depth int) uint32 {
	if queryID == sqlir.InvalidNode || depth > 4 {
		return sqlir.InvalidNode
	}

	body, lastStage := sqlir.InvalidNode, sqlir.InvalidNode
	a.ForEachChild(queryID, func(c uint32) bool {
		switch k := a.Kind(c); {
		case k == googlesql.ASTNodeKindAstWithClause, k == googlesql.ASTNodeKindAstOrderBy, k == googlesql.ASTNodeKindAstLimitOffset:
		case isPipeStageKind(k):
			lastStage = c
		default:
			if body == sqlir.InvalidNode {
				body = c
			}
		}

		return true
	})

	if lastStage != sqlir.InvalidNode {
		switch a.Kind(lastStage) {
		case googlesql.ASTNodeKindAstPipeSelect, googlesql.ASTNodeKindAstPipeAggregate:
			if sel := a.ChildByKind(lastStage, googlesql.ASTNodeKindAstSelect); sel != sqlir.InvalidNode {
				return a.ChildByKind(sel, googlesql.ASTNodeKindAstSelectList)
			}
		default:
		}

		return sqlir.InvalidNode
	}

	switch a.Kind(body) {
	case googlesql.ASTNodeKindAstSelect:
		return a.ChildByKind(body, googlesql.ASTNodeKindAstSelectList)
	case googlesql.ASTNodeKindAstQuery:
		return bqc014FinalSelectList(a, body, depth+1)
	default:
		return sqlir.InvalidNode
	}
}

// bqc014TransformedFloat reports AST evidence that expr computes a new
// floating-point value (division, averages, statistics) without rounding.
func bqc014TransformedFloat(a *sqlir.FlatAST, id uint32, depth int) bool {
	if id == sqlir.InvalidNode || depth > 32 {
		return false
	}

	switch a.Kind(id) {
	case googlesql.ASTNodeKindAstBinaryExpression:
		return bqc014BinaryTransformsFloat(a, id, depth)

	case googlesql.ASTNodeKindAstUnaryExpression:
		return a.Payload(id) == "-" && bqc014TransformedFloat(a, a.Nodes[id].FirstChild, depth+1)

	case googlesql.ASTNodeKindAstAnalyticFunctionCall:
		return bqc014TransformedFloat(a, a.Nodes[id].FirstChild, depth+1)

	case googlesql.ASTNodeKindAstCastExpression:
		inner, typ := m3cCastTarget(a, id)

		return (typ == "FLOAT64" || typ == "FLOAT32") && bqc014TransformedFloat(a, inner, depth+1)

	case googlesql.ASTNodeKindAstFunctionCall:
		return bqc014CallTransformsFloat(a, id, depth)

	default:
		return false
	}
}

func bqc014BinaryTransformsFloat(a *sqlir.FlatAST, id uint32, depth int) bool {
	l := a.Nodes[id].FirstChild
	if l == sqlir.InvalidNode || a.Nodes[l].NextSibling == sqlir.InvalidNode {
		return false
	}

	r := a.Nodes[l].NextSibling
	switch op := a.Payload(id); op {
	case "/":
		return true
	case "+", "-", "*":
		if bqc014TransformedFloat(a, l, depth+1) || bqc014TransformedFloat(a, r, depth+1) {
			return true
		}

		// Scaling a non-literal by a float literal (amount * 1.1) introduces noise.
		lf := a.Kind(l) == googlesql.ASTNodeKindAstFloatLiteral && !m3cIsNumericLiteral(a, r)
		rf := a.Kind(r) == googlesql.ASTNodeKindAstFloatLiteral && !m3cIsNumericLiteral(a, l)

		return op == "*" && (lf || rf)
	default:
		return false
	}
}

func bqc014CallTransformsFloat(a *sqlir.FlatAST, id uint32, depth int) bool {
	name := m3cCallName(a, id)
	if _, ok := bqc014FloatProducers[name]; ok {
		return true
	}

	if _, ok := bqc014Passthrough[name]; !ok {
		return false
	}

	args := m3cCallArgs(a, id)
	if name == "IF" && len(args) == 3 {
		args = args[1:]
	}

	return slices.ContainsFunc(args, func(arg uint32) bool { return bqc014TransformedFloat(a, arg, depth+1) })
}

// bqc014ResolvedNotFloat suppresses candidates whose resolved type is not
// FLOAT64 (e.g. AVG over NUMERIC returns NUMERIC).
func bqc014ResolvedNotFloat(resolved []*sqlir.FlatResolved, a *sqlir.FlatAST, expr uint32) bool {
	if len(resolved) == 0 {
		return false
	}

	target := expr
	if a.Kind(target) == googlesql.ASTNodeKindAstAnalyticFunctionCall {
		target = a.Nodes[target].FirstChild
	}

	sp := nodeSpan(a, target)
	var (
		fr *sqlir.FlatResolved
		fc sqlir.FunctionCallInfo
		ok bool
	)

	if a.Kind(target) == googlesql.ASTNodeKindAstFunctionCall && !m3cIsChained(a, target) {
		fr, fc, ok = m3cResolvedFuncAt(resolved, sp.Start, -1)
	} else {
		fr, fc, ok = m3cResolvedFuncAt(resolved, sp.Start, sp.End)
	}

	if !ok {
		if bt, found := m3cResolvedTypeAtSpan(resolved, sp.Start, sp.End); found {
			return bt != "FLOAT64" && bt != "FLOAT32"
		}

		return false
	}

	bt := fr.ExprBaseType(fc.ExprID)

	return bt != "" && bt != "FLOAT64" && bt != "FLOAT32"
}

// bqc014Scale picks the suggested ROUND scale from [lint.rules.bqc014]:
// amount_scale (default 2) for *_amt/*_amount outputs, rate_scale (default 4)
// for *_rt/*_rate/*_pct/*_ratio outputs, and default_scale (default 4) otherwise.
func bqc014Scale(opts bqconfig.RuleOptions, alias string) int {
	lower := strings.ToLower(alias)
	key, def := "default_scale", 4
	switch {
	case strings.HasSuffix(lower, "_amt") || strings.HasSuffix(lower, "_amount"):
		key, def = "amount_scale", 2
	case strings.HasSuffix(lower, "_rt") || strings.HasSuffix(lower, "_rate") ||
		strings.HasSuffix(lower, "_pct") || strings.HasSuffix(lower, "_ratio"):
		key, def = "rate_scale", 4
	default:
	}

	if opts != nil {
		if v, ok := opts.Int(key); ok && v >= 0 {
			return v
		}
	}

	return def
}

func bqc014Report(ctx *StmtContext, a *sqlir.FlatAST, colID, expr uint32) {
	sp := m3cParenSpan(a, expr)
	fn := formatter.FormatFunction("ROUND", ctx.PrintOpts)

	alias := ""
	if aliasID := a.ChildByKind(colID, googlesql.ASTNodeKindAstAlias); aliasID != sqlir.InvalidNode {
		alias = identValue(a, a.ChildByKind(aliasID, googlesql.ASTNodeKindAstIdentifier))
	}

	scale := bqc014Scale(ctx.RuleOptions("BQC014"), alias)

	ctx.Report(Finding{
		Code:    "BQC014",
		Span:    nodeSpan(a, expr),
		Message: fmt.Sprintf("computed FLOAT64 output persisted without rounding exposes IEEE 754 noise to consumers; round it to the domain precision, e.g. (expr).ROUND(%d)", scale),
		Fixes: []FixSpec{{
			Description:   fmt.Sprintf("Round the persisted FLOAT64 output to %d decimal places", scale),
			Applicability: ApplicabilityDisplayOnly,
			Edits:         []EditSpec{{Start: sp.Start, End: sp.End, NewText: fmt.Sprintf("%s(%s, %d)", fn, a.SQL[sp.Start:sp.End], scale)}},
			SourceSpans:   []syntax.ByteSpan{sp},
		}},
	})
}
