package analysis

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"unsafe"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/internal/sqlir"
	"github.com/paulourio/bqlang/internal/syntax"
)

// Walking a statement's FlatAST for its outline is pure Go (zero WASM FFI
// crossings) and depends only on the statement text, so each AST cache entry
// keeps its outline in statement-local byte offsets and a request only maps
// those offsets to the document. Because FlatAST remains resident past
// maxPinnedWASMHandlesPerDoc / maxPinnedWASMSQLBytesPerDoc, outlines stay
// complete on large documents without re-parsing.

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

func flatLocalSpan(flat *sqlir.FlatAST, id uint32) localSpan {
	s, e, ok := flat.NodeSpan(id)
	if !ok {
		return localSpan{}
	}

	return localSpan{start: s, end: e, ok: true}
}

// stmtSymbol is one outline entry of a statement before it is placed in a
// document.
type stmtSymbol struct {
	shape    stmtSymbolShape
	ownsName bool // Joined path names have their own backing storage.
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

	entry, snap, err := e.ensureSnapshot(uri)
	if err != nil {
		return nil, err
	}

	s := Snapshot{engine: e, entry: entry, snap: snap}

	return s.DocumentSymbols(ctx)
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

	symbols := make([]DocumentSymbol, 0)
	if snap.TriggerMask.Has(syntax.MaskHasJinja) {
		symbols = append(symbols, collectJinjaDocSymbols(snap)...)
	}

	entry.mu.Lock()
	before := entry.astCacheBytes
	for _, st := range snap.Statements {
		if st.ParseErr == nil && (st.FlatAST != nil || (st.astEntry != nil && st.astEntry.symbolsDone)) {
			if syms := e.statementSymbolsLocked(entry, st); len(syms) > 0 {
				symbols = append(symbols, placeStmtSymbols(snap, st, syms)...)
			}
		}
	}
	grew := entry.astCacheBytes != before
	if grew {
		e.refreshEntryRetainedBytesLocked(entry)
	}
	entry.mu.Unlock()
	if grew {
		e.enforceRetainedCacheBudget(entry.uri)
	}

	if len(symbols) > 1 {
		slices.SortFunc(symbols, func(a, b DocumentSymbol) int {
			return cmp.Or(
				cmp.Compare(a.Range.Start.Line, b.Range.Start.Line),
				cmp.Compare(a.Range.Start.Character, b.Range.Start.Character),
			)
		})
	}

	return symbols, nil
}

// statementSymbolsLocked returns the outline of st, walking its pure-Go FlatAST
// once per active AST cache entry. The caller holds entry.mu,
// and the walk performs no WASM FFI crossings.
func (e *Engine) statementSymbolsLocked(entry *docEntry, st *AnalyzedStatement) []stmtSymbol {
	c := st.astEntry
	if c != nil && c.symbolsDone {
		return c.symbols
	}

	e.symbolWalks.Add(1)

	var syms []stmtSymbol
	if st.FlatAST != nil && len(st.FlatAST.Nodes) > 0 {
		syms = collectFlatStmtSymbols(st.FlatAST, 0)
	}

	// A held snapshot can outlive a cache pass or even a same-hash
	// reparse. Never grow the idle or detached cache on its behalf.
	if c != nil && c.lastPass == entry.passSeq && entry.astCache[st.Hash] == c {
		size := outlineBytes(syms)
		c.estBytes += size
		entry.astCacheBytes += int64(size)
		c.symbols = syms
		c.symbolsDone = true
	}

	return syms
}

func outlineBytes(syms []stmtSymbol) int {
	size := cap(syms) * int(unsafe.Sizeof(stmtSymbol{}))
	for i := range syms {
		if syms[i].ownsName {
			size += len(syms[i].name)
		}
		size += cap(syms[i].vars) * int(unsafe.Sizeof(stmtSymbolVar{}))
		size += outlineBytes(syms[i].children)
	}
	return size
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

func collectFlatStmtSymbols(flat *sqlir.FlatAST, id uint32) []stmtSymbol {
	if flat == nil || id == sqlir.InvalidNode || int(id) >= len(flat.Nodes) {
		return nil
	}

	switch flat.Kind(id) {
	case googlesql.ASTNodeKindAstCreateTableStatement:
		nm := flat.ChildByKind(id, googlesql.ASTNodeKindAstPathExpression)
		q := flat.ChildByKind(id, googlesql.ASTNodeKindAstQuery)
		return namedFlatStmtSymbol(flat, id, nm, "TABLE", SymbolKindClass, collectFlatStmtSymbols(flat, q))
	case googlesql.ASTNodeKindAstCreateViewStatement:
		nm := flat.ChildByKind(id, googlesql.ASTNodeKindAstPathExpression)
		q := flat.ChildByKind(id, googlesql.ASTNodeKindAstQuery)
		return namedFlatStmtSymbol(flat, id, nm, "VIEW", SymbolKindInterface, collectFlatStmtSymbols(flat, q))
	case googlesql.ASTNodeKindAstCreateMaterializedViewStatement:
		nm := flat.ChildByKind(id, googlesql.ASTNodeKindAstPathExpression)
		q := flat.ChildByKind(id, googlesql.ASTNodeKindAstQuery)
		return namedFlatStmtSymbol(flat, id, nm, "MATERIALIZED VIEW", SymbolKindInterface, collectFlatStmtSymbols(flat, q))
	case googlesql.ASTNodeKindAstCreateFunctionStatement:
		fd := flat.ChildByKind(id, googlesql.ASTNodeKindAstFunctionDeclaration)
		nm := sqlir.InvalidNode
		if fd != sqlir.InvalidNode {
			nm = flat.ChildByKind(fd, googlesql.ASTNodeKindAstPathExpression)
		}
		return namedFlatStmtSymbol(flat, id, nm, "FUNCTION", SymbolKindFunction, nil)
	case googlesql.ASTNodeKindAstCreateTableFunctionStatement:
		fd := flat.ChildByKind(id, googlesql.ASTNodeKindAstFunctionDeclaration)
		nm := sqlir.InvalidNode
		if fd != sqlir.InvalidNode {
			nm = flat.ChildByKind(fd, googlesql.ASTNodeKindAstPathExpression)
		}
		q := flat.ChildByKind(id, googlesql.ASTNodeKindAstQuery)
		return namedFlatStmtSymbol(flat, id, nm, "TABLE FUNCTION", SymbolKindFunction, collectFlatStmtSymbols(flat, q))
	case googlesql.ASTNodeKindAstCreateProcedureStatement:
		nm := flat.ChildByKind(id, googlesql.ASTNodeKindAstPathExpression)
		body := flat.ChildByKind(id, googlesql.ASTNodeKindAstScript)
		return namedFlatStmtSymbol(flat, id, nm, "PROCEDURE", SymbolKindFunction, collectFlatStmtSymbols(flat, body))
	case googlesql.ASTNodeKindAstVariableDeclaration:
		return varDeclFlatStmtSymbols(flat, id)
	case googlesql.ASTNodeKindAstBeginEndBlock:
		return beginEndFlatStmtSymbols(flat, id)
	case googlesql.ASTNodeKindAstQuery:
		return queryCTEFlatStmtSymbols(flat, id)
	case googlesql.ASTNodeKindAstStatementWithPipeOperators:
		for c := flat.Nodes[id].FirstChild; c != sqlir.InvalidNode; c = flat.Nodes[c].NextSibling {
			if flat.Kind(c) != googlesql.ASTNodeKindAstSubpipelineStatement {
				return collectFlatStmtSymbols(flat, c)
			}
		}
		return nil
	default:
		return childrenFlatStmtSymbols(flat, id)
	}
}

func namedFlatStmtSymbol(
	flat *sqlir.FlatAST,
	fullID uint32,
	nameID uint32,
	detail string,
	kind SymbolKind,
	children []stmtSymbol,
) []stmtSymbol {
	if nameID == sqlir.InvalidNode {
		return children
	}

	name, ownsName := extractFlatNodeName(flat, nameID)
	if name == "" {
		return children
	}

	return []stmtSymbol{{
		shape:    stmtSymbolNamed,
		ownsName: ownsName,
		name:     name,
		detail:   detail,
		kind:     kind,
		full:     flatLocalSpan(flat, fullID),
		sel:      flatLocalSpan(flat, nameID),
		children: children,
	}}
}

func varDeclFlatStmtSymbols(flat *sqlir.FlatAST, declID uint32) []stmtSymbol {
	vl := flat.ChildByKind(declID, googlesql.ASTNodeKindAstIdentifierList)
	if vl == sqlir.InvalidNode {
		return nil
	}

	full := flatLocalSpan(flat, declID)
	if !full.ok {
		return nil
	}

	var vars []stmtSymbolVar
	for c := flat.Nodes[vl].FirstChild; c != sqlir.InvalidNode; c = flat.Nodes[c].NextSibling {
		if flat.Kind(c) != googlesql.ASTNodeKindAstIdentifier {
			continue
		}

		name := flat.IdentName(c)
		sel := flatLocalSpan(flat, c)
		if name != "" && sel.ok {
			vars = append(vars, stmtSymbolVar{name: name, sel: sel})
		}
	}

	if len(vars) == 0 {
		return nil
	}

	return []stmtSymbol{{shape: stmtSymbolVarDecl, full: full, vars: vars}}
}

func beginEndFlatStmtSymbols(flat *sqlir.FlatAST, blkID uint32) []stmtSymbol {
	sl := flat.ChildByKind(blkID, googlesql.ASTNodeKindAstStatementList)
	children := childrenFlatStmtSymbols(flat, sl)

	hl := flat.ChildByKind(blkID, googlesql.ASTNodeKindAstExceptionHandlerList)
	children = append(children, childrenFlatStmtSymbols(flat, hl)...)

	label := flat.ChildByKind(blkID, googlesql.ASTNodeKindAstLabel)
	if label != sqlir.InvalidNode {
		if id := flat.ChildByKind(label, googlesql.ASTNodeKindAstIdentifier); id != sqlir.InvalidNode {
			return namedFlatStmtSymbol(flat, blkID, id, "BEGIN...END", SymbolKindNamespace, children)
		}
	}

	if len(children) == 0 {
		return nil
	}

	return []stmtSymbol{{shape: stmtSymbolBlock, full: flatLocalSpan(flat, blkID), children: children}}
}

func queryCTEFlatStmtSymbols(flat *sqlir.FlatAST, qID uint32) []stmtSymbol {
	var out []stmtSymbol
	wc := flat.ChildByKind(qID, googlesql.ASTNodeKindAstWithClause)
	if wc != sqlir.InvalidNode {
		for entry := flat.Nodes[wc].FirstChild; entry != sqlir.InvalidNode; entry = flat.Nodes[entry].NextSibling {
			if flat.Kind(entry) != googlesql.ASTNodeKindAstWithClauseEntry {
				continue
			}

			aq := flat.ChildByKind(entry, googlesql.ASTNodeKindAstAliasedQuery)
			if aq == sqlir.InvalidNode {
				continue
			}

			al := flat.ChildByKind(aq, googlesql.ASTNodeKindAstIdentifier)
			subQ := flat.ChildByKind(aq, googlesql.ASTNodeKindAstQuery)
			out = append(out, namedFlatStmtSymbol(flat, aq, al, "CTE", SymbolKindStruct, collectFlatStmtSymbols(flat, subQ))...)
		}
	}

	for c := flat.Nodes[qID].FirstChild; c != sqlir.InvalidNode; c = flat.Nodes[c].NextSibling {
		if c == wc {
			continue
		}
		out = append(out, childrenFlatStmtSymbols(flat, c)...)
	}

	return out
}

func childrenFlatStmtSymbols(flat *sqlir.FlatAST, id uint32) []stmtSymbol {
	if id == sqlir.InvalidNode || int(id) >= len(flat.Nodes) {
		return nil
	}

	var out []stmtSymbol
	for c := flat.Nodes[id].FirstChild; c != sqlir.InvalidNode; c = flat.Nodes[c].NextSibling {
		out = append(out, collectFlatStmtSymbols(flat, c)...)
	}

	return out
}

func extractFlatNodeName(flat *sqlir.FlatAST, id uint32) (name string, owned bool) {
	switch flat.Kind(id) {
	case googlesql.ASTNodeKindAstIdentifier:
		return flat.IdentName(id), false
	case googlesql.ASTNodeKindAstPathExpression:
		parts := flat.PathParts(id)
		return strings.Join(parts, "."), len(parts) > 1
	default:
		return "", false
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
