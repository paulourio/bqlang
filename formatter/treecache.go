package formatter

import (
	"reflect"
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
	m map[uint64]*nodeFacts
	// lastNode and lastFacts cache the most recent lookup by wrapper identity
	// so consecutive span/kind/parent/children queries on the same wrapper
	// skip reflection and the map probe. lastNode is set only after
	// nodeAddress succeeds, so its dynamic type is always a comparable pointer.
	lastNode  googlesql.ASTNode
	lastFacts *nodeFacts
	// block hands out nodeFacts in batches so the cache does not allocate
	// once per node. Each batch is as large as the cache so far, between
	// minFactBlock and maxFactBlock, so a short query does not pay for a
	// large one.
	block []nodeFacts
	// kids backs every cached child list; each list is a full slice
	// expression of it, so appending to kids never changes a stored list.
	kids []googlesql.ASTNode
}

// nodeFacts holds what the cache knows about one node; known says which
// fields are set.
type nodeFacts struct {
	start, end int
	parent     googlesql.ASTNode
	children   []googlesql.ASTNode
	kind       googlesql.ASTNodeKind
	precedence int
	paren      bool
	known      factMask
}

type factMask uint8

const (
	knowSpan factMask = 1 << iota
	knowKind
	knowParent
	knowChildren
	knowPrecedence
	knowParen
)

const (
	minFactBlock = 16
	maxFactBlock = 256
)

func newTreeCache() *treeCache {
	return &treeCache{m: make(map[uint64]*nodeFacts)}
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
	c.lastFacts = f

	return f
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

// parenNeeded returns computeParenNeeded(n), computed once per node.
func (c *treeCache) parenNeeded(n parenthesizableNode) bool {
	f := c.facts(n)
	if f == nil {
		return computeParenNeeded(c, n)
	}

	if f.known&knowParen == 0 {
		f.paren = computeParenNeeded(c, n)
		f.known |= knowParen
	}

	return f.paren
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
// child order, stopping at the first error.
func (c *treeCache) walk(n googlesql.ASTNode, cb func(googlesql.ASTNode) error) error {
	if !nodeDefined(n) {
		return nil
	}

	if err := cb(n); err != nil {
		return err
	}

	for _, k := range c.children(n) {
		if err := c.walk(k, cb); err != nil {
			return err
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
