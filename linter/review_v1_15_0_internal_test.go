package linter

import (
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/sqlir"
	"github.com/paulourio/bqlang/internal/syntax"
	"github.com/paulourio/bqlang/internal/wasm"
	"github.com/paulourio/bqlang/linter/rules"
)

func TestC4JinjaCommentPreservedByI2AndSourceSpans(t *testing.T) {
	t.Parallel()

	l, err := New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })

	t.Run("CV05 never wipes Jinja comment into spaces", func(t *testing.T) {
		t.Parallel()

		src := "SELECT NULL = (x {# dbt contract note #} + 1)\n"
		opts := CheckOptions{Filename: "c4_cv05.sql.j2"}

		res, fixErr := l.Fix(t.Context(), src, FixOptions{
			CheckOptions: opts,
			UnsafeFixes:  true,
		})
		require.NoError(t, fixErr)
		assert.False(t, res.Changed)
		assert.Equal(t, src, res.Source)

		diags, checkErr := l.Check(t.Context(), src, opts)
		require.NoError(t, checkErr)
		guard := NewQuickFixGuard(src)
		for _, d := range diags {
			if d.Code != "CV05" {
				continue
			}

			for _, fx := range d.Fixes {
				_, ok := guard.Reconcile(d.Code, fx)
				assert.False(t, ok, "QuickFixGuard must reject CV05 fix overlapping {# ... #}")
			}
		}
	})

	t.Run("CV12 never wipes Jinja comment into spaces", func(t *testing.T) {
		t.Parallel()

		src := "SELECT a.id FROM a CROSS JOIN b WHERE a.id {# join note #} = b.id\n"
		opts := CheckOptions{Filename: "c4_cv12.sql.j2"}

		res, fixErr := l.Fix(t.Context(), src, FixOptions{
			CheckOptions: opts,
			UnsafeFixes:  true,
		})
		require.NoError(t, fixErr)
		assert.False(t, res.Changed)
		assert.Equal(t, src, res.Source)
		assert.Contains(t, res.Source, "{# join note #}")
	})

	t.Run("SourceSpans outside edit span drops fix when copying hidden Jinja comment", func(t *testing.T) {
		t.Parallel()

		custom := newTestLinterWithCustomBindings(t, []rules.RuleBinding{{
			Code: "CV05",
			CheckStmt: func(ctx *rules.StmtContext) {
				idxB := strings.Index(ctx.StmtSQL, "b")
				idxX := strings.Index(ctx.StmtSQL, "(x")
				idxEnd := strings.Index(ctx.StmtSQL, "+ 1)")
				if idxB < 0 || idxX < 0 || idxEnd < 0 {
					return
				}

				copiedSpan := syntax.ByteSpan{Start: idxX, End: idxEnd + len("+ 1)")}
				ctx.Report(rules.Finding{
					Code:    "CV05",
					Span:    syntax.ByteSpan{Start: idxB, End: idxB + 1},
					Message: "splices outside span",
					Fixes: []rules.FixSpec{{
						Description:   "splice from outside edit span",
						Applicability: rules.ApplicabilityUnsafe,
						Edits:         []rules.EditSpec{{Start: idxB, End: idxB + 1, NewText: ctx.StmtSQL[copiedSpan.Start:copiedSpan.End]}},
						SourceSpans:   []syntax.ByteSpan{copiedSpan},
					}},
				})
			},
		}})

		src := "SELECT b, (x {# hidden #} + 1) AS y FROM t\n"
		diags, checkErr := custom.Check(t.Context(), src, CheckOptions{Filename: "splice.sql.j2"})
		require.NoError(t, checkErr)
		var cv05 *Diagnostic
		for i := range diags {
			if diags[i].Code == "CV05" {
				cv05 = &diags[i]

				break
			}
		}
		require.NotNil(t, cv05)
		assert.Empty(t, cv05.Fixes, "fix splicing hidden {# ... #} from outside edit span must be dropped")
	})
}

func TestC5PreparedInputPreservesStoreAndResolveMode(t *testing.T) {
	t.Parallel()

	store, err := catalog.NewStore(&bqconfig.LSPOptions{
		DefaultProject: "p",
		DefaultDataset: "d",
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	store.PutTable(&catalog.TableMeta{
		Ref:  catalog.TableRef{Project: "p", Dataset: "d", Table: "events"},
		Type: catalog.TableTypeTable,
		Partitioning: &catalog.PartitionInfo{
			Kind:  catalog.PartitionKindTime,
			Field: "dt",
			Type:  "DAY",
		},
		Schema: []catalog.ColumnMeta{
			{Name: "dt", Type: "DATE"},
			{Name: "id", Type: "INT64"},
		},
	})

	// Construct Linter WITHOUT WithStore / WithResolve, matching lintcli and analysis.Engine.
	l, err := New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })

	rm := bqconfig.ResolveModeTrue
	src := "SELECT id FROM events WHERE dt = DATE '2026-01-01'; -- noqa: BQP002\n"
	opts := CheckOptions{
		Filename: "c5_bql001.sql",
		Store:    store,
		Resolve:  &rm,
	}

	directDiags, err := l.Check(t.Context(), src, opts)
	require.NoError(t, err)

	parsed, err := l.ParseInput(t.Context(), src, opts)
	require.NoError(t, err)
	prepared, err := l.AnalyzeParsed(t.Context(), parsed, store)
	require.NoError(t, err)
	assert.Same(t, store, prepared.Store)
	assert.Equal(t, bqconfig.ResolveModeTrue, prepared.ResolveMode)

	preparedDiags, err := l.CheckPrepared(t.Context(), prepared)
	require.NoError(t, err)

	var directCodes, prepCodes []string
	for _, d := range directDiags {
		directCodes = append(directCodes, d.Code)
	}
	for _, d := range preparedDiags {
		prepCodes = append(prepCodes, d.Code)
	}
	assert.Contains(t, directCodes, "BQL001")
	assert.Equal(t, directCodes, prepCodes, "AnalyzeParsed+CheckPrepared must match Check for BQL001")

	// FixPrepared must also forward Store and ResolveMode so I4 semantic rollback catches resolution regressions.
	badFixLinter := newTestLinterWithCustomBindings(t, []rules.RuleBinding{{
		Code: "CV04",
		CheckLexical: func(ctx *rules.LexicalContext) {
			idx := strings.Index(ctx.Source, "id")
			if idx < 0 {
				return
			}

			ctx.Report(rules.Finding{
				Code:       "CV04",
				Span:       syntax.ByteSpan{Start: idx, End: idx + 2},
				IsOrigSpan: true,
				Message:    "bad rename",
				Fixes: []rules.FixSpec{{
					Description:   "rename to nonexistent column",
					Applicability: rules.ApplicabilitySafe,
					Edits:         []rules.EditSpec{{Start: idx, End: idx + 2, NewText: "no_such_col"}},
				}},
			})
		},
	}})

	fixSrc := "SELECT id FROM events WHERE dt = DATE '2026-01-01';\n"
	fixParsed, err := badFixLinter.ParseInput(t.Context(), fixSrc, opts)
	require.NoError(t, err)
	fixPrep, err := badFixLinter.AnalyzeParsed(t.Context(), fixParsed, store)
	require.NoError(t, err)

	fixRes, err := badFixLinter.FixPrepared(t.Context(), fixPrep, FixOptions{})
	require.NoError(t, err)
	assert.False(t, fixRes.Changed, "FixPrepared must quarantine fix causing semantic analysis regression")
	assert.Equal(t, fixSrc, fixRes.Source)
	require.NotEmpty(t, fixRes.Quarantined)
	assert.Equal(t, quarantineReasonI4Analysis, fixRes.Quarantined[0].Reason)
}

func TestM8LazyCatalogRebuildOverlayAndPureGoTableRefs(t *testing.T) {
	t.Parallel()

	require.NoError(t, wasm.Init())

	store, err := catalog.NewStore(&bqconfig.LSPOptions{
		DefaultProject: "p",
		DefaultDataset: "d",
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	baseTable := &catalog.TableMeta{
		Ref:  catalog.TableRef{Project: "p", Dataset: "d", Table: "users"},
		Type: catalog.TableTypeTable,
		Schema: []catalog.ColumnMeta{
			{Name: "id", Type: "INT64"},
		},
	}
	store.PutTable(baseTable)

	l, err := New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })

	t.Run("200 DECLAREs rebuild catalog lazily only once before SELECT", func(t *testing.T) {
		t.Parallel()

		const numDecls = 200
		var b strings.Builder
		for i := range numDecls {
			fmt.Fprintf(&b, "DECLARE v%d INT64;\n", i)
		}
		b.WriteString("SELECT v0 + v199 FROM users;\n")
		src := b.String()

		rm := bqconfig.ResolveModeTrue
		parsed, pErr := l.ParseInput(t.Context(), src, CheckOptions{
			Filename: "decls.sql",
			Store:    store,
			Resolve:  &rm,
		})
		require.NoError(t, pErr)
		defer parsed.Release()

		ao, aoErr := l.ensureAnalyzerOptions()
		require.NoError(t, aoErr)
		po, poErr := l.ensureParserOptions()
		require.NoError(t, poErr)

		var builds uint64
		wasm.WithLock(func() {
			sa, sErr := sqlir.NewScriptAnalyzer(store, ao, sqlir.ScriptAnalyzerOptions{
				ParserOpts: po,
			})
			require.NoError(t, sErr)

			for i := range parsed.stmts {
				st := &parsed.stmts[i]
				if isNilNode(st.astStmt) {
					continue
				}

				analyzePreparedStatementLocked(st.sql, st.astStmt, parsed.Prepared.Statements[i].FlatAST, sa, &parsed.Prepared.Statements[i])
				runtime.KeepAlive(st.out)
			}
			builds = sa.CatalogBuilds()
		})

		assert.Equal(t, uint64(2), builds, "200 DECLAREs + 1 SELECT must build catalog twice (initial + 1 lazy rebuild)")
		lastStmt := parsed.Prepared.Statements[len(parsed.Prepared.Statements)-1]
		require.NoError(t, lastStmt.AnalyzeErr)
		assert.NotEmpty(t, lastStmt.Resolved)
	})

	t.Run("ALTER TABLE sets IsOverlay=true without mutating base Store TableMeta", func(t *testing.T) {
		t.Parallel()

		src := "ALTER TABLE users ADD COLUMN email STRING;\nSELECT id, email FROM users;\n"
		rm := bqconfig.ResolveModeTrue
		parsed, pErr := l.ParseInput(t.Context(), src, CheckOptions{
			Filename: "alter.sql",
			Store:    store,
			Resolve:  &rm,
		})
		require.NoError(t, pErr)
		defer parsed.Release()

		ao, aoErr := l.ensureAnalyzerOptions()
		require.NoError(t, aoErr)
		po, poErr := l.ensureParserOptions()
		require.NoError(t, poErr)

		var altered *catalog.TableMeta
		wasm.WithLock(func() {
			sa, sErr := sqlir.NewScriptAnalyzer(store, ao, sqlir.ScriptAnalyzerOptions{
				ParserOpts: po,
			})
			require.NoError(t, sErr)
			for i := range parsed.stmts {
				st := &parsed.stmts[i]
				if isNilNode(st.astStmt) {
					continue
				}
				analyzePreparedStatementLocked(st.sql, st.astStmt, parsed.Prepared.Statements[i].FlatAST, sa, &parsed.Prepared.Statements[i])
				runtime.KeepAlive(st.out)
			}
			altered = sa.OverlayTable(baseTable.Ref.NormalizedKey())
		})

		require.NotNil(t, altered)
		assert.True(t, altered.IsOverlay, "ALTER TABLE overlay copy must set IsOverlay = true")
		assert.Len(t, altered.Schema, 2)
		assert.False(t, baseTable.IsOverlay, "base Store TableMeta must remain untouched")
		assert.Len(t, baseTable.Schema, 1)
		require.NoError(t, parsed.Prepared.Statements[1].AnalyzeErr)
	})

	t.Run("collectStatementTableRefKeys uses pure-Go FlatAST Scope TableRefs", func(t *testing.T) {
		t.Parallel()

		src := "INSERT INTO target_tbl SELECT * FROM src_tbl;"
		parsed, pErr := l.ParseInput(t.Context(), src, CheckOptions{Filename: "dml.sql"})
		require.NoError(t, pErr)
		defer parsed.Release()
		require.Len(t, parsed.Prepared.Statements, 1)

		keys := sqlir.CollectStatementTableRefKeys(parsed.Prepared.Statements[0].FlatAST, "p", "d")
		assert.Contains(t, keys, "p.d.target_tbl")
		assert.Contains(t, keys, "p.d.src_tbl")
	})
}

func TestM9NoqaLinearAndJinjaBinarySearch(t *testing.T) {
	t.Parallel()

	t.Run("ParseSuppressions on 64 KiB comment does not allocate quadratically", func(t *testing.T) {
		t.Parallel()

		src := "SELECT 1 -- noqa: " + strings.Repeat("A", 64*1024) + "\n"
		tokens, mask := syntax.ScanWithFlags(src)
		li := syntax.NewLineIndex(src)

		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		idx := ParseSuppressions(src, tokens, mask, li, nil)
		runtime.ReadMemStats(&after)

		require.NotNil(t, idx)
		assert.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(32<<20),
			"64 KiB noqa comment must not trigger O(N^2) gigabyte heap blowup")
	})

	t.Run("isInsideSingleJinjaDelimiters binary search handles boundaries", func(t *testing.T) {
		t.Parallel()

		src := "SELECT {{x}}, {# c #}, {{}} FROM t\n"
		tokens, _ := syntax.ScanWithFlags(src)

		xOff := strings.Index(src, "x")
		assert.True(t, isInsideSingleJinjaDelimiters(tokens, src, Edit{Start: xOff, End: xOff}))
		assert.True(t, isInsideSingleJinjaDelimiters(tokens, src, Edit{Start: xOff + 1, End: xOff + 1}))
		assert.False(t, isInsideSingleJinjaDelimiters(tokens, src, Edit{Start: xOff + 1, End: xOff + 2}))

		cOff := strings.Index(src, "c")
		assert.True(t, isInsideSingleJinjaDelimiters(tokens, src, Edit{Start: cOff, End: cOff + 1}))
		assert.False(t, isInsideSingleJinjaDelimiters(tokens, src, Edit{Start: cOff - 3, End: cOff + 1}))

		emptyOff := strings.Index(src, "{{}}") + 2
		assert.True(t, isInsideSingleJinjaDelimiters(tokens, src, Edit{Start: emptyOff, End: emptyOff}))
		assert.False(t, isInsideSingleJinjaDelimiters(tokens, src, Edit{Start: 0, End: 6}))
	})
}

func TestM11CacheSchemaDirsAndSuggestTableNameInvalidation(t *testing.T) {
	t.Parallel()

	t.Run("ComputeConfigDigest includes normalized SchemaDirs when Resolve=true without mutating caller slice", func(t *testing.T) {
		t.Parallel()

		dirs := []string{"/b/./schemas", "/a/schemas", "/b/schemas"}
		origOrder := slices.Clone(dirs)

		base := CacheConfigInput{
			Version:        "v1.15.0",
			Resolve:        true,
			DefaultProject: "p",
			DefaultDataset: "d",
			SchemaDirs:     dirs,
		}
		d1 := ComputeConfigDigest(base)
		assert.Equal(t, origOrder, dirs, "ComputeConfigDigest must not mutate caller SchemaDirs slice")

		// Same normalized set in different order -> identical digest.
		reordered := base
		reordered.SchemaDirs = []string{"/a/schemas", "/b/schemas"}
		assert.Equal(t, d1, ComputeConfigDigest(reordered))

		// Different SchemaDirs -> different digest.
		changed := base
		changed.SchemaDirs = []string{"/a/schemas", "/c/schemas"}
		assert.NotEqual(t, d1, ComputeConfigDigest(changed))

		// When Resolve=false, SchemaDirs are ignored.
		noRes1 := base
		noRes1.Resolve = false
		noRes2 := changed
		noRes2.Resolve = false
		assert.Equal(t, ComputeConfigDigest(noRes1), ComputeConfigDigest(noRes2))
	})

	t.Run("ComputeSchemaDigestWithCatalog invalidates when SuggestTableName changes for missing table", func(t *testing.T) {
		t.Parallel()

		store, err := catalog.NewStore(&bqconfig.LSPOptions{
			DefaultProject: "p",
			DefaultDataset: "d",
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close() })

		missing := []catalog.TableRef{{Project: "p", Dataset: "d", Table: "userz"}}
		dBefore := ComputeSchemaDigestWithCatalog(t.Context(), store, true, missing, nil, nil, 0)

		// Add nearby table "users" so SuggestTableName("userz") now returns "p.d.users".
		store.PutTable(&catalog.TableMeta{
			Ref:  catalog.TableRef{Project: "p", Dataset: "d", Table: "users"},
			Type: catalog.TableTypeTable,
		})
		dAfter := ComputeSchemaDigestWithCatalog(t.Context(), store, true, missing, nil, nil, 0)

		assert.NotEqual(t, dBefore, dAfter,
			"adding a close table that changes SuggestTableName for a missing ref must invalidate schema digest")
	})

	t.Run("CacheConfigDigest reflects ClientLSP SchemaDirs", func(t *testing.T) {
		t.Parallel()

		store, err := catalog.NewStore(&bqconfig.LSPOptions{
			DefaultProject: "p",
			DefaultDataset: "d",
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close() })

		l, err := New()
		require.NoError(t, err)
		t.Cleanup(func() { _ = l.Close() })

		rm := bqconfig.ResolveModeTrue
		d1, res1, err := l.CacheConfigDigest("v1", CheckOptions{
			Filename:         "q.sql",
			Store:            store,
			Resolve:          &rm,
			ClientLSP:        &bqconfig.LSPOptions{SchemaDirs: []string{filepath.Join("/tmp", "s1")}},
			ClientLSPDefined: bqconfig.LSPDefinedFields{SchemaDirs: true},
		})
		require.NoError(t, err)
		assert.True(t, res1)

		d2, res2, err := l.CacheConfigDigest("v1", CheckOptions{
			Filename:         "q.sql",
			Store:            store,
			Resolve:          &rm,
			ClientLSP:        &bqconfig.LSPOptions{SchemaDirs: []string{filepath.Join("/tmp", "s2")}},
			ClientLSPDefined: bqconfig.LSPDefinedFields{SchemaDirs: true},
		})
		require.NoError(t, err)
		assert.True(t, res2)
		assert.NotEqual(t, d1, d2)
	})
}
