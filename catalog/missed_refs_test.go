package catalog_test

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/goccy/go-googlesql"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
)

// TestMissedRefsMatchesSnapshotDiff checks MissedRefs against what it
// replaces: the set of misses after a statement, minus the set before it,
// plus the misses the statement names. Statements name random subsets of a
// few tables, some present, so later statements repeat earlier misses.
//
// The test is not parallel: analysis calls on the shared WASM runtime must
// be serialized (see Catalog).
func TestMissedRefsMatchesSnapshotDiff(t *testing.T) {
	lspOpts := bqconfig.DefaultLSPOptions()
	lspOpts.CacheDir = ""
	lspOpts.DefaultProject = "p"
	lspOpts.DefaultDataset = "d"

	store, err := catalog.NewStore(lspOpts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	for _, name := range []string{"t0", "t3"} {
		store.PutTable(&catalog.TableMeta{
			Ref:    catalog.TableRef{Project: "p", Dataset: "d", Table: name},
			Type:   catalog.TableTypeTable,
			Schema: []catalog.ColumnMeta{{Name: "id", Type: "INT64"}},
		})
	}

	opts := catalog.DefaultLSPLanguageOptions()
	cat, err := catalog.NewCatalogForAnalysis(store, opts, nil)
	require.NoError(t, err)

	analyzerOpts, err := googlesql.NewAnalyzerOptions(opts)
	require.NoError(t, err)

	keySet := func(refs []catalog.TableRef) map[string]struct{} {
		out := make(map[string]struct{}, len(refs))
		for _, r := range refs {
			out[strings.ToLower(r.FullName())] = struct{}{}
		}

		return out
	}

	rng := rand.New(rand.NewPCG(1, 2))
	for i := range 60 {
		var names []string
		for j := range 6 {
			if rng.IntN(3) == 0 {
				// Vary the case so the lower-case index is exercised.
				name := fmt.Sprintf("t%d", j)
				if rng.IntN(2) == 0 {
					name = strings.ToUpper(name)
				}

				names = append(names, "d."+name)
			}
		}

		if len(names) == 0 {
			continue
		}

		before := keySet(cat.UnresolvedRefs())
		mark := cat.Mark()

		sql := "SELECT 1 AS x FROM " + strings.Join(names, ", ")
		_, _ = googlesql.AnalyzeStatement(sql, analyzerOpts, cat.GoogleSQLCatalog(), cat.TypeFactory())

		referenced := make(map[string]struct{}, len(names))
		for _, n := range names {
			referenced[strings.ToLower("p."+n)] = struct{}{}
		}

		var want []catalog.TableRef
		for _, ref := range cat.UnresolvedRefs() {
			key := strings.ToLower(ref.FullName())
			_, existed := before[key]
			_, inStmt := referenced[key]
			if !existed || inStmt {
				want = append(want, ref)
			}
		}

		got, _ := cat.MissedRefs(mark, referenced)
		require.Equal(t, want, got, "statement %d: %s", i, sql)
	}

	require.NotEmpty(t, cat.UnresolvedRefs(), "the statements miss tables")
}
