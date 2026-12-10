package analysis_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/analysis"
	"github.com/paulourio/bqlang/internal/syntax"
)

// A root table path expects a table: catalog tables rank ahead of datasets
// and projects whose names match as well, and an empty prefix offers the
// cached tables of starred and most-used datasets, never other datasets'.
func TestRootTableCompletionRanksTablesAndOffersHotDatasets(t *testing.T) {
	t.Parallel()

	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "home"
	opts.BigQueryAPIEnabled = false
	opts.CacheDir = t.TempDir()
	opts.CacheTTLSeconds = 3600

	table := func(project, dataset, name string) catalog.TableSummary {
		return catalog.TableSummary{Ref: catalog.TableRef{Project: project, Dataset: dataset, Table: name}, Type: catalog.TableTypeTable}
	}

	// Listings live on disk only, as after a restart: tables held in memory
	// are offered at any prefix.
	seed, err := catalog.NewStore(opts)
	require.NoError(t, err)

	seed.PutProjects([]catalog.ProjectSummary{{ID: "home"}, {ID: "pub"}})
	seed.PutDatasetList("pub", []catalog.DatasetSummary{
		{Ref: catalog.DatasetRef{Project: "pub", Dataset: "covid19_aha"}},
		{Ref: catalog.DatasetRef{Project: "pub", Dataset: "covid19_nyt"}},
	})
	seed.PutTableList("pub", "covid19_nyt", []catalog.TableSummary{
		table("pub", "covid19_nyt", "covid_cases"), table("pub", "covid19_nyt", "sales_3040_daily"), table("pub", "covid19_nyt", "a3b0c4d0"),
	})
	seed.PutTableList("hot", "starred", []catalog.TableSummary{table("hot", "starred", "orders"), table("hot", "starred", "users")})
	seed.PutTableList("hot", "used", []catalog.TableSummary{table("hot", "used", "events")})
	require.NoError(t, seed.Close())

	// A dataset last opened a month ago is no longer warm.
	old, err := catalog.NewStore(opts, catalog.WithClock(func() time.Time { return time.Now().Add(-30 * 24 * time.Hour) }))
	require.NoError(t, err)
	old.PutTableList("cold", "unused", []catalog.TableSummary{table("cold", "unused", "ledger")})
	require.NoError(t, old.Close())

	store, err := catalog.NewStore(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	store.SetIndexConfig(catalog.IndexConfig{PriorityDatasets: []catalog.DatasetRef{{Project: "hot", Dataset: "starred"}}})
	store.RecordDatasetHit("hot", "used")

	eng, err := analysis.NewEngine(store, opts)
	require.NoError(t, err)

	complete := func(name, doc string) (*analysis.CompletionList, string) {
		cursor := strings.Index(doc, "|")
		src := doc[:cursor] + doc[cursor+1:]
		uri := fmt.Sprintf("file:///%s.sql", name)
		eng.OpenDocument(uri, src, 1, nil)
		t.Cleanup(func() { eng.CloseDocument(uri) })

		list, compErr := eng.Complete(t.Context(), uri, syntax.NewLineIndex(src).PositionAt(cursor))
		require.NoError(t, compErr)

		return list, src
	}

	t.Run("a prefix ranks matching tables ahead of matching datasets", func(t *testing.T) {
		t.Parallel()

		list, _ := complete("rank_prefix", "SELECT * FROM cov|")
		tbl := findCompletionByDetail(t, list, "pub.covid19_nyt.covid_cases")
		ds := findCompletionByDetail(t, list, "pub.covid19_aha")

		assert.Less(t, tbl.SortText, ds.SortText)
	})

	t.Run("a prefix starting with a digit matches tables by substring, then subsequence", func(t *testing.T) {
		t.Parallel()

		list, src := complete("rank_digits", "SELECT * FROM 3040|")
		sub := findCompletionByDetail(t, list, "pub.covid19_nyt.sales_3040_daily")

		assert.Equal(t, "SELECT * FROM pub.covid19_nyt.sales_3040_daily", applyCompletionEdit(t, src, sub))

		list, _ = complete("rank_digits_fuzzy", "SELECT * FROM 3b0|")
		_ = findCompletionByDetail(t, list, "pub.covid19_nyt.a3b0c4d0")
	})

	t.Run("an empty prefix offers starred then used datasets' tables", func(t *testing.T) {
		t.Parallel()

		list, src := complete("rank_empty", "SELECT * FROM |")
		assert.True(t, list.IsIncomplete)

		starred := findCompletionByDetail(t, list, "hot.starred.orders")
		used := findCompletionByDetail(t, list, "hot.used.events")
		project := findCompletionByDetail(t, list, "GCP Project")

		assert.Equal(t, "orders", starred.Label)
		assert.Less(t, starred.SortText, used.SortText)
		assert.Less(t, used.SortText, project.SortText)
		assert.Equal(t, "SELECT * FROM hot.starred.orders", applyCompletionEdit(t, src, starred))

		for _, it := range list.Items {
			assert.NotEqual(t, "cold.unused.ledger", it.Detail, "a dataset neither starred nor recently used stays out")
		}
	})

	t.Run("an empty prefix inside a backtick inserts within it", func(t *testing.T) {
		t.Parallel()

		list, src := complete("rank_empty_bt", "SELECT * FROM `|")
		used := findCompletionByDetail(t, list, "hot.used.events")

		assert.Equal(t, "SELECT * FROM `hot.used.events", applyCompletionEdit(t, src, used))
	})
}

// An empty root table path reads at most 8 starred or used datasets and 25
// tables from each; 8 datasets of 25 tables come back whole.
func TestRootTableCompletionHotDatasetBounds(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ datasets, tables, wantDatasets, wantTables int }{
		{8, 25, 8, 25},
		{9, 26, 8, 25},
	} {
		opts := bqconfig.DefaultLSPOptions()
		opts.DefaultProject = "home"
		opts.BigQueryAPIEnabled = false
		opts.CacheDir = t.TempDir()
		opts.CacheTTLSeconds = 3600

		// Listed long ago: only starring makes these datasets hot.
		seed, err := catalog.NewStore(opts, catalog.WithClock(func() time.Time { return time.Now().Add(-20 * 24 * time.Hour) }))
		require.NoError(t, err)

		var starred []catalog.DatasetRef

		for d := range tc.datasets {
			ds := fmt.Sprintf("ds%d", d)
			starred = append(starred, catalog.DatasetRef{Project: "hot", Dataset: ds})

			tables := make([]catalog.TableSummary, tc.tables)
			for i := range tables {
				tables[i] = catalog.TableSummary{Ref: catalog.TableRef{Project: "hot", Dataset: ds, Table: fmt.Sprintf("t%02d", i)}, Type: catalog.TableTypeTable}
			}

			seed.PutTableList("hot", ds, tables)
		}

		require.NoError(t, seed.Close())

		store, err := catalog.NewStore(opts)
		require.NoError(t, err)

		store.SetIndexConfig(catalog.IndexConfig{PriorityDatasets: starred})

		eng, err := analysis.NewEngine(store, opts)
		require.NoError(t, err)

		const src = "SELECT * FROM "

		uri := fmt.Sprintf("file:///bounds_%d.sql", tc.datasets)
		eng.OpenDocument(uri, src, 1, nil)

		list, err := eng.Complete(t.Context(), uri, syntax.NewLineIndex(src).PositionAt(len(src)))
		require.NoError(t, err)

		perDataset := map[string]int{}

		for _, it := range list.Items {
			if rest, ok := strings.CutPrefix(it.Detail, "hot."); ok {
				ds, _, _ := strings.Cut(rest, ".")
				perDataset[ds]++
			}
		}

		assert.Len(t, perDataset, tc.wantDatasets, "%d starred datasets", tc.datasets)

		for ds, n := range perDataset {
			assert.Equal(t, tc.wantTables, n, "%s with %d tables", ds, tc.tables)
		}

		eng.CloseDocument(uri)
		require.NoError(t, store.Close())
	}
}
