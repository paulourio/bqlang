package linter_test

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/formatter"
	"github.com/paulourio/bqlang/linter"
)

func assertWarmMatchesCold(
	t *testing.T,
	warm *linter.Linter,
	coldOpts []linter.Option,
	src string,
	checkOpts linter.CheckOptions,
	store *catalog.Store,
	msgAndArgs ...any,
) []linter.Diagnostic {
	t.Helper()

	ctx := t.Context()

	pWarm, err := warm.ParseInput(ctx, src, checkOpts)
	require.NoError(t, err)
	inWarm, err := warm.AnalyzeParsed(ctx, pWarm, store)
	require.NoError(t, err)

	gotPrepared, err := warm.CheckPrepared(ctx, inWarm)
	require.NoError(t, err)

	cold, err := linter.New(coldOpts...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = cold.Close() })

	wantCheck, err := cold.Check(ctx, src, checkOpts)
	require.NoError(t, err)

	cold2, err := linter.New(coldOpts...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = cold2.Close() })

	wantPrepared, err := cold2.CheckPrepared(ctx, inWarm)
	require.NoError(t, err)

	assert.Equal(t, wantCheck, gotPrepared, msgAndArgs...)
	assert.Equal(t, wantPrepared, gotPrepared, msgAndArgs...)

	return gotPrepared
}

func TestStmtLintCacheIncrementalParityEdits(t *testing.T) {
	t.Parallel()

	t.Run("leading_indent_and_lines_above", func(t *testing.T) {
		t.Parallel()

		opts := []linter.Option{linter.WithResolve(bqconfig.ResolveModeFalse)}
		warm, err := linter.New(opts...)
		require.NoError(t, err)
		t.Cleanup(func() { _ = warm.Close() })

		checkOpts := linter.CheckOptions{Filename: "indent.sql"}
		versions := []string{
			"SELECT 1;\n  SELECT a AS a FROM t;\n    SELECT COUNT(1) FROM u;\n",
			"SELECT 1;\n\n\n  SELECT a AS a FROM t;\n    SELECT COUNT(1) FROM u;\n",
			"SELECT 1;\n    SELECT a AS a FROM t;\n\tSELECT COUNT(1) FROM u;\n",
			"SELECT 1;\nSELECT a AS a FROM t;\nSELECT COUNT(1) FROM u;\n",
		}

		for i, src := range versions {
			diags := assertWarmMatchesCold(t, warm, opts, src, checkOpts, nil, "version %d", i)
			require.NotEmpty(t, diags)
		}
	})

	t.Run("same_line_multi_statement_column_shift", func(t *testing.T) {
		t.Parallel()

		opts := []linter.Option{linter.WithResolve(bqconfig.ResolveModeFalse)}
		warm, err := linter.New(opts...)
		require.NoError(t, err)
		t.Cleanup(func() { _ = warm.Close() })

		checkOpts := linter.CheckOptions{Filename: "sameline.sql"}
		versions := []string{
			"SELECT 1; SELECT a AS a FROM t; SELECT COUNT(1) FROM u;\n",
			"SELECT 100000; SELECT a AS a FROM t; SELECT COUNT(1) FROM u;\n",
			"SELECT 100000;\nSELECT a AS a FROM t; SELECT COUNT(1) FROM u;\n",
			"SELECT 1; SELECT a AS a FROM t;\nSELECT COUNT(1) FROM u;\n",
		}

		for i, src := range versions {
			diags := assertWarmMatchesCold(t, warm, opts, src, checkOpts, nil, "same-line version %d", i)
			require.NotEmpty(t, diags)
		}
	})

	t.Run("inline_noqa_and_comment_i1_edits", func(t *testing.T) {
		t.Parallel()

		opts := []linter.Option{linter.WithResolve(bqconfig.ResolveModeFalse)}
		warm, err := linter.New(opts...)
		require.NoError(t, err)
		t.Cleanup(func() { _ = warm.Close() })

		checkOpts := linter.CheckOptions{Filename: "noqa.sql"}
		versions := []string{
			"SELECT a AS a FROM t;\nSELECT COUNT(1) FROM u;\n",
			"SELECT a AS a FROM t; -- noqa: AL09\nSELECT COUNT(1) FROM u;\n",
			"-- bqlint: disable=AL09\nSELECT a AS a FROM t;\n-- bqlint: enable=AL09\nSELECT COUNT(1) FROM u;\n",
			"-- bqlint: ignore-next-line AL09\nSELECT a AS a FROM t;\nSELECT COUNT(1) FROM u; -- noqa: CV04\n",
			"SELECT a /* keep */ AS a FROM t;\nSELECT COUNT(1) FROM u;\n",
			"SELECT a /* diff */ AS a FROM t;\nSELECT COUNT(1) FROM u;\n",
			"SELECT a AS a FROM t; -- noqa: CV04\nSELECT COUNT(1) FROM u;\n",
			"-- bqlint: skip\nSELECT a AS a FROM t;\nSELECT COUNT(1) FROM u;\n",
			"SELECT a AS a FROM t;\nSELECT COUNT(1) FROM u;\n",
		}

		for i, src := range versions {
			assertWarmMatchesCold(t, warm, opts, src, checkOpts, nil, "noqa/comment version %d", i)
		}
	})

	t.Run("script_overlay_declare_and_temp_table_invalidation", func(t *testing.T) {
		t.Parallel()

		cfg := bqconfig.DefaultLoadedConfig()
		cfg.Lint.Select = []string{"ALL"}
		cfg.LintDefined.Select = true
		opts := []linter.Option{
			linter.WithResolve(bqconfig.ResolveModeFalse),
			linter.WithDefaultConfig(cfg),
		}
		warm, err := linter.New(opts...)
		require.NoError(t, err)
		t.Cleanup(func() { _ = warm.Close() })

		checkOpts := linter.CheckOptions{Filename: "script_overlay.sql"}
		versions := []string{
			// Without CREATE TEMP TABLE, SELECT * FROM tmp triggers BQP004.
			"SELECT * FROM tmp;\nSELECT x, t.y FROM t;\n",
			// Adding CREATE TEMP TABLE above invalidates BQP004 on SELECT * FROM tmp.
			"CREATE TEMP TABLE tmp AS SELECT 1 AS id;\nSELECT * FROM tmp;\nSELECT x, t.y FROM t;\n",
			// Adding DECLARE x invalidates RF03 on SELECT x, t.y FROM t.
			"CREATE TEMP TABLE tmp AS SELECT 1 AS id;\nDECLARE x INT64 DEFAULT 1;\nSELECT * FROM tmp;\nSELECT x, t.y FROM t;\n",
			// Removing DECLARE x re-triggers RF03.
			"CREATE TEMP TABLE tmp AS SELECT 1 AS id;\nSELECT * FROM tmp;\nSELECT x, t.y FROM t;\n",
			// Removing CREATE TEMP TABLE re-triggers BQP004.
			"SELECT * FROM tmp;\nSELECT x, t.y FROM t;\n",
		}

		for i, src := range versions {
			assertWarmMatchesCold(t, warm, opts, src, checkOpts, nil, "overlay version %d", i)
		}
	})

	t.Run("catalog_update_and_alter_table_invalidation", func(t *testing.T) {
		t.Parallel()

		lspOpts := bqconfig.DefaultLSPOptions()
		lspOpts.DefaultProject = "proj"
		lspOpts.DefaultDataset = "ds"
		lspOpts.BigQueryAPIEnabled = false
		lspOpts.CacheDir = ""

		store, err := catalog.NewStore(lspOpts)
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close() })

		ref := catalog.TableRef{Project: "proj", Dataset: "ds", Table: "events"}
		store.PutTable(&catalog.TableMeta{
			Ref: ref,
			Schema: []catalog.ColumnMeta{
				{Name: "event_date", Type: "DATE"},
				{Name: "user_id", Type: "INT64"},
			},
		})

		opts := []linter.Option{
			linter.WithResolve(bqconfig.ResolveModeTrue),
			linter.WithStore(store),
		}
		warm, err := linter.New(opts...)
		require.NoError(t, err)
		t.Cleanup(func() { _ = warm.Close() })

		checkOpts := linter.CheckOptions{Filename: "catalog_change.sql"}
		sqlQuery := "SELECT user_id FROM `proj.ds.events`;\n"

		// Pass 1: table is unpartitioned, no BQP001/BQP002.
		d1 := assertWarmMatchesCold(t, warm, opts, sqlQuery, checkOpts, store, "unpartitioned")
		for _, d := range d1 {
			assert.NotEqual(t, "BQP001", d.Code)
			assert.NotEqual(t, "BQP002", d.Code)
		}

		// Update catalog metadata in store: table now requires a partition filter.
		store.PutTable(&catalog.TableMeta{
			Ref: ref,
			TimePartitioning: &catalog.TimePartitioning{
				Type:  "DAY",
				Field: "event_date",
			},
			RequirePartitionFilter: true,
			Schema: []catalog.ColumnMeta{
				{Name: "event_date", Type: "DATE"},
				{Name: "user_id", Type: "INT64"},
			},
		})

		// Pass 2: same SQL must invalidate and report BQP001.
		d2 := assertWarmMatchesCold(t, warm, opts, sqlQuery, checkOpts, store, "partition_required")
		hasBQP001 := false
		for _, d := range d2 {
			if d.Code == "BQP001" {
				hasBQP001 = true
			}
		}

		assert.True(t, hasBQP001, "catalog partition update must invalidate cached statement findings")

		// Pass 3: ALTER TABLE ADD COLUMN in script overlay changes resolved schema
		// for downstream query referencing the new column.
		scriptBefore := "SELECT extra_col FROM `proj.ds.events` WHERE event_date = CURRENT_DATE();\n"
		scriptAfter := "ALTER TABLE `proj.ds.events` ADD COLUMN extra_col STRING;\n" + scriptBefore
		assertWarmMatchesCold(t, warm, opts, scriptBefore, checkOpts, store, "before alter")
		assertWarmMatchesCold(t, warm, opts, scriptAfter, checkOpts, store, "after alter")
		assertWarmMatchesCold(t, warm, opts, scriptBefore, checkOpts, store, "after removing alter")
	})

	t.Run("print_options_and_config_changes", func(t *testing.T) {
		t.Parallel()

		warm, err := linter.New(linter.WithResolve(bqconfig.ResolveModeFalse))
		require.NoError(t, err)
		t.Cleanup(func() { _ = warm.Close() })

		src := "SELECT IFNULL(a, 0) FROM t;\n"

		upperPrint := formatter.DefaultPrintOptions()
		upperPrint.BuiltinFunctionNameStyle = formatter.UpperCase
		cfgUpper := bqconfig.DefaultLoadedConfig()
		cfgUpper.PrintOptions = upperPrint
		cfgUpper.Lint.Select = []string{"CV02"}
		cfgUpper.LintDefined.Select = true

		lowerPrint := formatter.DefaultPrintOptions()
		lowerPrint.BuiltinFunctionNameStyle = formatter.LowerCase
		cfgLower := bqconfig.DefaultLoadedConfig()
		cfgLower.PrintOptions = lowerPrint
		cfgLower.Lint.Select = []string{"CV02"}
		cfgLower.LintDefined.Select = true

		dUpper := assertWarmMatchesCold(
			t, warm, []linter.Option{linter.WithResolve(bqconfig.ResolveModeFalse)},
			src, linter.CheckOptions{Filename: "fmt.sql", Config: cfgUpper}, nil, "upper PrintOptions",
		)
		dLower := assertWarmMatchesCold(
			t, warm, []linter.Option{linter.WithResolve(bqconfig.ResolveModeFalse)},
			src, linter.CheckOptions{Filename: "fmt.sql", Config: cfgLower}, nil, "lower PrintOptions",
		)
		require.Len(t, dUpper, 1)
		require.Len(t, dLower, 1)
		require.NotEmpty(t, dUpper[0].Fixes)
		require.NotEmpty(t, dLower[0].Fixes)
		assert.Equal(t, "COALESCE", dUpper[0].Fixes[0].Edits[0].NewText)
		assert.Equal(t, "coalesce", dLower[0].Fixes[0].Edits[0].NewText)
	})

	t.Run("corpus_incremental_edit_parity_resolved", func(t *testing.T) {
		t.Parallel()

		corpusRoot := filepath.Join("..", "e2e", "testdata", "bqlint_corpus")
		lspOpts := bqconfig.DefaultLSPOptions()
		lspOpts.DefaultProject = "corp-prod"
		lspOpts.DefaultDataset = ""
		lspOpts.SchemaDirs = []string{filepath.Join(corpusRoot, "schemas")}
		lspOpts.BigQueryAPIEnabled = false
		lspOpts.CacheDir = ""

		store, err := catalog.NewStore(lspOpts)
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close() })

		opts := []linter.Option{
			linter.WithResolve(bqconfig.ResolveModeTrue),
			linter.WithStore(store),
		}
		warm, err := linter.New(opts...)
		require.NoError(t, err)
		t.Cleanup(func() { _ = warm.Close() })

		sql0 := buildCorpusSQL(t, 120)
		in0, in1 := buildPreparedEditPair(t, warm, store, sql0)

		ctx := t.Context()
		warmD0, err := warm.CheckPrepared(ctx, in0)
		require.NoError(t, err)
		warmD1, err := warm.CheckPrepared(ctx, in1)
		require.NoError(t, err)

		cold0, err := linter.New(opts...)
		require.NoError(t, err)
		t.Cleanup(func() { _ = cold0.Close() })
		coldD0, err := cold0.CheckPrepared(ctx, in0)
		require.NoError(t, err)

		cold1, err := linter.New(opts...)
		require.NoError(t, err)
		t.Cleanup(func() { _ = cold1.Close() })
		coldD1, err := cold1.CheckPrepared(ctx, in1)
		require.NoError(t, err)

		assert.Equal(t, coldD0, warmD0, "cold vs warm parity on initial corpus")
		assert.Equal(t, coldD1, warmD1, "cold vs warm parity after mid-file newline edit")
	})
}
