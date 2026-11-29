package analysis

import (
	"context"
	"strings"

	"github.com/paulourio/bqlang/internal/syntax"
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
func (e *Engine) uniquePrefixSuggestion(ctx context.Context, uri string, snap *DocumentSnapshot, pos syntax.Position, off int) []InlineSuggestion {
	start := off
	for start > 0 && isIdentChar(snap.Text[start-1]) {
		start--
	}

	typed := snap.Text[start:off]
	if len(typed) < minUniquePrefix || ('0' <= typed[0] && typed[0] <= '9') {
		return nil
	}

	list, err := e.complete(ctx, uri, pos, false)
	if err != nil || list == nil || list.IsIncomplete {
		return nil
	}

	var match string

	for _, it := range list.Items {
		text := it.Label
		if it.TextEdit != nil {
			text = it.TextEdit.NewText
		}

		if len(text) <= len(typed) || !strings.EqualFold(text[:len(typed)], typed) {
			continue
		}

		if match != "" && !strings.EqualFold(match, text) {
			return nil // more than one candidate
		}

		match = text
	}

	if rest, ok := restInTypedCase(match, typed); ok {
		return []InlineSuggestion{{Text: rest}}
	}

	return nil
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
	if openBracketsAt(r.src, r.toks) != 0 {
		return nil
	}

	names, ends := cteNames(r)
	if len(names) == 0 {
		return nil
	}

	var unused []string

	for i, name := range names {
		used := false

		for j := ends[i]; j < n; j++ {
			if r.isName(j) && strings.EqualFold(strings.Trim(r.text(j), "`"), name) {
				used = true

				break
			}
		}

		if !used {
			unused = append(unused, name)
		}
	}

	if len(unused) != 1 {
		return nil
	}

	return []InlineSuggestion{{Text: quoteName(unused[0])}}
}

// cteNames returns the names a top-level WITH clause defines, and for each
// the index after its definition, where references to it may start.
func cteNames(r inlineToks) ([]string, []int) {
	var (
		names []string
		ends  []int
	)

	i := 1
	if r.word(i) == "RECURSIVE" {
		i++
	}

	for i+2 < len(r.toks) && r.isName(i) && r.word(i+1) == "AS" && r.text(i+2) == "(" {
		name := strings.Trim(r.text(i), "`")

		// Skip to the bracket that closes the definition.
		depth, j := 0, i+2
		for ; j < len(r.toks); j++ {
			switch r.text(j) {
			case "(":
				depth++
			case ")":
				depth--
			}

			if depth == 0 {
				break
			}
		}

		if j >= len(r.toks) {
			return nil, nil
		}

		names = append(names, name)
		ends = append(ends, j+1)

		if r.text(j+1) != "," {
			break
		}

		i = j + 2
	}

	return names, ends
}
