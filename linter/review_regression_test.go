package linter_test

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/linter"
)

func TestReviewCB7_NoqaNotStrippedInPartiallyUnresolvedBlockAndSecondaryBranch(t *testing.T) {
	t.Parallel()

	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "p"
	opts.DefaultDataset = "d"
	opts.BigQueryAPIEnabled = false
	opts.CacheDir = ""

	store, err := catalog.NewStore(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	known := &catalog.TableMeta{
		Ref:  catalog.TableRef{Project: "p", Dataset: "d", Table: "known"},
		Type: catalog.TableTypeTable,
		Schema: []catalog.ColumnMeta{
			{Name: "id", Type: "INT64", Mode: catalog.ModeRequired},
		},
	}
	known.Normalize(known.Ref)
	store.PutTable(known)

	l, err := linter.New(
		linter.WithStore(store),
		linter.WithResolve(bqconfig.ResolveModeTrue),
		linter.WithOverrides(&bqconfig.LintOverrides{
			Select:        []string{"BQL001", "BQP001", "CV04"},
			SelectDefined: true,
		}),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })

	t.Run("procedural block with one resolved and one unresolved statement preserves BQP001 noqa", func(t *testing.T) {
		t.Parallel()

		sql := "BEGIN\n  SELECT id FROM p.d.known;\n  SELECT * FROM p.d.missing; -- noqa: BQP001\nEND;\n"
		diags, checkErr := l.Check(t.Context(), sql, linter.CheckOptions{Filename: "proc.sql"})
		require.NoError(t, checkErr)
		for _, d := range diags {
			assert.NotEqual(t, "BQL001", d.Code, "BQL001 must not strip BQP001 noqa in partially unresolved BEGIN..END")
		}
	})

	t.Run("secondary jinja branch preserves resolution-only noqa but flags unused AST noqa", func(t *testing.T) {
		t.Parallel()

		sql := "{% if prod %}\nSELECT id FROM p.d.known;\n{% else %}\nSELECT id FROM p.d.known; -- noqa: BQP001\n{% endif %}\n"
		diags, checkErr := l.Check(t.Context(), sql, linter.CheckOptions{Filename: "branch.sql.j2"})
		require.NoError(t, checkErr)
		for _, d := range diags {
			assert.NotEqual(t, "BQL001", d.Code, "BQL001 must not strip resolution-only noqa in secondary Jinja branch")
		}

		sqlUnusedAST := "{% if prod %}\nSELECT id FROM p.d.known;\n{% else %}\nSELECT id FROM p.d.known; -- noqa: CV04\n{% endif %}\n"
		diagsAST, checkErr := l.Check(t.Context(), sqlUnusedAST, linter.CheckOptions{Filename: "branch_ast.sql.j2"})
		require.NoError(t, checkErr)
		foundBQL001 := false
		for _, d := range diagsAST {
			if d.Code == "BQL001" {
				foundBQL001 = true
			}
		}
		assert.True(t, foundBQL001, "unused AST rule noqa in secondary Jinja branch should still be flagged")
	})
}

func TestReviewCB8a_QuickFixGuardPreventsDigitDotAndQuoteGluing(t *testing.T) {
	t.Parallel()

	t.Run("digit dot followed by ident gets space", func(t *testing.T) {
		t.Parallel()

		src := "SELECT 1./*c*/e2"
		guard := linter.NewQuickFixGuard(src)
		fx, ok := guard.Reconcile("BQL001", linter.Fix{
			Applicability: linter.ApplicabilitySafe,
			Edits:         []linter.Edit{{Start: 9, End: 14, NewText: ""}},
		})
		require.True(t, ok)
		require.Len(t, fx.Edits, 1)
		assert.Equal(t, " ", fx.Edits[0].NewText)
	})

	t.Run("identifier qualifier dot followed by column does not get space", func(t *testing.T) {
		t.Parallel()

		src := "SELECT col FROM users AS u"
		guard := linter.NewQuickFixGuard(src)
		fx, ok := guard.Reconcile("RF02", linter.Fix{
			Applicability: linter.ApplicabilitySafe,
			Edits:         []linter.Edit{{Start: 7, End: 7, NewText: "u."}},
		})
		require.True(t, ok)
		require.Len(t, fx.Edits, 1)
		assert.Equal(t, "u.", fx.Edits[0].NewText)
	})

	t.Run("identifier qualifier ending in digit followed by column does not get space", func(t *testing.T) {
		t.Parallel()

		src := "FROM users |> AS s1 |> SELECT country"
		guard := linter.NewQuickFixGuard(src)
		fx, ok := guard.Reconcile("RF02", linter.Fix{
			Applicability: linter.ApplicabilitySafe,
			Edits:         []linter.Edit{{Start: 30, End: 30, NewText: "s1."}},
		})
		require.True(t, ok)
		require.Len(t, fx.Edits, 1)
		assert.Equal(t, "s1.", fx.Edits[0].NewText)
	})

	t.Run("closing single quote followed by keyword gets space", func(t *testing.T) {
		t.Parallel()

		src := "SELECT CASE WHEN ok THEN '2026-01-01'/*c*/ELSE 'x' END"
		guard := linter.NewQuickFixGuard(src)
		fx, ok := guard.Reconcile("BQL001", linter.Fix{
			Applicability: linter.ApplicabilitySafe,
			Edits:         []linter.Edit{{Start: 37, End: 42, NewText: ""}},
		})
		require.True(t, ok)
		require.Len(t, fx.Edits, 1)
		assert.Equal(t, " ", fx.Edits[0].NewText)
	})
}

func TestReviewCB11b_SecondaryBranchReceivesScriptVarsAndTempTables(t *testing.T) {
	t.Parallel()

	l, err := linter.New(linter.WithOverrides(&bqconfig.LintOverrides{
		Select:        []string{"RF03", "BQP004"},
		SelectDefined: true,
	}))
	require.NoError(t, err)
	defer func() { _ = l.Close() }()

	// `x` is DECLAREd and `tmp` is a TEMP TABLE created before the {% if %}
	// block; neither RF03 nor BQP004 should false-positive in the {% else %} branch.
	sql := "DECLARE x INT64 DEFAULT 1;\n" +
		"CREATE TEMP TABLE tmp AS SELECT 1 AS id;\n" +
		"{% if flag %}\n" +
		"SELECT u.id, x FROM users AS u;\n" +
		"SELECT * FROM tmp;\n" +
		"{% else %}\n" +
		"SELECT u.id, x FROM users AS u;\n" +
		"SELECT * FROM tmp;\n" +
		"{% endif %}\n"

	diags, checkErr := l.Check(t.Context(), sql, linter.CheckOptions{Filename: "script_branch.sql.j2"})
	require.NoError(t, checkErr)
	for _, d := range diags {
		assert.NotEqual(t, "RF03", d.Code, "script variable x must not trigger RF03 in secondary branch: %s", d.Message)
		assert.NotEqual(t, "BQP004", d.Code, "script temp table tmp must not trigger BQP004 in secondary branch: %s", d.Message)
	}
}

func TestReviewCB12_CacheConfigDigestBigQueryAPIAndModelSchemaDigest(t *testing.T) {
	t.Parallel()

	inOff := linter.CacheConfigInput{
		Version:            "1.0",
		Resolve:            true,
		DefaultProject:     "p",
		DefaultDataset:     "d",
		BigQueryAPIEnabled: false,
	}
	inOn := inOff
	inOn.BigQueryAPIEnabled = true
	assert.NotEqual(t, linter.ComputeConfigDigest(inOff), linter.ComputeConfigDigest(inOn))

	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "p"
	opts.DefaultDataset = "d"
	opts.BigQueryAPIEnabled = false
	opts.CacheDir = ""
	store, err := catalog.NewStore(opts)
	require.NoError(t, err)
	defer func() { _ = store.Close() }()

	modelRef := catalog.TableRef{Project: "p", Dataset: "d", Table: "churn_model"}
	digestNoModels := linter.ComputeSchemaDigestWithModels(t.Context(), store, true, nil, nil, 0)
	digestMissingModel := linter.ComputeSchemaDigestWithModels(t.Context(), store, true, nil, []catalog.TableRef{modelRef}, 0)
	assert.NotEqual(t, digestNoModels, digestMissingModel)

	cacheDir := filepath.Join(t.TempDir(), "cache")
	c, err := linter.OpenLintCache(cacheDir, 16)
	require.NoError(t, err)
	defer func() { _ = c.Close() }()

	cfgHash := linter.ComputeConfigDigest(inOff)
	st := linter.FileStat{MtimeNs: time.Now().Add(-time.Hour).UnixNano(), Size: 10, ObservedNs: time.Now().UnixNano()}
	require.NoError(t, c.PutWithModels("/tmp/q.sql", cfgHash, st, [32]byte{1}, digestMissingModel, nil, []catalog.TableRef{modelRef}, nil))
	require.NoError(t, c.Flush(t.Context()))

	hit := c.GetByStat(t.Context(), "/tmp/q.sql", cfgHash, st, true, store, 0)
	assert.True(t, hit.Hit, "cache entry with model ref should hit when model state is unchanged")
}

func TestReviewCB13a_ProceduralBlockCallAndStubNamedArgsAndPrimaryResolved(t *testing.T) {
	t.Parallel()

	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "p"
	opts.DefaultDataset = "d"
	opts.BigQueryAPIEnabled = false
	opts.CacheDir = ""

	store, err := catalog.NewStore(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	srcTbl := &catalog.TableMeta{
		Ref:  catalog.TableRef{Project: "p", Dataset: "d", Table: "src"},
		Type: catalog.TableTypeTable,
		Schema: []catalog.ColumnMeta{
			{Name: "id", Type: "INT64", Mode: catalog.ModeRequired},
		},
	}
	srcTbl.Normalize(srcTbl.Ref)
	store.PutTable(srcTbl)

	l, err := linter.New(
		linter.WithStore(store),
		linter.WithResolve(bqconfig.ResolveModeTrue),
		linter.WithOverrides(&bqconfig.LintOverrides{
			Select:        []string{"BQN004"},
			SelectDefined: true,
		}),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })

	t.Run("CALL and AI.GENERATE named args inside BEGIN..END produce no false semantic errors", func(t *testing.T) {
		t.Parallel()

		sql := "BEGIN\n  CALL p.d.my_proc(1);\n  SELECT AI.GENERATE('hi', connection_id => 'us.conn');\nEND;\n"
		diags, checkErr := l.Check(t.Context(), sql, linter.CheckOptions{Filename: "proc.sql"})
		require.NoError(t, checkErr)
		for _, d := range diags {
			assert.NotEqual(t, "semantic", d.Code, "unexpected semantic error inside BEGIN..END: %s", d.Message)
			assert.NotEqual(t, "syntax", d.Code, "unexpected syntax error inside BEGIN..END: %s", d.Message)
		}
	})

	t.Run("sibling SELECT inside BEGIN..END does not silence BQN004 on later CREATE TABLE", func(t *testing.T) {
		t.Parallel()

		sql := "BEGIN\n  SELECT DATE '2026-01-01' AS created_dt;\n  CREATE TABLE p.d.out AS SELECT TIMESTAMP '2026-01-01 00:00:00 UTC' AS created_dt;\nEND;\n"
		diags, checkErr := l.Check(t.Context(), sql, linter.CheckOptions{Filename: "proc_bqn004.sql"})
		require.NoError(t, checkErr)
		found := false
		for _, d := range diags {
			if d.Code == "BQN004" {
				found = true
			}
		}
		assert.True(t, found, "BQN004 must still fire on CREATE TABLE after SELECT inside BEGIN..END")
	})
}
