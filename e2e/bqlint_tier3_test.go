//go:build bqlint_e2e

package e2e_test

import (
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

type tier3NormDiag struct {
	Code      string
	Severity  string
	Line      int
	Column    int
	EndLine   int
	EndColumn int
	Message   string
}

func tier3LSPSeverityLabel(sev int) string {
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

func tier3SortNormDiags(diags []tier3NormDiag) {
	slices.SortFunc(diags, func(a, b tier3NormDiag) int {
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

func tier3NormalizeCLIFindings(findings []cliFinding) []tier3NormDiag {
	out := make([]tier3NormDiag, 0, len(findings))
	for _, f := range findings {
		out = append(out, tier3NormDiag{
			Code:      f.Code,
			Severity:  f.Severity,
			Line:      f.Line,
			Column:    f.Column,
			EndLine:   f.EndLine,
			EndColumn: f.EndColumn,
			Message:   f.Message,
		})
	}
	tier3SortNormDiags(out)

	return out
}

func tier3NormalizeLSPDiags(t *testing.T, diags []lspDiagnostic317) []tier3NormDiag {
	t.Helper()

	out := make([]tier3NormDiag, 0, len(diags))
	for _, d := range diags {
		code, ok := d.Code.(string)
		require.True(t, ok, "expected string diagnostic code, got %T", d.Code)
		out = append(out, tier3NormDiag{
			Code:      code,
			Severity:  tier3LSPSeverityLabel(d.Severity),
			Line:      d.Range.Start.Line + 1,
			Column:    d.Range.Start.Character + 1,
			EndLine:   d.Range.End.Line + 1,
			EndColumn: d.Range.End.Character + 1,
			Message:   d.Message,
		})
	}
	tier3SortNormDiags(out)

	return out
}

func tier3HasCode(findings []cliFinding, code string) bool {
	for _, f := range findings {
		if f.Code == code {
			return true
		}
	}

	return false
}

func tier3FindByCode(findings []cliFinding, code string) []cliFinding {
	var out []cliFinding
	for _, f := range findings {
		if f.Code == code {
			out = append(out, f)
		}
	}

	return out
}

func tier3OrdersSchema() schemaTableSpec {
	return schemaTableSpec{
		Kind: "bigquery#table",
		ID:   "my-proj:analytics.orders",
		TableReference: schemaTableRef{
			ProjectID: "my-proj",
			DatasetID: "analytics",
			TableID:   "orders",
		},
		Type: "TABLE",
		TimePartitioning: &schemaTimePartitioning{
			Type:  "DAY",
			Field: "order_dt",
		},
		Clustering: &schemaClustering{
			Fields: []string{"tenant_id", "status"},
		},
		Schema: schemaTableSchema{
			Fields: []schemaFieldSpec{
				{Name: "order_id", Type: "INT64", Mode: "REQUIRED"},
				{Name: "user_id", Type: "INT64", Mode: "REQUIRED"},
				{Name: "tenant_id", Type: "STRING", Mode: "REQUIRED"},
				{Name: "status", Type: "STRING", Mode: "NULLABLE"},
				{Name: "order_dt", Type: "DATE", Mode: "REQUIRED"},
				{Name: "amount", Type: "NUMERIC", Mode: "NULLABLE"},
				{Name: "updated_ts", Type: "TIMESTAMP", Mode: "NULLABLE"},
			},
		},
	}
}

func tier3ExtRawJSON() string {
	return `{
  "kind": "bigquery#table",
  "id": "my-proj:analytics.ext_raw",
  "tableReference": {
    "projectId": "my-proj",
    "datasetId": "analytics",
    "tableId": "ext_raw"
  },
  "type": "EXTERNAL",
  "externalDataConfiguration": {
    "sourceFormat": "PARQUET",
    "sourceUris": ["gs://my-bucket/ext_raw/*.parquet"]
  },
  "schema": {
    "fields": [
      {"name": "event_id", "type": "STRING", "mode": "NULLABLE"},
      {"name": "payload", "type": "STRING", "mode": "NULLABLE"}
    ]
  }
}
`
}

func tier3SetupSchemas(t *testing.T, ws string) {
	t.Helper()

	schemaDir := filepath.Join(ws, "schemas")
	writeSchemaTableJSON(t, filepath.Join(schemaDir, "my-proj.analytics.users.json"), usersSchema())
	writeSchemaTableJSON(t, filepath.Join(schemaDir, "my-proj.analytics.events.json"), standardEventsSchema())
	writeSchemaTableJSON(t, filepath.Join(schemaDir, "my-proj.analytics.orders.json"), tier3OrdersSchema())
	writeFile(t, filepath.Join(schemaDir, "my-proj.analytics.ext_raw.json"), tier3ExtRawJSON())
}

// T3-01: --fix + format_after_fix="auto" (clean vs intentionally unformatted) + --format-after-fix.
func TestTier3_01_FixFormatAfterFixAutoAndExplicit(t *testing.T) {
	t.Parallel()

	bin := requireBqlint(t)
	fmtBin := requireBqfmt(t)
	env := newIsolatedEnv(t)
	ws := t.TempDir()
	writeFile(t, filepath.Join(ws, ".bqfmt.toml"), "[lint]\nformat_after_fix = \"auto\"\n")

	rawClean := strings.Join([]string{
		"BEGIN",
		"  BEGIN TRANSACTION;",
		"  UPDATE users SET country = 'US' WHERE user_id = 1;",
		"  COMMIT TRANSACTION;",
		"EXCEPTION WHEN ERROR THEN",
		"  ROLLBACK TRANSACTION;",
		"END;",
	}, "\n") + "\n"
	fmtRes := runCLI(t, fmtBin, ws, env.env, rawClean)
	require.Equal(t, 0, fmtRes.exitCode, "stderr: %s", fmtRes.stderr)

	cleanPath := filepath.Join(ws, "clean_pre.sql")
	writeFile(t, cleanPath, fmtRes.stdout)
	resCleanFix := runCLI(t, bin, ws, env.env, "", "--fix", "--unsafe-fixes", "clean_pre.sql")
	assert.Equal(t, 0, resCleanFix.exitCode, "stderr: %s", resCleanFix.stderr)
	cleanAfter, err := os.ReadFile(cleanPath)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, strings.Count(string(cleanAfter), "EXCEPTION WHEN ERROR THEN"), 2, "BQC004 must wrap ROLLBACK TRANSACTION in nested BEGIN...EXCEPTION")
	assert.Equal(t, 0, runCLI(t, fmtBin, ws, env.env, "", "--check", "clean_pre.sql").exitCode)

	unfmtPath := filepath.Join(ws, "unformatted.sql")
	writeFile(t, unfmtPath, "select   count(1) as cnt   from   users\n")
	resAuto := runCLI(t, bin, ws, env.env, "", "--fix", "unformatted.sql")
	assert.Equal(t, 0, resAuto.exitCode, "stderr: %s", resAuto.stderr)
	afterAuto, err := os.ReadFile(unfmtPath)
	require.NoError(t, err)
	assert.Contains(t, string(afterAuto), "select   ")
	assert.Contains(t, strings.ToUpper(string(afterAuto)), "COUNT(*)")

	// format_after_fix reformats statements a fix modified; the auto run above
	// already fixed COUNT(1), so restore the unformatted input to give the
	// forced mode a fix to apply.
	writeFile(t, unfmtPath, "select   count(1) as cnt   from   users\n")
	resForce := runCLI(t, bin, ws, env.env, "", "--fix", "--format-after-fix", "unformatted.sql")
	assert.Equal(t, 0, resForce.exitCode, "stderr: %s", resForce.stderr)
	afterForce, err := os.ReadFile(unfmtPath)
	require.NoError(t, err)
	assert.Equal(t, "SELECT COUNT(*) AS cnt\n  FROM users\n", string(afterForce))
}

// T3-02: --fix + format_after_fix="auto" + Jinja .sql.j2.
func TestTier3_02_FixFormatAfterFixAutoWithJinja(t *testing.T) {
	t.Parallel()

	bin := requireBqlint(t)
	fmtBin := requireBqfmt(t)
	env := newIsolatedEnv(t)
	ws := t.TempDir()
	writeFile(t, filepath.Join(ws, ".bqfmt.toml"), "[lint]\nformat_after_fix = \"auto\"\n")

	rawSrc := strings.Join([]string{
		"SELECT COUNT(1) AS cnt, user_id AS user_id, {{ metric_expr }} AS m",
		"FROM {{ ref('users') }}",
		"{% if is_incremental() %}",
		"WHERE user_id > 0",
		"{% else %}",
		"WHERE CASE WHEN user_id > 0 THEN 1 ELSE NULL END = 1",
		"{% endif %}",
	}, "\n") + "\n"
	fmtRes := runCLI(t, fmtBin, ws, env.env, rawSrc)
	require.Equal(t, 0, fmtRes.exitCode, "stderr: %s", fmtRes.stderr)

	j2Path := filepath.Join(ws, "model.sql.j2")
	writeFile(t, j2Path, fmtRes.stdout)
	require.Equal(t, 0, runCLI(t, fmtBin, ws, env.env, "", "--check", "model.sql.j2").exitCode)

	res := runCLI(t, bin, ws, env.env, "", "--fix", "--format", "json", "model.sql.j2")
	assert.Equal(t, 1, res.exitCode, "ST01 inside {%% else %%} must remain blocked by I2; stderr=%s", res.stderr)
	findings := parseJSONFindings(t, res.stdout)
	assert.True(t, tier3HasCode(findings, "ST01"))
	assert.False(t, tier3HasCode(findings, "CV04"))
	assert.False(t, tier3HasCode(findings, "AL09"))
	assert.Equal(t, 0, runCLI(t, fmtBin, ws, env.env, "", "--check", "model.sql.j2").exitCode, "format_after_fix=auto must preserve bqfmt-clean state")

	gotBytes, err := os.ReadFile(j2Path)
	require.NoError(t, err)
	got := string(gotBytes)
	assert.Contains(t, got, "COUNT(*)")
	assert.NotContains(t, got, "AS user_id")
	assert.Contains(t, got, "{{ ref('users') }}")
	assert.Contains(t, got, "{{ metric_expr }}")
	assert.Contains(t, got, "{% else %}")
	assert.Contains(t, got, "ELSE NULL")
}

// T3-03: --fix + --unsafe-fixes + [lint].unfixable + I1 comment guard.
func TestTier3_03_FixUnsafeUnfixableAndI1Comment(t *testing.T) {
	t.Parallel()

	bin := requireBqlint(t)
	env := newIsolatedEnv(t)
	ws := t.TempDir()
	writeFile(t, filepath.Join(ws, ".bqfmt.toml"), "[lint]\nunfixable = [\"ST03\"]\n")
	qPath := filepath.Join(ws, "q.sql")
	writeFile(t, qPath, "WITH dead AS (SELECT 1 AS x) SELECT COUNT(1) AS cnt, CASE WHEN user_id > 0 THEN 1 ELSE /* keep */ NULL END AS flg FROM users WHERE country = NULL\n")

	resSafe := runCLI(t, bin, ws, env.env, "", "--fix", "--format", "json", "q.sql")
	assert.Equal(t, 1, resSafe.exitCode, "stderr: %s", resSafe.stderr)
	safeBytes, err := os.ReadFile(qPath)
	require.NoError(t, err)
	assert.Contains(t, string(safeBytes), "COUNT(*)")
	assert.Contains(t, string(safeBytes), "/* keep */")
	assert.Contains(t, string(safeBytes), "ELSE /* keep */ NULL")
	assert.Contains(t, string(safeBytes), "= NULL")

	resUnsafe := runCLI(t, bin, ws, env.env, "", "--fix", "--unsafe-fixes", "--format", "json", "q.sql")
	assert.Equal(t, 1, resUnsafe.exitCode, "ST03 must remain unfixed; stderr=%s", resUnsafe.stderr)
	assert.True(t, tier3HasCode(parseJSONFindings(t, resUnsafe.stdout), "ST03"))

	unsafeBytes, err := os.ReadFile(qPath)
	require.NoError(t, err)
	assert.Contains(t, string(unsafeBytes), "WITH dead")
	assert.Contains(t, string(unsafeBytes), "IS NULL")
	assert.NotContains(t, string(unsafeBytes), "ELSE")
	assert.NotContains(t, string(unsafeBytes), "/* keep */")
}

// T3-04: --diff + --unsafe-fixes + --show-fixes + --statistics + --fix-only.
func TestTier3_04_DiffShowFixesStatisticsFixOnly(t *testing.T) {
	t.Parallel()

	bin := requireBqlint(t)
	env := newIsolatedEnv(t)
	ws := t.TempDir()
	qPath := filepath.Join(ws, "q.sql")
	orig := "SELECT * FROM users WHERE user_id = (SELECT COUNT(1) AS cnt FROM orders) AND country = NULL;\n\nSELECT * FROM orders;\n" //nolint:unqueryvet // SQL test fixture exercising SELECT *
	writeFile(t, qPath, orig)

	resDiff := runCLI(t, bin, ws, env.env, "", "--diff", "--unsafe-fixes", "q.sql")
	assert.Equal(t, 1, resDiff.exitCode, "stderr: %s", resDiff.stderr)
	assert.Contains(t, resDiff.stdout, "COUNT(*)")
	assert.Contains(t, resDiff.stdout, "IS NULL")

	afterDiff, err := os.ReadFile(qPath)
	require.NoError(t, err)
	assert.Equal(t, orig, string(afterDiff))

	resShow := runCLI(t, bin, ws, env.env, "", "--fix", "--unsafe-fixes", "--show-fixes", "--statistics", "q.sql")
	assert.Equal(t, 1, resShow.exitCode, "BQP004 remains unfixable; stderr=%s", resShow.stderr)
	combined := resShow.stdout + resShow.stderr
	assert.Contains(t, combined, "BQP004")
	assert.Contains(t, combined, "CV04")
	assert.Contains(t, combined, "CV05")
	assert.Contains(t, combined, "2")

	afterShow, err := os.ReadFile(qPath)
	require.NoError(t, err)
	assert.Contains(t, string(afterShow), "IS NULL")
	assert.Contains(t, string(afterShow), "COUNT(*)")

	// Reset and test --fix-only exits 0 despite BQP004 remaining.
	writeFile(t, qPath, orig)
	resFixOnly := runCLI(t, bin, ws, env.env, "", "--fix-only", "--unsafe-fixes", "q.sql")
	assert.Equal(t, 0, resFixOnly.exitCode, "stderr: %s", resFixOnly.stderr)
	afterFixOnly, err := os.ReadFile(qPath)
	require.NoError(t, err)
	assert.Contains(t, string(afterFixOnly), "IS NULL")
	assert.Contains(t, string(afterFixOnly), "COUNT(*)")
}

// T3-05: --resolve=true + 5-level precedence (CLI > per_file_ignores > [lint.severity] > [lsp] > default).
func TestTier3_05_ResolveTrueFiveLevelPrecedence(t *testing.T) {
	t.Parallel()

	bin := requireBqlint(t)
	env := newIsolatedEnv(t)
	ws := t.TempDir()
	tier3SetupSchemas(t, ws)
	cfg := strings.Join([]string{
		"[lsp]",
		"default_project = \"my-proj\"",
		"default_dataset = \"analytics\"",
		"schema_dirs = [\"./schemas\"]",
		"bigquery_api_enabled = false",
		"missing_partition_filter_severity = \"info\"",
		"clustering_filter_severity = \"error\"",
		"",
		"[lint.severity]",
		"BQP002 = \"error\"",
		"",
		"[lint.per_file_ignores]",
		"\"staging/**/*.sql\" = [\"BQP003\"]",
	}, "\n") + "\n"
	writeFile(t, filepath.Join(ws, ".bqfmt.toml"), cfg)
	writeFile(t, filepath.Join(ws, "staging", "q.sql"), "SELECT order_id FROM orders\n")
	writeFile(t, filepath.Join(ws, "prod", "q.sql"), "SELECT order_id FROM orders\n")

	resBase := runCLI(t, bin, ws, env.env, "", "--resolve=true", "--format", "json", "staging/q.sql", "prod/q.sql")
	assert.Equal(t, 1, resBase.exitCode, "stderr: %s", resBase.stderr)
	baseFindings := parseJSONFindings(t, resBase.stdout)

	var stagingBQP2Err, stagingBQP3, prodBQP3Err int
	for _, f := range baseFindings {
		if strings.Contains(f.File, "staging") {
			if f.Code == "BQP002" && f.Severity == "error" {
				stagingBQP2Err++
			}
			if f.Code == "BQP003" {
				stagingBQP3++
			}
		}
		if strings.Contains(f.File, "prod") && f.Code == "BQP003" && f.Severity == "error" {
			prodBQP3Err++
		}
	}
	assert.Equal(t, 1, stagingBQP2Err)
	assert.Equal(t, 0, stagingBQP3)
	assert.Equal(t, 1, prodBQP3Err)

	// CLI --ignore overrides [lint.severity] while preserving per_file_ignores on BQP003.
	resIgnore := runCLI(t, bin, ws, env.env, "", "--resolve=true", "--ignore", "BQP002", "--format", "json", "staging/q.sql")
	assert.Equal(t, 0, resIgnore.exitCode, "stderr: %s", resIgnore.stderr)
	assert.Empty(t, parseJSONFindings(t, resIgnore.stdout))

	// CLI --select BQP003 overrides per_file_ignores independently.
	resSelect := runCLI(t, bin, ws, env.env, "", "--resolve=true", "--select", "BQP003", "--format", "json", "staging/q.sql")
	assert.Equal(t, 1, resSelect.exitCode, "stderr: %s", resSelect.stderr)
	cliFindings := parseJSONFindings(t, resSelect.stdout)
	assert.False(t, tier3HasCode(cliFindings, "BQP002"))
	assert.True(t, tier3HasCode(cliFindings, "BQP003"))
}

// T3-06: bqlint --resolve --format json vs bqpls check --format json vs bqpls serve publishDiagnostics parity.
func TestTier3_06_CrossSurfaceJSONParity(t *testing.T) {
	t.Parallel()

	lintBin := requireBqlint(t)
	plsBin := requireBqpls(t)
	env := newIsolatedEnv(t)
	ws := t.TempDir()
	tier3SetupSchemas(t, ws)
	writeFile(t, filepath.Join(ws, ".bqfmt.toml"), "[lsp]\ndefault_project = \"my-proj\"\ndefault_dataset = \"analytics\"\nschema_dirs = [\"./schemas\"]\nbigquery_api_enabled = false\n")

	sql := "SELECT tenant_id AS tenant_id, COUNT(1) AS cnt FROM events WHERE event_type NOT IN ('a', NULL) GROUP BY tenant_id\n"
	qPath := filepath.Join(ws, "q.sql")
	writeFile(t, qPath, sql)

	resLint := runCLI(t, lintBin, ws, env.env, "", "--resolve=true", "--format", "json", "q.sql")
	resCheck := runCLI(t, plsBin, ws, env.env, "", "check", "--format", "json", "q.sql")
	assert.Equal(t, 1, resLint.exitCode, "stderr: %s", resLint.stderr)
	assert.Equal(t, 1, resCheck.exitCode, "stderr: %s", resCheck.stderr)

	lintFindings := parseJSONFindings(t, resLint.stdout)
	checkFindings := parseJSONFindings(t, resCheck.stdout)
	assert.False(t, tier3HasCode(lintFindings, "semantic"))
	for _, code := range []string{"BQP001", "BQP003", "CV04", "AL09", "BQC010"} {
		assert.True(t, tier3HasCode(lintFindings, code), "expected %s in bqlint --resolve findings", code)
	}

	normLint := tier3NormalizeCLIFindings(lintFindings)
	normCheck := tier3NormalizeCLIFindings(checkFindings)
	assert.Equal(t, normLint, normCheck)

	client := startLSP(t, ws, env.env)
	defer func() { assert.Equal(t, 0, client.shutdownAndExit(t)) }()
	client.initializeWithLintCaps(t, ws, nil)
	uri := pathToURI(t, qPath)
	cursor := client.diagCursor()
	client.didOpen(t, uri, "bqlang", sql, 1)
	_, lspDiags, _ := client.waitDiagnostics317(t, uri, cursor, 10*time.Second)

	normLSP := tier3NormalizeLSPDiags(t, lspDiags)
	assert.Equal(t, normLint, normLSP)
}

// T3-07: lint_cache.db warm hit + .bqfmt.toml config change invalidation + bqlint clean.
func TestTier3_07_LintCacheConfigInvalidationAndClean(t *testing.T) {
	t.Parallel()

	bin := requireBqlint(t)
	env := newIsolatedEnv(t)
	ws := t.TempDir()
	cacheDir := filepath.Join(ws, "cache")
	cfgPath := filepath.Join(ws, ".bqfmt.toml")
	writeDiskCacheTable(t, cacheDir, standardEventsSchema(), time.Now())
	writeFile(t, cfgPath, "[lint]\nignore = []\n")
	writeFile(t, filepath.Join(ws, "q.sql"), "SELECT COUNT(1) AS cnt FROM users\n")

	res1 := runCLI(t, bin, ws, env.env, "", "--cache-dir", cacheDir, "--format", "json", "q.sql")
	assert.Equal(t, 1, res1.exitCode, "stderr: %s", res1.stderr)
	assert.True(t, lintCacheExists(cacheDir))
	stats1 := inspectLintCacheDB(t, cacheDir)
	require.GreaterOrEqual(t, stats1.EntryCount, 1)

	res2 := runCLI(t, bin, ws, env.env, "", "--cache-dir", cacheDir, "--format", "json", "q.sql")
	assert.Equal(t, res1.stdout, res2.stdout)

	writeFile(t, cfgPath, "[lint]\nignore = [\"CV04\"]\n")
	res3 := runCLI(t, bin, ws, env.env, "", "--cache-dir", cacheDir, "--format", "json", "q.sql")
	assert.Equal(t, 0, res3.exitCode, "stderr: %s", res3.stderr)
	assert.Empty(t, parseJSONFindings(t, res3.stdout))

	resClean := runCLI(t, bin, ws, env.env, "", "clean", "--cache-dir", cacheDir)
	assert.Equal(t, 0, resClean.exitCode, "stderr: %s", resClean.stderr)
	assert.False(t, lintCacheExists(cacheDir))
	assert.True(t, catalogCacheExists(cacheDir))
}

// T3-08: lint_cache.db + --resolve=true schema_dirs JSON schema evolution invalidation.
func TestTier3_08_LintCacheSchemaDirsInvalidation(t *testing.T) {
	t.Parallel()

	bin := requireBqlint(t)
	env := newIsolatedEnv(t)
	ws := t.TempDir()
	cacheDir := filepath.Join(ws, "cache")
	ordersPath := filepath.Join(ws, "schemas", "my-proj.analytics.orders.json")

	unpart := tier3OrdersSchema()
	unpart.TimePartitioning = nil
	unpart.Clustering = nil
	writeSchemaTableJSON(t, ordersPath, unpart)
	writeFile(t, filepath.Join(ws, "q.sql"), "SELECT order_id FROM orders\n")

	res1 := runCLI(t, bin, ws, env.env, "", "--resolve=true", "--cache-dir", cacheDir, "--schema-dir", "./schemas", "--project", "my-proj", "--dataset", "analytics", "--format", "json", "q.sql")
	assert.Equal(t, 0, res1.exitCode, "stderr: %s", res1.stderr)
	stats1 := inspectLintCacheDB(t, cacheDir)
	require.GreaterOrEqual(t, stats1.EntryCount, 1)

	writeSchemaTableJSON(t, ordersPath, tier3OrdersSchema())
	res2 := runCLI(t, bin, ws, env.env, "", "--resolve=true", "--cache-dir", cacheDir, "--schema-dir", "./schemas", "--project", "my-proj", "--dataset", "analytics", "--format", "json", "q.sql")
	assert.Equal(t, 1, res2.exitCode, "stderr: %s", res2.stderr)
	findings2 := parseJSONFindings(t, res2.stdout)
	assert.True(t, tier3HasCode(findings2, "BQP002"))
	assert.True(t, tier3HasCode(findings2, "BQP003"))
}

// T3-09: --add-noqa + clean run + manual SQL fix -> BQL001 unused-noqa + --fix cleanup.
func TestTier3_09_AddNoqaCleanManualFixBQL001Cleanup(t *testing.T) {
	t.Parallel()

	bin := requireBqlint(t)
	env := newIsolatedEnv(t)
	ws := t.TempDir()
	qPath := filepath.Join(ws, "q.sql")
	writeFile(t, qPath, "SELECT COUNT(1) AS cnt FROM users\n")

	resAdd := runCLI(t, bin, ws, env.env, "", "--add-noqa", "q.sql")
	assert.Equal(t, 0, resAdd.exitCode, "stderr: %s", resAdd.stderr)

	resClean := runCLI(t, bin, ws, env.env, "", "--format", "json", "q.sql")
	assert.Equal(t, 0, resClean.exitCode, "stderr: %s", resClean.stderr)
	assert.Empty(t, parseJSONFindings(t, resClean.stdout))

	addedBytes, err := os.ReadFile(qPath)
	require.NoError(t, err)
	manuallyFixed := strings.ReplaceAll(string(addedBytes), "COUNT(1)", "COUNT(*)")
	writeFile(t, qPath, manuallyFixed)

	resBQL1 := runCLI(t, bin, ws, env.env, "", "--format", "json", "q.sql")
	assert.Equal(t, 1, resBQL1.exitCode, "stderr: %s", resBQL1.stderr)
	assert.True(t, tier3HasCode(parseJSONFindings(t, resBQL1.stdout), "BQL001"))

	resCleanup := runCLI(t, bin, ws, env.env, "", "--fix", "q.sql")
	assert.Equal(t, 0, resCleanup.exitCode, "stderr: %s", resCleanup.stderr)
	finalBytes, err := os.ReadFile(qPath)
	require.NoError(t, err)
	assert.NotContains(t, string(finalBytes), "noqa")
}

// T3-10: migrate-sqlfluff -> generated .bqfmt.toml -> bqlint execution.
func TestTier3_10_MigrateSQLFluffToBqlintExecution(t *testing.T) {
	t.Parallel()

	bin := requireBqlint(t)
	env := newIsolatedEnv(t)
	ws := t.TempDir()
	ini := strings.Join([]string{
		"[sqlfluff]",
		"dialect = bigquery",
		"exclude_rules = AM09, LT01",
		"",
		"[sqlfluff:rules:convention.not_equal]",
		"preferred_not_equal_style = c_style",
	}, "\n") + "\n"
	writeFile(t, filepath.Join(ws, ".sqlfluff"), ini)

	resMig := runCLI(t, bin, ws, env.env, "", "migrate-sqlfluff", ".sqlfluff")
	assert.Equal(t, 0, resMig.exitCode, "stderr: %s", resMig.stderr)

	cfgPath := filepath.Join(ws, ".bqfmt.toml")
	writeFile(t, cfgPath, resMig.stdout)
	writeFile(t, filepath.Join(ws, "q.sql"), "SELECT user_id FROM users WHERE country <> 'US' LIMIT 5 OFFSET 1\n")

	resLint := runCLI(t, bin, ws, env.env, "", "--config", cfgPath, "--extend-select", "CV01", "--format", "json", "q.sql")
	assert.Equal(t, 1, resLint.exitCode, "stderr: %s", resLint.stderr)
	findings := parseJSONFindings(t, resLint.stdout)
	assert.True(t, tier3HasCode(findings, "CV01"))
	assert.False(t, tier3HasCode(findings, "AM09"))
}

// T3-11: Pipe |> + CTE + --resolve=true + --fix.
func TestTier3_11_PipeSyntaxCTEWithResolveAndFix(t *testing.T) {
	t.Parallel()

	bin := requireBqlint(t)
	env := newIsolatedEnv(t)
	ws := t.TempDir()
	tier3SetupSchemas(t, ws)
	qPath := filepath.Join(ws, "pipe.sql")
	sql := "WITH c AS (SELECT order_id, order_dt, tenant_id FROM orders) FROM c |> WHERE order_dt = DATE '2026-03-01' AND tenant_id = 't1' |> SELECT *, order_id + 1 AS next_id\n" //nolint:unqueryvet // SQL test fixture exercising SELECT *
	writeFile(t, qPath, sql)

	resCheck := runCLI(t, bin, ws, env.env, "", "--resolve=true", "--fail-on", "info", "--schema-dir", "./schemas", "--project", "my-proj", "--dataset", "analytics", "--format", "json", "pipe.sql")
	assert.Equal(t, 1, resCheck.exitCode, "stderr: %s", resCheck.stderr)
	assert.True(t, tier3HasCode(parseJSONFindings(t, resCheck.stdout), "BQI009"))

	resFix := runCLI(t, bin, ws, env.env, "", "--resolve=true", "--fix", "--schema-dir", "./schemas", "--project", "my-proj", "--dataset", "analytics", "pipe.sql")
	assert.Equal(t, 0, resFix.exitCode, "stderr: %s", resFix.stderr)

	after, err := os.ReadFile(qPath)
	require.NoError(t, err)
	assert.Contains(t, string(after), "|> EXTEND")
}

// T3-12: GQL GRAPH_TABLE + CV05 + BQG* + noqa range disable/enable + --fix.
func TestTier3_12_GQLGraphTableNoqaRangeAndFix(t *testing.T) {
	t.Parallel()

	bin := requireBqlint(t)
	env := newIsolatedEnv(t)
	ws := t.TempDir()
	qPath := filepath.Join(ws, "gql.sql")
	sql := strings.Join([]string{
		"-- noqa: disable=BQG001,BQG003",
		"SELECT * FROM GRAPH_TABLE (g MATCH p = (a:Account)-[e:Tr]->*(b:Account) WHERE IS_ACYCLIC(p) AND a.tier = NULL RETURN a)",
		"-- noqa: enable=BQG001,BQG003",
	}, "\n") + "\n"
	writeFile(t, qPath, sql)

	resCheck := runCLI(t, bin, ws, env.env, "", "--format", "json", "gql.sql")
	assert.Equal(t, 1, resCheck.exitCode, "stderr: %s", resCheck.stderr)
	findings := parseJSONFindings(t, resCheck.stdout)
	assert.False(t, tier3HasCode(findings, "BQG001"))
	assert.False(t, tier3HasCode(findings, "BQG003"))
	assert.False(t, tier3HasCode(findings, "BQP004"))
	assert.True(t, tier3HasCode(findings, "CV05"))

	resFix := runCLI(t, bin, ws, env.env, "", "--fix", "--unsafe-fixes", "gql.sql")
	assert.Equal(t, 0, resFix.exitCode, "stderr: %s", resFix.stderr)
	after, err := os.ReadFile(qPath)
	require.NoError(t, err)
	assert.Contains(t, string(after), "a.tier IS NULL")
}

// T3-13: .gitignore + [lint].extend_exclude + CLI --exclude + --respect-gitignore=false + per_file_ignores + nested .bqfmt.toml.
func TestTier3_13_GitignoreExcludePerFileIgnoresAndNestedConfig(t *testing.T) {
	t.Parallel()

	bin := requireBqlint(t)
	env := newIsolatedEnv(t)
	ws := t.TempDir()
	writeFile(t, filepath.Join(ws, ".gitignore"), "git_ign/\n")
	writeFile(t, filepath.Join(ws, ".bqfmt.toml"), "[lint]\nextend_exclude = [\"vendor/**\"]\n\n[lint.per_file_ignores]\n\"git_ign/*.sql\" = [\"BQP004\"]\n")
	writeFile(t, filepath.Join(ws, "sub", ".bqfmt.toml"), "[lint]\nignore = [\"CV04\"]\n")

	writeFile(t, filepath.Join(ws, "vendor", "v.sql"), "SELECT COUNT(1) AS c FROM users\n")
	writeFile(t, filepath.Join(ws, "cli_skip", "c.sql"), "SELECT COUNT(1) AS c FROM users\n")
	writeFile(t, filepath.Join(ws, "git_ign", "g.sql"), "SELECT * FROM users WHERE country = NULL\n") //nolint:unqueryvet // SQL test fixture exercising SELECT *
	writeFile(t, filepath.Join(ws, "sub", "s.sql"), "SELECT COUNT(1) AS c FROM users\n")

	res := runCLI(t, bin, ws, env.env, "", "--respect-gitignore=false", "--exclude", "cli_skip/**", "--format", "json", ".")
	assert.Equal(t, 1, res.exitCode, "stderr: %s", res.stderr)
	findings := parseJSONFindings(t, res.stdout)

	var sawGitIgnCV5 bool
	for _, f := range findings {
		assert.NotContains(t, f.File, "v.sql")
		assert.NotContains(t, f.File, "c.sql")
		assert.NotContains(t, f.File, "s.sql")
		if strings.Contains(f.File, "g.sql") {
			assert.NotEqual(t, "BQP004", f.Code)
			if f.Code == "CV05" {
				sawGitIgnCV5 = true
			}
		}
	}
	assert.True(t, sawGitIgnCV5)
}

// T3-14: TierHybrid refinement (BQP004, BQC001, RF02, AL05) --resolve=false vs --resolve=true + Safe fix upgrade.
func TestTier3_14_TierHybridMonotonicityAndSafeUpgrade(t *testing.T) {
	t.Parallel()

	bin := requireBqlint(t)
	env := newIsolatedEnv(t)
	ws := t.TempDir()
	tier3SetupSchemas(t, ws)
	qPath := filepath.Join(ws, "hyb.sql")
	sql := strings.Join([]string{
		"SELECT * FROM ext_raw;",
		"SELECT order_id FROM orders WHERE order_dt = DATE '2026-03-01' AND tenant_id = 't1' AND user_id NOT IN (SELECT user_id FROM users);",
		"SELECT a.user_id, country FROM users AS a INNER JOIN orders AS b ON a.user_id = b.user_id WHERE b.order_dt = DATE '2026-03-01' AND b.tenant_id = 't1';",
		"SELECT 1 AS c FROM users AS u;",
	}, "\n") + "\n"
	writeFile(t, qPath, sql)

	resAST := runCLI(t, bin, ws, env.env, "", "--resolve=false", "--format", "json", "hyb.sql")
	assert.Equal(t, 1, resAST.exitCode, "stderr: %s", resAST.stderr)
	astF := parseJSONFindings(t, resAST.stdout)
	assert.True(t, tier3HasCode(astF, "BQP004"))
	assert.True(t, tier3HasCode(astF, "BQC001"))

	resRes := runCLI(t, bin, ws, env.env, "", "--resolve=true", "--schema-dir", "./schemas", "--project", "my-proj", "--dataset", "analytics", "--format", "json", "hyb.sql")
	assert.Equal(t, 1, resRes.exitCode, "stderr: %s", resRes.stderr)
	resF := parseJSONFindings(t, resRes.stdout)
	bqp5 := tier3FindByCode(resF, "BQP005")
	require.NotEmpty(t, bqp5)
	assert.Equal(t, "error", bqp5[0].Severity)
	assert.False(t, tier3HasCode(resF, "BQC001"))
	assert.True(t, tier3HasCode(resF, "RF02"))
	assert.True(t, tier3HasCode(resF, "AL05"))

	resFix := runCLI(t, bin, ws, env.env, "", "--resolve=true", "--fix", "--schema-dir", "./schemas", "--project", "my-proj", "--dataset", "analytics", "hyb.sql")
	assert.Equal(t, 1, resFix.exitCode, "BQP005 remains unfixable; stderr=%s", resFix.stderr)
	after, err := os.ReadFile(qPath)
	require.NoError(t, err)
	assert.Contains(t, string(after), "a.country")
	assert.NotContains(t, string(after), "AS u")
}

// T3-15: Partial-catalog --resolve=true + Jinja {{ ref(...) }} graceful fallback.
func TestTier3_15_PartialCatalogResolveWithJinjaFallback(t *testing.T) {
	t.Parallel()

	bin := requireBqlint(t)
	env := newIsolatedEnv(t)
	ws := t.TempDir()
	tier3SetupSchemas(t, ws)

	writeFile(t, filepath.Join(ws, "known_part.sql"), "SELECT order_id FROM orders\n")
	writeFile(t, filepath.Join(ws, "mixed.sql.j2"), "SELECT * FROM {{ ref('orders') }} WHERE country = NULL\n") //nolint:unqueryvet // SQL test fixture exercising SELECT *

	res := runCLI(t, bin, ws, env.env, "", "--resolve=true", "--schema-dir", "./schemas", "--project", "my-proj", "--dataset", "analytics", "--format", "json", "known_part.sql", "mixed.sql.j2")
	assert.Equal(t, 1, res.exitCode, "stderr: %s", res.stderr)
	findings := parseJSONFindings(t, res.stdout)
	assert.False(t, tier3HasCode(findings, "semantic"))
	assert.True(t, tier3HasCode(findings, "BQP002"))
	assert.True(t, tier3HasCode(findings, "BQP004"))
	assert.True(t, tier3HasCode(findings, "CV05"))
}

// T3-16: sarif / github / gitlab reporters paired with --fail-on and multi-file mixed severities.
func TestTier3_16_CIFormatsSarifGithubGitlabWithFailOn(t *testing.T) {
	t.Parallel()

	bin := requireBqlint(t)
	env := newIsolatedEnv(t)
	ws := t.TempDir()
	writeFile(t, filepath.Join(ws, "a_warn.sql"), "SELECT COUNT(1) AS cnt FROM users\n")
	writeFile(t, filepath.Join(ws, "b_info.sql"), "SELECT user_id, user_id + 1 FROM users\n")

	resSarif := runCLI(t, bin, ws, env.env, "", "--format", "sarif", "--fail-on", "error", "a_warn.sql", "b_info.sql")
	assert.Equal(t, 0, resSarif.exitCode, "only warning+info must exit 0 under --fail-on error; stderr=%s", resSarif.stderr)
	rep := parseSARIFReport(t, resSarif.stdout)
	assert.GreaterOrEqual(t, len(rep.Runs[0].Results), 2)

	resGH := runCLI(t, bin, ws, env.env, "", "--format", "github", "--fail-on", "warning", "a_warn.sql", "b_info.sql")
	assert.Equal(t, 1, resGH.exitCode, "stderr: %s", resGH.stderr)
	anns := parseGitHubAnnotations(t, resGH.stdout)
	assert.GreaterOrEqual(t, len(anns), 2)

	resGL := runCLI(t, bin, ws, env.env, "", "--format", "gitlab", "--fail-on", "info", "a_warn.sql", "b_info.sql")
	assert.Equal(t, 1, resGL.exitCode, "stderr: %s", resGL.stderr)
	issues := parseGitLabReport(t, resGL.stdout)
	assert.GreaterOrEqual(t, len(issues), 2)
}

// T3-17: bqlint rules + bqlint rules <CODE> + [lint.rules.*] custom options + select = ["BQN"].
func TestTier3_17_RulesExplainCustomOptionsAndBQNPack(t *testing.T) {
	t.Parallel()

	bin := requireBqlint(t)
	env := newIsolatedEnv(t)
	ws := t.TempDir()

	resList := runCLI(t, bin, ws, env.env, "", "rules")
	assert.Equal(t, 0, resList.exitCode, "stderr: %s", resList.stderr)
	assert.Contains(t, resList.stdout, "BQN003")

	resExplain := runCLI(t, bin, ws, env.env, "", "rules", "BQN003")
	assert.Equal(t, 0, resExplain.exitCode, "stderr: %s", resExplain.stderr)
	assert.Contains(t, resExplain.stdout, "column-iso11179-class-word")

	cfg := strings.Join([]string{
		"[lint]",
		"select = [\"BQN\", \"AL06\", \"CV04\", \"BQP004\"]",
		"",
		"[lint.rules.bqn]",
		"exempt_columns = [\"legacy_col\"]",
		"",
		"[lint.rules.al06]",
		"min_alias_length = 3",
		"",
		"[lint.rules.cv04]",
		"prefer_count = \"1\"",
		"",
		"[lint.rules.bqp004]",
		"exempt_tables = [\"my_proj.analytics.users\"]",
	}, "\n") + "\n"
	writeFile(t, filepath.Join(ws, ".bqfmt.toml"), cfg)
	writeFile(t, filepath.Join(ws, "q.sql"), strings.Join([]string{
		"CREATE TABLE p.ecom_sales_04_anl.order_fact (order_id INT64, legacy_col STRING);",
		"SELECT * FROM my_proj.analytics.users;",
		"SELECT ab.user_id, COUNT(1) AS c FROM users AS ab;",
	}, "\n")+"\n")

	resLint := runCLI(t, bin, ws, env.env, "", "--format", "json", "q.sql")
	assert.Equal(t, 1, resLint.exitCode, "stderr: %s", resLint.stderr)
	findings := parseJSONFindings(t, resLint.stdout)
	assert.False(t, tier3HasCode(findings, "BQN003"))
	assert.False(t, tier3HasCode(findings, "BQP004"))
	assert.False(t, tier3HasCode(findings, "CV04"))
	assert.True(t, tier3HasCode(findings, "AL06"))
}

// T3-18: LSP textDocument/codeAction (source.fixAll.bqpls + codeAction/resolve) + textDocument/formatting + didChangeConfiguration.
func TestTier3_18_LSPCodeActionResolveFormattingAndDidChangeConfig(t *testing.T) {
	t.Parallel()

	env := newIsolatedEnv(t)
	ws, _ := setupStandardWorkspace(t, "")
	client := startLSP(t, ws, env.env)
	defer func() { assert.Equal(t, 0, client.shutdownAndExit(t)) }()

	client.initializeWithLintCaps(t, ws, nil)
	sql := "select count(1) as cnt, tenant_id as tenant_id from events group by tenant_id\n"
	uri := pathToURI(t, filepath.Join(ws, "q.sql"))
	cursor := client.diagCursor()
	client.didOpen(t, uri, "bqlang", sql, 1)
	_, diags, _ := client.waitDiagnostics317(t, uri, cursor, 10*time.Second)
	require.NotEmpty(t, diags)

	rng := lspRange{Start: lspPosition{Line: 0, Character: 0}, End: lspPosition{Line: 0, Character: len(sql) - 1}}
	actions, rpcErr := client.codeAction(t, uri, rng, diags, "source.fixAll.bqpls")
	require.Nil(t, rpcErr)
	require.NotEmpty(t, actions)

	resolved, resErr := client.resolveCodeAction(t, actions[0])
	require.Nil(t, resErr)
	require.NotNil(t, resolved.Edit)
	afterFix := applyTextEdits(sql, resolved.Edit.editsForURI(uri))
	assert.Contains(t, strings.ToUpper(afterFix), "COUNT(*)")
	assert.NotContains(t, afterFix, "tenant_id as tenant_id")

	cursor2 := client.diagCursor()
	client.didChange(t, uri, 2, lspContentChange{Text: afterFix})
	_, _, _ = client.waitDiagnostics317(t, uri, cursor2, 10*time.Second)

	fmtEdits, fmtErr := client.formatting(t, uri, 2, true)
	require.Nil(t, fmtErr)
	afterFmt := applyTextEdits(afterFix, fmtEdits)
	assert.Equal(t, "SELECT COUNT(*) AS cnt, tenant_id\n  FROM events\n GROUP BY tenant_id\n", afterFmt)
	cursor3 := client.diagCursor()
	client.didChange(t, uri, 3, lspContentChange{Text: afterFmt})
	_, diagsAfterFmt, _ := client.waitDiagnostics317(t, uri, cursor3, 10*time.Second)
	secondFmtEdits, secondFmtErr := client.formatting(t, uri, 2, true)
	require.Nil(t, secondFmtErr)
	assert.Empty(t, secondFmtEdits)
	for _, d := range diagsAfterFmt {
		assert.NotEqual(t, "CV04", d.Code)
		assert.NotEqual(t, "AL09", d.Code)
	}

	// Dynamic config toggle via workspace/didChangeConfiguration disables BQP001 -> re-enables as error.
	curOff := client.diagCursor()
	client.notify(t, "workspace/didChangeConfiguration", map[string]any{
		"settings": map[string]any{
			"bqpls": map[string]any{
				"require_partition_filter_severity": "off",
			},
		},
	})
	hasBQP001 := func(diags []lspDiagnostic317, severity int) bool {
		for _, d := range diags {
			if d.Code == "BQP001" && (severity == 0 || d.Severity == severity) {
				return true
			}
		}

		return false
	}

	// Each toggle must eventually be reflected; a publish from the previous
	// state may still arrive after the notification.
	diagsOff := client.waitDiagnostics317Until(t, uri, curOff, 10*time.Second, func(d []lspDiagnostic317) bool {
		return !hasBQP001(d, 0)
	})
	assert.False(t, hasBQP001(diagsOff, 0))

	curErr := client.diagCursor()
	client.notify(t, "workspace/didChangeConfiguration", map[string]any{
		"settings": map[string]any{
			"bqpls": map[string]any{
				"require_partition_filter_severity": "error",
			},
		},
	})
	diagsErr := client.waitDiagnostics317Until(t, uri, curErr, 10*time.Second, func(d []lspDiagnostic317) bool {
		return hasBQP001(d, 1)
	})
	assert.True(t, hasBQP001(diagsErr, 1))
}

// T3-19: Procedural script (BEGIN...CREATE TEMP TABLE...EXCEPTION...ROLLBACK) + --resolve=true + --fix --unsafe-fixes.
func TestTier3_19_ProceduralScriptResolveAndUnsafeFix(t *testing.T) {
	t.Parallel()

	bin := requireBqlint(t)
	env := newIsolatedEnv(t)
	ws := t.TempDir()
	tier3SetupSchemas(t, ws)
	qPath := filepath.Join(ws, "script.sql")
	sql := strings.Join([]string{
		"BEGIN",
		"  DECLARE unused_var INT64 DEFAULT 1;",
		"  CREATE TEMP TABLE tmp_u AS SELECT user_id, CASE WHEN user_id > 0 THEN 1 ELSE NULL END AS flg FROM users;",
		"  SELECT * FROM tmp_u;",
		"  FOR r IN (SELECT user_id FROM tmp_u) DO",
		"    DELETE FROM orders WHERE order_dt = DATE '2026-03-01' AND tenant_id = 't1';",
		"  END FOR;",
		"EXCEPTION WHEN ERROR THEN",
		"  ROLLBACK TRANSACTION;",
		"END;",
	}, "\n") + "\n"
	writeFile(t, qPath, sql)

	resCheck := runCLI(t, bin, ws, env.env, "", "--resolve=true", "--schema-dir", "./schemas", "--project", "my-proj", "--dataset", "analytics", "--format", "json", "script.sql")
	assert.Equal(t, 1, resCheck.exitCode, "stderr: %s", resCheck.stderr)
	findings := parseJSONFindings(t, resCheck.stdout)
	assert.False(t, tier3HasCode(findings, "BQP004"))
	assert.True(t, tier3HasCode(findings, "BQP015"))
	assert.True(t, tier3HasCode(findings, "BQC004"))
	assert.True(t, tier3HasCode(findings, "BQG004"))

	resFix := runCLI(t, bin, ws, env.env, "", "--resolve=true", "--fix", "--unsafe-fixes", "--schema-dir", "./schemas", "--project", "my-proj", "--dataset", "analytics", "script.sql")
	assert.Equal(t, 1, resFix.exitCode, "BQP015 remains unfixable; stderr=%s", resFix.stderr)
	after, err := os.ReadFile(qPath)
	require.NoError(t, err)
	assert.NotContains(t, string(after), "ELSE NULL")
	assert.GreaterOrEqual(t, strings.Count(string(after), "EXCEPTION WHEN ERROR THEN"), 2, "BQC004 must wrap ROLLBACK TRANSACTION in nested BEGIN...EXCEPTION")
}

// T3-20: --stdin-filename + nested .bqfmt.toml + --diff (and exit 2 with positional arg).
func TestTier3_20_StdinFilenameNestedConfigAndDiff(t *testing.T) {
	t.Parallel()

	bin := requireBqlint(t)
	env := newIsolatedEnv(t)
	ws := t.TempDir()
	writeFile(t, filepath.Join(ws, ".bqfmt.toml"), "[lint]\nignore = []\n")
	writeFile(t, filepath.Join(ws, "sub", ".bqfmt.toml"), "[lint]\nignore = [\"BQP004\"]\n\n[lint.per_file_ignores]\n\"special/*.sql\" = [\"CV05\"]\n")
	writeFile(t, filepath.Join(ws, "real.sql"), "SELECT 1 AS ok\n")

	sql := "SELECT * FROM users WHERE country = NULL;\nSELECT COUNT(1) AS cnt FROM users;\n" //nolint:unqueryvet // SQL test fixture exercising SELECT *
	resJSON := runCLI(t, bin, ws, env.env, sql, "--stdin-filename", "sub/special/q.sql", "--format", "json")
	assert.Equal(t, 1, resJSON.exitCode, "stderr: %s", resJSON.stderr)
	findings := parseJSONFindings(t, resJSON.stdout)
	assert.False(t, tier3HasCode(findings, "BQP004"))
	assert.False(t, tier3HasCode(findings, "CV05"))
	assert.True(t, tier3HasCode(findings, "CV04"))
	require.NotEmpty(t, findings)
	assert.Equal(t, "sub/special/q.sql", findings[0].File)

	resDiff := runCLI(t, bin, ws, env.env, sql, "--stdin-filename", "sub/special/q.sql", "--diff")
	assert.Equal(t, 1, resDiff.exitCode, "stderr: %s", resDiff.stderr)
	assert.Contains(t, resDiff.stdout, "COUNT(*)")

	resInvalid := runCLI(t, bin, ws, env.env, sql, "--stdin-filename", "sub/special/q.sql", "real.sql")
	assert.Equal(t, 2, resInvalid.exitCode)
}

// T3-21: Pre-populated cache.db (no schema_dirs) + bqpls check vs bqlint --resolve + --no-cache.
func TestTier3_21_PrepopulatedCacheDBBqplsVsBqlintNoCache(t *testing.T) {
	t.Parallel()

	lintBin := requireBqlint(t)
	plsBin := requireBqpls(t)
	env := newIsolatedEnv(t)
	ws := t.TempDir()
	cacheDir := filepath.Join(ws, "cache")
	writeDiskCacheTable(t, cacheDir, standardEventsSchema(), time.Now())
	writeFile(t, filepath.Join(ws, "q.sql"), "SELECT tenant_id FROM events\n")

	resLint := runCLI(t, lintBin, ws, env.env, "", "--resolve=true", "--no-cache", "--cache-dir", cacheDir, "--project", "my-proj", "--dataset", "analytics", "--format", "json", "q.sql")
	assert.Equal(t, 1, resLint.exitCode, "stderr: %s", resLint.stderr)
	assert.False(t, lintCacheExists(cacheDir), "--no-cache must not create lint_cache.db")
	assert.True(t, catalogCacheExists(cacheDir), "cache.db must remain intact")

	resPls := runCLI(t, plsBin, ws, env.env, "", "check", "--no-cache", "--cache-dir", cacheDir, "--project", "my-proj", "--dataset", "analytics", "--format", "json", "q.sql")
	assert.Equal(t, 1, resPls.exitCode, "stderr: %s", resPls.stderr)
	assert.False(t, lintCacheExists(cacheDir))

	lintFindings := parseJSONFindings(t, resLint.stdout)
	plsFindings := parseJSONFindings(t, resPls.stdout)
	assert.True(t, tier3HasCode(lintFindings, "BQP001"))
	assert.True(t, tier3HasCode(lintFindings, "BQP003"))
	assert.Len(t, plsFindings, len(lintFindings))
}

// T3-22: LSP stale/stripped Diagnostic.Data + workspace/executeCommand (explainRule, applyFixAll) + textDocument/formatting.
func TestTier3_22_LSPStaleDataExecuteCommandAndFormatting(t *testing.T) {
	t.Parallel()

	env := newIsolatedEnv(t)
	ws, _ := setupStandardWorkspace(t, "")
	client := startLSP(t, ws, env.env)
	defer func() { assert.Equal(t, 0, client.shutdownAndExit(t)) }()

	client.initializeWithLintCaps(t, ws, nil)

	explainRaw, explainErr := client.executeCommand(t, "bqpls.explainRule", "CV04")
	require.Nil(t, explainErr)
	assert.Contains(t, string(explainRaw), "CV04")
	assert.Contains(t, string(explainRaw), "count-rows-style")

	sqlV1 := "select count(1) as cnt from users\n"
	uri := pathToURI(t, filepath.Join(ws, "q.sql"))
	cursor1 := client.diagCursor()
	client.didOpen(t, uri, "bqlang", sqlV1, 1)
	_, diagsV1, _ := client.waitDiagnostics317(t, uri, cursor1, 10*time.Second)
	require.NotEmpty(t, diagsV1)

	strippedV1 := slices.Clone(diagsV1)
	for i := range strippedV1 {
		strippedV1[i].Data = nil
	}

	sqlV2 := "select count(0) as cnt from users\n"
	cursor2 := client.diagCursor()
	client.didChange(t, uri, 2, lspContentChange{Text: sqlV2})
	_, diagsV2, _ := client.waitDiagnostics317(t, uri, cursor2, 10*time.Second)
	require.NotEmpty(t, diagsV2)

	// Stale/stripped Diagnostic.Data from v1 must fall back to v2 buffer recompute.
	rng := lspRange{Start: lspPosition{Line: 0, Character: 0}, End: lspPosition{Line: 0, Character: len(sqlV2) - 1}}
	quickActions, qaErr := client.codeAction(t, uri, rng, strippedV1, "quickfix")
	require.Nil(t, qaErr)
	require.NotEmpty(t, quickActions)

	var recomputed bool
	for _, act := range quickActions {
		if strings.Contains(act.Title, "Disable") || strings.Contains(act.Title, "noqa") {
			continue
		}
		resolved := act
		if resolved.Edit == nil {
			var resErr *rpcError
			resolved, resErr = client.resolveCodeAction(t, act)
			require.Nil(t, resErr)
		}
		if resolved.Edit != nil && strings.EqualFold(applyTextEdits(sqlV2, resolved.Edit.editsForURI(uri)), "select COUNT(*) as cnt from users\n") {
			recomputed = true
		}
	}
	assert.True(t, recomputed, "stripped stale Diagnostic.Data must recompute against v2 buffer")

	// Stale v1 source.fixAll.bqpls action must either reject cleanly or resolve against v2.
	staleFixAll, sErr := client.codeAction(t, uri, rng, diagsV1, "source.fixAll.bqpls")
	require.Nil(t, sErr)
	require.NotEmpty(t, staleFixAll)
	resolvedStale, rsErr := client.resolveCodeAction(t, staleFixAll[0])
	if rsErr != nil {
		assert.Contains(t, []int{-32602, -32801}, rsErr.Code)
	} else {
		require.NotNil(t, resolvedStale.Edit)
		assert.True(t, strings.EqualFold("select COUNT(*) as cnt from users\n", applyTextEdits(sqlV2, resolvedStale.Edit.editsForURI(uri))), "got %q", applyTextEdits(sqlV2, resolvedStale.Edit.editsForURI(uri)))
	}

	// bqpls.applyFixAll sends workspace/applyEdit fixing v2, then textDocument/formatting converges cleanly.
	_, fixAllErr := client.executeCommand(t, "bqpls.applyFixAll", uri)
	require.Nil(t, fixAllErr)

	client.stateMu.Lock()
	reqs := slices.Clone(client.serverRequests)
	client.stateMu.Unlock()

	var afterFix string
	for _, req := range reqs {
		if req.Method == "workspace/applyEdit" {
			var params struct {
				Edit lspWorkspaceEdit `json:"edit"`
			}
			if uErr := json.Unmarshal(req.Params, &params); uErr == nil {
				edits := params.Edit.editsForURI(uri)
				if len(edits) > 0 {
					afterFix = applyTextEdits(sqlV2, edits)
				}
			}
		}
	}
	require.Contains(t, strings.ToUpper(afterFix), "COUNT(*)")

	cursor3 := client.diagCursor()
	client.didChange(t, uri, 3, lspContentChange{Text: afterFix})
	_, diagsV3, _ := client.waitDiagnostics317(t, uri, cursor3, 10*time.Second)
	for _, d := range diagsV3 {
		assert.NotEqual(t, "CV04", d.Code)
	}

	fmtEdits, fmtErr := client.formatting(t, uri, 2, true)
	require.Nil(t, fmtErr)
	afterFmt := applyTextEdits(afterFix, fmtEdits)
	assert.Equal(t, "SELECT COUNT(*) AS cnt\n  FROM users\n", afterFmt)

	cursor4 := client.diagCursor()
	client.didChange(t, uri, 4, lspContentChange{Text: afterFmt})
	_, diagsV4, _ := client.waitDiagnostics317(t, uri, cursor4, 10*time.Second)
	assert.Empty(t, diagsV4)

	fmtEdits2, fmtErr2 := client.formatting(t, uri, 2, true)
	require.Nil(t, fmtErr2)
	assert.Empty(t, fmtEdits2)
}
