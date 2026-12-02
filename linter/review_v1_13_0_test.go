package linter_test

import (
	"crypto/sha256"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/linter"
)

func TestReviewCRIT04RoutineRefsAndCacheDigest(t *testing.T) {
	t.Parallel()

	l, err := linter.New()
	require.NoError(t, err)

	sql := "" +
		"CREATE PROCEDURE ds.local_proc() BEGIN SELECT 1; END;\n" +
		"CALL ds.local_proc();\n" +
		"CALL BQ.REFRESH_MATERIALIZED_VIEW('p.ds.mv');\n" +
		"CALL p.ds.remote_proc(1);\n" +
		"CALL short_proc(2);\n"

	parsed, err := l.ParseInput(t.Context(), sql, linter.CheckOptions{Filename: "proc.sql"})
	require.NoError(t, err)
	defer parsed.Release()

	refs := parsed.RoutineRefs("def_proj", "def_ds")
	assert.Equal(t, []catalog.TableRef{
		{Project: "def_proj", Dataset: "def_ds", Table: "short_proc"},
		{Project: "p", Dataset: "ds", Table: "remote_proc"},
	}, refs)

	store, err := catalog.NewStore(&bqconfig.LSPOptions{
		DefaultProject: "def_proj",
		DefaultDataset: "def_ds",
	})
	require.NoError(t, err)
	defer store.Close()

	procRef := catalog.TableRef{Project: "def_proj", Dataset: "def_ds", Table: "remote_proc"}
	dMissing := linter.ComputeSchemaDigestWithCatalog(t.Context(), store, true, nil, nil, []catalog.TableRef{procRef}, 0)

	store.PutRoutine(&catalog.RoutineMeta{
		Ref:         procRef,
		RoutineType: "PROCEDURE",
		Args: []catalog.RoutineArg{
			{Name: "x", Type: &catalog.ColumnMeta{Name: "x", Type: "INT64"}},
		},
	})
	dInt := linter.ComputeSchemaDigestWithCatalog(t.Context(), store, true, nil, nil, []catalog.TableRef{procRef}, 0)
	assert.NotEqual(t, dMissing, dInt)

	// Put into LintCache with INT64 signature, then change signature to STRING -> cache miss.
	lc, err := linter.OpenLintCache(t.TempDir(), 64)
	require.NoError(t, err)
	defer lc.Close()

	absPath := filepath.Join(t.TempDir(), "call.sql")
	cfgHash := sha256.Sum256([]byte("cfg"))
	srcBytes := []byte("CALL def_ds.remote_proc(1);")
	contentHash := sha256.Sum256(srcBytes)
	st := linter.FileStat{Size: int64(len(srcBytes)), MtimeNs: 1}

	require.NoError(t, lc.PutWithCatalog(absPath, cfgHash, st, contentHash, dInt, nil, nil, []catalog.TableRef{procRef}, nil))
	require.NoError(t, lc.Flush(t.Context()))

	resBefore := lc.GetByContent(t.Context(), absPath, cfgHash, st, srcBytes, true, store, 0)
	assert.True(t, resBefore.Hit, "expected cache hit before routine signature change")

	store.PutRoutine(&catalog.RoutineMeta{
		Ref:         procRef,
		RoutineType: "PROCEDURE",
		Args: []catalog.RoutineArg{
			{Name: "x", Type: &catalog.ColumnMeta{Name: "x", Type: "STRING"}},
		},
	})
	dStr := linter.ComputeSchemaDigestWithCatalog(t.Context(), store, true, nil, nil, []catalog.TableRef{procRef}, 0)
	assert.NotEqual(t, dInt, dStr)

	resAfter := lc.GetByContent(t.Context(), absPath, cfgHash, st, srcBytes, true, store, 0)
	assert.False(t, resAfter.Hit, "remote routine signature change must invalidate lint_cache.db")
}

func TestReviewMAJ12FormatAfterFixPreservesInlineNoqa(t *testing.T) {
	t.Parallel()

	l, err := linter.New()
	require.NoError(t, err)

	// Replacing IFNULL -> COALESCE pushes the line past soft_max_cols=100;
	// formatting would wrap the call and strand "-- noqa: BQC006" on a later line.
	sql := "SELECT IFNULL(very_long_numerator_column_name_one, 0) / very_long_denominator_column_name_two AS ratio -- noqa: BQC006\nFROM my_table\n"
	res, err := l.Fix(t.Context(), sql, linter.FixOptions{
		CheckOptions: linter.CheckOptions{
			Filename: "noqa_wrap.sql",
			Overrides: &bqconfig.LintOverrides{
				Select:         []string{"CV02", "BQC006", "BQL001"},
				SelectDefined:  true,
				Fixable:        []string{"CV02"},
				FixableDefined: true,
			},
		},
		FormatAfterFix: bqconfig.FormatAfterFixTrue,
	})
	require.NoError(t, err)
	assert.True(t, res.Changed)
	assert.Contains(t, res.Source, "COALESCE")
	assert.Empty(t, res.Remaining, "format_after_fix must not unsuppress BQC006 or introduce BQL001")
}

func TestReviewMAJ13TableRefsAndMixedQuotes(t *testing.T) {
	t.Parallel()

	l, err := linter.New()
	require.NoError(t, err)

	sql := "" +
		"TABLE p1.d1.t_pipe |> SELECT *;\n" +
		"SELECT * FROM my_tvf(data => TABLE p1.d1.t_tvf);\n" +
		"FROM p1.d1.t_src |> INSERT INTO p1.d1.t_pipe_ins;\n" +
		"ALTER TABLE p1.d1.t_alt ADD COLUMN x INT64;\n" +
		"CREATE TABLE p1.d1.t_dst1 CLONE p1.d1.t_clone;\n" +
		"CREATE TABLE p1.d1.t_dst2 COPY p1.d1.t_copy;\n" +
		"CREATE PROPERTY GRAPH g NODE TABLES (p1.d1.t_graph KEY (id));\n" +
		"SELECT * FROM `my-proj.my_ds`.mixed_tbl;\n" +
		"WITH my_cte AS (SELECT 1 AS a) SELECT * FROM my_tvf(TABLE my_cte);\n" +
		"CREATE TEMP TABLE tmp_t AS SELECT 1 AS a;\n" +
		"SELECT * FROM my_tvf(TABLE _session.tmp_t);\n"

	parsed, err := l.ParseInput(t.Context(), sql, linter.CheckOptions{Filename: "refs.sql"})
	require.NoError(t, err)
	defer parsed.Release()

	refs := parsed.TableRefs("def_proj", "def_ds")
	assert.Contains(t, refs, catalog.TableRef{Project: "p1", Dataset: "d1", Table: "t_pipe"})
	assert.Contains(t, refs, catalog.TableRef{Project: "p1", Dataset: "d1", Table: "t_tvf"})
	assert.Contains(t, refs, catalog.TableRef{Project: "p1", Dataset: "d1", Table: "t_pipe_ins"})
	assert.Contains(t, refs, catalog.TableRef{Project: "p1", Dataset: "d1", Table: "t_alt"})
	assert.Contains(t, refs, catalog.TableRef{Project: "p1", Dataset: "d1", Table: "t_clone"})
	assert.Contains(t, refs, catalog.TableRef{Project: "p1", Dataset: "d1", Table: "t_copy"})
	assert.Contains(t, refs, catalog.TableRef{Project: "p1", Dataset: "d1", Table: "t_graph"})
	assert.Contains(t, refs, catalog.TableRef{Project: "my-proj", Dataset: "my_ds", Table: "mixed_tbl"})
	assert.NotContains(t, refs, catalog.TableRef{Project: "def_proj", Dataset: "def_ds", Table: "my_cte"})
	assert.NotContains(t, refs, catalog.TableRef{Project: "def_proj", Dataset: "_session", Table: "tmp_t"})
}

func TestReviewMAJ13CreateOrReplaceTableUpdatesOverlay(t *testing.T) {
	t.Parallel()

	store, err := catalog.NewStore(&bqconfig.LSPOptions{
		DefaultProject: "proj",
		DefaultDataset: "ds",
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	// Seed the old schema in Store with only old_col.
	store.PutTable(&catalog.TableMeta{
		Ref:  catalog.TableRef{Project: "proj", Dataset: "ds", Table: "t"},
		Type: "TABLE",
		Schema: []catalog.ColumnMeta{
			{Name: "old_col", Type: "INT64"},
		},
	})

	sql := "" +
		"CREATE OR REPLACE TABLE proj.ds.t AS SELECT 1 AS new_col;\n" +
		"SELECT new_col FROM proj.ds.t;\n"

	resolveTrue := bqconfig.ResolveModeTrue
	l, err := linter.New()
	require.NoError(t, err)

	res, err := l.CheckWithMeta(t.Context(), sql, linter.CheckOptions{
		Filename: "replace.sql",
		Resolve:  &resolveTrue,
		Store:    store,
		Overrides: &bqconfig.LintOverrides{
			Select:        []string{"semantic"},
			SelectDefined: true,
		},
	})
	require.NoError(t, err)
	assert.Empty(t, res.Diagnostics, "CREATE OR REPLACE TABLE must update script overlay even when Store has old schema")
}

func TestReviewMinor09NestedJinjaBranchContext(t *testing.T) {
	t.Parallel()

	l, err := linter.New()
	require.NoError(t, err)

	// Outer {% if %} creates t_outer_if, outer {% else %} creates t_outer_else.
	// Inner {% else %} inside outer {% else %} must see t_outer_else (not t_outer_if).
	sql := "" +
		"{% if a %}\n" +
		"  CREATE TEMP TABLE t_outer_if AS SELECT 1 AS x;\n" +
		"{% else %}\n" +
		"  CREATE TEMP TABLE t_outer_else AS SELECT 2 AS x;\n" +
		"  {% if b %}\n" +
		"    SELECT x FROM t_outer_else;\n" +
		"  {% else %}\n" +
		"    SELECT x FROM t_outer_else;\n" +
		"  {% endif %}\n" +
		"{% endif %}\n"

	diags, err := l.Check(t.Context(), sql, linter.CheckOptions{
		Filename: "nested_jinja.sql",
		Overrides: &bqconfig.LintOverrides{
			Select:        []string{"BQN002"},
			SelectDefined: true,
		},
	})
	require.NoError(t, err)
	assert.Empty(t, diags, "nested secondary branch should see enclosing secondary branch temp table")
}

func TestReviewMAJ04BeginEndAndExceptionDeclareScoping(t *testing.T) {
	t.Parallel()

	store, err := catalog.NewStore(&bqconfig.LSPOptions{
		DefaultProject: "proj",
		DefaultDataset: "ds",
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	l, err := linter.New()
	require.NoError(t, err)

	resolveTrue := bqconfig.ResolveModeTrue

	cases := []struct {
		name      string
		sql       string
		wantLines []int
	}{
		{
			name: "block DECLARE does not leak after END",
			sql: "BEGIN\n" +
				"  DECLARE x STRING DEFAULT 'hi';\n" +
				"  SELECT x;\n" +
				"END;\n" +
				"SELECT x;\n",
			wantLines: []int{4},
		},
		{
			name: "BEGIN body DECLARE does not leak into EXCEPTION handler",
			sql: "BEGIN\n" +
				"  DECLARE x STRING DEFAULT 'hi';\n" +
				"EXCEPTION WHEN ERROR THEN\n" +
				"  SELECT x;\n" +
				"END;\n",
			wantLines: []int{3},
		},
		{
			name: "EXCEPTION handler DECLARE does not leak after END",
			sql: "BEGIN\n" +
				"  SELECT 1;\n" +
				"EXCEPTION WHEN ERROR THEN\n" +
				"  DECLARE e_var STRING DEFAULT 'err';\n" +
				"  SELECT e_var;\n" +
				"END;\n" +
				"SELECT e_var;\n",
			wantLines: []int{6},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			res, checkErr := l.CheckWithMeta(t.Context(), tc.sql, linter.CheckOptions{
				Filename: "block_scope.sql",
				Resolve:  &resolveTrue,
				Store:    store,
				Overrides: &bqconfig.LintOverrides{
					Select:        []string{"semantic"},
					SelectDefined: true,
				},
			})
			require.NoError(t, checkErr)

			var gotLines []int
			for _, d := range res.Diagnostics {
				if strings.Contains(d.Message, "Unrecognized name:") {
					gotLines = append(gotLines, d.Range.Start.Line)
				}
			}

			assert.Equal(t, tc.wantLines, gotLines, "diagnostics=%+v", res.Diagnostics)
		})
	}
}
