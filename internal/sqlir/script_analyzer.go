package sqlir

import (
	"runtime"
	"slices"
	"strings"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/syntax"
	"github.com/paulourio/bqlang/internal/wasm"
)

// DeclaredVarInfo records a DECLARE or FOR...IN variable extracted from a script statement.
type DeclaredVarInfo struct {
	Name            string
	TypeSQL         string
	TypeName        string
	Fields          []catalog.ColumnMeta
	LocalStart      int
	LocalEnd        int
	LocalScopeStart int
	LocalScopeEnd   int
	OrigSpan        syntax.ByteSpan
	BlockScoped     bool
	ScopeSpan       syntax.ByteSpan
}

// TempTableInfo records a CREATE [TEMP] TABLE, ALTER TABLE, or DROP TABLE
// overlay event extracted from a statement.
type TempTableInfo struct {
	Ref           catalog.TableRef
	Meta          *catalog.TableMeta
	LocalSpan     syntax.ByteSpan
	OrigSpan      syntax.ByteSpan
	StmtLocalSpan syntax.ByteSpan
	StmtOrigSpan  syntax.ByteSpan
	Dropped       bool
	IsAlter       bool
	IsTemp        bool
}

// RoutineDeclInfo records the declaration span of a script-defined routine
// (FUNCTION, AGGREGATE FUNCTION, TABLE FUNCTION, PROCEDURE, or MODEL).
type RoutineDeclInfo struct {
	Kind          catalog.RoutineKind
	Name          []string
	LocalSpan     syntax.ByteSpan
	OrigSpan      syntax.ByteSpan
	StmtLocalSpan syntax.ByteSpan
	StmtOrigSpan  syntax.ByteSpan
}

// InnerAnalyzeResult records per-statement analysis errors and ref resolution
// within a top-level statement or procedural script block.
type InnerAnalyzeResult struct {
	Err                error
	Line               int
	Col                int
	Message            string
	HasExprPlaceholder bool
	UnresolvedRefs     []catalog.TableRef
	PendingRefs        []catalog.TableRef
}

// ScriptAnalyzerOptions configures optional metadata tracking on ScriptAnalyzer.
// The zero value runs lean resolution without declaration history, overlay
// digest hashing, or retained WASM output handles.
type ScriptAnalyzerOptions struct {
	ParserOpts *googlesql.ParserOptions
	// TrackDeclarations records DeclaredVarInfo, TempTableInfo, Routines,
	// block-scoped variable spans, and incremental OverlayDigest.
	TrackDeclarations bool
	// KeepWASMOutputs retains AnalyzerOutput, ResolvedStatementNode, Catalog,
	// and FOR...IN ParserOutput handles on ScriptStatementResult.
	KeepWASMOutputs bool
	// ForLint extracts lean FlatResolved arenas (ExtractFlatResolvedForLintLocked)
	// and skips editor-only suggestion targets.
	ForLint bool
}

// ScriptStatementInput supplies one parsed top-level script statement to
// ScriptAnalyzer.ProcessStatementLocked.
type ScriptStatementInput struct {
	SQL         string
	ASTStmt     googlesql.ASTStatementNode
	FlatAST     *FlatAST
	OffsetMap   *syntax.OffsetMap
	ShadowStart int
	// OnResolved is invoked synchronously for each resolved top-level or inner
	// SQL statement with its matching FlatAST and FlatResolved.
	OnResolved func(flatAST *FlatAST, fr *FlatResolved)
}

// ScriptStatementResult collects the analysis products for one top-level
// script statement (which may contain multiple inner procedural statements).
type ScriptStatementResult struct {
	AnalyzerOut        *googlesql.AnalyzerOutput
	AnalyzerOuts       []*googlesql.AnalyzerOutput
	Catalog            *catalog.Catalog
	ResolvedStmt       googlesql.ResolvedStatementNode
	ResolvedStmts      []googlesql.ResolvedStatementNode
	LoopQueries        []*googlesql.ParserOutput
	FlatResolved       []*FlatResolved
	InnerResults       []InnerAnalyzeResult
	AnalyzeErr         error
	AnalyzeErrLine     int
	AnalyzeErrCol      int
	AnalyzeErrMsg      string
	UnresolvedRefs     []catalog.TableRef
	PendingRefs        []catalog.TableRef
	SuggestTargets     []string
	DeclaredVars       []DeclaredVarInfo
	TempTables         []TempTableInfo
	Routines           []catalog.ScriptRoutine
	RoutineDecls       []RoutineDeclInfo
	HasExprPlaceholder bool
}

type blockVarRestore struct {
	lower   string
	prev    DeclaredVarInfo
	hadPrev bool
}

type scriptBlockScopeFrame struct {
	localEnd int
	origEnd  int
	unbinds  []func()
	restores []blockVarRestore
}

// ScriptAnalyzer executes BigQuery procedural script resolution across a
// sequence of statements, maintaining DECLARE scopes, FOR...IN loop variables,
// CREATE/ALTER TABLE overlays, script routines, and lazy catalog rebuilds.
//
// All methods that touch GoogleSQL AST/Resolved handles must run under
// wasm.WithLock.
type ScriptAnalyzer struct {
	store         *catalog.Store
	tf            *googlesql.TypeFactory
	overlay       *catalog.ScriptOverlay
	overlayTables map[string]*catalog.TableMeta
	analyzerOpts  *googlesql.AnalyzerOptions
	parserOpts    *googlesql.ParserOptions
	cat           *catalog.Catalog

	// catStale is set when the overlay gained or unbound variables since cat
	// was built; Catalog() lazily rebuilds cat before its next use so runs of
	// DECLARE statements rebuild the catalog once instead of O(N) times.
	catStale      bool
	catalogBuilds uint64

	trackDecls      bool
	keepWASMOutputs bool
	forLint         bool

	// Declaration & overlay digest state (populated only when trackDecls is true).
	declaredVars    map[string]DeclaredVarInfo
	allDeclVars     []DeclaredVarInfo
	allTempTbls     []TempTableInfo
	allRoutines     []catalog.ScriptRoutine
	allRoutineDecls []RoutineDeclInfo
	varHash         [32]byte
	tblHash         [32]byte
	routineHash     [32]byte
	overlayCount    uint64
	overlayHash     [32]byte

	// loopUntyped names the variables of enclosing FOR ... IN loops whose
	// query failed to analyze; see catalog.IsUntypedLoopVariableError.
	loopUntyped []string
	blockScopes []scriptBlockScopeFrame
}

// NewScriptAnalyzer constructs a ScriptAnalyzer backed by store and analyzerOpts.
// Must be called under wasm.WithLock.
func NewScriptAnalyzer(
	store *catalog.Store,
	analyzerOpts *googlesql.AnalyzerOptions,
	opts ScriptAnalyzerOptions,
) (*ScriptAnalyzer, error) {
	tf, err := googlesql.NewTypeFactory()
	if err != nil {
		return nil, err
	}

	overlay, err := catalog.NewScriptOverlay(tf)
	if err != nil {
		return nil, err
	}

	cat, err := catalog.NewCatalogForAnalysis(store, nil, overlay)
	if err != nil {
		return nil, err
	}

	sa := &ScriptAnalyzer{
		store:           store,
		tf:              tf,
		overlay:         overlay,
		analyzerOpts:    analyzerOpts,
		parserOpts:      opts.ParserOpts,
		cat:             cat,
		catalogBuilds:   1,
		trackDecls:      opts.TrackDeclarations,
		keepWASMOutputs: opts.KeepWASMOutputs,
		forLint:         opts.ForLint,
	}
	if opts.TrackDeclarations {
		sa.declaredVars = make(map[string]DeclaredVarInfo)
	}

	return sa, nil
}

// Catalog returns the analysis catalog with every variable the overlay holds,
// rebuilding it lazily if variables were added or unbound since the last build.
// If the rebuild fails, the previous catalog stays in use.
func (s *ScriptAnalyzer) Catalog() *catalog.Catalog {
	if s.catStale {
		s.catStale = false
		s.catalogBuilds++

		if cat, err := catalog.NewCatalogForAnalysis(s.store, nil, s.overlay); err == nil {
			s.cat = cat
		}
	}

	return s.cat
}

// CatalogIfFresh returns the current catalog if no variable changes are pending
// a rebuild, or nil if the catalog is stale.
func (s *ScriptAnalyzer) CatalogIfFresh() *catalog.Catalog {
	if s == nil || s.catStale {
		return nil
	}

	return s.cat
}

// CatalogBuilds returns the number of analysis catalogs constructed by s.
func (s *ScriptAnalyzer) CatalogBuilds() uint64 {
	if s == nil {
		return 0
	}

	return s.catalogBuilds
}

// Store returns the backing catalog.Store.
func (s *ScriptAnalyzer) Store() *catalog.Store {
	if s == nil {
		return nil
	}

	return s.store
}

// TypeFactory returns the GoogleSQL TypeFactory owned by s.
func (s *ScriptAnalyzer) TypeFactory() *googlesql.TypeFactory {
	if s == nil {
		return nil
	}

	return s.tf
}

// AnalyzerOptions returns the GoogleSQL AnalyzerOptions used by s.
func (s *ScriptAnalyzer) AnalyzerOptions() *googlesql.AnalyzerOptions {
	if s == nil {
		return nil
	}

	return s.analyzerOpts
}

// OverlayDigest returns the current SHA-256 digest of all top-level script
// overlay declarations (variables, tables, and routines). Returns the zero
// digest when the top-level overlay is empty or TrackDeclarations is false.
func (s *ScriptAnalyzer) OverlayDigest() [32]byte {
	if s == nil {
		return [32]byte{}
	}

	return s.overlayHash
}

// OverlayTable returns the current overlay TableMeta for normalizedKey, if any.
func (s *ScriptAnalyzer) OverlayTable(normalizedKey string) *catalog.TableMeta {
	if s == nil || s.overlayTables == nil {
		return nil
	}

	return s.overlayTables[normalizedKey]
}

// DeclaredVars returns a copy of all script DECLARE variables recorded so far.
func (s *ScriptAnalyzer) DeclaredVars() []DeclaredVarInfo {
	if s == nil || len(s.allDeclVars) == 0 {
		return nil
	}

	return slices.Clone(s.allDeclVars)
}

// TempTables returns a copy of all script CREATE/ALTER TABLE overlays recorded so far.
func (s *ScriptAnalyzer) TempTables() []TempTableInfo {
	if s == nil || len(s.allTempTbls) == 0 {
		return nil
	}

	return slices.Clone(s.allTempTbls)
}

// Routines returns a copy of all script routines recorded so far.
func (s *ScriptAnalyzer) Routines() []catalog.ScriptRoutine {
	if s == nil || len(s.allRoutines) == 0 {
		return nil
	}

	return slices.Clone(s.allRoutines)
}

// RoutineDecls returns a copy of all script routine declaration spans recorded so far.
func (s *ScriptAnalyzer) RoutineDecls() []RoutineDeclInfo {
	if s == nil || len(s.allRoutineDecls) == 0 {
		return nil
	}

	return slices.Clone(s.allRoutineDecls)
}

func (s *ScriptAnalyzer) defaultProjectDataset() (string, string) {
	if s.store == nil {
		return "", ""
	}

	return s.store.DefaultProject(), s.store.DefaultDataset()
}

// ProcessStatementLocked resolves one parsed top-level statement (including
// recursive procedural blocks) and writes all products into out.
// Must be called under wasm.WithLock.
func (s *ScriptAnalyzer) ProcessStatementLocked(in ScriptStatementInput, out *ScriptStatementResult) {
	s.processNodeLocked(in.SQL, in.ASTStmt, in.FlatAST, false, in.OffsetMap, in.ShadowStart, in.OnResolved, out)
}

func (s *ScriptAnalyzer) processNodeLocked(
	stmtSQL string,
	astStmt googlesql.ASTStatementNode,
	flatAST *FlatAST,
	isInner bool,
	om *syntax.OffsetMap,
	shadowStart int,
	onResolved func(*FlatAST, *FlatResolved),
	res *ScriptStatementResult,
) {
	if isNilASTNode(astStmt) {
		return
	}

	if varDecl, ok := astStmt.(*googlesql.ASTVariableDeclaration); ok {
		s.registerDeclaredVarsLocked(stmtSQL, om, shadowStart, varDecl, res)

		return
	}

	if s.recurseControlStmtLocked(stmtSQL, astStmt, flatAST, om, shadowStart, onResolved, res) {
		return
	}

	isSQL, err := astStmt.IsSqlStatement()
	if err != nil || !isSQL {
		return
	}

	nodeSQL := stmtSQL
	nodeFlat := flatAST
	if isInner || nodeFlat == nil {
		nodeSQL, nodeFlat = extractInnerStatementFlatASTLocked(stmtSQL, astStmt, flatAST)
	}

	_ = s.analyzeSQLNodeLocked(nodeSQL, astStmt, nodeFlat, om, shadowStart, onResolved, res)
}

// extractInnerStatementFlatASTLocked masks stmtSQL outside astStmt's byte
// range (preserving line/column offsets) and extracts a FlatAST rooted at
// astStmt so CALL argument counts, stub named-argument retries, TVF arguments,
// and routine declarations operate on the inner statement rather than its
// enclosing procedural block.
func extractInnerStatementFlatASTLocked(
	stmtSQL string,
	astStmt googlesql.ASTStatementNode,
	fallback *FlatAST,
) (string, *FlatAST) {
	so, eo, ok := astNodeByteRangeLocked(astStmt)
	if !ok || eo > len(stmtSQL) {
		return stmtSQL, fallback
	}

	innerSQL := syntax.MaskOutside(stmtSQL, so, eo)
	innerTokens, innerMask := syntax.ScanWithFlags(innerSQL)
	if extracted, err := ExtractFlatASTLocked(innerSQL, astStmt, innerTokens, innerMask); err == nil && extracted != nil {
		return innerSQL, extracted
	}

	return innerSQL, fallback
}

func (s *ScriptAnalyzer) recurseControlStmtLocked(
	stmtSQL string,
	astStmt googlesql.ASTStatementNode,
	flatAST *FlatAST,
	om *syntax.OffsetMap,
	shadowStart int,
	onResolved func(*FlatAST, *FlatResolved),
	res *ScriptStatementResult,
) bool {
	switch stmt := astStmt.(type) {
	case *googlesql.ASTBeginEndBlock:
		s.walkBeginEndLocked(stmtSQL, stmt, flatAST, om, shadowStart, onResolved, res)

		return true
	case *googlesql.ASTIfStatement:
		s.walkIfStmtLocked(stmtSQL, stmt, flatAST, om, shadowStart, onResolved, res)

		return true
	case *googlesql.ASTCaseStatement:
		s.walkCaseStmtLocked(stmtSQL, stmt, flatAST, om, shadowStart, onResolved, res)

		return true
	case *googlesql.ASTWhileStatement:
		body, _ := stmt.Body()
		s.walkStmtListLocked(stmtSQL, body, flatAST, om, shadowStart, onResolved, res)

		return true
	case *googlesql.ASTRepeatStatement:
		body, _ := stmt.Body()
		s.walkStmtListLocked(stmtSQL, body, flatAST, om, shadowStart, onResolved, res)

		return true
	case *googlesql.ASTForInStatement:
		s.walkForInLocked(stmtSQL, stmt, flatAST, om, shadowStart, onResolved, res)

		return true
	case *googlesql.ASTLoopStatement:
		body, _ := stmt.Body()
		s.walkStmtListLocked(stmtSQL, body, flatAST, om, shadowStart, onResolved, res)

		return true
	default:
		return false
	}
}

func (s *ScriptAnalyzer) pushBlockScope(localEnd, origEnd int) {
	s.blockScopes = append(s.blockScopes, scriptBlockScopeFrame{
		localEnd: localEnd,
		origEnd:  origEnd,
	})
}

func (s *ScriptAnalyzer) popBlockScope() {
	if len(s.blockScopes) == 0 {
		return
	}

	frame := s.blockScopes[len(s.blockScopes)-1]
	s.blockScopes = s.blockScopes[:len(s.blockScopes)-1]

	for _, unbind := range slices.Backward(frame.unbinds) {
		unbind()
	}

	for _, r := range slices.Backward(frame.restores) {
		if r.hadPrev {
			s.declaredVars[r.lower] = r.prev
		} else {
			delete(s.declaredVars, r.lower)
		}
	}

	if len(frame.unbinds) > 0 {
		s.catStale = true
	}
}

func (s *ScriptAnalyzer) walkBeginEndLocked(
	stmtSQL string,
	blk *googlesql.ASTBeginEndBlock,
	flatAST *FlatAST,
	om *syntax.OffsetMap,
	shadowStart int,
	onResolved func(*FlatAST, *FlatResolved),
	res *ScriptStatementResult,
) {
	hl, _ := blk.HandlerList()
	bodyEnd, bodyOrigEnd := s.beginEndBodyBoundsLocked(blk, hl, om, shadowStart)

	sl, _ := blk.StatementListNode()
	s.pushBlockScope(bodyEnd, bodyOrigEnd)
	s.walkStmtListLocked(stmtSQL, sl, flatAST, om, shadowStart, onResolved, res)
	s.popBlockScope()

	if isNilASTNode(hl) {
		return
	}

	bs, be, hasSpan := 0, 0, false
	if s.trackDecls {
		bs, be, hasSpan = astNodeByteRangeLocked(blk)
	}

	prevOpts := s.analyzerOpts
	if excOpts, err := wasm.SharedExceptionAnalyzerOptionsLocked(); err == nil && excOpts != nil {
		s.analyzerOpts = excOpts
	}
	defer func() {
		s.analyzerOpts = prevOpts
	}()

	walkASTChildrenLocked(hl, func(child googlesql.ASTNode) {
		h, ok := child.(*googlesql.ASTExceptionHandler)
		if !ok || isNilASTNode(h) {
			return
		}

		hLocalEnd, hOrigEnd := s.exceptionHandlerBoundsLocked(h, bs, be, hasSpan, om, shadowStart)
		hsl, _ := h.StatementList()
		s.pushBlockScope(hLocalEnd, hOrigEnd)
		s.walkStmtListLocked(stmtSQL, hsl, flatAST, om, shadowStart, onResolved, res)
		s.popBlockScope()
	})
}

func (s *ScriptAnalyzer) beginEndBodyBoundsLocked(
	blk *googlesql.ASTBeginEndBlock,
	hl *googlesql.ASTExceptionHandlerList,
	om *syntax.OffsetMap,
	shadowStart int,
) (bodyEnd, bodyOrigEnd int) {
	if !s.trackDecls {
		return 0, 0
	}

	bs, be, hasSpan := astNodeByteRangeLocked(blk)
	bodyEnd = be
	bodyHasSpan := hasSpan
	if !isNilASTNode(hl) {
		if hs, _, hasHSpan := astNodeByteRangeLocked(hl); hasHSpan && (!bodyHasSpan || hs < bodyEnd) {
			bodyEnd = hs
			bodyHasSpan = true
		}
	}

	if bodyHasSpan {
		_, bodyOrigEnd = shadowSpanToBestOrig(om, shadowStart+bs, shadowStart+bodyEnd)
	}

	return bodyEnd, bodyOrigEnd
}

func (s *ScriptAnalyzer) exceptionHandlerBoundsLocked(
	h *googlesql.ASTExceptionHandler,
	blkStart, blkEnd int,
	blkHasSpan bool,
	om *syntax.OffsetMap,
	shadowStart int,
) (hLocalEnd, hOrigEnd int) {
	if !s.trackDecls {
		return 0, 0
	}

	hLocalEnd = blkEnd
	if hs, he, hasHSpan := astNodeByteRangeLocked(h); hasHSpan {
		hLocalEnd = he
		_, hOrigEnd = shadowSpanToBestOrig(om, shadowStart+hs, shadowStart+he)
	} else if blkHasSpan {
		_, hOrigEnd = shadowSpanToBestOrig(om, shadowStart+blkStart, shadowStart+blkEnd)
	}

	return hLocalEnd, hOrigEnd
}

func (s *ScriptAnalyzer) walkIfStmtLocked(
	stmtSQL string,
	ifStmt *googlesql.ASTIfStatement,
	flatAST *FlatAST,
	om *syntax.OffsetMap,
	shadowStart int,
	onResolved func(*FlatAST, *FlatResolved),
	res *ScriptStatementResult,
) {
	thenList, _ := ifStmt.ThenList()
	s.walkStmtListLocked(stmtSQL, thenList, flatAST, om, shadowStart, onResolved, res)

	if elseifs, _ := ifStmt.ElseifClauses(); !isNilASTNode(elseifs) {
		walkASTChildrenLocked(elseifs, func(child googlesql.ASTNode) {
			if ec, ok := child.(*googlesql.ASTElseifClause); ok && !isNilASTNode(ec) {
				body, _ := ec.Body()
				s.walkStmtListLocked(stmtSQL, body, flatAST, om, shadowStart, onResolved, res)
			}
		})
	}

	elseList, _ := ifStmt.ElseList()
	s.walkStmtListLocked(stmtSQL, elseList, flatAST, om, shadowStart, onResolved, res)
}

func (s *ScriptAnalyzer) walkCaseStmtLocked(
	stmtSQL string,
	caseStmt *googlesql.ASTCaseStatement,
	flatAST *FlatAST,
	om *syntax.OffsetMap,
	shadowStart int,
	onResolved func(*FlatAST, *FlatResolved),
	res *ScriptStatementResult,
) {
	if whens, _ := caseStmt.WhenThenClauses(); !isNilASTNode(whens) {
		walkASTChildrenLocked(whens, func(child googlesql.ASTNode) {
			if wc, ok := child.(*googlesql.ASTWhenThenClause); ok && !isNilASTNode(wc) {
				body, _ := wc.Body()
				s.walkStmtListLocked(stmtSQL, body, flatAST, om, shadowStart, onResolved, res)
			}
		})
	}

	elseList, _ := caseStmt.ElseList()
	s.walkStmtListLocked(stmtSQL, elseList, flatAST, om, shadowStart, onResolved, res)
}

func (s *ScriptAnalyzer) walkForInLocked(
	stmtSQL string,
	forIn *googlesql.ASTForInStatement,
	flatAST *FlatAST,
	om *syntax.OffsetMap,
	shadowStart int,
	onResolved func(*FlatAST, *FlatResolved),
	res *ScriptStatementResult,
) {
	body, _ := forIn.Body()
	unbind := s.bindForInVariableLocked(stmtSQL, forIn, flatAST, om, shadowStart, onResolved, res)
	s.walkStmtListLocked(stmtSQL, body, flatAST, om, shadowStart, onResolved, res)
	unbind()
}

func (s *ScriptAnalyzer) bindForInVariableLocked(
	stmtSQL string,
	forIn *googlesql.ASTForInStatement,
	flatAST *FlatAST,
	om *syntax.OffsetMap,
	shadowStart int,
	onResolved func(*FlatAST, *FlatResolved),
	res *ScriptStatementResult,
) func() {
	noop := func() {}

	variable, _ := forIn.Variable()
	query, _ := forIn.Query()
	if s.parserOpts == nil || isNilASTNode(variable) || isNilASTNode(query) {
		return noop
	}

	name, err := variable.GetAsString()
	qs, qe, ok := astNodeByteRangeLocked(query)
	if err != nil || name == "" || !ok || qe > len(stmtSQL) {
		return noop
	}

	// Analyze the query on its own, at its own offsets, so its errors and
	// tokens map back to the statement.
	querySQL := syntax.MaskOutside(stmtSQL, qs, qe)
	parsed, parseErr := googlesql.ParseStatement(querySQL, s.parserOpts)
	if parseErr != nil {
		return noop
	}

	queryStmt, stmtErr := parsed.Statement()
	if stmtErr != nil || isNilASTNode(queryStmt) {
		runtime.KeepAlive(parsed)

		return noop
	}

	if s.keepWASMOutputs {
		res.LoopQueries = append(res.LoopQueries, parsed)
	}

	queryTokens, queryMask := syntax.ScanWithFlags(querySQL)
	queryFlat := flatAST
	if extracted, extractErr := ExtractFlatASTLocked(querySQL, queryStmt, queryTokens, queryMask); extractErr == nil && extracted != nil {
		queryFlat = extracted
	}

	out := s.analyzeSQLNodeLocked(querySQL, queryStmt, queryFlat, om, shadowStart, onResolved, res)

	recType, fields, typed := s.extractLoopRecordTypeLocked(out)
	runtime.KeepAlive(out)
	runtime.KeepAlive(parsed)

	if !typed {
		// The query's error, if any, is reported; references to the
		// variable in the body would only repeat it.
		prevUntyped := s.loopUntyped
		s.loopUntyped = append(slices.Clip(s.loopUntyped), name)

		return func() { s.loopUntyped = prevUntyped }
	}

	unbind, bindErr := s.overlay.BindVariable(name, recType)
	if bindErr != nil {
		return noop
	}

	if s.trackDecls {
		s.recordForInDeclaredVarLocked(forIn, variable, qe, recType, fields, om, shadowStart, res)
	}

	s.catStale = true

	return func() {
		unbind()
		s.catStale = true
	}
}

func (s *ScriptAnalyzer) extractLoopRecordTypeLocked(out *googlesql.AnalyzerOutput) (googlesql.Googlesql_TypeNode, []catalog.ColumnMeta, bool) {
	if out == nil {
		return nil, nil, false
	}

	rs, rsErr := out.ResolvedStatement()
	if rsErr != nil || isNilResolvedNode(rs) {
		return nil, nil, false
	}

	recType, typed := catalog.LoopRecordType(s.tf, rs)
	if !typed {
		return nil, nil, false
	}

	var fields []catalog.ColumnMeta
	if s.trackDecls {
		fields = loopQueryColumnMetasLocked(rs)
	}

	return recType, fields, true
}

func loopQueryColumnMetasLocked(rs googlesql.ResolvedStatementNode) []catalog.ColumnMeta {
	query, ok := rs.(*googlesql.ResolvedQueryStmt)
	if !ok || isNilResolvedNode(query) {
		return nil
	}

	cols, err := query.OutputColumnList()
	if err != nil || len(cols) == 0 {
		return nil
	}

	overlayCols := make([]catalog.OverlayColumn, 0, len(cols))
	for _, oc := range cols {
		if isNilResolvedNode(oc) {
			continue
		}
		colName, _ := oc.Name()
		rc, colErr := oc.Column()
		if colErr != nil || isNilResolvedNode(rc) {
			continue
		}
		tp, typeErr := rc.Type()
		if typeErr != nil || isNilResolvedNode(tp) {
			continue
		}
		overlayCols = append(overlayCols, catalog.OverlayColumn{Name: colName, Type: tp})
	}

	return catalog.NewOverlayTableMeta(catalog.TableRef{}, overlayCols, false).Schema
}

func (s *ScriptAnalyzer) walkStmtListLocked(
	stmtSQL string,
	sl *googlesql.ASTStatementList,
	flatAST *FlatAST,
	om *syntax.OffsetMap,
	shadowStart int,
	onResolved func(*FlatAST, *FlatResolved),
	res *ScriptStatementResult,
) {
	if isNilASTNode(sl) {
		return
	}

	walkASTChildrenLocked(sl, func(child googlesql.ASTNode) {
		if childStmt, ok := child.(googlesql.ASTStatementNode); ok && !isNilASTNode(childStmt) {
			s.processNodeLocked(stmtSQL, childStmt, flatAST, true, om, shadowStart, onResolved, res)
		}
	})
}

func (s *ScriptAnalyzer) analyzeSQLNodeLocked(
	stmtSQL string,
	astStmt googlesql.ASTStatementNode,
	flatAST *FlatAST,
	om *syntax.OffsetMap,
	shadowStart int,
	onResolved func(*FlatAST, *FlatResolved),
	res *ScriptStatementResult,
) *googlesql.AnalyzerOutput {
	if strings.Contains(stmtSQL, "__bqpls_expr_") {
		res.HasExprPlaceholder = true

		return nil
	}

	cat := s.Catalog()

	// Query arguments of table-valued functions analyze first, before the
	// mark, so their misses are not the statement's.
	queryArgs := AnalyzeTVFQueryArgs(flatAST, func(sql string) ([]catalog.ColumnMeta, bool) {
		return cat.QueryColumns(sql, s.analyzerOpts, s.tf)
	})
	scriptTVFs := TVFOutputs(flatAST, cat.TableColumns, queryArgs, func(call TVFCall) ([]catalog.ColumnMeta, bool) {
		return cat.TVFCallOutput(call, s.analyzerOpts)
	})
	mark := cat.Mark()

	cat.SetTVFInputs(TVFTableInputs(flatAST, cat.TableColumns, queryArgs))
	cat.SetTVFOutputs(scriptTVFs)
	cat.SetCallArguments(CallArgumentCount(flatAST))
	out, err := googlesql.AnalyzeStatementFromParserAST(
		astStmt,
		s.analyzerOpts,
		stmtSQL,
		cat.GoogleSQLCatalog(),
		s.tf,
	)
	if err != nil && strings.Contains(err.Error(), "Positional parameters are not supported") {
		if setErr := s.analyzerOpts.SetParameterMode(googlesql.ParameterModeParameterPositional); setErr == nil {
			out, err = googlesql.AnalyzeStatementFromParserAST(
				astStmt,
				s.analyzerOpts,
				stmtSQL,
				cat.GoogleSQLCatalog(),
				s.tf,
			)
			_ = s.analyzerOpts.SetParameterMode(googlesql.ParameterModeParameterNamed)
		}
	}
	// A stub's named arguments stop GoogleSQL before the rest of the
	// statement; the retry checks that rest.
	err = RetryWithoutStubNames(cat, mark, err, flatAST, s.analyzerOpts, s.tf, func(e error) catalog.ApproximationContext {
		line, col, _ := syntax.ParseGoogleSQLError(e)

		return ApproximationContext(flatAST, stmtSQL, line, col, cat.OpaqueFunctionsSince(mark), cat.TableColumnNames, queryArgs)
	})
	cat.SetTVFInputs(nil)
	cat.SetTVFOutputs(nil)
	cat.SetCallArguments(-1)

	if err != nil {
		s.registerRoutineFromDeclarationLocked(om, shadowStart, astStmt, flatAST, res)
		s.dropUnresolvedTableIfDropStmtLocked(om, shadowStart, astStmt, res)
	}

	defProj, defDS := s.defaultProjectDataset()
	stmtRefs := CollectStatementTableRefKeys(flatAST, defProj, defDS)
	stmtUnresolved, stmtPending := cat.MissedRefs(mark, stmtRefs)
	res.UnresolvedRefs = appendUniqueTableRefs(res.UnresolvedRefs, stmtUnresolved)
	res.PendingRefs = appendUniqueTableRefs(res.PendingRefs, stmtPending)
	if !s.forLint {
		if targets := cat.SuggestTargets(mark); len(targets) > 0 {
			res.SuggestTargets = slices.Compact(slices.Sorted(slices.Values(append(res.SuggestTargets, targets...))))
		}
	}

	if s.handleAnalyzeErrorLocked(stmtSQL, flatAST, cat, mark, queryArgs, err, stmtUnresolved, stmtPending, res) {
		return nil
	}

	return s.recordResolvedSuccessLocked(stmtSQL, astStmt, flatAST, out, cat, om, shadowStart, stmtUnresolved, stmtPending, onResolved, res)
}

func (s *ScriptAnalyzer) dropUnresolvedTableIfDropStmtLocked(
	om *syntax.OffsetMap,
	shadowStart int,
	astStmt googlesql.ASTStatementNode,
	res *ScriptStatementResult,
) {
	dropAST, ok := astStmt.(*googlesql.ASTDropStatement)
	if !ok || isNilASTNode(dropAST) {
		return
	}

	if sok, sokErr := dropAST.SchemaObjectKind(); sokErr != nil || sok != googlesql.SchemaObjectKindKTable {
		return
	}

	nameNode, _ := dropAST.Name()
	if isNilASTNode(nameNode) {
		return
	}

	if namePath, pathErr := nameNode.ToIdentifierVector(); pathErr == nil {
		s.dropOverlayTableLocked(om, shadowStart, astStmt, namePath, res)
	}
}

func (s *ScriptAnalyzer) recordForInDeclaredVarLocked(
	forIn *googlesql.ASTForInStatement,
	variable *googlesql.ASTIdentifier,
	qe int,
	recType googlesql.Googlesql_TypeNode,
	fields []catalog.ColumnMeta,
	om *syntax.OffsetMap,
	shadowStart int,
	res *ScriptStatementResult,
) {
	name, err := variable.GetAsString()
	if err != nil || name == "" {
		return
	}

	var ls, le int
	if vs, ve, hasVar := astNodeByteRangeLocked(variable); hasVar {
		ls, le = vs, ve
	}
	os, oe := shadowSpanToBestOrig(om, shadowStart+ls, shadowStart+le)
	scopeStartLocal := ls
	scopeStartOrig := os
	if qe > ls {
		scopeStartLocal = qe
		scopeStartOrig, _ = shadowSpanToBestOrig(om, shadowStart+qe, shadowStart+qe)
	}

	fs, fe, hasLoop := astNodeByteRangeLocked(forIn)
	scopeEndOrig := oe
	if hasLoop {
		_, scopeEndOrig = shadowSpanToBestOrig(om, shadowStart+fs, shadowStart+fe)
	}

	info := DeclaredVarInfo{
		Name:            name,
		TypeName:        formatGoogleSQLTypeLocked(recType),
		Fields:          fields,
		LocalStart:      ls,
		LocalEnd:        le,
		LocalScopeStart: scopeStartLocal,
		LocalScopeEnd:   fe,
		OrigSpan:        syntax.ByteSpan{Start: os, End: oe},
		BlockScoped:     true,
		ScopeSpan:       syntax.ByteSpan{Start: scopeStartOrig, End: scopeEndOrig},
	}
	s.allDeclVars = append(s.allDeclVars, info)
	res.DeclaredVars = append(res.DeclaredVars, info)
}

func (s *ScriptAnalyzer) handleAnalyzeErrorLocked(
	stmtSQL string,
	flatAST *FlatAST,
	cat *catalog.Catalog,
	mark catalog.AnalysisMark,
	queryArgs map[uint32][]catalog.ColumnMeta,
	err error,
	stmtUnresolved, stmtPending []catalog.TableRef,
	res *ScriptStatementResult,
) bool {
	approxCtx := func() catalog.ApproximationContext {
		line, col, _ := syntax.ParseGoogleSQLError(err)

		return ApproximationContext(flatAST, stmtSQL, line, col, cat.OpaqueFunctionsSince(mark), cat.TableColumnNames, queryArgs)
	}

	if cat.IsApproximationError(mark, err, approxCtx) || catalog.IsUntypedLoopVariableError(err, s.loopUntyped) {
		res.InnerResults = append(res.InnerResults, InnerAnalyzeResult{
			UnresolvedRefs: stmtUnresolved,
			PendingRefs:    stmtPending,
		})

		return true
	}

	if err == nil {
		return false
	}

	line, col, msg := syntax.ParseGoogleSQLError(err)
	if res.AnalyzeErr == nil {
		res.AnalyzeErr = err
		res.AnalyzeErrLine = line
		res.AnalyzeErrCol = col
		res.AnalyzeErrMsg = msg
	}

	res.InnerResults = append(res.InnerResults, InnerAnalyzeResult{
		Err:                err,
		Line:               line,
		Col:                col,
		Message:            msg,
		HasExprPlaceholder: strings.Contains(msg, "__bqpls_expr_"),
		UnresolvedRefs:     stmtUnresolved,
		PendingRefs:        stmtPending,
	})

	return true
}

func (s *ScriptAnalyzer) recordResolvedSuccessLocked(
	stmtSQL string,
	astStmt googlesql.ASTStatementNode,
	flatAST *FlatAST,
	out *googlesql.AnalyzerOutput,
	cat *catalog.Catalog,
	om *syntax.OffsetMap,
	shadowStart int,
	stmtUnresolved, stmtPending []catalog.TableRef,
	onResolved func(*FlatAST, *FlatResolved),
	res *ScriptStatementResult,
) *googlesql.AnalyzerOutput {
	res.InnerResults = append(res.InnerResults, InnerAnalyzeResult{
		UnresolvedRefs: stmtUnresolved,
		PendingRefs:    stmtPending,
	})
	if s.keepWASMOutputs {
		res.AnalyzerOut = out
		res.AnalyzerOuts = append(res.AnalyzerOuts, out)
		res.Catalog = cat
	}

	if out == nil {
		return nil
	}

	rs, rsErr := out.ResolvedStatement()
	if rsErr != nil || isNilResolvedNode(rs) {
		runtime.KeepAlive(out)

		return out
	}

	if s.keepWASMOutputs {
		res.ResolvedStmt = rs
		res.ResolvedStmts = append(res.ResolvedStmts, rs)
	}

	var (
		fr    *FlatResolved
		frErr error
	)
	if s.forLint {
		fr, frErr = ExtractFlatResolvedForLintLocked(stmtSQL, flatAST, rs, cat)
	} else {
		fr, frErr = ExtractFlatResolvedLocked(stmtSQL, flatAST, rs, cat)
	}
	if frErr == nil && fr != nil {
		res.FlatResolved = append(res.FlatResolved, fr)
		if onResolved != nil {
			onResolved(flatAST, fr)
		}
	}

	s.registerTempTableFromResolvedLocked(om, shadowStart, astStmt, rs, res)
	s.registerRoutineFromResolvedLocked(om, shadowStart, astStmt, rs, res)
	runtime.KeepAlive(out)

	return out
}

// CollectStatementTableRefKeys returns the lowercased full names of all table
// references in flatAST using catalog.TableRefFromPath.
func CollectStatementTableRefKeys(flatAST *FlatAST, defProj, defDS string) map[string]struct{} {
	if flatAST == nil {
		return nil
	}

	refs := flatAST.Scope().TableRefs()
	if len(refs) == 0 {
		return nil
	}

	keys := make(map[string]struct{}, len(refs))
	for _, tr := range refs {
		ref := catalog.TableRefFromPath(tr.Parts, defProj, defDS)
		if ref.Table != "" {
			keys[ref.NormalizedKey()] = struct{}{}
		}
	}

	return keys
}

func appendUniqueTableRefs(dst, add []catalog.TableRef) []catalog.TableRef {
	if len(add) == 0 {
		return dst
	}

	seen := make(map[string]struct{}, len(dst)+len(add))
	for _, ref := range dst {
		seen[ref.NormalizedKey()] = struct{}{}
	}

	for _, ref := range add {
		key := ref.NormalizedKey()
		if _, exists := seen[key]; exists {
			continue
		}

		seen[key] = struct{}{}
		dst = append(dst, ref)
	}

	return dst
}

func walkASTChildrenLocked(parent googlesql.ASTNode, fn func(googlesql.ASTNode)) {
	n, err := parent.NumChildren()
	if err != nil || n <= 0 {
		return
	}

	for i := range n {
		child, childErr := parent.Child(i)
		if childErr == nil && !isNilASTNode(child) {
			fn(child)
		}
	}
}

func astNodeByteRangeLocked(n googlesql.ASTNode) (start, end int, ok bool) {
	if isNilASTNode(n) {
		return 0, 0, false
	}

	loc, err := n.Location()
	if err != nil || loc == nil {
		return 0, 0, false
	}

	sp, sErr := loc.Start()
	ep, eErr := loc.End()
	if sErr != nil || eErr != nil || sp == nil || ep == nil {
		return 0, 0, false
	}

	so, soErr := sp.GetByteOffset()
	eo, eoErr := ep.GetByteOffset()
	if soErr != nil || eoErr != nil || so < 0 || eo < so {
		return 0, 0, false
	}

	return int(so), int(eo), true
}

func shadowSpanToBestOrig(om *syntax.OffsetMap, sStart, sEnd int) (int, int) {
	if om == nil {
		return sStart, sEnd
	}

	os, _ := om.ShadowByteToOrig(sStart)
	oe, _ := om.ShadowByteToOrig(sEnd)
	if oe < os {
		oe = os
	}

	return os, oe
}
