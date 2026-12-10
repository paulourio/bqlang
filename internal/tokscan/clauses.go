package tokscan

import (
	"strings"

	"github.com/paulourio/bqlang/internal/syntax"
)

// CTE describes a CTE entry discovered by ScanCTEs.
type CTE struct {
	Name         string
	NameStart    int
	NameEnd      int
	NameIdx      int
	ScopeID      int
	Depth        int
	BodyOpenIdx  int
	BodyCloseIdx int
	Recursive    bool
}

// ScanCTEs scans all WITH [RECURSIVE] CTE declarations in nonTrivia in a
// single O(M) pass using idx for O(1) balanced-parenthesis skipping.
// If isValidName is nil, any non-empty identifier/backtick token (except WITH
// and RECURSIVE) is accepted.
func ScanCTEs(
	src string,
	nonTrivia []syntax.Token,
	idx *ParenScopeIndex,
	isValidName func(syntax.Token) bool,
) []CTE {
	var out []CTE
	cur := NewCursor(src, nonTrivia)

	for i := range nonTrivia {
		if !cur.EqualFoldAt(i, "WITH") {
			continue
		}

		out = append(out, scanWithClauseAt(src, nonTrivia, idx, i, isValidName)...)
	}

	return out
}

func scanWithClauseAt(
	src string,
	nonTrivia []syntax.Token,
	idx *ParenScopeIndex,
	withIdx int,
	isValidName func(syntax.Token) bool,
) []CTE {
	cur := NewCursor(src, nonTrivia)
	j := withIdx + 1
	isRecursive := false
	if cur.EqualFoldAt(j, "RECURSIVE") {
		isRecursive = true
		j++
	}

	var out []CTE
	for j < len(nonTrivia) {
		nameTok := nonTrivia[j]
		if !isCTENameToken(src, nameTok, isValidName) {
			break
		}

		nameIdx := j
		j++

		// Optional CTE column list: cte(a, b) AS (...)
		if cur.IsPunctAt(j, "(") {
			j = idx.SkipBalanced(src, nonTrivia, j)
		}

		if !cur.EqualFoldAt(j, "AS") || !cur.IsPunctAt(j+1, "(") {
			break
		}

		openIdx := j + 1
		closeIdx, closed := idx.CloseIdx(openIdx)
		nextJ := len(nonTrivia)
		if closed {
			nextJ = closeIdx + 1
		}

		scopeID := 0
		depth := 0
		if idx != nil && nameIdx < len(idx.TokScopeID) {
			scopeID = idx.TokScopeID[nameIdx]
			depth = idx.Scopes[scopeID].Depth
		}

		name, ok := IdentValue(src, nameTok)
		if !ok {
			break
		}

		out = append(out, CTE{
			Name:         name,
			NameStart:    int(nameTok.Start),
			NameEnd:      int(nameTok.End),
			NameIdx:      nameIdx,
			ScopeID:      scopeID,
			Depth:        depth,
			BodyOpenIdx:  openIdx,
			BodyCloseIdx: closeIdx,
			Recursive:    isRecursive,
		})

		j = nextJ
		if !cur.IsPunctAt(j, ",") {
			break
		}
		j++
	}

	return out
}

func isCTENameToken(src string, tok syntax.Token, isValidName func(syntax.Token) bool) bool {
	if isValidName != nil {
		return isValidName(tok)
	}
	if !IsIdentOrBacktick(tok) {
		return false
	}
	name, ok := IdentValue(src, tok)
	if !ok || name == "" {
		return false
	}

	return !strings.EqualFold(name, "WITH") && !strings.EqualFold(name, "RECURSIVE")
}

// FromItem describes a table path and optional alias found in a FROM/JOIN
// clause.
type FromItem struct {
	Parts    []string
	Alias    string
	StartIdx int
	NextIdx  int
	Explicit bool
}

// FromItemSpan describes a FROM/JOIN table item whose path segments live at
// parts[PartStart:PartEnd] in a caller-owned flat segment slice.
type FromItemSpan struct {
	PartStart int
	PartEnd   int
	Alias     string
	StartIdx  int
	NextIdx   int
	Explicit  bool
}

// ScanFromItems extracts table references and optional aliases from
// nonTrivia[startIdx:endIdx] (where startIdx is the token after FROM) at
// baseDepth in a single O(M) pass. It skips parenthesized subqueries and
// UNNEST(...) items in O(1) using idx.
// Returns (items, true) if all table items parsed cleanly and at least one
// item was found.
func ScanFromItems(
	src string,
	nonTrivia []syntax.Token,
	idx *ParenScopeIndex,
	startIdx, endIdx int,
	isStopIdent func(string) bool,
	isAliasStop func(string) bool,
) ([]FromItem, bool) {
	spans, parts, ok := ScanFromItemsFlat(nil, nil, src, nonTrivia, idx, startIdx, endIdx, isStopIdent, isAliasStop)
	if !ok {
		return nil, false
	}

	items := make([]FromItem, len(spans))
	for i, sp := range spans {
		items[i] = FromItem{
			Parts:    parts[sp.PartStart:sp.PartEnd:sp.PartEnd],
			Alias:    sp.Alias,
			StartIdx: sp.StartIdx,
			NextIdx:  sp.NextIdx,
			Explicit: sp.Explicit,
		}
	}

	return items, true
}

// ScanFromItemsFlat extracts table references and optional aliases into
// caller-provided flat slices dst and partsDst without slice-of-slices pointer
// aliasing, enabling zero-allocation scanning with stack-backed buffers.
func ScanFromItemsFlat(
	dst []FromItemSpan,
	partsDst []string,
	src string,
	nonTrivia []syntax.Token,
	idx *ParenScopeIndex,
	startIdx, endIdx int,
	isStopIdent func(string) bool,
	isAliasStop func(string) bool,
) ([]FromItemSpan, []string, bool) {
	if startIdx < 0 || startIdx >= endIdx || endIdx > len(nonTrivia) {
		return nil, nil, false
	}

	baseDepth := idx.DepthAt(startIdx)
	cur := NewCursor(src, nonTrivia)
	items := dst[:0]
	parts := partsDst[:0]

	for i := startIdx; i < endIdx; {
		atItem := i == startIdx ||
			(idx.DepthAt(i) == baseDepth && (cur.IsPunctAt(i-1, ",") || cur.EqualFoldAt(i-1, "JOIN")))
		if !atItem {
			i++
			continue
		}

		if cur.IsPunctAt(i, "(") {
			i = idx.SkipBalanced(src, nonTrivia, i)
			continue
		}

		if cur.EqualFoldAt(i, "UNNEST") {
			i++
			if i < endIdx && cur.IsPunctAt(i, "(") {
				i = idx.SkipBalanced(src, nonTrivia, i)
			}
			continue
		}

		partStart := len(parts)
		cur.SetPos(i)
		nextPathIdx, newParts, ok := readDottedPathFlat(&cur, parts, isStopIdent)
		if !ok || len(newParts) == partStart || nextPathIdx > endIdx {
			return nil, nil, false
		}
		parts = newParts

		alias, explicit, next := readOptionalAlias(src, nonTrivia, nextPathIdx, endIdx, isAliasStop)
		items = append(items, FromItemSpan{
			PartStart: partStart,
			PartEnd:   len(parts),
			Alias:     alias,
			StartIdx:  i,
			NextIdx:   next,
			Explicit:  explicit,
		})
		i = next
	}

	return items, parts, len(items) > 0
}

func readDottedPathFlat(cur *Cursor, parts []string, isStopIdent func(string) bool) (nextIdx int, outParts []string, ok bool) {
	start := cur.pos
	tok, has := cur.At(start)
	if !has || !validPathStart(cur.src, tok, isStopIdent) {
		return start, parts, false
	}

	baseLen := len(parts)
	parts = appendSegmentParts(parts, cur.src, tok)
	if len(parts) == baseLen {
		return start, parts, false
	}

	idx := start + 1
	for idx < len(cur.toks) && cur.IsPunctAt(idx, ".") {
		dotTok := cur.toks[idx]
		if idx+1 >= len(cur.toks) || !IsIdentOrBacktick(cur.toks[idx+1]) {
			break
		}

		seg := cur.toks[idx+1]
		if seg.Kind == syntax.TokenIdent && isStopIdent != nil && int(seg.Start) > int(dotTok.End) && isStopIdent(seg.Text(cur.src)) {
			break
		}

		prevLen := len(parts)
		parts = appendSegmentParts(parts, cur.src, seg)
		if len(parts) == prevLen {
			break
		}

		idx += 2
	}

	cur.pos = idx

	return idx, parts, true
}

// FindTablePartsForAlias scans FROM, JOIN, and FROM-clause comma-join items in
// nonTrivia for a table whose explicit or implicit alias matches targetAlias
// case-insensitively.
func FindTablePartsForAlias(
	src string,
	nonTrivia []syntax.Token,
	targetAlias string,
	isKeyword func(string) bool,
) []string {
	cur := NewCursor(src, nonTrivia)
	depth := 0
	fromDepth := -1

	for i := range nonTrivia {
		if delta := delimDepthDelta(cur, i); delta != 0 {
			if delta < 0 && depth == fromDepth {
				fromDepth = -1
			}
			depth = max(0, depth+delta)
			continue
		}

		if cur.EqualFoldAt(i, "FROM") {
			fromDepth = depth
		} else if !cur.EqualFoldAt(i, "JOIN") && (depth != fromDepth || !cur.IsPunctAt(i, ",")) {
			if depth == fromDepth && isFromClauseEndKeyword(cur, i) {
				fromDepth = -1
			}
			continue
		}

		if parts := matchTablePartsForAliasAt(&cur, i+1, targetAlias, isKeyword); len(parts) > 0 {
			return parts
		}
	}

	return nil
}

func delimDepthDelta(cur Cursor, i int) int {
	if cur.IsPunctAt(i, "(") || cur.IsPunctAt(i, "[") {
		return 1
	}
	if cur.IsPunctAt(i, ")") || cur.IsPunctAt(i, "]") {
		return -1
	}

	return 0
}

func matchTablePartsForAliasAt(
	cur *Cursor,
	pos int,
	targetAlias string,
	isKeyword func(string) bool,
) []string {
	cur.SetPos(pos)
	dp, ok := ReadDottedPath(cur, nil)
	if !ok || len(dp.Parts) == 0 {
		return nil
	}

	tblAlias := dp.Parts[len(dp.Parts)-1]
	if alias, _, _ := readOptionalAlias(cur.src, cur.toks, dp.NextIdx, len(cur.toks), isKeyword); alias != "" {
		tblAlias = alias
	}

	if strings.EqualFold(tblAlias, targetAlias) {
		return dp.Parts
	}

	return nil
}

func isFromClauseEndKeyword(cur Cursor, i int) bool {
	if i < 0 || i >= len(cur.toks) || cur.toks[i].Kind != syntax.TokenIdent {
		return false
	}

	w := cur.toks[i].Text(cur.src)
	switch len(w) {
	case 3:
		return strings.EqualFold(w, "SET")
	case 5:
		return strings.EqualFold(w, "WHERE") || strings.EqualFold(w, "GROUP") ||
			strings.EqualFold(w, "ORDER") || strings.EqualFold(w, "LIMIT") ||
			strings.EqualFold(w, "UNION")
	case 6:
		return strings.EqualFold(w, "HAVING") || strings.EqualFold(w, "WINDOW") ||
			strings.EqualFold(w, "EXCEPT") || strings.EqualFold(w, "SELECT") ||
			strings.EqualFold(w, "VALUES")
	case 7:
		return strings.EqualFold(w, "QUALIFY")
	case 9:
		return strings.EqualFold(w, "INTERSECT")
	default:
		return false
	}
}

func readOptionalAlias(
	src string,
	nonTrivia []syntax.Token,
	pos, limit int,
	isAliasStop func(string) bool,
) (alias string, explicit bool, next int) {
	if pos >= limit {
		return "", false, pos
	}

	cur := NewCursor(src, nonTrivia)
	if cur.EqualFoldAt(pos, "AS") && pos+1 < limit && IsIdentOrBacktick(nonTrivia[pos+1]) {
		if isAliasStop == nil || nonTrivia[pos+1].Kind == syntax.TokenBacktickIdent || !isAliasStop(nonTrivia[pos+1].Text(src)) {
			if alias, ok := IdentValue(src, nonTrivia[pos+1]); ok {
				return alias, true, pos + 2
			}
		}
	}

	if IsIdentOrBacktick(nonTrivia[pos]) {
		if nonTrivia[pos].Kind == syntax.TokenBacktickIdent || isAliasStop == nil || !isAliasStop(nonTrivia[pos].Text(src)) {
			if alias, ok := IdentValue(src, nonTrivia[pos]); ok {
				return alias, false, pos + 1
			}
		}
	}

	return "", false, pos
}
