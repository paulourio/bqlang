package extensions

import (
	"fmt"
	"sort"
	"strings"
)

// Comment represents an extracted SQL or Jinja2 comment and its line-context flags.
type Comment struct {
	// Start is the bytes offset location the comment starts in the input.
	Start int
	// End is the bytes offset location the comment ends in the input.
	End int
	// Image contains the literal parsed comment token, with symbols included.
	Image string
	// Kind specifies the comment type.
	Kind CommentKind

	multiline   bool
	atLineBegin bool
	atLineEnd   bool
	mustEndLine bool
}

// CommentKind classifies comment delimiter syntax.
type CommentKind int

// Supported SQL and Jinja2 comment delimiter kinds.
const (
	SlashStar     CommentKind = iota + 1 // "/* ... */"
	DoubleSlash                          // "// ...\n"
	DoubleDash                           // "-- ...\n"
	Pound                                // "# ...\n"
	Jinja2Comment                        // "{# ... #}"
)

func (k CommentKind) String() string {
	switch k {
	case SlashStar:
		return "SLASH_STAR"
	case DoubleSlash:
		return "DOUBLE_SLASH"
	case DoubleDash:
		return "DOUBLE_DASH"
	case Pound:
		return "POUND"
	case Jinja2Comment:
		return "JINJA2_COMMENT"
	}

	panic(fmt.Sprintf("unexpected comment kind: %d", int(k)))
}

// ExtractAll parses input once and extracts both top-level comments and
// top-level Jinja2 template elements.
func ExtractAll(input string) ([]*Comment, []*TemplateElement, error) {
	comms, elems, err := extractAllFromSyntax(input)
	if err != nil {
		return comms, nil, fmt.Errorf("ExtractAll: %w", err)
	}

	return comms, elems, nil
}

// ExtractComments parses input and extracts all top-level SQL and Jinja2 comments.
func ExtractComments(input string) ([]*Comment, error) {
	comms, _, err := extractAllFromSyntax(input)
	if err != nil {
		return comms, fmt.Errorf("ExtractComments: %w", err)
	}

	return comms, nil
}

// EraseComments returns script without comments without changing any of token
// positions. Comments are replaced by whitespace.
func EraseComments(script string, comments []*Comment) string {
	if len(comments) == 0 {
		return script
	}

	buf := []byte(script)

	for _, c := range comments {
		start := max(0, min(c.Start, len(buf)))
		end := max(0, min(c.End, len(buf)))

		for i := start; i < end; i++ {
			if buf[i] != '\n' && buf[i] != '\r' {
				buf[i] = ' '
			}
		}
	}

	return string(buf)
}

// SplitComments separates the comments into two parts, where the left-hand side
// slice contains all elements with start pos less or equal than the
// requested pos, and the right-hand side slice contains the remaining
// elements.
func SplitComments(comments []*Comment, pos int) ([]*Comment, []*Comment) {
	i := sort.Search(len(comments), func(j int) bool {
		return comments[j].Start > pos
	})

	if i == 0 {
		return nil, comments
	}

	if i == len(comments) {
		return comments, nil
	}

	return comments[:i], comments[i:]
}

// NewComment returns an initialized comment. The input is necessary
// to extract information about its surroundings.
func NewComment(start, end int, img, input string) (*Comment, error) {
	c := &Comment{
		Start: start,
		End:   end,
		Image: img,
	}

	if err := c.update(input); err != nil {
		return nil, fmt.Errorf("NewComment: %w", err)
	}

	return c, nil
}

// AtLineBegin reports whether only whitespace precedes the comment on its line.
func (c *Comment) AtLineBegin() bool {
	return c.atLineBegin
}

// AtLineEnd reports whether only whitespace follows the comment on its line.
func (c *Comment) AtLineEnd() bool {
	return c.atLineEnd
}

// MustEndLine reports whether the comment syntax requires a trailing line break.
func (c *Comment) MustEndLine() bool {
	return c.mustEndLine
}

// IsOneline returns whether the comment occupies its own single line.
func (c *Comment) IsOneline() bool {
	return c.AtLineBegin() && c.AtLineEnd() && !c.IsMultiline()
}

// IsMultiline reports whether the comment spans multiple lines.
func (c *Comment) IsMultiline() bool {
	return c.multiline
}

func (c *Comment) String() string {
	return fmt.Sprintf("Comment[Start=%d]", c.Start)
}

func (c *Comment) update(input string) error {
	if err := c.updateKind(); err != nil {
		return err
	}

	c.updateType(input)

	return nil
}

func (c *Comment) updateKind() error {
	if len(c.Image) == 0 {
		return ErrInvalidComment
	}

	if c.Image[0] == '#' {
		c.Kind = Pound
		c.mustEndLine = true

		return nil
	}

	if len(c.Image) < 2 {
		return ErrInvalidComment
	}

	switch c.Image[:2] {
	case "//":
		c.Kind = DoubleSlash
		c.mustEndLine = true
	case "--":
		c.Kind = DoubleDash
		c.mustEndLine = true
	case "/*":
		c.Kind = SlashStar
		c.mustEndLine = false
	case "{#":
		c.Kind = Jinja2Comment
		c.mustEndLine = false
	default:
		return ErrInvalidComment
	}

	return nil
}

func (c *Comment) updateType(input string) {
	c.multiline = c.containsLineBreaks()
	c.atLineBegin = c.beginsLine(input)
	c.atLineEnd = c.endsLine(input)
}

func (c *Comment) containsLineBreaks() bool {
	if c.Kind == SlashStar || c.Kind == Jinja2Comment {
		return strings.ContainsAny(c.Image, "\r\n")
	}

	return false
}

// beginsLine scans the bytes before the comment until a line break or
// the start of the input to check whether the comment starts a line.
func (c *Comment) beginsLine(input string) bool {
	return beginsLineAt(input, c.Start)
}

func beginsLineAt(input string, start int) bool {
	start = max(0, min(start, len(input)))
	i := start

	for i > 0 && input[i-1] != '\n' && input[i-1] != '\r' {
		i--
	}

	return strings.TrimSpace(input[i:start]) == ""
}

// endsLine scans the bytes after the comment until a line break or
// the end of the input to check whether the comment ends a line.
func (c *Comment) endsLine(input string) bool {
	switch c.Kind {
	case DoubleSlash, DoubleDash, Pound:
		return true
	case SlashStar, Jinja2Comment:
		return endsLineAt(input, c.End)
	}

	panic(fmt.Sprintf("unknown comment kind: %d", int(c.Kind)))
}

func endsLineAt(input string, end int) bool {
	end = max(0, min(end, len(input)))
	i := end

	for i < len(input) && input[i] != '\n' && input[i] != '\r' {
		i++
	}

	return strings.TrimSpace(input[end:i]) == ""
}
