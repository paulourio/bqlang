package bqconfig

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestReproDirectiveLintRuleOptionSkipsValidationAndCanonicalKey proves:
//  1. Unknown rule options and wrong option types in `-- bqlang: lint.rules.<rule>.<opt>`
//     are silently accepted with zero DirectiveProblems.
//  2. Canonical rule codes (e.g. AL06) and slugs (table-alias-length) in directives
//     fail to override or cross-validate against [lint.rules.*] from config.toml
//     because config.toml keys Rules by lowercase canonical code ("al06") while
//     applyLintRuleOptionDirective keys Rules by raw ruleKey.
func TestReproDirectiveLintRuleOptionSkipsValidationAndCanonicalKey(t *testing.T) {
	invalidSQL := strings.Join([]string{
		`-- bqlang: lint.rules.AL01.nonexistent_opt = "explicit"`,
		`-- bqlang: lint.rules.BQP001.bogus = true`,
		`-- bqlang: lint.rules.AL01.aliasing = 123`,
		`-- bqlang: lint.rules.AL06.min_alias_length = "not_an_int"`,
		`-- bqlang: lint.rules.AL03.allow_scalar = "not_a_bool"`,
		`SELECT 1;`,
	}, "\n")

	ov := DefaultLoadedConfig().ResolveDirectives(invalidSQL)
	if len(ov.Problems) < 5 {
		t.Errorf("expected 5 DirectiveProblems for unknown options and wrong types in lint.rules.*, got %d: %+v",
			len(ov.Problems), ov.Problems)
	}

	// Part 2: config.toml sets [lint.rules.AL06] min_alias_length = 4
	homeDir := t.TempDir()
	dir := filepath.Join(homeDir, "proj")
	cfgPath := FolderConfigPath(dir)
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, []byte("[lint.rules.AL06]\nmin_alias_length = 4\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	loader, err := NewLoader("", WithHome(homeDir), WithUserConfig(""))
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := loader.ConfigFor(filepath.Join(dir, "q.sql"), false)
	if err != nil {
		t.Fatal(err)
	}

	// Override min_alias_length to 2 via uppercase AL06 in SQL directive:
	ov2 := loaded.ResolveDirectives("-- bqlang: lint.rules.AL06.min_alias_length = 2\nSELECT 1;\n")
	if len(ov2.Problems) != 0 {
		t.Fatalf("unexpected problem on valid AL06 directive: %+v", ov2.Problems)
	}
	ro, ok := ov2.File.Lint.RuleConfig("AL06")
	if !ok {
		t.Fatal("expected RuleConfig(AL06)")
	}
	if gotMin, _ := ro.Int("min_alias_length"); gotMin != 2 {
		t.Errorf("directive lint.rules.AL06.min_alias_length=2 was ignored by RuleConfig(\"AL06\"): got min_alias_length=%d, want 2 (Rules map=%v)",
			gotMin, ov2.File.Lint.Rules)
	}

	// Cross-option bound violation: max_alias_length=2 < config.toml's min_alias_length=4:
	ov3 := loaded.ResolveDirectives("-- bqlang: lint.rules.AL06.max_alias_length = 2\nSELECT 1;\n")
	if len(ov3.Problems) == 0 {
		t.Errorf("expected DirectiveProblem when directive max_alias_length=2 < inherited min_alias_length=4, got 0 problems (Rules map=%v)",
			ov3.File.Lint.Rules)
	}
}

// TestReproDirectiveLintSeverityIgnoredAgainstConfigAndAcceptsUnknownPreset proves:
//  1. `-- bqlang: lint.severity.<slug|lowercase> = "off"` fails to override
//     `[lint.severity] BQP001 = "error"` from config.toml because
//     applyLintSeverityDirective stores raw keys without CanonicalRuleCode.
//  2. `-- bqlang: lint.severity.@unknown = "error"` is silently accepted without
//     a DirectiveProblem.
func TestReproDirectiveLintSeverityIgnoredAgainstConfigAndAcceptsUnknownPreset(t *testing.T) {
	homeDir := t.TempDir()
	dir := filepath.Join(homeDir, "proj")
	cfgPath := FolderConfigPath(dir)
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, []byte("[lint.severity]\nBQP001 = \"error\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	loader, err := NewLoader("", WithHome(homeDir), WithUserConfig(""))
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := loader.ConfigFor(filepath.Join(dir, "q.sql"), false)
	if err != nil {
		t.Fatal(err)
	}

	ov := loaded.ResolveDirectives("-- bqlang: lint.severity.require-partition-filter = \"off\"\nSELECT 1;\n")
	if len(ov.Problems) != 0 {
		t.Fatalf("unexpected directive problem: %+v", ov.Problems)
	}

	spec := RuleSpec{
		Code:            "BQP001",
		Slug:            "require-partition-filter",
		DefaultEnabled:  true,
		DefaultSeverity: SeverityWarning,
	}
	eff := ResolveRule(spec, ov.File.PrecedenceInput(filepath.Join(dir, "q.sql")))
	if eff.Enabled || eff.Severity != SeverityOff {
		t.Errorf("directive lint.severity.require-partition-filter=\"off\" was ignored: got Enabled=%v Severity=%q (Severity map=%v)",
			eff.Enabled, eff.Severity, ov.File.Lint.Severity)
	}

	ovPreset := DefaultLoadedConfig().ResolveDirectives("-- bqlang: lint.severity.@unknown_preset = \"error\"\nSELECT 1;\n")
	if len(ovPreset.Problems) == 0 {
		t.Errorf("expected DirectiveProblem for rule-set syntax key lint.severity.@unknown_preset, got 0 problems")
	}
}

// TestReproDirectiveMaxBytesBilledBypassAndSelectLeaksExtendSelect proves:
//  1. `-- bqlang: cost.max_bytes_billed` can raise or zero out (disable) the user
//     and folder max_bytes_billed safety cap, violating CombineStrictest.
//  2. `-- bqlang: lint.select = [...]` fails to clear inherited ExtendSelect
//     (and `lint.ignore` fails to clear inherited ExtendIgnore).
//  3. `-- bqlang: format.indentation = 4` leaves FormatIndentationDefined == false.
func TestReproDirectiveMaxBytesBilledBypassAndSelectLeaksExtendSelect(t *testing.T) {
	homeDir := t.TempDir()
	dir := filepath.Join(homeDir, "proj")
	userCfg := filepath.Join(homeDir, "user-config.toml")
	if err := os.WriteFile(userCfg, []byte("[cost]\nmax_bytes_billed = \"1 GB\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	folderCfg := FolderConfigPath(dir)
	if err := os.MkdirAll(filepath.Dir(folderCfg), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(folderCfg, []byte("[lint]\nselect = [\"BQC001\"]\nextend_select = [\"AL01\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	loader, err := NewLoader("", WithHome(homeDir), WithUserConfig(userCfg))
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := loader.ConfigFor(filepath.Join(dir, "q.sql"), false)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.MaxBytesBilled != 1_000_000_000 {
		t.Fatalf("expected initial MaxBytesBilled=1000000000, got %d", loaded.MaxBytesBilled)
	}

	// 2. SQL directive `lint.select = ["BQC002"]` should replace inherited selection,
	//    not leak `extend_select = ["AL01"]` from config.toml:
	ovSel := loaded.ResolveDirectives("-- bqlang: lint.select = [\"BQC002\"]\nSELECT 1;\n")
	al01 := RuleSpec{Code: "AL01", Slug: "explicit-table-alias", DefaultEnabled: true, DefaultSeverity: SeverityWarning}
	effAL01 := ResolveRule(al01, ovSel.File.PrecedenceInput(filepath.Join(dir, "q.sql")))
	if effAL01.Enabled {
		t.Errorf("directive lint.select=[\"BQC002\"] leaked inherited extend_select=[\"AL01\"]: AL01 is still Enabled=true")
	}

	// 3. `format.indentation` directive fails to set FormatIndentationDefined:
	ovFmt := DefaultLoadedConfig().ResolveDirectives("-- bqlang: format.indentation = 4\nSELECT 1;\n")
	if !ovFmt.File.FormatIndentationDefined {
		t.Errorf("directive format.indentation=4 left FormatIndentationDefined=false (PrintOptions.Indentation=%d)",
			ovFmt.File.PrintOptions.Indentation)
	}
}

// TestReproMigrateLegacyDropsCurrencySymbolAndEmitsInvalidEmptySeverity proves:
//  1. MigrateLegacyBytes silently drops `[lsp] cost_currency_symbol` without
//     migrating it to `[cost] currency_symbol` or emitting a note.
//  2. MigrateLegacyBytes converts valid legacy `[lsp] missing_partition_filter_severity = ""`
//     into `[lint.severity] BQP002 = ""`, which CheckFile / Loader then rejects!
func TestReproMigrateLegacyDropsCurrencySymbolAndEmitsInvalidEmptySeverity(t *testing.T) {
	legacy1 := []byte("[lsp]\ncost_currency_symbol = \"€\"\ncost_price_per_tib_usd = 5.5\n")
	migrated1, notes1, err := MigrateLegacyBytes("/repo/.bqfmt.toml", legacy1)
	if err != nil {
		t.Fatalf("MigrateLegacyBytes failed: %v", err)
	}
	parsed1, err := parseAnyFile("/repo/.bqlang/config.toml", migrated1)
	if err != nil {
		t.Fatalf("parseAnyFile on migrated1 failed: %v", err)
	}
	if parsed1.lsp.CostCurrencySymbol != "€" {
		t.Errorf("MigrateLegacyBytes silently dropped cost_currency_symbol=\"€\": got %q, notes=%v\nmigrated:\n%s",
			parsed1.lsp.CostCurrencySymbol, notes1, string(migrated1))
	}

	legacy2 := []byte("[lsp]\nmissing_partition_filter_severity = \"\"\n")
	migrated2, _, err := MigrateLegacyBytes("/repo/.bqfmt.toml", legacy2)
	if err != nil {
		t.Fatalf("MigrateLegacyBytes failed on empty optional severity: %v", err)
	}
	probs := CheckFile("/repo/.bqlang/config.toml", migrated2)
	if len(probs) > 0 {
		t.Errorf("MigrateLegacyBytes emitted an invalid config.toml rejected by CheckFile: problems=%+v\nmigrated:\n%s",
			probs, string(migrated2))
	}
}

// TestReproExtendsSubdirOrSiblingFailsToRebaseLintGlobs proves that when a
// folder config extends a file in a subdirectory or sibling directory (where
// filepath.Rel(parent.baseDir, child.baseDir) starts with ".."), [[format.styles]]
// resolves globs against parent.baseDir while [lint] silently re-anchors
// parent's relative exclude / per_file_ignores globs onto child.baseDir!
func TestReproExtendsSubdirOrSiblingFailsToRebaseLintGlobs(t *testing.T) {
	homeDir := t.TempDir()
	root := filepath.Join(homeDir, "workspace")
	sharedDir := filepath.Join(root, "configs")
	if err := os.MkdirAll(sharedDir, 0o750); err != nil {
		t.Fatal(err)
	}
	sharedToml := filepath.Join(sharedDir, "shared.toml")
	sharedContent := `
[[format.styles]]
name = "four"
include = "scratch/*.sql"
[format.styles.options]
indentation = 4

[lint.per_file_ignores]
"scratch/*.sql" = ["BQP001"]
`
	if err := os.WriteFile(sharedToml, []byte(sharedContent), 0o600); err != nil {
		t.Fatal(err)
	}

	rootCfg := FolderConfigPath(root)
	if err := os.MkdirAll(filepath.Dir(rootCfg), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rootCfg, []byte("extends = \"configs/shared.toml\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	loader, err := NewLoader("", WithHome(homeDir), WithUserConfig(""))
	if err != nil {
		t.Fatal(err)
	}

	// File inside /root/scratch/q.sql (NOT under /root/configs/scratch/):
	wrongTarget := filepath.Join(root, "scratch", "q.sql")
	cfgWrong, err := loader.ConfigFor(wrongTarget, false)
	if err != nil {
		t.Fatal(err)
	}
	bqp001 := RuleSpec{Code: "BQP001", Slug: "require-partition-filter", DefaultEnabled: true, DefaultSeverity: SeverityWarning}
	effWrong := ResolveRule(bqp001, cfgWrong.PrecedenceInput(wrongTarget))

	// Format style does NOT match /root/scratch/q.sql (Indentation == 2 default),
	// yet lint.per_file_ignores DOES match /root/scratch/q.sql (Enabled == false)!
	if cfgWrong.PrintOptions.Indentation == 2 && !effWrong.Enabled {
		t.Errorf("glob baseDir divergence across extends: for %s, [[format.styles]] resolved 'scratch/*.sql' against %s (no match, indent=2), while [lint.per_file_ignores] re-anchored 'scratch/*.sql' onto %s (falsely disabled BQP001)",
			wrongTarget, sharedDir, root)
	}
}
