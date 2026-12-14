package analysis

import (
	"cmp"
	"context"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/paulourio/bqlang/internal/syntax"
)

// ByteSemanticToken represents a classified token in document byte coordinates.
type ByteSemanticToken struct {
	Start     int
	End       int
	Type      SemanticTokenType
	Modifiers SemanticTokenModifier
	Priority  uint8
}

// AbsSemanticToken represents a single-line semantic token in 0-based UTF-16 coordinates.
type AbsSemanticToken struct {
	Line      int
	StartChar int
	Length    int
	Type      SemanticTokenType
	Modifiers SemanticTokenModifier
}

// lkgEdit records a single byte-range replacement applied since a last-known-good
// snapshot was captured, so LKG token coordinates are shifted lazily only when a
// statement fails to parse and semantic tokens are actually requested.
type lkgEdit struct {
	start  int
	end    int
	insLen int
}

type lkgProvider struct {
	flat  []ByteSemanticToken
	snap  *DocumentSnapshot
	edits []lkgEdit
}

func (p lkgProvider) appendForSpan(
	dst []ByteSemanticToken,
	text string,
	scanTokens []syntax.Token,
	span syntax.ByteSpan,
) []ByteSemanticToken {
	if len(p.flat) > 0 {
		return appendLKGTokensForSpan(dst, text, scanTokens, p.flat, span)
	}

	if p.snap == nil {
		return dst
	}

	lkgCache := p.snap.ensureSemanticTokens()
	if lkgCache == nil || len(lkgCache.pages) == 0 {
		return dst
	}

	origSpan := unshiftSpanThroughEdits(span, p.edits)
	first := sort.Search(len(lkgCache.pages), func(i int) bool {
		return lkgCache.pages[i].byteBase+lkgCache.pages[i].data.byteLen > origSpan.Start
	})

	for i := first; i < len(lkgCache.pages); i++ {
		page := lkgCache.pages[i]
		if page.byteBase >= origSpan.End {
			break
		}

		dst = p.appendPageLKGTokens(dst, text, scanTokens, page, origSpan, span)
	}

	return dst
}

func (p lkgProvider) appendPageLKGTokens(
	dst []ByteSemanticToken,
	text string,
	scanTokens []syntax.Token,
	page semPageRef,
	origSpan, span syntax.ByteSpan,
) []ByteSemanticToken {
	base := page.byteBase
	for _, tok := range page.data.merged {
		if tok.Priority < priorityAST {
			continue
		}

		tok.Start += base
		tok.End += base
		if tok.End <= origSpan.Start {
			continue
		}
		if tok.Start >= origSpan.End {
			break
		}

		shifted, ok := shiftByteTokenThroughEdits(tok, p.edits)
		if !ok || !matchesLKGScanToken(text, scanTokens, shifted, span) {
			continue
		}

		dst = append(dst, shifted)
	}

	return dst
}

func matchesLKGScanToken(text string, scanTokens []syntax.Token, tok ByteSemanticToken, span syntax.ByteSpan) bool {
	if tok.Start < span.Start || tok.End > span.End || tok.End > len(text) || tok.Start >= tok.End {
		return false
	}

	scTok, _, found := syntax.TokenAt(scanTokens, tok.Start)
	if !found || scTok.Mode != syntax.ModeSQL || int(scTok.Start) != tok.Start || int(scTok.End) != tok.End {
		return false
	}

	return scTok.Kind == syntax.TokenIdent || scTok.Kind == syntax.TokenBacktickIdent
}

func shiftByteTokenThroughEdits(tok ByteSemanticToken, edits []lkgEdit) (ByteSemanticToken, bool) {
	for _, ed := range edits {
		switch {
		case tok.End <= ed.start:
			// Before edit; unchanged.
		case tok.Start >= ed.end:
			delta := ed.insLen - (ed.end - ed.start)
			tok.Start += delta
			tok.End += delta
			if tok.Start < 0 || tok.End <= tok.Start {
				return ByteSemanticToken{}, false
			}
		default:
			return ByteSemanticToken{}, false
		}
	}

	return tok, true
}

func unshiftSpanThroughEdits(span syntax.ByteSpan, edits []lkgEdit) syntax.ByteSpan {
	lo, hi := span.Start, span.End
	for _, ed := range slices.Backward(edits) {
		delta := ed.insLen - (ed.end - ed.start)
		newEnd := ed.start + ed.insLen
		if lo >= newEnd {
			lo -= delta
		} else if lo > ed.start {
			lo = ed.start
		}
		if hi >= newEnd {
			hi -= delta
		} else if hi > ed.start {
			hi = ed.end
		}
	}

	if lo < 0 {
		lo = 0
	}
	if hi < lo {
		hi = lo
	}

	return syntax.ByteSpan{Start: lo, End: hi}
}

// semanticSnapshot lazily materializes the paged semanticTokenCache for an
// immutable DocumentSnapshot. All inputs are immutable references captured when
// the snapshot was published, so concurrent readers remain 100% isolated from
// subsequent edits or closes (CRIT-03).
type semanticSnapshot struct {
	once  sync.Once
	cache *semanticTokenCache

	engine *Engine
	entry  *docEntry
	snap   *DocumentSnapshot
	prev   *semanticTokenCache
	head   int
	tail   int
	lkg    lkgProvider
}

func (s *semanticSnapshot) ensure() *semanticTokenCache {
	if s == nil {
		return nil
	}

	s.once.Do(func() {
		c := buildSemanticTokens(s.snap, s.lkg, s.prev, s.head, s.tail)
		s.cache = c

		engine := s.engine
		entry := s.entry
		snap := s.snap

		// Release references to previous caches/LKG snapshots once built.
		s.prev = nil
		s.lkg = lkgProvider{}
		s.engine = nil
		s.entry = nil
		s.snap = nil

		if entry != nil {
			var enforceURI string
			entry.mu.Lock()
			// A cost-only refresh copies the snapshot and shares this semantic memo.
			if !entry.closed && entry.snapshot != nil && entry.snapshot.sem == s && entry.contentGen == snap.ContentGen {
				entry.semCache = c
				entry.refreshSemanticBytesLocked()
				entry.semHead = len(snap.Text)
				entry.semTail = len(snap.Text)
				if engine != nil {
					engine.refreshEntryRetainedBytesLocked(entry)
					enforceURI = entry.uri
				}
			}
			entry.mu.Unlock()

			if engine != nil && enforceURI != "" {
				engine.enforceRetainedCacheBudget(enforceURI)
			}
		}
	})

	return s.cache
}

// ensureSemanticTokens returns the snapshot's paged semanticTokenCache,
// building it lazily on first request.
func (s *DocumentSnapshot) ensureSemanticTokens() *semanticTokenCache {
	if s == nil {
		return nil
	}
	if s.sem != nil {
		return s.sem.ensure()
	}

	return buildSemanticTokens(s, lkgProvider{}, nil, 0, 0)
}

// SemanticByteTokens returns the flattened byte-coordinate semantic tokens for s,
// building semantic tokens lazily if not yet materialized.
func (s *DocumentSnapshot) SemanticByteTokens() []ByteSemanticToken {
	return s.ensureSemanticTokens().allByteTokens()
}

// SemanticAbsTokens returns the flattened line-split UTF-16 semantic tokens for s,
// building semantic tokens lazily if not yet materialized.
func (s *DocumentSnapshot) SemanticAbsTokens() []AbsSemanticToken {
	return s.ensureSemanticTokens().allAbsTokens()
}

// EncodedSemanticTokens returns the full LSP relative-encoded uint32 slice for s,
// building semantic tokens lazily if not yet materialized.
func (s *DocumentSnapshot) EncodedSemanticTokens() []uint32 {
	return s.ensureSemanticTokens().encodeFull()
}

// buildSemanticTokens builds the paged semanticTokenCache for snap, splicing
// from prev when possible.
func buildSemanticTokens(
	snap *DocumentSnapshot,
	lkg lkgProvider,
	prev *semanticTokenCache,
	head, tail int,
) *semanticTokenCache {
	in := collectSemanticInputs(snap, lkg, prev)

	c, ok := prev.splice(snap, in, head, tail)
	if !ok {
		c = fullSemanticTokens(snap, in)
	}

	return c
}

// fullSemanticTokens classifies every scanner token and resolves the
// candidates of the whole document into immutable pages.
func fullSemanticTokens(snap *DocumentSnapshot, in semanticInputs) *semanticTokenCache {
	candidates := classifyScannerTokens(snap.Text, snap.Tokens, in.macros)
	candidates = in.stmt.appendAllAbs(candidates)
	candidates = in.branch.appendAllAbs(candidates)

	merged := resolveOverlaps(candidates)
	pages, totalAbs := buildSemPages(snap.LineIndex, merged)

	return &semanticTokenCache{
		scanRevision: snap.scanRevision,
		inputs:       in,
		textLen:      len(snap.Text),
		tokens:       snap.Tokens,
		lines:        snap.LineIndex,
		pages:        pages,
		totalAbs:     totalAbs,
	}
}

func buildDeclaredVarScopes(vars []DeclaredVarInfo, textLen int) map[string][]syntax.ByteSpan {
	if len(vars) == 0 {
		return nil
	}

	out := make(map[string][]syntax.ByteSpan, len(vars))
	for _, v := range vars {
		start := v.OrigSpan.Start
		end := textLen
		if v.BlockScoped {
			end = v.ScopeSpan.End
		}
		if end <= start {
			continue
		}
		lower := strings.ToLower(v.Name)
		out[lower] = append(out[lower], syntax.ByteSpan{Start: start, End: end})
	}

	return out
}

func isDeclaredVarInScope(scopes map[string][]syntax.ByteSpan, name string, offset int) bool {
	if len(scopes) == 0 {
		return false
	}

	spans, ok := scopes[strings.ToLower(name)]
	if !ok {
		return false
	}

	for _, sp := range spans {
		if offset >= sp.Start && offset < sp.End {
			return true
		}
	}

	return false
}

func appendMappedTokens(
	dst []ByteSemanticToken,
	snap *DocumentSnapshot,
	st *AnalyzedStatement,
	srcTokens []ByteSemanticToken,
	declScopes map[string][]syntax.ByteSpan,
) []ByteSemanticToken {
	for _, tok := range srcTokens {
		sStart := st.ShadowSpan.Start + tok.Start
		sEnd := st.ShadowSpan.Start + tok.End
		if overlapsExprPlaceholder(snap.Projected.Exprs, sStart, sEnd) {
			continue
		}

		os, oe, ok := shadowSpanToOrig(snap.Projected.OffsetMap, sStart, sEnd)
		if !ok || os < 0 || oe > len(snap.Text) || os >= oe {
			continue
		}

		mapped := tok
		mapped.Start = os
		mapped.End = oe

		if mapped.Type == TokenProperty && isDeclaredVarInScope(declScopes, snap.Text[os:oe], os) {
			mapped.Type = TokenVariable
		}

		dst = append(dst, mapped)
	}

	return dst
}

func overlapsExprPlaceholder(exprs []syntax.ExprPlaceholder, sStart, sEnd int) bool {
	for _, ex := range exprs {
		if sStart < ex.ShadowEnd && sEnd > ex.ShadowStart {
			return true
		}
	}

	return false
}

func appendLKGTokensForSpan(
	dst []ByteSemanticToken,
	text string,
	scanTokens []syntax.Token,
	lkgTokens []ByteSemanticToken,
	span syntax.ByteSpan,
) []ByteSemanticToken {
	for _, lkg := range lkgTokens {
		if lkg.Priority < priorityAST {
			continue
		}

		if lkg.Start < span.Start || lkg.End > span.End || lkg.End > len(text) || lkg.Start >= lkg.End {
			continue
		}

		tok, _, ok := syntax.TokenAt(scanTokens, lkg.Start)
		if !ok || tok.Mode != syntax.ModeSQL || int(tok.Start) != lkg.Start || int(tok.End) != lkg.End {
			continue
		}

		if tok.Kind != syntax.TokenIdent && tok.Kind != syntax.TokenBacktickIdent {
			continue
		}

		dst = append(dst, lkg)
	}

	return dst
}

func resolveOverlaps(candidates []ByteSemanticToken) []ByteSemanticToken {
	sorted := sortCandidates(candidates)

	var placed []ByteSemanticToken
	for i := 0; i < len(sorted); {
		prio := sorted[i].Priority
		j := i + 1
		for j < len(sorted) && sorted[j].Priority == prio {
			j++
		}

		level := mergeSamePrioritySorted(sorted[i:j])
		placed = overlayPriorityLevel(placed, level)
		i = j
	}

	return placed
}

// sortCandidates returns the candidates with a non-empty range at a
// non-negative offset, ordered as compareCandidates orders them, and
// candidates that compare equal in the order they were given.
func sortCandidates(candidates []ByteSemanticToken) []ByteSemanticToken {
	var first, next [math.MaxUint8 + 1]int

	for _, c := range candidates {
		if c.Start >= 0 && c.End > c.Start {
			next[c.Priority]++
		}
	}

	n := 0
	for p := math.MaxUint8; p >= 0; p-- {
		count := next[p]
		first[p], next[p] = n, n
		n += count
	}

	out := make([]ByteSemanticToken, n)
	for _, c := range candidates {
		if c.Start >= 0 && c.End > c.Start {
			out[next[c.Priority]] = c
			next[c.Priority]++
		}
	}

	for p := range first {
		group := out[first[p]:next[p]]
		if !slices.IsSortedFunc(group, compareCandidates) {
			slices.SortStableFunc(group, compareCandidates)
		}
	}

	return out
}

// compareCandidates orders candidates by descending priority, then by
// start and end.
func compareCandidates(a, b ByteSemanticToken) int {
	switch {
	case a.Priority != b.Priority:
		return cmp.Compare(b.Priority, a.Priority)
	case a.Start != b.Start:
		return cmp.Compare(a.Start, b.Start)
	default:
		return cmp.Compare(a.End, b.End)
	}
}

func mergeSamePrioritySorted(tokens []ByteSemanticToken) []ByteSemanticToken {
	out := make([]ByteSemanticToken, 0, len(tokens))
	for _, tok := range tokens {
		if len(out) == 0 {
			out = append(out, tok)
			continue
		}

		last := &out[len(out)-1]
		if tok.Start >= last.End {
			out = append(out, tok)
			continue
		}

		if tok.Start == last.Start && tok.End == last.End {
			last.Modifiers |= tok.Modifiers
			continue
		}

		if tok.End > last.End {
			tok.Start = last.End
			if tok.End > tok.Start {
				out = append(out, tok)
			}
		}
	}

	return out
}

func overlayPriorityLevel(placed, level []ByteSemanticToken) []ByteSemanticToken {
	if len(placed) == 0 {
		return level
	}

	if len(level) == 0 {
		return placed
	}

	out := make([]ByteSemanticToken, 0, len(placed)+len(level))
	pIdx := 0

	for _, tok := range level {
		out, pIdx = overlaySingleLevelToken(out, placed, pIdx, tok)
	}

	out = append(out, placed[pIdx:]...)

	return out
}

func overlaySingleLevelToken(
	out []ByteSemanticToken,
	placed []ByteSemanticToken,
	pIdx int,
	cur ByteSemanticToken,
) ([]ByteSemanticToken, int) {
	if len(out) > 0 && cur.Start < out[len(out)-1].End {
		cur.Start = out[len(out)-1].End
	}

	if cur.Start >= cur.End {
		return out, pIdx
	}

	for pIdx < len(placed) && placed[pIdx].End <= cur.Start {
		out = append(out, placed[pIdx])
		pIdx++
	}

	for pIdx < len(placed) && placed[pIdx].Start < cur.End {
		p := placed[pIdx]
		if cur.Start < p.Start {
			head := cur
			head.End = p.Start
			out = append(out, head)
		}

		out = append(out, p)
		pIdx++
		cur.Start = p.End
		if cur.Start >= cur.End {
			return out, pIdx
		}
	}

	if cur.Start < cur.End {
		out = append(out, cur)
	}

	return out, pIdx
}

// appendSplitTokenAcrossLines appends tok, split at line breaks, and
// returns the line it starts on, as the next token's hint.
func appendSplitTokenAcrossLines(out []AbsSemanticToken, li *syntax.LineIndex, tok ByteSemanticToken, hint int) ([]AbsSemanticToken, int) {
	startPos, startLine := li.PositionFrom(tok.Start, hint)
	endPos, _ := li.PositionFrom(tok.End, startLine)

	if startPos.Line == endPos.Line {
		if length := endPos.Character - startPos.Character; length > 0 {
			out = append(out, AbsSemanticToken{
				Line:      startPos.Line,
				StartChar: startPos.Character,
				Length:    length,
				Type:      tok.Type,
				Modifiers: tok.Modifiers,
			})
		}

		return out, startLine
	}

	for line := startPos.Line; line <= endPos.Line; line++ {
		if seg, ok := multilineLineSegment(li, tok, line, startPos.Line, endPos.Line); ok {
			out = append(out, seg)
		}
	}

	return out, startLine
}

func multilineLineSegment(
	li *syntax.LineIndex,
	tok ByteSemanticToken,
	line, startLine, endLine int,
) (AbsSemanticToken, bool) {
	segStart := li.LineStart(line)
	if line == startLine {
		segStart = tok.Start
	}

	segEnd := li.LineEnd(line)
	if line == endLine {
		segEnd = tok.End
	}

	if segEnd <= segStart {
		return AbsSemanticToken{}, false
	}

	sp := li.PositionAt(segStart)
	ep := li.PositionAt(segEnd)
	length := ep.Character - sp.Character
	if length <= 0 {
		return AbsSemanticToken{}, false
	}

	return AbsSemanticToken{
		Line:      line,
		StartChar: sp.Character,
		Length:    length,
		Type:      tok.Type,
		Modifiers: tok.Modifiers,
	}, true
}

func safeUint32(v int) uint32 {
	if v <= 0 {
		return 0
	}

	if uint64(v) > math.MaxUint32 {
		return math.MaxUint32
	}

	return uint32(v)
}

func encodeRelative(abs []AbsSemanticToken) []uint32 {
	return encodeRelativeFrom(make([]uint32, 0, len(abs)*5), abs, AbsSemanticToken{})
}

// encodeRelativeFrom appends abs to data, encoded relative to prev, the
// last token data encodes.
func encodeRelativeFrom(data []uint32, abs []AbsSemanticToken, prev AbsSemanticToken) []uint32 {
	for _, tok := range abs {
		if tok.Length <= 0 || tok.Line < prev.Line {
			continue
		}

		deltaLine := tok.Line - prev.Line
		deltaChar := tok.StartChar
		if deltaLine == 0 {
			if tok.StartChar < prev.StartChar {
				continue
			}

			deltaChar = tok.StartChar - prev.StartChar
		}

		data = append(data,
			safeUint32(deltaLine),
			safeUint32(deltaChar),
			safeUint32(tok.Length),
			uint32(tok.Type),
			uint32(tok.Modifiers),
		)

		prev = tok
	}

	return data
}

// DiffSemanticTokens computes minimal LSP semanticTokens/full/delta edits
// transforming prev into next. When prev and next are equal, it returns a
// non-nil empty slice.
func DiffSemanticTokens(prev, next []uint32) []SemanticTokensEdit {
	if slices.Equal(prev, next) {
		return []SemanticTokensEdit{}
	}

	minLen := min(len(prev), len(next))
	prefix := 0
	for prefix < minLen && prev[prefix] == next[prefix] {
		prefix++
	}

	maxSuffix := min(len(prev)-prefix, len(next)-prefix)
	suffix := 0
	for suffix < maxSuffix && prev[len(prev)-1-suffix] == next[len(next)-1-suffix] {
		suffix++
	}

	delCount := safeUint32(len(prev) - prefix - suffix)
	ins := slices.Clone(next[prefix : len(next)-suffix])

	return []SemanticTokensEdit{
		{
			Start:       safeUint32(prefix),
			DeleteCount: delCount,
			Data:        ins,
		},
	}
}

func (e *Engine) nextResultID() string {
	return strconv.FormatUint(e.resultSeq.Add(1), 10)
}

// A late request still has its snapshot-local history, but must not
// repopulate an evicted entry or displace a newer version's delta.
func (s *Snapshot) recordDelta(resultID string, paged pagedSemTokens, previousID string) (pagedSemTokens, bool) {
	entry := s.entry
	entry.mu.Lock()
	prev, ok := findDeltaSnapshotLocked(entry, previousID)
	if entry.closed || entry.snapshot != s.snap {
		entry.mu.Unlock()
		return prev, ok
	}

	entry.deltaHistory = append(entry.deltaHistory, tokenDeltaEntry{
		resultID: resultID,
		paged:    paged,
	})

	if len(entry.deltaHistory) > maxDeltaHistory {
		// Copy down in place so evicted history entries do not stay pinned in
		// the discarded prefix of the backing array.
		drop := len(entry.deltaHistory) - maxDeltaHistory
		copy(entry.deltaHistory, entry.deltaHistory[drop:])
		clear(entry.deltaHistory[maxDeltaHistory:])
		entry.deltaHistory = entry.deltaHistory[:maxDeltaHistory]
	}
	entry.refreshSemanticBytesLocked()
	s.engine.refreshEntryRetainedBytesLocked(entry)
	entry.mu.Unlock()
	s.engine.enforceRetainedCacheBudget(entry.uri)
	return prev, ok
}

func findDeltaSnapshotLocked(entry *docEntry, resultID string) (pagedSemTokens, bool) {
	if resultID == "" {
		return pagedSemTokens{}, false
	}

	for _, item := range slices.Backward(entry.deltaHistory) {
		if item.resultID == resultID {
			return item.paged, true
		}
	}

	return pagedSemTokens{}, false
}

// SemanticTokensFull returns full relative-encoded semantic tokens for uri.
func (e *Engine) SemanticTokensFull(ctx context.Context, uri string) (*SemanticTokensResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	snap, err := e.Snapshot(uri)
	if err != nil {
		return nil, err
	}

	return snap.SemanticTokensFull(ctx)
}

func (s *Snapshot) recordLocalDelta(resultID string, paged pagedSemTokens) {
	s.deltaMu.Lock()
	defer s.deltaMu.Unlock()

	s.localDeltas = append(s.localDeltas, tokenDeltaEntry{
		resultID: resultID,
		paged:    paged,
	})
	if len(s.localDeltas) > maxDeltaHistory {
		drop := len(s.localDeltas) - maxDeltaHistory
		copy(s.localDeltas, s.localDeltas[drop:])
		clear(s.localDeltas[maxDeltaHistory:])
		s.localDeltas = s.localDeltas[:maxDeltaHistory]
	}
}

func (s *Snapshot) findLocalDelta(resultID string) (pagedSemTokens, bool) {
	if resultID == "" {
		return pagedSemTokens{}, false
	}

	s.deltaMu.Lock()
	defer s.deltaMu.Unlock()

	for _, item := range slices.Backward(s.localDeltas) {
		if item.resultID == resultID {
			return item.paged, true
		}
	}

	return pagedSemTokens{}, false
}

// SemanticTokensFull returns full relative-encoded semantic tokens for this snapshot.
func (s *Snapshot) SemanticTokensFull(ctx context.Context) (*SemanticTokensResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if !s.valid() {
		return nil, ErrDocumentNotOpen
	}

	resultID := s.engine.nextResultID()
	paged := s.snap.ensureSemanticTokens().paged()
	data := paged.encodeFull()
	if data == nil {
		data = []uint32{}
	}

	s.recordLocalDelta(resultID, paged)

	s.recordDelta(resultID, paged, "")

	return &SemanticTokensResult{
		ResultID: resultID,
		Data:     data,
	}, nil
}

// SemanticTokensFullDelta computes semantic token edits relative to previousResultID,
// or falls back to a full Data payload when previousResultID is unknown or stale.
func (e *Engine) SemanticTokensFullDelta(
	ctx context.Context,
	uri string,
	previousResultID string,
) (*SemanticTokensDeltaResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	snap, err := e.Snapshot(uri)
	if err != nil {
		return nil, err
	}

	return snap.SemanticTokensFullDelta(ctx, previousResultID)
}

// SemanticTokensFullDelta computes semantic token edits for this snapshot relative
// to previousResultID, or falls back to a full Data payload when previousResultID
// is unknown or stale.
func (s *Snapshot) SemanticTokensFullDelta(
	ctx context.Context,
	previousResultID string,
) (*SemanticTokensDeltaResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if !s.valid() {
		return nil, ErrDocumentNotOpen
	}

	resultID := s.engine.nextResultID()
	nextPaged := s.snap.ensureSemanticTokens().paged()

	prevPaged, ok := s.recordDelta(resultID, nextPaged, previousResultID)

	if !ok {
		prevPaged, ok = s.findLocalDelta(previousResultID)
	}
	s.recordLocalDelta(resultID, nextPaged)

	if !ok {
		nextData := nextPaged.encodeFull()
		if nextData == nil {
			nextData = []uint32{}
		}

		return &SemanticTokensDeltaResult{
			ResultID: resultID,
			Edits:    []SemanticTokensEdit{},
			Data:     nextData,
			IsDelta:  false,
		}, nil
	}

	return &SemanticTokensDeltaResult{
		ResultID: resultID,
		Edits:    diffPagedSemanticTokens(prevPaged, nextPaged),
		IsDelta:  true,
	}, nil
}

// SemanticTokensRange returns semantic tokens intersecting rng, encoded from (0, 0).
func (e *Engine) SemanticTokensRange(
	ctx context.Context,
	uri string,
	rng syntax.Range,
) (*SemanticTokensResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	snap, err := e.Snapshot(uri)
	if err != nil {
		return nil, err
	}

	return snap.SemanticTokensRange(ctx, rng)
}

// SemanticTokensRange returns semantic tokens in this snapshot intersecting rng,
// encoded from (0, 0).
func (s *Snapshot) SemanticTokensRange(
	ctx context.Context,
	rng syntax.Range,
) (*SemanticTokensResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if !s.valid() {
		return nil, ErrDocumentNotOpen
	}

	data := s.snap.ensureSemanticTokens().rangeTokens(rng)

	return &SemanticTokensResult{
		ResultID: s.engine.nextResultID(),
		Data:     data,
	}, nil
}

func absTokenIntersectsRange(tok AbsSemanticToken, rng syntax.Range) bool {
	if posLessOrEqual(rng.End, rng.Start) {
		return false
	}

	tStart := syntax.Position{Line: tok.Line, Character: tok.StartChar}
	tEnd := syntax.Position{Line: tok.Line, Character: tok.StartChar + tok.Length}

	return posLess(tStart, rng.End) && posLess(rng.Start, tEnd)
}

func posLess(a, b syntax.Position) bool {
	if a.Line != b.Line {
		return a.Line < b.Line
	}

	return a.Character < b.Character
}

func posLessOrEqual(a, b syntax.Position) bool {
	if a.Line != b.Line {
		return a.Line < b.Line
	}

	return a.Character <= b.Character
}
