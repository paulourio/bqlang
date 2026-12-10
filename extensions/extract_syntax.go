package extensions

import (
	"fmt"
	"strings"

	"github.com/paulourio/bqlang/extensions/ast"
	"github.com/paulourio/bqlang/internal/syntax"
)

type jinjaBlockFrame struct {
	start   int
	opener  string
	closeKW string
	kind    ast.Kind
}

type syntaxExtractor struct {
	input  string
	tokens []syntax.Token
	comms  []*Comment
	elems  []*TemplateElement
	stack  []jinjaBlockFrame
}

// extractAllFromSyntax scans input once using internal/syntax and extracts
// top-level SQL/Jinja comments and balanced top-level Jinja template elements.
func extractAllFromSyntax(input string) ([]*Comment, []*TemplateElement, error) {
	if err := syntax.CheckSourceSize(len(input)); err != nil {
		return nil, nil, err
	}
	if strings.TrimSpace(input) == "" {
		return nil, nil, nil
	}

	tokens, flags := syntax.ScanWithFlags(input)
	if flags&(syntax.MaskHasComment|syntax.MaskHasJinja) == 0 {
		return nil, nil, nil
	}

	ex := &syntaxExtractor{input: input, tokens: tokens}

	for i := 0; i < len(tokens); i++ {
		next, err := ex.step(i)
		if err != nil {
			return ex.comms, nil, err
		}

		i = next
	}

	if len(ex.stack) > 0 {
		top := ex.stack[len(ex.stack)-1]

		return nil, nil, fmt.Errorf("%w: unclosed Jinja %q block at offset %d", ErrParseExtension, top.opener, top.start)
	}

	return ex.comms, ex.elems, nil
}

func (ex *syntaxExtractor) step(i int) (int, error) {
	tok := ex.tokens[i]

	switch tok.Kind {
	case syntax.TokenComment:
		return ex.handleSQLComment(i)
	case syntax.TokenJinjaComment:
		return i, ex.handleJinjaComment(tok)
	case syntax.TokenJinjaExprOpen:
		return ex.handleJinjaExpr(i)
	case syntax.TokenJinjaBlockOpen:
		return ex.handleJinjaBlock(i)
	case syntax.TokenJinjaRawBody:
		if tok.Unclosed {
			return i, fmt.Errorf("%w: unclosed Jinja raw block at offset %d", ErrParseExtension, int(tok.Start))
		}
	default:
		// Regular SQL tokens are ignored by extension extraction.
	}

	return i, nil
}

func (ex *syntaxExtractor) handleSQLComment(i int) (int, error) {
	tok := ex.tokens[i]
	if tok.Unclosed {
		return i, fmt.Errorf("%w: unclosed comment at offset %d", ErrParseExtension, int(tok.Start))
	}

	if len(ex.stack) > 0 {
		if isLineCommentToken(ex.input, tok) {
			if err := ex.processJinjaTagsInLineComment(tok); err != nil {
				return i, err
			}
		}

		return i, nil
	}

	end := int(tok.End)
	if isLineCommentToken(ex.input, tok) && i+1 < len(ex.tokens) && ex.tokens[i+1].Kind == syntax.TokenNewline {
		end = int(ex.tokens[i+1].End)
		i++
	}

	nc, err := NewComment(int(tok.Start), end, ex.input[tok.Start:end], ex.input)
	if err != nil {
		return i, err
	}

	ex.comms = append(ex.comms, nc)

	return i, nil
}

func (ex *syntaxExtractor) handleJinjaComment(tok syntax.Token) error {
	if tok.Unclosed {
		return fmt.Errorf("%w: unclosed Jinja comment at offset %d", ErrParseExtension, int(tok.Start))
	}

	if len(ex.stack) > 0 {
		return nil
	}

	img := ex.input[tok.Start:tok.End]

	nc, err := NewComment(int(tok.Start), int(tok.End), img, ex.input)
	if err != nil {
		return err
	}

	ex.comms = append(ex.comms, nc)
	ex.elems = append(ex.elems, NewTemplateElement(ast.TemplateComment, int(tok.Start), int(tok.End), img, ex.input))

	return nil
}

func (ex *syntaxExtractor) handleJinjaExpr(openIdx int) (int, error) {
	endIdx, err := scanJinjaExprEnd(ex.tokens, openIdx)
	if err != nil {
		return openIdx, err
	}

	if len(ex.stack) == 0 {
		start, end := int(ex.tokens[openIdx].Start), int(ex.tokens[endIdx].End)
		ex.elems = append(ex.elems, NewTemplateElement(ast.TemplateVariable, start, end, ex.input[start:end], ex.input))
	}

	return endIdx, nil
}

func (ex *syntaxExtractor) handleJinjaBlock(openIdx int) (int, error) {
	endIdx, kw, hasAssign, err := scanJinjaBlockTag(ex.input, ex.tokens, openIdx)
	if err != nil {
		return openIdx, err
	}

	tagStart, tagEnd := int(ex.tokens[openIdx].Start), int(ex.tokens[endIdx].End)
	if err := ex.applyJinjaBlockTag(kw, hasAssign, tagStart, tagEnd); err != nil {
		return endIdx, err
	}

	return endIdx, nil
}

func (ex *syntaxExtractor) processJinjaTagsInLineComment(tok syntax.Token) error {
	limit := int(tok.End)
	if !strings.Contains(ex.input[tok.Start:limit], "{%") {
		return nil
	}

	pos := int(tok.Start) + 1
	if ex.input[tok.Start] != '#' {
		pos++
	}

	for pos < limit {
		if ex.input[pos] != '{' || pos+1 >= limit {
			pos++

			continue
		}

		nextPos, done, err := ex.stepLineCommentJinja(pos, limit)
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		pos = nextPos
	}

	return nil
}

func (ex *syntaxExtractor) stepLineCommentJinja(pos, limit int) (nextPos int, done bool, err error) {
	switch ex.input[pos+1] {
	case '#':
		closeRel := strings.Index(ex.input[pos+2:limit], "#}")
		if closeRel < 0 {
			return pos, true, nil
		}

		return pos + 2 + closeRel + 2, false, nil
	case '{':
		sub := syntax.Scan(ex.input[pos:limit])
		endIdx, err := scanJinjaExprEnd(sub, 0)
		if err != nil {
			return pos, true, fmt.Errorf("%w: unclosed Jinja expression at offset %d", ErrParseExtension, pos)
		}

		return pos + int(sub[endIdx].End), false, nil
	case '%':
		sub := syntax.Scan(ex.input[pos:limit])
		endIdx, kw, hasAssign, err := scanJinjaBlockTag(ex.input[pos:limit], sub, 0)
		if err != nil {
			return pos, true, fmt.Errorf("%w: invalid Jinja block tag at offset %d", ErrParseExtension, pos)
		}
		tagEnd := pos + int(sub[endIdx].End)
		if err := ex.applyJinjaBlockTag(kw, hasAssign, pos, tagEnd); err != nil {
			return tagEnd, true, err
		}

		return tagEnd, false, nil
	default:
		return pos + 1, false, nil
	}
}

func isLineCommentToken(input string, tok syntax.Token) bool {
	if int(tok.Start) >= int(tok.End) || int(tok.Start) < 0 || int(tok.End) > len(input) {
		return false
	}

	img := input[tok.Start:tok.End]

	return img[0] == '#' || strings.HasPrefix(img, "--") || strings.HasPrefix(img, "//")
}

func scanJinjaExprEnd(tokens []syntax.Token, openIdx int) (int, error) {
	openStart := int(tokens[openIdx].Start)

	for i := openIdx + 1; i < len(tokens); i++ {
		tok := tokens[i]
		if tok.Kind == syntax.TokenJinjaExprClose {
			return i, nil
		}

		if tok.Unclosed || tok.Mode != syntax.ModeJinjaExpr {
			return 0, fmt.Errorf("%w: unclosed Jinja expression at offset %d", ErrParseExtension, openStart)
		}
	}

	return 0, fmt.Errorf("%w: unclosed Jinja expression at offset %d", ErrParseExtension, openStart)
}

func scanJinjaBlockTag(input string, tokens []syntax.Token, openIdx int) (endIdx int, kw string, hasAssign bool, err error) {
	openStart := int(tokens[openIdx].Start)
	depth := 0

	for i := openIdx + 1; i < len(tokens); i++ {
		tok := tokens[i]
		if tok.Kind == syntax.TokenJinjaBlockClose {
			if kw == "" {
				return 0, "", false, fmt.Errorf("%w: empty Jinja block tag at offset %d", ErrParseExtension, openStart)
			}

			return i, kw, hasAssign, nil
		}

		if tok.Unclosed || tok.Mode != syntax.ModeJinjaTag {
			return 0, "", false, fmt.Errorf("%w: unclosed Jinja block tag at offset %d", ErrParseExtension, openStart)
		}

		kw, depth, hasAssign = updateBlockTagHeader(input, tok, kw, depth, hasAssign)
	}

	return 0, "", false, fmt.Errorf("%w: unclosed Jinja block tag at offset %d", ErrParseExtension, openStart)
}

func updateBlockTagHeader(
	input string,
	tok syntax.Token,
	kw string,
	depth int,
	hasAssign bool,
) (nextKW string, nextDepth int, nextAssign bool) {
	nextKW, nextDepth, nextAssign = kw, depth, hasAssign

	switch tok.Kind {
	case syntax.TokenJinjaTagKeyword, syntax.TokenJinjaIdent, syntax.TokenJinjaKeyword:
		if nextKW == "" {
			nextKW = strings.ToLower(tok.Text(input))
		}
	case syntax.TokenJinjaPunct:
		nextDepth = updateBracketDepth(depth, tok.Text(input))
	case syntax.TokenJinjaOperator:
		if depth == 0 && tok.Text(input) == "=" {
			nextAssign = true
		}
	default:
	}

	return nextKW, nextDepth, nextAssign
}

func updateBracketDepth(depth int, text string) int {
	switch text {
	case "(", "[", "{":
		return depth + 1
	case ")", "]", "}":
		if depth > 0 {
			return depth - 1
		}
	default:
	}

	return depth
}

func (ex *syntaxExtractor) applyJinjaBlockTag(kw string, hasAssign bool, tagStart, tagEnd int) error {
	if frame, isOpener := jinjaBlockOpener(kw, hasAssign, tagStart); isOpener {
		ex.stack = append(ex.stack, frame)

		return nil
	}

	if isJinjaBranchTag(kw) {
		return ex.validateBranchTag(kw, tagStart)
	}

	if isJinjaBlockCloser(kw) {
		return ex.closeBlockTag(kw, tagStart, tagEnd)
	}

	if kind, isStandalone := jinjaStandaloneTagKind(kw, hasAssign); isStandalone {
		if len(ex.stack) == 0 {
			ex.elems = append(ex.elems, NewTemplateElement(kind, tagStart, tagEnd, ex.input[tagStart:tagEnd], ex.input))
		}

		return nil
	}

	return fmt.Errorf("%w: unrecognized Jinja tag %q at offset %d", ErrParseExtension, kw, tagStart)
}

func isJinjaBranchTag(kw string) bool {
	return kw == "elif" || kw == "else" || kw == "pluralize"
}

func (ex *syntaxExtractor) validateBranchTag(kw string, tagStart int) error {
	if len(ex.stack) == 0 {
		return fmt.Errorf("%w: unexpected %q tag at offset %d", ErrParseExtension, kw, tagStart)
	}

	opener := ex.stack[len(ex.stack)-1].opener
	switch kw {
	case "elif":
		if opener == "if" {
			return nil
		}
	case "else":
		if opener == "if" || opener == "for" {
			return nil
		}
	case "pluralize":
		if opener == "trans" {
			return nil
		}
	}

	return fmt.Errorf("%w: unexpected %q tag inside %q block at offset %d", ErrParseExtension, kw, opener, tagStart)
}

func (ex *syntaxExtractor) closeBlockTag(kw string, tagStart, tagEnd int) error {
	if len(ex.stack) == 0 || ex.stack[len(ex.stack)-1].closeKW != kw {
		return fmt.Errorf("%w: unexpected closing tag %q at offset %d", ErrParseExtension, kw, tagStart)
	}

	frame := ex.stack[len(ex.stack)-1]
	ex.stack = ex.stack[:len(ex.stack)-1]

	if len(ex.stack) == 0 {
		ex.elems = append(ex.elems, NewTemplateElement(frame.kind, frame.start, tagEnd, ex.input[frame.start:tagEnd], ex.input))
	}

	return nil
}

func jinjaBlockOpener(kw string, hasAssign bool, start int) (jinjaBlockFrame, bool) {
	switch kw {
	case "if":
		return jinjaBlockFrame{start: start, opener: "if", closeKW: "endif", kind: ast.TemplateIfBlock}, true
	case "for":
		return jinjaBlockFrame{start: start, opener: "for", closeKW: "endfor", kind: ast.TemplateForBlock}, true
	case "set":
		if !hasAssign {
			return jinjaBlockFrame{start: start, opener: "set", closeKW: "endset", kind: ast.TemplateSetBlock}, true
		}
	case "macro":
		return jinjaBlockFrame{start: start, opener: "macro", closeKW: "endmacro", kind: ast.TemplateMacroBlock}, true
	case "call":
		return jinjaBlockFrame{start: start, opener: "call", closeKW: "endcall", kind: ast.TemplateCallBlock}, true
	case "raw":
		return jinjaBlockFrame{start: start, opener: "raw", closeKW: "endraw", kind: ast.TemplateRawBlock}, true
	case "with":
		return jinjaBlockFrame{start: start, opener: "with", closeKW: "endwith", kind: ast.TemplateCallBlock}, true
	case "block":
		return jinjaBlockFrame{start: start, opener: "block", closeKW: "endblock", kind: ast.TemplateCallBlock}, true
	case "filter":
		return jinjaBlockFrame{start: start, opener: "filter", closeKW: "endfilter", kind: ast.TemplateCallBlock}, true
	case "autoescape":
		return jinjaBlockFrame{start: start, opener: "autoescape", closeKW: "endautoescape", kind: ast.TemplateCallBlock}, true
	case "trans":
		return jinjaBlockFrame{start: start, opener: "trans", closeKW: "endtrans", kind: ast.TemplateCallBlock}, true
	case "materialization":
		return jinjaBlockFrame{start: start, opener: "materialization", closeKW: "endmaterialization", kind: ast.TemplateCallBlock}, true
	case "snapshot":
		return jinjaBlockFrame{start: start, opener: "snapshot", closeKW: "endsnapshot", kind: ast.TemplateCallBlock}, true
	case "test":
		return jinjaBlockFrame{start: start, opener: "test", closeKW: "endtest", kind: ast.TemplateCallBlock}, true
	case "docs":
		return jinjaBlockFrame{start: start, opener: "docs", closeKW: "enddocs", kind: ast.TemplateCallBlock}, true
	default:
	}

	return jinjaBlockFrame{}, false
}

func isJinjaBlockCloser(kw string) bool {
	switch kw {
	case "endif", "endfor", "endset", "endmacro", "endcall", "endraw",
		"endwith", "endblock", "endfilter", "endautoescape", "endtrans",
		"endmaterialization", "endsnapshot", "endtest", "enddocs":
		return true
	default:
		return false
	}
}

func jinjaStandaloneTagKind(kw string, hasAssign bool) (ast.Kind, bool) {
	switch kw {
	case "set":
		if hasAssign {
			return ast.TemplateSetBlock, true
		}
	case "do", "import", "from", "include", "extends", "break", "continue", "print", "debug":
		return ast.TemplateDoBlock, true
	default:
	}

	return ast.UnknownKind, false
}
