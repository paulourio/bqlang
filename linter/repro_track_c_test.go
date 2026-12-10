package linter_test

import (
	"cmp"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/linter"
)

func newReproStore(t *testing.T) *catalog.Store {
	t.Helper()

	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "proj"
	opts.DefaultDataset = "ds"
	opts.BigQueryAPIEnabled = false
	opts.CacheDir = ""

	store, err := catalog.NewStore(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	put := func(name string, cols []catalog.ColumnMeta) {
		m := &catalog.TableMeta{
			Ref:    catalog.TableRef{Project: "proj", Dataset: "ds", Table: name},
			Type:   catalog.TableTypeTable,
			Schema: cols,
		}
		m.Normalize(m.Ref)
		store.PutTable(m)
	}

	put("t", []catalog.ColumnMeta{
		{Name: "a", Type: "STRING", Mode: catalog.ModeNullable},
		{Name: "b", Type: "STRING", Mode: catalog.ModeNullable},
		{Name: "col", Type: "STRING", Mode: catalog.ModeNullable},
	})
	put("t1", []catalog.ColumnMeta{
		{Name: "id", Type: "INT64", Mode: catalog.ModeNullable},
		{Name: "a", Type: "STRING", Mode: catalog.ModeNullable},
	})
	put("t2", []catalog.ColumnMeta{
		{Name: "id", Type: "INT64", Mode: catalog.ModeNullable},
		{Name: "b", Type: "STRING", Mode: catalog.ModeNullable},
	})
	put("session", []catalog.ColumnMeta{
		{Name: "event_id", Type: "INT64", Mode: catalog.ModeRequired},
		{
			Name: "session",
			Type: "STRUCT",
			Mode: catalog.ModeNullable,
			Fields: []catalog.ColumnMeta{
				{Name: "kind", Type: "STRING", Mode: catalog.ModeNullable},
			},
		},
	})

	return store
}

func newReproLinter(t *testing.T, store *catalog.Store, resolve bqconfig.ResolveMode, selectCodes []string, ruleOpts map[string]bqconfig.RuleOptions) *linter.Linter {
	t.Helper()

	lintOpts := &bqconfig.LintOptions{
		Enabled:        true,
		Select:         selectCodes,
		Rules:          ruleOpts,
		FormatAfterFix: bqconfig.FormatAfterFixFalse,
	}

	cfg := &bqconfig.LoadedConfig{
		LSP: &bqconfig.LSPOptions{
			DefaultProject:     "proj",
			DefaultDataset:     "ds",
			BigQueryAPIEnabled: false,
		},
		Lint: lintOpts,
		LintDefined: bqconfig.LintDefinedFields{
			Enabled:        true,
			Select:         len(selectCodes) > 0,
			Rules:          ruleOpts != nil,
			FormatAfterFix: true,
		},
	}

	var opts []linter.Option
	opts = append(opts, linter.WithDefaultConfig(cfg), linter.WithResolve(resolve))
	if store != nil {
		opts = append(opts, linter.WithStore(store))
	}

	l, err := linter.New(opts...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })

	return l
}

func checkCompilerErrors(t *testing.T, store *catalog.Store, sql string) []linter.Diagnostic {
	t.Helper()
	l := newReproLinter(t, store, bqconfig.ResolveModeTrue, []string{"CV04"}, nil)
	diags, err := l.Check(t.Context(), sql, linter.CheckOptions{Filename: "repro.sql"})
	require.NoError(t, err)
	var errs []linter.Diagnostic
	for _, d := range diags {
		if strings.EqualFold(d.Code, "syntax") || strings.EqualFold(d.Code, "semantic") {
			errs = append(errs, d)
		}
	}
	return errs
}

func applyFixEdits(sql string, edits []linter.Edit) string {
	sorted := slices.Clone(edits)
	slices.SortFunc(sorted, func(a, b linter.Edit) int {
		if c := cmp.Compare(a.Start, b.Start); c != 0 {
			return c
		}
		return cmp.Compare(a.End, b.End)
	})
	var b strings.Builder
	cur := 0
	for _, e := range sorted {
		b.WriteString(sql[cur:e.Start])
		b.WriteString(e.NewText)
		cur = e.End
	}
	b.WriteString(sql[cur:])
	return b.String()
}

// C1: ST02 Safe autofix drops required parentheses around a dot-chained call receiver,
// rewriting valid `CASE WHEN col IS NOT NULL THEN col END.TRIM()` into invalid `col.TRIM()`.
func TestRepro_C1_ST02_SafeFixChainedReceiver(t *testing.T) {
	store := newReproStore(t)

	sql := "SELECT CASE WHEN col IS NOT NULL THEN col END.TRIM() AS res FROM proj.ds.t"
	require.Empty(t, checkCompilerErrors(t, store, sql), "original SQL must compile cleanly in BigQuery")

	l := newReproLinter(t, nil, bqconfig.ResolveModeFalse, []string{"ST02"}, nil)
	res, err := l.Fix(t.Context(), sql, linter.FixOptions{
		CheckOptions: linter.CheckOptions{Filename: "repro.sql"},
	})
	require.NoError(t, err)

	afterErrs := checkCompilerErrors(t, store, res.Source)
	if len(afterErrs) > 0 {
		t.Fatalf("ST02 Safe autofix broke dot-chained receiver: %q -> %q; BigQuery compiler error: %s",
			sql, res.Source, afterErrs[0].Message)
	}
}

// C2: ST02 Safe autofix turns an anonymous CASE expression in a CTE/subquery into a duplicate
// named output column (`a`), breaking outer references to `a` with "Column name a is ambiguous".
func TestRepro_C2_ST02_SafeFixAmbiguousDuplicateCTEColumn(t *testing.T) {
	store := newReproStore(t)

	sql := "WITH cte AS (SELECT a, CASE WHEN a IS NOT NULL THEN a END FROM proj.ds.t) SELECT a FROM cte"
	require.Empty(t, checkCompilerErrors(t, store, sql), "original query must compile cleanly in BigQuery")

	l := newReproLinter(t, nil, bqconfig.ResolveModeFalse, []string{"ST02"}, nil)
	res, err := l.Fix(t.Context(), sql, linter.FixOptions{
		CheckOptions: linter.CheckOptions{Filename: "repro.sql"},
	})
	require.NoError(t, err)

	afterErrs := checkCompilerErrors(t, store, res.Source)
	if len(afterErrs) > 0 {
		t.Fatalf("ST02 Safe autofix introduced ambiguous duplicate CTE column: %q -> %q; BigQuery compiler error: %s",
			sql, res.Source, afterErrs[0].Message)
	}
}

// C3: NoqaEdit (used by LSP quick-fix and `bqlint --add-noqa`) appends ` {# noqa: CODE #}`
// directly after Jinja2 right-whitespace-trimming tags (`-}}` / `-%}`), breaking Jinja2 newline stripping.
func TestRepro_C3_NoqaEdit_CorruptsJinjaWhitespaceTrimClose(t *testing.T) {
	sql := "SELECT COUNT(1), col_{{ suffix -}}\n_id FROM proj.ds.t"

	l := newReproLinter(t, nil, bqconfig.ResolveModeFalse, []string{"CV04"}, nil)
	diags, err := l.Check(t.Context(), sql, linter.CheckOptions{Filename: "repro.sql"})
	require.NoError(t, err)
	require.Len(t, diags, 1)
	require.NotNil(t, diags[0].NoqaEdit)

	rewritten := applyFixEdits(sql, []linter.Edit{*diags[0].NoqaEdit})
	if strings.Contains(rewritten, "-}} {# noqa:") {
		t.Fatalf("NoqaEdit inserted inline Jinja comment immediately after `-}}`, breaking Jinja2 trailing-newline trim: %q -> %q",
			sql, rewritten)
	}
}

// C4: Statement-level `-- bqlang:` directives are ignored by `Fix()`, `BQL001` (`unused-noqa`),
// lexical rules, and script rules, causing `Fix()` to rewrite protected statements and delete active `-- noqa:` comments.
func TestRepro_C4_StatementDirectives_IgnoredByFixLexicalScriptAndBQL001(t *testing.T) {
	t.Run("Fix_ignores_statement_lint_unfixable_and_rewrites_SQL", func(t *testing.T) {
		sql := strings.Join([]string{
			"SELECT 1;",
			`-- bqlang: lint.unfixable = ["CV04"]`,
			"SELECT COUNT(1) FROM proj.ds.t;",
		}, "\n")

		l := newReproLinter(t, nil, bqconfig.ResolveModeFalse, []string{"CV04", "BQL004"}, nil)
		res, err := l.Fix(t.Context(), sql, linter.FixOptions{
			CheckOptions: linter.CheckOptions{Filename: "repro.sql"},
		})
		require.NoError(t, err)
		if strings.Contains(res.Source, "COUNT(*)") {
			t.Fatalf("Fix() ignored statement-level `lint.unfixable = [\"CV04\"]` and rewrote statement: %q", res.Source)
		}
	})

	t.Run("BQL001_falsely_flags_and_deletes_noqa_when_statement_directive_ignores_rule", func(t *testing.T) {
		sql := strings.Join([]string{
			"SELECT 1;",
			`-- bqlang: lint.ignore = ["CV04"]`,
			"SELECT COUNT(1) FROM proj.ds.t; -- noqa: CV04",
		}, "\n")

		l := newReproLinter(t, nil, bqconfig.ResolveModeFalse, []string{"CV04", "BQL001", "BQL004"}, nil)
		diags, err := l.Check(t.Context(), sql, linter.CheckOptions{Filename: "repro.sql"})
		require.NoError(t, err)

		res, err := l.Fix(t.Context(), sql, linter.FixOptions{
			CheckOptions: linter.CheckOptions{Filename: "repro.sql"},
		})
		require.NoError(t, err)
		if len(diags) > 0 || !strings.Contains(res.Source, "-- noqa: CV04") {
			t.Fatalf("Statement-level `lint.ignore = [\"CV04\"]` triggered false BQL001 (%+v) and Fix() deleted `-- noqa: CV04`: %q",
				diags, res.Source)
		}
	})

	t.Run("Lexical_and_script_rules_ignore_statement_lint_ignore", func(t *testing.T) {
		sql := strings.Join([]string{
			"SELECT a != b FROM proj.ds.t;",
			`-- bqlang: lint.ignore = ["CV01"]`,
			"CREATE TEMP TABLE tmp AS SELECT a <> b FROM proj.ds.t;",
			`-- bqlang: lint.ignore = ["BQC005"]`,
			"CREATE TEMP TABLE tmp AS SELECT 1;",
		}, "\n")

		l := newReproLinter(t, nil, bqconfig.ResolveModeFalse, []string{"CV01", "BQC005", "BQL004"}, nil)
		diags, err := l.Check(t.Context(), sql, linter.CheckOptions{Filename: "repro.sql"})
		require.NoError(t, err)
		if len(diags) > 0 {
			t.Fatalf("Lexical/script rules ignored valid statement-level `lint.ignore` directives and emitted: %+v", diags)
		}
	})
}

// C5: Statement-level `-- bqlang:` directives in Jinja templates apply to the WRONG statement
// (even silencing an earlier statement BEFORE the directive!) and emit false-positive BQL004 after `{% endif %}`.
func TestRepro_C5_JinjaStatementDirectives_WrongStatementAndFalseBQL004(t *testing.T) {
	t.Run("directive_after_endif_triggers_false_BQL004", func(t *testing.T) {
		sql := strings.Join([]string{
			"{% if cond %}",
			"SELECT 1;",
			"{% endif %}",
			`-- bqlang: lint.ignore = ["CV04"]`,
			"SELECT COUNT(1) FROM proj.ds.t;",
		}, "\n")

		l := newReproLinter(t, nil, bqconfig.ResolveModeFalse, []string{"CV04", "BQL004"}, nil)
		diags, err := l.Check(t.Context(), sql, linter.CheckOptions{Filename: "repro.sql"})
		require.NoError(t, err)
		if len(diags) > 0 {
			t.Fatalf("Directive after {%% endif %%} failed with false diagnostics: %+v", diags)
		}
	})

	t.Run("jinja_block_shifts_statement_directive_onto_earlier_statement_above_directive", func(t *testing.T) {
		sql := strings.Join([]string{
			"{% if cond %}",
			"SELECT 1;",
			"{% endif %}",
			"SELECT COUNT(1) FROM proj.ds.t;", // line 3 (0-based): BEFORE directive, MUST report CV04!
			`-- bqlang: lint.ignore = ["CV04"]`,
			"SELECT COUNT(1) FROM proj.ds.t;", // line 5 (0-based): AFTER directive, MUST be ignored!
		}, "\n")

		l := newReproLinter(t, nil, bqconfig.ResolveModeFalse, []string{"CV04", "BQL004"}, nil)
		diags, err := l.Check(t.Context(), sql, linter.CheckOptions{Filename: "repro.sql"})
		require.NoError(t, err)
		require.Len(t, diags, 1)
		if diags[0].Range.Start.Line != 3 {
			t.Fatalf("Statement directive on line 4 silenced line 3 (ABOVE the directive!) and left line 5 unsuppressed! Got diagnostic on 0-based line %d: %+v",
				diags[0].Range.Start.Line, diags[0])
		}
	})
}

// C6: `-- bqlang: lint.rules.<RULE>.<opt>` directives using uppercase rule codes or rule slugs are
// silently shadowed by lowercase keys from `.bqlang/config.toml` because `applyLintRuleOptionDirective`
// fails to normalize `ruleKey` via `normalizeRuleConfigKey`.
func TestRepro_C6_DirectiveRuleOptions_UppercaseOrSlugShadowedByConfig(t *testing.T) {
	// Base config (as normalized from `.bqlang/config.toml` `[lint.rules.cv04]`) uses lowercase key `"cv04"`.
	l := newReproLinter(t, nil, bqconfig.ResolveModeFalse, []string{"CV04", "BQL004"}, map[string]bqconfig.RuleOptions{
		"cv04": {"prefer_count_1": false},
	})

	// File overrides CV04 using canonical uppercase `CV04` (or slug `count-rows-style`):
	sql := strings.Join([]string{
		"-- bqlang: lint.rules.CV04.prefer_count_1 = true",
		"SELECT COUNT(1) FROM proj.ds.t;",
	}, "\n")

	diags, err := l.Check(t.Context(), sql, linter.CheckOptions{Filename: "repro.sql"})
	require.NoError(t, err)
	if len(diags) > 0 {
		t.Fatalf("In-file directive `lint.rules.CV04.prefer_count_1 = true` was silently shadowed by config key `cv04`: got %+v", diags)
	}
}

// C7: File-level `-- bqlang: lint.resolve = true|false` is accepted without BQL004,
// but `Linter.Check` evaluates `eff.resolve` in `ParseInput` before resolving directives.
func TestRepro_C7_FileDirectiveLintResolveIgnoredInCheck(t *testing.T) {
	store := newReproStore(t)

	t.Run("directive_resolve_true_is_ignored_when_base_resolve_is_false", func(t *testing.T) {
		sql := strings.Join([]string{
			"-- bqlang: lint.resolve = true",
			`-- bqlang: lint.select = ["RF01", "BQL004"]`,
			"SELECT nonexistent_col FROM proj.ds.t;",
		}, "\n")

		l := newReproLinter(t, store, bqconfig.ResolveModeFalse, []string{"BQL004"}, nil)
		diags, err := l.Check(t.Context(), sql, linter.CheckOptions{Filename: "repro.sql"})
		require.NoError(t, err)
		if len(diags) == 0 {
			t.Fatalf("`-- bqlang: lint.resolve = true` was accepted without BQL004 but completely ignored: expected semantic/RF01 error on nonexistent_col, got 0 diagnostics")
		}
	})

	t.Run("directive_resolve_false_still_emits_semantic_errors_on_catalog_table", func(t *testing.T) {
		sql := strings.Join([]string{
			"-- bqlang: lint.resolve = false",
			"SELECT nonexistent_col FROM proj.ds.t;",
		}, "\n")

		l := newReproLinter(t, store, bqconfig.ResolveModeTrue, []string{"BQL004"}, nil)
		diags, err := l.Check(t.Context(), sql, linter.CheckOptions{Filename: "repro.sql"})
		require.NoError(t, err)
		if len(diags) > 0 {
			t.Fatalf("`-- bqlang: lint.resolve = false` failed to disable catalog analysis; still emitted: %+v", diags)
		}
	})
}

// C8: RF02 emits false positives on unqualified USING columns of a FULL OUTER JOIN,
// where qualifying `id` as `t1.id` or `t2.id` changes BigQuery semantics (`COALESCE(t1.id, t2.id)`).
func TestRepro_C8_RF02_FalsePositiveFullOuterJoinUsing(t *testing.T) {
	store := newReproStore(t)

	sql := "SELECT id, id + 1 AS next_id, t1.a, t2.b FROM proj.ds.t1 FULL OUTER JOIN proj.ds.t2 USING (id) WHERE id > 0 ORDER BY id"
	require.Empty(t, checkCompilerErrors(t, store, sql), "FULL OUTER JOIN USING query must compile cleanly")

	l := newReproLinter(t, store, bqconfig.ResolveModeTrue, []string{"RF02"}, nil)
	diags, err := l.Check(t.Context(), sql, linter.CheckOptions{Filename: "repro.sql"})
	require.NoError(t, err)
	if len(diags) > 0 {
		t.Fatalf("RF02 falsely flagged FULL OUTER JOIN USING column `id` (cannot be table-qualified without changing semantics): %+v", diags)
	}
}

// C9: RF03 falsely demands unqualifying `session.session.kind` (and offers a broken Unsafe fix)
// when the single-table alias matches a STRUCT column name.
func TestRepro_C9_RF03_FalsePositiveMandatoryQualifierSameNamedStruct(t *testing.T) {
	store := newReproStore(t)

	sql := "SELECT event_id, session.session.kind FROM proj.ds.session"
	require.Empty(t, checkCompilerErrors(t, store, sql), "session.session.kind must compile cleanly")
	require.NotEmpty(t, checkCompilerErrors(t, store, "SELECT event_id, session.kind FROM proj.ds.session"),
		"unqualified session.kind fails BigQuery compilation")

	l := newReproLinter(t, store, bqconfig.ResolveModeTrue, []string{"RF03"}, nil)
	diags, err := l.Check(t.Context(), sql, linter.CheckOptions{Filename: "repro.sql"})
	require.NoError(t, err)
	if len(diags) > 0 {
		t.Fatalf("RF03 falsely flagged mandatory table qualifier on `session.session.kind`: %+v", diags)
	}
}
