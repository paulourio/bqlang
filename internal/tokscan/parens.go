package tokscan

import (
	"slices"
	"strings"

	"github.com/paulourio/bqlang/internal/syntax"
)

const (
	parenInlineScopes = 8
	parenInlineTokens = 64
)

// ParenScopeBuf provides stack-allocatable backing storage for
// BuildParenScopeIndex so callers scanning typical single statements (up to 64
// non-trivia tokens and 7 parenthesized scopes) perform zero heap allocations.
type ParenScopeBuf struct {
	scopes [parenInlineScopes]Scope
	ints   [3 * parenInlineTokens]int
}

// Scope describes one parenthesized lexical scope (with Scope 0 being the
// top-level statement scope).
type Scope struct {
	Depth        int
	Start        int
	End          int
	OpenIdx      int
	CloseIdx     int
	IsCallClause bool
}

// ParenScopeIndex holds precomputed O(1) parenthesis/bracket matching, nesting
// depth, and lexical scope boundaries built in a single O(M) pass over
// non-trivia tokens.
type ParenScopeIndex struct {
	Scopes       []Scope
	TokScopeID   []int
	Match        []int // matching '(' / ')' or '[' / ']' token index, or -1
	Depth        []int // combined () + [] nesting depth before token i
	OpenDepthEnd int   // combined () + [] unclosed depth at end of tokens
}

type delimFrame struct {
	openIdx int
	ch      byte
	scopeID int
}

// Build computes parenthesis scopes, bracket matches, and per-token depths
// using b's inline backing arrays when len(nonTrivia) <= 64.
func (b *ParenScopeBuf) Build(src string, nonTrivia []syntax.Token) ParenScopeIndex {
	n := len(nonTrivia)
	if b != nil && n <= parenInlineTokens {
		scopes := b.scopes[:1]
		tokScopeID := b.ints[:n:n]
		match := b.ints[n : 2*n : 2*n]
		depth := b.ints[2*n : 3*n : 3*n]

		return buildParenScopeIndexInto(src, nonTrivia, scopes, tokScopeID, match, depth)
	}

	return BuildParenScopeIndex(src, nonTrivia)
}

// BuildParenScopeIndex computes parenthesis scopes, bracket matches, and
// per-token depths in a single O(M) pass over nonTrivia.
func BuildParenScopeIndex(src string, nonTrivia []syntax.Token) ParenScopeIndex {
	n := len(nonTrivia)
	scopes := make([]Scope, 1, parenInlineScopes)
	backing := make([]int, 3*n)
	tokScopeID := backing[:n:n]
	match := backing[n : 2*n : 2*n]
	depth := backing[2*n : 3*n : 3*n]

	return buildParenScopeIndexInto(src, nonTrivia, scopes, tokScopeID, match, depth)
}

func buildParenScopeIndexInto(
	src string,
	nonTrivia []syntax.Token,
	scopes []Scope,
	tokScopeID []int,
	match []int,
	depth []int,
) ParenScopeIndex {
	scopes[0] = Scope{
		Depth:    0,
		Start:    0,
		End:      len(src),
		OpenIdx:  -1,
		CloseIdx: -1,
	}

	for i := range match {
		match[i] = -1
	}

	var scopeArr [16]int
	scopeArr[0] = 0
	scopeStack := scopeArr[:1]

	var delimArr [16]delimFrame
	delimStack := delimArr[:0]

	for i, t := range nonTrivia {
		curScope := scopeStack[len(scopeStack)-1]
		depth[i] = len(delimStack)

		if t.Kind != syntax.TokenPunct || int(t.End)-int(t.Start) != 1 {
			tokScopeID[i] = curScope
			continue
		}

		switch src[t.Start] {
		case '(':
			tokScopeID[i] = curScope
			isCall := i > 0 && isSpecialClauseCallKeyword(src, nonTrivia[i-1])
			newID := len(scopes)
			scopes = append(scopes, Scope{
				Depth:        len(scopeStack),
				Start:        int(t.Start),
				End:          len(src),
				OpenIdx:      i,
				CloseIdx:     -1,
				IsCallClause: isCall,
			})
			scopeStack = append(scopeStack, newID)
			delimStack = append(delimStack, delimFrame{openIdx: i, ch: '(', scopeID: newID})
		case '[':
			tokScopeID[i] = curScope
			delimStack = append(delimStack, delimFrame{openIdx: i, ch: '[', scopeID: -1})
		case ')':
			scopeStack, delimStack = popMatchingDelim('(', i, int(t.End), scopes, match, scopeStack, delimStack)
			tokScopeID[i] = scopeStack[len(scopeStack)-1]
		case ']':
			scopeStack, delimStack = popMatchingDelim('[', i, int(t.End), scopes, match, scopeStack, delimStack)
			tokScopeID[i] = scopeStack[len(scopeStack)-1]
		case ';':
			for len(scopeStack) > 1 {
				popped := scopeStack[len(scopeStack)-1]
				scopeStack = scopeStack[:len(scopeStack)-1]
				scopes[popped].End = int(t.Start)
			}
			delimStack = delimStack[:0]
			tokScopeID[i] = scopeStack[0]
		default:
			tokScopeID[i] = curScope
		}
	}

	return ParenScopeIndex{
		Scopes:       scopes,
		TokScopeID:   tokScopeID,
		Match:        match,
		Depth:        depth,
		OpenDepthEnd: len(delimStack),
	}
}

func popMatchingDelim(
	want byte,
	closeIdx int,
	closeEnd int,
	scopes []Scope,
	match []int,
	scopeStack []int,
	delimStack []delimFrame,
) ([]int, []delimFrame) {
	for j, frame := range slices.Backward(delimStack) {
		if frame.ch != want {
			continue
		}

		// Close any '(' scopes discarded at or above j so scopeStack stays in
		// sync with delimStack on mismatched brackets such as [(a]).
		for rel, f := range slices.Backward(delimStack[j:]) {
			if f.ch != '(' || f.scopeID <= 0 {
				continue
			}
			scopes[f.scopeID].End = closeEnd
			if rel == 0 {
				scopes[f.scopeID].CloseIdx = closeIdx
			}
			if len(scopeStack) > 1 && scopeStack[len(scopeStack)-1] == f.scopeID {
				scopeStack = scopeStack[:len(scopeStack)-1]
			}
		}

		openIdx := frame.openIdx
		match[openIdx] = closeIdx
		match[closeIdx] = openIdx

		return scopeStack, delimStack[:j]
	}

	return scopeStack, delimStack
}

func isSpecialClauseCallKeyword(src string, tok syntax.Token) bool {
	if tok.Kind != syntax.TokenIdent {
		return false
	}

	txt := tok.Text(src)
	switch len(txt) {
	case 4:
		return strings.EqualFold(txt, "TRIM")
	case 7:
		return strings.EqualFold(txt, "EXTRACT")
	case 9:
		return strings.EqualFold(txt, "SUBSTRING")
	default:
		return false
	}
}

// CloseIdx returns the matching close token index for openIdx in O(1) time.
func (p *ParenScopeIndex) CloseIdx(openIdx int) (int, bool) {
	if p == nil || openIdx < 0 || openIdx >= len(p.Match) {
		return -1, false
	}
	closeIdx := p.Match[openIdx]
	if closeIdx <= openIdx {
		return -1, false
	}

	return closeIdx, true
}

// SkipBalanced returns the token index immediately following the closing
// delimiter that matches openIdx in O(1) time. If openIdx is an unclosed '('
// or '[', it returns len(p.Match). If openIdx is not an opener, it returns openIdx.
func (p *ParenScopeIndex) SkipBalanced(src string, nonTrivia []syntax.Token, openIdx int) int {
	if openIdx < 0 || openIdx >= len(nonTrivia) {
		return openIdx
	}
	t := nonTrivia[openIdx]
	if t.Kind != syntax.TokenPunct || int(t.End)-int(t.Start) != 1 {
		return openIdx
	}
	if src[t.Start] != '(' && src[t.Start] != '[' {
		return openIdx
	}

	if closeIdx, ok := p.CloseIdx(openIdx); ok {
		return closeIdx + 1
	}

	return len(nonTrivia)
}

// DepthAt returns the combined () + [] nesting depth before token i in O(1) time.
func (p *ParenScopeIndex) DepthAt(i int) int {
	if p == nil || i < 0 || i >= len(p.Depth) {
		return 0
	}

	return p.Depth[i]
}

// ScopeOf returns the enclosing Scope for token i in O(1) time.
func (p *ParenScopeIndex) ScopeOf(i int) Scope {
	if p == nil || i < 0 || i >= len(p.TokScopeID) {
		return Scope{}
	}

	return p.Scopes[p.TokScopeID[i]]
}

// EnclosingOpen returns the token index of the '(' that opened token i's
// lexical scope, or -1 at top level.
func (p *ParenScopeIndex) EnclosingOpen(i int) int {
	if p == nil || i < 0 || i >= len(p.TokScopeID) {
		return -1
	}

	return p.Scopes[p.TokScopeID[i]].OpenIdx
}
