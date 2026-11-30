package formatter

import (
	"slices"

	"github.com/goccy/go-googlesql"
)

// locationTracker tracks an ordered sequence of AST node start byte offsets.
type locationTracker struct {
	// Pos is an ordered slice of unique node start byte positions.
	Pos []int
	// Lines tracks the byte offsets of each line break.
	Lines *LineTracker
}

// newStartLocationTracker returns a location tracker for an input and its AST.
func newStartLocationTracker(s string, root googlesql.ASTNode, spans *nodeSpans) *locationTracker {
	t := &locationTracker{
		Lines: NewLineTracker(s),
	}
	t.initNodePos(root, spans)

	return t
}

func (t *locationTracker) initNodePos(root googlesql.ASTNode, spans *nodeSpans) {
	_ = walkAST(root, func(node googlesql.ASTNode) error {
		// Skip synthetic ASTLocation helper nodes so comment flushing aligns
		// with semantic AST nodes identically to the classic grammar. The
		// node's Go type says so without another parser call.
		if !nodeDefined(node) || isLocationNode(node) {
			return nil
		}

		start, _ := spans.of(node)
		t.Pos = append(t.Pos, start)

		return nil
	})

	slices.Sort(t.Pos)
	t.Pos = slices.Compact(t.Pos)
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
	j, found := slices.BinarySearch(t.Pos, pos)
	if found {
		j++
	}

	if j >= len(t.Pos) {
		return -1
	}

	return t.Pos[j]
}
