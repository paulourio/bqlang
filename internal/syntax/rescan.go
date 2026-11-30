package syntax

import "sort"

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
// where a scan can begin once the tokens before it are kept. RescanEdit
// keeps the old tokens before such a token at least rescanLookahead bytes
// before the edit and scans from there. It stops at the first token
// boundary in the unchanged suffix where it is back in SQL mode, an old
// SQL-mode token starts at the same place of the old text, and the last
// two tokens equal the old text's last two there: from there on, the old
// tokens, shifted by delta, are the scan's. It reports false when no restart point
// precedes the edit, and the caller scans src in full.
//
// The trigger mask is not computed; ComputeTriggerMask gives it. old is
// not modified.
func RescanEdit(src string, old []Token, prefix, suffix, delta int) ([]Token, bool) {
	tokens, _, ok := rescanEdit(src, old, prefix, suffix, delta)

	return tokens, ok
}

// rescanEdit is RescanEdit, also returning how many tokens it scanned.
func rescanEdit(src string, old []Token, prefix, suffix, delta int) ([]Token, int, bool) {
	oldLen := len(src) - delta
	if len(old) == 0 || oldLen <= 0 || prefix < 0 || suffix < 0 || old[len(old)-1].End != oldLen {
		return nil, 0, false
	}

	// The unchanged prefix and suffix cannot overlap in either text.
	prefix = min(prefix, len(src), oldLen)
	suffix = min(suffix, len(src)-prefix, oldLen-prefix)

	k := rescanStart(old, prefix)
	if k <= 0 {
		return nil, 0, false
	}

	sc := scanner{src: src, pos: old[k].Start, mode: ModeSQL, tokens: make([]Token, k, len(old)+64)}
	copy(sc.tokens, old[:k])

	syncFrom := len(src) - suffix
	j := k

	for sc.pos < len(src) {
		if sc.mode == ModeSQL && sc.pos >= syncFrom {
			for j < len(old) && old[j].Start < sc.pos-delta {
				j++
			}

			if j < len(old) && old[j].Start == sc.pos-delta && old[j].Mode == ModeSQL && sameContext(sc.tokens, old[:j], delta, syncFrom) {
				for _, t := range old[j:] {
					t.Start += delta
					t.End += delta
					sc.tokens = append(sc.tokens, t)
				}

				return sc.tokens, len(sc.tokens) - k - (len(old) - j), true
			}
		}

		sc.step()
	}

	return sc.tokens, len(sc.tokens) - k, true
}

// rescanStart returns the index of the last SQL-mode token of old that
// starts rescanLookahead or more bytes before prefix, or 0 when only the
// first token does.
func rescanStart(old []Token, prefix int) int {
	k := sort.Search(len(old), func(i int) bool { return old[i].Start > prefix-rescanLookahead }) - 1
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
	if n < 2 || m < 2 || scanned[n-2].Start < syncFrom {
		return false
	}

	for i := 1; i <= 2; i++ {
		t := old[m-i]
		t.Start += delta
		t.End += delta

		if scanned[n-i] != t {
			return false
		}
	}

	return true
}
