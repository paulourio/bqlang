package linter

import (
	"math"
	"slices"
	"strings"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/internal/foldkey"
	"github.com/paulourio/bqlang/internal/syntax"
)

// DirectiveKind classifies an inline suppression comment directive.
type DirectiveKind uint8

const (
	// DirectiveBlanket represents a bare `-- noqa` on a line.
	DirectiveBlanket DirectiveKind = iota + 1
	// DirectiveCodes represents `-- noqa: CODE1, CODE2`.
	DirectiveCodes
	// DirectiveDisable represents `-- noqa: disable=...` or `-- bqlint: disable=...`.
	DirectiveDisable
	// DirectiveEnable represents `-- noqa: enable=...` or `-- bqlint: enable=...`.
	DirectiveEnable
	// DirectiveSkip represents `-- bqlint: skip`.
	DirectiveSkip
	// DirectiveFileIgnore represents `-- bqlint: ignore=...`.
	DirectiveFileIgnore
	// DirectiveIgnoreNextLine represents `-- bqlint: ignore-next-line [CODE...]`.
	DirectiveIgnoreNextLine
)

// NoqaCodeEntry tracks a single rule code, slug, or prefix parsed inside a directive.
type NoqaCodeEntry struct {
	Raw      string
	Span     syntax.ByteSpan
	Selector string
	Rules    RuleSet
	Known    bool
	Used     bool
}

// NoqaDirective represents a parsed suppression comment and its tracked entries.
type NoqaDirective struct {
	Kind            DirectiveKind
	Line            int
	CommentSpan     syntax.ByteSpan
	ColonOffset     int // byte offset right after ':' for DirectiveCodes; -1 otherwise
	Blanket         bool
	BlanketUsed     bool
	TargetStartLine int
	TargetEndLine   int
	Entries         []NoqaCodeEntry
}

// UnusedNoqa describes an unused suppression directive or entry and a safe
// removal edit for M1 BQL001 (`unused-noqa`).
type UnusedNoqa struct {
	Line         int
	Span         syntax.ByteSpan
	Raw          string
	RemoveEdit   Edit
	targetOffset int
}

type noqaRange struct {
	startLine   int
	endLine     int
	rules       RuleSet
	entryDirIdx int
	entryIdx    int
	closed      bool
}

// SuppressionIndex stores parsed noqa and bqlint directives for a source file
// and provides O(1)/fast lookup during diagnostic filtering.
type SuppressionIndex struct {
	source      string
	lineIdx     *syntax.LineIndex
	tokens      []syntax.Token
	directives  []NoqaDirective
	byLine      map[int][]int // 0-based line -> indices into directives
	nextLineIdx []int         // indices of DirectiveIgnoreNextLine
	ranges      []noqaRange
	fileSkip    bool
	skipDirs    []int // indices of DirectiveSkip
	fileIgnores []int // indices of DirectiveFileIgnore
}

// IsNonSuppressibleCode reports whether code represents a compiler or meta
// diagnostic that must never be suppressed by inline noqa directives.
func IsNonSuppressibleCode(code string) bool {
	_, ok := foldkey.Lower(nonSuppressibleCodes, strings.TrimSpace(code))

	return ok
}

var nonSuppressibleCodes = map[string]struct{}{"syntax": {}, "semantic": {}, "bql001": {}, "bql002": {}, "bql004": {}}

// ParseSuppressions parses all SQL and Jinja suppression comments in src.
// When !mask.HasAny(syntax.MaskHasNoqa | syntax.MaskHasDirective), it short-circuits immediately in O(1).
func ParseSuppressions(
	src string,
	tokens []syntax.Token,
	mask syntax.TokenTriggerMask,
	li *syntax.LineIndex,
	stmts []syntax.StatementSpan,
) *SuppressionIndex {
	if syntax.CheckSourceSize(len(src)) != nil {
		return &SuppressionIndex{}
	}
	if li == nil {
		li = syntax.NewLineIndex(src)
	}

	idx := &SuppressionIndex{
		source:  src,
		lineIdx: li,
		tokens:  tokens,
	}

	if src == "" || !mask.HasAny(syntax.MaskHasNoqa|syntax.MaskHasDirective) {
		return idx
	}

	if tokens == nil {
		tokens, _ = syntax.ScanWithFlags(src)
		idx.tokens = tokens
	}

	if stmts == nil {
		stmts = syntax.SplitStatements(src, tokens)
	}

	idx.parseTokens(stmts)

	return idx
}

func (idx *SuppressionIndex) parseTokens(stmts []syntax.StatementSpan) {
	for tokIdx, tok := range idx.tokens {
		if tok.Kind != syntax.TokenComment && tok.Kind != syntax.TokenJinjaComment {
			continue
		}

		raw := tok.Text(idx.source)
		if !containsNoqaOrBqlint(raw) {
			continue
		}

		body, bodyStart := stripCommentDelimiters(raw, tok)
		if body == "" {
			continue
		}

		dir, ok := parseDirectiveBody(body, bodyStart, tok, idx.lineIdx)
		if !ok {
			continue
		}

		if dir.Kind == DirectiveIgnoreNextLine {
			dir.TargetStartLine, dir.TargetEndLine = resolveNextLineTarget(
				idx.source, idx.tokens, idx.lineIdx, stmts, tokIdx, dir.Line,
			)
		}

		idx.addDirective(dir)
	}
}

func (idx *SuppressionIndex) addDirective(dir NoqaDirective) {
	dirIdx := len(idx.directives)
	idx.directives = append(idx.directives, dir)
	stored := &idx.directives[dirIdx]

	switch stored.Kind {
	case DirectiveBlanket, DirectiveCodes:
		if idx.byLine == nil {
			idx.byLine = make(map[int][]int)
		}

		idx.byLine[stored.Line] = append(idx.byLine[stored.Line], dirIdx)
	case DirectiveSkip:
		idx.fileSkip = true
		idx.skipDirs = append(idx.skipDirs, dirIdx)
	case DirectiveFileIgnore:
		idx.fileIgnores = append(idx.fileIgnores, dirIdx)
	case DirectiveIgnoreNextLine:
		idx.nextLineIdx = append(idx.nextLineIdx, dirIdx)
	case DirectiveDisable:
		for i := range stored.Entries {
			e := &stored.Entries[i]
			if !e.Known {
				continue
			}

			idx.ranges = append(idx.ranges, noqaRange{
				startLine:   stored.Line,
				endLine:     math.MaxInt,
				rules:       e.Rules,
				entryDirIdx: dirIdx,
				entryIdx:    i,
			})
		}
	case DirectiveEnable:
		idx.applyEnableDirective(stored)
	}
}

func (idx *SuppressionIndex) applyEnableDirective(stored *NoqaDirective) {
	for i := range stored.Entries {
		e := &stored.Entries[i]
		if !e.Known {
			continue
		}

		matchedAny := false
		origLen := len(idx.ranges)
		for rIdx := range origLen {
			r := &idx.ranges[rIdx]
			if r.closed || !r.rules.Intersects(e.Rules) {
				continue
			}

			matchedAny = true
			rem := r.rules.AndNot(e.Rules)
			r.endLine = stored.Line
			r.closed = true
			if !rem.IsEmpty() {
				idx.ranges = append(idx.ranges, noqaRange{
					startLine:   stored.Line,
					endLine:     math.MaxInt,
					rules:       rem,
					entryDirIdx: r.entryDirIdx,
					entryIdx:    r.entryIdx,
				})
			}
		}

		if matchedAny {
			e.Used = true
		}
	}
}

// FileSkipped reports whether `-- bqlint: skip` is active for the document.
func (idx *SuppressionIndex) FileSkipped() bool {
	return idx != nil && idx.fileSkip
}

// MatchAndMark reports whether code at 0-based startLine is suppressed, marking
// the matching directive or entry as used for BQL001 tracking.
func (idx *SuppressionIndex) MatchAndMark(code string, startLine int) bool {
	if idx == nil || len(idx.directives) == 0 || IsNonSuppressibleCode(code) {
		return false
	}

	id, ok := lookupRuleID(code)
	if !ok {
		return false
	}

	return idx.matchAndMarkRuleID(id, startLine)
}

func (idx *SuppressionIndex) matchAndMarkByID(id RuleID, code string, startLine int) bool {
	if idx == nil || len(idx.directives) == 0 || IsNonSuppressibleCode(code) {
		return false
	}

	return idx.matchAndMarkRuleID(id, startLine)
}

func (idx *SuppressionIndex) matchAndMarkRuleID(id RuleID, startLine int) bool {
	if idx.fileSkip {
		for _, di := range idx.skipDirs {
			idx.directives[di].BlanketUsed = true
		}

		return true
	}

	if idx.matchFileIgnores(id) {
		return true
	}

	if idx.matchRanges(id, startLine) {
		return true
	}

	if idx.matchIgnoreNextLine(id, startLine) {
		return true
	}

	return idx.matchInlineLine(id, startLine)
}

func (idx *SuppressionIndex) matchFileIgnores(id RuleID) bool {
	for _, di := range idx.fileIgnores {
		d := &idx.directives[di]
		for i := range d.Entries {
			if d.Entries[i].Rules.Has(id) {
				d.Entries[i].Used = true

				return true
			}
		}
	}

	return false
}

func (idx *SuppressionIndex) matchRanges(id RuleID, startLine int) bool {
	for i := range idx.ranges {
		r := &idx.ranges[i]
		if startLine < r.startLine || startLine >= r.endLine {
			continue
		}

		if r.rules.Has(id) {
			if r.entryDirIdx >= 0 && r.entryDirIdx < len(idx.directives) {
				entries := idx.directives[r.entryDirIdx].Entries
				if r.entryIdx >= 0 && r.entryIdx < len(entries) {
					entries[r.entryIdx].Used = true
				}
			}

			return true
		}
	}

	return false
}

func (idx *SuppressionIndex) matchIgnoreNextLine(id RuleID, startLine int) bool {
	for _, di := range idx.nextLineIdx {
		d := &idx.directives[di]
		if startLine < d.TargetStartLine || startLine > d.TargetEndLine {
			continue
		}

		if d.Blanket {
			d.BlanketUsed = true

			return true
		}

		for i := range d.Entries {
			if d.Entries[i].Rules.Has(id) {
				d.Entries[i].Used = true

				return true
			}
		}
	}

	return false
}

func (idx *SuppressionIndex) matchInlineLine(id RuleID, startLine int) bool {
	for _, di := range idx.byLine[startLine] {
		d := &idx.directives[di]
		if d.Kind == DirectiveBlanket {
			d.BlanketUsed = true

			return true
		}

		for i := range d.Entries {
			if d.Entries[i].Rules.Has(id) {
				d.Entries[i].Used = true

				return true
			}
		}
	}

	return false
}

// MarkFileSkipUsed records that at least one lint finding was skipped due to
// `-- bqlint: skip`, preventing false BQL001 reports when skipping checks.
func (idx *SuppressionIndex) MarkFileSkipUsed() {
	if idx == nil {
		return
	}

	for _, di := range idx.skipDirs {
		idx.directives[di].BlanketUsed = true
	}
}

// UnknownEntries returns all unrecognized rule code tokens found in directives,
// providing exact spans for M1 BQL002 (`unknown-noqa-code`).
func (idx *SuppressionIndex) UnknownEntries() []NoqaCodeEntry {
	if idx == nil {
		return nil
	}

	var out []NoqaCodeEntry
	for i := range idx.directives {
		for _, e := range idx.directives[i].Entries {
			if !e.Known {
				out = append(out, e)
			}
		}
	}

	return out
}

// UnusedDirectives returns unused directives/entries along with safe removal
// edits for M1 BQL001 (`unused-noqa`), assuming every rule could have run.
func (idx *SuppressionIndex) UnusedDirectives() []UnusedNoqa {
	return idx.UnusedDirectivesExcept(RuleSet{}, false)
}

// UnusedDirectivesExcept is UnusedDirectives for a run in which the rules in
// unverifiable could not report (disabled by configuration, or not runnable
// in this mode, such as resolution-only rules without a catalog). An entry
// that selects any of them is treated as possibly used: it is neither
// reported nor removed, and it keeps its directive alive. When
// blanketUnverifiable is set, blanket directives and ALL entries are treated
// the same way, because some enabled rule could not run.
//
// Without this, `bqlint --fix` (resolution off by default) removed
// `-- noqa: BQP001` as unused although bqpls, which resolves, needs it.
func (idx *SuppressionIndex) UnusedDirectivesExcept(unverifiable RuleSet, blanketUnverifiable bool) []UnusedNoqa {
	return idx.unusedDirectivesForRun(unverifiable, blanketUnverifiable, nil, RuleSet{}, false)
}

func (idx *SuppressionIndex) unusedDirectivesForRun(
	unverifiable RuleSet,
	blanketUnverifiable bool,
	secondaryBranches []syntax.BranchSpan,
	branchUnverifiable RuleSet,
	branchBlanketUnverifiable bool,
) []UnusedNoqa {
	return idx.unusedDirectivesForRunWith(
		unverifiable,
		blanketUnverifiable,
		secondaryBranches,
		branchUnverifiable,
		branchBlanketUnverifiable,
		nil,
	)
}

func (idx *SuppressionIndex) unusedDirectivesForRunWith(
	unverifiable RuleSet,
	blanketUnverifiable bool,
	secondaryBranches []syntax.BranchSpan,
	branchUnverifiable RuleSet,
	branchBlanketUnverifiable bool,
	dirUnverFn func(*NoqaDirective) (RuleSet, bool),
) []UnusedNoqa {
	if idx == nil {
		return nil
	}

	var out []UnusedNoqa
	for i := range idx.directives {
		d := &idx.directives[i]
		dirUnver := unverifiable
		dirBlanket := blanketUnverifiable
		if dirUnverFn != nil {
			dirUnver, dirBlanket = dirUnverFn(d)
		}

		if len(secondaryBranches) > 0 && idx.directiveTargetsSecondaryBranch(i, d, secondaryBranches) {
			if dirUnverFn != nil {
				dirUnver = dirUnver.Or(branchUnverifiable)
				dirBlanket = dirBlanket || branchBlanketUnverifiable
			} else {
				dirUnver = branchUnverifiable
				dirBlanket = branchBlanketUnverifiable
			}
		}

		out = idx.appendUnusedForDirective(out, d, dirUnver, dirBlanket)
	}

	return out
}

func (idx *SuppressionIndex) directiveTargetOffset(d *NoqaDirective) int {
	if idx == nil || d == nil {
		return 0
	}

	if d.Kind == DirectiveIgnoreNextLine {
		return idx.firstNonWSOnLine(d.TargetStartLine, d.CommentSpan.Start)
	}

	if d.Kind == DirectiveCodes || d.Kind == DirectiveBlanket {
		return idx.lastCodeByteBefore(d.Line, d.CommentSpan.Start)
	}

	return d.CommentSpan.Start
}

func (idx *SuppressionIndex) firstNonWSOnLine(line, fallback int) int {
	if idx == nil || idx.lineIdx == nil || line < 0 || line >= idx.lineIdx.LineCount() {
		return fallback
	}

	start := idx.lineIdx.LineStart(line)
	end := idx.lineIdx.LineEnd(line)
	for pos := start; pos < end && pos < len(idx.source); pos++ {
		switch idx.source[pos] {
		case ' ', '\t':
			continue
		default:
			return pos
		}
	}

	return start
}

func (idx *SuppressionIndex) lastCodeByteBefore(line, commentStart int) int {
	if idx == nil || idx.lineIdx == nil || line < 0 || line >= idx.lineIdx.LineCount() {
		return commentStart
	}

	start := idx.lineIdx.LineStart(line)
	limit := min(commentStart, len(idx.source))
	for pos := limit - 1; pos >= start; pos-- {
		switch idx.source[pos] {
		case ' ', '\t', ';':
			continue
		default:
			return pos
		}
	}

	return commentStart
}

func (idx *SuppressionIndex) directiveTargetsSecondaryBranch(
	dirIdx int,
	d *NoqaDirective,
	branches []syntax.BranchSpan,
) bool {
	if len(branches) == 0 {
		return false
	}

	switch d.Kind {
	case DirectiveFileIgnore, DirectiveSkip:
		return true
	case DirectiveIgnoreNextLine:
		return idx.linesOverlapBranches(d.TargetStartLine, d.TargetEndLine, branches)
	case DirectiveDisable:
		endLine := math.MaxInt
		for _, r := range idx.ranges {
			if r.entryDirIdx == dirIdx {
				if !r.closed {
					endLine = math.MaxInt

					break
				}

				if endLine == math.MaxInt || r.endLine > endLine {
					endLine = r.endLine
				}
			}
		}

		if endLine == math.MaxInt {
			return idx.linesOverlapBranches(d.Line, idx.lineIdx.LineCount()-1, branches)
		}

		return idx.linesOverlapBranches(d.Line, endLine, branches)
	case DirectiveEnable:
		return idx.commentOrLineOverlapsBranches(d, branches)
	default:
		return idx.commentOrLineOverlapsBranches(d, branches)
	}
}

func (idx *SuppressionIndex) commentOrLineOverlapsBranches(d *NoqaDirective, branches []syntax.BranchSpan) bool {
	for _, br := range branches {
		if d.CommentSpan.Start >= br.TagStart && d.CommentSpan.Start < br.BodyEnd {
			return true
		}

		if br.BodyStart < br.BodyEnd && idx.lineIdx != nil {
			brStart := idx.lineIdx.PositionAt(br.BodyStart).Line
			brEnd := idx.lineIdx.PositionAt(br.BodyEnd - 1).Line
			if d.Line >= brStart && d.Line <= brEnd {
				return true
			}
		}
	}

	return false
}

func (idx *SuppressionIndex) linesOverlapBranches(startLine, endLine int, branches []syntax.BranchSpan) bool {
	if idx.lineIdx == nil || endLine < startLine {
		return false
	}

	for _, br := range branches {
		if br.BodyStart >= br.BodyEnd {
			continue
		}

		brStart := idx.lineIdx.PositionAt(br.BodyStart).Line
		brEnd := idx.lineIdx.PositionAt(br.BodyEnd - 1).Line
		if startLine <= brEnd && brStart <= endLine {
			return true
		}
	}

	return false
}

// entryMaybeUsed reports whether e must be kept: it is used, unknown (BQL002
// owns those), or it selects a rule whose silence proves nothing in this run.
func entryMaybeUsed(e NoqaCodeEntry, unverifiable RuleSet, blanketUnverifiable bool) bool {
	if !e.Known || e.Used {
		return true
	}

	if e.Selector == "ALL" {
		return blanketUnverifiable
	}

	return e.Rules.Intersects(unverifiable)
}

func (idx *SuppressionIndex) appendUnusedForDirective(
	out []UnusedNoqa,
	d *NoqaDirective,
	unverifiable RuleSet,
	blanketUnverifiable bool,
) []UnusedNoqa {
	targetOff := idx.directiveTargetOffset(d)
	if d.Blanket || len(d.Entries) == 0 {
		// A code-less "noqa:" suppresses nothing, so only a true blanket can be
		// in use by a rule this run could not execute.
		if !d.BlanketUsed && (!d.Blanket || !blanketUnverifiable) {
			out = append(out, UnusedNoqa{
				Line:         d.Line,
				Span:         d.CommentSpan,
				Raw:          idx.source[d.CommentSpan.Start:d.CommentSpan.End],
				RemoveEdit:   idx.buildDirectiveRemoveEdit(d),
				targetOffset: targetOff,
			})
		}

		return out
	}

	lastKept := -1
	for j, e := range slices.Backward(d.Entries) {
		if entryMaybeUsed(e, unverifiable, blanketUnverifiable) {
			lastKept = j

			break
		}
	}

	if lastKept < 0 {
		return append(out, UnusedNoqa{
			Line:         d.Line,
			Span:         d.CommentSpan,
			Raw:          idx.source[d.CommentSpan.Start:d.CommentSpan.End],
			RemoveEdit:   idx.buildDirectiveRemoveEdit(d),
			targetOffset: targetOff,
		})
	}

	for j := range d.Entries {
		e := d.Entries[j]
		if entryMaybeUsed(e, unverifiable, blanketUnverifiable) {
			continue
		}

		out = append(out, UnusedNoqa{
			Line:         d.Line,
			Span:         e.Span,
			Raw:          e.Raw,
			RemoveEdit:   buildEntryRemoveEdit(d, j, lastKept),
			targetOffset: targetOff,
		})
	}

	return out
}

func (idx *SuppressionIndex) buildDirectiveRemoveEdit(d *NoqaDirective) Edit {
	li := idx.lineIdx
	lineStart := li.LineStart(d.Line)
	endLine := li.PositionAt(max(d.CommentSpan.End-1, d.CommentSpan.Start)).Line
	lineEnd := li.LineEnd(endLine)
	if d.CommentSpan.End > lineEnd {
		endLine = li.PositionAt(d.CommentSpan.End).Line
		lineEnd = li.LineEnd(endLine)
	}

	before := ""
	if d.CommentSpan.Start > lineStart {
		before = idx.source[lineStart:d.CommentSpan.Start]
	}

	after := ""
	if d.CommentSpan.End < lineEnd {
		after = idx.source[d.CommentSpan.End:lineEnd]
	}

	onlyComment := strings.TrimSpace(before) == "" && strings.TrimSpace(after) == ""
	if onlyComment {
		delEnd := lineEnd
		if endLine+1 < li.LineCount() {
			delEnd = li.LineStart(endLine + 1)
		}

		return Edit{Start: lineStart, End: delEnd, NewText: ""}
	}

	wsStart := d.CommentSpan.Start
	for wsStart > lineStart && (idx.source[wsStart-1] == ' ' || idx.source[wsStart-1] == '\t') {
		wsStart--
	}

	newText := ""
	if wsStart > 0 && d.CommentSpan.End < len(idx.source) &&
		wouldGlueBoundary(leftBoundaryAt(idx.source, wsStart), idx.source[d.CommentSpan.End]) {
		newText = " "
	}

	return Edit{Start: wsStart, End: d.CommentSpan.End, NewText: newText}
}

func buildEntryRemoveEdit(d *NoqaDirective, entryIdx, lastKept int) Edit {
	e := d.Entries[entryIdx]
	if entryIdx < lastKept && entryIdx+1 < len(d.Entries) {
		return Edit{Start: e.Span.Start, End: d.Entries[entryIdx+1].Span.Start, NewText: ""}
	}

	if entryIdx > 0 {
		return Edit{Start: d.Entries[entryIdx-1].Span.End, End: e.Span.End, NewText: ""}
	}

	return Edit{Start: e.Span.Start, End: e.Span.End, NewText: ""}
}

func noqaStringsForCode(code string) noqaCodeStrings {
	if id, ok := globalRegistry.byCode[code]; ok {
		return globalRegistry.noqaStrings[id]
	}

	return noqaCodeStrings{
		sqlLine:        " -- noqa: " + code,
		jinjaLine:      " {# noqa: " + code + " #}",
		jinjaTrimLine:  "{# noqa: " + code + " -#}",
		commaCode:      ", " + code,
		spaceCode:      " " + code,
		blockBefore:    "/* noqa: " + code + " */ ",
		blockBeforePad: " /* noqa: " + code + " */ ",
	}
}

// ComputeNoqaEdit computes a safe inline suppression edit for an emitted
// diagnostic on 0-based line, returning nil for non-suppressible codes or
// unsafe line endings inside multi-line literals/comments.
func (idx *SuppressionIndex) ComputeNoqaEdit(code string, line int) *Edit {
	if idx == nil || idx.lineIdx == nil || IsNonSuppressibleCode(code) {
		return nil
	}

	if line < 0 || line >= idx.lineIdx.LineCount() {
		return nil
	}

	snips := noqaStringsForCode(code)
	if ed := idx.mergeExistingNoqaEdit(snips, line); ed != nil {
		return ed
	}

	return idx.appendLineNoqaEdit(snips, line)
}

func (idx *SuppressionIndex) mergeExistingNoqaEdit(snips noqaCodeStrings, line int) *Edit {
	for _, di := range idx.byLine[line] {
		d := &idx.directives[di]
		if d.Kind != DirectiveCodes {
			continue
		}

		if len(d.Entries) > 0 {
			pos := d.Entries[len(d.Entries)-1].Span.End

			return &Edit{Start: pos, End: pos, NewText: snips.commaCode}
		}

		if d.ColonOffset >= 0 {
			return &Edit{Start: d.ColonOffset, End: d.ColonOffset, NewText: snips.spaceCode}
		}
	}

	return nil
}

func (idx *SuppressionIndex) appendLineNoqaEdit(snips noqaCodeStrings, line int) *Edit {
	lineStart := idx.lineIdx.LineStart(line)
	lineEnd := idx.lineIdx.LineEnd(line)
	if len(idx.tokens) == 0 {
		return &Edit{Start: lineEnd, End: lineEnd, NewText: snips.sqlLine}
	}

	if lineEnd == lineStart {
		if isUnsafeEmptyNoqaLine(idx.source, idx.tokens, lineEnd) {
			return nil
		}

		return &Edit{Start: lineEnd, End: lineEnd, NewText: snips.sqlLine}
	}

	return idx.appendNonEmptyLineNoqaEdit(snips, lineStart, lineEnd)
}

func (idx *SuppressionIndex) appendNonEmptyLineNoqaEdit(snips noqaCodeStrings, lineStart, lineEnd int) *Edit {
	tok, tokIdx, ok := syntax.TokenAt(idx.tokens, lineEnd-1)
	if !ok {
		return &Edit{Start: lineEnd, End: lineEnd, NewText: snips.sqlLine}
	}

	if isUnsafeNoqaLineEnd(idx.source, idx.tokens, tokIdx, tok, lineStart, lineEnd) {
		return nil
	}

	if isLineCommentToken(tok, idx.source) {
		return buildBeforeCommentNoqaEdit(snips, idx.source, int(tok.Start), lineStart)
	}

	if trimTok, hasTrim := rightTrimJinjaCloseToken(idx.source, idx.tokens, tok, lineStart); hasTrim {
		return &Edit{
			Start:   int(trimTok.End),
			End:     lineEnd,
			NewText: snips.jinjaTrimLine,
		}
	}

	if tok.IsJinja() || tok.Mode != syntax.ModeSQL {
		return &Edit{Start: lineEnd, End: lineEnd, NewText: snips.jinjaLine}
	}

	return &Edit{Start: lineEnd, End: lineEnd, NewText: snips.sqlLine}
}

func rightTrimJinjaCloseToken(
	src string,
	tokens []syntax.Token,
	tok syntax.Token,
	lineStart int,
) (syntax.Token, bool) {
	cand := tok
	if tok.Kind == syntax.TokenWhitespace {
		if int(tok.Start) <= lineStart {
			return syntax.Token{}, false
		}

		prev, _, ok := syntax.TokenAt(tokens, int(tok.Start)-1)
		if !ok {
			return syntax.Token{}, false
		}

		cand = prev
	}

	if cand.Unclosed {
		return syntax.Token{}, false
	}

	switch cand.Kind {
	case syntax.TokenJinjaExprClose:
		return cand, strings.HasSuffix(cand.Text(src), "-}}")
	case syntax.TokenJinjaBlockClose:
		return cand, strings.HasSuffix(cand.Text(src), "-%}")
	case syntax.TokenJinjaComment:
		return cand, strings.HasSuffix(cand.Text(src), "-#}")
	default:
		return syntax.Token{}, false
	}
}

func buildBeforeCommentNoqaEdit(snips noqaCodeStrings, src string, insertAt, lineStart int) *Edit {
	text := snips.blockBefore
	if insertAt > lineStart && !isHorizWS(src[insertAt-1]) {
		text = snips.blockBeforePad
	}

	return &Edit{
		Start:   insertAt,
		End:     insertAt,
		NewText: text,
	}
}

func isLineCommentToken(tok syntax.Token, src string) bool {
	if tok.Kind != syntax.TokenComment {
		return false
	}

	text := tok.Text(src)

	return strings.HasPrefix(text, "--") || strings.HasPrefix(text, "#") || strings.HasPrefix(text, "//")
}

func isUnsafeNoqaLineEnd(
	src string,
	tokens []syntax.Token,
	tokIdx int,
	tok syntax.Token,
	lineStart int,
	lineEnd int,
) bool {
	if isUnsafeNoqaToken(src, tokens, tokIdx, tok, lineEnd) {
		return true
	}

	if tok.Kind == syntax.TokenWhitespace && int(tok.Start) > lineStart {
		if prevTok, prevIdx, ok := syntax.TokenAt(tokens, int(tok.Start)-1); ok {
			if isUnsafeNoqaToken(src, tokens, prevIdx, prevTok, lineEnd) {
				return true
			}
		}
	}

	return false
}

func isUnsafeEmptyNoqaLine(src string, tokens []syntax.Token, lineEnd int) bool {
	if lineEnd < len(src) {
		tok, _, ok := syntax.TokenAt(tokens, lineEnd)
		if !ok {
			return false
		}

		if isMultilineLiteralOrCommentKind(tok.Kind) {
			return true
		}

		return tok.Mode == syntax.ModeJinjaExpr ||
			tok.Mode == syntax.ModeJinjaTag ||
			tok.Mode == syntax.ModeJinjaRaw
	}

	tok, tokIdx, ok := syntax.TokenBefore(tokens, lineEnd)
	if !ok {
		return false
	}

	if tok.Unclosed && isMultilineLiteralOrCommentKind(tok.Kind) {
		return true
	}

	switch tok.Mode {
	case syntax.ModeJinjaExpr:
		return tok.Kind != syntax.TokenJinjaExprClose
	case syntax.ModeJinjaTag:
		if tok.Kind != syntax.TokenJinjaBlockClose {
			return true
		}

		return opensJinjaRawBlock(src, tokens, tokIdx)
	case syntax.ModeJinjaRaw:
		return true
	default:
		return false
	}
}

func isUnsafeNoqaToken(
	src string,
	tokens []syntax.Token,
	tokIdx int,
	tok syntax.Token,
	lineEnd int,
) bool {
	if isMultilineLiteralOrComment(tok, lineEnd) {
		return true
	}

	switch tok.Mode {
	case syntax.ModeJinjaExpr:
		return tok.Kind != syntax.TokenJinjaExprClose
	case syntax.ModeJinjaTag:
		if tok.Kind != syntax.TokenJinjaBlockClose {
			return true
		}

		return opensJinjaRawBlock(src, tokens, tokIdx)
	case syntax.ModeJinjaRaw:
		return true
	default:
		return false
	}
}

func opensJinjaRawBlock(src string, tokens []syntax.Token, closeIdx int) bool {
	if closeIdx+1 < len(tokens) {
		next := tokens[closeIdx+1]

		return next.Kind == syntax.TokenJinjaRawBody || next.Mode == syntax.ModeJinjaRaw
	}

	for i := closeIdx - 1; i >= 0; i-- {
		t := tokens[i]
		if t.Kind == syntax.TokenJinjaBlockOpen || t.Mode != syntax.ModeJinjaTag {
			return false
		}

		if t.Kind == syntax.TokenJinjaTagKeyword {
			return t.Text(src) == "raw"
		}
	}

	return false
}

func isMultilineLiteralOrComment(tok syntax.Token, lineEnd int) bool {
	if int(tok.End) <= lineEnd && !tok.Unclosed {
		return false
	}

	return isMultilineLiteralOrCommentKind(tok.Kind)
}

func isMultilineLiteralOrCommentKind(kind syntax.TokenKind) bool {
	switch kind {
	case syntax.TokenString,
		syntax.TokenBytes,
		syntax.TokenComment,
		syntax.TokenJinjaComment,
		syntax.TokenJinjaRawBody,
		syntax.TokenJinjaString,
		syntax.TokenBacktickIdent:
		return true
	default:
		return false
	}
}

func containsNoqaOrBqlint(raw string) bool {
	return containsASCIIFold(raw, "noqa") ||
		containsASCIIFold(raw, "bqlint:") ||
		syntax.ContainsDirectiveMarker(raw)
}

func hasASCIIPrefixFold(s, lowerPrefix string) bool {
	if len(s) < len(lowerPrefix) {
		return false
	}

	for i := range len(lowerPrefix) {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}

		if c != lowerPrefix[i] {
			return false
		}
	}

	return true
}

func containsASCIIFold(s, lowerNeedle string) bool {
	n := len(lowerNeedle)
	if n == 0 {
		return true
	}

	if len(s) < n {
		return false
	}

	firstLo := lowerNeedle[0]
	firstHi := firstLo
	if firstLo >= 'a' && firstLo <= 'z' {
		firstHi = firstLo - ('a' - 'A')
	}

	limit := len(s) - n
	for i := 0; i <= limit; i++ {
		c := s[i]
		if c != firstLo && c != firstHi {
			continue
		}

		if hasASCIIPrefixFold(s[i:], lowerNeedle) {
			return true
		}
	}

	return false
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

func parseDirectiveBody(
	body string,
	bodyStart int,
	tok syntax.Token,
	li *syntax.LineIndex,
) (NoqaDirective, bool) {
	leadWS := countAnyWS(body)
	trimmed := trimRightAnyWS(body[leadWS:])
	startOff := bodyStart + leadWS
	line := li.PositionAt(int(tok.Start)).Line

	dir := NoqaDirective{
		Line:        line,
		CommentSpan: syntax.ByteSpan{Start: int(tok.Start), End: int(tok.End)},
		ColonOffset: -1,
	}

	lower := strings.ToLower(trimmed)
	switch {
	case strings.HasPrefix(lower, "noqa"):
		return parseNoqaDirective(trimmed, lower, startOff, dir)
	case strings.HasPrefix(lower, "bqlint:"):
		return parseBqlintDirective(trimmed, lower, startOff, dir)
	case strings.HasPrefix(lower, "bqlang:"):
		return parseBqlangLintDirective(trimmed, lower, startOff, dir)
	default:
		return NoqaDirective{}, false
	}
}

func parseBqlangLintDirective(trimmed, lower string, startOff int, dir NoqaDirective) (NoqaDirective, bool) {
	rest := trimmed[len("bqlang:"):]
	off := startOff + len("bqlang:")
	ws := countHorizWS(rest)
	rest = rest[ws:]
	off += ws
	lowerRest := lower[len("bqlang:")+ws:]

	if !strings.HasPrefix(lowerRest, "lint") || len(lowerRest) <= len("lint") || !isHorizWS(lowerRest[len("lint")]) {
		return NoqaDirective{}, false
	}

	// Delegate to the bqlint verb parser starting after "lint".
	afterLint := rest[len("lint"):]
	afterOff := off + len("lint")

	return parseBqlintDirectiveBody(afterLint, afterOff, dir)
}

func parseNoqaDirective(trimmed, lower string, startOff int, dir NoqaDirective) (NoqaDirective, bool) {
	if len(lower) > 4 && !isHorizWS(lower[4]) && lower[4] != ':' {
		return NoqaDirective{}, false
	}

	rest := trimmed[4:]
	off := startOff + 4
	ws := countHorizWS(rest)
	rest = rest[ws:]
	off += ws

	if rest == "" || isExplanationStart(rest) {
		dir.Kind = DirectiveBlanket
		dir.Blanket = true

		return dir, true
	}

	if rest[0] != ':' {
		return NoqaDirective{}, false
	}

	rest = rest[1:]
	off++
	dir.ColonOffset = off
	ws = countHorizWS(rest)
	rest = rest[ws:]
	off += ws

	lowerRest := strings.ToLower(rest)
	switch {
	case hasKeywordArg(lowerRest, "disable"):
		arg, argOff := stripKeywordArg(rest, off, "disable")
		dir.Kind = DirectiveDisable
		dir.Entries = parseCodeList(arg, argOff, false)

		return dir, true
	case hasKeywordArg(lowerRest, "enable"):
		arg, argOff := stripKeywordArg(rest, off, "enable")
		dir.Kind = DirectiveEnable
		dir.Entries = parseCodeList(arg, argOff, false)

		return dir, true
	case hasKeywordOrEmpty(lowerRest, "next-line"):
		arg, argOff := stripNextLineArg(rest, off, "next-line")
		dir.Kind = DirectiveIgnoreNextLine
		dir.Entries = parseCodeList(arg, argOff, true)
		trimmedArg := strings.TrimSpace(arg)
		dir.Blanket = len(dir.Entries) == 0 && (trimmedArg == "" || isExplanationStart(trimmedArg))

		return dir, true
	default:
		dir.Kind = DirectiveCodes
		dir.Entries = parseCodeList(rest, off, false)

		return dir, true
	}
}

func parseBqlintDirective(trimmed, _ string, startOff int, dir NoqaDirective) (NoqaDirective, bool) {
	return parseBqlintDirectiveBody(trimmed[len("bqlint:"):], startOff+len("bqlint:"), dir)
}

func parseBqlintDirectiveBody(rest string, off int, dir NoqaDirective) (NoqaDirective, bool) {
	ws := countHorizWS(rest)
	rest = rest[ws:]
	off += ws

	lowerRest := strings.ToLower(rest)
	switch {
	case hasWordBoundary(lowerRest, "skip"):
		dir.Kind = DirectiveSkip
		dir.Blanket = true

		return dir, true
	case hasKeywordArg(lowerRest, "ignore"):
		arg, argOff := stripKeywordArg(rest, off, "ignore")
		dir.Kind = DirectiveFileIgnore
		dir.Entries = parseCodeList(arg, argOff, false)

		return dir, true
	case hasKeywordOrEmpty(lowerRest, "ignore-next-line"):
		arg, argOff := stripNextLineArg(rest, off, "ignore-next-line")
		dir.Kind = DirectiveIgnoreNextLine
		dir.Entries = parseCodeList(arg, argOff, true)
		trimmedArg := strings.TrimSpace(arg)
		dir.Blanket = len(dir.Entries) == 0 && (trimmedArg == "" || isExplanationStart(trimmedArg))

		return dir, true
	case hasKeywordOrEmpty(lowerRest, "disable-next-line"):
		arg, argOff := stripNextLineArg(rest, off, "disable-next-line")
		dir.Kind = DirectiveIgnoreNextLine
		dir.Entries = parseCodeList(arg, argOff, true)
		trimmedArg := strings.TrimSpace(arg)
		dir.Blanket = len(dir.Entries) == 0 && (trimmedArg == "" || isExplanationStart(trimmedArg))

		return dir, true
	case hasKeywordArg(lowerRest, "disable"):
		arg, argOff := stripKeywordArg(rest, off, "disable")
		dir.Kind = DirectiveDisable
		dir.Entries = parseCodeList(arg, argOff, false)

		return dir, true
	case hasKeywordArg(lowerRest, "enable"):
		arg, argOff := stripKeywordArg(rest, off, "enable")
		dir.Kind = DirectiveEnable
		dir.Entries = parseCodeList(arg, argOff, false)

		return dir, true
	default:
		return NoqaDirective{}, false
	}
}

func parseCodeList(raw string, baseOffset int, allowSpaceSep bool) []NoqaCodeEntry {
	var entries []NoqaCodeEntry
	pos := 0
	sawComma := false

	for pos < len(raw) {
		pos, sawComma = skipCodeSeparators(raw, pos, sawComma)
		if pos >= len(raw) || isExplanationStart(raw[pos:]) {
			break
		}

		tokStr, nextPos := readCodeToken(raw, pos)
		if tokStr == "" {
			break
		}

		pos = nextPos
		if len(entries) > 0 && !sawComma && !allowSpaceSep {
			if _, ok := resolveNoqaSelector(tokStr); !ok {
				break
			}
		}

		entries = append(entries, makeNoqaCodeEntry(tokStr, baseOffset+pos-len(tokStr), baseOffset+pos))
		sawComma = false
	}

	return entries
}

func skipCodeSeparators(raw string, pos int, sawComma bool) (int, bool) {
	for pos < len(raw) && (isHorizWS(raw[pos]) || raw[pos] == ',' || raw[pos] == '\r' || raw[pos] == '\n') {
		if raw[pos] == ',' {
			sawComma = true
		}

		pos++
	}

	return pos, sawComma
}

func readCodeToken(raw string, pos int) (string, int) {
	start := pos
	for pos < len(raw) && !isCodeDelimiter(raw[pos]) {
		if pos > start && isExplanationStart(raw[pos:]) {
			break
		}

		pos++
	}

	return raw[start:pos], pos
}

func makeNoqaCodeEntry(raw string, start, end int) NoqaCodeEntry {
	sel, ok := resolveNoqaSelector(raw)
	if !ok {
		return NoqaCodeEntry{
			Raw:   raw,
			Span:  syntax.ByteSpan{Start: start, End: end},
			Known: false,
		}
	}

	return NoqaCodeEntry{
		Raw:      raw,
		Span:     syntax.ByteSpan{Start: start, End: end},
		Selector: sel.name,
		Rules:    sel.rules,
		Known:    true,
	}
}

type resolvedNoqaSel struct {
	name  string
	rules RuleSet
}

func resolveNoqaSelector(raw string) (resolvedNoqaSel, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return resolvedNoqaSel{}, false
	}

	upper := strings.ToUpper(trimmed)
	if upper == "ALL" {
		return resolvedNoqaSel{name: "ALL", rules: globalRegistry.allSet}, true
	}

	if p, ok := bqconfig.LookupRulePreset(trimmed); ok {
		name := p.Name()
		if p == bqconfig.PresetAll {
			// "@all" is a blanket entry, as "ALL" is (see entryMaybeUsed).
			name = "ALL"
		}

		return resolvedNoqaSel{name: name, rules: globalRegistry.byPreset[p]}, true
	}

	if set, ok := globalRegistry.byPrefix[upper]; ok {
		return resolvedNoqaSel{name: upper, rules: set}, true
	}

	if id, ok := lookupRuleID(trimmed); ok {
		return resolvedNoqaSel{
			name:  globalRegistry.rules[id].Code,
			rules: RuleSet{}.With(id),
		}, true
	}

	return resolvedNoqaSel{}, false
}

func resolveNextLineTarget(
	src string,
	tokens []syntax.Token,
	li *syntax.LineIndex,
	stmts []syntax.StatementSpan,
	commentTokIdx int,
	directiveLine int,
) (int, int) {
	targetLine := -1
	targetOff := -1

	for i := commentTokIdx + 1; i < len(tokens); i++ {
		tok := tokens[i]
		if tok.IsTrivia() {
			continue
		}

		if tok.Kind == syntax.TokenInvalid && strings.TrimSpace(tok.Text(src)) == "" {
			continue
		}

		line := li.PositionAt(int(tok.Start)).Line
		if line <= directiveLine {
			continue
		}

		targetLine = line
		targetOff = int(tok.Start)

		break
	}

	if targetLine < 0 {
		nextLine := directiveLine + 1
		if nextLine < li.LineCount() {
			return nextLine, nextLine
		}

		return math.MaxInt, math.MaxInt
	}

	commentEnd := int(tokens[commentTokIdx].End)
	for _, sp := range stmts {
		if sp.Start >= commentEnd && sp.Start <= targetOff && li.PositionAt(sp.Start).Line == targetLine {
			endLine := li.PositionAt(max(sp.End-1, sp.Start)).Line

			return targetLine, endLine
		}
	}

	return targetLine, targetLine
}

func isAnyWS(b byte) bool {
	return b == ' ' || b == '\t' || b == '\r' || b == '\n'
}

func countAnyWS(s string) int {
	i := 0
	for i < len(s) && isAnyWS(s[i]) {
		i++
	}

	return i
}

func trimRightAnyWS(s string) string {
	end := len(s)
	for end > 0 && isAnyWS(s[end-1]) {
		end--
	}

	return s[:end]
}

func isHorizWS(b byte) bool {
	return b == ' ' || b == '\t'
}

func countHorizWS(s string) int {
	i := 0
	for i < len(s) && isHorizWS(s[i]) {
		i++
	}

	return i
}

func isCodeDelimiter(b byte) bool {
	return b == ',' || isHorizWS(b) || b == '(' || b == '\r' || b == '\n'
}

func isExplanationStart(s string) bool {
	if s == "" {
		return false
	}

	if strings.HasPrefix(s, "--") || strings.HasPrefix(s, "//") || s[0] == '#' || s[0] == '(' {
		return true
	}

	return hasASCIIPrefixFold(s, "reason=")
}

func hasWordBoundary(lower, kw string) bool {
	if !strings.HasPrefix(lower, kw) {
		return false
	}

	if len(lower) == len(kw) {
		return true
	}

	next := lower[len(kw)]

	return isHorizWS(next) || isExplanationStart(lower[len(kw):])
}

func hasKeywordArg(lower, kw string) bool {
	if !strings.HasPrefix(lower, kw) {
		return false
	}

	if len(lower) == len(kw) {
		return false
	}

	next := lower[len(kw)]

	return next == '=' || isHorizWS(next)
}

func stripKeywordArg(raw string, off int, kw string) (string, int) {
	rest := raw[len(kw):]
	off += len(kw)
	ws := countHorizWS(rest)
	rest = rest[ws:]
	off += ws
	if strings.HasPrefix(rest, "=") {
		rest = rest[1:]
		off++
	}

	ws = countHorizWS(rest)

	return rest[ws:], off + ws
}

func hasKeywordOrEmpty(lower, kw string) bool {
	if !strings.HasPrefix(lower, kw) {
		return false
	}

	if len(lower) == len(kw) {
		return true
	}

	next := lower[len(kw)]

	return isHorizWS(next) || next == ':' || next == '='
}

func stripNextLineArg(raw string, off int, kw string) (string, int) {
	rest := raw[len(kw):]
	off += len(kw)
	ws := countHorizWS(rest)
	rest = rest[ws:]
	off += ws
	if strings.HasPrefix(rest, ":") || strings.HasPrefix(rest, "=") {
		rest = rest[1:]
		off++
	}

	ws = countHorizWS(rest)

	return rest[ws:], off + ws
}
