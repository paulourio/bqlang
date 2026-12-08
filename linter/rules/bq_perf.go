package rules

import (
	"fmt"
	"strings"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/sqlir"
	"github.com/paulourio/bqlang/internal/syntax"
)

func bqPerfRuleBindings() []RuleBinding {
	return []RuleBinding{
		{
			Code:      bqconfig.RuleCodeBQP001,
			CheckStmt: checkBQP001,
		},
		{
			Code:      bqconfig.RuleCodeBQP002,
			CheckStmt: checkBQP002,
		},
		{
			Code:      bqconfig.RuleCodeBQP003,
			CheckStmt: checkBQP003,
		},
		{
			Code:           "BQP004",
			RequiredTokens: syntax.MaskHasStar,
			CheckStmt:      checkBQP004,
		},
		{
			Code:           "BQP005",
			RequiredTokens: syntax.MaskHasStar,
			CheckStmt:      checkBQP005,
		},
		{
			Code:      "BQP006",
			CheckStmt: checkBQP006,
		},
		{
			// Every JOBS* view lives under INFORMATION_SCHEMA.
			Code:           "BQP007",
			RequiredTokens: syntax.MaskHasInfoSchema,
			ASTKinds:       []googlesql.ASTNodeKind{googlesql.ASTNodeKindAstTablePathExpression},
			CheckASTNode: func(ctx *ASTContext, nodeIdx uint32) {
				checkBQP007Node(ctx, nodeIdx)
			},
		},
		{
			Code:     "BQP014",
			ASTKinds: []googlesql.ASTNodeKind{googlesql.ASTNodeKindAstOrderBy},
			CheckASTNode: func(ctx *ASTContext, nodeIdx uint32) {
				checkBQP014Node(ctx, nodeIdx)
			},
		},
		{
			Code: "BQP015",
			ASTKinds: []googlesql.ASTNodeKind{
				googlesql.ASTNodeKindAstInsertStatement,
				googlesql.ASTNodeKindAstUpdateStatement,
				googlesql.ASTNodeKindAstDeleteStatement,
				googlesql.ASTNodeKindAstMergeStatement,
				googlesql.ASTNodeKindAstPipeInsert,
			},
			CheckASTNode: func(ctx *ASTContext, nodeIdx uint32) {
				checkBQP015Node(ctx, nodeIdx)
			},
		},
		{
			// A wildcard table name is backtick-quoted.
			Code:           "BQP021",
			RequiredTokens: syntax.MaskHasWildcardTable,
			ASTKinds:       []googlesql.ASTNodeKind{googlesql.ASTNodeKindAstTablePathExpression},
			CheckASTNode: func(ctx *ASTContext, nodeIdx uint32) {
				checkBQP021Node(ctx, nodeIdx)
			},
		},
	}
}

func checkBQP001(ctx *StmtContext) {
	if ctx == nil || len(ctx.Resolved) == 0 {
		return
	}

	for _, fr := range ctx.Resolved {
		scans, states := ctx.ScanTargets(fr)
		for _, sc := range scans {
			if f, ok := evaluateBQP001Scan(sc, states[sc.ScanID]); ok {
				ctx.Report(f)
			}
		}
	}
}

func checkBQP002(ctx *StmtContext) {
	if ctx == nil || len(ctx.Resolved) == 0 {
		return
	}

	for _, fr := range ctx.Resolved {
		scans, states := ctx.ScanTargets(fr)
		for _, sc := range scans {
			if isUnconditionalTruncateTargetScan(fr, sc) {
				continue
			}

			if f, ok := evaluateBQP002Scan(sc, states[sc.ScanID]); ok {
				ctx.Report(f)
			}
		}
	}
}

func checkBQP003(ctx *StmtContext) {
	if ctx == nil || len(ctx.Resolved) == 0 {
		return
	}

	for _, fr := range ctx.Resolved {
		scans, states := ctx.ScanTargets(fr)
		for _, sc := range scans {
			if isUnconditionalTruncateTargetScan(fr, sc) {
				continue
			}

			if f, ok := evaluateBQP003Scan(sc, states[sc.ScanID]); ok {
				ctx.Report(f)
			}
		}
	}
}

// EvalBQPerf evaluates BQP001, BQP002, and BQP003 over fr with a single
// sqlir.AnalyzeScanTargets call.
func EvalBQPerf(fr *sqlir.FlatResolved, enableBQP001, enableBQP002, enableBQP003 bool) []Finding {
	if fr == nil || len(fr.TableScans) == 0 || (!enableBQP001 && !enableBQP002 && !enableBQP003) {
		return nil
	}

	scans, states := sqlir.AnalyzeScanTargets(fr)
	if len(scans) == 0 {
		return nil
	}

	var out []Finding
	for _, sc := range scans {
		out = append(out, evalBQPerfScan(fr, sc, states[sc.ScanID], enableBQP001, enableBQP002, enableBQP003)...)
	}

	return out
}

func evalBQPerfScan(
	fr *sqlir.FlatResolved,
	sc sqlir.TableScanInfo,
	st *sqlir.ScanFilterState,
	enableBQP001, enableBQP002, enableBQP003 bool,
) []Finding {
	var out []Finding
	skipTruncate := isUnconditionalTruncateTargetScan(fr, sc)
	if enableBQP001 {
		if f, ok := evaluateBQP001Scan(sc, st); ok {
			out = append(out, f)
		}
	}

	if enableBQP002 && !skipTruncate {
		if f, ok := evaluateBQP002Scan(sc, st); ok {
			out = append(out, f)
		}
	}

	if enableBQP003 && !skipTruncate {
		if f, ok := evaluateBQP003Scan(sc, st); ok {
			out = append(out, f)
		}
	}

	return out
}

func isUnconditionalTruncateTargetScan(fr *sqlir.FlatResolved, sc sqlir.TableScanInfo) bool {
	if fr == nil || sc.NodeIdx == sqlir.InvalidNode || int(sc.NodeIdx) >= len(fr.Exprs) {
		return false
	}

	expr := fr.Exprs[sc.NodeIdx]
	if sqlir.FlatResolvedNodeRole(expr.Role) != sqlir.ResolvedRoleTargetScan {
		return false
	}

	parentIdx := expr.Parent
	if parentIdx == sqlir.InvalidNode || int(parentIdx) >= len(fr.Exprs) {
		return false
	}

	if fr.ExprKind(parentIdx) != googlesql.ResolvedNodeKindResolvedTruncateStmt {
		return false
	}

	hasWhere := false
	fr.ForEachExprChild(parentIdx, func(cid uint32) bool {
		if int(cid) < len(fr.Exprs) && sqlir.FlatResolvedNodeRole(fr.Exprs[cid].Role) == sqlir.ResolvedRoleWhereExpr {
			hasWhere = true

			return false
		}

		return true
	})

	return !hasWhere
}

func evaluateBQP001Scan(sc sqlir.TableScanInfo, st *sqlir.ScanFilterState) (Finding, bool) {
	if sc.Meta == nil || !sc.PartitionRequired || (st != nil && st.PartSargable) {
		return Finding{}, false
	}

	tblName := sc.Meta.Ref.FullName()
	field := sc.PartitionField
	msg := fmt.Sprintf("table %s requires a filter on partition column %s", tblName, field)
	switch {
	case st != nil && st.PartInArrayJoinOn:
		msg = fmt.Sprintf(
			"table %s requires a prunable filter on partition column %s; predicates in JOIN UNNEST(...) ON do not prune partitions, so move the filter to WHERE or use IN UNNEST(...)",
			tblName,
			field,
		)
	case st != nil && st.PartReferenced:
		msg = fmt.Sprintf(
			"table %s requires a prunable filter on partition column %s; avoid non-prunable expressions, same-table column comparisons, or unpruned OR branches",
			tblName,
			field,
		)
	}

	return Finding{
		Code:    bqconfig.RuleCodeBQP001,
		Span:    sc.LocalSpan(),
		Message: msg,
	}, true
}

func evaluateBQP002Scan(sc sqlir.TableScanInfo, st *sqlir.ScanFilterState) (Finding, bool) {
	if sc.Meta == nil || sc.PartitionRequired || !sc.PartitionOptional || (st != nil && st.PartSargable) {
		return Finding{}, false
	}

	tblName := sc.Meta.Ref.FullName()
	field := sc.PartitionField
	msg := fmt.Sprintf(
		"table %s is partitioned by %s; filter or join on %s to prune partitions",
		tblName,
		field,
		field,
	)
	switch {
	case st != nil && st.PartInArrayJoinOn:
		msg = fmt.Sprintf(
			"filter on partition column %s of table %s in JOIN UNNEST(...) ON cannot prune partitions; move the filter to WHERE or use IN UNNEST(...)",
			field,
			tblName,
		)
	case st != nil && st.PartReferenced:
		msg = fmt.Sprintf(
			"filter on partition column %s of table %s cannot prune partitions; avoid non-prunable expressions, same-table column comparisons, or unpruned OR branches",
			field,
			tblName,
		)
	}

	return Finding{
		Code:    bqconfig.RuleCodeBQP002,
		Span:    sc.LocalSpan(),
		Message: msg,
	}, true
}

func evaluateBQP003Scan(sc sqlir.TableScanInfo, st *sqlir.ScanFilterState) (Finding, bool) {
	if sc.Meta == nil || !sc.HasClustering || sc.Meta.Clustering == nil || len(sc.Meta.Clustering.Fields) == 0 {
		return Finding{}, false
	}

	if st != nil && st.ClusterSargable[1] {
		return Finding{}, false
	}

	fields := sc.Meta.Clustering.Fields
	tblName := sc.Meta.Ref.FullName()
	lead := fields[0]
	spec := formatClusterFieldsSpec(fields)
	localSpan := sc.LocalSpan()

	if st != nil && st.ClusterRef[1] {
		return Finding{
			Code: bqconfig.RuleCodeBQP003,
			Span: localSpan,
			Message: fmt.Sprintf(
				"filter on leading cluster column %s of table %s cannot prune storage blocks; avoid wrapping %s in functions, casts, or unpruned OR branches",
				lead,
				tblName,
				lead,
			),
		}, true
	}

	if secRank := lowestReferencedSecondaryCluster(st, len(fields)); secRank > 1 {
		secCol := fields[secRank-1]

		return Finding{
			Code: bqconfig.RuleCodeBQP003,
			Span: localSpan,
			Message: fmt.Sprintf(
				"table %s is clustered by %s; filtering or joining on %s without leading cluster column %s reduces block pruning",
				tblName,
				spec,
				secCol,
				lead,
			),
		}, true
	}

	return Finding{
		Code: bqconfig.RuleCodeBQP003,
		Span: localSpan,
		Message: fmt.Sprintf(
			"table %s is clustered by %s; filter or join on %s to prune storage blocks",
			tblName,
			spec,
			lead,
		),
	}, true
}

func lowestReferencedSecondaryCluster(st *sqlir.ScanFilterState, count int) int {
	if st == nil {
		return 0
	}

	for rank := 2; rank <= count; rank++ {
		if st.ClusterSargable[rank] || st.ClusterRef[rank] {
			return rank
		}
	}

	return 0
}

func formatClusterFieldsSpec(fields []string) string {
	if len(fields) == 1 {
		return fields[0]
	}

	return "(" + strings.Join(fields, ", ") + ")"
}

// --- BQP004 & BQP005: SELECT * on persistent / external tables ---

type bqp004Options struct {
	allowCTEs             bool
	allowTempTables       bool
	allowSelectStarExcept bool
	exemptTables          map[string]struct{}
}

func loadBQP004Options(opts bqconfig.RuleOptions) bqp004Options {
	cfg := bqp004Options{
		allowCTEs:             true,
		allowTempTables:       true,
		allowSelectStarExcept: true,
	}

	if opts == nil {
		return cfg
	}

	if v, ok := opts.Bool("allow_ctes"); ok {
		cfg.allowCTEs = v
	}

	if v, ok := opts.Bool("allow_temp_tables"); ok {
		cfg.allowTempTables = v
	}

	if v, ok := opts.Bool("allow_select_star_except"); ok {
		cfg.allowSelectStarExcept = v
	}

	if tables, ok := opts.Strings("exempt_tables"); ok && len(tables) > 0 {
		cfg.exemptTables = make(map[string]struct{}, len(tables))
		for _, t := range tables {
			norm := strings.ToLower(strings.Trim(strings.TrimSpace(t), "`"))
			if norm != "" {
				cfg.exemptTables[norm] = struct{}{}
			}
		}
	}

	return cfg
}

func isTableExemptByConfig(parts []string, exempt map[string]struct{}) bool {
	if len(exempt) == 0 || len(parts) == 0 {
		return false
	}

	rawFull := strings.ToLower(strings.Join(parts, "."))
	if _, ok := exempt[rawFull]; ok {
		return true
	}

	norm := splitQualifiedParts(parts)
	if len(norm) == 0 {
		return false
	}

	full := strings.ToLower(strings.Join(norm, "."))
	if _, ok := exempt[full]; ok {
		return true
	}

	if len(norm) >= 2 {
		dsTbl := strings.ToLower(strings.Join(norm[len(norm)-2:], "."))
		if _, ok := exempt[dsTbl]; ok {
			return true
		}
	}

	_, ok := exempt[strings.ToLower(norm[len(norm)-1])]

	return ok
}

type starCandidate struct {
	starNodeID  uint32
	selectID    uint32
	qualifier   string
	exceptNames map[string]struct{}
	hasExcept   bool
	sources     []fromSourceInfo
}

func collectStarCandidates(a *sqlir.FlatAST) []starCandidate {
	if a == nil {
		return nil
	}

	if !a.HasKind(googlesql.ASTNodeKindAstStar) &&
		!a.HasKind(googlesql.ASTNodeKindAstStarWithModifiers) &&
		!a.HasKind(googlesql.ASTNodeKindAstDotStar) &&
		!a.HasKind(googlesql.ASTNodeKindAstDotStarWithModifiers) {
		return nil
	}

	var out []starCandidate
	for i := range a.Nodes {
		if cand, ok := buildStarCandidate(a, uint32(i)); ok {
			out = append(out, cand)
		}
	}

	return out
}

func buildStarCandidate(a *sqlir.FlatAST, id uint32) (starCandidate, bool) {
	kind := a.Kind(id)
	switch kind {
	case googlesql.ASTNodeKindAstStar,
		googlesql.ASTNodeKindAstStarWithModifiers,
		googlesql.ASTNodeKindAstDotStar,
		googlesql.ASTNodeKindAstDotStarWithModifiers:
	default:
		return starCandidate{}, false
	}

	selID, listID, ok := starEnclosingSelect(a, id)
	if !ok {
		return starCandidate{}, false
	}

	if hasAncestorKind(a, selID, googlesql.ASTNodeKindAstGqlReturn, googlesql.ASTNodeKindAstGraphTableQuery) ||
		isExistsSubquerySelect(a, selID) ||
		isPipeExtendSelectStar(a, selID, listID) {
		return starCandidate{}, false
	}

	sources := selectFromSources(a, selID)
	if len(sources) == 0 {
		return starCandidate{}, false
	}

	qual := extractStarQualifier(a, id, kind)
	exceptNames, hasExcept := extractStarExceptNames(a, id, kind)

	return starCandidate{
		starNodeID:  id,
		selectID:    selID,
		qualifier:   qual,
		exceptNames: exceptNames,
		hasExcept:   hasExcept,
		sources:     sources,
	}, true
}

func starEnclosingSelect(a *sqlir.FlatAST, starID uint32) (selID, listID uint32, ok bool) {
	colID := a.Nodes[starID].Parent
	if colID == sqlir.InvalidNode || a.Kind(colID) != googlesql.ASTNodeKindAstSelectColumn {
		return 0, 0, false
	}

	listID = a.Nodes[colID].Parent
	if listID == sqlir.InvalidNode || a.Kind(listID) != googlesql.ASTNodeKindAstSelectList {
		return 0, 0, false
	}

	selID = a.Nodes[listID].Parent
	if selID == sqlir.InvalidNode || a.Kind(selID) != googlesql.ASTNodeKindAstSelect {
		return 0, 0, false
	}

	return selID, listID, true
}

func isPipeExtendSelectStar(a *sqlir.FlatAST, selID, listID uint32) bool {
	selParent := a.Nodes[selID].Parent

	return selParent != sqlir.InvalidNode &&
		a.Kind(selParent) == googlesql.ASTNodeKindAstPipeSelect &&
		countDirectChildKind(a, listID, googlesql.ASTNodeKindAstSelectColumn) > 1
}

func isExistsSubquerySelect(a *sqlir.FlatAST, selID uint32) bool {
	qID := a.Nodes[selID].Parent
	if qID == sqlir.InvalidNode || a.Kind(qID) != googlesql.ASTNodeKindAstQuery {
		return false
	}

	subqID := a.Nodes[qID].Parent
	if subqID == sqlir.InvalidNode || a.Kind(subqID) != googlesql.ASTNodeKindAstExpressionSubquery {
		return false
	}

	return strings.Contains(a.Payload(subqID), "EXISTS")
}

func countDirectChildKind(a *sqlir.FlatAST, parentID uint32, kind googlesql.ASTNodeKind) int {
	n := 0
	for c := a.Nodes[parentID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		if a.Kind(c) == kind {
			n++
		}
	}

	return n
}

func extractStarQualifier(a *sqlir.FlatAST, starID uint32, kind googlesql.ASTNodeKind) string {
	if kind != googlesql.ASTNodeKindAstDotStar && kind != googlesql.ASTNodeKindAstDotStarWithModifiers {
		return ""
	}

	first := a.Nodes[starID].FirstChild
	if first == sqlir.InvalidNode {
		return ""
	}

	switch a.Kind(first) {
	case googlesql.ASTNodeKindAstIdentifier:
		return identValue(a, first)
	case googlesql.ASTNodeKindAstPathExpression:
		return pathTail(a.PathParts(first))
	default:
		return ""
	}
}

func extractStarExceptNames(a *sqlir.FlatAST, starID uint32, kind googlesql.ASTNodeKind) (map[string]struct{}, bool) {
	if kind != googlesql.ASTNodeKindAstStarWithModifiers && kind != googlesql.ASTNodeKindAstDotStarWithModifiers {
		return nil, false
	}

	modID := a.ChildByKind(starID, googlesql.ASTNodeKindAstStarModifiers)
	if modID == sqlir.InvalidNode {
		return nil, false
	}

	exceptID := a.ChildByKind(modID, googlesql.ASTNodeKindAstStarExceptList)
	if exceptID == sqlir.InvalidNode {
		return nil, false
	}

	names := make(map[string]struct{})
	a.ForEachChild(exceptID, func(cid uint32) bool {
		if a.Kind(cid) == googlesql.ASTNodeKindAstIdentifier {
			if v := identValue(a, cid); v != "" {
				names[strings.ToLower(v)] = struct{}{}
			}
		}

		return true
	})

	return names, true
}

func filterCandidateSources(cand starCandidate) ([]fromSourceInfo, bool) {
	if cand.qualifier == "" {
		return cand.sources, true
	}

	var matched []fromSourceInfo
	for _, src := range cand.sources {
		if strings.EqualFold(src.alias, cand.qualifier) {
			matched = append(matched, src)
		}
	}

	// If qualifier does not match any FROM source alias, it is likely a STRUCT field.* unpack.
	if len(matched) == 0 {
		return nil, false
	}

	return matched, true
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

	// TierHybrid monotonicity: resolved mode may suppress external/temp/CTE/exempt
	// tables and attach DisplayOnly expansion, but never adds new AST findings.
	var displayFixes []FixSpec
	if len(ctx.Resolved) > 0 {
		suppressed, fixes := refineBQP004WithResolved(ctx, cand, sources, opts)
		if suppressed {
			return
		}

		displayFixes = fixes
	}

	ctx.Report(Finding{
		Code:    "BQP004",
		Span:    nodeSpan(ctx.FlatAST, cand.starNodeID),
		Message: "avoid SELECT * on persistent tables; list explicit columns to reduce scan cost and prevent schema drift",
		Fixes:   displayFixes,
	})
}

func anyPersistentASTSource(
	a *sqlir.FlatAST,
	scriptTemps map[string]struct{},
	selID uint32,
	sources []fromSourceInfo,
	opts bqp004Options,
) bool {
	for _, src := range sources {
		if isPersistentASTSource(a, scriptTemps, selID, src, opts) {
			return true
		}
	}

	return false
}

func isPersistentASTSource(
	a *sqlir.FlatAST,
	scriptTemps map[string]struct{},
	selID uint32,
	src fromSourceInfo,
	opts bqp004Options,
) bool {
	if src.kind != fromSourceTable || len(src.parts) == 0 {
		return false
	}

	if isInformationSchemaPath(src.parts) {
		return false
	}

	if opts.allowCTEs && len(src.parts) == 1 {
		if _, isCTE := a.Scope().LookupCTE(src.parts[0], selID); isCTE {
			return false
		}
	}

	if opts.allowTempTables && isTempTableRef(a, scriptTemps, src.parts) {
		return false
	}

	if isTableExemptByConfig(src.parts, opts.exemptTables) {
		return false
	}

	return true
}

func refineBQP004WithResolved(
	ctx *StmtContext,
	cand starCandidate,
	sources []fromSourceInfo,
	opts bqp004Options,
) (suppressed bool, fixes []FixSpec) {
	matchedScans := matchResolvedScansForCandidate(ctx.FlatAST, ctx.Resolved, sources)
	if len(matchedScans) == 0 {
		// If the query resolved cleanly (e.g. only CTEs/WithRefs/values) with zero table scans,
		// check whether a FlatResolved covers this SELECT span.
		if hasResolvedSelectWithoutTableScans(ctx.FlatAST, ctx.Resolved, cand.selectID) && opts.allowCTEs {
			return true, nil
		}

		return false, nil
	}

	hasNonYieldingPersistent := false
	for _, sc := range matchedScans {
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

		hasNonYieldingPersistent = true
	}

	if !hasNonYieldingPersistent {
		return true, nil
	}

	if fx, ok := buildStarExpansionFix(ctx.FlatAST, cand, matchedScans); ok {
		fixes = []FixSpec{fx}
	}

	return false, fixes
}

func hasResolvedSelectWithoutTableScans(a *sqlir.FlatAST, resolved []*sqlir.FlatResolved, selID uint32) bool {
	selNode := a.Nodes[selID]
	for _, fr := range resolved {
		if fr == nil || len(fr.TableScans) > 0 {
			continue
		}

		for _, e := range fr.Exprs {
			if e.Start >= selNode.Start && e.End <= selNode.End {
				return true
			}
		}
	}

	return false
}

func matchResolvedScansForCandidate(
	a *sqlir.FlatAST,
	resolved []*sqlir.FlatResolved,
	sources []fromSourceInfo,
) []sqlir.TableScanInfo {
	var matched []sqlir.TableScanInfo
	for _, fr := range resolved {
		if fr == nil {
			continue
		}

		for _, sc := range fr.TableScans {
			if scanMatchesAnySource(a, sc, sources) {
				matched = append(matched, sc)
			}
		}
	}

	return matched
}

func scanMatchesAnySource(a *sqlir.FlatAST, sc sqlir.TableScanInfo, sources []fromSourceInfo) bool {
	for _, src := range sources {
		if src.kind != fromSourceTable {
			continue
		}

		if sc.HasResolvedSpan {
			n := a.Nodes[src.nodeID]
			if sc.Start >= n.Start && sc.End <= n.End {
				return true
			}

			continue
		}

		if len(src.parts) > 0 && strings.EqualFold(pathTail(src.parts), sc.TableRef.Table) {
			return true
		}
	}

	return false
}

type starSourceKey struct {
	nodeID uint32
	kind   fromSourceKind
}

func canExpandSingleTableStar(cand starCandidate, scans []sqlir.TableScanInfo) bool {
	if len(scans) != 1 || scans[0].Meta == nil || len(scans[0].Meta.Schema) == 0 {
		return false
	}

	if cand.qualifier == "" {
		return len(cand.sources) == 1 && !cand.sources[0].schemaModified
	}

	seen := make(map[starSourceKey]struct{}, len(cand.sources))
	for _, src := range cand.sources {
		if !strings.EqualFold(src.alias, cand.qualifier) {
			continue
		}

		if src.schemaModified {
			return false
		}

		seen[starSourceKey{nodeID: src.nodeID, kind: src.kind}] = struct{}{}
	}

	return len(seen) == 1
}

func buildStarExpansionFix(
	a *sqlir.FlatAST,
	cand starCandidate,
	scans []sqlir.TableScanInfo,
) (FixSpec, bool) {
	if !canExpandSingleTableStar(cand, scans) {
		return FixSpec{}, false
	}

	cols := make([]string, 0, len(scans[0].Meta.Schema))
	for _, col := range scans[0].Meta.Schema {
		if cand.hasExcept {
			if _, excluded := cand.exceptNames[strings.ToLower(col.Name)]; excluded {
				continue
			}
		}

		if cand.qualifier != "" {
			cols = append(cols, cand.qualifier+"."+col.Name)
		} else {
			cols = append(cols, col.Name)
		}
	}

	if len(cols) == 0 {
		return FixSpec{}, false
	}

	sp := nodeSpan(a, cand.starNodeID)

	return FixSpec{
		Description:   "Expand SELECT * to explicit columns",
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

func checkBQP005(ctx *StmtContext) {
	if ctx == nil || ctx.FlatAST == nil || len(ctx.Resolved) == 0 {
		return
	}

	cands := collectStarCandidates(ctx.FlatAST)
	if len(cands) == 0 {
		return
	}

	for _, cand := range cands {
		sources, ok := filterCandidateSources(cand)
		if !ok {
			continue
		}

		matchedScans := matchResolvedScansForCandidate(ctx.FlatAST, ctx.Resolved, sources)
		var extScans []sqlir.TableScanInfo
		for _, sc := range matchedScans {
			if !sc.IsTemp && sc.Meta != nil && (sc.Meta.Type == catalog.TableTypeExternal || sc.Meta.ExternalDataConfig != nil) {
				extScans = append(extScans, sc)
			}
		}

		if len(extScans) == 0 {
			continue
		}

		var fixes []FixSpec
		if fx, ok := buildStarExpansionFix(ctx.FlatAST, cand, extScans); ok {
			fixes = []FixSpec{fx}
		}

		ctx.Report(Finding{
			Code:    "BQP005",
			Span:    nodeSpan(ctx.FlatAST, cand.starNodeID),
			Message: fmt.Sprintf("avoid SELECT * on external table %s; schema drift or unpruned external file reads can break queries or inflate cost", extScans[0].FullName),
			Fixes:   fixes,
		})
	}
}

// --- BQP006: Non-sargable partition predicate (TierHybrid) ---

func checkBQP006(ctx *StmtContext) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	if !hasBQP006CandidateNode(a) {
		return
	}

	for i := range a.Nodes {
		id := uint32(i)
		startID, subEnd, scopeNode, ok := bqp006PredicateRange(a, id)
		if !ok {
			continue
		}

		if isPredicateScopeResolved(a, ctx.Resolved, scopeNode) || isPureUnnestPredicateScope(a, scopeNode) {
			// BQP001/BQP002 own resolved partition prunability evaluation, and
			// pure UNNEST scopes have no partitioned table to prune.
			continue
		}

		inspectBQP006Range(ctx, a, startID, subEnd)
	}
}

func hasBQP006CandidateNode(a *sqlir.FlatAST) bool {
	return a.HasKind(googlesql.ASTNodeKindAstWhereClause) ||
		a.HasKind(googlesql.ASTNodeKindAstPipeWhere) ||
		a.HasKind(googlesql.ASTNodeKindAstOnClause) ||
		a.HasKind(googlesql.ASTNodeKindAstQualify) ||
		a.HasKind(googlesql.ASTNodeKindAstDeleteStatement) ||
		a.HasKind(googlesql.ASTNodeKindAstTruncateStatement) ||
		a.HasKind(googlesql.ASTNodeKindAstUpdateStatement) ||
		a.HasKind(googlesql.ASTNodeKindAstMergeStatement)
}

func bqp006PredicateRange(a *sqlir.FlatAST, id uint32) (startID, subEnd, scopeNode uint32, ok bool) {
	switch a.Kind(id) {
	case googlesql.ASTNodeKindAstWhereClause:
		if p := a.Nodes[id].Parent; p != sqlir.InvalidNode && a.Kind(p) == googlesql.ASTNodeKindAstPipeWhere {
			return 0, 0, 0, false
		}

		return id + 1, a.Nodes[id].SubtreeEnd, id, true

	case googlesql.ASTNodeKindAstPipeWhere,
		googlesql.ASTNodeKindAstOnClause,
		googlesql.ASTNodeKindAstQualify:
		return id + 1, a.Nodes[id].SubtreeEnd, id, true

	case googlesql.ASTNodeKindAstDeleteStatement,
		googlesql.ASTNodeKindAstUpdateStatement:
		if p := a.Nodes[id].Parent; p != sqlir.InvalidNode && a.Kind(p) == googlesql.ASTNodeKindAstUpdateItem {
			return 0, 0, 0, false
		}

		whereID := dmlWhereExpr(a, id)
		if whereID == sqlir.InvalidNode {
			return 0, 0, 0, false
		}

		return whereID, a.Nodes[whereID].SubtreeEnd, whereID, true

	case googlesql.ASTNodeKindAstTruncateStatement:
		whereID := dmlWhereExpr(a, id)
		if whereID == sqlir.InvalidNode {
			return 0, 0, 0, false
		}

		return whereID, a.Nodes[whereID].SubtreeEnd, whereID, true

	case googlesql.ASTNodeKindAstMergeStatement:
		condID := mergeConditionExpr(a, id)
		if condID == sqlir.InvalidNode {
			return 0, 0, 0, false
		}

		return condID, a.Nodes[condID].SubtreeEnd, condID, true

	case googlesql.ASTNodeKindAstMergeWhenClause:
		condID := mergeWhenSearchConditionExpr(a, id)
		if condID == sqlir.InvalidNode {
			return 0, 0, 0, false
		}

		return condID, a.Nodes[condID].SubtreeEnd, condID, true

	default:
		return 0, 0, 0, false
	}
}

func dmlWhereExpr(a *sqlir.FlatAST, stmtID uint32) uint32 {
	if a == nil || stmtID == sqlir.InvalidNode {
		return sqlir.InvalidNode
	}

	switch a.Kind(stmtID) {
	case googlesql.ASTNodeKindAstTruncateStatement:
		first := a.Nodes[stmtID].FirstChild
		if first == sqlir.InvalidNode {
			return sqlir.InvalidNode
		}

		return a.Nodes[first].NextSibling

	case googlesql.ASTNodeKindAstDeleteStatement:
		first := a.Nodes[stmtID].FirstChild
		if first == sqlir.InvalidNode {
			return sqlir.InvalidNode
		}

		for c := a.Nodes[first].NextSibling; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
			switch a.Kind(c) {
			case googlesql.ASTNodeKindAstHint,
				googlesql.ASTNodeKindAstAlias,
				googlesql.ASTNodeKindAstWithOffset:
				continue
			case googlesql.ASTNodeKindAstAssertRowsModified,
				googlesql.ASTNodeKindAstReturningClause:
				return sqlir.InvalidNode
			default:
				return c
			}
		}

		return sqlir.InvalidNode

	case googlesql.ASTNodeKindAstUpdateStatement:
		setList := a.ChildByKind(stmtID, googlesql.ASTNodeKindAstUpdateItemList)
		if setList == sqlir.InvalidNode {
			return sqlir.InvalidNode
		}

		for c := a.Nodes[setList].NextSibling; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
			switch a.Kind(c) {
			case googlesql.ASTNodeKindAstFromClause:
				continue
			case googlesql.ASTNodeKindAstAssertRowsModified,
				googlesql.ASTNodeKindAstReturningClause:
				return sqlir.InvalidNode
			default:
				return c
			}
		}

		return sqlir.InvalidNode

	default:
		return sqlir.InvalidNode
	}
}

func mergeConditionExpr(a *sqlir.FlatAST, mergeID uint32) uint32 {
	if a == nil || mergeID == sqlir.InvalidNode {
		return sqlir.InvalidNode
	}

	whenList := a.ChildByKind(mergeID, googlesql.ASTNodeKindAstMergeWhenClauseList)
	if whenList == sqlir.InvalidNode {
		return sqlir.InvalidNode
	}

	prev := sqlir.InvalidNode
	for c := a.Nodes[mergeID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		if c == whenList {
			return prev
		}

		prev = c
	}

	return sqlir.InvalidNode
}

func mergeWhenSearchConditionExpr(a *sqlir.FlatAST, whenID uint32) uint32 {
	if a == nil || whenID == sqlir.InvalidNode {
		return sqlir.InvalidNode
	}

	first := a.Nodes[whenID].FirstChild
	if first == sqlir.InvalidNode || a.Kind(first) == googlesql.ASTNodeKindAstMergeAction {
		return sqlir.InvalidNode
	}

	return first
}

func isPredicateScopeResolved(a *sqlir.FlatAST, resolved []*sqlir.FlatResolved, clauseID uint32) bool {
	if len(resolved) == 0 {
		return false
	}

	scopeRoot := findEnclosingStmtOrQuerySpan(a, clauseID)
	for _, fr := range resolved {
		if fr == nil {
			continue
		}

		for _, sc := range fr.TableScans {
			if !sc.HasResolvedSpan || (sc.Start >= scopeRoot.Start && sc.End <= scopeRoot.End) {
				return true
			}
		}

		for _, e := range fr.Exprs {
			if e.Start < e.End && e.Start >= scopeRoot.Start && e.End <= scopeRoot.End {
				return true
			}
		}
	}

	return false
}

// isPureUnnestPredicateScope reports whether clauseID belongs to a SELECT or
// pipe query whose FROM sources are exclusively UNNEST expressions, with no
// enclosing correlated query scope reading a non-UNNEST source.
func isPureUnnestPredicateScope(a *sqlir.FlatAST, clauseID uint32) bool {
	sources, scopeParent := bqp006ClauseSources(a, clauseID)
	if !allUnnestSources(sources) {
		return false
	}

	for cur := scopeParent; cur != sqlir.InvalidNode; cur = a.Nodes[cur].Parent {
		switch a.Kind(cur) {
		case googlesql.ASTNodeKindAstAliasedQuery,
			googlesql.ASTNodeKindAstWithClause:
			// CTE definitions cannot correlate to outer FROM sources.
			return true
		case googlesql.ASTNodeKindAstSelect:
			if !allUnnestSources(selectFromSources(a, cur)) {
				return false
			}
		case googlesql.ASTNodeKindAstPipeWhere,
			googlesql.ASTNodeKindAstPipeSelect,
			googlesql.ASTNodeKindAstPipeExtend,
			googlesql.ASTNodeKindAstPipeJoin:
			if !allUnnestSources(pipeFromSources(a, cur)) {
				return false
			}
		default:
		}
	}

	return true
}

func bqp006ClauseSources(a *sqlir.FlatAST, clauseID uint32) ([]fromSourceInfo, uint32) {
	switch a.Kind(clauseID) {
	case googlesql.ASTNodeKindAstWhereClause, googlesql.ASTNodeKindAstQualify:
		parent := a.Nodes[clauseID].Parent
		if parent == sqlir.InvalidNode || a.Kind(parent) != googlesql.ASTNodeKindAstSelect {
			return nil, sqlir.InvalidNode
		}

		return selectFromSources(a, parent), a.Nodes[parent].Parent

	case googlesql.ASTNodeKindAstPipeWhere:
		return pipeFromSources(a, clauseID), a.Nodes[clauseID].Parent

	case googlesql.ASTNodeKindAstOnClause:
		joinID := a.Nodes[clauseID].Parent
		if joinID == sqlir.InvalidNode || a.Kind(joinID) != googlesql.ASTNodeKindAstJoin {
			return nil, sqlir.InvalidNode
		}
		if stage := findAncestorKind(a, joinID, googlesql.ASTNodeKindAstPipeJoin); stage != sqlir.InvalidNode {
			return append(pipeFromSources(a, stage), collectFromSources(a, joinID)...), a.Nodes[stage].Parent
		}
		if selID := findAncestorKind(a, joinID, googlesql.ASTNodeKindAstSelect); selID != sqlir.InvalidNode {
			return selectFromSources(a, selID), a.Nodes[selID].Parent
		}

		return collectFromSources(a, joinID), a.Nodes[joinID].Parent

	default:
		return nil, sqlir.InvalidNode
	}
}

func allUnnestSources(sources []fromSourceInfo) bool {
	if len(sources) == 0 {
		return false
	}

	for _, src := range sources {
		if src.kind != fromSourceUnnest {
			return false
		}
	}

	return true
}

func findEnclosingStmtOrQuerySpan(a *sqlir.FlatAST, id uint32) sqlir.FlatASTNode {
	for cur := a.Nodes[id].Parent; cur != sqlir.InvalidNode; cur = a.Nodes[cur].Parent {
		switch a.Kind(cur) {
		case googlesql.ASTNodeKindAstQueryStatement,
			googlesql.ASTNodeKindAstSubpipelineStatement,
			googlesql.ASTNodeKindAstQuery,
			googlesql.ASTNodeKindAstDeleteStatement,
			googlesql.ASTNodeKindAstTruncateStatement,
			googlesql.ASTNodeKindAstUpdateStatement,
			googlesql.ASTNodeKindAstMergeStatement:
			return a.Nodes[cur]
		default:
		}
	}

	return a.Nodes[0]
}

func inspectBQP006Range(ctx *StmtContext, a *sqlir.FlatAST, startID, subEnd uint32) {
	for i := startID; i < subEnd; {
		kind := a.Kind(i)
		switch kind {
		case googlesql.ASTNodeKindAstQuery,
			googlesql.ASTNodeKindAstSelect,
			googlesql.ASTNodeKindAstAnalyticFunctionCall,
			googlesql.ASTNodeKindAstWindowSpecification,
			googlesql.ASTNodeKindAstExpressionSubquery:
			// Nested subqueries and analytic window clauses are not direct partition predicates.
			i = a.Nodes[i].SubtreeEnd

		case googlesql.ASTNodeKindAstBinaryExpression:
			op := a.Payload(i)
			if isComparisonOperator(op) {
				checkBQP006Comparison(ctx, a, i)
				i = a.Nodes[i].SubtreeEnd

				continue
			}
			i++

		case googlesql.ASTNodeKindAstBetweenExpression,
			googlesql.ASTNodeKindAstLikeExpression:
			if lhs := a.Nodes[i].FirstChild; lhs != sqlir.InvalidNode {
				checkBQP006Operand(ctx, a, lhs)
			}
			i = a.Nodes[i].SubtreeEnd

		case googlesql.ASTNodeKindAstInExpression:
			if lhs := a.Nodes[i].FirstChild; lhs != sqlir.InvalidNode {
				checkBQP006Operand(ctx, a, lhs)
			}
			i++

		default:
			i++
		}
	}
}

// checkBQP006Comparison inspects the operands of a comparison. When one
// operand is already a bare partition-like column the predicate prunes on
// that side, so the other operand is the comparison value (a literal,
// parameter, script variable, or expression over them) and is not
// inspected: its identifiers are not partition columns of the scan.
func checkBQP006Comparison(ctx *StmtContext, a *sqlir.FlatAST, cmpID uint32) {
	lhs := a.Nodes[cmpID].FirstChild
	if lhs == sqlir.InvalidNode {
		return
	}

	rhs := a.Nodes[lhs].NextSibling
	switch {
	case rhs == sqlir.InvalidNode:
		checkBQP006Operand(ctx, a, lhs)
	case isBarePartitionLikeColumn(a, lhs):
		return
	case isBarePartitionLikeColumn(a, rhs):
		checkBQP006Operand(ctx, a, lhs)
	default:
		checkBQP006Operand(ctx, a, lhs)
		checkBQP006Operand(ctx, a, rhs)
	}
}

func isBarePartitionLikeColumn(a *sqlir.FlatAST, exprID uint32) bool {
	switch a.Kind(exprID) {
	case googlesql.ASTNodeKindAstIdentifier, googlesql.ASTNodeKindAstPathExpression:
		return partitionColNameAtNode(a, exprID) != ""
	default:
		return false
	}
}

func isComparisonOperator(op string) bool {
	switch op {
	case "=", "!=", "<>", "<", "<=", ">", ">=", "LIKE", "NOT LIKE", "IS DISTINCT FROM", "IS NOT DISTINCT FROM":
		return true
	default:
		return false
	}
}

func checkBQP006Operand(ctx *StmtContext, a *sqlir.FlatAST, exprID uint32) {
	if exprID == sqlir.InvalidNode {
		return
	}

	unwrapped, ok := unwrapPrunableASTExpr(a, exprID)
	if !ok {
		// Entire expression was prunable down to a bare column or non-partition expr.
		return
	}

	kind := a.Kind(unwrapped)
	if kind == googlesql.ASTNodeKindAstIdentifier || kind == googlesql.ASTNodeKindAstPathExpression {
		return
	}

	if partCol := findPartitionLikeColumnInExpr(a, unwrapped); partCol != "" {
		ctx.Report(Finding{
			Code:    "BQP006",
			Span:    nodeSpan(a, unwrapped),
			Message: fmt.Sprintf("non-sargable expression around partition column %s prevents partition pruning; compare the column directly or use a prunable wrapper", partCol),
		})
	}
}

func unwrapPrunableASTExpr(a *sqlir.FlatAST, exprID uint32) (uint32, bool) {
	cur := exprID
	for cur != sqlir.InvalidNode {
		next, done, flagged := stepPrunableASTExpr(a, cur)
		if done {
			return next, flagged
		}

		cur = next
	}

	return exprID, false
}

func stepPrunableASTExpr(a *sqlir.FlatAST, cur uint32) (next uint32, done, flagged bool) {
	switch a.Kind(cur) {
	case googlesql.ASTNodeKindAstIdentifier,
		googlesql.ASTNodeKindAstPathExpression,
		googlesql.ASTNodeKindAstAnalyticFunctionCall,
		googlesql.ASTNodeKindAstWindowSpecification,
		googlesql.ASTNodeKindAstExpressionSubquery,
		googlesql.ASTNodeKindAstQuery,
		googlesql.ASTNodeKindAstSelect:
		return cur, true, false

	case googlesql.ASTNodeKindAstCastExpression:
		if (a.Nodes[cur].Flags & sqlir.FlagSafeCast) != 0 {
			return cur, true, true
		}

		inner, dstType, ok := castInnerAndType(a, cur)
		if !ok || (dstType != "DATE" && dstType != "DATETIME") {
			return cur, true, true
		}

		return inner, false, false

	case googlesql.ASTNodeKindAstExtractExpression:
		partID := a.Nodes[cur].FirstChild
		exprChild := sqlir.InvalidNode
		if partID != sqlir.InvalidNode && strings.EqualFold(identValue(a, partID), "DATE") {
			exprChild = a.Nodes[partID].NextSibling
		}

		if exprChild == sqlir.InvalidNode {
			return cur, true, true
		}

		return exprChild, false, false

	case googlesql.ASTNodeKindAstFunctionCall:
		if (a.Nodes[cur].Flags & sqlir.FlagChainedCall) != 0 {
			return cur, true, true
		}

		fnName, args := functionCallNameAndArgs(a, cur)
		inner, prunable := unwrapPrunableFuncCall(a, fnName, args)
		if !prunable {
			return cur, true, true
		}

		return inner, false, false

	default:
		return cur, true, true
	}
}

func castInnerAndType(a *sqlir.FlatAST, castID uint32) (uint32, string, bool) {
	inner := a.Nodes[castID].FirstChild
	if inner == sqlir.InvalidNode {
		return sqlir.InvalidNode, "", false
	}

	typeNode := a.Nodes[inner].NextSibling
	if typeNode == sqlir.InvalidNode {
		return sqlir.InvalidNode, "", false
	}

	typePath := a.ChildByKind(typeNode, googlesql.ASTNodeKindAstPathExpression)
	if typePath == sqlir.InvalidNode {
		return sqlir.InvalidNode, "", false
	}

	return inner, strings.ToUpper(strings.Join(a.PathParts(typePath), ".")), true
}

func functionCallNameAndArgs(a *sqlir.FlatAST, fnID uint32) (string, []uint32) {
	callee := a.Nodes[fnID].FirstChild
	if callee == sqlir.InvalidNode {
		return "", nil
	}

	var name string
	switch a.Kind(callee) {
	case googlesql.ASTNodeKindAstPathExpression:
		if part, ok := a.SinglePathPart(callee); ok {
			name = strings.ToUpper(part)
		} else {
			name = strings.ToUpper(strings.Join(a.PathParts(callee), "."))
		}
	case googlesql.ASTNodeKindAstIdentifier:
		name = strings.ToUpper(identValue(a, callee))
	default:
		return "", nil
	}

	n := 0
	for c := a.Nodes[callee].NextSibling; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		n++
	}

	if n == 0 {
		return name, nil
	}

	args := make([]uint32, 0, n)
	for c := a.Nodes[callee].NextSibling; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		args = append(args, c)
	}

	return name, args
}

func unwrapPrunableFuncCall(a *sqlir.FlatAST, fnName string, args []uint32) (uint32, bool) {
	if len(args) == 0 {
		return sqlir.InvalidNode, false
	}

	switch fnName {
	case "DATE", "TIMESTAMP":
		if len(args) >= 1 && len(args) <= 2 {
			return args[0], true
		}
	case "DATETIME":
		if len(args) == 1 && isDateOnlyPartitionCol(a, args[0]) {
			return args[0], true
		}
	case "TIMESTAMP_TRUNC", "DATE_TRUNC", "DATETIME_TRUNC":
		if len(args) >= 2 && len(args) <= 3 {
			return args[0], true
		}
	case "TIMESTAMP_ADD", "TIMESTAMP_SUB", "DATE_ADD", "DATE_SUB", "DATETIME_ADD", "DATETIME_SUB":
		if len(args) == 2 && isConstantIntervalExpr(a, args[1]) {
			return args[0], true
		}
	default:
	}

	return sqlir.InvalidNode, false
}

func isDateOnlyPartitionCol(a *sqlir.FlatAST, exprID uint32) bool {
	colName := leafColumnName(a, exprID)
	lower := strings.ToLower(colName)

	return lower == "_partitiondate" || strings.HasSuffix(lower, "_dt") || strings.HasSuffix(lower, "_date")
}

func isConstantIntervalExpr(a *sqlir.FlatAST, exprID uint32) bool {
	if a.Kind(exprID) != googlesql.ASTNodeKindAstIntervalExpr {
		return false
	}

	val := a.Nodes[exprID].FirstChild
	if val == sqlir.InvalidNode {
		return false
	}

	switch a.Kind(val) {
	case googlesql.ASTNodeKindAstIntLiteral,
		googlesql.ASTNodeKindAstFloatLiteral,
		googlesql.ASTNodeKindAstStringLiteral:
		return true
	default:
		return false
	}
}

func leafColumnName(a *sqlir.FlatAST, exprID uint32) string {
	switch a.Kind(exprID) {
	case googlesql.ASTNodeKindAstIdentifier:
		return identValue(a, exprID)
	case googlesql.ASTNodeKindAstPathExpression:
		return pathTail(a.PathParts(exprID))
	default:
		return ""
	}
}

func findPartitionLikeColumnInExpr(a *sqlir.FlatAST, exprID uint32) string {
	subEnd := a.Nodes[exprID].SubtreeEnd
	for i := exprID; i < subEnd; {
		switch a.Kind(i) {
		case googlesql.ASTNodeKindAstAnalyticFunctionCall,
			googlesql.ASTNodeKindAstWindowSpecification,
			googlesql.ASTNodeKindAstExpressionSubquery,
			googlesql.ASTNodeKindAstQuery,
			googlesql.ASTNodeKindAstSelect,
			// Query parameters (@p), system variables (@@v), and type names
			// carry identifier children that are never table columns.
			googlesql.ASTNodeKindAstParameterExpr,
			googlesql.ASTNodeKindAstSystemVariableExpr,
			googlesql.ASTNodeKindAstSimpleType,
			googlesql.ASTNodeKindAstArrayType,
			googlesql.ASTNodeKindAstStructType,
			googlesql.ASTNodeKindAstRangeType:
			i = a.Nodes[i].SubtreeEnd

			continue
		default:
		}

		if name := partitionColNameAtNode(a, i); name != "" {
			return name
		}

		i++
	}

	return ""
}

func partitionColNameAtNode(a *sqlir.FlatAST, i uint32) string {
	p := a.Nodes[i].Parent
	if p != sqlir.InvalidNode && a.Kind(p) == googlesql.ASTNodeKindAstFunctionCall && a.Nodes[p].FirstChild == i {
		return ""
	}

	var name string
	switch a.Kind(i) {
	case googlesql.ASTNodeKindAstIdentifier:
		if p != sqlir.InvalidNode && a.Kind(p) == googlesql.ASTNodeKindAstPathExpression {
			return ""
		}
		name = identValue(a, i)
	case googlesql.ASTNodeKindAstPathExpression:
		parts := a.PathParts(i)
		if len(parts) == 1 && isVisibleScriptVariable(a, parts[0], i) {
			// A DECLAREd script variable is a per-query constant, not a
			// partition column.
			return ""
		}
		name = pathTail(parts)
	default:
		return ""
	}

	if isPartitionLikeColumnName(name) {
		return name
	}

	return ""
}

func isVisibleScriptVariable(a *sqlir.FlatAST, name string, fromNode uint32) bool {
	_, ok := a.Scope().LookupDeclaredVar(name, fromNode)

	return ok
}

func isPartitionLikeColumnName(name string) bool {
	lower := strings.ToLower(name)
	if lower == "_partitiontime" || lower == "_partitiondate" {
		return true
	}

	return strings.HasSuffix(lower, "_dt") ||
		strings.HasSuffix(lower, "_ts") ||
		strings.HasSuffix(lower, "_date") ||
		strings.HasSuffix(lower, "_timestamp")
}

// --- BQP007: Unbounded INFORMATION_SCHEMA.JOBS* scan ---

func checkBQP007Node(ctx *ASTContext, nodeIdx uint32) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	pathID := a.ChildByKind(nodeIdx, googlesql.ASTNodeKindAstPathExpression)
	if pathID == sqlir.InvalidNode {
		return
	}

	parts := a.PathParts(pathID)
	if !isUnboundedJobsInfoSchema(parts) {
		return
	}

	if enclosingWhereOrPipeHasIdent(a, nodeIdx, "creation_time", "job_creation_time", "period_start") {
		return
	}

	ctx.Report(Finding{
		Code:    "BQP007",
		Span:    nodeSpan(a, nodeIdx),
		Message: "filter INFORMATION_SCHEMA.JOBS* queries on creation_time, job_creation_time, or period_start in WHERE to avoid scanning full telemetry history",
	})
}

func isUnboundedJobsInfoSchema(parts []string) bool {
	norm := splitQualifiedParts(parts)
	for i := range len(norm) - 1 {
		if !strings.EqualFold(norm[i], "INFORMATION_SCHEMA") {
			continue
		}

		view := strings.ToUpper(norm[i+1])
		switch view {
		case "JOBS",
			"JOBS_BY_PROJECT",
			"JOBS_BY_USER",
			"JOBS_BY_FOLDER",
			"JOBS_BY_ORGANIZATION",
			"JOBS_TIMELINE",
			"JOBS_TIMELINE_BY_PROJECT",
			"JOBS_TIMELINE_BY_USER",
			"JOBS_TIMELINE_BY_FOLDER",
			"JOBS_TIMELINE_BY_ORGANIZATION":
			return true
		default:
			return false
		}
	}

	return false
}

// --- BQP014: ORDER BY without LIMIT in nested query or write ---

func checkBQP014Node(ctx *ASTContext, nodeIdx uint32) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	delNodeID, rawSpan, canFix, ok := resolveBQP014Target(ctx, nodeIdx)
	if !ok {
		return
	}

	var fixes []FixSpec
	if canFix {
		delSpan := resolveDeleteLineOrSpan(ctx.StmtSQL, rawSpan)
		fixes = []FixSpec{
			{
				Description:   "Remove ineffective ORDER BY clause",
				Applicability: ApplicabilityUnsafe,
				Edits: []EditSpec{
					{
						Start:   delSpan.Start,
						End:     delSpan.End,
						NewText: "",
					},
				},
			},
		}
	}

	ctx.Report(Finding{
		Code:    "BQP014",
		Span:    nodeSpan(ctx.FlatAST, delNodeID),
		Message: "ORDER BY without LIMIT inside a CTE, subquery, view, or write statement wastes sort work and is not guaranteed to preserve row order",
		Fixes:   fixes,
	})
}

func resolveBQP014Target(
	ctx *ASTContext,
	nodeIdx uint32,
) (delNodeID uint32, rawSpan syntax.ByteSpan, canFix, ok bool) {
	a := ctx.FlatAST
	parent := a.Nodes[nodeIdx].Parent
	if parent == sqlir.InvalidNode {
		return 0, syntax.ByteSpan{}, false, false
	}

	switch a.Kind(parent) {
	case googlesql.ASTNodeKindAstQuery:
		if a.ChildByKind(parent, googlesql.ASTNodeKindAstLimitOffset) != sqlir.InvalidNode ||
			!isNestedOrWriteQueryParent(a, parent) {
			return 0, syntax.ByteSpan{}, false, false
		}

		return nodeIdx, nodeSpan(a, nodeIdx), true, true

	case googlesql.ASTNodeKindAstPipeOrderBy:
		container := a.Nodes[parent].Parent
		if container == sqlir.InvalidNode ||
			(a.Kind(container) != googlesql.ASTNodeKindAstSubpipeline && a.Kind(container) != googlesql.ASTNodeKindAstQuery) ||
			hasSubsequentPipeLimit(a, parent) {
			return 0, syntax.ByteSpan{}, false, false
		}

		qID := container
		if a.Kind(container) != googlesql.ASTNodeKindAstQuery {
			qID = findAncestorKind(a, container, googlesql.ASTNodeKindAstQuery)
		}

		if !hasSubsequentPipeWrite(a, parent) && (qID == sqlir.InvalidNode || !isNestedOrWriteQueryParent(a, qID)) {
			return 0, syntax.ByteSpan{}, false, false
		}

		pipeTok, found := findPrecedingPipeToken(a.Tokens, ctx.StmtSQL, int(a.Nodes[parent].Start))
		if !found {
			return parent, syntax.ByteSpan{}, false, true
		}

		return parent, syntax.ByteSpan{Start: int(pipeTok.Start), End: int(a.Nodes[parent].End)}, true, true

	default:
		return 0, syntax.ByteSpan{}, false, false
	}
}

func isNestedOrWriteQueryParent(a *sqlir.FlatAST, queryID uint32) bool {
	gp := a.Nodes[queryID].Parent
	if gp == sqlir.InvalidNode {
		return false
	}

	switch a.Kind(gp) {
	case googlesql.ASTNodeKindAstAliasedQuery,
		googlesql.ASTNodeKindAstTableSubquery,
		googlesql.ASTNodeKindAstCreateViewStatement,
		googlesql.ASTNodeKindAstCreateMaterializedViewStatement,
		googlesql.ASTNodeKindAstCreateTableStatement,
		googlesql.ASTNodeKindAstInsertStatement:
		return true
	default:
		return false
	}
}

func hasSubsequentPipeLimit(a *sqlir.FlatAST, pipeOrderID uint32) bool {
	for sib := a.Nodes[pipeOrderID].NextSibling; sib != sqlir.InvalidNode; sib = a.Nodes[sib].NextSibling {
		switch a.Kind(sib) {
		case googlesql.ASTNodeKindAstPipeLimitOffset:
			return true
		case googlesql.ASTNodeKindAstPipeOrderBy:
			return false
		default:
		}
	}

	return false
}

func hasSubsequentPipeWrite(a *sqlir.FlatAST, pipeOrderID uint32) bool {
	for sib := a.Nodes[pipeOrderID].NextSibling; sib != sqlir.InvalidNode; sib = a.Nodes[sib].NextSibling {
		switch a.Kind(sib) {
		case googlesql.ASTNodeKindAstPipeInsert, googlesql.ASTNodeKindAstPipeCreateTable:
			return true
		default:
		}
	}

	return false
}

// --- BQP015: DML inside procedural loop ---

func checkBQP015Node(ctx *ASTContext, nodeIdx uint32) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	if a.Kind(nodeIdx) == googlesql.ASTNodeKindAstInsertStatement {
		if p := a.Nodes[nodeIdx].Parent; p != sqlir.InvalidNode && a.Kind(p) == googlesql.ASTNodeKindAstPipeInsert {
			return
		}
	}

	if !isInsideProceduralLoopBody(a, nodeIdx) {
		return
	}

	ctx.Report(Finding{
		Code:    "BQP015",
		Span:    nodeSpan(a, nodeIdx),
		Message: "avoid executing DML (INSERT, UPDATE, DELETE, MERGE) inside procedural loops; use a single set-based statement or MERGE",
	})
}

func isInsideProceduralLoopBody(a *sqlir.FlatAST, nodeIdx uint32) bool {
	for cur := nodeIdx; cur != sqlir.InvalidNode; cur = a.Nodes[cur].Parent {
		parent := a.Nodes[cur].Parent
		if parent == sqlir.InvalidNode {
			break
		}

		if a.Kind(cur) == googlesql.ASTNodeKindAstStatementList {
			switch a.Kind(parent) {
			case googlesql.ASTNodeKindAstWhileStatement,
				googlesql.ASTNodeKindAstRepeatStatement,
				googlesql.ASTNodeKindAstForInStatement:
				return true
			default:
			}
		}
	}

	return false
}

// --- BQP021: Unbounded wildcard table ---

func checkBQP021Node(ctx *ASTContext, nodeIdx uint32) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	if hasAncestorKind(a, nodeIdx, googlesql.ASTNodeKindAstGraphTableQuery, googlesql.ASTNodeKindAstCreatePropertyGraphStatement) {
		return
	}

	pathID := a.ChildByKind(nodeIdx, googlesql.ASTNodeKindAstPathExpression)
	if pathID == sqlir.InvalidNode {
		return
	}

	parts := a.PathParts(pathID)
	if len(parts) == 0 || isInformationSchemaPath(parts) {
		return
	}

	if !strings.HasSuffix(parts[len(parts)-1], "*") {
		return
	}

	if enclosingWhereOrPipeHasIdent(a, nodeIdx, "_TABLE_SUFFIX") {
		return
	}

	ctx.Report(Finding{
		Code:    "BQP021",
		Span:    nodeSpan(a, nodeIdx),
		Message: fmt.Sprintf("wildcard table %s lacks a _TABLE_SUFFIX filter in WHERE and will scan all matching tables", strings.Join(parts, ".")),
	})
}
