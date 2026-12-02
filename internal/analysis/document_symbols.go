package analysis

import (
	"context"
	"runtime"
	"sort"
	"strings"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/internal/syntax"
	"github.com/paulourio/bqlang/internal/wasm"
)

// Walking a statement's AST for its outline crosses into WASM once per
// node, so walking every statement on each documentSymbol request made the
// outline the largest per-keystroke cost of a long document. The walk only
// depends on the statement text, so each AST cache entry keeps its outline
// in statement-local byte offsets and a request only maps those offsets to
// the document. The outline lives in the AST cache entry, which the
// statement caches already bound and evict.

// stmtSymbolShape selects how a stmtSymbol becomes DocumentSymbols.
type stmtSymbolShape uint8

const (
	// stmtSymbolNamed is a named symbol. When its full or name span does
	// not map to the document, its children take its place.
	stmtSymbolNamed stmtSymbolShape = iota
	// stmtSymbolVarDecl is a DECLARE: one symbol per variable, each with
	// the whole declaration as its range.
	stmtSymbolVarDecl
	// stmtSymbolBlock is an unlabeled BEGIN...END, shown only when it has
	// children.
	stmtSymbolBlock
)

// localSpan is a statement-local byte span; ok is false when the AST node
// had no usable range.
type localSpan struct {
	start, end int
	ok         bool
}

func astLocalSpan(n googlesql.ASTNode) localSpan {
	s, e, ok := astNodeByteRange(n)
	if !ok || s >= e {
		return localSpan{}
	}

	return localSpan{start: s, end: e, ok: true}
}

// stmtSymbol is one outline entry of a statement before it is placed in a
// document.
type stmtSymbol struct {
	shape    stmtSymbolShape
	name     string
	detail   string
	kind     SymbolKind
	full     localSpan
	sel      localSpan
	vars     []stmtSymbolVar
	children []stmtSymbol
}

type stmtSymbolVar struct {
	name string
	sel  localSpan
}

// DocumentSymbols returns a hierarchical outline of symbols in uri.
func (e *Engine) DocumentSymbols(ctx context.Context, uri string) ([]DocumentSymbol, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	snap, err := e.Snapshot(uri)
	if err != nil {
		return nil, err
	}

	return snap.DocumentSymbols(ctx)
}

// DocumentSymbols returns a hierarchical outline of symbols in this snapshot.
func (s *Snapshot) DocumentSymbols(ctx context.Context) ([]DocumentSymbol, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if !s.valid() {
		return nil, ErrDocumentNotOpen
	}

	e := s.engine
	entry := s.entry
	snap := s.snap

	entry.mu.Lock()
	defer entry.mu.Unlock()

	symbols := make([]DocumentSymbol, 0)
	symbols = append(symbols, collectJinjaDocSymbols(snap)...)

	for _, st := range snap.Statements {
		if st.ParseErr == nil && (!isNilNode(st.ASTStmt) || (st.astEntry != nil && (st.astEntry.symbolsDone || st.astEntry.parsedOK))) {
			symbols = append(symbols, placeStmtSymbols(snap, st, e.statementSymbolsLocked(st))...)
		}
	}

	sort.Slice(symbols, func(i, j int) bool {
		return posLess(symbols[i].Range.Start, symbols[j].Range.Start)
	})

	return symbols, nil
}

// statementSymbolsLocked returns the outline of st, walking its AST only
// the first time its AST cache entry is asked. When st's WASM parse handle was
// unpinned to honor maxPinnedWASMHandlesPerDoc, it re-parses st.SQL ephemerally
// and reclaims the C++ arena outside the WASM lock. The caller holds entry.mu,
// which guards the cache entry.
func (e *Engine) statementSymbolsLocked(st *AnalyzedStatement) []stmtSymbol {
	c := st.astEntry
	if c != nil && c.symbolsDone {
		return c.symbols
	}

	e.symbolWalks.Add(1)

	var (
		syms      []stmtSymbol
		reparsed  bool
		reparseSz int
	)
	wasm.WithLock(func() {
		astStmt := st.ASTStmt
		var tmpOut *googlesql.ParserOutput
		if isNilNode(astStmt) {
			tmpOut, astStmt, _ = e.parseSingleStatementWASM(st.SQL)
			reparsed = true
			reparseSz = len(st.SQL)
		}
		if !isNilNode(astStmt) {
			syms = collectStmtSymbols(astStmt)
		}
		runtime.KeepAlive(tmpOut)
	})
	if reparsed {
		wasm.MaybeReclaim(reparseSz)
	}

	if c != nil {
		c.symbols = syms
		c.symbolsDone = true
	}

	return syms
}

func collectJinjaDocSymbols(snap *DocumentSnapshot) []DocumentSymbol {
	var out []DocumentSymbol
	for _, sym := range scanJinjaSymbols(snap.Text, snap.Tokens) {
		if sym.kindLabel == "for" {
			continue
		}

		out = append(out, DocumentSymbol{
			Name:           sym.name,
			Detail:         "jinja " + sym.kindLabel,
			Kind:           sym.kind,
			Range:          snap.LineIndex.RangeAt(sym.fullStart, sym.fullEnd),
			SelectionRange: snap.LineIndex.RangeAt(sym.nameStart, sym.nameEnd),
		})
	}

	return out
}

func collectStmtSymbols(n googlesql.ASTNode) []stmtSymbol {
	if isNilNode(n) {
		return nil
	}

	switch node := n.(type) {
	case *googlesql.ASTCreateTableStatement:
		nm, _ := node.Name()
		q, _ := node.Query()
		return namedStmtSymbol(node, nm, "TABLE", SymbolKindClass, collectStmtSymbols(q))
	case *googlesql.ASTCreateViewStatement:
		nm, _ := node.Name()
		q, _ := node.Query()
		return namedStmtSymbol(node, nm, "VIEW", SymbolKindInterface, collectStmtSymbols(q))
	case *googlesql.ASTCreateFunctionStatement:
		fd, _ := node.FunctionDeclaration()
		var nm *googlesql.ASTPathExpression
		if !isNilNode(fd) {
			nm, _ = fd.Name()
		}
		return namedStmtSymbol(node, nm, "FUNCTION", SymbolKindFunction, nil)
	case *googlesql.ASTCreateProcedureStatement:
		nm, _ := node.Name()
		body, _ := node.Body()
		return namedStmtSymbol(node, nm, "PROCEDURE", SymbolKindFunction, collectStmtSymbols(body))
	case *googlesql.ASTVariableDeclaration:
		return varDeclStmtSymbols(node)
	case *googlesql.ASTBeginEndBlock:
		return beginEndStmtSymbols(node)
	case *googlesql.ASTQuery:
		return queryCTEStmtSymbols(node)
	case *googlesql.ASTStatementWithPipeOperators:
		inner, _ := node.Statement()
		return collectStmtSymbols(inner)
	default:
		return childrenStmtSymbols(n)
	}
}

func namedStmtSymbol(
	fullNode googlesql.ASTNode,
	nameNode googlesql.ASTNode,
	detail string,
	kind SymbolKind,
	children []stmtSymbol,
) []stmtSymbol {
	if isNilNode(nameNode) {
		return children
	}

	name := extractNodeName(nameNode)
	if name == "" {
		return children
	}

	return []stmtSymbol{{
		shape:    stmtSymbolNamed,
		name:     name,
		detail:   detail,
		kind:     kind,
		full:     astLocalSpan(fullNode),
		sel:      astLocalSpan(nameNode),
		children: children,
	}}
}

func varDeclStmtSymbols(decl *googlesql.ASTVariableDeclaration) []stmtSymbol {
	vl, _ := decl.VariableList()
	if isNilNode(vl) {
		return nil
	}

	full := astLocalSpan(decl)
	if !full.ok {
		return nil
	}

	var vars []stmtSymbolVar
	n := astNumChildren(vl)
	for i := range n {
		id, ok := astChild(vl, i).(*googlesql.ASTIdentifier)
		if !ok || isNilNode(id) {
			continue
		}

		name, _ := id.GetAsString()
		sel := astLocalSpan(id)
		if name != "" && sel.ok {
			vars = append(vars, stmtSymbolVar{name: name, sel: sel})
		}
	}

	if len(vars) == 0 {
		return nil
	}

	return []stmtSymbol{{shape: stmtSymbolVarDecl, full: full, vars: vars}}
}

func beginEndStmtSymbols(blk *googlesql.ASTBeginEndBlock) []stmtSymbol {
	sl, _ := blk.StatementListNode()
	children := childrenStmtSymbols(sl)

	hl, _ := blk.HandlerList()
	children = append(children, childrenStmtSymbols(hl)...)

	label, _ := blk.Label()
	if !isNilNode(label) {
		if id, _ := label.Name(); !isNilNode(id) {
			return namedStmtSymbol(blk, id, "BEGIN...END", SymbolKindNamespace, children)
		}
	}

	if len(children) == 0 {
		return nil
	}

	return []stmtSymbol{{shape: stmtSymbolBlock, full: astLocalSpan(blk), children: children}}
}

func queryCTEStmtSymbols(q *googlesql.ASTQuery) []stmtSymbol {
	var out []stmtSymbol
	wc, _ := q.WithClause()
	if !isNilNode(wc) {
		n := astNumChildren(wc)
		for i := range n {
			entry, ok := astChild(wc, i).(*googlesql.ASTWithClauseEntry)
			if !ok || isNilNode(entry) {
				continue
			}

			aq, _ := entry.AliasedQuery()
			if isNilNode(aq) {
				continue
			}

			al, _ := aq.Alias()
			subQ, _ := aq.Query()
			out = append(out, namedStmtSymbol(aq, al, "CTE", SymbolKindStruct, collectStmtSymbols(subQ))...)
		}
	}

	qe, _ := q.QueryExpr()
	out = append(out, childrenStmtSymbols(qe)...)

	return out
}

func childrenStmtSymbols(n googlesql.ASTNode) []stmtSymbol {
	if isNilNode(n) {
		return nil
	}

	var out []stmtSymbol
	num := astNumChildren(n)
	for i := range num {
		out = append(out, collectStmtSymbols(astChild(n, i))...)
	}

	return out
}

func extractNodeName(n googlesql.ASTNode) string {
	switch v := n.(type) {
	case *googlesql.ASTIdentifier:
		s, _ := v.GetAsString()
		return s
	case *googlesql.ASTPathExpression:
		parts, _ := v.ToIdentifierVector()
		return strings.Join(parts, ".")
	default:
		return ""
	}
}

// placeStmtSymbols maps a statement's outline to document ranges. An entry
// whose span does not map to the original text (it lies in a Jinja
// expansion) is dropped, and a named entry's children take its place.
func placeStmtSymbols(snap *DocumentSnapshot, st *AnalyzedStatement, syms []stmtSymbol) []DocumentSymbol {
	var out []DocumentSymbol
	for i := range syms {
		out = append(out, placeStmtSymbol(snap, st, &syms[i])...)
	}

	return out
}

func placeStmtSymbol(snap *DocumentSnapshot, st *AnalyzedStatement, sym *stmtSymbol) []DocumentSymbol {
	switch sym.shape {
	case stmtSymbolVarDecl:
		fullRange, ok := placeLocalSpan(snap, st, sym.full)
		if !ok {
			return nil
		}

		var out []DocumentSymbol
		for _, v := range sym.vars {
			if selRange, okSel := placeLocalSpan(snap, st, v.sel); okSel {
				out = append(out, DocumentSymbol{
					Name:           v.name,
					Detail:         "DECLARE",
					Kind:           SymbolKindVariable,
					Range:          fullRange,
					SelectionRange: selRange,
				})
			}
		}

		return out
	case stmtSymbolBlock:
		children := placeStmtSymbols(snap, st, sym.children)
		if len(children) == 0 {
			return nil
		}

		fullRange, ok := placeLocalSpan(snap, st, sym.full)
		if !ok {
			return children
		}

		return []DocumentSymbol{{
			Name:           "BEGIN...END",
			Kind:           SymbolKindNamespace,
			Range:          fullRange,
			SelectionRange: fullRange,
			Children:       children,
		}}
	default:
		children := placeStmtSymbols(snap, st, sym.children)
		fullRange, okFull := placeLocalSpan(snap, st, sym.full)
		selRange, okSel := placeLocalSpan(snap, st, sym.sel)
		if !okFull || !okSel {
			return children
		}

		return []DocumentSymbol{{
			Name:           sym.name,
			Detail:         sym.detail,
			Kind:           sym.kind,
			Range:          fullRange,
			SelectionRange: selRange,
			Children:       children,
		}}
	}
}

func placeLocalSpan(snap *DocumentSnapshot, st *AnalyzedStatement, sp localSpan) (syntax.Range, bool) {
	if !sp.ok {
		return syntax.Range{}, false
	}

	os, oe, mapped := shadowSpanToOrig(snap.Projected.OffsetMap, st.ShadowSpan.Start+sp.start, st.ShadowSpan.Start+sp.end)
	if !mapped {
		return syntax.Range{}, false
	}

	return snap.LineIndex.RangeAt(os, oe), true
}
