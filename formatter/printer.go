package formatter

import (
	"fmt"
	"log"
	"strings"
	"text/tabwriter"

	"github.com/goccy/go-googlesql"
)

type printer struct {
	fmt           *formatterState
	input         string
	inputOriginal string
	placeholders  *templatePlaceholders
	erasedInput   string
	tracker       *locationTracker
	logger        *log.Logger
	errs          *errorQueue
	// subtreeCommentLimit, when positive, is an upper bound on any byte offset
	// flushed by move* inside the current subtree (for example, the line break
	// ending a statement). When the next queued comment starts past it, move*
	// calls inside the subtree cannot flush anything and return immediately.
	subtreeCommentLimit int
	// tree caches what the printer asks about each node (range, kind,
	// parent, children, operands, memoized decisions) for the whole Format.
	tree *treeCache
	// visitDepth bounds AST traversal recursion across nested printers.
	visitDepth int
	// exprCheckDepth bounds complexity-predicate recursion on deep expressions.
	exprCheckDepth int
	// directives holds parsed `-- bqlang:` formatter directives for top-level statements.
	directives *formatDirectives
}

const maxVisitDepth = 2048

type queryParenMode uint8

const (
	queryParenDefault queryParenMode = iota
	queryParenTrimOne
	queryParenStripAll
)

type printerData struct {
	alignBinaryOpBudget  int
	joinCount            int
	queryParens          queryParenMode
	functionParamsSimple bool
	optionsSimple        bool
	pivotForValuesSimple bool
	procedureParams      bool
	rawIdentifiers       bool
	simpleCase           bool
	singleLineCols       bool
	unpivotInItemSimple  bool
}

type nodeVisitorFunc func(*printer, googlesql.ASTNode, printerData) bool

type parenthesizableNode interface {
	googlesql.ASTNode
	Parenthesized() (bool, error)
}

type formatSentinels struct {
	lineBreak            string
	literalLineBreak     string
	trailingComment      string
	unalignedLineComment string
	verticalTab          string
	horizontalTab        string
	formFeed             string
	tabwriterEscape      string
	// indent encodes the leading padding of nested printers' text.
	indent indentCodec
}

// sentinelLead is the first byte of every sentinel.
const sentinelLead = '\x1e'

// newFormatSentinels returns sentinels absent from input. An indentMinRun
// of 0 selects the default run length for indent markers.
func newFormatSentinels(input string, indentMinRun int) *formatSentinels {
	prefix := string(sentinelLead) + "\x1f"
	for strings.Contains(input, prefix) {
		prefix += "0"
	}

	if indentMinRun <= 0 {
		indentMinRun = defaultIndentMinRun(prefix)
	}

	return &formatSentinels{
		lineBreak:            prefix + "1",
		literalLineBreak:     prefix + "2",
		trailingComment:      prefix + "3",
		verticalTab:          prefix + "4",
		horizontalTab:        prefix + "5",
		formFeed:             prefix + "6",
		tabwriterEscape:      prefix + "7",
		unalignedLineComment: prefix + "9",
		indent:               newIndentCodec(prefix, indentMinRun),
	}
}

// escapeControlBytes protects literal bytes that alignCells / text/tabwriter
// interpret as cell delimiters or escape markers (\t, \v, \f, 0xff).
func (s *formatSentinels) escapeControlBytes(text string) string {
	if !containsTabwriterControlByte(text) {
		return text
	}

	text = strings.ReplaceAll(text, "\v", s.verticalTab)
	text = strings.ReplaceAll(text, "\t", s.horizontalTab)
	text = strings.ReplaceAll(text, "\f", s.formFeed)
	text = strings.ReplaceAll(text, "\xff", s.tabwriterEscape)

	return text
}

func containsTabwriterControlByte(s string) bool {
	for i := range len(s) {
		switch s[i] {
		case '\t', '\v', '\f', '\xff':
			return true
		}
	}

	return false
}

func (p *printer) acceptClause(n googlesql.ASTNode, d printerData) {
	p.visit(n, p.fmt.opts.NewlineBeforeClause, d)
}

func (p *printer) accept(n googlesql.ASTNode, d printerData) {
	p.visit(n, false, d)
}

func (p *printer) lnaccept(n googlesql.ASTNode, d printerData) {
	p.visit(n, true, d)
}

func makeVisitor[T googlesql.ASTNode](fn func(*printer, T, printerData)) nodeVisitorFunc {
	return func(p *printer, n googlesql.ASTNode, d printerData) bool {
		if typed, ok := n.(T); ok {
			fn(p, typed, d)

			return true
		}

		return false
	}
}

func (p *printer) enterVisit(n googlesql.ASTNode) bool {
	if p.visitDepth >= maxVisitDepth {
		p.addError(&PrinterError{
			Msg:   fmt.Sprintf("AST nesting exceeds maximum depth (%d)", maxVisitDepth),
			Node:  n,
			Input: &p.input,
		})

		return false
	}

	p.visitDepth++

	return true
}

func (p *printer) visit(n googlesql.ASTNode, newline bool, d printerData) {
	if !nodeDefined(n) {
		return
	}

	if !p.enterVisit(n) {
		return
	}
	defer func() { p.visitDepth-- }()

	if newline {
		p.println("")
	}

	if getNodeRegistry().dispatch(p, n, d) {
		return
	}

	p.addError(&PrinterError{
		Msg:   fmt.Sprintf("not implemented for %T", n),
		Node:  n,
		Input: &p.input,
	})
}

func (p *printer) addError(err error) {
	p.errs.append(err)

	if p.logger != nil {
		p.logger.Println("[ERROR]", err)
	}
}

// String returns the printer's text with its indent markers expanded, for
// code that inspects it.
func (p *printer) String() string {
	s := p.encoded()
	if !p.fmt.formattedMarked {
		return s
	}

	return p.fmt.sentinels.indent.expand(s)
}

// encoded returns the printer's text with its indent markers (see
// indent.go), for code that only prints it or aligns it with
// alignEncoded.
func (p *printer) encoded() string {
	p.fmt.FlushLine()

	return strings.Trim(p.fmt.formatted.String(), "\n")
}

// alignEncoded is alignNested on encoded text.
func (p *printer) alignEncoded(s string) string {
	return alignTabwriterIndent(s, tabwriter.AlignRight, p.fmt.sentinels.indent)
}

// leftAlignEncoded is leftAlignNested on encoded text.
func (p *printer) leftAlignEncoded(s string) string {
	return alignTabwriterIndent(s, 0, p.fmt.sentinels.indent)
}

// hasComments reports whether any un-flushed comment could fall within the
// current subtree.
func (p *printer) hasComments() bool {
	comms := p.fmt.comments.comments
	if len(comms) == 0 {
		return false
	}

	return p.subtreeCommentLimit == 0 || comms[0].Start <= p.subtreeCommentLimit
}

func (p *printer) moveBefore(n googlesql.ASTNode) {
	if !p.hasComments() || !nodeDefined(n) {
		return
	}

	start, _ := p.tree.span(n)
	p.fmt.flushCommentsUpTo(start)
}

func (p *printer) movePast(n googlesql.ASTNode) {
	if !p.hasComments() || !nodeDefined(n) {
		return
	}

	_, end := p.tree.span(n)
	if end > 0 {
		p.fmt.flushCommentsUpTo(end - 1)
	}
}

func (p *printer) moveAt(pos int) {
	if !p.hasComments() {
		return
	}

	p.fmt.flushCommentsUpTo(pos)
}

func (p *printer) movePastLine(n googlesql.ASTNode) {
	if !p.hasComments() || !nodeDefined(n) {
		return
	}

	_, e := p.tree.span(n)
	newlinePos := p.tracker.Lines.NextLineBreak(e)
	if newlinePos > 0 && p.fmt.comments.comments[0].Start > newlinePos {
		return
	}

	b := p.tracker.MaybeNextPos(e)

	if b == -1 || newlinePos == -1 {
		parent := p.tree.parent(n)
		if !nodeDefined(parent) ||
			p.tree.kind(parent) == googlesql.ASTNodeKindAstScript ||
			(p.tree.kind(parent) == googlesql.ASTNodeKindAstStatementList && newlinePos > 0) {
			if newlinePos > 0 {
				p.fmt.flushCommentsUpTo(newlinePos)
			} else {
				p.fmt.flushCommentsUpTo(len(p.input))
			}
		}

		return
	}

	if newlinePos < b {
		p.fmt.flushCommentsUpTo(newlinePos)
	}
}

func (p *printer) moveBeforeSuccessorOf(n googlesql.ASTNode) {
	if !p.hasComments() || !nodeDefined(n) {
		return
	}

	_, e := p.tree.span(n)
	maxPos := e
	parent := p.tree.parent(n)

	for nodeDefined(parent) && p.tree.kind(parent) != googlesql.ASTNodeKindAstStatementList {
		_, maxPos = p.tree.span(parent)
		parent = p.tree.parent(parent)
	}

	if p.fmt.comments.comments[0].Start >= maxPos {
		return
	}

	maybeNext := p.tracker.MaybeNextPos(e)
	if maybeNext < 0 {
		return
	}

	if next := min(maybeNext, maxPos); next > 0 {
		p.fmt.flushCommentsUpTo(next - 1)
	}
}

func (p *printer) print(s string) {
	p.fmt.Format(s)
}

func (p *printer) println(s string) {
	p.fmt.FormatLine(s)
}

// printBlankLine emits a forced blank line. FlushLine skips empty buffers, so a
// single space is flushed and stripped later by rowsTrimRight.
func (p *printer) printBlankLine() {
	p.println(" ")
}

func (p *printer) incDepth() {
	p.fmt.depth++
}

func (p *printer) decDepth() {
	p.fmt.depth--
}

// nest returns a child printer sharing comment and error queues with p.
func (p *printer) nest() *printer {
	return p.nestWithOptions(p.fmt.opts)
}

func (p *printer) nestWithOptions(opts *PrintOptions) *printer {
	if opts == nil {
		opts = p.fmt.opts
	}

	floor := 40
	if opts.SoftMaxColumns < floor {
		floor = opts.SoftMaxColumns / 2
	}

	capacity := max(opts.SoftMaxColumns-p.fmt.currentLineLen(), floor)

	return &printer{
		fmt: &formatterState{
			opts:      opts,
			comments:  p.fmt.comments,
			sentinels: p.fmt.sentinels,
			maxLength: capacity,
		},
		input:               p.input,
		placeholders:        p.placeholders,
		erasedInput:         p.erasedInput,
		tracker:             p.tracker,
		logger:              p.logger,
		errs:                p.errs,
		subtreeCommentLimit: p.subtreeCommentLimit,
		tree:                p.tree,
		visitDepth:          p.visitDepth,
	}
}

// unnest returns the printer's text aligned, with each line opening a cell
// for the parent to pad. The text is encoded (see indent.go): print it, or
// expand it before inspecting it.
func (p *printer) unnest() string {
	return p.unnestWithDepth(1)
}

func (p *printer) unnestWithDepth(d int) string {
	aligned := p.alignEncoded(p.encoded())
	aligned = "\v" + aligned
	alignment := strings.Repeat("\v", d)

	return strings.ReplaceAll(aligned, "\n", "\n"+alignment)
}

type commaListItemMode uint8

const (
	commaItemAccept commaListItemMode = iota
	commaItemAcceptNested
	commaItemAcceptNestedString
)

type commaListOpts struct {
	multiline     bool
	itemMode      commaListItemMode
	moveBefore    bool
	flushComments bool
}

func printCommaList[T googlesql.ASTNode](p *printer, items []T, d printerData, opts commaListOpts) {
	var prev googlesql.ASTNode

	for i, item := range items {
		if i > 0 {
			p.print(",")

			if opts.flushComments {
				p.movePastLine(prev)
			}

			if opts.multiline {
				p.println("")
			}
		}

		if opts.moveBefore {
			p.moveBefore(item)
		}

		switch opts.itemMode {
		case commaItemAccept:
			p.accept(item, d)
		case commaItemAcceptNested:
			p.acceptNested(item, d)
		case commaItemAcceptNestedString:
			p.acceptNestedString(item, d)
		}

		if opts.flushComments {
			prev = item
		}
	}
}

func printNestedWithSep[T googlesql.ASTNode](p *printer, items []T, d printerData, sep string) {
	pp := p.nest()

	for i, item := range items {
		if i > 0 {
			pp.print(sep)
		}

		pp.acceptNested(item, d)
	}

	p.print(pp.unnest())
}

func printParenList[T googlesql.ASTNode](
	p *printer,
	parent googlesql.ASTNode,
	items []T,
	simple bool,
	d printerData,
) {
	var end int
	if p.hasComments() {
		_, end = p.tree.span(parent)
	}
	printParenListUntil(p, end, items, simple, d)
}

func printParenListUntil[T googlesql.ASTNode](
	p *printer,
	limit int,
	items []T,
	simple bool,
	d printerData,
) {
	p.print("(")
	printParenBodyUntil(p, limit, items, simple, d)
	p.print(")")
}

func printParenBody[T googlesql.ASTNode](
	p *printer,
	parent googlesql.ASTNode,
	items []T,
	simple bool,
	d printerData,
) {
	var end int
	if p.hasComments() {
		_, end = p.tree.span(parent)
	}
	printParenBodyUntil(p, end, items, simple, d)
}

func printParenBodyUntil[T googlesql.ASTNode](
	p *printer,
	limit int,
	items []T,
	simple bool,
	d printerData,
) {
	if !simple {
		p.println("")
		p.incDepth()
	}

	printCommaList(p, items, d, commaListOpts{multiline: !simple, flushComments: true})
	if limit > 0 {
		p.moveAt(limit - 1)
	}

	if !simple {
		p.println("")
		p.decDepth()
	}
}

func (p *printer) acceptNested(n googlesql.ASTNode, d printerData) {
	p.print(p.toUnnestedString(n, d))
}

func (p *printer) acceptNestedString(n googlesql.ASTNode, d printerData) {
	pp := p.nest()
	pp.accept(n, d)
	p.print(pp.encoded())
}

func (p *printer) toString(n googlesql.ASTNode, d printerData) string {
	pp := p.nest()
	pp.accept(n, d)

	return pp.String()
}

func (d printerData) withRawIdentifiers() printerData {
	d.rawIdentifiers = true

	return d
}

func (p *printer) rawPathString(n googlesql.ASTNode, d printerData) string {
	return p.toString(n, d.withRawIdentifiers())
}

func (p *printer) toTrimmedString(n googlesql.ASTNode, d printerData) string {
	return strings.TrimSpace(p.toString(n, d))
}

func (p *printer) toAlignedString(n googlesql.ASTNode, d printerData) string {
	return strings.TrimSpace(alignNested(p.toString(n, d)))
}

func (p *printer) toLeftAlignedString(n googlesql.ASTNode, d printerData) string {
	return strings.TrimSpace(leftAlignNested(p.toString(n, d)))
}

func (p *printer) toUnnestedString(n googlesql.ASTNode, d printerData) string {
	pp := p.nest()
	pp.accept(n, d)

	return pp.unnest()
}

// unnestLeft is unnest with cells aligned left; its text is encoded too.
func (p *printer) unnestLeft() string {
	return p.unnestLeftWithDepth(1)
}

func (p *printer) unnestLeftWithDepth(d int) string {
	aligned := p.leftAlignEncoded(p.encoded())
	alignment := strings.Repeat("\v", d)

	return "\v" + strings.ReplaceAll(aligned, "\n", "\n"+alignment)
}

func (p *printer) acceptLeftAligned(n googlesql.ASTNode, d printerData) {
	if !nodeDefined(n) {
		return
	}

	pp := p.nest()
	pp.accept(n, d)
	p.print(p.leftAlignEncoded(pp.encoded()))
}

// printIndentedBlock writes pre-aligned encoded text s starting on a fresh
// line, indenting every non-empty line by p's current depth without emitting
// tabwriter cells that could leak into enclosing alignments.
func (p *printer) printIndentedBlock(s string) {
	if s == "" {
		return
	}

	p.fmt.FlushLine()

	if spaces := p.fmt.indentSpaces(); spaces > 0 {
		s = p.fmt.sentinels.indent.indentLines(s, spaces)
	}

	p.fmt.writeToken(s)
}

func (p *printer) printOpenParenIfNeeded(n parenthesizableNode) {
	if p.isParenNeeded(n) {
		p.print("(")

		if _, isQE := n.(googlesql.ASTQueryExpressionNode); isQE {
			p.println("")
			p.incDepth()
		}
	}
}

func (p *printer) printCloseParenIfNeeded(n parenthesizableNode) {
	if p.isParenNeeded(n) {
		if _, isQE := n.(googlesql.ASTQueryExpressionNode); isQE {
			p.println("")
			p.decDepth()
		}

		p.print(")")
	}
}

func (p *printer) printOpenParenIfNeededWithDepth(n parenthesizableNode) {
	if p.isParenNeeded(n) {
		p.print("(")
		p.println("")
		p.incDepth()
	}
}

func (p *printer) printCloseParenIfNeededWithDepth(n parenthesizableNode) {
	if p.isParenNeeded(n) {
		p.println("")
		p.decDepth()
		p.print(")")
	}
}

// endsWithLineComment reports whether the final line of s contains a line
// comment sentinel, meaning a closing delimiter cannot be appended on the same line.
func (p *printer) endsWithLineComment(s string) bool {
	if s == "" {
		return false
	}

	line := s
	if nl := strings.LastIndexByte(s, '\n'); nl >= 0 {
		line = s[nl+1:]
	}

	return strings.Contains(line, p.fmt.sentinels.trailingComment) ||
		strings.Contains(line, p.fmt.sentinels.unalignedLineComment)
}

// isParenNeeded returns whether n prints inside parentheses: it was written
// with them, or its parent binds tighter than an operator in n. The
// printer asks for most nodes twice, when it opens the node and when it
// closes it, so the tree cache keeps the answer.
func (p *printer) isParenNeeded(n parenthesizableNode) bool {
	return p.tree.parenNeeded(n)
}

func computeParenNeeded(tree *treeCache, n parenthesizableNode) bool {
	if !nodeDefined(n) {
		return false
	}

	if tree.isParenthesized(n) {
		return true
	}

	// Only binary, bitwise-shift, and concat expressions can have an operator
	// precedence below their parent; skip the parent lookup for all other nodes.
	switch n.(type) {
	case *googlesql.ASTBinaryExpression,
		*googlesql.ASTBitwiseShiftExpression,
		*googlesql.ASTConcatExpr:
		if eval, ok := hasLowerPrecedence(tree, tree.parent(n), n); ok && eval {
			return true
		}
	}

	return false
}

func (p *printer) printClause(s string) {
	if p.fmt.opts.NewlineBeforeClause {
		p.println("")
	}

	p.print(s)
}

func (p *printer) identifier(s string) string {
	return FormatIdentifier(s, p.fmt.opts)
}

func (p *printer) function(s string) string {
	return FormatFunction(s, p.fmt.opts)
}

func (p *printer) keyword(s string) string {
	return FormatKeyword(s, p.fmt.opts)
}

func (p *printer) rawKeywordIdent(n *googlesql.ASTIdentifier) string {
	p.moveBefore(n)

	return p.keyword(p.rawIdentifier(n))
}

func (p *printer) typename(s string) string {
	return FormatType(s, p.fmt.opts)
}

func (p *printer) identifierWithCase(s string, c PrintCase) string {
	if len(s) == 0 || s[0] == '`' {
		return s
	}

	if c == Unspecified {
		return p.identifier(s)
	}

	return ApplyCase(s, c)
}

func (p *printer) nodeInput(n googlesql.ASTNode) string {
	b, e := p.tree.span(n)

	return p.viewInput(b, e)
}

func (p *printer) nodeErasedInput(n googlesql.ASTNode) string {
	b, e := p.tree.span(n)

	return p.viewErasedInput(b, e)
}

// viewErasedInput safely slices p.erasedInput[begin:end].
func (p *printer) viewErasedInput(begin, end int) string {
	if begin < 0 || begin > end || end > len(p.erasedInput) {
		return ""
	}

	return p.erasedInput[begin:end]
}

// viewInput safely slices p.input[begin:end].
func (p *printer) viewInput(begin, end int) string {
	if begin < 0 || begin > end || end > len(p.input) {
		return ""
	}

	return p.input[begin:end]
}

func alignNested(s string) string {
	return alignTabwriter(s, tabwriter.AlignRight)
}

func leftAlignNested(s string) string {
	return alignTabwriter(s, 0)
}

func isInsideOfMergeStatement(tree *treeCache, n googlesql.ASTNode) bool {
	parent := tree.parent(n)

	return nodeDefined(parent) && tree.kind(parent) == googlesql.ASTNodeKindAstMergeStatement
}

// inLogicalClause reports whether the AND/OR expression n is the condition
// of a WHERE clause (outside a function call), an UPDATE or DELETE
// statement, or an ON clause, possibly as an operand of enclosing AND/OR
// expressions.
func (p *printer) inLogicalClause(n googlesql.ASTNode) bool {
	parent := p.tree.parent(n)
	if !nodeDefined(parent) {
		return false
	}

	switch p.tree.kind(parent) {
	case googlesql.ASTNodeKindAstAndExpr, googlesql.ASTNodeKindAstOrExpr:
		return p.cachedInLogicalClause(parent)
	case googlesql.ASTNodeKindAstWhereClause:
		return p.tree.kind(p.tree.parent(parent)) != googlesql.ASTNodeKindAstFunctionCall
	case googlesql.ASTNodeKindAstDeleteStatement,
		googlesql.ASTNodeKindAstUpdateStatement,
		googlesql.ASTNodeKindAstOnClause:
		return true
	default:
		return false
	}
}

// cachedInLogicalClause is inLogicalClause memoized per node in treeCache, so
// a chain of nested AND/OR expressions walks its ancestors once instead of
// once per level without needing a span lookup.
func (p *printer) cachedInLogicalClause(n googlesql.ASTNode) bool {
	f := p.tree.facts(n)
	if f == nil {
		return p.inLogicalClause(n)
	}

	if f.known&knowLogicalClause != 0 {
		return f.flags&flagLogicalClause != 0
	}

	v := p.inLogicalClause(n)
	if v {
		f.flags |= flagLogicalClause
	}

	f.known |= knowLogicalClause

	return v
}

func hasLowerPrecedence(tree *treeCache, parent, child googlesql.ASTNode) (eval, ok bool) {
	if !nodeDefined(parent) || !nodeDefined(child) {
		return false, false
	}

	p := precedenceNum(tree, parent)
	c := lowestPrecedenceBelow(tree, child)

	eval = p > 0 && c > 0 && p > c
	ok = p < 1000 && c < 1000

	return eval, ok
}

func lowestPrecedenceBelow(tree *treeCache, n googlesql.ASTNode) int {
	switch t := n.(type) {
	case *googlesql.ASTBinaryExpression:
		lhsNode, rhsNode := tree.binaryOperands(t)

		return min(precedenceNum(tree, n), precedenceNum(tree, lhsNode), precedenceNum(tree, rhsNode))
	case *googlesql.ASTBitwiseShiftExpression:
		lhsNode, rhsNode := tree.bitwiseShiftOperands(t)

		return min(precedenceNum(tree, n), precedenceNum(tree, lhsNode), precedenceNum(tree, rhsNode))
	case *googlesql.ASTConcatExpr:
		minPrec := precedenceNum(tree, n)

		for _, op := range selectChildrenOfType[googlesql.ASTExpressionNode](tree, t) {
			minPrec = min(minPrec, precedenceNum(tree, op))
		}

		return minPrec
	default:
		return 1000
	}
}

// precedenceNum returns how tightly n's operator binds, 1000 for a node
// without one. A node is asked as itself, as an operand and as a parent,
// so the tree cache keeps the answer.
func precedenceNum(tree *treeCache, n googlesql.ASTNode) int {
	return tree.precedence(n)
}

func computePrecedence(tree *treeCache, n googlesql.ASTNode) int {
	if !nodeDefined(n) {
		return 1000
	}

	switch tree.kind(n) {
	case googlesql.ASTNodeKindAstDotStar:
		return 1
	case googlesql.ASTNodeKindAstOrExpr:
		return 2
	case googlesql.ASTNodeKindAstAndExpr:
		return 3
	case googlesql.ASTNodeKindAstUnaryExpression:
		if u, ok := n.(*googlesql.ASTUnaryExpression); ok {
			return precedenceUnaryExpr(u)
		}
	case googlesql.ASTNodeKindAstBinaryExpression:
		if b, ok := n.(*googlesql.ASTBinaryExpression); ok {
			return precedenceBinExpr(tree, b)
		}
	case googlesql.ASTNodeKindAstBitwiseShiftExpression:
		return 9
	case googlesql.ASTNodeKindAstConcatExpr:
		return 11
	case googlesql.ASTNodeKindAstBetweenExpression,
		googlesql.ASTNodeKindAstInExpression,
		googlesql.ASTNodeKindAstLikeExpression,
		googlesql.ASTNodeKindAstQuantifiedComparisonExpression:
		return 5
	default:
		return 1000
	}

	return 1000
}

func precedenceBinExpr(tree *treeCache, n *googlesql.ASTBinaryExpression) int {
	op := tree.binaryOp(n)

	switch op {
	case googlesql.ASTBinaryExpressionEnums_OpNotSet:
		return -1
	case googlesql.ASTBinaryExpressionEnums_OpEq,
		googlesql.ASTBinaryExpressionEnums_OpNe,
		googlesql.ASTBinaryExpressionEnums_OpNe2,
		googlesql.ASTBinaryExpressionEnums_OpGt,
		googlesql.ASTBinaryExpressionEnums_OpGe,
		googlesql.ASTBinaryExpressionEnums_OpLt,
		googlesql.ASTBinaryExpressionEnums_OpLe,
		googlesql.ASTBinaryExpressionEnums_OpLike,
		googlesql.ASTBinaryExpressionEnums_OpDistinct,
		googlesql.ASTBinaryExpressionEnums_OpIs:
		return 5
	case googlesql.ASTBinaryExpressionEnums_OpBitwiseOr:
		return 6
	case googlesql.ASTBinaryExpressionEnums_OpBitwiseXor:
		return 7
	case googlesql.ASTBinaryExpressionEnums_OpBitwiseAnd:
		return 8
	case googlesql.ASTBinaryExpressionEnums_OpPlus, googlesql.ASTBinaryExpressionEnums_OpMinus:
		return 10
	case googlesql.ASTBinaryExpressionEnums_OpConcatOp:
		return 11
	case googlesql.ASTBinaryExpressionEnums_OpMultiply, googlesql.ASTBinaryExpressionEnums_OpDivide:
		return 12
	default:
		return 1000
	}
}

func precedenceUnaryExpr(n *googlesql.ASTUnaryExpression) int {
	op, _ := n.Op()

	switch op {
	case googlesql.ASTUnaryExpressionEnums_OpNotSet:
		return 0
	case googlesql.ASTUnaryExpressionEnums_OpNot:
		return 4
	case googlesql.ASTUnaryExpressionEnums_OpIsUnknown,
		googlesql.ASTUnaryExpressionEnums_OpIsNotUnknown:
		return 5
	case googlesql.ASTUnaryExpressionEnums_OpBitwiseNot,
		googlesql.ASTUnaryExpressionEnums_OpMinus,
		googlesql.ASTUnaryExpressionEnums_OpPlus:
		return 13
	}

	return -1
}
