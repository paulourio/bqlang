package linter_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/linter"
)

func newM2RegressionStore(t *testing.T) *catalog.Store {
	t.Helper()

	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "proj"
	opts.DefaultDataset = "demo"
	opts.BigQueryAPIEnabled = false
	opts.CacheDir = ""

	store, err := catalog.NewStore(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	put := func(dataset, table string, cols []catalog.ColumnMeta) {
		m := &catalog.TableMeta{
			Ref:    catalog.TableRef{Project: "proj", Dataset: dataset, Table: table},
			Type:   catalog.TableTypeTable,
			Schema: cols,
		}
		m.Normalize(m.Ref)
		store.PutTable(m)
	}

	put("demo", "events", []catalog.ColumnMeta{
		{Name: "id", Type: "INT64", Mode: catalog.ModeNullable},
		{Name: "a", Type: "STRING", Mode: catalog.ModeNullable},
	})
	put("demo", "Events", []catalog.ColumnMeta{
		{Name: "id", Type: "INT64", Mode: catalog.ModeNullable},
		{Name: "b", Type: "STRING", Mode: catalog.ModeNullable},
	})
	put("ds", "t", []catalog.ColumnMeta{
		{Name: "a", Type: "STRING", Mode: catalog.ModeNullable},
	})

	return store
}

func TestTODO02DropTempTableResolvesPermanentTable(t *testing.T) {
	t.Parallel()

	store := newM2RegressionStore(t)
	l := newReproLinter(t, store, bqconfig.ResolveModeTrue, []string{"RF01"}, nil)

	cases := []struct {
		name string
		sql  string
	}{
		{
			name: "top_level_drop_table",
			sql: strings.Join([]string{
				"CREATE TEMP TABLE events AS SELECT 1 AS temp_col;",
				"SELECT temp_col FROM events;",
				"DROP TABLE events;",
				"SELECT id FROM events;",
			}, "\n"),
		},
		{
			name: "top_level_drop_if_exists_session",
			sql: strings.Join([]string{
				"CREATE TEMP TABLE events AS SELECT 1 AS temp_col;",
				"SELECT temp_col FROM _SESSION.events;",
				"DROP TABLE IF EXISTS _SESSION.events;",
				"SELECT id FROM events;",
			}, "\n"),
		},
		{
			name: "begin_end_intra_statement_drop_table",
			sql: strings.Join([]string{
				"BEGIN",
				"  CREATE TEMP TABLE events AS SELECT 1 AS temp_col;",
				"  SELECT temp_col FROM events;",
				"  DROP TABLE events;",
				"  SELECT id FROM events;",
				"END;",
			}, "\n"),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			parsed, err := l.ParseInput(t.Context(), tc.sql, linter.CheckOptions{Filename: "todo02.sql"})
			require.NoError(t, err)
			defer parsed.Release()

			refs := parsed.TableRefs("proj", "demo")
			assert.Contains(t, refs, catalog.TableRef{Project: "proj", Dataset: "demo", Table: "events"},
				"permanent proj.demo.events read after DROP TABLE must appear in TableRefs")

			diags, err := l.Check(t.Context(), tc.sql, linter.CheckOptions{Filename: "todo02.sql"})
			require.NoError(t, err)
			assert.Empty(t, diags, "pre-drop SELECT temp_col and post-drop SELECT id must both compile cleanly")
		})
	}
}

func TestTODO03CaseDistinctTableRefsPreserved(t *testing.T) {
	t.Parallel()

	store := newM2RegressionStore(t)
	l := newReproLinter(t, store, bqconfig.ResolveModeTrue, []string{"RF01"}, nil)

	cases := []struct {
		name string
		sql  string
	}{
		{
			name: "lower_before_upper",
			sql:  "SELECT e1.a, e2.b FROM proj.demo.events AS e1 JOIN proj.demo.Events AS e2 USING (id);",
		},
		{
			name: "upper_before_lower",
			sql:  "SELECT e1.a, e2.b FROM proj.demo.Events AS e2 JOIN proj.demo.events AS e1 USING (id);",
		},
	}

	wantLower := catalog.TableRef{Project: "proj", Dataset: "demo", Table: "events"}
	wantUpper := catalog.TableRef{Project: "proj", Dataset: "demo", Table: "Events"}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			parsed, err := l.ParseInput(t.Context(), tc.sql, linter.CheckOptions{Filename: "todo03.sql"})
			require.NoError(t, err)
			defer parsed.Release()

			refs := parsed.TableRefs("proj", "demo")
			assert.True(t, slices.Contains(refs, wantLower), "expected %+v in %+v", wantLower, refs)
			assert.True(t, slices.Contains(refs, wantUpper), "expected %+v in %+v", wantUpper, refs)

			diags, err := l.Check(t.Context(), tc.sql, linter.CheckOptions{Filename: "todo03.sql"})
			require.NoError(t, err)
			assert.Empty(t, diags)

			dBefore := linter.ComputeSchemaDigestWithCatalog(t.Context(), store, true, refs, nil, nil, 0)
			// Mutate proj.demo.Events in a cloned store and verify digest changes even when lower came first.
			store2 := newM2RegressionStore(t)
			mUpper := &catalog.TableMeta{
				Ref:  wantUpper,
				Type: catalog.TableTypeTable,
				Schema: []catalog.ColumnMeta{
					{Name: "id", Type: "INT64", Mode: catalog.ModeNullable},
					{Name: "b", Type: "STRING", Mode: catalog.ModeNullable},
					{Name: "extra", Type: "INT64", Mode: catalog.ModeNullable},
				},
			}
			mUpper.Normalize(mUpper.Ref)
			store2.PutTable(mUpper)

			dAfter := linter.ComputeSchemaDigestWithCatalog(t.Context(), store2, true, refs, nil, nil, 0)
			assert.NotEqual(t, dBefore, dAfter, "schema digest must track both case-distinct tables")
		})
	}
}

func TestTODO04ExcludeImplicitArrayJoinsAndSelfAliasControl(t *testing.T) {
	t.Parallel()

	store := newM2RegressionStore(t)
	l := newReproLinter(t, store, bqconfig.ResolveModeTrue, []string{"RF01"}, nil)

	t.Run("implicit_array_join_excluded", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name string
			sql  string
		}{
			{
				name: "cross_join_implicit_array",
				sql:  "WITH seed AS (SELECT [1, 2] AS items) SELECT item FROM seed AS s CROSS JOIN s.items AS item;",
			},
			{
				name: "cross_join_unnest_parity",
				sql:  "WITH seed AS (SELECT [1, 2] AS items) SELECT item FROM seed AS s CROSS JOIN UNNEST(s.items) AS item;",
			},
			{
				name: "correlated_subquery_array_join",
				sql:  "WITH seed AS (SELECT [1, 2] AS items) SELECT 1 FROM seed AS s WHERE EXISTS (SELECT 1 FROM s.items AS item);",
			},
			{
				name: "pipe_join_implicit_array",
				sql:  "WITH seed AS (SELECT [1, 2] AS items) FROM seed AS s |> JOIN s.items AS item |> SELECT item;",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				parsed, err := l.ParseInput(t.Context(), tc.sql, linter.CheckOptions{Filename: "todo04.sql"})
				require.NoError(t, err)
				defer parsed.Release()

				refs := parsed.TableRefs("proj", "demo")
				assert.Empty(t, refs, "implicit array join %s must not emit external TableRefs", tc.name)
			})
		}
	})

	t.Run("self_aliased_catalog_table_preserved", func(t *testing.T) {
		t.Parallel()
		sql := "SELECT demo.id FROM demo.events AS demo;"
		parsed, err := l.ParseInput(t.Context(), sql, linter.CheckOptions{Filename: "todo04_ctrl.sql"})
		require.NoError(t, err)
		defer parsed.Release()

		refs := parsed.TableRefs("proj", "demo")
		assert.Contains(t, refs, catalog.TableRef{Project: "proj", Dataset: "demo", Table: "events"})
	})
}

func TestP217CheckAndFixPreparedHonorsResolveDirectiveAndDefaults(t *testing.T) {
	t.Parallel()

	store := newM2RegressionStore(t)

	t.Run("prepared_input_suppresses_semantic_and_resolution_rules_when_directive_disables_resolve", func(t *testing.T) {
		t.Parallel()
		sql := strings.Join([]string{
			"-- bqlang: lint.resolve = false",
			`-- bqlang: lint.select = ["RF01", "CV04", "BQL004"]`,
			"SELECT nonexistent_col, COUNT(1) FROM proj.ds.t;",
		}, "\n")

		// Prepare first with ResolveModeTrue on a linter that ignores directives?
		// Or verify CheckPrepared/FixPrepared when a pre-resolved input has AnalyzeErr + Resolved populated.
		prepLinter := newReproLinter(t, store, bqconfig.ResolveModeTrue, []string{"RF01", "CV04", "BQL004"}, nil)
		parsed, err := prepLinter.ParseInput(t.Context(), sql, linter.CheckOptions{
			Filename: "p217.sql",
		})
		require.NoError(t, err)
		prepared, err := prepLinter.AnalyzeParsed(t.Context(), parsed, store)
		require.NoError(t, err)

		// Even if a caller passes a pre-analyzed PreparedInput (with ResolveMode=true and Store set),
		// `-- bqlang: lint.resolve = false` in CheckPrepared and FixPrepared must suppress semantic/RF01.
		prepared.ResolveMode = bqconfig.ResolveModeTrue
		prepared.Store = store

		diags, err := prepLinter.CheckPrepared(t.Context(), prepared)
		require.NoError(t, err)
		require.Len(t, diags, 1, "expected only non-resolved CV04, got %+v", diags)
		assert.Equal(t, "CV04", diags[0].Code)

		fixRes, err := prepLinter.FixPrepared(t.Context(), prepared, linter.FixOptions{
			CheckOptions: linter.CheckOptions{Filename: "p217.sql"},
			UnsafeFixes:  true,
		})
		require.NoError(t, err)
		assert.Contains(t, fixRes.Source, "COUNT(*)")
		for _, d := range fixRes.Remaining {
			assert.NotEqual(t, "semantic", d.Code)
			assert.NotEqual(t, "RF01", d.Code)
		}
	})

	t.Run("CheckWithMeta_prefers_configured_default_project_and_dataset", func(t *testing.T) {
		t.Parallel()
		emptyOpts := bqconfig.DefaultLSPOptions()
		emptyOpts.BigQueryAPIEnabled = false
		emptyStore, err := catalog.NewStore(emptyOpts)
		require.NoError(t, err)
		t.Cleanup(func() { _ = emptyStore.Close() })

		m := &catalog.TableMeta{
			Ref:  catalog.TableRef{Project: "custom_proj", Dataset: "custom_ds", Table: "events"},
			Type: catalog.TableTypeTable,
			Schema: []catalog.ColumnMeta{
				{Name: "id", Type: "INT64", Mode: catalog.ModeNullable},
			},
		}
		m.Normalize(m.Ref)
		emptyStore.PutTable(m)

		l := newReproLinter(t, emptyStore, bqconfig.ResolveModeTrue, []string{"CV04"}, nil)
		res, err := l.CheckWithMeta(t.Context(), "SELECT id FROM events;", linter.CheckOptions{
			Filename: "defaults.sql",
			ClientLSP: &bqconfig.LSPOptions{
				DefaultProject: "custom_proj",
				DefaultDataset: "custom_ds",
			},
			ClientLSPDefined: bqconfig.LSPDefinedFields{
				DefaultProject: true,
				DefaultDataset: true,
			},
		})
		require.NoError(t, err)
		assert.Contains(t, res.TableRefs, catalog.TableRef{
			Project: "custom_proj",
			Dataset: "custom_ds",
			Table:   "events",
		})
	})
}

func TestP216FixJinjaStatementDirective(t *testing.T) {
	t.Parallel()

	sql := strings.Join([]string{
		`-- bqlang: lint.select = ["CV04", "BQL004"]`,
		"{% if flag %}",
		"SELECT 1;",
		"{% endif %}",
		`-- bqlang: lint.unfixable = ["CV04"]`,
		"SELECT COUNT(1) FROM proj.ds.t;",
	}, "\n")

	l := newReproLinter(t, nil, bqconfig.ResolveModeFalse, []string{"CV04", "BQL004"}, nil)
	res, err := l.Fix(t.Context(), sql, linter.FixOptions{
		CheckOptions: linter.CheckOptions{Filename: "p216_fix.sql"},
	})
	require.NoError(t, err)
	assert.False(t, res.Changed, "statement-level lint.unfixable inside Jinja template must block CV04 autofix")
	assert.Contains(t, res.Source, "COUNT(1)")
	require.Len(t, res.Remaining, 1)
	assert.Equal(t, "CV04", res.Remaining[0].Code)
}
