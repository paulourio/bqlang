package rules

import (
	"maps"
	"strings"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/sqlir"
	"github.com/paulourio/bqlang/internal/syntax"
)

const (
	maxStarTraceDepth  = 64
	bqp004DiscardedMsg = "SELECT * on persistent table projects columns that are discarded downstream; list only the needed columns"
	bqp004PersistedMsg = "avoid SELECT * in persistent output; list explicit columns to reduce scan cost and prevent schema drift"
)

type starFateKind uint8

const (
	// starFateReturnedAll indicates all columns projected by the wildcard flow
	// directly to a top-level query result or whole-row consumer, so no columns
	// are discarded.
	starFateReturnedAll starFateKind = iota
	// starFatePersistedAll indicates all columns projected by the wildcard flow
	// into a persisted or schema-defining output statement (such as CREATE TABLE,
	// CREATE VIEW, CREATE MATERIALIZED VIEW, INSERT, EXPORT DATA, CREATE MODEL,
	// CREATE TABLE FUNCTION, or an unreferenced CREATE TEMP TABLE).
	starFatePersistedAll
	// starFateDiscarded indicates downstream consumers narrow or drop columns
	// projected by the wildcard.
	starFateDiscarded
)

type starFate struct {
	kind             starFateKind
	usedCols         map[string]struct{}
	usedColsComplete bool
	fixUnsafe        bool
	fromTempTable    bool
	tempCreateNode   uint32
}

type starReplaceItem struct {
	aliasLower string
	rawText    string
}

func extractStarReplaceItems(a *sqlir.FlatAST, starID uint32, kind googlesql.ASTNodeKind) []starReplaceItem {
	if kind != googlesql.ASTNodeKindAstStarWithModifiers && kind != googlesql.ASTNodeKindAstDotStarWithModifiers {
		return nil
	}

	modID := a.ChildByKind(starID, googlesql.ASTNodeKindAstStarModifiers)
	if modID == sqlir.InvalidNode {
		return nil
	}

	var items []starReplaceItem
	for ch := a.Nodes[modID].FirstChild; ch != sqlir.InvalidNode; ch = a.Nodes[ch].NextSibling {
		if item, ok := parseStarReplaceItem(a, ch); ok {
			items = append(items, item)
		}
	}

	return items
}

func parseStarReplaceItem(a *sqlir.FlatAST, ch uint32) (starReplaceItem, bool) {
	if a.Kind(ch) != googlesql.ASTNodeKindAstStarReplaceItem {
		return starReplaceItem{}, false
	}

	expr := a.Nodes[ch].FirstChild
	if expr == sqlir.InvalidNode {
		return starReplaceItem{}, false
	}

	alias := a.Nodes[expr].NextSibling
	if alias == sqlir.InvalidNode || a.Kind(alias) != googlesql.ASTNodeKindAstIdentifier {
		return starReplaceItem{}, false
	}

	name := strings.ToLower(identValue(a, alias))
	raw := strings.TrimSpace(a.Text(ch))
	if name == "" || raw == "" {
		return starReplaceItem{}, false
	}

	return starReplaceItem{aliasLower: name, rawText: raw}, true
}

func checkBQP004(ctx *StmtContext) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	cands := collectStarCandidates(ctx.FlatAST)
	if len(cands) == 0 {
		return
	}

	opts := loadBQP004Options(ctx.RuleOptions("BQP004"))

	for _, cand := range cands {
		evaluateBQP004Candidate(ctx, cand, opts)
	}
}

func evaluateBQP004Candidate(ctx *StmtContext, cand starCandidate, opts bqp004Options) {
	if cand.hasExcept && opts.allowSelectStarExcept {
		return
	}

	sources, ok := filterCandidateSources(cand)
	if !ok || !anyPersistentASTSource(ctx.FlatAST, ctx.ScriptTempTables, cand.selectID, sources, opts) {
		return
	}

	fate := analyzeStarFateAST(ctx.FlatAST, cand)
	if fate.tempCreateNode != sqlir.InvalidNode {
		if fate.tempCreateNode == 0 {
			// Top-level CREATE TEMP TABLE AS SELECT * is evaluated by
			// checkBQP004Script so subsequent statements reading the temp table
			// determine whether columns are discarded.
			return
		}

		fate = traceTempCreateInSameAST(ctx.FlatAST, fate.tempCreateNode, fate)
	}

	if fate.kind == starFateReturnedAll {
		return
	}

	// TierHybrid monotonicity: resolved mode may suppress external/temp/CTE/exempt
	// tables or cases where every schema column is actually used downstream, and
	// attach DisplayOnly expansion, but never adds new AST findings.
	var displayFixes []FixSpec
	if len(ctx.Resolved) > 0 {
		suppressed, fixes := refineBQP004WithResolved(ctx.FlatAST, ctx.Resolved, cand, sources, opts, fate)
		if suppressed {
			return
		}

		displayFixes = fixes
	}

	ctx.Report(Finding{
		Code:    "BQP004",
		Span:    nodeSpan(ctx.FlatAST, cand.starNodeID),
		Message: bqp004Message(fate.kind),
		Fixes:   displayFixes,
	})
}

func bqp004Message(kind starFateKind) string {
	if kind == starFatePersistedAll {
		return bqp004PersistedMsg
	}

	return bqp004DiscardedMsg
}

// checkBQP004Script handles top-level CREATE TEMP TABLE/VIEW ... AS SELECT *
// statements by tracing how later statements in the same script consume the
// temporary table.
func checkBQP004Script(ctx *ScriptContext) {
	if ctx == nil || !scriptHasTempCreate(ctx.Statements) {
		return
	}

	opts := loadBQP004Options(ctx.RuleOptions("BQP004"))
	spans := newM3CScriptSpans(ctx)
	scriptTemps := make(map[string]struct{}, 4)

	for i := range ctx.Statements {
		a := ctx.Statements[i].FlatAST
		if a == nil || len(a.Nodes) == 0 {
			continue
		}

		if isTempCreateRoot(a, 0) {
			evaluateBQP004ScriptTempCreate(ctx, spans, i, opts, scriptTemps)
		}

		recordScriptTempTablesFromAST(a, scriptTemps)
	}
}

func scriptHasTempCreate(stmts []ScriptStmt) bool {
	for i := range stmts {
		a := stmts[i].FlatAST
		if a != nil && len(a.Nodes) > 0 && isTempCreateRoot(a, 0) {
			return true
		}
	}

	return false
}

func evaluateBQP004ScriptTempCreate(
	ctx *ScriptContext,
	spans *m3cScriptSpans,
	stmtIdx int,
	opts bqp004Options,
	scriptTemps map[string]struct{},
) {
	st := ctx.Statements[stmtIdx]
	a := st.FlatAST

	cands := collectStarCandidates(a)
	if len(cands) == 0 {
		return
	}

	tempName := extractCreateTempName(a, 0)

	for _, cand := range cands {
		if cand.hasExcept && opts.allowSelectStarExcept {
			continue
		}

		sources, ok := filterCandidateSources(cand)
		if !ok || !anyPersistentASTSource(a, scriptTemps, cand.selectID, sources, opts) {
			continue
		}

		fate := analyzeStarFateAST(a, cand)
		if fate.tempCreateNode != 0 {
			continue
		}

		combined := traceTempTableAcrossScript(ctx.Statements[stmtIdx+1:], tempName, fate)
		if combined.kind == starFateReturnedAll {
			continue
		}

		reportBQP004ScriptCandidate(ctx, spans, st, cand, sources, opts, combined)
	}
}

func reportBQP004ScriptCandidate(
	ctx *ScriptContext,
	spans *m3cScriptSpans,
	st ScriptStmt,
	cand starCandidate,
	sources []fromSourceInfo,
	opts bqp004Options,
	combined starFate,
) {
	a := st.FlatAST

	var displayFixes []FixSpec
	if len(st.Resolved) > 0 {
		suppressed, fixes := refineBQP004WithResolved(a, st.Resolved, cand, sources, opts, combined)
		if suppressed {
			return
		}

		displayFixes = fixes
	}

	origSpan, contiguous := spans.orig(st, nodeSpan(a, cand.starNodeID))

	var mappedFixes []FixSpec
	if contiguous && len(displayFixes) > 0 {
		mappedFixes = mapScriptFixSpecs(spans, st, displayFixes)
	}

	ctx.Report(Finding{
		Code:       "BQP004",
		Span:       origSpan,
		IsOrigSpan: true,
		Message:    bqp004Message(combined.kind),
		Fixes:      mappedFixes,
	})
}

func mapScriptFixSpecs(spans *m3cScriptSpans, st ScriptStmt, fixes []FixSpec) []FixSpec {
	out := make([]FixSpec, 0, len(fixes))
	for _, fx := range fixes {
		if mapped, ok := mapSingleScriptFix(spans, st, fx); ok {
			out = append(out, mapped)
		}
	}

	return out
}

func mapSingleScriptFix(spans *m3cScriptSpans, st ScriptStmt, fx FixSpec) (FixSpec, bool) {
	mapped := fx
	mapped.Edits = make([]EditSpec, 0, len(fx.Edits))
	for _, ed := range fx.Edits {
		orig, ok := spans.orig(st, syntax.ByteSpan{Start: ed.Start, End: ed.End})
		if !ok {
			return FixSpec{}, false
		}

		mapped.Edits = append(mapped.Edits, EditSpec{
			Start:   orig.Start,
			End:     orig.End,
			NewText: ed.NewText,
		})
	}

	return mapped, len(mapped.Edits) > 0
}

func isTempCreateRoot(a *sqlir.FlatAST, nodeID uint32) bool {
	if a == nil || int(nodeID) >= len(a.Nodes) || (a.Nodes[nodeID].Flags&sqlir.FlagTemp) == 0 {
		return false
	}

	switch a.Kind(nodeID) {
	case googlesql.ASTNodeKindAstCreateTableStatement, googlesql.ASTNodeKindAstCreateViewStatement:
		return true
	default:
		return false
	}
}

func extractCreateTempName(a *sqlir.FlatAST, createID uint32) string {
	pathID := a.ChildByKind(createID, googlesql.ASTNodeKindAstPathExpression)
	if pathID == sqlir.InvalidNode {
		return ""
	}

	parts := normalizeTablePathParts(a.PathParts(pathID))
	if len(parts) == 0 {
		return ""
	}

	return strings.ToLower(pathTail(parts))
}

func recordScriptTempTablesFromAST(a *sqlir.FlatAST, temps map[string]struct{}) {
	if a == nil {
		return
	}

	for _, tt := range a.Scope().TempTables() {
		if tt.LowerPath != "" {
			temps[tt.LowerPath] = struct{}{}
			if after, ok := strings.CutPrefix(tt.LowerPath, "_session."); ok && after != "" {
				temps[after] = struct{}{}
			}
		}
	}
}

func tableRefMatchesTempName(parts []string, tempName string) bool {
	if tempName == "" || len(parts) == 0 {
		return false
	}

	norm := splitQualifiedParts(parts)
	if len(norm) == 1 {
		return strings.EqualFold(norm[0], tempName)
	}

	return len(norm) == 2 && strings.EqualFold(norm[0], "_session") && strings.EqualFold(norm[1], tempName)
}

func stmtRedefinesOrDropsTemp(a *sqlir.FlatAST, stmtNode uint32, tempName string) bool {
	if a == nil || tempName == "" {
		return false
	}

	switch a.Kind(stmtNode) {
	case googlesql.ASTNodeKindAstCreateTableStatement, googlesql.ASTNodeKindAstCreateViewStatement:
		return (a.Nodes[stmtNode].Flags&sqlir.FlagTemp) != 0 &&
			strings.EqualFold(extractCreateTempName(a, stmtNode), tempName)
	case googlesql.ASTNodeKindAstDropStatement:
		pathID := a.ChildByKind(stmtNode, googlesql.ASTNodeKindAstPathExpression)

		return pathID != sqlir.InvalidNode && tableRefMatchesTempName(normalizeTablePathParts(a.PathParts(pathID)), tempName)
	default:
		return false
	}
}

func traceTempTableAcrossScript(later []ScriptStmt, tempName string, base starFate) starFate {
	if tempName == "" {
		return persistedAllFate(base)
	}

	var consumerFates []starFate
	for i := range later {
		a := later[i].FlatAST
		if a == nil || len(a.Nodes) == 0 {
			continue
		}

		if stmtRedefinesOrDropsTemp(a, 0, tempName) {
			break
		}

		consumerFates = append(consumerFates, collectTempTableReadsInAST(a, 0, a.Nodes[0].SubtreeEnd, tempName, base)...)
	}

	return finalizeTempConsumerFates(consumerFates, base)
}

func traceTempCreateInSameAST(a *sqlir.FlatAST, createID uint32, base starFate) starFate {
	tempName := extractCreateTempName(a, createID)
	if tempName == "" {
		return persistedAllFate(base)
	}

	var consumerFates []starFate
	for sib := a.Nodes[createID].NextSibling; sib != sqlir.InvalidNode; sib = a.Nodes[sib].NextSibling {
		if stmtRedefinesOrDropsTemp(a, sib, tempName) {
			break
		}

		consumerFates = append(consumerFates, collectTempTableReadsInAST(a, sib, a.Nodes[sib].SubtreeEnd, tempName, base)...)
	}

	return finalizeTempConsumerFates(consumerFates, base)
}

func finalizeTempConsumerFates(consumerFates []starFate, base starFate) starFate {
	if len(consumerFates) == 0 {
		// Standalone or unreferenced CREATE TEMP TABLE AS SELECT * materializes
		// every column of the persistent table, so flag it like CTAS.
		return persistedAllFate(base)
	}

	combined := combineStarFates(consumerFates, base)
	combined.fromTempTable = true

	return combined
}

func collectTempTableReadsInAST(a *sqlir.FlatAST, rangeStart, rangeEnd uint32, tempName string, base starFate) []starFate {
	var out []starFate
	tracer := &starFateTracer{a: a, visitedCTEs: make(map[uint32]struct{}, 4)}

	for id := rangeStart; id < rangeEnd; id++ {
		if fate, ok := traceTempTableReadNode(tracer, id, tempName, base); ok {
			out = append(out, fate)
		}
	}

	return out
}

func traceTempTableReadNode(tracer *starFateTracer, id uint32, tempName string, base starFate) (starFate, bool) {
	a := tracer.a
	k := a.Kind(id)
	if k != googlesql.ASTNodeKindAstTablePathExpression && k != googlesql.ASTNodeKindAstTableClause {
		return starFate{}, false
	}

	parts, ok := matchingTempTableRefParts(a, id, tempName)
	if !ok {
		return starFate{}, false
	}

	var fate starFate
	if k == googlesql.ASTNodeKindAstTablePathExpression {
		alias := extractNodeAlias(a, id)
		if alias == "" {
			alias = pathTail(parts)
		}

		fate = tracer.traceFromSourceConsumptionWithKeep(id, strings.ToLower(alias), base.fixUnsafe, false, 0)
	} else {
		fate = tracer.traceQueryOutputFate(id, base.fixUnsafe, false, 0)
	}

	if fate.tempCreateNode != sqlir.InvalidNode {
		fate = persistedAllFate(fate)
	}

	return fate, true
}

func matchingTempTableRefParts(a *sqlir.FlatAST, id uint32, tempName string) ([]string, bool) {
	pathID := a.ChildByKind(id, googlesql.ASTNodeKindAstPathExpression)
	if pathID == sqlir.InvalidNode {
		return nil, false
	}

	parts := normalizeTablePathParts(a.PathParts(pathID))
	if !tableRefMatchesTempName(parts, tempName) {
		return nil, false
	}

	if len(parts) == 1 {
		if _, isCTE := a.Scope().LookupCTE(pathTail(parts), id); isCTE {
			return nil, false
		}
	}

	return parts, true
}

func persistedAllFate(base starFate) starFate {
	return starFate{
		kind:           starFatePersistedAll,
		fixUnsafe:      base.fixUnsafe,
		tempCreateNode: sqlir.InvalidNode,
	}
}

func combineStarFates(fates []starFate, base starFate) starFate {
	if len(fates) == 0 {
		return starFate{
			kind:             starFateDiscarded,
			usedColsComplete: true,
			fixUnsafe:        base.fixUnsafe,
			tempCreateNode:   sqlir.InvalidNode,
		}
	}

	hasReturnedAll := false
	fixUnsafe := base.fixUnsafe
	usedComplete := true
	var usedCols map[string]struct{}

	for _, f := range fates {
		if f.kind == starFatePersistedAll {
			return starFate{
				kind:           starFatePersistedAll,
				fixUnsafe:      fixUnsafe || f.fixUnsafe,
				tempCreateNode: sqlir.InvalidNode,
			}
		}

		hasReturnedAll = hasReturnedAll || f.kind == starFateReturnedAll
		fixUnsafe = fixUnsafe || f.fixUnsafe
		usedComplete = usedComplete && f.usedColsComplete
		usedCols = unionStringSets(usedCols, f.usedCols)
	}

	if hasReturnedAll {
		return starFate{kind: starFateReturnedAll, tempCreateNode: sqlir.InvalidNode}
	}

	return starFate{
		kind:             starFateDiscarded,
		usedCols:         usedCols,
		usedColsComplete: usedComplete,
		fixUnsafe:        fixUnsafe,
		tempCreateNode:   sqlir.InvalidNode,
	}
}

func unionStringSets(dst, src map[string]struct{}) map[string]struct{} {
	if len(src) == 0 {
		return dst
	}

	if dst == nil {
		dst = make(map[string]struct{}, len(src))
	}

	maps.Copy(dst, src)

	return dst
}

type starFateTracer struct {
	a           *sqlir.FlatAST
	visitedCTEs map[uint32]struct{}
}

func analyzeStarFateAST(a *sqlir.FlatAST, cand starCandidate) starFate {
	if a == nil || cand.selectID == sqlir.InvalidNode {
		return starFate{kind: starFateReturnedAll, tempCreateNode: sqlir.InvalidNode}
	}

	// SELECT DISTINCT * uses every projected column for deduplication; only
	// persisted outputs (like CREATE TABLE AS SELECT DISTINCT *) should flag.
	keepAllForDistinct := (a.Nodes[cand.selectID].Flags & sqlir.FlagDistinct) != 0
	fixUnsafe := selectHasPositionalOrderOrGroup(a, cand.selectID)

	tracer := &starFateTracer{
		a:           a,
		visitedCTEs: make(map[uint32]struct{}, 4),
	}

	return tracer.traceQueryOutputFate(cand.selectID, fixUnsafe, keepAllForDistinct, 0)
}

func selectHasPositionalOrderOrGroup(a *sqlir.FlatAST, selID uint32) bool {
	if grp := a.ChildByKind(selID, googlesql.ASTNodeKindAstGroupBy); grp != sqlir.InvalidNode &&
		subtreeHasDirectIntLiteralItem(a, grp) {
		return true
	}

	parent := a.Nodes[selID].Parent
	if parent != sqlir.InvalidNode && a.Kind(parent) == googlesql.ASTNodeKindAstQuery {
		if ord := a.ChildByKind(parent, googlesql.ASTNodeKindAstOrderBy); ord != sqlir.InvalidNode &&
			subtreeHasDirectIntLiteralItem(a, ord) {
			return true
		}
	}

	return false
}

func subtreeHasDirectIntLiteralItem(a *sqlir.FlatAST, clauseID uint32) bool {
	for ch := a.Nodes[clauseID].FirstChild; ch != sqlir.InvalidNode; ch = a.Nodes[ch].NextSibling {
		k := a.Kind(ch)
		if k == googlesql.ASTNodeKindAstIntLiteral {
			return true
		}

		if k == googlesql.ASTNodeKindAstOrderingExpression || k == googlesql.ASTNodeKindAstGroupingItem {
			if first := a.Nodes[ch].FirstChild; first != sqlir.InvalidNode && a.Kind(first) == googlesql.ASTNodeKindAstIntLiteral {
				return true
			}
		}
	}

	return false
}

// traceQueryOutputFate follows the output of nodeID (ASTSelect, ASTQuery,
// ASTSetOperation, ASTTableClause, ASTSubpipeline, etc.) outward to determine
// whether columns are returned, persisted, or discarded.
func (t *starFateTracer) traceQueryOutputFate(
	nodeID uint32,
	fixUnsafe bool,
	mustKeepAll bool,
	depth int,
) starFate {
	if depth >= maxStarTraceDepth || nodeID == sqlir.InvalidNode {
		return starFate{kind: starFateReturnedAll, tempCreateNode: sqlir.InvalidNode}
	}

	a := t.a
	parent := a.Nodes[nodeID].Parent
	if parent == sqlir.InvalidNode {
		return starFate{kind: starFateReturnedAll, tempCreateNode: sqlir.InvalidNode}
	}

	if fate, handled := t.traceStatementParentFate(parent, fixUnsafe); handled {
		return fate
	}

	return t.traceNonStatementParentFate(nodeID, parent, fixUnsafe, mustKeepAll, depth)
}

func (t *starFateTracer) traceStatementParentFate(parent uint32, fixUnsafe bool) (starFate, bool) {
	a := t.a
	switch a.Kind(parent) {
	case googlesql.ASTNodeKindAstQueryStatement:
		return starFate{kind: starFateReturnedAll, tempCreateNode: sqlir.InvalidNode}, true

	case googlesql.ASTNodeKindAstCreateTableStatement,
		googlesql.ASTNodeKindAstCreateViewStatement:
		if (a.Nodes[parent].Flags & sqlir.FlagTemp) != 0 {
			return starFate{kind: starFateReturnedAll, fixUnsafe: fixUnsafe, tempCreateNode: parent}, true
		}

		return starFate{kind: starFatePersistedAll, fixUnsafe: fixUnsafe, tempCreateNode: sqlir.InvalidNode}, true

	case googlesql.ASTNodeKindAstCreateMaterializedViewStatement,
		googlesql.ASTNodeKindAstInsertStatement,
		googlesql.ASTNodeKindAstExportDataStatement,
		googlesql.ASTNodeKindAstCreateModelStatement:
		return starFate{kind: starFatePersistedAll, fixUnsafe: fixUnsafe, tempCreateNode: sqlir.InvalidNode}, true

	case googlesql.ASTNodeKindAstCreateTableFunctionStatement:
		if (a.Nodes[parent].Flags & sqlir.FlagTemp) != 0 {
			return starFate{kind: starFateReturnedAll, tempCreateNode: sqlir.InvalidNode}, true
		}

		return starFate{kind: starFatePersistedAll, fixUnsafe: fixUnsafe, tempCreateNode: sqlir.InvalidNode}, true

	default:
		return starFate{}, false
	}
}

func (t *starFateTracer) traceNonStatementParentFate(
	nodeID uint32,
	parent uint32,
	fixUnsafe bool,
	mustKeepAll bool,
	depth int,
) starFate {
	a := t.a
	switch a.Kind(parent) {
	case googlesql.ASTNodeKindAstQuery:
		return t.traceQueryParentFate(nodeID, parent, fixUnsafe, mustKeepAll, depth)

	case googlesql.ASTNodeKindAstSetOperation:
		return t.traceQueryOutputFate(parent, true, mustKeepAll || setOpUsesAllColumns(a, parent), depth+1)

	case googlesql.ASTNodeKindAstAliasedQuery:
		return t.traceCTEFate(parent, fixUnsafe, mustKeepAll, depth+1)

	case googlesql.ASTNodeKindAstAliasedQueryExpression:
		return t.traceQueryOutputFate(parent, fixUnsafe, mustKeepAll, depth+1)

	case googlesql.ASTNodeKindAstTableSubquery:
		return t.traceFromSourceConsumptionWithKeep(parent, strings.ToLower(extractNodeAlias(a, parent)), fixUnsafe, mustKeepAll, depth+1)

	case googlesql.ASTNodeKindAstMergeStatement:
		return t.traceMergeSourceFate(parent, nodeID, "", fixUnsafe, mustKeepAll)

	case googlesql.ASTNodeKindAstPipeSelect,
		googlesql.ASTNodeKindAstSubpipeline,
		googlesql.ASTNodeKindAstPipeIfCase,
		googlesql.ASTNodeKindAstPipeIf,
		googlesql.ASTNodeKindAstPipeJoin,
		googlesql.ASTNodeKindAstPipeSetOperation,
		googlesql.ASTNodeKindAstPipeRecursiveUnion:
		return t.tracePipeParentFate(nodeID, parent, fixUnsafe, mustKeepAll, depth)

	default:
		return starFate{kind: starFateReturnedAll, tempCreateNode: sqlir.InvalidNode}
	}
}

func (t *starFateTracer) traceQueryParentFate(
	nodeID uint32,
	queryID uint32,
	fixUnsafe bool,
	mustKeepAll bool,
	depth int,
) starFate {
	a := t.a
	stageRefs := make(map[string]struct{})
	if ord := a.ChildByKind(queryID, googlesql.ASTNodeKindAstOrderBy); ord != sqlir.InvalidNode {
		if subtreeHasDirectIntLiteralItem(a, ord) {
			fixUnsafe = true
		}

		collectColRefsInRange(a, ord, a.Nodes[ord].SubtreeEnd, "", nil, stageRefs)
	}

	if hasNextPipeStage(a, nodeID) {
		return t.tracePipeStagesAfter(queryID, nodeID, "", fixUnsafe, mustKeepAll, stageRefs, depth+1)
	}

	return mergeUsedColsIntoFate(t.traceQueryOutputFate(queryID, fixUnsafe, mustKeepAll, depth+1), stageRefs)
}

func (t *starFateTracer) tracePipeParentFate(
	nodeID uint32,
	parent uint32,
	fixUnsafe bool,
	mustKeepAll bool,
	depth int,
) starFate {
	a := t.a
	switch a.Kind(parent) {
	case googlesql.ASTNodeKindAstPipeSelect:
		return t.tracePipeStagesAfterParent(parent, fixUnsafe, mustKeepAll, depth)

	case googlesql.ASTNodeKindAstSubpipeline:
		return t.tracePipeStagesAfter(parent, nodeID, "", fixUnsafe, mustKeepAll, nil, depth+1)

	case googlesql.ASTNodeKindAstPipeIfCase:
		return t.tracePipeStagesAfterParent(a.Nodes[parent].Parent, fixUnsafe, mustKeepAll, depth)

	case googlesql.ASTNodeKindAstPipeIf:
		return t.tracePipeStagesAfterParent(parent, fixUnsafe, mustKeepAll, depth)

	case googlesql.ASTNodeKindAstPipeJoin:
		return t.traceFromSourceConsumptionWithKeep(nodeID, "", fixUnsafe, mustKeepAll, depth+1)

	case googlesql.ASTNodeKindAstPipeSetOperation:
		return t.tracePipeStagesAfterParent(parent, true, mustKeepAll || pipeSetOpUsesAllColumns(a, parent), depth)

	case googlesql.ASTNodeKindAstPipeRecursiveUnion:
		return t.tracePipeStagesAfterParent(parent, true, mustKeepAll, depth)

	default:
		return starFate{kind: starFateReturnedAll, tempCreateNode: sqlir.InvalidNode}
	}
}

func (t *starFateTracer) tracePipeStagesAfterParent(
	stageID uint32,
	fixUnsafe bool,
	mustKeepAll bool,
	depth int,
) starFate {
	if stageID == sqlir.InvalidNode {
		return starFate{kind: starFateReturnedAll, tempCreateNode: sqlir.InvalidNode}
	}

	container := t.a.Nodes[stageID].Parent
	if container == sqlir.InvalidNode {
		return starFate{kind: starFateReturnedAll, tempCreateNode: sqlir.InvalidNode}
	}

	return t.tracePipeStagesAfter(container, stageID, "", fixUnsafe, mustKeepAll, nil, depth+1)
}

func hasNextPipeStage(a *sqlir.FlatAST, nodeID uint32) bool {
	for sib := a.Nodes[nodeID].NextSibling; sib != sqlir.InvalidNode; sib = a.Nodes[sib].NextSibling {
		if isPipeStageKind(a.Kind(sib)) {
			return true
		}
	}

	return false
}

func setOpMetaUsesAllColumns(a *sqlir.FlatAST, metaID uint32) bool {
	typeID := a.ChildByKind(metaID, googlesql.ASTNodeKindAstSetOperationType)
	modID := a.ChildByKind(metaID, googlesql.ASTNodeKindAstSetOperationAllOrDistinct)
	if typeID != sqlir.InvalidNode && !strings.EqualFold(strings.TrimSpace(a.Text(typeID)), "UNION") {
		// INTERSECT and EXCEPT compare every column across rows.
		return true
	}

	return modID != sqlir.InvalidNode && strings.EqualFold(strings.TrimSpace(a.Text(modID)), "DISTINCT")
}

func setOpUsesAllColumns(a *sqlir.FlatAST, setOpID uint32) bool {
	if listID := a.ChildByKind(setOpID, googlesql.ASTNodeKindAstSetOperationMetadataList); listID != sqlir.InvalidNode {
		usesAll := false
		a.ForEachChild(listID, func(metaID uint32) bool {
			if setOpMetaUsesAllColumns(a, metaID) {
				usesAll = true

				return false
			}

			return true
		})

		return usesAll
	}

	payload := strings.ToUpper(a.Payload(setOpID))

	return strings.Contains(payload, "DISTINCT") ||
		strings.Contains(payload, "INTERSECT") ||
		strings.Contains(payload, "EXCEPT")
}

func pipeSetOpUsesAllColumns(a *sqlir.FlatAST, pipeSetOpID uint32) bool {
	for c := a.Nodes[pipeSetOpID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		if a.Kind(c) == googlesql.ASTNodeKindAstSetOperationMetadata && setOpMetaUsesAllColumns(a, c) {
			return true
		}
	}

	return false
}

func (t *starFateTracer) traceCTEFate(
	aliasedQueryID uint32,
	fixUnsafe bool,
	mustKeepAll bool,
	depth int,
) starFate {
	if _, seen := t.visitedCTEs[aliasedQueryID]; seen {
		return starFate{kind: starFateReturnedAll, tempCreateNode: sqlir.InvalidNode}
	}

	t.visitedCTEs[aliasedQueryID] = struct{}{}
	defer delete(t.visitedCTEs, aliasedQueryID)

	cteName, ownerQuery, ok := cteNameAndOwner(t.a, aliasedQueryID)
	if !ok {
		return starFate{kind: starFateReturnedAll, tempCreateNode: sqlir.InvalidNode}
	}

	refFates := t.collectCTERefFates(aliasedQueryID, cteName, ownerQuery, fixUnsafe, mustKeepAll, depth)
	if len(refFates) == 0 {
		if mustKeepAll {
			return starFate{kind: starFateReturnedAll, tempCreateNode: sqlir.InvalidNode}
		}

		// Unused CTE: every projected column is discarded.
		return starFate{
			kind:             starFateDiscarded,
			usedColsComplete: true,
			fixUnsafe:        fixUnsafe,
			tempCreateNode:   sqlir.InvalidNode,
		}
	}

	return combineStarFates(refFates, starFate{fixUnsafe: fixUnsafe, tempCreateNode: sqlir.InvalidNode})
}

func cteNameAndOwner(a *sqlir.FlatAST, aliasedQueryID uint32) (name string, ownerQuery uint32, ok bool) {
	nameID := a.ChildByKind(aliasedQueryID, googlesql.ASTNodeKindAstIdentifier)
	if nameID == sqlir.InvalidNode {
		return "", sqlir.InvalidNode, false
	}

	name = strings.ToLower(identValue(a, nameID))
	if name == "" {
		return "", sqlir.InvalidNode, false
	}

	withID := findAncestorKind(a, aliasedQueryID, googlesql.ASTNodeKindAstWithClause)
	if withID == sqlir.InvalidNode || a.Nodes[withID].Parent == sqlir.InvalidNode {
		return "", sqlir.InvalidNode, false
	}

	return name, a.Nodes[withID].Parent, true
}

func (t *starFateTracer) collectCTERefFates(
	aliasedQueryID uint32,
	cteName string,
	ownerQuery uint32,
	fixUnsafe bool,
	mustKeepAll bool,
	depth int,
) []starFate {
	a := t.a
	cteEnd := a.Nodes[aliasedQueryID].SubtreeEnd
	ownerEnd := a.Nodes[ownerQuery].SubtreeEnd

	var refFates []starFate
	for id := cteEnd; id < ownerEnd; id++ {
		if fate, ok := t.traceCTERefNode(id, aliasedQueryID, cteName, fixUnsafe, mustKeepAll, depth); ok {
			refFates = append(refFates, fate)
		}
	}

	return refFates
}

func (t *starFateTracer) traceCTERefNode(
	id uint32,
	aliasedQueryID uint32,
	cteName string,
	fixUnsafe bool,
	mustKeepAll bool,
	depth int,
) (starFate, bool) {
	a := t.a
	k := a.Kind(id)
	if k != googlesql.ASTNodeKindAstTablePathExpression && k != googlesql.ASTNodeKindAstTableClause {
		return starFate{}, false
	}

	if !nodeReferencesCTE(a, id, aliasedQueryID, cteName) {
		return starFate{}, false
	}

	if k == googlesql.ASTNodeKindAstTableClause {
		return t.traceQueryOutputFate(id, fixUnsafe, mustKeepAll, depth+1), true
	}

	alias := strings.ToLower(extractNodeAlias(a, id))
	if alias == "" {
		alias = cteName
	}

	return t.traceFromSourceConsumptionWithKeep(id, alias, fixUnsafe, mustKeepAll, depth+1), true
}

func nodeReferencesCTE(a *sqlir.FlatAST, id, aliasedQueryID uint32, cteName string) bool {
	pathID := a.ChildByKind(id, googlesql.ASTNodeKindAstPathExpression)
	if pathID == sqlir.InvalidNode {
		return false
	}

	parts := normalizeTablePathParts(a.PathParts(pathID))
	if len(parts) != 1 || !strings.EqualFold(parts[0], cteName) {
		return false
	}

	entry, ok := a.Scope().LookupCTE(cteName, id)

	return ok && cteEntryMatchesAliasedQuery(a, entry, aliasedQueryID)
}

func cteEntryMatchesAliasedQuery(a *sqlir.FlatAST, entry sqlir.CTEEntry, aliasedQueryID uint32) bool {
	if entry.EntryNode == aliasedQueryID {
		return true
	}

	return a.Nodes[entry.EntryNode].Parent == aliasedQueryID || a.Nodes[aliasedQueryID].Parent == entry.EntryNode
}

func (t *starFateTracer) traceFromSourceConsumptionWithKeep(
	sourceNodeID uint32,
	alias string,
	fixUnsafe bool,
	mustKeepAll bool,
	depth int,
) starFate {
	if depth >= maxStarTraceDepth || sourceNodeID == sqlir.InvalidNode {
		return starFate{kind: starFateReturnedAll, tempCreateNode: sqlir.InvalidNode}
	}

	a := t.a
	if sourceHasOpaquePostfixModifier(a, sourceNodeID) {
		mustKeepAll = true
	}

	joinRefs := make(map[string]struct{})
	enclosingParent, wholeRow := walkUpEnclosingJoins(a, sourceNodeID, alias, joinRefs)
	if enclosingParent == sqlir.InvalidNode {
		return starFate{kind: starFateReturnedAll, tempCreateNode: sqlir.InvalidNode}
	}

	switch a.Kind(enclosingParent) {
	case googlesql.ASTNodeKindAstFromClause:
		return t.traceFromClauseOwner(enclosingParent, sourceNodeID, alias, joinRefs, wholeRow, fixUnsafe, mustKeepAll, depth)
	case googlesql.ASTNodeKindAstPipeJoin:
		if collectJoinClauseRefs(a, enclosingParent, alias, joinRefs) {
			wholeRow = true
		}

		container := a.Nodes[enclosingParent].Parent
		if container == sqlir.InvalidNode {
			return starFate{kind: starFateReturnedAll, tempCreateNode: sqlir.InvalidNode}
		}

		return t.tracePipeStagesAfter(container, enclosingParent, alias, fixUnsafe, mustKeepAll || wholeRow, joinRefs, depth+1)
	case googlesql.ASTNodeKindAstMergeStatement:
		return t.traceMergeSourceFate(enclosingParent, sourceNodeID, alias, fixUnsafe, mustKeepAll)
	default:
		return starFate{kind: starFateReturnedAll, tempCreateNode: sqlir.InvalidNode}
	}
}

func walkUpEnclosingJoins(
	a *sqlir.FlatAST,
	sourceNodeID uint32,
	alias string,
	joinRefs map[string]struct{},
) (parent uint32, wholeRow bool) {
	cur := sourceNodeID
	for {
		p := a.Nodes[cur].Parent
		if p == sqlir.InvalidNode {
			return sqlir.InvalidNode, wholeRow
		}

		pk := a.Kind(p)
		if pk == googlesql.ASTNodeKindAstJoin {
			if collectJoinClauseRefs(a, p, alias, joinRefs) {
				wholeRow = true
			}

			cur = p

			continue
		}

		if pk == googlesql.ASTNodeKindAstParenthesizedJoin {
			cur = p

			continue
		}

		return p, wholeRow
	}
}

func (t *starFateTracer) traceFromClauseOwner(
	fromClauseID uint32,
	sourceNodeID uint32,
	alias string,
	joinRefs map[string]struct{},
	wholeRow bool,
	fixUnsafe bool,
	mustKeepAll bool,
	depth int,
) starFate {
	a := t.a
	fromOwner := a.Nodes[fromClauseID].Parent
	if fromOwner == sqlir.InvalidNode {
		return starFate{kind: starFateReturnedAll, tempCreateNode: sqlir.InvalidNode}
	}

	switch a.Kind(fromOwner) {
	case googlesql.ASTNodeKindAstSelect:
		return t.traceSelectConsumption(fromOwner, sourceNodeID, alias, joinRefs, wholeRow, fixUnsafe, mustKeepAll, depth+1)
	case googlesql.ASTNodeKindAstFromQuery:
		container := a.Nodes[fromOwner].Parent
		if container == sqlir.InvalidNode {
			return starFate{kind: starFateReturnedAll, tempCreateNode: sqlir.InvalidNode}
		}

		return t.tracePipeStagesAfter(container, fromOwner, alias, fixUnsafe, mustKeepAll || wholeRow, joinRefs, depth+1)
	case googlesql.ASTNodeKindAstUpdateStatement:
		return t.traceUpdateConsumption(fromOwner, alias, joinRefs, wholeRow, fixUnsafe, mustKeepAll)
	case googlesql.ASTNodeKindAstDeleteStatement:
		return t.traceDeleteConsumption(fromOwner, alias, joinRefs, wholeRow, fixUnsafe, mustKeepAll)
	default:
		return starFate{kind: starFateReturnedAll, tempCreateNode: sqlir.InvalidNode}
	}
}

func sourceHasOpaquePostfixModifier(a *sqlir.FlatAST, sourceNodeID uint32) bool {
	return a.ChildByKind(sourceNodeID, googlesql.ASTNodeKindAstPivotClause) != sqlir.InvalidNode ||
		a.ChildByKind(sourceNodeID, googlesql.ASTNodeKindAstUnpivotClause) != sqlir.InvalidNode ||
		a.ChildByKind(sourceNodeID, googlesql.ASTNodeKindAstMatchRecognizeClause) != sqlir.InvalidNode
}

// collectJoinClauseRefs collects column references from ON and USING clauses of
// joinID. It returns true if a whole-row reference to alias is seen.
func collectJoinClauseRefs(a *sqlir.FlatAST, joinID uint32, alias string, out map[string]struct{}) bool {
	wholeRow := false
	if onID := a.ChildByKind(joinID, googlesql.ASTNodeKindAstOnClause); onID != sqlir.InvalidNode {
		wholeRow = collectColRefsInRange(a, onID, a.Nodes[onID].SubtreeEnd, alias, nil, out)
	}

	if usingID := a.ChildByKind(joinID, googlesql.ASTNodeKindAstUsingClause); usingID != sqlir.InvalidNode {
		a.ForEachChild(usingID, func(cid uint32) bool {
			if a.Kind(cid) == googlesql.ASTNodeKindAstIdentifier {
				if name := strings.ToLower(identValue(a, cid)); name != "" {
					out[name] = struct{}{}
				}
			}

			return true
		})
	}

	return wholeRow
}

type selectWildcardMatch uint8

const (
	wildcardNone selectWildcardMatch = iota
	wildcardPassThrough
	wildcardExcept
)

func classifySelectWildcardForSource(a *sqlir.FlatAST, selID uint32, alias string) selectWildcardMatch {
	listID := a.ChildByKind(selID, googlesql.ASTNodeKindAstSelectList)
	if listID == sqlir.InvalidNode {
		return wildcardNone
	}

	match := wildcardNone
	for c := a.Nodes[listID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		if a.Kind(c) != googlesql.ASTNodeKindAstSelectColumn {
			continue
		}

		switch classifyWildcardExprForSource(a, selectColExprNode(a, c), alias) {
		case wildcardPassThrough:
			return wildcardPassThrough
		case wildcardExcept:
			match = wildcardExcept
		default:
		}
	}

	return match
}

func classifyWildcardExprForSource(a *sqlir.FlatAST, exprID uint32, alias string) selectWildcardMatch {
	if exprID == sqlir.InvalidNode {
		return wildcardNone
	}

	k := a.Kind(exprID)
	switch k {
	case googlesql.ASTNodeKindAstStar:
		return wildcardPassThrough
	case googlesql.ASTNodeKindAstStarWithModifiers:
		if _, hasExcept := extractStarExceptNames(a, exprID, k); hasExcept {
			return wildcardExcept
		}

		return wildcardPassThrough
	case googlesql.ASTNodeKindAstDotStar, googlesql.ASTNodeKindAstDotStarWithModifiers:
		if alias == "" || !strings.EqualFold(extractStarQualifier(a, exprID, k), alias) {
			return wildcardNone
		}

		if k == googlesql.ASTNodeKindAstDotStarWithModifiers {
			if _, hasExcept := extractStarExceptNames(a, exprID, k); hasExcept {
				return wildcardExcept
			}
		}

		return wildcardPassThrough
	default:
		return wildcardNone
	}
}

func (t *starFateTracer) traceSelectConsumption(
	selID uint32,
	sourceNodeID uint32,
	alias string,
	priorRefs map[string]struct{},
	priorWholeRow bool,
	fixUnsafe bool,
	mustKeepAll bool,
	depth int,
) starFate {
	a := t.a
	if (a.Nodes[selID].Flags & sqlir.FlagDistinct) != 0 {
		mustKeepAll = true
	}

	switch classifySelectWildcardForSource(a, selID, alias) {
	case wildcardPassThrough:
		return mergeUsedColsIntoFate(t.traceQueryOutputFate(selID, fixUnsafe, mustKeepAll, depth+1), priorRefs)
	case wildcardExcept:
		if mustKeepAll {
			return t.traceQueryOutputFate(selID, true, true, depth+1)
		}

		// Downstream SELECT * EXCEPT(...) explicitly discards columns; narrowing
		// the upstream wildcard could break the EXCEPT column list.
		return starFate{kind: starFateDiscarded, fixUnsafe: true, tempCreateNode: sqlir.InvalidNode}
	default:
	}

	otherAliases := collectOtherFromAliases(a, selID, sourceNodeID, alias)
	usedCols := make(map[string]struct{}, len(priorRefs)+4)
	maps.Copy(usedCols, priorRefs)

	wholeRow := priorWholeRow || collectSelectRefsExcludingSource(a, selID, sourceNodeID, alias, otherAliases, usedCols)
	if collectEnclosingQueryOrderByRefs(a, selID, alias, otherAliases, usedCols) {
		wholeRow = true
	}

	if wholeRow || mustKeepAll {
		return t.traceQueryOutputFate(selID, fixUnsafe, true, depth+1)
	}

	return starFate{
		kind:             starFateDiscarded,
		usedCols:         usedCols,
		usedColsComplete: true,
		fixUnsafe:        fixUnsafe,
		tempCreateNode:   sqlir.InvalidNode,
	}
}

func collectEnclosingQueryOrderByRefs(
	a *sqlir.FlatAST,
	selID uint32,
	alias string,
	otherAliases map[string]struct{},
	usedCols map[string]struct{},
) bool {
	parent := a.Nodes[selID].Parent
	if parent == sqlir.InvalidNode || a.Kind(parent) != googlesql.ASTNodeKindAstQuery {
		return false
	}

	ord := a.ChildByKind(parent, googlesql.ASTNodeKindAstOrderBy)
	if ord == sqlir.InvalidNode {
		return false
	}

	return collectColRefsInRange(a, ord, a.Nodes[ord].SubtreeEnd, alias, otherAliases, usedCols)
}

func collectOtherFromAliases(a *sqlir.FlatAST, selID, sourceNodeID uint32, ownAlias string) map[string]struct{} {
	sources := selectFromSources(a, selID)
	if len(sources) <= 1 {
		return nil
	}

	others := make(map[string]struct{}, len(sources)-1)
	for _, s := range sources {
		if s.nodeID == sourceNodeID {
			continue
		}

		al := strings.ToLower(s.alias)
		if al != "" && al != ownAlias {
			others[al] = struct{}{}
		}
	}

	return others
}

// collectSelectRefsExcludingSource collects column references inside selID
// (excluding the subquery body of sourceNodeID itself) that may refer to
// sourceNodeID. Returns true if a whole-row reference to alias is seen.
func collectSelectRefsExcludingSource(
	a *sqlir.FlatAST,
	selID uint32,
	sourceNodeID uint32,
	alias string,
	otherAliases map[string]struct{},
	out map[string]struct{},
) bool {
	selEnd := a.Nodes[selID].SubtreeEnd
	srcStart := sourceNodeID
	srcEnd := a.Nodes[sourceNodeID].SubtreeEnd

	wholeRow := false
	for _, ref := range a.Scope().ColumnRefs(sqlir.InvalidNode) {
		if ref.Node <= selID || ref.Node >= selEnd || (ref.Node >= srcStart && ref.Node < srcEnd) {
			continue
		}

		if recordColRefForSource(ref.Parts, alias, otherAliases, out) {
			wholeRow = true
		}
	}

	return wholeRow
}

func collectColRefsInRange(
	a *sqlir.FlatAST,
	rangeStart, rangeEnd uint32,
	alias string,
	otherAliases map[string]struct{},
	out map[string]struct{},
) bool {
	wholeRow := false
	for _, ref := range a.Scope().ColumnRefs(sqlir.InvalidNode) {
		if ref.Node < rangeStart || ref.Node >= rangeEnd {
			continue
		}

		if recordColRefForSource(ref.Parts, alias, otherAliases, out) {
			wholeRow = true
		}
	}

	return wholeRow
}

// recordColRefForSource adds the referenced top-level column name from parts to
// out if parts may refer to the tracked source. It returns true when parts is a
// bare identifier matching alias (a potential whole-row STRUCT reference such as
// TO_JSON(u) or SELECT u).
func recordColRefForSource(
	parts []string,
	alias string,
	otherAliases map[string]struct{},
	out map[string]struct{},
) bool {
	if len(parts) == 0 {
		return false
	}

	first := strings.ToLower(parts[0])
	if first == "" {
		return false
	}

	if len(parts) == 1 {
		if alias != "" && first == alias {
			return true
		}

		out[first] = struct{}{}

		return false
	}

	if alias != "" && first == alias {
		if col := strings.ToLower(parts[1]); col != "" {
			out[col] = struct{}{}
		}

		return false
	}

	if _, isOther := otherAliases[first]; isOther {
		return false
	}

	out[first] = struct{}{}

	return false
}

type pipeWalkState struct {
	alias        string
	otherAliases map[string]struct{}
	stageRefs    map[string]struct{}
	fixUnsafe    bool
	mustKeepAll  bool
}

func (t *starFateTracer) tracePipeStagesAfter(
	containerID uint32,
	afterStageID uint32,
	alias string,
	fixUnsafe bool,
	mustKeepAll bool,
	priorRefs map[string]struct{},
	depth int,
) starFate {
	return t.tracePipeStagesFrom(containerID, t.a.Nodes[afterStageID].NextSibling, alias, fixUnsafe, mustKeepAll, priorRefs, depth)
}

func (t *starFateTracer) tracePipeStagesFrom(
	containerID uint32,
	firstStageID uint32,
	alias string,
	fixUnsafe bool,
	mustKeepAll bool,
	priorRefs map[string]struct{},
	depth int,
) starFate {
	if depth >= maxStarTraceDepth {
		return starFate{kind: starFateReturnedAll, tempCreateNode: sqlir.InvalidNode}
	}

	state := &pipeWalkState{
		alias:        alias,
		otherAliases: map[string]struct{}{},
		stageRefs:    make(map[string]struct{}, len(priorRefs)+4),
		fixUnsafe:    fixUnsafe,
		mustKeepAll:  mustKeepAll,
	}
	maps.Copy(state.stageRefs, priorRefs)

	for st := firstStageID; st != sqlir.InvalidNode; st = t.a.Nodes[st].NextSibling {
		if fate, done := t.stepPipeStage(containerID, st, state, depth); done {
			return fate
		}
	}

	fate := t.traceQueryOutputFate(containerID, state.fixUnsafe, state.mustKeepAll, depth+1)

	return mergeUsedColsIntoFate(fate, state.stageRefs)
}

func (t *starFateTracer) stepPipeStage(
	containerID uint32,
	st uint32,
	state *pipeWalkState,
	depth int,
) (starFate, bool) {
	a := t.a
	k := a.Kind(st)
	switch k {
	case googlesql.ASTNodeKindAstPipeWhere,
		googlesql.ASTNodeKindAstPipeOrderBy,
		googlesql.ASTNodeKindAstPipeLimitOffset,
		googlesql.ASTNodeKindAstPipeAssert,
		googlesql.ASTNodeKindAstPipeTablesample,
		googlesql.ASTNodeKindAstPipeExtend,
		googlesql.ASTNodeKindAstPipeWindow:
		t.stepPipePassThroughStage(st, k, state)

		return starFate{}, false

	case googlesql.ASTNodeKindAstPipeSet:
		t.stepPipeSetStage(st, state)

		return starFate{}, false

	case googlesql.ASTNodeKindAstPipeRename:
		recordPipeRenameSourceCols(a, st, state.stageRefs)

		return starFate{}, false

	case googlesql.ASTNodeKindAstPipeAs:
		state.alias = strings.ToLower(extractNodeAlias(a, st))
		clear(state.otherAliases)

		return starFate{}, false

	case googlesql.ASTNodeKindAstPipeDrop:
		if !state.mustKeepAll {
			return starFate{kind: starFateDiscarded, fixUnsafe: true, tempCreateNode: sqlir.InvalidNode}, true
		}

		return starFate{}, false

	case googlesql.ASTNodeKindAstPipeSelect:
		return t.stepPipeSelectStage(st, state)

	case googlesql.ASTNodeKindAstPipeAggregate:
		return t.stepPipeAggregateStage(st, state)

	case googlesql.ASTNodeKindAstPipeJoin:
		t.stepPipeJoinStage(st, state)

		return starFate{}, false

	default:
		return t.stepPipeControlOrSinkStage(containerID, st, k, state, depth)
	}
}

func (t *starFateTracer) stepPipePassThroughStage(st uint32, k googlesql.ASTNodeKind, state *pipeWalkState) {
	a := t.a
	if k == googlesql.ASTNodeKindAstPipeOrderBy && subtreeHasDirectIntLiteralItem(a, st) {
		state.fixUnsafe = true
	}

	if collectColRefsInRange(a, st, a.Nodes[st].SubtreeEnd, state.alias, state.otherAliases, state.stageRefs) {
		state.mustKeepAll = true
	}
}

func (t *starFateTracer) stepPipeSetStage(st uint32, state *pipeWalkState) {
	a := t.a
	if collectColRefsInRange(a, st, a.Nodes[st].SubtreeEnd, state.alias, state.otherAliases, state.stageRefs) {
		state.mustKeepAll = true
	}

	for ch := a.Nodes[st].FirstChild; ch != sqlir.InvalidNode; ch = a.Nodes[ch].NextSibling {
		if a.Kind(ch) != googlesql.ASTNodeKindAstPipeSetItem {
			continue
		}

		if id := a.Nodes[ch].FirstChild; id != sqlir.InvalidNode && a.Kind(id) == googlesql.ASTNodeKindAstIdentifier {
			if name := strings.ToLower(identValue(a, id)); name != "" {
				state.stageRefs[name] = struct{}{}
			}
		}
	}
}

func recordPipeRenameSourceCols(a *sqlir.FlatAST, st uint32, out map[string]struct{}) {
	for ch := a.Nodes[st].FirstChild; ch != sqlir.InvalidNode; ch = a.Nodes[ch].NextSibling {
		if a.Kind(ch) != googlesql.ASTNodeKindAstPipeRenameItem {
			continue
		}

		if oldID := a.Nodes[ch].FirstChild; oldID != sqlir.InvalidNode && a.Kind(oldID) == googlesql.ASTNodeKindAstIdentifier {
			if name := strings.ToLower(identValue(a, oldID)); name != "" {
				out[name] = struct{}{}
			}
		}
	}
}

func (t *starFateTracer) stepPipeSelectStage(st uint32, state *pipeWalkState) (starFate, bool) {
	a := t.a
	selID := a.ChildByKind(st, googlesql.ASTNodeKindAstSelect)
	if selID == sqlir.InvalidNode {
		return starFate{}, false
	}

	if (a.Nodes[selID].Flags & sqlir.FlagDistinct) != 0 {
		state.mustKeepAll = true
	}

	switch classifySelectWildcardForSource(a, selID, state.alias) {
	case wildcardPassThrough:
		if collectColRefsInRange(a, selID, a.Nodes[selID].SubtreeEnd, state.alias, state.otherAliases, state.stageRefs) {
			state.mustKeepAll = true
		}

		return starFate{}, false
	case wildcardExcept:
		if !state.mustKeepAll {
			return starFate{kind: starFateDiscarded, fixUnsafe: true, tempCreateNode: sqlir.InvalidNode}, true
		}

		return starFate{}, false
	default:
		wholeRow := collectColRefsInRange(a, selID, a.Nodes[selID].SubtreeEnd, state.alias, state.otherAliases, state.stageRefs)
		if !wholeRow && !state.mustKeepAll {
			return starFate{
				kind:             starFateDiscarded,
				usedCols:         state.stageRefs,
				usedColsComplete: true,
				fixUnsafe:        state.fixUnsafe,
				tempCreateNode:   sqlir.InvalidNode,
			}, true
		}

		state.mustKeepAll = true

		return starFate{}, false
	}
}

func (t *starFateTracer) stepPipeAggregateStage(st uint32, state *pipeWalkState) (starFate, bool) {
	a := t.a
	wholeRow := collectColRefsInRange(a, st, a.Nodes[st].SubtreeEnd, state.alias, state.otherAliases, state.stageRefs)
	if !wholeRow && !state.mustKeepAll {
		return starFate{
			kind:             starFateDiscarded,
			usedCols:         state.stageRefs,
			usedColsComplete: true,
			fixUnsafe:        state.fixUnsafe,
			tempCreateNode:   sqlir.InvalidNode,
		}, true
	}

	state.mustKeepAll = true

	return starFate{}, false
}

func (t *starFateTracer) stepPipeJoinStage(st uint32, state *pipeWalkState) {
	a := t.a
	joinID := a.ChildByKind(st, googlesql.ASTNodeKindAstJoin)
	if joinID == sqlir.InvalidNode {
		return
	}

	if collectJoinClauseRefs(a, joinID, state.alias, state.stageRefs) {
		state.mustKeepAll = true
	}

	for _, rhs := range collectFromSources(a, joinID) {
		if al := strings.ToLower(rhs.alias); al != "" && al != state.alias {
			state.otherAliases[al] = struct{}{}
		}
	}
}

func (t *starFateTracer) stepPipeControlOrSinkStage(
	containerID uint32,
	st uint32,
	k googlesql.ASTNodeKind,
	state *pipeWalkState,
	depth int,
) (starFate, bool) {
	a := t.a
	switch k {
	case googlesql.ASTNodeKindAstPipeSetOperation:
		state.mustKeepAll = state.mustKeepAll || pipeSetOpUsesAllColumns(a, st)
		state.fixUnsafe = true
	case googlesql.ASTNodeKindAstPipeCreateTable:
		if (a.Nodes[st].Flags & sqlir.FlagTemp) == 0 {
			return starFate{kind: starFatePersistedAll, fixUnsafe: state.fixUnsafe, tempCreateNode: sqlir.InvalidNode}, true
		}

		state.mustKeepAll = true
	case googlesql.ASTNodeKindAstPipeInsert, googlesql.ASTNodeKindAstPipeExportData:
		return starFate{kind: starFatePersistedAll, fixUnsafe: state.fixUnsafe, tempCreateNode: sqlir.InvalidNode}, true
	case googlesql.ASTNodeKindAstPipeFork:
		return t.tracePipeForkFate(st, state, depth+1), true
	case googlesql.ASTNodeKindAstPipeTee:
		branchFates := t.collectSubpipelineBranchFates(st, state, depth+1)
		mainFate := t.tracePipeStagesAfter(containerID, st, state.alias, state.fixUnsafe, state.mustKeepAll, state.stageRefs, depth+1)
		branchFates = append(branchFates, mainFate)

		return combineStarFates(branchFates, starFate{fixUnsafe: state.fixUnsafe, tempCreateNode: sqlir.InvalidNode}), true
	case googlesql.ASTNodeKindAstPipeIf:
		if branchFates := t.collectPipeIfBranchFates(st, containerID, state, depth+1); len(branchFates) > 0 {
			return combineStarFates(branchFates, starFate{fixUnsafe: state.fixUnsafe, tempCreateNode: sqlir.InvalidNode}), true
		}
	case googlesql.ASTNodeKindAstPipeDistinct,
		googlesql.ASTNodeKindAstPipeCall,
		googlesql.ASTNodeKindAstPipePivot,
		googlesql.ASTNodeKindAstPipeUnpivot,
		googlesql.ASTNodeKindAstPipeMatchRecognize,
		googlesql.ASTNodeKindAstPipeRecursiveUnion,
		googlesql.ASTNodeKindAstPipeDescribe,
		googlesql.ASTNodeKindAstPipeStaticDescribe:
		state.mustKeepAll = true
	default:
	}

	return starFate{}, false
}

func (t *starFateTracer) tracePipeForkFate(forkID uint32, state *pipeWalkState, depth int) starFate {
	branchFates := t.collectSubpipelineBranchFates(forkID, state, depth)
	if len(branchFates) == 0 {
		return starFate{kind: starFateReturnedAll, tempCreateNode: sqlir.InvalidNode}
	}

	return combineStarFates(branchFates, starFate{fixUnsafe: state.fixUnsafe, tempCreateNode: sqlir.InvalidNode})
}

func (t *starFateTracer) collectSubpipelineBranchFates(stageID uint32, state *pipeWalkState, depth int) []starFate {
	a := t.a
	var out []starFate
	for ch := a.Nodes[stageID].FirstChild; ch != sqlir.InvalidNode; ch = a.Nodes[ch].NextSibling {
		if a.Kind(ch) != googlesql.ASTNodeKindAstSubpipeline {
			continue
		}

		out = append(out, t.tracePipeStagesFrom(ch, a.Nodes[ch].FirstChild, state.alias, state.fixUnsafe, state.mustKeepAll, state.stageRefs, depth+1))
	}

	return out
}

func (t *starFateTracer) collectPipeIfBranchFates(pipeIfID, containerID uint32, state *pipeWalkState, depth int) []starFate {
	a := t.a
	var out []starFate
	hasElse := false

	for ch := a.Nodes[pipeIfID].FirstChild; ch != sqlir.InvalidNode; ch = a.Nodes[ch].NextSibling {
		switch a.Kind(ch) {
		case googlesql.ASTNodeKindAstPipeIfCase:
			if sub := a.ChildByKind(ch, googlesql.ASTNodeKindAstSubpipeline); sub != sqlir.InvalidNode {
				out = append(out, t.tracePipeStagesFrom(sub, a.Nodes[sub].FirstChild, state.alias, state.fixUnsafe, state.mustKeepAll, state.stageRefs, depth+1))
			}
		case googlesql.ASTNodeKindAstSubpipeline:
			hasElse = true
			out = append(out, t.tracePipeStagesFrom(ch, a.Nodes[ch].FirstChild, state.alias, state.fixUnsafe, state.mustKeepAll, state.stageRefs, depth+1))
		default:
		}
	}

	if !hasElse {
		out = append(out, t.tracePipeStagesAfter(containerID, pipeIfID, state.alias, state.fixUnsafe, state.mustKeepAll, state.stageRefs, depth+1))
	}

	return out
}

func (t *starFateTracer) traceUpdateConsumption(
	updateID uint32,
	alias string,
	priorRefs map[string]struct{},
	priorWholeRow bool,
	fixUnsafe bool,
	mustKeepAll bool,
) starFate {
	if priorWholeRow || mustKeepAll {
		return starFate{kind: starFatePersistedAll, fixUnsafe: fixUnsafe, tempCreateNode: sqlir.InvalidNode}
	}

	a := t.a
	usedCols := make(map[string]struct{}, len(priorRefs)+4)
	maps.Copy(usedCols, priorRefs)

	otherAliases := collectDMLTargetAlias(a, updateID, alias)
	fromID := a.ChildByKind(updateID, googlesql.ASTNodeKindAstFromClause)

	if collectDMLRefsExcludingSubtree(a, updateID, fromID, alias, otherAliases, usedCols) {
		return starFate{kind: starFatePersistedAll, fixUnsafe: fixUnsafe, tempCreateNode: sqlir.InvalidNode}
	}

	return starFate{
		kind:             starFateDiscarded,
		usedCols:         usedCols,
		usedColsComplete: true,
		fixUnsafe:        fixUnsafe,
		tempCreateNode:   sqlir.InvalidNode,
	}
}

func (t *starFateTracer) traceDeleteConsumption(
	deleteID uint32,
	alias string,
	priorRefs map[string]struct{},
	priorWholeRow bool,
	fixUnsafe bool,
	mustKeepAll bool,
) starFate {
	if priorWholeRow || mustKeepAll {
		return starFate{kind: starFateReturnedAll, tempCreateNode: sqlir.InvalidNode}
	}

	usedCols := make(map[string]struct{}, len(priorRefs)+4)
	maps.Copy(usedCols, priorRefs)

	if whereID := t.a.ChildByKind(deleteID, googlesql.ASTNodeKindAstWhereClause); whereID != sqlir.InvalidNode {
		if collectColRefsInRange(t.a, whereID, t.a.Nodes[whereID].SubtreeEnd, alias, nil, usedCols) {
			return starFate{kind: starFateReturnedAll, tempCreateNode: sqlir.InvalidNode}
		}
	}

	return starFate{
		kind:             starFateDiscarded,
		usedCols:         usedCols,
		usedColsComplete: true,
		fixUnsafe:        fixUnsafe,
		tempCreateNode:   sqlir.InvalidNode,
	}
}

func (t *starFateTracer) traceMergeSourceFate(
	mergeID uint32,
	sourceNodeID uint32,
	alias string,
	fixUnsafe bool,
	mustKeepAll bool,
) starFate {
	a := t.a
	if mustKeepAll || mergeHasInsertRow(a, mergeID) {
		return starFate{kind: starFatePersistedAll, fixUnsafe: fixUnsafe, tempCreateNode: sqlir.InvalidNode}
	}

	usedCols := make(map[string]struct{}, 4)
	otherAliases := collectDMLTargetAlias(a, mergeID, alias)

	if collectDMLRefsExcludingSubtree(a, mergeID, sourceNodeID, alias, otherAliases, usedCols) {
		return starFate{kind: starFatePersistedAll, fixUnsafe: fixUnsafe, tempCreateNode: sqlir.InvalidNode}
	}

	return starFate{
		kind:             starFateDiscarded,
		usedCols:         usedCols,
		usedColsComplete: true,
		fixUnsafe:        fixUnsafe,
		tempCreateNode:   sqlir.InvalidNode,
	}
}

func collectDMLRefsExcludingSubtree(
	a *sqlir.FlatAST,
	dmlID uint32,
	excludeID uint32,
	alias string,
	otherAliases map[string]struct{},
	usedCols map[string]struct{},
) bool {
	dmlEnd := a.Nodes[dmlID].SubtreeEnd
	exStart, exEnd := uint32(0), uint32(0)
	if excludeID != sqlir.InvalidNode {
		exStart, exEnd = excludeID, a.Nodes[excludeID].SubtreeEnd
	}

	wholeRow := false
	for _, ref := range a.Scope().ColumnRefs(sqlir.InvalidNode) {
		if ref.Node <= dmlID || ref.Node >= dmlEnd {
			continue
		}

		if exEnd > exStart && ref.Node >= exStart && ref.Node < exEnd {
			continue
		}

		if recordColRefForSource(ref.Parts, alias, otherAliases, usedCols) {
			wholeRow = true
		}
	}

	return wholeRow
}

func mergeHasInsertRow(a *sqlir.FlatAST, mergeID uint32) bool {
	end := a.Nodes[mergeID].SubtreeEnd
	for i := mergeID + 1; i < end; i++ {
		if a.Kind(i) == googlesql.ASTNodeKindAstMergeAction &&
			strings.EqualFold(a.Payload(i), "INSERT") &&
			a.ChildByKind(i, googlesql.ASTNodeKindAstInsertValuesRow) == sqlir.InvalidNode {
			return true
		}
	}

	return false
}

func collectDMLTargetAlias(a *sqlir.FlatAST, dmlID uint32, ownAlias string) map[string]struct{} {
	others := make(map[string]struct{}, 1)
	if alias := strings.ToLower(extractNodeAlias(a, dmlID)); alias != "" && alias != ownAlias {
		others[alias] = struct{}{}
	}

	if pathID := a.ChildByKind(dmlID, googlesql.ASTNodeKindAstPathExpression); pathID != sqlir.InvalidNode {
		parts := normalizeTablePathParts(a.PathParts(pathID))
		if tail := strings.ToLower(pathTail(parts)); tail != "" && tail != ownAlias {
			others[tail] = struct{}{}
		}
	}

	return others
}

func mergeUsedColsIntoFate(fate starFate, extra map[string]struct{}) starFate {
	if fate.kind != starFateDiscarded || len(extra) == 0 {
		return fate
	}

	fate.usedCols = unionStringSets(fate.usedCols, extra)

	return fate
}

func refineBQP004WithResolved(
	a *sqlir.FlatAST,
	resolved []*sqlir.FlatResolved,
	cand starCandidate,
	sources []fromSourceInfo,
	opts bqp004Options,
	fate starFate,
) (suppressed bool, fixes []FixSpec) {
	matchedScans := matchResolvedScansForCandidate(a, resolved, sources)
	if len(matchedScans) == 0 {
		if hasResolvedSelectWithoutTableScans(a, resolved, cand.selectID) && opts.allowCTEs {
			return true, nil
		}

		return false, nil
	}

	persistentScans := filterPersistentResolvedScans(matchedScans, opts)
	if len(persistentScans) == 0 {
		return true, nil
	}

	if fate.kind == starFatePersistedAll {
		if fx, ok := buildStarExpansionFix(a, cand, persistentScans); ok {
			return false, []FixSpec{fx}
		}

		return false, nil
	}

	if !fate.usedColsComplete {
		return false, nil
	}

	anyDiscarded, usedByScan := evaluateDiscardedColumnsResolved(a, resolved, cand, persistentScans, fate)
	if !anyDiscarded {
		return true, nil
	}

	if !fate.fixUnsafe && len(persistentScans) == 1 {
		if fx, ok := buildUsedStarExpansionFix(a, cand, persistentScans, usedByScan[persistentScans[0].ScanID]); ok {
			return false, []FixSpec{fx}
		}
	}

	return false, nil
}

func filterPersistentResolvedScans(matched []sqlir.TableScanInfo, opts bqp004Options) []sqlir.TableScanInfo {
	var out []sqlir.TableScanInfo
	for _, sc := range matched {
		if sc.IsTemp && opts.allowTempTables {
			continue
		}

		if sc.Meta != nil && (sc.Meta.Type == catalog.TableTypeExternal || sc.Meta.ExternalDataConfig != nil) {
			// BQP005 owns external tables when resolved.
			continue
		}

		if isTableExemptByConfig([]string{sc.TableRef.Project, sc.TableRef.Dataset, sc.TableRef.Table}, opts.exemptTables) {
			continue
		}

		out = append(out, sc)
	}

	return out
}

// evaluateDiscardedColumnsResolved checks each persistent scan against the
// union of AST-tracked downstream column names and resolved downstream column
// references. Returns false if every persistent scan uses all of its non-excluded
// schema columns (meaning zero columns are actually discarded).
func evaluateDiscardedColumnsResolved(
	a *sqlir.FlatAST,
	resolved []*sqlir.FlatResolved,
	cand starCandidate,
	scans []sqlir.TableScanInfo,
	fate starFate,
) (anyDiscarded bool, usedByScan map[uint32]map[string]struct{}) {
	usedByScan = make(map[uint32]map[string]struct{}, len(scans))
	for _, sc := range scans {
		if sc.ReadAsRowType {
			continue
		}

		if sc.Meta == nil || len(sc.Meta.Schema) == 0 {
			anyDiscarded = true

			continue
		}

		used := make(map[string]struct{}, len(fate.usedCols)+4)
		maps.Copy(used, fate.usedCols)
		if !fate.fromTempTable {
			collectResolvedDownstreamColsForScan(a, resolved, cand, sc, used)
		}

		usedByScan[sc.ScanID] = used
		if scanHasDiscardedSchemaCol(sc.Meta.Schema, cand, used) {
			anyDiscarded = true
		}
	}

	return anyDiscarded, usedByScan
}

func scanHasDiscardedSchemaCol(schema []catalog.ColumnMeta, cand starCandidate, used map[string]struct{}) bool {
	for _, col := range schema {
		lower := strings.ToLower(col.Name)
		if cand.hasExcept {
			if _, excluded := cand.exceptNames[lower]; excluded {
				continue
			}
		}

		if _, ok := used[lower]; !ok {
			return true
		}
	}

	return false
}

// collectResolvedDownstreamColsForScan adds lowercased table column names of sc
// that are referenced downstream of cand.selectID in the resolved IR.
func collectResolvedDownstreamColsForScan(
	a *sqlir.FlatAST,
	resolved []*sqlir.FlatResolved,
	cand starCandidate,
	sc sqlir.TableScanInfo,
	out map[string]struct{},
) {
	selNode := a.Nodes[cand.selectID]
	isPipeSel, pipeSelectStart := enclosingPipeSelectStart(a, selNode)

	for _, fr := range resolved {
		if fr == nil || int(sc.NodeIdx) >= len(fr.Exprs) {
			continue
		}

		directIDs, starColOf := buildDirectStarColMaps(sc)
		if len(starColOf) == 0 {
			continue
		}

		propagateResolvedStarCols(fr, starColOf)
		recordResolvedDownstreamRefs(fr, directIDs, starColOf, selNode, isPipeSel, pipeSelectStart, out)
	}
}

func enclosingPipeSelectStart(a *sqlir.FlatAST, selNode sqlir.FlatASTNode) (bool, uint32) {
	p := selNode.Parent
	if p != sqlir.InvalidNode && a.Kind(p) == googlesql.ASTNodeKindAstPipeSelect {
		return true, a.Nodes[p].Start
	}

	return false, 0
}

func buildDirectStarColMaps(sc sqlir.TableScanInfo) (directIDs, starColOf map[int32]string) {
	directIDs = make(map[int32]string, len(sc.ColumnIDs))
	starColOf = make(map[int32]string, len(sc.ColumnIDs)*2)
	for i, colID := range sc.ColumnIDs {
		if colID == 0 || i >= len(sc.TableColNames) || (i < len(sc.IsPseudo) && sc.IsPseudo[i]) {
			continue
		}

		if lower := strings.ToLower(sc.TableColNames[i]); lower != "" {
			directIDs[colID] = lower
			starColOf[colID] = lower
		}
	}

	return directIDs, starColOf
}

func recordResolvedDownstreamRefs(
	fr *sqlir.FlatResolved,
	directIDs map[int32]string,
	starColOf map[int32]string,
	selNode sqlir.FlatASTNode,
	isPipeSel bool,
	pipeSelectStart uint32,
	out map[string]struct{},
) {
	for _, oc := range fr.OutputColumns {
		if name, ok := starColOf[oc.ColID]; ok {
			out[name] = struct{}{}
		}
	}

	for _, ref := range fr.ColRefs {
		name, ok := starColOf[ref.ColumnID]
		if !ok {
			continue
		}

		if _, isDirect := directIDs[ref.ColumnID]; isDirect && !resolvedRefIsDownstreamOfSelect(ref, selNode, isPipeSel, pipeSelectStart) {
			continue
		}

		out[name] = struct{}{}
	}
}

func resolvedRefIsDownstreamOfSelect(
	ref sqlir.ResolvedColRefInfo,
	selNode sqlir.FlatASTNode,
	isPipeSel bool,
	pipeSelectStart uint32,
) bool {
	if ref.Start == 0 && ref.End == 0 {
		return false
	}

	if ref.Start >= selNode.Start && ref.End <= selNode.End {
		return false
	}

	return !isPipeSel || ref.End > pipeSelectStart
}

func propagateResolvedStarCols(fr *sqlir.FlatResolved, starColOf map[int32]string) {
	byName := make(map[string]int, len(fr.WithEntries))
	for i := range fr.WithEntries {
		byName[fr.WithEntries[i].LowerName] = i
	}

	recOutByNode := make(map[uint32][]int32, len(fr.RecursiveScans))
	for _, rs := range fr.RecursiveScans {
		recOutByNode[rs.NodeIdx] = rs.OutputColIDs
	}

	for range maxStarTraceDepth {
		changed := propagateWithRefStarCols(fr, byName, starColOf)
		changed = propagateSetOpStarCols(fr, starColOf) || changed
		changed = propagateRecursiveStarCols(fr, recOutByNode, starColOf) || changed
		if !changed {
			break
		}
	}
}

func linkStarColSlice(srcCols, dstCols []int32, starColOf map[int32]string) bool {
	changed := false
	n := min(len(srcCols), len(dstCols))
	for k := range n {
		if name, found := starColOf[srcCols[k]]; found {
			if _, exists := starColOf[dstCols[k]]; !exists {
				starColOf[dstCols[k]] = name
				changed = true
			}
		}
	}

	return changed
}

func propagateWithRefStarCols(fr *sqlir.FlatResolved, byName map[string]int, starColOf map[int32]string) bool {
	changed := false
	for _, wr := range fr.WithRefs {
		if idx, ok := byName[wr.LowerName]; ok {
			changed = linkStarColSlice(fr.WithEntries[idx].OutputColIDs, wr.ColIDs, starColOf) || changed
		}
	}

	return changed
}

func propagateSetOpStarCols(fr *sqlir.FlatResolved, starColOf map[int32]string) bool {
	changed := false
	for _, so := range fr.SetOps {
		for _, branch := range so.InputColIDLists {
			changed = linkStarColSlice(branch, so.OutputColIDs, starColOf) || changed
		}
	}

	return changed
}

func propagateRecursiveStarCols(fr *sqlir.FlatResolved, recOutByNode map[uint32][]int32, starColOf map[int32]string) bool {
	changed := false
	for _, rs := range fr.RecursiveScans {
		changed = linkStarColSlice(rs.NonRecursiveColIDs, rs.OutputColIDs, starColOf) || changed
	}

	for _, rr := range fr.RecursiveRefs {
		changed = linkStarColSlice(recOutByNode[rr.RecursiveScanNode], rr.ColIDs, starColOf) || changed
	}

	return changed
}

func buildUsedStarExpansionFix(
	a *sqlir.FlatAST,
	cand starCandidate,
	scans []sqlir.TableScanInfo,
	usedCols map[string]struct{},
) (FixSpec, bool) {
	if len(usedCols) == 0 || !canExpandSingleTableStar(cand, scans) {
		return FixSpec{}, false
	}

	replaceByCol := buildStarReplaceMap(cand.replaceItems)
	cols := make([]string, 0, len(usedCols))
	for _, col := range scans[0].Meta.Schema {
		lower := strings.ToLower(col.Name)
		if cand.hasExcept {
			if _, excluded := cand.exceptNames[lower]; excluded {
				continue
			}
		}

		if _, ok := usedCols[lower]; !ok {
			continue
		}

		cols = append(cols, formatExpandedStarCol(cand.qualifier, col.Name, replaceByCol[lower]))
	}

	if len(cols) == 0 {
		return FixSpec{}, false
	}

	sp := nodeSpan(a, cand.starNodeID)

	return FixSpec{
		Description:   "Expand SELECT * to used columns",
		Applicability: ApplicabilityDisplayOnly,
		Edits: []EditSpec{
			{
				Start:   sp.Start,
				End:     sp.End,
				NewText: strings.Join(cols, ", "),
			},
		},
	}, true
}

func buildStarReplaceMap(items []starReplaceItem) map[string]string {
	if len(items) == 0 {
		return nil
	}

	out := make(map[string]string, len(items))
	for _, item := range items {
		out[item.aliasLower] = item.rawText
	}

	return out
}

func formatExpandedStarCol(qualifier, colName, replaceText string) string {
	if replaceText != "" {
		return replaceText
	}

	if qualifier != "" {
		return qualifier + "." + colName
	}

	return colName
}
