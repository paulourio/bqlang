package linter_test

import (
	"fmt"
	"runtime"
	"slices"
	"strings"
	"testing"
	"unsafe"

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

func TestV1_1ST02ParenthesizedAndStructImplicitNames(t *testing.T) {
	t.Parallel()

	store := newM2RegressionStore(t)
	lUnres := newReproLinter(t, nil, bqconfig.ResolveModeFalse, []string{"ST02"}, nil)

	cases := []struct {
		name     string
		sql      string
		wantSafe bool
	}{
		{
			name:     "parenthesized_case_in_cte",
			sql:      "WITH cte AS (SELECT a, (CASE WHEN a IS NOT NULL THEN a END) FROM proj.demo.events) SELECT a FROM cte",
			wantSafe: false,
		},
		{
			name:     "parenthesized_subject_in_cte",
			sql:      "WITH cte AS (SELECT a, CASE WHEN (a) IS NOT NULL THEN (a) END FROM proj.demo.events) SELECT a FROM cte",
			wantSafe: false,
		},
		{
			name:     "struct_constructor_unaliased_field",
			sql:      "WITH cte AS (SELECT STRUCT(a, CASE WHEN a IS NOT NULL THEN a END) AS s FROM proj.demo.events) SELECT s.a FROM cte",
			wantSafe: false,
		},
		{
			name:     "struct_constructor_null_then_null_else_subject",
			sql:      "WITH cte AS (SELECT STRUCT(a, CASE WHEN a IS NULL THEN NULL ELSE a END) AS s FROM proj.demo.events) SELECT s.a FROM cte",
			wantSafe: false,
		},
		{
			name:     "struct_constructor_parenthesized_case",
			sql:      "WITH cte AS (SELECT STRUCT(a, (CASE WHEN a IS NOT NULL THEN a END)) AS s FROM proj.demo.events) SELECT s.a FROM cte",
			wantSafe: false,
		},
		{
			name:     "struct_constructor_parenthesized_subject",
			sql:      "WITH cte AS (SELECT STRUCT(a, CASE WHEN (a) IS NOT NULL THEN (a) END) AS s FROM proj.demo.events) SELECT s.a FROM cte",
			wantSafe: false,
		},
		{
			name:     "struct_constructor_coalesce_rewrite",
			sql:      "WITH cte AS (SELECT STRUCT(a, CASE WHEN a IS NULL THEN '0' ELSE a END) AS s FROM proj.demo.events) SELECT s.a FROM cte",
			wantSafe: true,
		},
		{
			name:     "struct_constructor_coalesce_parenthesized_subject",
			sql:      "WITH cte AS (SELECT STRUCT(a, CASE WHEN (a) IS NULL THEN '0' ELSE (a) END) AS s FROM proj.demo.events) SELECT s.a FROM cte",
			wantSafe: true,
		},
		{
			name:     "struct_constructor_explicit_alias_stays_safe",
			sql:      "WITH cte AS (SELECT STRUCT(a, CASE WHEN a IS NOT NULL THEN a END AS b) AS s FROM proj.demo.events) SELECT s.a, s.b FROM cte",
			wantSafe: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Empty(t, checkCompilerErrors(t, store, tc.sql), "original SQL must compile cleanly: %s", tc.sql)

			diags, err := lUnres.Check(t.Context(), tc.sql, linter.CheckOptions{Filename: "st02_v1_1.sql"})
			require.NoError(t, err)
			require.Len(t, diags, 1)
			require.Len(t, diags[0].Fixes, 1)
			if tc.wantSafe {
				assert.Equal(t, linter.ApplicabilitySafe, diags[0].Fixes[0].Applicability)
			} else {
				assert.Equal(t, linter.ApplicabilityUnsafe, diags[0].Fixes[0].Applicability)
			}

			res, err := lUnres.Fix(t.Context(), tc.sql, linter.FixOptions{
				CheckOptions: linter.CheckOptions{Filename: "st02_v1_1.sql"},
				UnsafeFixes:  false,
			})
			require.NoError(t, err)
			assert.Empty(t, checkCompilerErrors(t, store, res.Source), "fixed SQL must compile cleanly: %s -> %s", tc.sql, res.Source)
		})
	}
}

func TestV2_4SingleBacktickSessionTempTableTracking(t *testing.T) {
	t.Parallel()

	l := newReproLinter(t, nil, bqconfig.ResolveModeFalse, []string{"AL01"}, nil)
	ctx := t.Context()

	t.Run("drop_single_backtick_session_restores_permanent_ref", func(t *testing.T) {
		t.Parallel()
		sql := strings.Join([]string{
			"CREATE TEMP TABLE events (a INT64);",
			"DROP TABLE `_SESSION.events`;",
			"SELECT id FROM events;",
		}, "\n")
		p, err := l.ParseInput(ctx, sql, linter.CheckOptions{Filename: "v2_4_drop.sql"})
		require.NoError(t, err)
		defer p.Release()

		assert.Equal(t, []catalog.TableRef{{Project: "proj", Dataset: "demo", Table: "events"}}, p.TableRefs("proj", "demo"))
	})

	t.Run("create_and_read_single_backtick_session_excluded", func(t *testing.T) {
		t.Parallel()
		sql := strings.Join([]string{
			"CREATE TEMP TABLE `_SESSION.events` (a INT64);",
			"SELECT a FROM events;",
			"SELECT a FROM `_SESSION.events`;",
		}, "\n")
		p, err := l.ParseInput(ctx, sql, linter.CheckOptions{Filename: "v2_4_create.sql"})
		require.NoError(t, err)
		defer p.Release()

		assert.Empty(t, p.TableRefs("proj", "demo"))
	})

	t.Run("standalone_single_backtick_session_never_leaks_external", func(t *testing.T) {
		t.Parallel()
		sql := "SELECT a FROM `_SESSION.events`;\n"
		p, err := l.ParseInput(ctx, sql, linter.CheckOptions{Filename: "v2_4_standalone.sql"})
		require.NoError(t, err)
		defer p.Release()

		assert.Empty(t, p.TableRefs("proj", "demo"))
	})

	t.Run("begin_end_drop_single_backtick_session_restores_permanent_ref", func(t *testing.T) {
		t.Parallel()
		sql := strings.Join([]string{
			"BEGIN",
			"  CREATE TEMP TABLE events AS SELECT 1 AS temp_col;",
			"  SELECT temp_col FROM `_SESSION.events`;",
			"  DROP TABLE `_SESSION.events`;",
			"  SELECT id FROM events;",
			"END;",
		}, "\n")
		p, err := l.ParseInput(ctx, sql, linter.CheckOptions{Filename: "v2_4_begin.sql"})
		require.NoError(t, err)
		defer p.Release()

		assert.Equal(t, []catalog.TableRef{{Project: "proj", Dataset: "demo", Table: "events"}}, p.TableRefs("proj", "demo"))
	})

	t.Run("tvf_table_arg_single_backtick_session_excluded", func(t *testing.T) {
		t.Parallel()
		sql := "SELECT * FROM my_tvf(TABLE `_SESSION.events`);\n"
		p, err := l.ParseInput(ctx, sql, linter.CheckOptions{Filename: "v2_4_tvf.sql"})
		require.NoError(t, err)
		defer p.Release()

		assert.Empty(t, p.TableRefs("proj", "demo"))
	})
}

func TestV3_StructPreparedStatementSize(t *testing.T) {
	t.Parallel()

	if unsafe.Sizeof(uintptr(0)) == 8 {
		assert.Equal(t, uintptr(256), unsafe.Sizeof(linter.PreparedStatement{}),
			"PreparedStatement must remain packed at 256 bytes on 64-bit platforms")
	}
}

func measureDefaultDatasetOverrideCheck(t *testing.T, cachedTables int) (bytesPerOp, allocsPerOp uint64) {
	t.Helper()

	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "proj"
	opts.DefaultDataset = "ds_default"
	opts.BigQueryAPIEnabled = false
	opts.CacheDir = ""

	store, err := catalog.NewStore(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	cols := make([]catalog.ColumnMeta, 15)
	for c := range cols {
		cols[c] = catalog.ColumnMeta{Name: fmt.Sprintf("col_%02d", c), Type: "STRING"}
	}

	for i := range cachedTables {
		ds := "ds_default"
		if i%2 == 1 {
			ds = "ds_other"
		}

		store.PutTable(&catalog.TableMeta{
			Ref:    catalog.TableRef{Project: "proj", Dataset: ds, Table: fmt.Sprintf("tbl_%04d", i)},
			Type:   catalog.TableTypeTable,
			Schema: cols,
		})
	}

	l, err := linter.New(linter.WithResolve(bqconfig.ResolveModeTrue), linter.WithStore(store))
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })

	cfg := bqconfig.DefaultLoadedConfig()
	cfg.LSP.DefaultProject = "proj"
	cfg.LSP.DefaultDataset = "ds_other"
	cfg.LSPDefined.DefaultProject = true
	cfg.LSPDefined.DefaultDataset = true

	checkOpts := linter.CheckOptions{Filename: "override.sql", Config: cfg, Store: store}
	const sql = "SELECT col_00 FROM tbl_0001;\n"

	diags, err := l.Check(t.Context(), sql, checkOpts)
	require.NoError(t, err)
	require.Empty(t, diags)

	var m0, m1 runtime.MemStats
	const runs = 5
	runtime.ReadMemStats(&m0)
	for range runs {
		diags, err = l.Check(t.Context(), sql, checkOpts)
		require.NoError(t, err)
		require.Empty(t, diags)
	}
	runtime.ReadMemStats(&m1)

	return (m1.TotalAlloc - m0.TotalAlloc) / runs, (m1.Mallocs - m0.Mallocs) / runs
}

func TestV3_4BuildAnalysisStoreForDefaultsAllocationBound(t *testing.T) {
	b10, a10 := measureDefaultDatasetOverrideCheck(t, 10)
	b5000, a5000 := measureDefaultDatasetOverrideCheck(t, 5000)

	t.Logf("default_dataset override: 10 tables=%d B (%d allocs) | 5000 tables=%d B (%d allocs)", b10, a10, b5000, a5000)
	assert.Less(t, b5000, uint64(200*1024), "5000-cached-table default_dataset override must stay O(|referenced_tables|) (< 200 KB)")
	assert.LessOrEqual(t, a5000, a10*2+200, "allocs must not scale with unrelated cached tables")
}

func TestV3_7CollectPreparedTableRefsBeginEndTempScaling(t *testing.T) {
	ctx := t.Context()
	l, err := linter.New(linter.WithResolve(bqconfig.ResolveModeFalse))
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })

	const n = 2000
	var blk strings.Builder
	blk.WriteString("BEGIN\n  CREATE TEMP TABLE tmp_local AS SELECT 1 AS id;\n")
	for i := range n {
		fmt.Fprintf(&blk, "  SELECT id FROM ext_tbl_%d;\n", i)
	}
	blk.WriteString("END;\n")

	opts := linter.CheckOptions{Filename: "v3_7.sql", Config: bqconfig.DefaultLoadedConfig()}
	p, err := l.ParseInput(ctx, blk.String(), opts)
	require.NoError(t, err)
	prep, err := l.AnalyzeParsed(ctx, p, nil)
	require.NoError(t, err)

	// Warm once.
	refs := linter.CollectPreparedTableRefs(prep, "proj", "ds")
	require.Len(t, refs, n)

	var m0, m1 runtime.MemStats
	const runs = 5
	runtime.ReadMemStats(&m0)
	for range runs {
		refs = linter.CollectPreparedTableRefs(prep, "proj", "ds")
		require.Len(t, refs, n)
	}
	runtime.ReadMemStats(&m1)

	allocsPerOp := (m1.Mallocs - m0.Mallocs) / runs
	bytesPerOp := (m1.TotalAlloc - m0.TotalAlloc) / runs
	t.Logf("BEGIN..END CollectPreparedTableRefs N=%d: %d B/op (%d allocs/op)", n, bytesPerOp, allocsPerOp)
	assert.Less(t, allocsPerOp, uint64(12000), "precomputed temp mutations must eliminate per-ref BEGIN..END walks")
}

func TestP1_4DerivedTableAfterOuterAliasMatchingDatasetUnderDefaultDatasetOverride(t *testing.T) {
	t.Parallel()

	ctx := t.Context()

	makeStore := func(defDS string) *catalog.Store {
		opts := bqconfig.DefaultLSPOptions()
		opts.DefaultProject = "proj"
		opts.DefaultDataset = defDS
		opts.BigQueryAPIEnabled = false
		opts.CacheDir = ""

		st, err := catalog.NewStore(opts)
		require.NoError(t, err)
		t.Cleanup(func() { _ = st.Close() })

		st.PutTable(&catalog.TableMeta{
			Ref:  catalog.TableRef{Project: "proj", Dataset: "ds_other", Table: "orders"},
			Type: catalog.TableTypeTable,
			Schema: []catalog.ColumnMeta{
				{Name: "id", Type: "INT64"},
				{Name: "amount", Type: "FLOAT64"},
				{Name: "dt", Type: "DATE"},
			},
			TimePartitioning: &catalog.TimePartitioning{
				Type:                   "DAY",
				Field:                  "dt",
				RequirePartitionFilter: true,
			},
		})
		st.PutTable(&catalog.TableMeta{
			Ref:  catalog.TableRef{Project: "proj", Dataset: "ds_other", Table: "events"},
			Type: catalog.TableTypeTable,
			Schema: []catalog.ColumnMeta{
				{Name: "id", Type: "INT64"},
			},
		})

		return st
	}

	baseStore := makeStore("ds_default")
	sameStore := makeStore("ds_other")

	lOverride, err := linter.New(linter.WithResolve(bqconfig.ResolveModeTrue), linter.WithStore(baseStore))
	require.NoError(t, err)
	t.Cleanup(func() { _ = lOverride.Close() })

	lSame, err := linter.New(linter.WithResolve(bqconfig.ResolveModeTrue), linter.WithStore(sameStore))
	require.NoError(t, err)
	t.Cleanup(func() { _ = lSame.Close() })

	cfg := bqconfig.DefaultLoadedConfig()
	cfg.Lint.Select = []string{"BQP001"}
	cfg.LintDefined.Select = true
	cfg.LSP.DefaultProject = "proj"
	cfg.LSP.DefaultDataset = "ds_other"
	cfg.LSPDefined.DefaultProject = true
	cfg.LSPDefined.DefaultDataset = true

	queries := []struct {
		name string
		sql  string
	}{
		{
			name: "sql_join_derived_table_after_outer_alias_matching_dataset",
			sql:  "SELECT ds_other.id, sub.amount FROM ds_other.events AS ds_other JOIN (SELECT id, amount FROM ds_other.orders WHERE amount = 1.5) AS sub ON ds_other.id = sub.id;\n",
		},
		{
			name: "pipe_join_derived_table_after_outer_alias_matching_dataset",
			sql:  "FROM ds_other.events AS ds_other |> JOIN (SELECT id, amount FROM ds_other.orders WHERE amount = 1.5) AS sub ON ds_other.id = sub.id;\n",
		},
	}

	for _, tc := range queries {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			parsed, err := lOverride.ParseInput(ctx, tc.sql, linter.CheckOptions{Filename: tc.name + ".sql", Config: cfg, Store: baseStore})
			require.NoError(t, err)
			refs := parsed.TableRefs("proj", "ds_other")
			parsed.Release()

			assert.ElementsMatch(t, []catalog.TableRef{
				{Project: "proj", Dataset: "ds_other", Table: "events"},
				{Project: "proj", Dataset: "ds_other", Table: "orders"},
			}, refs)

			dSame, err := lSame.Check(ctx, tc.sql, linter.CheckOptions{Filename: tc.name + ".sql", Config: cfg, Store: sameStore})
			require.NoError(t, err)
			require.Len(t, dSame, 1)
			assert.Equal(t, "BQP001", dSame[0].Code)

			dOv, err := lOverride.Check(ctx, tc.sql, linter.CheckOptions{Filename: tc.name + ".sql", Config: cfg, Store: baseStore})
			require.NoError(t, err)
			require.Len(t, dOv, 1, "default_dataset override must report BQP001 identically to sameStore")
			assert.Equal(t, "BQP001", dOv[0].Code)
		})
	}
}

func TestP2_5ThreePartSessionAndCreateTableSessionTracking(t *testing.T) {
	t.Parallel()

	l := newReproLinter(t, nil, bqconfig.ResolveModeFalse, []string{"AL01"}, nil)
	ctx := t.Context()

	cases := []struct {
		name     string
		sql      string
		wantRefs []catalog.TableRef
	}{
		{
			name:     "standalone_3part_unquoted",
			sql:      "SELECT a FROM proj._SESSION.events;\n",
			wantRefs: nil,
		},
		{
			name:     "standalone_3part_single_backtick",
			sql:      "SELECT a FROM `proj._SESSION.events`;\n",
			wantRefs: nil,
		},
		{
			name:     "drop_3part_single_backtick_restores_permanent_ref",
			sql:      "CREATE TEMP TABLE events (a INT64);\nDROP TABLE `proj._SESSION.events`;\nSELECT id FROM events;\n",
			wantRefs: []catalog.TableRef{{Project: "proj", Dataset: "demo", Table: "events"}},
		},
		{
			name:     "drop_3part_unquoted_restores_permanent_ref",
			sql:      "CREATE TEMP TABLE events (a INT64);\nDROP TABLE proj._SESSION.events;\nSELECT id FROM events;\n",
			wantRefs: []catalog.TableRef{{Project: "proj", Dataset: "demo", Table: "events"}},
		},
		{
			name:     "create_temp_3part_single_backtick_excluded",
			sql:      "CREATE TEMP TABLE `proj._SESSION.events` (a INT64);\nSELECT a FROM events;\n",
			wantRefs: nil,
		},
		{
			name:     "tvf_3part_single_backtick_excluded",
			sql:      "SELECT * FROM my_tvf(TABLE `proj._SESSION.events`);\n",
			wantRefs: nil,
		},
		{
			name:     "create_table_session_without_temp_keyword",
			sql:      "CREATE TABLE _SESSION.events (a INT64);\nSELECT a FROM events;\n",
			wantRefs: nil,
		},
		{
			name:     "create_table_single_backtick_session_without_temp_keyword",
			sql:      "CREATE TABLE `_SESSION.events` (a INT64);\nSELECT a FROM events;\n",
			wantRefs: nil,
		},
		{
			name:     "create_table_3part_single_backtick_session_without_temp_keyword",
			sql:      "CREATE TABLE `proj._SESSION.events` (a INT64);\nSELECT a FROM events;\n",
			wantRefs: nil,
		},
		{
			name:     "begin_end_drop_3part_session_restores_permanent_ref",
			sql:      "BEGIN\n  CREATE TEMP TABLE events AS SELECT 1 AS a;\n  DROP TABLE proj._SESSION.events;\n  SELECT id FROM events;\nEND;\n",
			wantRefs: []catalog.TableRef{{Project: "proj", Dataset: "demo", Table: "events"}},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p, err := l.ParseInput(ctx, tc.sql, linter.CheckOptions{Filename: tc.name + ".sql"})
			require.NoError(t, err)
			defer p.Release()

			got := p.TableRefs("proj", "demo")
			if len(tc.wantRefs) == 0 {
				assert.Empty(t, got)
			} else {
				assert.Equal(t, tc.wantRefs, got)
			}
		})
	}
}
