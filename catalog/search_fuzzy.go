package catalog

import (
	"context"
	"math/bits"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	// Bound both the stack DP workspace and SQLite LIKE pattern. Longer queries
	// retain ordinary prefix and substring search.
	maxFuzzyRunes       = 64
	ordinarySearchTiers = 5
	maxFuzzyRuneScore   = 9
	asciiRuneSelf       = utf8.RuneSelf
)

type fuzzyMatcher struct {
	datePrefix  string
	asciiTerm   string
	firstMask   uint64
	term        []rune
	asciiTerm16 [maxFuzzyRunes]int16
}

func newFuzzyMatcher(lower string) *fuzzyMatcher {
	ascii := isASCII(lower)
	n := len(lower)
	if !ascii {
		n = utf8.RuneCountInString(lower)
	}
	if n < 2 || n > maxFuzzyRunes || strings.IndexByte(lower, 0) >= 0 {
		return nil
	}

	m := &fuzzyMatcher{
		term: []rune(lower),
	}
	if ascii {
		m.asciiTerm = lower
		m.firstMask = uint64(lower[0]|0x20) * 0x0101010101010101
		for i := range m.asciiTerm16 {
			if i < len(lower) {
				m.asciiTerm16[i] = int16(lower[i])
			} else {
				m.asciiTerm16[i] = -1
			}
		}
	}

	// Only treat trailing digits as a shard-date filter when the tail itself
	// looks like a shard date (separated tail, year prefix, or >= 4 digits).
	// Embedded digits such as "ev2026_d1" target the base name, not the date.
	if hasSeparatedDigitTail(lower) || hasTrailingYearPrefixDigits(lower) || trailingDigitRunLen(lower) >= 4 {
		i := len(lower)
		for i > 0 && isASCIIDigit(lower[i-1]) {
			i--
		}
		if i < len(lower) {
			m.datePrefix = lower[i:]
		}
	}

	return m
}

func trailingDigitRunLen(s string) int {
	i := len(s)
	for i > 0 && isASCIIDigit(s[i-1]) {
		i--
	}

	return len(s) - i
}

func hasShardYearPrefix(s string) bool {
	return strings.HasPrefix(s, "19") || strings.HasPrefix(s, "20") || strings.HasPrefix(s, "21")
}

func (m *fuzzyMatcher) allowsShardDate(name, base string) bool {
	if m.datePrefix == "" || len(base) >= len(name) {
		return true
	}

	suffix := name[len(base):]
	if strings.HasPrefix(suffix, m.datePrefix) {
		return true
	}

	// Four non-year digits (e.g. "ev0501") can match the MMDD half of YYYYMMDD.
	if len(m.datePrefix) == 4 && !hasShardYearPrefix(m.datePrefix) && len(suffix) == 8 && suffix[4:] == m.datePrefix {
		return true
	}

	return m.matches(base)
}

func lowerSearchRune(r rune) rune {
	if r < utf8.RuneSelf {
		if r >= 'A' && r <= 'Z' {
			return r + ('a' - 'A')
		}

		return r
	}

	return unicode.ToLower(r)
}

func firstASCIIFuzzyMatch(name string, first byte, mask uint64) (pos int, nonASCII bool) {
	i := 0
	for rem := name; len(rem) >= 8; rem = rem[8:] {
		w := uint64(rem[0]) | uint64(rem[1])<<8 | uint64(rem[2])<<16 | uint64(rem[3])<<24 |
			uint64(rem[4])<<32 | uint64(rem[5])<<40 | uint64(rem[6])<<48 | uint64(rem[7])<<56
		if w&0x8080808080808080 != 0 {
			break
		}
		x := (w | 0x2020202020202020) ^ mask
		for hit := (x - 0x0101010101010101) &^ x & 0x8080808080808080; hit != 0; hit &= hit - 1 {
			off := bits.TrailingZeros64(hit) >> 3
			if off < 8 && asciiLowerByte(rem[off]) == first {
				return i + off, false
			}
		}
		i += 8
	}
	for rem := name[i:]; len(rem) > 0; rem = rem[1:] {
		b := rem[0]
		if b >= utf8.RuneSelf {
			return i, true
		}
		if asciiLowerByte(b) == first {
			return i, false
		}
		i++
	}

	return -1, false
}

func matchesASCIITail(name, rest string, start int) (resumeIdx, matchedRunes int, matched, nonASCII bool) {
	if len(rest) == 0 {
		return start, 1, true, false
	}
	i := 0
	target := rest[0]
	for k := start; k < len(name); k++ {
		b := name[k]
		if b >= utf8.RuneSelf {
			return k, 1 + i, false, true
		}
		if asciiLowerByte(b) == target {
			i++
			if i == len(rest) {
				return k + 1, 1 + i, true, false
			}
			target = rest[i]
		}
	}

	return len(name), 1 + i, false, false
}

func (m *fuzzyMatcher) matchesRunesFrom(name string, i int) bool {
	term := m.term
	if i >= len(term) {
		return true
	}
	target := term[i]
	for _, r := range name {
		if lowerSearchRune(r) == target {
			i++
			if i == len(term) {
				return true
			}
			target = term[i]
		}
	}

	return false
}

func (m *fuzzyMatcher) matches(name string) bool {
	if term := m.asciiTerm; term != "" {
		if len(name) < len(term) {
			return false
		}
		pos, nonASCII := firstASCIIFuzzyMatch(name, term[0], m.firstMask)
		if nonASCII {
			return m.matchesRunesFrom(name[pos:], 0)
		}
		if pos < 0 {
			return false
		}
		resumeIdx, matchedRunes, matched, tailNonASCII := matchesASCIITail(name, term[1:], pos+1)
		if tailNonASCII {
			return m.matchesRunesFrom(name[resumeIdx:], matchedRunes)
		}

		return matched
	}

	return m.matchesRunesFrom(name, 0)
}

func (m *fuzzyMatcher) likePattern() string {
	var pattern strings.Builder
	pattern.Grow(len(m.term)*2 + 4)
	pattern.WriteByte('%')
	for _, r := range m.term {
		switch r {
		case '%', '_', '\\':
			pattern.WriteByte('\\')
		}
		if r >= 0 && r < utf8.RuneSelf {
			pattern.WriteByte(byte(r))
		} else {
			pattern.WriteRune(r)
		}
		pattern.WriteByte('%')
	}

	return pattern.String()
}

func asciiBoundaryBonus(previous, current byte) int16 {
	switch {
	case previous == 0:
		return 5
	case previous == '_' || previous == '-':
		return 4
	case previous >= 'a' && previous <= 'z' && current >= 'A' && current <= 'Z':
		return 4
	default:
		return 0
	}
}

func unicodeCamelBonus(previous, current rune) int16 {
	if unicode.IsLower(previous) && unicode.IsUpper(current) {
		return 4
	}

	return 0
}

func boundaryBonus(previous, current rune) int16 {
	switch {
	case previous == 0:
		return 5
	case previous == '_' || previous == '-':
		return 4
	case (previous|current) >= 0 && (previous|current) < utf8.RuneSelf:
		if previous >= 'a' && previous <= 'z' && current >= 'A' && current <= 'Z' {
			return 4
		}

		return 0
	default:
		return unicodeCamelBonus(previous, current)
	}
}

func extendFuzzyScore(prevBest, prevEnd, bonus int16) int16 {
	if prevBest <= 0 {
		return 0
	}
	score := 1 + bonus + prevBest
	if prevEnd > 0 {
		score = max(score, 4+bonus+prevEnd)
	}

	return score
}

// tier returns a rank after the five ordinary tiers. best[j] is the best
// score for matching through term[j] anywhere so far. end[j] requires that
// match to end at the previous character, so adjacency can earn a bonus.
// Walking backwards prevents a character from being matched twice.
func (m *fuzzyMatcher) tier(name string) (int16, bool) {
	if term := m.asciiTerm; term != "" {
		if len(name) < len(term) {
			return 0, false
		}
		pos, nonASCII := firstASCIIFuzzyMatch(name, term[0], m.firstMask)
		if nonASCII {
			return m.tierRune(name)
		}
		if pos < 0 {
			return 0, false
		}
		_, _, matched, tailNonASCII := matchesASCIITail(name, term[1:], pos+1)
		if tailNonASCII {
			return m.tierRune(name)
		}
		if !matched {
			return 0, false
		}

		return m.tierASCII(name, pos)
	}

	return m.tierRune(name)
}

func (m *fuzzyMatcher) tierASCII(name string, firstPos int) (int16, bool) {
	return m.tierASCIISIMD(name, firstPos)
}

func (m *fuzzyMatcher) tierASCIIScalar(name string, firstPos int) (int16, bool) {
	term := m.asciiTerm
	n := len(term)
	if n < 2 || n > maxFuzzyRunes || firstPos < 0 || firstPos >= len(name) {
		return 0, false
	}

	var scores [2 * maxFuzzyRunes]int16
	best := scores[:n]
	end := scores[n:][:n]

	var previous byte
	if firstPos > 0 {
		previous = name[firstPos-1]
	}
	t0 := term[0]
	for k := firstPos; k < len(name); k++ {
		b := name[k]
		if b >= utf8.RuneSelf {
			return m.tierRune(name)
		}
		lower := asciiLowerByte(b)
		bonus := asciiBoundaryBonus(previous, b)
		for j := n - 1; j >= 1; j-- {
			if term[j] != lower {
				end[j] = 0

				continue
			}
			score := extendFuzzyScore(best[j-1], end[j-1], bonus)
			end[j] = score
			if score > 0 {
				best[j] = max(best[j], score)
			}
		}
		if t0 == lower {
			s0 := 1 + bonus
			end[0] = s0
			best[0] = max(best[0], s0)
		} else {
			end[0] = 0
		}
		previous = b
	}

	return ordinarySearchTiers + maxFuzzyRunes*maxFuzzyRuneScore - best[n-1], true
}

func (m *fuzzyMatcher) tierRune(name string) (int16, bool) {
	if !m.matchesRunesFrom(name, 0) {
		return 0, false
	}

	term := m.term
	n := len(term)
	if n < 2 || n > maxFuzzyRunes {
		return 0, false
	}

	var scores [2 * maxFuzzyRunes]int16
	best := scores[:n]
	end := scores[n:][:n]
	t0 := term[0]

	var previous rune
	for _, r := range name {
		lower := lowerSearchRune(r)
		bonus := boundaryBonus(previous, r)
		for j := n - 1; j >= 1; j-- {
			if term[j] != lower {
				end[j] = 0

				continue
			}
			score := extendFuzzyScore(best[j-1], end[j-1], bonus)
			end[j] = score
			if score > 0 {
				best[j] = max(best[j], score)
			}
		}
		if t0 == lower {
			s0 := 1 + bonus
			end[0] = s0
			best[0] = max(best[0], s0)
		} else {
			end[0] = 0
		}
		previous = r
	}

	return ordinarySearchTiers + maxFuzzyRunes*maxFuzzyRuneScore - best[n-1], true
}

// Keep at most a page per kind. Shards are reconciled across memory and disk
// before competing for a slot: a thousand dates can represent a single hit.
type fuzzyCandidates struct {
	matcher *fuzzyMatcher
	filter  searchFilter
	limit   int
	byKind  map[SearchObjectKind]*searchTopK
}

func (a *searchAccumulator) matches(name, friendly, term string, allowSubstring bool) bool {
	if a.fuzzy != nil {
		return a.fuzzy.matcher.matches(name)
	}

	return matchesSearchTerm(name, friendly, term, allowSubstring)
}

func (f *fuzzyCandidates) needsShardMerge(hit SearchHit) bool {
	return f.filter.collapseShards && (hit.Kind == SearchKindShardGroup ||
		(hit.Kind == SearchKindTable && shardBaseOf(hit.Name, hit.TableType) != ""))
}

func (f *fuzzyCandidates) offer(projLow, dsLow string, hit SearchHit, meta searchHitMeta) {
	name := hit.Name
	if !f.filter.collapseShards && f.matcher.datePrefix != "" && hit.Kind == SearchKindTable {
		if base := shardBaseOf(name, hit.TableType); base != "" && !f.matcher.allowsShardDate(name, base) {
			return
		}
	}
	if f.filter.collapseShards && hit.Kind == SearchKindTable {
		if base := shardBaseOf(name, hit.TableType); base != "" {
			name = base
		}
	}
	tier, ok := f.matcher.tier(name)
	if !ok {
		return
	}

	f.offerScored(tier, f.filter.priorityOf(projLow, dsLow), projLow, dsLow, hit, meta)
}

func (f *fuzzyCandidates) offerScored(tier int16, prio int, projLow, dsLow string, hit SearchHit, meta searchHitMeta) {
	h := f.byKind[hit.Kind]
	if h == nil {
		top := newSearchTopK(f.limit)
		h = &top
		f.byKind[hit.Kind] = h
	}
	meta.fuzzyTier = tier
	h.offer(int(tier), prio, projLow, dsLow, hit, meta)
}

func (a *searchAccumulator) fuzzyFallback(parsed parsedSearchQuery, limit int) *searchAccumulator {
	filter := a.filter
	a.reconcileShards(filter)
	if len(a.hits) >= limit {
		return nil
	}
	matcher := newFuzzyMatcher(parsed.lastSegment())
	if matcher == nil {
		return nil
	}
	acc := a.store.newSearchAccumulator(filter, limit)
	acc.fuzzy = &fuzzyCandidates{matcher: matcher, filter: filter, limit: limit, byKind: make(map[SearchObjectKind]*searchTopK)}

	return acc
}

func (a *searchAccumulator) mergeFuzzyHits(ctx context.Context, acc *searchAccumulator) {
	filter := a.filter
	f := acc.fuzzy
	a.truncated = a.truncated || acc.truncated
	acc.reconcileShards(filter)
	cancellable := ctx.Done() != nil
	for k, e := range acc.hits {
		if cancellable && ctx.Err() != nil {
			return
		}
		f.offer(k.project, k.dataset, e.hit, e.meta)
	}
	for _, heap := range f.byKind {
		a.truncated = a.truncated || heap.truncated
		for i := range heap.items {
			c := &heap.items[i]
			a.addWithKey(candidateKeyPtr(c), c.hit, c.meta)
		}
	}
	a.reconcileShards(filter)
}
