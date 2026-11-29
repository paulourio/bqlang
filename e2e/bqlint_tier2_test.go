//go:build bqlint_e2e

package e2e_test

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func tier2HasCode(findings []cliFinding, code string) bool {
	for _, f := range findings {
		if f.Code == code {
			return true
		}
	}

	return false
}

func tier2FindByCode(findings []cliFinding, code string) []cliFinding {
	var out []cliFinding
	for _, f := range findings {
		if f.Code == code {
			out = append(out, f)
		}
	}

	return out
}

func tier2HasCodeAtLine(findings []cliFinding, code string, line int) bool {
	for _, f := range findings {
		if f.Code == code && f.Line == line {
			return true
		}
	}

	return false
}

func tier2OrdersSchema() schemaTableSpec {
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

func tier2MetricsSchema() schemaTableSpec {
	return schemaTableSpec{
		Kind: "bigquery#table",
		ID:   "my-proj:analytics.metrics",
		TableReference: schemaTableRef{
			ProjectID: "my-proj",
			DatasetID: "analytics",
			TableID:   "metrics",
		},
		Type: "TABLE",
		Schema: schemaTableSchema{
			Fields: []schemaFieldSpec{
				{Name: "a", Type: "INT64", Mode: "REQUIRED"},
				{Name: "b", Type: "INT64", Mode: "REQUIRED"},
				{Name: "score", Type: "FLOAT64", Mode: "NULLABLE"},
				{Name: "amount", Type: "FLOAT64", Mode: "NULLABLE"},
				{Name: "qty", Type: "INT64", Mode: "NULLABLE"},
			},
		},
	}
}

func tier2SetupResolveSchemas(t *testing.T, ws string) {
	t.Helper()

	schemaDir := filepath.Join(ws, "schemas")
	writeSchemaTableJSON(t, filepath.Join(schemaDir, "my-proj.analytics.users.json"), usersSchema())
	writeSchemaTableJSON(t, filepath.Join(schemaDir, "my-proj.analytics.events.json"), standardEventsSchema())
	writeSchemaTableJSON(t, filepath.Join(schemaDir, "my-proj.analytics.orders.json"), tier2OrdersSchema())
	writeSchemaTableJSON(t, filepath.Join(schemaDir, "my-proj.analytics.metrics.json"), tier2MetricsSchema())
}

func tier2LayerCorpusSchemas(t *testing.T, ws string, includeStrict bool) {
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

func tier2AssertNoCacheDB(t *testing.T, roots ...string) {
	t.Helper()

	for _, root := range roots {
		var found bool
		err := filepath.WalkDir(root, func(_ string, d fs.DirEntry, wErr error) error {
			if wErr == nil && !d.IsDir() && d.Name() == "cache.db" {
				found = true
			}

			return nil
		})
		require.NoError(t, err)
		assert.False(t, found, "unexpected cache.db created under %s", root)
	}
}

// --- FA01: CLI Profiles & Input Boundaries (6 Subtests) ---

func TestTier2_FA01_CLIProfilesAndInputBoundaries(t *testing.T) {
	t.Parallel()

	t.Run("empty_and_whitespace_only_files", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		writeFile(t, filepath.Join(ws, "empty.sql"), "")
		writeFile(t, filepath.Join(ws, "ws.sql"), "   \n\t\r\n   \n")

		res := runCLI(t, bin, ws, env.env, "", "--format", "json", "empty.sql", "ws.sql")
		assert.Equal(t, 0, res.exitCode, "stderr: %s", res.stderr)
		assert.Empty(t, parseJSONFindings(t, res.stdout))
	})

	t.Run("comment_only_and_stale_noqa_comment", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		writeFile(t, filepath.Join(ws, "comment.sql"), "-- pure comment header\n/* block comment */\n")
		writeFile(t, filepath.Join(ws, "stale_noqa.sql"), "-- noqa: BQP004\n")
		writeFile(t, filepath.Join(ws, "legacy_comment.sql"), "#legacySQL\n")

		resClean := runCLI(t, bin, ws, env.env, "", "--format", "json", "comment.sql")
		assert.Equal(t, 0, resClean.exitCode, "stderr: %s", resClean.stderr)
		assert.Empty(t, parseJSONFindings(t, resClean.stdout))

		resStale := runCLI(t, bin, ws, env.env, "", "--format", "json", "stale_noqa.sql")
		assert.Equal(t, 1, resStale.exitCode, "stderr: %s", resStale.stderr)
		assert.True(t, tier2HasCode(parseJSONFindings(t, resStale.stdout), "BQL001"))

		resLegacy := runCLI(t, bin, ws, env.env, "", "--format", "json", "legacy_comment.sql")
		assert.Equal(t, 1, resLegacy.exitCode, "stderr: %s", resLegacy.stderr)
		assert.True(t, tier2HasCode(parseJSONFindings(t, resLegacy.stdout), "BQI011"))
	})

	t.Run("crlf_non_utf8_and_unicode_emoji", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		crlfSQL := "SELECT user_id\r\nFROM users\r\nWHERE country = NULL\r\n"
		writeFile(t, filepath.Join(ws, "crlf.sql"), crlfSQL)
		emojiSQL := "SELECT '😀🚀' AS icon, COUNT(1) AS cnt FROM users\n"
		writeFile(t, filepath.Join(ws, "emoji.sql"), emojiSQL)

		rawPath := filepath.Join(ws, "bad_utf8.sql")
		require.NoError(t, os.WriteFile(rawPath, []byte("SELECT '\xff\xfe' AS raw_bytes, COUNT(1) AS cnt FROM users\n"), 0o600))

		resCRLF := runCLI(t, bin, ws, env.env, "", "--format", "json", "crlf.sql")
		assert.Equal(t, 1, resCRLF.exitCode, "stderr: %s", resCRLF.stderr)
		cv5 := tier2FindByCode(parseJSONFindings(t, resCRLF.stdout), "CV05")
		require.NotEmpty(t, cv5)
		assert.Equal(t, 3, cv5[0].Line)

		resEmoji := runCLI(t, bin, ws, env.env, "", "--format", "json", "emoji.sql")
		assert.Equal(t, 1, resEmoji.exitCode, "stderr: %s", resEmoji.stderr)
		cv4 := tier2FindByCode(parseJSONFindings(t, resEmoji.stdout), "CV04")
		require.Len(t, cv4, 1)
		wantStart := utf16PosAt(t, emojiSQL, "COUNT(1)")
		wantEnd := utf16PosAfter(t, emojiSQL, "COUNT(1)")
		assert.Equal(t, wantStart.Line+1, cv4[0].Line)
		assert.Equal(t, wantStart.Character+1, cv4[0].Column)
		assert.Equal(t, wantEnd.Line+1, cv4[0].EndLine)
		assert.Equal(t, wantEnd.Character+1, cv4[0].EndColumn)

		resBadUTF8 := runCLI(t, bin, ws, env.env, "", "--format", "json", "bad_utf8.sql")
		assert.LessOrEqual(t, resBadUTF8.exitCode, 1, "non-UTF8 bytes must not crash bqlint; stderr=%s", resBadUTF8.stderr)
		assert.NotEmpty(t, parseJSONFindings(t, resBadUTF8.stdout))
	})

	t.Run("huge_multi_statement_125_statements", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()

		var b strings.Builder
		for i := range 124 {
			fmt.Fprintf(&b, "SELECT %d AS n;\n", i+1)
		}
		b.WriteString("SELECT COUNT(1) AS cnt FROM users;\n")
		writeFile(t, filepath.Join(ws, "huge.sql"), b.String())

		res := runCLI(t, bin, ws, env.env, "", "--format", "json", "huge.sql")
		assert.Equal(t, 1, res.exitCode, "stderr: %s", res.stderr)
		findings := parseJSONFindings(t, res.stdout)
		cv4 := tier2FindByCode(findings, "CV04")
		require.Len(t, cv4, 1)
		assert.Equal(t, 125, cv4[0].Line)
	})

	t.Run("invalid_cli_flags_exit_2", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		writeFile(t, filepath.Join(ws, "q.sql"), "SELECT 1 AS ok\n")

		badInvocations := [][]string{
			{"--timeout=0s", "q.sql"},
			{"--stdin-filename", "sub/q.sql", "q.sql"},
			{"--format", "xml", "q.sql"},
			{"--fail-on", "fatal", "q.sql"},
			{"--schema-dir", "   ", "q.sql"},
			{"--config", "does_not_exist.toml", "q.sql"},
			{"missing_file.sql"},
			{"--unknown-flag-xyz", "q.sql"},
		}
		for _, args := range badInvocations {
			res := runCLI(t, bin, ws, env.env, "", args...)
			assert.Equal(t, 2, res.exitCode, "expected exit 2 for args %v, got stdout=%s stderr=%s", args, res.stdout, res.stderr)
			assert.NotEmpty(t, res.stderr, "expected diagnostic on stderr for args %v", args)
		}
	})

	t.Run("bqpls_check_resolve_false_no_cache_and_raw_stdin", func(t *testing.T) {
		t.Parallel()

		plsBin := requireBqpls(t)
		lintBin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		tier2SetupResolveSchemas(t, ws)
		writeFile(t, filepath.Join(ws, ".bqfmt.toml"), "[lsp]\ndefault_project = \"my-proj\"\ndefault_dataset = \"analytics\"\nschema_dirs = [\"./schemas\"]\nbigquery_api_enabled = false\n")
		writeFile(t, filepath.Join(ws, "q.sql"), "SELECT tenant_id FROM events\n")

		resPls := runCLI(t, plsBin, ws, env.env, "", "check", "--resolve=false", "--format", "json", "q.sql")
		assert.Equal(t, 0, resPls.exitCode, "stderr: %s", resPls.stderr)
		assert.Empty(t, parseJSONFindings(t, resPls.stdout))
		tier2AssertNoCacheDB(t, filepath.Dir(env.home), ws)

		resStdin := runCLI(t, lintBin, ws, env.env, "SELECT COUNT(1) AS c FROM users\n", "--format", "json")
		assert.Equal(t, 1, resStdin.exitCode, "stderr: %s", resStdin.stderr)
		assert.True(t, tier2HasCode(parseJSONFindings(t, resStdin.stdout), "CV04"))
	})
}

// --- FA02: SQLFluff Rule Boundaries (5 Subtests) ---

func TestTier2_FA02_SQLFluffBoundaries(t *testing.T) {
	t.Parallel()

	t.Run("al05_struct_and_wildcard_exemptions", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		sql := strings.Join([]string{
			"SELECT a FROM users AS a;",
			"SELECT TO_JSON(a) AS j FROM users AS a;",
			"SELECT a.* FROM users AS a;",
			"SELECT 1 AS c FROM users AS unused;",
		}, "\n") + "\n"
		writeFile(t, filepath.Join(ws, "al05.sql"), sql)

		res := runCLI(t, bin, ws, env.env, "", "--select", "AL05", "--format", "json", "al05.sql")
		assert.Equal(t, 1, res.exitCode, "stderr: %s", res.stderr)
		findings := parseJSONFindings(t, res.stdout)
		assert.False(t, tier2HasCodeAtLine(findings, "AL05", 1))
		assert.False(t, tier2HasCodeAtLine(findings, "AL05", 2))
		assert.False(t, tier2HasCodeAtLine(findings, "AL05", 3))
		assert.True(t, tier2HasCodeAtLine(findings, "AL05", 4))
	})

	t.Run("am06_am07_and_st08_exemptions", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		sql := strings.Join([]string{
			"SELECT user_id, country, COUNT(*) AS cnt FROM users GROUP BY ALL;",
			"SELECT 1 AS a, 2 AS b UNION ALL BY NAME SELECT 3 AS a;",
			"SELECT DISTINCT (country).TRIM(), user_id FROM users;",
			"SELECT DISTINCT(user_id), country FROM users;",
		}, "\n") + "\n"
		writeFile(t, filepath.Join(ws, "exempt.sql"), sql)

		res := runCLI(t, bin, ws, env.env, "", "--select", "AM06,AM07,ST08", "--format", "json", "exempt.sql")
		assert.Equal(t, 1, res.exitCode, "stderr: %s", res.stderr)
		findings := parseJSONFindings(t, res.stdout)
		assert.False(t, tier2HasCode(findings, "AM06"))
		assert.False(t, tier2HasCode(findings, "AM07"))
		assert.False(t, tier2HasCodeAtLine(findings, "ST08", 3))
		assert.True(t, tier2HasCodeAtLine(findings, "ST08", 4))
	})

	t.Run("cv02_chained_ifnull_and_st10_dml_where_true", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		sql := strings.Join([]string{
			"SELECT (country).IFNULL('US') AS c FROM users;",
			"SELECT IFNULL(country, 'US') AS c FROM users;",
			"DELETE FROM users WHERE TRUE;",
			"SELECT user_id FROM users WHERE 1 = 1;",
		}, "\n") + "\n"
		writeFile(t, filepath.Join(ws, "cv_st.sql"), sql)

		res := runCLI(t, bin, ws, env.env, "", "--select", "CV02,ST10", "--format", "json", "cv_st.sql")
		assert.Equal(t, 1, res.exitCode, "stderr: %s", res.stderr)
		findings := parseJSONFindings(t, res.stdout)
		assert.False(t, tier2HasCodeAtLine(findings, "CV02", 1))
		assert.True(t, tier2HasCodeAtLine(findings, "CV02", 2))
		assert.False(t, tier2HasCodeAtLine(findings, "ST10", 3))
		assert.True(t, tier2HasCodeAtLine(findings, "ST10", 4))
	})

	t.Run("rf01_struct_field_and_rf05_gcp_project_path", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		tier2SetupResolveSchemas(t, ws)
		sql := strings.Join([]string{
			"SELECT user_ctx.user_id FROM events WHERE event_date = DATE '2026-03-01';",
			"SELECT tenant_id FROM `my-proj.analytics.events_*` WHERE _TABLE_SUFFIX = '2026';",
			"SELECT 1 AS `bad col`;",
		}, "\n") + "\n"
		writeFile(t, filepath.Join(ws, "rf.sql"), sql)

		res := runCLI(t, bin, ws, env.env, "", "--resolve=true", "--select", "RF01,RF05", "--schema-dir", "./schemas", "--project", "my-proj", "--dataset", "analytics", "--format", "json", "rf.sql")
		assert.Equal(t, 1, res.exitCode, "stderr: %s", res.stderr)
		findings := parseJSONFindings(t, res.stdout)
		assert.False(t, tier2HasCodeAtLine(findings, "RF01", 1))
		assert.False(t, tier2HasCodeAtLine(findings, "RF05", 2))
		assert.True(t, tier2HasCodeAtLine(findings, "RF05", 3))
	})

	t.Run("al06_and_cv01_boundary_lengths_and_styles", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		writeFile(t, filepath.Join(ws, ".bqfmt.toml"), "[lint.rules.al06]\nmin_alias_length = 2\nmax_alias_length = 4\n\n[lint.rules.cv01]\npreferred_not_equal_style = \"ansi\"\n")
		sql := strings.Join([]string{
			"SELECT a.user_id FROM users AS a WHERE a.country != 'US';",
			"SELECT us.user_id FROM users AS us WHERE us.country <> 'US';",
			"SELECT usrs.user_id FROM users AS usrs WHERE usrs.country <> 'US';",
			"SELECT users_x.user_id FROM users AS users_x WHERE users_x.country <> 'US';",
		}, "\n") + "\n"
		writeFile(t, filepath.Join(ws, "bounds.sql"), sql)

		res := runCLI(t, bin, ws, env.env, "", "--select", "AL06,CV01", "--format", "json", "bounds.sql")
		assert.Equal(t, 1, res.exitCode, "stderr: %s", res.stderr)
		findings := parseJSONFindings(t, res.stdout)
		assert.True(t, tier2HasCodeAtLine(findings, "AL06", 1))
		assert.True(t, tier2HasCodeAtLine(findings, "CV01", 1))
		assert.False(t, tier2HasCodeAtLine(findings, "AL06", 2))
		assert.False(t, tier2HasCodeAtLine(findings, "CV01", 2))
		assert.False(t, tier2HasCodeAtLine(findings, "AL06", 3))
		assert.True(t, tier2HasCodeAtLine(findings, "AL06", 4))
	})
}

// --- FA03: BigQuery Perf & Correctness Boundaries (6 Subtests) ---

func TestTier2_FA03_BQPerfCorrectnessBoundaries(t *testing.T) {
	t.Parallel()

	t.Run("bqp004_exemptions_cte_temp_exists_count_except", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		sql := strings.Join([]string{
			"WITH c AS (SELECT user_id FROM users) SELECT * FROM c;",
			"CREATE TEMP TABLE tmp AS SELECT user_id FROM users; SELECT * FROM tmp;",
			"SELECT 1 AS ok FROM orders WHERE EXISTS (SELECT * FROM users);",
			"SELECT COUNT(*) AS cnt FROM users;",
			"SELECT * EXCEPT(country) FROM users;",
		}, "\n") + "\n"
		writeFile(t, filepath.Join(ws, "exempt.sql"), sql)

		res := runCLI(t, bin, ws, env.env, "", "--select", "BQP004", "--format", "json", "exempt.sql")
		assert.Equal(t, 0, res.exitCode, "stderr: %s", res.stderr)
		assert.Empty(t, parseJSONFindings(t, res.stdout))
	})

	t.Run("bqp006_prunable_wrappers_exempt_vs_non_prunable", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		sql := strings.Join([]string{
			"SELECT id FROM tbl WHERE DATE(event_ts) >= DATE '2026-03-01';",
			"SELECT id FROM tbl WHERE TIMESTAMP_TRUNC(event_ts, DAY) >= TIMESTAMP '2026-03-01';",
			"SELECT id FROM tbl WHERE FORMAT_DATE('%Y%m', event_dt) = '202603';",
		}, "\n") + "\n"
		writeFile(t, filepath.Join(ws, "part_wrap.sql"), sql)

		res := runCLI(t, bin, ws, env.env, "", "--select", "BQP006", "--format", "json", "part_wrap.sql")
		assert.Equal(t, 1, res.exitCode, "stderr: %s", res.stderr)
		findings := parseJSONFindings(t, res.stdout)
		assert.False(t, tier2HasCodeAtLine(findings, "BQP006", 1))
		assert.False(t, tier2HasCodeAtLine(findings, "BQP006", 2))
		assert.True(t, tier2HasCodeAtLine(findings, "BQP006", 3))
	})

	t.Run("bqp007_and_bqp010_exemptions", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		sql := strings.Join([]string{
			"SELECT job_id FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT WHERE creation_time >= TIMESTAMP_SUB(CURRENT_TIMESTAMP(), INTERVAL 1 DAY);",
			"SELECT graph_name FROM `region-us`.INFORMATION_SCHEMA.PROPERTY_GRAPHS;",
			"WITH tot AS (SELECT COUNT(*) AS n FROM orders) SELECT a.user_id, tot.n FROM users AS a CROSS JOIN tot;",
			"SELECT job_id FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT;",
			"SELECT a.user_id, b.order_id FROM users AS a CROSS JOIN orders AS b;",
		}, "\n") + "\n"
		writeFile(t, filepath.Join(ws, "bqp_ex.sql"), sql)

		res := runCLI(t, bin, ws, env.env, "", "--select", "BQP007,BQP010", "--format", "json", "bqp_ex.sql")
		assert.Equal(t, 1, res.exitCode, "stderr: %s", res.stderr)
		findings := parseJSONFindings(t, res.stdout)
		assert.False(t, tier2HasCodeAtLine(findings, "BQP007", 1))
		assert.False(t, tier2HasCodeAtLine(findings, "BQP007", 2))
		assert.False(t, tier2HasCodeAtLine(findings, "BQP010", 3))
		assert.True(t, tier2HasCodeAtLine(findings, "BQP007", 4))
		assert.True(t, tier2HasCodeAtLine(findings, "BQP010", 5))
	})

	t.Run("bqc001_is_not_null_and_required_suppression", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		tier2SetupResolveSchemas(t, ws)
		writeFile(t, filepath.Join(ws, "ast_ok.sql"), "SELECT user_id FROM users WHERE user_id NOT IN (SELECT user_id FROM orders WHERE user_id IS NOT NULL)\n")
		writeFile(t, filepath.Join(ws, "req.sql"), "SELECT order_id FROM orders WHERE order_dt = DATE '2026-03-01' AND tenant_id = 't1' AND user_id NOT IN (SELECT user_id FROM users)\n")

		resAST := runCLI(t, bin, ws, env.env, "", "--select", "BQC001", "--format", "json", "ast_ok.sql")
		assert.Equal(t, 0, resAST.exitCode, "stderr: %s", resAST.stderr)
		assert.Empty(t, parseJSONFindings(t, resAST.stdout))

		resReqUnresolved := runCLI(t, bin, ws, env.env, "", "--resolve=false", "--select", "BQC001", "--format", "json", "req.sql")
		assert.Equal(t, 1, resReqUnresolved.exitCode, "stderr: %s", resReqUnresolved.stderr)
		assert.True(t, tier2HasCode(parseJSONFindings(t, resReqUnresolved.stdout), "BQC001"))

		resReqResolved := runCLI(t, bin, ws, env.env, "", "--resolve=true", "--select", "BQC001", "--schema-dir", "./schemas", "--project", "my-proj", "--dataset", "analytics", "--format", "json", "req.sql")
		assert.Equal(t, 0, resReqResolved.exitCode, "stderr: %s", resReqResolved.stderr)
		assert.Empty(t, parseJSONFindings(t, resReqResolved.stdout))
	})

	t.Run("bqc003_merge_guarded_vs_unguarded_delete", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		writeFile(t, filepath.Join(ws, "bad_merge.sql"), "MERGE INTO orders AS t USING stg AS s ON t.order_dt >= DATE '2026-03-01' AND t.order_id = s.order_id WHEN NOT MATCHED BY SOURCE THEN DELETE\n")
		writeFile(t, filepath.Join(ws, "safe_merge.sql"), "MERGE INTO orders AS t USING stg AS s ON t.order_id = s.order_id WHEN NOT MATCHED BY SOURCE AND t.order_dt >= DATE '2026-03-01' THEN DELETE\n")

		resBad := runCLI(t, bin, ws, env.env, "", "--select", "BQC003", "--format", "json", "bad_merge.sql")
		assert.Equal(t, 1, resBad.exitCode, "stderr: %s", resBad.stderr)
		bqc3 := tier2FindByCode(parseJSONFindings(t, resBad.stdout), "BQC003")
		require.NotEmpty(t, bqc3)
		assert.Equal(t, "error", bqc3[0].Severity)

		resSafe := runCLI(t, bin, ws, env.env, "", "--select", "BQC003", "--format", "json", "safe_merge.sql")
		assert.Equal(t, 0, resSafe.exitCode, "stderr: %s", resSafe.stderr)
		assert.Empty(t, parseJSONFindings(t, resSafe.stdout))
	})

	t.Run("bqc004_and_bqc005_transaction_boundaries", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		writeFile(t, filepath.Join(ws, "shielded.sql"), "DECLARE in_tx BOOL DEFAULT FALSE; BEGIN BEGIN TRANSACTION; SET in_tx = TRUE; CREATE TEMP TABLE tmp (x INT64); COMMIT TRANSACTION; SET in_tx = FALSE; EXCEPTION WHEN ERROR THEN IF in_tx THEN ROLLBACK TRANSACTION; END IF; END;\n")
		writeFile(t, filepath.Join(ws, "unshielded.sql"), "BEGIN BEGIN TRANSACTION; CREATE TABLE p.ds.perm (x INT64); COMMIT TRANSACTION; EXCEPTION WHEN ERROR THEN ROLLBACK TRANSACTION; END;\n")

		resOK := runCLI(t, bin, ws, env.env, "", "--select", "BQC004,BQC005", "--format", "json", "shielded.sql")
		assert.Equal(t, 0, resOK.exitCode, "stderr: %s", resOK.stderr)
		assert.Empty(t, parseJSONFindings(t, resOK.stdout))

		resBad := runCLI(t, bin, ws, env.env, "", "--select", "BQC004,BQC005", "--format", "json", "unshielded.sql")
		assert.Equal(t, 1, resBad.exitCode, "stderr: %s", resBad.stderr)
		findings := parseJSONFindings(t, resBad.stdout)
		assert.True(t, tier2HasCode(findings, "BQC004"))
		assert.True(t, tier2HasCode(findings, "BQC005"))
	})
}

// --- FA04: ML, Graph/GQL, Idioms, Naming & Meta Boundaries (5 Subtests) ---

func TestTier2_FA04_MLGraphIdiomNamingMetaBoundaries(t *testing.T) {
	t.Parallel()

	t.Run("bqm_bounded_vs_unbounded_ai_and_ml_over", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		cleanML := strings.Join([]string{
			"CREATE OR REPLACE MODEL m TRANSFORM (ML.STANDARD_SCALER(x) OVER () AS sx, y) OPTIONS (model_type = 'LINEAR_REG', input_label_cols = ['y']) AS (SELECT x, y FROM t);",
			"SELECT id, AI.GENERATE(txt, connection_id => 'us.conn').result AS res FROM feedback WHERE dt >= DATE '2026-03-01';",
			"CREATE TEMP TABLE emb AS SELECT id, AI.EMBED(txt, connection_id => 'us.conn', endpoint => 'gemini-embedding-001').result AS v FROM items WHERE id > 0;",
			"SELECT a.id FROM emb AS a INNER JOIN emb AS b ON a.id < b.id;",
		}, "\n") + "\n"
		writeFile(t, filepath.Join(ws, "clean_ml.sql"), cleanML)

		res := runCLI(t, bin, ws, env.env, "", "--select", "BQM", "--format", "json", "clean_ml.sql")
		assert.Equal(t, 0, res.exitCode, "stderr: %s", res.stderr)
		assert.Empty(t, parseJSONFindings(t, res.stdout))
	})

	t.Run("bqg001_quantifier_bound_10_vs_11_and_custom_bound", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		writeFile(t, filepath.Join(ws, "ok10.sql"), "SELECT * FROM GRAPH_TABLE (g MATCH p = (a:Account)-[e:Tr]->{1, 10}(b:Account) WHERE IS_ACYCLIC(p) RETURN a.id AS id)\n")  //nolint:unqueryvet // SQL test fixture exercising SELECT *
		writeFile(t, filepath.Join(ws, "bad11.sql"), "SELECT * FROM GRAPH_TABLE (g MATCH p = (a:Account)-[e:Tr]->{1, 11}(b:Account) WHERE IS_ACYCLIC(p) RETURN a.id AS id)\n") //nolint:unqueryvet // SQL test fixture exercising SELECT *

		resOK := runCLI(t, bin, ws, env.env, "", "--select", "BQG", "--format", "json", "ok10.sql")
		assert.Equal(t, 0, resOK.exitCode, "stderr: %s", resOK.stderr)
		assert.Empty(t, parseJSONFindings(t, resOK.stdout))

		resBad := runCLI(t, bin, ws, env.env, "", "--select", "BQG", "--format", "json", "bad11.sql")
		assert.Equal(t, 1, resBad.exitCode, "stderr: %s", resBad.stderr)
		assert.True(t, tier2HasCode(parseJSONFindings(t, resBad.stdout), "BQG001"))

		writeFile(t, filepath.Join(ws, ".bqfmt.toml"), "[lint.rules.bqg001]\nmax_quantifier_bound = 3\n")
		writeFile(t, filepath.Join(ws, "four.sql"), "SELECT * FROM GRAPH_TABLE (g MATCH p = (a:Account)-[e:Tr]->{1, 4}(b:Account) WHERE IS_ACYCLIC(p) RETURN a.id AS id)\n") //nolint:unqueryvet // SQL test fixture exercising SELECT *
		resCustom := runCLI(t, bin, ws, env.env, "", "--select", "BQG001", "--format", "json", "four.sql")
		assert.Equal(t, 1, resCustom.exitCode, "stderr: %s", resCustom.stderr)
		assert.True(t, tier2HasCode(parseJSONFindings(t, resCustom.stdout), "BQG001"))
	})

	t.Run("bqi002_safe_count_vs_unsafe_ungrouped_sum", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		qPath := filepath.Join(ws, "bqi2.sql")
		writeFile(t, qPath, "SELECT COUNT(CASE WHEN country = 'US' THEN 1 END) AS c1, SUM(CASE WHEN country = 'CA' THEN 1 ELSE 0 END) AS c2 FROM users\n")

		resSafe := runCLI(t, bin, ws, env.env, "", "--select", "BQI002", "--fail-on", "info", "--fix", qPath)
		assert.Equal(t, 1, resSafe.exitCode, "ungrouped SUM(CASE...) is Unsafe and must remain after Safe-only --fix; stderr=%s", resSafe.stderr)
		afterSafe, err := os.ReadFile(qPath)
		require.NoError(t, err)
		assert.Contains(t, string(afterSafe), "COUNTIF(country = 'US')")
		assert.Contains(t, string(afterSafe), "SUM(CASE")

		resUnsafe := runCLI(t, bin, ws, env.env, "", "--select", "BQI002", "--fail-on", "info", "--fix", "--unsafe-fixes", qPath)
		assert.Equal(t, 0, resUnsafe.exitCode, "stderr: %s", resUnsafe.stderr)
		afterUnsafe, err := os.ReadFile(qPath)
		require.NoError(t, err)
		assert.Contains(t, string(afterUnsafe), "COUNTIF(country = 'CA')")
	})

	t.Run("bqn_optin_and_custom_exempt_columns", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		writeFile(t, filepath.Join(ws, ".bqfmt.toml"), "[lint.rules.bqn]\nexempt_columns = [\"legacy_col\"]\n")
		writeFile(t, filepath.Join(ws, "good_bqn.sql"), "CREATE SCHEMA p.ecom_sales_04_anl;\nCREATE TABLE p.ecom_sales_04_anl.order_fact (order_id INT64, legacy_col STRING, created_dt DATE);\n")
		writeFile(t, filepath.Join(ws, "bad_bqn.sql"), "CREATE TABLE p.ecom_sales_04_anl.order_fact (order_id INT64, bad_col STRING);\n")

		resGood := runCLI(t, bin, ws, env.env, "", "--select", "BQN", "--format", "json", "good_bqn.sql")
		assert.Equal(t, 0, resGood.exitCode, "stderr: %s", resGood.stderr)
		assert.Empty(t, parseJSONFindings(t, resGood.stdout))

		resBad := runCLI(t, bin, ws, env.env, "", "--select", "BQN", "--format", "json", "bad_bqn.sql")
		assert.Equal(t, 1, resBad.exitCode, "stderr: %s", resBad.stderr)
		assert.True(t, tier2HasCode(parseJSONFindings(t, resBad.stdout), "BQN003"))
	})

	t.Run("bql003_optin_format_drift_fix_convergence", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		qPath := filepath.Join(ws, "drift.sql")
		writeFile(t, qPath, "select   user_id   from   users\n")

		resDef := runCLI(t, bin, ws, env.env, "", "--format", "json", "drift.sql")
		assert.Equal(t, 0, resDef.exitCode, "BQL003 must be opt-in; stderr=%s", resDef.stderr)
		assert.False(t, tier2HasCode(parseJSONFindings(t, resDef.stdout), "BQL003"))

		resFix := runCLI(t, bin, ws, env.env, "", "--select", "DEFAULT,BQL003", "--fix", "drift.sql")
		assert.Equal(t, 0, resFix.exitCode, "stderr: %s", resFix.stderr)
		fixed, err := os.ReadFile(qPath)
		require.NoError(t, err)
		assert.Equal(t, "SELECT user_id\n  FROM users\n", string(fixed))
	})
}

// --- FA05: Config Validation Boundaries (6 Subtests) ---

func TestTier2_FA05_ConfigValidationBoundaries(t *testing.T) {
	t.Parallel()

	t.Run("conflicting_sections_and_styles_errors_exit_2", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		writeFile(t, filepath.Join(ws, "q.sql"), "SELECT 1 AS ok\n")

		badConfigs := map[string]string{
			"conflict.toml":     "[options]\nindentation = 2\n\n[[styles]]\nname = \"default\"\n",
			"default_only.toml": "default_style = \"default\"\n",
			"empty_styles.toml": "styles = []\n",
		}
		for name, body := range badConfigs {
			cfg := filepath.Join(ws, name)
			writeFile(t, cfg, body)
			res := runCLI(t, bin, ws, env.env, "", "--config", cfg, "q.sql")
			assert.Equal(t, 2, res.exitCode, "expected exit 2 for %s", name)
			assert.NotEmpty(t, res.stderr, "expected stderr for %s", name)
		}
	})

	t.Run("unknown_keys_in_flat_section_multistyle_exit_2", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		writeFile(t, filepath.Join(ws, "q.sql"), "SELECT 1 AS ok\n")

		badConfigs := map[string]string{
			"flat_top.toml":        "bogus_top = true\n",
			"flat_lsp.toml":        "[lsp]\nbogus_lsp = true\n",
			"section_lint.toml":    "[options]\nkeyword_style = \"UPPER_CASE\"\n\n[lint]\ntypo_key = 1\n",
			"multi_lint.toml":      "default_style = \"d\"\n\n[[styles]]\nname = \"d\"\n\n[lint]\ntypo_key = 1\n",
			"section_top_bad.toml": "stray_key = 1\n\n[options]\nkeyword_style = \"UPPER_CASE\"\n",
		}
		for name, body := range badConfigs {
			cfg := filepath.Join(ws, name)
			writeFile(t, cfg, body)
			res := runCLI(t, bin, ws, env.env, "", "--config", cfg, "q.sql")
			assert.Equal(t, 2, res.exitCode, "expected exit 2 for %s", name)
			assert.NotEmpty(t, res.stderr, "expected stderr for %s", name)
		}
	})

	t.Run("invalid_lint_scalars_lists_and_globs_exit_2", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		writeFile(t, filepath.Join(ws, "q.sql"), "SELECT 1 AS ok\n")

		badConfigs := map[string]string{
			"max_iter.toml":    "[lint]\nmax_fix_iterations = 0\n",
			"cache_neg.toml":   "[lint]\ncache_max_mb = -1\n",
			"resolve_bad.toml": "[lint]\nresolve = \"maybe\"\n",
			"fmt_fix_bad.toml": "[lint]\nformat_after_fix = \"always\"\n",
			"fail_on_bad.toml": "[lint]\nfail_on = \"fatal\"\n",
			"empty_sel.toml":   "[lint]\nselect = [\"\"]\n",
			"root_excl.toml":   "[lint]\nexclude = [\"/\"]\n",
			"bad_glob.toml":    "[lint]\nextend_exclude = [\"[\"]\n",
			"empty_pfi.toml":   "[lint.per_file_ignores]\n\"a/*.sql\" = []\n",
			"bad_sev.toml":     "[lint.severity]\nBQP004 = \"fatal\"\n",
		}
		for name, body := range badConfigs {
			cfg := filepath.Join(ws, name)
			writeFile(t, cfg, body)
			res := runCLI(t, bin, ws, env.env, "", "--config", cfg, "q.sql")
			assert.Equal(t, 2, res.exitCode, "expected exit 2 for %s", name)
			assert.NotEmpty(t, res.stderr, "expected stderr for %s", name)
		}
	})

	t.Run("invalid_rule_tables_unknown_duplicate_type_nontable_exit_2", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		writeFile(t, filepath.Join(ws, "q.sql"), "SELECT 1 AS ok\n")

		badConfigs := map[string]string{
			"unknown_rule.toml":   "[lint.rules.not_a_rule]\nx = 1\n",
			"dup_code_slug.toml":  "[lint.rules.al06]\nmin_alias_length = 2\n\n[lint.rules.table-alias-length]\nmax_alias_length = 8\n",
			"bad_type.toml":       "[lint.rules.al06]\nmin_alias_length = \"two\"\n",
			"non_table.toml":      "[lint.rules]\nal06 = 1\n",
			"unknown_subkey.toml": "[lint.rules.al06]\nbogus = 1\n",
			"optless_subkey.toml": "[lint.rules.st03]\nbogus = 1\n",
		}
		for name, body := range badConfigs {
			cfg := filepath.Join(ws, name)
			writeFile(t, cfg, body)
			res := runCLI(t, bin, ws, env.env, "", "--config", cfg, "q.sql")
			assert.Equal(t, 2, res.exitCode, "expected exit 2 for %s", name)
			assert.NotEmpty(t, res.stderr, "expected stderr for %s", name)
		}
	})

	t.Run("invalid_rule_enums_regex_and_bounds_exit_2", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		writeFile(t, filepath.Join(ws, "q.sql"), "SELECT 1 AS ok\n")

		badConfigs := map[string]string{
			"al06_range.toml":   "[lint.rules.al06]\nmin_alias_length = 5\nmax_alias_length = 2\n",
			"cv01_enum.toml":    "[lint.rules.cv01]\npreferred_not_equal_style = \"python\"\n",
			"cv09_regex.toml":   "[lint.rules.cv09]\nblocked_regex = \"[unclosed\"\n",
			"bqp008_bound.toml": "[lint.rules.bqp008]\nmin_consumers = 0\n",
			"bqc014_neg.toml":   "[lint.rules.bqc014]\namount_scale = -1\n",
			"bqg001_zero.toml":  "[lint.rules.bqg001]\nmax_quantifier_bound = 0\n",
			"bqi005_zero.toml":  "[lint.rules.bqi005]\nmin_nesting_depth = 0\n",
			"bqn001_regex.toml": "[lint.rules.bqn001]\ndataset_pattern = \"(\"\n",
		}
		for name, body := range badConfigs {
			cfg := filepath.Join(ws, name)
			writeFile(t, cfg, body)
			res := runCLI(t, bin, ws, env.env, "", "--config", cfg, "q.sql")
			assert.Equal(t, 2, res.exitCode, "expected exit 2 for %s", name)
			assert.NotEmpty(t, res.stderr, "expected stderr for %s", name)
		}
	})

	t.Run("cross_level_nested_merge_validation_failure_exit_2", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		// docs/config.md section 7: the nearest config file decides and
		// inheritance needs an explicit extends; the ancestor-wide [lint]
		// cascade this case was drafted against was replaced. The child
		// therefore extends the parent to merge the two levels.
		writeFile(t, filepath.Join(ws, ".bqlang", "config.toml"), "[lint.rules.al06]\nmin_alias_length = 10\n")
		writeFile(t, filepath.Join(ws, "sub", ".bqlang", "config.toml"), "extends = \"..\"\n\n[lint.rules.al06]\nmax_alias_length = 5\n")
		writeFile(t, filepath.Join(ws, "sub", "q.sql"), "SELECT a.user_id FROM users AS a\n")

		res := runCLI(t, bin, ws, env.env, "", "--select", "AL06", "sub/q.sql")
		assert.Equal(t, 2, res.exitCode, "merged parent min=10 + child max=5 must fail Validate()")
		assert.NotEmpty(t, res.stderr)
	})
}

// --- FA06: Suppression Boundaries (5 Subtests) ---

func TestTier2_FA06_SuppressionBoundaries(t *testing.T) {
	t.Parallel()

	t.Run("syntax_errors_non_suppressible_via_all_directives", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		writeFile(t, filepath.Join(ws, "s1.sql"), "SELECT FROM -- noqa\n")
		writeFile(t, filepath.Join(ws, "s2.sql"), "-- noqa: disable=ALL\nSELECT FROM\n-- noqa: enable=ALL\n")
		writeFile(t, filepath.Join(ws, "s3.sql"), "-- bqlint: ignore=syntax\nSELECT FROM\n")

		for _, file := range []string{"s1.sql", "s2.sql", "s3.sql"} {
			res := runCLI(t, bin, ws, env.env, "", "--format", "json", file)
			assert.Equal(t, 1, res.exitCode, "syntax error in %s must not be suppressible", file)
			findings := parseJSONFindings(t, res.stdout)
			assert.True(t, tier2HasCode(findings, "syntax"), "syntax error in %s must remain emitted", file)
		}
	})

	t.Run("semantic_errors_non_suppressible_via_noqa", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		tier2SetupResolveSchemas(t, ws)
		writeFile(t, filepath.Join(ws, "sem.sql"), "SELECT missing_col FROM users -- noqa\n")

		res := runCLI(t, bin, ws, env.env, "", "--resolve=true", "--schema-dir", "./schemas", "--project", "my-proj", "--dataset", "analytics", "--format", "json", "sem.sql")
		assert.Equal(t, 1, res.exitCode, "stderr: %s", res.stderr)
		findings := parseJSONFindings(t, res.stdout)
		assert.True(t, tier2HasCode(findings, "semantic"))
	})

	t.Run("malformed_noqa_empty_and_trailing_comma", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		sql := strings.Join([]string{
			"SELECT user_id FROM users; -- noqa:",
			"SELECT * FROM users; -- noqa: BQP004,",
			"SELECT user_id FROM users; -- noqa: , FAKE123",
		}, "\n") + "\n"
		writeFile(t, filepath.Join(ws, "mal_noqa.sql"), sql)

		res := runCLI(t, bin, ws, env.env, "", "--format", "json", "mal_noqa.sql")
		assert.Equal(t, 1, res.exitCode, "malformed noqa must not crash; stderr=%s", res.stderr)
		findings := parseJSONFindings(t, res.stdout)
		assert.False(t, tier2HasCode(findings, "syntax"))
		assert.True(t, tier2HasCode(findings, "BQL002"))
		assert.False(t, tier2HasCodeAtLine(findings, "BQP004", 2))
	})

	t.Run("bql001_unused_noqa_safe_fix_cleanup", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		qPath := filepath.Join(ws, "stale.sql")
		writeFile(t, qPath, "SELECT user_id FROM users -- noqa: BQP004\n")

		resCheck := runCLI(t, bin, ws, env.env, "", "--format", "json", "stale.sql")
		assert.Equal(t, 1, resCheck.exitCode, "stderr: %s", resCheck.stderr)
		assert.True(t, tier2HasCode(parseJSONFindings(t, resCheck.stdout), "BQL001"))

		resFix := runCLI(t, bin, ws, env.env, "", "--fix", "stale.sql")
		assert.Equal(t, 0, resFix.exitCode, "stderr: %s", resFix.stderr)

		after, err := os.ReadFile(qPath)
		require.NoError(t, err)
		assert.NotContains(t, string(after), "noqa")
	})

	t.Run("bqlint_skip_vs_bqfmt_skip_isolation", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		writeFile(t, filepath.Join(ws, "fmt_skip.sql"), "-- bqfmt: skip\nSELECT * FROM users WHERE country = NULL\n")   //nolint:unqueryvet // SQL test fixture exercising SELECT *
		writeFile(t, filepath.Join(ws, "lint_skip.sql"), "-- bqlint: skip\nSELECT * FROM users WHERE country = NULL\n") //nolint:unqueryvet // SQL test fixture exercising SELECT *

		resFmt := runCLI(t, bin, ws, env.env, "", "--format", "json", "fmt_skip.sql")
		assert.Equal(t, 1, resFmt.exitCode, "stderr: %s", resFmt.stderr)
		findings := parseJSONFindings(t, resFmt.stdout)
		assert.True(t, tier2HasCode(findings, "BQP004"))
		assert.True(t, tier2HasCode(findings, "CV05"))

		resLint := runCLI(t, bin, ws, env.env, "", "--format", "json", "lint_skip.sql")
		assert.Equal(t, 0, resLint.exitCode, "stderr: %s", resLint.stderr)
		assert.Empty(t, parseJSONFindings(t, resLint.stdout))
	})
}

// --- FA07: Autofix & I1-I6 Safety Boundaries (8 Subtests) ---

func TestTier2_FA07_AutofixSafetyBoundaries(t *testing.T) {
	t.Parallel()

	t.Run("i1_comment_preservation_downgrade_safe_to_unsafe", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		qPath := filepath.Join(ws, "i1.sql")
		orig := "SELECT CASE WHEN user_id > 0 THEN 1 ELSE /* keep */ NULL END AS f FROM users\n"
		writeFile(t, qPath, orig)

		resSafe := runCLI(t, bin, ws, env.env, "", "--fix", "--format", "json", "i1.sql")
		assert.Equal(t, 1, resSafe.exitCode, "I1 must downgrade comment-overlapping ST01 fix to Unsafe; stderr=%s", resSafe.stderr)
		assert.True(t, tier2HasCode(parseJSONFindings(t, resSafe.stdout), "ST01"))

		afterSafe, err := os.ReadFile(qPath)
		require.NoError(t, err)
		assert.Contains(t, string(afterSafe), "/* keep */")
		assert.Contains(t, string(afterSafe), "ELSE /* keep */ NULL")

		resUnsafe := runCLI(t, bin, ws, env.env, "", "--fix", "--unsafe-fixes", "i1.sql")
		assert.Equal(t, 0, resUnsafe.exitCode, "stderr: %s", resUnsafe.stderr)
		afterUnsafe, err := os.ReadFile(qPath)
		require.NoError(t, err)
		assert.NotContains(t, string(afterUnsafe), "ELSE")
		assert.NotContains(t, string(afterUnsafe), "/* keep */")
	})

	t.Run("i2_jinja_substituted_expr_and_elif_else_isolation", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		j2Path := filepath.Join(ws, "i2.sql.j2")
		src := strings.Join([]string{
			"SELECT COUNT(1) AS c, CASE WHEN {{ cond }} THEN TRUE ELSE FALSE END AS flag",
			"FROM {{ref('users')}}",
			"{% if is_incremental() %}",
			"WHERE user_id > 0",
			"{% elif true %}",
			"WHERE country IS NOT NULL",
			"{% else %}",
			"WHERE CASE WHEN user_id > 0 THEN 1 ELSE NULL END = 1",
			"{% endif %}",
		}, "\n") + "\n"
		writeFile(t, j2Path, src)

		res := runCLI(t, bin, ws, env.env, "", "--fix", "--format", "json", "i2.sql.j2")
		assert.Equal(t, 1, res.exitCode, "I2 must block ST02 across {{ cond }} and ST01 inside {%% else %%}; stderr=%s", res.stderr)
		findings := parseJSONFindings(t, res.stdout)
		assert.True(t, tier2HasCode(findings, "ST02"))
		assert.True(t, tier2HasCode(findings, "ST01"))

		gotBytes, err := os.ReadFile(j2Path)
		require.NoError(t, err)
		got := string(gotBytes)
		assert.Contains(t, got, "COUNT(*)")
		assert.Contains(t, got, "{{ ref('users') }}")
		assert.Contains(t, got, "CASE WHEN {{ cond }} THEN TRUE ELSE FALSE END")
		assert.Contains(t, got, "{% elif true %}")
		assert.Contains(t, got, "{% else %}")
		assert.Contains(t, got, "ELSE NULL")
		assert.Contains(t, got, "{% endif %}")
	})

	t.Run("i3_token_gluing_guard_distinct_paren", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		qPath := filepath.Join(ws, "i3.sql")
		writeFile(t, qPath, "SELECT DISTINCT(user_id), country FROM users\n")

		res := runCLI(t, bin, ws, env.env, "", "--fix", "i3.sql")
		assert.Equal(t, 0, res.exitCode, "stderr: %s", res.stderr)

		got, err := os.ReadFile(qPath)
		require.NoError(t, err)
		assert.NotContains(t, string(got), "DISTINCTuser_id")
		assert.Contains(t, string(got), "DISTINCT user_id")
	})

	t.Run("i4_parse_non_regression_on_valid_sql", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		fmtBin := requireBqfmt(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		qPath := filepath.Join(ws, "i4.sql")
		writeFile(t, qPath, "SELECT DISTINCT(user_id) AS user_id, COUNT(1) AS cnt, CASE WHEN country = 'US' THEN 1 ELSE NULL END AS us_ind FROM users WHERE country = NULL\n")

		resPreFmt := runCLI(t, fmtBin, ws, env.env, "", "--check", "i4.sql")
		assert.LessOrEqual(t, resPreFmt.exitCode, 1)

		resFix := runCLI(t, bin, ws, env.env, "", "--fix", "--unsafe-fixes", "i4.sql")
		assert.Equal(t, 0, resFix.exitCode, "stderr: %s", resFix.stderr)

		resPostCheck := runCLI(t, bin, ws, env.env, "", "--format", "json", "i4.sql")
		assert.Equal(t, 0, resPostCheck.exitCode, "stderr: %s", resPostCheck.stderr)
		assert.False(t, tier2HasCode(parseJSONFindings(t, resPostCheck.stdout), "syntax"))
	})

	t.Run("i5_cosmetic_fix_respects_bqfmt_casing_and_commutes", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		fmtBin := requireBqfmt(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		writeFile(t, filepath.Join(ws, ".bqfmt.toml"), "keyword_style = \"LOWER_CASE\"\nbuiltin_function_name_style = \"LOWER_CASE\"\n\n[lint]\nextend_select = [\"AL01\", \"AM05\"]\n")
		qPath := filepath.Join(ws, "i5.sql")
		writeFile(t, qPath, "select a.user_id from users a join orders b on a.user_id = b.user_id\n")

		resFix := runCLI(t, bin, ws, env.env, "", "--fix", "--format-after-fix", "i5.sql")
		assert.Equal(t, 0, resFix.exitCode, "stderr: %s", resFix.stderr)

		gotBytes, err := os.ReadFile(qPath)
		require.NoError(t, err)
		got := string(gotBytes)
		assert.Contains(t, got, "as a")
		assert.Contains(t, got, "inner join")

		resFmt := runCLI(t, fmtBin, ws, env.env, "", "--check", "i5.sql")
		assert.Equal(t, 0, resFmt.exitCode, "bqfmt --check must pass after I5 fix; stderr=%s", resFmt.stderr)

		resRecheck := runCLI(t, bin, ws, env.env, "", "--format", "json", "i5.sql")
		assert.Equal(t, 0, resRecheck.exitCode, "stderr: %s", resRecheck.stderr)
		assert.Empty(t, parseJSONFindings(t, resRecheck.stdout))
	})

	t.Run("i6_noqa_respected_during_fix_pass", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		qPath := filepath.Join(ws, "i6.sql")
		writeFile(t, qPath, "SELECT COUNT(1) AS c1 FROM users; -- noqa: CV04\nSELECT COUNT(1) AS c2 FROM users;\n")

		res := runCLI(t, bin, ws, env.env, "", "--fix", "i6.sql")
		assert.Equal(t, 0, res.exitCode, "stderr: %s", res.stderr)

		gotBytes, err := os.ReadFile(qPath)
		require.NoError(t, err)
		lines := strings.Split(strings.TrimSuffix(string(gotBytes), "\n"), "\n")
		require.Len(t, lines, 2)
		assert.Contains(t, lines[0], "COUNT(1)")
		assert.Contains(t, lines[1], "COUNT(*)")
	})

	t.Run("max_fix_iterations_bound_and_multipass_overlap", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		writeFile(t, filepath.Join(ws, ".bqfmt.toml"), "[lint]\nmax_fix_iterations = 1\n")
		qPath := filepath.Join(ws, "iter.sql")
		// The bound needs a fix chain where pass 2 depends on pass 1. Nested
		// ST04 + ST01 does not qualify: their edits are disjoint, so the
		// engine applies both in one batch (pinned by linter/fixer_test.go).
		// Removing the unused CTE b (ST03) is what leaves CTE a unused, so a
		// single iteration must leave a behind.
		orig := "WITH a AS (SELECT 1 AS x), b AS (SELECT x FROM a) SELECT 1 AS y\n"
		writeFile(t, qPath, orig)

		resBound := runCLI(t, bin, ws, env.env, "", "--fix", "--unsafe-fixes", "iter.sql")
		assert.Contains(t, []int{1, 2}, resBound.exitCode)
		afterBound, err := os.ReadFile(qPath)
		require.NoError(t, err)
		assert.NotContains(t, string(afterBound), "b AS")
		assert.Contains(t, string(afterBound), "WITH a AS")

		writeFile(t, filepath.Join(ws, ".bqfmt.toml"), "[lint]\nmax_fix_iterations = 32\n")
		writeFile(t, qPath, orig)
		resUnbound := runCLI(t, bin, ws, env.env, "", "--fix", "--unsafe-fixes", "iter.sql")
		assert.Equal(t, 0, resUnbound.exitCode, "stderr: %s", resUnbound.stderr)
		afterUnbound, err := os.ReadFile(qPath)
		require.NoError(t, err)
		assert.NotContains(t, string(afterUnbound), "WITH")

		overlapPath := filepath.Join(ws, "overlap.sql")
		writeFile(t, overlapPath, "SELECT DISTINCT(user_id) AS user_id, COUNT(1) AS cnt;;\n")
		resConverge := runCLI(t, bin, ws, env.env, "", "--fix", "overlap.sql")
		assert.Equal(t, 0, resConverge.exitCode, "stderr: %s", resConverge.stderr)
		afterConv, err := os.ReadFile(overlapPath)
		require.NoError(t, err)
		assert.NotContains(t, string(afterConv), ";;")
		assert.NotContains(t, string(afterConv), "DISTINCT(")
		assert.Contains(t, string(afterConv), "COUNT(*)")
	})

	t.Run("isolation_level_bqc002_single_join_fix_no_double_splice", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		qPath := filepath.Join(ws, "bqc2.sql")
		writeFile(t, qPath, "SELECT u.user_id, el FROM users AS u, UNNEST([1, 2]) AS el\n")

		res := runCLI(t, bin, ws, env.env, "", "--select", "BQC002", "--fix", "--unsafe-fixes", "bqc2.sql")
		assert.Equal(t, 0, res.exitCode, "stderr: %s", res.stderr)

		after, err := os.ReadFile(qPath)
		require.NoError(t, err)
		fixed := string(after)
		assert.NotContains(t, fixed, ", UNNEST")
		hasLeft := strings.Contains(fixed, "LEFT JOIN UNNEST")
		hasCross := strings.Contains(fixed, "CROSS JOIN UNNEST")
		assert.NotEqual(t, hasLeft, hasCross, "IsolationLevel must pick exactly one BQC002 fix without double-splicing; got %q", fixed)

		resRecheck := runCLI(t, bin, ws, env.env, "", "--format", "json", "bqc2.sql")
		assert.Equal(t, 0, resRecheck.exitCode, "stderr: %s", resRecheck.stderr)
		assert.Empty(t, parseJSONFindings(t, resRecheck.stdout))
	})
}

// --- FA08: Persistent lint_cache.db & bqlint clean Boundaries (6 Subtests) ---

func TestTier2_FA08_LintCacheAndCleanBoundaries(t *testing.T) {
	t.Parallel()

	t.Run("corrupt_and_truncated_lint_cache_recovery", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		cacheDir := filepath.Join(ws, "cache")
		writeFile(t, filepath.Join(ws, "q.sql"), "SELECT COUNT(1) AS cnt FROM users\n")

		writeFile(t, filepath.Join(cacheDir, "lint_cache.db"), "NOT_A_VALID_SQLITE_HEADER_BYTES")
		resGarbage := runCLI(t, bin, ws, env.env, "", "--cache-dir", cacheDir, "--format", "json", "q.sql")
		assert.Equal(t, 1, resGarbage.exitCode, "corrupt lint_cache.db must recover gracefully; stderr=%s", resGarbage.stderr)
		assert.True(t, tier2HasCode(parseJSONFindings(t, resGarbage.stdout), "CV04"))

		require.NoError(t, os.WriteFile(filepath.Join(cacheDir, "lint_cache.db"), []byte("SQLite format 3\x00"), 0o600))
		resTrunc := runCLI(t, bin, ws, env.env, "", "--cache-dir", cacheDir, "--format", "json", "q.sql")
		assert.Equal(t, 1, resTrunc.exitCode, "truncated lint_cache.db must recover gracefully; stderr=%s", resTrunc.stderr)
		assert.True(t, tier2HasCode(parseJSONFindings(t, resTrunc.stdout), "CV04"))
	})

	t.Run("stat_touch_hit_vs_same_size_sha256_invalidation", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		cacheDir := filepath.Join(ws, "cache")
		qPath := filepath.Join(ws, "q.sql")
		writeFile(t, qPath, "SELECT COUNT(1) AS cnt FROM users\n")

		res1 := runCLI(t, bin, ws, env.env, "", "--cache-dir", cacheDir, "--format", "json", "q.sql")
		assert.Equal(t, 1, res1.exitCode, "stderr: %s", res1.stderr)

		future := time.Now().Add(2 * time.Second)
		require.NoError(t, os.Chtimes(qPath, future, future))
		resTouch := runCLI(t, bin, ws, env.env, "", "--cache-dir", cacheDir, "--format", "json", "q.sql")
		assert.Equal(t, 1, resTouch.exitCode, "stderr: %s", resTouch.stderr)
		assert.Equal(t, res1.stdout, resTouch.stdout)

		writeFile(t, qPath, "SELECT COUNT(*) AS cnt FROM users\n")
		resSameLen := runCLI(t, bin, ws, env.env, "", "--cache-dir", cacheDir, "--format", "json", "q.sql")
		assert.Equal(t, 0, resSameLen.exitCode, "same-length content edit must invalidate cache via SHA-256; stderr=%s", resSameLen.stderr)
		assert.Empty(t, parseJSONFindings(t, resSameLen.stdout))
	})

	t.Run("config_hash_invalidation_without_sql_change", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		cacheDir := filepath.Join(ws, "cache")
		cfgPath := filepath.Join(ws, ".bqfmt.toml")
		writeFile(t, cfgPath, "[lint]\nignore = []\n")
		writeFile(t, filepath.Join(ws, "q.sql"), "SELECT COUNT(1) AS cnt FROM users\n")

		res1 := runCLI(t, bin, ws, env.env, "", "--cache-dir", cacheDir, "--format", "json", "q.sql")
		assert.Equal(t, 1, res1.exitCode, "stderr: %s", res1.stderr)
		assert.True(t, tier2HasCode(parseJSONFindings(t, res1.stdout), "CV04"))

		writeFile(t, cfgPath, "[lint]\nignore = [\"CV04\"]\n")
		res2 := runCLI(t, bin, ws, env.env, "", "--cache-dir", cacheDir, "--format", "json", "q.sql")
		assert.Equal(t, 0, res2.exitCode, "config change must invalidate lint_cache.db; stderr=%s", res2.stderr)
		assert.Empty(t, parseJSONFindings(t, res2.stdout))
	})

	t.Run("bqlint_clean_absent_idempotent_and_wal_cleanup", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		cacheDir := filepath.Join(ws, "cache")

		resAbsent := runCLI(t, bin, ws, env.env, "", "clean", "--cache-dir", cacheDir)
		assert.Equal(t, 0, resAbsent.exitCode, "clean when lint_cache.db absent must exit 0; stderr=%s", resAbsent.stderr)

		writeDiskCacheTable(t, cacheDir, standardEventsSchema(), time.Now())
		writeFile(t, filepath.Join(ws, "q.sql"), "SELECT COUNT(1) AS cnt FROM users\n")
		resRun := runCLI(t, bin, ws, env.env, "", "--cache-dir", cacheDir, "q.sql")
		assert.Equal(t, 1, resRun.exitCode, "stderr: %s", resRun.stderr)
		require.True(t, lintCacheExists(cacheDir))
		require.True(t, catalogCacheExists(cacheDir))

		resClean := runCLI(t, bin, ws, env.env, "", "clean", "--cache-dir", cacheDir)
		assert.Equal(t, 0, resClean.exitCode, "stderr: %s", resClean.stderr)
		assert.False(t, lintCacheExists(cacheDir))
		assert.True(t, catalogCacheExists(cacheDir))
	})

	t.Run("cache_false_in_toml_skips_db_creation", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		cacheDir := filepath.Join(ws, "cache")
		writeFile(t, filepath.Join(ws, ".bqfmt.toml"), fmt.Sprintf("[lint]\ncache = false\ncache_dir = %q\n", cacheDir))
		writeFile(t, filepath.Join(ws, "q.sql"), "SELECT COUNT(1) AS cnt FROM users\n")

		res := runCLI(t, bin, ws, env.env, "", "--format", "json", "q.sql")
		assert.Equal(t, 1, res.exitCode, "stderr: %s", res.stderr)
		assert.False(t, lintCacheExists(cacheDir))
	})

	t.Run("no_cache_cli_overrides_toml_cache_true", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		cacheDir := filepath.Join(ws, "cache")
		writeFile(t, filepath.Join(ws, ".bqfmt.toml"), fmt.Sprintf("[lint]\ncache = true\ncache_dir = %q\n", cacheDir))
		writeFile(t, filepath.Join(ws, "q.sql"), "SELECT COUNT(1) AS cnt FROM users\n")

		res := runCLI(t, bin, ws, env.env, "", "--no-cache", "--format", "json", "q.sql")
		assert.Equal(t, 1, res.exitCode, "stderr: %s", res.stderr)
		assert.True(t, tier2HasCode(parseJSONFindings(t, res.stdout), "CV04"))
		assert.False(t, lintCacheExists(cacheDir), "--no-cache must override [lint] cache = true")
	})
}

// --- FA09: Rule Discovery & Statistics Boundaries (5 Subtests) ---

func TestTier2_FA09_RulesAndStatisticsBoundaries(t *testing.T) {
	t.Parallel()

	t.Run("rules_lookup_by_legacy_slug_and_case_insensitive", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()

		for _, tc := range []struct {
			arg  string
			want string
		}{
			{"require_partition_filter", "BQP001"},
			{"missing_partition_filter", "BQP002"},
			{"clustering_filter", "BQP003"},
			{"bqp001", "BQP001"},
			{"count-rows-style", "CV04"},
		} {
			res := runCLI(t, bin, ws, env.env, "", "rules", tc.arg)
			assert.Equal(t, 0, res.exitCode, "rules %s stderr: %s", tc.arg, res.stderr)
			assert.Contains(t, res.stdout, tc.want)
		}
	})

	t.Run("rules_unknown_and_extra_args_exit_2", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()

		resUnknown := runCLI(t, bin, ws, env.env, "", "rules", "DOES_NOT_EXIST")
		assert.Equal(t, 2, resUnknown.exitCode)
		assert.NotEmpty(t, resUnknown.stderr)

		resExtra := runCLI(t, bin, ws, env.env, "", "rules", "BQP001", "EXTRA")
		assert.Equal(t, 2, resExtra.exitCode)
		assert.NotEmpty(t, resExtra.stderr)
	})

	t.Run("statistics_with_fix_reports_remaining", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		qPath := filepath.Join(ws, "stats.sql")
		writeFile(t, qPath, "SELECT * FROM users WHERE country = NULL;\nSELECT COUNT(1) AS cnt FROM users;\n") //nolint:unqueryvet // SQL test fixture exercising SELECT *

		res := runCLI(t, bin, ws, env.env, "", "--fix", "--statistics", "stats.sql")
		assert.Equal(t, 1, res.exitCode, "stderr: %s", res.stderr)
		combined := res.stdout + res.stderr
		assert.Contains(t, combined, "BQP004")
		assert.Contains(t, combined, "CV05")
	})

	t.Run("statistics_json_preserves_valid_json_stdout", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		writeFile(t, filepath.Join(ws, "q.sql"), "SELECT COUNT(1) AS c FROM users WHERE country = NULL\n")

		res := runCLI(t, bin, ws, env.env, "", "--statistics", "--format", "json", "q.sql")
		assert.Equal(t, 1, res.exitCode, "stderr: %s", res.stderr)
		findings := parseJSONFindings(t, res.stdout)
		assert.True(t, tier2HasCode(findings, "CV04"))
		assert.True(t, tier2HasCode(findings, "CV05"))
	})

	t.Run("rules_optin_vs_default_metadata", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()

		containsAny := func(haystack string, needles ...string) bool {
			for _, n := range needles {
				if strings.Contains(haystack, n) {
					return true
				}
			}

			return false
		}

		resBQN := runCLI(t, bin, ws, env.env, "", "rules", "BQN001")
		assert.Equal(t, 0, resBQN.exitCode, "stderr: %s", resBQN.stderr)
		assert.Contains(t, resBQN.stdout, "BQN001")
		assert.Contains(t, resBQN.stdout, "dataset-naming-layer")
		normBQN := strings.Join(strings.Fields(strings.ToLower(resBQN.stdout)), " ")
		assert.True(t, containsAny(normBQN, "opt-in", "default: off", "default: false", "default: no", "default enabled: false"), "expected opt-in/default-off indicator in %q", resBQN.stdout)

		resBQP := runCLI(t, bin, ws, env.env, "", "rules", "BQP001")
		assert.Equal(t, 0, resBQP.exitCode, "stderr: %s", resBQP.stderr)
		assert.Contains(t, resBQP.stdout, "BQP001")
		assert.Contains(t, resBQP.stdout, "require-partition-filter")
		normBQP := strings.Join(strings.Fields(strings.ToLower(resBQP.stdout)), " ")
		assert.True(t, containsAny(normBQP, "default: on", "default: true", "default: yes", "default-on", "default enabled: true"), "expected default-on indicator in %q", resBQP.stdout)
	})
}

// --- FA10: Reporters & Exit Code Boundaries (5 Subtests) ---

func TestTier2_FA10_ReportersAndExitCodeBoundaries(t *testing.T) {
	t.Parallel()

	t.Run("fail_on_four_levels_error_warning_info_hint", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		writeFile(t, filepath.Join(ws, "hint.sql"), "SELECT COUNT(DISTINCT user_id) AS u FROM users\n")
		// info.sql needs a default-on info-severity rule. The draft used an
		// unaliased expression, but AL03 defaults to warning in the registry,
		// so BQI002 (prefer-countif, info) provides the info finding instead.
		writeFile(t, filepath.Join(ws, "info.sql"), "SELECT COUNT(CASE WHEN country = 'BR' THEN 1 END) AS c FROM users\n")
		writeFile(t, filepath.Join(ws, "warn.sql"), "SELECT COUNT(1) AS c FROM users\n")
		writeFile(t, filepath.Join(ws, "err.sql"), "SELECT user_id FROM users WHERE country = NULL\n")

		assert.Equal(t, 0, runCLI(t, bin, ws, env.env, "", "--select", "BQP013", "--fail-on", "info", "hint.sql").exitCode)
		assert.Equal(t, 1, runCLI(t, bin, ws, env.env, "", "--select", "BQP013", "--fail-on", "hint", "hint.sql").exitCode)
		assert.Equal(t, 0, runCLI(t, bin, ws, env.env, "", "--fail-on", "warning", "info.sql").exitCode)
		assert.Equal(t, 1, runCLI(t, bin, ws, env.env, "", "--fail-on", "info", "info.sql").exitCode)
		assert.Equal(t, 0, runCLI(t, bin, ws, env.env, "", "--fail-on", "error", "warn.sql").exitCode)
		assert.Equal(t, 1, runCLI(t, bin, ws, env.env, "", "--fail-on", "warning", "warn.sql").exitCode)
		assert.Equal(t, 1, runCLI(t, bin, ws, env.env, "", "--fail-on", "error", "err.sql").exitCode)
	})

	t.Run("diff_clean_exits_0_and_dirty_exits_1_no_disk_write", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		writeFile(t, filepath.Join(ws, "clean.sql"), "SELECT user_id FROM users\n")
		dirtyPath := filepath.Join(ws, "dirty.sql")
		orig := "SELECT COUNT(1) AS c FROM users\n"
		writeFile(t, dirtyPath, orig)

		resClean := runCLI(t, bin, ws, env.env, "", "--diff", "clean.sql")
		assert.Equal(t, 0, resClean.exitCode, "stderr: %s", resClean.stderr)
		assert.Empty(t, strings.TrimSpace(resClean.stdout))

		resDirty := runCLI(t, bin, ws, env.env, "", "--diff", "dirty.sql")
		assert.Equal(t, 1, resDirty.exitCode, "stderr: %s", resDirty.stderr)
		assert.Contains(t, resDirty.stdout, "-SELECT COUNT(1)")
		assert.Contains(t, resDirty.stdout, "+SELECT COUNT(*)")

		onDisk, err := os.ReadFile(dirtyPath)
		require.NoError(t, err)
		assert.Equal(t, orig, string(onDisk))
	})

	t.Run("fix_only_exits_0_with_unfixable_errors", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		qPath := filepath.Join(ws, "mix.sql")
		writeFile(t, qPath, "SELECT COUNT(1) AS cnt FROM users WHERE country NOT IN ('US', NULL)\n")

		res := runCLI(t, bin, ws, env.env, "", "--fix-only", "mix.sql")
		assert.Equal(t, 0, res.exitCode, "stderr: %s", res.stderr)

		got, err := os.ReadFile(qPath)
		require.NoError(t, err)
		assert.Contains(t, string(got), "COUNT(*)")
		assert.Contains(t, string(got), "NOT IN ('US', NULL)")
	})

	t.Run("sarif_github_gitlab_clean_repo_valid_schemas", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		writeFile(t, filepath.Join(ws, "clean.sql"), "SELECT user_id FROM users\n")

		resSarif := runCLI(t, bin, ws, env.env, "", "--format", "sarif", "clean.sql")
		assert.Equal(t, 0, resSarif.exitCode, "stderr: %s", resSarif.stderr)
		rep := parseSARIFReport(t, resSarif.stdout)
		assert.Empty(t, rep.Runs[0].Results)

		resGitLab := runCLI(t, bin, ws, env.env, "", "--format", "gitlab", "clean.sql")
		assert.Equal(t, 0, resGitLab.exitCode, "stderr: %s", resGitLab.stderr)
		assert.Empty(t, parseGitLabReport(t, resGitLab.stdout))

		resGitHub := runCLI(t, bin, ws, env.env, "", "--format", "github", "clean.sql")
		assert.Equal(t, 0, resGitHub.exitCode, "stderr: %s", resGitHub.stderr)
		assert.Empty(t, parseGitHubAnnotations(t, resGitHub.stdout))
	})

	t.Run("reporters_special_char_escaping", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		writeFile(t, filepath.Join(ws, "special,file.sql"), "SELECT 1 AS `bad,col`, COUNT(1) AS cnt FROM users WHERE country = NULL\n")

		for _, format := range []string{"json", "sarif", "gitlab", "github"} {
			res := runCLI(t, bin, ws, env.env, "", "--format", format, "special,file.sql")
			assert.Equal(t, 1, res.exitCode, "format=%s stderr=%s", format, res.stderr)

			switch format {
			case "json":
				assert.NotEmpty(t, parseJSONFindings(t, res.stdout))
			case "sarif":
				rep := parseSARIFReport(t, res.stdout)
				assert.NotEmpty(t, rep.Runs[0].Results)
			case "gitlab":
				assert.NotEmpty(t, parseGitLabReport(t, res.stdout))
			case "github":
				anns := parseGitHubAnnotations(t, res.stdout)
				require.NotEmpty(t, anns)
				var sawCV4 bool
				for _, ann := range anns {
					assert.Contains(t, ann.File, "special")
					assert.Contains(t, ann.File, "file.sql")
					assert.Equal(t, 1, ann.Line)
					assert.NotEmpty(t, ann.Title)
					assert.NotEmpty(t, ann.Message)
					if strings.Contains(ann.Title, "CV04") {
						sawCV4 = true
					}
				}
				assert.True(t, sawCV4)
			}
		}
	})
}

// --- FA11: LSP 3.17 Boundaries (7 Subtests) ---

func TestTier2_FA11_LSP317Boundaries(t *testing.T) {
	t.Parallel()

	t.Run("capability_negotiation_without_diag_extensions", func(t *testing.T) {
		t.Parallel()

		env := newIsolatedEnv(t)
		ws, _ := setupStandardWorkspace(t, "")
		client := startLSP(t, ws, env.env)
		defer func() { assert.Equal(t, 0, client.shutdownAndExit(t)) }()

		client.initialize(t, ws)
		uri := pathToURI(t, filepath.Join(ws, "q.sql"))
		cursor := client.diagCursor()
		client.didOpen(t, uri, "bqlang", "SELECT COUNT(1) AS cnt FROM users\n", 1)

		_, diags, _ := client.waitDiagnostics317(t, uri, cursor, 10*time.Second)
		require.NotEmpty(t, diags)
		for _, d := range diags {
			assert.Nil(t, d.CodeDescription)
			assert.Empty(t, d.Tags)
		}
	})

	t.Run("code_action_stripped_data_fallback_recompute", func(t *testing.T) {
		t.Parallel()

		env := newIsolatedEnv(t)
		ws, _ := setupStandardWorkspace(t, "")
		client := startLSP(t, ws, env.env)
		defer func() { assert.Equal(t, 0, client.shutdownAndExit(t)) }()

		client.initializeWithLintCaps(t, ws, nil)
		sql := "SELECT COUNT(1) AS cnt FROM users\n"
		uri := pathToURI(t, filepath.Join(ws, "q.sql"))
		cursor := client.diagCursor()
		client.didOpen(t, uri, "bqlang", sql, 1)

		_, diags, _ := client.waitDiagnostics317(t, uri, cursor, 10*time.Second)
		require.NotEmpty(t, diags)

		stripped := slices.Clone(diags)
		for i := range stripped {
			stripped[i].Data = nil
		}

		rng := lspRange{Start: lspPosition{Line: 0, Character: 0}, End: lspPosition{Line: 0, Character: len(sql) - 1}}
		actions, rpcErr := client.codeAction(t, uri, rng, stripped, "quickfix")
		require.Nil(t, rpcErr)
		require.NotEmpty(t, actions)

		var fixed bool
		for _, act := range actions {
			if strings.Contains(act.Title, "Disable") || strings.Contains(act.Title, "noqa") {
				continue
			}
			resolved := act
			if resolved.Edit == nil {
				var resErr *rpcError
				resolved, resErr = client.resolveCodeAction(t, act)
				require.Nil(t, resErr)
			}
			if resolved.Edit != nil && strings.Contains(applyTextEdits(sql, resolved.Edit.editsForURI(uri)), "COUNT(*)") {
				fixed = true
			}
		}
		assert.True(t, fixed, "stripped Diagnostic.Data must fall back to document snapshot recompute")
	})

	t.Run("code_action_resolve_stale_version_and_idempotent", func(t *testing.T) {
		t.Parallel()

		env := newIsolatedEnv(t)
		ws, _ := setupStandardWorkspace(t, "")
		client := startLSP(t, ws, env.env)
		defer func() { assert.Equal(t, 0, client.shutdownAndExit(t)) }()

		client.initializeWithLintCaps(t, ws, nil)
		sqlV1 := "SELECT COUNT(1) AS cnt FROM users\n"
		uri := pathToURI(t, filepath.Join(ws, "q.sql"))
		cursor := client.diagCursor()
		client.didOpen(t, uri, "bqlang", sqlV1, 1)
		_, diagsV1, _ := client.waitDiagnostics317(t, uri, cursor, 10*time.Second)

		rng := lspRange{Start: lspPosition{Line: 0, Character: 0}, End: lspPosition{Line: 0, Character: len(sqlV1) - 1}}
		actionsV1, rpcErr := client.codeAction(t, uri, rng, diagsV1, "source.fixAll.bqpls")
		require.Nil(t, rpcErr)
		require.NotEmpty(t, actionsV1)

		// Bump buffer before resolving deferred v1 action.
		sqlV2 := "SELECT user_id, COUNT(0) AS cnt FROM users GROUP BY user_id\n"
		cursor2 := client.diagCursor()
		client.didChange(t, uri, 2, lspContentChange{Text: sqlV2})
		_, _, _ = client.waitDiagnostics317(t, uri, cursor2, 10*time.Second)

		resolved, resErr := client.resolveCodeAction(t, actionsV1[0])
		if resErr != nil {
			assert.Contains(t, []int{-32602, -32801}, resErr.Code)
		} else {
			require.NotNil(t, resolved.Edit)
			edited := applyTextEdits(sqlV2, resolved.Edit.editsForURI(uri))
			assert.Equal(t, "SELECT user_id, COUNT(*) AS cnt FROM users GROUP BY user_id\n", edited)
		}

		// Already-resolved action resolves idempotently on current buffer.
		rngV2 := lspRange{Start: lspPosition{Line: 0, Character: 0}, End: lspPosition{Line: 0, Character: len(sqlV2) - 1}}
		actionsV2, rpcErr2 := client.codeAction(t, uri, rngV2, nil, "source.fixAll.bqpls")
		require.Nil(t, rpcErr2)
		require.NotEmpty(t, actionsV2)
		res2, err2 := client.resolveCodeAction(t, actionsV2[0])
		require.Nil(t, err2)
		require.NotNil(t, res2.Edit)
		assert.Equal(t, "SELECT user_id, COUNT(*) AS cnt FROM users GROUP BY user_id\n", applyTextEdits(sqlV2, res2.Edit.editsForURI(uri)))
		resAgain, errAgain := client.resolveCodeAction(t, res2)
		require.Nil(t, errAgain)
		assert.Equal(t, res2.Title, resAgain.Title)
		assert.Equal(t, res2.Edit, resAgain.Edit)
	})

	t.Run("execute_command_invalid_args_and_unknown_command", func(t *testing.T) {
		t.Parallel()

		env := newIsolatedEnv(t)
		ws, _ := setupStandardWorkspace(t, "")
		client := startLSP(t, ws, env.env)
		defer func() { assert.Equal(t, 0, client.shutdownAndExit(t)) }()

		client.initializeWithLintCaps(t, ws, nil)

		_, errNoArgs := client.executeCommand(t, "bqpls.explainRule")
		require.NotNil(t, errNoArgs)
		assert.Equal(t, -32602, errNoArgs.Code)

		_, errBadType := client.executeCommand(t, "bqpls.explainRule", 123)
		require.NotNil(t, errBadType)
		assert.Equal(t, -32602, errBadType.Code)

		_, errUnknownRule := client.executeCommand(t, "bqpls.explainRule", "NOPE999")
		require.NotNil(t, errUnknownRule)
		assert.Equal(t, -32602, errUnknownRule.Code)

		_, errFixNoArgs := client.executeCommand(t, "bqpls.applyFixAll")
		require.NotNil(t, errFixNoArgs)
		assert.Equal(t, -32602, errFixNoArgs.Code)

		unopenedURI := pathToURI(t, filepath.Join(ws, "unopened.sql"))
		_, errFixUnopened := client.executeCommand(t, "bqpls.applyFixAll", unopenedURI)
		require.NotNil(t, errFixUnopened)
		assert.Equal(t, -32602, errFixUnopened.Code)

		_, errUnknownCmd := client.executeCommand(t, "bqpls.unknownCommand")
		require.NotNil(t, errUnknownCmd)
		assert.Contains(t, []int{-32601, -32602}, errUnknownCmd.Code)
	})

	t.Run("code_action_unopened_uri_and_already_fixed_v2", func(t *testing.T) {
		t.Parallel()

		env := newIsolatedEnv(t)
		ws, _ := setupStandardWorkspace(t, "")
		client := startLSP(t, ws, env.env)
		defer func() { assert.Equal(t, 0, client.shutdownAndExit(t)) }()

		client.initializeWithLintCaps(t, ws, nil)
		rng := lspRange{Start: lspPosition{Line: 0, Character: 0}, End: lspPosition{Line: 0, Character: 10}}

		unopenedURI := pathToURI(t, filepath.Join(ws, "unopened.sql"))
		_, errUnopened := client.codeAction(t, unopenedURI, rng, nil, "quickfix")
		require.NotNil(t, errUnopened)
		assert.Equal(t, -32602, errUnopened.Code)

		uri := pathToURI(t, filepath.Join(ws, "q.sql"))
		cursor := client.diagCursor()
		client.didOpen(t, uri, "bqlang", "SELECT COUNT(1) AS cnt FROM users\n", 1)
		_, diagsV1, _ := client.waitDiagnostics317(t, uri, cursor, 10*time.Second)

		cursor2 := client.diagCursor()
		client.didChange(t, uri, 2, lspContentChange{Text: "SELECT COUNT(*) AS cnt FROM users\n"})
		_, diagsV2, _ := client.waitDiagnostics317(t, uri, cursor2, 10*time.Second)
		assert.Empty(t, diagsV2)

		actions, rpcErr := client.codeAction(t, uri, rng, diagsV1, "quickfix")
		require.Nil(t, rpcErr)
		assert.Empty(t, actions, "already-fixed v2 must not emit stale v1 quickfixes")
	})

	t.Run("cancel_request_yields_32800_and_unknown_ignored", func(t *testing.T) {
		t.Parallel()

		env := newIsolatedEnv(t)
		ws, _ := setupStandardWorkspace(t, "")
		client := startLSP(t, ws, env.env)
		defer func() { assert.Equal(t, 0, client.shutdownAndExit(t)) }()

		client.initializeWithLintCaps(t, ws, nil)
		uri := pathToURI(t, filepath.Join(ws, "cancel.sql"))
		var lines []string
		for i := range 60 {
			lines = append(lines, fmt.Sprintf("SELECT COUNT(1) AS c_%d FROM users;", i))
		}
		sql := strings.Join(lines, "\n") + "\n"
		cursor := client.diagCursor()
		client.didOpen(t, uri, "bqlang", sql, 1)
		_, _, _ = client.waitDiagnostics317(t, uri, cursor, 10*time.Second)

		ch := client.startRequest(t, "cancel-ca-1", "textDocument/codeAction", map[string]any{
			"textDocument": map[string]any{"uri": uri},
			"range":        lspRange{Start: lspPosition{Line: 0, Character: 0}, End: lspPosition{Line: 59, Character: 10}},
			"context":      map[string]any{"diagnostics": []any{}, "only": []string{"source.fixAll.bqpls"}},
		})
		client.cancelRequest(t, "cancel-ca-1")

		select {
		case resp := <-ch:
			if resp.Error != nil {
				assert.Equal(t, -32800, resp.Error.Code)
			} else {
				assert.NotEmpty(t, resp.Result)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("timed out waiting for cancelled codeAction response")
		}

		client.cancelRequest(t, 999999)
		explainRaw, explainErr := client.executeCommand(t, "bqpls.explainRule", "CV04")
		require.Nil(t, explainErr)
		assert.Contains(t, string(explainRaw), "CV04")
	})

	t.Run("bare_union_dual_quickfixes_and_no_noqa", func(t *testing.T) {
		t.Parallel()

		env := newIsolatedEnv(t)
		ws, _ := setupStandardWorkspace(t, "")
		client := startLSP(t, ws, env.env)
		defer func() { assert.Equal(t, 0, client.shutdownAndExit(t)) }()

		client.initializeWithLintCaps(t, ws, nil)
		sql := "SELECT 1 AS a\nUNION\nSELECT 2 AS a\n"
		uri := pathToURI(t, filepath.Join(ws, "union.sql"))
		cursor := client.diagCursor()
		client.didOpen(t, uri, "bqlang", sql, 1)
		_, diags, _ := client.waitDiagnostics317(t, uri, cursor, 10*time.Second)

		var synDiags []lspDiagnostic317
		for _, d := range diags {
			if d.Code == "syntax" {
				synDiags = append(synDiags, d)
			}
		}
		require.NotEmpty(t, synDiags)

		actions, rpcErr := client.codeAction(t, uri, synDiags[0].Range, synDiags, "quickfix")
		require.Nil(t, rpcErr)
		require.NotEmpty(t, actions)

		var sawUnionAll, sawUnionDistinct bool
		for _, act := range actions {
			assert.NotContains(t, act.Title, "noqa", "syntax errors must not offer noqa quickfix")
			assert.NotContains(t, act.Title, "Disable", "syntax errors must not offer Disable quickfix")
			resolved := act
			if resolved.Edit == nil {
				var resErr *rpcError
				resolved, resErr = client.resolveCodeAction(t, act)
				require.Nil(t, resErr)
			}
			if resolved.Edit != nil {
				edited := applyTextEdits(sql, resolved.Edit.editsForURI(uri))
				if edited == "SELECT 1 AS a\nUNION ALL\nSELECT 2 AS a\n" {
					sawUnionAll = true
				}
				if edited == "SELECT 1 AS a\nUNION DISTINCT\nSELECT 2 AS a\n" {
					sawUnionDistinct = true
				}
			}
		}
		assert.True(t, sawUnionAll, "expected UNION ALL quickfix for bare UNION")
		assert.True(t, sawUnionDistinct, "expected UNION DISTINCT quickfix for bare UNION")
	})
}

// --- FA12: Onboarding Boundaries (5 Subtests) ---

func TestTier2_FA12_OnboardingBoundaries(t *testing.T) {
	t.Parallel()

	t.Run("add_noqa_idempotent_on_already_suppressed_file", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		qPath := filepath.Join(ws, "q.sql")
		writeFile(t, qPath, "SELECT * FROM users\n") //nolint:unqueryvet // SQL test fixture exercising SELECT *

		res1 := runCLI(t, bin, ws, env.env, "", "--add-noqa", "q.sql")
		assert.Equal(t, 0, res1.exitCode, "stderr: %s", res1.stderr)
		after1, err := os.ReadFile(qPath)
		require.NoError(t, err)
		assert.Contains(t, string(after1), "noqa")
		assert.Contains(t, string(after1), "BQP004")

		res2 := runCLI(t, bin, ws, env.env, "", "--add-noqa", "q.sql")
		assert.Equal(t, 0, res2.exitCode, "stderr: %s", res2.stderr)
		after2, err := os.ReadFile(qPath)
		require.NoError(t, err)
		assert.Equal(t, string(after1), string(after2))

		resCheck := runCLI(t, bin, ws, env.env, "", "--format", "json", "q.sql")
		assert.Equal(t, 0, resCheck.exitCode, "stderr: %s", resCheck.stderr)
		assert.Empty(t, parseJSONFindings(t, resCheck.stdout))
	})

	t.Run("add_noqa_on_clean_file_no_modification", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		qPath := filepath.Join(ws, "clean.sql")
		orig := "SELECT user_id FROM users\n"
		writeFile(t, qPath, orig)

		res := runCLI(t, bin, ws, env.env, "", "--add-noqa", "clean.sql")
		assert.Equal(t, 0, res.exitCode, "stderr: %s", res.stderr)
		got, err := os.ReadFile(qPath)
		require.NoError(t, err)
		assert.Equal(t, orig, string(got))
	})

	t.Run("add_noqa_does_not_mask_syntax_error", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		badPath := filepath.Join(ws, "bad.sql")
		writeFile(t, badPath, "SELECT FROM\n")

		resAdd := runCLI(t, bin, ws, env.env, "", "--add-noqa", "bad.sql")
		assert.LessOrEqual(t, resAdd.exitCode, 1, "stderr: %s", resAdd.stderr)

		after, err := os.ReadFile(badPath)
		require.NoError(t, err)
		assert.Equal(t, "SELECT FROM\n", string(after))

		resCheck := runCLI(t, bin, ws, env.env, "", "--format", "json", "bad.sql")
		assert.Equal(t, 1, resCheck.exitCode, "stderr: %s", resCheck.stderr)
		findings := parseJSONFindings(t, resCheck.stdout)
		assert.True(t, tier2HasCode(findings, "syntax"))
	})

	t.Run("migrate_sqlfluff_delegated_and_rule_options", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		ini := strings.Join([]string{
			"[sqlfluff]",
			"dialect = bigquery",
			"exclude_rules = LT01, CP01, AM09",
			"",
			"[sqlfluff:rules:aliasing.length]",
			"min_alias_length = 2",
			"max_alias_length = 8",
			"",
			"[sqlfluff:rules:convention.count_rows]",
			"prefer_count_1 = False",
			"prefer_count_0 = False",
		}, "\n") + "\n"
		writeFile(t, filepath.Join(ws, ".sqlfluff"), ini)

		resMig := runCLI(t, bin, ws, env.env, "", "migrate-sqlfluff", ".sqlfluff")
		assert.Equal(t, 0, resMig.exitCode, "stderr: %s", resMig.stderr)
		assert.Contains(t, resMig.stdout, "AM09")
		assert.Contains(t, resMig.stdout, "[lint.rules.al06]")
		assert.Contains(t, resMig.stdout, "min_alias_length = 2")

		cfgPath := filepath.Join(ws, ".bqfmt.toml")
		writeFile(t, cfgPath, resMig.stdout)
		writeFile(t, filepath.Join(ws, "q.sql"), "SELECT a.user_id FROM users AS a LIMIT 5 OFFSET 1\n")

		resLint := runCLI(t, bin, ws, env.env, "", "--config", cfgPath, "--extend-select", "AL06", "--format", "json", "q.sql")
		assert.Equal(t, 1, resLint.exitCode, "stderr: %s", resLint.stderr)
		findings := parseJSONFindings(t, resLint.stdout)
		assert.True(t, tier2HasCode(findings, "AL06"))
		assert.False(t, tier2HasCode(findings, "AM09"))
	})

	t.Run("migrate_sqlfluff_missing_or_no_args_exit_2", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()

		resNoArg := runCLI(t, bin, ws, env.env, "", "migrate-sqlfluff")
		assert.Equal(t, 2, resNoArg.exitCode)
		assert.NotEmpty(t, resNoArg.stderr)

		resMissing := runCLI(t, bin, ws, env.env, "", "migrate-sqlfluff", "missing.sqlfluff")
		assert.Equal(t, 2, resMissing.exitCode)
		assert.NotEmpty(t, resMissing.stderr)
	})
}

// --- FA13: Multi-Dialect Syntax Boundaries (5 Subtests) ---

func TestTier2_FA13_MultiDialectSyntaxBoundaries(t *testing.T) {
	t.Parallel()

	t.Run("malformed_sql_and_lexical_rules_still_run", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		writeFile(t, filepath.Join(ws, "mal.sql"), "SELECT FROM ;;\n#legacySQL\n")

		res := runCLI(t, bin, ws, env.env, "", "--format", "json", "mal.sql")
		assert.Equal(t, 1, res.exitCode, "stderr: %s", res.stderr)
		findings := parseJSONFindings(t, res.stdout)
		assert.True(t, tier2HasCode(findings, "syntax"))
		assert.True(t, tier2HasCode(findings, "ST12"))
		assert.True(t, tier2HasCode(findings, "BQI011"))
	})

	t.Run("unclosed_jinja_tag_and_comment_graceful", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		writeFile(t, filepath.Join(ws, "unclosed_expr.sql.j2"), "SELECT 1 AS a FROM {{ ref('users')\n")
		writeFile(t, filepath.Join(ws, "unclosed_cmt.sql.j2"), "{# unclosed jinja comment\nSELECT 1 AS a\n")

		res1 := runCLI(t, bin, ws, env.env, "", "--format", "json", "unclosed_expr.sql.j2")
		assert.LessOrEqual(t, res1.exitCode, 1, "unclosed Jinja expr must not crash; stderr=%s", res1.stderr)
		_ = parseJSONFindings(t, res1.stdout)

		res2 := runCLI(t, bin, ws, env.env, "", "--format", "json", "unclosed_cmt.sql.j2")
		assert.LessOrEqual(t, res2.exitCode, 1, "unclosed Jinja comment must not crash; stderr=%s", res2.stderr)
		_ = parseJSONFindings(t, res2.stdout)
	})

	t.Run("jinja_elif_else_multi_branch_linting", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		j2 := strings.Join([]string{
			"SELECT user_id",
			"FROM {{ ref('users') }}",
			"{% if var('mode') == 'a' %}",
			"WHERE user_id > 0",
			"{% elif var('mode') == 'b' %}",
			"WHERE user_id IN (SELECT COUNT(1) FROM {{ ref('orders') }})",
			"{% else %}",
			"WHERE country = NULL",
			"{% endif %}",
		}, "\n") + "\n"
		writeFile(t, filepath.Join(ws, "branches.sql.j2"), j2)

		res := runCLI(t, bin, ws, env.env, "", "--format", "json", "branches.sql.j2")
		assert.Equal(t, 1, res.exitCode, "stderr: %s", res.stderr)
		findings := parseJSONFindings(t, res.stdout)
		assert.False(t, tier2HasCode(findings, "syntax"))
		assert.True(t, tier2HasCodeAtLine(findings, "CV04", 6))
		assert.True(t, tier2HasCodeAtLine(findings, "CV05", 8))
	})

	t.Run("pipe_syntax_chained_operators_and_aggregate", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		sql := "FROM users\n|> WHERE country IS NOT NULL\n|> AGGREGATE COUNT(1) AS cnt GROUP BY country\n|> ORDER BY cnt DESC\n|> LIMIT 10\n"
		writeFile(t, filepath.Join(ws, "pipe_agg.sql"), sql)

		res := runCLI(t, bin, ws, env.env, "", "--format", "json", "pipe_agg.sql")
		assert.Equal(t, 1, res.exitCode, "stderr: %s", res.stderr)
		findings := parseJSONFindings(t, res.stdout)
		assert.False(t, tier2HasCode(findings, "syntax"))
		assert.True(t, tier2HasCodeAtLine(findings, "CV04", 3))
	})

	t.Run("gql_acyclic_bounded_clean_vs_raw_edge_return", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		writeFile(t, filepath.Join(ws, "gql_clean.sql"), "SELECT * FROM GRAPH_TABLE (g MATCH p = (a:Account)-[e:Tr]->{1, 3}(b:Account) WHERE IS_ACYCLIC(p) RETURN a.id AS src_id, b.id AS dst_id)\n") //nolint:unqueryvet // SQL test fixture exercising SELECT *
		writeFile(t, filepath.Join(ws, "gql_edge.sql"), "SELECT * FROM GRAPH_TABLE (g MATCH p = (a:Account)-[e:Tr]->{1, 3}(b:Account) WHERE IS_ACYCLIC(p) RETURN e)\n")                               //nolint:unqueryvet // SQL test fixture exercising SELECT *

		resClean := runCLI(t, bin, ws, env.env, "", "--format", "json", "gql_clean.sql")
		assert.Equal(t, 0, resClean.exitCode, "stderr: %s", resClean.stderr)
		assert.Empty(t, parseJSONFindings(t, resClean.stdout))

		resEdge := runCLI(t, bin, ws, env.env, "", "--format", "json", "gql_edge.sql")
		assert.Equal(t, 1, resEdge.exitCode, "stderr: %s", resEdge.stderr)
		assert.True(t, tier2HasCode(parseJSONFindings(t, resEdge.stdout), "BQG003"))
	})
}

// --- FA14: Discovery & Hierarchy Boundaries (5 Subtests) ---

func TestTier2_FA14_DiscoveryAndHierarchyBoundaries(t *testing.T) {
	t.Parallel()

	t.Run("gitignore_negation_pattern_reincludes_file", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		writeFile(t, filepath.Join(ws, ".gitignore"), "*.sql\n!keep.sql\n")
		writeFile(t, filepath.Join(ws, "drop.sql"), "SELECT COUNT(1) AS c FROM users\n")
		writeFile(t, filepath.Join(ws, "keep.sql"), "SELECT COUNT(1) AS c FROM users\n")

		res := runCLI(t, bin, ws, env.env, "", "--format", "json", ".")
		assert.Equal(t, 1, res.exitCode, "stderr: %s", res.stderr)
		findings := parseJSONFindings(t, res.stdout)
		require.NotEmpty(t, findings)
		for _, f := range findings {
			assert.Contains(t, f.File, "keep.sql")
			assert.NotContains(t, f.File, "drop.sql")
		}
	})

	t.Run("nested_bqfmt_lint_merge_vs_nearest_wins_print_options", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		fmtBin := requireBqfmt(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		// docs/config.md sections 4 and 7: the nearest .bqlang/config.toml decides,
		// and a child inherits its parent only through extends. Within the
		// chain [lint] merges (MergeLintHierarchy) while the child's [format]
		// keys override the parent's, which is the contract this case checks.
		writeFile(t, filepath.Join(ws, ".bqlang", "config.toml"), "[format]\nkeyword_style = \"LOWER_CASE\"\n\n[lint]\nignore = [\"BQP004\"]\n")
		writeFile(t, filepath.Join(ws, "sub", ".bqlang", "config.toml"), "extends = \"..\"\n\n[format]\nkeyword_style = \"UPPER_CASE\"\n\n[lint]\nextend_ignore = [\"CV04\"]\n")
		rootFile := filepath.Join(ws, "root.sql")
		writeFile(t, rootFile, "SELECT *, COUNT(1) AS cnt FROM users\n") //nolint:unqueryvet // SQL test fixture exercising SELECT *
		subFile := filepath.Join(ws, "sub", "child.sql")
		writeFile(t, subFile, "select *, count(1) as cnt from users\n") //nolint:unqueryvet // SQL test fixture exercising SELECT *

		resLint := runCLI(t, bin, ws, env.env, "", "--format", "json", "root.sql", "sub/child.sql")
		assert.Equal(t, 1, resLint.exitCode, "stderr: %s", resLint.stderr)
		findings := parseJSONFindings(t, resLint.stdout)
		var sawRootCV4 bool
		for _, f := range findings {
			assert.NotContains(t, f.File, "child.sql", "child must inherit BQP004 ignore and add CV04 ignore")
			if strings.Contains(f.File, "root.sql") && f.Code == "CV04" {
				sawRootCV4 = true
			}
		}
		assert.True(t, sawRootCV4)

		resFmtRoot := runCLI(t, fmtBin, ws, env.env, "", "-w", "root.sql")
		assert.Equal(t, 0, resFmtRoot.exitCode, "stderr: %s", resFmtRoot.stderr)
		rootAfter, err := os.ReadFile(rootFile)
		require.NoError(t, err)
		assert.Contains(t, string(rootAfter), "select")
		assert.NotContains(t, string(rootAfter), "SELECT")

		resFmtSub := runCLI(t, fmtBin, ws, env.env, "", "-w", "sub/child.sql")
		assert.Equal(t, 0, resFmtSub.exitCode, "stderr: %s", resFmtSub.stderr)
		subAfter, err := os.ReadFile(subFile)
		require.NoError(t, err)
		assert.Contains(t, string(subAfter), "SELECT")
		assert.NotContains(t, string(subAfter), "select")
	})

	t.Run("nested_bqfmt_parent_extend_select_reset_by_child_select", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		// The child extends the parent so it really inherits extend_select
		// (docs/config.md section 4); without extends the nearest file alone
		// decides and this case would pass without exercising the reset.
		writeFile(t, filepath.Join(ws, ".bqlang", "config.toml"), "[lint]\nextend_select = [\"BQI008\"]\n")
		writeFile(t, filepath.Join(ws, "sub", ".bqlang", "config.toml"), "extends = \"..\"\n\n[lint]\nselect = [\"DEFAULT\"]\n")
		writeFile(t, filepath.Join(ws, "root.sql"), "SELECT CASE WHEN user_id > 0 THEN 'a' ELSE 'b' END AS c FROM users\n")
		writeFile(t, filepath.Join(ws, "sub", "child.sql"), "SELECT CASE WHEN user_id > 0 THEN 'a' ELSE 'b' END AS c FROM users\n")

		res := runCLI(t, bin, ws, env.env, "", "--fail-on", "hint", "--format", "json", "root.sql", "sub/child.sql")
		assert.Equal(t, 1, res.exitCode, "stderr: %s", res.stderr)
		findings := parseJSONFindings(t, res.stdout)
		var rootHasBQI8, childHasBQI8 bool
		for _, f := range findings {
			if f.Code == "BQI008" {
				if strings.Contains(f.File, "root.sql") {
					rootHasBQI8 = true
				}
				if strings.Contains(f.File, "child.sql") {
					childHasBQI8 = true
				}
			}
		}
		assert.True(t, rootHasBQI8)
		assert.False(t, childHasBQI8, "child select = [\"DEFAULT\"] must reset inherited extend_select")
	})

	t.Run("nested_bqfmt_glob_rebasing_per_file_ignores", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		// Glob rebasing happens along an extends chain (docs/config.md
		// section 4); the implicit ancestor cascade was replaced (section 7).
		writeFile(t, filepath.Join(ws, ".bqlang", "config.toml"), "[lint.per_file_ignores]\n\"sub/ign/*.sql\" = [\"BQP004\"]\n\"other/*.sql\" = [\"BQP004\"]\n")
		writeFile(t, filepath.Join(ws, "sub", ".bqlang", "config.toml"), "extends = \"..\"\n\n[lint]\nunsafe_fixes = false\n")
		writeFile(t, filepath.Join(ws, "sub", "ign", "a.sql"), "SELECT * FROM users\n")    //nolint:unqueryvet // SQL test fixture exercising SELECT *
		writeFile(t, filepath.Join(ws, "sub", "active", "b.sql"), "SELECT * FROM users\n") //nolint:unqueryvet // SQL test fixture exercising SELECT *

		res := runCLI(t, bin, ws, env.env, "", "--format", "json", "sub")
		assert.Equal(t, 1, res.exitCode, "stderr: %s", res.stderr)
		findings := parseJSONFindings(t, res.stdout)
		var sawActive bool
		for _, f := range findings {
			assert.NotContains(t, f.File, "a.sql", "rebased sub/ign/*.sql must suppress BQP004 on sub/ign/a.sql")
			if strings.Contains(f.File, "b.sql") && f.Code == "BQP004" {
				sawActive = true
			}
		}
		assert.True(t, sawActive)
	})

	t.Run("respect_gitignore_false_in_toml_and_bql_extensions", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		writeFile(t, filepath.Join(ws, ".gitignore"), "gen/\n")
		writeFile(t, filepath.Join(ws, ".bqfmt.toml"), "[lint]\nrespect_gitignore = false\n")
		writeFile(t, filepath.Join(ws, "gen", "a.bql"), "SELECT COUNT(1) AS c FROM users\n")
		writeFile(t, filepath.Join(ws, "gen", "b.bql.tpl"), "SELECT COUNT(1) AS c FROM {{ ref('users') }}\n")
		writeFile(t, filepath.Join(ws, "gen", "notes.txt"), "SELECT COUNT(1) AS c FROM users\n")

		res := runCLI(t, bin, ws, env.env, "", "--format", "json", ".")
		assert.Equal(t, 1, res.exitCode, "stderr: %s", res.stderr)
		findings := parseJSONFindings(t, res.stdout)
		var sawBQL, sawTpl bool
		for _, f := range findings {
			assert.NotContains(t, f.File, "notes.txt")
			if strings.Contains(f.File, "a.bql") {
				sawBQL = true
			}
			if strings.Contains(f.File, "b.bql.tpl") {
				sawTpl = true
			}
		}
		assert.True(t, sawBQL)
		assert.True(t, sawTpl)
	})
}

// --- FA15: Offline --resolve Catalog Boundaries (5 Subtests) ---

func TestTier2_FA15_OfflineResolveBoundaries(t *testing.T) {
	t.Parallel()

	t.Run("resolve_false_with_nonexistent_schema_dir_no_error_no_cache", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		writeFile(t, filepath.Join(ws, ".bqfmt.toml"), "[lsp]\ndefault_project = \"my-proj\"\ndefault_dataset = \"analytics\"\nschema_dirs = [\"./nonexistent_schemas\"]\nbigquery_api_enabled = false\n")
		writeFile(t, filepath.Join(ws, "q.sql"), "SELECT COUNT(1) AS cnt FROM events\n")

		res := runCLI(t, bin, ws, env.env, "", "--resolve=false", "--format", "json", "q.sql")
		assert.Equal(t, 1, res.exitCode, "stderr: %s", res.stderr)
		findings := parseJSONFindings(t, res.stdout)
		assert.True(t, tier2HasCode(findings, "CV04"))
		assert.False(t, tier2HasCode(findings, "BQP001"))
		tier2AssertNoCacheDB(t, filepath.Dir(env.home), ws)
	})

	t.Run("resolve_true_nonexistent_schema_dir_graceful_empty_catalog", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		writeFile(t, filepath.Join(ws, "q.sql"), "SELECT * FROM unknown_tbl WHERE country = NULL\n") //nolint:unqueryvet // SQL test fixture exercising SELECT *

		res := runCLI(t, bin, ws, env.env, "", "--resolve=true", "--schema-dir", "./does_not_exist", "--project", "my-proj", "--dataset", "analytics", "--format", "json", "q.sql")
		assert.Equal(t, 1, res.exitCode, "nonexistent schema-dir must not exit 2; stderr=%s", res.stderr)
		findings := parseJSONFindings(t, res.stdout)
		assert.True(t, tier2HasCode(findings, "BQP004"))
		assert.True(t, tier2HasCode(findings, "CV05"))
	})

	t.Run("partial_catalog_flat_resolved_nil_no_cascading_semantic_errors", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		tier2SetupResolveSchemas(t, ws)
		sql := strings.Join([]string{
			"SELECT * FROM orders AS o INNER JOIN uncached_remote_tbl AS r ON o.order_id = r.id WHERE o.user_id NOT IN (SELECT x FROM uncached_other);",
		}, "\n") + "\n"
		writeFile(t, filepath.Join(ws, "partial.sql"), sql)

		res := runCLI(t, bin, ws, env.env, "", "--resolve=true", "--schema-dir", "./schemas", "--project", "my-proj", "--dataset", "analytics", "--format", "json", "partial.sql")
		assert.Equal(t, 1, res.exitCode, "stderr: %s", res.stderr)
		findings := parseJSONFindings(t, res.stdout)
		assert.False(t, tier2HasCode(findings, "semantic"), "uncached tables must suppress cascading semantic errors")
		assert.True(t, tier2HasCode(findings, "BQP004"))
		assert.True(t, tier2HasCode(findings, "BQC001"))
	})

	t.Run("tier_hybrid_monotonicity_and_safe_fix_upgrade", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		tier2SetupResolveSchemas(t, ws)
		writeFile(t, filepath.Join(ws, "mono.sql"), "SELECT a.user_id, country FROM users AS a INNER JOIN orders AS b ON a.user_id = b.user_id WHERE b.order_dt = DATE '2026-03-01' AND b.tenant_id = 't1' AND a.user_id NOT IN (SELECT user_id FROM users)\n")

		resAST := runCLI(t, bin, ws, env.env, "", "--resolve=false", "--format", "json", "mono.sql")
		assert.Equal(t, 1, resAST.exitCode, "stderr: %s", resAST.stderr)
		astFindings := parseJSONFindings(t, resAST.stdout)
		assert.True(t, tier2HasCode(astFindings, "BQC001"))

		resResolved := runCLI(t, bin, ws, env.env, "", "--resolve=true", "--schema-dir", "./schemas", "--project", "my-proj", "--dataset", "analytics", "--format", "json", "mono.sql")
		resolvedFindings := parseJSONFindings(t, resResolved.stdout)
		assert.False(t, tier2HasCode(resolvedFindings, "BQC001"))
		assert.True(t, tier2HasCode(resolvedFindings, "RF02"))

		// Under --resolve=true, RF02 upgrades to Safe fix (qualifies a.country).
		monoPath := filepath.Join(ws, "mono.sql")
		resFix := runCLI(t, bin, ws, env.env, "", "--resolve=true", "--fix", "--schema-dir", "./schemas", "--project", "my-proj", "--dataset", "analytics", "mono.sql")
		assert.Equal(t, 0, resFix.exitCode, "stderr: %s", resFix.stderr)
		after, err := os.ReadFile(monoPath)
		require.NoError(t, err)
		assert.Contains(t, string(after), "a.country")
	})

	t.Run("layered_corpus_schemas_strict_partition_enforcement", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)

		wsBase := t.TempDir()
		tier2LayerCorpusSchemas(t, wsBase, false)
		sql := "SELECT order_id FROM `corp-prod.retail_sales_04_anl.order_fact`\n"
		writeFile(t, filepath.Join(wsBase, "q.sql"), sql)

		resBase := runCLI(t, bin, wsBase, env.env, "", "--resolve=true", "--schema-dir", "./schemas", "--format", "json", "q.sql")
		assert.Equal(t, 0, resBase.exitCode, "stderr: %s", resBase.stderr)
		assert.False(t, tier2HasCode(parseJSONFindings(t, resBase.stdout), "BQP002"))

		wsStrict := t.TempDir()
		tier2LayerCorpusSchemas(t, wsStrict, true)
		writeFile(t, filepath.Join(wsStrict, "q.sql"), sql)

		resStrict := runCLI(t, bin, wsStrict, env.env, "", "--resolve=true", "--schema-dir", "./schemas", "--format", "json", "q.sql")
		assert.Equal(t, 1, resStrict.exitCode, "stderr: %s", resStrict.stderr)
		assert.True(t, tier2HasCode(parseJSONFindings(t, resStrict.stdout), "BQP002"))
	})
}
