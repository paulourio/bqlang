package linter

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/formatter"
	"github.com/paulourio/bqlang/internal/syntax"
	"github.com/paulourio/bqlang/internal/wasm"
	"github.com/paulourio/bqlang/linter/rules"
)

func TestFixClientLintSettingsResolutionAndObservability(t *testing.T) {
	t.Parallel()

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
			Code: "CV04",
			CheckLexical: func(ctx *rules.LexicalContext) {
				if idx := strings.Index(ctx.Source, "COUNT(1)"); idx >= 0 {
					ctx.Report(rules.Finding{
						Code:       "CV04",
						Span:       syntax.ByteSpan{Start: idx, End: idx + len("COUNT(1)")},
						IsOrigSpan: true,
						Message:    "use COUNT(*)",
						Fixes: []rules.FixSpec{{
							Description:   "Replace COUNT(1) with COUNT(*)",
							Applicability: rules.ApplicabilitySafe,
							Edits: []rules.EditSpec{{
								Start:   idx,
								End:     idx + len("COUNT(1)"),
								NewText: "COUNT(*)",
							}},
						}},
					})
				}
			},
		},
	})

	t.Run("ClientLint UnsafeFixes and FormatAfterFix honored when file config omits them", func(t *testing.T) {
		t.Parallel()

		sql := "select COUNT(1) from t where a = NULL"
		res, err := l.Fix(t.Context(), sql, FixOptions{
			CheckOptions: CheckOptions{
				ClientLint: &bqconfig.LintOptions{
					UnsafeFixes:      true,
					MaxFixIterations: 8,
					FormatAfterFix:   bqconfig.FormatAfterFixTrue,
				},
				ClientLintDefined: bqconfig.LintDefinedFields{
					UnsafeFixes:      true,
					MaxFixIterations: true,
					FormatAfterFix:   true,
				},
			},
		})
		require.NoError(t, err)
		assert.True(t, res.Changed)
		assert.True(t, res.Formatted)
		assert.True(t, res.Converged)
		assert.Contains(t, res.Source, "SELECT COUNT(*)")
		assert.Contains(t, res.Source, "IS NULL")
		assert.Equal(t, 1, res.AppliedByRule["CV04"])
		assert.Equal(t, 1, res.AppliedByRule["CV05"])
		assert.Len(t, res.Applied, 2)
		assert.Empty(t, res.Skipped)
	})

	t.Run("ClientLint MaxFixIterations caps loop", func(t *testing.T) {
		t.Parallel()

		lIter := newTestLinterWithCustomBindings(t, []rules.RuleBinding{
			{
				Code: "CV04",
				CheckLexical: func(ctx *rules.LexicalContext) {
					if idx := strings.Index(ctx.Source, "COUNT(1)"); idx >= 0 {
						ctx.Report(rules.Finding{
							Code:       "CV04",
							Span:       syntax.ByteSpan{Start: idx, End: idx + len("COUNT(1)")},
							IsOrigSpan: true,
							Message:    "use COUNT(*)",
							Fixes: []rules.FixSpec{{
								Description:    "Replace one COUNT(1)",
								Applicability:  rules.ApplicabilitySafe,
								IsolationLevel: 99,
								Edits: []rules.EditSpec{{
									Start:   idx,
									End:     idx + len("COUNT(1)"),
									NewText: "COUNT(*)",
								}},
							}},
						})
					}
				},
			},
		})

		sql := "SELECT COUNT(1) AS a, COUNT(1) AS b, COUNT(1) AS c FROM t"
		res, err := lIter.Fix(t.Context(), sql, FixOptions{
			CheckOptions: CheckOptions{
				ClientLint:        &bqconfig.LintOptions{MaxFixIterations: 1},
				ClientLintDefined: bqconfig.LintDefinedFields{MaxFixIterations: true},
			},
		})
		require.NoError(t, err)
		assert.True(t, res.Changed)
		assert.False(t, res.Converged)
		assert.Equal(t, 1, res.Iterations)
		assert.Equal(t, "SELECT COUNT(*) AS a, COUNT(1) AS b, COUNT(1) AS c FROM t", res.Source)
		require.Len(t, res.Remaining, 1)
	})

	t.Run("File config overrides ClientLint UnsafeFixes and Unfixable records Skipped", func(t *testing.T) {
		t.Parallel()

		cfg := &bqconfig.LoadedConfig{
			PrintOptions: formatter.DefaultPrintOptions(),
			LSP:          bqconfig.DefaultLSPOptions(),
			Lint: &bqconfig.LintOptions{
				Enabled:     true,
				Select:      []string{"DEFAULT"},
				Fixable:     []string{"ALL"},
				Unfixable:   []string{"CV04"},
				UnsafeFixes: false,
			},
			LintDefined: bqconfig.LintDefinedFields{
				Section:     true,
				Unfixable:   true,
				UnsafeFixes: true,
			},
		}

		sql := "SELECT COUNT(1) FROM t WHERE a = NULL"
		res, err := l.Fix(t.Context(), sql, FixOptions{
			CheckOptions: CheckOptions{
				Config:            cfg,
				ClientLint:        &bqconfig.LintOptions{UnsafeFixes: true},
				ClientLintDefined: bqconfig.LintDefinedFields{UnsafeFixes: true},
			},
		})
		require.NoError(t, err)
		assert.False(t, res.Changed)
		assert.True(t, res.Converged)
		require.Len(t, res.Remaining, 2)
		require.Len(t, res.Skipped, 2)
	})
}

func TestSelectFixBatchIntervalConflictAndOrdering(t *testing.T) {
	t.Parallel()

	t.Run("earlier disjoint Unsafe fix is not blocked by later Safe fix and multi-edit gaps accept middle fix", func(t *testing.T) {
		t.Parallel()

		l := newTestLinterWithCustomBindings(t, []rules.RuleBinding{
			{
				Code: "CV05",
				CheckLexical: func(ctx *rules.LexicalContext) {
					if idx := strings.Index(ctx.Source, "1 = NULL"); idx >= 0 {
						ctx.Report(rules.Finding{
							Code:       "CV05",
							Span:       syntax.ByteSpan{Start: idx, End: idx + 8},
							IsOrigSpan: true,
							Message:    "early unsafe",
							Fixes: []rules.FixSpec{{
								Description:   "fix early",
								Applicability: rules.ApplicabilityUnsafe,
								Edits:         []rules.EditSpec{{Start: idx, End: idx + 8, NewText: "1 IS NULL"}},
							}},
						})
					}
				},
			},
			{
				Code: "CV04",
				CheckLexical: func(ctx *rules.LexicalContext) {
					i1 := strings.Index(ctx.Source, "COUNT(1)")
					i2 := strings.Index(ctx.Source, "COUNT(0)")
					if i1 >= 0 && i2 > i1 {
						ctx.Report(rules.Finding{
							Code:       "CV04",
							Span:       syntax.ByteSpan{Start: i2, End: i2 + 8},
							IsOrigSpan: true,
							Message:    "multi-edit safe",
							Fixes: []rules.FixSpec{{
								Description:   "fix counts",
								Applicability: rules.ApplicabilitySafe,
								Edits: []rules.EditSpec{
									{Start: i2, End: i2 + 8, NewText: "COUNT(*)"},
									{Start: i1, End: i1 + 8, NewText: "COUNT(*)"},
								},
							}},
						})
					}
				},
			},
			{
				Code: "AL09",
				CheckLexical: func(ctx *rules.LexicalContext) {
					if idx := strings.Index(ctx.Source, "x AS x"); idx >= 0 {
						ctx.Report(rules.Finding{
							Code:       "AL09",
							Span:       syntax.ByteSpan{Start: idx, End: idx + 6},
							IsOrigSpan: true,
							Message:    "middle safe",
							Fixes: []rules.FixSpec{{
								Description:   "drop x AS x",
								Applicability: rules.ApplicabilitySafe,
								Edits:         []rules.EditSpec{{Start: idx, End: idx + 6, NewText: "x"}},
							}},
						})
					}
				},
			},
		})

		sql := "SELECT 1 = NULL, COUNT(1), x AS x, COUNT(0) FROM t"
		res, err := l.Fix(t.Context(), sql, FixOptions{UnsafeFixes: true})
		require.NoError(t, err)
		assert.True(t, res.Changed)
		assert.Equal(t, 1, res.Iterations, "disjoint early Unsafe, multi-edit Safe, and middle Safe must all apply in 1 batch")
		assert.Equal(t, "SELECT 1 IS NULL, COUNT(*), x, COUNT(*) FROM t", res.Source)
	})

	t.Run("zero-length insertions at distinct offsets apply together while identical offsets defer", func(t *testing.T) {
		t.Parallel()

		src := "SELECT a, b FROM t"
		diags := []Diagnostic{
			{
				Code: "RF02",
				Fixes: []Fix{{
					Description:   "qualify a",
					Applicability: ApplicabilitySafe,
					Edits:         []Edit{{Start: 7, End: 7, NewText: "t."}},
				}},
			},
			{
				Code: "RF02",
				Fixes: []Fix{{
					Description:   "qualify b",
					Applicability: ApplicabilitySafe,
					Edits:         []Edit{{Start: 10, End: 10, NewText: "t."}},
				}},
			},
			{
				Code: "CV04",
				Fixes: []Fix{{
					Description:   "dup insertion at 7",
					Applicability: ApplicabilitySafe,
					Edits:         []Edit{{Start: 7, End: 7, NewText: "x."}},
				}},
			},
		}

		allFixable := globalRegistry.allSet
		batchCands, batchEdits := selectFixBatch(PreparedInput{Source: src}, diags, allFixable, nil, true)
		require.Len(t, batchCands, 2)
		require.Len(t, batchEdits, 2)
		assert.Equal(t, "SELECT x.a, t.b FROM t", applyEdits(src, batchEdits))
	})
}

func TestSafetyInvariantI2JinjaAndBranchGuards(t *testing.T) {
	t.Parallel()

	t.Run("IsOrigSpan edits overlapping Jinja expr or elif/else branch boundaries are blocked as DisplayOnly", func(t *testing.T) {
		t.Parallel()

		l := newTestLinterWithCustomBindings(t, []rules.RuleBinding{
			{
				Code: "CV04",
				CheckLexical: func(ctx *rules.LexicalContext) {
					if idx := strings.Index(ctx.Source, "{{ col }}"); idx >= 0 {
						ctx.Report(rules.Finding{
							Code:       "CV04",
							Span:       syntax.ByteSpan{Start: idx, End: idx + len("{{ col }}")},
							IsOrigSpan: true,
							Message:    "touches jinja expr",
							Fixes: []rules.FixSpec{{
								Description:   "overwrite jinja expr",
								Applicability: rules.ApplicabilitySafe,
								Edits:         []rules.EditSpec{{Start: idx, End: idx + len("{{ col }}"), NewText: "col"}},
							}},
						})
					}
					if idx := strings.Index(ctx.Source, "{% else %}"); idx >= 0 {
						ctx.Report(rules.Finding{
							Code:       "CV04",
							Span:       syntax.ByteSpan{Start: idx, End: idx + len("{% else %}\nSELECT 2")},
							IsOrigSpan: true,
							Message:    "touches else branch",
							Fixes: []rules.FixSpec{{
								Description:   "overwrite else branch",
								Applicability: rules.ApplicabilitySafe,
								Edits:         []rules.EditSpec{{Start: idx, End: idx + len("{% else %}\nSELECT 2"), NewText: "SELECT 3"}},
							}},
						})
					}
				},
			},
		})

		src := "{% if flag %}\nSELECT {{ col }} FROM t\n{% else %}\nSELECT 2 FROM t\n{% endif %}\n"
		res, err := l.Fix(t.Context(), src, FixOptions{
			CheckOptions: CheckOptions{Filename: "guard_i2.sql.j2"},
			UnsafeFixes:  true,
		})
		require.NoError(t, err)
		assert.False(t, res.Changed)
		assert.Equal(t, src, res.Source)
		require.Len(t, res.Remaining, 2)
		for _, d := range res.Remaining {
			require.Len(t, d.Fixes, 1)
			assert.Equal(t, ApplicabilityDisplayOnly, d.Fixes[0].Applicability)
		}
		require.NotEmpty(t, res.Skipped)
		assert.Equal(t, skipReasonJinjaI2, res.Skipped[0].Reason)
	})

	t.Run("JJ01 inside delimiters and BQL001 on Jinja comment remain Safe", func(t *testing.T) {
		t.Parallel()

		l, err := New()
		require.NoError(t, err)
		t.Cleanup(func() { _ = l.Close() })

		src := "SELECT {{col}} FROM t {# noqa: BQP004 #}\n"
		res, err := l.Fix(t.Context(), src, FixOptions{
			CheckOptions: CheckOptions{Filename: "ok_i2.sql.j2"},
		})
		require.NoError(t, err)
		assert.True(t, res.Changed)
		assert.Equal(t, "SELECT {{ col }} FROM t\n", res.Source)
		assert.Equal(t, 1, res.AppliedByRule["JJ01"])
		assert.Equal(t, 1, res.AppliedByRule["BQL001"])
	})
}

func TestSafetyInvariantI3TokenGluingAndRealRules(t *testing.T) {
	t.Parallel()

	t.Run("wouldGlueBytes unit coverage", func(t *testing.T) {
		t.Parallel()

		gluePairs := [][2]byte{
			{'T', 'a'},
			{'1', '2'},
			{'b', '\''},
			{'B', '"'},
			{'r', '\''},
			{'R', '"'},
			{'1', '.'},
			{'.', '5'},
			{'@', 'p'},
			{'@', '@'},
			{'`', '`'},
			{'`', 'J'},
			{'T', '`'},
			{'-', '-'},
			{'/', '*'},
			{'/', '/'},
			{'*', '/'},
			{'|', '>'},
			{'-', '>'},
			{'=', '>'},
			{'|', '|'},
			{'<', '<'},
			{'>', '>'},
			{'<', '>'},
			{'!', '='},
			{'<', '='},
			{'>', '='},
			{'+', '='},
			{'-', '='},
			{'{', '{'},
			{'{', '%'},
			{'{', '#'},
			{'T', '@'},
			{'1', '@'},
			{'`', '@'},
			{'T', '{'},
			{'1', '{'},
			{'`', '{'},
			{'}', 'A'},
			{'}', '1'},
			{'}', '`'},
			{'}', '\''},
			{'}', '"'},
			{'}', '{'},
		}
		for _, p := range gluePairs {
			assert.True(t, wouldGlueBytes(p[0], p[1]), "expected glue for %q+%q", p[0], p[1])
		}

		safePairs := [][2]byte{
			{'.', 'c'},
			{'(', 'u'},
			{')', 'E'},
			{';', 'S'},
			{' ', 'a'},
			{'a', ' '},
			{'1', '+'},
			{'\'', ' '},
			{'T', '('},
			{'>', '{'},
			{'(', '@'},
			{'=', '@'},
			{' ', '{'},
			{'}', ' '},
			{'}', ')'},
			{'}', ','},
			{'}', ';'},
		}
		for _, p := range safePairs {
			assert.False(t, wouldGlueBytes(p[0], p[1]), "unexpected glue for %q+%q", p[0], p[1])
		}
	})

	t.Run("BQL001 Fix prevents gluing across all /* noqa */ident hazards", func(t *testing.T) {
		t.Parallel()

		l, err := New()
		require.NoError(t, err)
		t.Cleanup(func() { _ = l.Close() })

		cases := []struct {
			in        string
			want      string
			filename  string
			checkSynt bool
		}{
			{"SELECT /* noqa: BQP004 */a FROM t\n", "SELECT a FROM t\n", "i3_bql.sql", true},
			{"SELECT/* noqa: BQP004 */a FROM t\n", "SELECT a FROM t\n", "i3_bql.sql", true},
			{"SELECT 1/* noqa: BQP004 */2\n", "SELECT 1 2\n", "i3_bql.sql", false},
			{"SELECT -/* noqa: BQP004 */-1\n", "SELECT - -1\n", "i3_bql.sql", true},
			{"SELECT `a`/* noqa: BQP004 */`b` FROM t\n", "SELECT `a` `b` FROM t\n", "i3_bql.sql", true},
			{"SELECT /* noqa: BQP004 */@param FROM t;\n", "SELECT @param FROM t;\n", "i3_param.sql", true},
			{"SELECT /* noqa: BQP004 */@@time_zone FROM t;\n", "SELECT @@time_zone FROM t;\n", "i3_sysvar.sql", true},
			{"SELECT 1 /* noqa: BQP004 */@param FROM t;\n", "SELECT 1 @param FROM t;\n", "i3_num_param.sql", false},
			{"SELECT {{ col }} /* noqa: BQP004 */AS x FROM t;\n", "SELECT {{ col }} AS x FROM t;\n", "i3_j1.sql.j2", true},
			{"SELECT {{ col }} /* noqa: BQP004 */FROM t;\n", "SELECT {{ col }} FROM t;\n", "i3_j2.sql.j2", true},
			{"SELECT {% if flag %}a{% endif %} /* noqa: BQP004 */FROM t;\n", "SELECT {% if flag %}a{% endif %} FROM t;\n", "i3_j3.sql.j2", true},
			{"SELECT /* noqa: BQP004 */{{ col }} FROM t;\n", "SELECT {{ col }} FROM t;\n", "i3_j4.sql.j2", true},
			{"SELECT {# noqa: BQP004 #}{{ col }} FROM t;\n", "SELECT {{ col }} FROM t;\n", "i3_j5.sql.j2", true},
			{"{# noqa: BQP004 #}{{ col }}\n", "{{ col }}\n", "i3_j6.sql.j2", false},
		}

		for _, tc := range cases {
			res, fixErr := l.Fix(t.Context(), tc.in, FixOptions{CheckOptions: CheckOptions{Filename: tc.filename}})
			require.NoError(t, fixErr, tc.in)
			assert.True(t, res.Changed, tc.in)
			assert.Equal(t, tc.want, res.Source, tc.in)
			assert.Empty(t, res.Quarantined, tc.in)
			if tc.checkSynt {
				assert.Zero(t, countSyntaxDiags(res.Remaining), "syntax error after fixing %q -> %q", tc.in, res.Source)
			}
		}
	})

	t.Run("adjacent touching edits reconcile I3 across batch and mixed cosmetic subsets", func(t *testing.T) {
		t.Parallel()

		l, err := New()
		require.NoError(t, err)
		t.Cleanup(func() { _ = l.Close() })

		cases := []struct {
			name        string
			sql         string
			unsafe      bool
			want        string
			checkSyntax bool
		}{
			{
				name:        "two noqa comments separated by space",
				sql:         "SELECT/* noqa: BQP004 */ /* noqa: BQP006 */user_id FROM ds.users;\n",
				want:        "SELECT user_id FROM ds.users;\n",
				checkSyntax: true,
			},
			{
				name:        "two abutting noqa comments",
				sql:         "SELECT/* noqa: BQP004 *//* noqa: BQP006 */user_id FROM ds.users;\n",
				want:        "SELECT user_id FROM ds.users;\n",
				checkSyntax: true,
			},
			{
				name:        "two noqa comments between identifiers",
				sql:         "SELECT a/* noqa: BQP004 */ /* noqa: CV04 */b FROM t;\n",
				want:        "SELECT a b FROM t;\n",
				checkSyntax: true,
			},
			{
				name:        "two abutting noqa comments between numbers",
				sql:         "SELECT 1/* noqa: BQP004 *//* noqa: BQP006 */2;\n",
				want:        "SELECT 1 2;\n",
				checkSyntax: false,
			},
			{
				name:        "ST01 plus abutting BQL001 before END",
				sql:         "SELECT CASE WHEN user_id > 0 THEN 1 ELSE (NULL)/* noqa: BQP004 */END FROM ds.users;\n",
				want:        "SELECT CASE WHEN user_id > 0 THEN 1 END FROM ds.users;\n",
				checkSyntax: true,
			},
			{
				name:        "CV05 plus abutting BQL001 before AND",
				sql:         "SELECT 1 FROM ds.users WHERE a = (NULL)/* noqa: BQP004 */AND b = 1;\n",
				unsafe:      true,
				want:        "SELECT 1 FROM ds.users WHERE a IS NULL AND b = 1;\n",
				checkSyntax: true,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				res, fixErr := l.Fix(t.Context(), tc.sql, FixOptions{
					CheckOptions: CheckOptions{Filename: "adj_i3.sql"},
					UnsafeFixes:  tc.unsafe,
				})
				require.NoError(t, fixErr)
				assert.True(t, res.Changed)
				assert.Equal(t, tc.want, res.Source)
				assert.Empty(t, res.Quarantined)
				if tc.checkSyntax {
					assert.Zero(t, countSyntaxDiags(res.Remaining))
				}
			})
		}

		// Duplicate zero-length edits at the same offset within a single Fix must be rejected.
		_, ok := validateAndSortFixEdits([]Edit{
			{Start: 6, End: 6, NewText: "a"},
			{Start: 6, End: 6, NewText: "b"},
		}, 10)
		assert.False(t, ok)
	})

	t.Run("real rules AL05 AL09 CV05 BQC001 ST01 and synthetic DISTINCT(a) never glue tokens", func(t *testing.T) {
		t.Parallel()

		l, err := New()
		require.NoError(t, err)
		t.Cleanup(func() { _ = l.Close() })

		cases := []struct {
			name        string
			sql         string
			unsafe      bool
			mustContain string
			mustNotHave string
		}{
			{
				name:        "AL05 backticked alias abutting JOIN",
				sql:         "SELECT 1 FROM tbl AS `a`JOIN other_tbl ON TRUE;\n",
				unsafe:      true,
				mustContain: "FROM tbl JOIN",
				mustNotHave: "tblJOIN",
			},
			{
				name:        "AL09 backticked self-alias abutting FROM",
				sql:         "SELECT a AS `a`FROM t;\n",
				unsafe:      false,
				mustContain: "SELECT a FROM t",
				mustNotHave: "aFROM",
			},
			{
				name:        "CV05 parenthesized NULL abutting AND",
				sql:         "SELECT 1 FROM t WHERE a = (NULL)AND b = 1;\n",
				unsafe:      true,
				mustContain: "IS NULL AND",
				mustNotHave: "NULLAND",
			},
			{
				name:        "CV05 parenthesized NULL after WHERE",
				sql:         "SELECT 1 FROM t WHERE(NULL)= a;\n",
				unsafe:      true,
				mustContain: "WHERE a IS NULL",
				mustNotHave: "WHEREa",
			},
			{
				name:        "BQC001 parenthesized LHS after WHERE",
				sql:         "SELECT 1 FROM t WHERE(t.x) NOT IN (SELECT u.y FROM u);\n",
				unsafe:      true,
				mustContain: "WHERE NOT EXISTS",
				mustNotHave: "WHERENOT",
			},
			{
				name:        "ST01 parenthesized NULL before END",
				sql:         "SELECT CASE WHEN a THEN x ELSE (NULL)END FROM t;\n",
				unsafe:      true,
				mustContain: "THEN x END",
				mustNotHave: "xEND",
			},
		}

		for _, tc := range cases {
			res, fixErr := l.Fix(t.Context(), tc.sql, FixOptions{
				CheckOptions: CheckOptions{Filename: "i3_real.sql"},
				UnsafeFixes:  tc.unsafe,
			})
			require.NoError(t, fixErr, tc.name)
			assert.True(t, res.Changed, tc.name)
			assert.Contains(t, res.Source, tc.mustContain, tc.name)
			assert.NotContains(t, res.Source, tc.mustNotHave, tc.name)
			assert.Zero(t, countSyntaxDiags(res.Remaining), tc.name)
		}

		// Synthetic DISTINCT(a) -> DISTINCT a guard.
		lDistinct := newTestLinterWithCustomBindings(t, []rules.RuleBinding{
			{
				Code: "ST08",
				CheckLexical: func(ctx *rules.LexicalContext) {
					const pat = "(a)"
					if idx := strings.Index(ctx.Source, pat); idx >= 0 {
						ctx.Report(rules.Finding{
							Code:       "ST08",
							Span:       syntax.ByteSpan{Start: idx, End: idx + len(pat)},
							IsOrigSpan: true,
							Message:    "drop parens after DISTINCT",
							Fixes: []rules.FixSpec{{
								Description:   "Remove parens",
								Applicability: rules.ApplicabilitySafe,
								Edits:         []rules.EditSpec{{Start: idx, End: idx + len(pat), NewText: "a"}},
							}},
						})
					}
				},
			},
		})
		resD, errD := lDistinct.Fix(t.Context(), "SELECT DISTINCT(a) FROM t\n", FixOptions{
			CheckOptions: CheckOptions{
				Overrides: &bqconfig.LintOverrides{Select: []string{"ST08"}, SelectDefined: true},
			},
		})
		require.NoError(t, errD)
		assert.Equal(t, "SELECT DISTINCT a FROM t\n", resD.Source)
	})
}

func TestSafetyInvariantI4BisectAndQuarantine(t *testing.T) {
	t.Parallel()

	t.Run("broken rule is bisected and quarantined while valid siblings apply and Remaining retains diagnostic", func(t *testing.T) {
		t.Parallel()

		l := newTestLinterWithCustomBindings(t, []rules.RuleBinding{
			{
				Code: "CV04",
				CheckLexical: func(ctx *rules.LexicalContext) {
					if idx := strings.Index(ctx.Source, "COUNT(1)"); idx >= 0 {
						ctx.Report(rules.Finding{
							Code:       "CV04",
							Span:       syntax.ByteSpan{Start: idx, End: idx + len("COUNT(1)")},
							IsOrigSpan: true,
							Message:    "use COUNT(*)",
							Fixes: []rules.FixSpec{{
								Description:   "COUNT(*) fix",
								Applicability: rules.ApplicabilitySafe,
								Edits:         []rules.EditSpec{{Start: idx, End: idx + len("COUNT(1)"), NewText: "COUNT(*)"}},
							}},
						})
					}
				},
			},
			{
				Code: "AL09",
				CheckLexical: func(ctx *rules.LexicalContext) {
					if idx := strings.Index(ctx.Source, "FROM t"); idx >= 0 {
						ctx.Report(rules.Finding{
							Code:       "AL09",
							Span:       syntax.ByteSpan{Start: idx, End: idx + len("FROM t")},
							IsOrigSpan: true,
							Message:    "broken syntax fix",
							Fixes: []rules.FixSpec{{
								Description:   "corrupt SQL",
								Applicability: rules.ApplicabilitySafe,
								Edits:         []rules.EditSpec{{Start: idx, End: idx + len("FROM t"), NewText: "FROM ((("}},
							}},
						})
					}
				},
			},
			{
				Code: "ST01",
				CheckLexical: func(ctx *rules.LexicalContext) {
					if idx := strings.Index(ctx.Source, "ELSE NULL"); idx >= 0 {
						ctx.Report(rules.Finding{
							Code:       "ST01",
							Span:       syntax.ByteSpan{Start: idx, End: idx + len("ELSE NULL")},
							IsOrigSpan: true,
							Message:    "remove ELSE NULL",
							Fixes: []rules.FixSpec{{
								Description:   "drop ELSE NULL",
								Applicability: rules.ApplicabilitySafe,
								Edits:         []rules.EditSpec{{Start: idx - 1, End: idx + len("ELSE NULL"), NewText: ""}},
							}},
						})
					}
				},
			},
		})

		sql := "SELECT COUNT(1) AS n, CASE WHEN x THEN 1 ELSE NULL END AS c FROM t\n"
		res, err := l.Fix(t.Context(), sql, FixOptions{})
		require.NoError(t, err)
		assert.True(t, res.Changed)
		assert.True(t, res.Converged)
		assert.Equal(t, "SELECT COUNT(*) AS n, CASE WHEN x THEN 1 END AS c FROM t\n", res.Source)
		assert.Equal(t, 1, res.AppliedByRule["CV04"])
		assert.Equal(t, 1, res.AppliedByRule["ST01"])
		assert.Zero(t, res.AppliedByRule["AL09"])
		assert.Zero(t, countSyntaxDiags(res.Remaining))

		require.Len(t, res.Quarantined, 1)
		assert.Equal(t, "AL09", res.Quarantined[0].Code)
		assert.Equal(t, quarantineReasonI4, res.Quarantined[0].Reason)

		// Quarantined rule diagnostic must STILL be present in Remaining!
		require.Len(t, res.Remaining, 1)
		assert.Equal(t, "AL09", res.Remaining[0].Code)
		require.Len(t, res.Skipped, 1)
		assert.Equal(t, "AL09", res.Skipped[0].Code)
	})

	t.Run("pre-existing broken statement does not block clean sibling statement fix", func(t *testing.T) {
		t.Parallel()

		l, err := New()
		require.NoError(t, err)
		t.Cleanup(func() { _ = l.Close() })

		sql := "SELECT COUNT(1) FROM t;\nSELECT FROM broken;\n"
		res, err := l.Fix(t.Context(), sql, FixOptions{})
		require.NoError(t, err)
		assert.True(t, res.Changed)
		assert.Equal(t, "SELECT COUNT(*) FROM t;\nSELECT FROM broken;\n", res.Source)
		assert.Empty(t, res.Quarantined)
	})

	t.Run("FixPrepared with nil Statements catches I4 regression via baseline fast-reparse", func(t *testing.T) {
		t.Parallel()

		l := newTestLinterWithCustomBindings(t, []rules.RuleBinding{
			{
				Code: "AL09",
				CheckLexical: func(ctx *rules.LexicalContext) {
					if idx := strings.Index(ctx.Source, "1"); idx >= 0 {
						ctx.Report(rules.Finding{
							Code:       "AL09",
							Span:       syntax.ByteSpan{Start: idx, End: idx + 1},
							IsOrigSpan: true,
							Message:    "breaks syntax",
							Fixes: []rules.FixSpec{{
								Description:   "break syntax",
								Applicability: rules.ApplicabilitySafe,
								Edits:         []rules.EditSpec{{Start: idx, End: idx + 1, NewText: "FROM ((("}},
							}},
						})
					}
				},
			},
		})

		src := "SELECT 1"
		tokens, mask := syntax.ScanWithFlags(src)
		res, err := l.FixPrepared(t.Context(), PreparedInput{
			Filename:    "prep_i4.sql",
			Source:      src,
			LineIndex:   syntax.NewLineIndex(src),
			Tokens:      tokens,
			TriggerMask: mask,
		}, FixOptions{})
		require.NoError(t, err)
		assert.False(t, res.Changed)
		assert.Equal(t, src, res.Source)
		require.Len(t, res.Quarantined, 1)
		assert.Equal(t, "AL09", res.Quarantined[0].Code)
	})
}

func TestSafetyInvariantI1DowngradesEditsIntroducingComments(t *testing.T) {
	t.Parallel()

	// A pure insertion overlaps no original comment, yet it can move or
	// duplicate one; I1 must judge the replacement text too.
	l := newTestLinterWithCustomBindings(t, []rules.RuleBinding{{
		Code: "AL09",
		CheckLexical: func(ctx *rules.LexicalContext) {
			idx := strings.Index(ctx.Source, "SELECT 2")
			if idx < 0 {
				return
			}

			ctx.Report(rules.Finding{
				Code:       "AL09",
				Span:       syntax.ByteSpan{Start: idx, End: idx},
				IsOrigSpan: true,
				Message:    "inserts a comment",
				Fixes: []rules.FixSpec{{
					Description:   "insert comment line",
					Applicability: rules.ApplicabilitySafe,
					Cosmetic:      true,
					Edits:         []rules.EditSpec{{Start: idx, End: idx, NewText: "-- c\n"}},
				}},
			})
		},
	}})

	sql := "SELECT 1;\nSELECT 2;\n"
	diags, err := l.Check(t.Context(), sql, CheckOptions{})
	require.NoError(t, err)
	require.Len(t, diags, 1)
	require.Len(t, diags[0].Fixes, 1)
	assert.Equal(t, ApplicabilityUnsafe, diags[0].Fixes[0].Applicability)

	res, err := l.Fix(t.Context(), sql, FixOptions{})
	require.NoError(t, err)
	assert.False(t, res.Changed)

	assert.False(t, textIntroducesComment("'--' AS dash"))
	assert.True(t, textIntroducesComment("x /* y */"))
	assert.True(t, textIntroducesComment("{# y #}"))
}

func TestSafetyInvariantI4QuarantinesAnalysisRegressions(t *testing.T) {
	t.Parallel()

	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "proj"
	opts.DefaultDataset = "ds"
	opts.SchemaDirs = []string{filepath.Join("testdata", "schemas")}
	opts.BigQueryAPIEnabled = false
	opts.CacheDir = ""
	store, err := catalog.NewStore(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	// The rewrite still parses but no longer analyzes: month 13 is not a
	// valid TIMESTAMP literal. A parse-only I4 accepted it.
	newLinter := func(t *testing.T) *Linter {
		t.Helper()

		l := newTestLinterWithCustomBindings(t, []rules.RuleBinding{{
			Code: "CV04",
			CheckLexical: func(ctx *rules.LexicalContext) {
				const lit = "'2026-03-01 10:00:00'"
				idx := strings.Index(ctx.Source, lit)
				if idx < 0 {
					return
				}

				ctx.Report(rules.Finding{
					Code:       "CV04",
					Span:       syntax.ByteSpan{Start: idx, End: idx + len(lit)},
					IsOrigSpan: true,
					Message:    "rewrites a literal",
					Fixes: []rules.FixSpec{{
						Description:   "invalid literal rewrite",
						Applicability: rules.ApplicabilitySafe,
						Edits:         []rules.EditSpec{{Start: idx, End: idx + len(lit), NewText: "'2026-13-01 10:00:00'"}},
					}},
				})
			},
		}})
		l.store = store

		return l
	}

	sql := "SELECT TIMESTAMP '2026-03-01 10:00:00' AS ts FROM users\n"

	t.Run("resolved run quarantines the fix", func(t *testing.T) {
		t.Parallel()

		l := newLinter(t)
		l.resolveMode, l.resolveSet = bqconfig.ResolveModeTrue, true
		res, err := l.Fix(t.Context(), sql, FixOptions{})
		require.NoError(t, err)
		assert.False(t, res.Changed, "got %q", res.Source)
		require.Len(t, res.Quarantined, 1)
		assert.Equal(t, "CV04", res.Quarantined[0].Code)
		assert.Equal(t, quarantineReasonI4Analysis, res.Quarantined[0].Reason)
	})

	t.Run("unresolved run cannot see analysis and applies it", func(t *testing.T) {
		t.Parallel()

		l := newLinter(t)
		res, err := l.Fix(t.Context(), sql, FixOptions{})
		require.NoError(t, err)
		assert.True(t, res.Changed)
		assert.Empty(t, res.Quarantined)
	})
}

func TestFixersNeverWriteJinjaPlaceholders(t *testing.T) {
	t.Parallel()

	// The edit span avoids {{ x }}, so I2 alone accepts it, but its text was
	// copied from projected SQL and carries the expression's placeholder.
	l := newTestLinterWithCustomBindings(t, []rules.RuleBinding{{
		Code: "CV04",
		CheckLexical: func(ctx *rules.LexicalContext) {
			idx := strings.Index(ctx.Source, "COUNT(1)")
			if idx < 0 {
				return
			}

			ctx.Report(rules.Finding{
				Code:       "CV04",
				Span:       syntax.ByteSpan{Start: idx, End: idx + len("COUNT(1)")},
				IsOrigSpan: true,
				Message:    "copies a placeholder",
				Fixes: []rules.FixSpec{{
					Description:   "leaky rewrite",
					Applicability: rules.ApplicabilitySafe,
					Edits:         []rules.EditSpec{{Start: idx, End: idx + len("COUNT(1)"), NewText: "COUNT(__bqpls_expr_0__)"}},
				}},
			})
		},
	}})

	sql := "SELECT COUNT(1) AS n, {{ x }} AS y FROM t\n"
	opts := CheckOptions{Filename: "leak.sql.j2"}
	diags, err := l.Check(t.Context(), sql, opts)
	require.NoError(t, err)
	require.Len(t, diags, 1)
	require.Len(t, diags[0].Fixes, 1)
	assert.Equal(t, ApplicabilityDisplayOnly, diags[0].Fixes[0].Applicability)

	res, err := l.Fix(t.Context(), sql, FixOptions{CheckOptions: opts, UnsafeFixes: true})
	require.NoError(t, err)
	assert.False(t, res.Changed)
	require.Len(t, res.Skipped, 1)
	assert.Equal(t, skipReasonJinjaI2, res.Skipped[0].Reason)

	_, ok := NewQuickFixGuard(sql).Reconcile("CV04", diags[0].Fixes[0])
	assert.False(t, ok, "quick fixes must never offer placeholder text")
}

func TestQuickFixGuardReconcile(t *testing.T) {
	t.Parallel()

	src := "SELECT CASE WHEN a THEN 2 END, b /* c */ FROM t\n"
	g := NewQuickFixGuard(src)
	end := strings.Index(src, "END")

	// I3: replacing " " before END with "" would glue "2END".
	fx, ok := g.Reconcile("ST04", Fix{
		Applicability: ApplicabilitySafe,
		Edits:         []Edit{{Start: end - 1, End: end, NewText: ""}},
	})
	require.True(t, ok)
	assert.Equal(t, src, applyEdits(src, fx.Edits))
	assert.Equal(t, ApplicabilitySafe, fx.Applicability)

	// I1: touching the comment downgrades to Unsafe.
	c := strings.Index(src, "/*")
	fx, ok = g.Reconcile("AL09", Fix{
		Applicability: ApplicabilitySafe,
		Edits:         []Edit{{Start: c, End: c + len("/* c */"), NewText: ""}},
	})
	require.True(t, ok)
	assert.Equal(t, ApplicabilityUnsafe, fx.Applicability)

	// Overlapping or out-of-bounds edits are never offered.
	_, ok = g.Reconcile("AL09", Fix{Edits: []Edit{{Start: 0, End: 4}, {Start: 2, End: 6}}})
	assert.False(t, ok)
	_, ok = g.Reconcile("AL09", Fix{Edits: []Edit{{Start: 0, End: len(src) + 1}}})
	assert.False(t, ok)

	// I2: an edit crossing a Jinja expression is never offered.
	j := "SELECT {{ x }} FROM t\n"
	_, ok = NewQuickFixGuard(j).Reconcile("AL09", Fix{
		Applicability: ApplicabilityDisplayOnly,
		Edits:         []Edit{{Start: 7, End: 10, NewText: "y"}},
	})
	assert.False(t, ok)
}

func TestSafetyInvariantI5CosmeticMerkleVerification(t *testing.T) {
	t.Parallel()

	t.Run("cosmetic fix mutating AST ExprHashes is quarantined even when mixed with structural fix", func(t *testing.T) {
		t.Parallel()

		l := newTestLinterWithCustomBindings(t, []rules.RuleBinding{
			{
				Code: "CV04",
				CheckLexical: func(ctx *rules.LexicalContext) {
					if idx := strings.Index(ctx.Source, "COUNT(1)"); idx >= 0 {
						ctx.Report(rules.Finding{
							Code:       "CV04",
							Span:       syntax.ByteSpan{Start: idx, End: idx + len("COUNT(1)")},
							IsOrigSpan: true,
							Message:    "use COUNT(*)",
							Fixes: []rules.FixSpec{{
								Description:   "COUNT(*) structural fix",
								Applicability: rules.ApplicabilitySafe,
								Cosmetic:      false,
								Edits:         []rules.EditSpec{{Start: idx, End: idx + len("COUNT(1)"), NewText: "COUNT(*)"}},
							}},
						})
					}
				},
			},
			{
				Code: "AL09",
				CheckLexical: func(ctx *rules.LexicalContext) {
					if idx := strings.Index(ctx.Source, "99"); idx >= 0 {
						ctx.Report(rules.Finding{
							Code:       "AL09",
							Span:       syntax.ByteSpan{Start: idx, End: idx + 2},
							IsOrigSpan: true,
							Message:    "lying cosmetic fix",
							Fixes: []rules.FixSpec{{
								Description:   "mutates literal under Cosmetic=true",
								Applicability: rules.ApplicabilitySafe,
								Cosmetic:      true,
								Edits:         []rules.EditSpec{{Start: idx, End: idx + 2, NewText: "42"}},
							}},
						})
					}
				},
			},
		})

		sql := "SELECT COUNT(1) AS n, 99 AS c FROM t\n"
		res, err := l.Fix(t.Context(), sql, FixOptions{})
		require.NoError(t, err)
		assert.True(t, res.Changed)
		assert.Equal(t, "SELECT COUNT(*) AS n, 99 AS c FROM t\n", res.Source)
		require.Len(t, res.Quarantined, 1)
		assert.Equal(t, "AL09", res.Quarantined[0].Code)
		assert.Equal(t, quarantineReasonI5, res.Quarantined[0].Reason)
		require.Len(t, res.Remaining, 1)
		assert.Equal(t, "AL09", res.Remaining[0].Code)
	})

	t.Run("cosmetic fix dropping a flag keyword absent from ExprHashes is quarantined", func(t *testing.T) {
		t.Parallel()

		// CREATE FUNCTION ... REMOTE without WITH CONNECTION: the REMOTE flag is
		// not part of the FlatAST hashes, so before ownedKeywordsPreserved a
		// formatter that dropped it passed I5 as a "cosmetic" edit.
		l := newTestLinterWithCustomBindings(t, []rules.RuleBinding{{
			Code: "AL09",
			CheckLexical: func(ctx *rules.LexicalContext) {
				if idx := strings.Index(ctx.Source, " REMOTE"); idx >= 0 {
					ctx.Report(rules.Finding{
						Code:       "AL09",
						Span:       syntax.ByteSpan{Start: idx, End: idx + len(" REMOTE")},
						IsOrigSpan: true,
						Message:    "lying cosmetic fix",
						Fixes: []rules.FixSpec{{
							Description:   "drops REMOTE under Cosmetic=true",
							Applicability: rules.ApplicabilitySafe,
							Cosmetic:      true,
							Edits:         []rules.EditSpec{{Start: idx, End: idx + len(" REMOTE")}},
						}},
					})
				}
			},
		}})

		sql := "CREATE FUNCTION ds.f(x FLOAT64) RETURNS FLOAT64 REMOTE;\n"
		res, err := l.Fix(t.Context(), sql, FixOptions{})
		require.NoError(t, err)
		assert.False(t, res.Changed)
		assert.Equal(t, sql, res.Source)
		require.Len(t, res.Quarantined, 1)
		assert.Equal(t, "AL09", res.Quarantined[0].Code)
		assert.Equal(t, quarantineReasonI5, res.Quarantined[0].Reason)
	})

	t.Run("valid cosmetic fixes BQL001 JJ01 ST12 preserve ExprHashes", func(t *testing.T) {
		t.Parallel()

		l, err := New()
		require.NoError(t, err)
		t.Cleanup(func() { _ = l.Close() })

		sql := "SELECT {{col}} FROM t;; -- noqa: BQP004\n"
		res, err := l.Fix(t.Context(), sql, FixOptions{CheckOptions: CheckOptions{Filename: "cosmetic.sql.j2"}})
		require.NoError(t, err)
		assert.True(t, res.Changed)
		assert.Empty(t, res.Quarantined)
		assert.Equal(t, "SELECT {{ col }} FROM t;\n", res.Source)
	})
}

func TestSafetyInvariantI6AllSuppressionsAndZeroTriggerMask(t *testing.T) {
	t.Parallel()

	l, err := New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })

	cases := []struct {
		name     string
		filename string
		sql      string
	}{
		{
			name:     "inline noqa",
			filename: "i6.sql",
			sql:      "SELECT COUNT(1) FROM t -- noqa: CV04\n",
		},
		{
			name:     "jinja comment noqa",
			filename: "i6.sql.j2",
			sql:      "SELECT COUNT(1) FROM t {# noqa: CV04 #}\n",
		},
		{
			name:     "ignore-next-line",
			filename: "i6.sql",
			sql:      "-- bqlint: ignore-next-line CV04\nSELECT COUNT(1) FROM t;\n",
		},
		{
			name:     "disable/enable block",
			filename: "i6.sql",
			sql:      "-- bqlint: disable=CV04\nSELECT COUNT(1) FROM t;\n-- bqlint: enable=CV04\n",
		},
		{
			name:     "file ignore",
			filename: "i6.sql",
			sql:      "-- bqlint: ignore=CV04\nSELECT COUNT(1) FROM t;\n",
		},
		{
			name:     "file skip",
			filename: "i6.sql",
			sql:      "-- bqlint: skip\nSELECT COUNT(1) FROM t;\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			res, fixErr := l.Fix(t.Context(), tc.sql, FixOptions{CheckOptions: CheckOptions{Filename: tc.filename}})
			require.NoError(t, fixErr)
			assert.False(t, res.Changed)
			assert.Equal(t, tc.sql, res.Source)
		})
	}

	t.Run("FixPrepared with Tokens!=nil and TriggerMask==0 still honors noqa", func(t *testing.T) {
		t.Parallel()

		sql := "SELECT COUNT(1) FROM t -- noqa: CV04\n"
		eff, effErr := l.resolveEffectiveConfig(CheckOptions{Filename: "zero_mask.sql"})
		require.NoError(t, effErr)
		prep, prepErr := l.prepareInput(t.Context(), sql, CheckOptions{Filename: "zero_mask.sql"}, eff)
		require.NoError(t, prepErr)
		prep.TriggerMask = 0

		res, fixErr := l.FixPrepared(t.Context(), prep, FixOptions{})
		require.NoError(t, fixErr)
		assert.False(t, res.Changed)
		assert.Equal(t, sql, res.Source)
	})

	t.Run("FixPrepared with nil Statements preserves AST noqa directives on pass 0", func(t *testing.T) {
		t.Parallel()

		sql := "SELECT COUNT(1) FROM t -- noqa: CV04\n"
		res, fixErr := l.FixPrepared(t.Context(), PreparedInput{
			Filename: "empty_prep.sql",
			Source:   sql,
		}, FixOptions{})
		require.NoError(t, fixErr)
		assert.False(t, res.Changed)
		assert.Equal(t, sql, res.Source)
		assert.Empty(t, res.Remaining)
	})

	t.Run("FixPrepared with Tokens!=nil and TriggerMask==0 reconstructs full mask for JJ01 and ST12", func(t *testing.T) {
		t.Parallel()

		jinjaSQL := "SELECT {{col}} FROM ds.users;\n"
		jinjaTokens := syntax.Scan(jinjaSQL)
		resJinja, jinjaErr := l.FixPrepared(t.Context(), PreparedInput{
			Filename:    "zero_mask_jinja.sql.j2",
			Source:      jinjaSQL,
			Tokens:      jinjaTokens,
			TriggerMask: 0,
		}, FixOptions{})
		require.NoError(t, jinjaErr)
		assert.True(t, resJinja.Changed)
		assert.Equal(t, "SELECT {{ col }} FROM ds.users;\n", resJinja.Source)
		assert.Equal(t, 1, resJinja.AppliedByRule["JJ01"])

		semiSQL := "SELECT 1 FROM ds.users;;\n"
		semiTokens := syntax.Scan(semiSQL)
		resSemi, semiErr := l.FixPrepared(t.Context(), PreparedInput{
			Filename:    "zero_mask_semi.sql",
			Source:      semiSQL,
			Tokens:      semiTokens,
			TriggerMask: 0,
		}, FixOptions{})
		require.NoError(t, semiErr)
		assert.True(t, resSemi.Changed)
		assert.Equal(t, "SELECT 1 FROM ds.users;\n", resSemi.Source)
		assert.Equal(t, 1, resSemi.AppliedByRule["ST12"])
	})
}

func TestBQP014PipeFixRemovesPipeOperator(t *testing.T) {
	t.Parallel()

	l, err := New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })

	cases := []struct {
		name string
		sql  string
		want string
	}{
		{
			name: "inline pipe order by before insert",
			sql:  "FROM users |> ORDER BY user_id |> INSERT INTO ds.t;\n",
			want: "FROM users |> INSERT INTO ds.t;\n",
		},
		{
			name: "multiline pipe CTE order by",
			sql:  "WITH s AS (\n  FROM users\n  |> SELECT user_id\n  |> ORDER BY user_id\n)\nSELECT user_id FROM s;\n",
			want: "WITH s AS (\n  FROM users\n  |> SELECT user_id\n)\nSELECT user_id FROM s;\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			res, fixErr := l.Fix(t.Context(), tc.sql, FixOptions{
				CheckOptions: CheckOptions{Filename: "bqp014_pipe.sql"},
				UnsafeFixes:  true,
			})
			require.NoError(t, fixErr)
			assert.True(t, res.Changed)
			assert.Equal(t, tc.want, res.Source)
			assert.NotContains(t, res.Source, "|> |>")
			assert.Zero(t, countSyntaxDiags(res.Remaining))
			assert.Zero(t, countCodeDiags(res.Remaining, "BQP014"))
		})
	}
}

func TestFormatAfterFixModesAndNoDeadlock(t *testing.T) {
	t.Parallel()

	l, err := New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })

	require.NoError(t, wasm.Init())
	po, err := wasm.NewParserOptions()
	require.NoError(t, err)

	formatClean := func(t *testing.T, sql string) string {
		t.Helper()
		out, fmtErr := wasm.WithLockErr(func() (string, error) {
			return formatter.NewBigQueryFormatter(formatter.WithParserOptions(po)).Format(sql)
		})
		wasm.MaybeNudgeGC()
		require.NoError(t, fmtErr)

		return out
	}

	cleanWithFix := formatClean(t, "SELECT a_very_long_col AS a_very_long_col, b AS c2, c AS c3, d AS c4, e AS c5 FROM users")
	assert.Contains(t, cleanWithFix, "a_very_long_col AS a_very_long_col")

	t.Run("false skips formatting even on bqfmt-clean input", func(t *testing.T) {
		t.Parallel()

		res, fixErr := l.Fix(t.Context(), "select COUNT(1) from users", FixOptions{
			FormatAfterFix: bqconfig.FormatAfterFixFalse,
		})
		require.NoError(t, fixErr)
		assert.True(t, res.Changed)
		assert.False(t, res.Formatted)
		assert.Equal(t, "select COUNT(*) from users", res.Source)
	})

	t.Run("auto reformats when original input was bqfmt-clean", func(t *testing.T) {
		t.Parallel()

		res, fixErr := l.Fix(t.Context(), cleanWithFix, FixOptions{
			FormatAfterFix: bqconfig.FormatAfterFixAuto,
		})
		require.NoError(t, fixErr)
		assert.True(t, res.Changed)
		assert.True(t, res.Formatted)
		assert.Equal(t, formatClean(t, res.Source), res.Source)
		assert.Zero(t, countCodeDiags(res.Remaining, "AL09"))
	})

	t.Run("auto does not reformat unformatted or single-statement semicolon SQL", func(t *testing.T) {
		t.Parallel()

		sql := "select COUNT(1) from users;\n"
		res, fixErr := l.Fix(t.Context(), sql, FixOptions{
			FormatAfterFix: bqconfig.FormatAfterFixAuto,
		})
		require.NoError(t, fixErr)
		assert.True(t, res.Changed)
		assert.False(t, res.Formatted)
		assert.Equal(t, "select COUNT(*) from users;\n", res.Source)
	})

	t.Run("true reformats unconditionally and preserves semicolons on multi-statement SQL", func(t *testing.T) {
		t.Parallel()

		sql := "select COUNT(1) from t1; select a as a from t2;"
		res, fixErr := l.Fix(t.Context(), sql, FixOptions{
			FormatAfterFix: bqconfig.FormatAfterFixTrue,
		})
		require.NoError(t, fixErr)
		assert.True(t, res.Changed)
		assert.True(t, res.Formatted)
		assert.Equal(t, formatClean(t, res.Source), res.Source)
		assert.Contains(t, res.Source, ";")
		assert.Zero(t, countCodeDiags(res.Remaining, "CV04"))
		assert.Zero(t, countCodeDiags(res.Remaining, "AL09"))
	})

	t.Run("true falls back to isolated clean modified statements when sibling has syntax error", func(t *testing.T) {
		t.Parallel()

		sql := "select COUNT(1) from t1;\nSELECT FROM broken;\n"
		res, fixErr := l.Fix(t.Context(), sql, FixOptions{
			FormatAfterFix: bqconfig.FormatAfterFixTrue,
		})
		require.NoError(t, fixErr)
		assert.True(t, res.Changed)
		assert.True(t, res.Formatted)
		assert.Contains(t, res.Source, "SELECT COUNT(*)\n  FROM t1;")
		assert.Contains(t, res.Source, "SELECT FROM broken;")
	})

	t.Run("auto on multi-statement formats only modified clean statement when sibling is broken", func(t *testing.T) {
		t.Parallel()

		stmt1Clean := strings.TrimRight(
			formatClean(t, "SELECT a_very_long_col AS a_very_long_col, b AS c2, c AS c3, d AS c4, e AS c5 FROM t1"),
			"\n",
		) + ";"
		stmt2Dirty := "SELECT FROM broken;"
		sql := stmt1Clean + "\n" + stmt2Dirty + "\n"
		res, fixErr := l.Fix(t.Context(), sql, FixOptions{
			FormatAfterFix: bqconfig.FormatAfterFixAuto,
		})
		require.NoError(t, fixErr)
		assert.True(t, res.Changed)
		assert.True(t, res.Formatted)
		assert.Contains(t, res.Source, "b AS c2")
		assert.NotContains(t, res.Source, "b               AS c2")
		assert.Contains(t, res.Source, stmt2Dirty)
	})

	t.Run("no-op Fix never invokes format_after_fix even when true", func(t *testing.T) {
		t.Parallel()

		sql := "select 1 from t"
		res, fixErr := l.Fix(t.Context(), sql, FixOptions{
			FormatAfterFix: bqconfig.FormatAfterFixTrue,
		})
		require.NoError(t, fixErr)
		assert.False(t, res.Changed)
		assert.False(t, res.Formatted)
		assert.Equal(t, sql, res.Source)
	})

	t.Run("true refreshes curInput after formatting so Skipped preserves I2 Jinja reason", func(t *testing.T) {
		t.Parallel()

		sql := "SELECT COUNT(1), col1, col2, col3, col4, col5, col6, col7, col8 FROM ds.users;\nSELECT 1 FROM ds.users WHERE NULL = {{ col }};\n"
		res, fixErr := l.Fix(t.Context(), sql, FixOptions{
			CheckOptions:   CheckOptions{Filename: "fmt_skipped_i2.sql.j2"},
			UnsafeFixes:    true,
			FormatAfterFix: bqconfig.FormatAfterFixTrue,
		})
		require.NoError(t, fixErr)
		assert.True(t, res.Changed)
		assert.True(t, res.Formatted)

		foundI2Skip := false
		for _, sk := range res.Skipped {
			if sk.Code == "CV05" && sk.Reason == skipReasonJinjaI2 {
				foundI2Skip = true
			}
		}

		assert.True(t, foundI2Skip, "expected CV05 SkippedFix with reason %q, got %+v", skipReasonJinjaI2, res.Skipped)
	})
}

func countSyntaxDiags(diags []Diagnostic) int {
	return countCodeDiags(diags, "syntax")
}

func countCodeDiags(diags []Diagnostic, code string) int {
	n := 0
	for _, d := range diags {
		if strings.EqualFold(d.Code, code) {
			n++
		}
	}

	return n
}
