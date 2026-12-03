package catalog

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// suggestTarget is the lower-case name SuggestTableName matches parts by.
func suggestTarget(parts []string) string {
	return strings.ToLower(strings.Join(parts, "."))
}

// SuggestTargets returns, sorted and without repeats, the targets of the
// table suggestions asked for since mark: for each table one statement's
// analysis missed, the lower-case name SuggestTableName matched. Pass them
// to SuggestionMayChange to tell whether a catalog change can alter a
// "did you mean" hint of that analysis.
func (c *Catalog) SuggestTargets(mark AnalysisMark) []string {
	if c == nil || c.state == nil {
		return nil
	}

	c.state.mu.Lock()
	var out []string
	if mark.suggested < len(c.state.suggested) {
		out = slices.Clone(c.state.suggested[mark.suggested:])
	}
	c.state.mu.Unlock()

	slices.Sort(out)

	return slices.Compact(out)
}

// SuggestionMayChange reports whether adding, changing or removing the
// cached table ref can change SuggestTableName's answer for any of targets,
// as SuggestTargets returns them. Only a table within maxSuggestDist edits
// of a target can become, stop being, or tie with its suggestion. A
// wildcard ref may stand for any table it matches, so it always may.
func SuggestionMayChange(targets []string, ref TableRef) bool {
	if len(targets) == 0 {
		return false
	}

	if strings.HasSuffix(ref.Table, "*") {
		return true
	}

	var m suggestMatcher

	for _, target := range targets {
		m.setTarget(target)
		if m.refDistance(ref, maxSuggestDist) <= maxSuggestDist {
			return true
		}
	}

	return false
}

type suggestRuneBuf struct {
	targetRunes []rune
	candRunes   []rune
}

// suggestMatcher measures edit distances from one lower-case target to the
// names of cached tables. It holds 2 KiB of match masks, so a caller that
// builds one per call, as SuggestionMayChange does for every cached
// statement on each catalog update, declares it as a variable rather than
// allocating it.
type suggestMatcher struct {
	target      string
	targetASCII bool
	runeBuf     *suggestRuneBuf
	// peq[c] has bit i set when target[i] is c, for an ASCII target of up to
	// 64 bytes (see myersDistance).
	peq        [256]uint64
	prev, curr []int
}

// suggestBufLen is the candidate length the stack buffers of refDistance
// and fullNameLess hold; a longer name moves to the heap. Buffers kept in
// the matcher instead escaped with it, one allocation per call.
const suggestBufLen = 128

func newSuggestMatcher(target string) *suggestMatcher {
	m := &suggestMatcher{}
	m.setTarget(target)

	return m
}

// setTarget makes target the name distances are measured from.
func (m *suggestMatcher) setTarget(target string) {
	if m.targetASCII {
		for i := range min(len(m.target), 64) {
			m.peq[m.target[i]] = 0
		}
	}

	m.target, m.targetASCII = target, isASCII(target)
	if m.targetASCII {
		if m.runeBuf != nil {
			m.runeBuf.targetRunes = m.runeBuf.targetRunes[:0]
		}
		if len(target) <= 64 {
			for i := range len(target) {
				m.peq[target[i]] |= 1 << i
			}
		}

		return
	}

	rb := m.ensureRuneBuf()
	rb.targetRunes = rb.targetRunes[:0]
	for _, r := range target {
		rb.targetRunes = append(rb.targetRunes, r)
	}
}

func (m *suggestMatcher) ensureRuneBuf() *suggestRuneBuf {
	if m.runeBuf == nil {
		m.runeBuf = &suggestRuneBuf{}
	}

	return m.runeBuf
}

// asciiRefCache lazily checks ASCII-ness of TableRef segments at most once per
// refDistance call, avoiding repeated scans when multiple forms exceed len+bound.
type asciiRefCache struct {
	ref   TableRef
	state [3]uint8 // 0=unknown, 1=non-ASCII, 2=ASCII
}

func (c *asciiRefCache) isSegASCII(idx int, s string) bool {
	if c.state[idx] == 0 {
		if isASCII(s) {
			c.state[idx] = 2
		} else {
			c.state[idx] = 1
		}
	}

	return c.state[idx] == 2
}

func (c *asciiRefCache) tableASCII() bool { return c.isSegASCII(0, c.ref.Table) }

func (c *asciiRefCache) dsTblASCII() bool {
	return c.isSegASCII(0, c.ref.Table) && c.isSegASCII(1, c.ref.Dataset)
}

func (c *asciiRefCache) fullASCII() bool {
	return c.isSegASCII(0, c.ref.Table) && c.isSegASCII(1, c.ref.Dataset) && c.isSegASCII(2, c.ref.Project)
}

func (m *suggestMatcher) canImproveASCII(candBytes, bound int) (maybe, needASCIICheck bool) {
	tLen := len(m.target)
	if candBytes < tLen-bound {
		return false, false
	}

	if candBytes <= tLen+bound {
		return true, false
	}

	if candBytes > 4*(tLen+bound) {
		return false, false
	}

	return true, true
}

func (m *suggestMatcher) canImproveNonASCII(candBytes, bound int) bool {
	tRunes := len(m.runeBuf.targetRunes)

	return candBytes >= tRunes-bound && candBytes <= 4*(tRunes+bound)
}

// refDistance returns the smallest distance from the target to the table
// name, dataset.table and full name of ref, or a value above bound when
// none is within bound.
func (m *suggestMatcher) refDistance(ref TableRef, bound int) int {
	if bound < 0 {
		return bound + 1
	}

	if !m.targetASCII {
		return m.refDistanceNonASCII(ref, bound)
	}

	return m.refDistanceASCII(ref, bound)
}

func (m *suggestMatcher) refDistanceNonASCII(ref TableRef, bound int) int {
	var buf [suggestBufLen]byte
	best := bound + 1

	if m.canImproveNonASCII(len(ref.Table), bound) {
		best = m.runeDistance(appendLower(buf[:0], ref.Table), bound)
	}

	curBound := min(bound, best-1)
	if curBound >= 0 && m.canImproveNonASCII(fullNameLen(ref), curBound) {
		best = min(best, m.runeDistance(appendFullName(buf[:0], ref, true), curBound))
	}

	if ref.Dataset != "" {
		curBound = min(bound, best-1)
		if curBound >= 0 && m.canImproveNonASCII(len(ref.Dataset)+1+len(ref.Table), curBound) {
			best = min(best, m.runeDistance(appendSep2(buf[:0], ref.Dataset, ref.Table, true), curBound))
		}
	}

	return best
}

func (m *suggestMatcher) refDistanceASCII(ref TableRef, bound int) int {
	var buf [suggestBufLen]byte
	ac := asciiRefCache{ref: ref}
	best := bound + 1

	if maybe, check := m.canImproveASCII(len(ref.Table), bound); maybe && (!check || !ac.tableASCII()) {
		best = m.distance(appendLower(buf[:0], ref.Table), bound)
	}

	curBound := min(bound, best-1)
	if curBound >= 0 {
		if maybe, check := m.canImproveASCII(fullNameLen(ref), curBound); maybe && (!check || !ac.fullASCII()) {
			best = min(best, m.distance(appendFullName(buf[:0], ref, true), curBound))
		}
	}

	if ref.Dataset != "" {
		curBound = min(bound, best-1)
		if curBound >= 0 {
			dsTblLen := len(ref.Dataset) + 1 + len(ref.Table)
			if maybe, check := m.canImproveASCII(dsTblLen, curBound); maybe && (!check || !ac.dsTblASCII()) {
				best = min(best, m.distance(appendSep2(buf[:0], ref.Dataset, ref.Table, true), curBound))
			}
		}
	}

	return best
}

// distance returns the edit distance between the target and cand, or a
// value above bound when it exceeds bound. Names that are not ASCII are
// compared by runes, as levenshtein does.
func (m *suggestMatcher) distance(cand []byte, bound int) int {
	if bound < 0 {
		return bound + 1
	}

	if !m.targetASCII {
		return m.runeDistance(cand, bound)
	}

	tLen := len(m.target)
	cLen := len(cand)
	if cLen < tLen-bound {
		return bound + 1
	}

	if cLen > tLen+bound {
		if cLen > 4*(tLen+bound) || isASCIIBytes(cand) {
			return bound + 1
		}

		return m.runeDistance(cand, bound)
	}

	switch {
	case tLen == 0:
		if isASCIIBytes(cand) {
			return cLen
		}

		return m.runeDistance(cand, bound)
	case tLen <= 64:
		return m.myersDistance(cand, bound)
	default:
		if !isASCIIBytes(cand) {
			return m.runeDistance(cand, bound)
		}

		return m.tableDistance(cand, bound)
	}
}

// myersDistance is distance for an ASCII target of 1 to 64 bytes, computed
// with Myers' bit-vector algorithm in the form Hyyrö gives for edit
// distance ("A bit-vector algorithm for computing Levenshtein and Damerau
// edit distances", 2003). For the current column of the edit-distance
// table, bit i of pv is set when row i+1 is one more than row i, and bit i
// of mv when it is one less, so a few word operations per byte of cand
// replace a column of cells. score is the value of the last row: the
// distance from the whole target to the bytes of cand read so far.
//
// Checking c >= 0x80 inline avoids a separate upfront ASCII scan: if a
// non-ASCII byte is encountered it falls back to runeDistance, while an early
// exit remains sound even if later bytes are multi-byte UTF-8 because the
// remaining rune count cannot exceed the remaining byte count.
func (m *suggestMatcher) myersDistance(cand []byte, bound int) int {
	last := uint64(1) << (len(m.target) - 1)
	pv, mv := ^uint64(0), uint64(0)
	score := len(m.target)

	for j, c := range cand {
		if c >= utf8.RuneSelf {
			return m.runeDistance(cand, bound)
		}

		eq := m.peq[c]
		xv := eq | mv
		xh := (((eq & pv) + pv) ^ pv) | eq
		ph := mv | ^(xh | pv)
		mh := pv & xh

		switch {
		case ph&last != 0:
			score++
		case mh&last != 0:
			score--
		}

		// Row 0 of the table counts the bytes of cand, so it grows by one.
		ph = ph<<1 | 1
		mh <<= 1
		pv = mh | ^(xv | ph)
		mv = ph & xv

		// Each remaining rune (at most one per remaining byte) can lower score by at most one.
		if score-(len(cand)-1-j) > bound {
			return bound + 1
		}
	}

	return score
}

// tableDistance is distance for a target longer than 64 bytes: the
// edit-distance table one row at a time, stopping once a whole row exceeds
// bound.
func (m *suggestMatcher) tableDistance(cand []byte, bound int) int {
	a, b := m.target, cand
	m.prev = growInts(m.prev, len(b)+1)
	m.curr = growInts(m.curr, len(b)+1)
	prev, curr := m.prev, m.curr

	for j := range prev {
		prev[j] = j
	}

	for i := range len(a) {
		curr[0] = i + 1
		rowMin := curr[0]

		for j := range b {
			cost := 1
			if a[i] == b[j] {
				cost = 0
			}

			curr[j+1] = min(prev[j+1]+1, curr[j]+1, prev[j]+cost)
			rowMin = min(rowMin, curr[j+1])
		}

		if rowMin > bound {
			return bound + 1
		}

		prev, curr = curr, prev
	}

	return prev[len(b)]
}

// runeDistance computes rune-level Levenshtein distance for non-ASCII names
// using reusable buffers, length-bound pruning, and per-row early exit so
// non-ASCII lookups do not churn heap allocations while holding s.mu.RLock.
func (m *suggestMatcher) runeDistance(cand []byte, bound int) int {
	rb := m.ensureRuneBuf()
	a := m.ensureTargetRunes(rb)
	b := appendLowerRunes(rb.candRunes[:0], cand)
	rb.candRunes = b

	if abs(len(a)-len(b)) > bound {
		return bound + 1
	}

	if len(a) == 0 {
		return len(b)
	}

	if len(b) == 0 {
		return len(a)
	}

	m.prev = growInts(m.prev, len(b)+1)
	m.curr = growInts(m.curr, len(b)+1)

	return boundedRuneLevenshtein(a, b, bound, m.prev, m.curr)
}

func (m *suggestMatcher) ensureTargetRunes(rb *suggestRuneBuf) []rune {
	if !m.targetASCII || len(rb.targetRunes) == len(m.target) {
		return rb.targetRunes
	}

	rb.targetRunes = rb.targetRunes[:0]
	for i := range len(m.target) {
		rb.targetRunes = append(rb.targetRunes, rune(m.target[i]))
	}

	return rb.targetRunes
}

func appendLowerRunes(dst []rune, src []byte) []rune {
	for len(src) > 0 {
		if src[0] < utf8.RuneSelf {
			c := src[0]
			if 'A' <= c && c <= 'Z' {
				c += 'a' - 'A'
			}
			dst = append(dst, rune(c))
			src = src[1:]

			continue
		}

		r, size := utf8.DecodeRune(src)
		dst = append(dst, unicode.ToLower(r))
		src = src[size:]
	}

	return dst
}

func boundedRuneLevenshtein(a, b []rune, bound int, prev, curr []int) int {
	for j := range prev {
		prev[j] = j
	}

	for i := range a {
		curr[0] = i + 1
		rowMin := curr[0]

		for j := range b {
			cost := 1
			if a[i] == b[j] {
				cost = 0
			}

			curr[j+1] = min(prev[j+1]+1, curr[j]+1, prev[j]+cost)
			rowMin = min(rowMin, curr[j+1])
		}

		if rowMin > bound {
			return bound + 1
		}

		prev, curr = curr, prev
	}

	return prev[len(b)]
}

// fullNameLess reports whether a.FullName() sorts before b.FullName(),
// without building either string.
func fullNameLess(a, b TableRef) bool {
	var bufA, bufB [suggestBufLen]byte

	return string(appendFullName(bufA[:0], a, false)) < string(appendFullName(bufB[:0], b, false))
}

func fullNameLen(ref TableRef) int {
	switch {
	case ref.Project != "" && ref.Dataset != "" && ref.Table != "":
		return len(ref.Project) + 1 + len(ref.Dataset) + 1 + len(ref.Table)
	case ref.Dataset != "" && ref.Table != "":
		return len(ref.Dataset) + 1 + len(ref.Table)
	case ref.Project != "" && ref.Dataset != "":
		return len(ref.Project) + 1 + len(ref.Dataset)
	default:
		return len(ref.Table)
	}
}

func ensureSliceLen(dst []byte, need int) []byte {
	if need <= cap(dst) {
		return dst[:need]
	}

	out := make([]byte, need)
	copy(out, dst)

	return out
}

func putSegment(out []byte, s string, lower bool) {
	if !lower {
		copy(out, s)

		return
	}

	_ = out[len(s)-1]
	for i := range len(s) {
		c := s[i]
		if 'A' <= c && c <= 'Z' {
			c += 'a' - 'A'
		}

		out[i] = c
	}
}

func appendSep2(dst []byte, a, b string, lower bool) []byte {
	base := len(dst)
	total := len(a) + 1 + len(b)
	dst = ensureSliceLen(dst, base+total)
	out := dst[base : base+total]
	if len(a) > 0 {
		putSegment(out[:len(a)], a, lower)
	}

	out[len(a)] = '.'
	if len(b) > 0 {
		putSegment(out[len(a)+1:], b, lower)
	}

	return dst
}

// appendFullName appends ref.FullName(), lower-cased when lower is set.
func appendFullName(dst []byte, ref TableRef, lower bool) []byte {
	switch {
	case ref.Project != "" && ref.Dataset != "" && ref.Table != "":
		base := len(dst)
		pLen, dLen, tLen := len(ref.Project), len(ref.Dataset), len(ref.Table)
		total := pLen + 1 + dLen + 1 + tLen
		dst = ensureSliceLen(dst, base+total)
		out := dst[base : base+total]
		putSegment(out[:pLen], ref.Project, lower)
		out[pLen] = '.'
		putSegment(out[pLen+1:pLen+1+dLen], ref.Dataset, lower)
		out[pLen+1+dLen] = '.'
		putSegment(out[pLen+1+dLen+1:], ref.Table, lower)

		return dst
	case ref.Dataset != "" && ref.Table != "":
		return appendSep2(dst, ref.Dataset, ref.Table, lower)
	case ref.Project != "" && ref.Dataset != "":
		return appendSep2(dst, ref.Project, ref.Dataset, lower)
	default:
		if lower {
			return appendLower(dst, ref.Table)
		}

		base := len(dst)
		dst = ensureSliceLen(dst, base+len(ref.Table))
		copy(dst[base:], ref.Table)

		return dst
	}
}

// appendLower appends s with ASCII letters lower-cased. Other bytes are
// copied as they are; distance compares such names through strings.ToLower.
func appendLower(dst []byte, s string) []byte {
	if len(s) == 0 {
		return dst
	}

	base := len(dst)
	dst = ensureSliceLen(dst, base+len(s))
	putSegment(dst[base:base+len(s)], s, true)

	return dst
}

func isASCIIBytes(b []byte) bool {
	for _, c := range b {
		if c >= 0x80 {
			return false
		}
	}

	return true
}

func isASCII(s string) bool {
	for i := range len(s) {
		if s[i] >= 0x80 {
			return false
		}
	}

	return true
}

func growInts(s []int, n int) []int {
	if cap(s) < n {
		return make([]int, n)
	}

	return s[:n]
}

func abs(x int) int {
	if x < 0 {
		return -x
	}

	return x
}
