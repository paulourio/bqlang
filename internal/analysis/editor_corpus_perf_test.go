package analysis

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/syntax"
)

// BenchmarkEditorCorpusDocument types one character into a document made of
// the bqlint corpus repeated to about 3,000 statements, whose tables have
// sizes, so every statement that reads one is priced. The statements of
// BenchmarkEditorLargeDocument read tables without sizes and are never
// priced, which hid a cost summary that walked the whole token list once
// per statement.
func BenchmarkEditorCorpusDocument(b *testing.B) {
	for _, insert := range []string{"x", "\n"} {
		name := "stmts=3000/insert=x"
		if insert == "\n" {
			name = "stmts=3000/insert=newline"
		}

		b.Run(name, func(b *testing.B) { benchmarkEditorCorpusKeystroke(b, 3000, insert) })
	}
}

func benchmarkEditorCorpusKeystroke(b *testing.B, n int, insert string) {
	eng, text := corpusEditorEngine(b, n)

	// Type after a column name near the middle, as when a user extends it.
	mid := len(text) / 2
	off := mid + strings.Index(text[mid:], "customer_id") + len("customer_id")
	pos := syntax.NewLineIndex(text).PositionAt(off)
	change := []syntax.TextChange{{Range: &syntax.Range{Start: pos, End: pos}, Text: insert}}

	const uri = "untitled:editor_corpus_perf.sql"
	ctx := b.Context()
	eng.OpenDocument(uri, text, 1, nil)

	cost, err := eng.DocumentCost(ctx, uri)
	require.NoError(b, err)
	require.Greater(b, len(cost.Statements), n/2, "most statements should be priced")

	version := 1
	b.ReportAllocs()

	for b.Loop() {
		version++
		require.NoError(b, eng.ChangeDocument(uri, version, change))
		_, err = eng.Diagnostics(ctx, uri)
		require.NoError(b, err)
		_, err = eng.DocumentCost(ctx, uri)
		require.NoError(b, err)
	}
}

// corpusEditorEngine returns an engine whose schema_dirs hold the corpus
// schemas, each with a table size, and the corpus files joined and repeated
// until the text has at least n statements.
func corpusEditorEngine(tb testing.TB, n int) (*Engine, string) {
	tb.Helper()

	corpus := filepath.Join("..", "..", "e2e", "testdata", "bqlint_corpus")

	schemaDir := tb.TempDir()
	schemas, globErr := filepath.Glob(filepath.Join(corpus, "schemas", "*.json"))
	require.NoError(tb, globErr)
	require.NotEmpty(tb, schemas)

	for i, f := range schemas {
		data, err := os.ReadFile(f)
		require.NoError(tb, err)

		var table map[string]any
		require.NoError(tb, json.Unmarshal(data, &table))
		table["numBytes"] = strconv.Itoa((i + 1) << 30)

		out, err := json.Marshal(table)
		require.NoError(tb, err)
		require.NoError(tb, os.WriteFile(filepath.Join(schemaDir, filepath.Base(f)), out, 0o600))
	}

	var one strings.Builder
	for _, sub := range []string{"anti_patterns", "compliant", "examples"} {
		files, err := filepath.Glob(filepath.Join(corpus, sub, "*.sql"))
		require.NoError(tb, err)

		for _, f := range files {
			data, err := os.ReadFile(f)
			require.NoError(tb, err)
			one.WriteString(strings.TrimRight(string(data), "\n; "))
			one.WriteString(";\n\n")
		}
	}

	perCopy := len(syntax.SplitStatements(one.String(), syntax.Scan(one.String())))
	text := strings.Repeat(one.String(), (n+perCopy-1)/perCopy)

	fixed := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	opts := perfOptions(tb.TempDir(), false)
	opts.DefaultProject = "corp-prod"
	opts.DefaultDataset = ""
	opts.SchemaDirs = []string{schemaDir}

	store, err := catalog.NewStore(opts, catalog.WithClock(func() time.Time { return fixed }))
	require.NoError(tb, err)
	tb.Cleanup(func() { _ = store.Close() })

	eng, err := NewEngine(store, opts)
	require.NoError(tb, err)

	return eng, text
}
