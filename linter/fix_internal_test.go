package linter

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/internal/syntax"
	"github.com/paulourio/bqlang/linter/rules"
)

func newTestLinterWithCustomBindings(t *testing.T, custom []rules.RuleBinding) *Linter {
	t.Helper()

	reg := buildGlobalRegistry()
	// Clone mutable bindings array on a private registry copy so globalRegistry stays untouched.
	regCopy := *reg
	for _, b := range custom {
		id, ok := regCopy.byKey[strings.ToLower(b.Code)]
		require.True(t, ok, "unknown rule %s", b.Code)
		regCopy.bindings[id] = b
		regCopy.rules[id].Implemented = true
		regCopy.dispatcher.hasASTHandler = regCopy.dispatcher.hasASTHandler.Without(id)
		if b.CheckASTNode != nil {
			regCopy.dispatcher.Register(id, regCopy.rules[id].Code, b.RequiredTokens, b.ASTKinds, b.RequiredKinds, b.CheckASTNode)
		}
	}

	return &Linter{
		registry:    &regCopy,
		resolveMode: bqconfig.ResolveModeFalse,
	}
}

func TestFixSafeUnsafeDisplayOnlyAndI6NoqaRespect(t *testing.T) {
	t.Parallel()

	l := newTestLinterWithCustomBindings(t, []rules.RuleBinding{
		{
			Code: "CV04",
			CheckLexical: func(ctx *rules.LexicalContext) {
				const needle = "COUNT(1)"
				for off := 0; off < len(ctx.Source); {
					rel := strings.Index(ctx.Source[off:], needle)
					if rel < 0 {
						break
					}

					idx := off + rel
					ctx.Report(rules.Finding{
						Code:       "CV04",
						Span:       syntax.ByteSpan{Start: idx, End: idx + len(needle)},
						IsOrigSpan: true,
						Message:    "use COUNT(*)",
						Fixes: []rules.FixSpec{{
							Description:   "Replace COUNT(1) with COUNT(*)",
							Applicability: rules.ApplicabilitySafe,
							Edits: []rules.EditSpec{{
								Start:   idx,
								End:     idx + len(needle),
								NewText: "COUNT(*)",
							}},
						}},
					})
					off = idx + len(needle)
				}
			},
		},
		{
			Code: "CV05",
			CheckLexical: func(ctx *rules.LexicalContext) {
				if idx := strings.Index(ctx.Source, "= NULL"); idx >= 0 {
					ctx.Report(rules.Finding{
						Code:       "CV05",
						Span:       syntax.ByteSpan{Start: idx, End: idx + len("= NULL")},
						IsOrigSpan: true,
						Message:    "use IS NULL",
						Fixes: []rules.FixSpec{{
							Description:   "Replace = NULL with IS NULL",
							Applicability: rules.ApplicabilityUnsafe,
							Edits: []rules.EditSpec{{
								Start:   idx,
								End:     idx + len("= NULL"),
								NewText: "IS NULL",
							}},
						}},
					})
				}
			},
		},
		{
			Code: "BQI001",
			CheckLexical: func(ctx *rules.LexicalContext) {
				if idx := strings.Index(ctx.Source, "QUALIFY_CANDIDATE"); idx >= 0 {
					ctx.Report(rules.Finding{
						Code:       "BQI001",
						Span:       syntax.ByteSpan{Start: idx, End: idx + len("QUALIFY_CANDIDATE")},
						IsOrigSpan: true,
						Message:    "prefer QUALIFY",
						Fixes: []rules.FixSpec{{
							Description:   "Rewrite to QUALIFY",
							Applicability: rules.ApplicabilityDisplayOnly,
							Edits: []rules.EditSpec{{
								Start:   idx,
								End:     idx + len("QUALIFY_CANDIDATE"),
								NewText: "QUALIFY",
							}},
						}},
					})
				}
			},
		},
	})

	sql := "SELECT COUNT(1) FROM t WHERE a = NULL AND QUALIFY_CANDIDATE = 1;\nSELECT COUNT(1) FROM t2 -- noqa: CV04\n"

	// Safe mode applies only first COUNT(1); respects I6 noqa on line 2, leaves Unsafe CV05 and DisplayOnly BQI001.
	resSafe, err := l.Fix(t.Context(), sql, FixOptions{})
	require.NoError(t, err)
	assert.True(t, resSafe.Changed)
	assert.Equal(t, 1, resSafe.Iterations)
	assert.Equal(t, 1, resSafe.AppliedByRule["CV04"])
	assert.Contains(t, resSafe.Source, "SELECT COUNT(*) FROM t WHERE a = NULL AND QUALIFY_CANDIDATE = 1")
	assert.Contains(t, resSafe.Source, "SELECT COUNT(1) FROM t2 -- noqa: CV04")
	require.Len(t, resSafe.Remaining, 2)

	// UnsafeFixes applies CV05 too, still never applies DisplayOnly BQI001.
	resUnsafe, err := l.Fix(t.Context(), sql, FixOptions{UnsafeFixes: true})
	require.NoError(t, err)
	assert.True(t, resUnsafe.Changed)
	assert.Contains(t, resUnsafe.Source, "WHERE a IS NULL AND QUALIFY_CANDIDATE = 1")
	require.Len(t, resUnsafe.Remaining, 1)
	assert.Equal(t, "BQI001", resUnsafe.Remaining[0].Code)

	// Unfixable config blocks CV04 from being applied.
	resUnfixable, err := l.Fix(t.Context(), sql, FixOptions{
		CheckOptions: CheckOptions{
			Overrides: &bqconfig.LintOverrides{Unfixable: []string{"CV04"}},
		},
	})
	require.NoError(t, err)
	assert.False(t, resUnfixable.Changed)
}

func TestFixPreparedIsolationLevelAndOverlappingDeferral(t *testing.T) {
	t.Parallel()

	l := newTestLinterWithCustomBindings(t, []rules.RuleBinding{
		{
			Code: "AL09",
			CheckLexical: func(ctx *rules.LexicalContext) {
				if idx := strings.Index(ctx.Source, "a AS a"); idx >= 0 {
					ctx.Report(rules.Finding{
						Code:       "AL09",
						Span:       syntax.ByteSpan{Start: idx, End: idx + len("a AS a")},
						IsOrigSpan: true,
						Message:    "self alias",
						Fixes: []rules.FixSpec{{
							Description:    "drop self alias",
							Applicability:  rules.ApplicabilitySafe,
							IsolationLevel: 7,
							Edits: []rules.EditSpec{{
								Start:   idx,
								End:     idx + len("a AS a"),
								NewText: "a",
							}},
						}},
					})
				}
			},
		},
		{
			Code: "ST01",
			CheckLexical: func(ctx *rules.LexicalContext) {
				if idx := strings.Index(ctx.Source, "b AS b"); idx >= 0 {
					ctx.Report(rules.Finding{
						Code:       "ST01",
						Span:       syntax.ByteSpan{Start: idx, End: idx + len("b AS b")},
						IsOrigSpan: true,
						Message:    "same group",
						Fixes: []rules.FixSpec{{
							Description:    "drop b self alias",
							Applicability:  rules.ApplicabilitySafe,
							IsolationLevel: 7, // shares IsolationLevel=7 with AL09 -> deferred to pass 2
							Edits: []rules.EditSpec{{
								Start:   idx,
								End:     idx + len("b AS b"),
								NewText: "b",
							}},
						}},
					})
				}
			},
		},
	})

	src := "SELECT a AS a, b AS b FROM t"
	tokens, mask := syntax.ScanWithFlags(src)
	li := syntax.NewLineIndex(src)
	in := PreparedInput{
		Filename:    "iso.sql",
		Source:      src,
		LineIndex:   li,
		Tokens:      tokens,
		TriggerMask: mask,
	}

	res, err := l.FixPrepared(t.Context(), in, FixOptions{})
	require.NoError(t, err)
	assert.True(t, res.Changed)
	assert.Equal(t, 2, res.Iterations, "same IsolationLevel group must defer second fix to iteration 2")
	assert.Equal(t, "SELECT a, b FROM t", res.Source)
	assert.Empty(t, res.Remaining)
}

func TestFixCycleDetectionReturnsErrFixCycleDetected(t *testing.T) {
	t.Parallel()

	l := newTestLinterWithCustomBindings(t, []rules.RuleBinding{
		{
			Code: "CV01",
			CheckLexical: func(ctx *rules.LexicalContext) {
				if idx := strings.Index(ctx.Source, "!="); idx >= 0 {
					ctx.Report(rules.Finding{
						Code:       "CV01",
						Span:       syntax.ByteSpan{Start: idx, End: idx + 2},
						IsOrigSpan: true,
						Message:    "flip != to <>",
						Fixes: []rules.FixSpec{{
							Applicability: rules.ApplicabilitySafe,
							Edits:         []rules.EditSpec{{Start: idx, End: idx + 2, NewText: "<>"}},
						}},
					})

					return
				}

				if idx := strings.Index(ctx.Source, "<>"); idx >= 0 {
					ctx.Report(rules.Finding{
						Code:       "CV01",
						Span:       syntax.ByteSpan{Start: idx, End: idx + 2},
						IsOrigSpan: true,
						Message:    "flip <> to !=",
						Fixes: []rules.FixSpec{{
							Applicability: rules.ApplicabilitySafe,
							Edits:         []rules.EditSpec{{Start: idx, End: idx + 2, NewText: "!="}},
						}},
					})
				}
			},
		},
	})

	res, err := l.Fix(t.Context(), "SELECT 1 != 2", FixOptions{
		CheckOptions: CheckOptions{
			Overrides: &bqconfig.LintOverrides{
				Select:        []string{"CV01"},
				SelectDefined: true,
			},
		},
		MaxIterations: 10,
	})
	require.ErrorIs(t, err, ErrFixCycleDetected)
	require.NotNil(t, res)
	assert.Equal(t, 1, res.Iterations)
	assert.Equal(t, "SELECT 1 <> 2", res.Source)
}

func TestFixRejectsOutOfBoundsEditSpecsAndDowngradesNonContiguousUnsafe(t *testing.T) {
	t.Parallel()

	t.Run("out-of-bounds IsOrigSpan EditSpec rejected without clamping", func(t *testing.T) {
		t.Parallel()

		l := newTestLinterWithCustomBindings(t, []rules.RuleBinding{
			{
				Code: "CV04",
				CheckLexical: func(ctx *rules.LexicalContext) {
					ctx.Report(rules.Finding{
						Code:       "CV04",
						Span:       syntax.ByteSpan{Start: 0, End: len(ctx.Source)},
						IsOrigSpan: true,
						Message:    "bad edit span",
						Fixes: []rules.FixSpec{{
							Description:   "out of bounds",
							Applicability: rules.ApplicabilitySafe,
							Edits:         []rules.EditSpec{{Start: 0, End: 999, NewText: "X"}},
						}},
					})
				},
			},
		})

		src := "SELECT 1"
		res, err := l.Fix(t.Context(), src, FixOptions{})
		require.NoError(t, err)
		assert.False(t, res.Changed)
		assert.Equal(t, src, res.Source)
		require.Len(t, res.Remaining, 1)
		assert.Empty(t, res.Remaining[0].Fixes)
	})

	t.Run("out-of-bounds shadow EditSpec rejected in CheckPrepared", func(t *testing.T) {
		t.Parallel()

		l := newTestLinterWithCustomBindings(t, []rules.RuleBinding{
			{
				Code: "CV04",
				CheckStmt: func(ctx *rules.StmtContext) {
					ctx.Report(rules.Finding{
						Code:    "CV04",
						Span:    syntax.ByteSpan{Start: 0, End: len(ctx.StmtSQL)},
						Message: "bad shadow edit span",
						Fixes: []rules.FixSpec{{
							Description:   "negative shadow start",
							Applicability: rules.ApplicabilitySafe,
							Edits:         []rules.EditSpec{{Start: -2, End: 3, NewText: "X"}},
						}},
					})
				},
			},
		})

		src := "SELECT 1"
		tokens, mask := syntax.ScanWithFlags(src)
		proj := syntax.ProjectSQL(src, tokens)
		in := PreparedInput{
			Filename:    "shadow_oob.sql",
			Source:      src,
			LineIndex:   syntax.NewLineIndex(src),
			Tokens:      tokens,
			TriggerMask: mask,
			Projected:   proj,
			Statements: []PreparedStatement{{
				ShadowSpan: syntax.ByteSpan{Start: 0, End: len(proj.SQL)},
				OrigSpan:   syntax.ByteSpan{Start: 0, End: len(src)},
				SQL:        proj.SQL,
			}},
		}

		res, err := l.FixPrepared(t.Context(), in, FixOptions{})
		require.NoError(t, err)
		assert.False(t, res.Changed)
		assert.Equal(t, src, res.Source)
		require.Len(t, res.Remaining, 1)
		assert.Empty(t, res.Remaining[0].Fixes)
	})

	t.Run("non-contiguous Jinja span downgrades ApplicabilityUnsafe to DisplayOnly", func(t *testing.T) {
		t.Parallel()

		l := newTestLinterWithCustomBindings(t, []rules.RuleBinding{
			{
				Code: "CV05",
				CheckStmt: func(ctx *rules.StmtContext) {
					ctx.Report(rules.Finding{
						Code:    "CV05",
						Span:    syntax.ByteSpan{Start: 0, End: len(ctx.StmtSQL)},
						Message: "unsafe spanning jinja",
						Fixes: []rules.FixSpec{{
							Description:   "unsafe rewrite",
							Applicability: rules.ApplicabilityUnsafe,
							Edits:         []rules.EditSpec{{Start: 0, End: len(ctx.StmtSQL), NewText: "SELECT 2"}},
						}},
					})
				},
			},
		})

		src := "SELECT {{ col }} FROM t"
		tokens, mask := syntax.ScanWithFlags(src)
		proj := syntax.ProjectSQL(src, tokens)
		in := PreparedInput{
			Filename:    "jinja_unsafe.sql.j2",
			Source:      src,
			LineIndex:   syntax.NewLineIndex(src),
			Tokens:      tokens,
			TriggerMask: mask,
			Projected:   proj,
			Statements: []PreparedStatement{{
				ShadowSpan: syntax.ByteSpan{Start: 0, End: len(proj.SQL)},
				OrigSpan:   syntax.ByteSpan{Start: 0, End: len(src)},
				SQL:        proj.SQL,
			}},
		}

		res, err := l.FixPrepared(t.Context(), in, FixOptions{UnsafeFixes: true})
		require.NoError(t, err)
		assert.False(t, res.Changed)
		assert.Equal(t, src, res.Source)
		require.Len(t, res.Remaining, 1)
		require.Len(t, res.Remaining[0].Fixes, 1)
		assert.Equal(t, ApplicabilityDisplayOnly, res.Remaining[0].Fixes[0].Applicability)
	})
}

func TestFixBQL001EligibleAndWithOverridesUnsafeAndGuards(t *testing.T) {
	t.Parallel()

	t.Run("BQL001 Safe fix is eligible while syntax is skipped", func(t *testing.T) {
		t.Parallel()

		l := newTestLinterWithCustomBindings(t, []rules.RuleBinding{
			{
				Code: "BQL001",
				CheckLexical: func(ctx *rules.LexicalContext) {
					const marker = " -- noqa: BQP001"
					if idx := strings.Index(ctx.Source, marker); idx >= 0 {
						ctx.Report(rules.Finding{
							Code:       "BQL001",
							Span:       syntax.ByteSpan{Start: idx + 1, End: idx + len(marker)},
							IsOrigSpan: true,
							Message:    "unused noqa",
							Fixes: []rules.FixSpec{{
								Description:   "Remove unused noqa",
								Applicability: rules.ApplicabilitySafe,
								Edits:         []rules.EditSpec{{Start: idx, End: idx + len(marker), NewText: ""}},
							}},
						})
					}
				},
			},
		})

		res, err := l.Fix(t.Context(), "SELECT 1 -- noqa: BQP001\n", FixOptions{})
		require.NoError(t, err)
		assert.True(t, res.Changed)
		assert.Equal(t, "SELECT 1\n", res.Source)
		assert.Equal(t, 1, res.AppliedByRule["BQL001"])
	})

	t.Run("WithOverrides UnsafeFixes honored when FixOptions.Overrides is nil", func(t *testing.T) {
		t.Parallel()

		unsafeTrue := true
		l := newTestLinterWithCustomBindings(t, []rules.RuleBinding{
			{
				Code: "CV05",
				CheckLexical: func(ctx *rules.LexicalContext) {
					if idx := strings.Index(ctx.Source, "= NULL"); idx >= 0 {
						ctx.Report(rules.Finding{
							Code:       "CV05",
							Span:       syntax.ByteSpan{Start: idx, End: idx + len("= NULL")},
							IsOrigSpan: true,
							Message:    "use IS NULL",
							Fixes: []rules.FixSpec{{
								Description:   "Replace = NULL with IS NULL",
								Applicability: rules.ApplicabilityUnsafe,
								Edits:         []rules.EditSpec{{Start: idx, End: idx + len("= NULL"), NewText: "IS NULL"}},
							}},
						})
					}
				},
			},
		})
		l.overrides = &bqconfig.LintOverrides{UnsafeFixes: &unsafeTrue}

		res, err := l.Fix(t.Context(), "SELECT 1 WHERE a = NULL", FixOptions{})
		require.NoError(t, err)
		assert.True(t, res.Changed)
		assert.Equal(t, "SELECT 1 WHERE a IS NULL", res.Source)
	})

	t.Run("findingToDiagnostic drops findings for disabled rules and guards ResolutionRequired script rules", func(t *testing.T) {
		t.Parallel()

		l := newTestLinterWithCustomBindings(t, []rules.RuleBinding{
			{
				Code: "BQP001", // ResolutionRequired
				CheckScript: func(ctx *rules.ScriptContext) {
					ctx.Report(rules.Finding{
						Code:       "BQP001",
						Span:       syntax.ByteSpan{Start: 0, End: 1},
						IsOrigSpan: true,
						Message:    "should not run when unresolved",
					})
				},
			},
			{
				Code: "CV04",
				CheckLexical: func(ctx *rules.LexicalContext) {
					// Emit a finding for a disabled sibling rule CV05.
					ctx.Report(rules.Finding{
						Code:       "CV05",
						Span:       syntax.ByteSpan{Start: 0, End: 1},
						IsOrigSpan: true,
						Message:    "disabled rule finding",
					})
				},
			},
		})

		diags, err := l.Check(t.Context(), "SELECT 1", CheckOptions{
			Overrides: &bqconfig.LintOverrides{
				Ignore: []string{"CV05"},
			},
		})
		require.NoError(t, err)
		assert.Empty(t, diags)
	})
}
