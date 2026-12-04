package analysis

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/paulourio/bqlang/internal/syntax"
)

func TestCursorInBacktick(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		src  string // | marks the cursor
		want bool
	}{
		{"inside a closed identifier", "SELECT `Ord|er` FROM t", true},
		{"right after the opening backtick", "SELECT `|Order` FROM t", true},
		{"inside an unclosed identifier", "SELECT `Ord|", true},
		{"at the end of an unclosed identifier", "SELECT d.`Ord|", true},
		{"right after the closing backtick", "SELECT `Order`| FROM t", false},
		{"before the opening backtick", "SELECT |`Order` FROM t", false},
		{"bare identifier", "SELECT Ord|er FROM t", false},
		{"after a backticked table", "SELECT * FROM `p.d.t` WH|", false},
		{"unclosed backtick before backticked table", "SELECT s.`| FROM `p.d.t` AS s", true},
		{"dotted unclosed backtick before backticked table", "SELECT `s.| FROM `p.d.t` AS s", true},
	}

	for _, c := range cases {
		off := strings.IndexByte(c.src, '|')
		src := c.src[:off] + c.src[off+1:]
		tokens, _ := syntax.ScanWithFlags(src)
		assert.Equal(t, c.want, cursorInBacktick(src, tokens, off), c.name)
	}
}
