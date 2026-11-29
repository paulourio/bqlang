package analysis

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
)

// catalogChangeFixture is a store with tables t_0..t_{n-1} and a document
// whose statement i reads t_i, plus one statement that reads a missing
// table and one that reads a wildcard table.
type catalogChangeFixture struct {
	store *catalog.Store
	eng   *Engine
	text  string
}

const catalogChangeURI = "untitled:catalog_changes.sql"

func catalogChangeTableMeta(i int, cols ...string) *catalog.TableMeta {
	meta := &catalog.TableMeta{
		Ref:  catalog.TableRef{Project: "p", Dataset: "d", Table: fmt.Sprintf("t_%d", i)},
		Type: catalog.TableTypeTable,
	}
	for _, c := range append([]string{"id"}, cols...) {
		meta.Schema = append(meta.Schema, catalog.ColumnMeta{Name: c, Type: "INT64"})
	}

	return meta
}

func newCatalogChangeStore(t *testing.T, n int) *catalog.Store {
	t.Helper()

	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = ""
	opts.BigQueryAPIEnabled = false
	opts.DefaultProject = "p"
	opts.DefaultDataset = "d"
	store, err := catalog.NewStore(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	for i := range n {
		store.PutTable(catalogChangeTableMeta(i))
	}

	return store
}

func catalogChangeDocument(n int) string {
	lines := make([]string, 0, n+2)
	for i := range n {
		lines = append(lines, fmt.Sprintf("SELECT id, extra FROM t_%d;", i))
	}

	lines = append(lines, "SELECT id FROM missing_table;", "SELECT id FROM `p.d.t_*`;")

	return strings.Join(lines, "\n")
}

func newCatalogChangeFixture(t *testing.T, n int) *catalogChangeFixture {
	t.Helper()

	store := newCatalogChangeStore(t, n)
	eng, err := NewEngine(store, bqconfig.DefaultLSPOptions())
	require.NoError(t, err)

	f := &catalogChangeFixture{store: store, eng: eng, text: catalogChangeDocument(n)}
	eng.OpenDocument(catalogChangeURI, f.text, 1, &DocumentConfig{Store: store})

	return f
}

// reanalyzed runs a pass and returns how many statements were analyzed
// again, checking the snapshot against a fresh engine on the same store.
func (f *catalogChangeFixture) reanalyzed(t *testing.T) uint64 {
	t.Helper()

	before := f.eng.freshAnalyses.Load()
	got := viewScriptSnapshot(t, f.eng, catalogChangeURI)
	analyzed := f.eng.freshAnalyses.Load() - before

	fresh, err := NewEngine(f.store, bqconfig.DefaultLSPOptions())
	require.NoError(t, err)
	fresh.OpenDocument(catalogChangeURI, f.text, 1, &DocumentConfig{Store: f.store})
	assert.Equal(t, viewScriptSnapshot(t, fresh, catalogChangeURI), got)

	return analyzed
}

// TestCatalogUpdateReanalyzesOnlyDependentStatements checks which cached
// statements a catalog update makes stale: the statements that read the
// updated table, the wildcard statement, and the statement that missed a
// table when the update is near enough to change its "did you mean" hint.
// Every pass must equal a fresh analysis, so a hint left stale fails.
func TestCatalogUpdateReanalyzesOnlyDependentStatements(t *testing.T) {
	t.Parallel()

	const n = 20

	f := newCatalogChangeFixture(t, n)
	require.Zero(t, f.reanalyzed(t))

	// A schema change of t_3 adds the column statement 3 reads.
	f.store.PutTable(catalogChangeTableMeta(3, "extra"))
	f.eng.InvalidateCatalog(catalog.TableRef{Project: "p", Dataset: "d", Table: "t_3"})
	assert.Equal(t, uint64(2), f.reanalyzed(t), "t_3 reader and wildcard statements; t_3 is far from missing_table")

	// A table no statement reads, far from every missed name.
	f.store.PutTable(&catalog.TableMeta{
		Ref:    catalog.TableRef{Project: "p", Dataset: "d", Table: "orders"},
		Schema: []catalog.ColumnMeta{{Name: "id", Type: "INT64"}},
	})
	f.eng.InvalidateCatalog(catalog.TableRef{Project: "p", Dataset: "d", Table: "orders"})
	assert.Equal(t, uint64(1), f.reanalyzed(t), "wildcard statement only")

	// A table no statement reads, one edit from missing_table: it becomes
	// that statement's suggestion.
	f.store.PutTable(&catalog.TableMeta{
		Ref:    catalog.TableRef{Project: "p", Dataset: "d", Table: "missing_tablx"},
		Schema: []catalog.ColumnMeta{{Name: "id", Type: "INT64"}},
	})
	f.eng.InvalidateCatalog(catalog.TableRef{Project: "p", Dataset: "d", Table: "missing_tablx"})
	assert.Equal(t, uint64(2), f.reanalyzed(t), "missing-table and wildcard statements")

	// A zero ref means any table may have changed.
	f.eng.InvalidateCatalog(catalog.TableRef{})
	assert.Equal(t, uint64(n+2), f.reanalyzed(t))

	// A ref without project and dataset, as bqpls.refreshTable passes what
	// the user typed, may name t_5 under the defaults.
	f.store.PutTable(catalogChangeTableMeta(5, "extra"))
	f.eng.InvalidateCatalog(catalog.TableRef{Table: "t_5"})
	assert.Equal(t, uint64(n+2), f.reanalyzed(t))

	// No update: everything stays cached.
	assert.Zero(t, f.reanalyzed(t))
}

// TestCatalogChangeLogBound changes t_1 and then fills the change log with
// updates for a table no statement reads. While the log holds the t_1
// change, only its dependents are analyzed again. One more update drops the
// older half of the log, t_1's change with it, so every statement analyzed
// before the dropped changes is analyzed again; keeping the t_1 reader
// cached would leave it stale.
func TestCatalogChangeLogBound(t *testing.T) {
	t.Parallel()

	const n = 5

	unrelated := catalog.TableRef{Project: "p", Dataset: "d", Table: "unrelated"}
	fill := func(f *catalogChangeFixture, updates int) {
		f.store.PutTable(catalogChangeTableMeta(1, "extra"))
		f.eng.InvalidateCatalog(catalog.TableRef{Project: "p", Dataset: "d", Table: "t_1"})
		for range updates - 1 {
			f.eng.InvalidateCatalog(unrelated)
		}
	}

	under := newCatalogChangeFixture(t, n)
	fill(under, maxCatalogChanges)
	assert.Zero(t, under.eng.catalogLogDrops.Load())
	assert.Equal(t, uint64(2), under.reanalyzed(t), "t_1 reader and wildcard statements")

	over := newCatalogChangeFixture(t, n)
	fill(over, maxCatalogChanges+1)
	assert.Equal(t, uint64(1), over.eng.catalogLogDrops.Load())
	assert.Len(t, over.eng.catalogChanges, maxCatalogChanges/2+1)
	assert.Equal(t, uint64(n+2), over.reanalyzed(t), "every statement predates the dropped changes")
	assert.Zero(t, over.reanalyzed(t))
}

// TestSuggestionChecksStayFlatAcrossUpdates checks that a pass tests each
// catalog change against a cached statement's suggestion targets once. The
// statement that misses missing_table keeps its cached analysis through
// updates too far from its target to change the hint; before the
// validated generation was recorded, pass k tested all k changes again.
// A near update afterwards must still re-analyze it.
func TestSuggestionChecksStayFlatAcrossUpdates(t *testing.T) {
	t.Parallel()

	const updates = 40

	f := newCatalogChangeFixture(t, 3)
	viewScriptSnapshot(t, f.eng, catalogChangeURI)

	far := catalog.TableRef{Project: "p", Dataset: "d", Table: "unrelated_far_away"}
	for k := 1; k <= updates; k++ {
		f.eng.InvalidateCatalog(far)

		before := f.eng.suggestionChecks.Load()
		viewScriptSnapshot(t, f.eng, catalogChangeURI)
		require.Equal(t, uint64(1), f.eng.suggestionChecks.Load()-before, "pass after update %d", k)
	}

	before := f.eng.suggestionChecks.Load()
	viewScriptSnapshot(t, f.eng, catalogChangeURI)
	assert.Zero(t, f.eng.suggestionChecks.Load()-before, "control: a pass without a new change tests none")

	near := catalog.TableRef{Project: "p", Dataset: "d", Table: "missing_tabel"}
	f.store.PutTable(&catalog.TableMeta{Ref: near, Type: catalog.TableTypeTable, Schema: []catalog.ColumnMeta{{Name: "id", Type: "INT64"}}})
	f.eng.InvalidateCatalog(near)
	assert.Equal(t, uint64(2), f.reanalyzed(t), "missing-table and wildcard statements, as a fresh analysis gives")
}
