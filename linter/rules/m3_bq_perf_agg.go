package rules

import (
	"fmt"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/formatter"
	"github.com/paulourio/bqlang/internal/sqlir"
)

// --- BQP011: NUMERIC aggregated before narrowing to FLOAT64 (TierHybrid) ---

type bqp011Candidate struct {
	castID uint32
	fnID   uint32
	argID  uint32
	typeID uint32
}

func checkBQP011(ctx *StmtContext) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	if !a.HasKind(googlesql.ASTNodeKindAstCastExpression) {
		return
	}

	for i := range a.Nodes {
		cand, ok := bqp011CandidateAt(a, uint32(i))
		if !ok {
			continue
		}

		// TierHybrid monotonicity: resolved types only suppress candidates whose
		// aggregated argument is provably not NUMERIC/BIGNUMERIC.
		argType := bqp011ResolvedArgType(ctx.Resolved, a, cand.fnID)
		switch argType {
		case "", "NUMERIC", "BIGNUMERIC":
		default:
			continue
		}

		reportBQP011(ctx, cand, argType)
	}
}

func bqp011CandidateAt(a *sqlir.FlatAST, id uint32) (bqp011Candidate, bool) {
	if a.Kind(id) != googlesql.ASTNodeKindAstCastExpression {
		return bqp011Candidate{}, false
	}

	fnID, dstType, ok := castInnerAndType(a, id)
	if !ok || dstType != "FLOAT64" || a.Kind(fnID) != googlesql.ASTNodeKindAstFunctionCall {
		return bqp011Candidate{}, false
	}

	typeID := a.Nodes[fnID].NextSibling
	if typeID == sqlir.InvalidNode || a.Nodes[typeID].NextSibling != sqlir.InvalidNode {
		// CAST ... FORMAT or AT TIME ZONE variants are not FLOAT64 narrowing casts.
		return bqp011Candidate{}, false
	}

	fn := a.Nodes[fnID]
	if fn.Flags&(sqlir.FlagDistinct|sqlir.FlagChainedCall) != 0 {
		return bqp011Candidate{}, false
	}

	name, args := functionCallNameAndArgs(a, fnID)
	if (name != "SUM" && name != "AVG") || len(args) != 1 || !bqp011ArgMayBeNumeric(a, args[0]) {
		return bqp011Candidate{}, false
	}

	return bqp011Candidate{castID: id, fnID: fnID, argID: args[0], typeID: typeID}, true
}

// bqp011ArgMayBeNumeric rejects arguments whose type is syntactically known to
// be INT64 or FLOAT64, where aggregating before the cast shuffles 8-byte values.
func bqp011ArgMayBeNumeric(a *sqlir.FlatAST, argID uint32) bool {
	switch a.Kind(argID) {
	case googlesql.ASTNodeKindAstStar,
		googlesql.ASTNodeKindAstIntLiteral,
		googlesql.ASTNodeKindAstFloatLiteral,
		googlesql.ASTNodeKindAstNamedArgument:
		return false
	case googlesql.ASTNodeKindAstCastExpression:
		_, t, ok := castInnerAndType(a, argID)

		return !ok || t == "NUMERIC" || t == "BIGNUMERIC" || t == "DECIMAL" || t == "BIGDECIMAL"
	default:
		return true
	}
}

// bqp011ResolvedArgType returns the resolved base type of the aggregate
// argument for the AST call fnID, or "" when no FlatResolved call matches.
func bqp011ResolvedArgType(resolved []*sqlir.FlatResolved, a *sqlir.FlatAST, fnID uint32) string {
	callee := a.Nodes[fnID].FirstChild
	if callee == sqlir.InvalidNode {
		return ""
	}

	cs := a.Nodes[callee]
	for _, fr := range resolved {
		if fr == nil {
			continue
		}

		for _, fc := range fr.FunctionCalls {
			if !fc.IsAggregate || (fc.FuncKey != "sum" && fc.FuncKey != "avg") || len(fc.ArgExprIDs) != 1 ||
				int(fc.ExprID) >= len(fr.Exprs) {
				continue
			}

			// Resolved aggregate calls carry the span of the function name.
			if e := fr.Exprs[fc.ExprID]; e.Start == cs.Start && e.End == cs.End {
				return fr.ExprBaseType(fc.ArgExprIDs[0])
			}
		}
	}

	return ""
}

func reportBQP011(ctx *StmtContext, cand bqp011Candidate, argType string) {
	a := ctx.FlatAST
	sql := ctx.StmtSQL
	castSp := nodeSpan(a, cand.castID)
	fnSp := nodeSpan(a, cand.fnID)
	argSp := nodeSpan(a, cand.argID)
	typeSp := nodeSpan(a, cand.typeID)

	castKw := "CAST"
	if a.Nodes[cand.castID].Flags&sqlir.FlagSafeCast != 0 {
		castKw = "SAFE_CAST"
	}

	if castSp.Start+len(castKw) > len(sql) {
		return
	}

	inner := sql[castSp.Start:castSp.Start+len(castKw)] + "(" + sql[argSp.Start:argSp.End] + " " +
		formatter.FormatKeyword("AS", ctx.PrintOpts) + " " + sql[typeSp.Start:typeSp.End] + ")"
	newText := sql[fnSp.Start:argSp.Start] + inner + sql[argSp.End:fnSp.End]

	msg := "narrowing to FLOAT64 after SUM/AVG shuffles 16- or 32-byte partial aggregates when the argument is NUMERIC or BIGNUMERIC; cast the argument to FLOAT64 before aggregating when approximate precision suffices"
	if argType != "" {
		msg = fmt.Sprintf("narrowing to FLOAT64 after aggregating %s shuffles 16- or 32-byte partial aggregates; cast the argument to FLOAT64 before aggregating when approximate precision suffices", argType)
	}

	ctx.Report(Finding{
		Code:    "BQP011",
		Span:    castSp,
		Message: msg,
		Fixes: []FixSpec{{
			Description:   "Cast the aggregate argument to FLOAT64 before aggregating",
			Applicability: ApplicabilityUnsafe,
			Edits:         []EditSpec{{Start: castSp.Start, End: castSp.End, NewText: newText}},
		}},
	})
}
