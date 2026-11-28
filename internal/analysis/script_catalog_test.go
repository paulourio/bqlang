package analysis

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/syntax"
)

func newScriptCatalogTestEngine(t *testing.T) *Engine {
	t.Helper()

	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = ""
	opts.BigQueryAPIEnabled = false
	opts.DefaultProject = "p"
	opts.DefaultDataset = "d"
	store, err := catalog.NewStore(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	store.PutTable(&catalog.TableMeta{
		Ref:    catalog.TableRef{Project: "p", Dataset: "d", Table: "orders"},
		Schema: []catalog.ColumnMeta{{Name: "id", Type: "INT64"}, {Name: "amount", Type: "FLOAT64"}},
	})

	eng, err := NewEngine(store, opts)
	require.NoError(t, err)

	return eng
}

// scriptSnapshotView is the part of a snapshot that depends on how the
// script overlay and catalog were built.
type scriptSnapshotView struct {
	Diagnostics       []Diagnostic
	Tokens            []uint32
	DeclaredVars      []DeclaredVarInfo
	TempTables        []string
	HasPendingTables  bool
	HasUnresolvedRefs bool
	AnalyzeErrs       []string
}

func viewScriptSnapshot(t *testing.T, eng *Engine, uri string) scriptSnapshotView {
	t.Helper()

	_, snap, err := eng.ensureSnapshot(uri)
	require.NoError(t, err)

	v := scriptSnapshotView{
		Diagnostics:       snap.Diagnostics,
		Tokens:            snap.TokensEncoded,
		DeclaredVars:      snap.DeclaredVars,
		HasPendingTables:  snap.HasPendingTables,
		HasUnresolvedRefs: snap.HasUnresolvedRefs,
	}
	for _, tt := range snap.TempTables {
		v.TempTables = append(v.TempTables, tt.Ref.FullName())
	}
	for _, st := range snap.Statements {
		v.AnalyzeErrs = append(v.AnalyzeErrs, st.AnalyzeErrMsg)
	}

	return v
}

// declareScript returns decls DECLARE statements followed by statements
// that read the variables, create a temp table and query it.
func declareScript(decls int, tail string) string {
	lines := make([]string, 0, decls+4)
	for i := range decls {
		lines = append(lines, fmt.Sprintf("DECLARE v_%d INT64 DEFAULT %d;", i, i))
	}

	lines = append(lines,
		fmt.Sprintf("SELECT id FROM orders WHERE id > v_%d;", decls-1),
		"CREATE TEMP TABLE tmp AS SELECT id, v_0 AS w FROM orders;",
		"SELECT w, missing_col FROM tmp;",
		tail,
	)

	return strings.Join(lines, "\n")
}

// TestScriptCatalogBuiltOncePerUse edits the last statement of a script
// with many DECLAREs. Every DECLARE comes from the statement cache, and the
// catalog must be rebuilt only when a statement is analyzed again, not once
// per replayed DECLARE. The results must match a fresh engine opened on the
// same text after every edit.
func TestScriptCatalogBuiltOncePerUse(t *testing.T) {
	t.Parallel()

	const decls = 40

	eng := newScriptCatalogTestEngine(t)
	const uri = "untitled:declares.sql"
	text := declareScript(decls, "SELECT 1;")
	eng.OpenDocument(uri, text, 1, nil)

	tails := []string{
		"SELECT 12;",
		"SELECT v_3 + v_7;",
		"DECLARE late STRING DEFAULT 'x';",
		"SELECT late, w FROM tmp;",
		"SELECT nope FROM tmp;",
	}

	cur := text
	for i, tail := range tails {
		start := strings.LastIndexByte(cur, '\n') + 1
		idx := syntax.NewLineIndex(cur)
		rng := syntax.Range{Start: idx.PositionAt(start), End: idx.PositionAt(len(cur))}

		before := eng.catalogBuilds.Load()
		analysesBefore := eng.freshAnalyses.Load()
		require.NoError(t, eng.ChangeDocument(uri, i+2, []syntax.TextChange{{Range: &rng, Text: tail}}))
		cur = cur[:start] + tail

		builds := eng.catalogBuilds.Load() - before
		analyses := eng.freshAnalyses.Load() - analysesBefore
		require.Equal(t, uint64(1), analyses, tail)
		// One catalog per pass, plus one rebuild before the edited
		// statement is analyzed against the replayed variables.
		assert.LessOrEqual(t, builds, uint64(2), tail)

		fresh := newScriptCatalogTestEngine(t)
		fresh.OpenDocument(uri, cur, 1, nil)
		assert.Equal(t, viewScriptSnapshot(t, fresh, uri), viewScriptSnapshot(t, eng, uri), tail)
	}

	view := viewScriptSnapshot(t, eng, uri)
	require.Len(t, view.DeclaredVars, decls)
	assert.Contains(t, view.TempTables, "p.d.tmp")
	assert.Contains(t, view.AnalyzeErrs[len(view.AnalyzeErrs)-1], "nope")
}
