package bqlang

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/goccy/go-googlesql"
)

var (
	// ErrNilASTNode is returned when NewASTNode is called with a nil AST node.
	ErrNilASTNode = errors.New("nil AST node")
	// ErrASTDepthExceeded is returned when NewASTNode encounters an AST deeper
	// than maxASTExportDepth.
	ErrASTDepthExceeded = errors.New("AST depth limit exceeded")
	// ErrASTDebugStringLimitExceeded is returned when cumulative DebugString
	// bytes across exported AST nodes exceed maxASTDebugStringBytes.
	ErrASTDebugStringLimitExceeded = errors.New("AST debug string byte limit exceeded")
)

// ASTNode exports a GoogleSQL AST subtree to a language-independent JSON structure.
type ASTNode struct {
	Kind                  string                 `json:"kind"`
	NumChildren           int                    `json:"num_children"`
	SingleNodeDebugString string                 `json:"single_node_debug_string"`
	DebugString           string                 `json:"debug_string"`
	IsTableExpression     bool                   `json:"is_table_expression,omitempty"`
	IsQueryExpression     bool                   `json:"is_query_expression,omitempty"`
	IsExpression          bool                   `json:"is_expression,omitempty"`
	IsType                bool                   `json:"is_type,omitempty"`
	IsLeaf                bool                   `json:"is_leaf,omitempty"`
	IsStatement           bool                   `json:"is_statement,omitempty"`
	IsScriptStatement     bool                   `json:"is_script_statement,omitempty"`
	IsLoopStatement       bool                   `json:"is_loop_statement,omitempty"`
	IsSQLStatement        bool                   `json:"is_sql_statement,omitempty"`
	IsDDLStatement        bool                   `json:"is_ddl_statement,omitempty"`
	IsCreateStatement     bool                   `json:"is_create_statement,omitempty"`
	IsAlterStatement      bool                   `json:"is_alter_statement,omitempty"`
	ParseLocationRange    *ASTParseLocationRange `json:"parse_location"`
	Location              string                 `json:"location"`
	Children              []*ASTNode             `json:"children"`
}

// ASTParseLocationRange represents a half-open byte span [Start, End).
type ASTParseLocationRange struct {
	Start *ASTParseLocationPoint `json:"start"`
	End   *ASTParseLocationPoint `json:"end"`
}

// ASTParseLocationPoint represents a 0-indexed byte offset in the input script.
type ASTParseLocationPoint struct {
	ByteOffset int `json:"byte_offset"`
}

// MarshalJSON serializes an ASTNode hierarchy into indented JSON.
func MarshalJSON(n googlesql.ASTNode) ([]byte, error) {
	if n == nil {
		return nil, nil
	}

	an, err := NewASTNode(n)
	if err != nil {
		return nil, fmt.Errorf("MarshalJSON: %w", err)
	}

	data, err := json.MarshalIndent(an, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("MarshalJSON: %w", err)
	}

	return data, nil
}

// NewASTNode converts a GoogleSQL ASTNode into an exportable ASTNode record.
func NewASTNode(n googlesql.ASTNode) (*ASTNode, error) {
	if n == nil {
		return nil, ErrNilASTNode
	}

	return newASTBuilder().build(n, 0)
}

const (
	// debugStringMaxDepth is the depth limit of each node's DebugString.
	debugStringMaxDepth = 10000
	// maxASTExportDepth caps recursion depth during NewASTNode traversal.
	maxASTExportDepth = 512
	// maxASTDebugStringBytes caps cumulative DebugString bytes across all
	// exported nodes in one NewASTNode call to prevent O(D^3) memory blowup.
	maxASTDebugStringBytes = 32 << 20
)

// dumpLine is one node's line of a GoogleSQL AST DebugString, without its
// indentation: SingleNodeDebugString followed by the bracketed location.
type dumpLine struct {
	depth       int
	text        string
	hasChildren bool
}

// astBuilder converts a tree while recording the DebugString line of every
// node in preorder, so each node's DebugString is assembled from the lines
// of its subtree. Asking the parser for DebugString(10000) per node instead
// renders every subtree once per ancestor inside the parser: one extra call
// per node, each returning O(subtree) bytes.
type astBuilder struct {
	lines        []dumpLine
	debugBytes   int
	maxDepth     int
	maxBytes     int
	maxTreeDepth int
}

func newASTBuilder() *astBuilder {
	return &astBuilder{
		maxDepth:     maxASTExportDepth,
		maxBytes:     maxASTDebugStringBytes,
		maxTreeDepth: debugStringMaxDepth,
	}
}

func (b *astBuilder) build(n googlesql.ASTNode, depth int) (*ASTNode, error) {
	if n == nil {
		return nil, ErrNilASTNode
	}

	if depth > b.maxDepth {
		return nil, fmt.Errorf("NewASTNode: %w (limit %d)", ErrASTDepthExceeded, b.maxDepth)
	}

	numChildren32, err := n.NumChildren()
	if err != nil {
		return nil, fmt.Errorf("NewASTNode: NumChildren: %w", err)
	}

	numChildren := int(numChildren32)
	first := len(b.lines)
	b.lines = append(b.lines, dumpLine{depth: depth, hasChildren: numChildren > 0})

	children := make([]*ASTNode, 0, numChildren)

	for i := range numChildren32 {
		child, cerr := n.Child(i)
		if cerr != nil {
			return nil, fmt.Errorf("NewASTNode: Child(%d): %w", i, cerr)
		}

		childNode, cerr := b.build(child, depth+1)
		if cerr != nil {
			return nil, cerr
		}

		children = append(children, childNode)
	}

	an, err := populateNodeMetadata(n, numChildren, children)
	if err != nil {
		return nil, err
	}

	b.lines[first].text = an.SingleNodeDebugString + " [" + an.Location + "]"

	ds, dsLen, err := debugStringBounded(b.lines[first:], depth, b.maxTreeDepth, b.maxBytes-b.debugBytes)
	if err != nil {
		return nil, fmt.Errorf("NewASTNode: %w (limit %d bytes)", err, b.maxBytes)
	}

	b.debugBytes += dsLen
	an.DebugString = ds

	return an, nil
}

// debugStringBounded renders lines, the preorder lines of a subtree rooted at
// depth, as GoogleSQL's ASTNode::DebugString(maxDepth) does: two spaces of
// indentation per level below the root, and a marker in place of the children
// of non-leaf nodes at the depth limit. Returns ErrASTDebugStringLimitExceeded
// without allocating if the rendered string would exceed remainingBytes.
func debugStringBounded(lines []dumpLine, depth, maxDepth, remainingBytes int) (string, int, error) {
	skippedSuffix := fmt.Sprintf("  Subtree skipped (reached max depth %d)\n", maxDepth)
	size := 0
	end := len(lines)

	for i, l := range lines {
		rel := l.depth - depth
		if i > 0 && rel <= 0 {
			end = i

			break
		}

		if rel <= maxDepth {
			size += 2*rel + len(l.text) + 1
			if rel == maxDepth && l.hasChildren {
				size += 2*rel + len(skippedSuffix)
			}

			if size > remainingBytes {
				return "", 0, ErrASTDebugStringLimitExceeded
			}
		}
	}

	var sb strings.Builder
	sb.Grow(size)

	for _, l := range lines[:end] {
		rel := l.depth - depth
		if rel > maxDepth {
			continue
		}

		writeIndent(&sb, 2*rel)
		sb.WriteString(l.text)
		sb.WriteByte('\n')

		if rel == maxDepth && l.hasChildren {
			writeIndent(&sb, 2*rel)
			sb.WriteString(skippedSuffix)
		}
	}

	out := sb.String()

	return out, len(out), nil
}

const spaces64 = "                                                                "

func writeIndent(sb *strings.Builder, n int) {
	for n > len(spaces64) {
		sb.WriteString(spaces64)
		n -= len(spaces64)
	}

	if n > 0 {
		sb.WriteString(spaces64[:n])
	}
}

func populateNodeMetadata(n googlesql.ASTNode, numChildren int, children []*ASTNode) (*ASTNode, error) {
	kindStr, err := n.GetNodeKindString()
	if err != nil {
		return nil, fmt.Errorf("NewASTNode: GetNodeKindString: %w", err)
	}

	singleDebug, err := n.SingleNodeDebugString()
	if err != nil {
		return nil, fmt.Errorf("NewASTNode: SingleNodeDebugString: %w", err)
	}

	locRange, locStr, err := extractNodeLocation(n)
	if err != nil {
		return nil, err
	}

	isTableExpr, _ := n.IsTableExpression()
	isQueryExpr, _ := n.IsQueryExpression()
	isExpr, _ := n.IsExpression()
	isType, _ := n.IsType()
	isLeaf, _ := n.IsLeaf()
	isStmt, _ := n.IsStatement()
	isScriptStmt, _ := n.IsScriptStatement()
	isLoopStmt, _ := n.IsLoopStatement()
	isSQLStmt, _ := n.IsSqlStatement()
	isDDLStmt, _ := n.IsDdlStatement()
	isCreateStmt, _ := n.IsCreateStatement()
	isAlterStmt, _ := n.IsAlterStatement()

	return &ASTNode{
		Kind:                  kindStr,
		NumChildren:           numChildren,
		SingleNodeDebugString: singleDebug,
		IsTableExpression:     isTableExpr,
		IsQueryExpression:     isQueryExpr,
		IsExpression:          isExpr,
		IsType:                isType,
		IsLeaf:                isLeaf,
		IsStatement:           isStmt,
		IsScriptStatement:     isScriptStmt,
		IsLoopStatement:       isLoopStmt,
		IsSQLStatement:        isSQLStmt,
		IsDDLStatement:        isDDLStmt,
		IsCreateStatement:     isCreateStmt,
		IsAlterStatement:      isAlterStmt,
		ParseLocationRange:    locRange,
		Location:              locStr,
		Children:              children,
	}, nil
}

func extractNodeLocation(n googlesql.ASTNode) (*ASTParseLocationRange, string, error) {
	loc, err := n.Location()
	if err != nil {
		return nil, "", fmt.Errorf("NewASTNode: Location: %w", err)
	}

	startPt, err := loc.Start()
	if err != nil {
		return nil, "", fmt.Errorf("NewASTNode: Start: %w", err)
	}

	endPt, err := loc.End()
	if err != nil {
		return nil, "", fmt.Errorf("NewASTNode: End: %w", err)
	}

	startOff, err := startPt.GetByteOffset()
	if err != nil {
		return nil, "", fmt.Errorf("NewASTNode: Start.GetByteOffset: %w", err)
	}

	endOff, err := endPt.GetByteOffset()
	if err != nil {
		return nil, "", fmt.Errorf("NewASTNode: End.GetByteOffset: %w", err)
	}

	locStr, err := n.GetLocationString()
	if err != nil {
		return nil, "", fmt.Errorf("NewASTNode: GetLocationString: %w", err)
	}

	return &ASTParseLocationRange{
		Start: &ASTParseLocationPoint{ByteOffset: int(startOff)},
		End:   &ASTParseLocationPoint{ByteOffset: int(endOff)},
	}, locStr, nil
}
