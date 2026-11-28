package sqlir

import (
	"encoding/binary"
	"math/bits"
	"strings"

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
	if a == nil || len(a.Nodes) == 0 {
		return
	}

	hashes := make([]uint64, len(a.Nodes))
	for i := len(a.Nodes) - 1; i >= 0; i-- {
		id := intToUint32(i)
		n := a.Nodes[i]
		normFlags := n.Flags &^ cosmeticFlagMask

		h := mix64(merkleSeed ^ (uint64(n.Kind) << 16) ^ uint64(normFlags))

		if payload := normalizedNodePayload(a, id); payload != "" {
			h = mix64(h ^ hashString64(payload))
		}

		var arity uint64
		for c := n.FirstChild; c != InvalidNode; c = a.Nodes[c].NextSibling {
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
	n1 := a.Nodes[idx1]
	n2 := b.Nodes[idx2]

	if n1.Kind != n2.Kind {
		return false
	}

	if (n1.Flags &^ cosmeticFlagMask) != (n2.Flags &^ cosmeticFlagMask) {
		return false
	}

	if normalizedNodePayload(a, idx1) != normalizedNodePayload(b, idx2) {
		return false
	}

	c1 := n1.FirstChild
	c2 := n2.FirstChild
	for c1 != InvalidNode && c2 != InvalidNode {
		if !equalSubtreeExact(a, c1, b, c2) {
			return false
		}
		c1 = a.Nodes[c1].NextSibling
		c2 = b.Nodes[c2].NextSibling
	}

	return c1 == InvalidNode && c2 == InvalidNode
}

func normalizedNodePayload(a *FlatAST, id uint32) string {
	payload := a.Payload(id)
	if payload == "" {
		return ""
	}

	switch googlesql.ASTNodeKind(a.Nodes[id].Kind) {
	case googlesql.ASTNodeKindAstIdentifier:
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

func hashString64(s string) uint64 {
	h := uint64(len(s)) * merklePrime
	i := 0
	for i+8 <= len(s) {
		chunk := binary.LittleEndian.Uint64([]byte(s[i : i+8]))
		h = mix64(h ^ chunk)
		i += 8
	}

	if i < len(s) {
		var tail uint64
		for j := i; j < len(s); j++ {
			tail |= uint64(s[j]) << (8 * (j - i))
		}
		h = mix64(h ^ tail)
	}

	return h
}

func mix64(z uint64) uint64 {
	z = (z ^ (z >> 30)) * merkleMul1
	z = (z ^ (z >> 27)) * merkleMul2

	return z ^ (z >> 31)
}
