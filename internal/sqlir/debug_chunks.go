package sqlir

import (
	"fmt"
	"strings"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/internal/syntax"
	"github.com/paulourio/bqlang/internal/wasm"
)

// debugChunkDepth is the maxDepth passed to ASTNode.DebugString.
//
// DebugString indents every line by two spaces per level, so an unbounded dump
// costs O(nodes × depth) bytes; it is materialized in WASM linear memory (which
// never grows back down), copied into Go, then decoded. A query nested a few
// thousand levels deep therefore needed gigabytes. Capping the dump depth
// bounds each line's indentation to 2×debugChunkDepth bytes, so the total is
// O(nodes). Trees no deeper than debugChunkDepth (every surveyed real-world
// statement: max depth 17) still take exactly one DebugString RPC; deeper
// subtrees are fetched as further depth-capped chunks rooted at the cut nodes,
// costing about one Child() RPC per level of depth. 64 keeps moderately nested
// SQL on the single-RPC path while capping indentation at 128 bytes per line.
const debugChunkDepth = 64

// maxASTExtractDepth bounds the total AST nesting depth expanded across chunks
// or fallback recursion. Any subtree skipped beyond this bound sets
// FlatAST.Truncated = true instead of exhausting memory or stack space.
const maxASTExtractDepth = 16384

// debugSkippedMarker starts the line DebugString(maxDepth) prints as the only
// child of every node at depth maxDepth, whether or not that node has children.
const debugSkippedMarker = "Subtree skipped (reached max depth "

// wasmAccess says how chunk decoding reaches the WASM runtime.
type wasmAccess uint8

const (
	// noWASM decodes one complete dump; a subtree marker is an error.
	noWASM wasmAccess = iota
	// callerHoldsLock issues WASM calls directly.
	callerHoldsLock
	// acquireLock wraps every WASM call in wasm.WithLockErr.
	acquireLock
)

// call runs one WASM call under the process-wide WASM lock. It is a method on
// a value (not a func field) so fn does not escape on the single-chunk path.
func (a wasmAccess) call(fn func() (string, error)) (string, error) {
	if a == acquireLock {
		return wasm.WithLockErr(fn)
	}

	return fn()
}

// extractChunked builds a FlatAST from depth-capped DebugString chunks. The
// first chunk is DebugString(chunkDepth) of root. For every node a chunk cuts
// at depth chunkDepth, the decoder resolves the node's handle with Child()
// calls along the current path (reusing handles resolved for earlier cuts) and
// splices in DebugString(chunkDepth) of that node, re-validating its own line.
// access must not be noWASM; decoding always runs outside the lock.
func extractChunked(
	stmtSQL string,
	root googlesql.ASTNode,
	tokens []syntax.Token,
	mask syntax.TokenTriggerMask,
	chunkDepth int32,
	access wasmAccess,
) (*FlatAST, error) {
	return extractChunkedWithMaxDepth(stmtSQL, root, tokens, mask, chunkDepth, maxASTExtractDepth, access)
}

func extractChunkedWithMaxDepth(
	stmtSQL string,
	root googlesql.ASTNode,
	tokens []syntax.Token,
	mask syntax.TokenTriggerMask,
	chunkDepth int32,
	maxTotalDepth int,
	access wasmAccess,
) (*FlatAST, error) {
	if chunkDepth < 1 {
		return nil, fmt.Errorf("%w: chunk depth %d < 1", ErrInvalidDebugString, chunkDepth)
	}

	ds, err := access.call(func() (string, error) { return debugStringDepth(root, chunkDepth) })
	if err != nil {
		return nil, err
	}

	if ds == "" {
		return nil, fmt.Errorf("%w: empty debug string", ErrInvalidDebugString)
	}

	b := newArenaBuilder(strings.Count(ds, "\n") + 1)
	d := chunkDecoder{
		stmtSQL:       stmtSQL,
		sqlLen:        intToUint32(len(stmtSQL)),
		maxDepth:      chunkDepth,
		chunkDepth:    int(chunkDepth),
		maxTotalDepth: maxTotalDepth,
		access:        access,
	}
	if err := d.decode(b, ds, root); err != nil {
		return nil, err
	}

	if len(b.nodes) == 0 {
		return nil, fmt.Errorf("%w: decoded zero nodes", ErrInvalidDebugString)
	}

	return b.finish(stmtSQL, tokens, mask, false), nil
}

// chunkDecoder decodes one statement's DebugString chunks in preorder. The
// arena builder is passed separately: escape analysis is field-insensitive, so
// storing it next to stmtSQL (whose bytes outlive the call) would move every
// builder to the heap.
type chunkDecoder struct {
	stmtSQL       string
	sqlLen        uint32
	maxDepth      int32 // DebugString maxDepth of every chunk
	chunkDepth    int   // maxDepth as an int, for depth arithmetic
	maxTotalDepth int   // total depth cap; 0 defaults to maxASTExtractDepth
	access        wasmAccess
}

func (d *chunkDecoder) effectiveMaxTotalDepth() int {
	if d.maxTotalDepth > 0 {
		return d.maxTotalDepth
	}

	return maxASTExtractDepth
}

// chunkFrame is the decoding state of one DebugString chunk: ds is the
// DebugString of root, whose root line sits at depth base of the full tree.
type chunkFrame struct {
	ds      string
	pos     int
	base    int
	lastRel int // depth of the previous line in this chunk, -1 before the first
	root    googlesql.ASTNode
	handles *chunkHandles // allocated on the chunk's first cut only
}

// decode decodes ds, the DebugString of root, and every chunk it cuts. Chunks
// form an explicit depth-first stack: a cut pushes the cut node's chunk, whose
// lines are decoded before the rest of its parent, keeping the arena in
// preorder. For base > 0 a chunk's root line was already pushed by its parent
// chunk and is only checked for consistency.
func (d *chunkDecoder) decode(b *arenaBuilder, ds string, root googlesql.ASTNode) error {
	var inline [1]chunkFrame
	frames := append(inline[:0], chunkFrame{ds: ds, lastRel: -1, root: root})

	for len(frames) > 0 {
		f := &frames[len(frames)-1]
		if f.pos >= len(f.ds) {
			frames = frames[:len(frames)-1]

			continue
		}

		sub, err := d.decodeLine(b, f)
		if err != nil {
			return err
		}

		if sub.ds != "" {
			frames = append(frames, sub)
		}
	}

	return nil
}

// decodeLine decodes the line of f at f.pos and advances f. For a subtree
// marker it returns the cut node's chunk frame to decode next.
func (d *chunkDecoder) decodeLine(b *arenaBuilder, f *chunkFrame) (chunkFrame, error) {
	rel, afterIndent, err := parseDebugIndent(f.ds, f.pos)
	if err != nil {
		return chunkFrame{}, err
	}

	if strings.HasPrefix(f.ds[afterIndent:], debugSkippedMarker) {
		sub, cutErr := d.expandCut(b, f, afterIndent, rel)
		f.lastRel = rel

		return sub, cutErr
	}

	if depthErr := d.checkLineDepth(rel, f.lastRel); depthErr != nil {
		return chunkFrame{}, depthErr
	}

	abs := f.base + rel
	line, nextPos, err := parseDebugNodeLine(f.ds, afterIndent, rel, abs, d.stmtSQL, d.sqlLen, b)
	if err != nil {
		return chunkFrame{}, err
	}

	if rel == 0 && f.base > 0 {
		if err := checkCutRoot(b, line, f.base); err != nil {
			return chunkFrame{}, err
		}
	} else {
		b.pushNode(line.kind, line.flags, line.start, line.end, line.payload, abs)
	}

	f.pos = nextPos
	f.lastRel = rel

	return chunkFrame{}, nil
}

// checkLineDepth validates a node line's chunk-relative depth rel given the
// depth of the previous line in the same chunk (-1 before the first line).
func (d *chunkDecoder) checkLineDepth(rel, lastRel int) error {
	switch {
	case lastRel < 0 && rel != 0:
		return fmt.Errorf("%w: root depth %d != 0", ErrInvalidDebugString, rel)
	case lastRel >= 0 && rel == 0:
		return fmt.Errorf("%w: multiple root nodes at depth 0", ErrInvalidDebugString)
	case rel > lastRel+1 || (d.access != noWASM && rel > d.chunkDepth):
		return fmt.Errorf("%w: depth jump %d > %d", ErrInvalidDebugString, rel, lastRel+1)
	default:
		return nil
	}
}

// expandCut handles the "Subtree skipped" marker line of f at chunk-relative
// depth rel. The cut node is the preceding node line, at depth rel-1 ==
// chunkDepth; expandCut fetches its DebugString(chunkDepth), advances f past
// the marker, and returns the cut node's chunk frame.
func (d *chunkDecoder) expandCut(b *arenaBuilder, f *chunkFrame, afterIndent, rel int) (chunkFrame, error) {
	if d.access == noWASM {
		return chunkFrame{}, fmt.Errorf("%w: unexpected depth-limited subtree marker", ErrInvalidDebugString)
	}

	lineEnd, nextPos := len(f.ds), len(f.ds)
	if nl := strings.IndexByte(f.ds[afterIndent:], '\n'); nl >= 0 {
		lineEnd = afterIndent + nl
		nextPos = lineEnd + 1
	}

	reached, closed := strings.CutSuffix(f.ds[afterIndent+len(debugSkippedMarker):lineEnd], ")")
	n, end, numOK := parseUint32Digits(reached, 0)
	if !closed || !numOK || end != len(reached) || int(n) != d.chunkDepth ||
		rel != d.chunkDepth+1 || f.lastRel != d.chunkDepth {
		return chunkFrame{}, fmt.Errorf("%w: misplaced subtree marker at depth %d", ErrInvalidDebugString, rel)
	}

	base, cutAbs := f.base, f.base+d.chunkDepth
	if cutAbs >= d.effectiveMaxTotalDepth() {
		b.truncated = true
		f.pos = nextPos

		return chunkFrame{}, nil
	}

	if f.handles == nil {
		f.handles = &chunkHandles{}
	}

	handles, root := f.handles, f.root
	maxDepth := d.maxDepth

	var cut googlesql.ASTNode
	sub, err := d.access.call(func() (string, error) {
		var err error
		if cut, err = handles.resolve(b, base, cutAbs, root); err != nil {
			return "", err
		}

		return debugStringDepth(cut, maxDepth)
	})
	if err != nil {
		return chunkFrame{}, err
	}

	if sub == "" {
		return chunkFrame{}, fmt.Errorf("%w: empty debug string for cut node", ErrInvalidDebugString)
	}

	f.pos = nextPos

	return chunkFrame{ds: sub, base: cutAbs, lastRel: -1, root: cut}, nil
}

// checkCutRoot verifies that a chunk's root line matches the node its parent
// chunk already pushed at depth base, guarding the Child() index mapping.
func checkCutRoot(b *arenaBuilder, line debugNodeLine, base int) error {
	if len(b.stack) != base+1 {
		return fmt.Errorf("%w: chunk root at depth %d without cut node", ErrInvalidDebugString, base)
	}

	n := b.nodes[b.stack[base]]
	if googlesql.ASTNodeKind(n.Kind) != line.kind || n.Start != line.start || n.End != line.end || n.Flags != line.flags {
		return fmt.Errorf("%w: chunk root %s [%d-%d] does not match cut node", ErrInvalidDebugString, line.kind, line.start, line.end)
	}

	return nil
}

// chunkHandles caches the WASM handles of one chunk's path nodes so cut nodes
// sharing a path prefix reuse already-resolved ancestors. Entry i holds the
// node at depth base+i of the chunk, keyed by its arena index.
type chunkHandles struct {
	arena   []uint32
	handles []googlesql.ASTNode
}

// resolve returns the handle of b.stack[cutAbs] (a descendant of the chunk
// root at b.stack[base]), issuing one Child() RPC per ancestor not already
// cached. Child indices come from the arena's sibling links, which follow
// DebugString's child order. Callers must hold the WASM lock.
func (c *chunkHandles) resolve(b *arenaBuilder, base, cutAbs int, root googlesql.ASTNode) (googlesql.ASTNode, error) {
	if len(c.handles) == 0 {
		c.arena = append(c.arena, b.stack[base])
		c.handles = append(c.handles, root)
	}

	valid := 1
	for valid < len(c.arena) && base+valid <= cutAbs && c.arena[valid] == b.stack[base+valid] {
		valid++
	}

	c.arena, c.handles = c.arena[:valid], c.handles[:valid]

	for abs := base + valid; abs <= cutAbs; abs++ {
		parent, node := b.stack[abs-1], b.stack[abs]

		var idx int32
		for sib := b.nodes[parent].FirstChild; sib != node; sib = b.nodes[sib].NextSibling {
			if sib == InvalidNode {
				return nil, fmt.Errorf("%w: cut node %d is not a child of %d", ErrInvalidDebugString, node, parent)
			}
			idx++
		}

		child, err := c.handles[len(c.handles)-1].Child(idx)
		if err != nil {
			return nil, fmt.Errorf("sqlir: Child(%d): %w", idx, err)
		}

		if isNilASTNode(child) {
			return nil, fmt.Errorf("%w: nil child %d at depth %d", ErrInvalidDebugString, idx, abs)
		}

		c.arena = append(c.arena, node)
		c.handles = append(c.handles, child)
	}

	return c.handles[len(c.handles)-1], nil
}
