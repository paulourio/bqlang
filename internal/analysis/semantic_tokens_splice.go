package analysis

import (
	"maps"
	"slices"
	"sort"

	"github.com/paulourio/bqlang/internal/syntax"
)

// A keystroke changes the semantic tokens of one statement, but a full build
// resolves the candidates of the whole document: it sorts and merges them,
// splits the result at line breaks, and relative-encodes them. A splice
// resolves only a window around the edit and stores the result in immutable
// fixed-size pages (~256 tokens each) with page-relative byte and line offsets.
//
// Because every semPageData is immutable and relative to its referencing
// semPageRef's (byteBase, lineBase), unchanged pages before and after the edit
// are shared verbatim by pointer across snapshots and across deltaHistory
// entries — avoiding full-document slice copies while preserving CRIT-03
// snapshot isolation.

const semPageTarget = 256

// semPageData holds an immutable block of merged byte tokens and their
// line-split and relative-encoded representations.
//
//   - merged[i].Start/End are relative to semPageRef.byteBase (merged[0].Start == 0).
//   - abs[i].Line is relative to semPageRef.lineBase (abs[0].Line == 0 when non-empty).
//   - encoded holds the 5-uint32-per-token LSP relative encoding of abs starting
//     from (0, 0); only token 0's (deltaLine, deltaChar) depends on the preceding page.
type semPageData struct {
	merged   []ByteSemanticToken
	abs      []AbsSemanticToken
	encoded  []uint32
	byteLen  int // merged[len-1].End (relative to byteBase)
	lineSpan int // abs[len-1].Line (relative to lineBase), 0 if len(abs) == 0
}

func (d *semPageData) estimatedBytes() int {
	if d == nil {
		return 0
	}

	return 96 + cap(d.merged)*32 + cap(d.abs)*32 + cap(d.encoded)*4
}

type semPageRef struct {
	byteBase int
	lineBase int
	absStart int // total abs tokens in all preceding pages
	data     *semPageData
}

// pagedSemTokens is an immutable paged view of a snapshot's encoded semantic tokens,
// used by both semanticTokenCache and deltaHistory so delta snapshots share
// unchanged page backing arrays instead of cloning full []uint32 buffers.
type pagedSemTokens struct {
	pages    []semPageRef
	totalAbs int
}

func (p pagedSemTokens) prevTokenBefore(lo int) (line, char int, ok bool) {
	for i := lo - 1; i >= 0; i-- {
		d := p.pages[i].data
		if d != nil && len(d.abs) > 0 {
			last := d.abs[len(d.abs)-1]

			return p.pages[i].lineBase + last.Line, last.StartChar, true
		}
	}

	return 0, 0, false
}

func appendEncodedPage(dst []uint32, pos int, ref semPageRef, prevLine, prevChar int, hasPrev bool) (nextPos, nextLine, nextChar int, nextHasPrev bool) {
	d := ref.data
	if d == nil || len(d.abs) == 0 {
		return pos, prevLine, prevChar, hasPrev
	}

	copy(dst[pos:pos+len(d.encoded)], d.encoded)

	first := d.abs[0]
	firstLine := ref.lineBase + first.Line
	firstChar := first.StartChar
	deltaLine, deltaChar := relativeDelta(firstLine, firstChar, prevLine, prevChar, hasPrev)
	dst[pos] = safeUint32(deltaLine)
	dst[pos+1] = safeUint32(deltaChar)

	last := d.abs[len(d.abs)-1]

	return pos + len(d.encoded), ref.lineBase + last.Line, last.StartChar, true
}

func relativeDelta(line, char, prevLine, prevChar int, hasPrev bool) (deltaLine, deltaChar int) {
	if !hasPrev {
		return line, char
	}

	deltaLine = line - prevLine
	if deltaLine == 0 {
		return 0, char - prevChar
	}

	return deltaLine, char
}

func (p pagedSemTokens) encodeFull() []uint32 {
	if p.totalAbs == 0 {
		return nil
	}

	out := make([]uint32, p.totalAbs*5)
	pos := 0
	prevLine, prevChar := 0, 0
	hasPrev := false

	for _, ref := range p.pages {
		pos, prevLine, prevChar, hasPrev = appendEncodedPage(out, pos, ref, prevLine, prevChar, hasPrev)
	}

	return out[:pos]
}

// encodePageSlice encodes pages[lo:hi], optionally including the first token
// of pages[hi] (when includeBoundaryToken is true and hi < len(pages)),
// starting relative to the last token before pages[lo] (or (0,0) if lo == 0).
func (p pagedSemTokens) encodePageSlice(lo, hi int, includeBoundaryToken bool) []uint32 {
	prevLine, prevChar, hasPrev := p.prevTokenBefore(lo)
	hasBoundary := includeBoundaryToken && hi < len(p.pages) && p.pages[hi].data != nil && len(p.pages[hi].data.abs) > 0

	totalToks := 0
	for i := lo; i < hi; i++ {
		if d := p.pages[i].data; d != nil {
			totalToks += len(d.abs)
		}
	}
	if hasBoundary {
		totalToks++
	}
	if totalToks == 0 {
		return nil
	}

	out := make([]uint32, totalToks*5)
	pos := 0
	for i := lo; i < hi; i++ {
		pos, prevLine, prevChar, hasPrev = appendEncodedPage(out, pos, p.pages[i], prevLine, prevChar, hasPrev)
	}

	if hasBoundary {
		ref := p.pages[hi]
		first := ref.data.abs[0]
		deltaLine, deltaChar := relativeDelta(ref.lineBase+first.Line, first.StartChar, prevLine, prevChar, hasPrev)
		out[pos] = safeUint32(deltaLine)
		out[pos+1] = safeUint32(deltaChar)
		out[pos+2] = safeUint32(first.Length)
		out[pos+3] = uint32(first.Type)
		out[pos+4] = uint32(first.Modifiers)
		pos += 5
	}

	return out[:pos]
}

func matchingPrefixPages(prev, next []semPageRef) int {
	p := 0
	for p < len(prev) && p < len(next) && prev[p].data == next[p].data && prev[p].lineBase == next[p].lineBase {
		p++
	}

	return p
}

func matchingSuffixPages(prev, next []semPageRef, prefix int) int {
	n, m := len(prev), len(next)
	s := 0
	for s < n-prefix && s < m-prefix {
		ai, bi := n-1-s, m-1-s
		if prev[ai].data != next[bi].data {
			break
		}
		if s > 0 && prev[ai+1].lineBase-prev[ai].lineBase != next[bi+1].lineBase-next[bi].lineBase {
			break
		}
		s++
	}

	return s
}

// diffPagedSemanticTokens computes the minimal LSP semanticTokens/full/delta
// edits transforming prev into next by skipping shared immutable prefix and
// suffix pages by pointer identity, avoiding full-document []uint32 allocations.
func diffPagedSemanticTokens(prev, next pagedSemTokens) []SemanticTokensEdit {
	if prev.totalAbs == 0 && next.totalAbs == 0 {
		return []SemanticTokensEdit{}
	}

	n, m := len(prev.pages), len(next.pages)
	prefix := matchingPrefixPages(prev.pages, next.pages)
	if prefix == n && n == m {
		return []SemanticTokensEdit{}
	}

	suffix := matchingSuffixPages(prev.pages, next.pages, prefix)

	// Token 0 of the first matching suffix page is encoded relative to the
	// preceding (potentially edited) page, so include that boundary token in
	// the diff window when suffix > 0.
	includeBoundary := suffix > 0
	prevMid := prev.encodePageSlice(prefix, n-suffix, includeBoundary)
	nextMid := next.encodePageSlice(prefix, m-suffix, includeBoundary)

	edits := DiffSemanticTokens(prevMid, nextMid)
	if len(edits) == 0 {
		return edits
	}

	prefixAbs := prev.totalAbs
	if prefix < n {
		prefixAbs = prev.pages[prefix].absStart
	}
	offset := safeUint32(prefixAbs * 5)
	for i := range edits {
		edits[i].Start += offset
	}

	return edits
}

// buildSemPages partitions sorted non-overlapping merged tokens into immutable
// pages of up to semPageTarget tokens each and splits/encodes each page.
func buildSemPages(li *syntax.LineIndex, merged []ByteSemanticToken) ([]semPageRef, int) {
	if li == nil || len(merged) == 0 {
		return nil, 0
	}

	numPages := (len(merged) + semPageTarget - 1) / semPageTarget
	pages := make([]semPageRef, 0, numPages)
	totalAbs := 0
	hint := li.PositionAt(merged[0].Start).Line

	for start := 0; start < len(merged); start += semPageTarget {
		end := min(start+semPageTarget, len(merged))
		seg := merged[start:end]
		byteBase := seg[0].Start

		relMerged := make([]ByteSemanticToken, len(seg))
		for i, tok := range seg {
			tok.Start -= byteBase
			tok.End -= byteBase
			relMerged[i] = tok
		}

		abs := make([]AbsSemanticToken, 0, len(seg))
		for _, tok := range seg {
			abs, hint = appendSplitTokenAcrossLines(abs, li, tok, hint)
		}

		lineBase := 0
		lineSpan := 0
		if len(abs) > 0 {
			lineBase = abs[0].Line
			lineSpan = abs[len(abs)-1].Line - lineBase
			for i := range abs {
				abs[i].Line -= lineBase
			}
		}

		encoded := encodeRelative(abs)
		data := &semPageData{
			merged:   relMerged,
			abs:      abs,
			encoded:  encoded,
			byteLen:  relMerged[len(relMerged)-1].End,
			lineSpan: lineSpan,
		}

		pages = append(pages, semPageRef{
			byteBase: byteBase,
			lineBase: lineBase,
			absStart: totalAbs,
			data:     data,
		})
		totalAbs += len(abs)
	}

	return pages, totalAbs
}

// stmtSemChunk holds one statement's sorted semantic candidates relative to its
// statement's origStart, immutable so unchanged statements reuse the same
// pointer across edits without re-mapping or re-sorting.
type stmtSemChunk struct {
	tokens []ByteSemanticToken // Start, End relative to origStart
	bounds syntax.ByteSpan     // relative to origStart (End <= Start when empty)
}

type stmtChunkRef struct {
	origStart      int
	parserSrc      []ByteSemanticToken
	resolvedSrc    []ByteSemanticToken
	usedDeclScopes bool
	hadParseErr    bool
	linearMap      bool
	chunk          *stmtSemChunk
}

func (r stmtChunkRef) absBounds() syntax.ByteSpan {
	if r.chunk == nil || r.chunk.bounds.End <= r.chunk.bounds.Start {
		return syntax.ByteSpan{}
	}

	return syntax.ByteSpan{
		Start: r.origStart + r.chunk.bounds.Start,
		End:   r.origStart + r.chunk.bounds.End,
	}
}

func sameTokenBacking(a, b []ByteSemanticToken) bool {
	if len(a) != len(b) {
		return false
	}
	if len(a) == 0 {
		return true
	}

	return &a[0] == &b[0]
}

// chunkList holds candidates in chunks: one per statement, or one per
// candidate.
type chunkList struct {
	refs []stmtChunkRef
}

func (l *chunkList) len() int { return len(l.refs) }

func (l *chunkList) estimatedBytes() int {
	if l == nil {
		return 0
	}

	// Each ref is 88 bytes; shared *stmtSemChunk backing is counted once per ref.
	total := cap(l.refs) * 88
	for _, r := range l.refs {
		if r.chunk != nil {
			total += 48 + cap(r.chunk.tokens)*32
		}
	}

	return total
}

func (l *chunkList) appendAllAbs(dst []ByteSemanticToken) []ByteSemanticToken {
	for _, r := range l.refs {
		if r.chunk == nil || len(r.chunk.tokens) == 0 {
			continue
		}
		base := r.origStart
		for _, t := range r.chunk.tokens {
			t.Start += base
			t.End += base
			dst = append(dst, t)
		}
	}

	return dst
}

// semanticInputs holds what a build needs besides the scanner tokens.
type semanticInputs struct {
	macros map[string]struct{}
	stmt   chunkList
	branch chunkList
}

func canReuseStmtRef(st *AnalyzedStatement, pr stmtChunkRef) bool {
	return st.ParseErr == nil && !pr.hadParseErr && !pr.usedDeclScopes && pr.linearMap &&
		sameTokenBacking(pr.parserSrc, st.ParserTokens) &&
		sameTokenBacking(pr.resolvedSrc, st.ResolvedTokens)
}

func reuseUnchangedStmtRefs(refs []stmtChunkRef, stmts []*AnalyzedStatement, prevRefs []stmtChunkRef) (reusedPrefix, reusedSuffix int) {
	nCur, nOld := len(stmts), len(prevRefs)
	for reusedPrefix < nCur && reusedPrefix < nOld && canReuseStmtRef(stmts[reusedPrefix], prevRefs[reusedPrefix]) {
		pr := prevRefs[reusedPrefix]
		pr.origStart = stmts[reusedPrefix].OrigSpan.Start
		refs[reusedPrefix] = pr
		reusedPrefix++
	}

	for reusedSuffix < nCur-reusedPrefix && reusedSuffix < nOld-reusedPrefix {
		ci, oi := nCur-1-reusedSuffix, nOld-1-reusedSuffix
		if !canReuseStmtRef(stmts[ci], prevRefs[oi]) {
			break
		}
		pr := prevRefs[oi]
		pr.origStart = stmts[ci].OrigSpan.Start
		refs[ci] = pr
		reusedSuffix++
	}

	return reusedPrefix, reusedSuffix
}

func collectBranchChunkRefs(branches []BranchAnalysis) []stmtChunkRef {
	totalBranch := 0
	for _, br := range branches {
		totalBranch += len(br.OrigTokens)
	}
	if totalBranch == 0 {
		return nil
	}

	out := make([]stmtChunkRef, 0, totalBranch)
	for _, br := range branches {
		for _, t := range br.OrigTokens {
			origStart := t.Start
			rel := t
			rel.Start = 0
			rel.End = t.End - origStart
			var b syntax.ByteSpan
			if t.Start >= 0 && t.End > t.Start {
				b = syntax.ByteSpan{Start: 0, End: rel.End}
			}
			out = append(out, stmtChunkRef{
				origStart: origStart,
				chunk: &stmtSemChunk{
					tokens: []ByteSemanticToken{rel},
					bounds: b,
				},
			})
		}
	}

	return out
}

// collectSemanticInputs collects the candidates of every statement, one
// chunk per statement, and of the secondary branches, one chunk per
// candidate. When prev is non-nil, unchanged leading and trailing statements
// whose parser/resolved token backing slices are unchanged reuse their
// immutable *stmtSemChunk pointers directly with zero allocations.
func collectSemanticInputs(snap *DocumentSnapshot, lkg lkgProvider, prev *semanticTokenCache) semanticInputs {
	var macros map[string]struct{}
	if snap.TriggerMask.Has(syntax.MaskHasJinja) {
		macros = collectJinjaMacroNames(snap.Text, snap.Tokens)
	}

	declScopes := buildDeclaredVarScopes(snap.DeclaredVars, len(snap.Text))
	linearMap := !snap.TriggerMask.Has(syntax.MaskHasJinja) && len(snap.Projected.Exprs) == 0
	noDeclScopes := len(declScopes) == 0

	nCur := len(snap.Statements)
	refs := make([]stmtChunkRef, nCur)

	reusedPrefix, reusedSuffix := 0, 0
	if linearMap && noDeclScopes && prev != nil && len(prev.inputs.stmt.refs) > 0 {
		reusedPrefix, reusedSuffix = reuseUnchangedStmtRefs(refs, snap.Statements, prev.inputs.stmt.refs)
	}

	for i := reusedPrefix; i < nCur-reusedSuffix; i++ {
		st := snap.Statements[i]
		origStart := st.OrigSpan.Start
		var toks []ByteSemanticToken
		if st.ParseErr == nil {
			toks = make([]ByteSemanticToken, 0, len(st.ParserTokens)+len(st.ResolvedTokens))
			toks = appendMappedTokens(toks, snap, st, st.ParserTokens, declScopes)
			toks = appendMappedTokens(toks, snap, st, st.ResolvedTokens, nil)
		} else {
			toks = lkg.appendForSpan(toks, snap.Text, snap.Tokens, st.OrigSpan)
		}

		refs[i] = stmtChunkRef{
			origStart:      origStart,
			parserSrc:      st.ParserTokens,
			resolvedSrc:    st.ResolvedTokens,
			usedDeclScopes: !noDeclScopes,
			hadParseErr:    st.ParseErr != nil,
			linearMap:      linearMap,
			chunk:          buildStmtSemChunk(toks, origStart),
		}
	}

	return semanticInputs{
		macros: macros,
		stmt:   chunkList{refs: refs},
		branch: chunkList{refs: collectBranchChunkRefs(snap.Branches)},
	}
}

func buildStmtSemChunk(toks []ByteSemanticToken, origStart int) *stmtSemChunk {
	if len(toks) == 0 {
		return nil
	}

	slices.SortStableFunc(toks, compareCandidates)

	var b syntax.ByteSpan
	for i := range toks {
		t := toks[i]
		if t.Start >= 0 && t.End > t.Start {
			rs, re := t.Start-origStart, t.End-origStart
			if b.End <= b.Start {
				b = syntax.ByteSpan{Start: rs, End: re}
			} else {
				b = syntax.ByteSpan{Start: min(b.Start, rs), End: max(b.End, re)}
			}
		}
		toks[i].Start -= origStart
		toks[i].End -= origStart
	}

	return &stmtSemChunk{
		tokens: toks,
		bounds: b,
	}
}

// lexicalChange counts the tokens reused from each end of the base scan.
type lexicalChange struct {
	base   uint64
	reused syntax.TokenReuse
}

// semanticTokenCache is a build's inputs and paged immutable result.
type semanticTokenCache struct {
	scanRevision uint64
	inputs       semanticInputs
	textLen      int
	tokens       []syntax.Token
	lines        *syntax.LineIndex
	pages        []semPageRef
	totalAbs     int
}

func (c *semanticTokenCache) paged() pagedSemTokens {
	if c == nil {
		return pagedSemTokens{}
	}

	return pagedSemTokens{pages: c.pages, totalAbs: c.totalAbs}
}

func (c *semanticTokenCache) allByteTokens() []ByteSemanticToken {
	if c == nil || len(c.pages) == 0 {
		return nil
	}

	total := 0
	for _, p := range c.pages {
		total += len(p.data.merged)
	}
	if total == 0 {
		return nil
	}

	out := make([]ByteSemanticToken, 0, total)
	for _, p := range c.pages {
		base := p.byteBase
		for _, tok := range p.data.merged {
			tok.Start += base
			tok.End += base
			out = append(out, tok)
		}
	}

	return out
}

func (c *semanticTokenCache) allAbsTokens() []AbsSemanticToken {
	if c == nil || c.totalAbs == 0 {
		return nil
	}

	out := make([]AbsSemanticToken, 0, c.totalAbs)
	for _, p := range c.pages {
		base := p.lineBase
		for _, tok := range p.data.abs {
			tok.Line += base
			out = append(out, tok)
		}
	}

	return out
}

func (c *semanticTokenCache) encodeFull() []uint32 {
	if c == nil {
		return nil
	}

	return c.paged().encodeFull()
}

func (c *semanticTokenCache) rangeTokens(rng syntax.Range) []uint32 {
	if c == nil || len(c.pages) == 0 || posLessOrEqual(rng.End, rng.Start) {
		return []uint32{}
	}

	// Binary search for the first page whose last line >= rng.Start.Line.
	first := sort.Search(len(c.pages), func(i int) bool {
		p := c.pages[i]
		if p.data == nil || len(p.data.abs) == 0 {
			return false
		}

		return p.lineBase+p.data.lineSpan >= rng.Start.Line
	})

	var filtered []AbsSemanticToken
	for i := first; i < len(c.pages); i++ {
		p := c.pages[i]
		if p.data == nil || len(p.data.abs) == 0 {
			continue
		}
		if p.lineBase > rng.End.Line {
			break
		}

		base := p.lineBase
		for _, tok := range p.data.abs {
			tok.Line += base
			if absTokenIntersectsRange(tok, rng) {
				filtered = append(filtered, tok)
			}
		}
	}

	data := encodeRelative(filtered)
	if data == nil {
		return []uint32{}
	}

	return data
}

func (c *semanticTokenCache) estimatedBytes() int {
	if c == nil {
		return 0
	}

	total := 128 + cap(c.pages)*32 + c.inputs.stmt.estimatedBytes() + c.inputs.branch.estimatedBytes()
	for _, p := range c.pages {
		total += p.data.estimatedBytes()
	}

	return total
}

// spliceWindow is the range [start, end) of the new text that a splice
// resolves; it is [start, end-delta) in the old text.
type spliceWindow struct {
	start, end int
	delta      int
	// head and tail are how many leading and trailing bytes the texts
	// share.
	head, tail int
}

// splice builds the snapshot's semantic tokens from c, the cache of the
// previous build, sharing unchanged immutable prefix/suffix pages by pointer.
// Reports false when a full build is required.
func (c *semanticTokenCache) splice(snap *DocumentSnapshot, in semanticInputs, head, tail int) (*semanticTokenCache, bool) {
	if c == nil || snap.LineIndex == nil || c.lines == nil ||
		!maps.Equal(c.inputs.macros, in.macros) {
		return nil, false
	}

	w := c.window(snap, in, head, tail)
	win := resolveOverlaps(windowCandidates(snap, in, w))
	pages, totalAbs := c.splicePages(snap.LineIndex, win, w)
	if len(pages) == 0 {
		return nil, false
	}

	return &semanticTokenCache{
		scanRevision: snap.scanRevision,
		inputs:       in,
		textLen:      len(snap.Text),
		tokens:       snap.Tokens,
		lines:        snap.LineIndex,
		pages:        pages,
		totalAbs:     totalAbs,
	}, true
}

func (c *semanticTokenCache) splicePages(li *syntax.LineIndex, win []ByteSemanticToken, w spliceWindow) ([]semPageRef, int) {
	oldPages := c.pages

	// Prefix pages strictly before both the edit byte (w.head) and splice window
	// (w.start) have identical byte spans, line splits, and relative encodings.
	firstDirty := sort.Search(len(oldPages), func(i int) bool {
		end := oldPages[i].byteBase + oldPages[i].data.byteLen

		return end >= w.head || end > w.start
	})

	// Suffix pages starting at or after both w.end and the first line strictly
	// following the edited tail line share identical *semPageData, shifted only
	// by w.delta in byteBase and lineDelta in lineBase.
	tailLineStart := li.ByteLen()
	if line := li.PositionAt(li.ByteLen() - w.tail).Line; line+1 < li.LineCount() {
		tailLineStart = li.LineStart(line + 1)
	}

	oldSuffixLimit := max(w.end, tailLineStart) - w.delta
	firstCleanSuffix := firstDirty + sort.Search(len(oldPages)-firstDirty, func(i int) bool {
		return oldPages[firstDirty+i].byteBase >= oldSuffixLimit
	})

	// Reconstruct merged byte tokens only for the dirty page slice.
	oldWinEnd := w.end - w.delta
	estMid := len(win)
	for i := firstDirty; i < firstCleanSuffix; i++ {
		estMid += len(oldPages[i].data.merged)
	}

	dirtyMerged := make([]ByteSemanticToken, 0, estMid)
	for i := firstDirty; i < firstCleanSuffix; i++ {
		p := oldPages[i]
		base := p.byteBase
		for _, tok := range p.data.merged {
			absStart := base + tok.Start
			if absStart >= w.start {
				break
			}
			tok.Start = absStart
			tok.End = base + tok.End
			dirtyMerged = append(dirtyMerged, tok)
		}
	}

	dirtyMerged = append(dirtyMerged, win...)

	for i := firstDirty; i < firstCleanSuffix; i++ {
		p := oldPages[i]
		base := p.byteBase
		for _, tok := range p.data.merged {
			absStart := base + tok.Start
			if absStart < oldWinEnd {
				continue
			}
			tok.Start = absStart + w.delta
			tok.End = base + tok.End + w.delta
			dirtyMerged = append(dirtyMerged, tok)
		}
	}

	midPages, midAbs := buildSemPages(li, dirtyMerged)
	suffixCount := len(oldPages) - firstCleanSuffix
	if firstDirty == 0 && len(midPages) == 0 && suffixCount == 0 {
		return nil, 0
	}

	lineDelta := li.LineCount() - c.lines.LineCount()
	outPages := make([]semPageRef, 0, firstDirty+len(midPages)+suffixCount)
	outPages = append(outPages, oldPages[:firstDirty]...)

	totalAbs := 0
	if firstDirty > 0 {
		lastPre := oldPages[firstDirty-1]
		totalAbs = lastPre.absStart + len(lastPre.data.abs)
	}

	for _, mp := range midPages {
		mp.absStart = totalAbs
		totalAbs += len(mp.data.abs)
		outPages = append(outPages, mp)
	}

	for _, sp := range oldPages[firstCleanSuffix:] {
		sp.byteBase += w.delta
		sp.lineBase += lineDelta
		sp.absStart = totalAbs
		totalAbs += len(sp.data.abs)
		outPages = append(outPages, sp)
	}

	_ = midAbs

	return outPages, totalAbs
}

// window returns the range the splice resolves. The scanner's part of it
// already holds the edited bytes, [head, newLen-tail), and widening only
// grows it, so the range is not empty in either text.
func (c *semanticTokenCache) window(snap *DocumentSnapshot, in semanticInputs, head, tail int) spliceWindow {
	oldLen, newLen := c.textLen, len(snap.Text)
	head = max(0, min(head, oldLen, newLen))
	tail = max(0, min(tail, oldLen-head, newLen-head))

	w := spliceWindow{delta: newLen - oldLen, head: head, tail: tail}
	p, s := 0, 0
	change := snap.scannerChange
	if change.base != 0 && change.base == c.scanRevision {
		// The scanner and renderer may have observed different text versions.
		// Use the proof only within the semantic cache's unchanged byte ranges.
		if change.reused.Prefix == 0 || int(snap.Tokens[change.reused.Prefix-1].End) <= head {
			p = change.reused.Prefix
		}
		if change.reused.Suffix == 0 || int(snap.Tokens[len(snap.Tokens)-change.reused.Suffix].Start) >= newLen-tail {
			s = change.reused.Suffix
		}
	}
	w.start, w.end = scannerWindow(c.tokens, snap.Tokens, head, newLen-tail, w.delta, newLen, p, s)
	w.widen(&c.inputs.stmt, &in.stmt)
	w.widen(&c.inputs.branch, &in.branch)
	w.settle(snap.Tokens, &in.stmt, &in.branch)

	return w
}

// scannerWindow returns the range outside which the tokens of the two
// texts, shifted after it, and the candidates they classify into are the
// same. Old tokens before head and from tailStart on in the new text are
// compared; a Jinja identifier's class depends on the tokens next to it,
// so the last such token before the range and the first after it are
// classified again.
func scannerWindow(old, cur []syntax.Token, head, tailStart, delta, newLen, p, s int) (start, end int) {
	for p < len(old) && p < len(cur) && int(cur[p].End) <= head && old[p] == cur[p] {
		p++
	}

	for s < len(old)-p && s < len(cur)-p {
		o, n := old[len(old)-1-s], cur[len(cur)-1-s]
		if int(n.Start) < tailStart || !o.MatchesShifted(n, delta) {
			break
		}

		s++
	}

	if i := lastNonTrivia(cur[:p]); i > 0 {
		start = int(cur[i].Start)
	}

	end = newLen
	if i := firstNonTrivia(cur, len(cur)-s); i >= 0 {
		end = int(cur[i].End)
	}

	return start, end
}

func lastNonTrivia(tokens []syntax.Token) int {
	for i, t := range slices.Backward(tokens) {
		if !t.IsTrivia() {
			return i
		}
	}

	return -1
}

func firstNonTrivia(tokens []syntax.Token, from int) int {
	for i := from; i < len(tokens); i++ {
		if !tokens[i].IsTrivia() {
			return i
		}
	}

	return -1
}

// widen grows the window to hold every candidate of old and cur outside
// the leading chunks the two share and the trailing chunks they share
// shifted.
func (w *spliceWindow) widen(old, cur *chunkList) {
	nOld, nCur := old.len(), cur.len()

	k := 0
	for k < nOld && k < nCur && chunkRefEqual(old.refs[k], cur.refs[k], 0) {
		k++
	}

	j := 0
	for j < nOld-k && j < nCur-k && chunkRefEqual(old.refs[nOld-1-j], cur.refs[nCur-1-j], w.delta) {
		j++
	}

	for _, r := range old.refs[k:] {
		if b := r.absBounds(); b.End > b.Start {
			w.start = min(w.start, b.Start)
		}
	}

	for _, r := range cur.refs[k:] {
		if b := r.absBounds(); b.End > b.Start {
			w.start = min(w.start, b.Start)
		}
	}

	for _, r := range old.refs[:nOld-j] {
		if b := r.absBounds(); b.End > b.Start {
			w.end = max(w.end, b.End+w.delta)
		}
	}

	for _, r := range cur.refs[:nCur-j] {
		if b := r.absBounds(); b.End > b.Start {
			w.end = max(w.end, b.End)
		}
	}
}

func chunkRefEqual(oldRef, curRef stmtChunkRef, delta int) bool {
	if oldRef.chunk == nil && curRef.chunk == nil {
		return true
	}
	if oldRef.chunk == nil || curRef.chunk == nil {
		return false
	}
	if oldRef.chunk == curRef.chunk && oldRef.origStart+delta == curRef.origStart {
		return true
	}

	ot, ct := oldRef.chunk.tokens, curRef.chunk.tokens
	if len(ot) != len(ct) {
		return false
	}

	shift := oldRef.origStart + delta - curRef.origStart
	for i, o := range ot {
		o.Start += shift
		o.End += shift
		if o != ct[i] {
			return false
		}
	}

	return true
}

// settle widens the window until no token or candidate of the new text
// crosses its ends. Outside the window the old text's tokens and
// candidates are the new text's, shifted after it, so none of those cross
// either.
func (w *spliceWindow) settle(tokens []syntax.Token, lists ...*chunkList) {
	for {
		start, end := w.start, w.end
		if tok, _, ok := syntax.TokenAt(tokens, w.start); ok && int(tok.Start) < w.start {
			w.start = int(tok.Start)
		}

		if tok, _, ok := syntax.TokenAt(tokens, w.end); ok && int(tok.Start) < w.end {
			w.end = int(tok.End)
		}

		for _, l := range lists {
			w.start, w.end = l.uncross(w.start, w.end)
		}

		if start == w.start && end == w.end {
			return
		}
	}
}

// uncross moves start back and end forward past the candidates that
// cross them.
func (l *chunkList) uncross(start, end int) (newStart, newEnd int) {
	for _, r := range l.refs {
		b := r.absBounds()
		if b.Start >= b.End || (b.End <= start || b.Start >= start) && (b.End <= end || b.Start >= end) {
			continue
		}

		base := r.origStart
		for _, t := range r.chunk.tokens {
			ts, te := base+t.Start, base+t.End
			if ts < start && start < te {
				start = ts
			}

			if ts < end && end < te {
				end = te
			}
		}
	}

	return start, end
}

// windowCandidates returns the new text's candidates inside the window, in
// the order a full build collects them.
func windowCandidates(snap *DocumentSnapshot, in semanticInputs, w spliceWindow) []ByteSemanticToken {
	tokens := snap.Tokens
	first := sort.Search(len(tokens), func(i int) bool { return int(tokens[i].Start) >= w.start })

	var out []ByteSemanticToken
	for i := first; i < len(tokens) && int(tokens[i].Start) < w.end; i++ {
		out = appendScannerToken(out, snap.Text, tokens, i, tokens[i], in.macros)
	}

	out = in.stmt.appendInside(out, w.start, w.end)

	return in.branch.appendInside(out, w.start, w.end)
}

// appendInside appends the candidates inside [start, end) to dst.
func (l *chunkList) appendInside(dst []ByteSemanticToken, start, end int) []ByteSemanticToken {
	for _, r := range l.refs {
		b := r.absBounds()
		if b.Start >= b.End || b.End <= start || b.Start >= end {
			continue
		}

		base := r.origStart
		for _, t := range r.chunk.tokens {
			ts, te := base+t.Start, base+t.End
			if ts >= start && te <= end {
				t.Start = ts
				t.End = te
				dst = append(dst, t)
			}
		}
	}

	return dst
}
