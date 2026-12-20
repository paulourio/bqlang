package analysis

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"sync"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/internal/sqlir"
	"github.com/paulourio/bqlang/internal/syntax"
)

// StatementKind classifies a top-level BigQuery SQL statement into a coarse category.
type StatementKind string

// Supported coarse statement classifications.
const (
	StatementKindQuery  StatementKind = "QUERY"
	StatementKindDML    StatementKind = "DML"
	StatementKindDDL    StatementKind = "DDL"
	StatementKindScript StatementKind = "SCRIPT"
	StatementKindCall   StatementKind = "CALL"
	StatementKindExport StatementKind = "EXPORT"
	StatementKindLoad   StatementKind = "LOAD"
	StatementKindOther  StatementKind = "OTHER"
)

// StatementInfo describes a single top-level SQL statement in a document.
type StatementInfo struct {
	Range syntax.Range  `json:"range"`
	Kind  StatementKind `json:"kind"`
	Text  string        `json:"text"`
}

// Statements returns top-level statements for the open document uri.
// It uses parsed AST classification when available and falls back to resilient
// lexical splitting and keyword classification for documents with syntax errors
// or unrendered Jinja templates.
func (e *Engine) Statements(ctx context.Context, uri string) ([]StatementInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	entry, snap, err := e.ensureSnapshot(uri)
	if err != nil {
		return nil, err
	}

	s := Snapshot{engine: e, entry: entry, snap: snap}

	return s.Statements(ctx)
}

// Statements returns top-level statements for this snapshot.
func (s *Snapshot) Statements(ctx context.Context) ([]StatementInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if !s.valid() {
		return nil, ErrDocumentNotOpen
	}

	return extractStatements(s.snap), nil
}

func extractStatements(snap *DocumentSnapshot) []StatementInfo {
	if snap == nil || snap.Text == "" {
		return []StatementInfo{}
	}

	bounds := statementBounds(snap)
	out := make([]StatementInfo, 0, len(bounds))

	useOrdered := snap.origSpansOrdered && boundsStartsNonDecreasing(bounds)
	var (
		kinds    statementKindIndex
		cursor   orderedStatementKindCursor
		lineHint int
	)
	if useOrdered {
		cursor = orderedStatementKindCursor{stmts: snap.Statements}
	} else {
		kinds = newStatementKindIndex(snap.Statements)
	}

	for _, b := range bounds {
		start, end := b[0], b[1]

		var kind StatementKind
		if useOrdered {
			kind = cursor.kindAt(start, end)
		} else {
			kind = kinds.kindAt(start, end)
		}
		if kind == "" {
			kind = classifyStatementFromTokens(snap.Text, snap.Tokens, start, end)
		}

		var startPos, endPos syntax.Position
		startPos, lineHint = snap.LineIndex.PositionFrom(start, lineHint)
		endPos, lineHint = snap.LineIndex.PositionFrom(max(end, start), lineHint)

		out = append(out, StatementInfo{
			Range: syntax.Range{Start: startPos, End: endPos},
			Kind:  kind,
			Text:  snap.Text[start:end],
		})
	}

	return out
}

func boundsStartsNonDecreasing(bounds [][2]int) bool {
	for i := 1; i < len(bounds); i++ {
		if bounds[i][0] < bounds[i-1][0] {
			return false
		}
	}

	return true
}

// orderedStatementKindCursor resolves statement kinds in O(1) amortized time
// with zero allocations when both stmts (snap.origSpansOrdered) and lookup
// starts are monotonically non-decreasing.
type orderedStatementKindCursor struct {
	stmts  []*AnalyzedStatement
	cursor int
}

func (c *orderedStatementKindCursor) kindAt(start, end int) StatementKind {
	stmts := c.stmts
	for c.cursor < len(stmts) && stmts[c.cursor].OrigSpan.End <= start {
		c.cursor++
	}

	var (
		best   StatementKind
		bestOv int
	)

	for j := c.cursor; j < len(stmts) && stmts[j].OrigSpan.Start < end; j++ {
		st := stmts[j]
		if st.ParseErr != nil || st.StmtKind == "" {
			continue
		}

		ov := min(end, st.OrigSpan.End) - max(start, st.OrigSpan.Start)
		if ov > bestOv {
			best, bestOv = st.StmtKind, ov
		}
	}

	return best
}

// statementKindIndex finds the kind of the analyzed statement that overlaps
// a span the most, the earliest one among equals. Scanning every statement
// for every span made bqpls/statements quadratic in the statement count.
type statementKindIndex struct {
	// entries holds the statements that parsed with a kind, by start
	// offset and then document order.
	entries []statementKindEntry
	// maxLen is the longest entry, so a lookup can skip the entries that
	// end before a span starts.
	maxLen int
}

type statementKindEntry struct {
	start, end, order int
	kind              StatementKind
}

func newStatementKindIndex(stmts []*AnalyzedStatement) statementKindIndex {
	idx := statementKindIndex{entries: make([]statementKindEntry, 0, len(stmts))}
	sorted := true
	prevStart := 0
	for i, st := range stmts {
		if st == nil || st.ParseErr != nil || st.StmtKind == "" {
			continue
		}

		if len(idx.entries) > 0 && st.OrigSpan.Start < prevStart {
			sorted = false
		}
		prevStart = st.OrigSpan.Start

		idx.entries = append(idx.entries, statementKindEntry{start: st.OrigSpan.Start, end: st.OrigSpan.End, order: i, kind: st.StmtKind})
		idx.maxLen = max(idx.maxLen, st.OrigSpan.End-st.OrigSpan.Start)
	}

	if !sorted {
		slices.SortFunc(idx.entries, func(a, b statementKindEntry) int {
			return cmp.Or(cmp.Compare(a.start, b.start), cmp.Compare(a.order, b.order))
		})
	}

	return idx
}

// kindAt returns the kind of the entry with the largest overlap with
// [start, end), or "" when none overlaps it.
func (idx statementKindIndex) kindAt(start, end int) StatementKind {
	var (
		best      StatementKind
		bestOv    int
		bestOrder int
	)

	for _, e := range idx.window(start, end) {
		ov := min(end, e.end) - max(start, e.start)
		if ov > bestOv || (ov == bestOv && ov > 0 && e.order < bestOrder) {
			best, bestOv, bestOrder = e.kind, ov, e.order
		}
	}

	return best
}

// window returns the entries that may overlap [start, end): those starting
// before end and at or after start-maxLen, since an entry that starts
// earlier ends before start.
func (idx statementKindIndex) window(start, end int) []statementKindEntry {
	byStart := func(e statementKindEntry, t int) int { return cmp.Compare(e.start, t) }
	lo, _ := slices.BinarySearchFunc(idx.entries, start-idx.maxLen, byStart)
	hi, _ := slices.BinarySearchFunc(idx.entries, end, byStart)

	return idx.entries[lo:max(lo, hi)]
}

// boundsMemo holds a snapshot's statement bounds once computed. Inline
// completion asks for them on every request, and splitting a long document
// costs more than the rest of the request.
type boundsMemo struct {
	once   sync.Once
	bounds [][2]int
}

// statementBounds returns the byte bounds of the document's top-level
// statements, in the order and with the indexes bqpls/statements uses. The
// result is shared by every caller with the same snapshot, which must not
// modify it.
func statementBounds(snap *DocumentSnapshot) [][2]int {
	if snap == nil || snap.Text == "" {
		return nil
	}

	if m := snap.bounds; m != nil {
		m.once.Do(func() { m.bounds = syntax.StatementBounds(snap.Text, snap.Tokens) })

		return m.bounds
	}

	return syntax.StatementBounds(snap.Text, snap.Tokens)
}

func classifyFlatASTStatement(flat *sqlir.FlatAST) StatementKind {
	if flat == nil || len(flat.Nodes) == 0 {
		return StatementKindOther
	}

	return classifyFlatASTStatementNode(flat, 0)
}

func classifyFlatASTStatementNode(flat *sqlir.FlatAST, nodeID uint32) StatementKind {
	if nodeID == sqlir.InvalidNode || int(nodeID) >= len(flat.Nodes) {
		return StatementKindOther
	}

	if flat.Kind(nodeID) == googlesql.ASTNodeKindAstHintedStatement {
		for c := flat.Nodes[nodeID].FirstChild; c != sqlir.InvalidNode; c = flat.Nodes[c].NextSibling {
			if flat.Kind(c) != googlesql.ASTNodeKindAstHint {
				nodeID = c
				break
			}
		}
	}

	if kind, ok := classifyFlatQueryOrPipeStatement(flat, nodeID); ok {
		return kind
	}

	kind := flat.Kind(nodeID)
	switch kind {
	case googlesql.ASTNodeKindAstInsertStatement,
		googlesql.ASTNodeKindAstUpdateStatement,
		googlesql.ASTNodeKindAstDeleteStatement,
		googlesql.ASTNodeKindAstMergeStatement,
		googlesql.ASTNodeKindAstTruncateStatement:
		return StatementKindDML
	case googlesql.ASTNodeKindAstCallStatement:
		return StatementKindCall
	case googlesql.ASTNodeKindAstExportDataStatement,
		googlesql.ASTNodeKindAstExportModelStatement,
		googlesql.ASTNodeKindAstExportMetadataStatement:
		return StatementKindExport
	case googlesql.ASTNodeKindAstAuxLoadDataStatement:
		return StatementKindLoad
	case googlesql.ASTNodeKindAstGrantStatement,
		googlesql.ASTNodeKindAstRevokeStatement,
		googlesql.ASTNodeKindAstRenameStatement,
		googlesql.ASTNodeKindAstUndropStatement:
		return StatementKindDDL
	case googlesql.ASTNodeKindAstBeginStatement,
		googlesql.ASTNodeKindAstCommitStatement,
		googlesql.ASTNodeKindAstRollbackStatement,
		googlesql.ASTNodeKindAstExecuteImmediateStatement:
		return StatementKindScript
	default:
	}

	if sqlir.IsDDLStatementKind(kind) {
		return StatementKindDDL
	}

	if sqlir.IsScriptStatementKind(kind) {
		return StatementKindScript
	}

	return StatementKindOther
}

func classifyFlatQueryOrPipeStatement(flat *sqlir.FlatAST, nodeID uint32) (StatementKind, bool) {
	switch flat.Kind(nodeID) {
	case googlesql.ASTNodeKindAstQueryStatement:
		if q := flat.ChildByKind(nodeID, googlesql.ASTNodeKindAstQuery); q != sqlir.InvalidNode {
			if sinkKind, ok := classifyFlatTrailingPipeSink(flat, q); ok {
				return sinkKind, true
			}
		}

		return StatementKindQuery, true
	case googlesql.ASTNodeKindAstStatementWithPipeOperators:
		return classifyFlatPipeWrappedStatement(flat, nodeID), true
	case googlesql.ASTNodeKindAstSubpipelineStatement:
		if sub := flat.ChildByKind(nodeID, googlesql.ASTNodeKindAstSubpipeline); sub != sqlir.InvalidNode {
			if sinkKind, ok := classifyFlatTrailingPipeSink(flat, sub); ok {
				return sinkKind, true
			}
		}

		return StatementKindQuery, true
	default:
		return "", false
	}
}

func classifyFlatPipeWrappedStatement(flat *sqlir.FlatAST, nodeID uint32) StatementKind {
	if suffix := flat.ChildByKind(nodeID, googlesql.ASTNodeKindAstSubpipelineStatement); suffix != sqlir.InvalidNode {
		if sub := flat.ChildByKind(suffix, googlesql.ASTNodeKindAstSubpipeline); sub != sqlir.InvalidNode {
			if sinkKind, ok := classifyFlatTrailingPipeSink(flat, sub); ok {
				return sinkKind
			}
		}
	}

	for c := flat.Nodes[nodeID].FirstChild; c != sqlir.InvalidNode; c = flat.Nodes[c].NextSibling {
		if flat.Kind(c) != googlesql.ASTNodeKindAstSubpipelineStatement {
			return classifyFlatASTStatementNode(flat, c)
		}
	}

	return StatementKindQuery
}

func classifyFlatTrailingPipeSink(flat *sqlir.FlatAST, parent uint32) (StatementKind, bool) {
	if parent == sqlir.InvalidNode || int(parent) >= len(flat.Nodes) {
		return "", false
	}

	lastPipe := sqlir.InvalidNode
	for c := flat.Nodes[parent].FirstChild; c != sqlir.InvalidNode; c = flat.Nodes[c].NextSibling {
		if sqlir.IsPipeOperatorKind(flat.Kind(c)) {
			lastPipe = c
		}
	}

	if lastPipe == sqlir.InvalidNode {
		return "", false
	}

	switch flat.Kind(lastPipe) {
	case googlesql.ASTNodeKindAstPipeInsert:
		return StatementKindDML, true
	case googlesql.ASTNodeKindAstPipeCreateTable:
		return StatementKindDDL, true
	case googlesql.ASTNodeKindAstPipeExportData:
		return StatementKindExport, true
	case googlesql.ASTNodeKindAstPipeAssert,
		googlesql.ASTNodeKindAstPipeDescribe,
		googlesql.ASTNodeKindAstPipeStaticDescribe:
		return StatementKindOther, true
	default:
		return "", false
	}
}

func classifyStatementFromTokens(src string, tokens []syntax.Token, start, end int) StatementKind {
	startIdx := syntax.FirstTokenAtOrAfter(tokens, start)
	endIdx := syntax.LastTokenEndingAtOrBefore(tokens, end)
	if startIdx < 0 || endIdx < startIdx {
		return StatementKindOther
	}

	i := skipLeadingStatementPrefixes(src, tokens, startIdx, endIdx)
	if i > endIdx {
		return StatementKindOther
	}

	tok := tokens[i]
	if tok.Kind == syntax.TokenPunct && src[tok.Start] == '(' {
		return StatementKindQuery
	}

	if tok.Kind != syntax.TokenIdent {
		return StatementKindOther
	}

	return classifyLeadingKeyword(src, tokens, i, endIdx)
}

func skipLeadingStatementPrefixes(src string, tokens []syntax.Token, startIdx, endIdx int) int {
	for i := startIdx; i <= endIdx; {
		tok := tokens[i]
		if tok.IsTrivia() || tok.Mode != syntax.ModeSQL {
			i++
			continue
		}

		// Skip leading statement hint @{ ... }.
		if tok.Kind == syntax.TokenPunct && src[tok.Start] == '@' {
			next := nextSQLTokenIndex(tokens, i+1, endIdx)
			if next <= endIdx && tokens[next].Kind == syntax.TokenPunct && src[tokens[next].Start] == '{' {
				i = skipBalancedBraces(src, tokens, next, endIdx) + 1
				continue
			}
		}

		// Skip leading block label (e.g., my_loop: LOOP ...).
		if tok.Kind == syntax.TokenIdent || tok.Kind == syntax.TokenBacktickIdent {
			next := nextSQLTokenIndex(tokens, i+1, endIdx)
			if next <= endIdx && tokens[next].Kind == syntax.TokenPunct && src[tokens[next].Start] == ':' {
				i = next + 1
				continue
			}
		}

		return i
	}

	return endIdx + 1
}

func nextSQLTokenIndex(tokens []syntax.Token, from, endIdx int) int {
	for i := from; i <= endIdx; i++ {
		if !tokens[i].IsTrivia() && tokens[i].Mode == syntax.ModeSQL {
			return i
		}
	}

	return endIdx + 1
}

func skipBalancedBraces(src string, tokens []syntax.Token, openIdx, endIdx int) int {
	depth := 0
	for i := openIdx; i <= endIdx; i++ {
		tok := tokens[i]
		if tok.Mode != syntax.ModeSQL || tok.Kind != syntax.TokenPunct {
			continue
		}

		switch src[tok.Start] {
		case '{':
			depth++
		case '}':
			depth--
			if depth <= 0 {
				return i
			}
		}
	}

	return endIdx
}

func classifyLeadingKeyword(src string, tokens []syntax.Token, idx, endIdx int) StatementKind {
	upper := strings.ToUpper(tokens[idx].Text(src))
	switch upper {
	case "SELECT", "WITH", "FROM", "VALUES", "TABLE":
		return StatementKindQuery
	case "INSERT", "UPDATE", "DELETE", "MERGE", "TRUNCATE":
		return StatementKindDML
	case "CREATE", "ALTER", "DROP", "UNDROP", "RENAME", "GRANT", "REVOKE":
		return StatementKindDDL
	case "SET":
		next := nextSQLTokenIndex(tokens, idx+1, endIdx)
		if next <= endIdx && tokens[next].Kind == syntax.TokenIdent &&
			strings.EqualFold(tokens[next].Text(src), "TRANSACTION") {
			return StatementKindOther
		}

		return StatementKindScript
	case "DECLARE", "BEGIN", "IF", "CASE", "LOOP", "WHILE", "REPEAT", "FOR",
		"EXECUTE", "RAISE", "RETURN", "BREAK", "LEAVE", "CONTINUE", "ITERATE",
		"COMMIT", "ROLLBACK":
		return StatementKindScript
	case "CALL":
		return StatementKindCall
	case "EXPORT":
		return StatementKindExport
	case "LOAD":
		return StatementKindLoad
	default:
		return StatementKindOther
	}
}
