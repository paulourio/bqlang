// Package formatter formats GoogleSQL and BigQuery scripts, including comments
// and Jinja2 templates.
package formatter

import (
	"math"
	"reflect"
	"strconv"
	"strings"

	"github.com/goccy/go-googlesql"
)

// nodeDefined returns whether an ASTNode interface is non-nil and wraps a
// non-nil concrete pointer.
func nodeDefined(n googlesql.ASTNode) bool {
	if n == nil {
		return false
	}

	v := reflect.ValueOf(n)

	return v.Kind() != reflect.Pointer || !v.IsNil()
}

// wasmKind asks the parser for n's kind; the printer goes through
// treeCache.kind.
func wasmKind(n googlesql.ASTNode) googlesql.ASTNodeKind {
	if !nodeDefined(n) {
		return googlesql.ASTNodeKindKUnknownAstNodeKind
	}

	k, err := n.NodeKind()
	if err != nil {
		return googlesql.ASTNodeKindKUnknownAstNodeKind
	}

	return k
}

// wasmParent asks the parser for n's parent; the printer goes through
// treeCache.parent.
func wasmParent(n googlesql.ASTNode) googlesql.ASTNode {
	if !nodeDefined(n) {
		return nil
	}

	parent, err := n.Parent()
	if err != nil || !nodeDefined(parent) {
		return nil
	}

	return parent
}

func nodeByteRange(n googlesql.ASTNode) (start, end int) {
	if !nodeDefined(n) {
		return 0, 0
	}

	if s, e, ok := nodeByteRangeFromString(n); ok {
		return s, e
	}

	return nodeByteRangeByFields(n)
}

// nodeByteRangeFromString reads both offsets from one GetLocationString
// call, which returns "<file>:<start>-<end>" in bytes. Reading them field by
// field takes five parser calls, and every parser call runs under the one
// process-wide WASM lock: node positions were most of bqfmt's time inside
// it. ok is false when the string does not have that form.
func nodeByteRangeFromString(n googlesql.ASTNode) (start, end int, ok bool) {
	loc, err := n.GetLocationString()
	if err != nil {
		return 0, 0, false
	}

	if colon := strings.LastIndexByte(loc, ':'); colon >= 0 {
		loc = loc[colon+1:]
	}

	a, b, found := strings.Cut(loc, "-")
	if !found {
		return 0, 0, false
	}

	start, err1 := strconv.Atoi(a)
	end, err2 := strconv.Atoi(b)
	if err1 != nil || err2 != nil || start < 0 || end < start {
		return 0, 0, false
	}

	return start, end, true
}

// nodeByteRangeByFields reads n's offsets through Location().Start() and
// End(): five parser calls. A field that fails to read stays 0.
func nodeByteRangeByFields(n googlesql.ASTNode) (start, end int) {
	loc, err := n.Location()
	if err != nil || loc == nil {
		return 0, 0
	}

	sp, err := loc.Start()
	if err == nil && sp != nil {
		b, berr := sp.GetByteOffset()
		if berr == nil {
			start = int(b)
		}
	}

	ep, err := loc.End()
	if err == nil && ep != nil {
		b, berr := ep.GetByteOffset()
		if berr == nil {
			end = int(b)
		}
	}

	return start, end
}

// wasmNumChildren asks the parser how many children n has; the printer
// goes through treeCache.numChildren.
func wasmNumChildren(n googlesql.ASTNode) int {
	if !nodeDefined(n) {
		return 0
	}

	num, err := n.NumChildren()
	if err != nil || num < 0 {
		return 0
	}

	return int(num)
}

// wasmChild asks the parser for n's idx-th child; the printer goes
// through treeCache.child.
func wasmChild(n googlesql.ASTNode, idx int) googlesql.ASTNode {
	if !nodeDefined(n) || idx < 0 || idx > math.MaxInt32 {
		return nil
	}

	c, err := n.Child(int32(idx))
	if err != nil || !nodeDefined(c) {
		return nil
	}

	return c
}

// selectChildrenOfType extracts all direct children of n matching type T.
func selectChildrenOfType[T googlesql.ASTNode](tree *treeCache, n googlesql.ASTNode) []T {
	kids := tree.children(n)
	if len(kids) == 0 {
		return nil
	}

	r := make([]T, 0, len(kids))

	for _, c := range kids {
		if !nodeDefined(c) {
			continue
		}

		if ct, ok := c.(T); ok {
			r = append(r, ct)
		}
	}

	return r
}

// functionCallArgs extracts expression arguments of an ASTFunctionCall,
// skipping child 0 (which is the function name ASTPathExpression).
func functionCallArgs(tree *treeCache, n *googlesql.ASTFunctionCall) []googlesql.ASTExpressionNode {
	kids := tree.children(n)
	if len(kids) <= 1 {
		return nil
	}

	args := make([]googlesql.ASTExpressionNode, 0, len(kids)-1)

	for _, c := range kids[1:] {
		if !nodeDefined(c) {
			continue
		}

		isExpr, err := c.IsExpression()
		if err != nil || !isExpr {
			continue
		}

		if expr, ok := c.(googlesql.ASTExpressionNode); ok {
			args = append(args, expr)
		}
	}

	return args
}

// locationRange returns the minimum and maximum parse location range
// that covers all defined nodes in the arguments. If no defined nodes are
// passed, [0, 0) is returned.
func locationRange(tree *treeCache, nodes ...googlesql.ASTNode) (start, end int) {
	initialized := false

	for _, n := range nodes {
		if !nodeDefined(n) {
			continue
		}

		s, e := tree.span(n)

		if !initialized || s < start {
			start = s
		}

		if !initialized || e > end {
			end = e
		}

		initialized = true
	}

	return start, end
}
