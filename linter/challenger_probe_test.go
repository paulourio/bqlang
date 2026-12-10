package linter_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/linter"
)

func TestChallenger_LinterRegressions(t *testing.T) {
	t.Run("P1_09_StatementIgnoreBQL001_SuppressesIgnoreNextLine", func(t *testing.T) {
		l := newReproLinter(t, nil, bqconfig.ResolveModeFalse, []string{"AL01", "BQL001", "BQL004"}, nil)
		sql := strings.Join([]string{
			"SELECT 1;",
			`-- bqlang: lint.ignore = ["BQL001"]`,
			"-- bqlint: ignore-next-line AL01",
			"SELECT 2;",
		}, "\n")

		diags, err := l.Check(t.Context(), sql, linter.CheckOptions{Filename: "p109_next_line.sql"})
		require.NoError(t, err)
		for _, d := range diags {
			assert.NotEqual(t, "BQL001", d.Code,
				"statement-level lint.ignore=[BQL001] must suppress BQL001 on ignore-next-line targeting that statement: %+v", d)
		}
	})

	t.Run("TODO_04_CorrelatedSubqueryArrayJoinExcluded", func(t *testing.T) {
		store := newM2RegressionStore(t)
		l := newReproLinter(t, store, bqconfig.ResolveModeTrue, []string{"RF01"}, nil)
		corrSQL := "WITH seed AS (SELECT [1, 2] AS items) SELECT (SELECT COUNT(*) FROM s.items) FROM seed AS s;"

		parsed, err := l.ParseInput(t.Context(), corrSQL, linter.CheckOptions{Filename: "todo04_corr.sql"})
		require.NoError(t, err)
		prep, err := l.AnalyzeParsed(t.Context(), parsed, store)
		require.NoError(t, err)

		refs := linter.CollectPreparedTableRefs(prep, "proj", "demo")
		assert.Empty(t, refs, "correlated subquery FROM s.items over outer alias s must not become an external table ref, got %+v", refs)
	})

	t.Run("P2_17_AnalyzeParsedUsesClientLSPDefaultProjectAndDataset", func(t *testing.T) {
		opts := bqconfig.DefaultLSPOptions()
		opts.DefaultProject = "proj"
		opts.DefaultDataset = "ds"
		opts.BigQueryAPIEnabled = false
		opts.CacheDir = ""

		store, err := catalog.NewStore(opts)
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close() })

		m := &catalog.TableMeta{
			Ref:  catalog.TableRef{Project: "proj2", Dataset: "ds2", Table: "alt_tbl"},
			Type: catalog.TableTypeTable,
			Schema: []catalog.ColumnMeta{
				{Name: "alt_col", Type: "INT64", Mode: catalog.ModeNullable},
			},
		}
		m.Normalize(m.Ref)
		store.PutTable(m)

		lOff, err := linter.New(linter.WithStore(store), linter.WithResolve(bqconfig.ResolveModeFalse))
		require.NoError(t, err)
		t.Cleanup(func() { _ = lOff.Close() })

		sql := strings.Join([]string{
			"-- bqlang: lint.resolve = true",
			`-- bqlang: lint.select = ["RF01", "RF02", "BQL004"]`,
			"SELECT missing_col FROM alt_tbl;",
		}, "\n")

		res, err := lOff.CheckWithMeta(t.Context(), sql, linter.CheckOptions{
			Filename: "p217_defaults.sql",
			ClientLSP: &bqconfig.LSPOptions{
				DefaultProject: "proj2",
				DefaultDataset: "ds2",
			},
			ClientLSPDefined: bqconfig.LSPDefinedFields{
				DefaultProject: true,
				DefaultDataset: true,
			},
		})
		require.NoError(t, err)
		require.Len(t, res.TableRefs, 1)
		assert.Equal(t, "proj2.ds2.alt_tbl", res.TableRefs[0].FullName())

		var sawMissingCol bool
		for _, d := range res.Diagnostics {
			if strings.Contains(d.Message, "missing_col") {
				sawMissingCol = true
			}
		}
		assert.True(t, sawMissingCol, "AnalyzeParsed must resolve alt_tbl under ClientLSP proj2.ds2 and report missing_col, got %+v", res.Diagnostics)
	})
}
