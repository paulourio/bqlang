package analysis

import (
	"cmp"
	"context"
	"fmt"
	"runtime"
	"slices"
	"strings"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/funcdocs"
	"github.com/paulourio/bqlang/internal/sqlir"
	"github.com/paulourio/bqlang/internal/syntax"
	"github.com/paulourio/bqlang/internal/tokscan"
	"github.com/paulourio/bqlang/internal/wasm"
)

const maxHoverTableRows = 100

func escapeMarkdownTableCell(s string) string {
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "|", `\|`)

	return s
}

// Hover returns Markdown hover documentation for the symbol at pos in uri,
// or (nil, nil) when pos is on whitespace, comments, or literals.
func (e *Engine) Hover(ctx context.Context, uri string, pos syntax.Position) (*Hover, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	entry, snap, err := e.ensureSnapshot(uri)
	if err != nil {
		return nil, err
	}

	s := Snapshot{engine: e, entry: entry, snap: snap}

	return s.Hover(ctx, pos)
}

// Hover returns Markdown hover documentation for the symbol at pos in this
// snapshot, or (nil, nil) when pos is on whitespace, comments, or literals.
func (s *Snapshot) Hover(ctx context.Context, pos syntax.Position) (*Hover, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if !s.valid() {
		return nil, ErrDocumentNotOpen
	}

	e := s.engine
	snap := s.snap

	origOff := snap.LineIndex.ByteOffset(pos)
	tok, origOff, ok := hoverTokenAndOffset(snap.Tokens, origOff, len(snap.Text))
	if ok && (tok.Kind == syntax.TokenComment || tok.Kind == syntax.TokenJinjaComment) {
		return hoverDirectiveComment(snap, tok, origOff), nil
	}

	if !ok || isNonHoverableToken(tok) {
		return nil, nil //nolint:nilnil // LSP hover returns null on whitespace/comments/literals
	}

	if tok.Mode == syntax.ModeJinjaExpr || tok.Mode == syntax.ModeJinjaTag {
		return hoverInJinja(snap, tok), nil
	}

	if br, inBranch := findBranchAtOffset(snap.Branches, origOff); inBranch {
		var (
			h         *Hover
			workBytes int
		)
		wasm.WithLock(func() {
			h, workBytes = e.hoverInBranchWASM(snap, br, tok, origOff)
		})
		if workBytes > 0 {
			wasm.MaybeReclaim(workBytes)
		}

		return h, nil
	}

	shadowOff := snap.Projected.OffsetMap.OrigByteToShadow(origOff)
	st, hasStmt := snap.StatementAtByte(origOff)
	if !hasStmt {
		return nil, nil //nolint:nilnil // no statement at cursor
	}

	localOff := shadowOff - st.ShadowSpan.Start
	if localOff < 0 || localOff > len(st.SQL) {
		return nil, nil //nolint:nilnil // offset outside statement SQL
	}

	return s.hoverStatementWithRetry(ctx, pos, origOff, st, tok, localOff)
}

func (s *Snapshot) hoverStatementWithRetry(
	ctx context.Context,
	pos syntax.Position,
	origOff int,
	st *AnalyzedStatement,
	tok syntax.Token,
	localOff int,
) (*Hover, error) {
	e := s.engine
	snap := s.snap

	// As in Complete, note pending tables before evaluating whenever the
	// statement is unresolved or had analysis issues, so a fetch that completes
	// meanwhile still triggers the retry. For cleanly resolved statements,
	// pending refs are only needed if hover unexpectedly returns nil.
	needsResolved := len(st.FlatResolved) == 0
	checkPendingBefore := needsResolved || st.AnalyzeErr != nil ||
		len(st.PendingRefs) > 0 || len(st.UnresolvedRefs) > 0 || len(st.InnerResults) > 0

	var pending []catalog.TableRef
	if checkPendingBefore {
		pending = pendingStatementTableRefs(snap, st, origOff)
	}

	h := e.evalStatementHover(snap, st, tok, localOff)
	if h == nil && !checkPendingBefore {
		pending = pendingStatementTableRefs(snap, st, origOff)
	}
	if (h == nil || needsResolved) && waitCompletionTables(ctx, snap.Store, pending) {
		for _, ref := range pending {
			e.InvalidateCatalog(ref)
		}
		return s.retryHoverAfterFetch(pos, st, tok, localOff)
	}

	return h, nil
}

func pendingStatementTableRefs(snap *DocumentSnapshot, st *AnalyzedStatement, origOff int) []catalog.TableRef {
	if snap == nil || snap.Store == nil || st == nil || st.SQL == "" {
		return nil
	}

	if st.ParseErr == nil && st.FlatAST != nil && !st.FlatAST.HasKind(googlesql.ASTNodeKindAstTableClause) {
		if len(st.ASTTableRefs) == 0 {
			return nil
		}

		defProj, defDS := storeDefaultProjectDataset(snap)
		var pending []catalog.TableRef
		for _, parts := range st.ASTTableRefs {
			ref := tableRefFromPath(parts, defProj, defDS)
			if ref.Table != "" && snap.Store.IsTableFetchPending(ref) {
				pending = append(pending, ref)
			}
		}

		return pending
	}

	return pendingCompletionTableRefs(snap, st.SQL, origOff)
}

// evalStatementHover evaluates hover directly from pure-Go FlatAST and
// FlatResolved without acquiring wasm.WithLock. It only enters WASM when
// the cursor sits on a pipe operator / FROM / SELECT-before-pipes prefix
// whose intermediate row shape requires prefix analysis.
func (e *Engine) evalStatementHover(
	snap *DocumentSnapshot,
	st *AnalyzedStatement,
	tok syntax.Token,
	localOff int,
) *Hover {
	if isQueryPrefixHoverToken(snap.Text, tok) && st.FlatAST != nil {
		if prefix, label, s, ok := queryPrefixAt(st.FlatAST, st.SQL, localOff); ok {
			cols := wasm.WithLockResult(func() []pipeColumnInfo {
				return e.analyzePipePrefixColumnsWASM(snap, prefix)
			})
			wasm.MaybeReclaim(len(prefix))
			if h := formatQueryPrefixHover(snap, st, label, s, cols); h != nil {
				return h
			}
		}
	}

	if h := hoverInStatementFlat(snap, st, tok, localOff); h != nil {
		return h
	}

	if st.FlatAST == nil && st.ParseErr != nil && isIdentLikeToken(tok) {
		return e.hoverFromRepairedFlatAST(snap, st, tok, localOff)
	}

	return nil
}

func (e *Engine) hoverFromRepairedFlatAST(
	snap *DocumentSnapshot,
	st *AnalyzedStatement,
	tok syntax.Token,
	localOff int,
) *Hover {
	repaired, edits, changed := repairSQLForAST(st.SQL)
	if !changed {
		return nil
	}

	var flatAST *sqlir.FlatAST
	wasm.WithLock(func() {
		parseOut, astStmt, parseErr := e.parseSingleStatementWASM(repaired)
		if parseErr != nil || isNilNode(astStmt) {
			return
		}
		defer runtime.KeepAlive(parseOut)

		toks, mask := syntax.ScanWithFlags(repaired)
		flatAST, _ = sqlir.ExtractFlatASTLocked(repaired, astStmt, toks, mask)
	})
	wasm.MaybeReclaim(len(repaired))
	if flatAST == nil {
		return nil
	}

	repOff := mapOrigToRepaired(localOff, edits)
	repSt := *st
	data := *st.statementData
	repSt.statementData = &data
	repSt.SQL = repaired
	repSt.FlatAST = flatAST
	h := hoverFromFlatStatementASTNodes(snap, &repSt, repOff)
	if h == nil {
		return nil
	}

	if repOff != localOff {
		r := snap.LineIndex.RangeAt(int(tok.Start), int(tok.End))
		h.Range = &r
	}

	return h
}

func formatQueryPrefixHover(
	snap *DocumentSnapshot,
	st *AnalyzedStatement,
	label string,
	s int,
	cols []pipeColumnInfo,
) *Hover {
	if len(cols) == 0 {
		return nil
	}

	fields := make([]selectHoverField, len(cols))
	for i, c := range cols {
		fields[i] = selectHoverField{name: c.name, typ: c.typ}
	}

	noun := "columns"
	if len(fields) == 1 {
		noun = "column"
	}

	var b strings.Builder
	fmt.Fprintf(&b, "**`%s`** → %d %s per row\n", label, len(fields), noun)
	writeSelectFields(&b, fields)

	head := len(label)
	if label != "FROM" {
		head = pipeOperatorHeadLen(st.SQL[s:])
	}

	return makeHoverAtLocalSpan(snap, st, b.String(), s, s+head)
}

func (s *Snapshot) retryHoverAfterFetch(
	pos syntax.Position,
	st *AnalyzedStatement,
	tok syntax.Token,
	localOff int,
) (*Hover, error) {
	e := s.engine
	entry := s.entry
	snap := s.snap

	entry.mu.Lock()
	curEntry, open := e.lookupEntry(snap.URI)
	if open && curEntry == entry && entry.version == snap.Version && entry.text == snap.Text && entry.cfg.Store == snap.Store {
		refreshed := e.ensureEntrySnapshotLocked(entry)
		entry.mu.Unlock()
		e.enforceRetainedCacheBudget(snap.URI)

		return e.evalRefreshedHover(refreshed, pos), nil
	}
	entry.mu.Unlock()

	var freshSt *AnalyzedStatement
	wasm.WithLock(func() {
		e.withReanalyzedStatementWASM(snap, st, func(reanalyzed *AnalyzedStatement) {
			freshSt = &AnalyzedStatement{
				ShadowSpan: reanalyzed.ShadowSpan,
				OrigSpan:   reanalyzed.OrigSpan,
				statementData: &statementData{
					SQL:          reanalyzed.SQL,
					Hash:         reanalyzed.Hash,
					FlatAST:      reanalyzed.FlatAST,
					FlatResolved: reanalyzed.FlatResolved,
					ParseErr:     reanalyzed.ParseErr,
				},
			}
		})
	})
	wasm.MaybeReclaim(len(st.SQL))
	if freshSt == nil {
		return nil, nil //nolint:nilnil // statement could not be reanalyzed
	}

	return e.evalStatementHover(snap, freshSt, tok, localOff), nil
}

func (e *Engine) evalRefreshedHover(snap *DocumentSnapshot, pos syntax.Position) *Hover {
	origOff := snap.LineIndex.ByteOffset(pos)
	tok, origOff, ok := hoverTokenAndOffset(snap.Tokens, origOff, len(snap.Text))
	if ok && (tok.Kind == syntax.TokenComment || tok.Kind == syntax.TokenJinjaComment) {
		return hoverDirectiveComment(snap, tok, origOff)
	}

	if !ok || isNonHoverableToken(tok) {
		return nil
	}

	shadowOff := snap.Projected.OffsetMap.OrigByteToShadow(origOff)
	st, hasStmt := snap.StatementAtByte(origOff)
	if !hasStmt {
		return nil
	}

	localOff := shadowOff - st.ShadowSpan.Start
	if localOff < 0 || localOff > len(st.SQL) {
		return nil
	}

	return e.evalStatementHover(snap, st, tok, localOff)
}

func (e *Engine) withReanalyzedStatementWASM(
	snap *DocumentSnapshot,
	st *AnalyzedStatement,
	fn func(*AnalyzedStatement),
) {
	freshSt := &AnalyzedStatement{
		ShadowSpan:    st.ShadowSpan,
		OrigSpan:      st.OrigSpan,
		statementData: &statementData{SQL: st.SQL, Hash: st.Hash, FlatAST: st.FlatAST},
	}

	astStmt := st.ASTStmt
	if isNilNode(astStmt) {
		parseOut, parsedStmt, parseErr := e.parseSingleStatementWASM(freshSt.SQL)
		if parseErr != nil || isNilNode(parsedStmt) {
			freshSt.ParseErr = parseErr
			fn(freshSt)

			return
		}
		defer runtime.KeepAlive(parseOut)

		astStmt = parsedStmt
	}

	freshSt.ASTStmt = astStmt
	if freshSt.FlatAST == nil {
		toks, mask := syntax.ScanWithFlags(freshSt.SQL)
		freshSt.FlatAST, _ = sqlir.ExtractFlatASTLocked(freshSt.SQL, astStmt, toks, mask)
	}
	if strings.Contains(freshSt.SQL, "__bqpls_expr_") {
		freshSt.HasExprPlaceholder = true
		fn(freshSt)

		return
	}

	if ss, err := newScriptState(snap.Store, e.analyzerOpts, e.parserOpts); err == nil {
		defer runtime.KeepAlive(ss)
		vars, tables, routines := scriptOverlayBefore(snap, st.OrigSpan.Start)
		ss.ReplayOverlay(vars, tables, routines)
		res := &cachedResolved{}
		defer runtime.KeepAlive(res)
		e.processParsedStatementWASM(freshSt.SQL, snap.Projected.OffsetMap, freshSt.ShadowSpan.Start, astStmt, freshSt.FlatAST, ss, res)
		applyCachedResolvedToStmt(freshSt, res)
	}

	fn(freshSt)
}

func scriptOverlayBefore(snap *DocumentSnapshot, beforeOrig int) (
	[]DeclaredVarInfo,
	[]TempTableInfo,
	[]catalog.ScriptRoutine,
) {
	var vars []DeclaredVarInfo
	for _, dv := range snap.DeclaredVars {
		if dv.OrigSpan.End <= beforeOrig {
			vars = append(vars, dv)
		}
	}

	var tables []TempTableInfo
	var routines []catalog.ScriptRoutine
	for _, prev := range snap.Statements {
		if prev == nil || prev.OrigSpan.End > beforeOrig {
			continue
		}

		tables = append(tables, prev.TempTables...)
		routines = append(routines, prev.Routines...)
	}

	return vars, tables, routines
}

func (e *Engine) hoverInBranchWASM(
	snap *DocumentSnapshot,
	br syntax.BranchSpan,
	tok syntax.Token,
	origOff int,
) (*Hover, int) {
	brProj := syntax.ProjectBranch(snap.Text, snap.Tokens, br)
	brSpans := syntax.SplitStatements(brProj.SQL, nil)
	shadowOff := brProj.OffsetMap.OrigByteToShadow(origOff)

	sp, ok := statementSpanForBranchOffset(brProj.SQL, brSpans, shadowOff)
	if !ok {
		return nil, 0
	}

	localOff := shadowOff - sp.Start
	if localOff < 0 || localOff > sp.End-sp.Start {
		return nil, 0
	}

	branchSnap := *snap
	branchSnap.Projected = brProj

	origStart, origEnd := shadowSpanToBestOrig(brProj.OffsetMap, sp.Start, sp.End)
	brSt := &AnalyzedStatement{
		ShadowSpan:    syntax.ByteSpan{Start: sp.Start, End: sp.End},
		OrigSpan:      syntax.ByteSpan{Start: origStart, End: origEnd},
		statementData: &statementData{SQL: brProj.SQL[sp.Start:sp.End]},
	}

	parseOut, astStmt, parseErr := e.parseSingleStatementWASM(brSt.SQL)
	if parseErr != nil || isNilNode(astStmt) {
		brSt.ParseErr = parseErr

		return hoverInStatementFlat(&branchSnap, brSt, tok, localOff), len(brSt.SQL)
	}
	defer runtime.KeepAlive(parseOut)

	brSt.ASTStmt = astStmt
	brTokens, brMask := syntax.ScanWithFlags(brSt.SQL)
	brSt.FlatAST, _ = sqlir.ExtractFlatASTLocked(brSt.SQL, astStmt, brTokens, brMask)
	if !strings.Contains(brSt.SQL, "__bqpls_expr_") {
		if ss, err := newScriptState(snap.Store, e.analyzerOpts, e.parserOpts); err == nil {
			defer runtime.KeepAlive(ss)
			ss.ReplayOverlay(snap.DeclaredVars, snap.TempTables, snap.Routines)
			res := &cachedResolved{}
			defer runtime.KeepAlive(res)
			e.processParsedStatementWASM(brSt.SQL, brProj.OffsetMap, sp.Start, astStmt, brSt.FlatAST, ss, res)
			applyCachedResolvedToStmt(brSt, res)
		}
	}

	if isQueryPrefixHoverToken(branchSnap.Text, tok) {
		if h := e.hoverQueryPrefixWASM(&branchSnap, brSt, localOff); h != nil {
			return h, len(brSt.SQL)
		}
	}

	return hoverInStatementFlat(&branchSnap, brSt, tok, localOff), len(brSt.SQL)
}

func hoverTokenAndOffset(tokens []syntax.Token, off, textLen int) (tok syntax.Token, effOff int, ok bool) {
	if t, idx, found := syntax.TokenAt(tokens, off); found {
		if t.Kind == syntax.TokenNewline && idx > 0 {
			prev := tokens[idx-1]
			if int(prev.End) == off && isIdentLikeToken(prev) {
				return prev, int(prev.End) - 1, true
			}
		}

		return t, off, true
	}

	if off == textLen && off > 0 {
		if prev, _, found := syntax.TokenBefore(tokens, off); found && int(prev.End) == off {
			return prev, int(prev.End) - 1, true
		}
	}

	return syntax.Token{}, off, false
}

func hoverTokenAt(tokens []syntax.Token, off, textLen int) (syntax.Token, bool) {
	if tok, _, ok := syntax.TokenAt(tokens, off); ok {
		return tok, true
	}

	if off == textLen {
		if tok, _, ok := syntax.TokenBefore(tokens, off); ok {
			return tok, true
		}
	}

	return syntax.Token{}, false
}

func isNonHoverableToken(tok syntax.Token) bool {
	switch tok.Kind {
	case syntax.TokenInvalid,
		syntax.TokenWhitespace,
		syntax.TokenNewline,
		syntax.TokenComment,
		syntax.TokenJinjaComment,
		syntax.TokenJinjaRawBody,
		syntax.TokenString,
		syntax.TokenBytes,
		syntax.TokenNumber,
		syntax.TokenJinjaString,
		syntax.TokenJinjaNumber:
		return true
	default:
		return false
	}
}

func hoverInJinja(snap *DocumentSnapshot, tok syntax.Token) *Hover {
	if tok.Kind != syntax.TokenJinjaIdent && tok.Kind != syntax.TokenJinjaTagKeyword {
		return nil
	}

	name := tok.Text(snap.Text)
	r := snap.LineIndex.RangeAt(int(tok.Start), int(tok.End))

	if desc, ok := dbtSymbolDocs[name]; ok {
		return &Hover{
			Contents: MarkupContent{Kind: "markdown", Value: desc},
			Range:    &r,
		}
	}

	for _, sym := range scanJinjaSymbols(snap.Text, snap.Tokens) {
		if sym.name == name {
			return &Hover{
				Contents: MarkupContent{
					Kind:  "markdown",
					Value: fmt.Sprintf("```jinja\n%s %s\n```\nDefined in this template (line %d).", sym.kindLabel, sym.name, snap.LineIndex.PositionAt(sym.nameStart).Line+1),
				},
				Range: &r,
			}
		}
	}

	return nil
}

var dbtSymbolDocs = map[string]string{
	"ref":            "**`ref(model_name)`** — dbt model reference macro",
	"source":         "**`source(source_name, table_name)`** — dbt source table reference macro",
	"config":         "**`config(...)`** — dbt model configuration block",
	"var":            "**`var(name, default=None)`** — dbt project/CLI variable lookup",
	"is_incremental": "**`is_incremental()`** — returns `true` during incremental dbt runs",
	"this":           "**`this`** — `Relation` representing the current dbt model table",
	"target":         "**`target`** — active dbt profile target metadata",
	"env_var":        "**`env_var(name, default=None)`** — environment variable lookup",
}

func hoverInStatementFlat(
	snap *DocumentSnapshot,
	st *AnalyzedStatement,
	tok syntax.Token,
	localOff int,
) *Hover {
	if strings.EqualFold(tok.Text(snap.Text), "SELECT") {
		for _, fr := range st.FlatResolved {
			if h := hoverSelectKeywordFlat(snap, st, fr, localOff); h != nil {
				return h
			}
		}
	}

	for _, fr := range st.FlatResolved {
		if h := hoverFromFlatResolved(snap, st, fr, localOff); h != nil {
			return h
		}
	}

	return hoverFromFlatParserAST(snap, st, tok, localOff)
}

type flatResolvedCandidate struct {
	exprID uint32
	start  int
	end    int
	rank   int
}

type lazyFlatLineage struct {
	fr  *sqlir.FlatResolved
	lin *flatResolvedLineage
}

func (l *lazyFlatLineage) get() *flatResolvedLineage {
	if l.lin == nil {
		l.lin = buildFlatResolvedLineage(l.fr)
	}

	return l.lin
}

func hoverFromFlatResolved(
	snap *DocumentSnapshot,
	st *AnalyzedStatement,
	fr *sqlir.FlatResolved,
	localOff int,
) *Hover {
	if fr == nil {
		return nil
	}

	var candBuf [8]flatResolvedCandidate
	candidates := candBuf[:0]
	for i := uint32(0); int(i) < len(fr.Exprs); i++ {
		e := fr.Exprs[i]
		if e.Start >= e.End || localOff < int(e.Start) || localOff >= int(e.End) {
			continue
		}

		if r := flatCandidateSpecificityRank(googlesql.ResolvedNodeKind(e.Kind)); r > 0 {
			candidates = append(candidates, flatResolvedCandidate{
				exprID: i,
				start:  int(e.Start),
				end:    int(e.End),
				rank:   r,
			})
		}
	}

	if h := hoverIfOnAliasPrefixFlat(snap, st, fr, candidates, localOff); h != nil {
		return h
	}

	lineage := lazyFlatLineage{fr: fr}
	if h := hoverResultAliasFromFlatResolved(snap, st, fr, &lineage, localOff); h != nil {
		return h
	}

	if len(candidates) == 0 {
		return nil
	}

	if len(candidates) > 1 {
		slices.SortFunc(candidates, func(a, b flatResolvedCandidate) int {
			return cmp.Or(
				cmp.Compare(a.end-a.start, b.end-b.start),
				cmp.Compare(b.rank, a.rank),
			)
		})
	}

	for _, c := range candidates {
		if h := renderFlatResolvedHover(snap, st, fr, c.exprID, &lineage, localOff); h != nil {
			return h
		}
	}

	return nil
}

func flatCandidateSpecificityRank(kind googlesql.ResolvedNodeKind) int {
	switch kind {
	case googlesql.ResolvedNodeKindResolvedGetStructField:
		return 6
	case googlesql.ResolvedNodeKindResolvedColumnRef:
		return 5
	case googlesql.ResolvedNodeKindResolvedConstant,
		googlesql.ResolvedNodeKindResolvedSystemVariable,
		googlesql.ResolvedNodeKindResolvedParameter,
		googlesql.ResolvedNodeKindResolvedOrderByItem:
		return 4
	case googlesql.ResolvedNodeKindResolvedFunctionCall,
		googlesql.ResolvedNodeKindResolvedAggregateFunctionCall,
		googlesql.ResolvedNodeKindResolvedAnalyticFunctionCall,
		googlesql.ResolvedNodeKindResolvedTvfscan:
		return 3
	case googlesql.ResolvedNodeKindResolvedTableScan,
		googlesql.ResolvedNodeKindResolvedWithRefScan:
		return 2
	default:
		return 0
	}
}

func renderFlatResolvedHover(
	snap *DocumentSnapshot,
	st *AnalyzedStatement,
	fr *sqlir.FlatResolved,
	exprID uint32,
	lineage *lazyFlatLineage,
	localOff int,
) *Hover {
	switch fr.ExprKind(exprID) {
	case googlesql.ResolvedNodeKindResolvedGetStructField:
		return hoverFlatStructField(snap, st, fr, exprID)
	case googlesql.ResolvedNodeKindResolvedColumnRef:
		return hoverFlatColumnRef(snap, st, fr, exprID, lineage)
	case googlesql.ResolvedNodeKindResolvedOrderByItem:
		return hoverFlatOrderByItem(snap, st, fr, exprID, lineage, localOff)
	case googlesql.ResolvedNodeKindResolvedTableScan:
		return hoverFlatTableScan(snap, st, fr, exprID)
	case googlesql.ResolvedNodeKindResolvedWithRefScan:
		return hoverFlatWithRef(snap, st, fr, exprID)
	case googlesql.ResolvedNodeKindResolvedConstant:
		return hoverFlatConstant(snap, st, fr, exprID)
	case googlesql.ResolvedNodeKindResolvedSystemVariable:
		return hoverFlatSysVar(snap, st, fr, exprID)
	case googlesql.ResolvedNodeKindResolvedParameter:
		return hoverFlatParam(snap, st, fr, exprID)
	case googlesql.ResolvedNodeKindResolvedTvfscan:
		return hoverFlatTVFScan(snap, st, fr, exprID)
	default:
		return hoverFlatFunction(snap, st, fr, exprID)
	}
}

func hoverIfOnAliasPrefixFlat(
	snap *DocumentSnapshot,
	st *AnalyzedStatement,
	fr *sqlir.FlatResolved,
	candidates []flatResolvedCandidate,
	localOff int,
) *Hover {
	flat := st.FlatAST
	if flat == nil {
		return nil
	}

	pe := findFlatPathExprAtOffset(flat, localOff)
	if pe == sqlir.InvalidNode || flat.PathPartCount(pe) < 2 {
		return nil
	}

	firstID := flat.ChildByKind(pe, googlesql.ASTNodeKindAstIdentifier)
	if firstID == sqlir.InvalidNode {
		return nil
	}

	s, e, ok := flat.NodeSpan(firstID)
	if !ok || localOff < s || localOff >= e {
		return nil
	}

	aliasName := flat.IdentName(firstID)
	if aliasName == "" {
		return nil
	}

	return hoverAliasByNameFlat(snap, st, fr, candidates, pe, aliasName, s, e)
}

func hoverAliasByNameFlat(
	snap *DocumentSnapshot,
	st *AnalyzedStatement,
	fr *sqlir.FlatResolved,
	candidates []flatResolvedCandidate,
	pe uint32,
	aliasName string,
	localStart, localEnd int,
) *Hover {
	if h := hoverEnclosingScopeAliasFlat(snap, st, fr, candidates, pe, aliasName, localStart, localEnd); h != nil {
		return h
	}

	if fr != nil {
		if h := hoverFlatTableScanAlias(snap, st, fr, aliasName, localStart, localEnd); h != nil {
			return h
		}
	}

	if st.FlatAST != nil {
		if cols := findCTEOrSubqueryColsForAliasFlat(st.FlatAST, aliasName); len(cols) > 0 {
			return makeHoverAtLocalSpan(
				snap, st,
				fmt.Sprintf("### Alias `%s`\n\nColumns: %s", aliasName, strings.Join(cols, ", ")),
				localStart, localEnd,
			)
		}
	}

	return nil
}

func hoverEnclosingScopeAliasFlat(
	snap *DocumentSnapshot,
	st *AnalyzedStatement,
	fr *sqlir.FlatResolved,
	candidates []flatResolvedCandidate,
	fromNode uint32,
	aliasName string,
	localStart, localEnd int,
) *Hover {
	flat := st.FlatAST
	for cur := fromNode; cur != sqlir.InvalidNode; cur = flat.Nodes[cur].Parent {
		if flat.Kind(cur) != googlesql.ASTNodeKindAstSelect {
			continue
		}

		fc := flat.ChildByKind(cur, googlesql.ASTNodeKindAstFromClause)
		if fc == sqlir.InvalidNode {
			continue
		}

		if h := hoverAliasInFlatFromClause(snap, st, fr, candidates, fc, aliasName, localStart, localEnd); h != nil {
			return h
		}
	}

	return nil
}

func hoverAliasInFlatFromClause(
	snap *DocumentSnapshot,
	st *AnalyzedStatement,
	fr *sqlir.FlatResolved,
	candidates []flatResolvedCandidate,
	fromClause uint32,
	aliasName string,
	localStart, localEnd int,
) *Hover {
	flat := st.FlatAST
	end := flat.Nodes[fromClause].SubtreeEnd
	for i := fromClause; i < end; {
		h, descend := hoverFlatFromItemNode(snap, st, fr, candidates, i, aliasName, localStart, localEnd)
		if h != nil {
			return h
		}
		if !descend {
			i = flat.Nodes[i].SubtreeEnd
		} else {
			i++
		}
	}

	return nil
}

func hoverFlatFromItemNode(
	snap *DocumentSnapshot,
	st *AnalyzedStatement,
	fr *sqlir.FlatResolved,
	candidates []flatResolvedCandidate,
	id uint32,
	aliasName string,
	localStart, localEnd int,
) (h *Hover, descend bool) {
	flat := st.FlatAST
	switch flat.Kind(id) {
	case googlesql.ASTNodeKindAstTablePathExpression:
		if !flatTablePathMatchesAlias(flat, id, aliasName) {
			return nil, true
		}

		if flat.ChildByKind(id, googlesql.ASTNodeKindAstUnnestExpression) != sqlir.InvalidNode {
			return hoverUnnestAliasFlat(snap, st, fr, candidates, aliasName, localStart, localEnd), false
		}

		if tpPath := flat.ChildByKind(id, googlesql.ASTNodeKindAstPathExpression); tpPath != sqlir.InvalidNode {
			return hoverTableOrCTEByPathFlat(snap, st, flat.PathParts(tpPath), localStart, localEnd), false
		}

		return nil, false
	case googlesql.ASTNodeKindAstTableSubquery:
		return hoverFlatTableSubqueryAlias(snap, st, id, aliasName, localStart, localEnd), false
	default:
		return nil, true
	}
}

func hoverFlatTableSubqueryAlias(
	snap *DocumentSnapshot,
	st *AnalyzedStatement,
	id uint32,
	aliasName string,
	localStart, localEnd int,
) *Hover {
	flat := st.FlatAST
	al := flat.ChildByKind(id, googlesql.ASTNodeKindAstAlias)
	if al == sqlir.InvalidNode {
		return nil
	}

	ident := flat.ChildByKind(al, googlesql.ASTNodeKindAstIdentifier)
	if ident == sqlir.InvalidNode || !strings.EqualFold(flat.IdentName(ident), aliasName) {
		return nil
	}

	q := flat.ChildByKind(id, googlesql.ASTNodeKindAstQuery)
	if q == sqlir.InvalidNode {
		return nil
	}

	cols := extractSelectAliasesFromFlatQuery(flat, q)
	if len(cols) == 0 {
		return nil
	}

	return makeHoverAtLocalSpan(
		snap, st,
		fmt.Sprintf("### Alias `%s`\n\nColumns: %s", aliasName, strings.Join(cols, ", ")),
		localStart, localEnd,
	)
}

func hoverUnnestAliasFlat(
	snap *DocumentSnapshot,
	st *AnalyzedStatement,
	fr *sqlir.FlatResolved,
	candidates []flatResolvedCandidate,
	aliasName string,
	localStart, localEnd int,
) *Hover {
	if h := hoverUnnestFromFlatCandidates(snap, st, fr, candidates, aliasName, localStart, localEnd); h != nil {
		return h
	}

	return hoverUnnestFromFlatArrayScan(snap, st, fr, aliasName, localStart, localEnd)
}

func hoverUnnestFromFlatCandidates(
	snap *DocumentSnapshot,
	st *AnalyzedStatement,
	fr *sqlir.FlatResolved,
	candidates []flatResolvedCandidate,
	aliasName string,
	localStart, localEnd int,
) *Hover {
	for _, c := range candidates {
		colID := unwrapFlatCandidateColID(fr, c.exprID)
		if colID == 0 {
			continue
		}

		col, ok := fr.ColumnByID(colID)
		if !ok || !strings.EqualFold(col.Name, aliasName) {
			continue
		}

		return hoverFlatUnnestColumn(snap, st, fr, col, aliasName, localStart, localEnd)
	}

	return nil
}

func unwrapFlatCandidateColID(fr *sqlir.FlatResolved, exprID uint32) int32 {
	switch fr.ExprKind(exprID) {
	case googlesql.ResolvedNodeKindResolvedColumnRef:
		return fr.Exprs[exprID].ColID
	case googlesql.ResolvedNodeKindResolvedGetStructField:
		aux := fr.Exprs[exprID].AuxIdx
		if int(aux) < len(fr.StructFields) {
			return fr.StructFields[aux].BaseColID
		}
	default:
	}

	return 0
}

func hoverFlatUnnestColumn(
	snap *DocumentSnapshot,
	st *AnalyzedStatement,
	fr *sqlir.FlatResolved,
	col sqlir.ResolvedColumnInfo,
	aliasName string,
	localStart, localEnd int,
) *Hover {
	if orig, ok := flatColOrigin(fr, col.ColumnID); ok && orig.meta != nil {
		if colMeta, found := orig.meta.FindField(orig.path...); found {
			return makeColumnHover(snap, st, colMeta, strings.Join(orig.path, "."), orig.meta, orig.isPseudo, localStart, localEnd)
		}
	}

	return makeSimpleTypeHover(snap, st, aliasName, fr.TypeName(col.TypeID), localStart, localEnd)
}

func hoverUnnestFromFlatArrayScan(
	snap *DocumentSnapshot,
	st *AnalyzedStatement,
	fr *sqlir.FlatResolved,
	aliasName string,
	localStart, localEnd int,
) *Hover {
	for i := range fr.ArrayScans {
		as := &fr.ArrayScans[i]
		elemIDs := as.ElementColIDs
		if len(elemIDs) == 0 && as.ElemColID != 0 {
			elemIDs = []int32{as.ElemColID}
		}

		for _, id := range elemIDs {
			col, ok := fr.ColumnByID(id)
			if ok && strings.EqualFold(col.Name, aliasName) {
				return hoverFlatUnnestColumn(snap, st, fr, col, aliasName, localStart, localEnd)
			}
		}
	}

	return nil
}

func hoverFlatTableScanAlias(
	snap *DocumentSnapshot,
	st *AnalyzedStatement,
	fr *sqlir.FlatResolved,
	aliasName string,
	localStart, localEnd int,
) *Hover {
	for i := range fr.TableScans {
		ts := &fr.TableScans[i]
		if ts.Meta == nil {
			continue
		}

		if strings.EqualFold(ts.Alias, aliasName) || (ts.Alias == "" && strings.EqualFold(ts.Meta.Ref.Table, aliasName)) {
			return makeTableHover(snap, st, ts.Meta, localStart, localEnd)
		}
	}

	return nil
}

func hoverFlatStructField(
	snap *DocumentSnapshot,
	st *AnalyzedStatement,
	fr *sqlir.FlatResolved,
	exprID uint32,
) *Hover {
	e := fr.Exprs[exprID]
	s, end := int(e.Start), int(e.End)
	sqlType := fr.TypeName(e.TypeID)

	if int(e.AuxIdx) < len(fr.StructFields) {
		sf := &fr.StructFields[e.AuxIdx]
		if orig, ok := flatStructFieldOrigin(fr, sf); ok && orig.meta != nil {
			fullPath := strings.Join(orig.path, ".")
			if fieldMeta, found := orig.meta.FindField(orig.path...); found {
				return makeColumnHover(snap, st, fieldMeta, fullPath, orig.meta, orig.isPseudo, s, end)
			}
		}
	}

	return makeSimpleTypeHover(snap, st, "field", sqlType, s, end)
}

func hoverFlatColumnRef(
	snap *DocumentSnapshot,
	st *AnalyzedStatement,
	fr *sqlir.FlatResolved,
	exprID uint32,
	lineage *lazyFlatLineage,
) *Hover {
	e := fr.Exprs[exprID]

	return hoverFlatColumnRefByID(snap, st, fr, e.ColID, lineage, int(e.Start), int(e.End))
}

func hoverFlatColumnRefByID(
	snap *DocumentSnapshot,
	st *AnalyzedStatement,
	fr *sqlir.FlatResolved,
	colID int32,
	lineage *lazyFlatLineage,
	s, e int,
) *Hover {
	col, ok := fr.ColumnByID(colID)
	if !ok {
		return nil
	}

	if orig, hasOrig := flatColOrigin(fr, colID); hasOrig && orig.meta != nil {
		if h := makeOriginColumnHover(snap, st, orig, s, e); h != nil {
			return h
		}
	}

	if h := hoverFlatComputedColumnRef(snap, st, fr, lineage.get(), col, s, e); h != nil {
		return h
	}

	return makeSimpleTypeHover(snap, st, col.Name, fr.TypeName(col.TypeID), s, e)
}

func pseudoColumnSQLType(name string) string {
	switch strings.ToUpper(name) {
	case "_PARTITIONTIME":
		return "TIMESTAMP"
	case "_PARTITIONDATE":
		return "DATE"
	case "_TABLE_SUFFIX":
		return "STRING"
	default:
		return ""
	}
}

func hoverFlatTableScan(
	snap *DocumentSnapshot,
	st *AnalyzedStatement,
	fr *sqlir.FlatResolved,
	exprID uint32,
) *Hover {
	e := fr.Exprs[exprID]
	if int(e.AuxIdx) >= len(fr.TableScans) {
		return nil
	}

	ts := &fr.TableScans[e.AuxIdx]
	if ts.Meta == nil {
		return nil
	}

	return makeTableHover(snap, st, ts.Meta, int(e.Start), int(e.End))
}

func hoverFlatWithRef(
	snap *DocumentSnapshot,
	st *AnalyzedStatement,
	fr *sqlir.FlatResolved,
	exprID uint32,
) *Hover {
	e := fr.Exprs[exprID]
	if int(e.AuxIdx) >= len(fr.WithRefs) {
		return nil
	}

	ref := &fr.WithRefs[e.AuxIdx]

	return renderFlatCTEHoverCard(snap, st, fr, ref.Name, ref.ColIDs, int(e.Start), int(e.End))
}

func hoverFlatConstant(
	snap *DocumentSnapshot,
	st *AnalyzedStatement,
	fr *sqlir.FlatResolved,
	exprID uint32,
) *Hover {
	e := fr.Exprs[exprID]
	name := fr.ExprFunc(exprID)
	if name == "" {
		return nil
	}

	return makeSimpleTypeHover(snap, st, name, fr.TypeName(e.TypeID), int(e.Start), int(e.End))
}

func hoverFlatSysVar(
	snap *DocumentSnapshot,
	st *AnalyzedStatement,
	fr *sqlir.FlatResolved,
	exprID uint32,
) *Hover {
	e := fr.Exprs[exprID]
	name := fr.ExprFunc(exprID)
	if name == "" {
		return nil
	}

	return makeSimpleTypeHover(snap, st, name, fr.TypeName(e.TypeID), int(e.Start), int(e.End))
}

func hoverFlatParam(
	snap *DocumentSnapshot,
	st *AnalyzedStatement,
	fr *sqlir.FlatResolved,
	exprID uint32,
) *Hover {
	e := fr.Exprs[exprID]
	name := fr.ExprFunc(exprID)

	return makeSimpleTypeHover(snap, st, "@"+name, fr.TypeName(e.TypeID), int(e.Start), int(e.End))
}

func hoverFlatTVFScan(
	snap *DocumentSnapshot,
	st *AnalyzedStatement,
	fr *sqlir.FlatResolved,
	exprID uint32,
) *Hover {
	e := fr.Exprs[exprID]
	name := fr.ExprFunc(exprID)
	if name == "" {
		return nil
	}

	s, end := int(e.Start), int(e.End)
	if doc, isSafe, found := funcdocs.LookupWithSafe(name); found {
		return makeHoverAtLocalSpan(snap, st, funcdocs.FormatHoverMarkdown(doc, isSafe, ""), s, end)
	}

	return makeHoverAtLocalSpan(snap, st, fmt.Sprintf("### Table Function `%s`", name), s, end)
}

func hoverFlatFunction(
	snap *DocumentSnapshot,
	st *AnalyzedStatement,
	fr *sqlir.FlatResolved,
	exprID uint32,
) *Hover {
	e := fr.Exprs[exprID]
	if int(e.AuxIdx) >= len(fr.FunctionCalls) {
		return nil
	}

	fc := &fr.FunctionCalls[e.AuxIdx]
	if strings.HasPrefix(fc.FullName, "$") || strings.HasPrefix(fc.FullName, "GoogleSQL:$") {
		return nil
	}

	name := fc.SQLName
	if name == "" {
		name = fc.FullName
	}
	if name == "" {
		return nil
	}

	s, end := int(e.Start), int(e.End)
	isSafeCall := fc.IsSafeErrorMode || (s >= 0 && end <= len(st.SQL) && strings.HasPrefix(strings.ToUpper(st.SQL[s:end]), "SAFE."))
	if doc, docSafe, found := funcdocs.LookupWithSafe(name); found {
		return makeHoverAtLocalSpan(snap, st, funcdocs.FormatHoverMarkdown(doc, isSafeCall || docSafe, fc.Signatures), s, end)
	}

	var b strings.Builder
	fmt.Fprintf(&b, "### Function `%s`\n", name)
	if fc.Signatures != "" {
		fmt.Fprintf(&b, "\n```sql\n%s\n```", fc.Signatures)
	}

	return makeHoverAtLocalSpan(snap, st, b.String(), s, end)
}

func hoverFromFlatParserAST(
	snap *DocumentSnapshot,
	st *AnalyzedStatement,
	tok syntax.Token,
	localOff int,
) *Hover {
	if st.FlatAST != nil {
		if h := hoverFromFlatStatementASTNodes(snap, st, localOff); h != nil {
			return h
		}
	}

	if tok.Kind == syntax.TokenIdent || tok.Kind == syntax.TokenBacktickIdent {
		stmtToks := syntax.Scan(st.SQL)
		if dp, ok := tokscan.ReadDottedPathAround(st.SQL, stmtToks, localOff); ok && len(dp.Parts) > 0 {
			if h := hoverTableTokenFallback(snap, st, stmtToks, dp.Parts, dp.Start, dp.End); h != nil {
				return h
			}
			fullName := strings.Join(dp.Parts, ".")
			if h := hoverFunctionTokenFallback(snap, st, fullName, dp.Start, dp.End); h != nil {
				return h
			}
		}
	}

	word := tok.Text(snap.Text)
	if word != "" {
		if dv, ok := lookupDeclaredVarAt(snap.DeclaredVars, word, int(tok.Start)); ok {
			return makeHoverAtLocalSpan(
				snap, st,
				fmt.Sprintf("```sql\nDECLARE %s %s\n```", dv.Name, dv.TypeName),
				localOff, localOff,
			)
		}
	}

	return nil
}

func hoverTableTokenFallback(
	snap *DocumentSnapshot,
	st *AnalyzedStatement,
	stmtToks []syntax.Token,
	parts []string,
	s, e int,
) *Hover {
	if snap == nil || len(parts) == 0 {
		return nil
	}

	origOff := -1
	if st != nil {
		if snap.Projected.OffsetMap != nil {
			origOff, _ = shadowSpanToBestOrig(snap.Projected.OffsetMap, st.ShadowSpan.Start+s, st.ShadowSpan.Start+e)
		} else {
			origOff = st.OrigSpan.Start
		}
	}

	if meta := lookupTableMetaByPartsAt(snap, parts, origOff); meta != nil {
		return makeTableHover(snap, st, meta, s, e)
	}

	// Also support hovering a table alias (e.g., `a` in `SELECT a. FROM ... AS a`) in incomplete SQL.
	if len(parts) == 1 && st != nil {
		if aliasParts := findTablePartsForAliasInTokens(st.SQL, stmtToks, parts[0]); len(aliasParts) > 0 {
			if meta := lookupTableMetaByPartsAt(snap, aliasParts, origOff); meta != nil {
				return makeTableHover(snap, st, meta, s, e)
			}
		}
	}

	return nil
}

func hoverFunctionTokenFallback(
	snap *DocumentSnapshot,
	st *AnalyzedStatement,
	fullName string,
	s, e int,
) *Hover {
	doc, isSafe, found := funcdocs.LookupWithSafe(fullName)
	if !found {
		return nil
	}

	if !isFollowedByOpenParen(st.SQL, e) && !hasParenlessOverload(doc) {
		return nil
	}

	return makeHoverAtLocalSpan(snap, st, funcdocs.FormatHoverMarkdown(doc, isSafe, ""), s, e)
}

func isFollowedByOpenParen(sql string, byteEnd int) bool {
	return tokscan.IsFollowedByOpenParen(sql, byteEnd)
}

func hasParenlessOverload(doc *funcdocs.FuncDoc) bool {
	if doc == nil {
		return false
	}

	for _, sig := range doc.Signatures {
		if !strings.Contains(sig.Label, "(") {
			return true
		}
	}

	return false
}

func dottedNameAroundOffset(sql string, off int) (name string, start, end int) {
	return dottedNameAroundOffsetInTokens(sql, syntax.Scan(sql), off)
}

func dottedNameAroundOffsetInTokens(sql string, toks []syntax.Token, off int) (name string, start, end int) {
	dp, ok := tokscan.ReadDottedPathAround(sql, toks, off)
	if !ok || len(dp.Parts) == 0 {
		return "", 0, 0
	}

	return strings.Join(dp.Parts, "."), dp.Start, dp.End
}

func hoverFromFlatStatementASTNodes(snap *DocumentSnapshot, st *AnalyzedStatement, localOff int) *Hover {
	flat := st.FlatAST
	if tp := findFlatTablePathAtOffset(flat, localOff); tp != sqlir.InvalidNode {
		if pe := flat.ChildByKind(tp, googlesql.ASTNodeKindAstPathExpression); pe != sqlir.InvalidNode {
			parts := flat.PathParts(pe)
			s, e, _ := flat.NodeSpan(pe)
			if h := hoverTableOrCTEByPathFlat(snap, st, parts, s, e); h != nil {
				return h
			}
		}
	}

	if fn := findFlatFuncCallAtOffset(flat, localOff); fn != sqlir.InvalidNode {
		if pe := flat.Nodes[fn].FirstChild; pe != sqlir.InvalidNode && flat.Kind(pe) == googlesql.ASTNodeKindAstPathExpression {
			full := strings.ToUpper(strings.Join(flat.PathParts(pe), "."))
			s, e, _ := flat.NodeSpan(pe)
			if doc, isSafe, found := funcdocs.LookupWithSafe(full); found {
				return makeHoverAtLocalSpan(snap, st, funcdocs.FormatHoverMarkdown(doc, isSafe, ""), s, e)
			}
			if _, ok := builtinFuncSet[full]; ok {
				return makeHoverAtLocalSpan(snap, st, fmt.Sprintf("### Function `%s`\n\nBuilt-in BigQuery function.", full), s, e)
			}
		}
	}

	if h := hoverResultAliasFromFlatParserAST(snap, st, localOff); h != nil {
		return h
	}

	if h := hoverColumnRefFromFlatParserAST(snap, st, localOff); h != nil {
		return h
	}

	return nil
}

func hoverTableOrCTEByPathFlat(
	snap *DocumentSnapshot,
	st *AnalyzedStatement,
	parts []string,
	s, e int,
) *Hover {
	if len(parts) == 0 {
		return nil
	}

	if len(parts) == 1 && st.FlatAST != nil {
		if cteCols := findCTEColumnsInFlatAST(st.FlatAST, parts[0]); len(cteCols) > 0 {
			return makeHoverAtLocalSpan(
				snap, st,
				fmt.Sprintf("### CTE `%s`\n\nColumns: %s", parts[0], strings.Join(cteCols, ", ")),
				s, e,
			)
		}
	}

	origOff := st.OrigSpan.Start
	if s >= 0 && e > s && snap.Projected.OffsetMap != nil {
		origOff, _ = shadowSpanToBestOrig(snap.Projected.OffsetMap, st.ShadowSpan.Start+s, st.ShadowSpan.Start+e)
	}

	if meta := lookupTableMetaByPartsAt(snap, parts, origOff); meta != nil {
		return makeTableHover(snap, st, meta, s, e)
	}

	return nil
}

func findFlatPathExprAtOffset(flat *sqlir.FlatAST, off int) uint32 {
	if flat == nil || !flat.HasKind(googlesql.ASTNodeKindAstPathExpression) {
		return sqlir.InvalidNode
	}

	best := sqlir.InvalidNode
	bestLen := int(^uint(0) >> 1)
	for i := uint32(0); int(i) < len(flat.Nodes); i++ {
		if flat.Kind(i) != googlesql.ASTNodeKindAstPathExpression {
			continue
		}

		s, e, has := flat.NodeSpan(i)
		if has && off >= s && off < e && (e-s) < bestLen {
			best = i
			bestLen = e - s
		}
	}

	return best
}

func findFlatTablePathAtOffset(flat *sqlir.FlatAST, off int) uint32 {
	if flat == nil || !flat.HasKind(googlesql.ASTNodeKindAstTablePathExpression) {
		return sqlir.InvalidNode
	}

	best := sqlir.InvalidNode
	bestLen := int(^uint(0) >> 1)
	for i := uint32(0); int(i) < len(flat.Nodes); i++ {
		if flat.Kind(i) != googlesql.ASTNodeKindAstTablePathExpression {
			continue
		}

		s, e, has := flat.NodeSpan(i)
		if has && off >= s && off < e && (e-s) < bestLen {
			best = i
			bestLen = e - s
		}
	}

	return best
}

func findFlatFuncCallAtOffset(flat *sqlir.FlatAST, off int) uint32 {
	if flat == nil || !flat.HasKind(googlesql.ASTNodeKindAstFunctionCall) {
		return sqlir.InvalidNode
	}

	best := sqlir.InvalidNode
	bestLen := int(^uint(0) >> 1)
	for i := uint32(0); int(i) < len(flat.Nodes); i++ {
		if flat.Kind(i) != googlesql.ASTNodeKindAstFunctionCall {
			continue
		}

		pe := flat.Nodes[i].FirstChild
		if pe == sqlir.InvalidNode {
			continue
		}

		s, e, has := flat.NodeSpan(pe)
		if has && off >= s && off < e && (e-s) < bestLen {
			best = i
			bestLen = e - s
		}
	}

	return best
}

func makeTableHover(snap *DocumentSnapshot, st *AnalyzedStatement, meta *catalog.TableMeta, s, e int) *Hover {
	var b strings.Builder
	kind := string(meta.Type)
	if kind == "" {
		kind = "TABLE"
	}

	fmt.Fprintf(&b, "### `%s` (`%s`)\n", meta.Ref.FullName(), kind)
	if meta.Description != "" {
		fmt.Fprintf(&b, "\n%s\n", meta.Description)
	}

	if pi := meta.EffectivePartitioning(); pi != nil {
		partTarget := pi.Field
		if partTarget == "" {
			partTarget = "_PARTITIONTIME"
		}

		partUnit := pi.Type
		if partUnit == "" {
			partUnit = string(pi.Kind)
		}

		req := ""
		if meta.EffectiveRequirePartitionFilter() {
			req = " (`require_partition_filter = true`)"
		}
		fmt.Fprintf(&b, "\n**Partitioned by:** `%s(%s)`%s\n", partUnit, partTarget, req)
	}

	if meta.Clustering != nil && len(meta.Clustering.Fields) > 0 {
		fmt.Fprintf(&b, "\n**Clustered by:** `%s`\n", strings.Join(meta.Clustering.Fields, "`, `"))
	}

	if meta.NumRows != nil || meta.NumBytes != nil {
		// Price the scan with the statement's own cost directives, as its
		// code lens and cost estimate do.
		writeTableHoverStats(&b, statementCostOptions(snap, statementIndexOf(snap, st)), meta)
	}

	if len(meta.Schema) > 0 {
		b.WriteString("\n| Column | Type | Mode | Attributes | Description |\n|---|---|---|---|---|\n")
		limit := min(len(meta.Schema), maxHoverTableRows)
		for i := range limit {
			col := &meta.Schema[i]
			attrs := columnAttributeBadges(meta, col.Name, false)
			desc := escapeMarkdownTableCell(col.Description)
			fmt.Fprintf(
				&b,
				"| `%s` | `%s` | `%s` | %s | %s |\n",
				escapeMarkdownTableCell(col.Name),
				escapeMarkdownTableCell(col.SQLType()),
				col.EffectiveMode(),
				attrs,
				desc,
			)
		}
		if rem := len(meta.Schema) - limit; rem > 0 {
			fmt.Fprintf(&b, "\n*... +%d more columns*\n", rem)
		}
	}

	return makeHoverAtLocalSpan(snap, st, b.String(), s, e)
}

func makeColumnHover(
	snap *DocumentSnapshot,
	st *AnalyzedStatement,
	col *catalog.ColumnMeta,
	colPath string,
	meta *catalog.TableMeta,
	isPseudo bool,
	s, e int,
) *Hover {
	fullName := ""
	if meta != nil {
		fullName = meta.Ref.FullName()
	}

	var b strings.Builder
	b.Grow(64 + len(colPath) + len(fullName) + len(col.Description))
	b.WriteString("**`")
	b.WriteString(colPath)
	b.WriteString("`** : `")
	b.WriteString(col.SQLType())
	b.WriteString("` (`")
	b.WriteString(string(col.EffectiveMode()))
	b.WriteString("`)\n")
	if fullName != "" {
		b.WriteString("\nTable: `")
		b.WriteString(fullName)
		b.WriteString("`\n")
	}

	if badges := columnAttributeBadges(meta, colPath, isPseudo); badges != "" {
		b.WriteString("\nAttributes: ")
		b.WriteString(badges)
		b.WriteByte('\n')
	}

	if col.Description != "" {
		b.WriteByte('\n')
		b.WriteString(col.Description)
		b.WriteByte('\n')
	}

	return makeHoverAtLocalSpan(snap, st, b.String(), s, e)
}

func makeSimpleTypeHover(snap *DocumentSnapshot, st *AnalyzedStatement, name, sqlType string, s, e int) *Hover {
	if sqlType == "" {
		sqlType = "UNKNOWN"
	}

	val := fmt.Sprintf("**`%s`** : `%s`", name, sqlType)

	return makeHoverAtLocalSpan(snap, st, val, s, e)
}

func columnAttributeBadges(meta *catalog.TableMeta, colPath string, isPseudo bool) string {
	var badges []string
	if isPseudo || strings.EqualFold(colPath, "_PARTITIONTIME") ||
		strings.EqualFold(colPath, "_PARTITIONDATE") ||
		strings.EqualFold(colPath, "_TABLE_SUFFIX") {
		badges = append(badges, "`[PSEUDO]`")
	}

	if meta != nil && meta.IsPartitionColumn(colPath) {
		badges = append(badges, "`[PARTITION]`")
	}

	if meta != nil {
		if rank, ok := meta.ClusterRank(colPath); ok {
			badges = append(badges, fmt.Sprintf("`[CLUSTER #%d]`", rank))
		}
	}

	return strings.Join(badges, " ")
}

func makeHoverAtLocalSpan(snap *DocumentSnapshot, st *AnalyzedStatement, md string, s, e int) *Hover {
	var rngPtr *syntax.Range
	if s >= 0 && e > s {
		if os, oe, ok := shadowSpanToOrig(snap.Projected.OffsetMap, st.ShadowSpan.Start+s, st.ShadowSpan.Start+e); ok {
			r := snap.LineIndex.RangeAt(os, oe)
			rngPtr = &r
		}
	}

	return &Hover{
		Contents: MarkupContent{
			Kind:  "markdown",
			Value: strings.TrimSpace(md),
		},
		Range: rngPtr,
	}
}

func formatGoogleSQLType(t googlesql.Googlesql_TypeNode) string {
	if isNilNode(t) {
		return "UNKNOWN"
	}

	if tnNode, ok := t.(interface {
		TypeName(googlesql.ProductMode) (string, error)
	}); ok {
		if tn, err := tnNode.TypeName(googlesql.ProductModeProductExternal); err == nil && tn != "" {
			return tn
		}
	}

	if dbg, err := t.DebugString(false); err == nil && dbg != "" {
		return dbg
	}

	return "UNKNOWN"
}
