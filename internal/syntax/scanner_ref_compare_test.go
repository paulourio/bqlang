package syntax

import (
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// refFragments are pieces of text that reach every branch of the scanner
// and of the trigger-mask recording: Jinja, comments with and without
// markers, every string and number form, every operator, non-ASCII bytes,
// invalid UTF-8, and the byte order mark.
var refFragments = []string{
	"SELECT", "select", "SeLeCt", "NOT", "not", " in ", "IN", "ai", "AI.", "ml.", "ML", "property", "PROPERTY GRAPH",
	"graph", "GRAPH_TABLE", "table_query", "TABLE_DATE_RANGE", "information_schema", "unnest", "MERGE", "rollback",
	"model", "with", "case", "distinct", "join", "right", "using", "union", "intersect", "except", "order", "limit",
	"group", "null", "count", "ifnull", "cast", "qualify", "over", "create", "alter", "drop", "truncate", "insert",
	"update", "delete", "for", "while", "loop", "repeat", "declare", "x", "_y9", "a1b2c3d4e5", "café",
	"-- noqa\n", "-- NoQa: BQL001", "#legacySQL\n", "# standardSQL\n", "#standardsqlx", "/* bqlint: off */",
	"/* unclosed", "//x\r\n", "-- bqlint:", "--q", "#q", "noq", "bqlin", "QQ", "nOqA", "bQlInT:",
	"{{ x }}", "{{- y | f(1) -}}", "{{ {'a': [1, 2]} }}", "{%- raw -%}{{ {% endraw %}", "{% raw %}", "{% endraw %}",
	"{# c #}", "{#- c", "{% macro m(a) %}", "{% endmacro %}", "{% if a in b and not c %}", "{% set x = 0b101 %}",
	"{{ 0x1F + 0o7 + 1_000.5e+3 }}", "{{ 'q\\'s' ~ \"d\" }}", "{% for i in range(3) %}", "%}", "}}", "-}}", "+%}",
	"'s'", "\"d\"", "'''t\nq'''", "\"\"\"u\"\"\"", "r'x\\'", "B\"y\"", "rb'z'", "bR'w'", "'unclosed\n", "'a\\\nb'",
	"`bt`", "`un", "`a\\`b`", "@p", "@@sys.var", "@@", "@", "0x1F", "0X", "1.5e-3", "1e", ".5", "1..2", "t.123abc",
	"t.20160101", "x.", "].5", ").5",
	"|>", "->", "=>", "||", "<<", ">>", "<>", "!=", "<=", ">=", "+=", "-=", "==", "**", "//", "*", "/", "%", "&",
	"^", "~", "!", "+", "-", "=", "<", ">", "|", ";", ";;", "; ;", ",", ".", ":", "?", "$", "[p:d.t]", "[", "]",
	"(", ")", "{", "}", " ", "  ", "\t", "\v", "\f", "\b", "\r\n", "\n", "\r", "é", "日本", "　",
	" ", "\xff", "\xfe\xfd", "\x00", "\x7f", UTF8BOM, "\xef\xbb", "ſelect",
}

func randomRefText(rng *rand.Rand) string {
	var b strings.Builder
	if rng.IntN(8) == 0 {
		b.WriteString(UTF8BOM)
	}

	for range 1 + rng.IntN(40) {
		switch rng.IntN(10) {
		case 0:
			b.WriteByte(byte(rng.IntN(256)))
		case 1:
			const special = " \n\t;.{}%#-'\"`@qQ"
			b.WriteByte(special[rng.IntN(len(special))])
		default:
			f := refFragments[rng.IntN(len(refFragments))]
			if rng.IntN(4) == 0 {
				f = flipASCIICase(rng, f)
			}
			b.WriteString(f)
		}
	}

	return b.String()
}

func flipASCIICase(rng *rand.Rand, s string) string {
	out := []byte(s)
	for i, c := range out {
		if rng.IntN(2) == 0 && ('a' <= c && c <= 'z' || 'A' <= c && c <= 'Z') {
			out[i] = c ^ 0x20
		}
	}

	return string(out)
}

func refCorpus(tb testing.TB) []string {
	tb.Helper()

	files, err := filepath.Glob("../../e2e/testdata/bqlint_corpus/*/*.sql")
	require.NoError(tb, err)
	require.NotEmpty(tb, files)

	out := make([]string, 0, len(files))
	for _, f := range files {
		b, err := os.ReadFile(f)
		require.NoError(tb, err)
		out = append(out, string(b))
	}

	return out
}

func requireScanMatchesReference(t *testing.T, src string) {
	t.Helper()

	gotTokens, gotMask := ScanWithFlags(src)
	wantTokens, wantMask := refScanWithFlagsSized(src, len(src)/4+1)
	require.Equal(t, wantTokens, gotTokens, "tokens of %q", src)
	require.Equal(t, wantMask, gotMask, "mask of %q", src)
	require.Equal(t, refComputeTriggerMask(src, wantTokens), ComputeTriggerMask(src, gotTokens), "ComputeTriggerMask of %q", src)
}

// TestScanMatchesReference checks the scanner's tokens and trigger masks
// against refScanner, the scanner before the byte-class dispatch and the
// word-at-a-time searches, on the corpus and on random texts.
func TestScanMatchesReference(t *testing.T) {
	for _, src := range refCorpus(t) {
		requireScanMatchesReference(t, src)
	}

	for _, f := range refFragments {
		requireScanMatchesReference(t, f)
	}

	rng := rand.New(rand.NewPCG(1, 2))
	for range 30000 {
		requireScanMatchesReference(t, randomRefText(rng))
	}
}

// TestComputeTriggerMaskMatchesReferenceOnAnyTokens checks
// ComputeTriggerMask against the reference on token slices that no scan
// produces: any kind, mode, and span, including spans past the text.
func TestComputeTriggerMaskMatchesReferenceOnAnyTokens(t *testing.T) {
	rng := rand.New(rand.NewPCG(3, 4))
	for range 20000 {
		src := randomRefText(rng)
		tokens := make([]Token, rng.IntN(12))
		for i := range tokens {
			start := rng.IntN(len(src)+4) - 2
			tokens[i] = Token{
				Kind:  TokenKind(rng.IntN(int(TokenJinjaRawBody) + 2)),
				Mode:  ScannerMode(rng.IntN(int(ModeJinjaComment) + 2)),
				Start: int32(start),
				End:   int32(start + rng.IntN(12) - 2),
			}
		}

		require.Equal(t, refComputeTriggerMask(src, tokens), ComputeTriggerMask(src, tokens), "%q %v", src, tokens)
	}
}

// TestContainsFoldASCIIMatchesReference checks the word-at-a-time search
// against the byte loop it replaced at every alignment, with matches at
// the start, the end, and across eight-byte boundaries, and needles that
// start with letters and with other bytes.
func TestContainsFoldASCIIMatchesReference(t *testing.T) {
	needles := []string{"declare", "d", "noqa", "bqlint:", "_x", "0x", ":", "q", "zz", "aaaaaaaaa", "de", "A", "aB", "\xff"}
	rng := rand.New(rand.NewPCG(5, 6))

	for range 5000 {
		hay := []byte(randomRefText(rng))
		if len(hay) > 0 && rng.IntN(2) == 0 {
			needle := needles[rng.IntN(len(needles))]
			at := rng.IntN(len(hay))
			hay = slices.Insert(hay, at, []byte(flipASCIICase(rng, needle))...)
		}

		for _, needle := range needles {
			for cut := 0; cut <= min(len(hay), 9); cut++ {
				h := string(hay[cut:])
				require.Equal(t, refContainsFoldASCII(h, needle), containsFoldASCII(h, needle), "%q in %q", needle, h)
				h = string(hay[:len(hay)-cut])
				require.Equal(t, refContainsFoldASCII(h, needle), containsFoldASCII(h, needle), "%q in %q", needle, h)
			}
		}

		h := string(hay)
		require.Equal(t, refContainsNoqaMarker(h), containsNoqaMarker(h), "%q", h)
	}
}

// TestNoqaMarkerAtEveryOffset places each marker at every offset of texts
// of every length up to 24 bytes, so a match starts and ends on each side
// of an eight-byte boundary, with the bytes around it 'q' or not.
func TestNoqaMarkerAtEveryOffset(t *testing.T) {
	for _, marker := range []string{"noqa", "NOQA", "bqlint:", "BqLiNt:", "bqlang:", "BqLaNg:", "noq", "bqlint", "bqlang", "oqa", "qlint:", "qlang:"} {
		for _, fill := range []byte{'x', 'q', 'n', 'b', 0xff} {
			for n := len(marker); n <= 24; n++ {
				for at := 0; at+len(marker) <= n; at++ {
					text := []byte(strings.Repeat(string(fill), n))
					copy(text[at:], marker)
					s := string(text)
					require.Equal(t, refContainsNoqaMarker(s), containsNoqaMarker(s), "%q", s)
					require.Equal(t, refCommentMarkerFlags(s), commentMarkerFlags(s), "%q", s)
				}
			}
		}
	}
}

// TestClassifySQLIdentMatchesReference checks every trigger word, in each
// case form and in each state, and words that differ from one by a byte.
func TestClassifySQLIdentMatchesReference(t *testing.T) {
	words := []string{"", "a", "ai", "ml", "in", "not", "graph", "property", "zzzzzzzzzzzzzzzzzzzz", "IN_", "a_", "_"}
	for _, byLen := range sqlIdentTriggersByLen {
		for _, c := range byLen {
			words = append(words, c.lower)
		}
	}

	var variants []string
	for _, w := range words {
		variants = append(variants, w, strings.ToUpper(w))
		for i := range len(w) {
			for _, c := range []byte{w[i] ^ 0x20, w[i] ^ 0x01, w[i] + 0x80, '_', '0'} {
				b := []byte(w)
				b[i] = c
				variants = append(variants, string(b))
			}
		}
	}

	for _, w := range variants {
		for prev := sqlWordNone; prev <= sqlWordProperty; prev++ {
			for _, saw := range []bool{false, true} {
				wantMask, wantNext := refClassifySQLIdent(w, prev, saw)
				gotMask, gotNext := classifySQLIdent(w, prev, saw)
				require.Equal(t, wantMask, gotMask, "%q %v %v", w, prev, saw)
				require.Equal(t, wantNext, gotNext, "%q %v %v", w, prev, saw)
			}
		}
	}
}

// TestByteClassesMatchReference checks the byte predicates on all bytes.
func TestByteClassesMatchReference(t *testing.T) {
	for i := range 256 {
		b := byte(i)
		require.Equal(t, refIsASCIIIdentStart(b), isASCIIIdentStart(b), "%#x", b)
		require.Equal(t, refIsASCIIIdentCont(b), isASCIIIdentCont(b), "%#x", b)
		require.Equal(t, isSQLHorizSpace(b), isModeHorizSpace(b, true), "%#x", b)
		require.Equal(t, isHorizSpace(b), isModeHorizSpace(b, false), "%#x", b)
	}
}

func FuzzScanMatchesReference(f *testing.F) {
	for _, s := range refFragments {
		f.Add(s)
	}

	rng := rand.New(rand.NewPCG(7, 8))
	for range 64 {
		f.Add(randomRefText(rng))
	}

	f.Fuzz(func(t *testing.T, src string) {
		requireScanMatchesReference(t, src)

		for _, needle := range []string{"declare", "noqa", ":"} {
			require.Equal(t, refContainsFoldASCII(src, needle), containsFoldASCII(src, needle))
		}
		require.Equal(t, refContainsNoqaMarker(src), containsNoqaMarker(src))
	})
}
