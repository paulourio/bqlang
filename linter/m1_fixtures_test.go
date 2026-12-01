package linter_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/goccy/go-googlesql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/sqlir"
	"github.com/paulourio/bqlang/internal/syntax"
	"github.com/paulourio/bqlang/internal/wasm"
	"github.com/paulourio/bqlang/linter"
)

var m1RuleCodes = []string{
	// M1.1: 16 BigQuery Performance, Correctness, ML, and Graph rules
	"BQP004",
	"BQP005",
	"BQP006",
	"BQP007",
	"BQP014",
	"BQP015",
	"BQP021",
	"BQC001",
	"BQC002",
	"BQC003",
	"BQC004",
	"BQC010",
	"BQM001",
	"BQM002",
	"BQG001",
	"BQG003",
	// M1.2: 17 SQLFluff-compatible and Meta rules
	"AL04",
	"AL05",
	"AL08",
	"AL09",
	"AM06",
	"AM08",
	"AM09",
	"CV04",
	"CV05",
	"JJ01",
	"RF02",
	"RF05",
	"ST01",
	"ST03",
	"ST12",
	"BQL001",
	"BQL002",
}

// fixtureExemptCodes lists implemented rules covered by dedicated resolved
// catalog suites (linter/rules/bq_perf_test.go, internal/analysis) instead of
// testdata/rules/ fixtures.
var fixtureExemptCodes = map[string]bool{
	"BQP001": true,
	"BQP002": true,
	"BQP003": true,
}

// fixtureRuleCodes returns every implemented registry rule that must ship a
// testdata/rules/<CODE>.toml fixture file, in registry order.
func fixtureRuleCodes() []string {
	var codes []string
	for _, m := range linter.Rules() {
		if m.Implemented && !fixtureExemptCodes[m.Code] {
			codes = append(codes, m.Code)
		}
	}

	return codes
}

var requiredFixtureKinds = []string{
	"positive",
	"negative",
	"jinja",
	"pipe",
	"idempotence",
}

type ruleFixtureFile struct {
	Rule  string             `toml:"rule"`
	Cases []*ruleFixtureCase `toml:"cases"`
}

type ruleFixtureCase struct {
	Description    string   `toml:"description"`
	Kind           string   `toml:"kind"`
	Filename       string   `toml:"filename"`
	Resolve        bool     `toml:"resolve"`
	ConfigTOML     string   `toml:"config_toml"`
	Input          string   `toml:"input"`
	ExpectCount    *int     `toml:"expect_count"`
	ExpectSeverity string   `toml:"expect_severity"`
	ExpectTags     []string `toml:"expect_tags"`
	ExpectLine     *int     `toml:"expect_line"`
	ExpectSyntaxOK *bool    `toml:"expect_syntax_ok"`
	FixMode        string   `toml:"fix_mode"`
	ExpectedFixed  string   `toml:"expected_fixed"`
}

func TestM1RuleFixturesCompleteness(t *testing.T) {
	t.Parallel()

	require.Len(t, m1RuleCodes, 33, "M1 must comprise 16 M1.1 + 17 M1.2 = 33 rules")

	rulesDir := filepath.Join("testdata", "rules")
	entries, err := os.ReadDir(rulesDir)
	require.NoError(t, err)

	for _, code := range m1RuleCodes {
		meta, ok := linter.LookupRule(code)
		require.True(t, ok, "rule %s must exist in registry", code)
		assert.True(t, meta.Implemented, "rule %s must be marked Implemented", code)
	}

	codes := fixtureRuleCodes()
	expectedFiles := make(map[string]struct{}, len(codes))
	for _, code := range codes {
		expectedFiles[code+".toml"] = struct{}{}
	}

	actualFiles := make(map[string]struct{})
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}

		actualFiles[entry.Name()] = struct{}{}
	}
	assert.Equal(t, expectedFiles, actualFiles, "testdata/rules/ must contain exactly one TOML fixture per implemented rule")

	for _, code := range codes {
		path := filepath.Join(rulesDir, code+".toml")
		td := mustDecodeRuleFixtureFile(t, path)
		assert.Equal(t, code, td.Rule, "fixture file %s rule header mismatch", path)
		require.NotEmpty(t, td.Cases, "fixture file %s must have cases", path)

		seenKinds := make(map[string]int)
		hasResolvedJinja := false
		hasResolvedPipe := false
		hasResolvedPos := false

		for idx, tc := range td.Cases {
			require.NotEmpty(t, tc.Description, "%s case %d missing description", path, idx)
			require.NotEmpty(t, tc.Input, "%s case %d (%s) missing input", path, idx, tc.Description)
			require.Contains(t, requiredFixtureKinds, tc.Kind, "%s case %d invalid kind %q", path, idx, tc.Kind)
			seenKinds[tc.Kind]++

			if tc.Kind == "jinja" {
				fn := fixtureFilename(tc)
				assert.True(t, strings.HasSuffix(fn, ".sql.j2"), "%s case %d jinja filename %q must end with .sql.j2", path, idx, fn)
				hasJinjaDelim := strings.Contains(tc.Input, "{{") ||
					strings.Contains(tc.Input, "{%") ||
					strings.Contains(tc.Input, "{#")
				assert.True(t, hasJinjaDelim, "%s case %d jinja input must contain Jinja delimiters", path, idx)
				if tc.Resolve {
					hasResolvedJinja = true
				}
			}

			if tc.Kind == "pipe" {
				assert.Contains(t, tc.Input, "|>", "%s case %d pipe input must contain |>", path, idx)
				if tc.Resolve {
					hasResolvedPipe = true
				}
			}

			if tc.Kind == "positive" && tc.Resolve {
				hasResolvedPos = true
			}
		}

		for _, k := range requiredFixtureKinds {
			assert.Positive(t, seenKinds[k], "%s missing required fixture dimension %q", path, k)
		}

		meta, _ := linter.LookupRule(code)
		if meta.ResolutionMode == linter.ResolutionRequired {
			assert.True(t, hasResolvedPos, "%s (ResolutionRequired) must have a resolved positive case", path)
			assert.True(t, hasResolvedJinja, "%s (ResolutionRequired) must have a resolved jinja case", path)
			assert.True(t, hasResolvedPipe, "%s (ResolutionRequired) must have a resolved pipe case", path)
		}
	}
}

func TestM1RuleFixtures(t *testing.T) {
	t.Parallel()

	store := newFixtureCatalogStore(t)

	for _, code := range fixtureRuleCodes() {
		path := filepath.Join("testdata", "rules", code+".toml")
		td := mustDecodeRuleFixtureFile(t, path)
		meta, ok := linter.LookupRule(code)
		require.True(t, ok, code)

		t.Run(code, func(t *testing.T) {
			t.Parallel()

			for idx, tc := range td.Cases {
				name := fmt.Sprintf("%02d_%s_%s", idx, tc.Kind, sanitizeTestName(tc.Description))
				t.Run(name, func(t *testing.T) {
					t.Parallel()

					runRuleFixtureCase(t, store, meta, tc)
				})
			}
		})
	}
}

func mustDecodeRuleFixtureFile(t *testing.T, path string) *ruleFixtureFile {
	t.Helper()

	var td ruleFixtureFile
	_, err := toml.DecodeFile(path, &td)
	require.NoError(t, err, "decode %s", path)

	return &td
}

func newFixtureCatalogStore(t *testing.T) *catalog.Store {
	t.Helper()

	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "proj"
	opts.DefaultDataset = "ds"
	opts.SchemaDirs = []string{filepath.Join("testdata", "schemas")}
	opts.BigQueryAPIEnabled = false
	opts.CacheDir = ""

	store, err := catalog.NewStore(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	return store
}

func runRuleFixtureCase(t *testing.T, store *catalog.Store, meta linter.RuleMeta, tc *ruleFixtureCase) {
	t.Helper()

	l := newFixtureLinter(t, store, tc.Resolve, tc.ConfigTOML)
	filename := fixtureFilename(tc)
	checkOpts := linter.CheckOptions{Filename: filename}

	diags, err := l.Check(t.Context(), tc.Input, checkOpts)
	require.NoError(t, err)

	expectSyntaxOK := true
	if tc.ExpectSyntaxOK != nil {
		expectSyntaxOK = *tc.ExpectSyntaxOK
	}
	if expectSyntaxOK {
		assert.Zero(t, countRuleDiags(diags, "syntax"), "unexpected syntax diagnostics: %+v", diags)
	}

	ruleDiags := filterRuleDiags(diags, meta.Code)

	switch tc.Kind {
	case "positive":
		assertPositiveCase(t, meta, tc, ruleDiags)
	case "negative":
		want := 0
		if tc.ExpectCount != nil {
			want = *tc.ExpectCount
		}
		assert.Len(t, ruleDiags, want, "expected %d %s diagnostics, got %+v", want, meta.Code, ruleDiags)
	case "jinja", "pipe":
		assertScopedCountAndMeta(t, meta, tc, ruleDiags)
	case "idempotence":
		assertIdempotenceCase(t, l, store, meta, tc, checkOpts, diags)
	}

	// Verify TierHybrid resolution monotonicity: locations(resolved) <= locations(ast).
	if tc.Resolve && meta.ResolutionMode == linter.ResolutionUpgradable && tc.Kind != "negative" {
		lAST := newFixtureLinter(t, nil, false, tc.ConfigTOML)
		astDiags, astErr := lAST.Check(t.Context(), tc.Input, checkOpts)
		require.NoError(t, astErr)
		astCount := countRuleDiags(astDiags, meta.Code)
		assert.LessOrEqual(
			t,
			len(ruleDiags),
			astCount,
			"TierHybrid monotonicity violated for %s: resolved=%d > ast=%d",
			meta.Code,
			len(ruleDiags),
			astCount,
		)
	}
}

func assertPositiveCase(t *testing.T, meta linter.RuleMeta, tc *ruleFixtureCase, ruleDiags []linter.Diagnostic) {
	t.Helper()

	if tc.ExpectCount != nil {
		assert.Len(t, ruleDiags, *tc.ExpectCount, "expected %d %s diagnostics, got %+v", *tc.ExpectCount, meta.Code, ruleDiags)
	} else {
		assert.NotEmpty(t, ruleDiags, "expected at least 1 %s diagnostic", meta.Code)
	}

	assertDiagMetadata(t, meta, tc, ruleDiags)
}

func assertScopedCountAndMeta(t *testing.T, meta linter.RuleMeta, tc *ruleFixtureCase, ruleDiags []linter.Diagnostic) {
	t.Helper()

	if tc.ExpectCount != nil {
		assert.Len(t, ruleDiags, *tc.ExpectCount, "expected %d %s diagnostics, got %+v", *tc.ExpectCount, meta.Code, ruleDiags)
	} else {
		assert.NotEmpty(t, ruleDiags, "expected at least 1 %s diagnostic", meta.Code)
	}

	assertDiagMetadata(t, meta, tc, ruleDiags)
}

func assertDiagMetadata(t *testing.T, meta linter.RuleMeta, tc *ruleFixtureCase, ruleDiags []linter.Diagnostic) {
	t.Helper()

	if len(ruleDiags) == 0 {
		return
	}

	wantSev := fixtureSeverityLabel(meta.DefaultSeverity)
	if tc.ExpectSeverity != "" {
		wantSev = tc.ExpectSeverity
	}
	for _, d := range ruleDiags {
		assert.Equal(t, wantSev, fixtureSeverityLabel(d.Severity), "unexpected severity for %s", meta.Code)
	}

	if tc.ExpectTags != nil && len(tc.ExpectTags) == 0 {
		// expect_tags = [] asserts that the diagnostic carries no tags.
		assert.Empty(t, ruleDiags[0].RuleTags)
	}

	if len(tc.ExpectTags) > 0 {
		for _, tagName := range tc.ExpectTags {
			switch tagName {
			case "unnecessary":
				assert.Contains(t, ruleDiags[0].RuleTags, linter.TagUnnecessary)
			case "deprecated":
				assert.Contains(t, ruleDiags[0].RuleTags, linter.TagDeprecated)
			default:
				t.Fatalf("unknown expected tag %q", tagName)
			}
		}
	}

	if tc.ExpectLine != nil {
		assert.Equal(t, *tc.ExpectLine, ruleDiags[0].Range.Start.Line, "unexpected line for %s", meta.Code)
	}
}

func assertIdempotenceCase(
	t *testing.T,
	l *linter.Linter,
	_ *catalog.Store,
	meta linter.RuleMeta,
	tc *ruleFixtureCase,
	checkOpts linter.CheckOptions,
	d1 []linter.Diagnostic,
) {
	t.Helper()

	// 1. Repeated Check determinism.
	d2, err := l.Check(t.Context(), tc.Input, checkOpts)
	require.NoError(t, err)
	assert.Equal(t, d1, d2, "repeated Check must be deterministic")

	// 2. CheckPrepared determinism for non-resolved cases.
	if !tc.Resolve {
		prep, ok := prepareNonResolvedFixtureInput(t, tc.Input, checkOpts.Filename, l, checkOpts)
		if ok {
			p1, pErr1 := l.CheckPrepared(t.Context(), prep)
			require.NoError(t, pErr1)
			p2, pErr2 := l.CheckPrepared(t.Context(), prep)
			require.NoError(t, pErr2)
			assert.Equal(t, p1, p2, "repeated CheckPrepared must be deterministic")
			assert.Equal(t, d1, p1, "CheckPrepared must match Check")
		}
	}

	// 3. Fix convergence / no-op verification.
	mode := tc.FixMode
	if mode == "" {
		switch meta.Fixability {
		case linter.ApplicabilitySafe:
			mode = "safe"
		case linter.ApplicabilityUnsafe:
			mode = "unsafe"
		default:
			mode = "none"
		}
	}

	switch mode {
	case "none":
		res, fixErr := l.Fix(t.Context(), tc.Input, linter.FixOptions{
			CheckOptions: checkOpts,
			UnsafeFixes:  true,
		})
		require.NoError(t, fixErr)
		assert.False(t, res.Changed, "diagnostic-only rule %s must not modify source", meta.Code)
		assert.Equal(t, 0, res.Iterations)
		assert.Equal(t, tc.Input, res.Source)
		assert.Equal(t, d1, res.Remaining)

	case "safe":
		require.NotZero(t, countRuleDiags(d1, meta.Code), "idempotence fixable case must initially trigger %s", meta.Code)

		res1, fixErr1 := l.Fix(t.Context(), tc.Input, linter.FixOptions{
			CheckOptions: checkOpts,
			UnsafeFixes:  false,
		})
		require.NoError(t, fixErr1)
		assert.True(t, res1.Changed, "safe fix for %s must change source", meta.Code)
		assert.GreaterOrEqual(t, res1.Iterations, 1)
		assert.Zero(t, countRuleDiags(res1.Remaining, meta.Code), "remaining %s diagnostics after safe fix: %+v", meta.Code, res1.Remaining)
		assert.Zero(t, countRuleDiags(res1.Remaining, "syntax"), "syntax errors after safe fix: %+v", res1.Remaining)
		if tc.ExpectedFixed != "" {
			assert.Equal(t, tc.ExpectedFixed, res1.Source)
		}

		res2, fixErr2 := l.Fix(t.Context(), res1.Source, linter.FixOptions{
			CheckOptions: checkOpts,
			UnsafeFixes:  false,
		})
		require.NoError(t, fixErr2)
		assert.False(t, res2.Changed, "second Fix pass for %s must be a no-op", meta.Code)
		assert.Equal(t, 0, res2.Iterations)
		assert.Equal(t, res1.Source, res2.Source)

	case "unsafe":
		require.NotZero(t, countRuleDiags(d1, meta.Code), "idempotence fixable case must initially trigger %s", meta.Code)

		resSafe, safeErr := l.Fix(t.Context(), tc.Input, linter.FixOptions{
			CheckOptions: checkOpts,
			UnsafeFixes:  false,
		})
		require.NoError(t, safeErr)
		assert.Zero(t, resSafe.AppliedByRule[meta.Code], "unsafe fix for %s must not apply without UnsafeFixes=true", meta.Code)
		assert.NotZero(t, countRuleDiags(resSafe.Remaining, meta.Code))

		res1, fixErr1 := l.Fix(t.Context(), tc.Input, linter.FixOptions{
			CheckOptions: checkOpts,
			UnsafeFixes:  true,
		})
		require.NoError(t, fixErr1)
		assert.True(t, res1.Changed, "unsafe fix for %s must change source with UnsafeFixes=true", meta.Code)
		assert.GreaterOrEqual(t, res1.Iterations, 1)
		assert.Zero(t, countRuleDiags(res1.Remaining, meta.Code), "remaining %s diagnostics after unsafe fix: %+v", meta.Code, res1.Remaining)
		assert.Zero(t, countRuleDiags(res1.Remaining, "syntax"), "syntax errors after unsafe fix: %+v", res1.Remaining)
		if tc.ExpectedFixed != "" {
			assert.Equal(t, tc.ExpectedFixed, res1.Source)
		}

		res2, fixErr2 := l.Fix(t.Context(), res1.Source, linter.FixOptions{
			CheckOptions: checkOpts,
			UnsafeFixes:  true,
		})
		require.NoError(t, fixErr2)
		assert.False(t, res2.Changed, "second Fix pass for %s must be a no-op", meta.Code)
		assert.Equal(t, 0, res2.Iterations)
		assert.Equal(t, res1.Source, res2.Source)

	default:
		t.Fatalf("unknown fix_mode %q", mode)
	}
}

func prepareNonResolvedFixtureInput(
	t *testing.T,
	src, filename string,
	_ *linter.Linter,
	_ linter.CheckOptions,
) (linter.PreparedInput, bool) {
	t.Helper()

	if err := wasm.Init(); err != nil {
		return linter.PreparedInput{}, false
	}

	pOpts, err := wasm.NewParserOptions()
	if err != nil {
		return linter.PreparedInput{}, false
	}

	tokens, mask := syntax.ScanWithFlags(src)
	li := syntax.NewLineIndex(src)
	proj := syntax.ProjectSQL(src, tokens)
	if len(proj.Branches) > 0 {
		return linter.PreparedInput{}, false
	}

	spans := syntax.SplitStatements(proj.SQL, nil)
	stmts := make([]linter.PreparedStatement, 0, len(spans))
	okAll := true

	wasm.WithLock(func() {
		for _, sp := range spans {
			stmtSQL := proj.SQL[sp.Start:sp.End]
			if strings.TrimSpace(stmtSQL) == "" {
				continue
			}

			resume, rErr := googlesql.NewParseResumeLocationFromString(stmtSQL)
			if rErr != nil {
				okAll = false

				return
			}

			out, pErr := googlesql.ParseNextScriptStatement(resume, pOpts)
			if pErr != nil {
				okAll = false

				return
			}

			stmt, sErr := out.Statement()
			if sErr != nil || stmt == nil {
				okAll = false

				return
			}

			stmtTokens, stmtMask := syntax.ScanWithFlags(stmtSQL)
			flatAST, aErr := sqlir.ExtractFlatASTLocked(stmtSQL, stmt, stmtTokens, stmtMask)
			if aErr != nil {
				okAll = false

				return
			}

			osStart, osEnd, _ := proj.OffsetMap.ShadowRangeToOrig(sp.Start, sp.End)
			stmts = append(stmts, linter.PreparedStatement{
				ShadowSpan: syntax.ByteSpan{Start: sp.Start, End: sp.End},
				OrigSpan:   syntax.ByteSpan{Start: osStart, End: osEnd},
				SQL:        stmtSQL,
				FlatAST:    flatAST,
			})
		}
	})

	if !okAll {
		return linter.PreparedInput{}, false
	}

	return linter.PreparedInput{
		Filename:    filename,
		Source:      src,
		LineIndex:   li,
		Tokens:      tokens,
		TriggerMask: mask,
		Projected:   proj,
		Statements:  stmts,
	}, true
}

func newFixtureLinter(t *testing.T, store *catalog.Store, resolve bool, configTOML string) *linter.Linter {
	t.Helper()

	// Fixtures model the bqlint CLI, which permits CLI-only rules (BQL003).
	opts := make([]linter.Option, 0, 4)
	opts = append(opts, linter.WithCLIOnlyRules())
	if resolve {
		opts = append(opts, linter.WithResolve(bqconfig.ResolveModeTrue), linter.WithStore(store))
	} else {
		opts = append(opts, linter.WithResolve(bqconfig.ResolveModeFalse))
	}

	if strings.TrimSpace(configTOML) != "" {
		cfgDir := t.TempDir()
		cfgPath := bqconfig.FolderConfigPath(cfgDir)
		require.NoError(t, os.MkdirAll(filepath.Dir(cfgPath), 0o750))
		require.NoError(t, os.WriteFile(cfgPath, []byte(configTOML), 0o600))
		loader, err := bqconfig.NewLoader(cfgPath)
		require.NoError(t, err)
		opts = append(opts, linter.WithConfigLoader(loader))
	}

	l, err := linter.New(opts...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })

	return l
}

func fixtureFilename(tc *ruleFixtureCase) string {
	if tc.Filename != "" {
		return tc.Filename
	}

	if tc.Kind == "jinja" {
		return "fixture.sql.j2"
	}

	return "fixture.sql"
}

func filterRuleDiags(diags []linter.Diagnostic, code string) []linter.Diagnostic {
	var out []linter.Diagnostic
	for _, d := range diags {
		if d.Code == code {
			out = append(out, d)
		}
	}

	return out
}

func countRuleDiags(diags []linter.Diagnostic, code string) int {
	n := 0
	for _, d := range diags {
		if d.Code == code {
			n++
		}
	}

	return n
}

func fixtureSeverityLabel(sev bqconfig.Severity) string {
	switch sev {
	case bqconfig.SeverityError:
		return "error"
	case bqconfig.SeverityWarning:
		return "warning"
	case bqconfig.SeverityInfo:
		return "info"
	case bqconfig.SeverityHint:
		return "hint"
	case bqconfig.SeverityOff:
		return "off"
	default:
		return "warning"
	}
}

func sanitizeTestName(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
		case r == ' ' || r == '-' || r == '_' || r == '/':
			b.WriteByte('_')
		}
	}

	out := strings.Trim(b.String(), "_")
	if out == "" {
		return "case"
	}

	if len(out) > 48 {
		return out[:48]
	}

	return out
}
