package analysis

import (
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/paulourio/bqlang/internal/syntax"
)

// spliceSeedDocuments mix what semantic tokens depend on: comments,
// strings, Jinja blocks, expressions and macros, declared variables,
// syntax errors, CR and CRLF line breaks, and characters outside the BMP.
var spliceSeedDocuments = []string{
	strings.Join([]string{
		"DECLARE threshold INT64 DEFAULT 10;",
		"-- leading comment",
		"SELECT a.threshold, b FROM `p.ds.t` AS a WHERE x > threshold; /* block",
		"comment */ SELECT 'str', \"dq\", r'''multi",
		"line''' AS s, 1.5e3, @param, @@project_id;",
		"WITH c AS (SELECT 1 AS k) SELECT c.k FROM c;",
		"CREATE TEMP TABLE tt (id INT64, s STRUCT<f STRING>);",
		"SELECT FROM WHERE;",
		"SET threshold = threshold + 1;",
		"SELECT EXTRACT(YEAR FROM CURRENT_DATE()), INTERVAL 1 DAY, 'é😀' AS u;",
	}, "\n"),
	strings.Join([]string{
		"{% macro cents(col) %}{{ col }} * 100{% endmacro %}",
		"{# a jinja comment #}",
		"SELECT {{ cents('amount') }} AS c, {{ cents }} FROM {{ ref('orders') }};",
		"{% if var('full') %}",
		"SELECT id, name FROM `p.ds.full` WHERE id > 0;",
		"{% else %}",
		"SELECT id FROM `p.ds.part`;",
		"{% endif %}",
		"DECLARE n INT64;",
		"SELECT n, {{ this | upper }}, {{ m }} FROM t -- trailing",
		"WHERE n IN (1, 2);",
		"{% for x in [1, 2] %}SELECT {{ x }};{% endfor %}",
	}, "\n"),
	strings.Join([]string{
		"SELECT 1;\r",
		"SELECT x.y.z FROM `a.b.c` x;\r",
		"SELECT 'unterminated FROM t;\r",
		"DECLARE v STRING DEFAULT 'ö';\r",
		"SELECT v, STRUCT(1 AS f).f, DATE_DIFF(d, d, DAY) FROM t; /* open\r",
	}, "\n"),
	perfDocument(30, true),
}

// spliceSnippets are the texts the random edits insert.
var spliceSnippets = []string{
	"", "", "", "x", "x", " ", "\n", "\r\n", "\r", ";", ",", "'", "\"", "`", "(", ")",
	"--", "/*", "*/", "{%", "%}", "{{", "}}", "{#", "#}", "endif", "else", "|",
	"SELECT ", "FROM t", "WHERE ", "threshold", "DECLARE threshold INT64;",
	"DECLARE v INT64;", "SELECT v FROM t;", "{% if a %}", "{% else %}",
	"{% endif %}", "{{ ref('m') }}", "{% macro m(x) %}{{ x }}{% endmacro %}",
	"{{ m(1) }}", "{{ m }}", "macro", "é", "😀", "1", ".5", "AS k", "\t",
}

// randomTextChange returns a change that replaces a random range of text,
// at most seven bytes long, with a random snippet.
func randomTextChange(rng *rand.Rand, text string) syntax.TextChange {
	start := runeStart(text, rng.IntN(len(text)+1))
	end := runeStart(text, min(len(text), start+rng.IntN(8)))
	if rng.IntN(4) == 0 {
		end = start
	}

	if rng.IntN(10) == 0 {
		start, end = len(text), len(text)
	}

	rg := syntax.NewLineIndex(text).RangeAt(start, end)

	return syntax.TextChange{Range: &rg, Text: spliceSnippets[rng.IntN(len(spliceSnippets))]}
}

func runeStart(s string, i int) int {
	for i > 0 && i < len(s) && !utf8.RuneStart(s[i]) {
		i--
	}

	return i
}

// spliceChain follows a document's builds and splices each from the one
// before. scannerOnly leaves out the statement and branch candidates, so
// the window comes from the scanner tokens alone: in a full build, the
// edited statement's candidates usually span more than the tokens do.
type spliceChain struct {
	scannerOnly     bool
	prev            *semanticTokenCache
	spliced, passes int
}

func (c *spliceChain) inputs(snap *DocumentSnapshot, lkg lkgProvider) semanticInputs {
	if c.scannerOnly {
		return semanticInputs{macros: collectJinjaMacroNames(snap.Text, snap.Tokens)}
	}

	return collectSemanticInputs(snap, lkg, nil)
}

// step checks the splice of snap from the chain's last build against a
// full build, and returns the full build.
func (c *spliceChain) step(t *testing.T, snap *DocumentSnapshot, lkg lkgProvider, head, tail int) *semanticTokenCache {
	t.Helper()

	in := c.inputs(snap, lkg)
	want := fullSemanticTokens(snap, in)

	if c.prev != nil {
		c.passes++
		if got, ok := c.prev.splice(snap, in, head, tail); ok {
			c.spliced++
			requireSameSemanticTokens(t, "splice", got, want)
			gotEdits := diffPagedSemanticTokens(c.prev.paged(), got.paged())
			wantEdits := DiffSemanticTokens(c.prev.encodeFull(), want.encodeFull())
			if !sameSemanticTokenEdits(gotEdits, wantEdits) {
				t.Errorf("paged delta edits differ\n got: %+v\nwant: %+v", gotEdits, wantEdits)
			}
		}
	}

	c.prev = want

	return want
}

func sameSemanticTokenEdits(a, b []SemanticTokensEdit) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Start != b[i].Start || a[i].DeleteCount != b[i].DeleteCount || !slices.Equal(a[i].Data, b[i].Data) {
			return false
		}
	}

	return true
}

// TestSemanticTokenSpliceMatchesFullBuild applies random edit sequences
// through ChangeDocument and ApplyChanges and requires the tokens of every
// snapshot to equal a full build from the same inputs. It also splices the
// previous build itself, with and without the statement candidates, and
// checks that most passes splice, so the test exercises the splice and not
// only the fallback.
func TestSemanticTokenSpliceMatchesFullBuild(t *testing.T) {
	t.Parallel()

	// Each run starts again from a seed document, so the text does not
	// drift far from SQL.
	runs, steps := 6, 250
	if testing.Short() {
		runs, steps = 1, 60
	}

	eng, err := NewEngine(nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	full := &spliceChain{}
	scanner := &spliceChain{scannerOnly: true}

	for doc, text := range spliceSeedDocuments {
		for run := range runs {
			rng := rand.New(rand.NewPCG(uint64(doc), uint64(run)))
			uri := "untitled:splice.sql"
			eng.OpenDocument(uri, text, 1, nil)

			entry, _ := eng.lookupEntry(uri)
			entry.mu.Lock()
			snap := entry.snapshot
			entry.mu.Unlock()
			snap.ensureSemanticTokens()

			full.prev = collectAndBuild(snap, lkgProvider{})
			scanner.prev = nil
			scanner.step(t, snap, lkgProvider{}, 0, 0)

			for step := range steps {
				snap, lkg, head, tail := applyRandomEdits(t, eng, entry, rng, step+2)
				gotCache := snap.ensureSemanticTokens()

				want := full.step(t, snap, lkg, head, tail)
				requireSameSemanticTokens(t, "snapshot", gotCache, want)
				scanner.step(t, snap, lkgProvider{}, head, tail)

				if t.Failed() {
					t.Fatalf("document %d run %d step %d: text %q", doc, run, step, snap.Text)
				}
			}
		}
	}

	for _, c := range []*spliceChain{full, scanner} {
		if c.spliced*10 < c.passes*9 {
			t.Errorf("scannerOnly=%v: only %d of %d passes spliced", c.scannerOnly, c.spliced, c.passes)
		}

		t.Logf("scannerOnly=%v: %d of %d passes spliced", c.scannerOnly, c.spliced, c.passes)
	}
}

func collectAndBuild(snap *DocumentSnapshot, lkg lkgProvider) *semanticTokenCache {
	return fullSemanticTokens(snap, collectSemanticInputs(snap, lkg, nil))
}

// applyRandomEdits applies one to three random changes and analyzes the
// document. It returns the snapshot, the last-known-good provider the
// analysis captured, and how many leading and trailing bytes the text shares
// with the text before the changes.
func applyRandomEdits(
	t *testing.T,
	eng *Engine,
	entry *docEntry,
	rng *rand.Rand,
	version int,
) (snap *DocumentSnapshot, lkg lkgProvider, head, tail int) {
	t.Helper()

	entry.mu.Lock()
	oldText := entry.text
	text, lineIdx := entry.text, entry.lineIdx
	entry.mu.Unlock()

	var changes []syntax.TextChange
	for range 1 + rng.IntN(3) {
		ch := randomTextChange(rng, text)
		if rng.IntN(40) == 0 {
			ch = syntax.TextChange{Text: text[:len(text)/2] + "x" + text[len(text)/2:]}
		}

		text, lineIdx, _, _ = applySingleChangeText(text, lineIdx, ch)
		changes = append(changes, ch)
	}

	// ChangeDocument analyzes at once, and the chains get the longest
	// shared ends. ApplyChanges leaves the analysis to the next reader,
	// and the chains get the ends the engine tracked.
	head, tail = sharedEnds(oldText, text)
	if rng.IntN(2) == 0 {
		if err := eng.ChangeDocument(entry.uri, version, changes); err != nil {
			t.Fatal(err)
		}
	} else {
		if err := eng.ApplyChanges(entry.uri, version, changes); err != nil {
			t.Fatal(err)
		}

		entry.mu.Lock()
		head, tail = entry.semHead, entry.semTail
		entry.mu.Unlock()

		if _, err := eng.Diagnostics(t.Context(), entry.uri); err != nil {
			t.Fatal(err)
		}
	}

	entry.mu.Lock()
	snap = entry.snapshot
	entry.mu.Unlock()

	if snap.Text != text {
		t.Fatalf("snapshot text %q, want %q", snap.Text, text)
	}

	if snap.sem != nil {
		lkg = snap.sem.lkg
	}

	return snap, lkg, head, tail
}

// sharedEnds returns how many leading and trailing bytes old and cur
// share.
func sharedEnds(old, cur string) (head, tail int) {
	for head < len(old) && head < len(cur) && old[head] == cur[head] {
		head++
	}

	for tail < len(old)-head && tail < len(cur)-head && old[len(old)-1-tail] == cur[len(cur)-1-tail] {
		tail++
	}

	return head, tail
}

func requireSameSemanticTokens(t *testing.T, what string, got, want *semanticTokenCache) {
	t.Helper()

	if gm, wm := got.allByteTokens(), want.allByteTokens(); !slices.Equal(gm, wm) {
		t.Errorf("%s: AllByteTokens differ\n got: %v\nwant: %v", what, gm, wm)
	}

	if ga, wa := got.allAbsTokens(), want.allAbsTokens(); !slices.Equal(ga, wa) {
		t.Errorf("%s: AbsTokens differ\n got: %v\nwant: %v", what, ga, wa)
	}

	if ge, we := got.encodeFull(), want.encodeFull(); !slices.Equal(ge, we) {
		t.Errorf("%s: TokensEncoded differ", what)
	}
}

// TestSemanticTokenSpliceEdges splices edits at the places a splice could
// get wrong: a line break completed or split across the edit, a token that
// ends where the edit starts, the first and last bytes of the text, and
// macro definitions that change how distant identifiers read.
func TestSemanticTokenSpliceEdges(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name, text  string
		start, end  int
		replacement string
		// fallback is set when the macro names change, which the
		// splice leaves to a full build.
		fallback bool
	}{
		{"LF after CR ending a comment", "SELECT 1; /* open\r", 18, 18, "\n", false},
		{"LF after CR inside a comment", "SELECT 1; /* a\rb */ SELECT 2;", 15, 15, "\n", false},
		{"split CRLF", "SELECT 1;\r\nSELECT 2;", 10, 10, "x", false},
		{"join lines", "SELECT 1;\nSELECT 2;\nSELECT 3;", 9, 10, "", false},
		{"insert at start", "SELECT 1;\nSELECT 2;", 0, 0, "-- c\n", false},
		{"insert at end", "SELECT 1;\nSELECT 2;", 19, 19, " SELECT 3;", false},
		{"keyword to identifier", "SELECT a FROM t;\nSELECT b;", 3, 4, "x", false},
		{"wide characters", "SELECT 'é😀', a;\nSELECT 'ö' AS b;", 9, 9, "😀", false},
		{"define macro", "{{ m }}\nSELECT 1;\n{{ m }}", 0, 0, "{% macro m() %}1{% endmacro %}\n", true},
		{"undefine macro", "{% macro m() %}1{% endmacro %}\n{{ m }}\nSELECT 1;", 3, 8, "set", true},
		{"filter bar", "{{ a b }}\nSELECT 1;", 5, 5, "|", false},
		{"call parenthesis", "{{ a }}\nSELECT 1;", 4, 4, "()", false},
		{"tokens of the same shape swap classes", "SELECT a AS bb FROM t;", 9, 14, "xy AS", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			eng, err := NewEngine(nil, nil)
			if err != nil {
				t.Fatal(err)
			}

			uri := "untitled:edge.sql"
			eng.OpenDocument(uri, tc.text, 1, nil)

			entry, _ := eng.lookupEntry(uri)
			entry.mu.Lock()
			before := entry.snapshot
			entry.mu.Unlock()
			before.ensureSemanticTokens()

			full := &spliceChain{prev: collectAndBuild(before, lkgProvider{})}
			scanner := &spliceChain{scannerOnly: true}
			scanner.step(t, before, lkgProvider{}, 0, 0)

			rg := syntax.NewLineIndex(tc.text).RangeAt(tc.start, tc.end)
			if err := eng.ChangeDocument(uri, 2, []syntax.TextChange{{Range: &rg, Text: tc.replacement}}); err != nil {
				t.Fatal(err)
			}

			entry.mu.Lock()
			snap := entry.snapshot
			entry.mu.Unlock()
			var lkg lkgProvider
			if snap.sem != nil {
				lkg = snap.sem.lkg
			}
			gotCache := snap.ensureSemanticTokens()

			head, tail := sharedEnds(tc.text, snap.Text)
			want := full.step(t, snap, lkg, head, tail)
			requireSameSemanticTokens(t, "snapshot", gotCache, want)
			scanner.step(t, snap, lkgProvider{}, head, tail)

			wantSpliced := 2
			if tc.fallback {
				wantSpliced = 0
			}

			if got := full.spliced + scanner.spliced; got != wantSpliced {
				t.Errorf("spliced %d of 2, want %d", got, wantSpliced)
			}
		})
	}
}

// TestSpliceWindowSettles checks that the window moves past a token or a
// candidate that crosses either end, including one a move uncovers.
func TestSpliceWindowSettles(t *testing.T) {
	t.Parallel()

	tokens := []syntax.Token{
		{Kind: syntax.TokenComment, Start: int32(0), End: int32(10)},
		{Kind: syntax.TokenWhitespace, Start: int32(10), End: int32(11)},
		{Kind: syntax.TokenIdent, Start: int32(11), End: int32(20)},
		{Kind: syntax.TokenWhitespace, Start: int32(20), End: int32(30)},
		{Kind: syntax.TokenIdent, Start: int32(30), End: int32(40)},
	}

	stmt := chunkList{
		refs: []stmtChunkRef{
			{origStart: 0, chunk: buildStmtSemChunk([]ByteSemanticToken{{Start: 4, End: 6, Priority: priorityAST}}, 0)},
			{origStart: 0, chunk: buildStmtSemChunk([]ByteSemanticToken{{Start: 12, End: 25, Priority: priorityAST}}, 0)},
		},
	}

	branch := chunkList{
		refs: []stmtChunkRef{
			{origStart: 0, chunk: buildStmtSemChunk([]ByteSemanticToken{{Start: 22, End: 33, Priority: priorityAST}}, 0)},
		},
	}

	// 5 is inside the comment token, and 24 inside the candidate [12, 25),
	// which reaches into the branch candidate [22, 33), which reaches into
	// the identifier [30, 40).
	w := spliceWindow{start: 5, end: 24}
	w.settle(tokens, &stmt, &branch)

	if w.start != 0 || w.end != 40 {
		t.Fatalf("window [%d, %d), want [0, 40)", w.start, w.end)
	}

	// 15 is inside the identifier [11, 20) and the candidate [12, 25).
	w = spliceWindow{start: 15, end: 15}
	w.settle(tokens, &stmt, &branch)

	if w.start != 11 || w.end != 40 {
		t.Fatalf("window [%d, %d), want [11, 40)", w.start, w.end)
	}

	// Nothing crosses 10 or 11.
	w = spliceWindow{start: 10, end: 11}
	w.settle(tokens, &stmt, &branch)

	if w.start != 10 || w.end != 11 {
		t.Fatalf("window [%d, %d), want [10, 11)", w.start, w.end)
	}
}

// TestSpliceWindowStaysNearEdit checks that typing in one statement of a
// large document resolves a window of about that statement, before and
// after a Jinja block and at both ends of the document.
func TestSpliceWindowStaysNearEdit(t *testing.T) {
	t.Parallel()

	eng, err := NewEngine(nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	text := perfDocument(300, true)
	uri := "untitled:window.sql"
	eng.OpenDocument(uri, text, 1, nil)

	entry, _ := eng.lookupEntry(uri)
	for i, marker := range []string{"col_0,", "col_150,", "col_155,", "col_299,"} {
		entry.mu.Lock()
		text := entry.text
		prevSnap := entry.snapshot
		entry.mu.Unlock()
		prev := prevSnap.ensureSemanticTokens()

		off := strings.Index(text, marker) + len(marker) - 1
		rg := syntax.NewLineIndex(text).RangeAt(off, off)
		if err := eng.ChangeDocument(uri, i+2, []syntax.TextChange{{Range: &rg, Text: "x"}}); err != nil {
			t.Fatal(err)
		}

		entry.mu.Lock()
		snap := entry.snapshot
		entry.mu.Unlock()
		var lkg lkgProvider
		if snap.sem != nil {
			lkg = snap.sem.lkg
		}

		in := collectSemanticInputs(snap, lkg, nil)
		w := prev.window(snap, in, off, len(text)-off)
		line := len(perfStatementLine(150))
		if w.start > off || w.end < off+1 || w.end-w.start > line {
			t.Errorf("%s: window [%d, %d) for an edit at %d, more than a %d-byte statement",
				marker, w.start, w.end, off, line)
		}
	}
}
