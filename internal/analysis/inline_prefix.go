package analysis

import (
	"context"
	"strings"

	"github.com/paulourio/bqlang/internal/syntax"
	"github.com/paulourio/bqlang/internal/tokscan"
)

// minUniquePrefix is the shortest typed word that ghost text completes: a
// single letter is unique too often by accident.
const minUniquePrefix = 2

// uniquePrefixSuggestion completes the word before the cursor when exactly
// one completion item, a column, function, CTE, struct field, keyword or
// pipe operator, starts with it. The items come from completion without
// waiting on the catalog; a list completion marks incomplete gets nothing.
// A suggestion only inserts, so the item must start with the typed text,
// or the typed text must be all lower or all upper case, which the rest
// then follows.
func (s *Snapshot) uniquePrefixSuggestion(ctx context.Context, pos syntax.Position, off int) []InlineSuggestion {
	snap := s.snap
	start := off
	for start > 0 && isIdentChar(snap.Text[start-1]) {
		start--
	}

	typed := snap.Text[start:off]
	if len(typed) < minUniquePrefix || ('0' <= typed[0] && typed[0] <= '9') {
		return nil
	}

	list, err := s.complete(ctx, pos, false, CompletionHooks{})
	if err != nil || list == nil || list.IsIncomplete {
		return nil
	}

	var match string

	for _, it := range list.Items {
		cand, ok := completionPrefixCandidate(snap, it, start, off, typed)
		if !ok {
			continue
		}

		if match != "" && !strings.EqualFold(match, cand) {
			return nil // more than one candidate
		}

		match = cand
	}

	if rest, ok := restInTypedCase(match, typed); ok {
		return []InlineSuggestion{{Text: rest}}
	}

	return nil
}

// completionPrefixCandidate returns the candidate word/suffix starting with
// typed for it, respecting multi-word or path-extended TextEdit ranges so a
// multi-word completion (such as "INNER JOIN" after "INNER JO") matches its
// trailing word instead of failing or duplicating leading words.
func completionPrefixCandidate(snap *DocumentSnapshot, it CompletionItem, start, off int, typed string) (string, bool) {
	text := it.Label
	if it.TextEdit != nil {
		text = it.TextEdit.NewText
		editStart, editEnd := snap.LineIndex.ByteRange(it.TextEdit.Range)
		if editEnd != off || editStart > start {
			return "", false
		}
		if editStart < start {
			replaced := snap.Text[editStart:off]
			if len(text) > len(replaced) && strings.EqualFold(text[:len(replaced)], replaced) {
				return text[len(replaced)-len(typed):], true
			}
			leading := strings.Fields(snap.Text[editStart:start])
			if len(leading) == 0 {
				return "", false
			}
			tail, ok := trimLeadingWordsFold(text, leading)
			if !ok || len(tail) <= len(typed) || !strings.EqualFold(tail[:len(typed)], typed) {
				return "", false
			}

			return tail, true
		}
	}

	if len(text) <= len(typed) || !strings.EqualFold(text[:len(typed)], typed) {
		return "", false
	}

	return text, true
}

func trimLeadingWordsFold(text string, leading []string) (string, bool) {
	pos := 0
	for _, w := range leading {
		for pos < len(text) && (text[pos] == ' ' || text[pos] == '\t') {
			pos++
		}
		if pos+len(w) > len(text) || !strings.EqualFold(text[pos:pos+len(w)], w) {
			return "", false
		}
		pos += len(w)
		if pos >= len(text) || (text[pos] != ' ' && text[pos] != '\t') {
			return "", false
		}
		for pos < len(text) && (text[pos] == ' ' || text[pos] == '\t') {
			pos++
		}
	}

	return text[pos:], true
}

// restInTypedCase returns the part of match after typed, in a case that
// keeps the word consistent with what was typed.
func restInTypedCase(match, typed string) (string, bool) {
	if match == "" {
		return "", false
	}

	rest := match[len(typed):]

	switch {
	case strings.HasPrefix(match, typed):
		return rest, true
	case typed == strings.ToLower(typed):
		return strings.ToLower(rest), true
	case typed == strings.ToUpper(typed):
		return strings.ToUpper(rest), true
	default:
		return "", false
	}
}

// unreferencedCTESuggestion completes FROM in the final query of a WITH
// statement with the one CTE that no later part of the statement names
// yet.
func unreferencedCTESuggestion(snap *DocumentSnapshot, st inlineStatement, off int) []InlineSuggestion {
	r := inlineToks{src: snap.Text, toks: st.before}

	n := len(r.toks)
	if n < 6 || r.word(0) != "WITH" || r.word(n-1) != "FROM" || !spaceBefore(snap.Text, off) {
		return nil
	}

	// The final query starts at the first top-level SELECT or FROM after
	// the WITH clause; FROM must be at its top level.
	var scopeBuf tokscan.ParenScopeBuf
	pIdx := scopeBuf.Build(r.src, r.toks)
	if pIdx.OpenDepthEnd != 0 {
		return nil
	}

	topCTEs := topLevelInlineCTEs(r, &pIdx)
	if len(topCTEs) == 0 {
		return nil
	}

	// Single O(M) pass recording the last index where each identifier appears.
	lastRef := make(map[string]int, len(topCTEs))
	for j := range r.toks {
		if r.isName(j) {
			lastRef[strings.ToLower(strings.Trim(r.text(j), "`"))] = j
		}
	}

	var unused []string
	for _, c := range topCTEs {
		if lastRef[strings.ToLower(c.Name)] <= c.BodyCloseIdx {
			unused = append(unused, c.Name)
		}
	}

	if len(unused) != 1 {
		return nil
	}

	return []InlineSuggestion{{Text: quoteName(unused[0])}}
}

func topLevelInlineCTEs(r inlineToks, pIdx *tokscan.ParenScopeIndex) []tokscan.CTE {
	allCTEs := tokscan.ScanCTEs(r.src, r.toks, pIdx, func(tok syntax.Token) bool {
		if tok.Kind == syntax.TokenBacktickIdent {
			return strings.Trim(tok.Text(r.src), "`") != ""
		}
		if tok.Kind != syntax.TokenIdent {
			return false
		}
		txt := tok.Text(r.src)

		return !isContinuationKeyword(txt) && !isTablePathReservedName(txt)
	})

	var topCTEs []tokscan.CTE
	for _, c := range allCTEs {
		if c.Depth != 0 {
			continue
		}
		if c.BodyCloseIdx < 0 {
			return nil
		}
		topCTEs = append(topCTEs, c)
	}

	return topCTEs
}
