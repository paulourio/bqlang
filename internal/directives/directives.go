package directives

import (
	"math"
	"strings"

	"github.com/paulourio/bqlang/internal/syntax"
)

// Scope describes where a `-- bqlang:` directive sits relative to top-level statements.
type Scope uint8

const (
	// ScopeFileHeader applies to the entire file from the leading comment block.
	ScopeFileHeader Scope = iota + 1
	// ScopeFileFooter applies to the entire file from the trailing comment block.
	ScopeFileFooter
	// ScopeStatement applies only to the immediately following top-level statement.
	ScopeStatement
	// ScopeDetached sits between statements with at least one blank line after it.
	ScopeDetached
	// ScopeInsideStatement sits inside the byte span of a top-level statement.
	ScopeInsideStatement
	// ScopeInline shares a line with non-comment tokens.
	ScopeInline
)

// Kind classifies a parsed `-- bqlang:` directive.
type Kind uint8

const (
	// KindInvalid marks a malformed or unrecognized directive.
	KindInvalid Kind = iota
	// KindSettings carries one or more `key = value` configuration overrides.
	KindSettings
	// KindFormatSkip skips formatting for the file (header/footer) or statement.
	KindFormatSkip
	// KindFormatOff opens an unformatted statement-level region.
	KindFormatOff
	// KindFormatOn closes an unformatted statement-level region.
	KindFormatOn
	// KindLintSkip mirrors `-- bqlint: skip`.
	KindLintSkip
	// KindLintIgnore mirrors `-- bqlint: ignore=...`.
	KindLintIgnore
	// KindLintDisable mirrors `-- bqlint: disable=...`.
	KindLintDisable
	// KindLintEnable mirrors `-- bqlint: enable=...`.
	KindLintEnable
	// KindLintIgnoreNext mirrors `-- bqlint: ignore-next-line` / `disable-next-line`.
	KindLintIgnoreNext
)

// Setting is one parsed `key = value` configuration override inside a directive.
type Setting struct {
	Key       string
	KeySpan   syntax.ByteSpan
	RawValue  string
	ValueSpan syntax.ByteSpan
	Value     any
	Quoted    bool
}

// Problem records a syntactic or placement error found while parsing directives.
type Problem struct {
	Span    syntax.ByteSpan
	Message string
}

// Directive represents one parsed `-- bqlang:` comment directive.
type Directive struct {
	Kind            Kind
	Scope           Scope
	StmtIndex       int
	Line            int
	CommentSpan     syntax.ByteSpan
	PrefixSpan      syntax.ByteSpan
	VerbSpan        syntax.ByteSpan
	ArgSpan         syntax.ByteSpan
	ArgText         string
	Settings        []Setting
	BlockStartLine  int
	BlockEndLine    int
	SeparatedHeader bool
}

// FormatOffRange records a statement-level `format off` .. `format on` region.
type FormatOffRange struct {
	StartLine int
	EndLine   int
	StartByte int
	EndByte   int
	OnEndByte int
	Closed    bool
}

// Index holds all `-- bqlang:` directives parsed from one SQL source file.
type Index struct {
	Directives               []Directive
	Problems                 []Problem
	FormatSkipFile           bool
	FormatOffRanges          []FormatOffRange
	StmtFormatSkip           map[int]bool
	StmtHasDirective         map[int]bool
	Stmt0SeparatedFromHeader bool
	Stmt0DirectiveBlockStart int
	FileSettings             []Setting
	StmtSettings             map[int][]Setting
}

// HasAny reports whether any directive or parse problem was found.
func (idx *Index) HasAny() bool {
	return idx != nil && (len(idx.Directives) > 0 || len(idx.Problems) > 0)
}

// IsStatementSkipped reports whether top-level statement stmtIndex (with byte
// range [start, end)) is skipped by a whole-file skip, statement skip, or
// active `format off` region.
func (idx *Index) IsStatementSkipped(stmtIndex, start, end int) bool {
	if idx == nil {
		return false
	}

	if idx.FormatSkipFile || idx.StmtFormatSkip[stmtIndex] {
		return true
	}

	for _, r := range idx.FormatOffRanges {
		if start >= r.StartByte && end <= r.EndByte {
			return true
		}
	}

	return false
}

// ParseSource scans src and parses all `-- bqlang:` directives.
// When src contains no `bqlang:` marker, it returns an empty Index immediately.
func ParseSource(src string) *Index {
	if src == "" || !syntax.ContainsDirectiveMarker(src) {
		return &Index{Stmt0DirectiveBlockStart: -1}
	}

	tokens, mask := syntax.ScanWithFlags(src)
	li := syntax.NewLineIndex(src)
	stmts := syntax.SplitStatements(src, tokens)

	return Parse(src, tokens, mask, li, stmts)
}

// Parse parses all `-- bqlang:` directives from already-scanned tokens.
// When !mask.Has(syntax.MaskHasDirective), it returns an empty Index in O(1).
func Parse(
	src string,
	tokens []syntax.Token,
	mask syntax.TokenTriggerMask,
	li *syntax.LineIndex,
	stmts []syntax.StatementSpan,
) *Index {
	idx := &Index{Stmt0DirectiveBlockStart: -1}
	if src == "" || !mask.Has(syntax.MaskHasDirective) {
		return idx
	}

	if li == nil {
		li = syntax.NewLineIndex(src)
	}

	if tokens == nil {
		tokens, _ = syntax.ScanWithFlags(src)
	}

	if stmts == nil {
		stmts = syntax.SplitStatements(src, tokens)
	}

	blocks := buildStandaloneCommentBlocks(src, tokens, li)
	tokToBlock := mapTokensToBlocks(blocks)
	stmtLines := buildStmtLineSpans(li, stmts)

	for tokIdx, tok := range tokens {
		if tok.Kind != syntax.TokenComment && tok.Kind != syntax.TokenJinjaComment {
			continue
		}

		raw := tok.Text(src)
		if !syntax.ContainsDirectiveMarker(raw) {
			continue
		}

		body, bodyStart := stripCommentDelimiters(raw, tok)
		if body == "" {
			continue
		}

		dir, probs, ok := parseDirectiveBody(body, bodyStart, tok, li)
		if !ok {
			continue
		}

		classifyPlacement(&dir, tokIdx, tok, blocks, tokToBlock, stmts, stmtLines, li)
		idx.Directives = append(idx.Directives, dir)
		idx.Problems = append(idx.Problems, probs...)
	}

	idx.finalize(len(src))

	return idx
}

type commentBlock struct {
	startTokIdx int
	endTokIdx   int
	startByte   int
	endByte     int
	startLine   int
	endLine     int
}

type stmtLineSpan struct {
	startLine int
	endLine   int
	startByte int
	endByte   int
}

func buildStmtLineSpans(li *syntax.LineIndex, stmts []syntax.StatementSpan) []stmtLineSpan {
	out := make([]stmtLineSpan, len(stmts))
	for i, sp := range stmts {
		endOff := max(sp.End-1, sp.Start)
		out[i] = stmtLineSpan{
			startLine: li.PositionAt(sp.Start).Line,
			endLine:   li.PositionAt(endOff).Line,
			startByte: sp.Start,
			endByte:   sp.End,
		}
	}

	return out
}

func buildStandaloneCommentBlocks(src string, tokens []syntax.Token, li *syntax.LineIndex) []commentBlock {
	var blocks []commentBlock

	for i, tok := range tokens {
		if tok.Kind != syntax.TokenComment && tok.Kind != syntax.TokenJinjaComment {
			continue
		}

		startLine, endLine, standalone := standaloneCommentLines(src, li, tok)
		if !standalone {
			continue
		}

		if n := len(blocks); n > 0 && startLine <= blocks[n-1].endLine+1 &&
			onlyTriviaBetween(tokens, blocks[n-1].endTokIdx, i) {
			blocks[n-1].endTokIdx = i
			blocks[n-1].endByte = int(tok.End)
			blocks[n-1].endLine = endLine

			continue
		}

		blocks = append(blocks, commentBlock{
			startTokIdx: i,
			endTokIdx:   i,
			startByte:   int(tok.Start),
			endByte:     int(tok.End),
			startLine:   startLine,
			endLine:     endLine,
		})
	}

	return blocks
}

func mapTokensToBlocks(blocks []commentBlock) map[int]int {
	if len(blocks) == 0 {
		return nil
	}

	m := make(map[int]int, len(blocks)*2)
	for bi, b := range blocks {
		for ti := b.startTokIdx; ti <= b.endTokIdx; ti++ {
			m[ti] = bi
		}
	}

	return m
}

func onlyTriviaBetween(tokens []syntax.Token, prevIdx, nextIdx int) bool {
	for i := prevIdx + 1; i < nextIdx; i++ {
		if !tokens[i].IsTrivia() {
			return false
		}
	}

	return true
}

func standaloneCommentLines(src string, li *syntax.LineIndex, tok syntax.Token) (int, int, bool) {
	startLine := li.PositionAt(int(tok.Start)).Line
	endOff := max(int(tok.End)-1, int(tok.Start))
	endLine := li.PositionAt(endOff).Line

	lineStart := li.LineStart(startLine)
	for i := lineStart; i < int(tok.Start); i++ {
		if src[i] != ' ' && src[i] != '\t' {
			return 0, 0, false
		}
	}

	lineEnd := li.LineEnd(endLine)
	for i := int(tok.End); i < lineEnd; i++ {
		if src[i] != ' ' && src[i] != '\t' {
			return 0, 0, false
		}
	}

	return startLine, endLine, true
}

func classifyPlacement(
	dir *Directive,
	tokIdx int,
	tok syntax.Token,
	blocks []commentBlock,
	tokToBlock map[int]int,
	stmts []syntax.StatementSpan,
	stmtLines []stmtLineSpan,
	li *syntax.LineIndex,
) {
	dir.StmtIndex = -1
	dir.BlockStartLine = -1
	dir.BlockEndLine = -1

	bi, ok := tokToBlock[tokIdx]
	if !ok {
		dir.Scope = ScopeInline
		dir.StmtIndex = enclosingStatement(tok, stmts)

		return
	}

	blk := blocks[bi]
	dir.BlockStartLine = blk.startLine
	dir.BlockEndLine = blk.endLine

	if len(stmts) == 0 {
		dir.Scope = ScopeFileHeader

		return
	}

	if si := enclosingStatement(tok, stmts); si >= 0 {
		dir.Scope = ScopeInsideStatement
		dir.StmtIndex = si

		return
	}

	nextIdx := firstStatementAfter(blk.endByte, stmts)
	if nextIdx < 0 {
		dir.Scope = ScopeFileFooter

		return
	}

	if nextIdx == 0 {
		if bi > 0 && stmtLines[0].startLine == blk.endLine+1 {
			dir.Scope = ScopeStatement
			dir.StmtIndex = 0
			dir.SeparatedHeader = true

			return
		}

		dir.Scope = ScopeFileHeader

		return
	}

	// Between statement nextIdx-1 and statement nextIdx.
	_ = li
	if stmtLines[nextIdx].startLine == blk.endLine+1 {
		dir.Scope = ScopeStatement
		dir.StmtIndex = nextIdx

		return
	}

	dir.Scope = ScopeDetached
}

func enclosingStatement(tok syntax.Token, stmts []syntax.StatementSpan) int {
	for i, sp := range stmts {
		if int(tok.Start) >= sp.Start && int(tok.Start) < sp.End {
			return i
		}
	}

	return -1
}

func firstStatementAfter(byteOff int, stmts []syntax.StatementSpan) int {
	for i, sp := range stmts {
		if sp.Start >= byteOff {
			return i
		}
	}

	return -1
}

func (idx *Index) finalize(srcLen int) {
	var openOff *Directive

	for i := range idx.Directives {
		d := &idx.Directives[i]
		switch d.Kind {
		case KindInvalid:
			continue
		case KindSettings:
			idx.finalizeSettingsDirective(d)
		case KindFormatSkip:
			idx.finalizeFormatSkipDirective(d)
		case KindFormatOff:
			idx.finalizeFormatOffDirective(d, &openOff)
		case KindFormatOn:
			idx.finalizeFormatOnDirective(d, &openOff)
		case KindLintSkip, KindLintIgnore, KindLintDisable, KindLintEnable, KindLintIgnoreNext:
			// Lint verbs are valid in header, footer, statement, detached, or inline positions.
		}
	}

	if openOff != nil {
		idx.FormatOffRanges = append(idx.FormatOffRanges, FormatOffRange{
			StartLine: openOff.Line,
			EndLine:   math.MaxInt,
			StartByte: openOff.CommentSpan.End,
			EndByte:   srcLen,
			OnEndByte: srcLen,
			Closed:    false,
		})
		idx.Problems = append(idx.Problems, Problem{
			Span:    openOff.CommentSpan,
			Message: "unclosed `bqlang: format off` directive (missing matching `bqlang: format on`)",
		})
	}
}

func (idx *Index) finalizeSettingsDirective(d *Directive) {
	switch d.Scope {
	case ScopeFileHeader, ScopeFileFooter:
		idx.FileSettings = append(idx.FileSettings, d.Settings...)
	case ScopeStatement:
		idx.recordStmtDirective(d)
		if idx.StmtSettings == nil {
			idx.StmtSettings = make(map[int][]Setting)
		}

		idx.StmtSettings[d.StmtIndex] = append(idx.StmtSettings[d.StmtIndex], d.Settings...)
	case ScopeDetached:
		idx.Problems = append(idx.Problems, Problem{
			Span:    d.CommentSpan,
			Message: "config directive between statements must immediately precede a statement (or be placed in the file header/footer)",
		})
	case ScopeInsideStatement, ScopeInline:
		idx.Problems = append(idx.Problems, Problem{
			Span:    d.CommentSpan,
			Message: "config directives must appear in the file header, file footer, or directly before a top-level statement",
		})
	}
}

func (idx *Index) finalizeFormatSkipDirective(d *Directive) {
	switch d.Scope {
	case ScopeFileHeader, ScopeFileFooter:
		idx.FormatSkipFile = true
	case ScopeStatement:
		idx.recordStmtDirective(d)
		if idx.StmtFormatSkip == nil {
			idx.StmtFormatSkip = make(map[int]bool)
		}

		idx.StmtFormatSkip[d.StmtIndex] = true
	case ScopeDetached:
		idx.Problems = append(idx.Problems, Problem{
			Span:    d.CommentSpan,
			Message: "`format skip` between statements must immediately precede a statement (or be placed in the file header/footer)",
		})
	case ScopeInsideStatement, ScopeInline:
		idx.Problems = append(idx.Problems, Problem{
			Span:    d.CommentSpan,
			Message: "`format skip` must appear in the file header, file footer, or directly before a top-level statement",
		})
	}
}

func (idx *Index) finalizeFormatOffDirective(d *Directive, openOff **Directive) {
	if d.Scope == ScopeInsideStatement || d.Scope == ScopeInline {
		idx.Problems = append(idx.Problems, Problem{
			Span:    d.CommentSpan,
			Message: "`format off` is only supported on its own line between top-level statements",
		})

		return
	}

	if *openOff != nil {
		idx.Problems = append(idx.Problems, Problem{
			Span:    d.CommentSpan,
			Message: "redundant `format off` directive (formatting is already off)",
		})

		return
	}

	*openOff = d
}

func (idx *Index) finalizeFormatOnDirective(d *Directive, openOff **Directive) {
	if d.Scope == ScopeInsideStatement || d.Scope == ScopeInline {
		idx.Problems = append(idx.Problems, Problem{
			Span:    d.CommentSpan,
			Message: "`format on` is only supported on its own line between top-level statements",
		})

		return
	}

	if *openOff == nil {
		idx.Problems = append(idx.Problems, Problem{
			Span:    d.CommentSpan,
			Message: "`format on` has no matching `format off` directive",
		})

		return
	}

	idx.FormatOffRanges = append(idx.FormatOffRanges, FormatOffRange{
		StartLine: (*openOff).Line,
		EndLine:   d.Line,
		StartByte: (*openOff).CommentSpan.End,
		EndByte:   d.CommentSpan.Start,
		OnEndByte: d.CommentSpan.End,
		Closed:    true,
	})
	*openOff = nil
}

func (idx *Index) recordStmtDirective(d *Directive) {
	if idx.StmtHasDirective == nil {
		idx.StmtHasDirective = make(map[int]bool)
	}

	idx.StmtHasDirective[d.StmtIndex] = true
	if d.StmtIndex == 0 && d.SeparatedHeader {
		idx.Stmt0SeparatedFromHeader = true
		if idx.Stmt0DirectiveBlockStart < 0 || d.CommentSpan.Start < idx.Stmt0DirectiveBlockStart {
			idx.Stmt0DirectiveBlockStart = d.CommentSpan.Start
		}
	}
}

func stripCommentDelimiters(raw string, tok syntax.Token) (string, int) {
	prefixLen := 0
	suffixLen := 0

	switch {
	case tok.Kind == syntax.TokenJinjaComment:
		switch {
		case strings.HasPrefix(raw, "{#-"), strings.HasPrefix(raw, "{#+"):
			prefixLen = 3
		case strings.HasPrefix(raw, "{#"):
			prefixLen = 2
		}

		if !tok.Unclosed {
			switch {
			case strings.HasSuffix(raw, "-#}"), strings.HasSuffix(raw, "+#}"):
				suffixLen = 3
			case strings.HasSuffix(raw, "#}"):
				suffixLen = 2
			}
		}
	case strings.HasPrefix(raw, "--"), strings.HasPrefix(raw, "//"):
		prefixLen = 2
	case strings.HasPrefix(raw, "#"):
		prefixLen = 1
	case strings.HasPrefix(raw, "/*"):
		prefixLen = 2
		if !tok.Unclosed && strings.HasSuffix(raw, "*/") {
			suffixLen = 2
		}
	}

	if prefixLen+suffixLen > len(raw) {
		return "", int(tok.Start)
	}

	return raw[prefixLen : len(raw)-suffixLen], int(tok.Start) + prefixLen
}
