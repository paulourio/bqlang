// Package sqlspan reports where comments, quoted literals and top-level
// statements lie in BigQuery SQL that may contain Jinja templates. It uses the
// scanner and statement splitter of the bqlang language server, so its
// statement bounds equal the bqpls/statements reply for the same text, for
// any text within MaxBytes.
package sqlspan

import (
	"errors"
	"fmt"

	"github.com/paulourio/bqlang/internal/syntax"
)

// MaxBytes is the longest text Scan accepts: 16 MiB, the language server's
// document limit (analysis.MaxDocumentBytes) and bqui's query file limit.
// Scan's memory grows with the number of tokens and spans, which MaxBytes
// bounds: at most 24 bytes per byte of text, 384 MB at MaxBytes, for text
// made of one-byte tokens. A hand-written script of MaxBytes needs about
// 40 MB and a generated INSERT dump 85 to 175 MB.
const MaxBytes = 16 << 20

// ErrTooLarge is the error Scan wraps when src is longer than MaxBytes.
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
// limit when src is longer than MaxBytes, and an empty Layout for empty src. It is safe for concurrent use.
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

	numTokens, numSpans, numStatementEnds := count(src)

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

	// Every statement but the last ends at a semicolon after its content.
	lay.Statements = make([]Span, 0, numStatementEnds+1)
	syntax.EachStatementBound(src, tokens, func(start, end int) {
		lay.Statements = append(lay.Statements, Span{Start: start, End: end, Kind: Statement})
	})
	if len(lay.Statements) == 0 {
		lay.Statements = nil
	}

	return lay, nil
}

// count counts the tokens of src, those Scan reports, and the SQL
// semicolons that follow content (a token other than white space, a comment
// or a semicolon) since the previous one, so Scan can allocate each slice
// once. A statement ends only at such a semicolon or at the end of src, so
// numStatementEnds+1 bounds the statements, at one per two bytes.
func count(src string) (numTokens, numSpans, numStatementEnds int) {
	content := false
	for c := syntax.NewCursor(src); ; {
		t, ok := c.Next()
		if !ok {
			return numTokens, numSpans, numStatementEnds
		}

		numTokens++
		if tokenKind(t.Kind) != 0 {
			numSpans++
		}

		switch {
		case t.Kind == syntax.TokenPunct && t.Mode == syntax.ModeSQL && src[t.Start] == ';':
			if content {
				numStatementEnds++
				content = false
			}
		case !t.IsTrivia():
			content = true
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
