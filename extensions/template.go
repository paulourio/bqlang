package extensions

import (
	"fmt"
	"strings"

	"github.com/paulourio/bqlang/extensions/ast"
)

// TemplateElement represents a parsed Jinja2 expression, block, or comment with source offsets.
type TemplateElement struct {
	// Start is the bytes offset location the template starts in the input.
	Start int
	// End is the bytes offset location the template ends in the input.
	End int
	// Image contains the literal parsed template token, with delimiters included.
	Image string
	// Kind specifies the template element type.
	Kind ast.Kind

	atLineBegin bool
	atLineEnd   bool
}

// ExtractTemplateElements parses input and extracts all top-level Jinja2 template elements.
func ExtractTemplateElements(input string) ([]*TemplateElement, error) {
	_, elems, err := extractAllFromSyntax(input)
	if err != nil {
		return nil, fmt.Errorf("ExtractTemplateElements: %w", err)
	}

	return elems, nil
}

// NewTemplateElement returns an initialized template element.
// The input is necessary to extract information about its surroundings.
func NewTemplateElement(
	kind ast.Kind, start, end int,
	img, input string,
) *TemplateElement {
	c := &TemplateElement{
		Start:       start,
		End:         end,
		Image:       img,
		Kind:        kind,
		atLineBegin: computeBeginsLine(input, start),
		atLineEnd:   endsLineAt(input, end),
	}

	return c
}

// AtLineBegin reports whether only horizontal whitespace precedes the element on its line.
func (t *TemplateElement) AtLineBegin() bool {
	return t.atLineBegin
}

// AtLineEnd reports whether only horizontal whitespace follows the element on its line.
func (t *TemplateElement) AtLineEnd() bool {
	return t.atLineEnd
}

func computeBeginsLine(input string, start int) bool {
	start = max(0, min(start, len(input)))
	i := start

	for i > 0 && input[i-1] != '\n' {
		i--
	}

	return strings.TrimSpace(input[i:start]) == ""
}
