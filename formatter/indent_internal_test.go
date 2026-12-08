package formatter

import (
	"math/rand/v2"
	"strings"
	"testing"
	"text/tabwriter"
)

func testIndentCodec(minRun int) indentCodec {
	return newFormatSentinels("", minRun).indent
}

func marker(c indentCodec, n int) string {
	var b strings.Builder

	c.writeSpaces(&b, n)

	return b.String()
}

func TestIndentCodecRoundTrip(t *testing.T) {
	t.Parallel()

	c := testIndentCodec(1)

	for _, n := range []int{1, 2, 15, 16, 255, 4096, indentMarkerMax, indentMarkerMax + 1, 3*indentMarkerMax + 7} {
		m := marker(c, n)
		if !strings.HasPrefix(m, c.head) || len(m)%c.markerLen() != 0 {
			t.Fatalf("n=%d: %q is not a run of markers", n, m)
		}

		s := "é" + m + "x\n" + m
		plain := "é" + strings.Repeat(" ", n) + "x\n" + strings.Repeat(" ", n)

		if got := c.expand(s); got != plain {
			t.Fatalf("n=%d: expand gives %d bytes, want %d", n, len(got), len(plain))
		}

		if got, want := c.width(s), len(plain); got != want {
			t.Fatalf("n=%d: width %d, want %d", n, got, want)
		}

		if !c.endsWithMarker(s) || c.endsWithMarker(s+"x") {
			t.Fatalf("n=%d: endsWithMarker misreads the end of %q", n, s)
		}
	}

	// Runs shorter than minRun stay spaces.
	if got := marker(testIndentCodec(8), 7); got != "       " {
		t.Fatalf("a run under minRun gives %q", got)
	}

	// Text that resembles a marker without being one is left alone.
	m := marker(c, 10)
	for _, s := range []string{"\x1f", "a\x1f", m[:len(m)-1], strings.Replace(m, "a", "g", 1), m[1:], c.head + "00a" + "\x1f"} {
		if got := c.expand(s); got != s {
			t.Fatalf("expand(%q) = %q, want it unchanged", s, got)
		}

		if c.width(s) != len(s) || c.endsWithMarker(s) {
			t.Fatalf("%q is read as a marker", s)
		}
	}

	// The zero codec reads no markers and writes spaces.
	var zero indentCodec
	if zero.expand(m) != m || zero.width(m) != len(m) || marker(zero, 3) != "   " {
		t.Fatal("the zero indentCodec reads or writes markers")
	}
}

// TestAlignTabwriterIndentMatchesPlain checks alignTabwriterIndent against
// alignTabwriter on random encoded text: expanding its result must give the
// plain alignment of the expanded input, and each line it aligns must open
// with at most one run of padding, held as markers once the run reaches
// minRun.
func TestAlignTabwriterIndentMatchesPlain(t *testing.T) {
	t.Parallel()

	rng := rand.New(rand.NewPCG(3, 4))

	for _, minRun := range []int{1, 3, defaultIndentMinRun("\x1e\x1f")} {
		c := testIndentCodec(minRun)
		pieces := []string{
			"\v", "\v", "\t", "\n", "\n", "a", "bcd", "é", " ", "   ", "WHEN", "\v\v",
			marker(c, 1), marker(c, 5), marker(c, 40),
		}

		for range 20000 {
			var b strings.Builder
			for range rng.IntN(40) {
				b.WriteString(pieces[rng.IntN(len(pieces))])
			}

			s := b.String()

			for _, flags := range []uint{0, tabwriter.AlignRight} {
				got := alignTabwriterIndent(s, flags, c)
				if want := alignTabwriter(c.expand(s), flags); c.expand(got) != want {
					t.Fatalf("minRun=%d flags=%d input %q:\n got %q\nwant %q", minRun, flags, s, c.expand(got), want)
				}

				if strings.ContainsAny(s, "\t\v") {
					assertOneLeadingRun(t, c, s, got)
				}
			}
		}
	}
}

func assertOneLeadingRun(t *testing.T, c indentCodec, input, aligned string) {
	t.Helper()

	for line := range strings.SplitSeq(aligned, "\n") {
		rest := strings.TrimLeft(line, " ")
		spaces := len(line) - len(rest)
		markers := 0

		for {
			if _, ok := c.markerAt(rest, 0); !ok {
				break
			}

			rest = rest[c.markerLen():]
			markers++
		}

		run := strings.TrimLeft(rest, " ")
		if (spaces > 0 && markers > 0) || len(run) != len(rest) || spaces >= c.minRun {
			t.Fatalf("minRun=%d input %q: line %q opens with %d spaces and %d markers",
				c.minRun, input, line, spaces, markers)
		}
	}
}

// TestFormatterStateReadsMarkers checks the line state after a token that
// holds markers: the width counts the spaces they stand for, and a token
// that ends with one leaves the line ending in a space.
func TestFormatterStateReadsMarkers(t *testing.T) {
	t.Parallel()

	sentinels := newFormatSentinels("", 1)
	c := sentinels.indent
	st := &formatterState{
		opts:      DefaultPrintOptions(),
		comments:  &commentsQueue{},
		sentinels: sentinels,
		maxLength: 80,
	}

	st.Format("x\n" + marker(c, 6) + "ab")

	if got := st.currentLineLen(); got != 8 {
		t.Fatalf("currentLineLen = %d, want 8", got)
	}

	st.Format("+\n" + marker(c, 3))
	st.Format("y")

	if got, want := c.expand(st.buffer.String()), "x\n      ab +\n   y"; got != want {
		t.Fatalf("buffer %q, want %q", got, want)
	}
}

// TestPrinterStringHasNoMarkers checks that printer.String, which code that
// inspects nested text reads, expands the markers its children's text holds.
func TestPrinterStringHasNoMarkers(t *testing.T) {
	t.Parallel()

	sentinels := newFormatSentinels("", 1)
	st := &formatterState{opts: DefaultPrintOptions(), comments: &commentsQueue{}, sentinels: sentinels, maxLength: 80}
	p := &printer{fmt: st}

	// The child aligns "x " over the grandchild's lines, which pads the
	// grandchild's indented line.
	grandchild := p.nest().nest()
	grandchild.println("SELECT")
	grandchild.incDepth()
	grandchild.print("a")

	child := p.nest()
	child.print("x ")
	child.print(grandchild.unnest())
	p.println(child.unnest())
	// A later line without markers must not hide the earlier ones.
	p.println("z")

	if !sentinels.indent.mayHold(p.encoded()) {
		t.Fatalf("encoded text %q holds no marker; the test needs one", p.encoded())
	}

	if got, want := p.String(), "\vx SELECT\n\v    a\nz"; got != want {
		t.Fatalf("String() = %q, want %q", got, want)
	}
}

func TestIndentCodecIndentLines(t *testing.T) {
	t.Parallel()

	plainIndent := func(s string, spaces int) string {
		if spaces <= 0 || s == "" {
			return s
		}

		pad := strings.Repeat(" ", spaces)
		lines := strings.Split(s, "\n")

		for i, line := range lines {
			if strings.TrimLeft(line, " ") == "" {
				lines[i] = ""
			} else {
				lines[i] = pad + line
			}
		}

		return strings.Join(lines, "\n")
	}

	for _, minRun := range []int{1, 4, defaultIndentMinRun("\x1e\x1f")} {
		c := testIndentCodec(minRun)
		inputs := []string{
			"",
			"SELECT 1",
			"SELECT abc\n  FROM table_b\n WHERE a = 1\n   AND b IS NOT NULL",
			"a\n\n   \n" + marker(c, 5) + "\n" + marker(c, 6) + "  b\n",
			marker(c, 12) + "x\n  " + marker(c, 3) + "y",
		}

		for _, in := range inputs {
			for _, spaces := range []int{0, 2, 4, 20} {
				got := c.indentLines(in, spaces)
				want := plainIndent(c.expand(in), spaces)

				if c.expand(got) != want {
					t.Fatalf("minRun=%d spaces=%d in=%q:\n got %q\nwant %q", minRun, spaces, in, c.expand(got), want)
				}

				if spaces > 0 && in != "" {
					assertOneLeadingRun(t, c, in, got)
				}
			}
		}
	}

	// Zero codec indents with plain spaces.
	var zero indentCodec
	if got, want := zero.indentLines("a\n\n  b", 2), "  a\n\n    b"; got != want {
		t.Fatalf("zero.indentLines = %q, want %q", got, want)
	}
}
