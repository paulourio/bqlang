// Package sqlir provides pointer-free, lock-free flat IR representations of
// GoogleSQL parse trees and resolved ASTs for linting and static analysis.
package sqlir

import (
	"iter"
	"math"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/internal/syntax"
)

// InvalidNode is the sentinel node index used for missing parent, child, or
// sibling links in FlatASTNode.
const InvalidNode uint32 = ^uint32(0)

// NumASTNodeKinds is the total number of ASTNodeKind values in go-googlesql
// (0..500), fitting within a [8]uint64 512-bit presence mask.
const NumASTNodeKinds = int(googlesql.ASTNodeKindKNumAstNodeKinds)

// Canonical node flags stored in FlatASTNode.Flags. Both the DebugString
// decoder and the direct-walk fallback compute the exact same flag bits.
const (
	// FlagParenthesized marks a parenthesized expression, query, or graph path pattern.
	FlagParenthesized uint16 = 1 << iota
	// FlagDistinct marks SELECT DISTINCT or aggregate/function calls with DISTINCT.
	FlagDistinct
	// FlagSafeCast marks SAFE_CAST expressions (return_null_on_error=true).
	FlagSafeCast
	// FlagChainedCall marks dot-chained function calls (is_chained_call=true).
	FlagChainedCall
	// FlagRecursive marks WITH RECURSIVE or CREATE RECURSIVE VIEW statements.
	FlagRecursive
	// FlagIsNot marks negated operators (NOT IN, NOT BETWEEN, NOT LIKE, IS NOT, etc.).
	FlagIsNot
	// FlagNatural marks NATURAL JOIN clauses.
	FlagNatural
	// FlagOuterJoin marks JOIN clauses written with an explicit OUTER keyword.
	FlagOuterJoin
	// FlagOrderAsc marks ordering items with an explicit ASC keyword.
	FlagOrderAsc
	// FlagOrderDesc marks ordering items with DESC.
	FlagOrderDesc
	// FlagNullsFirst marks NULLS FIRST ordering modifiers.
	FlagNullsFirst
	// FlagNullsLast marks NULLS LAST ordering modifiers.
	FlagNullsLast
	// FlagTemp marks CREATE TEMP / TEMPORARY or LOAD DATA TEMP statements.
	FlagTemp
	// FlagIfExists marks IF EXISTS (DROP/ALTER) or IF NOT EXISTS (CREATE/ADD).
	FlagIfExists
	// FlagOrReplace marks CREATE OR REPLACE statements.
	FlagOrReplace
	// FlagOptionalOrPivot marks optional GQL MATCH clauses or Query (pivot input).
	FlagOptionalOrPivot
)

// FlatASTNode is a 32-byte pointer-free parse tree node stored in preorder DFS
// sequence inside FlatAST.Nodes. Containing zero Go pointers allows the Go
// runtime to place []FlatASTNode in noscan spans.
type FlatASTNode struct {
	Kind        uint16
	Flags       uint16
	Start       uint32
	End         uint32
	Parent      uint32
	FirstChild  uint32
	NextSibling uint32
	SubtreeEnd  uint32
	Reserved    uint32
}

// FlatAST is a self-contained, lock-free flat representation of a single
// GoogleSQL statement parse tree.
type FlatAST struct {
	SQL          string
	Nodes        []FlatASTNode
	ExprHashes   []uint64
	KindPresent  [8]uint64
	AuxPayloads  []uint32
	Strings      []string
	Tokens       []syntax.Token
	TriggerMask  syntax.TokenTriggerMask
	UsedFallback bool
	// Truncated reports that AST extraction hit a depth bound and skipped one
	// or more nested subtrees ("Subtree skipped"). Absence-based rules must
	// skip when Truncated is true to avoid false-positive removals.
	Truncated bool

	scopeOnce  sync.Once
	scopeBuilt atomic.Bool
	scopeIndex *ScopeIndex
}

// EstimatedBytes returns an approximate Go heap byte footprint of a and its
// cached ScopeIndex (if already built) without triggering lazy construction.
func (a *FlatAST) EstimatedBytes() int {
	if a == nil {
		return 0
	}

	total := 160 +
		len(a.SQL) +
		cap(a.Nodes)*32 +
		cap(a.ExprHashes)*8 +
		cap(a.AuxPayloads)*4 +
		cap(a.Strings)*16 +
		cap(a.Tokens)*syntax.TokenSize
	for _, s := range a.Strings {
		total += len(s)
	}
	if a.scopeBuilt.Load() {
		total += a.scopeIndex.EstimatedBytes()
	}

	return total
}

// NodeCount returns the total number of nodes in the arena.
func (a *FlatAST) NodeCount() int {
	if a == nil {
		return 0
	}

	return len(a.Nodes)
}

// HasKind reports whether at least one node in the arena has the given kind.
func (a *FlatAST) HasKind(kind googlesql.ASTNodeKind) bool {
	if a == nil || kind < 0 || int(kind) >= NumASTNodeKinds {
		return false
	}

	k := uint32(kind)

	return (a.KindPresent[k>>6] & (uint64(1) << (k & 63))) != 0
}

// HasAnyKind reports whether at least one kind bit in mask is present in a.
func (a *FlatAST) HasAnyKind(mask *[8]uint64) bool {
	if a == nil || mask == nil {
		return false
	}

	for i := range a.KindPresent {
		if (a.KindPresent[i] & mask[i]) != 0 {
			return true
		}
	}

	return false
}

// Kind returns the googlesql.ASTNodeKind for node id, or
// ASTNodeKindKUnknownAstNodeKind if id is out of bounds.
func (a *FlatAST) Kind(id uint32) googlesql.ASTNodeKind {
	if a == nil || int(id) >= len(a.Nodes) {
		return googlesql.ASTNodeKindKUnknownAstNodeKind
	}

	return googlesql.ASTNodeKind(a.Nodes[id].Kind)
}

// Text returns the statement-local source slice for node id.
func (a *FlatAST) Text(id uint32) string {
	if a == nil || int(id) >= len(a.Nodes) {
		return ""
	}

	n := a.Nodes[id]
	if int(n.End) > len(a.SQL) || n.Start > n.End {
		return ""
	}

	return a.SQL[n.Start:n.End]
}

// Payload returns the canonical interned payload string associated with node id,
// or "" if the node has no payload.
func (a *FlatAST) Payload(id uint32) string {
	if a == nil || int(id) >= len(a.AuxPayloads) {
		return ""
	}

	idx := a.AuxPayloads[id]
	if int(idx) >= len(a.Strings) {
		return ""
	}

	return a.Strings[idx]
}

// IsQuoted reports whether node id starts with a backtick in SQL.
func (a *FlatAST) IsQuoted(id uint32) bool {
	if a == nil || int(id) >= len(a.Nodes) {
		return false
	}

	n := a.Nodes[id]

	return n.Start < n.End && int(n.End) <= len(a.SQL) && a.SQL[n.Start] == '`'
}

// Children yields the direct child indices of node id in source/parse order.
func (a *FlatAST) Children(id uint32) iter.Seq[uint32] {
	return func(yield func(uint32) bool) {
		a.ForEachChild(id, yield)
	}
}

// ForEachChild invokes fn for each direct child of node id until fn returns
// false or all children have been visited.
func (a *FlatAST) ForEachChild(id uint32, fn func(uint32) bool) {
	if a == nil || int(id) >= len(a.Nodes) {
		return
	}

	for c := a.Nodes[id].FirstChild; c != InvalidNode; c = a.Nodes[c].NextSibling {
		if !fn(c) {
			return
		}
	}
}

// ChildByKind returns the first direct child of node id with the given kind,
// or InvalidNode if none exists.
func (a *FlatAST) ChildByKind(id uint32, kind googlesql.ASTNodeKind) uint32 {
	if a == nil || int(id) >= len(a.Nodes) || kind < 0 || int(kind) >= NumASTNodeKinds {
		return InvalidNode
	}

	target := kindToUint16(kind)
	for c := a.Nodes[id].FirstChild; c != InvalidNode; c = a.Nodes[c].NextSibling {
		if a.Nodes[c].Kind == target {
			return c
		}
	}

	return InvalidNode
}

// Contains reports whether desc is strictly inside anc's subtree.
func (a *FlatAST) Contains(anc, desc uint32) bool {
	if a == nil || int(anc) >= len(a.Nodes) || int(desc) >= len(a.Nodes) {
		return false
	}

	return desc > anc && desc < a.Nodes[anc].SubtreeEnd
}

// SkipSubtree returns the exclusive preorder index immediately following id's
// subtree.
func (a *FlatAST) SkipSubtree(id uint32) uint32 {
	if a == nil || int(id) >= len(a.Nodes) {
		return InvalidNode
	}

	return a.Nodes[id].SubtreeEnd
}

// PathParts extracts the canonical unescaped identifier segments of an
// ASTPathExpression node id.
func (a *FlatAST) PathParts(pathID uint32) []string {
	if a == nil || a.Kind(pathID) != googlesql.ASTNodeKindAstPathExpression {
		return nil
	}

	var parts []string
	for c := a.Nodes[pathID].FirstChild; c != InvalidNode; c = a.Nodes[c].NextSibling {
		if a.Kind(c) == googlesql.ASTNodeKindAstIdentifier {
			parts = append(parts, a.pathPart(c))
		}
	}

	return parts
}

// SinglePathPart returns the only segment of a one-part ASTPathExpression,
// as PathParts would, without allocating. ok is false for any other node
// or segment count.
func (a *FlatAST) SinglePathPart(pathID uint32) (part string, ok bool) {
	if a == nil || a.Kind(pathID) != googlesql.ASTNodeKindAstPathExpression {
		return "", false
	}

	n := 0
	for c := a.Nodes[pathID].FirstChild; c != InvalidNode; c = a.Nodes[c].NextSibling {
		if a.Kind(c) != googlesql.ASTNodeKindAstIdentifier {
			continue
		}

		if n++; n > 1 {
			return "", false
		}

		part = a.pathPart(c)
	}

	return part, n == 1
}

// PathPartCount returns len(a.PathParts(pathID)) without allocating.
func (a *FlatAST) PathPartCount(pathID uint32) int {
	if a == nil || a.Kind(pathID) != googlesql.ASTNodeKindAstPathExpression {
		return 0
	}

	n := 0
	for c := a.Nodes[pathID].FirstChild; c != InvalidNode; c = a.Nodes[c].NextSibling {
		if a.Kind(c) == googlesql.ASTNodeKindAstIdentifier {
			n++
		}
	}

	return n
}

// IdentName returns the canonical unescaped identifier text for node id.
func (a *FlatAST) IdentName(id uint32) string {
	return a.pathPart(id)
}

// NodeSpan returns the statement-local byte range [start, end) for node id,
// or ok=false if id is invalid or carries no non-empty range.
func (a *FlatAST) NodeSpan(id uint32) (start, end int, ok bool) {
	if a == nil || int(id) >= len(a.Nodes) {
		return 0, 0, false
	}

	n := a.Nodes[id]
	if n.Start >= n.End || int(n.End) > len(a.SQL) {
		return 0, 0, false
	}

	return int(n.Start), int(n.End), true
}

// pathPart returns the canonical text of identifier id within a path.
func (a *FlatAST) pathPart(id uint32) string {
	if name := a.Payload(id); name != "" {
		return name
	}

	return a.Text(id)
}

// TablePaths returns the identifier segments of every ASTTablePathExpression
// node in preorder sequence.
func (a *FlatAST) TablePaths() [][]string {
	if a == nil || !a.HasKind(googlesql.ASTNodeKindAstTablePathExpression) {
		return nil
	}

	var refs [][]string
	for i := range a.Nodes {
		if googlesql.ASTNodeKind(a.Nodes[i].Kind) != googlesql.ASTNodeKindAstTablePathExpression {
			continue
		}

		pathID := a.ChildByKind(uint32(i), googlesql.ASTNodeKindAstPathExpression)
		if pathID == InvalidNode {
			continue
		}

		if parts := a.PathParts(pathID); len(parts) > 0 {
			refs = append(refs, parts)
		}
	}

	return refs
}

// Equal reports whether a and other represent identical flat AST arenas.
// UsedFallback and the lazy ScopeIndex cache are excluded from comparison.
func (a *FlatAST) Equal(other *FlatAST) bool {
	if a == other {
		return true
	}

	if a == nil || other == nil {
		return false
	}

	return a.SQL == other.SQL &&
		a.KindPresent == other.KindPresent &&
		a.TriggerMask == other.TriggerMask &&
		a.Truncated == other.Truncated &&
		slices.Equal(a.Nodes, other.Nodes) &&
		slices.Equal(a.ExprHashes, other.ExprHashes) &&
		slices.Equal(a.AuxPayloads, other.AuxPayloads) &&
		slices.Equal(a.Strings, other.Strings) &&
		slices.Equal(a.Tokens, other.Tokens)
}

// SetKindMask sets the bits for kinds in mask.
func SetKindMask(mask *[8]uint64, kinds ...googlesql.ASTNodeKind) {
	if mask == nil {
		return
	}

	for _, kind := range kinds {
		if kind >= 0 && int(kind) < NumASTNodeKinds {
			k := uint32(kind)
			mask[k>>6] |= uint64(1) << (k & 63)
		}
	}
}

type arenaBuilder struct {
	nodes       []FlatASTNode
	auxPayloads []uint32
	strings     []string
	strIndex    map[string]uint32
	kindPresent [8]uint64
	stack       []uint32
	lastChild   []uint32
	truncated   bool
}

func compactSlice[S ~[]E, E any](s S) S {
	if len(s) == 0 {
		return nil
	}

	slack := max(4, len(s)/8)
	if cap(s) <= len(s)+slack {
		return s
	}

	out := make(S, len(s))
	copy(out, s)

	return out
}

func newArenaBuilder(nodeCap int) *arenaBuilder {
	nCap := max(nodeCap, 8)
	strCap := min(max(nCap/4, 4), 16)

	return &arenaBuilder{
		nodes:       make([]FlatASTNode, 0, nCap),
		auxPayloads: make([]uint32, 0, nCap),
		strings:     []string{""},
		strIndex:    make(map[string]uint32, strCap),
		stack:       make([]uint32, 0, 16),
		lastChild:   make([]uint32, 0, 16),
	}
}

func intToUint32(v int) uint32 {
	if v < 0 || uint64(v) > math.MaxUint32 {
		return 0
	}

	return uint32(v)
}

func kindToUint16(kind googlesql.ASTNodeKind) uint16 {
	if kind < 0 || kind > math.MaxUint16 {
		return 0
	}

	return uint16(kind)
}

func (b *arenaBuilder) intern(s string) uint32 {
	if s == "" {
		return 0
	}

	if idx, ok := b.strIndex[s]; ok {
		return idx
	}

	idx := intToUint32(len(b.strings))
	b.strings = append(b.strings, s)
	b.strIndex[s] = idx

	return idx
}

func (b *arenaBuilder) popToDepth(depth int) {
	nextIdx := intToUint32(len(b.nodes))
	for len(b.stack) > depth {
		top := b.stack[len(b.stack)-1]
		b.nodes[top].SubtreeEnd = nextIdx
		b.stack = b.stack[:len(b.stack)-1]
		b.lastChild = b.lastChild[:len(b.lastChild)-1]
	}
}

func (b *arenaBuilder) pushNode(
	kind googlesql.ASTNodeKind,
	flags uint16,
	start, end uint32,
	payload string,
	depth int,
) {
	b.popToDepth(depth)

	idx := intToUint32(len(b.nodes))
	parent := InvalidNode
	if depth > 0 {
		parent = b.stack[depth-1]
		prev := b.lastChild[depth-1]
		if prev == InvalidNode {
			b.nodes[parent].FirstChild = idx
		} else {
			b.nodes[prev].NextSibling = idx
		}
		b.lastChild[depth-1] = idx
	}

	b.nodes = append(b.nodes, FlatASTNode{
		Kind:        kindToUint16(kind),
		Flags:       flags,
		Start:       start,
		End:         end,
		Parent:      parent,
		FirstChild:  InvalidNode,
		NextSibling: InvalidNode,
		SubtreeEnd:  idx + 1,
	})
	b.auxPayloads = append(b.auxPayloads, b.intern(payload))

	if kind >= 0 && int(kind) < NumASTNodeKinds {
		k := uint32(kind)
		b.kindPresent[k>>6] |= uint64(1) << (k & 63)
	}

	b.stack = append(b.stack, idx)
	b.lastChild = append(b.lastChild, InvalidNode)
}

func (b *arenaBuilder) finish(
	sql string,
	tokens []syntax.Token,
	mask syntax.TokenTriggerMask,
	usedFallback bool,
) *FlatAST {
	b.popToDepth(0)

	ast := &FlatAST{
		SQL:          sql,
		Nodes:        compactSlice(b.nodes),
		KindPresent:  b.kindPresent,
		AuxPayloads:  compactSlice(b.auxPayloads),
		Strings:      compactSlice(b.strings),
		Tokens:       syntax.CompactTokens(tokens),
		TriggerMask:  mask,
		UsedFallback: usedFallback,
		Truncated:    b.truncated,
	}

	disambiguateWithTokens(ast)
	computeExprHashes(ast)

	return ast
}
