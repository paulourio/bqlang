package formatter

import (
	"reflect"
	"slices"
	"sync"

	"github.com/goccy/go-googlesql"
)

// treeCache answers the printer's repeated questions about the nodes of one
// parse tree: a node's byte range, kind, parent and children. Each answer
// from go-googlesql is a call into the WASM parser that encodes a request
// and decodes a reply, and Parent and Child make a second call to resolve
// the returned node's type. The printer asked them several times per node;
// with the cache each is asked once, and walk records every parent and
// child list in the one pass the location tracker already makes.
//
// Nodes are keyed by their address in WASM memory. go-googlesql returns a
// new Go wrapper from every call that yields a node and keeps the address
// in an unexported field, so nodeAddress reads that field by reflection,
// finding where it lies once per node type. An address names a node only
// while its tree lives. Every wrapper keeps the one it was reached from
// alive, up to the parser output that owns the tree, so the wrappers the
// cache stores keep that tree alive as long as the cache. Format parses
// once and makes one cache for that tree, shared by its nested printers;
// its entries are bounded by the tree's nodes.
//
// The cache hands back the wrappers it stored, which is safe: go-googlesql
// sets no finalizer on the wrappers it returns for child and parent nodes,
// so dropping or sharing one frees nothing. A nil *treeCache, or a node
// without a readable address, asks the parser every time.
type treeCache struct {
	erasedInput string
	m           map[uint64]*nodeFacts
	// lastNode, lastAddr and lastFacts cache the most recent lookup by wrapper
	// identity so consecutive queries on the same wrapper skip reflection and
	// the map probe. lastNode is set only after nodeAddress succeeds, so its
	// dynamic type is always a comparable pointer.
	lastNode  googlesql.ASTNode
	lastAddr  uint64
	lastFacts *nodeFacts
	// block hands out nodeFacts in batches so the cache does not allocate
	// once per node. Each batch is as large as the cache so far, between
	// minFactBlock and maxFactBlock, so a short query does not pay for a
	// large one.
	block []nodeFacts
	// kids backs every cached child list; each list is a full slice
	// expression of it, so appending to kids never changes a stored list.
	kids []googlesql.ASTNode
	// Lazy side caches for typed child getters that return abstract handles or
	// repeated slices. Allocated on first use so queries without them pay zero.
	binOps      map[uint64][2]googlesql.ASTExpressionNode
	binOpKinds  map[uint64]googlesql.ASTBinaryExpressionEnums_Op
	joinOps     map[uint64][2]googlesql.ASTTableExpressionNode
	selectCols  map[uint64][]*googlesql.ASTSelectColumn
	colParts    map[uint64]selectColumnParts
	funcCalls   map[uint64]funcCallInfo
	funcArgs    map[uint64][]googlesql.ASTExpressionNode
	selectParts map[uint64]selectClauses
}

type selectColumnParts struct {
	expr  googlesql.ASTExpressionNode
	alias *googlesql.ASTAlias
}

type funcCallInfo struct {
	mods     callModifiers
	distinct bool
	chained  bool
}

type selectClauses struct {
	where  *googlesql.ASTWhereClause
	group  *googlesql.ASTGroupBy
	having *googlesql.ASTHaving
	qual   *googlesql.ASTQualify
	window *googlesql.ASTWindowClause
}

// nodeFacts holds what the cache knows about one node; known says which
// fields are set and flags holds cached booleans.
type nodeFacts struct {
	start, end int
	parent     googlesql.ASTNode
	children   []googlesql.ASTNode
	kind       googlesql.ASTNodeKind
	precedence int
	known      factMask
	flags      factFlags
}

type factMask uint16

const (
	knowSpan factMask = 1 << iota
	knowKind
	knowParent
	knowChildren
	knowPrecedence
	knowParen
	knowParenthesized
	knowLogicalClause
	knowSimpleCall2
	knowSimpleCall4
)

type factFlags uint8

const (
	flagParen factFlags = 1 << iota
	flagParenthesized
	flagLogicalClause
	flagSimpleCall2
	flagSimpleCall4
)

const (
	minFactBlock = 16
	maxFactBlock = 256
)

func newTreeCache() *treeCache {
	return &treeCache{m: make(map[uint64]*nodeFacts)}
}

// addressOf returns n's cached WASM address, or (0, false) when uncacheable.
func (c *treeCache) addressOf(n googlesql.ASTNode) (uint64, bool) {
	if c == nil || n == nil {
		return 0, false
	}

	if c.lastFacts != nil && n == c.lastNode {
		return c.lastAddr, true
	}

	addr, ok := nodeAddress(n)
	if !ok || addr == 0 {
		return 0, false
	}

	return addr, true
}

// facts returns n's entry, creating it, or nil when n is not cacheable.
func (c *treeCache) facts(n googlesql.ASTNode) *nodeFacts {
	if c == nil || n == nil {
		return nil
	}

	if c.lastFacts != nil && n == c.lastNode {
		return c.lastFacts
	}

	addr, ok := nodeAddress(n)
	if !ok || addr == 0 {
		return nil
	}

	if f, hit := c.m[addr]; hit {
		c.lastNode = n
		c.lastAddr = addr
		c.lastFacts = f

		return f
	}

	blk := c.block
	if len(blk) == 0 {
		blk = make([]nodeFacts, min(max(len(c.m), minFactBlock), maxFactBlock))
	}

	f := &blk[0]
	c.block = blk[1:]
	c.m[addr] = f
	c.lastNode = n
	c.lastAddr = addr
	c.lastFacts = f

	return f
}

// setParent records parent as child's AST parent when child is cacheable and
// does not already have one recorded.
func (c *treeCache) setParent(child, parent googlesql.ASTNode) {
	if c == nil || !nodeDefined(child) || !nodeDefined(parent) {
		return
	}

	if f := c.facts(child); f != nil && f.known&knowParent == 0 {
		f.parent = parent
		f.known |= knowParent
	}
}

// span returns n's byte range, as nodeByteRange does.
func (c *treeCache) span(n googlesql.ASTNode) (start, end int) {
	f := c.facts(n)
	if f == nil {
		return nodeByteRange(n)
	}

	if f.known&knowSpan == 0 {
		f.start, f.end = nodeByteRange(n)
		f.known |= knowSpan
	}

	return f.start, f.end
}

// kind returns n's node kind, or the unknown kind for an undefined node.
func (c *treeCache) kind(n googlesql.ASTNode) googlesql.ASTNodeKind {
	if k, ok := astNodeKindFromType(n); ok {
		return k
	}

	f := c.facts(n)
	if f == nil {
		return wasmKind(n)
	}

	if f.known&knowKind == 0 {
		f.kind = wasmKind(n)
		f.known |= knowKind
	}

	return f.kind
}

// parent returns n's parent, or nil for the root or an undefined node.
func (c *treeCache) parent(n googlesql.ASTNode) googlesql.ASTNode {
	f := c.facts(n)
	if f == nil {
		return wasmParent(n)
	}

	if f.known&knowParent == 0 {
		f.parent = wasmParent(n)
		f.known |= knowParent
	}

	return f.parent
}

// precedence returns computePrecedence(n), computed once per node.
func (c *treeCache) precedence(n googlesql.ASTNode) int {
	f := c.facts(n)
	if f == nil {
		return computePrecedence(c, n)
	}

	if f.known&knowPrecedence == 0 {
		f.precedence = computePrecedence(c, n)
		f.known |= knowPrecedence
	}

	return f.precedence
}

// isParenthesized returns n.Parenthesized(), cached once per node. When n's
// span is already cached and the erased SQL has no '(' at or immediately before
// n's start, n cannot have been parenthesized in source so the WASM call is
// skipped.
func (c *treeCache) isParenthesized(n parenthesizableNode) bool {
	if !nodeDefined(n) {
		return false
	}

	f := c.facts(n)
	if f == nil {
		paren, _ := n.Parenthesized()

		return paren
	}

	if f.known&knowParenthesized == 0 {
		if _, isExpr := n.(googlesql.ASTExpressionNode); isExpr &&
			f.known&knowSpan != 0 && c.erasedInput != "" && !couldBeParenthesized(c.erasedInput, f.start) {
			f.known |= knowParenthesized

			return false
		}

		if paren, _ := n.Parenthesized(); paren {
			f.flags |= flagParenthesized
		}

		f.known |= knowParenthesized
	}

	return f.flags&flagParenthesized != 0
}

// couldBeParenthesized reports whether an expression starting at byte offset
// start in comment-erased SQL could have been written inside parentheses.
func couldBeParenthesized(erasedInput string, start int) bool {
	if start < 0 || start >= len(erasedInput) {
		return true
	}

	if erasedInput[start] == '(' {
		return true
	}

	for i := start - 1; i >= 0; i-- {
		switch erasedInput[i] {
		case ' ', '\t', '\n', '\r', '\f', '\v', '\b':
			continue
		default:
			return erasedInput[i] == '('
		}
	}

	return false
}

// binaryOp returns n.Op(), cached once per binary expression so precedence and
// printing share one WASM call.
func (c *treeCache) binaryOp(n *googlesql.ASTBinaryExpression) googlesql.ASTBinaryExpressionEnums_Op {
	if !nodeDefined(n) {
		return googlesql.ASTBinaryExpressionEnums_OpNotSet
	}

	addr, ok := c.addressOf(n)
	if ok {
		if op, hit := c.binOpKinds[addr]; hit {
			return op
		}
	}

	op, _ := n.Op()

	if ok {
		if c.binOpKinds == nil {
			c.binOpKinds = make(map[uint64]googlesql.ASTBinaryExpressionEnums_Op)
		}

		c.binOpKinds[addr] = op
	}

	return op
}

// parenNeeded returns computeParenNeeded(n), computed once per node.
func (c *treeCache) parenNeeded(n parenthesizableNode) bool {
	f := c.facts(n)
	if f == nil {
		return computeParenNeeded(c, n)
	}

	if f.known&knowParen == 0 {
		if computeParenNeeded(c, n) {
			f.flags |= flagParen
		}

		f.known |= knowParen
	}

	return f.flags&flagParen != 0
}

// binaryOperands returns n's cached Lhs and Rhs expressions and records n as
// their parent.
func (c *treeCache) binaryOperands(n *googlesql.ASTBinaryExpression) (lhs, rhs googlesql.ASTExpressionNode) {
	if !nodeDefined(n) {
		return nil, nil
	}

	addr, ok := c.addressOf(n)
	if ok {
		if pair, hit := c.binOps[addr]; hit {
			return pair[0], pair[1]
		}
	}

	lhs, _ = n.Lhs()
	rhs, _ = n.Rhs()

	if ok {
		if c.binOps == nil {
			c.binOps = make(map[uint64][2]googlesql.ASTExpressionNode)
		}

		c.binOps[addr] = [2]googlesql.ASTExpressionNode{lhs, rhs}
		c.setParent(lhs, n)
		c.setParent(rhs, n)
	}

	return lhs, rhs
}

// bitwiseShiftOperands returns n's cached Lhs and Rhs expressions and records
// n as their parent.
func (c *treeCache) bitwiseShiftOperands(n *googlesql.ASTBitwiseShiftExpression) (lhs, rhs googlesql.ASTExpressionNode) {
	if !nodeDefined(n) {
		return nil, nil
	}

	addr, ok := c.addressOf(n)
	if ok {
		if pair, hit := c.binOps[addr]; hit {
			return pair[0], pair[1]
		}
	}

	lhs, _ = n.Lhs()
	rhs, _ = n.Rhs()

	if ok {
		if c.binOps == nil {
			c.binOps = make(map[uint64][2]googlesql.ASTExpressionNode)
		}

		c.binOps[addr] = [2]googlesql.ASTExpressionNode{lhs, rhs}
		c.setParent(lhs, n)
		c.setParent(rhs, n)
	}

	return lhs, rhs
}

// joinOperands returns n's cached Lhs and Rhs table expressions and records n
// as their parent.
func (c *treeCache) joinOperands(n *googlesql.ASTJoin) (lhs, rhs googlesql.ASTTableExpressionNode) {
	if !nodeDefined(n) {
		return nil, nil
	}

	addr, ok := c.addressOf(n)
	if ok {
		if pair, hit := c.joinOps[addr]; hit {
			return pair[0], pair[1]
		}
	}

	lhs, _ = n.Lhs()
	rhs, _ = n.Rhs()

	if ok {
		if c.joinOps == nil {
			c.joinOps = make(map[uint64][2]googlesql.ASTTableExpressionNode)
		}

		c.joinOps[addr] = [2]googlesql.ASTTableExpressionNode{lhs, rhs}
		c.setParent(lhs, n)
		c.setParent(rhs, n)
	}

	return lhs, rhs
}

// selectColumns returns the ASTSelectColumn children of n using concrete
// indexed getters (avoiding WasmifyGetTypeName) and caches the slice.
func (c *treeCache) selectColumns(n *googlesql.ASTSelectList) []*googlesql.ASTSelectColumn {
	if !nodeDefined(n) {
		return nil
	}

	addr, ok := c.addressOf(n)
	if ok {
		if cols, hit := c.selectCols[addr]; hit {
			return cols
		}
	}

	cols := c.loadSelectColumns(n)
	if ok {
		if c.selectCols == nil {
			c.selectCols = make(map[uint64][]*googlesql.ASTSelectColumn)
		}

		c.selectCols[addr] = cols
	}

	return cols
}

func (c *treeCache) loadSelectColumns(n *googlesql.ASTSelectList) []*googlesql.ASTSelectColumn {
	if f := c.facts(n); f != nil && f.known&knowChildren != 0 {
		return filterSelectColumns(f.children)
	}

	num, err := n.NumChildren()
	if err != nil || num <= 0 {
		return nil
	}

	cols := make([]*googlesql.ASTSelectColumn, 0, num)

	for i := range num {
		col, cerr := n.Columns(i)
		if cerr != nil || !nodeDefined(col) {
			continue
		}

		cols = append(cols, col)
		c.setParent(col, n)
	}

	return cols
}

func filterSelectColumns(children []googlesql.ASTNode) []*googlesql.ASTSelectColumn {
	cols := make([]*googlesql.ASTSelectColumn, 0, len(children))
	for _, ch := range children {
		if col, isCol := ch.(*googlesql.ASTSelectColumn); isCol && nodeDefined(col) {
			cols = append(cols, col)
		}
	}

	return cols
}

// selectColumnParts returns n's cached Expression and Alias, recording n as
// their parent.
func (c *treeCache) selectColumnParts(n *googlesql.ASTSelectColumn) selectColumnParts {
	if !nodeDefined(n) {
		return selectColumnParts{}
	}

	addr, ok := c.addressOf(n)
	if ok {
		if parts, hit := c.colParts[addr]; hit {
			return parts
		}
	}

	expr, _ := n.Expression()
	alias, _ := n.Alias()
	parts := selectColumnParts{expr: expr, alias: alias}

	if ok {
		if c.colParts == nil {
			c.colParts = make(map[uint64]selectColumnParts)
		}

		c.colParts[addr] = parts
		c.setParent(expr, n)
		c.setParent(alias, n)
	}

	return parts
}

// funcCallInfo returns n's cached modifier flags and clauses. When
// HasModifiers(false) is false, all 11 modifier/distinct/chained getters are
// skipped in one call.
func (c *treeCache) funcCallInfo(n *googlesql.ASTFunctionCall) funcCallInfo {
	if !nodeDefined(n) {
		return funcCallInfo{}
	}

	addr, ok := c.addressOf(n)
	if ok {
		if info, hit := c.funcCalls[addr]; hit {
			return info
		}
	}

	var info funcCallInfo
	if hasMods, _ := n.HasModifiers(false); hasMods {
		info.distinct, _ = n.Distinct()
		info.chained, _ = n.IsChainedCall()
		info.mods = readCallModifiers(n)
	}

	if ok {
		if c.funcCalls == nil {
			c.funcCalls = make(map[uint64]funcCallInfo)
		}

		c.funcCalls[addr] = info
	}

	return info
}

// funcCallArgs returns n's cached argument expressions without fetching child 0
// (the function name ASTPathExpression) or trailing modifier children.
func (c *treeCache) funcCallArgs(n *googlesql.ASTFunctionCall) []googlesql.ASTExpressionNode {
	if !nodeDefined(n) {
		return nil
	}

	addr, ok := c.addressOf(n)
	if ok {
		if args, hit := c.funcArgs[addr]; hit {
			return args
		}
	}

	args := c.loadFuncCallArgs(n)
	if ok {
		if c.funcArgs == nil {
			c.funcArgs = make(map[uint64][]googlesql.ASTExpressionNode)
		}

		c.funcArgs[addr] = args
	}

	return args
}

func (c *treeCache) loadFuncCallArgs(n *googlesql.ASTFunctionCall) []googlesql.ASTExpressionNode {
	if f := c.facts(n); f != nil && f.known&knowChildren != 0 {
		return extractLeadingExprArgs(f.children)
	}

	num, err := n.NumChildren()
	if err != nil || num <= 1 {
		return nil
	}

	args := make([]googlesql.ASTExpressionNode, 0, num-1)

	for i := int32(1); i < num; i++ {
		ch, cerr := n.Child(i)
		if cerr != nil || !nodeDefined(ch) {
			continue
		}

		// ASTFunctionCall's arguments field uses REPEATING_WHILE_IS_EXPRESSION,
		// so the first non-expression child ends the argument list.
		expr, isExpr := ch.(googlesql.ASTExpressionNode)
		if !isExpr {
			break
		}

		args = append(args, expr)
		c.setParent(expr, n)
	}

	return args
}

func extractLeadingExprArgs(children []googlesql.ASTNode) []googlesql.ASTExpressionNode {
	if len(children) <= 1 {
		return nil
	}

	args := make([]googlesql.ASTExpressionNode, 0, len(children)-1)
	for _, ch := range children[1:] {
		expr, isExpr := ch.(googlesql.ASTExpressionNode)
		if !isExpr || !nodeDefined(expr) {
			break
		}

		args = append(args, expr)
	}

	return args
}

// setSelectClauses stores the trailing clauses of n read by visitSelect so
// visitFromClause and visitGroupBy reuse them without re-crossing WASM.
func (c *treeCache) setSelectClauses(n *googlesql.ASTSelect, clauses selectClauses) {
	addr, ok := c.addressOf(n)
	if !ok {
		return
	}

	if c.selectParts == nil {
		c.selectParts = make(map[uint64]selectClauses)
	}

	c.selectParts[addr] = clauses
}

// getSelectClauses returns n's cached trailing clauses, reading them once if
// absent.
func (c *treeCache) getSelectClauses(n *googlesql.ASTSelect) selectClauses {
	addr, ok := c.addressOf(n)
	if ok {
		if clauses, hit := c.selectParts[addr]; hit {
			return clauses
		}
	}

	var clauses selectClauses
	clauses.where, _ = n.WhereClause()
	clauses.group, _ = n.GroupBy()
	clauses.having, _ = n.Having()
	clauses.qual, _ = n.Qualify()
	clauses.window, _ = n.WindowClause()

	if ok {
		c.setSelectClauses(n, clauses)
	}

	return clauses
}

// numChildren returns how many children n has.
func (c *treeCache) numChildren(n googlesql.ASTNode) int {
	f := c.facts(n)
	if f == nil {
		return wasmNumChildren(n)
	}

	return len(c.childrenFor(n, f))
}

// child returns n's idx-th child, or nil when there is none.
func (c *treeCache) child(n googlesql.ASTNode, idx int) googlesql.ASTNode {
	f := c.facts(n)
	if f == nil {
		return wasmChild(n, idx)
	}

	kids := c.childrenFor(n, f)
	if idx < 0 || idx >= len(kids) {
		return nil
	}

	return kids[idx]
}

// children returns n's children in order, an undefined child as nil. The
// first call for a node reads them all and records n as each one's parent.
// The caller must not modify the returned slice.
func (c *treeCache) children(n googlesql.ASTNode) []googlesql.ASTNode {
	f := c.facts(n)
	if f == nil {
		num := wasmNumChildren(n)
		kids := make([]googlesql.ASTNode, num)

		for i := range kids {
			kids[i] = wasmChild(n, i)
		}

		return kids
	}

	return c.childrenFor(n, f)
}

func (c *treeCache) childrenFor(n googlesql.ASTNode, f *nodeFacts) []googlesql.ASTNode {
	if f.known&knowChildren != 0 {
		return f.children
	}

	num := wasmNumChildren(n)
	first := len(c.kids)

	for i := range num {
		c.kids = append(c.kids, wasmChild(n, i))
	}

	kids := c.kids[first:len(c.kids):len(c.kids)]
	f.children = kids
	f.known |= knowChildren

	for _, k := range kids {
		if kf := c.facts(k); kf != nil && kf.known&knowParent == 0 {
			kf.parent = n
			kf.known |= knowParent
		}
	}

	return kids
}

// walk calls cb for n and then for each of its descendants, depth first in
// child order, stopping at the first error. Uses an explicit stack so deeply
// nested ASTs cannot overflow the Go call stack.
func (c *treeCache) walk(n googlesql.ASTNode, cb func(googlesql.ASTNode) error) error {
	if !nodeDefined(n) {
		return nil
	}

	stack := []googlesql.ASTNode{n}

	for len(stack) > 0 {
		cur := stack[len(stack)-1]
		stack = stack[:len(stack)-1]

		if err := cb(cur); err != nil {
			return err
		}

		kids := c.children(cur)
		for _, k := range slices.Backward(kids) {
			if nodeDefined(k) {
				stack = append(stack, k)
			}
		}
	}

	return nil
}

// addressPaths maps a node's reflect.Type to the field index path of its
// address, or to nil when the type has none.
var addressPaths sync.Map

// nodeAddress returns the WASM address of n's node, or false when n's type
// holds no address field, as after a go-googlesql change.
func nodeAddress(n googlesql.ASTNode) (uint64, bool) {
	v := reflect.ValueOf(n)
	if v.Kind() != reflect.Pointer || v.IsNil() {
		return 0, false
	}

	elem := v.Elem()
	if elem.Kind() != reflect.Struct {
		return 0, false
	}

	t := v.Type()
	path, cached := addressPaths.Load(t)
	if !cached {
		var index []int
		if f, ok := elem.Type().FieldByName("ptr"); ok && f.Type.Kind() == reflect.Uint64 {
			index = f.Index
		}

		path, _ = addressPaths.LoadOrStore(t, index)
	}

	index, _ := path.([]int)
	if index == nil {
		return 0, false
	}

	f, err := elem.FieldByIndexErr(index)
	if err != nil {
		return 0, false
	}

	return f.Uint(), true
}
