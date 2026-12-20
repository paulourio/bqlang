// Package sqlspan reports where comments, quoted literals and top-level
// statements lie in BigQuery SQL that may contain Jinja templates. It uses the
// scanner and statement splitter of the bqlang language server, so its
// statement bounds equal the bqpls/statements reply for the same text.
package sqlspan

import (
	"errors"
	"fmt"

	"github.com/paulourio/bqlang/internal/syntax"
)

// Limits on the text Scan accepts. They keep its peak memory under about
// 200 MB whatever the text holds; a hand-written script of MaxBytes needs
// about 40 MB besides the text.
const (
	// MaxBytes is the longest text: 16 MiB, the language server's document
	// limit (analysis.MaxDocumentBytes) and bqui's query file limit.
	MaxBytes = 16 << 20
	// MaxTokens is the most lexical tokens, white space and punctuation
	// included. A hand-written script of MaxBytes has about 3 million.
	MaxTokens = 1 << 22
	// MaxStatements is the most semicolons outside literals and comments.
	// Each can end a statement, so Scan counts them all, including empty and
	// nested statements.
	MaxStatements = 1 << 19
)

// ErrTooLarge is the error Scan wraps when src passes one of its limits.
var ErrTooLarge = errors.New("sqlspan: SQL text too large")

// Kind classifies a Span.
type Kind uint8

const (
	// Comment is a SQL comment (--, #, //, /* */) or a Jinja comment ({# #}),
	// -- bqlang: directive comments included.
	Comment Kind = iota + 1
	// Literal is a string or bytes literal in any quoting ('', "", ''' ''',
	// """ """, with r, b, rb or br prefixes), or a string literal inside a
	// Jinja expression ({{ }}) or tag ({% %}).
	Literal
	// QuotedIdent is a backtick-quoted identifier.
	QuotedIdent
	// JinjaRaw is the verbatim body of {% raw %} ... {% endraw %}.
	JinjaRaw
	// Statement is a top-level statement.
	Statement
)

// String returns "comment", "literal", "quoted_ident", "jinja_raw" or
// "statement", and "unknown" for any other value.
func (k Kind) String() string {
	switch k {
	case Comment:
		return "comment"
	case Literal:
		return "literal"
	case QuotedIdent:
		return "quoted_ident"
	case JinjaRaw:
		return "jinja_raw"
	case Statement:
		return "statement"
	default:
		return "unknown"
	}
}

// Span is the half-open byte range [Start, End) of src.
type Span struct {
	Start int
	End   int
	Kind  Kind
	// Unclosed reports a comment, literal, quoted identifier or raw body that
	// reached its end without its closing delimiter. Always false for Statement.
	Unclosed bool
}

// Layout holds the spans Scan found, each slice in source order.
type Layout struct {
	// Tokens holds every Comment, Literal, QuotedIdent and JinjaRaw span.
	// They never overlap.
	Tokens []Span
	// Statements holds the top-level statements. They never overlap.
	Statements []Span
}

// Scan scans src. It returns an error that wraps ErrTooLarge and names the
// limit when src passes MaxBytes, MaxTokens or MaxStatements, and an empty
// Layout for empty src. It is safe for concurrent use.
//
// Offsets are bytes into src. Line comments end before their line break. A
// single- or double-quoted literal or a backtick identifier without its
// closing quote ends before the line break, with Unclosed set. An unclosed
// triple-quoted literal, block comment, Jinja comment or raw body runs to the
// end of src. Statements run from their first to their last token that is not
// a comment or white space, without the terminating ';'; empty statements are
// left out.
func Scan(src string) (Layout, error) {
	if len(src) > MaxBytes {
		return Layout{}, fmt.Errorf("%w: %d bytes, limit is %d", ErrTooLarge, len(src), MaxBytes)
	}

	if src == "" {
		return Layout{}, nil
	}

	numTokens, numSpans, err := count(src)
	if err != nil {
		return Layout{}, err
	}

	tokens, _ := syntax.ScanWithFlagsSized(src, numTokens)

	var lay Layout
	if numSpans > 0 {
		lay.Tokens = make([]Span, 0, numSpans)
		for _, t := range tokens {
			if k := tokenKind(t.Kind); k != 0 {
				lay.Tokens = append(lay.Tokens, Span{Start: int(t.Start), End: int(t.End), Kind: k, Unclosed: t.Unclosed})
			}
		}
	}

	if bounds := syntax.StatementBounds(src, tokens); len(bounds) > 0 {
		lay.Statements = make([]Span, len(bounds))
		for i, b := range bounds {
			lay.Statements[i] = Span{Start: b[0], End: b[1], Kind: Statement}
		}
	}

	return lay, nil
}

// count counts the tokens of src and those Scan reports, and checks
// MaxTokens and MaxStatements before Scan allocates anything.
func count(src string) (numTokens, numSpans int, err error) {
	numSemicolons := 0
	for c := syntax.NewCursor(src); ; {
		t, ok := c.Next()
		if !ok {
			return numTokens, numSpans, nil
		}

		numTokens++
		if numTokens > MaxTokens {
			return 0, 0, fmt.Errorf("%w: more than %d tokens", ErrTooLarge, MaxTokens)
		}

		if tokenKind(t.Kind) != 0 {
			numSpans++
		} else if t.Kind == syntax.TokenPunct && t.Mode == syntax.ModeSQL && src[t.Start] == ';' {
			numSemicolons++
			if numSemicolons > MaxStatements {
				return 0, 0, fmt.Errorf("%w: more than %d semicolons", ErrTooLarge, MaxStatements)
			}
		}
	}
}

func tokenKind(k syntax.TokenKind) Kind {
	switch k {
	case syntax.TokenComment, syntax.TokenJinjaComment:
		return Comment
	case syntax.TokenString, syntax.TokenBytes, syntax.TokenJinjaString:
		return Literal
	case syntax.TokenBacktickIdent:
		return QuotedIdent
	case syntax.TokenJinjaRawBody:
		return JinjaRaw
	default:
		return 0
	}
}
