package catalog

import (
	"slices"
	"strings"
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

	m := newSuggestMatcher("")
	for _, target := range targets {
		m.target, m.targetASCII = target, isASCII(target)
		if m.refDistance(ref, maxSuggestDist) <= maxSuggestDist {
			return true
		}
	}

	return false
}

// suggestMatcher measures edit distances from one lower-case target to the
// names of cached tables, reusing its buffers across candidates.
type suggestMatcher struct {
	target      string
	targetASCII bool
	cand        []byte
	other       []byte
	prev, curr  []int
}

// suggestBufLen is the candidate length the matcher's buffers hold without
// growing. Sizing them up front keeps the allocation count of a suggestion
// constant: grown on demand, it depended on the order in which candidates
// of different lengths came out of the cache map.
const suggestBufLen = 128

func newSuggestMatcher(target string) *suggestMatcher {
	buf := make([]byte, 2*suggestBufLen)
	ints := make([]int, 2*(suggestBufLen+1))

	return &suggestMatcher{
		target:      target,
		targetASCII: isASCII(target),
		cand:        buf[:0:suggestBufLen],
		other:       buf[suggestBufLen : suggestBufLen : 2*suggestBufLen],
		prev:        ints[: 0 : suggestBufLen+1],
		curr:        ints[suggestBufLen+1 : suggestBufLen+1 : 2*(suggestBufLen+1)],
	}
}

// refDistance returns the smallest distance from the target to the table
// name, dataset.table and full name of ref, or a value above bound when
// none is within bound.
func (m *suggestMatcher) refDistance(ref TableRef, bound int) int {
	m.cand = appendLower(m.cand[:0], ref.Table)
	best := m.distance(m.cand, bound)

	m.cand = appendFullName(m.cand[:0], ref, true)
	best = min(best, m.distance(m.cand, min(bound, best-1)))

	if ref.Dataset != "" {
		m.cand = appendLower(append(appendLower(m.cand[:0], ref.Dataset), '.'), ref.Table)
		best = min(best, m.distance(m.cand, min(bound, best-1)))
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

	if !m.targetASCII || !isASCII(string(cand)) {
		return levenshtein(m.target, strings.ToLower(string(cand)))
	}

	a, b := m.target, cand
	if abs(len(a)-len(b)) > bound {
		return bound + 1
	}

	if len(a) == 0 {
		return len(b)
	}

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

// fullNameLess reports whether a.FullName() sorts before b.FullName(),
// without building either string.
func (m *suggestMatcher) fullNameLess(a, b TableRef) bool {
	m.cand = appendFullName(m.cand[:0], a, false)
	m.other = appendFullName(m.other[:0], b, false)

	return string(m.cand) < string(m.other)
}

// appendFullName appends ref.FullName(), lower-cased when lower is set.
func appendFullName(dst []byte, ref TableRef, lower bool) []byte {
	add := func(dst []byte, s string) []byte {
		if lower {
			return appendLower(dst, s)
		}

		return append(dst, s...)
	}

	switch {
	case ref.Project != "" && ref.Dataset != "" && ref.Table != "":
		dst = append(add(append(add(dst, ref.Project), '.'), ref.Dataset), '.')

		return add(dst, ref.Table)
	case ref.Dataset != "" && ref.Table != "":
		return add(append(add(dst, ref.Dataset), '.'), ref.Table)
	case ref.Project != "" && ref.Dataset != "":
		return add(append(add(dst, ref.Project), '.'), ref.Dataset)
	default:
		return add(dst, ref.Table)
	}
}

// appendLower appends s with ASCII letters lower-cased. Other bytes are
// copied as they are; distance compares such names through strings.ToLower.
func appendLower(dst []byte, s string) []byte {
	for i := range len(s) {
		c := s[i]
		if 'A' <= c && c <= 'Z' {
			c += 'a' - 'A'
		}

		dst = append(dst, c)
	}

	return dst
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
