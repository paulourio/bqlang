package analysis_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/analysis"
	"github.com/paulourio/bqlang/internal/syntax"
)

// A root table path expects a table: catalog tables rank ahead of datasets
// and projects whose names match as well.
func TestRootTableCompletionRanksTablesAheadOfDatasets(t *testing.T) {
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
		table("pub", "covid19_nyt", "covid_cases"),
	})
	require.NoError(t, seed.Close())

	store, err := catalog.NewStore(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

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
}
