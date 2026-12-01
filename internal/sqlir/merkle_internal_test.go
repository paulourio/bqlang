package sqlir

import (
	"strings"
	"testing"

	"github.com/goccy/go-googlesql"
	"github.com/stretchr/testify/assert"
)

func TestHashNormalizedPayloadMatchesStringPath(t *testing.T) {
	t.Parallel()

	longIdent := strings.Repeat("AbCdEfGh", 12)
	samples := []struct {
		kind    googlesql.ASTNodeKind
		payload string
	}{
		{googlesql.ASTNodeKindAstIdentifier, "Users"},
		{googlesql.ASTNodeKindAstIdentifier, "users"},
		{googlesql.ASTNodeKindAstIdentifier, longIdent},
		{googlesql.ASTNodeKindAstIdentifier, "Üser"},
		{googlesql.ASTNodeKindAstIntLiteral, "0xABCD"},
		{googlesql.ASTNodeKindAstFloatLiteral, "1.5E+10"},
		{googlesql.ASTNodeKindAstBooleanLiteral, "TRUE"},
		{googlesql.ASTNodeKindAstNullLiteral, "NULL"},
		{googlesql.ASTNodeKindAstStringLiteralComponent, `'hello'`},
		{googlesql.ASTNodeKindAstStringLiteralComponent, `"hello world 0123456789"`},
		{googlesql.ASTNodeKindAstStringLiteralComponent, `'a\nb'`},
		{googlesql.ASTNodeKindAstStringLiteralComponent, `'''triple'''`},
		{googlesql.ASTNodeKindAstBytesLiteralComponent, `b'abc'`},
		{googlesql.ASTNodeKindAstBytesLiteralComponent, `B"hello world bytes"`},
		{googlesql.ASTNodeKindAstBytesLiteralComponent, `b'a\nb'`},
		{googlesql.ASTNodeKindAstBytesLiteralComponent, `b'''triple'''`},
	}

	for _, tc := range samples {
		a := &FlatAST{
			Nodes:       []FlatASTNode{{Kind: kindToUint16(tc.kind), Parent: InvalidNode}},
			AuxPayloads: []uint32{1},
			Strings:     []string{"", tc.payload},
		}
		got := hashNormalizedPayload(a, 0, tc.kind, tc.payload)
		want := hashString64(normalizedNodePayload(a, 0))
		assert.Equal(t, want, got, "kind=%v payload=%q", tc.kind, tc.payload)
	}

	// Verify ASTDotIdentifier RHS preserves case in hashNormalizedPayload too.
	dotAST := &FlatAST{
		Nodes: []FlatASTNode{
			{Kind: kindToUint16(googlesql.ASTNodeKindAstDotIdentifier), Parent: InvalidNode, FirstChild: 1},
			{Kind: kindToUint16(googlesql.ASTNodeKindAstIdentifier), Parent: 0, NextSibling: 2},
			{Kind: kindToUint16(googlesql.ASTNodeKindAstIdentifier), Parent: 0, NextSibling: InvalidNode},
		},
		AuxPayloads: []uint32{0, 1, 2},
		Strings:     []string{"", "j", "Foo"},
	}
	assert.Equal(
		t,
		hashString64("Foo"),
		hashNormalizedPayload(dotAST, 2, googlesql.ASTNodeKindAstIdentifier, "Foo"),
		"ASTDotIdentifier RHS must preserve case",
	)
}
