package formatter

import (
	"slices"
	"strings"

	"github.com/goccy/go-googlesql"
)

const (
	// debugTrackerMaxDepth matches internal/sqlir's 64-level DebugString cap so
	// deeply nested SQL cannot trigger O(nodes × depth) indentation blowup.
	debugTrackerMaxDepth = 64

	debugSkippedPrefix = "Subtree skipped (reached max depth "
)

// locationTracker tracks an ordered sequence of AST node start byte offsets.
// Pos is populated lazily on the first MaybeNextPos query so comment-free
// inputs (and inputs whose only comments flush before any MaybeNextPos call)
// avoid walking or dumping the tree.
type locationTracker struct {
	// Pos is an ordered slice of unique node start byte positions.
	Pos []int
	// Lines tracks the byte offsets of each line break.
	Lines *LineTracker

	root     googlesql.ASTNode
	tree     *treeCache
	inputLen int
	posReady bool
}

// newStartLocationTracker returns a lazy location tracker for an input and its
// AST.
func newStartLocationTracker(s string, root googlesql.ASTNode, tree *treeCache) *locationTracker {
	return &locationTracker{
		Lines:    NewLineTracker(s),
		root:     root,
		tree:     tree,
		inputLen: len(s),
	}
}

func (t *locationTracker) ensurePos() {
	if t.posReady {
		return
	}

	t.posReady = true

	if !nodeDefined(t.root) {
		return
	}

	if pos, ok := nodeStartPositionsFromDebugString(t.root, t.inputLen); ok {
		t.Pos = pos

		return
	}

	t.initNodePosByWalk(t.root, t.tree)
}

func (t *locationTracker) initNodePosByWalk(root googlesql.ASTNode, tree *treeCache) {
	_ = tree.walk(root, func(node googlesql.ASTNode) error {
		// Skip synthetic ASTLocation helper nodes so comment flushing aligns
		// with semantic AST nodes identically to the classic grammar. The
		// node's Go type says so without another parser call.
		if !nodeDefined(node) || isLocationNode(node) {
			return nil
		}

		start, _ := tree.span(node)
		t.Pos = append(t.Pos, start)

		return nil
	})

	slices.Sort(t.Pos)
	t.Pos = slices.Compact(t.Pos)
}

// nodeStartPositionsFromDebugString extracts every non-ASTLocation node's
// start byte offset in one DebugString WASM call. It returns (nil, false) when
// the tree exceeds debugTrackerMaxDepth or contains multi-line leaf payloads so
// the caller falls back to initNodePosByWalk.
type debugStringer interface {
	DebugString(maxDepth int32) (string, error)
}

func nodeStartPositionsFromDebugString(root googlesql.ASTNode, inputLen int) ([]int, bool) {
	dumper, ok := root.(debugStringer)
	if !ok {
		return nil, false
	}

	ds, err := dumper.DebugString(debugTrackerMaxDepth)
	if err != nil || ds == "" {
		return nil, false
	}

	return parseDebugStringStartPositions(ds, inputLen)
}

func parseDebugStringStartPositions(ds string, inputLen int) ([]int, bool) {
	pos := make([]int, 0, strings.Count(ds, "\n")+1)
	prevIndent := -2

	for i := 0; i < len(ds); {
		nl := strings.IndexByte(ds[i:], '\n')
		var line string
		if nl < 0 {
			line = ds[i:]
			i = len(ds)
		} else {
			line = ds[i : i+nl]
			i += nl + 1
		}

		if line == "" {
			continue
		}

		indent := countLeadingSpaces(line)
		if indent%2 != 0 || indent > prevIndent+2 {
			return nil, false
		}

		trimmed := line[indent:]
		if trimmed == "" || trimmed[0] < 'A' || trimmed[0] > 'Z' || strings.HasPrefix(trimmed, debugSkippedPrefix) {
			return nil, false
		}

		start, isLoc, ok := parseDebugLineStart(trimmed, inputLen)
		if !ok {
			return nil, false
		}

		if !isLoc {
			pos = append(pos, start)
		}

		prevIndent = indent
	}

	slices.Sort(pos)
	pos = slices.Compact(pos)

	return pos, true
}

func countLeadingSpaces(s string) int {
	n := 0
	for n < len(s) && s[n] == ' ' {
		n++
	}

	return n
}

func parseDebugLineStart(trimmed string, inputLen int) (start int, isLoc, ok bool) {
	if trimmed[len(trimmed)-1] != ']' {
		return 0, false, false
	}

	spanOpen := strings.LastIndex(trimmed, " [")
	if spanOpen <= 0 {
		return 0, false, false
	}

	header := trimmed[:spanOpen]
	nameEnd := 0
	for nameEnd < len(header) && isDebugNodeNameByte(header[nameEnd]) {
		nameEnd++
	}
	if nameEnd == 0 {
		return 0, false, false
	}

	nodeName := header[:nameEnd]
	rest := header[nameEnd:]
	if rest != "" {
		// Multi-line leaf payloads (triple-quoted StringLiteralComponent /
		// BytesLiteralComponent and MacroBody) embed raw newlines directly in
		// DebugString(), so interior lines ending in " [s-e]" could otherwise
		// spoof AST nodes. Fall back to initNodePosByWalk whenever any such
		// leaf is present or a parenthesized payload is not closed before " [".
		if rest[0] == '(' && rest[len(rest)-1] != ')' {
			return 0, false, false
		}
		if rest[0] != '(' && rest[0] != ' ' {
			return 0, false, false
		}
		if isUnsafeMultilineDebugLeaf(nodeName, rest) {
			return 0, false, false
		}
	}

	span := trimmed[spanOpen+2 : len(trimmed)-1]
	if colon := strings.LastIndexByte(span, ':'); colon >= 0 {
		span = span[colon+1:]
	}

	a, b, found := strings.Cut(span, "-")
	if !found {
		return 0, false, false
	}

	s, ok1 := parseNonNegInt(a)
	e, ok2 := parseNonNegInt(b)
	if !ok1 || !ok2 || s > e || e > inputLen {
		return 0, false, false
	}

	isLoc = spanOpen == len("Location") && trimmed[:spanOpen] == "Location"

	return s, isLoc, true
}

func isDebugNodeNameByte(ch byte) bool {
	return (ch >= 'A' && ch <= 'Z') || (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') || ch == '_'
}

func isUnsafeMultilineDebugLeaf(nodeName, rest string) bool {
	switch nodeName {
	case "MacroBody":
		return true
	case "StringLiteralComponent", "BytesLiteralComponent":
		if len(rest) < 2 || rest[0] != '(' {
			return true
		}

		// Skip optional raw/bytes prefix (r, b, rb, br, case-insensitive).
		payload := rest[1:]
		for len(payload) > 0 && (payload[0] == 'r' || payload[0] == 'R' || payload[0] == 'b' || payload[0] == 'B') {
			payload = payload[1:]
		}

		return strings.HasPrefix(payload, "'''") || strings.HasPrefix(payload, `"""`)
	default:
		return false
	}
}

func parseNonNegInt(s string) (int, bool) {
	if s == "" {
		return 0, false
	}

	n := 0
	for i := range len(s) {
		ch := s[i]
		if ch < '0' || ch > '9' {
			return 0, false
		}

		n = n*10 + int(ch-'0')
	}

	return n, true
}

// isLocationNode reports whether n is a synthetic ASTLocation node. The
// bindings return every node as its concrete Go type, so the type assertion
// agrees with NodeKind() == ASTNodeKindAstLocation.
func isLocationNode(n googlesql.ASTNode) bool {
	_, ok := n.(*googlesql.ASTLocation)

	return ok
}

// MaybeNextPos returns the start position of the next node after pos, or -1.
func (t *locationTracker) MaybeNextPos(pos int) int {
	t.ensurePos()

	j, found := slices.BinarySearch(t.Pos, pos)
	if found {
		j++
	}

	if j >= len(t.Pos) {
		return -1
	}

	return t.Pos[j]
}
