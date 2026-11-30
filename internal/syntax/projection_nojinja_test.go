package syntax

import (
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// checkProjectWithoutJinja requires the shortcut to give what the projector
// gives, offset map included, and to decline text with Jinja.
func checkProjectWithoutJinja(t *testing.T, src string) {
	t.Helper()

	if src == "" {
		return // projectBatch returns before either path
	}

	tokens := Scan(src)
	_, ok := projectWithoutJinja(src, tokens, nil)

	_, flags := ScanWithFlags(src)
	if hasJinja := flags.Has(MaskHasJinja); ok == hasJinja {
		t.Fatalf("shortcut taken = %v for text with Jinja = %v: %q", ok, hasJinja, src)
	}

	if !ok {
		return
	}

	got, want := projectBatch(src, tokens, nil), projectBatchFull(src, tokens, nil)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("projection differs for %q\n got: %#v\nwant: %#v", src, got.ProjectedSQL, want.ProjectedSQL)
	}
}

func TestProjectWithoutJinjaMatchesProjector(t *testing.T) {
	t.Parallel()

	files := 0
	err := filepath.WalkDir("../..", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		if d.IsDir() || !strings.HasSuffix(p, ".sql") {
			return nil
		}

		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}

		checkProjectWithoutJinja(t, string(b))
		files++

		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	if files == 0 {
		t.Fatal("no .sql files found")
	}

	pieces := []string{
		"SELECT", " ", "\n", "\r\n", "\t", "a", "1", ",", ";", "*", "(", ")",
		"-- c", "# c", "/* c */", "/* unclosed", "'--str'", `"#str"`, "`q`", "'unclosed",
		"é", " ", "{{ x }}", "{% if a %}", "{% endif %}", "{# j #}", "--\n", "#legacySQL\n",
	}

	rng := rand.New(rand.NewPCG(7, 8))
	for range 5000 {
		var b strings.Builder
		if rng.IntN(10) == 0 {
			b.WriteString(UTF8BOM)
		}

		for range rng.IntN(25) {
			b.WriteString(pieces[rng.IntN(len(pieces))])
		}

		checkProjectWithoutJinja(t, b.String())
	}
}

func FuzzProjectWithoutJinja(f *testing.F) {
	for _, s := range []string{"", "SELECT 1", "SELECT 1 -- c\n", UTF8BOM + "SELECT 1", "/* x", "SELECT '--' -- c\r\n", "{{ x }}"} {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, src string) {
		checkProjectWithoutJinja(t, src)
	})
}

// TestSplitStatementsAllocatesPerDocumentNotPerName checks that splitting
// does not allocate per identifier: names with lower-case letters used to
// cost a strings.ToUpper copy each, two per statement here.
func TestSplitStatementsAllocatesPerDocumentNotPerName(t *testing.T) {
	allocs := func(n int) float64 {
		var b strings.Builder
		for i := range n {
			b.WriteString("select col_" + strings.Repeat("x", i%7) + ", sum(x) as s from t where y > 1 group by 1;\n")
		}

		src := b.String()
		toks := Scan(src)

		return testing.AllocsPerRun(5, func() { _ = SplitStatements(src, toks) })
	}

	small, large := allocs(200), allocs(2000)
	if large > small+8 {
		t.Errorf("splitting 2000 statements allocates %.0f times, 200 statements %.0f", large, small)
	}
}
