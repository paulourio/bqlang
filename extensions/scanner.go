package extensions

import (
	"bytes"
	"unicode/utf8"

	"github.com/paulourio/bqlang/extensions/lexer"
	"github.com/paulourio/bqlang/extensions/token"
)

var (
	tokComment            = token.TokMap.Type("comment")
	tokSlash              = token.TokMap.Type("/")
	tokTemplateBlockStart = token.TokMap.Type("template_block_start")
	tokTemplateBlockEnd   = token.TokMap.Type("template_block_end")
	tokTemplateVarStart   = token.TokMap.Type("template_variable_start")
	tokTemplateVarEnd     = token.TokMap.Type("template_variable_end")
	tokRaw                = token.TokMap.Type("raw")
)

// extensionScanner wraps the generated gocc lexer to handle context-sensitive
// Jinja2 constructs that cannot be expressed in a stateless DFA:
//  1. Integer floor division (`//`) inside `{{ ... }}` and `{% ... %}` tags is
//     split into two `/` operator tokens instead of being lexed as a SQL `//`
//     line comment that swallows the closing delimiter.
//  2. The body of `{% raw %}...{% endraw %}` is skipped as opaque text up to
//     the matching `{%[-] endraw [-]%}` tag so literal Jinja2 syntax inside raw
//     blocks is never parsed as nested template elements.
type extensionScanner struct {
	src        []byte
	lex        *lexer.Lexer
	baseOffset int
	baseLine   int
	baseCol    int
	pending    []*token.Token
	inJinjaTag bool
	rawState   int
}

func newExtensionScanner(input string) *extensionScanner {
	src := []byte(input)

	return &extensionScanner{
		src:      src,
		lex:      lexer.NewLexer(src),
		baseLine: 1,
		baseCol:  1,
	}
}

func (s *extensionScanner) Scan() *token.Token {
	if len(s.pending) > 0 {
		tok := s.pending[0]
		s.pending = s.pending[1:]

		return tok
	}

	tok := s.lex.Scan()
	tok.Offset += s.baseOffset
	if tok.Line == 1 {
		tok.Column += s.baseCol - 1
	}
	tok.Line += s.baseLine - 1

	if s.inJinjaTag && tok.Type == tokComment && bytes.HasPrefix(tok.Lit, []byte("//")) {
		s.rawState = 0

		first := &token.Token{
			Type: tokSlash,
			Lit:  s.src[tok.Offset : tok.Offset+1],
			Pos:  tok.Pos,
		}
		secondPos := tok.Pos
		secondPos.Offset++
		secondPos.Column++
		second := &token.Token{
			Type: tokSlash,
			Lit:  s.src[secondPos.Offset : secondPos.Offset+1],
			Pos:  secondPos,
		}

		s.reanchor(tok.Offset+2, tok.Line, tok.Column+2)
		s.pending = append(s.pending, second)

		return first
	}

	switch tok.Type {
	case tokTemplateBlockStart, tokTemplateVarStart:
		s.inJinjaTag = true
	case tokTemplateBlockEnd, tokTemplateVarEnd:
		s.inJinjaTag = false
	default:
	}

	switch {
	case tok.Type == tokTemplateBlockStart:
		s.rawState = 1
	case s.rawState == 1 && tok.Type == tokRaw:
		s.rawState = 2
	case s.rawState == 2 && tok.Type == tokTemplateBlockEnd:
		s.rawState = 0
		s.skipRawBody(tok)
	default:
		s.rawState = 0
	}

	return tok
}

func (s *extensionScanner) skipRawBody(openEndTok *token.Token) {
	afterRaw := openEndTok.Offset + len(openEndTok.Lit)
	target := findEndRawTag(s.src, afterRaw)
	if target < 0 {
		target = len(s.src)
	}

	line, col := advancePos(s.src, afterRaw, target, openEndTok.Line, openEndTok.Column+len(openEndTok.Lit))
	s.reanchor(target, line, col)
}

func (s *extensionScanner) reanchor(offset, line, col int) {
	s.baseOffset = offset
	s.baseLine = line
	s.baseCol = col
	s.lex = lexer.NewLexer(s.src[offset:])
}

func findEndRawTag(src []byte, from int) int {
	for i := from; i+1 < len(src); i++ {
		if src[i] == '{' && src[i+1] == '%' && matchEndRawTagAt(src, i) {
			return i
		}
	}

	return -1
}

func matchEndRawTagAt(src []byte, start int) bool {
	j := start + 2
	if j < len(src) && src[j] == '-' {
		j++
	}

	j = skipJinjaSpace(src, j)
	if !bytes.HasPrefix(src[j:], []byte("endraw")) {
		return false
	}

	j = skipJinjaSpace(src, j+len("endraw"))
	if j < len(src) && src[j] == '-' {
		j++
	}

	return j+1 < len(src) && src[j] == '%' && src[j+1] == '}'
}

func skipJinjaSpace(src []byte, i int) int {
	for i < len(src) && isJinjaSpace(src[i]) {
		i++
	}

	return i
}

func isJinjaSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\r' || b == '\n' || b == '\f' || b == '\v'
}

func advancePos(src []byte, from, to, line, col int) (int, int) {
	for i := from; i < to; {
		r, size := utf8.DecodeRune(src[i:to])
		i += size

		switch r {
		case '\n':
			line++
			col = 1
		case '\r':
			col = 1
		case '\t':
			col += 4
		default:
			col++
		}
	}

	return line, col
}
