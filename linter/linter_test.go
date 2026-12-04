package linter_test

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/syntax"
	"github.com/paulourio/bqlang/linter"
)

func setupLinterTestStore(t *testing.T) *catalog.Store {
	t.Helper()

	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "proj"
	opts.DefaultDataset = "ds"
	opts.BigQueryAPIEnabled = false
	opts.CacheDir = ""

	store, err := catalog.NewStore(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	reqMeta := &catalog.TableMeta{
		Ref:                    catalog.TableRef{Project: "proj", Dataset: "ds", Table: "req_orders"},
		Type:                   catalog.TableTypeTable,
		RequirePartitionFilter: true,
		TimePartitioning: &catalog.TimePartitioning{
			Type:                   "DAY",
			Field:                  "order_ts",
			RequirePartitionFilter: true,
		},
		Schema: []catalog.ColumnMeta{
			{Name: "order_id", Type: "INT64", Mode: catalog.ModeRequired},
			{Name: "order_ts", Type: "TIMESTAMP", Mode: catalog.ModeRequired},
		},
	}
	reqMeta.Normalize(reqMeta.Ref)
	store.PutTable(reqMeta)

	bothMeta := &catalog.TableMeta{
		Ref:  catalog.TableRef{Project: "proj", Dataset: "ds", Table: "telemetry"},
		Type: catalog.TableTypeTable,
		TimePartitioning: &catalog.TimePartitioning{
			Type:  "DAY",
			Field: "event_dt",
		},
		Clustering: &catalog.ClusteringInfo{
			Fields: []string{"tenant_id", "kind"},
		},
		Schema: []catalog.ColumnMeta{
			{Name: "event_dt", Type: "DATE", Mode: catalog.ModeRequired},
			{Name: "tenant_id", Type: "STRING", Mode: catalog.ModeRequired},
			{Name: "kind", Type: "STRING", Mode: catalog.ModeNullable},
		},
	}
	bothMeta.Normalize(bothMeta.Ref)
	store.PutTable(bothMeta)

	return store
}

func TestLinterZeroCacheDBOnResolveFalse(t *testing.T) {
	t.Parallel()

	cacheDir := filepath.Join(t.TempDir(), "cache")
	require.NoError(t, os.MkdirAll(cacheDir, 0o755))

	cfg := &bqconfig.LoadedConfig{
		LSP: &bqconfig.LSPOptions{
			DefaultProject:     "proj",
			DefaultDataset:     "ds",
			CacheDir:           cacheDir,
			BigQueryAPIEnabled: true,
		},
		Lint: bqconfig.DefaultLintOptions(),
	}

	l, err := linter.New(linter.WithDefaultConfig(cfg))
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })

	// Default resolve=false and Store=nil must open zero cache.db files.
	diags, err := l.Check(t.Context(), "SELECT order_id FROM req_orders", linter.CheckOptions{
		Filename: "query.sql",
	})
	require.NoError(t, err)
	assert.Empty(t, diags)

	entries, err := os.ReadDir(cacheDir)
	require.NoError(t, err)
	assert.Empty(t, entries, "resolve=false must not create cache.db or any cache files")
}

func TestLinterFiveLevelPrecedenceAndPerFileIgnores(t *testing.T) {
	t.Parallel()

	store := setupLinterTestStore(t)
	resolveTrue := bqconfig.ResolveModeTrue
	l, err := linter.New(
		linter.WithStore(store),
		linter.WithResolve(resolveTrue),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })

	sql := "SELECT kind FROM telemetry"

	// Level 5 (client_lsp) -> Level 4 (legacy [lsp]) -> Level 3 ([lint.severity]) -> Level 2 (per_file_ignores) -> Level 1 (CLI)
	cfg := &bqconfig.LoadedConfig{
		BaseDir: "/repo",
		LSP: &bqconfig.LSPOptions{
			MissingPartitionFilterSeverity: bqconfig.SeverityInfo,
			ClusteringFilterSeverity:       bqconfig.SeverityError,
		},
		LSPDefined: bqconfig.LSPDefinedFields{
			MissingPartitionFilterSeverity: true,
			ClusteringFilterSeverity:       true,
		},
		Lint: &bqconfig.LintOptions{
			Enabled: true,
			Select:  []string{"DEFAULT"},
			Severity: map[string]bqconfig.Severity{
				"BQP003": bqconfig.SeverityHint, // overrides legacy [lsp].clustering_filter_severity
			},
			PerFileIgnores: map[string][]string{
				"tests/**/*.sql": {"BQP002"},
			},
		},
		LintDefined: bqconfig.LintDefinedFields{
			Enabled:  true,
			Select:   true,
			Severity: true,
		},
	}

	clientLSP := &bqconfig.LSPOptions{
		MissingPartitionFilterSeverity: bqconfig.SeverityError, // overridden by FileLSP info
	}
	clientLSPDef := bqconfig.LSPDefinedFields{MissingPartitionFilterSeverity: true}

	// Non-matching path: BQP002 gets SeverityInfo (from legacy [lsp]), BQP003 gets SeverityHint (from [lint.severity]).
	diags, err := l.Check(t.Context(), sql, linter.CheckOptions{
		Filename:         "/repo/models/orders.sql",
		Config:           cfg,
		ClientLSP:        clientLSP,
		ClientLSPDefined: clientLSPDef,
	})
	require.NoError(t, err)
	require.Len(t, diags, 2)
	assert.Equal(t, "BQP002", diags[0].Code)
	assert.Equal(t, bqconfig.SeverityInfo, diags[0].Severity)
	assert.Equal(t, "BQP003", diags[1].Code)
	assert.Equal(t, bqconfig.SeverityHint, diags[1].Severity)
	require.NotNil(t, diags[0].NoqaEdit)
	assert.Equal(t, " -- noqa: BQP002", diags[0].NoqaEdit.NewText)

	// Matching per_file_ignores path suppresses BQP002, leaving BQP003.
	diagsTestFile, err := l.Check(t.Context(), sql, linter.CheckOptions{
		Filename: "/repo/tests/test_orders.sql",
		Config:   cfg,
	})
	require.NoError(t, err)
	require.Len(t, diagsTestFile, 1)
	assert.Equal(t, "BQP003", diagsTestFile[0].Code)

	// Level 1 CLI override beats [lint.severity] and per_file_ignores.
	diagsCLI, err := l.Check(t.Context(), sql, linter.CheckOptions{
		Filename: "/repo/tests/test_orders.sql",
		Config:   cfg,
		Overrides: &bqconfig.LintOverrides{
			Select:        []string{"BQP002"},
			SelectDefined: true,
			Severity: map[string]bqconfig.Severity{
				"BQP002": bqconfig.SeverityError,
			},
		},
	})
	require.NoError(t, err)
	require.Len(t, diagsCLI, 1)
	assert.Equal(t, "BQP002", diagsCLI[0].Code)
	assert.Equal(t, bqconfig.SeverityError, diagsCLI[0].Severity)
}

func TestLinterProceduralScriptAndNoqaAndCompilerErrors(t *testing.T) {
	t.Parallel()

	store := setupLinterTestStore(t)
	resolveTrue := bqconfig.ResolveModeTrue
	l, err := linter.New(
		linter.WithStore(store),
		linter.WithResolve(resolveTrue),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })

	t.Run("procedural BEGIN END emits BQP001 and BQP002/BQP003", func(t *testing.T) {
		t.Parallel()
		script := strings.Join([]string{
			"BEGIN",
			"  DECLARE cutoff TIMESTAMP DEFAULT TIMESTAMP '2026-01-01';",
			"  SELECT order_id FROM req_orders WHERE order_ts >= cutoff;",
			"  SELECT kind FROM telemetry;",
			"END;",
		}, "\n")

		diags, checkErr := l.Check(t.Context(), script, linter.CheckOptions{Filename: "proc.sql"})
		require.NoError(t, checkErr)
		// req_orders is filtered by declared var cutoff (sargable), telemetry is unfiltered -> BQP002 + BQP003.
		require.Len(t, diags, 2)
		assert.Equal(t, "BQP002", diags[0].Code)
		assert.Equal(t, 3, diags[0].Range.Start.Line)
		assert.Equal(t, "BQP003", diags[1].Code)
		assert.Equal(t, 3, diags[1].Range.Start.Line)
	})

	t.Run("syntax and semantic errors never suppressed by noqa", func(t *testing.T) {
		t.Parallel()
		diagsSyn, synErr := l.Check(t.Context(), "SELECT FROM -- noqa\n", linter.CheckOptions{Filename: "syn.sql"})
		require.NoError(t, synErr)
		require.NotEmpty(t, diagsSyn)
		assert.Equal(t, "syntax", diagsSyn[0].Code)
		assert.Equal(t, bqconfig.SeverityError, diagsSyn[0].Severity)
		assert.Nil(t, diagsSyn[0].NoqaEdit)
		for _, d := range diagsSyn[1:] {
			assert.Equal(t, "BQL001", d.Code)
		}

		diagsSem, semErr := l.Check(t.Context(), "SELECT missing_col FROM req_orders -- noqa\n", linter.CheckOptions{Filename: "sem.sql"})
		require.NoError(t, semErr)
		require.NotEmpty(t, diagsSem)
		assert.Equal(t, "semantic", diagsSem[0].Code)
		assert.Equal(t, bqconfig.SeverityError, diagsSem[0].Severity)
		assert.Nil(t, diagsSem[0].NoqaEdit)
		for _, d := range diagsSem[1:] {
			assert.Equal(t, "BQL001", d.Code)
		}
	})

	t.Run("inline noqa suppresses BQP002 and BQP003 via legacy slug and code", func(t *testing.T) {
		t.Parallel()
		sql := "SELECT kind FROM telemetry -- noqa: missing_partition_filter, BQP003\n"
		diags, checkErr := l.Check(t.Context(), sql, linter.CheckOptions{Filename: "suppressed.sql"})
		require.NoError(t, checkErr)
		assert.Empty(t, diags)
	})
}

func TestLinterCheckPreparedJinjaOffsetMapAndBranchErrors(t *testing.T) {
	t.Parallel()

	l, err := linter.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })

	src := "{% if env == 'prod' %}\nSELECT order_id FROM {{ ref('req_orders') }}\n{% else %}\nSELECT FROM\n{% endif %}\n"
	tokens, mask := syntax.ScanWithFlags(src)
	li := syntax.NewLineIndex(src)
	proj := syntax.ProjectSQL(src, tokens)

	input := linter.PreparedInput{
		Filename:    "model.sql.j2",
		Source:      src,
		LineIndex:   li,
		Tokens:      tokens,
		TriggerMask: mask,
		Projected:   proj,
		Statements: []linter.PreparedStatement{
			{
				ShadowSpan: syntax.ByteSpan{Start: 0, End: len(proj.SQL)},
				OrigSpan:   syntax.ByteSpan{Start: 0, End: len(src)},
				SQL:        proj.SQL,
				InnerAnalyzeErrs: []linter.InnerAnalyzeErr{
					{
						Message:            "Unrecognized name: __bqpls_expr_0__",
						HasExprPlaceholder: true,
					},
					{
						Message:        "Table not found: missing_tbl",
						UnresolvedRefs: []catalog.TableRef{{Table: "missing_tbl"}},
					},
				},
			},
		},
		BranchErrors: []linter.BranchSyntaxError{
			{
				OrigOffset: strings.Index(src, "SELECT FROM") + len("SELECT "),
				Message:    "Syntax error: Unexpected keyword FROM",
			},
		},
	}

	diags, err := l.CheckPrepared(t.Context(), input)
	require.NoError(t, err)
	// Placeholder and unresolved table semantic errors are suppressed; branch syntax error is emitted.
	require.Len(t, diags, 1)
	assert.Equal(t, "syntax", diags[0].Code)
	assert.Equal(t, 3, diags[0].Range.Start.Line)
	assert.Nil(t, diags[0].NoqaEdit)
}

func TestLinterConcurrentRaceSafety(t *testing.T) {
	t.Parallel()

	store := setupLinterTestStore(t)
	resolveTrue := bqconfig.ResolveModeTrue
	l, err := linter.New(
		linter.WithStore(store),
		linter.WithResolve(resolveTrue),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })

	queries := []string{
		"SELECT kind FROM telemetry",
		"SELECT order_id FROM req_orders WHERE DATE(order_ts) = DATE '2026-03-01'",
		"SELECT order_id FROM req_orders -- noqa: BQP001",
		"SELECT FROM",
	}

	var wg sync.WaitGroup
	for g := range 16 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()

			q := queries[worker%len(queries)]
			diags, checkErr := l.Check(t.Context(), q, linter.CheckOptions{
				Filename: fmt.Sprintf("worker_%d.sql", worker),
			})
			assert.NoError(t, checkErr)
			_ = diags
			assert.Len(t, linter.Rules(), 110)
			_, ok := linter.LookupRule("BQP001")
			assert.True(t, ok)
		}(g)
	}

	wg.Wait()
}

func TestLinterProceduralUnresolvedTableDoesNotSuppressSubsequentSemanticError(t *testing.T) {
	t.Parallel()

	store := setupLinterTestStore(t)
	resolveTrue := bqconfig.ResolveModeTrue
	l, err := linter.New(
		linter.WithStore(store),
		linter.WithResolve(resolveTrue),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })

	script := strings.Join([]string{
		"BEGIN",
		"  SELECT id FROM missing_tbl;",
		"  SELECT missing_col FROM req_orders;",
		"END;",
	}, "\n")

	diags, err := l.Check(t.Context(), script, linter.CheckOptions{Filename: "proc_semantic.sql"})
	require.NoError(t, err)
	require.Len(t, diags, 1)
	assert.Equal(t, "semantic", diags[0].Code)
	assert.Equal(t, bqconfig.SeverityError, diags[0].Severity)
	assert.Equal(t, 2, diags[0].Range.Start.Line)
	assert.Contains(t, diags[0].Message, "Unrecognized name: missing_col")
}

func TestLinterNoqaEditRoundTripOnTrailingComment(t *testing.T) {
	t.Parallel()

	store := setupLinterTestStore(t)
	resolveTrue := bqconfig.ResolveModeTrue
	l, err := linter.New(
		linter.WithStore(store),
		linter.WithResolve(resolveTrue),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })

	src := "SELECT order_id FROM req_orders -- existing comment\n"
	diags, err := l.Check(t.Context(), src, linter.CheckOptions{Filename: "trail.sql"})
	require.NoError(t, err)
	require.Len(t, diags, 1)
	assert.Equal(t, "BQP001", diags[0].Code)
	require.NotNil(t, diags[0].NoqaEdit)

	ed := diags[0].NoqaEdit
	patched := src[:ed.Start] + ed.NewText + src[ed.End:]
	assert.Equal(t, "SELECT order_id FROM req_orders /* noqa: BQP001 */ -- existing comment\n", patched)

	after, err := l.Check(t.Context(), patched, linter.CheckOptions{Filename: "trail.sql"})
	require.NoError(t, err)
	assert.Empty(t, after, "applying NoqaEdit on line with trailing comment must suppress on re-check")

	// Multi-diagnostic line with trailing comment merges cleanly on successive NoqaEdits.
	srcMulti := "SELECT kind FROM telemetry -- existing comment\n"
	diagsMulti, err := l.Check(t.Context(), srcMulti, linter.CheckOptions{Filename: "trail_multi.sql"})
	require.NoError(t, err)
	require.Len(t, diagsMulti, 2)
	require.NotNil(t, diagsMulti[0].NoqaEdit)

	ed1 := diagsMulti[0].NoqaEdit
	step1 := srcMulti[:ed1.Start] + ed1.NewText + srcMulti[ed1.End:]
	diagsStep1, err := l.Check(t.Context(), step1, linter.CheckOptions{Filename: "trail_multi.sql"})
	require.NoError(t, err)
	require.Len(t, diagsStep1, 1)
	require.NotNil(t, diagsStep1[0].NoqaEdit)

	ed2 := diagsStep1[0].NoqaEdit
	step2 := step1[:ed2.Start] + ed2.NewText + step1[ed2.End:]
	diagsStep2, err := l.Check(t.Context(), step2, linter.CheckOptions{Filename: "trail_multi.sql"})
	require.NoError(t, err)
	assert.Empty(t, diagsStep2)
}

func TestLinterSystemVarTypeFactoryRetentionAcrossGC(t *testing.T) {
	t.Parallel()

	store := setupLinterTestStore(t)
	resolveTrue := bqconfig.ResolveModeTrue
	l, err := linter.New(
		linter.WithStore(store),
		linter.WithResolve(resolveTrue),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })

	sql := "SELECT @@script.bytes_billed AS bytes_billed, order_id FROM req_orders"
	for range 3 {
		diags, checkErr := l.Check(t.Context(), sql, linter.CheckOptions{Filename: "sysvar.sql"})
		require.NoError(t, checkErr)
		require.Len(t, diags, 1)
		assert.Equal(t, "BQP001", diags[0].Code)
		runtime.GC()
	}
}

func TestLinterLoaderErrorPropagated(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	cfgPath := bqconfig.FolderConfigPath(dir)
	require.NoError(t, os.MkdirAll(filepath.Dir(cfgPath), 0o750))
	require.NoError(t, os.WriteFile(cfgPath, []byte("[lint]\nunknown_key = true\n"), 0o600))

	loader, err := bqconfig.NewLoader("")
	require.NoError(t, err)

	l, err := linter.New(linter.WithConfigLoader(loader))
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })

	_, checkErr := l.Check(t.Context(), "SELECT 1", linter.CheckOptions{
		Filename: filepath.Join(dir, "q.sql"),
	})
	require.Error(t, checkErr)
}

func TestLinterCheckNoqaEditSafetyOnMultilineJinjaExpr(t *testing.T) {
	t.Parallel()

	store := setupLinterTestStore(t)
	resolveTrue := bqconfig.ResolveModeTrue
	l, err := linter.New(
		linter.WithStore(store),
		linter.WithResolve(resolveTrue),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })

	t.Run("multiline jinja expr on line 0 emits nil NoqaEdit for line-0 diagnostic", func(t *testing.T) {
		t.Parallel()

		sql := "SELECT order_id FROM req_orders; SELECT {{ expr\n + 1 }} FROM t\n"
		diags, checkErr := l.Check(t.Context(), sql, linter.CheckOptions{Filename: "jinja_line0.sql.j2"})
		require.NoError(t, checkErr)
		require.Len(t, diags, 1)
		assert.Equal(t, "BQP001", diags[0].Code)
		assert.Equal(t, 0, diags[0].Range.Start.Line)
		assert.Nil(t, diags[0].NoqaEdit, "must not inject noqa inside open multiline Jinja expression")
	})

	t.Run("multiline jinja string on line 0 emits nil NoqaEdit for line-0 diagnostic", func(t *testing.T) {
		t.Parallel()

		sql := "SELECT order_id FROM req_orders; SELECT {{ 'abc\ndef' }} FROM t\n"
		diags, checkErr := l.Check(t.Context(), sql, linter.CheckOptions{Filename: "jinja_str.sql.j2"})
		require.NoError(t, checkErr)
		require.Len(t, diags, 1)
		assert.Equal(t, "BQP001", diags[0].Code)
		assert.Equal(t, 0, diags[0].Range.Start.Line)
		assert.Nil(t, diags[0].NoqaEdit, "must not inject noqa inside multiline Jinja string")
	})

	t.Run("multiline jinja tag before SELECT emits valid suppressing NoqaEdit on SQL line", func(t *testing.T) {
		t.Parallel()

		sql := "{% if cond\n and other %}\nSELECT order_id FROM req_orders\n{% endif %}\n"
		diags, checkErr := l.Check(t.Context(), sql, linter.CheckOptions{Filename: "jinja_tag.sql.j2"})
		require.NoError(t, checkErr)
		require.Len(t, diags, 1)
		assert.Equal(t, "BQP001", diags[0].Code)
		assert.Equal(t, 2, diags[0].Range.Start.Line)
		require.NotNil(t, diags[0].NoqaEdit)

		ed := diags[0].NoqaEdit
		patched := sql[:ed.Start] + ed.NewText + sql[ed.End:]
		after, recheckErr := l.Check(t.Context(), patched, linter.CheckOptions{Filename: "jinja_tag.sql.j2"})
		require.NoError(t, recheckErr)
		assert.Empty(t, after, "applying NoqaEdit on safe SQL line must suppress BQP001 on re-check")
	})

	t.Run("multiline jinja expr on unresolved table satisfies NoqaEdit invariant", func(t *testing.T) {
		t.Parallel()

		sql := "SELECT {{ expr\n + 1 }} FROM t\n"
		diags, checkErr := l.Check(t.Context(), sql, linter.CheckOptions{Filename: "jinja_t.sql.j2"})
		require.NoError(t, checkErr)
		for _, d := range diags {
			if d.NoqaEdit == nil {
				continue
			}

			patched := sql[:d.NoqaEdit.Start] + d.NoqaEdit.NewText + sql[d.NoqaEdit.End:]
			after, recheckErr := l.Check(t.Context(), patched, linter.CheckOptions{Filename: "jinja_t.sql.j2"})
			require.NoError(t, recheckErr)
			assert.Empty(t, after, "any non-nil NoqaEdit must suppress its diagnostic on re-check")
		}
	})
}

func TestLinterProceduralDMLTargetPathUnresolvedRefParity(t *testing.T) {
	t.Parallel()

	store := setupLinterTestStore(t)
	resolveTrue := bqconfig.ResolveModeTrue
	l, err := linter.New(
		linter.WithStore(store),
		linter.WithResolve(resolveTrue),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })

	script := strings.Join([]string{
		"BEGIN",
		"  SELECT id FROM missing_tbl;",
		"  INSERT INTO missing_tbl (id) VALUES (1);",
		"  UPDATE missing_tbl SET id = 2 WHERE TRUE;",
		"  DELETE FROM missing_tbl WHERE id = 2;",
		"  MERGE INTO missing_tbl t USING req_orders s ON t.id = s.order_id WHEN NOT MATCHED THEN INSERT (id) VALUES (s.order_id);",
		"  TRUNCATE TABLE missing_tbl;",
		"  SELECT missing_col FROM req_orders WHERE order_ts >= TIMESTAMP '2026-01-01';",
		"END;",
	}, "\n")

	diags, err := l.Check(t.Context(), script, linter.CheckOptions{Filename: "dml_proc.sql"})
	require.NoError(t, err)
	require.Len(t, diags, 1)
	assert.Equal(t, "semantic", diags[0].Code)
	assert.Equal(t, bqconfig.SeverityError, diags[0].Severity)
	assert.Equal(t, 7, diags[0].Range.Start.Line)
	assert.Contains(t, diags[0].Message, "Unrecognized name: missing_col")
}
