package formatter

import (
	"fmt"
	"strings"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/internal/directives"
	"github.com/paulourio/bqlang/internal/syntax"
)

// formatDirectives holds the precomputed `-- bqlang:` directive plan for one
// formatting run. When a file has no `bqlang:` marker, this pointer is nil and
// formatting takes its normal fast path with zero overhead.
type formatDirectives struct {
	skipFile                 bool
	fileOpts                 *PrintOptions
	stmtOpts                 map[int]*PrintOptions
	stmtSkipped              map[int]bool
	stmtRegion               map[int]int // stmt index -> region index (-1 for standalone format skip)
	regionClosed             []bool
	stmtHasDirective         map[int]bool
	stmt0SeparatedFromHeader bool
	stmt0SplitByte           int
	warnings                 []string
}

func resolveFormatDirectives(inputOriginal, input string, base *PrintOptions) *formatDirectives {
	if !syntax.ContainsDirectiveMarker(inputOriginal) {
		return nil
	}

	origTokens, origMask := syntax.ScanWithFlags(inputOriginal)
	if !origMask.Has(syntax.MaskHasDirective) {
		return nil
	}

	origLI := syntax.NewLineIndex(inputOriginal)
	origStmts := syntax.SplitStatements(inputOriginal, origTokens)
	origIdx := directives.Parse(inputOriginal, origTokens, origMask, origLI, origStmts)
	if !origIdx.HasAny() {
		return nil
	}

	fd := &formatDirectives{
		skipFile:                 origIdx.FormatSkipFile,
		fileOpts:                 base,
		stmtHasDirective:         origIdx.StmtHasDirective,
		stmt0SeparatedFromHeader: origIdx.Stmt0SeparatedFromHeader,
		stmt0SplitByte:           origIdx.Stmt0DirectiveBlockStart,
	}

	if fd.skipFile {
		return fd
	}

	fd.applyFileOptions(base, origIdx.FileSettings)
	fd.applyStatementOptions(origIdx.StmtSettings)
	fd.computeSkippedStatements(origIdx, origStmts)

	if input != inputOriginal && fd.stmt0SeparatedFromHeader {
		fd.stmt0SplitByte = findStmt0SplitByteInPreprocessed(input)
	}

	return fd
}

func (fd *formatDirectives) applyFileOptions(base *PrintOptions, settings []directives.Setting) {
	if len(settings) == 0 {
		return
	}

	cloned := base.Clone()
	changed := false

	for _, s := range settings {
		field, ok := strings.CutPrefix(s.Key, "format.")
		if !ok {
			continue
		}

		if err := cloned.SetOption(field, s.Value); err != nil {
			fd.warnings = append(fd.warnings, fmt.Sprintf("ignoring invalid directive %s: %v", s.Key, err))

			continue
		}

		changed = true
	}

	if changed {
		fd.fileOpts = cloned
	}
}

func (fd *formatDirectives) applyStatementOptions(stmtSettings map[int][]directives.Setting) {
	if len(stmtSettings) == 0 {
		return
	}

	for stmtIdx, settings := range stmtSettings {
		cloned := fd.fileOpts.Clone()
		changed := false

		for _, s := range settings {
			field, ok := strings.CutPrefix(s.Key, "format.")
			if !ok {
				continue
			}

			if err := cloned.SetOption(field, s.Value); err != nil {
				fd.warnings = append(fd.warnings, fmt.Sprintf("ignoring invalid directive %s: %v", s.Key, err))

				continue
			}

			changed = true
		}

		if changed {
			if fd.stmtOpts == nil {
				fd.stmtOpts = make(map[int]*PrintOptions)
			}

			fd.stmtOpts[stmtIdx] = cloned
		}
	}
}

func (fd *formatDirectives) computeSkippedStatements(idx *directives.Index, stmts []syntax.StatementSpan) {
	fd.regionClosed = make([]bool, len(idx.FormatOffRanges))
	for ri, r := range idx.FormatOffRanges {
		fd.regionClosed[ri] = r.Closed
	}

	for i, sp := range stmts {
		regionIdx := -1
		for ri, r := range idx.FormatOffRanges {
			if sp.Start >= r.StartByte && sp.End <= r.EndByte {
				regionIdx = ri

				break
			}
		}

		if regionIdx >= 0 || idx.StmtFormatSkip[i] {
			if fd.stmtSkipped == nil {
				fd.stmtSkipped = make(map[int]bool)
				fd.stmtRegion = make(map[int]int)
			}

			fd.stmtSkipped[i] = true
			fd.stmtRegion[i] = regionIdx
		}
	}
}

func findStmt0SplitByteInPreprocessed(input string) int {
	return directives.ParseSource(input).Stmt0DirectiveBlockStart
}

func (p *printer) flushHeaderBeforeStmt0Directive() {
	if p.directives == nil || !p.directives.stmt0SeparatedFromHeader || p.directives.stmt0SplitByte <= 0 {
		return
	}

	if !p.hasComments() {
		return
	}

	p.fmt.flushCommentsUpTo(p.directives.stmt0SplitByte - 1)
	p.fmt.FlushLine()
	p.printBlankLine()
}

func (p *printer) emitVerbatimStatements(
	n *googlesql.ASTStatementList,
	startIdx int,
	endIdx int,
) (lastNode googlesql.ASTNode, hadTrailingSemi bool) {
	firstNode := p.tree.child(n, startIdx)
	lastNode = p.tree.child(n, endIdx)

	p.moveBefore(firstNode)
	p.fmt.FlushLine()

	firstStart, _ := p.tree.span(firstNode)
	_, lastEnd := p.tree.span(lastNode)

	origFirstStart := p.placeholders.preToOrigStart(firstStart)
	origLastEnd := p.placeholders.preToOrigEnd(lastEnd)

	rawStart := extendVerbatimStart(p.inputOriginal, origFirstStart)
	rawEnd, hadTrailingSemi := extendVerbatimEnd(p.inputOriginal, origLastEnd)
	if !hadTrailingSemi && p.placeholders.endsAtStandaloneElement(origLastEnd) {
		hadTrailingSemi = true
	}

	p.emitVerbatimText(p.inputOriginal[rawStart:rawEnd])
	p.discardCommentsBefore(p.placeholders.origToPre(rawEnd))

	return lastNode, hadTrailingSemi
}

// extendVerbatimStart includes leading spaces/tabs on the statement's first
// line when nothing else precedes the statement on that line.
func extendVerbatimStart(input string, stmtStart int) int {
	lineStart := stmtStart
	for lineStart > 0 && input[lineStart-1] != '\n' && input[lineStart-1] != '\r' {
		lineStart--
	}

	for i := lineStart; i < stmtStart; i++ {
		if input[i] != ' ' && input[i] != '\t' {
			return stmtStart
		}
	}

	return lineStart
}

// extendVerbatimEnd extends stmtEnd to include an immediate trailing semicolon
// (if present) and any remaining content up to the end of that line (such as
// a trailing inline comment).
func extendVerbatimEnd(input string, stmtEnd int) (int, bool) {
	pos := stmtEnd
	for pos < len(input) && (input[pos] == ' ' || input[pos] == '\t') {
		pos++
	}

	hadSemi := false
	if pos < len(input) && input[pos] == ';' {
		hadSemi = true
		pos++
	} else {
		pos = stmtEnd
	}

	lineEnd := pos
	for lineEnd < len(input) && input[lineEnd] != '\n' && input[lineEnd] != '\r' {
		lineEnd++
	}

	if strings.TrimSpace(input[pos:lineEnd]) == "" {
		return pos, hadSemi
	}

	return lineEnd, hadSemi
}

func (p *printer) emitVerbatimText(raw string) {
	escaped := p.fmt.sentinels.escapeControlBytes(raw)
	escaped = strings.ReplaceAll(escaped, "\n", p.fmt.sentinels.literalLineBreak)
	p.fmt.buffer.WriteString(escaped)
	p.fmt.FlushLine()
}

func (p *printer) discardCommentsBefore(limit int) {
	comms := p.fmt.comments.comments
	i := 0
	for i < len(comms) && comms[i].Start < limit {
		i++
	}

	p.fmt.comments.comments = comms[i:]
}

func (p *printer) flushMatchingFormatOn() {
	for _, c := range p.fmt.comments.comments {
		if isFormatOnComment(c.Image) {
			p.fmt.flushCommentsUpTo(c.End)
			p.fmt.FlushLine()

			return
		}
	}
}

func isFormatOnComment(image string) bool {
	if !syntax.ContainsDirectiveMarker(image) {
		return false
	}

	idx := directives.ParseSource(image)
	for i := range idx.Directives {
		if idx.Directives[i].Kind == directives.KindFormatOn {
			return true
		}
	}

	return false
}
