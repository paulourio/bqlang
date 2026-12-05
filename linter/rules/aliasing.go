package rules

import (
	"fmt"
	"slices"
	"strings"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/internal/sqlir"
	"github.com/paulourio/bqlang/internal/syntax"
)

func aliasingRuleBindings() []RuleBinding {
	return []RuleBinding{
		{
			Code:      "AL04",
			CheckStmt: checkAL04,
		},
		{
			Code:      "AL05",
			CheckStmt: checkAL05,
		},
		{
			// A duplicate needs two columns in one SELECT list.
			Code:           "AL08",
			RequiredTokens: syntax.MaskHasComma,
			CheckStmt:      checkAL08,
		},
		{
			Code:     "AL09",
			ASTKinds: []googlesql.ASTNodeKind{googlesql.ASTNodeKindAstSelectColumn},
			CheckASTNode: func(ctx *ASTContext, nodeIdx uint32) {
				checkAL09Node(ctx, nodeIdx)
			},
		},
	}
}

// --- AL04: Duplicate table alias in FROM / pipe scope ---

func checkAL04(ctx *StmtContext) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	if a.HasKind(googlesql.ASTNodeKindAstFromClause) {
		for i := range a.Nodes {
			fromID := uint32(i)
			if a.Kind(fromID) != googlesql.ASTNodeKindAstFromClause {
				continue
			}

			sources := collectFromSources(a, fromID)
			if p := a.Nodes[fromID].Parent; p != sqlir.InvalidNode && a.Kind(p) == googlesql.ASTNodeKindAstUpdateStatement {
				if target, ok := collectDMLTargetSource(a, p); ok {
					sources = append([]fromSourceInfo{target}, sources...)
				}
			}

			reportDuplicateFromAliases(ctx, a, sources, 0)
		}
	}

	if a.HasKind(googlesql.ASTNodeKindAstMergeStatement) {
		checkAL04MergeStatements(ctx, a)
	}

	if a.HasKind(googlesql.ASTNodeKindAstPipeJoin) {
		checkAL04PipeContainers(ctx, a)
	}
}

func checkAL04MergeStatements(ctx *StmtContext, a *sqlir.FlatAST) {
	for i := range a.Nodes {
		mergeID := uint32(i)
		if a.Kind(mergeID) != googlesql.ASTNodeKindAstMergeStatement {
			continue
		}

		var sources []fromSourceInfo
		if target, ok := collectDMLTargetSource(a, mergeID); ok {
			sources = append(sources, target)
		}

		sources = append(sources, collectMergeUsingSources(a, mergeID)...)
		reportDuplicateFromAliases(ctx, a, sources, 0)
	}
}

func collectDMLTargetSource(a *sqlir.FlatAST, stmtID uint32) (fromSourceInfo, bool) {
	first := a.Nodes[stmtID].FirstChild
	var parts []string
	if first != sqlir.InvalidNode && a.Kind(first) == googlesql.ASTNodeKindAstPathExpression {
		parts = normalizeTablePathParts(a.PathParts(first))
	}

	alias := extractNodeAlias(a, stmtID)
	if alias == "" {
		alias = pathTail(parts)
	}

	if alias == "" {
		return fromSourceInfo{}, false
	}

	return fromSourceInfo{
		nodeID: stmtID,
		kind:   fromSourceTable,
		parts:  parts,
		alias:  alias,
	}, true
}

func collectMergeUsingSources(a *sqlir.FlatAST, mergeID uint32) []fromSourceInfo {
	c := a.Nodes[mergeID].FirstChild
	if c == sqlir.InvalidNode {
		return nil
	}

	c = a.Nodes[c].NextSibling
	if c != sqlir.InvalidNode && a.Kind(c) == googlesql.ASTNodeKindAstAlias {
		c = a.Nodes[c].NextSibling
	}

	if c == sqlir.InvalidNode {
		return nil
	}

	switch a.Kind(c) {
	case googlesql.ASTNodeKindAstJoin:
		return collectFromSources(a, c)
	case googlesql.ASTNodeKindAstTablePathExpression:
		unnestChild := a.ChildByKind(c, googlesql.ASTNodeKindAstUnnestExpression)
		pathID := a.ChildByKind(c, googlesql.ASTNodeKindAstPathExpression)
		parts := normalizeTablePathParts(a.PathParts(pathID))
		alias := extractNodeAlias(a, c)
		if alias == "" {
			alias = pathTail(parts)
		}

		srcKind := fromSourceTable
		if unnestChild != sqlir.InvalidNode {
			srcKind = fromSourceUnnest
		}

		return []fromSourceInfo{{nodeID: c, kind: srcKind, parts: parts, alias: alias}}
	case googlesql.ASTNodeKindAstTableSubquery:
		return []fromSourceInfo{{nodeID: c, kind: fromSourceSubquery, alias: extractNodeAlias(a, c)}}
	case googlesql.ASTNodeKindAstUnnestExpressionWithOptAliasAndOffset,
		googlesql.ASTNodeKindAstUnnestExpression:
		return []fromSourceInfo{{nodeID: c, kind: fromSourceUnnest, alias: extractNodeAlias(a, c)}}
	case googlesql.ASTNodeKindAstTvf:
		pathID := a.ChildByKind(c, googlesql.ASTNodeKindAstPathExpression)
		parts := normalizeTablePathParts(a.PathParts(pathID))
		alias := extractNodeAlias(a, c)
		if alias == "" {
			alias = pathTail(parts)
		}

		return []fromSourceInfo{{nodeID: c, kind: fromSourceTVF, parts: parts, alias: alias}}
	default:
		return nil
	}
}

func checkAL04PipeContainers(ctx *StmtContext, a *sqlir.FlatAST) {
	for i := range a.Nodes {
		kind := a.Kind(uint32(i))
		if kind != googlesql.ASTNodeKindAstQuery && kind != googlesql.ASTNodeKindAstSubpipeline {
			continue
		}

		var sources []fromSourceInfo
		if kind == googlesql.ASTNodeKindAstSubpipeline {
			sources = subpipelineInitialSources(a, uint32(i))
		}

		for c := a.Nodes[i].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
			prevCount := len(sources)
			sources = stepPipeSources(a, c, sources)
			if a.Kind(c) == googlesql.ASTNodeKindAstPipeJoin && len(sources) > prevCount {
				reportDuplicateFromAliases(ctx, a, sources, prevCount)
			}
		}
	}
}

func reportDuplicateFromAliases(ctx *StmtContext, a *sqlir.FlatAST, sources []fromSourceInfo, checkFromIdx int) {
	if len(sources) == 0 {
		return
	}

	seen := make(map[string]struct{}, len(sources))
	for i, src := range sources {
		if exposed := effectiveExposedAlias(a, src); exposed != "" {
			key := strings.ToLower(exposed)
			if i >= checkFromIdx {
				if _, dup := seen[key]; dup {
					sp := fromSourceAliasSpan(a, src)
					ctx.Report(Finding{
						Code:    "AL04",
						Span:    sp,
						Message: fmt.Sprintf("duplicate table alias %q in FROM clause", exposed),
					})
				}
			}

			seen[key] = struct{}{}
		}

		if offAlias, offSpan, hasOff := sourceWithOffsetAliasAndSpan(a, src.nodeID); hasOff {
			key := strings.ToLower(offAlias)
			if i >= checkFromIdx {
				if _, dup := seen[key]; dup {
					ctx.Report(Finding{
						Code:    "AL04",
						Span:    offSpan,
						Message: fmt.Sprintf("duplicate table alias %q in FROM clause", offAlias),
					})
				}
			}

			seen[key] = struct{}{}
		}
	}
}

func sourceWithOffsetAliasAndSpan(a *sqlir.FlatAST, nodeID uint32) (string, syntax.ByteSpan, bool) {
	withOff := a.ChildByKind(nodeID, googlesql.ASTNodeKindAstWithOffset)
	if withOff == sqlir.InvalidNode {
		if unnestOpt := a.ChildByKind(nodeID, googlesql.ASTNodeKindAstUnnestExpressionWithOptAliasAndOffset); unnestOpt != sqlir.InvalidNode {
			withOff = a.ChildByKind(unnestOpt, googlesql.ASTNodeKindAstWithOffset)
		}
	}

	if withOff == sqlir.InvalidNode {
		return "", syntax.ByteSpan{}, false
	}

	if aliasID := a.ChildByKind(withOff, googlesql.ASTNodeKindAstAlias); aliasID != sqlir.InvalidNode {
		if offAlias := extractNodeAlias(a, withOff); offAlias != "" {
			return offAlias, nodeSpan(a, aliasID), true
		}
	}

	return "offset", nodeSpan(a, withOff), true
}

func effectiveExposedAlias(a *sqlir.FlatAST, src fromSourceInfo) string {
	if postAlias, hasMod := postfixSchemaModifierAlias(a, src.nodeID); hasMod {
		return postAlias
	}

	return src.alias
}

func fromSourceAliasSpan(a *sqlir.FlatAST, src fromSourceInfo) syntax.ByteSpan {
	if src.hasPipeAs && src.pipeAsNode != sqlir.InvalidNode {
		if aliasID := a.ChildByKind(src.pipeAsNode, googlesql.ASTNodeKindAstAlias); aliasID != sqlir.InvalidNode {
			return nodeSpan(a, aliasID)
		}

		return nodeSpan(a, src.pipeAsNode)
	}

	if aliasID := a.ChildByKind(src.nodeID, googlesql.ASTNodeKindAstAlias); aliasID != sqlir.InvalidNode {
		return nodeSpan(a, aliasID)
	}

	return nodeSpan(a, src.nodeID)
}

// --- AL05: Unused table alias (TierHybrid) ---

func checkAL05(ctx *StmtContext) {
	if ctx == nil || ctx.FlatAST == nil || ctx.FlatAST.Truncated {
		return
	}

	a := ctx.FlatAST
	if !a.HasKind(googlesql.ASTNodeKindAstAlias) {
		return
	}

	caseMode, _ := ctx.RuleOptions("AL05").String("alias_case_check")
	if caseMode == "" {
		caseMode = "dialect"
	}

	if a.HasKind(googlesql.ASTNodeKindAstFromClause) {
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
			checkAL05SelectScope(ctx, a, selID, fromID, sources, caseMode)
		}
	}

	if a.HasKind(googlesql.ASTNodeKindAstPipeAs) ||
		a.HasKind(googlesql.ASTNodeKindAstPipeJoin) ||
		a.HasKind(googlesql.ASTNodeKindAstFromQuery) {
		checkAL05PipeScopes(ctx, a, caseMode)
	}
}

type al05ExplicitAlias struct {
	src        fromSourceInfo
	aliasID    uint32
	identID    uint32
	alias      string
	quoted     bool
	isPipeAs   bool
	pipeAsNode uint32
	// exposedRebinds records that the name exposed by removing the alias
	// (the table's implicit alias) is referenced in the alias's scope, so
	// removal could rebind that reference to the table's row.
	exposedRebinds bool
}

func collectExplicitFromAliases(a *sqlir.FlatAST, sources []fromSourceInfo) []al05ExplicitAlias {
	var out []al05ExplicitAlias
	for _, src := range sources {
		if src.kind == fromSourceUnnest {
			continue
		}

		if _, hasMod := postfixSchemaModifierAlias(a, src.nodeID); hasMod {
			continue
		}

		aliasID := a.ChildByKind(src.nodeID, googlesql.ASTNodeKindAstAlias)
		if aliasID == sqlir.InvalidNode {
			continue
		}

		identID := a.ChildByKind(aliasID, googlesql.ASTNodeKindAstIdentifier)
		if identID == sqlir.InvalidNode {
			continue
		}

		name := identValue(a, identID)
		if name == "" {
			continue
		}

		out = append(out, al05ExplicitAlias{
			src:     src,
			aliasID: aliasID,
			identID: identID,
			alias:   name,
			quoted:  a.IsQuoted(identID),
		})
	}

	return out
}

func checkAL05SelectScope(
	ctx *StmtContext,
	a *sqlir.FlatAST,
	selID, fromID uint32,
	sources []fromSourceInfo,
	caseMode string,
) {
	aliases := collectExplicitFromAliases(a, sources)
	if len(aliases) == 0 {
		return
	}

	// Collect optional sibling ASTOrderBy on enclosing ASTQuery when selID is its query child.
	orderByID := sqlir.InvalidNode
	if p := a.Nodes[selID].Parent; p != sqlir.InvalidNode && a.Kind(p) == googlesql.ASTNodeKindAstQuery {
		orderByID = a.ChildByKind(p, googlesql.ASTNodeKindAstOrderBy)
	}

	var unused []al05ExplicitAlias
	for _, al := range aliases {
		if isAliasUsedInSelectScope(a, selID, fromID, orderByID, al, caseMode) {
			continue
		}

		// Name resolution is case-insensitive: probe without alias_case_check.
		al.exposedRebinds = al05ExposedNameUsed(al, func(probe al05ExplicitAlias) bool {
			return isAliasUsedInSelectScope(a, selID, fromID, orderByID, probe, "") ||
				al05TablePathHeadUsed(a, selID, al.src.nodeID, probe)
		})
		unused = append(unused, al)
	}

	emitAL05ScopeCandidates(ctx, a, sources, unused)
}

func checkAL05PipeScopes(ctx *StmtContext, a *sqlir.FlatAST, caseMode string) {
	for i := range a.Nodes {
		kind := a.Kind(uint32(i))
		if kind != googlesql.ASTNodeKindAstQuery && kind != googlesql.ASTNodeKindAstSubpipeline {
			continue
		}

		checkAL05PipeContainer(ctx, a, uint32(i), caseMode)
	}
}

func checkAL05PipeContainer(ctx *StmtContext, a *sqlir.FlatAST, containerID uint32, caseMode string) {
	var scopeSources []fromSourceInfo
	var potentialSources []fromSourceInfo
	if a.Kind(containerID) == googlesql.ASTNodeKindAstSubpipeline {
		scopeSources = subpipelineInitialSources(a, containerID)
		potentialSources = slices.Clone(scopeSources)
	}

	var scopeCandidates []al05ExplicitAlias
	for c := a.Nodes[containerID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		ck := a.Kind(c)
		switch {
		case ck == googlesql.ASTNodeKindAstFromQuery:
			emitAL05ScopeCandidates(ctx, a, scopeSources, scopeCandidates)
			scopeCandidates = nil
			scopeSources = nil
			potentialSources = nil

			if fromID := a.ChildByKind(c, googlesql.ASTNodeKindAstFromClause); fromID != sqlir.InvalidNode {
				scopeSources = collectFromSources(a, fromID)
				potentialSources = slices.Clone(scopeSources)
				scopeCandidates = collectPipeStageUnusedAliases(a, c, fromID, scopeSources, caseMode)
			}

		case ck == googlesql.ASTNodeKindAstPipeJoin:
			if joinID := a.ChildByKind(c, googlesql.ASTNodeKindAstJoin); joinID != sqlir.InvalidNode {
				rhs := collectFromSources(a, joinID)
				scopeSources = append(slices.Clone(scopeSources), rhs...)
				potentialSources = append(slices.Clone(potentialSources), rhs...)
				scopeCandidates = append(scopeCandidates, collectPipeStageUnusedAliases(a, c, joinID, rhs, caseMode)...)
			}

		case ck == googlesql.ASTNodeKindAstPipeAs:
			emitAL05ScopeCandidates(ctx, a, scopeSources, scopeCandidates)
			scopeCandidates = nil

			pipeAsUsed := checkAL05PipeAsStage(ctx, a, c, potentialSources, caseMode)
			scopeSources = stepPipeSources(a, c, scopeSources)
			if pipeAsUsed {
				potentialSources = slices.Clone(scopeSources)
			} else {
				potentialSources = append(slices.Clone(potentialSources), scopeSources...)
			}

		case isQueryExprKind(ck) || pipeStageResetsAliasScope(ck):
			emitAL05ScopeCandidates(ctx, a, scopeSources, scopeCandidates)
			scopeCandidates = nil
			scopeSources = stepPipeSources(a, c, scopeSources)
			potentialSources = slices.Clone(scopeSources)

		default:
			scopeSources = stepPipeSources(a, c, scopeSources)
		}
	}

	emitAL05ScopeCandidates(ctx, a, scopeSources, scopeCandidates)
}

func collectPipeStageUnusedAliases(
	a *sqlir.FlatAST,
	stageID, clauseID uint32,
	sources []fromSourceInfo,
	caseMode string,
) []al05ExplicitAlias {
	var out []al05ExplicitAlias
	for _, al := range collectExplicitFromAliases(a, sources) {
		if isAliasUsedInSubtree(a, clauseID, al, caseMode, al.aliasID) {
			continue
		}

		if !isAliasUsedInFollowingPipeStages(a, stageID, al, caseMode) {
			al.exposedRebinds = al05ExposedNameUsed(al, func(probe al05ExplicitAlias) bool {
				return isAliasUsedInSubtree(a, clauseID, probe, "", al.aliasID) ||
					isAliasUsedInFollowingPipeStages(a, stageID, probe, "") ||
					al05TablePathHeadUsed(a, clauseID, al.src.nodeID, probe)
			})
			out = append(out, al)
		}
	}

	return out
}

func checkAL05PipeAsStage(
	ctx *StmtContext,
	a *sqlir.FlatAST,
	stageID uint32,
	prevSources []fromSourceInfo,
	caseMode string,
) bool {
	al, ok := buildPipeAsExplicitAlias(a, stageID)
	if !ok {
		return true
	}

	if isAliasUsedInFollowingPipeStages(a, stageID, al, caseMode) {
		return true
	}

	following := collectFollowingPipeScopeSources(a, stageID, caseMode)
	pipeAsSafe := al05PipeAsSafeToRemove(a, prevSources, following)
	emitAL05Candidate(ctx, a, nil, al, nil, pipeAsSafe)

	return false
}

func buildPipeAsExplicitAlias(a *sqlir.FlatAST, stageID uint32) (al05ExplicitAlias, bool) {
	aliasID := a.ChildByKind(stageID, googlesql.ASTNodeKindAstAlias)
	identID := a.ChildByKind(aliasID, googlesql.ASTNodeKindAstIdentifier)
	name := identValue(a, identID)
	if name == "" {
		return al05ExplicitAlias{}, false
	}

	return al05ExplicitAlias{
		src:        fromSourceInfo{nodeID: stageID, kind: fromSourceSubquery, alias: name, pipeAsNode: stageID, hasPipeAs: true},
		aliasID:    aliasID,
		identID:    identID,
		alias:      name,
		quoted:     a.IsQuoted(identID),
		isPipeAs:   true,
		pipeAsNode: stageID,
	}, true
}

func collectFollowingPipeScopeSources(a *sqlir.FlatAST, stageID uint32, caseMode string) []fromSourceInfo {
	var out []fromSourceInfo
	for sib := a.Nodes[stageID].NextSibling; sib != sqlir.InvalidNode; sib = a.Nodes[sib].NextSibling {
		sk := a.Kind(sib)
		if sk == googlesql.ASTNodeKindAstPipeAs {
			sibAl, ok := buildPipeAsExplicitAlias(a, sib)
			if !ok || isAliasUsedInFollowingPipeStages(a, sib, sibAl, caseMode) {
				break
			}

			continue
		}

		if pipeStageResetsAliasScope(sk) || isQueryExprKind(sk) {
			break
		}

		if sk == googlesql.ASTNodeKindAstPipeJoin {
			if joinID := a.ChildByKind(sib, googlesql.ASTNodeKindAstJoin); joinID != sqlir.InvalidNode {
				out = append(out, collectFromSources(a, joinID)...)
			}
		}
	}

	return out
}

func al05PipeAsSafeToRemove(a *sqlir.FlatAST, prevSources, following []fromSourceInfo) bool {
	if len(following) == 0 {
		return true
	}

	prevNames := make(map[string]struct{}, len(prevSources)*2)
	for _, src := range prevSources {
		if exposed := effectiveExposedAlias(a, src); exposed != "" {
			prevNames[strings.ToLower(exposed)] = struct{}{}
		}

		if tail := pathTail(src.parts); tail != "" {
			prevNames[strings.ToLower(tail)] = struct{}{}
		}
	}

	for _, f := range following {
		if exposed := effectiveExposedAlias(a, f); exposed != "" {
			if _, dup := prevNames[strings.ToLower(exposed)]; dup {
				return false
			}
		}

		if tail := pathTail(f.parts); tail != "" {
			if _, dup := prevNames[strings.ToLower(tail)]; dup {
				return false
			}
		}
	}

	return true
}

func isAliasUsedInFollowingPipeStages(a *sqlir.FlatAST, declStage uint32, al al05ExplicitAlias, caseMode string) bool {
	for sib := a.Nodes[declStage].NextSibling; sib != sqlir.InvalidNode; sib = a.Nodes[sib].NextSibling {
		sk := a.Kind(sib)
		if isAliasUsedInSubtree(a, sib, al, caseMode, sqlir.InvalidNode) {
			return true
		}

		if sk == googlesql.ASTNodeKindAstPipeAs || pipeStageResetsAliasScope(sk) {
			return false
		}
	}

	return false
}

func isAliasUsedInSelectScope(
	a *sqlir.FlatAST,
	selID, _ uint32,
	orderByID uint32,
	al al05ExplicitAlias,
	caseMode string,
) bool {
	if isAliasUsedInSubtree(a, selID, al, caseMode, al.aliasID) {
		return true
	}

	if orderByID != sqlir.InvalidNode && isAliasUsedInSubtree(a, orderByID, al, caseMode, sqlir.InvalidNode) {
		return true
	}

	return false
}

func isAliasUsedInSubtree(
	a *sqlir.FlatAST,
	rootID uint32,
	al al05ExplicitAlias,
	caseMode string,
	skipNode uint32,
) bool {
	return isAliasUsedInRange(a, rootID+1, a.Nodes[rootID].SubtreeEnd, al, caseMode, skipNode)
}

func isAliasUsedInRange(
	a *sqlir.FlatAST,
	startNode, endNode uint32,
	al al05ExplicitAlias,
	caseMode string,
	skipNode uint32,
) bool {
	for i := startNode; i < endNode; {
		if i == skipNode || isAL05SkippedSubtreeKind(a.Kind(i)) {
			i = a.Nodes[i].SubtreeEnd

			continue
		}

		matched, next := stepAliasUsageNode(a, i, al, caseMode, skipNode)
		if matched {
			return true
		}

		i = next
	}

	return false
}

func stepAliasUsageNode(
	a *sqlir.FlatAST,
	i uint32,
	al al05ExplicitAlias,
	caseMode string,
	skipNode uint32,
) (matched bool, next uint32) {
	switch a.Kind(i) {
	case googlesql.ASTNodeKindAstFunctionCall, googlesql.ASTNodeKindAstTvf:
		if callee := a.Nodes[i].FirstChild; callee != sqlir.InvalidNode && a.Kind(callee) == googlesql.ASTNodeKindAstPathExpression {
			return false, a.Nodes[callee].SubtreeEnd
		}

	case googlesql.ASTNodeKindAstNamedArgument:
		if first := a.Nodes[i].FirstChild; first != sqlir.InvalidNode {
			return false, a.Nodes[first].SubtreeEnd
		}

	case googlesql.ASTNodeKindAstDotIdentifier:
		recv := a.Nodes[i].FirstChild
		if recv != sqlir.InvalidNode && isAliasUsedInRange(a, recv, a.Nodes[recv].SubtreeEnd, al, caseMode, skipNode) {
			return true, a.Nodes[i].SubtreeEnd
		}

		return false, a.Nodes[i].SubtreeEnd

	case googlesql.ASTNodeKindAstPathExpression:
		if p := a.Nodes[i].Parent; p != sqlir.InvalidNode && a.Kind(p) == googlesql.ASTNodeKindAstTablePathExpression {
			return false, a.Nodes[i].SubtreeEnd
		}

		return pathFirstIdentMatches(a, i, al, caseMode), a.Nodes[i].SubtreeEnd

	case googlesql.ASTNodeKindAstIdentifier:
		return aliasIdentMatches(a, i, al, caseMode), i + 1

	default:
	}

	return false, i + 1
}

func isAL05SkippedSubtreeKind(k googlesql.ASTNodeKind) bool {
	switch k {
	case googlesql.ASTNodeKindAstAlias,
		googlesql.ASTNodeKindAstUsingClause,
		googlesql.ASTNodeKindAstStarExceptList,
		googlesql.ASTNodeKindAstParameterExpr,
		googlesql.ASTNodeKindAstSystemVariableExpr,
		// Type names (CAST(x AS NUMERIC), ARRAY<STRING>, ...) are not
		// references to a same-named table alias.
		googlesql.ASTNodeKindAstSimpleType,
		googlesql.ASTNodeKindAstArrayType,
		googlesql.ASTNodeKindAstStructType,
		googlesql.ASTNodeKindAstMapType,
		googlesql.ASTNodeKindAstRangeType,
		googlesql.ASTNodeKindAstFunctionType,
		googlesql.ASTNodeKindAstTemplatedParameterType,
		googlesql.ASTNodeKindAstTypeParameterList:
		return true
	default:
		return false
	}
}

func pathFirstIdentMatches(a *sqlir.FlatAST, pathID uint32, al al05ExplicitAlias, caseMode string) bool {
	firstIdent := a.ChildByKind(pathID, googlesql.ASTNodeKindAstIdentifier)

	return firstIdent != sqlir.InvalidNode && aliasIdentMatches(a, firstIdent, al, caseMode)
}

func aliasIdentMatches(a *sqlir.FlatAST, identID uint32, al al05ExplicitAlias, caseMode string) bool {
	val := identValue(a, identID)
	if val == "" {
		return false
	}

	if caseMode == "quoted_cs_sensitive" && (al.quoted || a.IsQuoted(identID)) {
		return val == al.alias
	}

	return strings.EqualFold(val, al.alias)
}

func emitAL05ScopeCandidates(
	ctx *StmtContext,
	a *sqlir.FlatAST,
	scopeSources []fromSourceInfo,
	candidates []al05ExplicitAlias,
) {
	if len(candidates) == 0 {
		return
	}

	active := make([]al05ExplicitAlias, 0, len(candidates))
	exposedAfterCounts := make(map[string]int, len(candidates))
	for _, al := range candidates {
		if len(ctx.Resolved) > 0 && resolvedProvesAliasUsed(ctx, a, al) {
			continue
		}

		active = append(active, al)
		if !al.isPipeAs && al.src.kind != fromSourceSubquery && al.src.kind != fromSourceGraph {
			if exposedAfter := pathTail(al.src.parts); exposedAfter != "" {
				exposedAfterCounts[strings.ToLower(exposedAfter)]++
			}
		}
	}

	for _, al := range active {
		emitAL05Candidate(ctx, a, scopeSources, al, exposedAfterCounts, true)
	}
}

func emitAL05Candidate(
	ctx *StmtContext,
	a *sqlir.FlatAST,
	sources []fromSourceInfo,
	al al05ExplicitAlias,
	exposedAfterCounts map[string]int,
	pipeAsSafe bool,
) {
	// TierHybrid monotonicity: resolved mode can suppress false positives or
	// upgrade Unsafe -> Safe, never add new locations beyond AST mode.
	app := ApplicabilityUnsafe
	if len(ctx.Resolved) > 0 {
		if resolvedProvesAliasUsed(ctx, a, al) {
			return
		}

		if al05SafeToRemove(a, sources, al, exposedAfterCounts, pipeAsSafe) {
			app = ApplicabilitySafe
		}
	}

	var editStart, editEnd int
	if al.isPipeAs {
		pipeTok, found := findPrecedingPipeToken(a.Tokens, ctx.StmtSQL, int(a.Nodes[al.pipeAsNode].Start))
		if !found {
			return
		}

		editStart = stepBackHorizWS(ctx.StmtSQL, int(pipeTok.Start))
		editEnd = int(a.Nodes[al.pipeAsNode].End)
	} else {
		editStart = stepBackHorizWS(ctx.StmtSQL, int(a.Nodes[al.aliasID].Start))
		editEnd = int(a.Nodes[al.aliasID].End)
	}

	if editStart > 0 && hasCommentInSpan(a.Tokens, editStart, editEnd) {
		app = ApplicabilityUnsafe
	}

	diagSpan := nodeSpan(a, al.aliasID)
	if al.isPipeAs {
		diagSpan = nodeSpan(a, al.pipeAsNode)
	}

	ctx.Report(Finding{
		Code:    "AL05",
		Span:    diagSpan,
		Message: fmt.Sprintf("unused table alias %q", al.alias),
		Tags:    []DiagnosticTag{TagUnnecessary},
		Fixes: []FixSpec{
			{
				Description:   fmt.Sprintf("Remove unused alias %q", al.alias),
				Applicability: app,
				Edits: []EditSpec{
					{
						Start:   editStart,
						End:     editEnd,
						NewText: "",
					},
				},
			},
		},
	})
}

func resolvedProvesAliasUsed(ctx *StmtContext, a *sqlir.FlatAST, al al05ExplicitAlias) bool {
	if al.isPipeAs {
		return false
	}

	srcSp := nodeSpan(a, al.src.nodeID)
	for _, fr := range ctx.Resolved {
		if fr == nil {
			continue
		}

		for _, sc := range fr.TableScans {
			if sc.HasResolvedSpan && int(sc.Start) >= srcSp.Start && int(sc.End) <= srcSp.End {
				if sc.ReadAsRowType {
					return true
				}
			}
		}
	}

	return false
}

func al05SafeToRemove(
	a *sqlir.FlatAST,
	sources []fromSourceInfo,
	al al05ExplicitAlias,
	exposedAfterCounts map[string]int,
	pipeAsSafe bool,
) bool {
	if al.isPipeAs {
		return pipeAsSafe
	}

	if al.src.kind == fromSourceSubquery || al.src.kind == fromSourceGraph {
		return true
	}

	if al.exposedRebinds {
		return false
	}

	// Removing AS alias on a table/TVF exposes pathTail(src.parts) in the FROM scope.
	// Safe only when it does not collide with another source's exposed name or
	// another unused candidate's post-removal exposed name in the same scope.
	exposedAfter := pathTail(al.src.parts)
	if exposedAfter == "" {
		return false
	}

	if exposedAfterCounts[strings.ToLower(exposedAfter)] > 1 {
		return false
	}

	for _, other := range sources {
		if other.nodeID == al.src.nodeID {
			continue
		}

		otherExposed := effectiveExposedAlias(a, other)
		if otherExposed != "" && strings.EqualFold(otherExposed, exposedAfter) {
			return false
		}

		if offAlias, _, hasOff := sourceWithOffsetAliasAndSpan(a, other.nodeID); hasOff && strings.EqualFold(offAlias, exposedAfter) {
			return false
		}
	}

	return true
}

// al05ExposedNameUsed reports whether the implicit alias that removing al
// would expose (the table's last path segment) is referenced where the new
// range variable becomes visible. A range variable takes precedence over a
// same-named column, and correlated subqueries see it too, so such a reference
// (`t.a` in a nested subquery, or a column named like the table) would bind
// to the table's row after the removal. usedIn evaluates a probe alias over the
// scope, including nested subqueries.
func al05ExposedNameUsed(al al05ExplicitAlias, usedIn func(al05ExplicitAlias) bool) bool {
	if al.src.kind == fromSourceSubquery || al.src.kind == fromSourceGraph {
		return false
	}

	exposed := pathTail(al.src.parts)
	if exposed == "" {
		return true
	}

	return usedIn(al05ExplicitAlias{src: al.src, aliasID: al.aliasID, alias: exposed})
}

// al05TablePathHeadUsed reports whether a multi-part FROM path under rootID
// other than srcID starts with the probe name: GoogleSQL resolves such heads
// against range variables first (correlated array paths such as `t.arr`).
func al05TablePathHeadUsed(a *sqlir.FlatAST, rootID, srcID uint32, probe al05ExplicitAlias) bool {
	end := a.Nodes[rootID].SubtreeEnd
	for i := rootID + 1; i < end; i++ {
		if a.Kind(i) != googlesql.ASTNodeKindAstTablePathExpression || i == srcID {
			continue
		}

		pathID := a.ChildByKind(i, googlesql.ASTNodeKindAstPathExpression)
		if pathID == sqlir.InvalidNode || len(a.PathParts(pathID)) < 2 {
			continue
		}

		if pathFirstIdentMatches(a, pathID, probe, "") {
			return true
		}
	}

	return false
}

// --- AL08: Duplicate column alias in SELECT list (TierHybrid) ---

func checkAL08(ctx *StmtContext) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	if !a.HasKind(googlesql.ASTNodeKindAstSelectList) {
		return
	}

	for i := range a.Nodes {
		listID := uint32(i)
		if a.Kind(listID) != googlesql.ASTNodeKindAstSelectList {
			continue
		}

		parent := a.Nodes[listID].Parent
		if parent == sqlir.InvalidNode {
			continue
		}

		pk := a.Kind(parent)
		if pk == googlesql.ASTNodeKindAstWithExpression || pk == googlesql.ASTNodeKindAstMatchRecognizeClause {
			continue
		}

		if pk == googlesql.ASTNodeKindAstSelect && isSelectAsValue(a, parent) {
			continue
		}

		checkAL08SelectList(ctx, a, listID)
	}
}

func isSelectAsValue(a *sqlir.FlatAST, selID uint32) bool {
	asNode := a.ChildByKind(selID, googlesql.ASTNodeKindAstSelectAs)
	if asNode == sqlir.InvalidNode {
		return false
	}

	return strings.Contains(strings.ToUpper(a.Text(asNode)), "VALUE")
}

func checkAL08SelectList(ctx *StmtContext, a *sqlir.FlatAST, listID uint32) {
	seen := make(map[string]struct{})
	for colID := a.Nodes[listID].FirstChild; colID != sqlir.InvalidNode; colID = a.Nodes[colID].NextSibling {
		if a.Kind(colID) != googlesql.ASTNodeKindAstSelectColumn {
			continue
		}

		name, sp := selectColumnEffectiveNameAndSpan(a, colID)
		if name == "" {
			continue
		}

		key := strings.ToLower(name)
		if _, dup := seen[key]; dup {
			if len(ctx.Resolved) > 0 && al08ResolvedDisprovesDuplicate(ctx, a, listID, key) {
				continue
			}

			ctx.Report(Finding{
				Code:    "AL08",
				Span:    sp,
				Message: fmt.Sprintf("duplicate column alias %q in SELECT list", name),
			})

			continue
		}

		seen[key] = struct{}{}
	}
}

func selectColumnEffectiveNameAndSpan(a *sqlir.FlatAST, colID uint32) (string, syntax.ByteSpan) {
	if aliasID := a.ChildByKind(colID, googlesql.ASTNodeKindAstAlias); aliasID != sqlir.InvalidNode {
		identID := a.ChildByKind(aliasID, googlesql.ASTNodeKindAstIdentifier)
		if identID != sqlir.InvalidNode {
			return identValue(a, identID), nodeSpan(a, aliasID)
		}
	}

	exprID := selectColExprNode(a, colID)
	if exprID == sqlir.InvalidNode || a.Nodes[exprID].Flags&sqlir.FlagParenthesized != 0 {
		return "", syntax.ByteSpan{}
	}

	switch a.Kind(exprID) {
	case googlesql.ASTNodeKindAstIdentifier:
		return identValue(a, exprID), nodeSpan(a, exprID)
	case googlesql.ASTNodeKindAstPathExpression:
		return pathTail(a.PathParts(exprID)), nodeSpan(a, exprID)
	case googlesql.ASTNodeKindAstDotIdentifier:
		return dotIdentifierFieldName(a, exprID), nodeSpan(a, exprID)
	default:
		return "", syntax.ByteSpan{}
	}
}

func al08ResolvedDisprovesDuplicate(ctx *StmtContext, a *sqlir.FlatAST, listID uint32, lowerName string) bool {
	// Only suppress on the outermost query SELECT list when no trailing pipe
	// stages reshape OutputColumns, if FlatResolved OutputColumns proves the
	// output name appears at most once. Never emit new findings in resolved mode.
	parent := a.Nodes[listID].Parent
	if parent == sqlir.InvalidNode || a.Kind(parent) != googlesql.ASTNodeKindAstSelect {
		return false
	}

	gp := a.Nodes[parent].Parent
	if gp == sqlir.InvalidNode || a.Kind(gp) != googlesql.ASTNodeKindAstQuery {
		return false
	}

	for sib := a.Nodes[parent].NextSibling; sib != sqlir.InvalidNode; sib = a.Nodes[sib].NextSibling {
		if isPipeStageKind(a.Kind(sib)) {
			return false
		}
	}

	ggp := a.Nodes[gp].Parent
	if ggp == sqlir.InvalidNode || a.Kind(ggp) != googlesql.ASTNodeKindAstQueryStatement || len(ctx.Resolved) != 1 {
		return false
	}

	for _, fr := range ctx.Resolved {
		if fr == nil || len(fr.OutputColumns) == 0 {
			continue
		}

		cnt := 0
		for _, oc := range fr.OutputColumns {
			if strings.EqualFold(oc.Name, lowerName) {
				cnt++
			}
		}

		if cnt <= 1 {
			return true
		}
	}

	return false
}

// --- AL09: Self-alias column (col AS col, exact-case, Safe fix) ---

func checkAL09Node(ctx *ASTContext, colID uint32) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	listID := a.Nodes[colID].Parent
	if listID == sqlir.InvalidNode || a.Kind(listID) != googlesql.ASTNodeKindAstSelectList {
		return
	}

	listParent := a.Nodes[listID].Parent
	if listParent == sqlir.InvalidNode {
		return
	}

	lpk := a.Kind(listParent)
	if lpk == googlesql.ASTNodeKindAstWithExpression || lpk == googlesql.ASTNodeKindAstMatchRecognizeClause {
		return
	}

	aliasID := a.ChildByKind(colID, googlesql.ASTNodeKindAstAlias)
	if aliasID == sqlir.InvalidNode {
		return
	}

	aliasIdentID := a.ChildByKind(aliasID, googlesql.ASTNodeKindAstIdentifier)
	if aliasIdentID == sqlir.InvalidNode {
		return
	}

	aliasName := identValue(a, aliasIdentID)
	if aliasName == "" {
		return
	}

	exprID := selectColExprNode(a, colID)
	if exprID == sqlir.InvalidNode || a.Nodes[exprID].Flags&sqlir.FlagParenthesized != 0 {
		return
	}

	var exprName string
	switch a.Kind(exprID) {
	case googlesql.ASTNodeKindAstIdentifier:
		exprName = identValue(a, exprID)
	case googlesql.ASTNodeKindAstPathExpression:
		exprName = pathTail(a.PathParts(exprID))
	case googlesql.ASTNodeKindAstDotIdentifier:
		exprName = dotIdentifierFieldName(a, exprID)
	default:
		return
	}

	if exprName == "" || exprName != aliasName {
		return
	}

	_, editStart := expandParenSpan(a, exprID, int(a.Nodes[exprID].Start), int(a.Nodes[exprID].End))
	editEnd := int(a.Nodes[aliasID].End)
	if editEnd <= editStart {
		return
	}

	app := ApplicabilitySafe
	if hasCommentInSpan(a.Tokens, editStart, editEnd) {
		app = ApplicabilityUnsafe
	}

	ctx.Report(Finding{
		Code:    "AL09",
		Span:    nodeSpan(a, aliasID),
		Message: fmt.Sprintf("redundant self-alias %q AS %q", exprName, aliasName),
		Tags:    []DiagnosticTag{TagUnnecessary},
		Fixes: []FixSpec{
			{
				Description:   fmt.Sprintf("Remove redundant self-alias %q", aliasName),
				Applicability: app,
				Edits: []EditSpec{
					{
						Start:   editStart,
						End:     editEnd,
						NewText: "",
					},
				},
			},
		},
	})
}

func stepBackHorizWS(sql string, off int) int {
	for off > 0 && (sql[off-1] == ' ' || sql[off-1] == '\t') {
		off--
	}

	return off
}

func findPrecedingPipeToken(tokens []syntax.Token, sql string, beforeOff int) (syntax.Token, bool) {
	_, idx, ok := syntax.TokenBefore(tokens, beforeOff)
	if !ok {
		return syntax.Token{}, false
	}

	for i := idx; i >= 0; i-- {
		tok := tokens[i]
		if tok.IsTrivia() {
			continue
		}

		if tok.Mode == syntax.ModeSQL && tok.Kind == syntax.TokenOperator && tok.Text(sql) == "|>" {
			return tok, true
		}

		return syntax.Token{}, false
	}

	return syntax.Token{}, false
}

func hasCommentInSpan(tokens []syntax.Token, start, end int) bool {
	if end <= start || len(tokens) == 0 {
		return false
	}

	_, idx, _ := syntax.TokenAt(tokens, start)
	for i := idx; i < len(tokens); i++ {
		tok := tokens[i]
		if int(tok.Start) >= end {
			break
		}

		if int(tok.End) > start && tok.IsComment() {
			return true
		}
	}

	return false
}
