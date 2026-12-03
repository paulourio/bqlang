package sqlir

import (
	"math/bits"
	"strings"
	"unicode/utf8"

	"github.com/goccy/go-googlesql"
)

const cosmeticFlagMask = FlagParenthesized | FlagOuterJoin | FlagOrderAsc

const (
	merkleSeed  uint64 = 0x9e3779b97f4a7c15
	merkleMul1  uint64 = 0xbf58476d1ce4e5b9
	merkleMul2  uint64 = 0x94d049bb133111eb
	merklePrime uint64 = 0xd6e8feb86659fd93
)

func computeExprHashes(a *FlatAST) {
	if a == nil {
		return
	}

	nodes := a.Nodes
	if len(nodes) == 0 {
		return
	}

	aux := a.AuxPayloads
	strs := a.Strings
	hashes := make([]uint64, len(nodes))
	for i := len(nodes) - 1; i >= 0; i-- {
		n := nodes[i]
		normFlags := n.Flags &^ cosmeticFlagMask

		h := mix64(merkleSeed ^ (uint64(n.Kind) << 16) ^ uint64(normFlags) ^ (uint64(n.Reserved) << 32))

		if i < len(aux) {
			if sIdx := aux[i]; sIdx != 0 && int(sIdx) < len(strs) {
				if payload := strs[sIdx]; payload != "" {
					h = mix64(h ^ hashNormalizedPayload(a, intToUint32(i), googlesql.ASTNodeKind(n.Kind), payload))
				}
			}
		}

		var arity uint64
		for c := n.FirstChild; uint(c) < uint(len(nodes)) && uint(c) < uint(len(hashes)); c = nodes[c].NextSibling {
			arity++
			h = mix64(bits.RotateLeft64(h, 17) ^ hashes[c] ^ (arity * merklePrime))
		}

		hashes[i] = mix64(h ^ (arity * merkleMul1))
	}

	a.ExprHashes = hashes
}

// EqualSubtree reports whether subtrees idx1 and idx2 within a are structurally
// identical (ignoring byte spans and cosmetic flags such as outer parentheses,
// OUTER join keyword, and explicit ASC). It first checks ExprHashes in O(1)
// and then performs exact structural verification.
func EqualSubtree(a *FlatAST, idx1, idx2 uint32) bool {
	if idx1 == idx2 {
		return a != nil && int(idx1) < len(a.Nodes)
	}

	return EqualSubtreeAcross(a, idx1, a, idx2)
}

// EqualSubtreeAcross reports whether subtree idx1 in a and subtree idx2 in b
// are structurally identical (ignoring byte spans and cosmetic flags).
func EqualSubtreeAcross(a *FlatAST, idx1 uint32, b *FlatAST, idx2 uint32) bool {
	if a == nil || b == nil || int(idx1) >= len(a.Nodes) || int(idx2) >= len(b.Nodes) {
		return false
	}

	if len(a.ExprHashes) > int(idx1) && len(b.ExprHashes) > int(idx2) {
		if a.ExprHashes[idx1] != b.ExprHashes[idx2] {
			return false
		}
	}

	return equalSubtreeExact(a, idx1, b, idx2)
}

func equalSubtreeExact(a *FlatAST, idx1 uint32, b *FlatAST, idx2 uint32) bool {
	type nodePair struct {
		n1, n2 uint32
	}

	var inline [16]nodePair
	stack := append(inline[:0], nodePair{n1: idx1, n2: idx2})

	for len(stack) > 0 {
		p := stack[len(stack)-1]
		stack = stack[:len(stack)-1]

		n1 := a.Nodes[p.n1]
		n2 := b.Nodes[p.n2]

		if n1.Kind != n2.Kind || n1.Reserved != n2.Reserved {
			return false
		}

		if (n1.Flags &^ cosmeticFlagMask) != (n2.Flags &^ cosmeticFlagMask) {
			return false
		}

		if normalizedNodePayload(a, p.n1) != normalizedNodePayload(b, p.n2) {
			return false
		}

		c1 := n1.FirstChild
		c2 := n2.FirstChild
		for c1 != InvalidNode && c2 != InvalidNode {
			stack = append(stack, nodePair{n1: c1, n2: c2})
			c1 = a.Nodes[c1].NextSibling
			c2 = b.Nodes[c2].NextSibling
		}

		if c1 != InvalidNode || c2 != InvalidNode {
			return false
		}
	}

	return true
}

// isDotIdentRHS reports whether id is the RHS field identifier of an
// ASTDotIdentifier, where BigQuery JSON lax field access (j.Foo vs j.foo) is
// case-sensitive.
func isDotIdentRHS(a *FlatAST, id uint32) bool {
	p := a.Nodes[id].Parent

	return p != InvalidNode &&
		a.Kind(p) == googlesql.ASTNodeKindAstDotIdentifier &&
		a.Nodes[p].FirstChild != id
}

func normalizedNodePayload(a *FlatAST, id uint32) string {
	payload := a.Payload(id)
	if payload == "" {
		return ""
	}

	switch googlesql.ASTNodeKind(a.Nodes[id].Kind) {
	case googlesql.ASTNodeKindAstIdentifier:
		if isDotIdentRHS(a, id) {
			return payload
		}

		return strings.ToLower(payload)

	case googlesql.ASTNodeKindAstIntLiteral,
		googlesql.ASTNodeKindAstFloatLiteral,
		googlesql.ASTNodeKindAstBooleanLiteral,
		googlesql.ASTNodeKindAstNullLiteral:
		return lowerASCII(payload)

	case googlesql.ASTNodeKindAstStringLiteralComponent:
		return normalizeSimpleQuotedString(payload)

	case googlesql.ASTNodeKindAstBytesLiteralComponent:
		return normalizeSimpleQuotedBytes(payload)

	default:
		return payload
	}
}

func normalizeSimpleQuotedString(s string) string {
	if len(s) < 2 {
		return s
	}

	q := s[0]
	if (q != '\'' && q != '"') || s[len(s)-1] != q {
		return s
	}

	// Do not normalize triple-quoted literals without full multi-line semantics.
	if len(s) >= 6 && s[1] == q && s[2] == q {
		return s
	}

	inner, ok := unescapeGoogleSQL(s[1 : len(s)-1])
	if !ok {
		return s
	}

	return "s:" + inner
}

func normalizeSimpleQuotedBytes(s string) string {
	if len(s) < 3 || (s[0] != 'b' && s[0] != 'B') {
		return s
	}

	q := s[1]
	if (q != '\'' && q != '"') || s[len(s)-1] != q {
		return s
	}

	if len(s) >= 7 && s[2] == q && s[3] == q {
		return s
	}

	inner, ok := unescapeGoogleSQLBytes(s[2 : len(s)-1])
	if !ok {
		return s
	}

	return "b:" + inner
}

func lowerASCII(s string) string {
	hasUpper := false
	for i := range len(s) {
		if s[i] >= 'A' && s[i] <= 'Z' {
			hasUpper = true

			break
		}
	}

	if !hasUpper {
		return s
	}

	buf := make([]byte, len(s))
	for i := range len(s) {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}

		buf[i] = c
	}

	return string(buf)
}

const maxStackHashBuf = 64

func hashNormalizedPayload(a *FlatAST, id uint32, kind googlesql.ASTNodeKind, payload string) uint64 {
	switch kind {
	case googlesql.ASTNodeKindAstIdentifier:
		if isDotIdentRHS(a, id) {
			return hashString64(payload)
		}

		return hashFoldedASCII(payload, true)

	case googlesql.ASTNodeKindAstIntLiteral,
		googlesql.ASTNodeKindAstFloatLiteral,
		googlesql.ASTNodeKindAstBooleanLiteral,
		googlesql.ASTNodeKindAstNullLiteral:
		return hashFoldedASCII(payload, false)

	case googlesql.ASTNodeKindAstStringLiteralComponent:
		if inner, ok := unescapedSimpleQuotedStringFast(payload); ok {
			return hashPrefixed2String64('s', ':', inner)
		}

		return hashString64(normalizeSimpleQuotedString(payload))

	case googlesql.ASTNodeKindAstBytesLiteralComponent:
		if inner, ok := unescapedSimpleQuotedBytesFast(payload); ok {
			return hashPrefixed2String64('b', ':', inner)
		}

		return hashString64(normalizeSimpleQuotedBytes(payload))

	default:
		return hashString64(payload)
	}
}

func hashFoldedASCII(s string, rejectNonASCII bool) uint64 {
	if len(s) <= maxStackHashBuf {
		var buf [maxStackHashBuf]byte
		changed := false
		for i := range len(s) {
			c := s[i]
			if rejectNonASCII && c >= utf8.RuneSelf {
				return hashString64(strings.ToLower(s))
			}

			if c >= 'A' && c <= 'Z' {
				c += 'a' - 'A'
				changed = true
			}

			buf[i] = c
		}

		if !changed {
			return hashString64(s)
		}

		return hashBytes64(buf[:len(s)])
	}

	if rejectNonASCII {
		for i := range len(s) {
			if s[i] >= utf8.RuneSelf {
				return hashString64(strings.ToLower(s))
			}
		}
	}

	return hashString64(lowerASCII(s))
}

func unescapedSimpleQuotedStringFast(s string) (string, bool) {
	if len(s) < 2 {
		return "", false
	}

	q := s[0]
	if (q != '\'' && q != '"') || s[len(s)-1] != q {
		return "", false
	}

	if len(s) >= 6 && s[1] == q && s[2] == q {
		return "", false
	}

	inner := s[1 : len(s)-1]
	if strings.IndexByte(inner, '\\') >= 0 {
		return "", false
	}

	return inner, true
}

func unescapedSimpleQuotedBytesFast(s string) (string, bool) {
	if len(s) < 3 || (s[0] != 'b' && s[0] != 'B') {
		return "", false
	}

	q := s[1]
	if (q != '\'' && q != '"') || s[len(s)-1] != q {
		return "", false
	}

	if len(s) >= 7 && s[2] == q && s[3] == q {
		return "", false
	}

	inner := s[2 : len(s)-1]
	if strings.IndexByte(inner, '\\') >= 0 {
		return "", false
	}

	return inner, true
}

func hashPrefixed2String64(p0, p1 byte, s string) uint64 {
	h := uint64(2+len(s)) * merklePrime
	if len(s) < 6 {
		tail := uint64(p0) | uint64(p1)<<8
		for j := range len(s) {
			tail |= uint64(s[j]) << ((uint(j+2) * 8) & 63)
		}

		return mix64(h ^ tail)
	}

	chunk0 := uint64(p0) | uint64(p1)<<8 |
		uint64(s[0])<<16 | uint64(s[1])<<24 |
		uint64(s[2])<<32 | uint64(s[3])<<40 |
		uint64(s[4])<<48 | uint64(s[5])<<56
	h = mix64(h ^ chunk0)

	return hashStringBody64(h, s[6:])
}

func hashString64(s string) uint64 {
	return hashStringBody64(uint64(len(s))*merklePrime, s)
}

func hashStringBody64(h uint64, s string) uint64 {
	for len(s) >= 8 {
		chunk := uint64(s[0]) | uint64(s[1])<<8 | uint64(s[2])<<16 | uint64(s[3])<<24 |
			uint64(s[4])<<32 | uint64(s[5])<<40 | uint64(s[6])<<48 | uint64(s[7])<<56
		h = mix64(h ^ chunk)
		s = s[8:]
	}

	if len(s) > 0 {
		var tail uint64
		for j := range len(s) {
			tail |= uint64(s[j]) << ((uint(j) * 8) & 63)
		}

		h = mix64(h ^ tail)
	}

	return h
}

func hashBytes64(b []byte) uint64 {
	h := uint64(len(b)) * merklePrime
	for len(b) >= 8 {
		chunk := uint64(b[0]) | uint64(b[1])<<8 | uint64(b[2])<<16 | uint64(b[3])<<24 |
			uint64(b[4])<<32 | uint64(b[5])<<40 | uint64(b[6])<<48 | uint64(b[7])<<56
		h = mix64(h ^ chunk)
		b = b[8:]
	}

	if len(b) > 0 {
		var tail uint64
		for j := range b {
			tail |= uint64(b[j]) << ((uint(j) * 8) & 63)
		}

		h = mix64(h ^ tail)
	}

	return h
}

func mix64(x uint64) uint64 {
	x ^= x >> 30
	x *= merkleMul1
	x ^= x >> 27
	x *= merkleMul2
	x ^= x >> 31

	return x
}
