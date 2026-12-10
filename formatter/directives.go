package formatter

import (
	"fmt"
	"slices"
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
	regionRanges             []directives.FormatOffRange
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
	fd.regionRanges = append([]directives.FormatOffRange(nil), idx.FormatOffRanges...)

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

func (p *printer) isStatementInFormatOffRegion(idx int) bool {
	if p.directives == nil {
		return false
	}

	regIdx, ok := p.directives.stmtRegion[idx]

	return ok && regIdx >= 0 && regIdx < len(p.directives.regionRanges)
}

func (p *printer) emitVerbatimStatements(
	n *googlesql.ASTStatementList,
	startIdx int,
	endIdx int,
) (lastNode googlesql.ASTNode, hadTrailingSemi bool) {
	firstNode := p.tree.child(n, startIdx)
	lastNode = p.tree.child(n, endIdx)

	firstStart, _ := p.tree.span(firstNode)
	_, lastEnd := p.tree.span(lastNode)

	origFirstStart := p.placeholders.preToOrigStart(firstStart)
	origLastEnd := p.placeholders.preToOrigEnd(lastEnd)

	rawStart := extendVerbatimStart(p.inputOriginal, origFirstStart)
	rawEnd, hadTrailingSemi := extendVerbatimEnd(p.inputOriginal, origLastEnd)
	if !hadTrailingSemi && p.placeholders.endsAtStandaloneElement(origLastEnd) {
		hadTrailingSemi = true
	}

	if p.isStatementInFormatOffRegion(startIdx) {
		reg := p.directives.regionRanges[p.directives.stmtRegion[startIdx]]
		// Flush comments only up to the opening `format off` directive so any
		// leading comments inside the disabled region keep verbatim indentation.
		p.flushUpToFormatOffDirective(p.placeholders.origToPre(reg.StartByte))
		p.fmt.FlushLine()

		if bodyStart, ok := afterDirectiveLineBreak(p.inputOriginal, reg.StartByte); ok && bodyStart < rawStart {
			rawStart = bodyStart
		}
		if reg.Closed {
			if bodyEnd, ok := beforeDirectiveLineBreak(p.inputOriginal, reg.EndByte, rawStart); ok && bodyEnd > rawEnd {
				rawEnd = bodyEnd
			}
		} else if bodyEnd := trimTrailingSingleLineBreak(p.inputOriginal, reg.EndByte, rawStart); bodyEnd > rawEnd {
			rawEnd = bodyEnd
		}
		if !hadTrailingSemi && rawEnd > origLastEnd && trailingVerbatimHasSemicolon(p.inputOriginal[origLastEnd:rawEnd]) {
			hadTrailingSemi = true
		}
	} else {
		p.moveBefore(firstNode)
		p.fmt.FlushLine()
	}

	p.emitVerbatimText(p.inputOriginal[rawStart:rawEnd])
	p.discardCommentsBefore(p.placeholders.origToPre(rawEnd))

	return lastNode, hadTrailingSemi
}

func (p *printer) flushUpToFormatOffDirective(regStartPre int) {
	if !p.hasComments() {
		return
	}

	// Find the opening `format off` comment among comments <= regStartPre.
	comms := p.fmt.comments.comments
	offIdx := -1
	for i, c := range comms {
		if c.Start > regStartPre {
			break
		}
		offIdx = i
	}
	if offIdx > 0 {
		prevEnd := comms[offIdx-1].End
		offStart := comms[offIdx].Start
		if prevEnd < offStart && strings.Count(p.viewInput(prevEnd, offStart), "\n") > 0 {
			p.moveAt(prevEnd)
			p.fmt.FlushLine()
			p.printBlankLine()
		}
	}

	p.moveAt(regStartPre)
}

// afterDirectiveLineBreak advances past horizontal whitespace and a single line
// break following a `format off` directive comment.
func afterDirectiveLineBreak(input string, pos int) (int, bool) {
	if pos < 0 || pos >= len(input) {
		return pos, false
	}

	i := pos
	for i < len(input) && (input[i] == ' ' || input[i] == '\t') {
		i++
	}
	if i >= len(input) {
		return i, false
	}
	switch input[i] {
	case '\n':
		return i + 1, true
	case '\r':
		if i+1 < len(input) && input[i+1] == '\n' {
			return i + 2, true
		}

		return i + 1, true
	default:
		return pos, false
	}
}

// beforeDirectiveLineBreak backs up from a `format on` directive comment start
// over its leading indentation and the single preceding line break so trailing
// comments inside the `format off` region are emitted verbatim.
func beforeDirectiveLineBreak(input string, pos, minPos int) (int, bool) {
	if pos <= minPos || pos > len(input) {
		return pos, false
	}

	i := pos
	for i > minPos && (input[i-1] == ' ' || input[i-1] == '\t') {
		i--
	}
	if i <= minPos {
		return pos, false
	}
	switch input[i-1] {
	case '\n':
		if i-2 >= minPos && input[i-2] == '\r' {
			return i - 2, true
		}

		return i - 1, true
	case '\r':
		return i - 1, true
	default:
		return pos, false
	}
}

// trimTrailingSingleLineBreak trims at most one trailing line break from
// input[minPos:pos] so unclosed `format off` regions preserve trailing indented
// comments without adding an extra blank line on FlushLine.
func trimTrailingSingleLineBreak(input string, pos, minPos int) int {
	if pos <= minPos || pos > len(input) {
		return pos
	}
	switch input[pos-1] {
	case '\n':
		if pos-2 >= minPos && input[pos-2] == '\r' {
			return pos - 2
		}

		return pos - 1
	case '\r':
		return pos - 1
	default:
		return pos
	}
}

func trailingVerbatimHasSemicolon(tail string) bool {
	tokens := syntax.Scan(tail)
	for _, tok := range slices.Backward(tokens) {
		if tok.IsTrivia() {
			continue
		}

		return tok.Kind == syntax.TokenPunct && tok.Text(tail) == ";"
	}

	return false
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
