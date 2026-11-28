package formatter

import (
	"math/rand/v2"
	"strings"
	"testing"
	"text/tabwriter"
)

var alignSeeds = []string{
	"",
	"\v",
	"\n\v\n",
	"a\vb",
	"a\v",
	"a\vbb\vc\n\vdd\ve\nf",
	"WHEN\vx\vTHEN\v1\n ELSE\v0\nEND",
	"\v\v\vx\n\v\vlonger\vy\n\vz\v\n",
	"é\vab\tc\n\t\tñ\v",
	"a\vb\n\nc\vd\n",
	"a\fb\vc\n\vd",
	"a\xffb\vc\xff\vd\n\ve",
	strings.Repeat("\v", 100) + "x\n" + strings.Repeat("y\v", 70),
}

// assertAlignMatchesTabwriter compares alignTabwriter with its former
// implementation: text/tabwriter whenever s holds a cell terminator.
func assertAlignMatchesTabwriter(t *testing.T, s string) {
	t.Helper()

	want := func(flags uint) string {
		if !strings.ContainsAny(s, "\t\v") {
			return strings.Trim(s, "\n")
		}

		return alignWithTabwriter(s, flags)
	}

	for _, flags := range []uint{0, tabwriter.AlignRight} {
		if got, want := alignTabwriter(s, flags), want(flags); got != want {
			t.Fatalf("flags=%d input %q:\n got %q\nwant %q", flags, s, got, want)
		}
	}
}

// TestAlignTabwriterMatchesTextTabwriter checks the specialized aligner
// against text/tabwriter on seeds and on random strings dense in cell
// terminators, empty cells, blank lines, and multi-byte runes.
func TestAlignTabwriterMatchesTextTabwriter(t *testing.T) {
	t.Parallel()

	for _, s := range alignSeeds {
		assertAlignMatchesTabwriter(t, s)
	}

	pieces := []string{"\v", "\v", "\t", "\n", "\n", "a", "bcd", "é", " ", "WHEN", "\v\v"}
	rng := rand.New(rand.NewPCG(1, 2))

	for range 20000 {
		var b strings.Builder
		for range rng.IntN(40) {
			b.WriteString(pieces[rng.IntN(len(pieces))])
		}

		assertAlignMatchesTabwriter(t, b.String())
	}
}

func FuzzAlignTabwriter(f *testing.F) {
	for _, s := range alignSeeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, s string) {
		assertAlignMatchesTabwriter(t, s)
	})
}
