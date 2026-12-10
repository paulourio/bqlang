//go:build bqlint_e2e

package e2e_test

import (
	"bytes"
	"cmp"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func tier4HasCode(findings []cliFinding, code string) bool {
	for _, f := range findings {
		if f.Code == code {
			return true
		}
	}

	return false
}

func tier4FindByCode(findings []cliFinding, code string) []cliFinding {
	var out []cliFinding
	for _, f := range findings {
		if f.Code == code {
			out = append(out, f)
		}
	}

	return out
}

func tier4FindingsForFile(findings []cliFinding, relSuffix string) []cliFinding {
	var out []cliFinding
	slashSuffix := filepath.ToSlash(relSuffix)
	for _, f := range findings {
		slashFile := filepath.ToSlash(f.File)
		if slashFile == slashSuffix || strings.HasSuffix(slashFile, "/"+slashSuffix) {
			out = append(out, f)
		}
	}

	return out
}

func tier4LayerCorpusSchemas(t *testing.T, ws string, includeStrict bool) {
	t.Helper()

	schemaDir := filepath.Join(ws, "schemas")
	for _, f := range loadCorpusFiles(t, "schemas") {
		writeFile(t, filepath.Join(schemaDir, f.Name), f.Content)
	}

	if includeStrict {
		for _, f := range loadCorpusFiles(t, "schemas_strict") {
			writeFile(t, filepath.Join(schemaDir, f.Name), f.Content)
		}
	}
}

type tier4NormDiag struct {
	Code      string
	Severity  string
	Line      int
	Column    int
	EndLine   int
	EndColumn int
	Message   string
}

func tier4LSPSeverityLabel(sev int) string {
	switch sev {
	case 1:
		return "error"
	case 2:
		return "warning"
	case 3:
		return "info"
	case 4:
		return "hint"
	default:
		return ""
	}
}

func tier4SortNormDiags(diags []tier4NormDiag) {
	slices.SortFunc(diags, func(a, b tier4NormDiag) int {
		return cmp.Or(
			cmp.Compare(a.Line, b.Line),
			cmp.Compare(a.Column, b.Column),
			cmp.Compare(a.EndLine, b.EndLine),
			cmp.Compare(a.EndColumn, b.EndColumn),
			cmp.Compare(a.Code, b.Code),
			cmp.Compare(a.Message, b.Message),
		)
	})
}

func tier4NormalizeCLIFindings(findings []cliFinding) []tier4NormDiag {
	out := make([]tier4NormDiag, 0, len(findings))
	for _, f := range findings {
		out = append(out, tier4NormDiag{
			Code:      f.Code,
			Severity:  f.Severity,
			Line:      f.Line,
			Column:    f.Column,
			EndLine:   f.EndLine,
			EndColumn: f.EndColumn,
			Message:   f.Message,
		})
	}
	tier4SortNormDiags(out)

	return out
}

func tier4NormalizeLSPDiags(t *testing.T, diags []lspDiagnostic317) []tier4NormDiag {
	t.Helper()

	out := make([]tier4NormDiag, 0, len(diags))
	for _, d := range diags {
		code, ok := d.Code.(string)
		require.True(t, ok, "expected string diagnostic code, got %T", d.Code)
		out = append(out, tier4NormDiag{
			Code:      code,
			Severity:  tier4LSPSeverityLabel(d.Severity),
			Line:      d.Range.Start.Line + 1,
			Column:    d.Range.Start.Character + 1,
			EndLine:   d.Range.End.Line + 1,
			EndColumn: d.Range.End.Character + 1,
			Message:   d.Message,
		})
	}
	tier4SortNormDiags(out)

	return out
}

// T4-1: bigquery-googlesql compliant corpus (27 compliant + 7 examples + dot_bqfmt.toml) under --resolve=false and --resolve=true.
func TestTier4_01_BigQueryCorpusCompliantZeroWarnings(t *testing.T) {
	t.Parallel()

	compliantFiles := loadCorpusFiles(t, "compliant")
	exampleFiles := loadCorpusFiles(t, "examples")
	require.Len(t, compliantFiles, 27)
	require.Len(t, exampleFiles, 7)

	dotCfgBytes, err := os.ReadFile(filepath.Join(corpusDir(t), "dot_bqfmt.toml"))
	require.NoError(t, err)
	dotCfg := string(dotCfgBytes)

	skipMarkedExamples := map[string]bool{
		"ddl_and_dml_patterns.sql":    true,
		"graph_and_gql_patterns.sql":  true,
		"multi_level_aggregation.sql": true,
	}
	for _, ex := range exampleFiles {
		if skipMarkedExamples[ex.Name] {
			assert.Contains(t, ex.Content, "-- bqfmt: skip", "expected -- bqfmt: skip header in %s", ex.Name)
		}
	}

	t.Run("resolve_false_default_rules", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		cfgPath := filepath.Join(ws, "dot_bqfmt.toml")
		writeFile(t, cfgPath, dotCfg)

		cleanTargets := make([]string, 0, len(compliantFiles)+len(exampleFiles)-2)
		for _, f := range compliantFiles {
			rel := filepath.ToSlash(filepath.Join("compliant", f.Name))
			writeFile(t, filepath.Join(ws, rel), f.Content)
			if f.Name != "cf_24_gql_path_length_in_return.sql" {
				cleanTargets = append(cleanTargets, rel)
			}
		}
		for _, f := range exampleFiles {
			rel := filepath.ToSlash(filepath.Join("examples", f.Name))
			writeFile(t, filepath.Join(ws, rel), f.Content)
			if f.Name != "graph_and_gql_patterns.sql" {
				cleanTargets = append(cleanTargets, rel)
			}
		}

		// Batch gate over 26/27 compliant + 6/7 examples (including scorecard_metrics.sql info-only and -- bqfmt: skip files).
		cleanArgs := append([]string{"--config", cfgPath, "--format", "json", "--fail-on", "warning"}, cleanTargets...)
		resClean := runCLI(t, bin, ws, env.env, "", cleanArgs...)
		assert.Equal(t, 0, resClean.exitCode, "clean compliant/examples batch failed: stdout=%s stderr=%s", resClean.stdout, resClean.stderr)

		cleanFindings := parseJSONFindings(t, resClean.stdout)
		for _, f := range cleanFindings {
			assert.NotEqual(t, "warning", f.Severity, "unexpected warning %s in %s: %s", f.Code, f.File, f.Message)
			assert.NotEqual(t, "error", f.Severity, "unexpected error %s in %s: %s", f.Code, f.File, f.Message)
		}

		// Verify -- bqfmt: skip files are still scanned cleanly by bqlint.
		resSkipStats := runCLI(t, bin, ws, env.env, "", "--config", cfgPath, "--statistics", "examples/ddl_and_dml_patterns.sql", "examples/multi_level_aggregation.sql")
		assert.Equal(t, 0, resSkipStats.exitCode, "stderr: %s", resSkipStats.stderr)

		// Reconcile cf_24 (omits ACYCLIC/IS_ACYCLIC(p) on ->{1, 3}, so BQG002 warning is expected per Tier 1 contract).
		resCF24 := runCLI(t, bin, ws, env.env, "", "--config", cfgPath, "--format", "json", "compliant/cf_24_gql_path_length_in_return.sql")
		cf24Findings := parseJSONFindings(t, resCF24.stdout)
		for _, f := range cf24Findings {
			assert.NotEqual(t, "syntax", f.Code, "cf_24 must parse without syntax errors: %+v", f)
			if f.Severity == "warning" || f.Severity == "error" {
				assert.Equal(t, "BQG002", f.Code, "unexpected non-BQG002 diagnostic in cf_24: %+v", f)
			}
		}

		// Reconcile examples/graph_and_gql_patterns.sql (go-googlesql parser rejects line 165 COST ... WHERE).
		// Also confirms -- bqfmt: skip file is scanned rather than ignored.
		resGraph := runCLI(t, bin, ws, env.env, "", "--config", cfgPath, "--format", "json", "examples/graph_and_gql_patterns.sql")
		assert.Equal(t, 1, resGraph.exitCode, "graph_and_gql_patterns.sql should be scanned despite -- bqfmt: skip; stderr=%s", resGraph.stderr)
		graphFindings := parseJSONFindings(t, resGraph.stdout)
		assert.NotEmpty(t, graphFindings, "graph_and_gql_patterns.sql must be scanned despite -- bqfmt: skip")
		for _, f := range graphFindings {
			switch f.Severity {
			case "error":
				assert.Equal(t, "syntax", f.Code, "unexpected non-syntax error in graph_and_gql_patterns.sql: %+v", f)
			case "warning":
				assert.Contains(t, []string{"AL09", "BQG002"}, f.Code, "unexpected warning in graph_and_gql_patterns.sql: %+v", f)
			}
		}
	})

	t.Run("resolve_true_with_base_and_strict_schemas", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		tier4LayerCorpusSchemas(t, ws, false)
		cfgPath := filepath.Join(ws, "dot_bqfmt.toml")
		writeFile(t, cfgPath, dotCfg)

		for _, f := range compliantFiles {
			writeFile(t, filepath.Join(ws, "compliant", f.Name), f.Content)
		}
		for _, f := range exampleFiles {
			writeFile(t, filepath.Join(ws, "examples", f.Name), f.Content)
		}

		resAll := runCLI(t, bin, ws, env.env, "", "--resolve=true", "--schema-dir", "./schemas", "--project", "corp-prod", "--config", cfgPath, "--format", "json", "compliant", "examples")
		allFindings := parseJSONFindings(t, resAll.stdout)

		resolvableClean := []string{
			"compliant/cf_01_explicit_column_projection.sql",
			"compliant/cf_02_cte_select_star.sql",
			"compliant/cf_03_static_partition_bounds.sql",
			"compliant/cf_04_qualify_dedup.sql",
			"compliant/cf_05_temp_table_materialization.sql",
			"compliant/cf_06_explicit_theta_join.sql",
			"compliant/cf_07_early_float64_cast.sql",
			"compliant/cf_08_chained_round_safe_divide.sql",
			"compliant/cf_09_not_exists_exclusion.sql",
			"compliant/cf_10_left_join_is_null.sql",
			"compliant/cf_11_left_join_unnest.sql",
			"compliant/cf_12_dedup_cte_before_join.sql",
			"compliant/cf_13_set_based_merge.sql",
			"compliant/cf_14_guarded_rollback.sql",
			"compliant/cf_15_merge_bounded_purge.sql",
			"compliant/cf_25_flattened_top_level_ctes.sql",
			"compliant/cf_26_with_expression_binding.sql",
			"compliant/cf_27_chained_method_calls.sql",
			"examples/classic_vs_pipe_syntax.sql",
			"examples/incremental_merge_pattern.sql",
			"examples/multi_level_aggregation.sql",
			"examples/optimized_patterns.sql",
		}
		for _, rel := range resolvableClean {
			for _, f := range tier4FindingsForFile(allFindings, rel) {
				assert.NotEqual(t, "warning", f.Severity, "unexpected warning %s in %s: %s", f.Code, rel, f.Message)
				assert.NotEqual(t, "error", f.Severity, "unexpected error %s in %s: %s", f.Code, rel, f.Message)
			}
		}

		resBatch := runCLI(t, bin, ws, env.env, "", append([]string{"--resolve=true", "--schema-dir", "./schemas", "--project", "corp-prod", "--config", cfgPath, "--fail-on", "warning"}, resolvableClean...)...)
		assert.Equal(t, 0, resBatch.exitCode, "resolvable compliant/examples batch failed: stdout=%s stderr=%s", resBatch.stdout, resBatch.stderr)

		// Files with go-googlesql builtin/catalog semantic limitations must still emit 0 non-semantic lint warnings/errors.
		semanticOnlyFiles := []string{
			"compliant/cf_16_bounded_ai_inference.sql",
			"compliant/cf_17_ml_scaler_with_over.sql",
			"compliant/cf_18_ml_transform_clause.sql",
			"compliant/cf_19_ml_entity_features_at_time.sql",
			"compliant/cf_20_temp_table_ai_embed.sql",
			"compliant/cf_21_gql_bounded_acyclic.sql",
			"compliant/cf_22_gql_scalar_element_return.sql",
			"compliant/cf_23_gql_is_null.sql",
		}
		for _, rel := range semanticOnlyFiles {
			for _, f := range tier4FindingsForFile(allFindings, rel) {
				if (f.Severity == "warning" || f.Severity == "error") && f.Code != "semantic" {
					t.Errorf("unexpected non-semantic %s (%s) in %s: %s", f.Code, f.Severity, rel, f.Message)
				}
			}
		}
		// ddl_and_dml_patterns.sql creates partitioned/clustered tables via CREATE OR REPLACE TABLE
		// and queries them later in the same script; verify only expected BQP002/BQP003 findings
		// fire on those queries (zero BQP001 on CLONE/SNAPSHOT/MV/INDEX/INSERT/TRUNCATE).
		for _, f := range tier4FindingsForFile(allFindings, "examples/ddl_and_dml_patterns.sql") {
			if (f.Severity == "warning" || f.Severity == "error") && f.Code != "BQP002" && f.Code != "BQP003" {
				t.Errorf("unexpected %s (%s) in examples/ddl_and_dml_patterns.sql: %s", f.Code, f.Severity, f.Message)
			}
		}
		// The corpus file is valid, so it emits no semantic finding. A copy
		// that ends with a statement the analyzer rejects proves that a
		// "-- bqfmt: skip" file is still analyzed under --resolve=true.
		assert.Empty(t, tier4FindByCode(tier4FindingsForFile(allFindings, "examples/ddl_and_dml_patterns.sql"), "semantic"))
		for _, f := range exampleFiles {
			if f.Name == "ddl_and_dml_patterns.sql" {
				writeFile(t, filepath.Join(ws, "probe", f.Name), f.Content+"\nSELECT 1 + TRUE AS bad_sum;\n")
			}
		}
		resProbe := runCLI(t, bin, ws, env.env, "", "--resolve=true", "--schema-dir", "./schemas", "--project", "corp-prod", "--config", cfgPath, "--format", "json", "probe")
		probeSemantic := tier4FindByCode(parseJSONFindings(t, resProbe.stdout), "semantic")
		require.Len(t, probeSemantic, 1, "ddl_and_dml_patterns.sql must be scanned under --resolve=true despite -- bqfmt: skip")
		assert.Contains(t, probeSemantic[0].Message, "operator +")

		for _, f := range tier4FindingsForFile(allFindings, "examples/scorecard_metrics.sql") {
			if (f.Severity == "warning" || f.Severity == "error") && f.Code != "semantic" && f.Code != "BQC008" {
				t.Errorf("unexpected %s (%s) in scorecard_metrics.sql: %s", f.Code, f.Severity, f.Message)
			}
		}

		// Layering schemas_strict/ on top turns unpartitioned order_fact into partitioned, triggering BQP002 on cf_04.
		wsStrict := t.TempDir()
		tier4LayerCorpusSchemas(t, wsStrict, true)
		writeFile(t, filepath.Join(wsStrict, "dot_bqfmt.toml"), dotCfg)
		for _, f := range compliantFiles {
			if f.Name == "cf_04_qualify_dedup.sql" {
				writeFile(t, filepath.Join(wsStrict, "cf_04_qualify_dedup.sql"), f.Content)
			}
		}
		resStrictCF04 := runCLI(t, bin, wsStrict, env.env, "", "--resolve=true", "--schema-dir", "./schemas", "--project", "corp-prod", "--config", "dot_bqfmt.toml", "--format", "json", "cf_04_qualify_dedup.sql")
		assert.Equal(t, 1, resStrictCF04.exitCode, "stderr: %s", resStrictCF04.stderr)
		assert.True(t, tier4HasCode(parseJSONFindings(t, resStrictCF04.stdout), "BQP002"))
	})
}

// T4-2: bigquery-googlesql anti-pattern detection corpus (all 27 ap_00..ap_26 files across DEFAULT, --resolve=true, strict schemas, and --select ALL).
func TestTier4_02_BigQueryCorpusAntiPatternDetection(t *testing.T) {
	t.Parallel()

	antiFiles := loadCorpusFiles(t, "anti_patterns")
	require.Len(t, antiFiles, 27)

	dotCfgBytes, err := os.ReadFile(filepath.Join(corpusDir(t), "dot_bqfmt.toml"))
	require.NoError(t, err)
	dotCfg := string(dotCfgBytes)

	fileByPrefix := make(map[string]corpusFile, len(antiFiles))
	for _, f := range antiFiles {
		prefix := f.Name[:5]
		fileByPrefix[prefix] = f
	}

	skipMarkedAPs := []string{"ap_15", "ap_18", "ap_19", "ap_20", "ap_21", "ap_22", "ap_23"}
	for _, p := range skipMarkedAPs {
		assert.Contains(t, fileByPrefix[p].Content, "-- bqfmt: skip", "expected -- bqfmt: skip in %s", fileByPrefix[p].Name)
	}

	t.Run("default_resolve_false", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		writeFile(t, filepath.Join(ws, "dot_bqfmt.toml"), dotCfg)
		for _, f := range antiFiles {
			writeFile(t, filepath.Join(ws, "anti_patterns", f.Name), f.Content)
		}

		res := runCLI(t, bin, ws, env.env, "", "--config", "dot_bqfmt.toml", "--format", "json", "anti_patterns")
		assert.Equal(t, 1, res.exitCode, "stderr: %s", res.stderr)
		all := parseJSONFindings(t, res.stdout)

		expectedCodes := map[string][]string{
			"ap_00": {"BQP009"},
			"ap_01": {"BQP004"},
			"ap_03": {"BQP006"},
			"ap_04": {"BQP009"},
			"ap_05": {"BQP008"},
			"ap_06": {"BQP010"},
			"ap_09": {"BQC001"},
			"ap_10": {"BQC002"},
			"ap_12": {"BQP015"},
			"ap_13": {"BQC004"},
			"ap_14": {"BQC003"},
			"ap_15": {"BQM002"},
			"ap_16": {"BQM001"},
			"ap_19": {"BQM003"},
			"ap_20": {"BQG001"},
			"ap_21": {"BQG003"},
			"ap_22": {"CV05"},
			"ap_23": {"BQG002"},
		}
		for prefix, codes := range expectedCodes {
			ff := tier4FindingsForFile(all, fileByPrefix[prefix].Name)
			for _, code := range codes {
				assert.True(t, tier4HasCode(ff, code), "expected %s in %s, got %+v", code, fileByPrefix[prefix].Name, ff)
			}
		}

		// Severity & false-positive checks under --resolve=false.
		ap05BQP8 := tier4FindByCode(tier4FindingsForFile(all, fileByPrefix["ap_05"].Name), "BQP008")
		require.NotEmpty(t, ap05BQP8)
		assert.Equal(t, "info", ap05BQP8[0].Severity)

		assert.False(t, tier4HasCode(tier4FindingsForFile(all, fileByPrefix["ap_10"].Name), "AM08"))

		for _, tc := range []struct {
			prefix string
			code   string
		}{
			{"ap_12", "BQP015"},
			{"ap_14", "BQC003"},
			{"ap_15", "BQM002"},
			{"ap_16", "BQM001"},
			{"ap_19", "BQM003"},
			{"ap_20", "BQG001"},
			{"ap_21", "BQG003"},
			{"ap_22", "CV05"},
		} {
			matches := tier4FindByCode(tier4FindingsForFile(all, fileByPrefix[tc.prefix].Name), tc.code)
			require.NotEmpty(t, matches, "expected %s in %s", tc.code, tc.prefix)
			assert.Equal(t, "error", matches[0].Severity, "%s in %s must be error", tc.code, tc.prefix)
		}

		for _, gqlPrefix := range []string{"ap_20", "ap_21", "ap_22"} {
			assert.False(t, tier4HasCode(tier4FindingsForFile(all, fileByPrefix[gqlPrefix].Name), "BQP004"), "%s must not trigger BQP004", gqlPrefix)
		}

		ap23 := tier4FindingsForFile(all, fileByPrefix["ap_23"].Name)
		assert.False(t, tier4HasCode(ap23, "syntax"), "ap_23 must parse cleanly")

		ap11 := tier4FindingsForFile(all, fileByPrefix["ap_11"].Name)
		assert.False(t, tier4HasCode(ap11, "syntax"))
		assert.Empty(t, ap11, "ap_11 is conceptual PK fan-out with no matching default-on rule")
	})

	t.Run("resolve_true_base_and_strict_schemas", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)

		wsBase := t.TempDir()
		tier4LayerCorpusSchemas(t, wsBase, false)
		writeFile(t, filepath.Join(wsBase, "dot_bqfmt.toml"), dotCfg)
		for _, f := range antiFiles {
			writeFile(t, filepath.Join(wsBase, "anti_patterns", f.Name), f.Content)
		}

		resBase := runCLI(t, bin, wsBase, env.env, "", "--resolve=true", "--schema-dir", "./schemas", "--project", "corp-prod", "--config", "dot_bqfmt.toml", "--format", "json", "anti_patterns")
		assert.Equal(t, 1, resBase.exitCode, "stderr: %s", resBase.stderr)
		baseFindings := parseJSONFindings(t, resBase.stdout)

		ap02 := tier4FindingsForFile(baseFindings, fileByPrefix["ap_02"].Name)
		bqp5 := tier4FindByCode(ap02, "BQP005")
		require.NotEmpty(t, bqp5)
		assert.Equal(t, "error", bqp5[0].Severity)
		assert.False(t, tier4HasCode(ap02, "BQP004"))

		assert.True(t, tier4HasCode(tier4FindingsForFile(baseFindings, fileByPrefix["ap_03"].Name), "BQP002"))
		assert.True(t, tier4HasCode(tier4FindingsForFile(baseFindings, fileByPrefix["ap_09"].Name), "BQC001"))
		assert.True(t, tier4HasCode(tier4FindingsForFile(baseFindings, fileByPrefix["ap_18"].Name), "BQP002"))
		assert.True(t, tier4HasCode(tier4FindingsForFile(baseFindings, fileByPrefix["ap_23"].Name), "semantic"))

		ap11 := tier4FindingsForFile(baseFindings, fileByPrefix["ap_11"].Name)
		assert.False(t, tier4HasCode(ap11, "syntax"))
		for _, f := range ap11 {
			assert.NotEqual(t, "warning", f.Severity)
			assert.NotEqual(t, "error", f.Severity)
		}

		// Layer schemas_strict/ for partitioned order_fact enforcement on ap_00, ap_04, ap_06, ap_08, ap_11, ap_12.
		// (ap_12 updates order_fact inside FOR ... IN, whose cursor row_rec is typed from the loop query.)
		wsStrict := t.TempDir()
		tier4LayerCorpusSchemas(t, wsStrict, true)
		writeFile(t, filepath.Join(wsStrict, "dot_bqfmt.toml"), dotCfg)
		strictTargets := make([]string, 0, 6)
		for _, p := range []string{"ap_00", "ap_04", "ap_06", "ap_08", "ap_11", "ap_12"} {
			rel := filepath.ToSlash(filepath.Join("anti_patterns", fileByPrefix[p].Name))
			writeFile(t, filepath.Join(wsStrict, rel), fileByPrefix[p].Content)
			strictTargets = append(strictTargets, rel)
		}

		resStrict := runCLI(t, bin, wsStrict, env.env, "", append([]string{"--resolve=true", "--schema-dir", "./schemas", "--project", "corp-prod", "--config", "dot_bqfmt.toml", "--format", "json"}, strictTargets...)...)
		assert.Equal(t, 1, resStrict.exitCode, "stderr: %s", resStrict.stderr)
		strictFindings := parseJSONFindings(t, resStrict.stdout)
		for _, p := range []string{"ap_00", "ap_04", "ap_06", "ap_08", "ap_11"} {
			assert.True(t, tier4HasCode(tier4FindingsForFile(strictFindings, fileByPrefix[p].Name), "BQP002"), "expected BQP002 under schemas_strict for %s", p)
		}
		ap12Strict := tier4FindingsForFile(strictFindings, fileByPrefix["ap_12"].Name)
		assert.True(t, tier4HasCode(ap12Strict, "BQP015"), "expected BQP015 under schemas_strict for ap_12")
		assert.True(t, tier4HasCode(ap12Strict, "BQP002"), "expected BQP002 under schemas_strict for ap_12")
		assert.False(t, tier4HasCode(ap12Strict, "semantic"), "the FOR-loop cursor in ap_12 must resolve")
		assert.False(t, tier4HasCode(ap12Strict, "RF01"), "the FOR-loop cursor in ap_12 is a valid qualifier")
	})

	t.Run("opt_in_select_all", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		tier4LayerCorpusSchemas(t, ws, false)
		writeFile(t, filepath.Join(ws, "dot_bqfmt.toml"), dotCfg)
		for _, p := range []string{"ap_07", "ap_08", "ap_17", "ap_24", "ap_25", "ap_26"} {
			writeFile(t, filepath.Join(ws, "anti_patterns", fileByPrefix[p].Name), fileByPrefix[p].Content)
		}

		resAP07 := runCLI(t, bin, ws, env.env, "", "--resolve=true", "--schema-dir", "./schemas", "--project", "corp-prod", "--config", "dot_bqfmt.toml", "--select", "ALL", "--fail-on", "info", "--format", "json", filepath.Join("anti_patterns", fileByPrefix["ap_07"].Name))
		assert.Equal(t, 1, resAP07.exitCode, "stderr: %s", resAP07.stderr)
		assert.True(t, tier4HasCode(parseJSONFindings(t, resAP07.stdout), "BQP011"))

		resRest := runCLI(t, bin, ws, env.env, "", "--config", "dot_bqfmt.toml", "--select", "ALL", "--fail-on", "info", "--format", "json",
			filepath.Join("anti_patterns", fileByPrefix["ap_08"].Name),
			filepath.Join("anti_patterns", fileByPrefix["ap_17"].Name),
			filepath.Join("anti_patterns", fileByPrefix["ap_24"].Name),
			filepath.Join("anti_patterns", fileByPrefix["ap_25"].Name),
			filepath.Join("anti_patterns", fileByPrefix["ap_26"].Name),
		)
		assert.Equal(t, 1, resRest.exitCode, "stderr: %s", resRest.stderr)
		restFindings := parseJSONFindings(t, resRest.stdout)

		ap08 := tier4FindingsForFile(restFindings, fileByPrefix["ap_08"].Name)
		assert.True(t, tier4HasCode(ap08, "BQC014"))
		assert.True(t, tier4HasCode(ap08, "BQC006"))

		ap17 := tier4FindingsForFile(restFindings, fileByPrefix["ap_17"].Name)
		assert.True(t, tier4HasCode(ap17, "BQM004"))
		assert.False(t, tier4HasCode(ap17, "BQP004"))

		assert.True(t, tier4HasCode(tier4FindingsForFile(restFindings, fileByPrefix["ap_24"].Name), "ST05"))
		assert.True(t, tier4HasCode(tier4FindingsForFile(restFindings, fileByPrefix["ap_25"].Name), "BQI006"))
		assert.True(t, tier4HasCode(tier4FindingsForFile(restFindings, fileByPrefix["ap_26"].Name), "BQI005"))
	})
}

// T4-3: CI pipeline simulation (--diff, --fix --show-fixes with format_after_fix="auto", SARIF 2.1.0, GitHub, GitLab, --fail-on).
func TestTier4_03_CIPipelineAutofixAndReporters(t *testing.T) {
	t.Parallel()

	t.Run("diff_and_fix_format_after_fix_auto", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		fmtBin := requireBqfmt(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		writeFile(t, filepath.Join(ws, ".bqlang", "config.toml"), "[lint]\nformat_after_fix = \"auto\"\n")

		fmtRes := runCLI(t, fmtBin, ws, env.env, "SELECT COUNT(1) AS cnt, user_id AS user_id FROM users\n")
		require.Equal(t, 0, fmtRes.exitCode, "stderr: %s", fmtRes.stderr)

		autoPath := filepath.Join(ws, "auto_clean.sql")
		autoOrig := fmtRes.stdout
		writeFile(t, autoPath, autoOrig)
		require.Equal(t, 0, runCLI(t, fmtBin, ws, env.env, "", "--check", "auto_clean.sql").exitCode)

		dirtyPath := filepath.Join(ws, "dirty.sql")
		dirtyOrig := "select   count(1) as cnt   from   users\n"
		writeFile(t, dirtyPath, dirtyOrig)

		resDiff := runCLI(t, bin, ws, env.env, "", "--diff", "auto_clean.sql", "dirty.sql")
		assert.Equal(t, 1, resDiff.exitCode, "stderr: %s", resDiff.stderr)
		assert.Contains(t, resDiff.stdout, "COUNT(*)")

		autoAfterDiff, err := os.ReadFile(autoPath)
		require.NoError(t, err)
		dirtyAfterDiff, err := os.ReadFile(dirtyPath)
		require.NoError(t, err)
		assert.Equal(t, autoOrig, string(autoAfterDiff))
		assert.Equal(t, dirtyOrig, string(dirtyAfterDiff))

		resFix := runCLI(t, bin, ws, env.env, "", "--fix", "--show-fixes", "auto_clean.sql", "dirty.sql")
		assert.Equal(t, 0, resFix.exitCode, "stderr: %s", resFix.stderr)
		fixOut := resFix.stdout + resFix.stderr
		assert.Contains(t, fixOut, "CV04")
		assert.Contains(t, fixOut, "AL09")

		assert.Equal(t, 0, runCLI(t, fmtBin, ws, env.env, "", "--check", "auto_clean.sql").exitCode)
		autoAfterFix, err := os.ReadFile(autoPath)
		require.NoError(t, err)
		assert.Contains(t, string(autoAfterFix), "COUNT(*)")
		assert.NotContains(t, string(autoAfterFix), "AS user_id")

		dirtyAfterFix, err := os.ReadFile(dirtyPath)
		require.NoError(t, err)
		assert.Contains(t, string(dirtyAfterFix), "select   ")
		assert.Contains(t, strings.ToUpper(string(dirtyAfterFix)), "COUNT(*)")
	})

	t.Run("sarif_github_gitlab_and_fail_on_gating", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		writeFile(t, filepath.Join(ws, "hint.sql"), "SELECT COUNT(DISTINCT user_id) AS u FROM users\n")
		// info.sql needs a default-on info-severity rule. The draft used an
		// unaliased expression, but AL03 defaults to warning in the registry,
		// so BQI002 (prefer-countif, info) provides the info finding instead.
		writeFile(t, filepath.Join(ws, "info.sql"), "SELECT COUNT(CASE WHEN country = 'BR' THEN 1 END) AS c FROM users\n")
		writeFile(t, filepath.Join(ws, "warn.sql"), "SELECT COUNT(1) AS cnt FROM users\n")
		writeFile(t, filepath.Join(ws, "err.sql"), "SELECT user_id FROM users WHERE country = NULL\n")

		targets := []string{"hint.sql", "info.sql", "warn.sql", "err.sql"}

		resSARIF := runCLI(t, bin, ws, env.env, "", append([]string{"--select", "DEFAULT,BQP013", "--format", "sarif"}, targets...)...)
		assert.Equal(t, 1, resSARIF.exitCode, "stderr: %s", resSARIF.stderr)
		rep := parseSARIFReport(t, resSARIF.stdout)
		assert.Contains(t, rep.Schema, "sarif-2.1.0")
		assert.Equal(t, "2.1.0", rep.Version)
		assert.Equal(t, "bqlint", rep.Runs[0].Tool.Driver.Name)
		assert.NotEmpty(t, rep.Runs[0].Tool.Driver.Rules)
		assert.GreaterOrEqual(t, len(rep.Runs[0].Results), 4)
		for _, r := range rep.Runs[0].Results {
			require.NotEmpty(t, r.Locations)
			require.NotNil(t, r.Locations[0].PhysicalLocation)
			require.NotNil(t, r.Locations[0].PhysicalLocation.Region)
			assert.Positive(t, r.Locations[0].PhysicalLocation.Region.StartLine)
		}

		resGH := runCLI(t, bin, ws, env.env, "", append([]string{"--select", "DEFAULT,BQP013", "--format", "github"}, targets...)...)
		assert.Equal(t, 1, resGH.exitCode, "stderr: %s", resGH.stderr)
		anns := parseGitHubAnnotations(t, resGH.stdout)
		var sawGHErr, sawGHWarn, sawGHNotice bool
		for _, ann := range anns {
			if ann.Level == "error" && strings.Contains(ann.Title, "CV05") {
				sawGHErr = true
			}
			if ann.Level == "warning" && strings.Contains(ann.Title, "CV04") {
				sawGHWarn = true
			}
			if ann.Level == "notice" {
				sawGHNotice = true
			}
		}
		assert.True(t, sawGHErr)
		assert.True(t, sawGHWarn)
		assert.True(t, sawGHNotice)

		resGL := runCLI(t, bin, ws, env.env, "", append([]string{"--select", "DEFAULT,BQP013", "--format", "gitlab"}, targets...)...)
		assert.Equal(t, 1, resGL.exitCode, "stderr: %s", resGL.stderr)
		issues := parseGitLabReport(t, resGL.stdout)
		assert.GreaterOrEqual(t, len(issues), 4)
		for _, iss := range issues {
			assert.NotEmpty(t, iss.CheckName)
			assert.NotEmpty(t, iss.Fingerprint)
			assert.NotEmpty(t, iss.Severity)
			assert.NotEmpty(t, iss.Location.Path)
			assert.Positive(t, iss.Location.Lines.Begin)
		}

		// --fail-on threshold checks across hint, info, warning, error, plus "warn" rejection.
		assert.Equal(t, 1, runCLI(t, bin, ws, env.env, "", "--select", "DEFAULT,BQP013", "--fail-on", "hint", "hint.sql").exitCode)
		assert.Equal(t, 0, runCLI(t, bin, ws, env.env, "", "--select", "DEFAULT,BQP013", "--fail-on", "info", "hint.sql").exitCode)
		assert.Equal(t, 1, runCLI(t, bin, ws, env.env, "", "--fail-on", "info", "info.sql").exitCode)
		assert.Equal(t, 0, runCLI(t, bin, ws, env.env, "", "--fail-on", "warning", "info.sql").exitCode)
		assert.Equal(t, 1, runCLI(t, bin, ws, env.env, "", "--fail-on", "warning", "warn.sql").exitCode)
		assert.Equal(t, 0, runCLI(t, bin, ws, env.env, "", "--fail-on", "error", "warn.sql").exitCode)
		assert.Equal(t, 1, runCLI(t, bin, ws, env.env, "", "--fail-on", "error", "err.sql").exitCode)

		resWarnAlias := runCLI(t, bin, ws, env.env, "", "--fail-on", "warn", "warn.sql")
		assert.Equal(t, 2, resWarnAlias.exitCode)
		assert.NotEmpty(t, resWarnAlias.stderr)
	})
}

// T4-4: Multi-dialect (.sql.j2, Pipe |>, GQL GRAPH_TABLE, BQML) + .bqlang/config.toml extends hierarchy + .gitignore negation + per_file_ignores + BQN001-BQN004.
func TestTier4_04_MultiDialectWorkspaceAndNamingPack(t *testing.T) {
	t.Parallel()

	bin := requireBqlint(t)
	env := newIsolatedEnv(t)
	ws := t.TempDir()

	writeFile(t, filepath.Join(ws, ".gitignore"), "ignored_gen/*\n!ignored_gen/keep.sql\n")
	// The child config inherits the root one through extends: since the
	// .bqlang/config.toml migration the nearest file decides and the implicit
	// ancestor [lint] cascade this case was drafted against is gone
	// (docs/config.md sections 4 and 7).
	writeFile(t, filepath.Join(ws, ".bqlang", "config.toml"), strings.Join([]string{
		"[lint]",
		`extend_select = ["BQN"]`,
		`exclude = ["vendor/**"]`,
		"",
		"[lint.per_file_ignores]",
		`"staging/**/*.sql" = ["BQP004"]`,
		"",
		"[lint.rules.bqn]",
		`exempt_columns = ["legacy_col"]`,
	}, "\n")+"\n")
	writeFile(t, filepath.Join(ws, "sub", ".bqlang", "config.toml"), "extends = \"..\"\n\n[lint]\nextend_ignore = [\"CV04\"]\n")

	writeFile(t, filepath.Join(ws, "vendor", "ignored.sql"), "SELECT COUNT(1) AS cnt FROM users\n")
	writeFile(t, filepath.Join(ws, "ignored_gen", "drop.sql"), "SELECT COUNT(1) AS cnt FROM users\n")
	writeFile(t, filepath.Join(ws, "ignored_gen", "keep.sql"), "SELECT COUNT(1) AS cnt FROM users\n")
	writeFile(t, filepath.Join(ws, "staging", "stg_orders.sql"), "SELECT * FROM orders\n")
	writeFile(t, filepath.Join(ws, "sub", "child_ok.sql"), "SELECT COUNT(1) AS cnt FROM users\n")
	writeFile(t, filepath.Join(ws, "sub", "child_bad.sql"), "CREATE TABLE p.ecom_sales_04_anl.orders_bad (order_id INT64);\n")

	writeFile(t, filepath.Join(ws, "models", "fct_users.sql.j2"), strings.Join([]string{
		"SELECT user_id,",
		"       COUNT(1) AS cnt",
		"  FROM {{ref('users')}}",
		"{% if is_incremental() %}",
		" WHERE user_id > 0",
		"{% endif %}",
	}, "\n")+"\n")
	writeFile(t, filepath.Join(ws, "pipelines", "pipe_events.sql"), strings.Join([]string{
		"FROM users",
		"|> WHERE country = NULL",
		"|> SELECT *, UPPER(country) AS c_up",
	}, "\n")+"\n")
	writeFile(t, filepath.Join(ws, "graph", "network.sql"), "SELECT * FROM GRAPH_TABLE (g MATCH (a:Account)-[e:Transfers]->*(b:Account) WHERE a.tier = NULL RETURN a)\n")
	writeFile(t, filepath.Join(ws, "ml", "train_model.sql"), strings.Join([]string{
		"CREATE OR REPLACE MODEL my_proj.ecom_sales_06_trn.churn_mdl",
		"TRANSFORM (",
		"  ML.STANDARD_SCALER(amount_amt) AS scaled_amount_val,",
		"  is_churned_ind",
		")",
		"OPTIONS (",
		"  model_type = 'LOGISTIC_REG',",
		"  input_label_cols = ['is_churned_ind']",
		")",
		"AS (",
		"  SELECT amount_amt, is_churned_ind",
		"  FROM my_proj.ecom_sales_04_anl.order_fact",
		")",
	}, "\n")+"\n")
	writeFile(t, filepath.Join(ws, "ddl", "bad_naming.sql"), strings.Join([]string{
		"CREATE SCHEMA my_proj.bad_dataset;",
		"CREATE TABLE my_proj.ecom_sales_04_anl.orders_bad (order_id INT64, legacy_col STRING, bad_col STRING, created_dt TIMESTAMP);",
	}, "\n")+"\n")
	writeFile(t, filepath.Join(ws, "ddl", "clean_naming.sql"), strings.Join([]string{
		"CREATE SCHEMA my_proj.ecom_sales_04_anl;",
		"CREATE TABLE my_proj.ecom_sales_04_anl.order_fact (order_id INT64, legacy_col STRING, created_dt DATE);",
	}, "\n")+"\n")

	res := runCLI(t, bin, ws, env.env, "", "--fail-on", "info", "--format", "json", ".")
	assert.Equal(t, 1, res.exitCode, "stderr: %s", res.stderr)
	findings := parseJSONFindings(t, res.stdout)

	// Excluded / gitignored / ignored-by-child checks.
	assert.Empty(t, tier4FindingsForFile(findings, "vendor/ignored.sql"))
	assert.Empty(t, tier4FindingsForFile(findings, "ignored_gen/drop.sql"))
	assert.True(t, tier4HasCode(tier4FindingsForFile(findings, "ignored_gen/keep.sql"), "CV04"))
	assert.Empty(t, tier4FindingsForFile(findings, "staging/stg_orders.sql"))
	assert.Empty(t, tier4FindingsForFile(findings, "sub/child_ok.sql"))
	assert.True(t, tier4HasCode(tier4FindingsForFile(findings, "sub/child_bad.sql"), "BQN002"))

	// Multi-dialect checks.
	j2 := tier4FindingsForFile(findings, "models/fct_users.sql.j2")
	assert.True(t, tier4HasCode(j2, "JJ01"))
	assert.True(t, tier4HasCode(j2, "CV04"))

	pipe := tier4FindingsForFile(findings, "pipelines/pipe_events.sql")
	assert.True(t, tier4HasCode(pipe, "CV05"))
	assert.True(t, tier4HasCode(pipe, "BQI009"))
	assert.False(t, tier4HasCode(pipe, "BQP004"))

	gql := tier4FindingsForFile(findings, "graph/network.sql")
	assert.True(t, tier4HasCode(gql, "BQG001"))
	assert.True(t, tier4HasCode(gql, "BQG003"))
	assert.True(t, tier4HasCode(gql, "CV05"))
	assert.False(t, tier4HasCode(gql, "BQP004"))

	ml := tier4FindingsForFile(findings, "ml/train_model.sql")
	assert.True(t, tier4HasCode(ml, "BQM001"))
	for _, code := range []string{"BQN001", "BQN002", "BQN003", "BQN004"} {
		assert.False(t, tier4HasCode(ml, code), "clean ML DDL must not trigger %s", code)
	}

	// BQN001-BQN004 positives, exempt_columns, and clean DDL.
	badDDL := tier4FindingsForFile(findings, "ddl/bad_naming.sql")
	for _, code := range []string{"BQN001", "BQN002", "BQN004"} {
		assert.True(t, tier4HasCode(badDDL, code), "expected %s in bad_naming.sql", code)
	}
	bqn3 := tier4FindByCode(badDDL, "BQN003")
	require.Len(t, bqn3, 1, "exempt_columns must suppress legacy_col while keeping bad_col")
	assert.Contains(t, bqn3[0].Message, "bad_col")

	cleanDDL := tier4FindingsForFile(findings, "ddl/clean_naming.sql")
	for _, code := range []string{"BQN001", "BQN002", "BQN003", "BQN004"} {
		assert.False(t, tier4HasCode(cleanDDL, code), "clean DDL must not trigger %s", code)
	}
}

// T4-5: Cross-surface JSON parity across bqlint --resolve=true, bqpls check, and bqpls serve publishDiagnostics.
func TestTier4_05_CrossSurfaceJSONParity(t *testing.T) {
	t.Parallel()

	lintBin := requireBqlint(t)
	plsBin := requireBqpls(t)
	env := newIsolatedEnv(t)
	ws, _ := setupStandardWorkspace(t, "")

	sql := strings.Join([]string{
		"SELECT e.tenant_id AS tenant_id,",
		"       u.country,",
		"       COUNT(1) AS cnt",
		"  FROM events AS e",
		" INNER JOIN users AS u",
		"    ON e.user_ctx.user_id = u.user_id",
		" WHERE e.event_type NOT IN ('a', NULL)",
		" GROUP BY e.tenant_id, u.country",
	}, "\n") + "\n"
	qPath := filepath.Join(ws, "q.sql")
	writeFile(t, qPath, sql)

	resLint := runCLI(t, lintBin, ws, env.env, "", "--resolve=true", "--project", "my-proj", "--dataset", "analytics", "--schema-dir", "./schemas", "--format", "json", "q.sql")
	resCheck := runCLI(t, plsBin, ws, env.env, "", "check", "--project", "my-proj", "--dataset", "analytics", "--schema-dir", "./schemas", "--format", "json", "q.sql")
	assert.Equal(t, 1, resLint.exitCode, "stderr: %s", resLint.stderr)
	assert.Equal(t, 1, resCheck.exitCode, "stderr: %s", resCheck.stderr)

	lintFindings := parseJSONFindings(t, resLint.stdout)
	checkFindings := parseJSONFindings(t, resCheck.stdout)
	assert.False(t, tier4HasCode(lintFindings, "semantic"))
	for _, code := range []string{"BQP001", "BQP003", "AL09", "CV04", "BQC010"} {
		assert.True(t, tier4HasCode(lintFindings, code), "expected canonical %s in bqlint --resolve output", code)
	}

	normLint := tier4NormalizeCLIFindings(lintFindings)
	normCheck := tier4NormalizeCLIFindings(checkFindings)
	assert.Equal(t, normLint, normCheck)

	client := startLSP(t, ws, env.env)
	defer func() { assert.Equal(t, 0, client.shutdownAndExit(t)) }()

	client.initializeWithLintCaps(t, ws, standardLSPInitOptions())
	uri := pathToURI(t, qPath)
	cursor := client.diagCursor()
	client.didOpen(t, uri, "bqlang", sql, 1)
	_, lspDiags, _ := client.waitDiagnostics317(t, uri, cursor, 10*time.Second)

	normLSP := tier4NormalizeLSPDiags(t, lspDiags)
	assert.Equal(t, normLint, normLSP)
}

// T4-6: LSP 3.17 full editing lifecycle (capabilities -> didOpen -> codeAction quickfix + noqa -> source.fixAll.bqpls + resolve -> formatting -> 0 diags).
func TestTier4_06_LSP317FullEditingLifecycle(t *testing.T) {
	t.Parallel()

	env := newIsolatedEnv(t)
	ws, _ := setupStandardWorkspace(t, "")
	client := startLSP(t, ws, env.env)
	defer func() { assert.Equal(t, 0, client.shutdownAndExit(t)) }()

	initRes := client.initializeWithLintCaps(t, ws, standardLSPInitOptions())
	caps, ok := initRes["capabilities"].(map[string]any)
	require.True(t, ok, "capabilities object required")
	caProvider, ok := caps["codeActionProvider"].(map[string]any)
	require.True(t, ok, "codeActionProvider must be object")
	assert.Equal(t, true, caProvider["resolveProvider"])

	kindsRaw, ok := caProvider["codeActionKinds"].([]any)
	require.True(t, ok)
	kinds := make([]string, 0, len(kindsRaw))
	for _, k := range kindsRaw {
		if s, sOK := k.(string); sOK {
			kinds = append(kinds, s)
		}
	}
	assert.Contains(t, kinds, "quickfix")
	assert.Contains(t, kinds, "source.fixAll")
	assert.Contains(t, kinds, "source.fixAll.bqpls")

	sqlV1 := "select count(1) as cnt, user_id as user_id from users where country = NULL group by user_id\n"
	uri := pathToURI(t, filepath.Join(ws, "q.sql"))
	cursor1 := client.diagCursor()
	client.didOpen(t, uri, "bqlang", sqlV1, 1)
	_, diagsV1, _ := client.waitDiagnostics317(t, uri, cursor1, 10*time.Second)
	require.NotEmpty(t, diagsV1)

	seenRules := make(map[string]bool)
	for _, d := range diagsV1 {
		code, ok := d.Code.(string)
		require.True(t, ok, "expected string diagnostic code, got %T", d.Code)
		if code == "semantic" || code == "syntax" {
			continue
		}
		require.NotNil(t, d.CodeDescription)
		assert.NotEmpty(t, d.CodeDescription.Href)
		require.NotEmpty(t, d.Data)

		var data lspDiagnosticFixData
		require.NoError(t, json.Unmarshal(d.Data, &data))
		assert.Equal(t, 1, data.Version)
		assert.Equal(t, code, data.RuleCode)

		if code == "AL09" {
			assert.Contains(t, d.Tags, diagTagUnnecessary)
		}
		seenRules[code] = true
	}
	assert.True(t, seenRules["CV04"], "expected CV04 diagnostic with CodeDescription and Data")
	assert.True(t, seenRules["AL09"], "expected AL09 diagnostic with diagTagUnnecessary, CodeDescription, and Data")
	assert.True(t, seenRules["CV05"], "expected CV05 diagnostic with CodeDescription and Data")

	rng1 := lspRange{Start: lspPosition{Line: 0, Character: 0}, End: lspPosition{Line: 0, Character: len(sqlV1) - 1}}
	quickActions, qaErr := client.codeAction(t, uri, rng1, diagsV1, "quickfix")
	require.Nil(t, qaErr)
	require.NotEmpty(t, quickActions)

	var sawNoqa bool
	var cv05Action *lspCodeAction
	for i := range quickActions {
		act := quickActions[i]
		if strings.Contains(act.Title, "noqa") || strings.Contains(act.Title, "Disable") {
			sawNoqa = true
			continue
		}
		for _, d := range act.Diagnostics {
			if d.Code == "CV05" {
				assert.False(t, act.IsPreferred, "unsafe CV05 fix must not be isPreferred")
				copied := act
				cv05Action = &copied
			}
		}
	}
	assert.True(t, sawNoqa, "expected noqa/Disable code action")
	require.NotNil(t, cv05Action, "expected CV05 quickfix code action")

	if cv05Action.Edit == nil {
		resolved, resErr := client.resolveCodeAction(t, *cv05Action)
		require.Nil(t, resErr)
		cv05Action = &resolved
	}
	require.NotNil(t, cv05Action.Edit)
	sqlV2 := applyTextEdits(sqlV1, cv05Action.Edit.editsForURI(uri))
	assert.Contains(t, strings.ToUpper(sqlV2), "IS NULL")

	cursor2 := client.diagCursor()
	client.didChange(t, uri, 2, lspContentChange{Text: sqlV2})
	_, diagsV2, _ := client.waitDiagnostics317(t, uri, cursor2, 10*time.Second)

	rng2 := lspRange{Start: lspPosition{Line: 0, Character: 0}, End: lspPosition{Line: 0, Character: len(sqlV2) - 1}}
	fixAllActions, faErr := client.codeAction(t, uri, rng2, diagsV2, "source.fixAll.bqpls")
	require.Nil(t, faErr)
	require.NotEmpty(t, fixAllActions)

	resolvedFixAll, rfaErr := client.resolveCodeAction(t, fixAllActions[0])
	require.Nil(t, rfaErr)
	require.NotNil(t, resolvedFixAll.Edit)
	sqlV3 := applyTextEdits(sqlV2, resolvedFixAll.Edit.editsForURI(uri))
	assert.Contains(t, strings.ToUpper(sqlV3), "COUNT(*)")
	assert.NotContains(t, strings.ToLower(sqlV3), "user_id as user_id")

	cursor3 := client.diagCursor()
	client.didChange(t, uri, 3, lspContentChange{Text: sqlV3})
	_, _, _ = client.waitDiagnostics317(t, uri, cursor3, 10*time.Second)

	fmtEdits, fmtErr := client.formatting(t, uri, 2, true)
	require.Nil(t, fmtErr)
	require.NotEmpty(t, fmtEdits)
	sqlV4 := applyTextEdits(sqlV3, fmtEdits)
	assert.Equal(t, "SELECT COUNT(*) AS cnt, user_id\n  FROM users\n WHERE country IS NULL\n GROUP BY user_id\n", sqlV4)

	cursor4 := client.diagCursor()
	client.didChange(t, uri, 4, lspContentChange{Text: sqlV4})
	_, diagsV4, _ := client.waitDiagnostics317(t, uri, cursor4, 10*time.Second)
	assert.Empty(t, diagsV4)

	secondFmtEdits, secondFmtErr := client.formatting(t, uri, 2, true)
	require.Nil(t, secondFmtErr)
	assert.Empty(t, secondFmtEdits)
}

// T4-7: Warm/cold lint_cache.db pipeline with schema catalog evolution and bqlint clean (preserving cache.db).
func TestTier4_07_WarmColdLintCacheAndSchemaEvolution(t *testing.T) {
	t.Parallel()

	bin := requireBqlint(t)
	env := newIsolatedEnv(t)
	ws := t.TempDir()
	cacheDir := filepath.Join(env.xdgCache, "bqpls")
	writeDiskCacheTable(t, cacheDir, standardEventsSchema(), time.Now())
	require.True(t, catalogCacheExists(cacheDir))

	ordersSpec := schemaTableSpec{
		Kind: "bigquery#table",
		ID:   "my-proj:analytics.orders",
		TableReference: schemaTableRef{
			ProjectID: "my-proj",
			DatasetID: "analytics",
			TableID:   "orders",
		},
		Type: "TABLE",
		Schema: schemaTableSchema{
			Fields: []schemaFieldSpec{
				{Name: "order_id", Type: "INT64", Mode: "REQUIRED"},
				{Name: "tenant_id", Type: "STRING", Mode: "REQUIRED"},
				{Name: "status", Type: "STRING", Mode: "NULLABLE"},
				{Name: "order_dt", Type: "DATE", Mode: "REQUIRED"},
			},
		},
	}
	ordersPath := filepath.Join(ws, "schemas", "my-proj.analytics.orders.json")
	writeSchemaTableJSON(t, ordersPath, ordersSpec)
	writeSchemaTableJSON(t, filepath.Join(ws, "schemas", "my-proj.analytics.users.json"), usersSchema())

	writeFile(t, filepath.Join(ws, "affected.sql"), "SELECT order_id FROM orders\n")
	writeFile(t, filepath.Join(ws, "untouched.sql"), "SELECT user_id FROM users\n")

	// Cold run populates lint_cache.db alongside cache.db.
	resCold := runCLI(t, bin, ws, env.env, "", "--resolve=true", "--schema-dir", "./schemas", "--project", "my-proj", "--dataset", "analytics", "--format", "json", "affected.sql", "untouched.sql")
	assert.Equal(t, 0, resCold.exitCode, "stderr: %s", resCold.stderr)
	assert.Empty(t, parseJSONFindings(t, resCold.stdout))
	assert.True(t, lintCacheExists(cacheDir))
	assert.True(t, catalogCacheExists(cacheDir))

	statsCold := inspectLintCacheDB(t, cacheDir)
	assert.Contains(t, statsCold.Tables, "lint_file_cache")
	require.Equal(t, 2, statsCold.EntryCount)

	// Warm re-run preserves hashes.
	resWarm := runCLI(t, bin, ws, env.env, "", "--resolve=true", "--schema-dir", "./schemas", "--project", "my-proj", "--dataset", "analytics", "--format", "json", "affected.sql", "untouched.sql")
	assert.Equal(t, 0, resWarm.exitCode, "stderr: %s", resWarm.stderr)
	assert.Empty(t, parseJSONFindings(t, resWarm.stdout))
	statsWarm := inspectLintCacheDB(t, cacheDir)
	assert.Equal(t, 2, statsWarm.EntryCount)

	sortHashes := func(in [][]byte) [][]byte {
		cp := slices.Clone(in)
		slices.SortFunc(cp, bytes.Compare)
		return cp
	}
	coldSorted := sortHashes(statsCold.SchemaHashes)
	warmSorted := sortHashes(statsWarm.SchemaHashes)
	require.Len(t, warmSorted, 2)
	for i := range coldSorted {
		assert.Equal(t, coldSorted[i], warmSorted[i])
	}

	// Evolve orders.json (partitioning + clustering): invalidates affected.sql while untouched.sql keeps cached hash & 0 findings.
	ordersSpec.TimePartitioning = &schemaTimePartitioning{Type: "DAY", Field: "order_dt"}
	ordersSpec.Clustering = &schemaClustering{Fields: []string{"tenant_id", "status"}}
	writeSchemaTableJSON(t, ordersPath, ordersSpec)

	resEvolved := runCLI(t, bin, ws, env.env, "", "--resolve=true", "--schema-dir", "./schemas", "--project", "my-proj", "--dataset", "analytics", "--format", "json", "affected.sql", "untouched.sql")
	assert.Equal(t, 1, resEvolved.exitCode, "stderr: %s", resEvolved.stderr)
	evolvedFindings := parseJSONFindings(t, resEvolved.stdout)
	affectedF := tier4FindingsForFile(evolvedFindings, "affected.sql")
	assert.True(t, tier4HasCode(affectedF, "BQP002"))
	assert.True(t, tier4HasCode(affectedF, "BQP003"))
	assert.Empty(t, tier4FindingsForFile(evolvedFindings, "untouched.sql"))

	statsEvolved := inspectLintCacheDB(t, cacheDir)
	assert.Equal(t, 2, statsEvolved.EntryCount)
	evolvedSorted := sortHashes(statsEvolved.SchemaHashes)
	var preservedCount int
	for _, eh := range evolvedSorted {
		if slices.ContainsFunc(coldSorted, func(ch []byte) bool { return bytes.Equal(ch, eh) }) {
			preservedCount++
		}
	}
	assert.Equal(t, 1, preservedCount, "exactly one file (untouched.sql) should keep its cached schema_hash")

	// bqlint clean removes lint_cache.db while preserving cache.db.
	resClean := runCLI(t, bin, ws, env.env, "", "clean")
	assert.Equal(t, 0, resClean.exitCode, "stderr: %s", resClean.stderr)
	assert.False(t, lintCacheExists(cacheDir))
	assert.True(t, catalogCacheExists(cacheDir))
}

// T4-8: Legacy onboarding workflow (migrate-sqlfluff -> .bqlang/config.toml -> --add-noqa -> clean exit 0).
func TestTier4_08_LegacyOnboardingWorkflow(t *testing.T) {
	t.Parallel()

	bin := requireBqlint(t)
	env := newIsolatedEnv(t)
	ws := t.TempDir()

	writeFile(t, filepath.Join(ws, ".sqlfluff"), strings.Join([]string{
		"[sqlfluff]",
		"dialect = bigquery",
		"exclude_rules = AM09, LT01",
		"",
		"[sqlfluff:rules:convention.not_equal]",
		"preferred_not_equal_style = c_style",
	}, "\n")+"\n")

	resMig := runCLI(t, bin, ws, env.env, "", "migrate-sqlfluff", ".sqlfluff")
	assert.Equal(t, 0, resMig.exitCode, "stderr: %s", resMig.stderr)
	assert.Contains(t, resMig.stdout, "[lint]")
	assert.Contains(t, resMig.stdout, "AM09")

	cfgPath := filepath.Join(ws, ".bqlang", "config.toml")
	writeFile(t, cfgPath, resMig.stdout)

	legacyPath := filepath.Join(ws, "legacy.sql")
	writeFile(t, legacyPath, strings.Join([]string{
		"SELECT user_id FROM users LIMIT 5 OFFSET 1;",
		"SELECT COUNT(1) AS cnt FROM users;",
	}, "\n")+"\n")

	resPre := runCLI(t, bin, ws, env.env, "", "--format", "json", "legacy.sql")
	assert.Equal(t, 1, resPre.exitCode, "stderr: %s", resPre.stderr)
	preFindings := parseJSONFindings(t, resPre.stdout)
	assert.False(t, tier4HasCode(preFindings, "AM09"))
	assert.True(t, tier4HasCode(preFindings, "CV04"))

	resNoqa := runCLI(t, bin, ws, env.env, "", "--add-noqa", "legacy.sql")
	assert.Equal(t, 0, resNoqa.exitCode, "stderr: %s", resNoqa.stderr)

	afterNoqa, err := os.ReadFile(legacyPath)
	require.NoError(t, err)
	assert.Contains(t, string(afterNoqa), "-- noqa: CV04")

	resPost := runCLI(t, bin, ws, env.env, "", "--format", "json", "legacy.sql")
	assert.Equal(t, 0, resPost.exitCode, "stderr: %s", resPost.stderr)
	assert.Empty(t, parseJSONFindings(t, resPost.stdout))
}
