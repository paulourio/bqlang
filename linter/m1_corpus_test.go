package linter_test

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/linter"
)

// loadCorpusConfig loads cfgPath directly when it uses the .bqlang/config.toml
// schema, or migrates legacy .bqfmt.toml syntax into a temp .bqlang/config.toml.
func loadCorpusConfig(t *testing.T, cfgPath string) *bqconfig.Loader {
	t.Helper()

	if loader, err := bqconfig.NewLoader(cfgPath); err == nil {
		return loader
	}

	migrated, _, err := bqconfig.MigrateLegacy(cfgPath)
	require.NoError(t, err)

	dst := bqconfig.FolderConfigPath(t.TempDir())
	require.NoError(t, os.MkdirAll(filepath.Dir(dst), 0o750))
	require.NoError(t, os.WriteFile(dst, migrated, 0o600))

	loader, err := bqconfig.NewLoader(dst)
	require.NoError(t, err)

	return loader
}

func TestM1BigQueryGoogleSQLCorpusZeroWarnings(t *testing.T) {
	t.Parallel()

	corpusRoot := filepath.Join("..", "e2e", "testdata", "bqlint_corpus")
	cfgPath := filepath.Join(corpusRoot, "dot_bqfmt.toml")

	t.Run("portable_corpus", func(t *testing.T) {
		t.Parallel()

		cfFiles, err := filepath.Glob(filepath.Join(corpusRoot, "compliant", "cf_*.sql"))
		require.NoError(t, err)
		require.Len(t, cfFiles, 27)
		sort.Strings(cfFiles)

		exFiles, err := filepath.Glob(filepath.Join(corpusRoot, "examples", "*.sql"))
		require.NoError(t, err)
		require.Len(t, exFiles, 7)
		sort.Strings(exFiles)

		loader := loadCorpusConfig(t, cfgPath)

		t.Run("resolve_false", func(t *testing.T) {
			t.Parallel()

			l, err := linter.New(
				linter.WithResolve(bqconfig.ResolveModeFalse),
				linter.WithConfigLoader(loader),
			)
			require.NoError(t, err)
			t.Cleanup(func() { _ = l.Close() })

			for _, path := range cfFiles {
				raw, readErr := os.ReadFile(path)
				require.NoError(t, readErr)

				diags, checkErr := l.Check(t.Context(), string(raw), linter.CheckOptions{Filename: path})
				require.NoError(t, checkErr, path)
				diags = dropContractFindings(filepath.Base(path), diags)
				assert.Empty(t, diags, "unexpected diagnostics in %s: %+v", path, diags)
			}

			for _, path := range exFiles {
				raw, readErr := os.ReadFile(path)
				require.NoError(t, readErr)

				diags, checkErr := l.Check(t.Context(), string(raw), linter.CheckOptions{Filename: path})
				require.NoError(t, checkErr, path)

				if filepath.Base(path) == "graph_and_gql_patterns.sql" {
					assertExpectedGraphAndGQLDiagnostics(t, diags, false)

					continue
				}

				assert.Empty(t, diags, "unexpected diagnostics in %s: %+v", path, diags)
			}
		})

		t.Run("resolve_true_base_and_strict", func(t *testing.T) {
			t.Parallel()

			baseStore := newCorpusCatalogStore(t, filepath.Join(corpusRoot, "schemas"), false, "")
			l, err := linter.New(
				linter.WithResolve(bqconfig.ResolveModeTrue),
				linter.WithStore(baseStore),
				linter.WithConfigLoader(loader),
			)
			require.NoError(t, err)
			t.Cleanup(func() { _ = l.Close() })

			semanticOnlyCF := map[string]bool{
				"cf_16_bounded_ai_inference.sql":       true,
				"cf_17_ml_scaler_with_over.sql":        true,
				"cf_18_ml_transform_clause.sql":        true,
				"cf_19_ml_entity_features_at_time.sql": true,
				"cf_20_temp_table_ai_embed.sql":        true,
				"cf_21_gql_bounded_acyclic.sql":        true,
				"cf_22_gql_scalar_element_return.sql":  true,
				"cf_23_gql_is_null.sql":                true,
				"cf_24_gql_path_length_in_return.sql":  true,
			}

			for _, path := range cfFiles {
				raw, readErr := os.ReadFile(path)
				require.NoError(t, readErr)

				diags, checkErr := l.Check(t.Context(), string(raw), linter.CheckOptions{Filename: path})
				require.NoError(t, checkErr, path)

				base := filepath.Base(path)
				diags = dropContractFindings(base, diags)
				if semanticOnlyCF[base] {
					for _, d := range diags {
						assert.Equal(t, "semantic", d.Code, "expected semantic-only diagnostic in %s, got %+v", base, d)
					}

					continue
				}

				assert.Empty(t, diags, "unexpected diagnostics under resolve=true in %s: %+v", base, diags)
			}

			for _, path := range exFiles {
				raw, readErr := os.ReadFile(path)
				require.NoError(t, readErr)

				diags, checkErr := l.Check(t.Context(), string(raw), linter.CheckOptions{Filename: path})
				require.NoError(t, checkErr, path)

				switch filepath.Base(path) {
				case "graph_and_gql_patterns.sql":
					assertExpectedGraphAndGQLDiagnostics(t, diags, true)
				case "ddl_and_dml_patterns.sql":
					assertExpectedDDLAndDMLDiagnostics(t, diags)
				default:
					assert.Empty(t, diags, "unexpected diagnostics under resolve=true in %s: %+v", path, diags)
				}
			}

			// Verify schemas_strict overlay enables BQP002 on cf_04_qualify_dedup.sql.
			strictStore := newCorpusCatalogStore(t, filepath.Join(corpusRoot, "schemas"), true, filepath.Join(corpusRoot, "schemas_strict"))
			lStrict, err := linter.New(
				linter.WithResolve(bqconfig.ResolveModeTrue),
				linter.WithStore(strictStore),
				linter.WithConfigLoader(loader),
			)
			require.NoError(t, err)
			t.Cleanup(func() { _ = lStrict.Close() })

			cf04Path := filepath.Join(corpusRoot, "compliant", "cf_04_qualify_dedup.sql")
			cf04Raw, err := os.ReadFile(cf04Path)
			require.NoError(t, err)

			cf04Diags, err := lStrict.Check(t.Context(), string(cf04Raw), linter.CheckOptions{Filename: cf04Path})
			require.NoError(t, err)
			assert.Equal(t, 1, countRuleDiags(cf04Diags, "BQP002"))
		})
	})

	t.Run("live_skill_corpus", func(t *testing.T) {
		t.Parallel()

		skillDir, ok := resolveBigQuerySkillDir()
		if !ok {
			t.Skip("bigquery-googlesql skill directory not present; skipping live skill compliance check")
		}

		skillCfgPath := filepath.Join(skillDir, "examples", "dot_bqfmt.toml")
		loader := loadCorpusConfig(t, skillCfgPath)
		corpusLoader := loadCorpusConfig(t, cfgPath)

		skillOpts, err := loader.OptionsFor("sample.sql", false)
		require.NoError(t, err)
		corpusOpts, err := corpusLoader.OptionsFor("sample.sql", false)
		require.NoError(t, err)
		assert.Equal(t, corpusOpts, skillOpts, "e2e dot_bqfmt.toml print options drifted from skill examples/dot_bqfmt.toml")

		lUnres, err := linter.New(
			linter.WithResolve(bqconfig.ResolveModeFalse),
			linter.WithConfigLoader(loader),
		)
		require.NoError(t, err)
		t.Cleanup(func() { _ = lUnres.Close() })

		// 1. Check examples/*.sql and verify zero drift vs e2e corpus.
		skillExamples, err := filepath.Glob(filepath.Join(skillDir, "examples", "*.sql"))
		require.NoError(t, err)
		require.Len(t, skillExamples, 7)
		sort.Strings(skillExamples)

		for _, exPath := range skillExamples {
			raw, readErr := os.ReadFile(exPath)
			require.NoError(t, readErr)

			corpusCopyPath := filepath.Join(corpusRoot, "examples", filepath.Base(exPath))
			corpusRaw, copyErr := os.ReadFile(corpusCopyPath)
			require.NoError(t, copyErr)
			assert.Equal(t, string(corpusRaw), string(raw), "corpus example drifted from skill %s", filepath.Base(exPath))

			diags, checkErr := lUnres.Check(t.Context(), string(raw), linter.CheckOptions{Filename: exPath})
			require.NoError(t, checkErr)
			if filepath.Base(exPath) == "graph_and_gql_patterns.sql" {
				assertExpectedGraphAndGQLDiagnostics(t, diags, false)

				continue
			}

			assert.Empty(t, diags, "unexpected diagnostics in live skill example %s: %+v", exPath, diags)
		}

		// 2. Parse all Compliant Form / Corrected Form blocks from anti_patterns_catalog.md (27).
		catalogMD, err := os.ReadFile(filepath.Join(skillDir, "resources", "anti_patterns_catalog.md"))
		require.NoError(t, err)
		catalogBlocks := extractCompliantSQLBlocks(string(catalogMD))
		require.Len(t, catalogBlocks, 27, "expected 27 compliant/corrected blocks in anti_patterns_catalog.md")

		cfFiles, err := filepath.Glob(filepath.Join(corpusRoot, "compliant", "cf_*.sql"))
		require.NoError(t, err)
		require.Len(t, cfFiles, 27)
		sort.Strings(cfFiles)

		corpusCFSet := make(map[string]string, len(cfFiles))
		for _, p := range cfFiles {
			b, readErr := os.ReadFile(p)
			require.NoError(t, readErr)
			corpusCFSet[strings.TrimSpace(string(b))] = filepath.Base(p)
		}

		for i, blk := range catalogBlocks {
			cfName, matched := corpusCFSet[strings.TrimSpace(blk)]
			assert.True(t, matched, "anti_patterns_catalog.md compliant block #%d drifted from e2e corpus:\n%s", i+1, blk)

			diags, checkErr := lUnres.Check(t.Context(), blk, linter.CheckOptions{Filename: "catalog_compliant.sql"})
			require.NoError(t, checkErr)
			diags = dropContractFindings(cfName, diags)
			assert.Empty(t, diags, "unexpected diagnostics in catalog block #%d: %+v", i+1, diags)
		}

		// 3. Parse all Compliant Form / Corrected Form blocks from references/style_and_formatting.md (4).
		styleMD, err := os.ReadFile(filepath.Join(skillDir, "references", "style_and_formatting.md"))
		require.NoError(t, err)
		styleBlocks := extractCompliantSQLBlocks(string(styleMD))
		require.Len(t, styleBlocks, 4, "expected 4 compliant/corrected blocks in style_and_formatting.md")

		for i, blk := range styleBlocks {
			diags, checkErr := lUnres.Check(t.Context(), blk, linter.CheckOptions{Filename: "style_compliant.sql"})
			require.NoError(t, checkErr)
			assert.Empty(t, diags, "unexpected diagnostics in style_and_formatting.md block #%d: %+v", i+1, diags)
		}

		// 4. Parse SKILL.md SQL baseline block (1).
		skillMD, err := os.ReadFile(filepath.Join(skillDir, "SKILL.md"))
		require.NoError(t, err)
		skillBlocks := extractAllSQLFences(string(skillMD))
		require.Len(t, skillBlocks, 1, "expected 1 SQL block in SKILL.md")

		diags, checkErr := lUnres.Check(t.Context(), skillBlocks[0], linter.CheckOptions{Filename: "skill_baseline.sql"})
		require.NoError(t, checkErr)
		assert.Empty(t, diags, "unexpected diagnostics in SKILL.md block: %+v", diags)
	})
}

func assertExpectedGraphAndGQLDiagnostics(t *testing.T, diags []linter.Diagnostic, resolved bool) {
	t.Helper()

	var syntaxLines []int
	var al09Lines []int
	var semanticCount int

	for _, d := range diags {
		switch d.Code {
		case "syntax":
			syntaxLines = append(syntaxLines, d.Range.Start.Line+1)
		case "AL09":
			al09Lines = append(al09Lines, d.Range.Start.Line+1)
		case "semantic":
			require.True(t, resolved, "semantic diagnostic unexpected when resolve=false: %+v", d)
			semanticCount++
		default:
			t.Fatalf("unexpected diagnostic %s in graph_and_gql_patterns.sql: %+v", d.Code, d)
		}
	}

	assert.Equal(t, []int{165}, syntaxLines, "expected upstream go-googlesql COST ... WHERE syntax error at line 165")
	assert.Equal(t, []int{114, 115, 158, 198, 199, 200}, al09Lines, "expected AL09 self-aliases in graph_and_gql_patterns.sql")
	if resolved {
		assert.Positive(t, semanticCount, "expected catalog semantic diagnostic for undefined property graph under resolve=true")
	}
}

func assertExpectedDDLAndDMLDiagnostics(t *testing.T, diags []linter.Diagnostic) {
	t.Helper()

	// Pattern 1.2 creates customer_order_fact with PARTITION BY order_dt, CLUSTER BY customer_id, order_status_cd,
	// require_partition_filter = TRUE, and Pattern 1.3 creates monthly_customer_summary_agg with
	// PARTITION BY summary_month_dt. Script overlay preserves these DDL definitions, so later queries in the file
	// that omit those filters report exact BQP002/BQP003 findings, while CLONE/SNAPSHOT/MV/INDEX/INSERT/TRUNCATE
	// report zero findings.
	var got []string
	for _, d := range diags {
		got = append(got, fmt.Sprintf("L%d:%s", d.Range.Start.Line+1, d.Code))
	}

	assert.Equal(t, []string{
		"L68:BQP003",
		"L197:BQP002",
		"L204:BQP003",
		"L213:BQP003",
	}, got, "unexpected diagnostics in ddl_and_dml_patterns.sql: %+v", diags)
}

func newCorpusCatalogStore(t *testing.T, baseDir string, includeStrict bool, strictDir string) *catalog.Store {
	t.Helper()

	schemaDir := t.TempDir()
	copyJSONFiles := func(srcDir string) {
		matches, err := filepath.Glob(filepath.Join(srcDir, "*.json"))
		require.NoError(t, err)
		for _, p := range matches {
			data, readErr := os.ReadFile(p)
			require.NoError(t, readErr)
			require.NoError(t, os.WriteFile(filepath.Join(schemaDir, filepath.Base(p)), data, 0o600))
		}
	}

	copyJSONFiles(baseDir)
	if includeStrict && strictDir != "" {
		copyJSONFiles(strictDir)
	}

	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "corp-prod"
	opts.DefaultDataset = "retail_sales_04_anl"
	opts.SchemaDirs = []string{schemaDir}
	opts.BigQueryAPIEnabled = false
	opts.CacheDir = ""

	store, err := catalog.NewStore(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	return store
}

func resolveBigQuerySkillDir() (string, bool) {
	if envDir := strings.TrimSpace(os.Getenv("BQLANG_BIGQUERY_SKILL_DIR")); envDir != "" {
		if info, err := os.Stat(envDir); err == nil && info.IsDir() {
			return envDir, true
		}

		return "", false
	}

	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "", false
	}

	candidate := filepath.Join(home, ".gemini", "config", "skills", "bigquery-googlesql")
	if info, statErr := os.Stat(candidate); statErr == nil && info.IsDir() {
		return candidate, true
	}

	return "", false
}

func extractCompliantSQLBlocks(md string) []string {
	var blocks []string
	fences := extractAllSQLFences(md)

	for _, fence := range fences {
		lines := strings.Split(fence, "\n")
		var cur []string
		capturing := false

		flush := func() {
			if capturing && len(cur) > 0 {
				txt := strings.TrimSpace(strings.Join(cur, "\n"))
				if txt != "" {
					blocks = append(blocks, txt)
				}
			}
			cur = nil
			capturing = false
		}

		for _, line := range lines {
			trimmed := strings.TrimSpace(line)
			switch {
			case strings.HasPrefix(trimmed, "-- Compliant Form") || strings.HasPrefix(trimmed, "-- Corrected Form"):
				flush()
				capturing = true
				cur = append(cur, line)
			case strings.HasPrefix(trimmed, "-- Non-Compliant Form") || strings.HasPrefix(trimmed, "-- Anti-Pattern"):
				flush()
			case capturing:
				cur = append(cur, line)
			}
		}

		flush()
	}

	return blocks
}

func extractAllSQLFences(md string) []string {
	var out []string
	lines := strings.Split(md, "\n")
	inFence := false
	var cur []string

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if !inFence {
			if trimmed == "```sql" {
				inFence = true
				cur = nil
			}

			continue
		}

		if trimmed == "```" {
			out = append(out, strings.Join(cur, "\n"))
			inFence = false
			cur = nil

			continue
		}

		cur = append(cur, line)
	}

	return out
}

// corpusContractFindings lists findings a compliant corpus file must carry
// because it is compliant for a different anti-pattern: cf_24 fixes the path
// metric scope leak but keeps an unguarded {1, 3} quantifier, which the
// BQG002 contract flags (e2e Tier 4 asserts the same reconciliation).
var corpusContractFindings = map[string]map[string]bool{
	"cf_24_gql_path_length_in_return.sql": {"BQG002": true},
}

// dropContractFindings removes the findings corpusContractFindings expects
// for base, leaving every other diagnostic for the zero-warning assertion.
func dropContractFindings(base string, diags []linter.Diagnostic) []linter.Diagnostic {
	allowed := corpusContractFindings[base]
	if len(allowed) == 0 {
		return diags
	}

	out := diags[:0:0]
	for _, d := range diags {
		if !allowed[d.Code] {
			out = append(out, d)
		}
	}

	return out
}
