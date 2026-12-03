package rules

import (
	"fmt"
	"strings"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/formatter"
	"github.com/paulourio/bqlang/internal/sqlir"
	"github.com/paulourio/bqlang/internal/syntax"
)

// --- BQC009: WITH RECURSIVE using UNION DISTINCT ---

func checkBQC009Node(ctx *ASTContext, withID uint32) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	if a.Nodes[withID].Flags&sqlir.FlagRecursive == 0 {
		return
	}

	a.ForEachChild(withID, func(entryID uint32) bool {
		aqID := a.ChildByKind(entryID, googlesql.ASTNodeKindAstAliasedQuery)
		if aqID == sqlir.InvalidNode {
			return true
		}

		nameID := a.ChildByKind(aqID, googlesql.ASTNodeKindAstIdentifier)
		queryID := a.ChildByKind(aqID, googlesql.ASTNodeKindAstQuery)
		if nameID == sqlir.InvalidNode || queryID == sqlir.InvalidNode {
			return true
		}

		name := identValue(a, nameID)
		if !bqc009SelfReferences(a, queryID, name) {
			return true
		}

		setOp := bqc009TopSetOperation(a, queryID, 0)
		if setOp == sqlir.InvalidNode {
			return true
		}

		bqc009ReportDistinct(ctx, a, setOp, name)

		return true
	})
}

func bqc009SelfReferences(a *sqlir.FlatAST, queryID uint32, name string) bool {
	end := a.Nodes[queryID].SubtreeEnd
	for i := queryID; i < end; i++ {
		if a.Kind(i) != googlesql.ASTNodeKindAstTablePathExpression {
			continue
		}

		parts := a.PathParts(a.ChildByKind(i, googlesql.ASTNodeKindAstPathExpression))
		if len(parts) == 1 && strings.EqualFold(parts[0], name) {
			return true
		}
	}

	return false
}

// bqc009TopSetOperation returns the set operation forming the CTE body,
// descending through redundant parenthesized query wrappers.
func bqc009TopSetOperation(a *sqlir.FlatAST, queryID uint32, depth int) uint32 {
	if depth > 8 {
		return sqlir.InvalidNode
	}

	for c := a.Nodes[queryID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		switch a.Kind(c) {
		case googlesql.ASTNodeKindAstWithClause:
			continue
		case googlesql.ASTNodeKindAstSetOperation:
			return c
		case googlesql.ASTNodeKindAstQuery:
			return bqc009TopSetOperation(a, c, depth+1)
		default:
			return sqlir.InvalidNode
		}
	}

	return sqlir.InvalidNode
}

func bqc009ReportDistinct(ctx *ASTContext, a *sqlir.FlatAST, setOp uint32, cteName string) {
	listID := a.ChildByKind(setOp, googlesql.ASTNodeKindAstSetOperationMetadataList)
	if listID == sqlir.InvalidNode {
		return
	}

	a.ForEachChild(listID, func(metaID uint32) bool {
		typeID := a.ChildByKind(metaID, googlesql.ASTNodeKindAstSetOperationType)
		modID := a.ChildByKind(metaID, googlesql.ASTNodeKindAstSetOperationAllOrDistinct)
		if typeID == sqlir.InvalidNode || modID == sqlir.InvalidNode {
			return true
		}

		if !strings.EqualFold(strings.TrimSpace(a.Text(typeID)), "UNION") ||
			!strings.EqualFold(strings.TrimSpace(a.Text(modID)), "DISTINCT") {
			return true
		}

		sp := nodeSpan(a, modID)
		ctx.Report(Finding{
			Code:    "BQC009",
			Span:    nodeSpan(a, metaID),
			Message: fmt.Sprintf("recursive CTE %q joins its base and recursive terms with UNION DISTINCT, which BigQuery rejects; WITH RECURSIVE requires UNION ALL", cteName),
			Fixes: []FixSpec{{
				// Unsafe: BigQuery rejects UNION DISTINCT here, but UNION ALL keeps
				// duplicate rows the author meant to drop, which can change results or
				// stop a cycle-terminated recursion from converging.
				Description:   "Replace UNION DISTINCT with UNION ALL (keeps duplicate rows; review recursion termination)",
				Applicability: ApplicabilityUnsafe,
				Edits:         []EditSpec{{Start: sp.Start, End: sp.End, NewText: formatter.FormatKeyword("ALL", ctx.PrintOpts)}},
			}},
		})

		return true
	})
}

// --- BQC013: INSERT ... SELECT without explicit column list (TierHybrid) ---

func checkBQC013(ctx *StmtContext) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	for i := range a.Nodes {
		id := uint32(i)
		if a.Kind(id) != googlesql.ASTNodeKindAstInsertStatement {
			continue
		}

		if a.ChildByKind(id, googlesql.ASTNodeKindAstColumnList) != sqlir.InvalidNode ||
			a.ChildByKind(id, googlesql.ASTNodeKindAstQuery) == sqlir.InvalidNode {
			continue
		}

		pathID := a.ChildByKind(id, googlesql.ASTNodeKindAstPathExpression)
		if pathID == sqlir.InvalidNode {
			continue
		}

		var fixes []FixSpec
		if fx, ok := bqc013ColumnListFix(ctx, a, pathID); ok {
			fixes = []FixSpec{fx}
		}

		ctx.Report(Finding{
			Code:    "BQC013",
			Span:    syntax.ByteSpan{Start: int(a.Nodes[id].Start), End: int(a.Nodes[pathID].End)},
			Message: "INSERT ... SELECT without a target column list maps columns by position and silently misassigns values when the table or query column order changes; list the target columns explicitly",
			Fixes:   fixes,
		})
	}
}

func bqc013ColumnListFix(ctx *StmtContext, a *sqlir.FlatAST, pathID uint32) (FixSpec, bool) {
	pathSp := nodeSpan(a, pathID)
	for _, fr := range ctx.Resolved {
		if fr == nil {
			continue
		}

		for _, ins := range fr.InsertStmts {
			sc, ok := fr.ScanByID(ins.TargetScanID)
			if !ok || int(sc.Start) != pathSp.Start || ins.HasExplicitColumns {
				continue
			}

			names, ok := bqc013TargetColumnNames(fr, ins)
			if !ok {
				return FixSpec{}, false
			}

			return FixSpec{
				Description:   "Add the target table's column list",
				Applicability: ApplicabilitySafe,
				Edits:         []EditSpec{{Start: pathSp.End, End: pathSp.End, NewText: " (" + strings.Join(names, ", ") + ")"}},
			}, true
		}
	}

	return FixSpec{}, false
}

// bqc013TargetColumnNames returns the quoted target column names in table
// order when the positional mapping to the query output is total and
// unambiguous (no pseudo-columns, equal arity).
func bqc013TargetColumnNames(fr *sqlir.FlatResolved, ins sqlir.InsertStmtInfo) ([]string, bool) {
	if len(ins.InsertColIDs) == 0 || len(ins.InsertColIDs) != len(ins.QueryOutputColIDs) {
		return nil, false
	}

	names := make([]string, 0, len(ins.InsertColIDs))
	for _, colID := range ins.InsertColIDs {
		idx, found := fr.ColByID[colID]
		if !found || int(idx) >= len(fr.Columns) {
			return nil, false
		}

		col := fr.Columns[idx]
		if col.IsPseudo || col.Name == "" {
			return nil, false
		}

		names = append(names, syntax.QuoteIdentIfNeeded(col.Name))
	}

	return names, true
}

// --- BQM003: CTE with AI/ML inference referenced multiple times ---

var bqm003MLInference = map[string]struct{}{
	"ML.PREDICT":             {},
	"ML.GENERATE_TEXT":       {},
	"ML.GENERATE_EMBEDDING":  {},
	"ML.GENERATE_TABLE":      {},
	"ML.TRANSLATE":           {},
	"ML.UNDERSTAND_TEXT":     {},
	"ML.PROCESS_DOCUMENT":    {},
	"ML.TRANSCRIBE":          {},
	"ML.ANNOTATE_IMAGE":      {},
	"ML.DETECT_ANOMALIES":    {},
	"ML.EXPLAIN_PREDICT":     {},
	"ML.EXPLAIN_FORECAST":    {},
	"ML.FORECAST":            {},
	"ML.DISTANCE":            {},
	"ML.RECOMMEND":           {},
	"ML.GENERATE_TEXT_EMBED": {},
}

func bqm003IsInferenceName(upper string) bool {
	if strings.HasPrefix(upper, "AI.") {
		return true
	}

	_, ok := bqm003MLInference[upper]

	return ok
}

func checkBQM003(ctx *StmtContext) {
	if ctx == nil || ctx.FlatAST == nil || !ctx.FlatAST.TriggerMask.HasAny(syntax.MaskHasAI|syntax.MaskHasML) {
		return
	}

	a := ctx.FlatAST
	scope := a.Scope()
	ctes := scope.CTEs()
	if len(ctes) == 0 {
		return
	}

	counts := bqm003CTERefCounts(a, scope)
	for _, c := range ctes {
		n := counts[c.EntryNode]
		if n < 2 || c.QueryNode == sqlir.InvalidNode {
			continue
		}

		fnName, ok := bqm003FindInference(a, c.QueryNode)
		if !ok {
			continue
		}

		ctx.Report(Finding{
			Code:    "BQM003",
			Span:    nodeSpan(a, c.NameNode),
			Message: fmt.Sprintf("CTE %q invokes %s and is referenced %d times; BigQuery inlines CTEs, so each reference re-runs the inference — materialize it in a TEMP table first", c.Name, fnName, n),
		})
	}
}

// bqm003CTERefCounts counts table references (FROM paths and pipe TABLE
// clauses) resolving to each CTE entry, excluding self-references.
func bqm003CTERefCounts(a *sqlir.FlatAST, scope *sqlir.ScopeIndex) map[uint32]int {
	counts := make(map[uint32]int)
	count := func(parts []string, node uint32) {
		if len(parts) != 1 {
			return
		}

		if matched, ok := scope.LookupCTE(parts[0], node); ok && !a.Contains(matched.EntryNode, node) {
			counts[matched.EntryNode]++
		}
	}

	for _, ref := range scope.TableRefs() {
		count(ref.Parts, ref.Node)
	}

	if a.HasKind(googlesql.ASTNodeKindAstTableClause) {
		for i := range a.Nodes {
			if id := uint32(i); a.Kind(id) == googlesql.ASTNodeKindAstTableClause {
				count(a.PathParts(a.ChildByKind(id, googlesql.ASTNodeKindAstPathExpression)), id)
			}
		}
	}

	return counts
}

func bqm003FindInference(a *sqlir.FlatAST, queryID uint32) (string, bool) {
	end := a.Nodes[queryID].SubtreeEnd
	for i := queryID; i < end; i++ {
		var name string
		switch a.Kind(i) {
		case googlesql.ASTNodeKindAstFunctionCall:
			name = m3cCallName(a, i)
		case googlesql.ASTNodeKindAstTvf:
			name = tvfCallName(a, i)
		default:
			continue
		}

		if bqm003IsInferenceName(name) {
			return name, true
		}
	}

	return "", false
}

// --- BQM005: Unsupported constructs in CREATE MATERIALIZED VIEW ---

var bqm005NonDeterministic = map[string]struct{}{
	"CURRENT_DATE":      {},
	"CURRENT_DATETIME":  {},
	"CURRENT_TIME":      {},
	"CURRENT_TIMESTAMP": {},
	"RAND":              {},
	"GENERATE_UUID":     {},
	"SESSION_USER":      {},
}

func checkBQM005Node(ctx *ASTContext, mvID uint32) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	queryID := a.ChildByKind(mvID, googlesql.ASTNodeKindAstQuery)
	if queryID == sqlir.InvalidNode {
		return
	}

	nonIncremental := bqm005AllowsNonIncremental(a, mvID)
	end := a.Nodes[queryID].SubtreeEnd
	for i := queryID; i < end; i++ {
		switch a.Kind(i) {
		case googlesql.ASTNodeKindAstFunctionCall:
			name := m3cCallName(a, i)
			if _, ok := bqm005NonDeterministic[strings.TrimPrefix(name, "SAFE.")]; ok {
				bqm005Report(ctx, a, i, fmt.Sprintf("non-deterministic function %s is not allowed in a materialized view definition", name))
			}

		case googlesql.ASTNodeKindAstAnalyticFunctionCall:
			if !nonIncremental {
				bqm005Report(ctx, a, i, "analytic (OVER) functions are not supported in incremental materialized views; set allow_non_incremental_definition = TRUE or compute the window downstream")
			}

		case googlesql.ASTNodeKindAstOrderBy:
			if !nonIncremental && bqm005IsQueryLevel(a, i, googlesql.ASTNodeKindAstPipeOrderBy) {
				bqm005Report(ctx, a, i, "ORDER BY is not supported in incremental materialized view definitions")
			}

		case googlesql.ASTNodeKindAstLimitOffset:
			if !nonIncremental && bqm005IsQueryLevel(a, i, googlesql.ASTNodeKindAstPipeLimitOffset) {
				bqm005Report(ctx, a, i, "LIMIT is not supported in incremental materialized view definitions")
			}

		default:
		}
	}
}

func bqm005IsQueryLevel(a *sqlir.FlatAST, id uint32, pipeKind googlesql.ASTNodeKind) bool {
	parent := a.Nodes[id].Parent

	return a.Kind(parent) == googlesql.ASTNodeKindAstQuery || a.Kind(parent) == pipeKind
}

func bqm005AllowsNonIncremental(a *sqlir.FlatAST, mvID uint32) bool {
	optsID := a.ChildByKind(mvID, googlesql.ASTNodeKindAstOptionsList)
	if optsID == sqlir.InvalidNode {
		return false
	}

	allowed := false
	a.ForEachChild(optsID, func(entryID uint32) bool {
		keyID := a.Nodes[entryID].FirstChild
		if keyID == sqlir.InvalidNode || !strings.EqualFold(identValue(a, keyID), "allow_non_incremental_definition") {
			return true
		}

		valID := a.Nodes[keyID].NextSibling
		allowed = valID != sqlir.InvalidNode && strings.EqualFold(strings.TrimSpace(a.Text(valID)), "TRUE")

		return false
	})

	return allowed
}

func bqm005Report(ctx *ASTContext, a *sqlir.FlatAST, id uint32, msg string) {
	ctx.Report(Finding{
		Code:    "BQM005",
		Span:    nodeSpan(a, id),
		Message: msg,
	})
}

// --- BQG002: multi-hop quantified GQL path without an acyclic guard ---

// defaultBQG002MaxUnguardedHops follows the roadmap contract: any quantified
// path with an upper bound above 1 needs ACYCLIC, TRAIL, or IS_ACYCLIC.
const defaultBQG002MaxUnguardedHops = 1

func loadBQG002MaxUnguardedHops(opts bqconfig.RuleOptions) int {
	if opts == nil {
		return defaultBQG002MaxUnguardedHops
	}

	if v, ok := opts.Int("max_unguarded_hops"); ok && v >= 1 {
		return v
	}

	return defaultBQG002MaxUnguardedHops
}

func checkBQG002Node(ctx *ASTContext, qID uint32) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	pathID := a.Nodes[qID].Parent
	if a.Kind(pathID) != googlesql.ASTNodeKindAstGraphPathPattern {
		return
	}

	upper, ok := bqg002UpperBound(a, qID)
	if !ok || upper <= int64(loadBQG002MaxUnguardedHops(ctx.RuleOptions("BQG002"))) {
		return
	}

	if bqg002PathModeGuarded(a, pathID) || bqg002PredicateGuarded(a, pathID) {
		return
	}

	ctx.Report(Finding{
		Code: "BQG002",
		Span: nodeSpan(a, qID),
		Message: fmt.Sprintf(
			"quantified path of up to %d hops has no cycle guard and may revisit nodes, multiplying matched paths; add an ACYCLIC/TRAIL path mode or WHERE IS_ACYCLIC(p)",
			upper,
		),
	})
}

func bqg002UpperBound(a *sqlir.FlatAST, qID uint32) (int64, bool) {
	switch a.Kind(qID) {
	case googlesql.ASTNodeKindAstBoundedQuantifier:
		lower := a.Nodes[qID].FirstChild
		if lower == sqlir.InvalidNode {
			return 0, false
		}

		upper := a.Nodes[lower].NextSibling
		if upper == sqlir.InvalidNode || a.Nodes[upper].FirstChild == sqlir.InvalidNode {
			return 0, false // unbounded: covered by BQG001
		}

		return quantifierIntBound(a, a.Nodes[upper].FirstChild)

	case googlesql.ASTNodeKindAstFixedQuantifier:
		return quantifierIntBound(a, a.Nodes[qID].FirstChild)

	default:
		return 0, false
	}
}

// bqg002PathModeGuarded reports whether the quantified path or any enclosing
// path pattern declares ACYCLIC/TRAIL/SIMPLE or a path search prefix
// (ANY / ANY SHORTEST / ALL SHORTEST), each of which bounds cyclic expansion.
func bqg002PathModeGuarded(a *sqlir.FlatAST, pathID uint32) bool {
	for cur := pathID; cur != sqlir.InvalidNode; cur = a.Nodes[cur].Parent {
		switch a.Kind(cur) {
		case googlesql.ASTNodeKindAstGraphPathPattern:
			guarded := false
			a.ForEachChild(cur, func(c uint32) bool {
				switch a.Kind(c) {
				case googlesql.ASTNodeKindAstGraphPathSearchPrefix:
					guarded = true
				case googlesql.ASTNodeKindAstGraphPathMode:
					mode := strings.ToUpper(strings.TrimSpace(a.Text(c)))
					guarded = strings.HasPrefix(mode, "ACYCLIC") || strings.HasPrefix(mode, "TRAIL") || strings.HasPrefix(mode, "SIMPLE")
				default:
				}

				return !guarded
			})

			if guarded {
				return true
			}

		case googlesql.ASTNodeKindAstGraphPattern, googlesql.ASTNodeKindAstGqlMatch:
			return false

		default:
		}
	}

	return false
}

// bqg002PredicateGuarded reports whether the enclosing graph query filters
// with IS_ACYCLIC / IS_TRAIL / IS_SIMPLE (conservatively anywhere in it).
func bqg002PredicateGuarded(a *sqlir.FlatAST, pathID uint32) bool {
	root := findAncestorKind(a, pathID, googlesql.ASTNodeKindAstGraphTableQuery)
	if root == sqlir.InvalidNode {
		root = bqg004GraphQueryRoot(a, pathID)
	}

	if root == sqlir.InvalidNode {
		root = 0
	}

	end := a.Nodes[root].SubtreeEnd
	for i := root; i < end; i++ {
		if a.Kind(i) != googlesql.ASTNodeKindAstFunctionCall {
			continue
		}

		switch m3cCallName(a, i) {
		case "IS_ACYCLIC", "IS_TRAIL", "IS_SIMPLE":
			return true
		default:
		}
	}

	return false
}
