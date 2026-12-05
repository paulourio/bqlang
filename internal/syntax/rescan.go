package syntax

import (
	"slices"
	"sort"
)

// rescanLookahead is how far past a token's end the scanner may read
// before it ends the token; the scanner reads at most two bytes ahead of
// its position, so 8 leaves room.
const rescanLookahead = 8

// RescanEdit returns the tokens of src, an edit of the text whose tokens
// are old, as Scan(src) does, without scanning all of src. The first
// prefix bytes and the last suffix bytes of src equal those of the old
// text, and delta is len(src) minus the old text's length.
//
// Scanning in SQL mode depends on the position and on the last two tokens,
// which tell digits after a path's dot from a number (followsPathDot,
// dotFollowsPathAnchor), so the start of any SQL-mode token is a place
// where a scan can begin once the two tokens before it are seeded. RescanEdit
// keeps the old tokens before such a token at least rescanLookahead bytes
// before the edit (or starts at byte 0 when the edit is near the start and
// an unchanged suffix exists) and scans into a small local buffer until the
// first token boundary in the unchanged suffix where it is back in SQL mode,
// an old SQL-mode token starts at the same place of the old text, and the
// last two tokens equal the old text's last two there: from there on, the
// old tokens, shifted by delta, are the scan's. It reports false only when
// neither a prefix restart point nor an unchanged suffix exists, and the
// caller scans src in full.
//
// The trigger mask is not computed; ComputeTriggerMask gives it. old is
// not modified.
func RescanEdit(src string, old []Token, prefix, suffix, delta int) ([]Token, bool) {
	tokens, _, ok := RescanEditBounds(src, old, prefix, suffix, delta)
	return tokens, ok
}

// TokenReuse counts the prefix and suffix tokens copied from a previous scan.
// Suffix offsets in the new scan are shifted by the edit's byte delta.
type TokenReuse struct {
	Prefix, Suffix int
}

// RescanEditBounds also returns the number of proven unchanged tokens at each end.
func RescanEditBounds(src string, old []Token, prefix, suffix, delta int) ([]Token, TokenReuse, bool) {
	if len(src) > MaxSourceBytes || len(old) == 0 || prefix < 0 || suffix < 0 {
		return nil, TokenReuse{}, false
	}
	oldLen := int(old[len(old)-1].End)
	if oldLen <= 0 || len(src)-oldLen != delta {
		return nil, TokenReuse{}, false
	}

	// The unchanged prefix and suffix cannot overlap in either text.
	prefix = min(prefix, len(src), oldLen)
	suffix = min(suffix, len(src)-prefix, oldLen-prefix)

	k := rescanStart(old, prefix)
	if k == 0 && suffix == 0 {
		return nil, TokenReuse{}, false
	}

	startPos := 0
	if k > 0 {
		startPos = int(old[k].Start)
	}

	// Seed only the 2 preceding tokens that scanner lookback inspects so we
	// scan into a small local slice and allocate the exact-sized output once.
	seedLen := min(k, 2)
	mid := make([]Token, seedLen, seedLen+32)
	copy(mid, old[k-seedLen:k])

	sc := scanner{src: src, pos: startPos, mode: ModeSQL, tokens: mid}

	syncFrom := len(src) - suffix
	j := k

	for sc.pos < len(src) {
		if sc.mode == ModeSQL && sc.pos >= syncFrom {
			for j < len(old) && int(old[j].Start) < sc.pos-delta {
				j++
			}

			if canSyncAt(sc.tokens, old, j, sc.pos, delta, syncFrom) {
				midTokens := sc.tokens[seedLen:]

				return spliceRescanTokens(old, midTokens, k, j, int32(delta)), TokenReuse{Prefix: k, Suffix: len(old) - j}, true //nolint:gosec // difference of two validated source sizes
			}
		}

		sc.step()
	}

	midTokens := sc.tokens[seedLen:]
	out := make([]Token, k+len(midTokens))
	copy(out[:k], old[:k])
	copy(out[k:], midTokens)

	return out, TokenReuse{Prefix: k}, true
}

func canSyncAt(scanned, old []Token, j, pos, delta, syncFrom int) bool {
	return j < len(old) && int(old[j].Start) == pos-delta && old[j].Mode == ModeSQL && sameContext(scanned, old[:j], delta, syncFrom)
}

func spliceRescanTokens(old, midTokens []Token, k, j int, delta int32) []Token {
	if delta == 0 && len(midTokens) == j-k && slices.Equal(midTokens, old[k:j]) {
		return old
	}

	out := make([]Token, k+len(midTokens)+(len(old)-j))
	copy(out[:k], old[:k])
	copy(out[k:], midTokens)

	dst := out[k+len(midTokens):]
	for idx, t := range old[j:] {
		t.Start += delta
		t.End += delta
		dst[idx] = t
	}

	return out
}

// rescanStart returns the index of the last SQL-mode token of old that
// starts rescanLookahead or more bytes before prefix, or 0 when only the
// first token does.
func rescanStart(old []Token, prefix int) int {
	k := sort.Search(len(old), func(i int) bool { return int(old[i].Start) > prefix-rescanLookahead }) - 1
	for k > 0 && old[k].Mode != ModeSQL {
		k--
	}

	return max(k, 0)
}

// sameContext reports whether the last two tokens of scanned equal the last
// two of old shifted by delta: the context the scanner reads at the next
// token, its kinds and its text. Both must start at or after syncFrom, in
// the unchanged suffix, so that equal spans hold equal text: a "$" and a
// "." are punctuation tokens of the same span, but only a dot makes the
// digits after it a path name.
func sameContext(scanned, old []Token, delta, syncFrom int) bool {
	n, m := len(scanned), len(old)
	if n < 2 || m < 2 || int(scanned[n-2].Start) < syncFrom {
		return false
	}

	for i := 1; i <= 2; i++ {
		if !old[m-i].MatchesShifted(scanned[n-i], delta) {
			return false
		}
	}

	return true
}
