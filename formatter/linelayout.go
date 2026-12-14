package formatter

import (
	"slices"
	"strings"

	"github.com/paulourio/bqlang/internal/syntax"
)

// MaxLineLayoutBytes is the maximum byte span between stmtStart and lineStart
// that LineLayout inspects before returning ok == false.
const MaxLineLayoutBytes = 1 << 20

var defaultLineLayoutOpts = DefaultPrintOptions()

// Layout describes the suggested starting column for a line and the ordered
// alignment stops available for Tab and Backspace navigation.
type Layout struct {
	// Column is the 0-based rune column where the line's first non-whitespace
	// token should start.
	Column int
	// Stops holds the deduplicated, strictly ascending alignment columns across
	// the active frame stack, always including Column.
	Stops []int
}

type layoutFrameKind uint8

const (
	frameQuery layoutFrameKind = iota
	frameWith
	frameWithEntry
	frameCase
	frameBlock
	framePipe
	frameOver
	frameParen
	frameBracket
	frameUnmodeled
)

type queryClause uint8

const (
	clauseNone queryClause = iota
	clauseSelect
	clauseFrom
	clauseWhere
	clauseGroupBy
	clauseHaving
	clauseQualify
	clauseWindow
	clauseOrderBy
	clauseLimit
	clauseSetOp
	clauseUpdate
	clauseSet
	clauseDelete
	clauseInsert
	clauseValues
	clauseReturning
)

type layoutKW uint8

const (
	kwNone layoutKW = iota
	kwOther
	kwSelect
	kwFrom
	kwWhere
	kwGroup
	kwHaving
	kwQualify
	kwWindow
	kwOrder
	kwLimit
	kwUnion
	kwIntersect
	kwExcept
	kwSet
	kwWith
	kwRecursive
	kwAs
	kwOn
	kwJoin
	kwUsing
	kwBy
	kwAnd
	kwOr
	kwDistinct
	kwCase
	kwWhen
	kwThen
	kwElse
	kwElseif
	kwEnd
	kwIf
	kwBegin
	kwTransaction
	kwLoop
	kwWhile
	kwFor
	kwRepeat
	kwUntil
	kwException
	kwDo
	kwUpdate
	kwDelete
	kwInsert
	kwCreate
	kwAlter
	kwDrop
	kwExport
	kwOver
	kwPartition
	kwRows
	kwRange
	kwMerge
	kwGraph
	kwProperty
	kwProcedure
	kwFunction
	kwReturns
	kwValues
	kwReturn
	kwExecute
	kwImmediate
	kwMatchRecognize
	kwPivot
	kwUnpivot
	kwGraphTable
	kwOptions
	kwCall
	kwExtend
	kwAggregate
	kwRename
	kwStruct
	kwArray
	kwTable
	kwOpenParen
	kwCloseParen
	kwOpenBracket
	kwCloseBracket
	kwSemi
	kwColon
	kwDot
	kwPipe
	kwArrow
	kwEqual
	kwStar
)

type layoutFrame struct {
	kind layoutFrameKind

	// startCol is the opening column of the construct (e.g. SELECT, CASE, IF, '(', '|>').
	startCol int
	// riverEnd is the column immediately after the clause keyword river (e.g. startCol+6 for SELECT).
	riverEnd int
	// operandCol is where expressions, items, or body statements start inside this frame.
	operandCol int

	// Query-specific state.
	clause             queryClause
	clauseFirstExprCol int
	setOpLeftCol       int
	insertSawCols      bool
	riverBroken        bool
	hasOn              bool
	onCol              int
	onOperandCol       int

	// WITH-specific state.
	withExpectNextEntry bool

	// CASE-specific state.
	proceduralCase bool
	caseWhenCol    int
	caseThenCol    int
	caseMultiline  bool
	caseSawWhen    bool
	caseInWhenLHS  bool

	// Block-specific state (IF / BEGIN / LOOP / WHILE / FOR / REPEAT).
	blockWaitCond bool

	// OVER (...) window-spec state.
	overRiverEnd int

	// Paren-specific state.
	inOptions  bool
	afterSetOp bool
}

// LineLayout returns where the line starting at lineStart should begin, judged
// from the SQL text in src[stmtStart:lineStart] and the first words on the
// target line at src[lineStart:]. It uses only the lexical scanner in
// internal/syntax, never parses with GoogleSQL, and never acquires the WASM
// lock.
//
// The placement follows five rules and honors PrintOptions.Indentation,
// AlignLogicalWithClauses, IndentCaseWhen, IndentWithClause, and
// IndentWithEntries (falling back to DefaultPrintOptions when opts is nil):
//
//  1. Clause keywords (FROM, WHERE, GROUP, HAVING, QUALIFY, WINDOW, ORDER,
//     LIMIT, UNION, INTERSECT, EXCEPT, SET) right-align to the active query's
//     keyword river; keywords wider than the river fall back toward the river
//     start, clamped at column 0.
//  2. AND and OR follow AlignLogicalWithClauses inside WHERE, HAVING, QUALIFY,
//     and JOIN ON clauses.
//  3. Closing or branching keywords (), ], END, END IF, END CASE, END LOOP,
//     END WHILE, END FOR, END REPEAT, ELSE, ELSEIF, WHEN, THEN, UNTIL,
//     EXCEPTION) align to the frame that opened them, with ELSE inside a
//     single-line CASE right-aligned to THEN.
//  4. |> returns to the pipe query's start column, and ORDER BY inside
//     OVER (...) right-aligns BY with PARTITION BY.
//  5. Any other word, or an empty line after Enter, goes to the innermost
//     frame's operand column (one Indentation deeper inside (, [, CASE, WITH,
//     or a procedural block, and column 0 after a top-level semicolon).
//
// LineLayout returns ok == false when offsets are invalid, when
// lineStart-stmtStart exceeds MaxLineLayoutBytes, when no prior code appears
// before lineStart, when lineStart lies inside a string, comment, or Jinja
// block, when the target line begins with a comment or Jinja directive, or on
// unmodeled constructs such as MERGE or MATCH_RECOGNIZE.
func LineLayout(src string, stmtStart, lineStart int, opts *PrintOptions) (Layout, bool) {
	if stmtStart < 0 || lineStart < stmtStart || lineStart > len(src) {
		return Layout{}, false
	}
	if lineStart-stmtStart > MaxLineLayoutBytes {
		return Layout{}, false
	}

	if opts == nil {
		opts = defaultLineLayoutOpts
	}

	indent := opts.Indentation
	if indent > MaxIndentation {
		return Layout{}, false
	}
	if indent <= 0 {
		indent = 2
	}

	var stackBuf [32]layoutFrame
	initCol := initialColumnAt(src, stmtStart)
	ls := layoutScanner{
		opts:          opts,
		indent:        indent,
		stack:         stackBuf[:0],
		col:           initCol,
		lineFirstCol:  initCol,
		lineAnchorCol: initCol,
	}

	if !ls.scanPrefix(src[stmtStart:lineStart]) {
		return Layout{}, false
	}

	return ls.resolveTarget(src[lineStart:])
}

func initialColumnAt(src string, offset int) int {
	i := offset
	for i > 0 {
		b := src[i-1]
		if b == '\n' || b == '\r' {
			break
		}
		i--
	}

	return runeLen(src[i:offset])
}

func runeLen(s string) int {
	n := 0
	for i := range len(s) {
		if s[i]&0xC0 != 0x80 {
			n++
		}
	}

	return n
}

type layoutScanner struct {
	opts   *PrintOptions
	indent int
	stack  []layoutFrame

	col                int
	lineHasCode        bool
	lineFirstCol       int
	lineAnchorCol      int
	prevLineFirstCol   int
	prevLineEndedArrow bool

	sawAnyCode          bool
	afterSemicolon      bool
	prevWasDot          bool
	prevWasAs           bool
	prevKW              layoutKW
	skipNextBlockOpener bool
	jinjaBlockDepth     int
	inJinjaSetTag       bool
	jinjaSetSawEq       bool
	unmodeledStmt       bool
	inRoutineSig        bool
	angleDepth          int
	pendingTypeAngle    bool
	lastTok             syntax.Token
	hasLastTok          bool
}

func (s *layoutScanner) scanPrefix(prefix string) bool {
	cur := syntax.NewCursor(prefix)
	for {
		tok, ok := cur.Next()
		if !ok {
			break
		}
		s.lastTok = tok
		s.hasLastTok = true
		s.handleToken(prefix, tok)
	}

	if !s.sawAnyCode || cur.Mode() != syntax.ModeSQL {
		return false
	}
	if s.hasLastTok && s.lastTok.Unclosed {
		return false
	}

	return s.jinjaBlockDepth == 0 && s.angleDepth == 0
}

func (s *layoutScanner) handleToken(src string, tok syntax.Token) {
	if tok.Kind == syntax.TokenNewline {
		s.onNewline()

		return
	}

	tokCol := s.col
	text := tok.Text(src)
	s.advanceCol(text)

	if tok.Kind == syntax.TokenWhitespace {
		return
	}
	if tok.Mode != syntax.ModeSQL {
		s.handleJinjaToken(tok, text)

		return
	}
	if s.jinjaBlockDepth > 0 {
		return
	}
	if tok.Kind == syntax.TokenComment {
		s.onSQLComment(tokCol)

		return
	}

	s.onSQLCodeToken(tok.Kind, text, tokCol)
}

func (s *layoutScanner) onSQLComment(tokCol int) {
	if !s.lineHasCode && tokCol == 0 {
		if q := s.activeQueryFrame(); q != nil && q.riverEnd > 0 {
			q.riverBroken = true
		}
	}
}

func (s *layoutScanner) onSQLCodeToken(kind syntax.TokenKind, text string, tokCol int) {
	s.sawAnyCode = true
	s.prevLineEndedArrow = false
	if !s.lineHasCode {
		s.lineHasCode = true
		s.lineFirstCol = tokCol
		s.lineAnchorCol = tokCol
	}

	switch kind {
	case syntax.TokenPunct:
		s.handlePunct(text, tokCol)
	case syntax.TokenOperator:
		s.handleOperator(text, tokCol)
	case syntax.TokenIdent:
		s.handleIdent(text, tokCol)
	default:
		s.markExprToken(tokCol)
		s.prevWasDot = false
		s.prevWasAs = false
		s.prevKW = kwOther
		s.skipNextBlockOpener = false
		s.pendingTypeAngle = false
	}
}

func (s *layoutScanner) onNewline() {
	s.prevLineFirstCol = s.lineFirstCol
	s.prevLineEndedArrow = s.prevKW == kwArrow

	s.col = 0
	s.lineHasCode = false
	s.lineFirstCol = 0
	s.lineAnchorCol = 0

	if s.jinjaBlockDepth == 0 {
		if top := s.topFrame(); top != nil && top.kind == frameCase {
			if top.caseInWhenLHS && top.caseSawWhen {
				top.caseMultiline = true
			}
		}
	}
}

func (s *layoutScanner) advanceCol(text string) {
	lastNL := strings.LastIndexAny(text, "\n\r")
	if lastNL < 0 {
		s.col += runeLen(text)

		return
	}

	s.col = runeLen(text[lastNL+1:])
}

func (s *layoutScanner) handleJinjaToken(tok syntax.Token, text string) {
	if tok.Kind == syntax.TokenJinjaComment || tok.Kind == syntax.TokenJinjaRawBody {
		return
	}
	if tok.Kind == syntax.TokenJinjaExprOpen {
		s.onJinjaExprOpen(text)

		return
	}

	switch tok.Kind {
	case syntax.TokenJinjaBlockOpen:
		s.inJinjaSetTag = false
		s.jinjaSetSawEq = false
	case syntax.TokenJinjaBlockClose:
		if s.inJinjaSetTag && !s.jinjaSetSawEq {
			s.jinjaBlockDepth++
		}
		s.inJinjaSetTag = false
		s.jinjaSetSawEq = false
	case syntax.TokenJinjaOperator, syntax.TokenJinjaPunct:
		if s.inJinjaSetTag && text == "=" {
			s.jinjaSetSawEq = true
		}
	case syntax.TokenJinjaTagKeyword:
		s.handleJinjaTagKeyword(text)
	default:
	}
}

func (s *layoutScanner) onJinjaExprOpen(text string) {
	if s.jinjaBlockDepth != 0 {
		return
	}

	s.sawAnyCode = true
	s.prevLineEndedArrow = false
	tokCol := s.col - runeLen(text)
	if !s.lineHasCode {
		s.lineHasCode = true
		s.lineFirstCol = tokCol
		s.lineAnchorCol = s.lineFirstCol
	}
	s.markExprToken(tokCol)
	s.prevWasDot = false
	s.prevWasAs = false
	s.prevKW = kwOther
}

func (s *layoutScanner) handleJinjaTagKeyword(text string) {
	switch text {
	case "set":
		s.inJinjaSetTag = true
		s.jinjaSetSawEq = false
	case "if", "for", "macro", "call", "filter", "block", "with", "autoescape", "trans":
		s.jinjaBlockDepth++
	case "endset", "endif", "endfor", "endmacro", "endcall", "endfilter", "endblock", "endwith", "endautoescape", "endtrans":
		if s.jinjaBlockDepth > 0 {
			s.jinjaBlockDepth--
		}
	}
}

func (s *layoutScanner) handlePunct(text string, tokCol int) {
	ch := text[0]
	s.pendingTypeAngle = false

	switch ch {
	case '(':
		s.markExprToken(tokCol)
		s.pushOpenParen(tokCol)
		s.setSimplePunctState(kwOpenParen)
	case ')':
		s.popMatchingParen()
		s.setSimplePunctState(kwCloseParen)
	case '[':
		s.markExprToken(tokCol)
		s.pushOpenBracket(tokCol)
		s.setSimplePunctState(kwOpenBracket)
	case ']':
		s.popToKind(frameBracket)
		s.setSimplePunctState(kwCloseBracket)
	case ',':
		s.onComma()
		s.setSimplePunctState(kwOther)
	case ';':
		s.onSemicolon()
	case '.':
		s.prevWasDot = true
		s.prevWasAs = false
		s.prevKW = kwDot
	case ':':
		s.setSimplePunctState(kwColon)
	default:
		s.markExprToken(tokCol)
		s.setSimplePunctState(kwOther)
	}

	s.skipNextBlockOpener = false
}

func (s *layoutScanner) setSimplePunctState(kw layoutKW) {
	s.prevWasDot = false
	s.prevWasAs = false
	s.prevKW = kw
}

func (s *layoutScanner) pushOpenBracket(tokCol int) {
	anchor := s.lineAnchorCol
	if top := s.topFrame(); top != nil && top.kind == frameParen && top.inOptions {
		anchor = tokCol
	} else if s.prevKW == kwOpenParen {
		anchor = tokCol
	}
	s.pushFrame(layoutFrame{
		kind:       frameBracket,
		startCol:   anchor,
		operandCol: anchor + s.indent,
	})
}

func (s *layoutScanner) handleOperator(text string, tokCol int) {
	s.prevKW = kwOther

	switch text {
	case "|>":
		s.afterSemicolon = false
		s.onPipeOp(tokCol)
		s.prevKW = kwPipe
	case "=>":
		s.prevKW = kwArrow
	case "=":
		s.prevKW = kwEqual
	case "*":
		s.markExprToken(tokCol)
		s.prevKW = kwStar
	case "<":
		if s.pendingTypeAngle {
			s.angleDepth++
		}
	case ">":
		if s.angleDepth > 0 {
			s.angleDepth--
		}
	default:
		s.markExprToken(tokCol)
	}

	s.pendingTypeAngle = false
	s.prevWasDot = false
	s.prevWasAs = false
	s.skipNextBlockOpener = false
}

func (s *layoutScanner) markExprToken(tokCol int) {
	s.afterSemicolon = false
	if top := s.topFrame(); top != nil && top.kind == frameQuery {
		if (top.clause == clauseWhere || top.clause == clauseHaving || top.clause == clauseQualify) && top.clauseFirstExprCol == 0 {
			top.clauseFirstExprCol = tokCol
		}
	}
}

func (s *layoutScanner) pushOpenParen(tokCol int) {
	if s.prevKW == kwWith {
		if top := s.topFrame(); top != nil && top.kind == frameWith {
			s.stack = s.stack[:len(s.stack)-1]
		}
	}

	if s.inRoutineSig || s.isUnmodeledParenOpener() {
		s.pushFrame(layoutFrame{
			kind:       frameUnmodeled,
			startCol:   s.lineAnchorCol,
			operandCol: s.lineAnchorCol + s.indent,
		})

		return
	}

	if s.prevKW == kwOver || (s.prevWasAs && s.inWindowClause()) {
		s.pushFrame(layoutFrame{
			kind:         frameOver,
			startCol:     s.lineAnchorCol,
			operandCol:   s.lineAnchorCol + s.indent,
			overRiverEnd: -1,
		})

		return
	}

	if s.tryPushWithEntry() {
		return
	}

	anchor := s.parenAnchorCol(tokCol)
	afterSetOp := false
	if q := s.activeQueryFrame(); q != nil && q.clause == clauseSetOp {
		afterSetOp = true
		anchor = q.setOpLeftCol
	}

	s.pushFrame(layoutFrame{
		kind:       frameParen,
		startCol:   anchor,
		operandCol: anchor + s.indent,
		inOptions:  s.prevKW == kwOptions,
		afterSetOp: afterSetOp,
	})
}

func (s *layoutScanner) isUnmodeledParenOpener() bool {
	return s.prevKW == kwMatchRecognize || s.prevKW == kwPivot || s.prevKW == kwUnpivot || s.prevKW == kwGraphTable
}

func (s *layoutScanner) tryPushWithEntry() bool {
	if !s.prevWasAs {
		return false
	}
	top := s.topFrame()
	if top == nil || top.kind != frameWith {
		return false
	}

	opCol := s.lineFirstCol
	if s.opts.IndentWithEntries {
		opCol += s.indent
	}
	top.withExpectNextEntry = false
	s.pushFrame(layoutFrame{
		kind:       frameWithEntry,
		startCol:   s.lineFirstCol,
		operandCol: opCol,
	})

	return true
}

func (s *layoutScanner) parenAnchorCol(tokCol int) int {
	if s.prevKW == kwOptions && tokCol > s.lineFirstCol && s.atTopOrBlock() {
		return max(s.lineFirstCol, tokCol-len("OPTIONS "))
	}

	if top := s.topFrame(); top != nil && top.kind == frameParen && top.inOptions {
		if s.prevKW == kwStruct {
			return max(s.lineFirstCol, tokCol-len("STRUCT"))
		}
		if s.prevKW == kwOpenParen {
			return tokCol
		}
	}

	return s.lineAnchorCol
}

func (s *layoutScanner) atTopOrBlock() bool {
	if len(s.stack) == 0 {
		return true
	}

	return s.stack[len(s.stack)-1].kind == frameBlock
}

func (s *layoutScanner) inWindowClause() bool {
	q := s.activeQueryFrame()

	return q != nil && q.clause == clauseWindow
}

func (s *layoutScanner) popMatchingParen() {
	for i, f := range slices.Backward(s.stack) {
		if isParenFrameKind(f.kind) {
			s.stack = s.stack[:i]
			s.onParenPopped(f.kind)

			return
		}
		if f.kind == frameBlock || f.kind == frameBracket {
			return
		}
	}
}

func isParenFrameKind(k layoutFrameKind) bool {
	return k == frameParen || k == frameOver || k == frameWithEntry || k == frameUnmodeled
}

func (s *layoutScanner) onParenPopped(k layoutFrameKind) {
	switch k {
	case frameWithEntry:
		if top := s.topFrame(); top != nil && top.kind == frameWith {
			top.withExpectNextEntry = false
		}
	case frameParen:
		if q := s.activeQueryFrame(); q != nil && q.clause == clauseInsert {
			q.insertSawCols = true
		}
	default:
	}
}

func (s *layoutScanner) popToKind(target layoutFrameKind) {
	for i, f := range slices.Backward(s.stack) {
		if f.kind == target {
			s.stack = s.stack[:i]

			return
		}
		if f.kind == frameBlock || f.kind == frameParen || f.kind == frameWithEntry {
			return
		}
	}
}

func (s *layoutScanner) onComma() {
	if top := s.topFrame(); top != nil && top.kind == frameWith {
		top.withExpectNextEntry = true
	}
}

func (s *layoutScanner) onSemicolon() {
	s.unmodeledStmt = false
	s.inRoutineSig = false
	s.afterSemicolon = true
	s.prevWasDot = false
	s.prevWasAs = false
	s.prevKW = kwSemi
	s.skipNextBlockOpener = false
	s.pendingTypeAngle = false

	for i, f := range slices.Backward(s.stack) {
		if f.kind == frameBlock || (f.kind == frameCase && f.proceduralCase) {
			s.stack = s.stack[:i+1]

			return
		}
	}
	s.stack = s.stack[:0]
}

func (s *layoutScanner) onPipeOp(tokCol int) {
	startCol := tokCol
	for i, f := range slices.Backward(s.stack) {
		if f.kind == frameQuery || f.kind == framePipe || f.kind == frameWith {
			startCol = f.startCol
			s.stack = s.stack[:i]

			continue
		}

		break
	}

	s.pushFrame(layoutFrame{
		kind:       framePipe,
		startCol:   startCol,
		operandCol: startCol + 3,
	})
	s.lineAnchorCol = startCol
}

func (s *layoutScanner) handleIdent(raw string, tokCol int) {
	if s.prevWasDot {
		s.prevWasDot = false
		s.prevWasAs = false
		s.prevKW = kwOther
		s.skipNextBlockOpener = false
		s.pendingTypeAngle = false

		return
	}

	kw := classifyKW(raw)

	if s.prevWasAs && isAliasLikeContext(s.stack) {
		s.prevWasAs = false
		s.prevKW = kw
		s.skipNextBlockOpener = false
		s.pendingTypeAngle = false

		return
	}

	wasAs := s.prevWasAs
	s.prevWasAs = kw == kwAs
	s.pendingTypeAngle = kw == kwStruct || kw == kwArray || kw == kwTable || kw == kwRange

	if s.skipNextBlockOpener {
		s.skipNextBlockOpener = false
		if isBlockEndSuffixKW(kw) {
			s.prevKW = kw

			return
		}
	}

	s.afterSemicolon = false
	s.dispatchKeyword(kw, len(raw), tokCol, wasAs)
	s.prevKW = kw
}

func isBlockEndSuffixKW(kw layoutKW) bool {
	switch kw {
	case kwIf, kwCase, kwLoop, kwWhile, kwFor, kwRepeat:
		return true
	default:
		return false
	}
}

func isAliasLikeContext(stack []layoutFrame) bool {
	if len(stack) == 0 {
		return false
	}
	top := &stack[len(stack)-1]

	return top.kind == frameQuery && (top.clause == clauseSelect || top.clause == clauseFrom)
}

func (s *layoutScanner) dispatchKeyword(kw layoutKW, rawLen, tokCol int, wasAs bool) {
	if s.handlePipeKeyword(kw, rawLen, tokCol) || s.handleOverKeyword(kw, rawLen, tokCol) {
		return
	}
	if s.handleStmtAndRoutineKW(kw, tokCol) {
		return
	}

	switch kw {
	case kwWith:
		if s.canOpenWith() {
			s.openWithFrame(tokCol, s.opts.IndentWithClause)
		}
	case kwCase:
		s.onCase(tokCol)
	case kwWhen, kwThen, kwElse, kwElseif, kwUntil, kwException, kwEnd:
		s.onBranchOrEnd(kw, tokCol)
	case kwIf, kwBegin, kwLoop, kwWhile, kwFor, kwRepeat:
		s.onBlockOpener(kw)
	case kwFrom, kwWhere, kwGroup, kwHaving, kwQualify, kwWindow, kwOrder, kwLimit, kwUnion, kwIntersect, kwExcept, kwSet:
		s.onQueryClause(kw, rawLen, tokCol, wasAs)
	case kwOn:
		s.onJoinOn(tokCol)
	case kwJoin, kwUsing:
		s.onJoinOrUsing(kw)
	case kwBy:
		s.onByKeyword(tokCol)
	case kwAnd, kwOr:
		s.onLogicalOp(rawLen, tokCol)
	default:
		s.markExprToken(tokCol)
	}
}

func (s *layoutScanner) handleStmtAndRoutineKW(kw layoutKW, tokCol int) bool {
	switch kw {
	case kwMerge, kwAlter:
		if s.atBlockStatementStart() {
			s.unmodeledStmt = true
		}
	case kwGraph:
		if s.prevKW == kwProperty || s.atBlockStatementStart() {
			s.unmodeledStmt = true
		}
	case kwProcedure, kwFunction:
		if s.atTopOrBlock() {
			s.inRoutineSig = true
		}
	case kwAs, kwReturns, kwOptions:
		s.inRoutineSig = false
	case kwImmediate:
		if s.prevKW == kwExecute {
			s.unmodeledStmt = true
		}
	case kwTransaction:
		if s.prevKW == kwBegin {
			if top := s.topFrame(); top != nil && top.kind == frameBlock {
				s.stack = s.stack[:len(s.stack)-1]
			}
		}
	case kwSelect:
		s.onSelect(tokCol)
	case kwUpdate, kwDelete, kwInsert, kwValues, kwReturn:
		s.handleDMLKeyword(kw, tokCol)
	default:
		return false
	}

	return true
}

func (s *layoutScanner) handleDMLKeyword(kw layoutKW, tokCol int) {
	switch kw {
	case kwUpdate:
		if s.prevKW != kwFor && s.prevKW != kwDo && s.isStatementOrWithStart() {
			s.openQuery(tokCol, len("UPDATE"), clauseUpdate)
		}
	case kwDelete:
		if s.isStatementOrWithStart() {
			s.openQuery(tokCol, len("DELETE"), clauseDelete)
		}
	case kwInsert:
		if s.isStatementOrWithStart() {
			s.openQuery(s.lineFirstCol, len("INSERT"), clauseInsert)
			if q := s.activeQueryFrame(); q != nil {
				q.operandCol = s.lineFirstCol + s.indent
				s.lineAnchorCol = q.operandCol
			}
		}
	case kwValues:
		if q := s.activeQueryFrame(); q != nil && q.clause == clauseInsert {
			q.clause = clauseValues
			q.operandCol = q.startCol + s.indent
			s.lineAnchorCol = q.operandCol
		}
	case kwReturn:
		if s.prevKW == kwThen {
			if q := s.activeQueryFrame(); q != nil {
				q.clause = clauseReturning
				q.operandCol = tokCol + len("RETURN ")
				s.lineAnchorCol = q.operandCol
			}
		}
	default:
	}
}

func (s *layoutScanner) onJoinOrUsing(kw layoutKW) {
	q := s.activeQueryFrame()
	if q == nil || q.clause != clauseFrom {
		return
	}
	q.hasOn = false
	if kw == kwJoin {
		s.lineAnchorCol = q.operandCol
	}
}

func (s *layoutScanner) onByKeyword(tokCol int) {
	if s.prevKW != kwGroup && s.prevKW != kwOrder {
		return
	}
	if q := s.activeQueryFrame(); q != nil {
		q.operandCol = tokCol + 3
		s.lineAnchorCol = q.operandCol
	}
}

func (s *layoutScanner) openWithFrame(tokCol int, indentClause bool) {
	opCol := tokCol
	if indentClause {
		opCol += s.indent
	}
	s.pushFrame(layoutFrame{
		kind:                frameWith,
		startCol:            tokCol,
		operandCol:          opCol,
		withExpectNextEntry: true,
	})
}

func (s *layoutScanner) handlePipeKeyword(kw layoutKW, rawLen, tokCol int) bool {
	top := s.topFrame()
	if top == nil || top.kind != framePipe {
		return false
	}

	if s.prevKW == kwPipe {
		switch kw {
		case kwCreate, kwExport, kwInsert:
			s.stack = s.stack[:len(s.stack)-1]

			return false
		case kwCall, kwPivot, kwUnpivot, kwMatchRecognize:
			top.operandCol = top.startCol + s.indent
			s.lineAnchorCol = top.startCol
		case kwWhere:
			top.clause = clauseWhere
			top.riverEnd = tokCol + rawLen
			top.operandCol = tokCol + rawLen + 1
			s.lineAnchorCol = top.operandCol
		case kwSelect, kwExtend, kwWindow, kwAggregate, kwSet, kwRename, kwDrop, kwOrder:
			top.operandCol = tokCol + rawLen + 1
			s.lineAnchorCol = top.operandCol
		case kwWith:
			// Pipe WITH always indents its entries by s.indent in visitPipeWith.
			s.openWithFrame(top.startCol, true)
		default:
			top.operandCol = top.startCol + s.indent
			s.lineAnchorCol = top.startCol
		}

		return true
	}

	if kw == kwOn {
		top.hasOn = true
		top.onCol = tokCol
		top.onOperandCol = tokCol + rawLen + 1
		top.operandCol = top.onOperandCol
		s.lineAnchorCol = top.onOperandCol

		return true
	}

	if kw == kwBy && s.prevKW == kwOrder {
		top.operandCol = tokCol + 3
		s.lineAnchorCol = top.operandCol

		return true
	}

	return false
}

func (s *layoutScanner) handleOverKeyword(kw layoutKW, rawLen, tokCol int) bool {
	top := s.topFrame()
	if top == nil || top.kind != frameOver {
		return false
	}

	switch kw {
	case kwPartition, kwOrder, kwRows, kwRange:
		if top.overRiverEnd < 0 {
			top.overRiverEnd = tokCol + rawLen
		}
		top.operandCol = max(top.startCol+s.indent, top.overRiverEnd+1)

		return true
	case kwBy:
		if s.prevKW == kwPartition || s.prevKW == kwOrder {
			top.operandCol = tokCol + 3
			s.lineAnchorCol = top.operandCol

			return true
		}
	default:
	}

	return false
}

func (s *layoutScanner) atBlockStatementStart() bool {
	for i := range s.stack {
		k := s.stack[i].kind
		if k != frameBlock && (k != frameCase || !s.stack[i].proceduralCase) {
			return false
		}
	}

	return isBlockDelimiterKW(s.prevKW)
}

func isBlockDelimiterKW(kw layoutKW) bool {
	switch kw {
	case kwNone, kwSemi, kwThen, kwElse, kwBegin, kwDo, kwLoop, kwRepeat, kwColon:
		return true
	default:
		return false
	}
}

func (s *layoutScanner) isStatementStart() bool {
	if len(s.stack) == 0 {
		return true
	}
	top := s.stack[len(s.stack)-1]

	return top.kind == frameBlock || top.kind == frameParen || top.kind == frameWithEntry ||
		(top.kind == frameCase && top.proceduralCase)
}

func (s *layoutScanner) isStatementOrWithStart() bool {
	if s.isStatementStart() {
		return true
	}

	return len(s.stack) > 0 && s.stack[len(s.stack)-1].kind == frameWith
}

func (s *layoutScanner) canOpenWith() bool {
	if s.prevKW == kwPipe {
		return true
	}
	if !s.isStatementStart() {
		return false
	}

	return isBlockDelimiterKW(s.prevKW) || s.prevKW == kwOpenParen || s.prevKW == kwAs
}

func (s *layoutScanner) canOpenFromQuery() bool {
	if s.prevKW == kwPipe {
		return true
	}
	if top := s.topFrame(); top != nil && top.kind == frameWith {
		return true
	}
	if !s.isStatementStart() {
		return false
	}

	return isBlockDelimiterKW(s.prevKW) || s.prevKW == kwOpenParen
}

func (s *layoutScanner) onSelect(tokCol int) {
	if top := s.topFrame(); top != nil && top.kind == frameWith {
		s.stack = s.stack[:len(s.stack)-1]
	}

	if q := s.activeQueryFrame(); q != nil && (q.clause == clauseSetOp || q.clause == clauseInsert) {
		q.startCol = tokCol
		q.riverEnd = tokCol + len("SELECT")
		q.operandCol = q.riverEnd + 1
		q.clause = clauseSelect
		q.clauseFirstExprCol = 0
		q.riverBroken = false
		q.hasOn = false
		s.lineAnchorCol = q.operandCol

		return
	}

	s.openQuery(tokCol, len("SELECT"), clauseSelect)
}

func (s *layoutScanner) openQuery(tokCol, kwLen int, clause queryClause) {
	if top := s.topFrame(); top != nil && top.kind == frameWith {
		s.stack = s.stack[:len(s.stack)-1]
	}
	s.pushFrame(layoutFrame{
		kind:       frameQuery,
		startCol:   tokCol,
		riverEnd:   tokCol + kwLen,
		operandCol: tokCol + kwLen + 1,
		clause:     clause,
	})
	s.lineAnchorCol = tokCol + kwLen + 1
}

func (s *layoutScanner) onCase(tokCol int) {
	s.markExprToken(tokCol)
	proc := s.atBlockStatementStart()
	whenCol := tokCol
	if s.opts.IndentCaseWhen {
		whenCol += s.indent
	}

	s.pushFrame(layoutFrame{
		kind:           frameCase,
		startCol:       tokCol,
		operandCol:     whenCol,
		proceduralCase: proc,
		caseWhenCol:    whenCol,
		caseThenCol:    -1,
	})
}

func (s *layoutScanner) onBranchOrEnd(kw layoutKW, tokCol int) {
	if kw == kwEnd {
		s.popBlockOrCaseOnEnd()

		return
	}

	top := s.topFrame()
	if top == nil {
		return
	}
	if top.kind == frameCase {
		s.onCaseBranch(top, kw, tokCol)

		return
	}
	if top.kind == frameBlock {
		s.onBlockBranch(top, kw)
	}
}

func (s *layoutScanner) onCaseBranch(top *layoutFrame, kw layoutKW, tokCol int) {
	switch kw {
	case kwWhen:
		top.caseSawWhen = true
		top.caseInWhenLHS = true
		top.operandCol = top.caseWhenCol + s.indent
	case kwThen:
		top.caseInWhenLHS = false
		top.caseThenCol = tokCol
		top.operandCol = top.caseWhenCol + s.indent
	case kwElse:
		top.caseInWhenLHS = false
		top.operandCol = top.caseWhenCol + s.indent
	default:
	}
}

func (s *layoutScanner) onBlockBranch(top *layoutFrame, kw layoutKW) {
	switch kw {
	case kwThen, kwElse:
		top.blockWaitCond = false
		top.operandCol = top.startCol + s.indent
	case kwElseif:
		top.blockWaitCond = true
		top.operandCol = top.startCol + s.indent
	case kwUntil, kwException:
		top.operandCol = top.startCol + s.indent
	default:
	}
}

func (s *layoutScanner) popBlockOrCaseOnEnd() {
	for i, f := range slices.Backward(s.stack) {
		if f.kind == frameCase || f.kind == frameBlock {
			wasBlock := f.kind == frameBlock || f.proceduralCase
			s.stack = s.stack[:i]
			s.skipNextBlockOpener = wasBlock

			return
		}
		if f.kind == frameParen || f.kind == frameWithEntry {
			return
		}
	}
}

func (s *layoutScanner) onBlockOpener(kw layoutKW) {
	if kw == kwBegin {
		s.inRoutineSig = false
		if !s.atBlockStatementStart() && s.prevKW != kwCloseParen {
			return
		}
	} else if !s.atBlockStatementStart() {
		return
	}

	startCol := s.lineFirstCol
	s.pushFrame(layoutFrame{
		kind:          frameBlock,
		startCol:      startCol,
		operandCol:    startCol + s.indent,
		blockWaitCond: kw == kwIf || kw == kwWhile,
	})
}

func (s *layoutScanner) onQueryClause(kw layoutKW, rawLen, tokCol int, wasAs bool) {
	if kw == kwFrom && s.prevKW == kwDistinct {
		return
	}
	if kw == kwExcept && s.prevKW == kwStar {
		return
	}
	if kw == kwSet && s.isStatementStart() {
		return
	}
	if kw == kwFrom && s.activeQueryFrame() == nil && !wasAs && s.canOpenFromQuery() {
		s.openQuery(tokCol, len("FROM"), clauseFrom)

		return
	}

	q := s.activeQueryFrame()
	if q == nil {
		return
	}

	clause := clauseForKW(kw)
	if clause == clauseNone {
		return
	}

	q.clause = clause
	q.clauseFirstExprCol = 0
	q.hasOn = false

	if tokCol == s.lineFirstCol && tokCol < q.riverEnd {
		q.riverBroken = false
		q.operandCol = tokCol + rawLen + 1
		if q.riverEnd < tokCol+rawLen {
			q.riverEnd = tokCol + rawLen
		}
		if clause == clauseSetOp {
			q.setOpLeftCol = min(q.startCol, tokCol)
		}
	} else {
		q.operandCol = q.riverEnd + 1
	}
	s.lineAnchorCol = q.operandCol
}

func (s *layoutScanner) onJoinOn(tokCol int) {
	q := s.activeQueryFrame()
	if q == nil || q.clause != clauseFrom {
		return
	}
	q.hasOn = true
	q.onCol = tokCol
	q.onOperandCol = tokCol + 3
	s.lineAnchorCol = q.onOperandCol
}

func (s *layoutScanner) onLogicalOp(rawLen, tokCol int) {
	if tokCol != s.lineFirstCol {
		return
	}

	q := s.activeQueryFrame()
	if q == nil {
		return
	}
	if q.hasOn || q.clause == clauseWhere || q.clause == clauseHaving || q.clause == clauseQualify || q.clause == clauseSelect {
		s.lineAnchorCol = tokCol + rawLen + 1
	}
}

func clauseForKW(kw layoutKW) queryClause {
	switch kw {
	case kwFrom:
		return clauseFrom
	case kwWhere:
		return clauseWhere
	case kwGroup:
		return clauseGroupBy
	case kwHaving:
		return clauseHaving
	case kwQualify:
		return clauseQualify
	case kwWindow:
		return clauseWindow
	case kwOrder:
		return clauseOrderBy
	case kwLimit:
		return clauseLimit
	case kwUnion, kwIntersect, kwExcept:
		return clauseSetOp
	case kwSet:
		return clauseSet
	default:
		return clauseNone
	}
}

func (s *layoutScanner) activeQueryFrame() *layoutFrame {
	if len(s.stack) == 0 {
		return nil
	}
	top := &s.stack[len(s.stack)-1]
	if top.kind == frameQuery {
		return top
	}

	return nil
}

func (s *layoutScanner) topFrame() *layoutFrame {
	if len(s.stack) == 0 {
		return nil
	}

	return &s.stack[len(s.stack)-1]
}

func (s *layoutScanner) pushFrame(f layoutFrame) {
	s.stack = append(s.stack, f)
}

func (s *layoutScanner) resolveTarget(tail string) (Layout, bool) {
	if s.unmodeledStmt || s.hasUnmodeledFrame() {
		return Layout{}, false
	}

	kw1, kw2, len1, k1, ok := scanTargetHead(tail)
	if !ok {
		return Layout{}, false
	}

	col, ok := s.applyTargetRule(kw1, kw2, len1, k1)
	if !ok {
		return Layout{}, false
	}

	return Layout{
		Column: col,
		Stops:  s.buildStops(col),
	}, true
}

func scanTargetHead(tail string) (kw1, kw2 layoutKW, len1 int, k1 syntax.TokenKind, ok bool) {
	cur := syntax.NewCursor(tail)
	tokCount := 0
	for {
		tok, hasNext := cur.Next()
		if !hasNext || tok.Kind == syntax.TokenNewline {
			return kw1, kw2, len1, k1, true
		}
		if tok.Kind == syntax.TokenWhitespace {
			continue
		}
		if tokCount == 0 {
			if tok.Kind == syntax.TokenComment || tok.Kind == syntax.TokenJinjaComment {
				return 0, 0, 0, 0, false
			}
			if tok.Mode != syntax.ModeSQL && tok.Kind != syntax.TokenJinjaExprOpen {
				return 0, 0, 0, 0, false
			}
			k1 = tok.Kind
			len1 = tok.Len()
			kw1 = classifyTokenKW(tail, tok)
			tokCount = 1

			continue
		}
		if tok.Kind == syntax.TokenIdent {
			kw2 = classifyKW(tok.Text(tail))
		}

		return kw1, kw2, len1, k1, true
	}
}

func classifyTokenKW(src string, tok syntax.Token) layoutKW {
	switch tok.Kind {
	case syntax.TokenIdent:
		return classifyKW(tok.Text(src))
	case syntax.TokenOperator:
		if tok.Text(src) == "|>" {
			return kwPipe
		}
	case syntax.TokenPunct:
		switch tok.Text(src) {
		case "(":
			return kwOpenParen
		case ")":
			return kwCloseParen
		case "[":
			return kwOpenBracket
		case "]":
			return kwCloseBracket
		}
	default:
	}

	return kwNone
}

func (s *layoutScanner) hasUnmodeledFrame() bool {
	for i := range s.stack {
		if s.stack[i].kind == frameUnmodeled {
			return true
		}
	}

	return false
}

func (s *layoutScanner) applyTargetRule(kw1, kw2 layoutKW, len1 int, k1 syntax.TokenKind) (int, bool) {
	if col, handled, ok := s.applySpecialRule(kw1, kw2, len1); handled {
		return col, ok
	}

	if col, handled := s.applyClosingOrBranchRule(kw1, k1); handled {
		return col, true
	}

	if k1 == syntax.TokenIdent && clauseForKW(kw1) != clauseNone {
		if q := s.activeQueryForClause(kw1); q != nil {
			if q.riverBroken {
				return 0, false
			}

			return max(0, q.riverEnd-len1), true
		}
	}

	if k1 == syntax.TokenIdent && (kw1 == kwAnd || kw1 == kwOr) {
		if col, handled := s.applyLogicalRule(kw1, len1); handled {
			return col, true
		}
	}

	return s.applyDefaultOperandRule(kw1, k1)
}

func (s *layoutScanner) applySpecialRule(kw1, kw2 layoutKW, len1 int) (col int, handled, ok bool) {
	top := s.topFrame()

	if kw1 == kwPipe {
		if c, found := s.pipeTargetCol(); found {
			return c, true, true
		}
	}
	if top != nil && top.kind == frameOver && top.overRiverEnd > 0 {
		if (kw1 == kwOrder && kw2 == kwBy) || kw1 == kwRows || kw1 == kwRange {
			return max(top.startCol+s.indent, top.overRiverEnd-len1), true, true
		}
	}
	if kw1 == kwValues && top != nil && top.kind == frameQuery && top.clause == clauseInsert {
		return top.startCol, true, true
	}
	if kw1 == kwThen && kw2 == kwReturn {
		if q := s.activeQueryFrame(); q != nil {
			return q.startCol, true, true
		}
	}
	if kw1 == kwElse && top != nil && top.kind == frameCase && !top.caseSawWhen {
		return 0, true, false
	}

	return 0, false, false
}

func (s *layoutScanner) pipeTargetCol() (int, bool) {
	for _, f := range slices.Backward(s.stack) {
		if f.kind == framePipe || f.kind == frameQuery || f.kind == frameWith {
			return f.startCol, true
		}
		if f.kind == frameParen || f.kind == frameWithEntry || f.kind == frameBlock {
			break
		}
	}

	return 0, false
}

func (s *layoutScanner) applyClosingOrBranchRule(kw1 layoutKW, k1 syntax.TokenKind) (int, bool) {
	if kw1 == kwCloseParen || kw1 == kwCloseBracket {
		return s.matchClosingCol(kw1 == kwCloseBracket)
	}
	if k1 != syntax.TokenIdent {
		return 0, false
	}
	if kw1 == kwEnd {
		return s.matchEndCol()
	}

	return s.matchBranchKWCol(kw1)
}

func (s *layoutScanner) matchClosingCol(isBracket bool) (int, bool) {
	for _, f := range slices.Backward(s.stack) {
		if isBracket {
			if f.kind == frameBracket {
				return f.startCol, true
			}
		} else if f.kind == frameParen || f.kind == frameOver || f.kind == frameWithEntry {
			return f.startCol, true
		}
		if f.kind == frameBlock {
			break
		}
	}

	return 0, false
}

func (s *layoutScanner) matchEndCol() (int, bool) {
	for _, f := range slices.Backward(s.stack) {
		if f.kind == frameCase || f.kind == frameBlock {
			return f.startCol, true
		}
		if f.kind == frameParen || f.kind == frameWithEntry {
			break
		}
	}

	return 0, false
}

func (s *layoutScanner) matchBranchKWCol(kw1 layoutKW) (int, bool) {
	top := s.topFrame()
	if top == nil {
		return 0, false
	}

	switch kw1 {
	case kwWhen:
		if top.kind == frameCase {
			return top.caseWhenCol, true
		}
	case kwThen:
		if top.kind == frameCase {
			return top.caseWhenCol, true
		}
		if top.kind == frameBlock {
			return top.startCol, true
		}
	case kwElse:
		if top.kind == frameCase {
			if !top.proceduralCase && !top.caseMultiline && top.caseThenCol >= 0 {
				return top.caseThenCol, true
			}

			return top.caseWhenCol, true
		}
		if top.kind == frameBlock {
			return top.startCol, true
		}
	case kwElseif, kwUntil, kwException:
		if top.kind == frameBlock {
			return top.startCol, true
		}
	default:
	}

	return 0, false
}

func (s *layoutScanner) activeQueryForClause(kw layoutKW) *layoutFrame {
	if top := s.topFrame(); top != nil && top.kind == frameQuery {
		if kw == kwSet && top.clause != clauseUpdate {
			return nil
		}

		return top
	}

	return nil
}

func (s *layoutScanner) applyLogicalRule(kw layoutKW, kwLen int) (int, bool) {
	q := s.activeQueryFrame()
	if q == nil {
		if top := s.topFrame(); top != nil && top.kind == framePipe {
			q = top
		}
	}
	if q == nil {
		return 0, false
	}

	if q.hasOn {
		if s.opts.AlignLogicalWithClauses {
			return q.onCol, true
		}

		return q.onOperandCol, true
	}

	if q.clause != clauseWhere && q.clause != clauseHaving && q.clause != clauseQualify {
		return 0, false
	}

	if !s.opts.AlignLogicalWithClauses {
		return q.riverEnd + 1, true
	}

	if kw == kwAnd && q.clauseFirstExprCol > q.riverEnd+1 {
		return max(0, q.clauseFirstExprCol-len("AND")-1), true
	}

	return max(0, q.riverEnd-kwLen), true
}

func (s *layoutScanner) applyDefaultOperandRule(kw1 layoutKW, k1 syntax.TokenKind) (int, bool) {
	if len(s.stack) == 0 {
		if s.afterSemicolon {
			return 0, true
		}

		return 0, false
	}

	top := &s.stack[len(s.stack)-1]
	if top.kind == frameParen && top.afterSetOp {
		return 0, false
	}
	if col, handled, ok := applyWithDefaultRule(top, kw1, k1, s.indent); handled {
		return col, ok
	}
	if col, handled, ok := applyQuerySpecialDefaultRule(top, kw1, k1); handled {
		return col, ok
	}
	if s.prevLineEndedArrow && kw1 != kwCloseParen {
		return s.prevLineFirstCol + s.indent, true
	}

	return top.operandCol, true
}

func applyWithDefaultRule(top *layoutFrame, kw1 layoutKW, k1 syntax.TokenKind, indent int) (col int, handled, ok bool) {
	if top.kind == frameWithEntry && kw1 == kwWith {
		return top.startCol + indent, true, true
	}
	if top.kind != frameWith || top.withExpectNextEntry {
		return 0, false, false
	}
	if k1 == 0 || (k1 == syntax.TokenIdent && (kw1 == kwSelect || kw1 == kwFrom || kw1 == kwInsert || kw1 == kwUpdate || kw1 == kwDelete)) {
		return top.startCol, true, true
	}

	return 0, false, false
}

func applyQuerySpecialDefaultRule(top *layoutFrame, kw1 layoutKW, k1 syntax.TokenKind) (col int, handled, ok bool) {
	if top.kind != frameQuery {
		return 0, false, false
	}
	if top.hasOn && k1 == syntax.TokenOperator {
		return top.onOperandCol, true, true
	}
	if top.clause == clauseInsert {
		return applyInsertDefaultRule(top, kw1, k1)
	}
	if top.clause == clauseSetOp {
		return applySetOpDefaultRule(top, kw1, k1)
	}

	return 0, false, false
}

func applyInsertDefaultRule(top *layoutFrame, kw1 layoutKW, k1 syntax.TokenKind) (col int, handled, ok bool) {
	if kw1 == kwSelect || kw1 == kwWith {
		return top.startCol, true, true
	}
	if kw1 == kwOpenParen {
		return top.operandCol, true, true
	}
	if k1 == 0 {
		if top.insertSawCols {
			return top.startCol, true, true
		}

		return 0, true, false
	}

	return 0, false, false
}

func applySetOpDefaultRule(top *layoutFrame, kw1 layoutKW, k1 syntax.TokenKind) (col int, handled, ok bool) {
	if kw1 == kwOpenParen {
		return top.setOpLeftCol, true, true
	}
	if k1 == 0 {
		if top.setOpLeftCol != top.startCol {
			return 0, true, false
		}

		return top.startCol, true, true
	}
	if kw1 == kwSelect || kw1 == kwFrom || kw1 == kwWith {
		return top.startCol, true, true
	}

	return 0, false, false
}

func (s *layoutScanner) buildStops(col int) []int {
	var buf [64]int
	stops := buf[:0]
	stops = append(stops, 0, col)

	for i := range s.stack {
		f := &s.stack[i]
		stops = appendNonNeg(stops, f.startCol)
		stops = appendNonNeg(stops, f.operandCol)
		if f.kind == frameQuery {
			stops = appendNonNeg(stops, f.riverEnd-len("SELECT"))
			if f.hasOn {
				stops = appendNonNeg(stops, f.onCol)
				stops = appendNonNeg(stops, f.onOperandCol)
			}
		}
		if f.kind == frameCase {
			stops = appendNonNeg(stops, f.caseWhenCol)
			stops = appendNonNeg(stops, f.caseThenCol)
		}
	}

	slices.Sort(stops)
	out := make([]int, 0, len(stops))
	for _, v := range stops {
		if len(out) == 0 || out[len(out)-1] != v {
			out = append(out, v)
		}
	}

	return out
}

func appendNonNeg(dst []int, v int) []int {
	if v >= 0 {
		return append(dst, v)
	}

	return dst
}

type layoutKWEntry struct {
	name string
	kw   layoutKW
}

var layoutKWTable = [...]layoutKWEntry{
	{"AS", kwAs},
	{"ON", kwOn},
	{"BY", kwBy},
	{"OR", kwOr},
	{"IF", kwIf},
	{"DO", kwDo},
	{"AND", kwAnd},
	{"SET", kwSet},
	{"END", kwEnd},
	{"FOR", kwFor},
	{"FROM", kwFrom},
	{"WITH", kwWith},
	{"JOIN", kwJoin},
	{"CASE", kwCase},
	{"WHEN", kwWhen},
	{"THEN", kwThen},
	{"ELSE", kwElse},
	{"LOOP", kwLoop},
	{"OVER", kwOver},
	{"ROWS", kwRows},
	{"CALL", kwCall},
	{"DROP", kwDrop},
	{"WHERE", kwWhere},
	{"GROUP", kwGroup},
	{"ORDER", kwOrder},
	{"LIMIT", kwLimit},
	{"UNION", kwUnion},
	{"USING", kwUsing},
	{"BEGIN", kwBegin},
	{"WHILE", kwWhile},
	{"UNTIL", kwUntil},
	{"RANGE", kwRange},
	{"MERGE", kwMerge},
	{"GRAPH", kwGraph},
	{"PIVOT", kwPivot},
	{"ALTER", kwAlter},
	{"ARRAY", kwArray},
	{"TABLE", kwTable},
	{"SELECT", kwSelect},
	{"HAVING", kwHaving},
	{"WINDOW", kwWindow},
	{"EXCEPT", kwExcept},
	{"ELSEIF", kwElseif},
	{"REPEAT", kwRepeat},
	{"UPDATE", kwUpdate},
	{"DELETE", kwDelete},
	{"INSERT", kwInsert},
	{"CREATE", kwCreate},
	{"EXPORT", kwExport},
	{"EXTEND", kwExtend},
	{"RENAME", kwRename},
	{"STRUCT", kwStruct},
	{"VALUES", kwValues},
	{"RETURN", kwReturn},
	{"QUALIFY", kwQualify},
	{"UNPIVOT", kwUnpivot},
	{"OPTIONS", kwOptions},
	{"EXECUTE", kwExecute},
	{"RETURNS", kwReturns},
	{"DISTINCT", kwDistinct},
	{"PROPERTY", kwProperty},
	{"FUNCTION", kwFunction},
	{"INTERSECT", kwIntersect},
	{"PARTITION", kwPartition},
	{"EXCEPTION", kwException},
	{"RECURSIVE", kwRecursive},
	{"IMMEDIATE", kwImmediate},
	{"AGGREGATE", kwAggregate},
	{"PROCEDURE", kwProcedure},
	{"TRANSACTION", kwTransaction},
	{"GRAPH_TABLE", kwGraphTable},
	{"MATCH_RECOGNIZE", kwMatchRecognize},
}

var kwLenSpan = buildKWLenSpan()

func buildKWLenSpan() [16][2]int {
	var spans [16][2]int
	for i := range spans {
		spans[i] = [2]int{0, 0}
	}
	for i, e := range layoutKWTable {
		n := len(e.name)
		if spans[n][1] == 0 {
			spans[n][0] = i
		}
		spans[n][1] = i + 1
	}

	return spans
}

func classifyKW(s string) layoutKW {
	n := len(s)
	if n >= len(kwLenSpan) {
		return kwOther
	}
	span := kwLenSpan[n]
	for i := span[0]; i < span[1]; i++ {
		if strings.EqualFold(s, layoutKWTable[i].name) {
			return layoutKWTable[i].kw
		}
	}

	return kwOther
}
