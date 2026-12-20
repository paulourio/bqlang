package syntax

import (
	"fmt"
	"slices"
	"sort"
	"strings"
)

// BranchKind identifies the Jinja2 tag that starts a secondary conditional branch.
type BranchKind uint8

const (
	// BranchElif represents an {% elif ... %} branch.
	BranchElif BranchKind = iota + 1
	// BranchElse represents an {% else %} branch.
	BranchElse
)

// String returns the human-readable name of k.
func (k BranchKind) String() string {
	switch k {
	case BranchElif:
		return "elif"
	case BranchElse:
		return "else"
	default:
		return "unknown"
	}
}

// BranchSpan records a secondary {% elif %} or {% else %} branch blanked in the primary projection.
type BranchSpan struct {
	Kind       BranchKind
	TagStart   int
	TagEnd     int
	BodyStart  int
	BodyEnd    int
	BlockStart int
	BlockEnd   int
	Depth      int
	Closed     bool
}

// ExprPlaceholder records a {{ expr }} substitution in ProjectedSQL.
type ExprPlaceholder struct {
	Index       int
	Placeholder string
	Standalone  bool
	OrigStart   int
	OrigEnd     int
	ShadowStart int
	ShadowEnd   int
}

type segmentKind uint8

const (
	segOneToOne segmentKind = iota
	segJinjaBlanked
	segSubstituted
)

type offsetSegment struct {
	origStart   int
	origEnd     int
	shadowStart int
	shadowEnd   int
	kind        segmentKind
}

// OffsetMap translates byte offsets between original source and ProjectedSQL.SQL.
type OffsetMap struct {
	origLen   int
	shadowLen int
	segments  []offsetSegment
}

// ShadowByteToOrig maps a byte offset in ProjectedSQL.SQL back to the original source.
// For 1:1 segments and segment boundaries (including len(shadow)), ok is true.
// Strictly inside a synthetic {{ expr }} replacement, it returns (origStart, false).
func (m *OffsetMap) ShadowByteToOrig(shadowOff int) (int, bool) {
	if m == nil || shadowOff < 0 || shadowOff > m.shadowLen {
		return 0, false
	}
	if shadowOff == m.shadowLen {
		return m.origLen, true
	}

	idx := sort.Search(len(m.segments), func(i int) bool {
		return m.segments[i].shadowEnd > shadowOff
	})
	if idx >= len(m.segments) {
		return m.origLen, true
	}

	seg := m.segments[idx]
	if seg.kind != segSubstituted {
		return seg.origStart + (shadowOff - seg.shadowStart), true
	}
	if shadowOff == seg.shadowStart {
		return seg.origStart, true
	}

	return seg.origStart, false
}

// ShadowRangeToOrig maps a byte range [start, end) in ProjectedSQL.SQL back to
// [origStart, origEnd) in the original source. contiguous is true only when the
// entire range lies within 1:1 SQL/comment segments without crossing any
// substituted {{ expr }} placeholder or blanked Jinja tag/branch/block.
func (m *OffsetMap) ShadowRangeToOrig(start, end int) (origStart, origEnd int, contiguous bool) {
	if m == nil || start < 0 || end < start || end > m.shadowLen {
		return 0, 0, false
	}

	if m.shadowLen == 0 {
		return 0, 0, m.origLen == 0
	}

	if start == end {
		return m.emptyShadowRangeToOrig(start)
	}

	startIdx := sort.Search(len(m.segments), func(i int) bool {
		return m.segments[i].shadowEnd > start
	})
	endIdx := sort.Search(len(m.segments), func(i int) bool {
		return m.segments[i].shadowEnd > end-1
	})
	if startIdx >= len(m.segments) || endIdx >= len(m.segments) {
		return 0, 0, false
	}

	sSeg := m.segments[startIdx]
	eSeg := m.segments[endIdx]

	if sSeg.kind != segSubstituted {
		origStart = sSeg.origStart + (start - sSeg.shadowStart)
	} else {
		origStart = sSeg.origStart
	}

	if eSeg.kind != segSubstituted {
		origEnd = eSeg.origStart + (end - eSeg.shadowStart)
	} else {
		origEnd = eSeg.origEnd
	}

	contiguous = true
	for i := startIdx; i <= endIdx; i++ {
		if m.segments[i].kind != segOneToOne {
			contiguous = false

			break
		}
	}

	return origStart, origEnd, contiguous
}

func (m *OffsetMap) emptyShadowRangeToOrig(off int) (origStart, origEnd int, contiguous bool) {
	if off == m.shadowLen {
		return m.origLen, m.origLen, true
	}

	idx := sort.Search(len(m.segments), func(i int) bool {
		return m.segments[i].shadowEnd > off
	})
	if idx >= len(m.segments) {
		return m.origLen, m.origLen, true
	}

	seg := m.segments[idx]
	if seg.kind == segOneToOne {
		pos := seg.origStart + (off - seg.shadowStart)

		return pos, pos, true
	}

	if off == seg.shadowStart && idx > 0 && m.segments[idx-1].kind == segOneToOne {
		return seg.origStart, seg.origStart, true
	}

	pos := seg.origStart
	if seg.kind == segJinjaBlanked {
		pos = seg.origStart + (off - seg.shadowStart)
	}

	return pos, pos, false
}

// OrigByteToShadow maps a byte offset in the original source to ProjectedSQL.SQL.
func (m *OffsetMap) OrigByteToShadow(origOff int) int {
	if m == nil || origOff <= 0 {
		return 0
	}
	if origOff >= m.origLen {
		return m.shadowLen
	}

	idx := sort.Search(len(m.segments), func(i int) bool {
		return m.segments[i].origEnd > origOff
	})
	if idx >= len(m.segments) {
		return m.shadowLen
	}

	seg := m.segments[idx]
	if seg.kind != segSubstituted {
		return seg.shadowStart + (origOff - seg.origStart)
	}

	return seg.shadowStart
}

// ProjectedSQL holds the projected SQL string and metadata for analysis and diagnostics.
type ProjectedSQL struct {
	SQL       string
	OffsetMap *OffsetMap
	Branches  []BranchSpan
	Exprs     []ExprPlaceholder
}

// StatementSpan represents a single top-level SQL statement [Start, End) in src.
type StatementSpan struct {
	Start        int
	End          int
	HasSemicolon bool
}

// ProjectSQL projects mixed GoogleSQL and Jinja2/dbt source into parseable SQL.
// Comments, Jinja control tags, and secondary {% elif %}/{% else %} branches are blanked
// to equal-length horizontal spaces preserving '\r'/'\n', while {{ expr }} is replaced
// with a synthetic identifier or standalone SELECT statement tracked in OffsetMap.
func ProjectSQL(src string, tokens []Token) ProjectedSQL {
	return project(src, tokens, nil)
}

// ProjectBranch projects src with the specified secondary BranchSpan active instead
// of the enclosing block's primary branch.
func ProjectBranch(src string, tokens []Token, branch BranchSpan) ProjectedSQL {
	return project(src, tokens, []BranchSpan{branch})
}

// project projects src with every branch in targets active. A target selects
// itself in its own block and, in every enclosing block, the branch whose body
// contains it. Targets must not demand different branches of one block (see
// branchLayers); any single target is valid.
func project(src string, tokens []Token, targets []BranchSpan) ProjectedSQL {
	return projectBatch(src, tokens, targets).ProjectedSQL
}

// batchProjection is a projection of several targets together with what
// ResolveBranches needs to compare it with each target's own projection.
type batchProjection struct {
	ProjectedSQL

	// blocks and selected are the projector's block analysis and per-block
	// branch choice (see projector.selected).
	blocks   map[int]*jinjaBlockMeta
	selected map[int]int
	// tainted holds the TagStart of every target whose body holds a
	// {{ expr }} that could not be projected as the target's own projection
	// projects it (see projector.standaloneExpr).
	tainted map[int]bool
}

func projectBatch(src string, tokens []Token, targets []BranchSpan) batchProjection {
	if src == "" {
		return batchProjection{ProjectedSQL: ProjectedSQL{OffsetMap: &OffsetMap{}}}
	}
	if tokens == nil {
		tokens = Scan(src)
	}

	if out, ok := projectWithoutJinja(src, tokens, targets); ok {
		return out
	}

	return projectBatchFull(src, tokens, targets)
}

// projectBatchFull is projectBatch without the shortcut for text without
// Jinja; tests compare the two.
func projectBatchFull(src string, tokens []Token, targets []BranchSpan) batchProjection {
	blocks := analyzeJinjaBlocks(src, tokens)
	p := projector{
		src:              src,
		tokens:           tokens,
		blocks:           blocks,
		selected:         selectBranches(blocks, targets),
		buf:              make([]byte, 0, len(src)+64),
		identBridgeStart: -1,
	}
	if len(targets) > 1 {
		p.members = make(map[int]int, len(targets))
		for _, t := range targets {
			p.members[t.BlockStart] = t.TagStart
		}
	}
	p.run()

	return batchProjection{
		ProjectedSQL: ProjectedSQL{
			SQL: string(p.buf),
			OffsetMap: &OffsetMap{
				origLen:   len(src),
				shadowLen: len(p.buf),
				segments:  p.segments,
			},
			Branches: p.branches,
			Exprs:    p.exprs,
		},
		blocks:   blocks,
		selected: p.selected,
		tainted:  p.tainted,
	}
}

type jinjaBlockMeta struct {
	blockStart int
	blockEnd   int
	kw         string
	closed     bool
	branches   []BranchSpan
}

type pendingBranchMeta struct {
	kind     BranchKind
	tagStart int
	tagEnd   int
}

type blockMetaFrame struct {
	metaIdx int
	depth   int
	pending *pendingBranchMeta
}

func analyzeJinjaBlocks(src string, tokens []Token) map[int]*jinjaBlockMeta {
	metas := make([]*jinjaBlockMeta, 0)
	byTagStart := make(map[int]*jinjaBlockMeta)
	var stack []blockMetaFrame

	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		if tok.Kind == TokenComment && len(stack) > 0 {
			WalkLineCommentJinjaTags(src, tok, func(tag LineCommentJinjaTag) bool {
				metas, stack = stepMetaBlockTag(metas, byTagStart, stack, tag.Keyword, tag.HasAssign, tag.Start, tag.End, len(src))

				return true
			})

			continue
		}
		if tok.Kind != TokenJinjaBlockOpen {
			continue
		}
		endIdx, kw, hasAssign := readJinjaTagInfo(src, tokens, i)
		tagStart := int(tok.Start)
		tagEnd := int(tokens[endIdx].End)
		metas, stack = stepMetaBlockTag(metas, byTagStart, stack, kw, hasAssign, tagStart, tagEnd, len(src))
		i = endIdx
	}

	finalizeUnclosedMetas(metas, stack, len(src))

	return byTagStart
}

func stepMetaBlockTag(
	metas []*jinjaBlockMeta,
	byTagStart map[int]*jinjaBlockMeta,
	stack []blockMetaFrame,
	kw string,
	hasAssign bool,
	tagStart, tagEnd, srcLen int,
) ([]*jinjaBlockMeta, []blockMetaFrame) {
	switch kw {
	case "if", "for", "macro", "call", "filter", "with", "raw":
		m := &jinjaBlockMeta{
			blockStart: tagStart,
			blockEnd:   srcLen,
			kw:         kw,
		}
		metas = append(metas, m)
		byTagStart[tagStart] = m
		stack = append(stack, blockMetaFrame{metaIdx: len(metas) - 1, depth: len(stack) + 1})
	case "set":
		if !hasAssign {
			m := &jinjaBlockMeta{
				blockStart: tagStart,
				blockEnd:   srcLen,
				kw:         kw,
			}
			metas = append(metas, m)
			byTagStart[tagStart] = m
			stack = append(stack, blockMetaFrame{metaIdx: len(metas) - 1, depth: len(stack) + 1})
		}
	case "elif", "else":
		stack = handleMetaBranch(metas, stack, kw, tagStart, tagEnd)
	default:
		if opener, isEnd := jinjaEndTagPair[kw]; isEnd {
			stack = handleMetaClose(metas, stack, opener, tagStart, tagEnd)
		}
	}

	return metas, stack
}

var jinjaEndTagPair = map[string]string{
	"endif":     "if",
	"endfor":    "for",
	"endmacro":  "macro",
	"endcall":   "call",
	"endfilter": "filter",
	"endset":    "set",
	"endwith":   "with",
	"endraw":    "raw",
}

func handleMetaBranch(metas []*jinjaBlockMeta, stack []blockMetaFrame, kw string, tagStart, tagEnd int) []blockMetaFrame {
	for idx := len(stack) - 1; idx >= 0; idx-- {
		m := metas[stack[idx].metaIdx]
		if m.kw != "if" && (m.kw != "for" || kw != "else") {
			continue
		}
		if stack[idx].pending != nil {
			pb := stack[idx].pending
			m.branches = append(m.branches, BranchSpan{
				Kind:       pb.kind,
				TagStart:   pb.tagStart,
				TagEnd:     pb.tagEnd,
				BodyStart:  pb.tagEnd,
				BodyEnd:    tagStart,
				BlockStart: m.blockStart,
				Depth:      stack[idx].depth,
			})
		}
		kind := BranchElse
		if kw == "elif" {
			kind = BranchElif
		}
		stack[idx].pending = &pendingBranchMeta{
			kind:     kind,
			tagStart: tagStart,
			tagEnd:   tagEnd,
		}

		break
	}

	return stack
}

func handleMetaClose(metas []*jinjaBlockMeta, stack []blockMetaFrame, opener string, tagStart, tagEnd int) []blockMetaFrame {
	for idx, frame := range slices.Backward(stack) {
		m := metas[frame.metaIdx]
		if m.kw != opener {
			continue
		}
		closeMetaFrame(metas, stack[idx:], tagStart, tagEnd, true)

		return stack[:idx]
	}

	return stack
}

func finalizeUnclosedMetas(metas []*jinjaBlockMeta, stack []blockMetaFrame, eof int) {
	closeMetaFrame(metas, stack, eof, eof, false)
}

func closeMetaFrame(metas []*jinjaBlockMeta, frames []blockMetaFrame, bodyEnd, blockEnd int, closed bool) {
	for _, f := range frames {
		m := metas[f.metaIdx]
		m.blockEnd = blockEnd
		m.closed = closed
		if f.pending != nil {
			m.branches = append(m.branches, BranchSpan{
				Kind:       f.pending.kind,
				TagStart:   f.pending.tagStart,
				TagEnd:     f.pending.tagEnd,
				BodyStart:  f.pending.tagEnd,
				BodyEnd:    bodyEnd,
				BlockStart: m.blockStart,
				BlockEnd:   blockEnd,
				Depth:      f.depth,
				Closed:     closed,
			})
			f.pending = nil
		}
		for bIdx := range m.branches {
			m.branches[bIdx].BlockEnd = blockEnd
			m.branches[bIdx].Closed = closed
		}
	}
}

type projFrame struct {
	meta        *jinjaBlockMeta
	depth       int
	inSecondary bool
	blanking    bool
	// unselected makes the frame project its primary branch whatever the
	// selection; atLineEndOrComment sets it on the blocks it opens while
	// simulating a member's own projection.
	unselected bool
	openBranch *BranchSpan
}

type projector struct {
	src    string
	tokens []Token
	blocks map[int]*jinjaBlockMeta
	// selected maps a block's start offset to the TagStart of the secondary
	// branch projected in place of its primary branch. Blocks absent from it
	// keep their primary branch; nil projects every block's primary branch.
	selected map[int]int

	buf              []byte
	identBridgeStart int
	caseDepth        int
	segments         []offsetSegment
	branches         []BranchSpan
	exprs            []ExprPlaceholder
	stack            []projFrame
	inStatement      bool

	// The fields below are set only when several targets are projected
	// together; members maps each target's block start to its TagStart.
	//
	// Up to a member's body, the batched text differs from the member's own
	// projection only inside selected blocks off the member's path, which
	// have all closed by then. The inStatement and atLineBegin inputs of a
	// {{ expr }} therefore match the member's own projection unless such a
	// block closed after the last token that fixes them: stmtDirty and
	// lineDirty record that a selected block closed since the last token
	// fixing inStatement, and since the last line break or visible text.
	// tainted collects members whose body holds an expression those inputs
	// leave undecided.
	members   map[int]int
	stmtDirty bool
	lineDirty bool
	tainted   map[int]bool
}

func isStackBlanking(stack []projFrame) bool {
	for _, frame := range slices.Backward(stack) {
		if frame.blanking {
			return true
		}
	}

	return false
}

func (p *projector) isBlanking() bool {
	return isStackBlanking(p.stack)
}

func (p *projector) run() {
	for i := 0; i < len(p.tokens); i++ {
		tok := p.tokens[i]
		switch tok.Kind {
		case TokenJinjaBlockOpen:
			i = p.handleBlockTag(i)
		case TokenJinjaExprOpen:
			i = p.handleExprTag(i)
		case TokenComment:
			p.handleCommentToken(tok)
		case TokenJinjaComment:
			kind := segOneToOne
			if p.isBlanking() {
				kind = segJinjaBlanked
			}
			// Jinja comments render to empty text, so single-line {# ... #}
			// inside a composite identifier must keep identBridgeStart active.
			p.appendBlankedKeepBridge(int(tok.Start), int(tok.End), kind)
		case TokenJinjaRawBody:
			p.appendBlanked(int(tok.Start), int(tok.End), segJinjaBlanked)
		default:
			switch {
			case p.isBlanking():
				p.appendBlanked(int(tok.Start), int(tok.End), segJinjaBlanked)
			case int(tok.Start) == 0 && tok.Kind == TokenWhitespace && strings.HasPrefix(p.src, UTF8BOM):
				// A leading byte order mark becomes equal-length spaces.
				p.appendBlanked(int(tok.Start), int(tok.End), segOneToOne)
			default:
				p.copyAndTrackToken(i, tok)
			}
		}
	}
	p.flushUnclosedBranches()
}

func (p *projector) copyAndTrackToken(i int, tok Token) {
	bridged := false
	if p.identBridgeStart >= 0 && p.identBridgeStart < len(p.buf) &&
		(tok.Kind == TokenNumber || (tok.Kind == TokenIdent && !p.isSQLClauseOrOperatorKeywordAt(i))) {
		p.bridgeBlankedIdentRun()
		bridged = true
	}
	p.appendCopied(int(tok.Start), int(tok.End))
	p.updateIdentBridgeAfterCopy(tok, bridged)
	p.trackCaseDepth(tok)
	p.trackStatementState(tok)
	p.trackBatchState(tok)
}

func (p *projector) updateIdentBridgeAfterCopy(tok Token, bridged bool) {
	if tok.Kind == TokenIdent && !IsReservedKeyword(tok.Text(p.src)) {
		p.identBridgeStart = len(p.buf)

		return
	}
	if bridged && tok.Kind == TokenNumber && isASCIIDigits(tok.Text(p.src)) {
		p.identBridgeStart = len(p.buf)

		return
	}
	p.identBridgeStart = -1
}

func isASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}

	return true
}

func (p *projector) trackCaseDepth(tok Token) {
	if tok.Kind == TokenPunct && tok.Text(p.src) == ";" {
		p.caseDepth = 0

		return
	}
	if tok.Kind != TokenIdent {
		return
	}
	word := tok.Text(p.src)
	if strings.EqualFold(word, "CASE") {
		p.caseDepth++
	} else if strings.EqualFold(word, "END") && p.caseDepth > 0 {
		p.caseDepth--
	}
}

func isNonQueryBlockKeyword(kw string) bool {
	switch kw {
	case "macro", "call", "filter", "set", "raw":
		return true
	default:
		return false
	}
}

func inBlankedNonQueryBlockOnStack(stack []projFrame, upTo int) bool {
	for i := 0; i < upTo && i < len(stack); i++ {
		f := stack[i]
		if f.blanking && f.meta != nil && isNonQueryBlockKeyword(f.meta.kw) {
			return true
		}
	}

	return false
}

func (p *projector) inBlankedNonQueryBlock(upTo int) bool {
	return inBlankedNonQueryBlockOnStack(p.stack, upTo)
}

func (p *projector) flushUnclosedBranches() {
	eof := len(p.src)
	for i, f := range slices.Backward(p.stack) {
		if f.openBranch != nil && !p.inBlankedNonQueryBlock(i) {
			b := *f.openBranch
			b.BodyEnd = eof
			b.BlockEnd = eof
			b.Closed = false
			p.branches = append(p.branches, b)
		}
	}
}

func (p *projector) trackStatementState(tok Token) {
	if tok.IsTrivia() {
		return
	}
	if tok.Kind == TokenPunct && p.src[tok.Start] == ';' {
		p.inStatement = false

		return
	}
	p.inStatement = true
}

// trackBatchState clears the dirty flags of a batched projection after a
// copied token: a line break or any visible token fixes atLineBegin, and a
// non-trivia token also fixes inStatement, as in every member's own
// projection.
func (p *projector) trackBatchState(tok Token) {
	if p.members == nil {
		return
	}
	if !tok.IsTrivia() {
		p.stmtDirty = false
		p.lineDirty = false

		return
	}
	if p.lineDirty && strings.ContainsAny(p.src[tok.Start:tok.End], "\r\n") {
		p.lineDirty = false
	}
}

func (p *projector) handleCommentToken(tok Token) {
	if len(p.stack) > 0 {
		cursor := int(tok.Start)
		sawTag := false
		WalkLineCommentJinjaTags(p.src, tok, func(tag LineCommentJinjaTag) bool {
			sawTag = true
			kind := segOneToOne
			if p.isBlanking() {
				kind = segJinjaBlanked
			}
			p.appendBlanked(cursor, tag.Start, kind)
			p.applyBlockTagAndTrackDirty(tag.Keyword, tag.Start, tag.End)
			p.appendBlanked(tag.Start, tag.End, segJinjaBlanked)
			cursor = tag.End

			return true
		})
		if sawTag {
			kind := segOneToOne
			if p.isBlanking() {
				kind = segJinjaBlanked
			}
			p.appendBlanked(cursor, int(tok.End), kind)

			return
		}
	}

	kind := segOneToOne
	if p.isBlanking() {
		kind = segJinjaBlanked
	}
	p.appendBlanked(int(tok.Start), int(tok.End), kind)
}

func (p *projector) applyBlockTagAndTrackDirty(kw string, tagStart, tagEnd int) {
	before := p.stack
	p.stack = p.applyBlockTagToStack(p.stack, kw, tagStart, tagEnd, true, false)
	if p.members != nil && len(p.stack) < len(before) {
		for _, f := range before[len(p.stack):] {
			if _, ok := p.selected[f.meta.blockStart]; ok {
				p.stmtDirty = true
				p.lineDirty = true
			}
		}
	}
}

func (p *projector) handleBlockTag(openIdx int) int {
	endIdx, kw, _ := readJinjaTagInfo(p.src, p.tokens, openIdx)
	tagStart := int(p.tokens[openIdx].Start)
	tagEnd := int(p.tokens[endIdx].End)

	p.applyBlockTagAndTrackDirty(kw, tagStart, tagEnd)
	p.appendBlanked(tagStart, tagEnd, segJinjaBlanked)

	return endIdx
}

// applyBlockTagToStack applies one block tag to stack. unselected opens
// blocks at their primary branch whatever the selection.
func (p *projector) applyBlockTagToStack(
	stack []projFrame,
	kw string,
	tagStart, tagEnd int,
	recordBranches, unselected bool,
) []projFrame {
	switch kw {
	case "if", "for", "with", "macro", "call", "filter", "set", "raw":
		if frame, ok := p.newOpenFrame(tagStart, kw, len(stack)+1, unselected); ok {
			stack = append(stack, frame)
		}
	case "elif", "else":
		p.switchBranchOnStack(stack, kw, tagStart, tagEnd, recordBranches)
	default:
		if opener, isEnd := jinjaEndTagPair[kw]; isEnd {
			stack = p.popCloseOnStack(stack, opener, tagStart, tagEnd, recordBranches)
		}
	}

	return stack
}

func (p *projector) newOpenFrame(tagStart int, kw string, depth int, unselected bool) (projFrame, bool) {
	meta, ok := p.blocks[tagStart]
	if !ok {
		return projFrame{}, false
	}

	frame := projFrame{
		meta:       meta,
		depth:      depth,
		unselected: unselected,
	}

	switch kw {
	case "macro", "call", "filter", "set":
		frame.blanking = meta.closed
	case "raw":
		frame.blanking = true
	case "if", "for":
		frame.blanking = !unselected && p.shouldBlankPrimaryBranch(meta)
	default:
	}

	return frame, true
}

func (p *projector) shouldBlankPrimaryBranch(meta *jinjaBlockMeta) bool {
	_, ok := p.selected[meta.blockStart]

	return ok
}

// selectBranches resolves targets into the per-block choice read by
// shouldBlankPrimaryBranch and shouldBlankSecondaryBranch. A target selects
// itself in its own block and, in every block with a secondary branch whose
// body contains the target's tag, that branch.
func selectBranches(blocks map[int]*jinjaBlockMeta, targets []BranchSpan) map[int]int {
	if len(targets) == 0 {
		return nil
	}

	tagStarts := make([]int, len(targets))
	for i, t := range targets {
		tagStarts[i] = t.TagStart
	}
	slices.Sort(tagStarts)

	selected := make(map[int]int, len(targets))
	for _, meta := range blocks {
		for _, b := range meta.branches {
			i, _ := slices.BinarySearch(tagStarts, b.BodyStart)
			if i < len(tagStarts) && tagStarts[i] < b.BodyEnd {
				selected[meta.blockStart] = b.TagStart

				break
			}
		}
	}
	// A target's own block wins over containment, matching the original
	// single-target comparison order.
	for _, t := range targets {
		selected[t.BlockStart] = t.TagStart
	}

	return selected
}

func (p *projector) switchBranchOnStack(stack []projFrame, kw string, tagStart, tagEnd int, recordBranches bool) {
	for idx := len(stack) - 1; idx >= 0; idx-- {
		f := &stack[idx]
		if f.meta.kw != "if" && (f.meta.kw != "for" || kw != "else") {
			continue
		}
		f.inSecondary = true
		f.blanking = f.unselected || p.shouldBlankSecondaryBranch(f.meta, tagStart)
		if !recordBranches {
			break
		}
		suppressed := inBlankedNonQueryBlockOnStack(stack, idx)
		if f.openBranch != nil && !suppressed {
			b := *f.openBranch
			b.BodyEnd = tagStart
			p.branches = append(p.branches, b)
		}
		kind := BranchElse
		if kw == "elif" {
			kind = BranchElif
		}
		if suppressed {
			f.openBranch = nil
		} else {
			f.openBranch = &BranchSpan{
				Kind:       kind,
				TagStart:   tagStart,
				TagEnd:     tagEnd,
				BodyStart:  tagEnd,
				BlockStart: f.meta.blockStart,
				BlockEnd:   f.meta.blockEnd,
				Depth:      f.depth,
				Closed:     f.meta.closed,
			}
		}

		break
	}
}

func (p *projector) shouldBlankSecondaryBranch(meta *jinjaBlockMeta, tagStart int) bool {
	sel, ok := p.selected[meta.blockStart]

	return !ok || sel != tagStart
}

func (p *projector) popCloseOnStack(stack []projFrame, opener string, tagStart, tagEnd int, recordBranches bool) []projFrame {
	for idx, frame := range slices.Backward(stack) {
		if frame.meta.kw != opener {
			continue
		}
		if recordBranches {
			for i := len(stack) - 1; i >= idx; i-- {
				f := stack[i]
				if f.openBranch != nil && !inBlankedNonQueryBlockOnStack(stack, i) {
					b := *f.openBranch
					b.BodyEnd = tagStart
					b.BlockEnd = tagEnd
					b.Closed = true
					p.branches = append(p.branches, b)
				}
			}
		}

		return stack[:idx]
	}

	return stack
}

func findExprCloseIdx(tokens []Token, openIdx int) int {
	endIdx := openIdx
	for endIdx+1 < len(tokens) {
		endIdx++
		if tokens[endIdx].Kind == TokenJinjaExprClose {
			break
		}
	}

	return endIdx
}

func (p *projector) handleExprTag(openIdx int) int {
	endIdx := findExprCloseIdx(p.tokens, openIdx)

	origStart := int(p.tokens[openIdx].Start)
	origEnd := int(p.tokens[endIdx].End)

	if p.isBlanking() {
		p.appendBlanked(origStart, origEnd, segJinjaBlanked)

		return endIdx
	}

	exprIdx := len(p.exprs)
	name := fmt.Sprintf("__bqpls_expr_%d__", exprIdx)
	standalone := p.standaloneExpr(endIdx)

	rep := name
	if standalone {
		rep = "SELECT " + name + ";"
	}

	if !standalone && p.identBridgeStart >= 0 && p.identBridgeStart < len(p.buf) {
		p.bridgeBlankedIdentRun()
	}

	shadowStart := len(p.buf)
	shadowEnd := shadowStart + len(rep)

	trailing := ""
	hasIdentPrefix := origStart > 0 && isASCIIIdentCont(p.src[origStart-1])
	if !standalone && !hasIdentPrefix && origEnd < len(p.src) && isASCIIIdentCont(p.src[origEnd]) &&
		p.isTrailingSQLClauseKeyword(endIdx, origEnd) {
		trailing = " "
	}
	trailing += extractLineBreaks(p.src[origStart:origEnd])

	p.appendReplaced(origStart, origEnd, rep)
	if trailing != "" {
		p.appendReplaced(origEnd, origEnd, trailing)
	}
	if !standalone && trailing == "" {
		p.identBridgeStart = len(p.buf)
	} else {
		p.identBridgeStart = -1
	}
	p.exprs = append(p.exprs, ExprPlaceholder{
		Index:       exprIdx,
		Placeholder: name,
		Standalone:  standalone,
		OrigStart:   origStart,
		OrigEnd:     origEnd,
		ShadowStart: shadowStart,
		ShadowEnd:   shadowEnd,
	})

	if standalone {
		p.inStatement = false
	} else {
		p.inStatement = true
	}

	return endIdx
}

// standaloneExpr reports whether the {{ expr }} ending at token endIdx stands
// alone on its line outside a statement, so it projects as a SELECT.
//
// In a batched projection, an expression inside a member's body is decided
// as the member's own projection decides it: the lookahead opens blocks at
// their primary branch, and the member is tainted when a selected block
// closed after the last token fixing an input the result depends on.
// Elsewhere the batched decision stands; it only clears the dirty flags when
// every projection showing the expression makes the same decision.
func (p *projector) standaloneExpr(endIdx int) bool {
	if p.members == nil {
		return !p.inStatement && atLineBeginBytes(p.buf) && p.atLineEndOrCommentIn(endIdx, false)
	}
	if !p.stmtDirty && p.inStatement {
		p.lineDirty = false

		return false
	}

	member, inBody := p.enclosingMember()
	lineBegin := atLineBeginBytes(p.buf)
	decided := !p.lineDirty && !lineBegin
	standalone := false
	if (!p.inStatement && lineBegin) || !decided {
		lineEnd, dependent := p.atLineEndOrComment(endIdx, inBody)
		standalone = !p.inStatement && lineBegin && lineEnd
		decided = decided || (!dependent && !lineEnd) || (!p.stmtDirty && !p.lineDirty && !dependent)
	}
	if inBody && !decided {
		if p.tainted == nil {
			p.tainted = make(map[int]bool)
		}
		p.tainted[member] = true
	}
	p.stmtDirty = !decided
	p.lineDirty = false

	return standalone
}

// enclosingMember returns the TagStart of the member whose body the
// projector is in. Members never nest in each other's bodies, so at most one
// frame on the stack is a member's block projecting its member branch.
func (p *projector) enclosingMember() (int, bool) {
	for _, f := range slices.Backward(p.stack) {
		if tag, ok := p.members[f.meta.blockStart]; ok && f.inSecondary && !f.blanking {
			return tag, true
		}
	}

	return 0, false
}

func (p *projector) bridgeBlankedIdentRun() {
	for i := p.identBridgeStart; i < len(p.buf); i++ {
		if p.buf[i] == ' ' {
			p.buf[i] = '_'
		}
	}
}

func (p *projector) appendCopied(origStart, origEnd int) {
	if origStart >= origEnd {
		return
	}
	shadowStart := len(p.buf)
	p.buf = append(p.buf, p.src[origStart:origEnd]...)
	p.recordSpan(origStart, origEnd, shadowStart, len(p.buf), segOneToOne)
}

func (p *projector) appendBlanked(origStart, origEnd int, kind segmentKind) {
	if origStart >= origEnd {
		return
	}
	if kind != segJinjaBlanked {
		p.identBridgeStart = -1
	}
	p.appendBlankedKeepBridge(origStart, origEnd, kind)
}

func (p *projector) appendBlankedKeepBridge(origStart, origEnd int, kind segmentKind) {
	if origStart >= origEnd {
		return
	}
	shadowStart := len(p.buf)
	for i := origStart; i < origEnd; i++ {
		b := p.src[i]
		if b == '\n' || b == '\r' {
			p.buf = append(p.buf, b)
			p.lineDirty = false
			p.identBridgeStart = -1
		} else {
			p.buf = append(p.buf, ' ')
		}
	}
	p.recordSpan(origStart, origEnd, shadowStart, len(p.buf), kind)
}

func (p *projector) appendReplaced(origStart, origEnd int, rep string) {
	shadowStart := len(p.buf)
	p.buf = append(p.buf, rep...)
	p.segments = append(p.segments, offsetSegment{
		origStart:   origStart,
		origEnd:     origEnd,
		shadowStart: shadowStart,
		shadowEnd:   len(p.buf),
		kind:        segSubstituted,
	})
}

func (p *projector) recordSpan(origStart, origEnd, shadowStart, shadowEnd int, kind segmentKind) {
	if n := len(p.segments); n > 0 {
		last := &p.segments[n-1]
		if kind != segSubstituted && last.kind == kind && last.origEnd == origStart && last.shadowEnd == shadowStart {
			last.origEnd = origEnd
			last.shadowEnd = shadowEnd

			return
		}
	}
	p.segments = append(p.segments, offsetSegment{
		origStart:   origStart,
		origEnd:     origEnd,
		shadowStart: shadowStart,
		shadowEnd:   shadowEnd,
		kind:        kind,
	})
}

func extractLineBreaks(s string) string {
	if !strings.ContainsAny(s, "\r\n") {
		return ""
	}
	var b strings.Builder
	for i := range len(s) {
		if s[i] == '\r' || s[i] == '\n' {
			b.WriteByte(s[i])
		}
	}

	return b.String()
}

func readJinjaTagInfo(src string, tokens []Token, openIdx int) (endIdx int, kw string, hasAssign bool) {
	endIdx = openIdx
	depth := 0
	for i := openIdx + 1; i < len(tokens); i++ {
		tok := tokens[i]
		endIdx = i
		switch tok.Kind {
		case TokenJinjaBlockClose:
			return endIdx, kw, hasAssign
		case TokenJinjaTagKeyword:
			if kw == "" {
				kw = tok.Text(src)
			}
		case TokenJinjaPunct:
			switch tok.Text(src) {
			case "(", "[", "{":
				depth++
			case ")", "]", "}":
				if depth > 0 {
					depth--
				}
			default:
			}
		case TokenJinjaOperator:
			if depth == 0 && tok.Text(src) == "=" {
				hasAssign = true
			}
		default:
			if tok.Mode != ModeJinjaTag {
				return i - 1, kw, hasAssign
			}
		}
	}

	return endIdx, kw, hasAssign
}

func atLineBeginBytes(buf []byte) bool {
	for _, b := range slices.Backward(buf) {
		if b == '\n' || b == '\r' {
			return true
		}
		if !isHorizSpace(b) {
			return false
		}
	}

	return true
}

func (p *projector) atLineEndOrCommentIn(endIdx int, unselected bool) bool {
	atEnd, _ := p.atLineEndOrComment(endIdx, unselected)

	return atEnd
}

// atLineEndOrComment reports whether only blanked text and comments follow
// token endIdx on its line. unselected opens the blocks it meets at their
// primary branch, as a member's own projection does after the member's body;
// otherwise dependent reports that the scan opened a selected block, so the
// result may differ in a projection that does not select it.
func (p *projector) atLineEndOrComment(endIdx int, unselected bool) (atEnd, dependent bool) {
	simStack := slices.Clone(p.stack)
	for i := endIdx + 1; i < len(p.tokens); i++ {
		tok := p.tokens[i]
		switch tok.Kind {
		case TokenNewline:
			return true, dependent
		case TokenWhitespace:
			continue
		case TokenJinjaBlockOpen:
			var multiline bool
			simStack, i, dependent, multiline = p.advanceSimStackBlock(simStack, i, dependent, unselected)
			if multiline {
				return true, dependent
			}
		case TokenComment:
			if len(simStack) > 0 {
				simStack, dependent = p.advanceSimStackComment(simStack, tok, dependent, unselected)
			}
		default:
			if !isCommentOrRawToken(tok.Kind) && !isStackBlanking(simStack) {
				return false, dependent
			}
			if tok.Kind == TokenJinjaExprOpen {
				i = findExprCloseIdx(p.tokens, i)
			}
			if strings.ContainsAny(p.src[tok.Start:p.tokens[i].End], "\r\n") {
				return true, dependent
			}
		}
	}

	return true, dependent
}

func (p *projector) advanceSimStackBlock(
	simStack []projFrame,
	openIdx int,
	dependent, unselected bool,
) (nextStack []projFrame, closedIdx int, nextDep, multiline bool) {
	tok := p.tokens[openIdx]
	closedIdx, kw, _ := readJinjaTagInfo(p.src, p.tokens, openIdx)
	if strings.ContainsAny(p.src[tok.Start:p.tokens[closedIdx].End], "\r\n") {
		return simStack, closedIdx, dependent, true
	}
	dependent = dependent || (!unselected && p.opensSelectedBlock(int(tok.Start)))
	simStack = p.applyBlockTagToStack(simStack, kw, int(tok.Start), int(p.tokens[closedIdx].End), false, unselected)

	return simStack, closedIdx, dependent, false
}

func isCommentOrRawToken(k TokenKind) bool {
	return k == TokenComment || k == TokenJinjaComment || k == TokenJinjaRawBody
}

func (p *projector) advanceSimStackComment(
	simStack []projFrame,
	tok Token,
	dependent, unselected bool,
) ([]projFrame, bool) {
	WalkLineCommentJinjaTags(p.src, tok, func(tag LineCommentJinjaTag) bool {
		dependent = dependent || (!unselected && p.opensSelectedBlock(tag.Start))
		simStack = p.applyBlockTagToStack(simStack, tag.Keyword, tag.Start, tag.End, false, unselected)

		return true
	})

	return simStack, dependent
}

// opensSelectedBlock reports whether the block tag at tagStart opens a
// block whose primary branch the selection replaces.
func (p *projector) opensSelectedBlock(tagStart int) bool {
	meta, ok := p.blocks[tagStart]
	if !ok {
		return false
	}
	_, sel := p.selected[meta.blockStart]

	return sel
}

func (p *projector) isTrailingSQLClauseKeyword(endIdx, origEnd int) bool {
	if endIdx+1 >= len(p.tokens) {
		return false
	}
	next := p.tokens[endIdx+1]
	if next.Kind != TokenIdent || int(next.Start) != origEnd {
		return false
	}

	return p.isSQLClauseOrOperatorKeywordAt(endIdx + 1)
}

// nextProjectedSQLToken returns the next token after from that will appear in
// the projected SQL stream, skipping whitespace, SQL/Jinja comments, Jinja
// block tags, and blanked branches. For a {{ ... }} expression it returns the
// opening TokenJinjaExprOpen along with its closing TokenJinjaExprClose index.
func (p *projector) nextProjectedSQLToken(from int) (Token, int, bool) {
	inBody := false
	if p.members != nil {
		_, inBody = p.enclosingMember()
	}

	sim := projectedLookahead{p: p, inBody: inBody}
	for i := from; i < len(p.tokens); i++ {
		tok := p.tokens[i]
		if nextIdx, skipped := sim.skipTriviaOrBlock(i, tok); skipped {
			i = nextIdx

			continue
		}
		if sim.isBlanking() {
			if tok.Kind == TokenJinjaExprOpen {
				i = findExprCloseIdx(p.tokens, i)
			}

			continue
		}
		if tok.Kind == TokenJinjaExprOpen {
			return tok, findExprCloseIdx(p.tokens, i), true
		}

		return tok, i, true
	}

	return Token{}, -1, false
}

type projectedLookahead struct {
	p        *projector
	inBody   bool
	cloned   bool
	simStack []projFrame
}

func (l *projectedLookahead) ensureCloned() {
	if !l.cloned {
		l.simStack = slices.Clone(l.p.stack)
		l.cloned = true
	}
}

func (l *projectedLookahead) activeStack() []projFrame {
	if l.cloned {
		return l.simStack
	}

	return l.p.stack
}

func (l *projectedLookahead) isBlanking() bool {
	if l.cloned {
		return isStackBlanking(l.simStack)
	}

	return l.p.isBlanking()
}

func (l *projectedLookahead) skipTriviaOrBlock(i int, tok Token) (int, bool) {
	if tok.IsTrivia() || tok.Kind == TokenJinjaComment || tok.Kind == TokenJinjaRawBody {
		if tok.Kind == TokenComment && len(l.activeStack()) > 0 {
			l.ensureCloned()
			l.simStack, _ = l.p.advanceSimStackComment(l.simStack, tok, false, l.inBody)
		}

		return i, true
	}
	if tok.Kind == TokenJinjaBlockOpen {
		l.ensureCloned()
		var closedIdx int
		l.simStack, closedIdx, _, _ = l.p.advanceSimStackBlock(l.simStack, i, false, l.inBody)

		return closedIdx, true
	}

	return i, false
}

func (p *projector) isSQLClauseOrOperatorKeywordAt(identIdx int) bool {
	upper := strings.ToUpper(p.tokens[identIdx].Text(p.src))
	if isUnconditionalTrailingSQLKeyword(upper) {
		return true
	}

	return p.isContextSensitiveTrailingSQLKeyword(upper, identIdx)
}

func isUnconditionalTrailingSQLKeyword(upper string) bool {
	switch upper {
	case "FROM", "WHERE", "HAVING", "QUALIFY", "WINDOW",
		"UNION", "INTERSECT", "EXCEPT", "JOIN",
		"USING", "AS", "AND", "OR", "XOR",
		"SELECT", "INTO", "BETWEEN", "LIKE", "RLIKE", "COLLATE",
		"WHEN", "THEN", "ELSE", "RETURNING", "FETCH":
		return true
	default:
		return false
	}
}

func (p *projector) isContextSensitiveTrailingSQLKeyword(upper string, identIdx int) bool {
	if upper == "END" {
		return p.caseDepth > 0
	}

	after, afterIdx, ok := p.nextProjectedSQLToken(identIdx + 1)
	if upper == "ASC" || upper == "DESC" {
		return p.isOrderDirFollower(after, ok)
	}
	if !ok {
		return false
	}

	return p.matchContextKeywordFollower(upper, after, afterIdx)
}

func (p *projector) matchContextKeywordFollower(upper string, after Token, afterIdx int) bool {
	switch upper {
	case "ORDER", "GROUP", "PARTITION", "CLUSTER":
		return after.Kind == TokenIdent && strings.EqualFold(after.Text(p.src), "BY")
	case "FULL", "LEFT", "RIGHT":
		return after.Kind == TokenIdent &&
			(strings.EqualFold(after.Text(p.src), "JOIN") || strings.EqualFold(after.Text(p.src), "OUTER"))
	case "INNER", "CROSS":
		return after.Kind == TokenIdent && strings.EqualFold(after.Text(p.src), "JOIN")
	case "VALUES":
		return (after.Kind == TokenPunct && after.Text(p.src) == "(") || after.Kind == TokenJinjaExprOpen
	case "SET":
		return p.isSetAssignmentAfter(after, afterIdx)
	case "IS":
		return after.Kind == TokenIdent && isTrailingIsPartner(after.Text(p.src))
	case "NOT":
		return after.Kind == TokenIdent && isTrailingNotPartner(after.Text(p.src))
	case "IN":
		return (after.Kind == TokenPunct && after.Text(p.src) == "(") ||
			(after.Kind == TokenIdent && strings.EqualFold(after.Text(p.src), "UNNEST"))
	case "OVER":
		return (after.Kind == TokenPunct && after.Text(p.src) == "(") ||
			(after.Kind == TokenIdent && !IsReservedKeyword(after.Text(p.src)))
	case "NULLS":
		return after.Kind == TokenIdent &&
			(strings.EqualFold(after.Text(p.src), "FIRST") || strings.EqualFold(after.Text(p.src), "LAST"))
	case "ON":
		return p.isOnConditionStarter(after)
	case "LIMIT":
		return isLimitValueStarter(p.src, after)
	case "OFFSET":
		return isOffsetValueStarter(p.src, after)
	case "ESCAPE":
		return after.Kind == TokenString || after.Kind == TokenParam || after.Kind == TokenJinjaExprOpen
	case "TABLESAMPLE":
		return after.Kind == TokenIdent && strings.EqualFold(after.Text(p.src), "SYSTEM")
	case "PIVOT", "UNPIVOT":
		return after.Kind == TokenPunct && after.Text(p.src) == "("
	default:
		return false
	}
}

func (p *projector) isOnConditionStarter(after Token) bool {
	switch after.Kind {
	case TokenBacktickIdent, TokenNumber, TokenString, TokenParam, TokenSysVar, TokenJinjaExprOpen:
		return true
	case TokenPunct:
		return after.Text(p.src) == "("
	case TokenIdent:
		return !isUnconditionalTrailingSQLKeyword(strings.ToUpper(after.Text(p.src)))
	default:
		return false
	}
}

func isLimitValueStarter(src string, after Token) bool {
	if isOffsetValueStarter(src, after) {
		return true
	}

	return after.Kind == TokenIdent && strings.EqualFold(after.Text(src), "ALL")
}

func isOffsetValueStarter(src string, after Token) bool {
	switch after.Kind {
	case TokenNumber, TokenParam, TokenJinjaExprOpen:
		return true
	case TokenPunct:
		t := after.Text(src)

		return t == "(" || t == "?"
	default:
		return false
	}
}

func (p *projector) isSetAssignmentAfter(after Token, afterIdx int) bool {
	if after.Kind == TokenPunct && after.Text(p.src) == "(" {
		return true
	}
	if after.Kind != TokenIdent && after.Kind != TokenBacktickIdent && after.Kind != TokenJinjaExprOpen {
		return false
	}
	after2, _, ok2 := p.nextProjectedSQLToken(afterIdx + 1)
	if !ok2 {
		return false
	}
	t2 := after2.Text(p.src)

	return (after2.Kind == TokenOperator && t2 == "=") || (after2.Kind == TokenPunct && t2 == ".")
}

func isTrailingIsPartner(word string) bool {
	switch strings.ToUpper(word) {
	case "NULL", "NOT", "TRUE", "FALSE", "UNKNOWN", "DISTINCT":
		return true
	default:
		return false
	}
}

func isTrailingNotPartner(word string) bool {
	switch strings.ToUpper(word) {
	case "IN", "LIKE", "BETWEEN", "RLIKE", "NULL":
		return true
	default:
		return false
	}
}

func (p *projector) isOrderDirFollower(after Token, ok bool) bool {
	if !ok {
		return true
	}
	if after.Kind == TokenPunct {
		switch after.Text(p.src) {
		case ",", ")", ";":
			return true
		default:
			return false
		}
	}
	if after.Kind != TokenIdent {
		return false
	}
	switch strings.ToUpper(after.Text(p.src)) {
	case "NULLS", "LIMIT", "OFFSET", "FETCH", "UNION", "INTERSECT", "EXCEPT", "WINDOW":
		return true
	default:
		return false
	}
}

type sqlBlockKind uint8

const (
	blockBegin sqlBlockKind = iota + 1
	blockCaseExpr
	blockCaseStmt
	blockIf
	blockWhile
	blockLoop
	blockRepeat
	blockFor
)

var endKeywordBlockMap = map[string]sqlBlockKind{
	"IF":     blockIf,
	"WHILE":  blockWhile,
	"LOOP":   blockLoop,
	"REPEAT": blockRepeat,
	"FOR":    blockFor,
	"CASE":   blockCaseStmt,
}

// SplitStatements splits src into top-level statement spans separated by ';',
// respecting parentheses, brackets, braces, Jinja block nesting, and GoogleSQL
// procedural blocks (BEGIN...END, CASE...END, IF...END IF, LOOP/WHILE/REPEAT/FOR).
func SplitStatements(src string, tokens []Token) []StatementSpan {
	if src == "" {
		return nil
	}
	if tokens == nil {
		tokens = Scan(src)
	}

	sp := stmtSplitter{
		src:         src,
		tokens:      tokens,
		stmtStart:   -1,
		atStmtStart: true,
	}
	sp.run()

	return sp.spans
}

// StatementHead returns, upper-cased, the words of the statement that
// covers off, from where it starts to off: none at a statement start, such
// as the start of src, after a semicolon, or at the start of a script block
// body (after BEGIN, a script IF's THEN or ELSE, or a loop's DO or LOOP),
// but not after the THEN of a CASE expression. It reports false when
// anything other than plain words, such as punctuation, a quoted name or a
// Jinja tag, lies between the statement start and off. tokens may be nil.
func StatementHead(src string, tokens []Token, off int) ([]string, bool) {
	if tokens == nil {
		tokens = Scan(src)
	}

	sp := stmtSplitter{
		src:         src,
		tokens:      tokens,
		stmtStart:   -1,
		atStmtStart: true,
	}

	headStart := 0
	for i := 0; i < len(tokens) && int(tokens[i].Start) < off; i++ {
		if sp.atStmtStart {
			headStart = i
		}

		i = sp.step(i)
	}

	if sp.atStmtStart {
		return nil, true
	}

	var words []string
	for _, tok := range tokens[headStart:] {
		if int(tok.Start) >= off {
			break
		}

		if tok.IsTrivia() {
			continue
		}

		if tok.Mode != ModeSQL || tok.Kind != TokenIdent {
			return nil, false
		}

		words = append(words, strings.ToUpper(tok.Text(src)))
	}

	return words, true
}

type sqlBlockFrame struct {
	kind        sqlBlockKind
	sawIn       bool
	enteredBody bool
}

type stmtSplitter struct {
	// emit, when set, receives each span instead of spans.
	emit           func(StatementSpan)
	src            string
	tokens         []Token
	spans          []StatementSpan
	stmtStart      int
	stmtEnd        int
	parenDepth     int
	bracketDepth   int
	braceDepth     int
	typeAngleDepth int
	jinjaStack     []string
	sqlStack       []sqlBlockFrame
	atStmtStart    bool
	sawCreate      bool
	inProcHeader   bool
	hasContent     bool
	afterDot       bool
	sawTypeCtor    bool
}

// add records a statement span, or passes it to emit when set.
func (s *stmtSplitter) add(sp StatementSpan) {
	if s.emit != nil {
		s.emit(sp)

		return
	}

	s.spans = append(s.spans, sp)
}

func (s *stmtSplitter) run() {
	for i := 0; i < len(s.tokens); i++ {
		i = s.step(i)
	}
	if s.stmtStart >= 0 && s.hasContent && s.stmtEnd > s.stmtStart {
		s.add(StatementSpan{
			Start:        s.stmtStart,
			End:          s.stmtEnd,
			HasSemicolon: false,
		})
	}
}

func (s *stmtSplitter) step(idx int) int {
	tok := s.tokens[idx]
	if tok.Kind == TokenJinjaBlockOpen {
		return s.handleJinjaBlock(idx)
	}
	if tok.Kind == TokenJinjaExprOpen {
		return s.handleJinjaExpr(idx)
	}
	if tok.Kind == TokenComment && len(s.jinjaStack) > 0 {
		WalkLineCommentJinjaTags(s.src, tok, func(tag LineCommentJinjaTag) bool {
			s.applyJinjaBlockKeyword(tag.Keyword, tag.HasAssign)

			return true
		})

		return idx
	}
	if tok.Mode != ModeSQL || tok.IsTrivia() {
		return idx
	}
	if tok.Kind == TokenInvalid && strings.TrimSpace(tok.Text(s.src)) == "" {
		return idx
	}

	if tok.Kind == TokenPunct && s.src[tok.Start] == ';' {
		return s.handleSemicolon(idx, tok)
	}

	s.markSQLTokenStart(int(tok.Start))
	s.stmtEnd = int(tok.End)
	s.hasContent = true

	switch tok.Kind {
	case TokenPunct:
		s.sawCreate = false

		return s.handleSQLPunct(idx, tok)
	case TokenOperator:
		s.sawCreate = false
		s.afterDot = false
		s.atStmtStart = false
		s.typeAngleDepth = stepTypeAngleOp(s.src, tok, s.typeAngleDepth, s.sawTypeCtor)
		s.sawTypeCtor = false

		return idx
	case TokenIdent:
		return s.handleSQLIdent(idx, tok)
	case TokenBacktickIdent:
		s.sawCreate = false
		s.afterDot = false
		s.sawTypeCtor = false
		if s.atStmtStart {
			if nextIdx, isLabel := s.tryConsumeLabel(idx); isLabel {
				return nextIdx
			}
		}
		s.atStmtStart = false

		return idx
	default:
		s.sawCreate = false
		s.afterDot = false
		s.sawTypeCtor = false
		s.atStmtStart = false

		return idx
	}
}

func (s *stmtSplitter) markSQLTokenStart(start int) {
	if s.stmtStart < 0 {
		s.stmtStart = start
	}
}

func (s *stmtSplitter) handleJinjaBlock(openIdx int) int {
	endIdx, kw, hasAssign := readJinjaTagInfo(s.src, s.tokens, openIdx)
	s.applyJinjaBlockKeyword(kw, hasAssign)

	return endIdx
}

func (s *stmtSplitter) applyJinjaBlockKeyword(kw string, hasAssign bool) {
	switch kw {
	case "if", "for", "macro", "call", "filter", "with", "raw":
		s.jinjaStack = append(s.jinjaStack, kw)
	case "set":
		if !hasAssign {
			s.jinjaStack = append(s.jinjaStack, kw)
		}
	default:
		if opener, isEnd := jinjaEndTagPair[kw]; isEnd {
			for idx, item := range slices.Backward(s.jinjaStack) {
				if item == opener {
					s.jinjaStack = s.jinjaStack[:idx]

					break
				}
			}
		}
	}
}

func (s *stmtSplitter) handleJinjaExpr(openIdx int) int {
	s.markSQLTokenStart(int(s.tokens[openIdx].Start))
	endIdx := openIdx
	for endIdx+1 < len(s.tokens) {
		endIdx++
		if s.tokens[endIdx].Kind == TokenJinjaExprClose {
			break
		}
	}
	s.stmtEnd = int(s.tokens[endIdx].End)
	s.hasContent = true
	s.atStmtStart = false
	s.sawCreate = false
	s.afterDot = false
	s.sawTypeCtor = false

	return endIdx
}

func (s *stmtSplitter) handleSQLPunct(idx int, tok Token) int {
	ch := s.src[tok.Start]
	switch ch {
	case '(':
		s.parenDepth++
	case ')':
		if s.parenDepth > 0 {
			s.parenDepth--
		}
	case '[':
		s.bracketDepth++
	case ']':
		if s.bracketDepth > 0 {
			s.bracketDepth--
		}
	case '{':
		s.braceDepth++
	case '}':
		if s.braceDepth > 0 {
			s.braceDepth--
		}
	default:
	}
	s.atStmtStart = false
	s.afterDot = ch == '.'
	s.sawTypeCtor = false

	return idx
}

func markLoopHeaderClosed(frame *sqlBlockFrame) {
	if !frame.enteredBody && (frame.kind == blockWhile || (frame.kind == blockFor && frame.sawIn)) {
		frame.enteredBody = true
	}
}

func (s *stmtSplitter) handleSemicolon(idx int, tok Token) int {
	atTopDepth := s.parenDepth == 0 && s.bracketDepth == 0 && s.braceDepth == 0 && s.typeAngleDepth == 0
	s.atStmtStart = true
	s.sawCreate = false
	s.inProcHeader = false
	s.afterDot = false
	s.sawTypeCtor = false
	s.typeAngleDepth = 0

	if s.parenDepth == 0 && s.bracketDepth == 0 && s.braceDepth == 0 &&
		len(s.jinjaStack) == 0 && len(s.sqlStack) == 0 {
		if s.stmtStart >= 0 && s.hasContent {
			s.add(StatementSpan{
				Start:        s.stmtStart,
				End:          int(tok.End),
				HasSemicolon: true,
			})
		}
		s.stmtStart = -1
		s.stmtEnd = 0
		s.hasContent = false

		return idx
	}

	if atTopDepth && len(s.sqlStack) > 0 {
		markLoopHeaderClosed(&s.sqlStack[len(s.sqlStack)-1])
	}

	if s.stmtStart >= 0 {
		s.stmtEnd = int(tok.End)
	}

	return idx
}

func (s *stmtSplitter) handleSQLIdent(idx int, tok Token) int {
	wasAfterDot := s.afterDot
	s.afterDot = false
	wasSawCreate := s.sawCreate
	s.sawCreate = false
	s.sawTypeCtor = false
	if wasAfterDot {
		s.atStmtStart = false

		return idx
	}

	// Only the words below change the splitter's state; any other name
	// folds to "", and the lookup neither allocates nor hashes the name.
	upper, _ := splitterWords.Lookup(tok.Text(s.src))
	if s.typeAngleDepth > 0 {
		s.sawTypeCtor = isTypeAngleCtor(upper)
		s.atStmtStart = false

		return idx
	}

	if s.atStmtStart {
		if nextIdx, isLabel := s.tryConsumeLabel(idx); isLabel {
			return nextIdx
		}
	}

	switch upper {
	case "CREATE":
		s.sawCreate = s.atStmtStart && s.parenDepth == 0
		s.atStmtStart = false
	case "OR", "REPLACE", "TEMP", "TEMPORARY", "PUBLIC", "PRIVATE":
		s.sawCreate = wasSawCreate && s.parenDepth == 0
		s.atStmtStart = false
	case "PROCEDURE":
		s.inProcHeader = wasSawCreate && s.parenDepth == 0
		s.atStmtStart = false
	case "IN":
		s.handleIn()
	case "BEGIN":
		s.handleBegin(idx)
	case "CASE":
		s.pushCaseBlock()
	case "IF":
		s.handleIf(idx)
	case "WHILE", "LOOP", "FOR":
		s.pushSimpleBlock(upper)
	case "REPEAT":
		s.handleRepeat(idx)
	case "THEN", "ELSE", "DO":
		s.handleBodyTransition(upper, idx)
	case "END":
		return s.handleEnd(idx)
	default:
		s.sawTypeCtor = isTypeAngleCtor(upper)
		s.atStmtStart = false
	}

	return idx
}

func (s *stmtSplitter) handleIn() {
	if s.parenDepth == 0 && len(s.sqlStack) > 0 {
		if top := &s.sqlStack[len(s.sqlStack)-1]; top.kind == blockFor && !top.sawIn {
			top.sawIn = true
		}
	}
	s.atStmtStart = false
}

func (s *stmtSplitter) pushCaseBlock() {
	if s.atStmtStart {
		s.sqlStack = append(s.sqlStack, sqlBlockFrame{kind: blockCaseStmt})
	} else {
		s.sqlStack = append(s.sqlStack, sqlBlockFrame{kind: blockCaseExpr})
	}
	s.atStmtStart = false
}

func (s *stmtSplitter) pushSimpleBlock(upper string) {
	if !s.atStmtStart || s.parenDepth != 0 {
		s.atStmtStart = false

		return
	}
	switch upper {
	case "WHILE":
		s.sqlStack = append(s.sqlStack, sqlBlockFrame{kind: blockWhile})
		s.atStmtStart = false
	case "LOOP":
		s.sqlStack = append(s.sqlStack, sqlBlockFrame{kind: blockLoop})
		s.atStmtStart = true
	case "FOR":
		s.sqlStack = append(s.sqlStack, sqlBlockFrame{kind: blockFor})
		s.atStmtStart = false
	default:
		s.atStmtStart = false
	}
}

func (s *stmtSplitter) tryConsumeLabelIdx(idx int) (int, bool) {
	nextIdx, ok := s.nextSQLToken(idx + 1)
	if !ok || s.tokens[nextIdx].Kind != TokenPunct || s.src[s.tokens[nextIdx].Start] != ':' {
		return idx, false
	}

	return nextIdx, true
}

func (s *stmtSplitter) tryConsumeLabel(idx int) (int, bool) {
	nextIdx, isLabel := s.tryConsumeLabelIdx(idx)
	if !isLabel {
		return idx, false
	}
	s.stmtEnd = int(s.tokens[nextIdx].End)
	s.hasContent = true
	s.atStmtStart = true

	return nextIdx, true
}

func (s *stmtSplitter) isBeginBlockAt(idx int) bool {
	nextIdx, ok := s.nextSQLToken(idx + 1)
	if !ok {
		return false
	}
	nextTok := s.tokens[nextIdx]
	if nextTok.Kind == TokenPunct && s.src[nextTok.Start] == ';' {
		return false
	}
	if nextTok.Kind == TokenIdent {
		switch strings.ToUpper(nextTok.Text(s.src)) {
		case "TRANSACTION", "WORK", "READ", "ISOLATION":
			return false
		default:
		}
	}

	return true
}

func (s *stmtSplitter) handleBegin(idx int) {
	if (!s.atStmtStart && !s.inProcHeader) || s.parenDepth != 0 {
		s.atStmtStart = false

		return
	}
	if !s.isBeginBlockAt(idx) {
		s.atStmtStart = false

		return
	}

	s.sqlStack = append(s.sqlStack, sqlBlockFrame{kind: blockBegin})
	s.inProcHeader = false
	s.sawCreate = false
	s.atStmtStart = true
}

// splitterWords holds the words handleSQLIdent acts on.
var splitterWords = buildASCIIWordSet([]string{
	"CREATE", "OR", "REPLACE", "TEMP", "TEMPORARY", "PUBLIC", "PRIVATE", "PROCEDURE", "IN", "BEGIN", "CASE", "IF",
	"WHILE", "LOOP", "FOR", "REPEAT", "THEN", "ELSE", "DO", "END", "STRUCT", "ARRAY", "RANGE",
})

func isTypeAngleCtor(upper string) bool {
	return upper == "STRUCT" || upper == "ARRAY" || upper == "RANGE"
}

func stepTypeAngleOp(src string, tok Token, depth int, sawTypeCtor bool) int {
	switch tok.Text(src) {
	case "<":
		if sawTypeCtor {
			return depth + 1
		}
	case ">":
		if depth > 0 {
			return depth - 1
		}
	case ">>":
		if depth >= 2 {
			return depth - 2
		}

		return 0
	default:
	}

	return depth
}

func (s *stmtSplitter) isIfStatementAt(idx int) bool {
	nextIdx, ok := s.nextSQLToken(idx + 1)
	if !ok {
		return false
	}
	if s.tokens[nextIdx].Kind == TokenPunct && s.src[s.tokens[nextIdx].Start] == '(' {
		afterParen, hasAfter := s.skipParenGroup(nextIdx)

		return hasAfter && s.hasThenBeforeSemi(afterParen)
	}

	return true
}

func (s *stmtSplitter) handleIf(idx int) {
	if s.atStmtStart && s.parenDepth == 0 && s.isIfStatementAt(idx) {
		s.sqlStack = append(s.sqlStack, sqlBlockFrame{kind: blockIf})
	}
	s.atStmtStart = false
}

func stepThenPunct(ch byte, depth int) (nextDepth int, atSemi bool) {
	switch ch {
	case '(':
		return depth + 1, false
	case ')':
		if depth > 0 {
			return depth - 1, false
		}

		return 0, false
	case ';':
		return depth, depth == 0
	default:
		return depth, false
	}
}

type thenLookahead struct {
	src            string
	depth          int
	typeAngleDepth int
	caseDepth      int
	afterDot       bool
	sawTypeCtor    bool
}

func (s *stmtSplitter) hasThenBeforeSemi(from int) bool {
	st := thenLookahead{src: s.src}
	for i := from; i < len(s.tokens); i++ {
		found, done := st.step(s.tokens[i])
		if done {
			return found
		}
	}

	return false
}

func (st *thenLookahead) step(tok Token) (found, done bool) {
	if tok.Mode != ModeSQL || tok.IsTrivia() {
		return false, false
	}
	if tok.Kind == TokenPunct {
		ch := st.src[tok.Start]
		st.afterDot = ch == '.'
		st.sawTypeCtor = false
		st.depth, done = stepThenPunct(ch, st.depth)

		return false, done
	}
	wasAfterDot := st.afterDot
	st.afterDot = false
	if tok.Kind == TokenOperator {
		st.typeAngleDepth = stepTypeAngleOp(st.src, tok, st.typeAngleDepth, st.sawTypeCtor)
		st.sawTypeCtor = false

		return false, false
	}
	st.sawTypeCtor = false
	if tok.Kind != TokenIdent || wasAfterDot {
		return false, false
	}

	upper := strings.ToUpper(tok.Text(st.src))
	st.sawTypeCtor = isTypeAngleCtor(upper)
	if st.depth != 0 || st.typeAngleDepth != 0 {
		return false, false
	}

	switch upper {
	case "CASE":
		st.caseDepth++
	case "END":
		if st.caseDepth > 0 {
			st.caseDepth--
		}
	case "THEN":
		if st.caseDepth == 0 {
			return true, true
		}
	default:
	}

	return false, false
}

func (s *stmtSplitter) handleRepeat(idx int) {
	if !s.atStmtStart || s.parenDepth != 0 {
		s.atStmtStart = false

		return
	}
	nextIdx, ok := s.nextSQLToken(idx + 1)
	if ok && s.tokens[nextIdx].Kind == TokenPunct && s.src[s.tokens[nextIdx].Start] == '(' {
		afterParen, hasAfter := s.skipParenGroup(nextIdx)
		if !hasAfter || !s.hasUntilAhead(afterParen) {
			s.atStmtStart = false

			return
		}
	}
	s.sqlStack = append(s.sqlStack, sqlBlockFrame{kind: blockRepeat})
	s.atStmtStart = true
}

type untilLookahead struct {
	parenDepth     int
	bracketDepth   int
	braceDepth     int
	typeAngleDepth int
	repeatDepth    int
	caseExprDepth  int
	blocks         []sqlBlockFrame
	atStart        bool
	afterDot       bool
	sawTypeCtor    bool
	found          bool
	done           bool
}

func (s *stmtSplitter) hasUntilAhead(from int) bool {
	st := untilLookahead{
		repeatDepth: 1,
		blocks:      []sqlBlockFrame{{kind: blockRepeat}},
		atStart:     true,
	}
	for i := from; i < len(s.tokens) && !st.done; i++ {
		i = s.stepUntilLookahead(&st, i)
	}

	return st.found
}

func (s *stmtSplitter) stepUntilLookahead(st *untilLookahead, idx int) int {
	tok := s.tokens[idx]
	if tok.Mode != ModeSQL || tok.IsTrivia() {
		return idx
	}
	if tok.Kind == TokenOperator {
		st.typeAngleDepth = stepTypeAngleOp(s.src, tok, st.typeAngleDepth, st.sawTypeCtor)
		st.sawTypeCtor = false
		st.afterDot = false
		st.atStart = false

		return idx
	}
	if tok.Kind == TokenPunct {
		s.stepLookaheadPunct(st, s.src[tok.Start])

		return idx
	}

	wasAfterDot := st.afterDot
	st.afterDot = false
	st.sawTypeCtor = false
	if st.parenDepth != 0 || st.bracketDepth != 0 || st.braceDepth != 0 || st.typeAngleDepth > 0 {
		if !wasAfterDot && tok.Kind == TokenIdent {
			st.sawTypeCtor = isTypeAngleCtor(strings.ToUpper(tok.Text(s.src)))
		}
		st.atStart = false

		return idx
	}
	if wasAfterDot {
		st.atStart = false

		return idx
	}
	if st.atStart && (tok.Kind == TokenIdent || tok.Kind == TokenBacktickIdent) {
		if nextIdx, isLabel := s.tryConsumeLabelIdx(idx); isLabel {
			return nextIdx
		}
	}
	if tok.Kind != TokenIdent {
		st.atStart = false

		return idx
	}

	return s.advanceUntilIdent(st, idx)
}

func (s *stmtSplitter) advanceUntilIdent(st *untilLookahead, idx int) int {
	upper := strings.ToUpper(s.tokens[idx].Text(s.src))
	switch upper {
	case "UNTIL":
		if st.atStart && st.repeatDepth == 1 {
			st.found = true
			st.done = true
		}
		st.atStart = false
	case "REPEAT":
		if st.atStart {
			st.repeatDepth++
			st.blocks = append(st.blocks, sqlBlockFrame{kind: blockRepeat})
			st.atStart = true

			return idx
		}
		st.atStart = false
	case "BEGIN":
		if st.atStart && s.isBeginBlockAt(idx) {
			st.blocks = append(st.blocks, sqlBlockFrame{kind: blockBegin})
			st.atStart = true

			return idx
		}
		st.atStart = false
	case "IF":
		if st.atStart && s.isIfStatementAt(idx) {
			st.blocks = append(st.blocks, sqlBlockFrame{kind: blockIf})
		}
		st.atStart = false
	case "CASE":
		s.pushLookaheadCase(st)
	case "WHILE", "LOOP", "FOR":
		s.pushLookaheadLoop(st, upper)
	case "IN":
		s.handleLookaheadIn(st)
	case "THEN", "ELSE", "DO":
		s.handleLookaheadBodyTransition(st, upper, idx)
	case "END":
		return s.handleLookaheadEnd(st, idx)
	default:
		st.sawTypeCtor = isTypeAngleCtor(upper)
		st.atStart = false
	}

	return idx
}

func (s *stmtSplitter) pushLookaheadCase(st *untilLookahead) {
	if st.atStart {
		st.blocks = append(st.blocks, sqlBlockFrame{kind: blockCaseStmt})
	} else {
		st.caseExprDepth++
		st.blocks = append(st.blocks, sqlBlockFrame{kind: blockCaseExpr})
	}
	st.atStart = false
}

func (s *stmtSplitter) pushLookaheadLoop(st *untilLookahead, upper string) {
	if !st.atStart {
		st.atStart = false

		return
	}
	switch upper {
	case "WHILE":
		st.blocks = append(st.blocks, sqlBlockFrame{kind: blockWhile})
		st.atStart = false
	case "LOOP":
		st.blocks = append(st.blocks, sqlBlockFrame{kind: blockLoop})
		st.atStart = true
	case "FOR":
		st.blocks = append(st.blocks, sqlBlockFrame{kind: blockFor})
		st.atStart = false
	default:
		st.atStart = false
	}
}

func (s *stmtSplitter) handleLookaheadIn(st *untilLookahead) {
	if len(st.blocks) > 0 {
		if top := &st.blocks[len(st.blocks)-1]; top.kind == blockFor && !top.sawIn {
			top.sawIn = true
		}
	}
	st.atStart = false
}

func (s *stmtSplitter) handleLookaheadBodyTransition(st *untilLookahead, kw string, idx int) {
	if st.caseExprDepth != 0 || st.typeAngleDepth != 0 || len(st.blocks) == 0 {
		st.atStart = false

		return
	}
	top := &st.blocks[len(st.blocks)-1]
	switch kw {
	case "THEN":
		st.atStart = top.kind == blockIf || top.kind == blockCaseStmt || top.kind == blockBegin
	case "ELSE":
		st.atStart = top.kind == blockIf || top.kind == blockCaseStmt
	case "DO":
		if !top.enteredBody && ((top.kind == blockWhile && s.isDoBodyStart(idx)) || (top.kind == blockFor && top.sawIn)) {
			top.enteredBody = true
			st.atStart = true
		} else {
			st.atStart = false
		}
	default:
		st.atStart = false
	}
}

func popTopLookaheadFrame(st *untilLookahead) {
	top := st.blocks[len(st.blocks)-1].kind
	st.blocks = st.blocks[:len(st.blocks)-1]
	if top == blockCaseExpr && st.caseExprDepth > 0 {
		st.caseExprDepth--
	}
}

func (s *stmtSplitter) handleLookaheadEnd(st *untilLookahead, idx int) int {
	st.atStart = false
	if len(st.blocks) == 0 {
		return idx
	}

	top := st.blocks[len(st.blocks)-1].kind
	nextIdx, ok := s.nextSQLToken(idx + 1)
	if ok && s.tokens[nextIdx].Kind == TokenIdent {
		nextUpper := strings.ToUpper(s.tokens[nextIdx].Text(s.src))
		if targetKind, isCompound := endKeywordBlockMap[nextUpper]; isCompound {
			if (top == blockCaseExpr || top == blockBegin) && isUnreservedEndAlias(nextUpper) {
				popTopLookaheadFrame(st)

				return idx
			}
			s.popLookaheadTarget(st, targetKind)

			return nextIdx
		}
	}

	if top == blockBegin || top == blockCaseExpr || top == blockCaseStmt {
		popTopLookaheadFrame(st)
	}

	return idx
}

func (s *stmtSplitter) popLookaheadTarget(st *untilLookahead, target sqlBlockKind) {
	if target == blockRepeat {
		s.popLookaheadRepeat(st)

		return
	}
	s.popLookaheadBlock(st, target)
}

func discardLookaheadFrames(st *untilLookahead, idx int) {
	for _, popped := range st.blocks[idx:] {
		switch popped.kind {
		case blockRepeat:
			st.repeatDepth--
		case blockCaseExpr:
			if st.caseExprDepth > 0 {
				st.caseExprDepth--
			}
		default:
		}
	}
	st.blocks = st.blocks[:idx]
	if st.repeatDepth <= 0 {
		st.done = true
	}
}

func (s *stmtSplitter) popLookaheadBlock(st *untilLookahead, target sqlBlockKind) {
	for idx, frame := range slices.Backward(st.blocks) {
		if frame.kind == target || (target == blockCaseStmt && frame.kind == blockCaseExpr) {
			discardLookaheadFrames(st, idx)

			return
		}
	}
}

func (s *stmtSplitter) popLookaheadRepeat(st *untilLookahead) {
	for idx, frame := range slices.Backward(st.blocks) {
		if frame.kind == blockRepeat {
			discardLookaheadFrames(st, idx)

			return
		}
	}
	st.repeatDepth--
	if st.repeatDepth <= 0 {
		st.done = true
	}
}

func (s *stmtSplitter) stepLookaheadPunct(st *untilLookahead, ch byte) {
	st.sawTypeCtor = false
	st.afterDot = ch == '.'
	switch ch {
	case '(':
		st.parenDepth++
	case ')':
		if st.parenDepth > 0 {
			st.parenDepth--
		}
	case '[':
		st.bracketDepth++
	case ']':
		if st.bracketDepth > 0 {
			st.bracketDepth--
		}
	case '{':
		st.braceDepth++
	case '}':
		if st.braceDepth > 0 {
			st.braceDepth--
		}
	case ';':
		atTopDepth := st.parenDepth == 0 && st.bracketDepth == 0 && st.braceDepth == 0 && st.typeAngleDepth == 0
		st.typeAngleDepth = 0
		if atTopDepth && len(st.blocks) > 0 {
			markLoopHeaderClosed(&st.blocks[len(st.blocks)-1])
		}
		st.atStart = st.parenDepth == 0 && st.bracketDepth == 0 && st.braceDepth == 0

		return
	default:
	}
	st.atStart = false
}

func (s *stmtSplitter) handleBodyTransition(kw string, idx int) {
	if len(s.sqlStack) == 0 {
		s.atStmtStart = false

		return
	}
	atTopDepth := s.parenDepth == 0 && s.bracketDepth == 0 && s.braceDepth == 0 && s.typeAngleDepth == 0
	top := &s.sqlStack[len(s.sqlStack)-1]
	switch kw {
	case "THEN":
		s.atStmtStart = atTopDepth && (top.kind == blockIf || top.kind == blockCaseStmt || top.kind == blockBegin)
	case "ELSE":
		s.atStmtStart = atTopDepth && (top.kind == blockIf || top.kind == blockCaseStmt)
	case "DO":
		if s.canEnterDoBody(top, idx) {
			top.enteredBody = true
			s.atStmtStart = true
		} else {
			s.atStmtStart = false
		}
	default:
		s.atStmtStart = false
	}
}

func (s *stmtSplitter) canEnterDoBody(top *sqlBlockFrame, doIdx int) bool {
	if s.parenDepth != 0 || s.bracketDepth != 0 || s.braceDepth != 0 || s.typeAngleDepth != 0 || top.enteredBody {
		return false
	}
	switch top.kind {
	case blockFor:
		return top.sawIn
	case blockWhile:
		return s.isDoBodyStart(doIdx)
	default:
		return false
	}
}

func (s *stmtSplitter) isDoBodyStart(doIdx int) bool {
	nextIdx, ok := s.nextSQLToken(doIdx + 1)
	if !ok {
		return true
	}
	tok := s.tokens[nextIdx]
	if tok.Kind == TokenOperator {
		return false
	}
	if tok.Kind == TokenPunct {
		return s.isDoBodyStartPunct(nextIdx, s.src[tok.Start])
	}
	if tok.Kind == TokenIdent {
		return s.isDoBodyStartIdent(nextIdx, strings.ToUpper(tok.Text(s.src)))
	}

	return true
}

func (s *stmtSplitter) isDoBodyStartPunct(nextIdx int, ch byte) bool {
	switch ch {
	case '.', ',', ')', ']', '[', ';', ':':
		return false
	case '(':
		afterParen, hasAfter := s.skipParenGroup(nextIdx)
		if !hasAfter {
			return false
		}

		return !s.isDoParenContinuation(afterParen)
	default:
		return true
	}
}

func isDoConditionKeyword(upper string) bool {
	switch upper {
	case "AND", "OR", "IS", "IN", "BETWEEN", "LIKE", "NOT", "AT", "COLLATE":
		return true
	default:
		return false
	}
}

func isIntervalUnitKeyword(upper string) bool {
	switch upper {
	case "YEAR", "QUARTER", "MONTH", "WEEK", "DAY",
		"HOUR", "MINUTE", "SECOND", "MILLISECOND", "MICROSECOND", "NANOSECOND":
		return true
	default:
		return false
	}
}

func (s *stmtSplitter) hasColonAfter(idx int) bool {
	afterIdx, hasAfter := s.nextSQLToken(idx + 1)

	return hasAfter && s.tokens[afterIdx].Kind == TokenPunct && s.src[s.tokens[afterIdx].Start] == ':'
}

func (s *stmtSplitter) isDoParenContinuation(afterIdx int) bool {
	tok := s.tokens[afterIdx]
	if tok.Kind == TokenOperator {
		return tok.Text(s.src) != "|>"
	}
	if tok.Kind == TokenPunct {
		switch s.src[tok.Start] {
		case '.', '[', ')', ',', ':':
			return true
		default:
			return false
		}
	}
	if tok.Kind == TokenIdent {
		upper := strings.ToUpper(tok.Text(s.src))
		if upper == "DO" || isDoConditionKeyword(upper) {
			return true
		}
		if isIntervalUnitKeyword(upper) {
			return !s.hasColonAfter(afterIdx)
		}
	}

	return false
}

func (s *stmtSplitter) isDoBodyStartIdent(nextIdx int, upper string) bool {
	if isDoConditionKeyword(upper) {
		return false
	}
	if upper == "DO" || isIntervalUnitKeyword(upper) {
		return s.hasColonAfter(nextIdx)
	}

	return true
}

func isUnreservedEndAlias(upper string) bool {
	return upper == "REPEAT" || upper == "LOOP" || upper == "WHILE"
}

func (s *stmtSplitter) handleEnd(idx int) int {
	s.atStmtStart = false
	if len(s.sqlStack) == 0 {
		return idx
	}

	top := s.sqlStack[len(s.sqlStack)-1].kind
	nextIdx, ok := s.nextSQLToken(idx + 1)
	if ok && s.tokens[nextIdx].Kind == TokenIdent {
		nextUpper := strings.ToUpper(s.tokens[nextIdx].Text(s.src))
		if targetKind, isCompound := endKeywordBlockMap[nextUpper]; isCompound {
			if (top == blockCaseExpr || top == blockBegin) && isUnreservedEndAlias(nextUpper) {
				s.sqlStack = s.sqlStack[:len(s.sqlStack)-1]

				return idx
			}
			s.popMatchingBlock(targetKind)
			s.stmtEnd = int(s.tokens[nextIdx].End)

			return nextIdx
		}
	}

	if top == blockBegin || top == blockCaseExpr || top == blockCaseStmt {
		s.sqlStack = s.sqlStack[:len(s.sqlStack)-1]
	}

	return idx
}

func (s *stmtSplitter) popMatchingBlock(target sqlBlockKind) {
	for idx, frame := range slices.Backward(s.sqlStack) {
		if frame.kind == target || (target == blockCaseStmt && frame.kind == blockCaseExpr) {
			s.sqlStack = s.sqlStack[:idx]

			return
		}
	}
}

func (s *stmtSplitter) nextSQLToken(from int) (int, bool) {
	for i := from; i < len(s.tokens); i++ {
		tok := s.tokens[i]
		if tok.Mode == ModeSQL && !tok.IsTrivia() {
			return i, true
		}
	}

	return -1, false
}

func (s *stmtSplitter) skipParenGroup(openParenIdx int) (int, bool) {
	depth := 0
	for i := openParenIdx; i < len(s.tokens); i++ {
		tok := s.tokens[i]
		if tok.Mode != ModeSQL || tok.Kind != TokenPunct {
			continue
		}
		switch s.src[tok.Start] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return s.nextSQLToken(i + 1)
			}
		default:
		}
	}

	return -1, false
}

// projectWithoutJinja projects src when its tokens hold no Jinja, the
// common case for a plain .sql file, which is what projector.run does to
// such text without walking it: the text with each comment, and a leading
// byte order mark, blanked to spaces that keep line breaks, mapped one to
// one. It reports false when a token could change that, so the caller runs
// the projector. On a 280 KB file the projector ran 15 million
// instructions per keystroke for this result.
func projectWithoutJinja(src string, tokens []Token, targets []BranchSpan) (batchProjection, bool) {
	blank := 0
	for _, tok := range tokens {
		if tok.Mode != ModeSQL {
			return batchProjection{}, false
		}

		switch tok.Kind {
		case TokenJinjaBlockOpen, TokenJinjaExprOpen, TokenJinjaComment, TokenJinjaRawBody:
			return batchProjection{}, false
		case TokenComment:
			blank++
		default:
		}
	}

	bom := len(tokens) > 0 && tokens[0].Kind == TokenWhitespace && strings.HasPrefix(src, UTF8BOM)

	sql := src
	if blank > 0 || bom {
		var b strings.Builder
		b.Grow(len(src))

		copied := 0
		for i, tok := range tokens {
			if tok.Kind == TokenComment || i == 0 && bom {
				b.WriteString(src[copied:tok.Start])
				writeBlanked(&b, src[tok.Start:tok.End])
				copied = int(tok.End)
			}
		}

		b.WriteString(src[copied:])
		sql = b.String()
	}

	blocks := map[int]*jinjaBlockMeta{}

	return batchProjection{
		ProjectedSQL: ProjectedSQL{
			SQL: sql,
			OffsetMap: &OffsetMap{
				origLen:   len(src),
				shadowLen: len(src),
				segments:  []offsetSegment{{origEnd: len(src), shadowEnd: len(src), kind: segOneToOne}},
			},
		},
		blocks:   blocks,
		selected: selectBranches(blocks, targets),
	}, true
}

// writeBlanked writes s with every byte but line breaks replaced by a
// space, as projector.appendBlanked writes it.
func writeBlanked(b *strings.Builder, s string) {
	for i := range len(s) {
		if c := s[i]; c == '\n' || c == '\r' {
			b.WriteByte(c)
		} else {
			b.WriteByte(' ')
		}
	}
}
