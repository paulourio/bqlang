package rules

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/internal/sqlir"
	"github.com/paulourio/bqlang/internal/syntax"
)

func referencesRuleBindings() []RuleBinding {
	return []RuleBinding{
		{
			// Two sources in one scope need a Join node: comma joins parse
			// as Join(COMMA) and every pipe JOIN stage holds a Join.
			Code:          "RF02",
			RequiredKinds: []googlesql.ASTNodeKind{googlesql.ASTNodeKindAstJoin},
			CheckStmt:     checkRF02,
		},
		{
			Code:           "RF05",
			RequiredTokens: syntax.MaskHasBacktick,
			ASTKinds:       []googlesql.ASTNodeKind{googlesql.ASTNodeKindAstIdentifier},
			CheckASTNode: func(ctx *ASTContext, nodeIdx uint32) {
				checkRF05Node(ctx, nodeIdx)
			},
		},
	}
}

// --- RF02: Unqualified column reference in multi-table query (TierHybrid) ---

type rf02IgnoreFilter struct {
	words map[string]struct{}
	re    *regexp.Regexp
}

func loadRF02IgnoreFilter(opts bqconfig.RuleOptions) (rf02IgnoreFilter, bool) {
	var f rf02IgnoreFilter
	if opts == nil {
		return f, false
	}

	if words, ok := opts.Strings("ignore_words"); ok && len(words) > 0 {
		f.words = make(map[string]struct{}, len(words))
		for _, w := range words {
			f.words[strings.ToLower(w)] = struct{}{}
		}
	}

	if pat, ok := opts.String("ignore_words_regex"); ok && pat != "" {
		f.re, _ = regexp.Compile(pat)
	}

	subqIgnore, _ := opts.Bool("subqueries_ignore_external_references")

	return f, subqIgnore
}

func (f rf02IgnoreFilter) matches(name string) bool {
	if name == "" {
		return true
	}

	if _, ok := f.words[strings.ToLower(name)]; ok {
		return true
	}

	if f.re != nil && f.re.MatchString(name) {
		return true
	}

	return false
}

type rf02Candidate struct {
	nodeID      uint32
	name        string
	span        syntax.ByteSpan
	inAliasable bool // inside GROUP BY / HAVING / QUALIFY / ORDER BY
}

func checkRF02(ctx *StmtContext) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	if !a.HasKind(googlesql.ASTNodeKindAstPathExpression) && !a.HasKind(googlesql.ASTNodeKindAstIdentifier) {
		return
	}

	ignoreFilter, subqIgnoreExt := loadRF02IgnoreFilter(ctx.RuleOptions("RF02"))

	// 1. Classic SELECT scopes with >= 2 FROM sources.
	for i := range a.Nodes {
		selID := uint32(i)
		if a.Kind(selID) != googlesql.ASTNodeKindAstSelect {
			continue
		}

		fromID := a.ChildByKind(selID, googlesql.ASTNodeKindAstFromClause)
		if fromID == sqlir.InvalidNode {
			continue
		}

		sources := collectFromSources(a, fromID)
		if len(sources) < 2 {
			continue
		}

		checkRF02SelectScope(ctx, a, selID, sources, ignoreFilter, subqIgnoreExt)
	}

	// 2. Pipe pipelines where a stage operates on >= 2 active sources
	// (e.g. FROM a |> JOIN b |> SELECT col, or FROM a JOIN b |> SELECT col).
	if a.HasKind(googlesql.ASTNodeKindAstPipeJoin) || a.HasKind(googlesql.ASTNodeKindAstFromQuery) {
		checkRF02PipeContainers(ctx, a, ignoreFilter, subqIgnoreExt)
	}
}

func checkRF02SelectScope(
	ctx *StmtContext,
	a *sqlir.FlatAST,
	selID uint32,
	sources []fromSourceInfo,
	ignoreFilter rf02IgnoreFilter,
	subqIgnoreExt bool,
) {
	selectAliases := collectSelectOutputAliasSet(a, selID)
	sourceAliases := collectFromSourceAliasSet(a, sources)
	locals := collectRF02LocalBindings(a, selID)

	var candidates []rf02Candidate
	candidates = collectRF02CandidatesInSubtree(a, selID, selectAliases, sourceAliases, locals, ignoreFilter, false, candidates)

	// Also inspect sibling ASTOrderBy on enclosing ASTQuery when selID is its direct query child.
	if p := a.Nodes[selID].Parent; p != sqlir.InvalidNode && a.Kind(p) == googlesql.ASTNodeKindAstQuery {
		if orderID := a.ChildByKind(p, googlesql.ASTNodeKindAstOrderBy); orderID != sqlir.InvalidNode {
			candidates = collectRF02CandidatesInSubtree(a, orderID, selectAliases, sourceAliases, locals, ignoreFilter, true, candidates)
		}
	}

	for _, cand := range candidates {
		emitRF02Candidate(ctx, a, sources, cand, subqIgnoreExt)
	}
}

func checkRF02PipeContainers(
	ctx *StmtContext,
	a *sqlir.FlatAST,
	ignoreFilter rf02IgnoreFilter,
	subqIgnoreExt bool,
) {
	for i := range a.Nodes {
		kind := a.Kind(uint32(i))
		if kind != googlesql.ASTNodeKindAstQuery && kind != googlesql.ASTNodeKindAstSubpipeline {
			continue
		}

		checkRF02SinglePipeContainer(ctx, a, uint32(i), kind, ignoreFilter, subqIgnoreExt)
	}
}

func checkRF02SinglePipeContainer(
	ctx *StmtContext,
	a *sqlir.FlatAST,
	containerID uint32,
	kind googlesql.ASTNodeKind,
	ignoreFilter rf02IgnoreFilter,
	subqIgnoreExt bool,
) {
	var sources []fromSourceInfo
	if kind == googlesql.ASTNodeKindAstSubpipeline {
		sources = subpipelineInitialSources(a, containerID)
	}

	pipeAddedCols := make(map[string]struct{})
	for c := a.Nodes[containerID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		ck := a.Kind(c)
		if ck == googlesql.ASTNodeKindAstPipeJoin {
			sources = stepPipeSources(a, c, sources)
			checkRF02PipeJoinOn(ctx, a, c, sources, pipeAddedCols, ignoreFilter, subqIgnoreExt)

			continue
		}

		if len(sources) >= 2 && isPipeExprStage(ck) {
			srcAliases := collectFromSourceAliasSet(a, sources)
			inAliasable := ck == googlesql.ASTNodeKindAstPipeOrderBy
			cands := collectRF02Range(a, c+1, a.Nodes[c].SubtreeEnd, nil, srcAliases, pipeAddedCols, ignoreFilter, inAliasable, nil)
			for _, cand := range cands {
				emitRF02Candidate(ctx, a, sources, cand, subqIgnoreExt)
			}
		}

		recordPipeStageAddedCols(a, c, ck, pipeAddedCols)
		sources = stepPipeSources(a, c, sources)
		if ck == googlesql.ASTNodeKindAstFromQuery && len(sources) >= 2 {
			srcAliases := collectFromSourceAliasSet(a, sources)
			cands := collectRF02Range(a, c+1, a.Nodes[c].SubtreeEnd, nil, srcAliases, pipeAddedCols, ignoreFilter, false, nil)
			for _, cand := range cands {
				emitRF02Candidate(ctx, a, sources, cand, subqIgnoreExt)
			}
		}

		if ck == googlesql.ASTNodeKindAstPipeAs || pipeStageResetsAliasScope(ck) {
			clear(pipeAddedCols)
		}
	}
}

func checkRF02PipeJoinOn(
	ctx *StmtContext,
	a *sqlir.FlatAST,
	joinStageID uint32,
	sources []fromSourceInfo,
	pipeAddedCols map[string]struct{},
	ignoreFilter rf02IgnoreFilter,
	subqIgnoreExt bool,
) {
	if len(sources) < 2 {
		return
	}

	joinID := a.ChildByKind(joinStageID, googlesql.ASTNodeKindAstJoin)
	if joinID == sqlir.InvalidNode {
		return
	}

	onID := a.ChildByKind(joinID, googlesql.ASTNodeKindAstOnClause)
	if onID == sqlir.InvalidNode {
		return
	}

	srcAliases := collectFromSourceAliasSet(a, sources)
	cands := collectRF02Range(a, onID+1, a.Nodes[onID].SubtreeEnd, nil, srcAliases, pipeAddedCols, ignoreFilter, false, nil)
	for _, cand := range cands {
		emitRF02Candidate(ctx, a, sources, cand, subqIgnoreExt)
	}
}

func recordPipeStageAddedCols(a *sqlir.FlatAST, stageID uint32, ck googlesql.ASTNodeKind, added map[string]struct{}) {
	switch ck {
	case googlesql.ASTNodeKindAstPipeExtend, googlesql.ASTNodeKindAstPipeWindow:
		listID := a.ChildByKind(stageID, googlesql.ASTNodeKindAstSelectList)
		if listID == sqlir.InvalidNode {
			if selID := a.ChildByKind(stageID, googlesql.ASTNodeKindAstSelect); selID != sqlir.InvalidNode {
				listID = a.ChildByKind(selID, googlesql.ASTNodeKindAstSelectList)
			}
		}

		recordSelectListCols(a, listID, added)
	case googlesql.ASTNodeKindAstPipeRename:
		recordPipeRenameCols(a, stageID, added)
	default:
	}
}

func recordSelectListCols(a *sqlir.FlatAST, listID uint32, added map[string]struct{}) {
	if listID == sqlir.InvalidNode {
		return
	}

	for colID := a.Nodes[listID].FirstChild; colID != sqlir.InvalidNode; colID = a.Nodes[colID].NextSibling {
		if a.Kind(colID) != googlesql.ASTNodeKindAstSelectColumn {
			continue
		}

		if name, _ := selectColumnEffectiveNameAndSpan(a, colID); name != "" {
			added[strings.ToLower(name)] = struct{}{}
		}
	}
}

func recordPipeRenameCols(a *sqlir.FlatAST, stageID uint32, added map[string]struct{}) {
	for item := a.Nodes[stageID].FirstChild; item != sqlir.InvalidNode; item = a.Nodes[item].NextSibling {
		if a.Kind(item) != googlesql.ASTNodeKindAstPipeRenameItem {
			continue
		}

		oldID := a.Nodes[item].FirstChild
		if oldID == sqlir.InvalidNode {
			continue
		}

		if newID := a.Nodes[oldID].NextSibling; newID != sqlir.InvalidNode {
			if name := identValue(a, newID); name != "" {
				added[strings.ToLower(name)] = struct{}{}
			}
		}
	}
}

func isPipeExprStage(k googlesql.ASTNodeKind) bool {
	switch k {
	case googlesql.ASTNodeKindAstPipeSelect,
		googlesql.ASTNodeKindAstPipeWhere,
		googlesql.ASTNodeKindAstPipeExtend,
		googlesql.ASTNodeKindAstPipeAggregate,
		googlesql.ASTNodeKindAstPipeWindow,
		googlesql.ASTNodeKindAstPipeSet,
		googlesql.ASTNodeKindAstPipeOrderBy,
		googlesql.ASTNodeKindAstPipeDistinct:
		return true
	default:
		return false
	}
}

func collectSelectOutputAliasSet(a *sqlir.FlatAST, selID uint32) map[string]struct{} {
	listID := a.ChildByKind(selID, googlesql.ASTNodeKindAstSelectList)
	if listID == sqlir.InvalidNode {
		return nil
	}

	out := make(map[string]struct{})
	for colID := a.Nodes[listID].FirstChild; colID != sqlir.InvalidNode; colID = a.Nodes[colID].NextSibling {
		if a.Kind(colID) != googlesql.ASTNodeKindAstSelectColumn {
			continue
		}

		if name, _ := selectColumnEffectiveNameAndSpan(a, colID); name != "" {
			out[strings.ToLower(name)] = struct{}{}
		}
	}

	return out
}

func collectFromSourceAliasSet(a *sqlir.FlatAST, sources []fromSourceInfo) map[string]struct{} {
	out := make(map[string]struct{}, len(sources))
	for _, src := range sources {
		if exposed := effectiveExposedAlias(a, src); exposed != "" {
			out[strings.ToLower(exposed)] = struct{}{}
		}

		// Also include WITH OFFSET alias attached to UNNEST/FROM source if present.
		if withOff := findSourceWithOffsetNode(a, src.nodeID); withOff != sqlir.InvalidNode {
			offAlias := extractNodeAlias(a, withOff)
			if offAlias == "" {
				offAlias = "offset"
			}

			out[strings.ToLower(offAlias)] = struct{}{}
		}
	}

	return out
}

func collectRF02LocalBindings(a *sqlir.FlatAST, nodeID uint32) map[string]struct{} {
	locals := make(map[string]struct{})
	for _, dv := range a.Scope().DeclaredVars() {
		if dv.DeclNode < nodeID {
			locals[dv.LowerName] = struct{}{}
		}
	}

	for cur := a.Nodes[nodeID].Parent; cur != sqlir.InvalidNode; cur = a.Nodes[cur].Parent {
		if a.Kind(cur) == googlesql.ASTNodeKindAstForInStatement {
			if varID := a.ChildByKind(cur, googlesql.ASTNodeKindAstIdentifier); varID != sqlir.InvalidNode {
				if name := identValue(a, varID); name != "" {
					locals[strings.ToLower(name)] = struct{}{}
				}
			}
		}
	}

	return locals
}

func collectRF02CandidatesInSubtree(
	a *sqlir.FlatAST,
	rootID uint32,
	selectAliases, sourceAliases, locals map[string]struct{},
	ignoreFilter rf02IgnoreFilter,
	parentAliasable bool,
	out []rf02Candidate,
) []rf02Candidate {
	return collectRF02Range(a, rootID+1, a.Nodes[rootID].SubtreeEnd, selectAliases, sourceAliases, locals, ignoreFilter, parentAliasable, out)
}

func collectRF02Range(
	a *sqlir.FlatAST,
	startNode, endNode uint32,
	selectAliases, sourceAliases, locals map[string]struct{},
	ignoreFilter rf02IgnoreFilter,
	parentAliasable bool,
	out []rf02Candidate,
) []rf02Candidate {
	for i := startNode; i < endNode; {
		switch a.Kind(i) {
		case googlesql.ASTNodeKindAstQuery,
			googlesql.ASTNodeKindAstTableSubquery,
			googlesql.ASTNodeKindAstExpressionSubquery,
			googlesql.ASTNodeKindAstGraphTableQuery,
			googlesql.ASTNodeKindAstPivotClause,
			googlesql.ASTNodeKindAstUnpivotClause,
			googlesql.ASTNodeKindAstMatchRecognizeClause,
			googlesql.ASTNodeKindAstWithClause,
			googlesql.ASTNodeKindAstAlias,
			googlesql.ASTNodeKindAstUsingClause,
			googlesql.ASTNodeKindAstStarExceptList,
			googlesql.ASTNodeKindAstColumnList,
			googlesql.ASTNodeKindAstParameterExpr,
			googlesql.ASTNodeKindAstSystemVariableExpr,
			googlesql.ASTNodeKindAstHint,
			googlesql.ASTNodeKindAstOptionsList,
			googlesql.ASTNodeKindAstTablePathExpression,
			// Type subtrees (CAST/SAFE_CAST targets, typed ARRAY/STRUCT
			// constructors) hold type names as path expressions; they are
			// never column references.
			googlesql.ASTNodeKindAstSimpleType,
			googlesql.ASTNodeKindAstArrayType,
			googlesql.ASTNodeKindAstStructType,
			googlesql.ASTNodeKindAstMapType,
			googlesql.ASTNodeKindAstRangeType,
			googlesql.ASTNodeKindAstFunctionType,
			googlesql.ASTNodeKindAstTemplatedParameterType,
			googlesql.ASTNodeKindAstTypeParameterList:
			i = a.Nodes[i].SubtreeEnd

			continue

		case googlesql.ASTNodeKindAstNamedArgument:
			if first := a.Nodes[i].FirstChild; first != sqlir.InvalidNode {
				i = a.Nodes[first].SubtreeEnd

				continue
			}

		case googlesql.ASTNodeKindAstFunctionCall, googlesql.ASTNodeKindAstTvf:
			callee := a.Nodes[i].FirstChild
			if callee != sqlir.InvalidNode && a.Kind(callee) == googlesql.ASTNodeKindAstPathExpression {
				i = a.Nodes[callee].SubtreeEnd

				continue
			}

		case googlesql.ASTNodeKindAstWithExpression:
			inAl := parentAliasable || isAliasableAncestor(a, i)
			out = collectRF02InWithExpr(a, i, selectAliases, sourceAliases, locals, ignoreFilter, inAl, out)
			i = a.Nodes[i].SubtreeEnd

			continue

		case googlesql.ASTNodeKindAstLambda:
			inAl := parentAliasable || isAliasableAncestor(a, i)
			out = collectRF02InLambda(a, i, selectAliases, sourceAliases, locals, ignoreFilter, inAl, out)
			i = a.Nodes[i].SubtreeEnd

			continue

		case googlesql.ASTNodeKindAstFromClause:
			out = collectRF02InFromClause(a, i, selectAliases, sourceAliases, locals, ignoreFilter, out)
			i = a.Nodes[i].SubtreeEnd

			continue

		case googlesql.ASTNodeKindAstDotIdentifier:
			if recv := a.Nodes[i].FirstChild; recv != sqlir.InvalidNode {
				inAl := parentAliasable || isAliasableAncestor(a, i)
				out = collectRF02Range(a, recv, a.Nodes[recv].SubtreeEnd, selectAliases, sourceAliases, locals, ignoreFilter, inAl, out)
			}

			i = a.Nodes[i].SubtreeEnd

			continue

		case googlesql.ASTNodeKindAstPathExpression:
			inAl := parentAliasable || isAliasableAncestor(a, i)
			out = maybeAppendRF02Path(a, i, selectAliases, sourceAliases, locals, ignoreFilter, inAl, out)
			i = a.Nodes[i].SubtreeEnd

			continue

		default:
		}

		i++
	}

	return out
}

func collectRF02InFromClause(
	a *sqlir.FlatAST,
	fromID uint32,
	selectAliases, sourceAliases, locals map[string]struct{},
	ignoreFilter rf02IgnoreFilter,
	out []rf02Candidate,
) []rf02Candidate {
	for n := fromID + 1; n < a.Nodes[fromID].SubtreeEnd; {
		nk := a.Kind(n)
		if nk == googlesql.ASTNodeKindAstOnClause {
			out = collectRF02Range(a, n+1, a.Nodes[n].SubtreeEnd, selectAliases, sourceAliases, locals, ignoreFilter, false, out)
			n = a.Nodes[n].SubtreeEnd

			continue
		}

		if nk == googlesql.ASTNodeKindAstQuery || nk == googlesql.ASTNodeKindAstTableSubquery || nk == googlesql.ASTNodeKindAstUsingClause {
			n = a.Nodes[n].SubtreeEnd

			continue
		}

		n++
	}

	return out
}

func collectRF02InWithExpr(
	a *sqlir.FlatAST,
	withID uint32,
	selectAliases, sourceAliases, outerLocals map[string]struct{},
	ignoreFilter rf02IgnoreFilter,
	inAliasable bool,
	out []rf02Candidate,
) []rf02Candidate {
	varList := a.Nodes[withID].FirstChild
	if varList == sqlir.InvalidNode {
		return out
	}

	locals := make(map[string]struct{}, len(outerLocals)+4)
	for k := range outerLocals {
		locals[k] = struct{}{}
	}

	for colID := a.Nodes[varList].FirstChild; colID != sqlir.InvalidNode; colID = a.Nodes[colID].NextSibling {
		if a.Kind(colID) != googlesql.ASTNodeKindAstSelectColumn {
			continue
		}

		if exprID := selectColExprNode(a, colID); exprID != sqlir.InvalidNode {
			out = collectRF02Range(a, exprID, a.Nodes[exprID].SubtreeEnd, selectAliases, sourceAliases, locals, ignoreFilter, inAliasable, out)
		}

		if vName := extractNodeAlias(a, colID); vName != "" {
			locals[strings.ToLower(vName)] = struct{}{}
		}
	}

	if bodyExpr := a.Nodes[varList].NextSibling; bodyExpr != sqlir.InvalidNode {
		out = collectRF02Range(a, bodyExpr, a.Nodes[bodyExpr].SubtreeEnd, selectAliases, sourceAliases, locals, ignoreFilter, inAliasable, out)
	}

	return out
}

func collectRF02InLambda(
	a *sqlir.FlatAST,
	lambdaID uint32,
	selectAliases, sourceAliases, outerLocals map[string]struct{},
	ignoreFilter rf02IgnoreFilter,
	inAliasable bool,
	out []rf02Candidate,
) []rf02Candidate {
	argList := a.Nodes[lambdaID].FirstChild
	if argList == sqlir.InvalidNode {
		return out
	}

	locals := make(map[string]struct{}, len(outerLocals)+4)
	for k := range outerLocals {
		locals[k] = struct{}{}
	}

	for n := argList; n < a.Nodes[argList].SubtreeEnd; n++ {
		if a.Kind(n) == googlesql.ASTNodeKindAstIdentifier {
			if name := identValue(a, n); name != "" {
				locals[strings.ToLower(name)] = struct{}{}
			}
		}
	}

	if bodyExpr := a.Nodes[argList].NextSibling; bodyExpr != sqlir.InvalidNode {
		out = collectRF02Range(a, bodyExpr, a.Nodes[bodyExpr].SubtreeEnd, selectAliases, sourceAliases, locals, ignoreFilter, inAliasable, out)
	}

	return out
}

func isAliasableAncestor(a *sqlir.FlatAST, id uint32) bool {
	for cur := a.Nodes[id].Parent; cur != sqlir.InvalidNode; cur = a.Nodes[cur].Parent {
		switch a.Kind(cur) {
		case googlesql.ASTNodeKindAstGroupBy,
			googlesql.ASTNodeKindAstHaving,
			googlesql.ASTNodeKindAstQualify,
			googlesql.ASTNodeKindAstOrderBy:
			return true
		case googlesql.ASTNodeKindAstSelect,
			googlesql.ASTNodeKindAstQuery,
			googlesql.ASTNodeKindAstSubpipeline:
			return false
		default:
		}
	}

	return false
}

func maybeAppendRF02Path(
	a *sqlir.FlatAST,
	pathID uint32,
	selectAliases, sourceAliases, locals map[string]struct{},
	ignoreFilter rf02IgnoreFilter,
	inAliasable bool,
	out []rf02Candidate,
) []rf02Candidate {
	parts := a.PathParts(pathID)
	if len(parts) != 1 {
		return out
	}

	name := parts[0]
	lower := strings.ToLower(name)
	if name == "" || strings.EqualFold(name, "_TABLE_SUFFIX") {
		return out
	}

	if _, isSource := sourceAliases[lower]; isSource {
		return out
	}

	if _, isLocal := locals[lower]; isLocal {
		return out
	}

	if inAliasable {
		if _, isSelAlias := selectAliases[lower]; isSelAlias {
			return out
		}
	}

	if ignoreFilter.matches(name) {
		return out
	}

	return append(out, rf02Candidate{
		nodeID:      pathID,
		name:        name,
		span:        nodeSpan(a, pathID),
		inAliasable: inAliasable,
	})
}

func emitRF02Candidate(
	ctx *StmtContext,
	a *sqlir.FlatAST,
	sources []fromSourceInfo,
	cand rf02Candidate,
	subqIgnoreExt bool,
) {
	var fixes []FixSpec
	if len(ctx.Resolved) > 0 {
		cr, fr, found := findResolvedColRefBySpan(ctx.Resolved, cand.span)
		if !found {
			if isZeroSpanOrderOrPartitionExpr(a, cand.nodeID) {
				emitRF02ZeroSpanOrderBy(ctx, a, sources, cand, subqIgnoreExt)

				return
			}

			if isPassThroughSelectColExpr(a, cand.nodeID) {
				emitRF02PassThroughSelectCol(ctx, a, sources, cand, subqIgnoreExt)
			}

			// Resolved mode succeeded and proved this identifier is not a table column ref
			// (e.g. SELECT alias, DECLARE var, system variable, or non-table expression).
			return
		}

		if subqIgnoreExt && cr.IsCorrelated {
			return
		}

		if isResolvedScalarUnnestCol(fr, cr) {
			return
		}

		if alias := resolveOwningSourceAlias(a, fr, sources, cr); alias != "" {
			fixes = []FixSpec{
				{
					Description:   fmt.Sprintf("Qualify column with %s.", alias),
					Applicability: ApplicabilitySafe,
					Edits: []EditSpec{
						{
							Start:   cand.span.Start,
							End:     cand.span.Start,
							NewText: alias + ".",
						},
					},
				},
			}
		}
	}

	ctx.Report(Finding{
		Code:    "RF02",
		Span:    cand.span,
		Message: fmt.Sprintf("unqualified column reference %q in multi-table query", cand.name),
		Fixes:   fixes,
	})
}

func emitRF02ZeroSpanOrderBy(
	ctx *StmtContext,
	a *sqlir.FlatAST,
	sources []fromSourceInfo,
	cand rf02Candidate,
	subqIgnoreExt bool,
) {
	inScopeAlias, shouldEmit := resolveZeroSpanOrderByState(ctx.Resolved, a, sources, cand.name, subqIgnoreExt)
	if !shouldEmit {
		return
	}

	reportRF02CandidateWithAlias(ctx, cand, inScopeAlias)
}

func emitRF02PassThroughSelectCol(
	ctx *StmtContext,
	a *sqlir.FlatAST,
	sources []fromSourceInfo,
	cand rf02Candidate,
	subqIgnoreExt bool,
) {
	alias, shouldEmit := resolvePassThroughSelectColState(ctx.Resolved, a, sources, cand, subqIgnoreExt)
	if !shouldEmit {
		return
	}

	reportRF02CandidateWithAlias(ctx, cand, alias)
}

func reportRF02CandidateWithAlias(ctx *StmtContext, cand rf02Candidate, alias string) {
	var fixes []FixSpec
	if alias != "" {
		fixes = []FixSpec{
			{
				Description:   fmt.Sprintf("Qualify column with %s.", alias),
				Applicability: ApplicabilitySafe,
				Edits: []EditSpec{
					{
						Start:   cand.span.Start,
						End:     cand.span.Start,
						NewText: alias + ".",
					},
				},
			},
		}
	}

	ctx.Report(Finding{
		Code:    "RF02",
		Span:    cand.span,
		Message: fmt.Sprintf("unqualified column reference %q in multi-table query", cand.name),
		Fixes:   fixes,
	})
}

func isPassThroughSelectColExpr(a *sqlir.FlatAST, id uint32) bool {
	if a == nil || id == sqlir.InvalidNode {
		return false
	}

	parent := a.Nodes[id].Parent
	if parent == sqlir.InvalidNode || a.Kind(parent) != googlesql.ASTNodeKindAstSelectColumn {
		return false
	}

	if selectColExprNode(a, parent) != id {
		return false
	}

	listID := a.Nodes[parent].Parent
	if listID == sqlir.InvalidNode || a.Kind(listID) != googlesql.ASTNodeKindAstSelectList {
		return false
	}

	ownerID := a.Nodes[listID].Parent
	if ownerID == sqlir.InvalidNode {
		return false
	}

	switch a.Kind(ownerID) {
	case googlesql.ASTNodeKindAstSelect,
		googlesql.ASTNodeKindAstPipeSelect,
		googlesql.ASTNodeKindAstPipeExtend,
		googlesql.ASTNodeKindAstPipeWindow:
		return true
	default:
		return false
	}
}

func resolvePassThroughSelectColState(
	resolved []*sqlir.FlatResolved,
	a *sqlir.FlatAST,
	sources []fromSourceInfo,
	cand rf02Candidate,
	subqIgnoreExt bool,
) (inScopeAlias string, shouldEmit bool) {
	for _, fr := range resolved {
		if fr == nil {
			continue
		}

		if isPassThroughScalarUnnestCol(fr, a, sources, cand.name) {
			return "", false
		}

		matched := collectPassThroughMatchingSources(fr, a, sources, cand.name)
		if len(matched) == 1 {
			return formatQualifierFromSource(a, matched[0]), true
		}

		if len(matched) > 1 {
			if shared, ok := sharedPipeAsQualifier(a, matched); ok {
				return shared, true
			}

			return disambiguatePassThroughSourceAlias(fr, a, sources, cand), true
		}

		if isCorrelatedPassThroughSubqueryCol(fr, cand) {
			if subqIgnoreExt {
				return "", false
			}

			return "", true
		}
	}

	return "", false
}

func isPassThroughScalarUnnestCol(
	fr *sqlir.FlatResolved,
	a *sqlir.FlatAST,
	sources []fromSourceInfo,
	candName string,
) bool {
	if len(fr.ArrayScans) == 0 {
		return false
	}

	for _, arr := range fr.ArrayScans {
		if !arrayScanBelongsToSources(a, sources, arr) {
			continue
		}

		if resolvedColMatchesName(fr, arr.ElemColID, candName) ||
			resolvedColMatchesName(fr, arr.OffsetColID, candName) {
			return true
		}

		for _, elemID := range arr.ElementColIDs {
			if resolvedColMatchesName(fr, elemID, candName) {
				return true
			}
		}
	}

	return false
}

func arrayScanBelongsToSources(a *sqlir.FlatAST, sources []fromSourceInfo, arr sqlir.ArrayScanInfo) bool {
	hasSpan := arr.Start < arr.End
	for _, src := range sources {
		if src.kind != fromSourceUnnest {
			continue
		}

		if !hasSpan {
			return true
		}

		srcSp := nodeSpan(a, src.nodeID)
		if int(arr.Start) >= srcSp.Start && int(arr.End) <= srcSp.End {
			return true
		}
	}

	return false
}

func collectPassThroughMatchingSources(
	fr *sqlir.FlatResolved,
	a *sqlir.FlatAST,
	sources []fromSourceInfo,
	candName string,
) []fromSourceInfo {
	var matched []fromSourceInfo
	for _, src := range sources {
		if sourceExposesPassThroughCol(fr, a, src, candName) {
			matched = append(matched, src)
		}
	}

	return matched
}

func sharedPipeAsQualifier(a *sqlir.FlatAST, matched []fromSourceInfo) (string, bool) {
	if len(matched) == 0 || !matched[0].hasPipeAs || matched[0].pipeAsNode == sqlir.InvalidNode {
		return "", false
	}

	pipeAsNode := matched[0].pipeAsNode
	for _, src := range matched[1:] {
		if !src.hasPipeAs || src.pipeAsNode != pipeAsNode {
			return "", false
		}
	}

	q := formatQualifierFromSource(a, matched[0])

	return q, q != ""
}

func sourceExposesPassThroughCol(
	fr *sqlir.FlatResolved,
	a *sqlir.FlatAST,
	src fromSourceInfo,
	candName string,
) bool {
	srcSp := nodeSpan(a, src.nodeID)
	switch src.kind {
	case fromSourceTable:
		baseExposes := tableOrWithRefExposesCol(fr, a, src, srcSp, candName)
		if src.schemaModified && src.hasPipeAs && src.pipeAsNode != sqlir.InvalidNode {
			return pipeModifiedSourceExposesCol(a, src, baseExposes, candName)
		}

		return baseExposes

	case fromSourceSubquery:
		return subquerySourceExposesCol(fr, a, src, srcSp, candName)

	case fromSourceTVF, fromSourceGraph:
		return columnsTableNameExposesCol(fr, a, src, candName)

	default:
		return false
	}
}

func tableOrWithRefExposesCol(
	fr *sqlir.FlatResolved,
	a *sqlir.FlatAST,
	src fromSourceInfo,
	srcSp syntax.ByteSpan,
	candName string,
) bool {
	foundScan := false
	for _, sc := range fr.TableScans {
		if (!sc.HasResolvedSpan && sc.Start >= sc.End) ||
			int(sc.Start) < srcSp.Start || int(sc.End) > srcSp.End {
			continue
		}

		foundScan = true
		if tableScanHasColName(sc, candName) {
			return true
		}
	}

	if foundScan {
		return false
	}

	for _, wr := range fr.WithRefs {
		if withRefMatchesSource(fr, a, wr, src, srcSp) && withRefHasColName(fr, wr, candName) {
			return true
		}
	}

	return false
}

func pipeModifiedSourceExposesCol(
	a *sqlir.FlatAST,
	src fromSourceInfo,
	baseExposes bool,
	candName string,
) bool {
	containerID := a.Nodes[src.pipeAsNode].Parent
	if containerID == sqlir.InvalidNode {
		return baseExposes
	}

	startStage := containingChildInContainer(a, containerID, src.nodeID)
	if startStage == sqlir.InvalidNode {
		return baseExposes
	}

	return stepPipeModifiersUpTo(a, a.Nodes[startStage].NextSibling, src.pipeAsNode, baseExposes, candName)
}

func containingChildInContainer(a *sqlir.FlatAST, containerID, nodeID uint32) uint32 {
	for cur := nodeID; cur != sqlir.InvalidNode; cur = a.Nodes[cur].Parent {
		if a.Nodes[cur].Parent == containerID {
			return cur
		}
	}

	return sqlir.InvalidNode
}

func stepPipeModifiersUpTo(
	a *sqlir.FlatAST,
	firstStage, stopStage uint32,
	exposes bool,
	candName string,
) bool {
	q := &colBindingQuery{visited: make(map[uint32]bool), strictExplicit: true}
	for c := firstStage; c != sqlir.InvalidNode && c != stopStage; c = a.Nodes[c].NextSibling {
		switch a.Kind(c) {
		case googlesql.ASTNodeKindAstPipeExtend,
			googlesql.ASTNodeKindAstPipeWindow,
			googlesql.ASTNodeKindAstPipeDrop,
			googlesql.ASTNodeKindAstPipeRename,
			googlesql.ASTNodeKindAstPipeSet:
			exposes = stepPipeExposesColumnAST(a, c, exposes, candName, q)
		default:
		}
	}

	return exposes
}

func tableScanHasColName(sc sqlir.TableScanInfo, candName string) bool {
	for _, colName := range sc.TableColNames {
		if strings.EqualFold(colName, candName) {
			return true
		}
	}

	return false
}

func withRefMatchesSource(
	fr *sqlir.FlatResolved,
	a *sqlir.FlatAST,
	wr sqlir.WithRefInfo,
	src fromSourceInfo,
	srcSp syntax.ByteSpan,
) bool {
	if int(wr.NodeIdx) < len(fr.Exprs) {
		we := fr.Exprs[wr.NodeIdx]
		if we.Start < we.End {
			return int(we.Start) >= srcSp.Start && int(we.End) <= srcSp.End
		}
	}

	return len(src.parts) == 1 && strings.EqualFold(src.parts[0], wr.Name) &&
		(len(wr.ColIDs) == 0 || columnsTableNameExposesColFromIDs(fr, a, src, wr.ColIDs))
}

func withRefHasColName(fr *sqlir.FlatResolved, wr sqlir.WithRefInfo, candName string) bool {
	for _, colID := range wr.ColIDs {
		if resolvedColMatchesName(fr, colID, candName) {
			return true
		}
	}

	return false
}

func subquerySourceExposesCol(
	fr *sqlir.FlatResolved,
	a *sqlir.FlatAST,
	src fromSourceInfo,
	srcSp syntax.ByteSpan,
	candName string,
) bool {
	if isPipeStageKind(a.Kind(src.nodeID)) {
		return pipeStageSourceExposesCol(fr, a, src, srcSp, candName)
	}

	if exposed, decided := subqueryExplicitSelectExposesCol(a, src, candName); decided {
		return exposed
	}

	for _, cc := range fr.ComputedCols {
		if resolvedColMatchesName(fr, cc.ColID, candName) && exprNodeInSpan(fr, cc.NodeIdx, cc.ExprID, srcSp) {
			return true
		}
	}

	if setOpsInSpanExposeCol(fr, srcSp, candName) {
		return true
	}

	if tableScansInSpanExposeCol(fr, srcSp, candName) {
		return true
	}

	return columnsTableNameExposesCol(fr, a, src, candName)
}

func pipeStageSourceExposesCol(
	fr *sqlir.FlatResolved,
	a *sqlir.FlatAST,
	src fromSourceInfo,
	srcSp syntax.ByteSpan,
	candName string,
) bool {
	exposes := false
	strictQ := &colBindingQuery{visited: make(map[uint32]bool), strictExplicit: true}

	switch a.Kind(src.nodeID) {
	case googlesql.ASTNodeKindAstPipeSelect:
		selID := a.ChildByKind(src.nodeID, googlesql.ASTNodeKindAstSelect)
		if selID != sqlir.InvalidNode {
			listID := a.ChildByKind(selID, googlesql.ASTNodeKindAstSelectList)
			prevExposes := false
			if selectListHasWildcard(a, listID) {
				prevExposes = len(collectPassThroughMatchingSources(fr, a, pipeFromSources(a, src.nodeID), candName)) > 0
			}

			exposes = selectExposesColumnAST(a, selID, prevExposes, candName, strictQ)
		}

	case googlesql.ASTNodeKindAstPipeAggregate:
		selID := a.ChildByKind(src.nodeID, googlesql.ASTNodeKindAstSelect)
		if selID != sqlir.InvalidNode {
			exposes = selectExposesColumnAST(a, selID, false, candName, strictQ) ||
				pipeAggregateGroupByExposesColumnAST(a, selID, candName)
		}

	case googlesql.ASTNodeKindAstPipeSetOperation:
		exposes = setOpsInSpanExposeCol(fr, srcSp, candName) || columnsTableNameExposesCol(fr, a, src, candName)

	default:
		exposes = stepPipeExposesColumnAST(a, src.nodeID, false, candName, strictQ) ||
			columnsTableNameExposesCol(fr, a, src, candName)
	}

	if src.hasPipeAs && src.pipeAsNode != sqlir.InvalidNode {
		return stepPipeModifiersUpTo(a, a.Nodes[src.nodeID].NextSibling, src.pipeAsNode, exposes, candName)
	}

	return exposes
}

func subqueryExplicitSelectExposesCol(a *sqlir.FlatAST, src fromSourceInfo, candName string) (exposed, decided bool) {
	if a.Kind(src.nodeID) != googlesql.ASTNodeKindAstTableSubquery {
		return false, false
	}

	qID := a.ChildByKind(src.nodeID, googlesql.ASTNodeKindAstQuery)
	if qID == sqlir.InvalidNode {
		return false, false
	}

	if queryHasPipeStageChild(a, qID) {
		if queryExposesColumnAST(a, qID, candName, &colBindingQuery{visited: make(map[uint32]bool), strictExplicit: true}) {
			return true, true
		}

		if !queryExposesColumnAST(a, qID, candName, &colBindingQuery{visited: make(map[uint32]bool)}) {
			return false, true
		}

		return false, false
	}

	selID := a.ChildByKind(qID, googlesql.ASTNodeKindAstSelect)
	if selID == sqlir.InvalidNode {
		return false, false
	}

	listID := a.ChildByKind(selID, googlesql.ASTNodeKindAstSelectList)
	if listID == sqlir.InvalidNode {
		return false, false
	}

	if selectListHasWildcard(a, listID) {
		return selectListExplicitOrExceptDecision(a, selID, listID, candName)
	}

	aliases := collectSelectOutputAliasSet(a, selID)
	_, ok := aliases[strings.ToLower(candName)]

	return ok, true
}

func queryHasPipeStageChild(a *sqlir.FlatAST, qID uint32) bool {
	for ch := a.Nodes[qID].FirstChild; ch != sqlir.InvalidNode; ch = a.Nodes[ch].NextSibling {
		if isPipeStageKind(a.Kind(ch)) {
			return true
		}
	}

	return false
}

func selectListExplicitOrExceptDecision(
	a *sqlir.FlatAST,
	selID, listID uint32,
	candName string,
) (exposed, decided bool) {
	aliases := collectSelectOutputAliasSet(a, selID)
	if _, ok := aliases[strings.ToLower(candName)]; ok {
		return true, true
	}

	hasWildcard := false
	allWildcardsExclude := true
	for colID := a.Nodes[listID].FirstChild; colID != sqlir.InvalidNode; colID = a.Nodes[colID].NextSibling {
		if a.Kind(colID) != googlesql.ASTNodeKindAstSelectColumn {
			continue
		}

		exprID := selectColExprNode(a, colID)
		if exprID == sqlir.InvalidNode {
			continue
		}

		switch a.Kind(exprID) {
		case googlesql.ASTNodeKindAstStar, googlesql.ASTNodeKindAstDotStar:
			hasWildcard = true
			allWildcardsExclude = false
		case googlesql.ASTNodeKindAstStarWithModifiers, googlesql.ASTNodeKindAstDotStarWithModifiers:
			hasWildcard = true
			modID := a.ChildByKind(exprID, googlesql.ASTNodeKindAstStarModifiers)
			if starModifiersReplaceName(a, modID, candName) {
				return true, true
			}

			if !starModifiersExcludeName(a, modID, candName) {
				allWildcardsExclude = false
			}
		default:
		}
	}

	if hasWildcard && allWildcardsExclude {
		return false, true
	}

	return false, false
}

func setOpsInSpanExposeCol(fr *sqlir.FlatResolved, srcSp syntax.ByteSpan, candName string) bool {
	for _, op := range fr.SetOps {
		if int(op.NodeIdx) < len(fr.Exprs) {
			oe := fr.Exprs[op.NodeIdx]
			if oe.Start < oe.End && (int(oe.Start) < srcSp.Start || int(oe.End) > srcSp.End) {
				continue
			}
		}

		if joinScanHasColName(fr, op.OutputColIDs, candName) {
			return true
		}
	}

	return false
}

func tableScansInSpanExposeCol(fr *sqlir.FlatResolved, srcSp syntax.ByteSpan, candName string) bool {
	for _, sc := range fr.TableScans {
		if (sc.HasResolvedSpan || sc.Start < sc.End) &&
			int(sc.Start) >= srcSp.Start && int(sc.End) <= srcSp.End &&
			tableScanHasColName(sc, candName) {
			return true
		}
	}

	return false
}

func selectListHasWildcard(a *sqlir.FlatAST, listID uint32) bool {
	if a == nil || listID == sqlir.InvalidNode {
		return false
	}

	for colID := a.Nodes[listID].FirstChild; colID != sqlir.InvalidNode; colID = a.Nodes[colID].NextSibling {
		if a.Kind(colID) != googlesql.ASTNodeKindAstSelectColumn {
			continue
		}

		exprID := selectColExprNode(a, colID)
		if exprID == sqlir.InvalidNode {
			continue
		}

		switch a.Kind(exprID) {
		case googlesql.ASTNodeKindAstStar,
			googlesql.ASTNodeKindAstDotStar,
			googlesql.ASTNodeKindAstStarWithModifiers,
			googlesql.ASTNodeKindAstDotStarWithModifiers:
			return true
		default:
		}
	}

	return false
}

func exprNodeInSpan(fr *sqlir.FlatResolved, nodeIdx, exprID uint32, sp syntax.ByteSpan) bool {
	if int(nodeIdx) < len(fr.Exprs) {
		n := fr.Exprs[nodeIdx]
		if n.Start < n.End {
			return int(n.Start) >= sp.Start && int(n.End) <= sp.End
		}
	}

	if exprID != sqlir.InvalidNode && int(exprID) < len(fr.Exprs) {
		e := fr.Exprs[exprID]
		if e.Start < e.End {
			return int(e.Start) >= sp.Start && int(e.End) <= sp.End
		}
	}

	return false
}

func columnsTableNameExposesCol(
	fr *sqlir.FlatResolved,
	a *sqlir.FlatAST,
	src fromSourceInfo,
	candName string,
) bool {
	alias := extractNodeAlias(a, src.nodeID)
	exposed := effectiveExposedAlias(a, src)
	tail := pathTail(src.parts)

	for _, col := range fr.Columns {
		if !strings.EqualFold(col.Name, candName) || col.TableName == "" {
			continue
		}

		if (alias != "" && strings.EqualFold(col.TableName, alias)) ||
			(exposed != "" && strings.EqualFold(col.TableName, exposed)) ||
			(tail != "" && strings.EqualFold(col.TableName, tail)) {
			return true
		}
	}

	return false
}

func columnsTableNameExposesColFromIDs(
	fr *sqlir.FlatResolved,
	a *sqlir.FlatAST,
	src fromSourceInfo,
	colIDs []int32,
) bool {
	alias := extractNodeAlias(a, src.nodeID)
	exposed := effectiveExposedAlias(a, src)
	tail := pathTail(src.parts)

	for _, cid := range colIDs {
		idx, ok := fr.ColByID[cid]
		if !ok || uint64(idx) >= uint64(len(fr.Columns)) {
			continue
		}

		tbl := fr.Columns[idx].TableName
		if tbl == "" {
			continue
		}

		if (alias != "" && strings.EqualFold(tbl, alias)) ||
			(exposed != "" && strings.EqualFold(tbl, exposed)) ||
			(tail != "" && strings.EqualFold(tbl, tail)) {
			return true
		}
	}

	return false
}

func disambiguatePassThroughSourceAlias(
	fr *sqlir.FlatResolved,
	a *sqlir.FlatAST,
	sources []fromSourceInfo,
	cand rf02Candidate,
) string {
	scopeSpan := passThroughScopeSpan(a, cand.nodeID)
	for _, js := range slices.Backward(fr.JoinScans) {
		if !joinScanBelongsToScope(fr, a, sources, scopeSpan, js) {
			continue
		}

		if alias, decided := disambiguatePassThroughFromJoinScan(fr, a, sources, scopeSpan, js, cand.name); decided {
			return alias
		}
	}

	if isOutermostQuerySelectCol(a, cand.nodeID) {
		if alias, decided := disambiguatePassThroughFromOutputCols(fr, a, sources, cand); decided {
			return alias
		}
	}

	return ""
}

func disambiguatePassThroughFromOutputCols(
	fr *sqlir.FlatResolved,
	a *sqlir.FlatAST,
	sources []fromSourceInfo,
	cand rf02Candidate,
) (alias string, decided bool) {
	selCol := a.Nodes[cand.nodeID].Parent
	listID := a.Nodes[selCol].Parent
	if listID == sqlir.InvalidNode || a.Kind(listID) != googlesql.ASTNodeKindAstSelectList {
		return "", false
	}

	ownerID := a.Nodes[listID].Parent
	if ownerID == sqlir.InvalidNode || a.ChildByKind(ownerID, googlesql.ASTNodeKindAstSelectAs) != sqlir.InvalidNode {
		return "", false
	}

	if selectListHasWildcard(a, listID) {
		return "", false
	}

	colIdx, colCount, ok := selectColumnOrdinal(a, listID, selCol)
	if !ok || colIdx < 0 || colCount != len(fr.OutputColumns) || colIdx >= len(fr.OutputColumns) {
		return "", false
	}

	oc := fr.OutputColumns[colIdx]
	outName, _ := selectColumnEffectiveNameAndSpan(a, selCol)
	if outName != "" && !strings.EqualFold(oc.Name, outName) {
		return "", false
	}

	if !resolvedColMatchesName(fr, oc.ColID, cand.name) {
		return "", false
	}

	if oc.OriginScanID != 0 {
		if resolved := resolveAliasByOriginScanForCol(a, fr, sources, oc.OriginScanID, cand.name); resolved != "" {
			return resolved, true
		}
	}

	if resolved := resolveAliasByColumnTableName(a, fr, sources, oc.ColID); resolved != "" {
		return resolved, true
	}

	return "", false
}

func selectColumnOrdinal(a *sqlir.FlatAST, listID, targetCol uint32) (idx, count int, found bool) {
	idx = -1
	for colID := a.Nodes[listID].FirstChild; colID != sqlir.InvalidNode; colID = a.Nodes[colID].NextSibling {
		if a.Kind(colID) != googlesql.ASTNodeKindAstSelectColumn {
			continue
		}

		if colID == targetCol {
			idx = count
			found = true
		}

		count++
	}

	return idx, count, found
}

func disambiguatePassThroughFromJoinScan(
	fr *sqlir.FlatResolved,
	a *sqlir.FlatAST,
	sources []fromSourceInfo,
	scopeSpan syntax.ByteSpan,
	js sqlir.JoinScanInfo,
	candName string,
) (alias string, decided bool) {
	if !joinScanHasColName(fr, js.OutputColIDs, candName) {
		return "", false
	}

	inLeft := joinScanHasColName(fr, js.LeftColIDs, candName)
	inRight := joinScanHasColName(fr, js.RightColIDs, candName)

	switch js.JoinType {
	case googlesql.ResolvedJoinScanEnums_JoinTypeFull:
		if inLeft && inRight {
			return "", true
		}

		return resolveFirstMatchingJoinBranch(fr, a, sources, scopeSpan, js, candName, inLeft, inRight, true), true

	case googlesql.ResolvedJoinScanEnums_JoinTypeRight:
		return resolveFirstMatchingJoinBranch(fr, a, sources, scopeSpan, js, candName, inLeft, inRight, false), true

	case googlesql.ResolvedJoinScanEnums_JoinTypeLeft:
		return resolveFirstMatchingJoinBranch(fr, a, sources, scopeSpan, js, candName, inLeft, inRight, true), true

	default:
		return resolveInnerJoinBranchAlias(fr, a, sources, scopeSpan, js, candName, inLeft, inRight), true
	}
}

func resolveFirstMatchingJoinBranch(
	fr *sqlir.FlatResolved,
	a *sqlir.FlatAST,
	sources []fromSourceInfo,
	scopeSpan syntax.ByteSpan,
	js sqlir.JoinScanInfo,
	candName string,
	inLeft, inRight, preferLeft bool,
) string {
	if preferLeft {
		if inLeft {
			return resolveSingleJoinBranch(fr, a, sources, scopeSpan, js.LeftScanNode, js.LeftColIDs, candName)
		}

		if inRight {
			return resolveSingleJoinBranch(fr, a, sources, scopeSpan, js.RightScanNode, js.RightColIDs, candName)
		}

		return ""
	}

	if inRight {
		return resolveSingleJoinBranch(fr, a, sources, scopeSpan, js.RightScanNode, js.RightColIDs, candName)
	}

	if inLeft {
		return resolveSingleJoinBranch(fr, a, sources, scopeSpan, js.LeftScanNode, js.LeftColIDs, candName)
	}

	return ""
}

func resolveInnerJoinBranchAlias(
	fr *sqlir.FlatResolved,
	a *sqlir.FlatAST,
	sources []fromSourceInfo,
	scopeSpan syntax.ByteSpan,
	js sqlir.JoinScanInfo,
	candName string,
	inLeft, inRight bool,
) string {
	if inLeft {
		if resolved := resolveSingleJoinBranch(fr, a, sources, scopeSpan, js.LeftScanNode, js.LeftColIDs, candName); resolved != "" {
			return resolved
		}
	}

	if inRight {
		if resolved := resolveSingleJoinBranch(fr, a, sources, scopeSpan, js.RightScanNode, js.RightColIDs, candName); resolved != "" {
			return resolved
		}
	}

	return ""
}

func resolveSingleJoinBranch(
	fr *sqlir.FlatResolved,
	a *sqlir.FlatAST,
	sources []fromSourceInfo,
	scopeSpan syntax.ByteSpan,
	branchNode uint32,
	branchColIDs []int32,
	candName string,
) string {
	if inner, ok := findBranchJoinScan(fr, a, sources, scopeSpan, branchNode); ok {
		if joinScanHasColName(fr, inner.OutputColIDs, candName) {
			alias, _ := disambiguatePassThroughFromJoinScan(fr, a, sources, scopeSpan, inner, candName)

			return alias
		}
	}

	if resolved := resolveBranchSubtreeSingleSource(fr, a, sources, branchNode, candName); resolved != "" {
		return resolved
	}

	return resolvePassThroughAliasFromColIDs(fr, a, sources, branchColIDs, candName)
}

func findBranchJoinScan(
	fr *sqlir.FlatResolved,
	a *sqlir.FlatAST,
	sources []fromSourceInfo,
	scopeSpan syntax.ByteSpan,
	branchNode uint32,
) (sqlir.JoinScanInfo, bool) {
	if fr == nil || branchNode == sqlir.InvalidNode || int(branchNode) >= len(fr.Exprs) {
		return sqlir.JoinScanInfo{}, false
	}

	branchEnd := fr.Exprs[branchNode].SubtreeEnd
	for _, inner := range slices.Backward(fr.JoinScans) {
		if inner.NodeIdx < branchNode || inner.NodeIdx >= branchEnd {
			continue
		}

		if !isDirectBranchScanDescendant(fr, branchNode, inner.NodeIdx) {
			continue
		}

		if !joinScanBelongsToScopeWithUsing(fr, a, sources, scopeSpan, inner, false) {
			continue
		}

		return inner, true
	}

	return sqlir.JoinScanInfo{}, false
}

func isDirectBranchScanDescendant(fr *sqlir.FlatResolved, branchNode, targetNode uint32) bool {
	for cur := targetNode; cur != sqlir.InvalidNode; {
		if cur == branchNode {
			return true
		}

		if int(cur) >= len(fr.Exprs) || sqlir.FlatResolvedNodeRole(fr.Exprs[cur].Role) != sqlir.ResolvedRoleInputScan {
			return false
		}

		parent := fr.Exprs[cur].Parent
		if parent == sqlir.InvalidNode || isScanBoundaryKind(fr.ExprKind(parent)) {
			return false
		}

		cur = parent
	}

	return false
}

func isScanBoundaryKind(kind googlesql.ResolvedNodeKind) bool {
	switch kind {
	case googlesql.ResolvedNodeKindResolvedSetOperationScan,
		googlesql.ResolvedNodeKindResolvedAggregateScan,
		googlesql.ResolvedNodeKindResolvedRecursiveScan,
		googlesql.ResolvedNodeKindResolvedArrayScan,
		googlesql.ResolvedNodeKindResolvedTvfscan,
		googlesql.ResolvedNodeKindResolvedGraphTableScan:
		return true
	default:
		return false
	}
}

func resolveBranchSubtreeSingleSource(
	fr *sqlir.FlatResolved,
	a *sqlir.FlatAST,
	sources []fromSourceInfo,
	branchNode uint32,
	candName string,
) string {
	if fr == nil || a == nil || branchNode == sqlir.InvalidNode || int(branchNode) >= len(fr.Exprs) {
		return ""
	}

	branchEnd := fr.Exprs[branchNode].SubtreeEnd
	matchedQual, matchedAny := matchBranchSpansToSingleQualifier(fr, a, sources, branchNode, branchEnd)
	if !matchedAny {
		matchedQual, matchedAny = matchBranchWithRefsToSingleQualifier(fr, a, sources, branchNode, branchEnd)
	}

	if !matchedAny || matchedQual == "" {
		return ""
	}

	for _, src := range sources {
		if strings.EqualFold(formatQualifierFromSource(a, src), matchedQual) &&
			sourceExposesPassThroughCol(fr, a, src, candName) {
			return matchedQual
		}
	}

	return ""
}

func matchBranchSpansToSingleQualifier(
	fr *sqlir.FlatResolved,
	a *sqlir.FlatAST,
	sources []fromSourceInfo,
	branchNode, branchEnd uint32,
) (string, bool) {
	var (
		matchedQual string
		matchedAny  bool
	)

	sqlLen := len(fr.SQL)
	for idx := branchNode; idx < branchEnd; idx++ {
		e := fr.Exprs[idx]
		if e.Start >= e.End || (e.Start == 0 && int(e.End) == sqlLen) {
			continue
		}

		q, ok := matchSpanToSingleQualifier(a, sources, int(e.Start), int(e.End))
		if !ok {
			continue
		}

		if q == "" {
			return "", false
		}

		if !matchedAny {
			matchedQual = q
			matchedAny = true

			continue
		}

		if !strings.EqualFold(matchedQual, q) {
			return "", false
		}
	}

	return matchedQual, matchedAny
}

func matchBranchWithRefsToSingleQualifier(
	fr *sqlir.FlatResolved,
	a *sqlir.FlatAST,
	sources []fromSourceInfo,
	branchNode, branchEnd uint32,
) (string, bool) {
	var (
		matchedQual string
		matchedAny  bool
	)

	for _, wr := range fr.WithRefs {
		if wr.NodeIdx < branchNode || wr.NodeIdx >= branchEnd {
			continue
		}

		for _, src := range sources {
			srcSp := nodeSpan(a, src.nodeID)
			if !withRefMatchesSource(fr, a, wr, src, srcSp) {
				continue
			}

			q := formatQualifierFromSource(a, src)
			if q == "" {
				return "", false
			}

			if !matchedAny {
				matchedQual = q
				matchedAny = true

				continue
			}

			if !strings.EqualFold(matchedQual, q) {
				return "", false
			}
		}
	}

	return matchedQual, matchedAny
}

func matchSpanToSingleQualifier(
	a *sqlir.FlatAST,
	sources []fromSourceInfo,
	start, end int,
) (string, bool) {
	if q, count := matchDirectSourcesQualifier(a, sources, start, end); count != 0 {
		return q, count == 1
	}

	q, count := matchPipeUpstreamSourcesQualifier(a, sources, start, end)

	return q, count == 1
}

func matchDirectSourcesQualifier(
	a *sqlir.FlatAST,
	sources []fromSourceInfo,
	start, end int,
) (string, int) {
	var (
		matchedQual string
		matchedAny  bool
	)

	for _, src := range sources {
		srcSp := nodeSpan(a, src.nodeID)
		if srcSp.Start >= srcSp.End || start < srcSp.Start || end > srcSp.End {
			continue
		}

		q := formatQualifierFromSource(a, src)
		if !matchedAny {
			matchedQual = q
			matchedAny = true

			continue
		}

		if !strings.EqualFold(matchedQual, q) {
			return "", 2
		}
	}

	if !matchedAny {
		return "", 0
	}

	return matchedQual, 1
}

func matchPipeUpstreamSourcesQualifier(
	a *sqlir.FlatAST,
	sources []fromSourceInfo,
	start, end int,
) (string, int) {
	var (
		matchedQual string
		matchedAny  bool
	)

	for _, src := range sources {
		if !isPipeStageKind(a.Kind(src.nodeID)) {
			continue
		}

		qSpan := enclosingPipeQuerySpan(a, src.nodeID)
		srcSp := nodeSpan(a, src.nodeID)
		if qSpan.Start >= qSpan.End || start < qSpan.Start || end > srcSp.End {
			continue
		}

		q := formatQualifierFromSource(a, src)
		if !matchedAny {
			matchedQual = q
			matchedAny = true

			continue
		}

		if !strings.EqualFold(matchedQual, q) {
			return "", 2
		}
	}

	if !matchedAny {
		return "", 0
	}

	return matchedQual, 1
}

func passThroughScopeSpan(a *sqlir.FlatAST, nodeID uint32) syntax.ByteSpan {
	if a == nil || nodeID == sqlir.InvalidNode {
		return syntax.ByteSpan{}
	}

	for cur := a.Nodes[nodeID].Parent; cur != sqlir.InvalidNode; cur = a.Nodes[cur].Parent {
		switch a.Kind(cur) {
		case googlesql.ASTNodeKindAstSelect:
			p := a.Nodes[cur].Parent
			if p != sqlir.InvalidNode && !isPipeStageKind(a.Kind(p)) {
				return nodeSpan(a, cur)
			}
		case googlesql.ASTNodeKindAstQuery:
			return nodeSpan(a, cur)
		default:
		}
	}

	return syntax.ByteSpan{}
}

func joinScanBelongsToScope(
	fr *sqlir.FlatResolved,
	a *sqlir.FlatAST,
	sources []fromSourceInfo,
	scopeSpan syntax.ByteSpan,
	js sqlir.JoinScanInfo,
) bool {
	return joinScanBelongsToScopeWithUsing(fr, a, sources, scopeSpan, js, true)
}

func joinScanBelongsToScopeWithUsing(
	fr *sqlir.FlatResolved,
	a *sqlir.FlatAST,
	sources []fromSourceInfo,
	scopeSpan syntax.ByteSpan,
	js sqlir.JoinScanInfo,
	requireUsing bool,
) bool {
	if requireUsing && !js.HasUsing {
		return false
	}

	if js.Start < js.End {
		if scopeSpan.Start < scopeSpan.End &&
			(int(js.Start) < scopeSpan.Start || int(js.End) > scopeSpan.End) {
			return false
		}

		if !joinScanOverlapsSources(a, sources, js) {
			return false
		}

		if spanStrictlyInsideSingleSubquerySource(a, sources, int(js.Start), int(js.End)) {
			return false
		}
	}

	if int(js.NodeIdx) >= len(fr.Exprs) {
		return true
	}

	subEnd := fr.Exprs[js.NodeIdx].SubtreeEnd
	if subEnd <= js.NodeIdx {
		return true
	}

	return joinScanSubtreeMatchesScope(fr, a, sources, scopeSpan, js.NodeIdx, subEnd)
}

type joinScanSubqueryTracker struct {
	a           *sqlir.FlatAST
	sources     []fromSourceInfo
	scopeSpan   syntax.ByteSpan
	scanCount   int
	singleSubq  uint32
	allSameSubq bool
}

func (t *joinScanSubqueryTracker) track(start, end int) bool {
	if t.scopeSpan.Start < t.scopeSpan.End && (start < t.scopeSpan.Start || end > t.scopeSpan.End) {
		return false
	}

	t.scanCount++
	subqID := enclosingTableSubquerySource(t.a, t.sources, start, end)
	switch {
	case subqID == sqlir.InvalidNode:
		t.allSameSubq = false
	case t.singleSubq == sqlir.InvalidNode:
		t.singleSubq = subqID
	case t.singleSubq != subqID:
		t.allSameSubq = false
	}

	return true
}

func joinScanSubtreeMatchesScope(
	fr *sqlir.FlatResolved,
	a *sqlir.FlatAST,
	sources []fromSourceInfo,
	scopeSpan syntax.ByteSpan,
	startIdx, endIdx uint32,
) bool {
	tr := joinScanSubqueryTracker{
		a:           a,
		sources:     sources,
		scopeSpan:   scopeSpan,
		singleSubq:  sqlir.InvalidNode,
		allSameSubq: true,
	}

	for _, sc := range fr.TableScans {
		if sc.NodeIdx >= startIdx && sc.NodeIdx < endIdx && (sc.HasResolvedSpan || sc.Start < sc.End) {
			if !tr.track(int(sc.Start), int(sc.End)) {
				return false
			}
		}
	}

	for _, wr := range fr.WithRefs {
		if wr.NodeIdx >= startIdx && wr.NodeIdx < endIdx && int(wr.NodeIdx) < len(fr.Exprs) {
			we := fr.Exprs[wr.NodeIdx]
			if we.Start < we.End && !tr.track(int(we.Start), int(we.End)) {
				return false
			}
		}
	}

	return tr.scanCount == 0 || !tr.allSameSubq
}

func spanStrictlyInsideSingleSubquerySource(a *sqlir.FlatAST, sources []fromSourceInfo, start, end int) bool {
	return enclosingTableSubquerySource(a, sources, start, end) != sqlir.InvalidNode
}

func enclosingTableSubquerySource(a *sqlir.FlatAST, sources []fromSourceInfo, start, end int) uint32 {
	for _, src := range sources {
		if src.kind != fromSourceSubquery || a.Kind(src.nodeID) != googlesql.ASTNodeKindAstTableSubquery {
			continue
		}

		srcSp := nodeSpan(a, src.nodeID)
		if start >= srcSp.Start && end <= srcSp.End {
			return src.nodeID
		}
	}

	return sqlir.InvalidNode
}

func joinScanOverlapsSources(a *sqlir.FlatAST, sources []fromSourceInfo, js sqlir.JoinScanInfo) bool {
	if js.Start >= js.End || len(sources) == 0 {
		return true
	}

	minStart, maxEnd := -1, -1
	for _, src := range sources {
		sp := nodeSpan(a, src.nodeID)
		if minStart < 0 || sp.Start < minStart {
			minStart = sp.Start
		}

		if sp.End > maxEnd {
			maxEnd = sp.End
		}
	}

	return minStart >= 0 && int(js.End) > minStart && int(js.Start) < maxEnd
}

func scanIsInsideWithClause(a *sqlir.FlatAST, sc sqlir.TableScanInfo) bool {
	if a == nil || !sc.HasResolvedSpan || !a.HasKind(googlesql.ASTNodeKindAstWithClause) {
		return false
	}

	for i := range a.Nodes {
		if a.Kind(uint32(i)) != googlesql.ASTNodeKindAstWithClause {
			continue
		}

		sp := nodeSpan(a, uint32(i))
		if int(sc.Start) >= sp.Start && int(sc.End) <= sp.End {
			return true
		}
	}

	return false
}

func joinScanHasColName(fr *sqlir.FlatResolved, colIDs []int32, name string) bool {
	for _, cid := range colIDs {
		if resolvedColMatchesName(fr, cid, name) {
			return true
		}
	}

	return false
}

func resolvePassThroughAliasFromColIDs(
	fr *sqlir.FlatResolved,
	a *sqlir.FlatAST,
	sources []fromSourceInfo,
	colIDs []int32,
	name string,
) string {
	for _, colID := range colIDs {
		if !resolvedColMatchesName(fr, colID, name) {
			continue
		}

		if alias := resolveSingleColIDPassThroughAlias(fr, a, sources, colID, name); alias != "" {
			return alias
		}
	}

	return ""
}

func resolveSingleColIDPassThroughAlias(
	fr *sqlir.FlatResolved,
	a *sqlir.FlatAST,
	sources []fromSourceInfo,
	colID int32,
	name string,
) string {
	origins := fr.ColOrigins[colID]
	if len(origins) != 1 {
		return resolveWithRefAliasForColID(fr, a, sources, colID)
	}

	if origins[0].ScanID != 0 {
		if alias := resolveAliasByOriginScanForCol(a, fr, sources, origins[0].ScanID, name); alias != "" {
			return alias
		}

		if sc, ok := fr.ScanByID(origins[0].ScanID); ok {
			if !scanIsInsideWithClause(a, sc) {
				return ""
			}

			if alias := resolveWithRefAliasForColID(fr, a, sources, colID); alias != "" {
				return alias
			}
		}
	}

	return resolveAliasByColumnTableName(a, fr, sources, colID)
}

func resolveWithRefAliasForColID(
	fr *sqlir.FlatResolved,
	a *sqlir.FlatAST,
	sources []fromSourceInfo,
	colID int32,
) string {
	for _, wr := range fr.WithRefs {
		if !slices.Contains(wr.ColIDs, colID) {
			continue
		}

		for _, src := range sources {
			srcSp := nodeSpan(a, src.nodeID)
			if withRefMatchesSource(fr, a, wr, src, srcSp) {
				return formatQualifierFromSource(a, src)
			}
		}
	}

	return ""
}

func isOutermostQuerySelectCol(a *sqlir.FlatAST, id uint32) bool {
	if a == nil || id == sqlir.InvalidNode {
		return false
	}

	selCol := a.Nodes[id].Parent
	selList := a.Nodes[selCol].Parent
	owner := a.Nodes[selList].Parent
	if owner == sqlir.InvalidNode || a.Kind(owner) != googlesql.ASTNodeKindAstSelect {
		return false
	}

	q := a.Nodes[owner].Parent
	if q == sqlir.InvalidNode || a.Kind(q) != googlesql.ASTNodeKindAstQuery {
		return false
	}

	qp := a.Nodes[q].Parent

	return qp != sqlir.InvalidNode && a.Kind(qp) == googlesql.ASTNodeKindAstQueryStatement
}

func isCorrelatedPassThroughSubqueryCol(fr *sqlir.FlatResolved, cand rf02Candidate) bool {
	for _, sq := range fr.Subqueries {
		if sq.Start < sq.End && (cand.span.Start < int(sq.Start) || cand.span.End > int(sq.End)) {
			continue
		}

		for _, pid := range sq.ParamColIDs {
			if resolvedColMatchesName(fr, pid, cand.name) {
				return true
			}
		}
	}

	return false
}

func resolvedColMatchesName(fr *sqlir.FlatResolved, colID int32, name string) bool {
	if fr == nil || colID == 0 || name == "" {
		return false
	}

	idx, ok := fr.ColByID[colID]
	if !ok || uint64(idx) >= uint64(len(fr.Columns)) {
		return false
	}

	return strings.EqualFold(fr.Columns[idx].Name, name)
}

func resolveZeroSpanOrderByState(
	resolved []*sqlir.FlatResolved,
	a *sqlir.FlatAST,
	sources []fromSourceInfo,
	candName string,
	subqIgnoreExt bool,
) (inScopeAlias string, shouldEmit bool) {
	var ambiguous bool
	for _, fr := range resolved {
		if fr == nil {
			continue
		}

		for _, cr := range fr.ColRefs {
			if !isMatchingZeroSpanOrderByRef(fr, cr, candName, subqIgnoreExt) {
				continue
			}

			shouldEmit = true
			if cr.IsCorrelated || cr.OriginScanID == 0 {
				continue
			}

			inScopeAlias, ambiguous = mergeOrderByAlias(
				inScopeAlias,
				ambiguous,
				resolveAliasByOriginScanForCol(a, fr, sources, cr.OriginScanID, candName),
			)
		}
	}

	if ambiguous {
		return "", shouldEmit
	}

	return inScopeAlias, shouldEmit
}

func mergeOrderByAlias(cur string, ambiguous bool, next string) (string, bool) {
	if ambiguous || next == "" {
		return cur, ambiguous
	}

	if cur == "" {
		return next, false
	}

	if !strings.EqualFold(cur, next) {
		return cur, true
	}

	return cur, false
}

func isMatchingZeroSpanOrderByRef(
	fr *sqlir.FlatResolved,
	cr sqlir.ResolvedColRefInfo,
	candName string,
	subqIgnoreExt bool,
) bool {
	if cr.Start != 0 || cr.End != 0 || !strings.EqualFold(cr.Name, candName) {
		return false
	}

	if isResolvedScalarUnnestCol(fr, cr) {
		return false
	}

	return !subqIgnoreExt || !cr.IsCorrelated
}

func isZeroSpanOrderOrPartitionExpr(a *sqlir.FlatAST, id uint32) bool {
	for cur := a.Nodes[id].Parent; cur != sqlir.InvalidNode; cur = a.Nodes[cur].Parent {
		switch a.Kind(cur) {
		case googlesql.ASTNodeKindAstOrderBy,
			googlesql.ASTNodeKindAstPipeOrderBy,
			googlesql.ASTNodeKindAstPartitionBy:
			return true
		case googlesql.ASTNodeKindAstSelect,
			googlesql.ASTNodeKindAstQuery,
			googlesql.ASTNodeKindAstSubpipeline,
			googlesql.ASTNodeKindAstExpressionSubquery,
			googlesql.ASTNodeKindAstFunctionCall:
			return false
		default:
		}
	}

	return false
}

func findSourceWithOffsetNode(a *sqlir.FlatAST, nodeID uint32) uint32 {
	if withOff := a.ChildByKind(nodeID, googlesql.ASTNodeKindAstWithOffset); withOff != sqlir.InvalidNode {
		return withOff
	}

	if unnestOpt := a.ChildByKind(nodeID, googlesql.ASTNodeKindAstUnnestExpressionWithOptAliasAndOffset); unnestOpt != sqlir.InvalidNode {
		return a.ChildByKind(unnestOpt, googlesql.ASTNodeKindAstWithOffset)
	}

	return sqlir.InvalidNode
}

func findResolvedColRefBySpan(resolved []*sqlir.FlatResolved, sp syntax.ByteSpan) (sqlir.ResolvedColRefInfo, *sqlir.FlatResolved, bool) {
	for _, fr := range resolved {
		if fr == nil {
			continue
		}

		for _, cr := range fr.ColRefs {
			if int(cr.Start) == sp.Start && int(cr.End) == sp.End {
				return cr, fr, true
			}
		}
	}

	return sqlir.ResolvedColRefInfo{}, nil, false
}

func isResolvedScalarUnnestCol(fr *sqlir.FlatResolved, cr sqlir.ResolvedColRefInfo) bool {
	if fr == nil {
		return false
	}

	for _, arr := range fr.ArrayScans {
		if arr.ElemColID == cr.ColumnID || arr.OffsetColID == cr.ColumnID {
			return true
		}
	}

	return false
}

func resolveOwningSourceAlias(
	a *sqlir.FlatAST,
	fr *sqlir.FlatResolved,
	sources []fromSourceInfo,
	cr sqlir.ResolvedColRefInfo,
) string {
	if fr == nil || cr.IsCorrelated {
		return ""
	}

	colName := cr.Name
	if colName == "" {
		if idx, ok := fr.ColByID[cr.ColumnID]; ok && uint64(idx) < uint64(len(fr.Columns)) {
			colName = fr.Columns[idx].Name
		}
	}

	if cr.OriginScanID != 0 {
		if alias := resolveAliasByOriginScanForCol(a, fr, sources, cr.OriginScanID, colName); alias != "" {
			return alias
		}
	}

	if alias := resolveAliasByColumnTableName(a, fr, sources, cr.ColumnID); alias != "" {
		return alias
	}

	if colName == "" {
		return ""
	}

	matched := collectPassThroughMatchingSources(fr, a, sources, colName)
	if len(matched) == 1 {
		return formatQualifierFromSource(a, matched[0])
	}

	if len(matched) > 1 {
		if shared, ok := sharedPipeAsQualifier(a, matched); ok {
			return shared
		}

		return resolveComputedOrWithRefSourceAlias(fr, a, matched, cr.ColumnID)
	}

	return ""
}

func resolveAliasByOriginScanForCol(
	a *sqlir.FlatAST,
	fr *sqlir.FlatResolved,
	sources []fromSourceInfo,
	scanID uint32,
	colName string,
) string {
	for _, sc := range fr.TableScans {
		if sc.ScanID != scanID || !sc.HasResolvedSpan {
			continue
		}

		if alias := matchScanDirectSource(a, sources, sc); alias != "" {
			return alias
		}

		if alias := matchScanUpstreamPipeSource(a, fr, sources, sc, colName); alias != "" {
			return alias
		}
	}

	return ""
}

func matchScanDirectSource(a *sqlir.FlatAST, sources []fromSourceInfo, sc sqlir.TableScanInfo) string {
	for _, src := range sources {
		srcSp := nodeSpan(a, src.nodeID)
		if int(sc.Start) >= srcSp.Start && int(sc.End) <= srcSp.End {
			return formatQualifierFromSource(a, src)
		}
	}

	return ""
}

func matchScanUpstreamPipeSource(
	a *sqlir.FlatAST,
	fr *sqlir.FlatResolved,
	sources []fromSourceInfo,
	sc sqlir.TableScanInfo,
	colName string,
) string {
	var pipeMatch string
	pipeMatchCount := 0
	for _, src := range sources {
		if !isPipeStageKind(a.Kind(src.nodeID)) {
			continue
		}

		qSpan := enclosingPipeQuerySpan(a, src.nodeID)
		stageSp := nodeSpan(a, src.nodeID)
		if qSpan.Start < qSpan.End &&
			int(sc.Start) >= qSpan.Start &&
			int(sc.End) <= stageSp.Start &&
			(colName == "" || sourceExposesPassThroughCol(fr, a, src, colName)) {
			pipeMatch = formatQualifierFromSource(a, src)
			pipeMatchCount++
		}
	}

	if pipeMatchCount == 1 {
		return pipeMatch
	}

	return ""
}

func enclosingPipeQuerySpan(a *sqlir.FlatAST, id uint32) syntax.ByteSpan {
	for cur := a.Nodes[id].Parent; cur != sqlir.InvalidNode; cur = a.Nodes[cur].Parent {
		if a.Kind(cur) == googlesql.ASTNodeKindAstQuery {
			return nodeSpan(a, cur)
		}
	}

	return syntax.ByteSpan{}
}

func resolveComputedOrWithRefSourceAlias(
	fr *sqlir.FlatResolved,
	a *sqlir.FlatAST,
	matched []fromSourceInfo,
	colID int32,
) string {
	for _, cc := range fr.ComputedCols {
		if cc.ColID != colID {
			continue
		}

		for _, src := range matched {
			if exprInSourceOrPipeSpan(fr, a, cc.NodeIdx, cc.ExprID, src) {
				return formatQualifierFromSource(a, src)
			}
		}
	}

	for _, wr := range fr.WithRefs {
		if !slices.Contains(wr.ColIDs, colID) {
			continue
		}

		for _, src := range matched {
			srcSp := nodeSpan(a, src.nodeID)
			if withRefMatchesSource(fr, a, wr, src, srcSp) {
				return formatQualifierFromSource(a, src)
			}
		}
	}

	return ""
}

func exprInSourceOrPipeSpan(
	fr *sqlir.FlatResolved,
	a *sqlir.FlatAST,
	nodeIdx, exprID uint32,
	src fromSourceInfo,
) bool {
	if exprNodeInSpan(fr, nodeIdx, exprID, nodeSpan(a, src.nodeID)) {
		return true
	}

	if src.hasPipeAs && src.pipeAsNode != sqlir.InvalidNode {
		containerID := a.Nodes[src.pipeAsNode].Parent
		startStage := containingChildInContainer(a, containerID, src.nodeID)
		if startStage != sqlir.InvalidNode {
			span := syntax.ByteSpan{
				Start: int(a.Nodes[startStage].Start),
				End:   int(a.Nodes[src.pipeAsNode].Start),
			}

			return exprNodeInSpan(fr, nodeIdx, exprID, span)
		}
	}

	return false
}

func resolveAliasByColumnTableName(a *sqlir.FlatAST, fr *sqlir.FlatResolved, sources []fromSourceInfo, colID int32) string {
	idx, ok := fr.ColByID[colID]
	if !ok || uint64(idx) >= uint64(len(fr.Columns)) {
		return ""
	}

	tableName := fr.Columns[idx].TableName
	if tableName == "" {
		return ""
	}

	var matched string
	matchCount := 0
	for _, src := range sources {
		exposed := effectiveExposedAlias(a, src)
		if strings.EqualFold(exposed, tableName) ||
			(len(src.parts) > 0 && strings.EqualFold(pathTail(src.parts), tableName)) {
			matched = formatQualifierFromSource(a, src)
			matchCount++
		}
	}

	if matchCount == 1 {
		return matched
	}

	return ""
}

func formatQualifierFromSource(a *sqlir.FlatAST, src fromSourceInfo) string {
	if src.hasPipeAs && src.pipeAsNode != sqlir.InvalidNode {
		if q := formatPipeAsQualifier(a, src.pipeAsNode); q != "" {
			return q
		}
	}

	if aliasID := a.ChildByKind(src.nodeID, googlesql.ASTNodeKindAstAlias); aliasID != sqlir.InvalidNode {
		if identID := a.ChildByKind(aliasID, googlesql.ASTNodeKindAstIdentifier); identID != sqlir.InvalidNode {
			return a.Text(identID)
		}
	}

	exposed := effectiveExposedAlias(a, src)
	if _, hasMod := postfixSchemaModifierAlias(a, src.nodeID); !hasMod && len(src.parts) <= 1 && strings.Contains(exposed, ".") {
		exposed = pathTail(normalizeTablePathParts([]string{exposed}))
	}

	if exposed == "" || isSimpleIdent(exposed) {
		return exposed
	}

	return "`" + strings.ReplaceAll(exposed, "`", "\\`") + "`"
}

func formatPipeAsQualifier(a *sqlir.FlatAST, pipeAsNode uint32) string {
	if aliasID := a.ChildByKind(pipeAsNode, googlesql.ASTNodeKindAstAlias); aliasID != sqlir.InvalidNode {
		if identID := a.ChildByKind(aliasID, googlesql.ASTNodeKindAstIdentifier); identID != sqlir.InvalidNode {
			return a.Text(identID)
		}
	}

	if identID := a.ChildByKind(pipeAsNode, googlesql.ASTNodeKindAstIdentifier); identID != sqlir.InvalidNode {
		return a.Text(identID)
	}

	return ""
}

func isSimpleIdent(s string) bool {
	if s == "" {
		return false
	}

	for i := range len(s) {
		b := s[i]
		isAlpha := (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_'
		isDigit := b >= '0' && b <= '9'
		if !isAlpha && (!isDigit || i == 0) {
			return false
		}
	}

	return true
}

// --- RF05: Special characters in backticked identifiers ---

func checkRF05Node(ctx *ASTContext, nodeIdx uint32) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	if !a.IsQuoted(nodeIdx) {
		return
	}

	if isRF05ExemptObjectPathIdent(a, nodeIdx) {
		return
	}

	name := identValue(a, nodeIdx)
	if name == "" {
		return
	}

	opts := ctx.RuleOptions("RF05")
	ignoreFilter, _ := loadRF02IgnoreFilter(opts)
	if ignoreFilter.matches(name) {
		return
	}

	allowSpace, _ := opts.Bool("allow_space_in_identifier")
	extraChars, _ := opts.String("additional_allowed_characters")

	for _, r := range name {
		if isRF05AllowedRune(r, allowSpace, extraChars) {
			continue
		}

		ctx.Report(Finding{
			Code:    "RF05",
			Span:    nodeSpan(a, nodeIdx),
			Message: fmt.Sprintf("identifier %q contains special character %q", name, r),
		})

		return
	}
}

func isRF05AllowedRune(r rune, allowSpace bool, extraChars string) bool {
	if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' {
		return true
	}

	if allowSpace && r == ' ' {
		return true
	}

	return extraChars != "" && strings.ContainsRune(extraChars, r)
}

func isRF05ExemptObjectPathIdent(a *sqlir.FlatAST, identID uint32) bool {
	parent := a.Nodes[identID].Parent
	if parent == sqlir.InvalidNode {
		return false
	}

	if a.Kind(parent) == googlesql.ASTNodeKindAstPathExpression {
		pp := a.Nodes[parent].Parent
		if pp == sqlir.InvalidNode {
			return false
		}

		pk := a.Kind(pp)
		if (pk == googlesql.ASTNodeKindAstFunctionCall || pk == googlesql.ASTNodeKindAstTvf) &&
			a.Nodes[pp].FirstChild == parent {
			return true
		}

		return isRF05ObjectPathParentKind(pk)
	}

	return isRF05ObjectPathParentKind(a.Kind(parent))
}

func isRF05ObjectPathParentKind(k googlesql.ASTNodeKind) bool {
	switch k {
	case googlesql.ASTNodeKindAstTablePathExpression,
		googlesql.ASTNodeKindAstTableClause,
		googlesql.ASTNodeKindAstModelClause,
		googlesql.ASTNodeKindAstFunctionDeclaration,
		googlesql.ASTNodeKindAstCloneDataSource,
		googlesql.ASTNodeKindAstCloneDataSourceList,
		googlesql.ASTNodeKindAstCopyDataSource,
		googlesql.ASTNodeKindAstForeignKeyReference,
		googlesql.ASTNodeKindAstGraphTableQuery,
		googlesql.ASTNodeKindAstGraphElementTable,
		googlesql.ASTNodeKindAstGraphNodeTableReference,
		googlesql.ASTNodeKindAstCreatePropertyGraphStatement,
		googlesql.ASTNodeKindAstCreateTableStatement,
		googlesql.ASTNodeKindAstCreateViewStatement,
		googlesql.ASTNodeKindAstCreateMaterializedViewStatement,
		googlesql.ASTNodeKindAstCreateSchemaStatement,
		googlesql.ASTNodeKindAstCreateModelStatement,
		googlesql.ASTNodeKindAstCreateFunctionStatement,
		googlesql.ASTNodeKindAstCreateProcedureStatement,
		googlesql.ASTNodeKindAstCreateTableFunctionStatement,
		googlesql.ASTNodeKindAstCreateExternalTableStatement,
		googlesql.ASTNodeKindAstCreateSnapshotTableStatement,
		googlesql.ASTNodeKindAstCreateConnectionStatement,
		googlesql.ASTNodeKindAstCreateSequenceStatement,
		googlesql.ASTNodeKindAstAlterTableStatement,
		googlesql.ASTNodeKindAstAlterViewStatement,
		googlesql.ASTNodeKindAstAlterSchemaStatement,
		googlesql.ASTNodeKindAstAlterModelStatement,
		googlesql.ASTNodeKindAstAlterIndexStatement,
		googlesql.ASTNodeKindAstAlterSequenceStatement,
		googlesql.ASTNodeKindAstDropStatement,
		googlesql.ASTNodeKindAstDropSearchIndexStatement,
		googlesql.ASTNodeKindAstDropVectorIndexStatement,
		googlesql.ASTNodeKindAstUndropStatement,
		googlesql.ASTNodeKindAstCloneDataStatement,
		googlesql.ASTNodeKindAstAuxLoadDataStatement,
		googlesql.ASTNodeKindAstExportDataStatement,
		googlesql.ASTNodeKindAstPipeExportData,
		googlesql.ASTNodeKindAstPipeCreateTable,
		googlesql.ASTNodeKindAstPipeInsert,
		googlesql.ASTNodeKindAstCallStatement,
		googlesql.ASTNodeKindAstInsertStatement,
		googlesql.ASTNodeKindAstDeleteStatement,
		googlesql.ASTNodeKindAstUpdateStatement,
		googlesql.ASTNodeKindAstMergeStatement,
		googlesql.ASTNodeKindAstTruncateStatement,
		googlesql.ASTNodeKindAstCreateIndexStatement,
		googlesql.ASTNodeKindAstCreateRowAccessPolicyStatement:
		return true
	default:
		return false
	}
}
