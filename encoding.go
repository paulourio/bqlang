package bqlang

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/goccy/go-googlesql"
)

// ErrNilASTNode is returned when NewASTNode is called with a nil AST node.
var ErrNilASTNode = errors.New("nil AST node")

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

	var b astBuilder

	return b.build(n, 0)
}

// debugStringMaxDepth is the depth limit of each node's DebugString.
const debugStringMaxDepth = 10000

// dumpLine is one node's line of a GoogleSQL AST DebugString, without its
// indentation: SingleNodeDebugString followed by the bracketed location.
type dumpLine struct {
	depth int
	text  string
}

// astBuilder converts a tree while recording the DebugString line of every
// node in preorder, so each node's DebugString is assembled from the lines
// of its subtree. Asking the parser for DebugString(10000) per node instead
// renders every subtree once per ancestor inside the parser: one extra call
// per node, each returning O(subtree) bytes.
type astBuilder struct {
	lines []dumpLine
}

func (b *astBuilder) build(n googlesql.ASTNode, depth int) (*ASTNode, error) {
	if n == nil {
		return nil, ErrNilASTNode
	}

	numChildren32, err := n.NumChildren()
	if err != nil {
		return nil, fmt.Errorf("NewASTNode: NumChildren: %w", err)
	}

	first := len(b.lines)
	b.lines = append(b.lines, dumpLine{depth: depth})

	numChildren := int(numChildren32)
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
	an.DebugString = debugString(b.lines[first:], depth)

	return an, nil
}

// debugString renders lines, the preorder lines of a subtree rooted at
// depth, as GoogleSQL's ASTNode::DebugString(debugStringMaxDepth) does: two
// spaces of indentation per level below the root, and a marker in place of
// the children of nodes at the depth limit.
func debugString(lines []dumpLine, depth int) string {
	size := 0
	end := len(lines)

	for i, l := range lines {
		rel := l.depth - depth
		if i > 0 && rel <= 0 {
			end = i

			break
		}

		if rel <= debugStringMaxDepth {
			size += 2*rel + len(l.text) + 1
		}
	}

	var sb strings.Builder
	sb.Grow(size)

	for _, l := range lines[:end] {
		rel := l.depth - depth
		if rel > debugStringMaxDepth {
			continue
		}

		writeIndent(&sb, 2*rel)
		sb.WriteString(l.text)
		sb.WriteByte('\n')

		if rel == debugStringMaxDepth {
			writeIndent(&sb, 2*rel)
			fmt.Fprintf(&sb, "  Subtree skipped (reached max depth %d)\n", debugStringMaxDepth)
		}
	}

	return sb.String()
}

func writeIndent(sb *strings.Builder, n int) {
	for range n {
		sb.WriteByte(' ')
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
