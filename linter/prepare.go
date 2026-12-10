package linter

import (
	"context"
	"errors"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/sqlir"
	"github.com/paulourio/bqlang/internal/syntax"
	"github.com/paulourio/bqlang/internal/wasm"
)

const defaultStmtOptsKey = "default:v1"

type parsedStatement struct {
	sql     string
	out     *googlesql.ParserOutput
	astStmt googlesql.ASTStatementNode
}

// ParsedInput holds stage-1/2 parsed statements and FlatAST arenas prior to
// optional catalog resolution via AnalyzeParsed.
type ParsedInput struct {
	Prepared       PreparedInput
	stmts          []parsedStatement
	eff            effectiveConfig
	allowRes       bool
	anyStmtResolve bool
	tableRefs      map[string][]catalog.TableRef
}

// Release clears retained ParserOutput/ASTStatementNode references so WASM memory
// can be reclaimed if AnalyzeParsed is not called.
func (p *ParsedInput) Release() {
	if p == nil {
		return
	}

	for i := range p.stmts {
		p.stmts[i].out = nil
		p.stmts[i].astStmt = nil
	}
}

// TableRefs returns sorted unique external catalog.TableRef values referenced by
// p using defaultProject and defaultDataset, computed in pure Go without WASM locks.
func (p *ParsedInput) TableRefs(defaultProject, defaultDataset string) []catalog.TableRef {
	if p == nil {
		return nil
	}

	key := defaultProject + "\x00" + defaultDataset
	if cached, ok := p.tableRefs[key]; ok {
		return slices.Clone(cached)
	}

	refs := CollectPreparedTableRefs(p.Prepared, defaultProject, defaultDataset)
	if p.tableRefs == nil {
		p.tableRefs = make(map[string][]catalog.TableRef, 2)
	}

	p.tableRefs[key] = refs

	return slices.Clone(refs)
}

// ModelRefs returns sorted unique BigQuery ML models that the input's
// ML.PREDICT calls read, resolved against the defaults, so a caller can fetch
// and cache-digest them before analysis as it does tables.
func (p *ParsedInput) ModelRefs(defaultProject, defaultDataset string) []catalog.TableRef {
	if p == nil {
		return nil
	}

	return CollectPreparedModelRefs(p.Prepared, defaultProject, defaultDataset)
}

// RoutineRefs returns sorted unique external stored procedures referenced by
// CALL statements in p, excluding built-in BQ.* procedures and procedures
// defined earlier in the same script.
func (p *ParsedInput) RoutineRefs(defaultProject, defaultDataset string) []catalog.TableRef {
	if p == nil {
		return nil
	}

	return CollectPreparedRoutineRefs(p.Prepared, defaultProject, defaultDataset)
}

// CollectPreparedRoutineRefs extracts sorted unique external stored procedure
// references from CALL statements in prepared statements, excluding BQ.*
// system procedures and script-defined CREATE PROCEDURE targets.
func CollectPreparedRoutineRefs(prepared PreparedInput, defaultProject, defaultDataset string) []catalog.TableRef {
	if len(prepared.Statements) == 0 {
		return nil
	}

	seen := make(map[string]catalog.TableRef)
	keys := make([]string, 0)
	var scriptProcs map[string]struct{}

	for i := range prepared.Statements {
		flat := prepared.Statements[i].FlatAST
		if flat == nil {
			continue
		}

		keys = collectCallStatementRoutines(flat, scriptProcs, defaultProject, defaultDataset, seen, keys)
		scriptProcs = collectCreatedProcedures(scriptProcs, flat, defaultProject, defaultDataset)
	}

	if len(keys) == 0 {
		return nil
	}

	slices.Sort(keys)

	out := make([]catalog.TableRef, 0, len(keys))
	for _, k := range keys {
		out = append(out, seen[k])
	}

	return out
}

func collectCallStatementRoutines(
	flat *sqlir.FlatAST,
	scriptProcs map[string]struct{},
	defaultProject, defaultDataset string,
	seen map[string]catalog.TableRef,
	keys []string,
) []string {
	if !flat.HasKind(googlesql.ASTNodeKindAstCallStatement) {
		return keys
	}

	for idx := range flat.Nodes {
		id := uint32(idx)
		if flat.Kind(id) != googlesql.ASTNodeKindAstCallStatement {
			continue
		}

		ref, key, ok := externalCallRoutineRef(flat, id, scriptProcs, defaultProject, defaultDataset)
		if !ok || containsKey(seen, key) {
			continue
		}

		seen[key] = ref
		keys = append(keys, key)
	}

	return keys
}

func externalCallRoutineRef(
	flat *sqlir.FlatAST,
	callID uint32,
	scriptProcs map[string]struct{},
	defaultProject, defaultDataset string,
) (catalog.TableRef, string, bool) {
	pathID := flat.ChildByKind(callID, googlesql.ASTNodeKindAstPathExpression)
	if pathID == sqlir.InvalidNode {
		return catalog.TableRef{}, "", false
	}

	parts := flat.PathParts(pathID)
	cleaned := splitCleanedTableParts(parts)
	if len(cleaned) == 0 {
		return catalog.TableRef{}, "", false
	}

	// Exclude built-in BigQuery system procedures (BQ.*).
	if len(cleaned) >= 2 && strings.EqualFold(cleaned[0], "bq") {
		return catalog.TableRef{}, "", false
	}

	ref := catalog.TableRefFromPath(parts, defaultProject, defaultDataset)
	key := ref.NormalizedKey()
	if !ref.IsComplete() || key == "" {
		return catalog.TableRef{}, "", false
	}

	if containsKey(scriptProcs, key) || (len(cleaned) == 1 && containsKey(scriptProcs, strings.ToLower(cleaned[0]))) {
		return catalog.TableRef{}, "", false
	}

	return ref, key, true
}

func collectCreatedProcedures(
	procs map[string]struct{},
	flat *sqlir.FlatAST,
	defaultProject, defaultDataset string,
) map[string]struct{} {
	if flat == nil || !flat.HasKind(googlesql.ASTNodeKindAstCreateProcedureStatement) {
		return procs
	}

	for idx := range flat.Nodes {
		id := uint32(idx)
		if flat.Kind(id) != googlesql.ASTNodeKindAstCreateProcedureStatement {
			continue
		}

		pathID := flat.ChildByKind(id, googlesql.ASTNodeKindAstPathExpression)
		if pathID == sqlir.InvalidNode {
			continue
		}

		parts := flat.PathParts(pathID)
		cleaned := splitCleanedTableParts(parts)
		if len(cleaned) == 0 {
			continue
		}

		if procs == nil {
			procs = make(map[string]struct{})
		}

		if len(cleaned) == 1 {
			procs[strings.ToLower(cleaned[0])] = struct{}{}
		}

		if ref := catalog.TableRefFromPath(parts, defaultProject, defaultDataset); ref.IsComplete() {
			procs[ref.NormalizedKey()] = struct{}{}
		}
	}

	return procs
}

// CollectPreparedModelRefs extracts sorted unique external BigQuery ML model
// references from ML.PREDICT calls in prepared statements.
func CollectPreparedModelRefs(prepared PreparedInput, defaultProject, defaultDataset string) []catalog.TableRef {
	if len(prepared.Statements) == 0 {
		return nil
	}

	seen := make(map[string]catalog.TableRef)
	keys := make([]string, 0)
	for _, st := range prepared.Statements {
		for _, path := range sqlir.PredictModelPaths(st.FlatAST) {
			ref := catalog.TableRefFromPath(path, defaultProject, defaultDataset)
			key := ref.NormalizedKey()
			if !ref.IsComplete() || key == "" {
				continue
			}

			if _, exists := seen[key]; exists {
				continue
			}

			seen[key] = ref
			keys = append(keys, key)
		}
	}

	if len(keys) == 0 {
		return nil
	}

	slices.Sort(keys)

	out := make([]catalog.TableRef, 0, len(keys))
	for _, k := range keys {
		out = append(out, seen[k])
	}

	return out
}

// ParseInput performs Stage 1 lexical/Jinja projection and Stage 2 single-pass
// statement parsing + FlatAST extraction without running catalog analysis.
func (l *Linter) ParseInput(ctx context.Context, src string, opts CheckOptions) (*ParsedInput, error) {
	if l == nil {
		return nil, errors.New("linter: nil Linter")
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	eff, err := l.resolveEffectiveConfig(opts)
	if err != nil {
		return nil, err
	}

	return l.parseInputWithMode(ctx, src, opts, eff, true)
}

// AnalyzeParsed executes semantic catalog analysis on p reusing parsed AST
// handles without re-parsing statements, then clears parser handle references.
func (l *Linter) AnalyzeParsed(
	ctx context.Context,
	p *ParsedInput,
	store *catalog.Store,
) (PreparedInput, error) {
	if l == nil {
		return PreparedInput{}, errors.New("linter: nil Linter")
	}

	if p == nil {
		return PreparedInput{}, errors.New("linter: nil ParsedInput")
	}

	if err := ctx.Err(); err != nil {
		p.Release()

		return PreparedInput{}, err
	}

	if store == nil {
		store = p.eff.store
	}

	if store != nil {
		p.Prepared.Store = store
	}

	if !p.allowRes || store == nil || !hasPendingASTStmts(p.stmts) {
		p.Release()

		return p.Prepared, nil
	}

	p.Prepared.ResolveMode = effectivePreparedResolveMode(p.Prepared.ResolveMode, p.eff.resolveMode)

	analysisStore, cleanupOverlay := buildAnalysisStoreForDefaults(ctx, p, store)
	if cleanupOverlay != nil {
		defer cleanupOverlay()
	}

	analyzerOpts, err := l.ensureAnalyzerOptions()
	if err != nil {
		p.Release()

		return PreparedInput{}, err
	}

	parserOpts, err := l.ensureParserOptions()
	if err != nil {
		p.Release()

		return PreparedInput{}, err
	}

	wasm.WithLock(func() {
		sa, _ := sqlir.NewScriptAnalyzer(analysisStore, analyzerOpts, sqlir.ScriptAnalyzerOptions{
			ParserOpts: parserOpts,
			ForLint:    true,
		})
		if sa == nil {
			return
		}

		for i := range p.stmts {
			st := &p.stmts[i]
			if isNilNode(st.astStmt) {
				continue
			}

			analyzePreparedStatementLocked(
				st.sql,
				st.astStmt,
				p.Prepared.Statements[i].FlatAST,
				sa,
				&p.Prepared.Statements[i],
			)
			runtime.KeepAlive(st.out)
			st.out = nil
			st.astStmt = nil
			wasm.MaybeReclaim(len(st.sql))
		}
	})
	p.Release()
	wasm.MaybeReclaim(len(p.Prepared.Source))

	return p.Prepared, nil
}

func buildAnalysisStoreForDefaults(
	ctx context.Context,
	p *ParsedInput,
	base *catalog.Store,
) (*catalog.Store, func()) {
	defProj, defDS := effectiveDefaultProjectDataset(p.eff, base)
	if defProj == base.DefaultProject() && defDS == base.DefaultDataset() {
		return base, nil
	}

	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = defProj
	opts.DefaultDataset = defDS
	opts.BigQueryAPIEnabled = false
	opts.CacheDir = ""

	ov, err := catalog.NewStore(opts)
	if err != nil {
		return base, nil
	}

	seedOverlayRefs(ctx, base, ov, p.TableRefs(defProj, defDS), p.ModelRefs(defProj, defDS), p.RoutineRefs(defProj, defDS))

	return ov, func() { _ = ov.Close() }
}

func seedOverlayRefs(
	ctx context.Context,
	base, ov *catalog.Store,
	tableRefs, modelRefs, routineRefs []catalog.TableRef,
) {
	const waitLimit = 15 * time.Second
	allowWait := base.BigQueryAPIEnabled()

	for _, ref := range tableRefs {
		if meta, ok := lookupOverlayTable(ctx, base, ref, allowWait, waitLimit); ok {
			ov.PutTable(meta)
		}
	}

	for _, ref := range modelRefs {
		meta, ok := base.GetModel(ref)
		if (!ok || meta == nil) && allowWait && ctx.Err() == nil {
			meta, ok = base.WaitForModel(ctx, ref, waitLimit)
		}

		if ok && meta != nil {
			ov.PutModel(meta)
		}
	}

	for _, ref := range routineRefs {
		seedOverlayRoutine(ctx, base, ov, ref, allowWait, waitLimit)
	}
}

func seedOverlayRoutine(
	ctx context.Context,
	base, ov *catalog.Store,
	ref catalog.TableRef,
	allowWait bool,
	waitLimit time.Duration,
) {
	if meta, ok := base.GetRoutine(ref); ok && meta != nil {
		ov.PutRoutine(meta)

		return
	}

	if allowWait && ctx.Err() == nil {
		if meta, ok := base.WaitForRoutine(ctx, ref, waitLimit); ok && meta != nil {
			ov.PutRoutine(meta)

			return
		}
	}

	if base.IsRoutineNotFound(ref) {
		ov.MarkRoutineNotFound(ref)
	}
}

func lookupOverlayTable(
	ctx context.Context,
	base *catalog.Store,
	ref catalog.TableRef,
	allowWait bool,
	waitLimit time.Duration,
) (*catalog.TableMeta, bool) {
	if prefix, isWild := strings.CutSuffix(ref.Table, "*"); isWild {
		if meta, ok := base.MatchWildcardTable(ref.Project, ref.Dataset, prefix); ok && meta != nil {
			return meta, true
		}

		if allowWait && ctx.Err() == nil {
			meta, ok := base.WaitForTable(ctx, ref, waitLimit)

			return meta, ok && meta != nil
		}

		return nil, false
	}

	if meta, ok := base.GetTable(ref); ok && meta != nil {
		return meta, true
	}

	if allowWait && ctx.Err() == nil {
		meta, ok := base.WaitForTable(ctx, ref, waitLimit)

		return meta, ok && meta != nil
	}

	return nil, false
}

func effectivePreparedResolveMode(cur, eff bqconfig.ResolveMode) bqconfig.ResolveMode {
	if cur != "" && cur != bqconfig.ResolveModeFalse {
		return cur
	}

	if eff != "" && eff != bqconfig.ResolveModeFalse {
		return eff
	}

	return bqconfig.ResolveModeTrue
}

// tvfTableArgRefs returns the tables passed as TABLE arguments of the
// table-valued function calls in flat: ML.PREDICT(MODEL m, TABLE t) reads t.
// CTEs and script temp tables (including _session.*) are left out.
func tvfTableArgRefs(flat *sqlir.FlatAST, scope *sqlir.ScopeIndex, temps map[string]struct{}, defaultProject, defaultDataset string) []catalog.TableRef {
	var refs []catalog.TableRef

	for _, path := range sqlir.TVFTableArgPaths(flat) {
		if isLocalTVFTableArg(splitCleanedTableParts(path), scope, temps) {
			continue
		}

		if ref := catalog.TableRefFromPath(path, defaultProject, defaultDataset); ref.IsComplete() {
			refs = append(refs, ref)
		}
	}

	return refs
}

func isLocalTVFTableArg(parts []string, scope *sqlir.ScopeIndex, temps map[string]struct{}) bool {
	if len(parts) == 1 {
		lower := strings.ToLower(parts[0])
		if containsKey(temps, lower) {
			return true
		}

		if scope == nil {
			return false
		}

		if scope.IsTempTable(parts) {
			return true
		}

		return slices.ContainsFunc(scope.CTEs(), func(c sqlir.CTEEntry) bool {
			return c.LowerName == lower
		})
	}

	_, isSession := sessionTempTableName(parts)

	return isSession
}

func containsKey[V any](m map[string]V, k string) bool {
	_, ok := m[k]

	return ok
}

func casePreservingTableKey(ref catalog.TableRef) string {
	if !ref.IsComplete() {
		return ""
	}

	return catalog.TableRef{
		Project: strings.ToLower(ref.Project),
		Dataset: ref.Dataset,
		Table:   ref.Table,
	}.FullName()
}

// CollectPreparedTableRefs extracts sorted unique external catalog.TableRef values
// from prepared statements in pure Go, excluding CTEs and temp tables.
func CollectPreparedTableRefs(prepared PreparedInput, defaultProject, defaultDataset string) []catalog.TableRef {
	if len(prepared.Statements) == 0 {
		return nil
	}

	seen := make(map[string]catalog.TableRef)
	keys := make([]string, 0)
	var scriptTempTables map[string]struct{}

	for i := range prepared.Statements {
		flat := prepared.Statements[i].FlatAST
		if flat == nil {
			continue
		}

		stmtMuts := collectStmtTempTableMutations(flat)
		scope := flat.Scope()
		for _, tr := range scope.TableRefs() {
			ref, ok := resolveExternalTableRef(flat, scope, tr, scriptTempTables, &stmtMuts, defaultProject, defaultDataset)
			if !ok {
				continue
			}

			key := casePreservingTableKey(ref)
			if _, exists := seen[key]; exists {
				continue
			}

			seen[key] = ref
			keys = append(keys, key)
		}

		for _, ref := range tvfTableArgRefs(flat, scope, scriptTempTables, defaultProject, defaultDataset) {
			if key := casePreservingTableKey(ref); !containsKey(seen, key) {
				seen[key] = ref
				keys = append(keys, key)
			}
		}

		scriptTempTables = applyStmtTempTableMutations(scriptTempTables, stmtMuts.all)
	}

	slices.Sort(keys)

	out := make([]catalog.TableRef, 0, len(keys))
	for _, k := range keys {
		out = append(out, seen[k])
	}

	return out
}

type stmtTempTableMutation struct {
	nodeID   uint32
	bareName string
	mut      tempTableMutation
}

type stmtTempMutations struct {
	all    []stmtTempTableMutation
	byName map[string][]stmtTempTableMutation
}

const stmtTempMutationMapThreshold = 8

func collectStmtTempTableMutations(flat *sqlir.FlatAST) stmtTempMutations {
	if flat == nil ||
		(!flat.HasKind(googlesql.ASTNodeKindAstCreateTableStatement) &&
			!flat.HasKind(googlesql.ASTNodeKindAstDropStatement)) {
		return stmtTempMutations{}
	}

	var all []stmtTempTableMutation
	for id := range flat.Nodes {
		uid := uint32(id)
		mut, ok := extractTempTableMutation(flat, uid)
		if !ok {
			continue
		}

		all = append(all, stmtTempTableMutation{
			nodeID:   uid,
			bareName: mut.bareName(),
			mut:      mut,
		})
	}

	if len(all) <= stmtTempMutationMapThreshold {
		return stmtTempMutations{all: all}
	}

	byName := make(map[string][]stmtTempTableMutation, len(all))
	for _, m := range all {
		if m.bareName == "" {
			continue
		}

		byName[m.bareName] = append(byName[m.bareName], m)
	}

	return stmtTempMutations{all: all, byName: byName}
}

func applyStmtTempTableMutations(existing map[string]struct{}, muts []stmtTempTableMutation) map[string]struct{} {
	if len(muts) == 0 {
		return existing
	}

	var next map[string]struct{}
	for _, m := range muts {
		cur := existing
		if next != nil {
			cur = next
		}

		if !tempTableMutationChangesSet(cur, m.mut) {
			continue
		}

		if next == nil {
			next = make(map[string]struct{}, len(existing)+4)
			for k := range existing {
				next[k] = struct{}{}
			}
		}

		applyTempTableMutation(next, m.mut)
	}

	if next == nil {
		return existing
	}

	return next
}

func resolveExternalTableRef(
	flat *sqlir.FlatAST,
	scope *sqlir.ScopeIndex,
	tr sqlir.TableRefEntry,
	scriptTempTables map[string]struct{},
	stmtMuts *stmtTempMutations,
	defaultProject, defaultDataset string,
) (catalog.TableRef, bool) {
	parts := splitCleanedTableParts(tr.Parts)
	if len(parts) == 0 || len(parts) > 3 {
		return catalog.TableRef{}, false
	}

	if len(parts) == 1 {
		if _, isCTE := scope.LookupCTE(parts[0], tr.Node); isCTE {
			return catalog.TableRef{}, false
		}

		if isTempTableLiveAtNode(flat, scriptTempTables, stmtMuts, parts[0], tr.Node) {
			return catalog.TableRef{}, false
		}
	} else {
		if _, isSession := sessionTempTableName(parts); isSession {
			return catalog.TableRef{}, false
		}

		if hasPrecedingTableAlias(flat, scope, tr, parts[0]) {
			return catalog.TableRef{}, false
		}
	}

	ref := catalog.TableRefFromPath(tr.Parts, defaultProject, defaultDataset)
	if !ref.IsComplete() {
		return catalog.TableRef{}, false
	}

	return ref, true
}

func isTempTableLiveAtNode(
	flat *sqlir.FlatAST,
	initialTemps map[string]struct{},
	stmtMuts *stmtTempMutations,
	name string,
	targetNode uint32,
) bool {
	if name == "" {
		return false
	}

	hasInitial := len(initialTemps) > 0
	hasStmt := stmtMuts != nil && len(stmtMuts.all) > 0
	if !hasInitial && !hasStmt {
		return false
	}

	live := false
	if hasInitial {
		_, live = initialTemps[strings.ToLower(name)]
	}

	if !hasStmt || flat == nil || targetNode == sqlir.InvalidNode {
		return live
	}

	muts := stmtMuts.all
	if stmtMuts.byName != nil {
		muts = stmtMuts.byName[strings.ToLower(name)]
	}

	for _, m := range muts {
		if m.nodeID >= targetNode {
			break
		}

		if m.bareName == "" {
			continue
		}

		if stmtMuts.byName == nil && !strings.EqualFold(m.bareName, name) {
			continue
		}

		if flat.Contains(m.nodeID, targetNode) {
			continue
		}

		live = m.mut.create
	}

	return live
}

func hasPrecedingTableAlias(
	flat *sqlir.FlatAST,
	scope *sqlir.ScopeIndex,
	tr sqlir.TableRefEntry,
	alias string,
) bool {
	if flat == nil || scope == nil || alias == "" {
		return false
	}

	target := strings.ToLower(alias)
	for cur := tr.ScopeNode; cur != sqlir.InvalidNode && int(cur) < len(flat.Nodes); cur = flat.Nodes[cur].Parent {
		sameScope := cur == tr.ScopeNode
		if !sameScope && inScopeDerivedTable(flat, tr.Node, cur) {
			continue
		}

		if matchesTableAliasEntries(flat, scope.FromTables(cur), tr, target, sameScope) {
			return true
		}

		if matchesPipeFromChildAlias(flat, scope, cur, tr, target) {
			return true
		}
	}

	return false
}

// inScopeDerivedTable reports whether nodeID sits inside a derived table
// (ASTTableSubquery) directly in scopeNode's FROM/JOIN/PIPE_JOIN/FROM_QUERY,
// where sibling FROM aliases of scopeNode are not visible in GoogleSQL.
func inScopeDerivedTable(flat *sqlir.FlatAST, nodeID, scopeNode uint32) bool {
	sawTableSubquery := false
	for cur := nodeID; cur != sqlir.InvalidNode && cur != scopeNode && int(cur) < len(flat.Nodes); cur = flat.Nodes[cur].Parent {
		switch flat.Kind(cur) {
		case googlesql.ASTNodeKindAstTableSubquery:
			sawTableSubquery = true
		case googlesql.ASTNodeKindAstOnClause,
			googlesql.ASTNodeKindAstUsingClause,
			googlesql.ASTNodeKindAstWhereClause,
			googlesql.ASTNodeKindAstSelectList,
			googlesql.ASTNodeKindAstHaving,
			googlesql.ASTNodeKindAstQualify,
			googlesql.ASTNodeKindAstExpressionSubquery,
			googlesql.ASTNodeKindAstInExpression:
			sawTableSubquery = false
		default:
		}
	}

	return sawTableSubquery
}

func matchesTableAliasEntries(
	flat *sqlir.FlatAST,
	entries []sqlir.FromTableEntry,
	tr sqlir.TableRefEntry,
	target string,
	sameScope bool,
) bool {
	for _, entry := range entries {
		if entry.LowerAlias != target || entry.Node == tr.Node || flat.Contains(entry.Node, tr.Node) {
			continue
		}

		if entry.Node < tr.Node {
			return true
		}

		// In SQL SELECT, FROM aliases appear after the SELECT list in pre-order
		// AST numbering, so scalar/correlated subqueries in SELECT/WHERE/HAVING
		// inside a strict descendant scope still see enclosing FROM aliases.
		if !sameScope && !inScopeFromClause(flat, tr.Node, entry.ScopeNode) {
			return true
		}
	}

	return false
}

func matchesPipeFromChildAlias(
	flat *sqlir.FlatAST,
	scope *sqlir.ScopeIndex,
	cur uint32,
	tr sqlir.TableRefEntry,
	target string,
) bool {
	k := flat.Kind(cur)
	if k != googlesql.ASTNodeKindAstQuery && k != googlesql.ASTNodeKindAstSubpipeline {
		return false
	}

	for ch := flat.Nodes[cur].FirstChild; ch != sqlir.InvalidNode; ch = flat.Nodes[ch].NextSibling {
		if flat.Kind(ch) == googlesql.ASTNodeKindAstFromQuery &&
			matchesTableAliasEntries(flat, scope.FromTables(ch), tr, target, ch == tr.ScopeNode) {
			return true
		}
	}

	return false
}

func inScopeFromClause(flat *sqlir.FlatAST, nodeID, scopeNode uint32) bool {
	for cur := nodeID; cur != sqlir.InvalidNode && cur != scopeNode && int(cur) < len(flat.Nodes); cur = flat.Nodes[cur].Parent {
		if flat.Nodes[cur].Parent == scopeNode {
			return flat.Kind(cur) == googlesql.ASTNodeKindAstFromClause
		}
	}

	return false
}

func splitCleanedTableParts(parts []string) []string {
	if len(parts) == 0 {
		return nil
	}

	needsSplit := len(parts) > 3
	if !needsSplit {
		for _, raw := range parts {
			if raw == "" || strings.IndexByte(raw, '.') >= 0 || strings.IndexByte(raw, '`') >= 0 {
				needsSplit = true

				break
			}
		}
	}

	if !needsSplit {
		return parts
	}

	cleaned := make([]string, 0, len(parts))
	for _, raw := range parts {
		if seg := strings.Trim(raw, "`"); seg != "" {
			for part := range strings.SplitSeq(seg, ".") {
				if part = strings.Trim(part, "`"); part != "" {
					cleaned = append(cleaned, part)
				}
			}
		}
	}

	if len(cleaned) > 3 {
		cleaned = []string{
			strings.Join(cleaned[:len(cleaned)-2], "."),
			cleaned[len(cleaned)-2],
			cleaned[len(cleaned)-1],
		}
	}

	return cleaned
}

func (l *Linter) activeStmtCache(opts CheckOptions) *StmtArenaCache {
	if opts.StmtCache != nil {
		return opts.StmtCache
	}

	return l.stmtCache
}

func (l *Linter) prepareInputWithMode(
	ctx context.Context,
	src string,
	opts CheckOptions,
	eff effectiveConfig,
	allowDirectiveResolve bool,
) (PreparedInput, error) {
	parsed, err := l.parseInputWithMode(ctx, src, opts, eff, allowDirectiveResolve)
	if err != nil {
		return PreparedInput{}, err
	}

	var store *catalog.Store
	if parsed.allowRes {
		store = parsed.eff.store
	}

	return l.AnalyzeParsed(ctx, parsed, store)
}

func (l *Linter) parseInputWithMode(
	ctx context.Context,
	src string,
	opts CheckOptions,
	eff effectiveConfig,
	allowDirectiveResolve bool,
) (*ParsedInput, error) {
	if err := syntax.CheckSourceSize(len(src)); err != nil {
		return nil, err
	}
	tokens, mask := syntax.ScanWithFlags(src)
	li := syntax.NewLineIndex(src)
	proj := syntax.ProjectSQL(src, tokens)
	if err := syntax.CheckSourceSize(len(proj.SQL)); err != nil {
		return nil, err
	}

	var spans []syntax.StatementSpan
	nonBlank := strings.TrimSpace(src) != ""
	if nonBlank {
		spans = nonBlankStatementSpans(proj.SQL, src, tokens)
	}

	var anyStmtRes bool
	if allowDirectiveResolve && mask.Has(syntax.MaskHasDirective) && eff.loaded != nil {
		eff, anyStmtRes = l.resolveInputDirectiveConfig(src, opts, eff, tokens, mask, li, proj.OffsetMap, spans)
	}

	allowResolve := allowDirectiveResolve && (eff.resolve || anyStmtRes)

	in := buildInitialPreparedInput(opts, src, li, tokens, mask, proj, eff, allowResolve)
	keepParserAST := allowResolve && eff.store != nil
	if !nonBlank {
		return &ParsedInput{Prepared: in, eff: eff, allowRes: keepParserAST, anyStmtResolve: anyStmtRes}, nil
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	stmtCache := l.activeStmtCache(opts)
	if !keepParserAST && stmtCache != nil && len(proj.Branches) == 0 {
		if prebuilt, ok := tryPrebuildStatementsFromCache(spans, proj, stmtCache); ok {
			in.Statements = prebuilt

			return &ParsedInput{Prepared: in, eff: eff, allowRes: false, anyStmtResolve: anyStmtRes}, nil
		}
	}

	parserOpts, err := l.ensureParserOptions()
	if err != nil {
		return nil, err
	}

	prepStmts, parsedStmts, branchErrs, branches := parseStatementsAndBranches(
		src, tokens, proj, spans, parserOpts, stmtCache, keepParserAST,
	)

	in.Statements = prepStmts
	in.BranchErrors = branchErrs
	in.Branches = branches

	return &ParsedInput{
		Prepared:       in,
		stmts:          parsedStmts,
		eff:            eff,
		allowRes:       keepParserAST,
		anyStmtResolve: anyStmtRes,
	}, nil
}

func parseStatementsAndBranches(
	src string,
	tokens []syntax.Token,
	proj syntax.ProjectedSQL,
	spans []syntax.StatementSpan,
	parserOpts *googlesql.ParserOptions,
	stmtCache *StmtArenaCache,
	keepParserAST bool,
) ([]PreparedStatement, []parsedStatement, []BranchSyntaxError, []PreparedBranch) {
	prepStmts := make([]PreparedStatement, 0, len(spans))
	parsedStmts := make([]parsedStatement, 0, len(spans))
	var (
		branchErrs []BranchSyntaxError
		branches   []PreparedBranch
	)

	wasm.WithLock(func() {
		for _, sp := range spans {
			stmtSQL := proj.SQL[sp.Start:sp.End]
			prep, parsed, didParse := parseStmtWithCacheLocked(stmtSQL, proj.OffsetMap, sp, parserOpts, stmtCache, keepParserAST)
			prepStmts = append(prepStmts, prep)
			parsedStmts = append(parsedStmts, parsed)
			if !keepParserAST && didParse {
				wasm.MaybeReclaim(len(stmtSQL))
			}
		}

		branchErrs, branches = parseBranchesLocked(src, tokens, proj.Branches, parserOpts, stmtCache)
	})
	wasm.MaybeReclaim(len(src))

	return prepStmts, parsedStmts, branchErrs, branches
}

func buildInitialPreparedInput(
	opts CheckOptions,
	src string,
	li *syntax.LineIndex,
	tokens []syntax.Token,
	mask syntax.TokenTriggerMask,
	proj syntax.ProjectedSQL,
	eff effectiveConfig,
	allowResolve bool,
) PreparedInput {
	var prepStore *catalog.Store
	prepResolveMode := eff.resolveMode
	if allowResolve {
		prepStore = eff.store
	} else {
		prepResolveMode = bqconfig.ResolveModeFalse
	}

	return PreparedInput{
		Filename:          opts.Filename,
		Source:            src,
		LineIndex:         li,
		Tokens:            tokens,
		TriggerMask:       mask,
		Projected:         proj,
		Config:            eff.loaded,
		Overrides:         precCLI(eff.precInput),
		ClientLint:        eff.precInput.ClientLint,
		ClientLintDefined: eff.precInput.ClientLintDefined,
		ClientLSP:         eff.precInput.ClientLSP,
		ClientLSPDefined:  eff.precInput.ClientLSPDefined,
		Store:             prepStore,
		ResolveMode:       prepResolveMode,
	}
}

func (l *Linter) resolveInputDirectiveConfig(
	src string,
	opts CheckOptions,
	eff effectiveConfig,
	tokens []syntax.Token,
	mask syntax.TokenTriggerMask,
	li *syntax.LineIndex,
	om *syntax.OffsetMap,
	spans []syntax.StatementSpan,
) (effectiveConfig, bool) {
	origSpans := make([]syntax.StatementSpan, len(spans))
	for i, sp := range spans {
		os, oe := shadowSpanToBestOrig(om, sp.Start, sp.End)
		origSpans[i] = syntax.StatementSpan{
			Start:        os,
			End:          oe,
			HasSemicolon: sp.HasSemicolon,
		}
	}

	dirOverlay := eff.loaded.ResolveDirectivesWithTokens(src, tokens, mask, li, origSpans)
	if dirOverlay.File != eff.loaded {
		eff = l.resolveEffectiveConfigForLoaded(opts, dirOverlay.File)
	}

	for _, stmtCfg := range dirOverlay.Statements {
		if l.resolveEffectiveConfigForLoaded(opts, stmtCfg).resolve {
			return eff, true
		}
	}

	return eff, false
}

// nonBlankStatementSpans splits the projected SQL into its non-blank
// statements. When the projection left the source unchanged (no Jinja and
// no comments), the source's tokens are the projection's, so the split
// reuses them instead of scanning the file a second time.
func nonBlankStatementSpans(projSQL, src string, srcTokens []syntax.Token) []syntax.StatementSpan {
	var tokens []syntax.Token
	if projSQL == src {
		tokens = srcTokens
	}

	all := syntax.SplitStatements(projSQL, tokens)
	out := make([]syntax.StatementSpan, 0, len(all))

	for _, sp := range all {
		if strings.TrimSpace(projSQL[sp.Start:sp.End]) != "" {
			out = append(out, sp)
		}
	}

	return out
}

func tryPrebuildStatementsFromCache(
	spans []syntax.StatementSpan,
	proj syntax.ProjectedSQL,
	cache *StmtArenaCache,
) ([]PreparedStatement, bool) {
	out := make([]PreparedStatement, 0, len(spans))
	for _, sp := range spans {
		stmtSQL := proj.SQL[sp.Start:sp.End]
		entry, ok := cache.Get(StmtCacheKey(stmtSQL, defaultStmtOptsKey))
		if !ok {
			return nil, false
		}

		out = append(out, preparedStmtFromEntry(stmtSQL, proj.OffsetMap, sp, entry))
	}

	return out, true
}

func preparedStmtFromEntry(
	stmtSQL string,
	om *syntax.OffsetMap,
	sp syntax.StatementSpan,
	entry StmtArenaEntry,
) PreparedStatement {
	os, oe := shadowSpanToBestOrig(om, sp.Start, sp.End)

	return PreparedStatement{
		ShadowSpan:   syntax.ByteSpan{Start: sp.Start, End: sp.End},
		OrigSpan:     syntax.ByteSpan{Start: os, End: oe},
		HasSemicolon: sp.HasSemicolon,
		SQL:          stmtSQL,
		ParseErr:     entry.ParseErr,
		ParseErrLine: entry.ParseErrLine,
		ParseErrCol:  entry.ParseErrCol,
		ParseErrMsg:  entry.ParseErrMsg,
		FlatAST:      entry.FlatAST,
	}
}

func parseStmtWithCacheLocked(
	stmtSQL string,
	om *syntax.OffsetMap,
	sp syntax.StatementSpan,
	parserOpts *googlesql.ParserOptions,
	cache *StmtArenaCache,
	keepParserAST bool,
) (PreparedStatement, parsedStatement, bool) {
	var (
		key       [32]byte
		entry     StmtArenaEntry
		cacheHit  bool
		haveCache = cache != nil
	)

	if haveCache {
		key = StmtCacheKey(stmtSQL, defaultStmtOptsKey)
		entry, cacheHit = cache.Get(key)
		if cacheHit && (!keepParserAST || entry.ParseErr != nil || entry.FlatAST == nil) {
			return preparedStmtFromEntry(stmtSQL, om, sp, entry), parsedStatement{sql: stmtSQL}, false
		}
	}

	out, astStmt, parseErr := parseSingleStatementLocked(stmtSQL, parserOpts)
	if parseErr != nil {
		if !cacheHit {
			line, col, msg := parseGoogleSQLError(parseErr)
			entry = StmtArenaEntry{
				ParseErr:     parseErr,
				ParseErrLine: line,
				ParseErrCol:  col,
				ParseErrMsg:  msg,
			}
			if haveCache {
				cache.Put(key, entry)
			}
		}

		return preparedStmtFromEntry(stmtSQL, om, sp, entry), parsedStatement{sql: stmtSQL}, true
	}

	if isNilNode(astStmt) {
		return preparedStmtFromEntry(stmtSQL, om, sp, StmtArenaEntry{}), parsedStatement{sql: stmtSQL}, true
	}

	if !cacheHit {
		stmtTokens, stmtMask := syntax.ScanWithFlags(stmtSQL)
		flatAST, astErr := sqlir.ExtractFlatASTLocked(stmtSQL, astStmt, stmtTokens, stmtMask)
		if astErr == nil {
			entry = StmtArenaEntry{FlatAST: flatAST}
			if haveCache {
				cache.Put(key, entry)
			}
		}
	}

	ps := preparedStmtFromEntry(stmtSQL, om, sp, entry)
	if !keepParserAST {
		runtime.KeepAlive(out)

		return ps, parsedStatement{sql: stmtSQL}, true
	}

	return ps, parsedStatement{
		sql:     stmtSQL,
		out:     out,
		astStmt: astStmt,
	}, true
}

func hasPendingASTStmts(stmts []parsedStatement) bool {
	for i := range stmts {
		if !isNilNode(stmts[i].astStmt) {
			return true
		}
	}

	return false
}
