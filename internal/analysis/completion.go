package analysis

import (
	"context"
	"fmt"
	"runtime"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/formatter"
	"github.com/paulourio/bqlang/internal/funcdocs"
	"github.com/paulourio/bqlang/internal/sqlir"
	"github.com/paulourio/bqlang/internal/syntax"
	"github.com/paulourio/bqlang/internal/tokscan"
	"github.com/paulourio/bqlang/internal/wasm"
)

const (
	phantomCursorIdent         = "__bqpls_cursor__"
	completionFetchWaitTimeout = 3 * time.Second
)

// Complete returns context-aware autocomplete suggestions at pos in uri.
func (e *Engine) Complete(ctx context.Context, uri string, pos syntax.Position) (*CompletionList, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	snap, err := e.Snapshot(uri)
	if err != nil {
		return nil, err
	}

	return snap.Complete(ctx, pos)
}

// Complete returns context-aware autocomplete suggestions at pos in this snapshot.
func (s *Snapshot) Complete(ctx context.Context, pos syntax.Position) (*CompletionList, error) {
	return s.complete(ctx, pos, true, CompletionHooks{})
}

// CompleteWithHooks returns context-aware autocomplete suggestions at pos in
// this snapshot, reporting catalog search progress and optional background
// live-fill requests through hooks.
func (s *Snapshot) CompleteWithHooks(ctx context.Context, pos syntax.Position, hooks CompletionHooks) (*CompletionList, error) {
	return s.complete(ctx, pos, true, hooks)
}

// complete answers Complete. Without wait it never blocks on the catalog:
// it does not wait for pending tables, and it completes table paths from
// the catalog cache alone, marking a list incomplete when the cache may
// lack candidates, as inline completion needs.
func (s *Snapshot) complete(ctx context.Context, pos syntax.Position, wait bool, hooks CompletionHooks) (*CompletionList, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if !s.valid() {
		return nil, ErrDocumentNotOpen
	}

	e := s.engine
	snap := s.snap

	origOff := snap.LineIndex.ByteOffset(pos)
	if isRawOrCommentCursor(snap.Tokens, origOff) {
		if list, ok := completeDirectiveComment(snap, origOff); ok {
			return list, nil
		}

		return &CompletionList{IsIncomplete: false, Items: []CompletionItem{}}, nil
	}

	prefixStart := completionPrefixStart(snap.Text, snap.Tokens, origOff)
	withEdits := func(list *CompletionList, start int) *CompletionList {
		return attachCompletionEdits(list, snap.Text, snap.LineIndex, start, origOff)
	}

	if inJinja, mode := cursorJinjaMode(snap.Tokens, origOff); inJinja {
		items := completeJinjaMode(snap.Text, snap.Tokens, origOff, mode)
		return withEdits(finalizeCompletions(items, false), prefixStart), nil
	}

	if isAfterClosedBacktick(snap.Text, snap.Tokens, origOff) {
		return &CompletionList{IsIncomplete: false, Items: []CompletionItem{}}, nil
	}

	branchSnap, stmtSQL, localOff := completionBranchAndStatementSlice(snap, origOff)
	effPrintOpts := statementPrintOptions(branchSnap, origOff)

	headItems, headOnly, inHead := completeStatementKeywords(stmtSQL, localOff)
	if inHead && headOnly {
		headItems = applyCompletionCase(headItems, effPrintOpts, false)

		return withEdits(finalizeCompletions(headItems, false), prefixStart), nil
	}

	if tpCtx, isTablePath := detectTablePathContext(stmtSQL, localOff); isTablePath {
		start := tablePathPrefixStart(snap.Text, origOff, tpCtx.partial, prefixStart)
		ec := tablePathEditContext{
			src:           snap.Text,
			lineIndex:     snap.LineIndex,
			partialStart:  start,
			fullPathStart: tablePathFullStart(snap.Text, origOff, stmtSQL, localOff, tpCtx, start),
			origOff:       origOff,
		}

		var list *CompletionList
		if wait {
			list = completeTablePathContext(ctx, branchSnap, stmtSQL, tpCtx, ec, hooks)
		} else {
			list = completeTablePathFromCache(ctx, branchSnap, stmtSQL, tpCtx, ec)
		}

		if len(headItems) > 0 && start == prefixStart {
			list.Items = append(list.Items, applyCompletionCase(headItems, effPrintOpts, false)...)
		}

		return withEdits(list, start), nil
	}

	cleanStmtSQL := repairCursorBacktickStatement(stmtSQL, localOff)

	// Prewarm missing FROM/JOIN tables on interactive completion so broken
	// statements (such as "SELECT a, |\n FROM t") still fetch schemas, and
	// capture pending refs before the first run so a fetch that finishes
	// mid-run still triggers the retry.
	pending := pendingCompletionTableRefsWithPrewarm(branchSnap, cleanStmtSQL, origOff, wait)
	items, needsTableSchema := e.runSQLCompletion(branchSnap, stmtSQL, cleanStmtSQL, origOff, localOff)
	if wait && needsTableSchema && len(pending) > 0 && waitCompletionTables(ctx, branchSnap.Store, pending) {
		snap = s.refreshSnapshotAfterTableFetch(pending)
		branchSnap, stmtSQL, localOff = completionBranchAndStatementSlice(snap, origOff)
		cleanStmtSQL = repairCursorBacktickStatement(stmtSQL, localOff)
		effPrintOpts = statementPrintOptions(branchSnap, origOff)
		items, needsTableSchema = e.runSQLCompletion(branchSnap, stmtSQL, cleanStmtSQL, origOff, localOff)
	}

	isIncomplete := needsTableSchema && hasPendingCompletionTables(branchSnap, cleanStmtSQL, origOff)
	return finalizeSQLCompletionResult(
		snap,
		items,
		headItems,
		effPrintOpts,
		prefixStart,
		origOff,
		isIncomplete,
	), nil
}

func finalizeSQLCompletionResult(
	snap *DocumentSnapshot,
	items, headItems []CompletionItem,
	effPrintOpts *formatter.PrintOptions,
	prefixStart, origOff int,
	isIncomplete bool,
) *CompletionList {
	if btOrig, inBT := inspectCursorBacktick(snap.Text, snap.Tokens, origOff); inBT {
		items = filterBacktickExpressionItems(items)
		items = applyCompletionCase(items, effPrintOpts, true)

		return attachBacktickCompletionEdits(
			finalizeCompletions(items, isIncomplete),
			snap.Text,
			snap.LineIndex,
			btOrig,
			origOff,
		)
	}

	// After a whole statement head, such as CREATE TABLE, its optional
	// keywords join the usual items, since a name may follow instead.
	items = append(items, headItems...)
	items = applyCompletionCase(items, effPrintOpts, false)

	return attachCompletionEdits(
		finalizeCompletions(items, isIncomplete),
		snap.Text,
		snap.LineIndex,
		prefixStart,
		origOff,
	)
}

func (s *Snapshot) refreshSnapshotAfterTableFetch(pending []catalog.TableRef) *DocumentSnapshot {
	for _, ref := range pending {
		s.engine.InvalidateCatalog(ref)
	}

	s.entry.mu.Lock()
	curEntry, open := s.engine.lookupEntry(s.snap.URI)
	if open && curEntry == s.entry && s.entry.version == s.snap.Version && s.entry.text == s.snap.Text && s.entry.cfg.Store == s.snap.Store {
		refreshed := s.engine.ensureEntrySnapshotLocked(s.entry)
		s.entry.mu.Unlock()
		s.engine.enforceRetainedCacheBudget(s.snap.URI)

		return refreshed
	}
	s.entry.mu.Unlock()

	return s.snap
}

func (e *Engine) runSQLCompletion(
	branchSnap *DocumentSnapshot,
	stmtSQL string,
	cleanStmtSQL string,
	origOff int,
	localOff int,
) ([]CompletionItem, bool) {
	var (
		isAtPipe      bool
		pipeItems     []CompletionItem
		pipeCols      []pipeColumnInfo
		forLoopScopes []forLoopScope
		phantomAST    *sqlir.FlatAST
		prefixStart   int
	)

	wasm.WithLock(func() {
		if pipePrefix, ok := detectPipeCompletionPrefix(stmtSQL, localOff); ok {
			isAtPipe = true
			pipeItems = e.completeAfterPipeWASM(branchSnap, pipePrefix)

			return
		}

		pipeCols = e.latestPipeStageColumnsWASM(branchSnap, stmtSQL, localOff)
		for _, frame := range slices.Backward(detectEnclosingForInQueries(stmtSQL, localOff)) {
			cols := e.analyzeForLoopQueryColumnsWASM(branchSnap, frame.query)
			forLoopScopes = append(forLoopScopes, forLoopScope{
				varName: frame.varName,
				cols:    cols,
			})
		}
		phantomAST, prefixStart = e.parsePhantomFlatASTWASM(stmtSQL, localOff)
	})
	wasm.MaybeReclaim(len(stmtSQL))

	if isAtPipe {
		return pipeItems, true
	}

	if phantomAST != nil {
		if cursorID := findPhantomIdentifierFlat(phantomAST, prefixStart); cursorID != sqlir.InvalidNode {
			return completeFromPhantomFlatAST(branchSnap, phantomAST, cursorID, stmtSQL, localOff, origOff, pipeCols, forLoopScopes)
		}
	}

	return completeTokenFallback(branchSnap, stmtSQL, cleanStmtSQL, origOff, localOff, pipeCols, forLoopScopes)
}

func pendingCompletionTableRefs(snap *DocumentSnapshot, stmtSQL string, origOff int) []catalog.TableRef {
	return pendingCompletionTableRefsWithPrewarm(snap, stmtSQL, origOff, false)
}

func pendingCompletionTableRefsWithPrewarm(snap *DocumentSnapshot, stmtSQL string, origOff int, prewarmMisses bool) []catalog.TableRef {
	if snap == nil || snap.Store == nil || stmtSQL == "" {
		return nil
	}

	defProj, defDS := storeDefaultProjectDataset(snap)
	refs := extractTableRefsFromTokensWithTemps(stmtSQL, defProj, defDS, snapshotTempTableNamesAt(snap, origOff))
	var pending []catalog.TableRef
	for _, ref := range refs {
		if prewarmMisses && !snap.Store.IsPending(ref) {
			if _, ok := snap.Store.PeekTable(ref); !ok {
				_, _ = snap.Store.GetTable(ref)
			}
		}

		if snap.Store.IsPending(ref) {
			pending = append(pending, ref)
		}
	}

	return pending
}

func snapshotTempTableNamesAt(snap *DocumentSnapshot, origOff int) map[string]struct{} {
	active := activeTempTablesAt(snap, origOff)
	if len(active) == 0 {
		return nil
	}

	temps := make(map[string]struct{}, len(active))
	for _, tt := range active {
		if (tt.IsTemp || (tt.Meta != nil && tt.Meta.IsTemp)) && tt.Ref.Table != "" {
			temps[strings.ToLower(tt.Ref.Table)] = struct{}{}
		}
	}

	return temps
}

func hasPendingCompletionTables(snap *DocumentSnapshot, stmtSQL string, origOff int) bool {
	return len(pendingCompletionTableRefs(snap, stmtSQL, origOff)) > 0
}

// waitCompletionTables waits, up to completionFetchWaitTimeout in all, for
// the tables that were pending, and reports whether any of them is now
// available. A table whose fetch already completed counts at once.
func waitCompletionTables(ctx context.Context, store *catalog.Store, pending []catalog.TableRef) bool {
	if len(pending) == 0 || store == nil {
		return false
	}

	resolvedAny := false
	deadline := time.Now().Add(completionFetchWaitTimeout)
	for _, ref := range pending {
		rem := time.Until(deadline)
		if rem <= 0 {
			break
		}

		if _, ok := store.WaitForTable(ctx, ref, rem); ok {
			resolvedAny = true
		}
	}

	return resolvedAny
}

func tokenAtPrev(tokens []syntax.Token, off int) (syntax.Token, bool) {
	if off <= 0 {
		return syntax.Token{}, false
	}

	tok, _, ok := syntax.TokenAt(tokens, off-1)

	return tok, ok
}

func isRawOrCommentToken(tok syntax.Token) bool {
	return tok.Mode == syntax.ModeJinjaRaw ||
		tok.Kind == syntax.TokenComment ||
		tok.Kind == syntax.TokenJinjaComment
}

func isRawOrCommentCursor(tokens []syntax.Token, off int) bool {
	tokAt, _, hasAt := syntax.TokenAt(tokens, off)
	tokPrev, hasPrev := tokenAtPrev(tokens, off)

	if hasAt && isRawOrCommentToken(tokAt) {
		return true
	}

	if hasPrev && tokPrev.Mode == syntax.ModeJinjaRaw {
		return true
	}

	if !hasAt && hasPrev && isRawOrCommentToken(tokPrev) {
		return true
	}

	if hasAt && tokAt.Kind == syntax.TokenNewline && hasPrev && tokPrev.Kind == syntax.TokenComment {
		return true
	}

	return false
}

func cursorJinjaMode(tokens []syntax.Token, off int) (bool, syntax.ScannerMode) {
	if tokAt, _, ok := syntax.TokenAt(tokens, off); ok {
		if (tokAt.Mode == syntax.ModeJinjaExpr || tokAt.Mode == syntax.ModeJinjaTag) &&
			tokAt.Kind != syntax.TokenJinjaExprOpen && tokAt.Kind != syntax.TokenJinjaBlockOpen {
			return true, tokAt.Mode
		}
	}

	if tokPrev, ok := tokenAtPrev(tokens, off); ok {
		if (tokPrev.Mode == syntax.ModeJinjaExpr || tokPrev.Mode == syntax.ModeJinjaTag) &&
			tokPrev.Kind != syntax.TokenJinjaExprClose && tokPrev.Kind != syntax.TokenJinjaBlockClose {
			return true, tokPrev.Mode
		}
	}

	return false, syntax.ModeSQL
}

func completeJinjaMode(src string, tokens []syntax.Token, off int, mode syntax.ScannerMode) []CompletionItem {
	if isAfterLoopDot(src, tokens, off) {
		return loopPropertyCompletions()
	}

	if mode == syntax.ModeJinjaTag && isJinjaTagKeywordPosition(tokens, off) {
		return jinjaTagKeywordCompletions()
	}

	items := make([]CompletionItem, 0, 32)
	for name, doc := range dbtSymbolDocs {
		items = append(items, CompletionItem{
			Label:         name,
			Kind:          CompletionKindFunction,
			Detail:        "dbt / Jinja2",
			Documentation: &MarkupContent{Kind: "markdown", Value: doc},
			SortText:      "0_" + name,
		})
	}

	for _, name := range []string{"execute", "adapter", "exceptions", "log", "schema", "database"} {
		items = append(items, CompletionItem{
			Label:    name,
			Kind:     CompletionKindVariable,
			Detail:   "dbt context",
			SortText: "1_" + name,
		})
	}

	for _, sym := range scanJinjaSymbols(src, tokens) {
		if sym.nameStart >= off && sym.kindLabel == "set" {
			continue
		}

		kind := CompletionKindVariable
		if sym.kindLabel == "macro" {
			kind = CompletionKindFunction
		}

		items = append(items, CompletionItem{
			Label:    sym.name,
			Kind:     kind,
			Detail:   "local " + sym.kindLabel,
			SortText: "0_" + sym.name,
		})
	}

	return items
}

func isAfterLoopDot(src string, tokens []syntax.Token, off int) bool {
	idx := tokenIndexBeforeOffset(tokens, off)
	if idx < 0 {
		return false
	}

	if tokens[idx].Kind == syntax.TokenJinjaIdent {
		idx--
	}

	for idx >= 0 && tokens[idx].IsTrivia() {
		idx--
	}

	if idx < 1 || tokens[idx].Kind != syntax.TokenJinjaPunct || tokens[idx].Text(src) != "." {
		return false
	}

	idx--
	for idx >= 0 && tokens[idx].IsTrivia() {
		idx--
	}

	return idx >= 0 && tokens[idx].Kind == syntax.TokenJinjaIdent && tokens[idx].Text(src) == "loop"
}

func isJinjaTagKeywordPosition(tokens []syntax.Token, off int) bool {
	idx := tokenIndexBeforeOffset(tokens, off)
	if idx >= 0 && (tokens[idx].Kind == syntax.TokenJinjaIdent || tokens[idx].Kind == syntax.TokenJinjaTagKeyword) {
		idx--
	}

	for idx >= 0 && tokens[idx].IsTrivia() {
		idx--
	}

	return idx >= 0 && tokens[idx].Kind == syntax.TokenJinjaBlockOpen
}

func tokenIndexBeforeOffset(tokens []syntax.Token, off int) int {
	for i, tok := range slices.Backward(tokens) {
		if int(tok.Start) < off {
			return i
		}
	}

	return -1
}

func loopPropertyCompletions() []CompletionItem {
	props := []string{
		"index", "index0", "revindex", "revindex0",
		"first", "last", "length", "cycle",
		"depth", "depth0", "previtem", "nextitem", "changed",
	}

	items := make([]CompletionItem, 0, len(props))
	for _, p := range props {
		items = append(items, CompletionItem{
			Label:    p,
			Kind:     CompletionKindProperty,
			Detail:   "Jinja2 loop property",
			SortText: "0_" + p,
		})
	}

	return items
}

func jinjaTagKeywordCompletions() []CompletionItem {
	tags := []string{
		"if", "elif", "else", "endif", "for", "endfor",
		"set", "endset", "macro", "endmacro", "call", "endcall",
		"do", "raw", "endraw", "block", "endblock", "with", "endwith",
		"filter", "endfilter",
	}

	items := make([]CompletionItem, 0, len(tags))
	for _, t := range tags {
		items = append(items, CompletionItem{
			Label:    t,
			Kind:     CompletionKindKeyword,
			Detail:   "Jinja2 tag",
			SortText: "0_" + t,
		})
	}

	return items
}

func completionBranchAndStatementSlice(snap *DocumentSnapshot, origOff int) (*DocumentSnapshot, string, int) {
	if br, inBranch := findBranchAtOffset(snap.Branches, origOff); inBranch {
		brProj := syntax.ProjectBranch(snap.Text, snap.Tokens, br)
		branchSnap := *snap
		branchSnap.Projected = brProj
		stmtSQL, localOff := completionStatementSlice(&branchSnap, origOff)

		return &branchSnap, stmtSQL, localOff
	}

	stmtSQL, localOff := completionStatementSlice(snap, origOff)

	return snap, stmtSQL, localOff
}

// projectedStatementSpans returns the statement spans of
// snap.Projected.SQL. The analysis pass already split that text, so a
// request reuses its spans; a copy whose Projected is another text, such as
// a Jinja branch, is split afresh. Callers must not modify the result.
func projectedStatementSpans(snap *DocumentSnapshot) []syntax.StatementSpan {
	if snap.split.spans != nil && snap.split.sql == snap.Projected.SQL {
		return snap.split.spans
	}

	return syntax.SplitStatements(snap.Projected.SQL, nil)
}

func completionStatementSlice(snap *DocumentSnapshot, origOff int) (stmtSQL string, localOff int) {
	shadowOff := snap.Projected.OffsetMap.OrigByteToShadow(origOff)
	spans := projectedStatementSpans(snap)

	for i, sp := range spans {
		endLimit := sp.End
		if !sp.HasSemicolon {
			if i+1 < len(spans) {
				endLimit = spans[i+1].Start
			} else {
				endLimit = len(snap.Projected.SQL)
			}
		}

		if shadowOff >= sp.Start && shadowOff <= endLimit {
			sliceEnd := max(sp.End, shadowOff)
			return snap.Projected.SQL[sp.Start:sliceEnd], shadowOff - sp.Start
		}
	}

	return "", 0
}

func detectPipeCompletionPrefix(stmtSQL string, localOff int) (string, bool) {
	if localOff <= 0 || localOff > len(stmtSQL) {
		return "", false
	}

	prefixTokens := syntax.Scan(stmtSQL[:localOff])
	i := len(prefixTokens) - 1
	if i >= 0 && prefixTokens[i].Kind == syntax.TokenIdent {
		i--
	}

	for i >= 0 && prefixTokens[i].IsTrivia() {
		i--
	}

	if i >= 0 && prefixTokens[i].Kind == syntax.TokenOperator && prefixTokens[i].Text(stmtSQL[:localOff]) == "|>" {
		return stmtSQL[:prefixTokens[i].Start], true
	}

	return "", false
}

func (e *Engine) latestPipeStageColumnsWASM(snap *DocumentSnapshot, stmtSQL string, localOff int) []pipeColumnInfo {
	if localOff <= 0 || localOff > len(stmtSQL) {
		return nil
	}

	toks := syntax.Scan(stmtSQL[:localOff])
	if pipeStart, ok := findLastPipeOperatorAtCursorDepth(stmtSQL[:localOff], toks); ok {
		return e.analyzePipePrefixColumnsWASM(snap, stmtSQL[:pipeStart])
	}

	return nil
}

func findLastPipeOperatorAtCursorDepth(sql string, toks []syntax.Token) (int, bool) {
	depth := 0
	for _, tok := range slices.Backward(toks) {
		if tok.Kind == syntax.TokenPunct {
			switch tok.Text(sql) {
			case ")", "]":
				depth++
			case "(", "[":
				depth--
				if depth < 0 {
					return -1, false
				}
			}

			continue
		}

		if depth == 0 && tok.Kind == syntax.TokenOperator && tok.Text(sql) == "|>" {
			return int(tok.Start), true
		}
	}

	return -1, false
}

func (e *Engine) completeAfterPipeWASM(snap *DocumentSnapshot, pipePrefix string) []CompletionItem {
	cols := e.analyzePipePrefixColumnsWASM(snap, pipePrefix)
	items := make([]CompletionItem, 0, len(cols)+len(pipeOperatorKeywords))

	for i, c := range cols {
		var ld *CompletionItemLabelDetails
		if c.typ != "" {
			ld = &CompletionItemLabelDetails{Description: c.typ}
		}

		items = append(items, CompletionItem{
			Label:        c.name,
			LabelDetails: ld,
			Kind:         CompletionKindField,
			Detail:       c.typ,
			SortText:     fmt.Sprintf("0_%03d_%s", i, c.name),
		})
	}

	for _, kw := range pipeOperatorKeywords {
		items = append(items, CompletionItem{
			Label:    kw,
			Kind:     CompletionKindKeyword,
			Detail:   "Pipe operator",
			SortText: "1_" + kw,
		})
	}

	return items
}

var pipeOperatorKeywords = []string{
	"AGGREGATE", "AS", "ASSERT", "CALL", "DESCRIBE", "DISTINCT", "DROP",
	"EXTEND", "FORK", "IF", "INNER JOIN", "JOIN", "LEFT JOIN", "LIMIT",
	"LOG", "ORDER BY", "PIVOT", "RENAME", "SELECT", "SET", "STATIC_DESCRIBE",
	"TABLESAMPLE", "TEE", "UNPIVOT", "WHERE", "WINDOW", "WITH",
}

type pipeColumnInfo struct {
	name   string
	typ    string
	fields []catalog.ColumnMeta
}

type forLoopFrame struct {
	varName string
	query   string
}

type forLoopScope struct {
	varName string
	cols    []pipeColumnInfo
}

func (e *Engine) analyzePipePrefixColumnsWASM(snap *DocumentSnapshot, prefixSQL string) []pipeColumnInfo {
	if strings.TrimSpace(prefixSQL) == "" {
		return nil
	}

	if cols, ok := e.parseAndAnalyzePipePrefixColsWASM(snap, prefixSQL); ok {
		return cols
	}

	for _, candidate := range repairUnclosedPipePrefixSQL(prefixSQL) {
		if cols, ok := e.parseAndAnalyzePipePrefixColsWASM(snap, candidate); ok {
			return cols
		}
	}

	return nil
}

func (e *Engine) parseAndAnalyzePipePrefixColsWASM(snap *DocumentSnapshot, prefixSQL string) ([]pipeColumnInfo, bool) {
	out, stmt, err := e.parseSingleStatementWASM(prefixSQL)
	if err != nil || isNilNode(stmt) {
		return nil, false
	}
	defer runtime.KeepAlive(out)

	sa, err := sqlir.NewScriptAnalyzer(snap.Store, e.analyzerOpts, sqlir.ScriptAnalyzerOptions{})
	if err != nil {
		return nil, false
	}
	defer runtime.KeepAlive(sa)

	sa.ReplayOverlay(snap.DeclaredVars, snap.TempTables, snap.Routines)

	resOut, aErr := googlesql.AnalyzeStatementFromParserAST(
		stmt,
		sa.AnalyzerOptions(),
		prefixSQL,
		sa.Catalog().GoogleSQLCatalog(),
		sa.TypeFactory(),
	)
	if aErr != nil || resOut == nil {
		return nil, false
	}
	defer runtime.KeepAlive(resOut)

	rs, rErr := resOut.ResolvedStatement()
	if rErr != nil || isNilNode(rs) {
		return nil, false
	}

	cols := extractPipeOutputColumns(rs)

	return cols, len(cols) > 0
}

func repairUnclosedPipePrefixSQL(prefixSQL string) []string {
	toks := syntax.Scan(prefixSQL)
	var openOffsets []int
	var openNonTriviaIdx []int
	nonTrivia := make([]syntax.Token, 0, len(toks))

	for _, tok := range toks {
		if tok.IsTrivia() {
			continue
		}
		idx := len(nonTrivia)
		nonTrivia = append(nonTrivia, tok)
		if tok.Kind == syntax.TokenPunct {
			switch tok.Text(prefixSQL) {
			case "(":
				openOffsets = append(openOffsets, int(tok.Start))
				openNonTriviaIdx = append(openNonTriviaIdx, idx)
			case ")":
				if len(openOffsets) > 0 {
					openOffsets = openOffsets[:len(openOffsets)-1]
					openNonTriviaIdx = openNonTriviaIdx[:len(openNonTriviaIdx)-1]
				}
			}
		}
	}

	if len(openOffsets) == 0 {
		return nil
	}

	var candidates []string
	lastOpen := openOffsets[len(openOffsets)-1]
	lastOpenTokIdx := openNonTriviaIdx[len(openNonTriviaIdx)-1]

	// CTE body: WITH ..., c AS (FROM ... |> ...
	if cteName, ok := enclosingCTENameBeforeOpenParen(prefixSQL, nonTrivia, lastOpenTokIdx); ok {
		//nolint:unqueryvet // probe CTE output schema for pipe completion
		candidates = append(candidates, prefixSQL+strings.Repeat(")", len(openOffsets))+"\nSELECT * FROM "+cteName)
	}

	// Standalone inner query inside (...):
	if inner := strings.TrimSpace(prefixSQL[lastOpen+1:]); inner != "" {
		if withPrefix := withClausePrefixBefore(prefixSQL, nonTrivia, lastOpenTokIdx); withPrefix != "" && !startsWithIdent(inner, "WITH") {
			candidates = append(candidates, withPrefix+"\n"+inner)
		}
		candidates = append(candidates, inner)
	}

	return candidates
}

func startsWithIdent(sql, kw string) bool {
	for _, tok := range syntax.Scan(sql) {
		if tok.IsTrivia() {
			continue
		}

		return tok.Kind == syntax.TokenIdent && strings.EqualFold(tok.Text(sql), kw)
	}

	return false
}

func withClausePrefixBefore(sql string, nonTrivia []syntax.Token, beforeTokIdx int) string {
	withIdx := findEnclosingWithTokIdx(sql, nonTrivia, beforeTokIdx)
	if withIdx < 0 {
		return ""
	}

	i := withIdx + 1
	if i < beforeTokIdx && nonTrivia[i].Kind == syntax.TokenIdent && strings.EqualFold(nonTrivia[i].Text(sql), "RECURSIVE") {
		i++
	}

	lastCTEEnd := -1
	for i < beforeTokIdx {
		endTokIdx, endByte, ok := scanOneCompletedCTE(sql, nonTrivia, i, beforeTokIdx)
		if !ok {
			break
		}
		lastCTEEnd = endByte
		i = endTokIdx + 1
		if i < beforeTokIdx && nonTrivia[i].Kind == syntax.TokenPunct && nonTrivia[i].Text(sql) == "," {
			i++
			continue
		}
		break
	}

	if lastCTEEnd <= int(nonTrivia[withIdx].Start) {
		return ""
	}

	return sql[nonTrivia[withIdx].Start:lastCTEEnd]
}

func findEnclosingWithTokIdx(sql string, nonTrivia []syntax.Token, beforeTokIdx int) int {
	depth := 0
	for i := beforeTokIdx - 1; i >= 0; i-- {
		tok := nonTrivia[i]
		if tok.Kind == syntax.TokenPunct {
			switch tok.Text(sql) {
			case ")", "]":
				depth++
			case "(", "[":
				depth--
				if depth < 0 {
					return -1
				}
			}

			continue
		}

		if depth == 0 && tok.Kind == syntax.TokenIdent && strings.EqualFold(tok.Text(sql), "WITH") {
			if i+1 < beforeTokIdx && nonTrivia[i+1].Kind == syntax.TokenIdent {
				return i
			}
		}
	}

	return -1
}

func scanOneCompletedCTE(sql string, nonTrivia []syntax.Token, startIdx, limitIdx int) (closeTokIdx, closeByte int, ok bool) {
	i := startIdx
	if i >= limitIdx || (nonTrivia[i].Kind != syntax.TokenIdent && nonTrivia[i].Kind != syntax.TokenBacktickIdent) {
		return 0, 0, false
	}
	i++

	if i < limitIdx && nonTrivia[i].Kind == syntax.TokenPunct && nonTrivia[i].Text(sql) == "(" {
		endColList := skipBalancedParensBefore(sql, nonTrivia, i, limitIdx)
		if endColList < 0 {
			return 0, 0, false
		}
		i = endColList + 1
	}

	if i >= limitIdx || nonTrivia[i].Kind != syntax.TokenIdent || !strings.EqualFold(nonTrivia[i].Text(sql), "AS") {
		return 0, 0, false
	}
	i++

	if i >= limitIdx || nonTrivia[i].Kind != syntax.TokenPunct || nonTrivia[i].Text(sql) != "(" {
		return 0, 0, false
	}

	closeIdx := skipBalancedParensBefore(sql, nonTrivia, i, limitIdx)
	if closeIdx < 0 {
		return 0, 0, false
	}

	return closeIdx, int(nonTrivia[closeIdx].End), true
}

func skipBalancedParensBefore(sql string, nonTrivia []syntax.Token, openIdx, limitIdx int) int {
	depth := 0
	for i := openIdx; i < limitIdx; i++ {
		if nonTrivia[i].Kind != syntax.TokenPunct {
			continue
		}
		switch nonTrivia[i].Text(sql) {
		case "(":
			depth++
		case ")":
			depth--
			if depth == 0 {
				return i
			}
		}
	}

	return -1
}

func enclosingCTENameBeforeOpenParen(sql string, nonTrivia []syntax.Token, openIdx int) (string, bool) {
	if openIdx < 2 {
		return "", false
	}

	if nonTrivia[openIdx-1].Kind != syntax.TokenIdent || !strings.EqualFold(nonTrivia[openIdx-1].Text(sql), "AS") {
		return "", false
	}

	nameIdx := openIdx - 2
	if nonTrivia[nameIdx].Kind == syntax.TokenPunct && nonTrivia[nameIdx].Text(sql) == ")" {
		depth := 1
		nameIdx--
		for nameIdx >= 0 && depth > 0 {
			if nonTrivia[nameIdx].Kind == syntax.TokenPunct {
				switch nonTrivia[nameIdx].Text(sql) {
				case ")":
					depth++
				case "(":
					depth--
				}
			}
			nameIdx--
		}
	}

	if nameIdx < 0 || (nonTrivia[nameIdx].Kind != syntax.TokenIdent && nonTrivia[nameIdx].Kind != syntax.TokenBacktickIdent) {
		return "", false
	}

	return nonTrivia[nameIdx].Text(sql), true
}

func extractPipeOutputColumns(rs googlesql.ResolvedStatementNode) []pipeColumnInfo {
	switch s := rs.(type) {
	case *googlesql.ResolvedQueryStmt:
		outCols, _ := s.OutputColumnList()
		return convertResolvedOutputColumns(outCols)
	case *googlesql.ResolvedCreateTableAsSelectStmt:
		outCols, _ := s.OutputColumnList()
		return convertResolvedOutputColumns(outCols)
	case *googlesql.ResolvedCreateViewStmt:
		outCols, _ := s.OutputColumnList()
		return convertResolvedOutputColumns(outCols)
	case *googlesql.ResolvedCreateMaterializedViewStmt:
		outCols, _ := s.OutputColumnList()
		return convertResolvedOutputColumns(outCols)
	case *googlesql.ResolvedGeneralizedQueryStmt:
		schema, _ := s.OutputSchema()
		if !isNilNode(schema) {
			outCols, _ := schema.OutputColumnList()
			return convertResolvedOutputColumns(outCols)
		}
	case *googlesql.ResolvedSubpipelineStmt:
		schema, _ := s.OutputSchema()
		if !isNilNode(schema) {
			outCols, _ := schema.OutputColumnList()
			return convertResolvedOutputColumns(outCols)
		}
	case *googlesql.ResolvedStatementWithPipeOperatorsStmt:
		inner, _ := s.Statement()
		return extractPipeOutputColumns(inner)
	default:
	}

	return nil
}

func detectEnclosingForInQueries(stmtSQL string, localOff int) []forLoopFrame {
	if localOff <= 0 || localOff > len(stmtSQL) {
		return nil
	}

	sub := stmtSQL[:localOff]
	nt := tokscan.NonTrivia(syntax.Scan(sub))

	var stack []forLoopFrame
	for i := 0; i < len(nt); i++ {
		if nt[i].Kind != syntax.TokenIdent || !strings.EqualFold(nt[i].Text(sub), "FOR") {
			continue
		}

		if i > 0 && nt[i-1].Kind == syntax.TokenIdent && strings.EqualFold(nt[i-1].Text(sub), "END") {
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}

			continue
		}

		if vName, query, nextIdx, matched := parseForInLoopHeader(sub, nt, i); matched {
			stack = append(stack, forLoopFrame{varName: vName, query: query})
			i = nextIdx
		}
	}

	return stack
}

func parseForInLoopHeader(sub string, nt []syntax.Token, i int) (varName, query string, nextIdx int, ok bool) {
	if i+3 >= len(nt) {
		return "", "", i, false
	}
	if (nt[i+1].Kind != syntax.TokenIdent && nt[i+1].Kind != syntax.TokenBacktickIdent) ||
		nt[i+2].Kind != syntax.TokenIdent || !strings.EqualFold(nt[i+2].Text(sub), "IN") ||
		nt[i+3].Kind != syntax.TokenPunct || nt[i+3].Text(sub) != "(" {
		return "", "", i, false
	}

	depth := 1
	j := i + 4
	for j < len(nt) && depth > 0 {
		if nt[j].Kind == syntax.TokenPunct {
			switch nt[j].Text(sub) {
			case "(":
				depth++
			case ")":
				depth--
			}
		}
		j++
	}

	if depth != 0 || j >= len(nt) || nt[j].Kind != syntax.TokenIdent || !strings.EqualFold(nt[j].Text(sub), "DO") {
		return "", "", i, false
	}

	vName := strings.Trim(nt[i+1].Text(sub), "`")
	qStart := int(nt[i+3].End)
	qEnd := int(nt[j-1].Start)
	if qEnd <= qStart {
		return "", "", i, false
	}

	return vName, sub[qStart:qEnd], j, true
}

func (e *Engine) analyzeForLoopQueryColumnsWASM(snap *DocumentSnapshot, querySQL string) []pipeColumnInfo {
	if cols, ok := e.parseAndAnalyzePipePrefixColsWASM(snap, querySQL); ok {
		return cols
	}

	// Fallback: parse query AST and extract explicit/implicit SELECT aliases.
	out, stmt, err := e.parseSingleStatementWASM(querySQL)
	if err != nil || isNilNode(stmt) {
		return nil
	}
	defer runtime.KeepAlive(out)

	toks, mask := syntax.ScanWithFlags(querySQL)
	flat, flatErr := sqlir.ExtractFlatASTLocked(querySQL, stmt, toks, mask)
	if flatErr != nil || flat == nil {
		return nil
	}

	qID := flat.ChildByKind(0, googlesql.ASTNodeKindAstQuery)
	if qID == sqlir.InvalidNode {
		return nil
	}

	names := extractSelectAliasesFromFlatQuery(flat, qID)
	cols := make([]pipeColumnInfo, 0, len(names))
	for _, nm := range names {
		cols = append(cols, pipeColumnInfo{name: nm})
	}

	return cols
}

func convertResolvedOutputColumns(outCols []*googlesql.ResolvedOutputColumn) []pipeColumnInfo {
	overlayCols := make([]catalog.OverlayColumn, 0, len(outCols))
	typeStrings := make([]string, 0, len(outCols))
	for _, oc := range outCols {
		if isNilNode(oc) {
			continue
		}
		name, _ := oc.Name()
		if name == "" {
			continue
		}
		rc, _ := oc.Column()
		var tp googlesql.Googlesql_TypeNode
		if !isNilNode(rc) {
			tp, _ = rc.Type()
		}
		overlayCols = append(overlayCols, catalog.OverlayColumn{Name: name, Type: tp})
		typeStrings = append(typeStrings, formatGoogleSQLType(tp))
	}

	if len(overlayCols) == 0 {
		return nil
	}

	schema := catalog.NewOverlayTableMeta(catalog.TableRef{}, overlayCols, false).Schema
	cols := make([]pipeColumnInfo, len(overlayCols))
	for i, cm := range schema {
		typ := typeStrings[i]
		if typ == "" {
			typ = cm.SQLType()
		}
		cols[i] = pipeColumnInfo{
			name:   cm.Name,
			typ:    typ,
			fields: cm.Fields,
		}
	}

	return cols
}

// repairCursorBacktickStatement closes an unmatched backtick at localOff in
// stmtSQL so token-based table discovery and fallback scanning can see clauses
// (such as "FROM `p.d.t` AS s") that follow the cursor on the same line.
func repairCursorBacktickStatement(stmtSQL string, localOff int) string {
	bt, ok := inspectCursorBacktick(stmtSQL, nil, localOff)
	if !ok || !bt.unclosed {
		return stmtSQL
	}

	if spliced, _, valid := spliceBacktickPhantomSQL(stmtSQL, bt); valid {
		return spliced
	}

	return stmtSQL[:localOff] + "`" + stmtSQL[localOff:]
}

func spliceBacktickPhantomSQL(stmtSQL string, bt cursorBacktick) (spliced string, targetStart int, ok bool) {
	cursorTok := "`" + phantomCursorIdent + "`"
	if strings.IndexByte(bt.inner, '.') >= 0 {
		segs, valid := splitExpressionBacktickPath(bt.inner)
		if !valid {
			return "", 0, false
		}

		lead := quoteBacktickPathSegments(segs) + "."
		spliced = stmtSQL[:bt.open] + lead + cursorTok + stmtSQL[bt.close:]

		return spliced, bt.open + len(lead), true
	}

	spliced = stmtSQL[:bt.open] + cursorTok + stmtSQL[bt.close:]

	return spliced, bt.open, true
}

func splicePhantomCursorSQL(stmtSQL string, localOff int) (spliced string, targetStart int, ok bool) {
	if localOff < 0 || localOff > len(stmtSQL) {
		return "", 0, false
	}

	if bt, inBT := inspectCursorBacktick(stmtSQL, nil, localOff); inBT {
		return spliceBacktickPhantomSQL(stmtSQL, bt)
	}

	prefixStart := localOff
	for prefixStart > 0 && isIdentChar(stmtSQL[prefixStart-1]) {
		prefixStart--
	}

	return stmtSQL[:prefixStart] + phantomCursorIdent + stmtSQL[localOff:], prefixStart, true
}

func (e *Engine) parsePhantomFlatASTWASM(
	stmtSQL string,
	localOff int,
) (*sqlir.FlatAST, int) {
	spliced, baseTargetStart, ok := splicePhantomCursorSQL(stmtSQL, localOff)
	if !ok {
		return nil, 0
	}

	targetStart := baseTargetStart
	out, astStmt, parseErr := e.parseSingleStatementWASM(spliced)
	if parseErr != nil || isNilNode(astStmt) {
		repaired, edits, changed := repairSQLForAST(spliced)
		if !changed {
			return nil, 0
		}

		out, astStmt, parseErr = e.parseSingleStatementWASM(repaired)
		if parseErr != nil || isNilNode(astStmt) {
			return nil, 0
		}
		spliced = repaired
		targetStart = mapOrigToRepaired(baseTargetStart, edits)
	}
	defer runtime.KeepAlive(out)

	toks, mask := syntax.ScanWithFlags(spliced)
	flatAST, err := sqlir.ExtractFlatASTLocked(spliced, astStmt, toks, mask)
	if err != nil || flatAST == nil {
		return nil, 0
	}

	return flatAST, targetStart
}

func findPhantomIdentifierFlat(flat *sqlir.FlatAST, targetStart int) uint32 {
	if flat == nil {
		return sqlir.InvalidNode
	}

	for i := uint32(0); int(i) < len(flat.Nodes); i++ {
		if flat.Kind(i) != googlesql.ASTNodeKindAstIdentifier {
			continue
		}

		if flat.IdentName(i) != phantomCursorIdent {
			continue
		}

		if s, _, hasLoc := flat.NodeSpan(i); hasLoc && (s == targetStart || s+1 == targetStart) {
			return i
		}
	}

	return sqlir.InvalidNode
}

func completeTokenFallback(
	snap *DocumentSnapshot,
	stmtSQL string,
	cleanStmtSQL string,
	origOff int,
	localOff int,
	pipeCols []pipeColumnInfo,
	forLoopScopes []forLoopScope,
) ([]CompletionItem, bool) {
	if bt, inBT := inspectCursorBacktick(stmtSQL, nil, localOff); inBT {
		if localOff > 0 && localOff <= len(stmtSQL) {
			if ptCtx, ok := detectPostTableFromTokens(stmtSQL[:localOff]); ok {
				return completePostTableContext(ptCtx), false
			}
		}

		return completeBacktickTokenFallback(snap, stmtSQL, cleanStmtSQL, bt, origOff, pipeCols, forLoopScopes), true
	}

	prefix := ""
	if localOff > 0 && localOff <= len(stmtSQL) {
		prefix = stmtSQL[:localOff]
	}

	if items, ok := completeQualifiedFromTokens(snap, cleanStmtSQL, prefix, origOff, forLoopScopes); ok {
		return items, true
	}

	if isAfterTableKeyword(prefix) {
		return completeTablePathsFlat(snap, nil, nil, origOff), false
	}

	if ptCtx, ok := detectPostTableFromTokens(prefix); ok {
		return completePostTableContext(ptCtx), false
	}

	var items []CompletionItem
	for _, c := range pipeCols {
		var ld *CompletionItemLabelDetails
		if c.typ != "" {
			ld = &CompletionItemLabelDetails{Description: c.typ}
		}

		items = append(items, CompletionItem{
			Label:        c.name,
			LabelDetails: ld,
			Kind:         CompletionKindField,
			Detail:       c.typ,
			SortText:     "0_" + c.name,
		})
	}

	items = appendTokenFallbackTableColumns(items, snap, cleanStmtSQL, origOff, pipeCols)
	items = append(items, completeWithExprVarsFromTokens(prefix)...)
	items = append(items, completeVariablesAndFunctions(snap, origOff)...)
	items = append(items, clauseKeywordCompletions()...)

	return items, true
}

func completeWithExprVarsFromTokens(sqlPrefix string) []CompletionItem {
	names := collectWithExprVarNamesFromTokens(sqlPrefix)
	if len(names) == 0 {
		return nil
	}

	items := make([]CompletionItem, 0, len(names))
	for _, name := range names {
		items = append(items, CompletionItem{
			Label:    name,
			Kind:     CompletionKindVariable,
			Detail:   "WITH expression variable",
			SortText: "0_" + name,
		})
	}

	return items
}

func collectWithExprVarNamesFromTokens(sqlPrefix string) []string {
	if sqlPrefix == "" {
		return nil
	}

	nonTrivia := tokscan.NonTrivia(syntax.Scan(sqlPrefix))
	if len(nonTrivia) == 0 {
		return nil
	}

	stack := collectOpenWithExprFrames(sqlPrefix, nonTrivia)
	if len(stack) == 0 {
		return nil
	}

	var names []string
	seen := make(map[string]struct{})
	for _, startIdx := range slices.Backward(stack) {
		names = extractWithFrameVarNames(sqlPrefix, nonTrivia, startIdx, seen, names)
	}

	return names
}

func collectOpenWithExprFrames(sqlPrefix string, nonTrivia []syntax.Token) []int {
	type withFrame struct {
		startTokIdx int
		depth       int
	}

	var stack []withFrame
	depth := 0
	for i, tok := range nonTrivia {
		if tok.Kind != syntax.TokenPunct {
			continue
		}

		switch tok.Text(sqlPrefix) {
		case "(", "[":
			depth++
			if tok.Text(sqlPrefix) == "(" && i > 0 && nonTrivia[i-1].Kind == syntax.TokenIdent &&
				strings.EqualFold(nonTrivia[i-1].Text(sqlPrefix), "WITH") {
				stack = append(stack, withFrame{startTokIdx: i + 1, depth: depth})
			}
		case ")", "]":
			if len(stack) > 0 && stack[len(stack)-1].depth == depth {
				stack = stack[:len(stack)-1]
			}
			if depth > 0 {
				depth--
			}
		}
	}

	starts := make([]int, len(stack))
	for i, f := range stack {
		starts[i] = f.startTokIdx
	}

	return starts
}

func extractWithFrameVarNames(
	sqlPrefix string,
	nonTrivia []syntax.Token,
	startTokIdx int,
	seen map[string]struct{},
	names []string,
) []string {
	relDepth := 0
	itemStart := startTokIdx
	for i := startTokIdx; i < len(nonTrivia); i++ {
		tok := nonTrivia[i]
		if tok.Kind != syntax.TokenPunct {
			continue
		}

		switch tok.Text(sqlPrefix) {
		case "(", "[":
			relDepth++
		case ")", "]":
			if relDepth > 0 {
				relDepth--
			}
		case ",":
			if relDepth == 0 {
				names = appendWithItemVarName(sqlPrefix, nonTrivia, itemStart, i, seen, names)
				itemStart = i + 1
			}
		}
	}

	return names
}

func appendWithItemVarName(
	sqlPrefix string,
	nonTrivia []syntax.Token,
	itemStart, commaIdx int,
	seen map[string]struct{},
	names []string,
) []string {
	if commaIdx-itemStart < 3 ||
		nonTrivia[itemStart+1].Kind != syntax.TokenIdent ||
		!strings.EqualFold(nonTrivia[itemStart+1].Text(sqlPrefix), "AS") {
		return names
	}

	name, ok := tokscan.IdentValue(sqlPrefix, nonTrivia[itemStart])
	if !ok {
		return names
	}

	lower := strings.ToLower(name)
	if _, dup := seen[lower]; !dup {
		seen[lower] = struct{}{}
		names = append(names, name)
	}

	return names
}

func appendTokenFallbackTableColumns(
	items []CompletionItem,
	snap *DocumentSnapshot,
	cleanStmtSQL string,
	origOff int,
	pipeCols []pipeColumnInfo,
) []CompletionItem {
	if len(pipeCols) > 0 || snap == nil {
		return items
	}

	if len(snap.TempTables) > 0 {
		for _, t := range statementTablesFromTokens(cleanStmtSQL, nil) {
			if len(t.parts) == 1 || (len(t.parts) == 2 && strings.EqualFold(t.parts[0], "_SESSION")) {
				if meta := lookupTableMetaByPartsAt(snap, t.parts, origOff); meta != nil && meta.IsTemp {
					items = append(items, completeColumnsOfTableMeta(meta, nil)...)
				}
			}
		}
	}

	if snap.Store == nil {
		return items
	}

	defProj, defDS := storeDefaultProjectDataset(snap)
	for _, ref := range extractTableRefsFromTokensWithTemps(cleanStmtSQL, defProj, defDS, snapshotTempTableNamesAt(snap, origOff)) {
		if meta, ok := snap.Store.GetTable(ref); ok {
			items = append(items, completeColumnsOfTableMeta(meta, nil)...)
		}
	}

	return items
}

func completeBacktickTokenFallback(
	snap *DocumentSnapshot,
	stmtSQL string,
	cleanStmtSQL string,
	bt cursorBacktick,
	origOff int,
	pipeCols []pipeColumnInfo,
	forLoopScopes []forLoopScope,
) []CompletionItem {
	beforeBT := stmtSQL[:bt.open]
	if strings.IndexByte(bt.inner, '.') >= 0 {
		segs, valid := splitExpressionBacktickPath(bt.inner)
		if !valid {
			return nil
		}

		items := completeQualifiedSegmentsFromTokens(snap, cleanStmtSQL, beforeBT, segs, origOff, true, forLoopScopes)

		return items
	}

	if segs, hasDot := readTrailingDottedSegments(beforeBT); hasDot {
		items := completeQualifiedSegmentsFromTokens(snap, cleanStmtSQL, beforeBT, segs, origOff, true, forLoopScopes)

		return items
	}

	var items []CompletionItem
	for _, c := range pipeCols {
		var ld *CompletionItemLabelDetails
		if c.typ != "" {
			ld = &CompletionItemLabelDetails{Description: c.typ}
		}

		items = append(items, CompletionItem{
			Label:        c.name,
			LabelDetails: ld,
			Kind:         CompletionKindField,
			Detail:       c.typ,
			SortText:     "0_" + c.name,
		})
	}

	items = appendTokenFallbackTableColumns(items, snap, cleanStmtSQL, origOff, pipeCols)

	items = append(items, completeVariablesAndFunctions(snap, origOff)...)

	return items
}

func completeVariablesAndFunctions(snap *DocumentSnapshot, origOff int) []CompletionItem {
	docs := funcdocs.All()
	funcs := formatter.BigQueryBuiltinFunctions()
	items := make([]CompletionItem, 0, len(snap.DeclaredVars)+len(docs)+len(funcs))

	var inScopeOrder []string
	inScopeByLower := make(map[string]DeclaredVarInfo)
	for _, dv := range snap.DeclaredVars {
		if !declaredVarInScopeAt(dv, origOff) {
			continue
		}

		lower := strings.ToLower(dv.Name)
		prev, exists := inScopeByLower[lower]
		if !exists {
			inScopeOrder = append(inScopeOrder, lower)
			inScopeByLower[lower] = dv
		} else if dv.OrigSpan.Start >= prev.OrigSpan.Start {
			inScopeByLower[lower] = dv
		}
	}

	for _, lower := range inScopeOrder {
		dv := inScopeByLower[lower]
		var ld *CompletionItemLabelDetails
		if dv.TypeName != "" {
			ld = &CompletionItemLabelDetails{Description: dv.TypeName}
		}

		items = append(items, CompletionItem{
			Label:        dv.Name,
			LabelDetails: ld,
			Kind:         CompletionKindVariable,
			Detail:       "DECLARE " + dv.TypeName,
			SortText:     "1_" + dv.Name,
		})
	}

	seen := make(map[string]struct{}, len(docs))
	for _, doc := range docs {
		seen[doc.Name] = struct{}{}
		items = append(items, funcDocCompletionItem(doc.Name, doc, "3_"))
	}

	for _, fn := range funcs {
		if _, exists := seen[strings.ToUpper(fn)]; exists {
			continue
		}

		items = append(items, CompletionItem{
			Label:    fn,
			Kind:     CompletionKindFunction,
			Detail:   "BigQuery function",
			SortText: "3_" + fn,
		})
	}

	return items
}

func funcDocCompletionItem(label string, doc *funcdocs.FuncDoc, sortPrefix string) CompletionItem {
	detail := funcdocs.PrimaryDetail(doc)
	if detail == "" {
		detail = "BigQuery function"
	}

	var md *MarkupContent
	if docText := funcdocs.FormatCompletionDoc(doc); docText != "" {
		md = &MarkupContent{Kind: "markdown", Value: docText}
	}

	return CompletionItem{
		Label:         label,
		Kind:          CompletionKindFunction,
		Detail:        detail,
		Documentation: md,
		SortText:      sortPrefix + label,
	}
}

func clauseKeywordCompletions() []CompletionItem {
	kws := []string{
		"SELECT", "FROM", "WHERE", "GROUP BY", "HAVING", "QUALIFY",
		"ORDER BY", "LIMIT", "OFFSET", "JOIN", "LEFT JOIN", "INNER JOIN",
		"RIGHT JOIN", "FULL JOIN", "CROSS JOIN", "ON", "USING", "UNION ALL",
		"WITH", "AS", "AND", "OR", "NOT", "IN", "IS NULL", "IS NOT NULL",
		"BETWEEN", "CASE", "WHEN", "THEN", "ELSE", "END", "OVER", "PARTITION BY",
	}

	items := make([]CompletionItem, 0, len(kws))
	for _, kw := range kws {
		items = append(items, CompletionItem{
			Label:    kw,
			Kind:     CompletionKindKeyword,
			Detail:   "SQL keyword",
			SortText: "4_" + kw,
		})
	}

	return items
}

func finalizeCompletions(items []CompletionItem, isIncomplete bool) *CompletionList {
	if len(items) == 0 {
		return &CompletionList{IsIncomplete: isIncomplete, Items: []CompletionItem{}}
	}

	seen := make(map[string]int, len(items))
	dedup := make([]CompletionItem, 0, len(items))
	for _, item := range items {
		if item.Label == "" || item.Label == phantomCursorIdent {
			continue
		}

		insert := item.InsertText
		if insert == "" {
			insert = item.Label
		}

		key := strings.ToLower(item.Label) + "\x00" + strings.ToLower(insert)
		if idx, exists := seen[key]; exists {
			if item.SortText < dedup[idx].SortText {
				dedup[idx] = item
			}

			continue
		}

		seen[key] = len(dedup)
		dedup = append(dedup, item)
	}

	sort.Slice(dedup, func(i, j int) bool {
		if dedup[i].SortText != dedup[j].SortText {
			return dedup[i].SortText < dedup[j].SortText
		}

		if dedup[i].Label != dedup[j].Label {
			return dedup[i].Label < dedup[j].Label
		}

		return dedup[i].InsertText < dedup[j].InsertText
	})

	return &CompletionList{
		IsIncomplete: isIncomplete,
		Items:        dedup,
	}
}
