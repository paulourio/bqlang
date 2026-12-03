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

		out = append(out, CTE{
			Name:         strings.Trim(nameTok.Text(src), "`"),
			NameStart:    nameTok.Start,
			NameEnd:      nameTok.End,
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
	name := strings.Trim(tok.Text(src), "`")
	if name == "" {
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
	if startIdx < 0 || startIdx >= endIdx || endIdx > len(nonTrivia) {
		return nil, false
	}

	baseDepth := idx.DepthAt(startIdx)
	cur := NewCursor(src, nonTrivia)
	var items []FromItem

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

		cur.SetPos(i)
		dp, ok := ReadDottedPath(&cur, isStopIdent)
		if !ok || len(dp.Parts) == 0 || dp.NextIdx > endIdx {
			return nil, false
		}

		alias, explicit, next := readOptionalAlias(src, nonTrivia, dp.NextIdx, endIdx, isAliasStop)
		items = append(items, FromItem{
			Parts:    dp.Parts,
			Alias:    alias,
			StartIdx: i,
			NextIdx:  next,
			Explicit: explicit,
		})
		i = next
	}

	return items, len(items) > 0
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
	switch cur.UpperAt(i) {
	case "WHERE", "GROUP", "HAVING", "QUALIFY", "WINDOW", "ORDER", "LIMIT",
		"UNION", "INTERSECT", "EXCEPT", "SELECT", "SET", "VALUES":
		return true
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
			return strings.Trim(nonTrivia[pos+1].Text(src), "`"), true, pos + 2
		}
	}

	if IsIdentOrBacktick(nonTrivia[pos]) {
		if nonTrivia[pos].Kind == syntax.TokenBacktickIdent || isAliasStop == nil || !isAliasStop(nonTrivia[pos].Text(src)) {
			return strings.Trim(nonTrivia[pos].Text(src), "`"), false, pos + 1
		}
	}

	return "", false, pos
}
