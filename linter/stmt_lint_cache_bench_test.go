package linter_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/syntax"
	"github.com/paulourio/bqlang/linter"
)

func buildCorpusSQL(tb testing.TB, minStmts int) string {
	tb.Helper()

	corpusRoot := filepath.Join("..", "e2e", "testdata", "bqlint_corpus")
	var one strings.Builder
	for _, sub := range []string{"anti_patterns", "compliant", "examples"} {
		files, err := filepath.Glob(filepath.Join(corpusRoot, sub, "*.sql"))
		require.NoError(tb, err)
		slices.Sort(files)

		for _, f := range files {
			data, readErr := os.ReadFile(f)
			require.NoError(tb, readErr)
			one.WriteString(strings.TrimRight(string(data), "\n; "))
			one.WriteString(";\n\n")
		}
	}

	unit := one.String()
	perCopy := len(syntax.SplitStatements(unit, syntax.Scan(unit)))
	require.Positive(tb, perCopy)

	reps := (minStmts + perCopy - 1) / perCopy

	return strings.Repeat(unit, reps)
}

func newCorpusBenchLinter(tb testing.TB, resolve bool) (*linter.Linter, *catalog.Store) {
	tb.Helper()

	var (
		opts  []linter.Option
		store *catalog.Store
	)
	if resolve {
		corpusRoot := filepath.Join("..", "e2e", "testdata", "bqlint_corpus")
		lspOpts := bqconfig.DefaultLSPOptions()
		lspOpts.DefaultProject = "corp-prod"
		lspOpts.DefaultDataset = ""
		lspOpts.SchemaDirs = []string{filepath.Join(corpusRoot, "schemas")}
		lspOpts.BigQueryAPIEnabled = false
		lspOpts.CacheDir = ""

		var err error
		store, err = catalog.NewStore(lspOpts)
		require.NoError(tb, err)
		tb.Cleanup(func() { _ = store.Close() })

		opts = append(opts, linter.WithResolve(bqconfig.ResolveModeTrue), linter.WithStore(store))
	} else {
		opts = append(opts, linter.WithResolve(bqconfig.ResolveModeFalse))
	}

	opts = append(opts, linter.WithStmtCache(linter.NewStmtArenaCache()))

	l, err := linter.New(opts...)
	require.NoError(tb, err)
	tb.Cleanup(func() { _ = l.Close() })

	return l, store
}

// buildPreparedEditPair returns two PreparedInputs where v1 inserts a single
// newline into a statement near the middle of the buffer, shifting every
// downstream statement's byte offset and line number while keeping unchanged
// statements' FlatAST/Resolved arenas identical (matching incremental editor
// analysis).
func buildPreparedEditPair(
	tb testing.TB,
	l *linter.Linter,
	store *catalog.Store,
	sqlText string,
) (linter.PreparedInput, linter.PreparedInput) {
	tb.Helper()

	ctx := tb.Context()
	opts := linter.CheckOptions{Filename: "corpus.sql"}

	p0, err := l.ParseInput(ctx, sqlText, opts)
	require.NoError(tb, err)
	in0, err := l.AnalyzeParsed(ctx, p0, store)
	require.NoError(tb, err)

	midIdx := len(in0.Statements) / 2
	mid := in0.Statements[midIdx]
	editOff := mid.OrigSpan.Start + min(len(mid.SQL)/2, max(0, len(mid.SQL)-1))
	editedSQL := sqlText[:editOff] + "\n" + sqlText[editOff:]

	p1, err := l.ParseInput(ctx, editedSQL, opts)
	require.NoError(tb, err)
	in1, err := l.AnalyzeParsed(ctx, p1, store)
	require.NoError(tb, err)

	if len(in1.Statements) == len(in0.Statements) {
		for i := range in1.Statements {
			if i == midIdx {
				continue
			}

			if in1.Statements[i].SQL == in0.Statements[i].SQL {
				in1.Statements[i].FlatAST = in0.Statements[i].FlatAST
				in1.Statements[i].Resolved = in0.Statements[i].Resolved
			}
		}
	}

	return in0, in1
}

// BenchmarkCheckPreparedIncrementalEdit measures CheckPrepared allocations on
// incremental single-character edits across 120-statement (~3,000-line) and
// 3,042-statement corpora.
func BenchmarkCheckPreparedIncrementalEdit(b *testing.B) {
	cases := []struct {
		name     string
		minStmts int
		resolve  bool
	}{
		{name: "stmts=120/unresolved", minStmts: 120, resolve: false},
		{name: "stmts=120/resolved", minStmts: 120, resolve: true},
		{name: "stmts=3042/unresolved", minStmts: 3042, resolve: false},
		{name: "stmts=3042/resolved", minStmts: 3042, resolve: true},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			l, store := newCorpusBenchLinter(b, tc.resolve)
			sqlText := buildCorpusSQL(b, tc.minStmts)
			in0, in1 := buildPreparedEditPair(b, l, store, sqlText)

			ctx := b.Context()
			diags0, err := l.CheckPrepared(ctx, in0)
			require.NoError(b, err)
			require.NotEmpty(b, diags0)

			b.ReportAllocs()
			b.SetBytes(int64(len(in1.Source)))

			inputs := [2]linter.PreparedInput{in1, in0}
			i := 0
			for b.Loop() {
				if _, err := l.CheckPrepared(ctx, inputs[i&1]); err != nil {
					b.Fatal(err)
				}
				i++
			}

			b.ReportMetric(float64(len(in0.Statements)), "stmts")
			b.ReportMetric(float64(strings.Count(sqlText, "\n")+1), "lines")
		})
	}
}
