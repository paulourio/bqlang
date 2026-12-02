package analysis

import (
	"cmp"
	"context"
	"math"
	"slices"
	"strconv"
	"strings"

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

// buildSemanticTokens sets the snapshot's semantic tokens and returns the
// cache the next build splices from. prev is the cache of the previous
// build, or nil, and head and tail are how many leading and trailing bytes
// of the text prev was built from the snapshot's text still shares.
func buildSemanticTokens(
	snap *DocumentSnapshot,
	lkgTokens []ByteSemanticToken,
	prev *semanticTokenCache,
	head, tail int,
) *semanticTokenCache {
	in := collectSemanticInputs(snap, lkgTokens, prev)

	c, ok := prev.splice(snap, in, head, tail)
	if !ok {
		c = fullSemanticTokens(snap, in)
	}

	snap.AllByteTokens = c.merged
	snap.AbsTokens = c.abs
	snap.TokensEncoded = c.encoded

	return c
}

// fullSemanticTokens classifies every scanner token and resolves the
// candidates of the whole document.
func fullSemanticTokens(snap *DocumentSnapshot, in semanticInputs) *semanticTokenCache {
	candidates := classifyScannerTokens(snap.Text, snap.Tokens, in.macros)
	candidates = append(candidates, in.stmt.flat...)
	candidates = append(candidates, in.branch.flat...)

	merged := resolveOverlaps(candidates)
	abs, absIdx := splitByteTokensAcrossLines(snap.LineIndex, merged)

	return &semanticTokenCache{
		inputs:  in,
		textLen: len(snap.Text),
		tokens:  snap.Tokens,
		lines:   snap.LineIndex,
		merged:  merged,
		abs:     abs,
		absIdx:  absIdx,
		encoded: encodeRelative(abs),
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
		if !ok || tok.Mode != syntax.ModeSQL || tok.Start != lkg.Start || tok.End != lkg.End {
			continue
		}

		if tok.Kind != syntax.TokenIdent && tok.Kind != syntax.TokenBacktickIdent {
			continue
		}

		dst = append(dst, lkg)
	}

	return dst
}

func shiftByteTokens(tokens []ByteSemanticToken, editStart, editEnd, insLen int) []ByteSemanticToken {
	if len(tokens) == 0 {
		return nil
	}

	delta := insLen - (editEnd - editStart)
	out := make([]ByteSemanticToken, 0, len(tokens))

	for _, tok := range tokens {
		switch {
		case tok.End <= editStart:
			out = append(out, tok)
		case tok.Start >= editEnd:
			shifted := tok
			shifted.Start += delta
			shifted.End += delta
			if shifted.Start >= 0 && shifted.End > shifted.Start {
				out = append(out, shifted)
			}
		default:
			// Overlaps edited range; drop token.
		}
	}

	return out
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
// candidates that compare equal in the order they were given. Equal ranges
// of one priority merge into the first one's type, so keeping that order
// makes the result a function of each candidate's own place in the input:
// an unstable sort let the same statement take different types at
// different places in a large document, and a build that reuses part of
// the last result needs the result of a part to be the part's own.
//
// The input is mostly sorted runs (the scanner's tokens, and statements'
// candidates, each sorted when collected), so the candidates are grouped
// by priority in input order and a group is sorted only when it is out of
// order.
func sortCandidates(candidates []ByteSemanticToken) []ByteSemanticToken {
	// first[p] and next[p] bound priority p's group in out, which holds
	// the groups by descending priority.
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

// splitByteTokensAcrossLines splits tokens at line breaks. absIdx[i] is
// the index in abs of token i's first piece, and absIdx[len(tokens)] is
// len(abs).
func splitByteTokensAcrossLines(li *syntax.LineIndex, tokens []ByteSemanticToken) (abs []AbsSemanticToken, absIdx []int) {
	if li == nil || len(tokens) == 0 {
		return nil, nil
	}

	abs = make([]AbsSemanticToken, 0, len(tokens))
	absIdx = make([]int, 0, len(tokens)+1)
	abs, absIdx = appendSplitTokens(abs, absIdx, li, tokens, 0)

	return abs, append(absIdx, len(abs))
}

// appendSplitTokens appends tokens, split at line breaks, to abs, and the
// index in abs of each token's first piece to absIdx. The tokens are in
// document order, so each lookup steps forward from the previous token's
// line, starting at line hint, instead of searching all lines.
func appendSplitTokens(
	abs []AbsSemanticToken,
	absIdx []int,
	li *syntax.LineIndex,
	tokens []ByteSemanticToken,
	hint int,
) ([]AbsSemanticToken, []int) {
	for _, tok := range tokens {
		absIdx = append(absIdx, len(abs))
		abs, hint = appendSplitTokenAcrossLines(abs, li, tok, hint)
	}

	return abs, absIdx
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

func recordDeltaSnapshotLocked(entry *docEntry, resultID string, data []uint32) {
	cp := slices.Clone(data)
	if cp == nil {
		cp = []uint32{}
	}

	entry.deltaHistory = append(entry.deltaHistory, tokenDeltaEntry{
		resultID: resultID,
		data:     cp,
	})

	if len(entry.deltaHistory) > maxDeltaHistory {
		entry.deltaHistory = entry.deltaHistory[len(entry.deltaHistory)-maxDeltaHistory:]
	}
}

func findDeltaSnapshotLocked(entry *docEntry, resultID string) ([]uint32, bool) {
	if resultID == "" {
		return nil, false
	}

	for _, item := range slices.Backward(entry.deltaHistory) {
		if item.resultID == resultID {
			return item.data, true
		}
	}

	return nil, false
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

// SemanticTokensFull returns full relative-encoded semantic tokens for this snapshot.
func (s *Snapshot) SemanticTokensFull(ctx context.Context) (*SemanticTokensResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if !s.valid() {
		return nil, ErrDocumentNotOpen
	}

	resultID := s.engine.nextResultID()
	data := slices.Clone(s.snap.TokensEncoded)
	if data == nil {
		data = []uint32{}
	}

	s.entry.mu.Lock()
	recordDeltaSnapshotLocked(s.entry, resultID, data)
	s.entry.mu.Unlock()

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
	nextData := slices.Clone(s.snap.TokensEncoded)
	if nextData == nil {
		nextData = []uint32{}
	}

	s.entry.mu.Lock()
	prevData, ok := findDeltaSnapshotLocked(s.entry, previousResultID)
	recordDeltaSnapshotLocked(s.entry, resultID, nextData)
	s.entry.mu.Unlock()

	if !ok {
		return &SemanticTokensDeltaResult{
			ResultID: resultID,
			Edits:    []SemanticTokensEdit{},
			Data:     nextData,
			IsDelta:  false,
		}, nil
	}

	return &SemanticTokensDeltaResult{
		ResultID: resultID,
		Edits:    DiffSemanticTokens(prevData, nextData),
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

	filtered := make([]AbsSemanticToken, 0, len(s.snap.AbsTokens))
	for _, tok := range s.snap.AbsTokens {
		if absTokenIntersectsRange(tok, rng) {
			filtered = append(filtered, tok)
		}
	}

	data := encodeRelative(filtered)
	if data == nil {
		data = []uint32{}
	}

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
