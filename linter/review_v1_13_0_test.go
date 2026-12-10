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
		"CREATE TABLE p1.d1.t_dst3 LIKE p1.d1.t_like;\n" +
		"CREATE SEARCH INDEX idx_s ON p1.d1.t_idx (ALL COLUMNS);\n" +
		"ALTER SEARCH INDEX idx_s ON p1.d1.t_alt_idx REBUILD;\n" +
		"CREATE ROW ACCESS POLICY rap ON p1.d1.t_rap GRANT TO ('user:a@example.com') FILTER USING (TRUE);\n" +
		"DROP ALL ROW ACCESS POLICIES ON p1.d1.t_drop_rap;\n" +
		"LOAD DATA INTO p1.d1.t_load FROM FILES (format = 'PARQUET', uris = ['gs://b/f.parquet']);\n" +
		"ALTER TABLE p1.d1.t_fk_src ADD CONSTRAINT fk FOREIGN KEY (id) REFERENCES p1.d1.t_fk_ref (id) NOT ENFORCED;\n" +
		"CLONE DATA INTO p1.d1.t_clone_dst FROM p1.d1.t_clone_src;\n" +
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
	assert.Contains(t, refs, catalog.TableRef{Project: "p1", Dataset: "d1", Table: "t_like"})
	assert.Contains(t, refs, catalog.TableRef{Project: "p1", Dataset: "d1", Table: "t_idx"})
	assert.Contains(t, refs, catalog.TableRef{Project: "p1", Dataset: "d1", Table: "t_alt_idx"})
	assert.Contains(t, refs, catalog.TableRef{Project: "p1", Dataset: "d1", Table: "t_rap"})
	assert.Contains(t, refs, catalog.TableRef{Project: "p1", Dataset: "d1", Table: "t_drop_rap"})
	assert.Contains(t, refs, catalog.TableRef{Project: "p1", Dataset: "d1", Table: "t_load"})
	assert.Contains(t, refs, catalog.TableRef{Project: "p1", Dataset: "d1", Table: "t_fk_ref"})
	assert.Contains(t, refs, catalog.TableRef{Project: "p1", Dataset: "d1", Table: "t_clone_dst"})
	assert.Contains(t, refs, catalog.TableRef{Project: "p1", Dataset: "d1", Table: "t_clone_src"})
	assert.NotContains(t, refs, catalog.TableRef{Project: "def_proj", Dataset: "def_ds", Table: "idx_s"})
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

func TestScriptOverlayCloneCopySnapshotLikeAndPartitionInheritance(t *testing.T) {
	t.Parallel()

	store, err := catalog.NewStore(&bqconfig.LSPOptions{
		DefaultProject: "proj",
		DefaultDataset: "ds",
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	reqMeta := &catalog.TableMeta{
		Ref:                    catalog.TableRef{Project: "proj", Dataset: "ds", Table: "req_tbl"},
		Type:                   catalog.TableTypeTable,
		RequirePartitionFilter: true,
		TimePartitioning: &catalog.TimePartitioning{
			Type:                   "DAY",
			Field:                  "dt",
			RequirePartitionFilter: true,
		},
		Clustering: &catalog.ClusteringInfo{
			Fields: []string{"customer_id"},
		},
		Schema: []catalog.ColumnMeta{
			{Name: "order_id", Type: "INT64", Mode: catalog.ModeRequired},
			{Name: "customer_id", Type: "INT64", Mode: catalog.ModeRequired},
			{Name: "dt", Type: "DATE", Mode: catalog.ModeRequired},
		},
	}
	reqMeta.Normalize(reqMeta.Ref)
	store.PutTable(reqMeta)

	l, err := linter.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })

	resolveTrue := bqconfig.ResolveModeTrue

	cases := []struct {
		name      string
		sql       string
		wantCodes []string
	}{
		{
			name: "CLONE inherits schema, partition filter requirement, and clustering",
			sql: "CREATE TABLE proj.ds.cloned CLONE proj.ds.req_tbl;\n" +
				"SELECT order_id FROM proj.ds.cloned;\n",
			wantCodes: []string{"BQP001", "BQP003"},
		},
		{
			name: "CLONE with OPTIONS(require_partition_filter = FALSE) downgrades to BQP002",
			sql: "CREATE TABLE proj.ds.cloned_opt CLONE proj.ds.req_tbl OPTIONS (require_partition_filter = FALSE);\n" +
				"SELECT order_id FROM proj.ds.cloned_opt;\n",
			wantCodes: []string{"BQP002", "BQP003"},
		},
		{
			name: "COPY inherits schema, partition filter requirement, and clustering",
			sql: "CREATE TABLE proj.ds.copied COPY proj.ds.req_tbl;\n" +
				"SELECT order_id FROM proj.ds.copied WHERE dt = DATE '2026-03-01' AND customer_id = 1;\n",
			wantCodes: nil,
		},
		{
			name: "SNAPSHOT inherits schema, partition filter requirement, and clustering",
			sql: "CREATE SNAPSHOT TABLE proj.ds.snap CLONE proj.ds.req_tbl;\n" +
				"SELECT order_id FROM proj.ds.snap;\n",
			wantCodes: []string{"BQP001", "BQP003"},
		},
		{
			name: "persistent LIKE inherits partition filter requirement and clustering",
			sql: "CREATE TABLE proj.ds.liked LIKE proj.ds.req_tbl;\n" +
				"SELECT order_id FROM proj.ds.liked;\n",
			wantCodes: []string{"BQP001", "BQP003"},
		},
		{
			name: "explicit CREATE TABLE PARTITION BY + require_partition_filter + ALTER SET OPTIONS FALSE",
			sql: "CREATE TABLE proj.ds.fresh (id INT64, dt DATE) PARTITION BY dt OPTIONS (require_partition_filter = TRUE);\n" +
				"SELECT id FROM proj.ds.fresh;\n" +
				"ALTER TABLE proj.ds.fresh SET OPTIONS (require_partition_filter = FALSE);\n" +
				"SELECT id FROM proj.ds.fresh;\n",
			wantCodes: []string{"BQP001", "BQP002"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			res, checkErr := l.CheckWithMeta(t.Context(), tc.sql, linter.CheckOptions{
				Filename: "overlay_clone.sql",
				Resolve:  &resolveTrue,
				Store:    store,
				Overrides: &bqconfig.LintOverrides{
					Select:        []string{"semantic", "BQP001", "BQP002", "BQP003"},
					SelectDefined: true,
				},
			})
			require.NoError(t, checkErr)

			var gotCodes []string
			for _, d := range res.Diagnostics {
				gotCodes = append(gotCodes, d.Code)
			}
			assert.Equal(t, tc.wantCodes, gotCodes, "diagnostics=%+v", res.Diagnostics)
		})
	}
}
