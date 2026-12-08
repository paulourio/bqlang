//go:build bqlint_e2e

package e2e_test

import (
	"encoding/json"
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

func tier1HasCode(findings []cliFinding, code string) bool {
	for _, f := range findings {
		if f.Code == code {
			return true
		}
	}

	return false
}

func tier1FindByCode(findings []cliFinding, code string) []cliFinding {
	var out []cliFinding
	for _, f := range findings {
		if f.Code == code {
			out = append(out, f)
		}
	}

	return out
}

func tier1HasCodeAtLine(findings []cliFinding, code string, line int) bool {
	for _, f := range findings {
		if f.Code == code && f.Line == line {
			return true
		}
	}

	return false
}

func tier1OrdersSchema() schemaTableSpec {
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

func tier1MetricsSchema() schemaTableSpec {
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

func tier1ExtRawJSON() string {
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

func tier1SetupResolveSchemas(t *testing.T, ws string) string {
	t.Helper()

	schemaDir := filepath.Join(ws, "schemas")
	writeSchemaTableJSON(t, filepath.Join(schemaDir, "my-proj.analytics.users.json"), usersSchema())
	writeSchemaTableJSON(t, filepath.Join(schemaDir, "my-proj.analytics.events.json"), standardEventsSchema())
	writeSchemaTableJSON(t, filepath.Join(schemaDir, "my-proj.analytics.orders.json"), tier1OrdersSchema())
	writeSchemaTableJSON(t, filepath.Join(schemaDir, "my-proj.analytics.metrics.json"), tier1MetricsSchema())
	writeFile(t, filepath.Join(schemaDir, "my-proj.analytics.ext_raw.json"), tier1ExtRawJSON())

	return schemaDir
}

var tier1AllRuleCodes = []string{
	// AL (8)
	"AL01", "AL02", "AL03", "AL04", "AL05", "AL06", "AL08", "AL09",
	// AM (8)
	"AM01", "AM03", "AM04", "AM05", "AM06", "AM07", "AM08", "AM09",
	// BQ (1)
	"BQ01",
	// CV (9)
	"CV01", "CV02", "CV04", "CV05", "CV07", "CV08", "CV09", "CV12", "CV13",
	// JJ (1)
	"JJ01",
	// RF (7)
	"RF01", "RF02", "RF03", "RF04", "RF05", "RF06", "RF07",
	// ST (12)
	"ST01", "ST02", "ST03", "ST04", "ST05", "ST06", "ST07", "ST08", "ST09", "ST10", "ST11", "ST12",
	// BQP (21)
	"BQP001", "BQP002", "BQP003", "BQP004", "BQP005", "BQP006", "BQP007",
	"BQP008", "BQP009", "BQP010", "BQP011", "BQP012", "BQP013", "BQP014",
	"BQP015", "BQP016", "BQP017", "BQP018", "BQP019", "BQP020", "BQP021",
	// BQC (14)
	"BQC001", "BQC002", "BQC003", "BQC004", "BQC005", "BQC006", "BQC007",
	"BQC008", "BQC009", "BQC010", "BQC011", "BQC012", "BQC013", "BQC014", "BQC015",
	// BQM (5)
	"BQM001", "BQM002", "BQM003", "BQM004", "BQM005",
	// BQG (4)
	"BQG001", "BQG002", "BQG003", "BQG004",
	// BQI (11)
	"BQI001", "BQI002", "BQI003", "BQI004", "BQI005", "BQI006", "BQI007",
	"BQI008", "BQI009", "BQI010", "BQI011",
	// BQN (4)
	"BQN001", "BQN002", "BQN003", "BQN004",
	// BQL (3)
	"BQL001", "BQL002", "BQL003",
}

// --- FA01: CLI Profiles & Binary Surface (6 Cases) ---

func TestTier1_FA01_CLIProfiles(t *testing.T) {
	t.Parallel()

	t.Run("bqlint_default_no_resolve", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		tier1SetupResolveSchemas(t, ws)
		// Raising BQP001 to error keeps the point of the case: even an
		// error-severity semantic rule must stay silent without --resolve.
		writeFile(t, filepath.Join(ws, ".bqlang", "config.toml"), "[lint.severity]\nBQP001 = \"error\"\n")
		writeFile(t, filepath.Join(ws, "query.sql"), "SELECT tenant_id FROM events\n")

		res := runCLI(t, bin, ws, env.env, "", "--project", "my-proj", "--dataset", "analytics", "--schema-dir", "./schemas", "query.sql")
		assert.Equal(t, 0, res.exitCode, "stderr: %s", res.stderr)
		assert.False(t, catalogCacheExists(env.xdgCache))

		var cacheDBFound bool
		walkErr := filepath.WalkDir(env.home, func(_ string, d fs.DirEntry, wErr error) error {
			if wErr == nil && !d.IsDir() && d.Name() == "cache.db" {
				cacheDBFound = true
			}

			return nil
		})
		require.NoError(t, walkErr)
		assert.False(t, cacheDBFound, "bqlint --resolve=false must not create cache.db")
	})

	t.Run("bqlint_check_alias_and_double_dash_flags", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		tier1SetupResolveSchemas(t, ws)
		writeFile(t, filepath.Join(ws, "query.sql"), "SELECT tenant_id FROM events\n")

		res := runCLI(t, bin, ws, env.env, "", "check", "--resolve=true", "--format", "json", "--schema-dir", "./schemas", "--project", "my-proj", "--dataset", "analytics", "query.sql")
		assert.Equal(t, 1, res.exitCode, "stderr: %s", res.stderr)

		findings := parseJSONFindings(t, res.stdout)
		bqp1 := tier1FindByCode(findings, "BQP001")
		require.NotEmpty(t, bqp1)
		assert.Equal(t, 1, bqp1[0].Line)
		assert.Equal(t, "warning", bqp1[0].Severity)

		bqp3 := tier1FindByCode(findings, "BQP003")
		require.NotEmpty(t, bqp3)
		assert.Equal(t, 1, bqp3[0].Line)
		assert.Equal(t, "warning", bqp3[0].Severity)
	})

	t.Run("bqpls_check_and_lint_default_resolve_canonical", func(t *testing.T) {
		t.Parallel()

		bin := requireBqpls(t)
		env := newIsolatedEnv(t)
		ws, _ := setupStandardWorkspace(t, "")
		writeFile(t, filepath.Join(ws, "query.sql"), "SELECT tenant_id FROM events\n")

		resCheck := runCLI(t, bin, ws, env.env, "", "check", "--project", "my-proj", "--dataset", "analytics", "--schema-dir", "./schemas", "-format", "json", "query.sql")
		resLint := runCLI(t, bin, ws, env.env, "", "lint", "--project", "my-proj", "--dataset", "analytics", "--schema-dir", "./schemas", "--format", "json", "query.sql")
		assert.Equal(t, 1, resCheck.exitCode, "stderr: %s", resCheck.stderr)
		assert.Equal(t, 1, resLint.exitCode, "stderr: %s", resLint.stderr)
		assert.Equal(t, resCheck.stdout, resLint.stdout)

		findings := parseJSONFindings(t, resCheck.stdout)
		assert.True(t, tier1HasCode(findings, "BQP001"))
		assert.True(t, tier1HasCode(findings, "BQP003"))
	})

	t.Run("bqpls_check_resolve_false_override", func(t *testing.T) {
		t.Parallel()

		bin := requireBqpls(t)
		env := newIsolatedEnv(t)
		ws, _ := setupStandardWorkspace(t, "")
		writeFile(t, filepath.Join(ws, "query.sql"), "SELECT tenant_id FROM events\n")

		res := runCLI(t, bin, ws, env.env, "", "check", "--resolve=false", "--project", "my-proj", "--dataset", "analytics", "--schema-dir", "./schemas", "--format", "json", "query.sql")
		assert.Equal(t, 0, res.exitCode, "stderr: %s", res.stderr)
		assert.Empty(t, parseJSONFindings(t, res.stdout))
	})

	t.Run("stdin_and_stdin_filename_config_discovery", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		writeFile(t, filepath.Join(ws, "sub", ".bqlang", "config.toml"), "[lint]\nignore = [\"BQP004\"]\n")

		resSub := runCLI(t, bin, ws, env.env, "CREATE TABLE ds.dst AS SELECT * FROM users\n", "--stdin-filename", "sub/query.sql", "--format", "json")
		assert.Equal(t, 0, resSub.exitCode, "stderr: %s", resSub.stderr)
		assert.Empty(t, parseJSONFindings(t, resSub.stdout))

		resRoot := runCLI(t, bin, ws, env.env, "CREATE TABLE ds.dst AS SELECT * FROM users\n", "--stdin-filename", "root.sql", "--format", "json")
		assert.Equal(t, 1, resRoot.exitCode, "stderr: %s", resRoot.stderr)
		findings := parseJSONFindings(t, resRoot.stdout)
		bqp4 := tier1FindByCode(findings, "BQP004")
		require.NotEmpty(t, bqp4)
		assert.Equal(t, "root.sql", bqp4[0].File)
	})

	t.Run("single_dash_flag_compat_and_version_help", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		writeFile(t, filepath.Join(ws, "query.sql"), "CREATE TABLE ds.dst AS SELECT * FROM users\n")

		resLint := runCLI(t, bin, ws, env.env, "", "-format", "json", "-select", "BQP004", "query.sql")
		assert.Equal(t, 1, resLint.exitCode, "stderr: %s", resLint.stderr)
		assert.True(t, tier1HasCode(parseJSONFindings(t, resLint.stdout), "BQP004"))

		resVer := runCLI(t, bin, ws, env.env, "", "--version")
		assert.Equal(t, 0, resVer.exitCode)
		assert.NotEmpty(t, strings.TrimSpace(resVer.stdout))

		resHelp := runCLI(t, bin, ws, env.env, "", "-h")
		assert.Equal(t, 0, resHelp.exitCode)
		assert.NotEmpty(t, strings.TrimSpace(resHelp.stdout+resHelp.stderr))
	})
}

// --- FA02: SQLFluff-Compatible Rule Families (8 Cases) ---

func TestTier1_FA02_SQLFluffFamilies(t *testing.T) {
	t.Parallel()

	t.Run("family_AL_aliasing_rules", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		writeFile(t, filepath.Join(ws, ".bqlang", "config.toml"), "[lint.rules.al06]\nmin_alias_length = 2\n")
		sql := strings.Join([]string{
			"SELECT u.user_id FROM users u;",
			"SELECT user_id uid FROM users;",
			"SELECT user_id, user_id + 1 FROM users;",
			"SELECT a.user_id FROM users AS a INNER JOIN users AS a ON a.user_id = a.user_id;",
			"SELECT 1 AS c FROM users AS unused;",
			"SELECT a.user_id FROM users AS a;",
			"SELECT 1 AS x, 2 AS X;",
			"SELECT user_id AS user_id FROM users;",
		}, "\n") + "\n"
		writeFile(t, filepath.Join(ws, "al.sql"), sql)

		res := runCLI(t, bin, ws, env.env, "", "--select", "AL", "--format", "json", "al.sql")
		assert.Equal(t, 1, res.exitCode, "stderr: %s", res.stderr)
		findings := parseJSONFindings(t, res.stdout)
		for _, code := range []string{"AL01", "AL02", "AL03", "AL04", "AL05", "AL06", "AL08", "AL09"} {
			assert.True(t, tier1HasCode(findings, code), "expected %s in %+v", code, findings)
		}
	})

	t.Run("family_AM_ambiguous_rules", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		sql := strings.Join([]string{
			"SELECT DISTINCT user_id FROM users GROUP BY user_id;",
			"SELECT user_id, country FROM users ORDER BY user_id, country DESC;",
			"SELECT * FROM raw_t;",
			"SELECT a.user_id FROM users AS a JOIN orders AS b ON a.user_id = b.user_id;",
			"SELECT user_id, country, COUNT(*) AS cnt FROM users GROUP BY 1, country;",
			"SELECT 1 AS a, 2 AS b UNION ALL SELECT 3 AS a;",
			"SELECT a.user_id, b.order_id FROM users AS a, orders AS b;",
			"SELECT user_id FROM users LIMIT 5 OFFSET 1;",
		}, "\n") + "\n"
		writeFile(t, filepath.Join(ws, "am.sql"), sql)

		res := runCLI(t, bin, ws, env.env, "", "--select", "AM", "--format", "json", "am.sql")
		assert.Equal(t, 1, res.exitCode, "stderr: %s", res.stderr)
		findings := parseJSONFindings(t, res.stdout)
		for _, code := range []string{"AM01", "AM03", "AM04", "AM05", "AM06", "AM07", "AM08", "AM09"} {
			assert.True(t, tier1HasCode(findings, code), "expected %s in %+v", code, findings)
		}

		writeFile(t, filepath.Join(ws, "clean_am.sql"), "SELECT user_id, country, COUNT(*) AS cnt FROM users GROUP BY ALL;\nSELECT 1 AS a, 2 AS b UNION ALL BY NAME SELECT 3 AS a;\n")
		resClean := runCLI(t, bin, ws, env.env, "", "--select", "AM06,AM07", "--format", "json", "clean_am.sql")
		assert.Equal(t, 0, resClean.exitCode, "stderr: %s", resClean.stderr)
		assert.Empty(t, parseJSONFindings(t, resClean.stdout))
	})

	t.Run("family_BQ_and_delegated_exclusion_check", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		writeFile(t, filepath.Join(ws, "bq.sql"), "select WITH(x AS 1, x + 1) AS y")

		res := runCLI(t, bin, ws, env.env, "", "--select", "ALL", "--format", "json", "bq.sql")
		assert.Equal(t, 1, res.exitCode, "stderr: %s", res.stderr)
		findings := parseJSONFindings(t, res.stdout)
		assert.True(t, tier1HasCode(findings, "BQ01"))

		delegated := []string{
			"CP01", "CP02", "CP03", "CP04", "CP05",
			"LT01", "LT02", "LT03", "LT04", "LT05", "LT06", "LT07", "LT08", "LT09", "LT10", "LT11", "LT12", "LT13", "LT14", "LT15",
			"CV03", "CV06", "CV10", "AL07", "AL10", "AM02", "CV11", "OR01",
		}
		for _, f := range findings {
			assert.False(t, slices.Contains(delegated, f.Code), "unexpected delegated code %s", f.Code)
			assert.False(t, strings.HasPrefix(f.Code, "PG"), "unexpected PG code %s", f.Code)
			assert.False(t, strings.HasPrefix(f.Code, "TQ"), "unexpected TQ code %s", f.Code)
		}
	})

	t.Run("family_CV_convention_rules", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		writeFile(t, filepath.Join(ws, ".bqlang", "config.toml"), "[lint.rules.cv09]\nblocked_words = [\"legacy_col\"]\n")
		sql := strings.Join([]string{
			"SELECT user_id FROM users WHERE country <> 'US';",
			"SELECT IFNULL(country, 'US') AS c FROM users;",
			"SELECT COUNT(1) AS cnt FROM users;",
			"SELECT user_id FROM users WHERE country = NULL;",
			"(SELECT user_id FROM users);",
			"SELECT a.user_id FROM users AS a RIGHT JOIN orders AS b ON a.user_id = b.user_id;",
			"SELECT legacy_col FROM users;",
			"SELECT a.user_id FROM users AS a CROSS JOIN orders AS b WHERE a.user_id = b.user_id;",
			"WITH base AS (SELECT user_id FROM users), final AS (SELECT user_id FROM base) SELECT user_id FROM final;",
			"SELECT (country).IFNULL('US') AS c FROM users;",
		}, "\n") + "\n"
		writeFile(t, filepath.Join(ws, "cv.sql"), sql)

		res := runCLI(t, bin, ws, env.env, "", "--select", "CV", "--format", "json", "cv.sql")
		assert.Equal(t, 1, res.exitCode, "stderr: %s", res.stderr)
		findings := parseJSONFindings(t, res.stdout)
		for idx, code := range []string{"CV01", "CV02", "CV04", "CV05", "CV07", "CV08", "CV09", "CV12", "CV13"} {
			assert.True(t, tier1HasCodeAtLine(findings, code, idx+1), "expected %s at line %d in %+v", code, idx+1, findings)
		}

		assert.False(t, tier1HasCodeAtLine(findings, "CV02", 10), "chained .IFNULL() must not trigger CV02")
	})

	t.Run("family_JJ_jinja_padding", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		writeFile(t, filepath.Join(ws, "model.sql.j2"), "SELECT user_id FROM {{ref('users')}}\n{%if true%}\nWHERE 1 = 1\n{%endif%}\n{#bad#}\n")

		res := runCLI(t, bin, ws, env.env, "", "--format", "json", "model.sql.j2")
		assert.Equal(t, 1, res.exitCode, "stderr: %s", res.stderr)
		findings := parseJSONFindings(t, res.stdout)
		jj := tier1FindByCode(findings, "JJ01")
		assert.GreaterOrEqual(t, len(jj), 4)
		assert.True(t, tier1HasCodeAtLine(findings, "JJ01", 1))
		assert.True(t, tier1HasCodeAtLine(findings, "JJ01", 2))
		assert.True(t, tier1HasCodeAtLine(findings, "JJ01", 4))
		assert.True(t, tier1HasCodeAtLine(findings, "JJ01", 5))

		writeFile(t, filepath.Join(ws, "clean.sql.j2"), "SELECT user_id FROM {{ ref('users') }}\n")
		resClean := runCLI(t, bin, ws, env.env, "", "--select", "JJ01", "--format", "json", "clean.sql.j2")
		assert.Equal(t, 0, resClean.exitCode, "stderr: %s", resClean.stderr)
		assert.Empty(t, parseJSONFindings(t, resClean.stdout))
	})

	t.Run("family_RF_references_resolved_and_struct_safe", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		tier1SetupResolveSchemas(t, ws)

		sql := strings.Join([]string{
			"SELECT user_ctx.user_id FROM events WHERE event_date = DATE '2026-03-01';",
			"SELECT missing_tbl.tenant_id FROM events AS e WHERE e.event_date = DATE '2026-03-01';",
			"SELECT a.user_id, country FROM users AS a INNER JOIN orders AS b ON a.user_id = b.user_id;",
			"SELECT u.user_id, country FROM users AS u;",
			"SELECT 1 AS date;",
			"SELECT 1 AS `bad col`;",
			"SELECT `user_id` FROM `my-proj.analytics.users`;",
			"SELECT CONCAT(country, '_x') AS country, COUNT(*) OVER (PARTITION BY country) AS cnt FROM users;",
			"SELECT tenant_id FROM `my-proj.analytics.events_*` WHERE _TABLE_SUFFIX = '2026' AND event_date = DATE '2026-03-01';",
		}, "\n") + "\n"
		writeFile(t, filepath.Join(ws, "rf.sql"), sql)

		res := runCLI(t, bin, ws, env.env, "", "--resolve=true", "--select", "RF", "--schema-dir", "./schemas", "--project", "my-proj", "--dataset", "analytics", "--format", "json", "rf.sql")
		assert.Equal(t, 1, res.exitCode, "stderr: %s", res.stderr)
		findings := parseJSONFindings(t, res.stdout)

		assert.False(t, tier1HasCodeAtLine(findings, "RF01", 1), "STRUCT field access user_ctx.user_id must not trigger RF01")
		assert.True(t, tier1HasCodeAtLine(findings, "RF01", 2), "missing_tbl.tenant_id must trigger RF01")
		for _, code := range []string{"RF01", "RF02", "RF03", "RF04", "RF05", "RF06", "RF07"} {
			assert.True(t, tier1HasCode(findings, code), "expected %s in %+v", code, findings)
		}

		assert.False(t, tier1HasCodeAtLine(findings, "RF05", 9), "hyphen/wildcard table path must not trigger RF05")
	})

	t.Run("family_ST_structure_rules_and_exemptions", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		tier1SetupResolveSchemas(t, ws)
		sql := strings.Join([]string{
			"SELECT CASE WHEN user_id > 0 THEN 1 ELSE NULL END AS f FROM users;",
			"SELECT CASE WHEN user_id > 0 THEN TRUE ELSE FALSE END AS f FROM users;",
			"WITH unused_cte AS (SELECT 1 AS x) SELECT user_id FROM users;",
			"SELECT CASE WHEN user_id = 1 THEN 'a' ELSE CASE WHEN user_id = 2 THEN 'b' ELSE 'c' END END AS lbl FROM users;",
			"SELECT s.user_id FROM (SELECT user_id FROM users) AS s;",
			"SELECT a + 1 AS calc, a FROM (SELECT 1 AS a);",
			"SELECT a.user_id FROM users AS a INNER JOIN orders AS b USING (user_id);",
			"SELECT DISTINCT(user_id), country FROM users;",
			"SELECT a.user_id FROM users AS a INNER JOIN orders AS b ON b.user_id = a.user_id;",
			"SELECT user_id FROM users WHERE 1 = 1;",
			"SELECT u.user_id FROM users AS u LEFT JOIN orders AS o ON u.user_id = o.user_id;",
			"SELECT 1;;",
			"SELECT DISTINCT (country).TRIM(), user_id FROM users;",
			"DELETE FROM users WHERE TRUE;",
		}, "\n") + "\n"
		writeFile(t, filepath.Join(ws, "st.sql"), sql)

		res := runCLI(t, bin, ws, env.env, "", "--resolve=true", "--select", "ST", "--schema-dir", "./schemas", "--project", "my-proj", "--dataset", "analytics", "--format", "json", "st.sql")
		assert.Equal(t, 1, res.exitCode, "stderr: %s", res.stderr)
		findings := parseJSONFindings(t, res.stdout)
		for idx, code := range []string{"ST01", "ST02", "ST03", "ST04", "ST05", "ST06", "ST07", "ST08", "ST09", "ST10", "ST11", "ST12"} {
			assert.True(t, tier1HasCodeAtLine(findings, code, idx+1), "expected %s at line %d in %+v", code, idx+1, findings)
		}

		assert.False(t, tier1HasCodeAtLine(findings, "ST08", 13), "(country).TRIM() must not trigger ST08")
		assert.False(t, tier1HasCodeAtLine(findings, "ST10", 14), "DELETE ... WHERE TRUE must not trigger ST10")
	})

	t.Run("all_46_sqlfluff_rules_positive_negative_smoke", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		tier1SetupResolveSchemas(t, ws)
		writeFile(t, filepath.Join(ws, ".bqlang", "config.toml"), "[lint.rules.al06]\nmin_alias_length = 2\n\n[lint.rules.cv09]\nblocked_words = [\"legacy_col\"]\n")

		posSQL := strings.Join([]string{
			// AL01, AL02, AL03, AL04, AL05, AL06, AL08, AL09
			"SELECT u.user_id FROM users u;",
			"SELECT user_id uid FROM users;",
			"SELECT user_id, user_id + 1 FROM users;",
			"SELECT a.user_id FROM users AS a INNER JOIN users AS a ON a.user_id = a.user_id;",
			"SELECT 1 AS c FROM users AS unused;",
			"SELECT a.user_id FROM users AS a;",
			"SELECT 1 AS x, 2 AS X;",
			"SELECT user_id AS user_id FROM users;",
			// AM01, AM03, AM04, AM05, AM06, AM07, AM08, AM09
			"SELECT DISTINCT user_id FROM users GROUP BY user_id;",
			"SELECT user_id, country FROM users ORDER BY user_id, country DESC;",
			"SELECT * FROM raw_t;",
			"SELECT a.user_id FROM users AS a JOIN orders AS b ON a.user_id = b.user_id;",
			"SELECT user_id, country, COUNT(*) AS cnt FROM users GROUP BY 1, country;",
			"SELECT 1 AS a, 2 AS b UNION ALL SELECT 3 AS a;",
			"SELECT a.user_id, b.order_id FROM users AS a, orders AS b;",
			"SELECT user_id FROM users LIMIT 5 OFFSET 1;",
			// BQ01
			"SELECT WITH(x AS 1, x + 1) AS y;",
			// CV01, CV02, CV04, CV05, CV07, CV08, CV09, CV12, CV13
			"SELECT user_id FROM users WHERE country <> 'US';",
			"SELECT IFNULL(country, 'US') AS c FROM users;",
			"SELECT COUNT(1) AS cnt FROM users;",
			"SELECT user_id FROM users WHERE country = NULL;",
			"(SELECT user_id FROM users);",
			"SELECT a.user_id FROM users AS a RIGHT JOIN orders AS b ON a.user_id = b.user_id;",
			"SELECT legacy_col FROM users;",
			"SELECT a.user_id FROM users AS a CROSS JOIN orders AS b WHERE a.user_id = b.user_id;",
			"WITH base AS (SELECT user_id FROM users), final AS (SELECT user_id FROM base) SELECT user_id FROM final;",
			// RF01..RF07
			"SELECT missing_tbl.tenant_id FROM events AS e WHERE e.event_date = DATE '2026-03-01';",
			"SELECT a.user_id, country FROM users AS a INNER JOIN orders AS b ON a.user_id = b.user_id;",
			"SELECT u.user_id, country FROM users AS u;",
			"SELECT 1 AS date;",
			"SELECT 1 AS `bad col`;",
			"SELECT `user_id` FROM `my-proj.analytics.users`;",
			"SELECT CONCAT(country, '_x') AS country, COUNT(*) OVER (PARTITION BY country) AS cnt FROM users;",
			// ST01..ST12
			"SELECT CASE WHEN user_id > 0 THEN 1 ELSE NULL END AS f FROM users;",
			"SELECT CASE WHEN user_id > 0 THEN TRUE ELSE FALSE END AS f FROM users;",
			"WITH unused_cte AS (SELECT 1 AS x) SELECT user_id FROM users;",
			"SELECT CASE WHEN user_id = 1 THEN 'a' ELSE CASE WHEN user_id = 2 THEN 'b' ELSE 'c' END END AS lbl FROM users;",
			"SELECT s.user_id FROM (SELECT user_id FROM users) AS s;",
			"SELECT a + 1 AS calc, a FROM (SELECT 1 AS a);",
			"SELECT a.user_id FROM users AS a INNER JOIN orders AS b USING (user_id);",
			"SELECT DISTINCT(user_id), country FROM users;",
			"SELECT a.user_id FROM users AS a INNER JOIN orders AS b ON b.user_id = a.user_id;",
			"SELECT user_id FROM users WHERE 1 = 1;",
			"SELECT u.user_id FROM users AS u LEFT JOIN orders AS o ON u.user_id = o.user_id;",
			"SELECT 1;;",
		}, "\n") + "\n"
		writeFile(t, filepath.Join(ws, "pos.sql"), posSQL)
		writeFile(t, filepath.Join(ws, "pos_jj.sql.j2"), "SELECT user_id FROM {{ref('users')}}\n")

		resPos := runCLI(t, bin, ws, env.env, "", "--resolve=true", "--select", "AL,AM,BQ,CV,JJ,RF,ST", "--schema-dir", "./schemas", "--project", "my-proj", "--dataset", "analytics", "--format", "json", "pos.sql", "pos_jj.sql.j2")
		assert.Equal(t, 1, resPos.exitCode, "stderr: %s", resPos.stderr)
		posFindings := parseJSONFindings(t, resPos.stdout)
		all46 := []string{
			"AL01", "AL02", "AL03", "AL04", "AL05", "AL06", "AL08", "AL09",
			"AM01", "AM03", "AM04", "AM05", "AM06", "AM07", "AM08", "AM09",
			"BQ01",
			"CV01", "CV02", "CV04", "CV05", "CV07", "CV08", "CV09", "CV12", "CV13",
			"JJ01",
			"RF01", "RF02", "RF03", "RF04", "RF05", "RF06", "RF07",
			"ST01", "ST02", "ST03", "ST04", "ST05", "ST06", "ST07", "ST08", "ST09", "ST10", "ST11", "ST12",
		}
		require.Len(t, all46, 46)
		for _, code := range all46 {
			assert.True(t, tier1HasCode(posFindings, code), "expected positive finding for SQLFluff rule %s", code)
		}

		cleanSQL := strings.Join([]string{
			"SELECT usr.user_id, usr.country, usr.user_id + 1 AS next_id",
			"FROM `my-proj.analytics.users` AS usr",
			"INNER JOIN `my-proj.analytics.orders` AS ord ON usr.user_id = ord.user_id",
			"WHERE ord.order_dt = DATE '2026-03-01' AND ord.tenant_id = 't1' AND usr.country IS NOT NULL;",
		}, "\n") + "\n"
		writeFile(t, filepath.Join(ws, "clean.sql"), cleanSQL)

		res := runCLI(t, bin, ws, env.env, "", "--resolve=true", "--select", "AL,AM,BQ,CV,JJ,RF,ST", "--schema-dir", "./schemas", "--project", "my-proj", "--dataset", "analytics", "--format", "json", "clean.sql")
		assert.Equal(t, 0, res.exitCode, "stderr: %s", res.stderr)
		assert.Empty(t, parseJSONFindings(t, res.stdout))
	})
}

// --- FA03: BigQuery Perf & Correctness Rules (7 Cases) ---

func TestTier1_FA03_BQPerfAndCorrectness(t *testing.T) {
	t.Parallel()

	t.Run("bqp_partition_and_cluster_canonical_codes", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		tier1SetupResolveSchemas(t, ws)

		sql := strings.Join([]string{
			"SELECT tenant_id FROM events WHERE tenant_id = 't1';",
			"SELECT order_id FROM orders WHERE order_dt = DATE '2026-03-01';",
			"SELECT order_id FROM orders WHERE tenant_id = 't1';",
			"SELECT * FROM ext_raw;",
		}, "\n") + "\n"
		writeFile(t, filepath.Join(ws, "part.sql"), sql)

		res := runCLI(t, bin, ws, env.env, "", "--resolve=true", "--schema-dir", "./schemas", "--project", "my-proj", "--dataset", "analytics", "--format", "json", "part.sql")
		assert.Equal(t, 1, res.exitCode, "stderr: %s", res.stderr)
		findings := parseJSONFindings(t, res.stdout)
		assert.True(t, tier1HasCode(findings, "BQP001"))
		assert.True(t, tier1HasCode(findings, "BQP002"))
		assert.True(t, tier1HasCode(findings, "BQP003"))
		bqp5 := tier1FindByCode(findings, "BQP005")
		require.NotEmpty(t, bqp5)
		assert.Equal(t, "error", bqp5[0].Severity)

		cleanSQL := strings.Join([]string{
			"SELECT tenant_id FROM events WHERE event_date = DATE '2026-03-01' AND tenant_id = 't1';",
			"SELECT order_id FROM orders WHERE order_dt = DATE '2026-03-01' AND tenant_id = 't1';",
			"SELECT event_id FROM ext_raw;",
		}, "\n") + "\n"
		writeFile(t, filepath.Join(ws, "clean.sql"), cleanSQL)
		resClean := runCLI(t, bin, ws, env.env, "", "--resolve=true", "--schema-dir", "./schemas", "--project", "my-proj", "--dataset", "analytics", "--format", "json", "clean.sql")
		assert.Equal(t, 0, resClean.exitCode, "stderr: %s", resClean.stderr)
	})

	t.Run("bqp_select_star_exemptions", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		sql := strings.Join([]string{
			"CREATE TABLE ds.dst AS SELECT * FROM users;",
			"SELECT * FROM users;",
			"WITH c AS (SELECT user_id FROM users) SELECT * FROM c;",
			"CREATE TEMP TABLE tmp AS SELECT user_id FROM users; SELECT * FROM tmp;",
			"CREATE TABLE ds.dst2 AS SELECT * EXCEPT(country) FROM users;",
			"SELECT COUNT(*) AS cnt FROM users;",
			"SELECT 1 FROM orders WHERE EXISTS (SELECT * FROM users);",
			"SELECT * FROM GRAPH_TABLE (g MATCH (n:Account) RETURN n.id AS id);",
		}, "\n") + "\n"
		writeFile(t, filepath.Join(ws, "star.sql"), sql)

		res := runCLI(t, bin, ws, env.env, "", "--format", "json", "star.sql")
		assert.Equal(t, 1, res.exitCode, "stderr: %s", res.stderr)
		findings := parseJSONFindings(t, res.stdout)
		bqp4 := tier1FindByCode(findings, "BQP004")
		require.Len(t, bqp4, 1, "expected only line 1 persistent SELECT * to trigger BQP004, got %+v", bqp4)
		assert.Equal(t, 1, bqp4[0].Line)
	})

	t.Run("bqp_ast_partition_info_schema_wildcard_loop_cte", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		sql := strings.Join([]string{
			"SELECT id FROM tbl WHERE FORMAT_DATE('%Y%m', event_dt) = '202603';",
			"SELECT job_id FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT;",
			"WITH h AS (SELECT user_id, COUNT(*) AS c FROM orders GROUP BY user_id) SELECT a.user_id FROM h AS a INNER JOIN h AS b ON a.user_id = b.user_id;",
			"SELECT a.order_id FROM orders AS a INNER JOIN (SELECT order_id, MAX(updated_ts) AS mx FROM orders GROUP BY order_id) AS b ON a.order_id = b.order_id AND a.updated_ts = b.mx;",
			"SELECT a.user_id, b.order_id FROM users AS a CROSS JOIN orders AS b;",
			"WITH s AS (SELECT user_id FROM users ORDER BY user_id) SELECT user_id FROM s;",
			"FOR r IN (SELECT user_id FROM users) DO UPDATE orders SET status = 'X' WHERE user_id = r.user_id; END FOR;",
			"SELECT u.user_id FROM users AS u CROSS JOIN UNNEST([1, 2]) AS el;",
			"SELECT a.user_id FROM users AS a INNER JOIN orders AS b ON LOWER(a.country) = LOWER(b.status);",
			"DELETE FROM users WHERE TRUE;",
			"SELECT user_id FROM `my-proj.analytics.events_*`;",
			"SELECT graph_name FROM `region-us`.INFORMATION_SCHEMA.PROPERTY_GRAPHS;",
			"WITH tot AS (SELECT COUNT(*) AS n FROM orders) SELECT a.user_id, tot.n FROM users AS a CROSS JOIN tot;",
		}, "\n") + "\n"
		writeFile(t, filepath.Join(ws, "bqp_ast.sql"), sql)

		res := runCLI(t, bin, ws, env.env, "", "--format", "json", "bqp_ast.sql")
		assert.Equal(t, 1, res.exitCode, "stderr: %s", res.stderr)
		findings := parseJSONFindings(t, res.stdout)
		for _, code := range []string{"BQP006", "BQP007", "BQP008", "BQP009", "BQP010", "BQP014", "BQP015", "BQP018", "BQP019", "BQP020", "BQP021"} {
			assert.True(t, tier1HasCode(findings, code), "expected %s in %+v", code, findings)
		}

		bqp15 := tier1FindByCode(findings, "BQP015")
		require.NotEmpty(t, bqp15)
		assert.Equal(t, "error", bqp15[0].Severity)
		assert.False(t, tier1HasCodeAtLine(findings, "BQP007", 12), "INFORMATION_SCHEMA.PROPERTY_GRAPHS must not trigger BQP007")
		assert.False(t, tier1HasCodeAtLine(findings, "BQP010", 13), "1-row scalar aggregate CTE CROSS JOIN must not trigger BQP010")
	})

	t.Run("bqp_optin_numeric_bignumeric_approx_ddl", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		tier1SetupResolveSchemas(t, ws)
		sql := strings.Join([]string{
			"SELECT tenant_id, CAST(SUM(amount) AS FLOAT64) AS s FROM orders WHERE order_dt = DATE '2026-03-01' GROUP BY tenant_id;",
			"SELECT CAST(1 AS BIGNUMERIC) AS v;",
			"SELECT COUNT(DISTINCT user_id) AS u FROM users;",
			"CREATE TABLE my_proj.analytics.f1 (dt DATE, id INT64) PARTITION BY dt;",
			"CREATE TABLE my_proj.analytics.f2 (is_active_ind BOOL, id INT64) CLUSTER BY is_active_ind;",
		}, "\n") + "\n"
		writeFile(t, filepath.Join(ws, "bqp_opt.sql"), sql)

		res := runCLI(t, bin, ws, env.env, "", "--resolve=true", "--select", "BQP011,BQP012,BQP013,BQP016,BQP017", "--schema-dir", "./schemas", "--project", "my-proj", "--dataset", "analytics", "--format", "json", "bqp_opt.sql")
		assert.Equal(t, 1, res.exitCode, "stderr: %s", res.stderr)
		findings := parseJSONFindings(t, res.stdout)
		for _, code := range []string{"BQP011", "BQP012", "BQP013", "BQP016", "BQP017"} {
			assert.True(t, tier1HasCode(findings, code), "expected %s in %+v", code, findings)
		}
	})

	t.Run("bqc_3vl_null_unnest_merge_exception_traps", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		sql := strings.Join([]string{
			"SELECT user_id FROM users WHERE user_id NOT IN (SELECT user_id FROM orders);",
			"SELECT u.user_id, el FROM users AS u, UNNEST([1, 2]) AS el;",
			"MERGE INTO orders AS t USING stg AS s ON t.order_dt >= DATE '2026-03-01' AND t.order_id = s.order_id WHEN NOT MATCHED BY SOURCE THEN DELETE;",
			"BEGIN BEGIN TRANSACTION; UPDATE users SET country = 'US' WHERE user_id = 1; COMMIT TRANSACTION; EXCEPTION WHEN ERROR THEN ROLLBACK TRANSACTION; END;",
			"SELECT user_id FROM users WHERE country NOT IN ('US', NULL);",
		}, "\n") + "\n"
		writeFile(t, filepath.Join(ws, "bqc_core.sql"), sql)

		res := runCLI(t, bin, ws, env.env, "", "--format", "json", "bqc_core.sql")
		assert.Equal(t, 1, res.exitCode, "stderr: %s", res.stderr)
		findings := parseJSONFindings(t, res.stdout)
		assert.True(t, tier1HasCode(findings, "BQC001"))
		assert.True(t, tier1HasCode(findings, "BQC002"))
		assert.False(t, tier1HasCode(findings, "AM08"), "comma UNNEST must emit BQC002, not AM08")

		bqc3 := tier1FindByCode(findings, "BQC003")
		require.NotEmpty(t, bqc3)
		assert.Equal(t, "error", bqc3[0].Severity)
		assert.True(t, tier1HasCode(findings, "BQC004"))

		bqc10 := tier1FindByCode(findings, "BQC010")
		require.NotEmpty(t, bqc10)
		assert.Equal(t, "error", bqc10[0].Severity)
	})

	t.Run("bqc_tx_window_recursive_insert", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		sql := strings.Join([]string{
			"BEGIN BEGIN TRANSACTION; CREATE TABLE p.ds.perm (x INT64); COMMIT TRANSACTION; END;",
			"SELECT user_id, LAST_VALUE(country) OVER (PARTITION BY user_id ORDER BY signup_at) AS c FROM users;",
			"WITH RECURSIVE r AS (SELECT 1 AS n UNION DISTINCT SELECT n + 1 FROM r WHERE n < 5) SELECT n FROM r;",
			"INSERT INTO users SELECT 1, 'US', CURRENT_TIMESTAMP();",
		}, "\n") + "\n"
		writeFile(t, filepath.Join(ws, "bqc_more.sql"), sql)

		res := runCLI(t, bin, ws, env.env, "", "--format", "json", "bqc_more.sql")
		assert.Equal(t, 1, res.exitCode, "stderr: %s", res.stderr)
		findings := parseJSONFindings(t, res.stdout)

		bqc5 := tier1FindByCode(findings, "BQC005")
		require.NotEmpty(t, bqc5)
		assert.Equal(t, "error", bqc5[0].Severity)
		assert.True(t, tier1HasCode(findings, "BQC007"))

		bqc9 := tier1FindByCode(findings, "BQC009")
		require.NotEmpty(t, bqc9)
		assert.Equal(t, "error", bqc9[0].Severity)

		bqc13 := tier1FindByCode(findings, "BQC013")
		require.NotEmpty(t, bqc13)
		assert.Equal(t, "warning", bqc13[0].Severity)
	})

	t.Run("bqc_resolved_and_optin_rules", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		tier1SetupResolveSchemas(t, ws)
		sql := strings.Join([]string{
			"SELECT a / b AS r FROM metrics;",
			"SELECT a FROM metrics WHERE score = 1.5;",
			"SELECT CURRENT_DATE() AS d;",
			"SELECT CONCAT('c:', country) AS lbl FROM users;",
			"CREATE TABLE my_proj.analytics.out_tbl AS SELECT SAFE_DIVIDE(amount, qty) AS r FROM metrics;",
		}, "\n") + "\n"
		writeFile(t, filepath.Join(ws, "bqc_res.sql"), sql)

		res := runCLI(t, bin, ws, env.env, "", "--resolve=true", "--select", "BQC006,BQC008,BQC011,BQC012,BQC014", "--schema-dir", "./schemas", "--project", "my-proj", "--dataset", "analytics", "--format", "json", "bqc_res.sql")
		assert.Equal(t, 1, res.exitCode, "stderr: %s", res.stderr)
		findings := parseJSONFindings(t, res.stdout)
		for _, code := range []string{"BQC006", "BQC008", "BQC011", "BQC012", "BQC014"} {
			assert.True(t, tier1HasCode(findings, code), "expected %s in %+v", code, findings)
		}

		resDef := runCLI(t, bin, ws, env.env, "", "--resolve=true", "--schema-dir", "./schemas", "--project", "my-proj", "--dataset", "analytics", "--format", "json", "bqc_res.sql")
		assert.Equal(t, 1, resDef.exitCode, "stderr: %s", resDef.stderr)
		assert.True(t, tier1HasCode(parseJSONFindings(t, resDef.stdout), "BQC008"), "BQC008 must be active under DEFAULT")
	})
}

// --- FA04: BigQuery ML, Graph/GQL, Idioms, Naming & Meta (6 Cases) ---

func TestTier1_FA04_MLGraphIdiomNamingMeta(t *testing.T) {
	t.Parallel()

	t.Run("bqm_ml_and_ai_rules", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		sql := strings.Join([]string{
			"CREATE OR REPLACE MODEL m TRANSFORM (ML.STANDARD_SCALER(x) AS sx, y) OPTIONS (model_type = 'LINEAR_REG', input_label_cols = ['y']) AS (SELECT x, y FROM t);",
			"SELECT id, AI.GENERATE(txt, connection_id => 'us.conn').result AS res FROM feedback;",
			"WITH emb AS (SELECT id, AI.EMBED(txt, connection_id => 'us.conn', endpoint => 'gemini-embedding-001').result AS v FROM items WHERE id > 0) SELECT a.id FROM emb AS a INNER JOIN emb AS b ON a.id < b.id;",
			"CREATE MODEL m2 OPTIONS (model_type = 'LINEAR_REG', input_label_cols = ['y']) AS (SELECT (x - 35.0) / 12.0 AS sx, y FROM t);",
			"CREATE MATERIALIZED VIEW mv AS SELECT user_id, CURRENT_DATE() AS d FROM users;",
		}, "\n") + "\n"
		writeFile(t, filepath.Join(ws, "bqm.sql"), sql)

		res := runCLI(t, bin, ws, env.env, "", "--select", "DEFAULT,BQM004", "--format", "json", "bqm.sql")
		assert.Equal(t, 1, res.exitCode, "stderr: %s", res.stderr)
		findings := parseJSONFindings(t, res.stdout)

		for _, tc := range []struct {
			code string
			sev  string
		}{
			{"BQM001", "error"},
			{"BQM002", "error"},
			{"BQM003", "error"},
			{"BQM004", "info"},
			{"BQM005", "error"},
		} {
			matches := tier1FindByCode(findings, tc.code)
			require.NotEmpty(t, matches, "expected %s in %+v", tc.code, findings)
			assert.Equal(t, tc.sev, matches[0].Severity)
		}
	})

	t.Run("bqg_graph_and_script_declare_let", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		sql := strings.Join([]string{
			"SELECT * FROM GRAPH_TABLE (g MATCH (a:Account)-[e:Transfers]->*(b:Account) RETURN a.id AS src_id);",
			"SELECT * FROM GRAPH_TABLE (g MATCH p = (a:Account)-[e:Transfers]->{1, 4}(b:Account) RETURN a.id AS src_id);",
			"SELECT * FROM GRAPH_TABLE (g MATCH (n:Account) RETURN n);",
			"BEGIN DECLARE unused_v INT64 DEFAULT 1; SELECT * FROM GRAPH_TABLE (g MATCH (a:Account) LET unused_l = 1 RETURN a.id AS id); END;",
		}, "\n") + "\n"
		writeFile(t, filepath.Join(ws, "bqg.sql"), sql)

		res := runCLI(t, bin, ws, env.env, "", "--format", "json", "bqg.sql")
		assert.Equal(t, 1, res.exitCode, "stderr: %s", res.stderr)
		findings := parseJSONFindings(t, res.stdout)

		for _, tc := range []struct {
			code string
			sev  string
		}{
			{"BQG001", "error"},
			{"BQG002", "warning"},
			{"BQG003", "error"},
			{"BQG004", "warning"},
		} {
			matches := tier1FindByCode(findings, tc.code)
			require.NotEmpty(t, matches, "expected %s in %+v", tc.code, findings)
			assert.Equal(t, tc.sev, matches[0].Severity)
		}

		assert.False(t, tier1HasCode(findings, "BQP004"), "GRAPH_TABLE wildcard projection must not emit BQP004")
	})

	t.Run("bqi_default_on_idioms_and_legacysql", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		sql := strings.Join([]string{
			"SELECT user_id FROM (SELECT user_id, ROW_NUMBER() OVER (ORDER BY user_id) AS rn FROM users) WHERE rn = 1;",
			"SELECT COUNT(CASE WHEN country = 'US' THEN 1 END) AS c FROM users;",
			"SELECT user_id FROM orders GROUP BY user_id HAVING MAX(CASE WHEN status = 'PAID' THEN 1 ELSE 0 END) = 1;",
			"FROM users |> SELECT *, UPPER(country) AS cu;",
		}, "\n") + "\n"
		writeFile(t, filepath.Join(ws, "bqi_def.sql"), sql)
		writeFile(t, filepath.Join(ws, "legacy.sql"), "#legacySQL\nSELECT 1 FROM [p:d.t]\n")

		res := runCLI(t, bin, ws, env.env, "", "--format", "json", "bqi_def.sql", "legacy.sql")
		assert.Equal(t, 1, res.exitCode, "stderr: %s", res.stderr)
		findings := parseJSONFindings(t, res.stdout)

		for _, code := range []string{"BQI001", "BQI002", "BQI003"} {
			assert.True(t, tier1HasCode(findings, code), "expected %s in %+v", code, findings)
		}

		bqi9 := tier1FindByCode(findings, "BQI009")
		require.NotEmpty(t, bqi9)
		assert.Equal(t, "info", bqi9[0].Severity)

		bqi11 := tier1FindByCode(findings, "BQI011")
		require.NotEmpty(t, bqi11)
		assert.Equal(t, "error", bqi11[0].Severity)
	})

	t.Run("bqi_optin_idioms_and_chained_calls", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		sql := strings.Join([]string{
			"SELECT country, user_id, COUNT(*) AS cnt FROM users GROUP BY 1, 2;",
			"SELECT ROUND(GREATEST(IFNULL(SAFE_DIVIDE(a, b), 0.0), 0.0), 4) AS v FROM metrics;",
			"SELECT ROUND(SAFE_DIVIDE((SUM(order_amt) - SUM(refund_amt)) - SUM(fee_amt), SUM(order_amt) - SUM(refund_amt)), 4) AS a, ROUND(((SUM(order_amt) - SUM(refund_amt)) - SUM(fee_amt)) * 0.1, 2) AS b FROM settlement;",
			"SELECT SUM(a) OVER (PARTITION BY b ORDER BY a) AS s1, AVG(a) OVER (PARTITION BY b ORDER BY a) AS s2 FROM metrics;",
			"SELECT CASE WHEN user_id > 0 THEN 'pos' ELSE 'neg' END AS s FROM users;",
			"SELECT CAST('2026-03-01' AS DATE) AS d;",
		}, "\n") + "\n"
		writeFile(t, filepath.Join(ws, "bqi_opt.sql"), sql)

		resOpt := runCLI(t, bin, ws, env.env, "", "--select", "BQI004,BQI005,BQI006,BQI007,BQI008,BQI010", "--format", "json", "bqi_opt.sql")
		assert.Equal(t, 1, resOpt.exitCode, "stderr: %s", resOpt.stderr)
		optFindings := parseJSONFindings(t, resOpt.stdout)
		for _, code := range []string{"BQI004", "BQI005", "BQI006", "BQI007", "BQI008", "BQI010"} {
			assert.True(t, tier1HasCode(optFindings, code), "expected opt-in %s in %+v", code, optFindings)
		}

		resDef := runCLI(t, bin, ws, env.env, "", "--format", "json", "bqi_opt.sql")
		defFindings := parseJSONFindings(t, resDef.stdout)
		for _, code := range []string{"BQI004", "BQI005", "BQI006", "BQI007", "BQI008", "BQI010"} {
			assert.False(t, tier1HasCode(defFindings, code), "opt-in %s must not fire under DEFAULT", code)
		}
	})

	t.Run("bqn_optin_naming_governance_pack", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		writeFile(t, filepath.Join(ws, "bqn.sql"), "CREATE SCHEMA p.bad_ds;\nCREATE TABLE p.bad_ds.bad_tbl (bad_col STRING, created_dt TIMESTAMP);\n")

		resDef := runCLI(t, bin, ws, env.env, "", "--format", "json", "bqn.sql")
		defFindings := parseJSONFindings(t, resDef.stdout)
		for _, code := range []string{"BQN001", "BQN002", "BQN003", "BQN004"} {
			assert.False(t, tier1HasCode(defFindings, code), "opt-in %s must not fire by default", code)
		}

		resBQN := runCLI(t, bin, ws, env.env, "", "--select", "BQN", "--format", "json", "bqn.sql")
		assert.Equal(t, 1, resBQN.exitCode, "stderr: %s", resBQN.stderr)
		bqnFindings := parseJSONFindings(t, resBQN.stdout)
		for _, code := range []string{"BQN001", "BQN002", "BQN003", "BQN004"} {
			assert.True(t, tier1HasCode(bqnFindings, code), "expected %s in %+v", code, bqnFindings)
		}
	})

	t.Run("bql_meta_rules_noqa_and_format_drift", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		writeFile(t, filepath.Join(ws, "bql.sql"), "select   user_id from users -- noqa: BQP004, FAKE999\n")

		res := runCLI(t, bin, ws, env.env, "", "--select", "DEFAULT,BQL003", "--format", "json", "bql.sql")
		assert.Equal(t, 1, res.exitCode, "stderr: %s", res.stderr)
		findings := parseJSONFindings(t, res.stdout)
		assert.True(t, tier1HasCode(findings, "BQL001"))
		assert.True(t, tier1HasCode(findings, "BQL002"))
		assert.True(t, tier1HasCode(findings, "BQL003"))
	})
}

// --- FA05: Unified .bqlang/config.toml Config & Precedence (6 Cases) ---

func TestTier1_FA05_ConfigAndPrecedence(t *testing.T) {
	t.Parallel()

	t.Run("flat_section_and_multistyle_toml_with_lint", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		writeFile(t, filepath.Join(ws, "q.sql"), "SELECT * FROM users\n")

		configs := map[string]string{
			"format.toml":     "[format]\nkeyword_style = \"UPPER_CASE\"\n\n[lint]\nignore = [\"BQP004\"]\n",
			"cost.toml":       "[cost]\nwarn_above = \"1 TB\"\n\n[lint]\nignore = [\"BQP004\"]\n",
			"multistyle.toml": "[format]\nkeyword_style = \"UPPER_CASE\"\n\n[[format.styles]]\nname = \"default\"\ninclude = \"*\"\n[format.styles.options]\nkeyword_style = \"UPPER_CASE\"\n\n[lint]\nignore = [\"BQP004\"]\n",
		}
		for name, body := range configs {
			cfgPath := filepath.Join(ws, name)
			writeFile(t, cfgPath, body)
			res := runCLI(t, bin, ws, env.env, "", "--config", cfgPath, "--format", "json", "q.sql")
			assert.Equal(t, 0, res.exitCode, "config %s failed: stderr=%s", name, res.stderr)
			assert.Empty(t, parseJSONFindings(t, res.stdout))
		}
	})

	t.Run("unknown_lint_key_rejected_exit_2", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		writeFile(t, filepath.Join(ws, "q.sql"), "SELECT 1\n")

		writeFile(t, filepath.Join(ws, "bad1.toml"), "[lint]\nnonexistent_option = true\n")
		res1 := runCLI(t, bin, ws, env.env, "", "--config", "bad1.toml", "q.sql")
		assert.Equal(t, 2, res1.exitCode)
		assert.NotEmpty(t, res1.stderr)

		writeFile(t, filepath.Join(ws, "bad2.toml"), "[lint.rules.al01]\nbad_opt = 1\n")
		res2 := runCLI(t, bin, ws, env.env, "", "--config", "bad2.toml", "q.sql")
		assert.Equal(t, 2, res2.exitCode)
		assert.NotEmpty(t, res2.stderr)
	})

	t.Run("select_extend_select_ignore_slug_and_prefix", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		writeFile(t, filepath.Join(ws, "sel.toml"), "[lint]\nselect = [\"DEFAULT\"]\nextend_select = [\"prefer-if-over-case\"]\nignore = [\"select-star-persistent\"]\n")
		writeFile(t, filepath.Join(ws, "q.sql"), "SELECT *, CASE WHEN 1 = 1 THEN 'a' ELSE 'b' END AS c FROM users\n")

		res := runCLI(t, bin, ws, env.env, "", "--config", "sel.toml", "--format", "json", "q.sql")
		assert.Equal(t, 1, res.exitCode, "stderr: %s", res.stderr)
		findings := parseJSONFindings(t, res.stdout)
		assert.True(t, tier1HasCode(findings, "BQI008"))
		assert.True(t, tier1HasCode(findings, "ST10"))
		assert.False(t, tier1HasCode(findings, "BQP004"))
	})

	t.Run("lint_severity_and_per_file_ignores", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		writeFile(t, filepath.Join(ws, ".bqlang", "config.toml"), "[lint.severity]\nBQP004 = \"error\"\n\n[lint.per_file_ignores]\n\"staging/**/*.sql\" = [\"BQP004\"]\n")
		writeFile(t, filepath.Join(ws, "staging", "q.sql"), "CREATE TABLE ds.dst AS SELECT * FROM users\n")
		writeFile(t, filepath.Join(ws, "prod", "q.sql"), "CREATE TABLE ds.dst AS SELECT * FROM users\n")

		res := runCLI(t, bin, ws, env.env, "", "--format", "json", "staging/q.sql", "prod/q.sql")
		assert.Equal(t, 1, res.exitCode, "stderr: %s", res.stderr)
		findings := parseJSONFindings(t, res.stdout)

		var stagingCount, prodErrors int
		for _, f := range findings {
			if strings.Contains(f.File, "staging") && f.Code == "BQP004" {
				stagingCount++
			}
			if strings.Contains(f.File, "prod") && f.Code == "BQP004" && f.Severity == "error" {
				prodErrors++
			}
		}
		assert.Equal(t, 0, stagingCount)
		assert.Equal(t, 1, prodErrors)
	})

	t.Run("legacy_lsp_severity_bridge", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		tier1SetupResolveSchemas(t, ws)
		writeFile(t, filepath.Join(ws, ".bqlang", "config.toml"), "[lint.severity]\nBQP002 = \"error\"\nBQP003 = \"off\"\n")
		writeFile(t, filepath.Join(ws, "q.sql"), "SELECT order_id FROM orders\n")

		res := runCLI(t, bin, ws, env.env, "", "--resolve=true", "--project", "my-proj", "--dataset", "analytics", "--schema-dir", "./schemas", "--format", "json", "q.sql")
		assert.Equal(t, 1, res.exitCode, "stderr: %s", res.stderr)
		findings := parseJSONFindings(t, res.stdout)
		bqp2 := tier1FindByCode(findings, "BQP002")
		require.NotEmpty(t, bqp2)
		assert.Equal(t, "error", bqp2[0].Severity)
		assert.False(t, tier1HasCode(findings, "BQP003"))
	})

	t.Run("five_level_precedence_cli_gt_lint_gt_lsp", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		tier1SetupResolveSchemas(t, ws)
		writeFile(t, filepath.Join(ws, ".bqlang", "config.toml"), "[lint.severity]\nBQP002 = \"error\"\n")
		writeFile(t, filepath.Join(ws, "q.sql"), "SELECT order_id FROM orders\n")

		resLint := runCLI(t, bin, ws, env.env, "", "--resolve=true", "--project", "my-proj", "--dataset", "analytics", "--schema-dir", "./schemas", "--format", "json", "q.sql")
		assert.Equal(t, 1, resLint.exitCode, "stderr: %s", resLint.stderr)
		bqp2 := tier1FindByCode(parseJSONFindings(t, resLint.stdout), "BQP002")
		require.NotEmpty(t, bqp2)
		assert.Equal(t, "error", bqp2[0].Severity)

		resCLI := runCLI(t, bin, ws, env.env, "", "--resolve=true", "--project", "my-proj", "--dataset", "analytics", "--schema-dir", "./schemas", "--ignore", "BQP002", "--format", "json", "q.sql")
		assert.False(t, tier1HasCode(parseJSONFindings(t, resCLI.stdout), "BQP002"))
	})
}

// --- FA06: Suppression Directives (6 Cases) ---

func TestTier1_FA06_Suppressions(t *testing.T) {
	t.Parallel()

	t.Run("inline_noqa_sql_block_and_jinja", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		// GoogleSQL requires ';' between statements; without it the second
		// SELECT is a syntax error and neither directive matches a finding.
		writeFile(t, filepath.Join(ws, "q.sql"), "CREATE TABLE ds.dst AS SELECT * FROM users; -- noqa\nSELECT COUNT(1) AS cnt FROM users /* noqa: CV04 */;\n")
		writeFile(t, filepath.Join(ws, "model.sql.j2"), "CREATE TABLE ds.dst AS SELECT * FROM users {# noqa: BQP004 #}\n")

		res := runCLI(t, bin, ws, env.env, "", "--format", "json", "q.sql", "model.sql.j2")
		assert.Equal(t, 0, res.exitCode, "stderr: %s", res.stderr)
		assert.Empty(t, parseJSONFindings(t, res.stdout))
	})

	t.Run("noqa_legacy_slug_and_prefix_aliases", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		tier1SetupResolveSchemas(t, ws)
		writeFile(t, filepath.Join(ws, "q.sql"), "SELECT order_id FROM orders -- noqa: missing_partition_filter, BQP003\n")

		res := runCLI(t, bin, ws, env.env, "", "--resolve=true", "--schema-dir", "./schemas", "--project", "my-proj", "--dataset", "analytics", "--format", "json", "q.sql")
		assert.Equal(t, 0, res.exitCode, "stderr: %s", res.stderr)
		assert.Empty(t, parseJSONFindings(t, res.stdout))
	})

	t.Run("range_disable_enable_directives", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		sql := strings.Join([]string{
			"-- noqa: disable=BQP004",
			"CREATE TABLE ds.dst1 AS SELECT * FROM users;",
			"-- noqa: enable=BQP004",
			"-- bqlint: disable=BQP004",
			"CREATE TABLE ds.dst2 AS SELECT * FROM users;",
			"-- bqlint: enable=BQP004",
			"CREATE TABLE ds.dst3 AS SELECT * FROM users;",
		}, "\n") + "\n"
		writeFile(t, filepath.Join(ws, "q.sql"), sql)

		res := runCLI(t, bin, ws, env.env, "", "--format", "json", "q.sql")
		assert.Equal(t, 1, res.exitCode, "stderr: %s", res.stderr)
		findings := parseJSONFindings(t, res.stdout)
		assert.False(t, tier1HasCodeAtLine(findings, "BQP004", 2))
		assert.False(t, tier1HasCodeAtLine(findings, "BQP004", 5))
		assert.True(t, tier1HasCodeAtLine(findings, "BQP004", 7))
	})

	t.Run("ignore_next_line_survives_multiline", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		writeFile(t, filepath.Join(ws, "q.sql"), "-- bqlint: ignore-next-line BQP004\nCREATE TABLE ds.dst AS SELECT *\nFROM users\n")

		res := runCLI(t, bin, ws, env.env, "", "--format", "json", "q.sql")
		assert.Equal(t, 0, res.exitCode, "stderr: %s", res.stderr)
		assert.Empty(t, parseJSONFindings(t, res.stdout))
	})

	t.Run("file_level_skip_and_ignore", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		writeFile(t, filepath.Join(ws, "skip.sql"), "-- bqlint: skip\nSELECT * FROM users WHERE x = NULL\n")
		writeFile(t, filepath.Join(ws, "ign.sql"), "-- bqlint: ignore=BQP004\nSELECT * FROM users WHERE x = NULL\n")

		res := runCLI(t, bin, ws, env.env, "", "--format", "json", "skip.sql", "ign.sql")
		assert.Equal(t, 1, res.exitCode, "stderr: %s", res.stderr)
		findings := parseJSONFindings(t, res.stdout)

		for _, f := range findings {
			assert.NotContains(t, f.File, "skip.sql")
		}

		var hasCV5 bool
		for _, f := range findings {
			if strings.Contains(f.File, "ign.sql") {
				assert.NotEqual(t, "BQP004", f.Code)
				if f.Code == "CV05" {
					hasCV5 = true
				}
			}
		}
		assert.True(t, hasCV5)
	})

	t.Run("syntax_semantic_non_suppressible", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		tier1SetupResolveSchemas(t, ws)
		writeFile(t, filepath.Join(ws, "bad_syn.sql"), "SELECT FROM -- noqa\n")
		writeFile(t, filepath.Join(ws, "bad_sem.sql"), "SELECT nope FROM users -- noqa\n")

		resSyn := runCLI(t, bin, ws, env.env, "", "--format", "json", "bad_syn.sql")
		assert.Equal(t, 1, resSyn.exitCode, "stderr: %s", resSyn.stderr)
		assert.NotEmpty(t, parseJSONFindings(t, resSyn.stdout))

		resSem := runCLI(t, bin, ws, env.env, "", "--resolve=true", "--schema-dir", "./schemas", "--project", "my-proj", "--dataset", "analytics", "--format", "json", "bad_sem.sql")
		assert.Equal(t, 1, resSem.exitCode, "stderr: %s", resSem.stderr)
		assert.NotEmpty(t, parseJSONFindings(t, resSem.stdout))
	})
}

// --- FA07: Multi-Pass Autofix & bqfmt Integration (6 Cases) ---

func TestTier1_FA07_AutofixAndFormat(t *testing.T) {
	t.Parallel()

	t.Run("fix_applies_safe_only_preserves_unsafe", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		qPath := filepath.Join(ws, "q.sql")
		writeFile(t, qPath, "SELECT COUNT(1) AS cnt, user_id AS user_id FROM users WHERE country = NULL\n")

		res := runCLI(t, bin, ws, env.env, "", "--fix", "--format", "json", "q.sql")
		assert.Equal(t, 1, res.exitCode, "stderr: %s", res.stderr)
		findings := parseJSONFindings(t, res.stdout)
		assert.True(t, tier1HasCode(findings, "CV05"))

		fixedBytes, err := os.ReadFile(qPath)
		require.NoError(t, err)
		fixed := string(fixedBytes)
		assert.Contains(t, fixed, "COUNT(*)")
		assert.NotContains(t, fixed, "user_id AS user_id")
		assert.Contains(t, fixed, "= NULL")
	})

	t.Run("unsafe_fixes_and_unfixable_exclusion", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		qPath := filepath.Join(ws, "q.sql")
		writeFile(t, qPath, "WITH dead AS (SELECT 1 AS x) SELECT COUNT(1) FROM users WHERE country = NULL\n")

		res := runCLI(t, bin, ws, env.env, "", "--fix", "--unsafe-fixes", "--unfixable", "ST03", "--format", "json", "q.sql")
		assert.Equal(t, 1, res.exitCode, "stderr: %s", res.stderr)
		assert.True(t, tier1HasCode(parseJSONFindings(t, res.stdout), "ST03"))

		fixedBytes, err := os.ReadFile(qPath)
		require.NoError(t, err)
		fixed := string(fixedBytes)
		assert.Contains(t, fixed, "COUNT(*)")
		assert.Contains(t, fixed, "IS NULL")
		assert.Contains(t, fixed, "WITH dead")
	})

	t.Run("diff_and_fix_only_modes", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		orig := "SELECT COUNT(1) AS cnt FROM users WHERE country = NULL\n"
		qPath := filepath.Join(ws, "q.sql")
		writeFile(t, qPath, orig)

		resDiff := runCLI(t, bin, ws, env.env, "", "--diff", "q.sql")
		assert.Equal(t, 1, resDiff.exitCode, "stderr: %s", resDiff.stderr)
		assert.Contains(t, resDiff.stdout, "-SELECT COUNT(1)")
		assert.Contains(t, resDiff.stdout, "+SELECT COUNT(*)")

		afterDiff, err := os.ReadFile(qPath)
		require.NoError(t, err)
		assert.Equal(t, orig, string(afterDiff), "--diff must not modify file on disk")

		resFixOnly := runCLI(t, bin, ws, env.env, "", "--fix-only", "q.sql")
		assert.Equal(t, 0, resFixOnly.exitCode, "stderr: %s", resFixOnly.stderr)

		afterFix, readErr := os.ReadFile(qPath)
		require.NoError(t, readErr)
		assert.Contains(t, string(afterFix), "COUNT(*)")
	})

	t.Run("show_fixes_and_multipass_convergence", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		writeFile(t, filepath.Join(ws, "q.sql"), "SELECT DISTINCT(user_id) AS user_id, COUNT(1) AS cnt FROM users\n")

		resFix := runCLI(t, bin, ws, env.env, "", "--fix", "--show-fixes", "q.sql")
		assert.Equal(t, 0, resFix.exitCode, "stderr: %s", resFix.stderr)
		assert.NotEmpty(t, strings.TrimSpace(resFix.stdout))

		resRecheck := runCLI(t, bin, ws, env.env, "", "--format", "json", "q.sql")
		assert.Equal(t, 0, resRecheck.exitCode, "stderr: %s", resRecheck.stderr)
		assert.Empty(t, parseJSONFindings(t, resRecheck.stdout))
	})

	t.Run("format_after_fix_auto_and_explicit", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		fmtBin := requireBqfmt(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()

		cleanSrc := strings.Join([]string{
			"SELECT country, COUNT(1) AS n_users",
			"  FROM users",
			" GROUP BY country;",
		}, "\n") + "\n"
		// Ensure cleanSrc is pre-formatted by bqfmt (reads stdin when no file args are given) so auto triggers.
		fmtPre := runCLI(t, fmtBin, ws, env.env, cleanSrc)
		require.Equal(t, 0, fmtPre.exitCode, "bqfmt stdin preformat stderr: %s", fmtPre.stderr)
		require.NotEmpty(t, fmtPre.stdout)
		cleanSrc = fmtPre.stdout
		cleanPath := filepath.Join(ws, "q_clean.sql")
		writeFile(t, cleanPath, cleanSrc)
		resPreCheckClean := runCLI(t, fmtBin, ws, env.env, "", "--check", "q_clean.sql")
		require.Equal(t, 0, resPreCheckClean.exitCode, "q_clean.sql should be bqfmt-clean before --fix")

		resAuto := runCLI(t, bin, ws, env.env, "", "--fix", "--unsafe-fixes", "q_clean.sql")
		assert.Equal(t, 0, resAuto.exitCode, "stderr: %s", resAuto.stderr)
		resCheckClean := runCLI(t, fmtBin, ws, env.env, "", "--check", "q_clean.sql")
		assert.Equal(t, 0, resCheckClean.exitCode, "q_clean.sql should remain bqfmt-clean")

		dirtyPath := filepath.Join(ws, "q_dirty.sql")
		writeFile(t, dirtyPath, "select   count(1)   from   users\n")
		resExplicit := runCLI(t, bin, ws, env.env, "", "--fix", "--format-after-fix", "q_dirty.sql")
		assert.Equal(t, 0, resExplicit.exitCode, "stderr: %s", resExplicit.stderr)
		dirtyAfter, err := os.ReadFile(dirtyPath)
		require.NoError(t, err)
		assert.Equal(t, "SELECT COUNT(*)\n  FROM users\n", string(dirtyAfter))
		resCheckDirty := runCLI(t, fmtBin, ws, env.env, "", "--check", "q_dirty.sql")
		assert.Equal(t, 0, resCheckDirty.exitCode, "q_dirty.sql should be bqfmt-clean after --format-after-fix")
	})

	t.Run("jj01_jinja_fix_preserves_template_safety_i2", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		j2Path := filepath.Join(ws, "model.sql.j2")
		writeFile(t, j2Path, "SELECT COUNT(1) FROM {{ref('users')}}\n")

		res := runCLI(t, bin, ws, env.env, "", "--fix", "model.sql.j2")
		assert.Equal(t, 0, res.exitCode, "stderr: %s", res.stderr)

		got, err := os.ReadFile(j2Path)
		require.NoError(t, err)
		assert.Equal(t, "SELECT COUNT(*) FROM {{ ref('users') }}\n", string(got))
	})
}

// --- FA08: Persistent lint_cache.db & bqlint clean (5 Cases) ---

func TestTier1_FA08_LintCacheAndClean(t *testing.T) {
	t.Parallel()

	t.Run("cache_created_and_isolated_from_catalog_db", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		cacheDir := filepath.Join(ws, "cache")
		writeFile(t, filepath.Join(ws, "q.sql"), "SELECT COUNT(1) AS cnt FROM users\n")

		res := runCLI(t, bin, ws, env.env, "", "--cache-dir", cacheDir, "--format", "json", "q.sql")
		assert.Equal(t, 1, res.exitCode, "stderr: %s", res.stderr)
		assert.True(t, lintCacheExists(cacheDir))
		assert.False(t, catalogCacheExists(cacheDir))
		stats := inspectLintCacheDB(t, cacheDir)
		assert.GreaterOrEqual(t, stats.EntryCount, 1)
	})

	t.Run("no_cache_flag_skips_db_creation", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		cacheDir := filepath.Join(ws, "cache")
		writeFile(t, filepath.Join(ws, "q.sql"), "SELECT COUNT(1) AS cnt FROM users\n")

		res := runCLI(t, bin, ws, env.env, "", "--no-cache", "--cache-dir", cacheDir, "--format", "json", "q.sql")
		assert.Equal(t, 1, res.exitCode, "stderr: %s", res.stderr)
		assert.False(t, lintCacheExists(cacheDir))
	})

	t.Run("warm_cache_hit_and_content_invalidation", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		cacheDir := filepath.Join(ws, "cache")
		qPath := filepath.Join(ws, "q.sql")
		writeFile(t, qPath, "SELECT COUNT(1) AS cnt FROM users\n")

		res1 := runCLI(t, bin, ws, env.env, "", "--cache-dir", cacheDir, "--format", "json", "q.sql")
		assert.Equal(t, 1, res1.exitCode, "stderr: %s", res1.stderr)
		res2 := runCLI(t, bin, ws, env.env, "", "--cache-dir", cacheDir, "--format", "json", "q.sql")
		assert.Equal(t, 1, res2.exitCode, "stderr: %s", res2.stderr)
		assert.Equal(t, res1.stdout, res2.stdout)

		writeFile(t, qPath, "SELECT COUNT(*) AS cnt FROM users\n")
		res3 := runCLI(t, bin, ws, env.env, "", "--cache-dir", cacheDir, "--format", "json", "q.sql")
		assert.Equal(t, 0, res3.exitCode, "stderr: %s", res3.stderr)
		assert.Empty(t, parseJSONFindings(t, res3.stdout))
	})

	t.Run("schema_digest_invalidation_under_resolve", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		cacheDir := filepath.Join(ws, "cache")
		ordersPath := filepath.Join(ws, "schemas", "my-proj.analytics.orders.json")

		unpartOrders := tier1OrdersSchema()
		unpartOrders.TimePartitioning = nil
		unpartOrders.Clustering = nil
		writeSchemaTableJSON(t, ordersPath, unpartOrders)
		writeFile(t, filepath.Join(ws, "q.sql"), "SELECT order_id FROM orders\n")

		res1 := runCLI(t, bin, ws, env.env, "", "--resolve=true", "--cache-dir", cacheDir, "--schema-dir", "./schemas", "--project", "my-proj", "--dataset", "analytics", "--format", "json", "q.sql")
		assert.False(t, tier1HasCode(parseJSONFindings(t, res1.stdout), "BQP002"))

		writeSchemaTableJSON(t, ordersPath, tier1OrdersSchema())
		res2 := runCLI(t, bin, ws, env.env, "", "--resolve=true", "--cache-dir", cacheDir, "--schema-dir", "./schemas", "--project", "my-proj", "--dataset", "analytics", "--format", "json", "q.sql")
		assert.Equal(t, 1, res2.exitCode, "stderr: %s", res2.stderr)
		assert.True(t, tier1HasCode(parseJSONFindings(t, res2.stdout), "BQP002"))
	})

	t.Run("bqlint_clean_preserves_catalog_cache_db", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		cacheDir := filepath.Join(ws, "cache")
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
}

// --- FA09: Rule Discovery & Statistics (5 Cases) ---

func TestTier1_FA09_RulesAndStatistics(t *testing.T) {
	t.Parallel()

	t.Run("bqlint_rules_lists_all_109_rules", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()

		res := runCLI(t, bin, ws, env.env, "", "rules")
		assert.Equal(t, 0, res.exitCode, "stderr: %s", res.stderr)
		for _, code := range tier1AllRuleCodes {
			assert.Contains(t, res.stdout, code, "bqlint rules missing %s", code)
		}
	})

	t.Run("bqlint_rules_explain_single_code_and_slug", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()

		resCode := runCLI(t, bin, ws, env.env, "", "rules", "BQP001")
		assert.Equal(t, 0, resCode.exitCode, "stderr: %s", resCode.stderr)
		assert.Contains(t, resCode.stdout, "BQP001")
		assert.Contains(t, resCode.stdout, "require-partition-filter")

		resSlug := runCLI(t, bin, ws, env.env, "", "rules", "comma-unnest-drops-rows")
		assert.Equal(t, 0, resSlug.exitCode, "stderr: %s", resSlug.stderr)
		assert.Contains(t, resSlug.stdout, "BQC002")
		assert.Contains(t, resSlug.stdout, "comma-unnest-drops-rows")
	})

	t.Run("bqlint_rules_unknown_code_exits_2", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()

		res := runCLI(t, bin, ws, env.env, "", "rules", "NOPE999")
		assert.Equal(t, 2, res.exitCode)
		assert.NotEmpty(t, res.stderr)
	})

	t.Run("statistics_flag_aggregates_counts", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		writeFile(t, filepath.Join(ws, "q.sql"), "SELECT COUNT(1), COUNT(0) FROM users WHERE country = NULL\n")

		resText := runCLI(t, bin, ws, env.env, "", "--statistics", "q.sql")
		assert.Equal(t, 1, resText.exitCode, "stderr: %s", resText.stderr)
		assert.Contains(t, resText.stdout, "CV04")
		assert.Contains(t, resText.stdout, "CV05")
		assert.Contains(t, resText.stdout, "2")

		resJSON := runCLI(t, bin, ws, env.env, "", "--statistics", "--format", "json", "q.sql")
		assert.Equal(t, 1, resJSON.exitCode, "stderr: %s", resJSON.stderr)
		assert.Contains(t, resJSON.stdout+resJSON.stderr, "CV04")
	})

	t.Run("statistics_clean_repo", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		writeFile(t, filepath.Join(ws, "clean.sql"), "SELECT user_id FROM users\n")

		res := runCLI(t, bin, ws, env.env, "", "--statistics", "clean.sql")
		assert.Equal(t, 0, res.exitCode, "stderr: %s", res.stderr)
	})
}

// --- FA10: CI Reporters & Exit Codes (7 Cases) ---

func TestTier1_FA10_ReportersAndExitCodes(t *testing.T) {
	t.Parallel()

	t.Run("format_text_and_concise", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		writeFile(t, filepath.Join(ws, "q.sql"), "SELECT COUNT(1) FROM users\n")

		resText := runCLI(t, bin, ws, env.env, "", "--format", "text", "q.sql")
		assert.Equal(t, 1, resText.exitCode, "stderr: %s", resText.stderr)
		assert.Contains(t, resText.stdout, "q.sql:1:")
		assert.Contains(t, resText.stdout, "CV04")

		resConcise := runCLI(t, bin, ws, env.env, "", "--format", "concise", "q.sql")
		assert.Equal(t, 1, resConcise.exitCode, "stderr: %s", resConcise.stderr)
		assert.Contains(t, resConcise.stdout, "q.sql:1:")
		assert.Contains(t, resConcise.stdout, "CV04")
	})

	t.Run("format_full_caret_snippets", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		writeFile(t, filepath.Join(ws, "q.sql"), "SELECT COUNT(1) FROM users\n")

		res := runCLI(t, bin, ws, env.env, "", "--format", "full", "q.sql")
		assert.Equal(t, 1, res.exitCode, "stderr: %s", res.stderr)
		assert.Contains(t, res.stdout, "SELECT COUNT(1) FROM users")
		assert.Contains(t, res.stdout, "^")
	})

	t.Run("format_json_clean_is_empty_array", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		writeFile(t, filepath.Join(ws, "clean.sql"), "SELECT user_id FROM users\n")

		res := runCLI(t, bin, ws, env.env, "", "--format", "json", "clean.sql")
		assert.Equal(t, 0, res.exitCode, "stderr: %s", res.stderr)
		assert.Equal(t, "[]", strings.TrimSpace(res.stdout))
	})

	t.Run("format_sarif_210_schema_and_driver_rules", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		writeFile(t, filepath.Join(ws, "q.sql"), "SELECT COUNT(1) FROM users WHERE country = NULL\n")

		res := runCLI(t, bin, ws, env.env, "", "--format", "sarif", "q.sql")
		assert.Equal(t, 1, res.exitCode, "stderr: %s", res.stderr)
		rep := parseSARIFReport(t, res.stdout)
		assert.NotEmpty(t, rep.Runs[0].Tool.Driver.Rules)

		var hasCV4, hasCV5 bool
		for _, r := range rep.Runs[0].Results {
			require.NotEmpty(t, r.Locations)
			require.NotNil(t, r.Locations[0].PhysicalLocation)
			require.NotNil(t, r.Locations[0].PhysicalLocation.Region)
			assert.Positive(t, r.Locations[0].PhysicalLocation.Region.StartLine)
			if r.RuleID == "CV04" {
				hasCV4 = true
			}
			if r.RuleID == "CV05" {
				hasCV5 = true
			}
		}
		assert.True(t, hasCV4)
		assert.True(t, hasCV5)
	})

	t.Run("format_github_annotations", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		writeFile(t, filepath.Join(ws, "q.sql"), "SELECT COUNT(1) FROM users WHERE country = NULL\n")

		res := runCLI(t, bin, ws, env.env, "", "--format", "github", "q.sql")
		assert.Equal(t, 1, res.exitCode, "stderr: %s", res.stderr)
		anns := parseGitHubAnnotations(t, res.stdout)

		var hasCV4, hasCV5 bool
		for _, ann := range anns {
			assert.Equal(t, "q.sql", ann.File)
			assert.Equal(t, 1, ann.Line)
			if ann.Title == "CV04" && ann.Level == "warning" {
				hasCV4 = true
			}
			if ann.Title == "CV05" && ann.Level == "error" {
				hasCV5 = true
			}
		}
		assert.True(t, hasCV4)
		assert.True(t, hasCV5)
	})

	t.Run("format_gitlab_code_quality", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		writeFile(t, filepath.Join(ws, "q.sql"), "SELECT COUNT(1) FROM users\n")

		res := runCLI(t, bin, ws, env.env, "", "--format", "gitlab", "q.sql")
		assert.Equal(t, 1, res.exitCode, "stderr: %s", res.stderr)
		issues := parseGitLabReport(t, res.stdout)

		var found bool
		for _, iss := range issues {
			if iss.CheckName == "CV04" {
				found = true
				assert.NotEmpty(t, iss.Fingerprint)
				assert.NotEmpty(t, iss.Description)
				assert.NotEmpty(t, iss.Severity)
				assert.Equal(t, "q.sql", iss.Location.Path)
				assert.Equal(t, 1, iss.Location.Lines.Begin)
			}
		}
		assert.True(t, found)
	})

	t.Run("fail_on_severity_threshold_and_exit_2_errors", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		writeFile(t, filepath.Join(ws, "q_warn.sql"), "SELECT COUNT(1) AS cnt FROM users\n")
		writeFile(t, filepath.Join(ws, "q_info.sql"), "SELECT user_id, user_id + 1 FROM users\n")

		resWarn := runCLI(t, bin, ws, env.env, "", "--fail-on", "error", "q_warn.sql")
		assert.Equal(t, 0, resWarn.exitCode, "stderr: %s", resWarn.stderr)
		assert.Contains(t, resWarn.stdout, "CV04")

		resInfo := runCLI(t, bin, ws, env.env, "", "--fail-on", "info", "q_info.sql")
		assert.Equal(t, 1, resInfo.exitCode, "stderr: %s", resInfo.stderr)
		assert.Contains(t, resInfo.stdout, "AL03")

		resBogus := runCLI(t, bin, ws, env.env, "", "--format", "bogus", "q_warn.sql")
		assert.Equal(t, 2, resBogus.exitCode)
	})
}

// --- FA11: LSP 3.17 Extensions (6 Cases) ---

func TestTier1_FA11_LSP317Extensions(t *testing.T) {
	t.Parallel()

	t.Run("initialize_advertises_code_action_capabilities", func(t *testing.T) {
		t.Parallel()

		env := newIsolatedEnv(t)
		ws, _ := setupStandardWorkspace(t, "")
		client := startLSP(t, ws, env.env)
		defer func() { assert.Equal(t, 0, client.shutdownAndExit(t)) }()

		initRes := client.initializeWithLintCaps(t, ws, standardLSPInitOptions())
		caps, ok := initRes["capabilities"].(map[string]any)
		require.True(t, ok, "capabilities object required")

		caProvider, ok := caps["codeActionProvider"].(map[string]any)
		require.True(t, ok, "codeActionProvider must be object with codeActionKinds/resolveProvider")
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
	})

	t.Run("publish_diagnostics_tags_codedesc_and_data", func(t *testing.T) {
		t.Parallel()

		env := newIsolatedEnv(t)
		ws, _ := setupStandardWorkspace(t, "")
		client := startLSP(t, ws, env.env)
		defer func() { assert.Equal(t, 0, client.shutdownAndExit(t)) }()

		client.initializeWithLintCaps(t, ws, standardLSPInitOptions())

		sql := "WITH dead AS (SELECT 1 AS x) SELECT COUNT(1) FROM users WHERE country = NULL\n"
		uri := pathToURI(t, filepath.Join(ws, "q.sql"))
		cursor := client.diagCursor()
		client.didOpen(t, uri, "bqlang", sql, 1)

		_, diags, _ := client.waitDiagnostics317(t, uri, cursor, 10*time.Second)
		require.NotEmpty(t, diags)

		var sawST3Tag bool
		var ruleDiags int
		for _, d := range diags {
			// The analyzer also reports "Operands of = cannot be literal NULL"
			// as a "semantic" diagnostic. Compiler diagnostics have no rule
			// page and no fix or noqa edit, so they carry neither
			// codeDescription nor data (as TestTier4_06 also expects).
			if d.Code == "syntax" || d.Code == "semantic" {
				assert.Nil(t, d.CodeDescription)
				assert.Empty(t, d.Data)

				continue
			}

			ruleDiags++
			require.NotNil(t, d.CodeDescription)
			assert.NotEmpty(t, d.CodeDescription.Href)
			require.NotEmpty(t, d.Data)

			var data lspDiagnosticFixData
			require.NoError(t, json.Unmarshal(d.Data, &data))
			assert.Equal(t, d.Code, data.RuleCode)
			assert.Equal(t, 1, data.Version)
			assert.Equal(t, 1, data.DocVersion)

			if d.Code == "ST03" {
				assert.Contains(t, d.Tags, diagTagUnnecessary)
				sawST3Tag = true
			}
		}
		assert.GreaterOrEqual(t, ruleDiags, 3, "expected ST03, CV04, and CV05 rule diagnostics")
		assert.True(t, sawST3Tag, "expected ST03 diagnostic with Unnecessary tag")
	})

	t.Run("code_action_quickfix_preferred_unsafe_and_noqa", func(t *testing.T) {
		t.Parallel()

		env := newIsolatedEnv(t)
		ws, _ := setupStandardWorkspace(t, "")
		client := startLSP(t, ws, env.env)
		defer func() { assert.Equal(t, 0, client.shutdownAndExit(t)) }()

		client.initializeWithLintCaps(t, ws, standardLSPInitOptions())

		sql := "SELECT COUNT(1) FROM users WHERE country = NULL\n"
		uri := pathToURI(t, filepath.Join(ws, "q.sql"))
		cursor := client.diagCursor()
		client.didOpen(t, uri, "bqlang", sql, 1)

		_, diags, _ := client.waitDiagnostics317(t, uri, cursor, 10*time.Second)
		rng := lspRange{Start: lspPosition{Line: 0, Character: 0}, End: lspPosition{Line: 0, Character: len(sql) - 1}}
		actions, rpcErr := client.codeAction(t, uri, rng, diags, "quickfix")
		require.Nil(t, rpcErr)
		require.NotEmpty(t, actions)

		var sawPreferredSafe, sawUnsafe, sawNoqa bool
		for _, act := range actions {
			if strings.Contains(act.Title, "noqa") || strings.Contains(act.Title, "Disable") {
				sawNoqa = true
			}
			for _, d := range act.Diagnostics {
				if d.Code == "CV04" && act.IsPreferred {
					sawPreferredSafe = true
					resolved := act
					if resolved.Edit == nil {
						var resErr *rpcError
						resolved, resErr = client.resolveCodeAction(t, act)
						require.Nil(t, resErr)
					}
					require.NotNil(t, resolved.Edit)
					edited := applyTextEdits(sql, resolved.Edit.editsForURI(uri))
					assert.Contains(t, edited, "COUNT(*)")
				}
				if d.Code == "CV05" && !strings.Contains(act.Title, "Disable") && !strings.Contains(act.Title, "noqa") {
					assert.False(t, act.IsPreferred, "unsafe CV05 fix must not be marked isPreferred")
					sawUnsafe = true
				}
			}
		}
		assert.True(t, sawPreferredSafe)
		assert.True(t, sawUnsafe)
		assert.True(t, sawNoqa)
	})

	t.Run("code_action_resolve_fix_all_minimal_edit", func(t *testing.T) {
		t.Parallel()

		env := newIsolatedEnv(t)
		ws, _ := setupStandardWorkspace(t, "")
		client := startLSP(t, ws, env.env)
		defer func() { assert.Equal(t, 0, client.shutdownAndExit(t)) }()

		client.initializeWithLintCaps(t, ws, standardLSPInitOptions())

		sql := "SELECT COUNT(1), user_id AS user_id FROM users\n"
		uri := pathToURI(t, filepath.Join(ws, "q.sql"))
		cursor := client.diagCursor()
		client.didOpen(t, uri, "bqlang", sql, 1)
		_, diags, _ := client.waitDiagnostics317(t, uri, cursor, 10*time.Second)

		rng := lspRange{Start: lspPosition{Line: 0, Character: 0}, End: lspPosition{Line: 0, Character: len(sql) - 1}}
		actions, rpcErr := client.codeAction(t, uri, rng, diags, "source.fixAll.bqpls")
		require.Nil(t, rpcErr)
		require.NotEmpty(t, actions)

		resolved, resErr := client.resolveCodeAction(t, actions[0])
		require.Nil(t, resErr)
		require.NotNil(t, resolved.Edit)
		edits := resolved.Edit.editsForURI(uri)
		require.NotEmpty(t, edits)
		assert.Equal(t, "SELECT COUNT(*), user_id FROM users\n", applyTextEdits(sql, edits))
	})

	t.Run("stale_version_data_fallback_recompute", func(t *testing.T) {
		t.Parallel()

		env := newIsolatedEnv(t)
		ws, _ := setupStandardWorkspace(t, "")
		client := startLSP(t, ws, env.env)
		defer func() { assert.Equal(t, 0, client.shutdownAndExit(t)) }()

		client.initializeWithLintCaps(t, ws, standardLSPInitOptions())

		sqlV1 := "SELECT COUNT(1) FROM users\n"
		uri := pathToURI(t, filepath.Join(ws, "q.sql"))
		cursor := client.diagCursor()
		client.didOpen(t, uri, "bqlang", sqlV1, 1)
		_, diagsV1, _ := client.waitDiagnostics317(t, uri, cursor, 10*time.Second)
		require.NotEmpty(t, diagsV1)

		sqlV2 := "SELECT COUNT(0) FROM users\n"
		cursor2 := client.diagCursor()
		client.didChange(t, uri, 2, lspContentChange{Text: sqlV2})
		_, _, _ = client.waitDiagnostics317(t, uri, cursor2, 10*time.Second)

		rng := lspRange{Start: lspPosition{Line: 0, Character: 0}, End: lspPosition{Line: 0, Character: len(sqlV2) - 1}}
		actions, rpcErr := client.codeAction(t, uri, rng, diagsV1, "quickfix")
		require.Nil(t, rpcErr)
		require.NotEmpty(t, actions)

		var fixedV2 bool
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
			if resolved.Edit != nil {
				edited := applyTextEdits(sqlV2, resolved.Edit.editsForURI(uri))
				if edited == "SELECT COUNT(*) FROM users\n" {
					fixedV2 = true
				}
			}
		}
		assert.True(t, fixedV2, "stale v1 Diagnostic.Data must recompute cleanly against v2 buffer")
	})

	t.Run("workspace_execute_command_apply_fix_all_and_explain", func(t *testing.T) {
		t.Parallel()

		env := newIsolatedEnv(t)
		ws, _ := setupStandardWorkspace(t, "")
		client := startLSP(t, ws, env.env)
		defer func() { assert.Equal(t, 0, client.shutdownAndExit(t)) }()

		client.initializeWithLintCaps(t, ws, standardLSPInitOptions())

		explainRaw, explainErr := client.executeCommand(t, "bqpls.explainRule", "BQP001")
		require.Nil(t, explainErr)
		assert.NotEmpty(t, strings.TrimSpace(string(explainRaw)))
		assert.Contains(t, string(explainRaw), "BQP001")

		sql := "SELECT COUNT(1) FROM users\n"
		uri := pathToURI(t, filepath.Join(ws, "q.sql"))
		cursor := client.diagCursor()
		client.didOpen(t, uri, "bqlang", sql, 1)
		_, _, _ = client.waitDiagnostics317(t, uri, cursor, 10*time.Second)

		_, fixErr := client.executeCommand(t, "bqpls.applyFixAll", uri)
		require.Nil(t, fixErr)

		client.stateMu.Lock()
		reqs := slices.Clone(client.serverRequests)
		client.stateMu.Unlock()

		var appliedFix bool
		for _, req := range reqs {
			if req.Method == "workspace/applyEdit" {
				var params struct {
					Edit lspWorkspaceEdit `json:"edit"`
				}
				if uErr := json.Unmarshal(req.Params, &params); uErr == nil {
					edited := applyTextEdits(sql, params.Edit.editsForURI(uri))
					if strings.Contains(edited, "COUNT(*)") {
						appliedFix = true
					}
				}
			}
		}
		assert.True(t, appliedFix, "bqpls.applyFixAll must send workspace/applyEdit fixing COUNT(1) -> COUNT(*)")
	})
}

// --- FA12: Onboarding & Ecosystem (5 Cases) ---

func TestTier1_FA12_Onboarding(t *testing.T) {
	t.Parallel()

	t.Run("add_noqa_baselines_sql_file", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		qPath := filepath.Join(ws, "q.sql")
		// GoogleSQL scripts need ";" between statements: without it the second
		// SELECT is a syntax error, which --add-noqa rightly refuses to baseline.
		writeFile(t, qPath, "CREATE TABLE ds.dst AS SELECT * FROM users;\nSELECT COUNT(1) FROM users\n")

		resAdd := runCLI(t, bin, ws, env.env, "", "--add-noqa", "q.sql")
		assert.Equal(t, 0, resAdd.exitCode, "stderr: %s", resAdd.stderr)

		updated, err := os.ReadFile(qPath)
		require.NoError(t, err)
		assert.Contains(t, string(updated), "-- noqa:")
		assert.Contains(t, string(updated), "BQP004")
		assert.Contains(t, string(updated), "CV04")

		resCheck := runCLI(t, bin, ws, env.env, "", "--format", "json", "q.sql")
		assert.Equal(t, 0, resCheck.exitCode, "stderr: %s", resCheck.stderr)
		assert.Empty(t, parseJSONFindings(t, resCheck.stdout))
	})

	t.Run("add_noqa_jinja_uses_jinja_comment", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		j2Path := filepath.Join(ws, "model.sql.j2")
		writeFile(t, j2Path, "CREATE TABLE ds.dst AS SELECT * FROM {{ ref('users') }}\n")

		resAdd := runCLI(t, bin, ws, env.env, "", "--add-noqa", "model.sql.j2")
		assert.Equal(t, 0, resAdd.exitCode, "stderr: %s", resAdd.stderr)

		updated, err := os.ReadFile(j2Path)
		require.NoError(t, err)
		assert.Contains(t, string(updated), "{# noqa:")
		assert.Contains(t, string(updated), "BQP004")

		resCheck := runCLI(t, bin, ws, env.env, "", "--format", "json", "model.sql.j2")
		assert.Equal(t, 0, resCheck.exitCode, "stderr: %s", resCheck.stderr)
	})

	t.Run("add_noqa_appends_to_existing_noqa", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		qPath := filepath.Join(ws, "q.sql")
		writeFile(t, qPath, "CREATE TABLE ds.dst AS SELECT * FROM users WHERE country = NULL -- noqa: BQP004\n")

		resAdd := runCLI(t, bin, ws, env.env, "", "--add-noqa", "q.sql")
		assert.Equal(t, 0, resAdd.exitCode, "stderr: %s", resAdd.stderr)

		updated, err := os.ReadFile(qPath)
		require.NoError(t, err)
		text := string(updated)
		assert.Equal(t, 1, strings.Count(text, "noqa:"))
		assert.Contains(t, text, "BQP004")
		assert.Contains(t, text, "CV05")

		resCheck := runCLI(t, bin, ws, env.env, "", "--format", "json", "q.sql")
		assert.Equal(t, 0, resCheck.exitCode, "stderr: %s", resCheck.stderr)
	})

	t.Run("migrate_sqlfluff_translates_ini_to_bqfmt_toml", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		iniContent := "[sqlfluff]\ndialect = bigquery\nexclude_rules = AM09,L001\n\n[sqlfluff:rules:convention.not_equal]\npreferred_not_equal_style = ansi\n"
		writeFile(t, filepath.Join(ws, ".sqlfluff"), iniContent)

		resMig := runCLI(t, bin, ws, env.env, "", "migrate-sqlfluff", ".sqlfluff")
		assert.Equal(t, 0, resMig.exitCode, "stderr: %s", resMig.stderr)
		assert.Contains(t, resMig.stdout, "[lint]")
		assert.Contains(t, resMig.stdout, "AM09")
		assert.Contains(t, resMig.stdout, "[lint.rules.cv01]")
		assert.Contains(t, resMig.stdout, "ansi")

		cfgPath := filepath.Join(ws, ".bqlang", "config.toml")
		writeFile(t, cfgPath, resMig.stdout)
		writeFile(t, filepath.Join(ws, "q.sql"), "SELECT user_id FROM users LIMIT 5 OFFSET 1\n")

		resLint := runCLI(t, bin, ws, env.env, "", "--config", cfgPath, "--format", "json", "q.sql")
		assert.Equal(t, 0, resLint.exitCode, "migrated config should parse and ignore AM09; stderr=%s", resLint.stderr)
	})

	t.Run("migrate_sqlfluff_missing_file_exits_2", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()

		res := runCLI(t, bin, ws, env.env, "", "migrate-sqlfluff", "nonexistent.sqlfluff")
		assert.Equal(t, 2, res.exitCode)
		assert.NotEmpty(t, res.stderr)
	})
}

// --- FA13: Multi-Dialect Syntax (5 Cases) ---

func TestTier1_FA13_MultiDialectSyntax(t *testing.T) {
	t.Parallel()

	t.Run("jinja_dbt_template_if_else_and_vars", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		j2 := strings.Join([]string{
			"SELECT user_id",
			"FROM {{ ref('users') }}",
			"{% if is_incremental() %}",
			"WHERE signup_at >= DATE '2026-03-01'",
			"{% else %}",
			"WHERE user_id IN (SELECT COUNT(1) FROM {{ ref('orders') }})",
			"{% endif %}",
		}, "\n") + "\n"
		writeFile(t, filepath.Join(ws, "model.sql.j2"), j2)

		res := runCLI(t, bin, ws, env.env, "", "--format", "json", "model.sql.j2")
		assert.Equal(t, 1, res.exitCode, "stderr: %s", res.stderr)
		findings := parseJSONFindings(t, res.stdout)
		assert.True(t, tier1HasCodeAtLine(findings, "CV04", 6))
		assert.False(t, tier1HasCode(findings, "syntax"))
	})

	t.Run("pipe_syntax_extend_and_cte", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		writeFile(t, filepath.Join(ws, "pipe.sql"), "FROM users |> WHERE country = NULL |> SELECT *, UPPER(country) AS c_up\n")

		res := runCLI(t, bin, ws, env.env, "", "--format", "json", "pipe.sql")
		assert.Equal(t, 1, res.exitCode, "stderr: %s", res.stderr)
		findings := parseJSONFindings(t, res.stdout)
		assert.True(t, tier1HasCode(findings, "CV05"))
		assert.True(t, tier1HasCode(findings, "BQI009"))
		assert.False(t, tier1HasCode(findings, "syntax"))
	})

	t.Run("gql_graph_table_and_null_comparison", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		writeFile(t, filepath.Join(ws, "gql.sql"), "SELECT * FROM GRAPH_TABLE (g MATCH (a:Acc)-[e:Tr]->*(b:Acc) WHERE a.tier = NULL RETURN a)\n")

		res := runCLI(t, bin, ws, env.env, "", "--format", "json", "gql.sql")
		assert.Equal(t, 1, res.exitCode, "stderr: %s", res.stderr)
		findings := parseJSONFindings(t, res.stdout)
		assert.True(t, tier1HasCode(findings, "BQG001"))
		assert.True(t, tier1HasCode(findings, "BQG003"))
		assert.True(t, tier1HasCode(findings, "CV05"))
		assert.False(t, tier1HasCode(findings, "BQP004"))
	})

	t.Run("procedural_script_begin_exception_for_loop", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		writeFile(t, filepath.Join(ws, "script.sql"), "BEGIN DECLARE x INT64 DEFAULT 1; FOR r IN (SELECT 1 AS id) DO DELETE FROM t WHERE id = r.id; END FOR; EXCEPTION WHEN ERROR THEN ROLLBACK TRANSACTION; END;\n")

		res := runCLI(t, bin, ws, env.env, "", "--format", "json", "script.sql")
		assert.Equal(t, 1, res.exitCode, "stderr: %s", res.stderr)
		findings := parseJSONFindings(t, res.stdout)
		assert.True(t, tier1HasCode(findings, "BQP015"))
		assert.True(t, tier1HasCode(findings, "BQC004"))
		assert.True(t, tier1HasCode(findings, "BQG004"))
	})

	t.Run("multi_statement_script_with_temp_table_and_unicode", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		writeFile(t, filepath.Join(ws, "unicode.sql"), "CREATE TEMP TABLE tmp AS SELECT '😀' AS emoji, COUNT(1) AS c FROM users; SELECT * FROM tmp;\n")

		res := runCLI(t, bin, ws, env.env, "", "--format", "json", "unicode.sql")
		assert.Equal(t, 1, res.exitCode, "stderr: %s", res.stderr)
		findings := parseJSONFindings(t, res.stdout)
		assert.True(t, tier1HasCode(findings, "CV04"))
		assert.False(t, tier1HasCode(findings, "BQP004"))
	})
}

// --- FA14: Discovery & Hierarchy (6 Cases) ---

func TestTier1_FA14_DiscoveryAndHierarchy(t *testing.T) {
	t.Parallel()

	t.Run("gitignore_respected_by_default", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		writeFile(t, filepath.Join(ws, ".gitignore"), "ignored_dir/\n*.gen.sql\n")
		writeFile(t, filepath.Join(ws, "ignored_dir", "bad.sql"), "SELECT COUNT(1) FROM users\n")
		writeFile(t, filepath.Join(ws, "a.gen.sql"), "SELECT COUNT(1) FROM users\n")
		writeFile(t, filepath.Join(ws, "clean.sql"), "SELECT 1 AS ok\n")

		res := runCLI(t, bin, ws, env.env, "", "--format", "json", ".")
		assert.Equal(t, 0, res.exitCode, "stderr: %s", res.stderr)
		assert.Empty(t, parseJSONFindings(t, res.stdout))
	})

	t.Run("respect_gitignore_false_scans_ignored", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		writeFile(t, filepath.Join(ws, ".gitignore"), "ignored_dir/\n*.gen.sql\n")
		writeFile(t, filepath.Join(ws, "ignored_dir", "bad.sql"), "SELECT COUNT(1) FROM users\n")
		writeFile(t, filepath.Join(ws, "a.gen.sql"), "SELECT COUNT(1) FROM users\n")
		writeFile(t, filepath.Join(ws, "clean.sql"), "SELECT 1 AS ok\n")

		res := runCLI(t, bin, ws, env.env, "", "--respect-gitignore=false", "--format", "json", ".")
		assert.Equal(t, 1, res.exitCode, "stderr: %s", res.stderr)
		findings := parseJSONFindings(t, res.stdout)
		var sawBad, sawGen bool
		for _, f := range findings {
			if strings.Contains(f.File, "bad.sql") {
				sawBad = true
			}
			if strings.Contains(f.File, "a.gen.sql") {
				sawGen = true
			}
		}
		assert.True(t, sawBad)
		assert.True(t, sawGen)
	})

	t.Run("exclude_and_extend_exclude_cli_and_toml", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		writeFile(t, filepath.Join(ws, ".bqlang", "config.toml"), "[lint]\nexclude = [\"target/**\"]\n")
		writeFile(t, filepath.Join(ws, "target", "a.sql"), "SELECT COUNT(1) FROM users\n")
		writeFile(t, filepath.Join(ws, "gen", "b.sql"), "SELECT COUNT(1) FROM users\n")
		writeFile(t, filepath.Join(ws, "src", "c.sql"), "SELECT COUNT(1) FROM users\n")

		res := runCLI(t, bin, ws, env.env, "", "--exclude", "gen/**", "--format", "json", ".")
		assert.Equal(t, 1, res.exitCode, "stderr: %s", res.stderr)
		findings := parseJSONFindings(t, res.stdout)
		require.NotEmpty(t, findings)
		for _, f := range findings {
			assert.Contains(t, f.File, "src")
		}
	})

	t.Run("nested_bqfmt_toml_overrides_parent", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		writeFile(t, filepath.Join(ws, ".bqlang", "config.toml"), "[lint]\nignore = []\n")
		writeFile(t, filepath.Join(ws, "sub", ".bqlang", "config.toml"), "[lint]\nignore = [\"BQP004\"]\n")
		writeFile(t, filepath.Join(ws, "root.sql"), "CREATE TABLE ds.dst AS SELECT * FROM users\n")
		writeFile(t, filepath.Join(ws, "sub", "child.sql"), "CREATE TABLE ds.dst AS SELECT * FROM users\n")

		res := runCLI(t, bin, ws, env.env, "", "--format", "json", ".")
		assert.Equal(t, 1, res.exitCode, "stderr: %s", res.stderr)
		findings := parseJSONFindings(t, res.stdout)
		var sawRoot bool
		for _, f := range findings {
			assert.NotContains(t, f.File, "child.sql")
			if strings.Contains(f.File, "root.sql") && f.Code == "BQP004" {
				sawRoot = true
			}
		}
		assert.True(t, sawRoot)
	})

	t.Run("deterministic_output_ordering_across_files", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		for _, name := range []string{"f01.sql", "f02.sql", "f03.sql", "f04.sql", "f05.sql", "f06.sql"} {
			writeFile(t, filepath.Join(ws, name), "SELECT COUNT(1) AS cnt FROM users\n")
		}

		res1 := runCLI(t, bin, ws, env.env, "", "--format", "json", ".")
		res2 := runCLI(t, bin, ws, env.env, "", "--format", "json", ".")
		assert.Equal(t, 1, res1.exitCode, "stderr: %s", res1.stderr)
		assert.Equal(t, res1.stdout, res2.stdout)

		findings := parseJSONFindings(t, res1.stdout)
		require.Len(t, findings, 6)
		for i := 1; i < len(findings); i++ {
			assert.LessOrEqual(t, findings[i-1].File, findings[i].File)
		}
	})

	t.Run("hidden_dotdirs_skipped_non_bql_ignored", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		writeFile(t, filepath.Join(ws, ".git", "hook.sql"), "SELECT COUNT(1) FROM users\n")
		writeFile(t, filepath.Join(ws, "README.md"), "SELECT COUNT(1) FROM users\n")
		writeFile(t, filepath.Join(ws, "ok.sql"), "SELECT 1 AS ok\n")

		res := runCLI(t, bin, ws, env.env, "", "--format", "json", ".")
		assert.Equal(t, 0, res.exitCode, "stderr: %s", res.stderr)
		assert.Empty(t, parseJSONFindings(t, res.stdout))
	})
}

// --- FA15: Offline --resolve Catalog Integration (6 Cases) ---

func TestTier1_FA15_OfflineResolve(t *testing.T) {
	t.Parallel()

	t.Run("schema_dirs_json_drives_partition_cluster_external", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		tier1SetupResolveSchemas(t, ws)
		// Lines 1-2 filter on tenant_id, the leading cluster key of both
		// events and orders, so BQP003 cannot fire on them; line 4 prunes
		// orders by partition only and is the BQP003 trigger.
		sql := strings.Join([]string{
			"SELECT tenant_id FROM events WHERE tenant_id = 't1';",
			"SELECT order_id FROM orders WHERE tenant_id = 't1';",
			"SELECT * FROM ext_raw;",
			"SELECT order_id FROM orders WHERE order_dt = DATE '2026-03-01';",
		}, "\n") + "\n"
		writeFile(t, filepath.Join(ws, "q.sql"), sql)

		res := runCLI(t, bin, ws, env.env, "", "--resolve=true", "--schema-dir", "./schemas", "--project", "my-proj", "--dataset", "analytics", "--format", "json", "q.sql")
		assert.Equal(t, 1, res.exitCode, "stderr: %s", res.stderr)
		findings := parseJSONFindings(t, res.stdout)
		assert.True(t, tier1HasCode(findings, "BQP001"))
		assert.True(t, tier1HasCode(findings, "BQP002"))
		assert.True(t, tier1HasCode(findings, "BQP003"))
		assert.True(t, tier1HasCode(findings, "BQP005"))
	})

	t.Run("disk_cache_db_provides_schemas_without_schema_dirs", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		cacheDir := filepath.Join(ws, "cache")
		writeDiskCacheTable(t, cacheDir, standardEventsSchema(), time.Now())
		writeFile(t, filepath.Join(ws, "q.sql"), "SELECT COUNT(*) FROM events\n")

		res := runCLI(t, bin, ws, env.env, "", "--resolve=true", "--cache-dir", cacheDir, "--project", "my-proj", "--dataset", "analytics", "--format", "json", "q.sql")
		assert.Equal(t, 1, res.exitCode, "stderr: %s", res.stderr)
		findings := parseJSONFindings(t, res.stdout)
		assert.True(t, tier1HasCode(findings, "BQP001"))
		assert.True(t, tier1HasCode(findings, "BQP003"))
	})

	t.Run("partial_catalog_ast_fallback_survives_unknown_table", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		writeSchemaTableJSON(t, filepath.Join(ws, "schemas", "my-proj.analytics.users.json"), usersSchema())
		writeFile(t, filepath.Join(ws, "q.sql"), "CREATE TABLE ds.dst AS SELECT * FROM unknown_tbl WHERE x = NULL\n")

		res := runCLI(t, bin, ws, env.env, "", "--resolve=true", "--schema-dir", "./schemas", "--project", "my-proj", "--dataset", "analytics", "--format", "json", "q.sql")
		assert.Equal(t, 1, res.exitCode, "stderr: %s", res.stderr)
		findings := parseJSONFindings(t, res.stdout)
		assert.True(t, tier1HasCode(findings, "BQP004"))
		assert.True(t, tier1HasCode(findings, "CV05"))
	})

	t.Run("tier_hybrid_monotonicity_bqc001_bqc014", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		schemaDir := tier1SetupResolveSchemas(t, ws)
		writeSchemaTableJSON(t, filepath.Join(schemaDir, "my-proj.analytics.ledger.json"), schemaTableSpec{
			Kind: "bigquery#table",
			ID:   "my-proj:analytics.ledger",
			TableReference: schemaTableRef{
				ProjectID: "my-proj",
				DatasetID: "analytics",
				TableID:   "ledger",
			},
			Type: "TABLE",
			Schema: schemaTableSchema{
				Fields: []schemaFieldSpec{
					{Name: "net_amt", Type: "NUMERIC", Mode: "NULLABLE"},
				},
			},
		})
		writeFile(t, filepath.Join(ws, "q.sql"), "SELECT order_id FROM orders WHERE order_dt = DATE '2026-03-01' AND tenant_id = 't1' AND user_id NOT IN (SELECT user_id FROM users)\n")

		resAST := runCLI(t, bin, ws, env.env, "", "--resolve=false", "--format", "json", "q.sql")
		assert.Equal(t, 1, resAST.exitCode, "stderr: %s", resAST.stderr)
		assert.True(t, tier1HasCode(parseJSONFindings(t, resAST.stdout), "BQC001"))

		resRes := runCLI(t, bin, ws, env.env, "", "--resolve=true", "--schema-dir", "./schemas", "--project", "my-proj", "--dataset", "analytics", "--format", "json", "q.sql")
		assert.False(t, tier1HasCode(parseJSONFindings(t, resRes.stdout), "BQC001"), "REQUIRED users.user_id must suppress BQC001 under --resolve=true")

		// BQC014 hybrid monotonicity: AVG(net_amt) triggers in AST-only mode,
		// and is suppressed under --resolve=true because ledger.net_amt is NUMERIC.
		writeFile(t, filepath.Join(ws, "q_bqc014.sql"), "CREATE TABLE my_proj.analytics.out_tbl AS SELECT AVG(net_amt) AS avg_amt FROM ledger;\n")
		res14AST := runCLI(t, bin, ws, env.env, "", "--resolve=false", "--select", "BQC014", "--format", "json", "q_bqc014.sql")
		assert.Equal(t, 1, res14AST.exitCode, "stderr: %s", res14AST.stderr)
		assert.True(t, tier1HasCode(parseJSONFindings(t, res14AST.stdout), "BQC014"))

		res14Res := runCLI(t, bin, ws, env.env, "", "--resolve=true", "--select", "BQC014", "--schema-dir", "./schemas", "--project", "my-proj", "--dataset", "analytics", "--format", "json", "q_bqc014.sql")
		assert.Equal(t, 0, res14Res.exitCode, "stderr: %s", res14Res.stderr)
		assert.False(t, tier1HasCode(parseJSONFindings(t, res14Res.stdout), "BQC014"), "NUMERIC ledger.net_amt must suppress BQC014 under --resolve=true")
	})

	t.Run("resolved_only_explicit_select_without_resolve_warns_stderr", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		writeFile(t, filepath.Join(ws, "q.sql"), "SELECT 1 AS ok\n")

		res := runCLI(t, bin, ws, env.env, "", "--resolve=false", "--select", "BQP001", "--format", "json", "q.sql")
		assert.Equal(t, 0, res.exitCode, "stderr: %s", res.stderr)
		assert.Empty(t, parseJSONFindings(t, res.stdout))
		assert.Contains(t, strings.ToLower(res.stderr), "resolve")
	})

	t.Run("bigquery_api_false_never_makes_network_calls", func(t *testing.T) {
		t.Parallel()

		bin := requireBqlint(t)
		env := newIsolatedEnv(t)
		ws := t.TempDir()
		writeFile(t, filepath.Join(ws, "q.sql"), "CREATE TABLE ds.dst AS SELECT * FROM p.d.uncached_tbl\n")

		start := time.Now()
		res := runCLI(t, bin, ws, env.env, "", "--resolve=true", "--project", "p", "--dataset", "d", "--format", "json", "q.sql")
		assert.Less(t, time.Since(start), 5*time.Second)
		assert.Equal(t, 1, res.exitCode, "stderr: %s", res.stderr)
		assert.True(t, tier1HasCode(parseJSONFindings(t, res.stdout), "BQP004"))
	})
}

// --- Complete 109-Rule Positive + Negative Matrix ---

type tier1RuleCase struct {
	code     string
	resolve  bool
	sel      string
	config   string
	filename string
	posSQL   string
	negSQL   string
	posLine  int
	severity string
}

func TestTier1_AllRules_PositiveNegative(t *testing.T) {
	t.Parallel()

	cases := []tier1RuleCase{
		// Family 1: AL (8)
		{code: "AL01", sel: "AL01", posSQL: "SELECT u.user_id FROM users u\n", negSQL: "SELECT u.user_id FROM users AS u\n", posLine: 1},
		{code: "AL02", sel: "AL02", posSQL: "SELECT user_id uid FROM users\n", negSQL: "SELECT user_id AS uid FROM users\n", posLine: 1},
		{code: "AL03", posSQL: "SELECT user_id, user_id + 1 FROM users\n", negSQL: "SELECT user_id, user_id + 1 AS next_id FROM users\n", posLine: 1, severity: "info"},
		{code: "AL04", posSQL: "SELECT a.user_id FROM users AS a INNER JOIN orders AS a ON a.user_id = a.user_id\n", negSQL: "SELECT a.user_id FROM users AS a INNER JOIN orders AS b ON a.user_id = b.user_id\n", posLine: 1, severity: "error"},
		{code: "AL05", posSQL: "SELECT 1 AS c FROM users AS u\n", negSQL: "SELECT TO_JSON(u) AS doc FROM users AS u\n", posLine: 1, severity: "warning"},
		{code: "AL06", sel: "AL06", config: "[lint.rules.al06]\nmin_alias_length = 2\nmax_alias_length = 10\n", posSQL: "SELECT a.user_id FROM users AS a\n", negSQL: "SELECT usr.user_id FROM users AS usr\n", posLine: 1},
		{code: "AL08", posSQL: "SELECT 1 AS dup, 2 AS DUP\n", negSQL: "SELECT 1 AS col_a, 2 AS col_b\n", posLine: 1, severity: "warning"},
		{code: "AL09", posSQL: "SELECT user_id AS user_id FROM users\n", negSQL: "SELECT user_id AS USER_ID FROM users\n", posLine: 1, severity: "warning"},

		// Family 2: AM (8)
		{code: "AM01", posSQL: "SELECT DISTINCT user_id FROM users GROUP BY user_id\n", negSQL: "SELECT user_id FROM users GROUP BY user_id\n", posLine: 1, severity: "warning"},
		{code: "AM03", sel: "AM03", posSQL: "SELECT user_id, country FROM users ORDER BY user_id, country DESC\n", negSQL: "SELECT user_id, country FROM users ORDER BY user_id ASC, country DESC\n", posLine: 1},
		{code: "AM04", sel: "AM04", posSQL: "SELECT * FROM raw_unknown_tbl\n", negSQL: "SELECT user_id, country FROM users\n", posLine: 1},
		{code: "AM05", sel: "AM05", posSQL: "SELECT a.user_id FROM users AS a JOIN orders AS b ON a.user_id = b.user_id\n", negSQL: "SELECT a.user_id FROM users AS a INNER JOIN orders AS b ON a.user_id = b.user_id\n", posLine: 1},
		{code: "AM06", posSQL: "SELECT user_id, country, COUNT(*) AS cnt FROM users GROUP BY 1, country\n", negSQL: "SELECT user_id, country, COUNT(*) AS cnt FROM users GROUP BY ALL\n", posLine: 1, severity: "warning"},
		{code: "AM07", posSQL: "SELECT 1 AS a, 2 AS b UNION ALL SELECT 3 AS a\n", negSQL: "SELECT 1 AS a, 2 AS b UNION ALL BY NAME SELECT 3 AS a\n", posLine: 1, severity: "error"},
		{code: "AM08", posSQL: "SELECT a.user_id, b.order_id FROM users AS a, orders AS b\n", negSQL: "SELECT a.user_id, el FROM users AS a, UNNEST([1, 2]) AS el\n", posLine: 1, severity: "warning"},
		{code: "AM09", posSQL: "SELECT user_id FROM users LIMIT 10 OFFSET 5\n", negSQL: "SELECT user_id FROM users ORDER BY user_id LIMIT 10 OFFSET 5\n", posLine: 1, severity: "warning"},

		// Family 3: BQ (1)
		{code: "BQ01", sel: "BQ01", posSQL: "SELECT WITH(x AS 1 + 2, x * 3) AS val\n", negSQL: "SELECT (1 + 2) * 3 AS val\n", posLine: 1},

		// Family 4: CV (9)
		{code: "CV01", sel: "CV01", posSQL: "SELECT user_id FROM users WHERE country <> 'US'\n", negSQL: "SELECT user_id FROM users WHERE country != 'US'\n", posLine: 1},
		{code: "CV02", sel: "CV02", posSQL: "SELECT IFNULL(country, 'US') AS c FROM users\n", negSQL: "SELECT (country).IFNULL('US') AS c FROM users\n", posLine: 1},
		{code: "CV04", posSQL: "SELECT COUNT(1) AS cnt FROM users\n", negSQL: "SELECT COUNT(*) AS cnt FROM users\n", posLine: 1, severity: "warning"},
		{code: "CV05", posSQL: "SELECT user_id FROM users WHERE country = NULL\n", negSQL: "SELECT user_id FROM users WHERE country IS NULL\n", posLine: 1, severity: "error"},
		{code: "CV07", posSQL: "(SELECT user_id FROM users)\n", negSQL: "(SELECT 1 AS a) UNION ALL (SELECT 2 AS a)\n", posLine: 1, severity: "warning"},
		{code: "CV08", sel: "CV08", posSQL: "SELECT a.user_id FROM users AS a RIGHT JOIN orders AS b ON a.user_id = b.user_id\n", negSQL: "SELECT a.user_id FROM users AS a LEFT JOIN orders AS b ON a.user_id = b.user_id\n", posLine: 1},
		{code: "CV09", sel: "CV09", config: "[lint.rules.cv09]\nblocked_words = [\"forbidden_col\"]\n", posSQL: "SELECT forbidden_col FROM users\n", negSQL: "SELECT allowed_col FROM users\n", posLine: 1},
		{code: "CV12", posSQL: "SELECT a.user_id FROM users AS a CROSS JOIN orders AS b WHERE a.user_id = b.user_id\n", negSQL: "SELECT a.user_id FROM users AS a INNER JOIN orders AS b ON a.user_id = b.user_id\n", posLine: 1, severity: "warning"},
		{code: "CV13", sel: "CV13", posSQL: "WITH base AS (SELECT user_id FROM users), final AS (SELECT user_id FROM base) SELECT user_id FROM final\n", negSQL: "WITH base AS (SELECT user_id FROM users), final AS (SELECT user_id FROM base) SELECT * FROM final\n", posLine: 1},

		// Family 5: JJ (1)
		{code: "JJ01", filename: "q.sql.j2", posSQL: "SELECT user_id FROM {{ref('users')}}\n", negSQL: "SELECT user_id FROM {{ ref('users') }}\n", posLine: 1, severity: "warning"},

		// Family 6: RF (7)
		{code: "RF01", resolve: true, posSQL: "SELECT missing_tbl.tenant_id FROM events AS e WHERE e.event_date = DATE '2026-03-01'\n", negSQL: "SELECT user_ctx.user_id FROM events WHERE event_date = DATE '2026-03-01'\n", posLine: 1},
		{code: "RF02", resolve: true, posSQL: "SELECT a.user_id, country FROM users AS a INNER JOIN orders AS b ON a.user_id = b.user_id\n", negSQL: "SELECT a.user_id, a.country FROM users AS a INNER JOIN orders AS b ON a.user_id = b.user_id\n", posLine: 1, severity: "warning"},
		{code: "RF03", resolve: true, sel: "RF03", posSQL: "SELECT u.user_id, country FROM users AS u\n", negSQL: "SELECT u.user_id, u.country FROM users AS u\n", posLine: 1},
		{code: "RF04", sel: "RF04", posSQL: "SELECT 1 AS date\n", negSQL: "SELECT 1 AS `date`\n", posLine: 1},
		{code: "RF05", posSQL: "SELECT 1 AS `bad col`\n", negSQL: "SELECT tenant_id FROM `my-proj.analytics.events_*` WHERE _TABLE_SUFFIX = '2026'\n", posLine: 1, severity: "warning"},
		{code: "RF06", sel: "RF06", posSQL: "SELECT `user_id` FROM `my-proj.analytics.users`\n", negSQL: "SELECT user_id FROM `my-proj.analytics.users`\n", posLine: 1},
		{code: "RF07", resolve: true, posSQL: "SELECT CONCAT(country, '_x') AS country, COUNT(*) OVER (PARTITION BY country) AS cnt FROM users\n", negSQL: "SELECT CONCAT(country, '_x') AS country_lbl, COUNT(*) OVER (PARTITION BY country) AS cnt FROM users\n", posLine: 1, severity: "error"},

		// Family 7: ST (12)
		{code: "ST01", posSQL: "SELECT CASE WHEN user_id > 0 THEN 1 ELSE NULL END AS f FROM users\n", negSQL: "SELECT CASE WHEN user_id > 0 THEN 1 END AS f FROM users\n", posLine: 1, severity: "warning"},
		{code: "ST02", posSQL: "SELECT CASE WHEN user_id > 0 THEN TRUE ELSE FALSE END AS f FROM users\n", negSQL: "SELECT COALESCE(user_id > 0, FALSE) AS f FROM users\n", posLine: 1, severity: "warning"},
		{code: "ST03", posSQL: "WITH unused_cte AS (SELECT 1 AS x) SELECT user_id FROM users\n", negSQL: "WITH used_cte AS (SELECT user_id FROM users) SELECT user_id FROM used_cte\n", posLine: 1, severity: "warning"},
		{code: "ST04", posSQL: "SELECT CASE WHEN user_id = 1 THEN 'a' ELSE CASE WHEN user_id = 2 THEN 'b' ELSE 'c' END END AS lbl FROM users\n", negSQL: "SELECT CASE WHEN user_id = 1 THEN 'a' WHEN user_id = 2 THEN 'b' ELSE 'c' END AS lbl FROM users\n", posLine: 1, severity: "warning"},
		{code: "ST05", sel: "ST05", posSQL: "SELECT s.user_id FROM (SELECT user_id FROM users) AS s\n", negSQL: "WITH s AS (SELECT user_id FROM users) SELECT s.user_id FROM s\n", posLine: 1},
		{code: "ST06", sel: "ST06", posSQL: "SELECT a + 1 AS calc, a FROM (SELECT 1 AS a)\n", negSQL: "SELECT a, a + 1 AS calc FROM (SELECT 1 AS a)\n", posLine: 1},
		{code: "ST07", sel: "ST07", posSQL: "SELECT a.user_id FROM users AS a INNER JOIN orders AS b USING (user_id)\n", negSQL: "SELECT a.user_id FROM users AS a INNER JOIN orders AS b ON a.user_id = b.user_id\n", posLine: 1},
		{code: "ST08", posSQL: "SELECT DISTINCT(user_id), country FROM users\n", negSQL: "SELECT DISTINCT (country).TRIM(), user_id FROM users\n", posLine: 1, severity: "warning"},
		{code: "ST09", sel: "ST09", posSQL: "SELECT a.user_id FROM users AS a INNER JOIN orders AS b ON b.user_id = a.user_id\n", negSQL: "SELECT a.user_id FROM users AS a INNER JOIN orders AS b ON a.user_id = b.user_id\n", posLine: 1},
		{code: "ST10", posSQL: "SELECT user_id FROM users WHERE 1 = 1\n", negSQL: "DELETE FROM users WHERE TRUE\n", posLine: 1, severity: "warning"},
		{code: "ST11", resolve: true, posSQL: "SELECT u.user_id FROM users AS u LEFT JOIN orders AS o ON u.user_id = o.user_id\n", negSQL: "SELECT u.user_id, o.order_id FROM users AS u LEFT JOIN orders AS o ON u.user_id = o.user_id\n", posLine: 1},
		{code: "ST12", posSQL: "SELECT 1;;\n", negSQL: "SELECT 1;\n", posLine: 1, severity: "warning"},

		// Family 8: BQP (21)
		{code: "BQP001", resolve: true, posSQL: "SELECT tenant_id FROM events WHERE tenant_id = 't1'\n", negSQL: "SELECT tenant_id FROM events WHERE event_date = DATE '2026-03-01' AND tenant_id = 't1'\n", posLine: 1},
		{code: "BQP002", resolve: true, posSQL: "SELECT order_id FROM orders WHERE tenant_id = 't1'\n", negSQL: "SELECT order_id FROM orders WHERE order_dt = DATE '2026-03-01' AND tenant_id = 't1'\n", posLine: 1},
		{code: "BQP003", resolve: true, posSQL: "SELECT order_id FROM orders WHERE order_dt = DATE '2026-03-01'\n", negSQL: "SELECT order_id FROM orders WHERE order_dt = DATE '2026-03-01' AND tenant_id = 't1'\n", posLine: 1},
		{code: "BQP004", posSQL: "WITH c AS (SELECT * FROM my_proj.analytics.users) SELECT user_id FROM c\n", negSQL: "SELECT * FROM my_proj.analytics.users\n", posLine: 1, severity: "warning"},
		{code: "BQP005", resolve: true, posSQL: "SELECT * FROM ext_raw\n", negSQL: "SELECT event_id FROM ext_raw\n", posLine: 1, severity: "error"},
		{code: "BQP006", posSQL: "SELECT id FROM tbl WHERE FORMAT_DATE('%Y%m', event_dt) = '202603'\n", negSQL: "SELECT id FROM tbl WHERE DATE(event_ts) >= DATE '2026-03-01'\n", posLine: 1, severity: "warning"},
		{code: "BQP007", posSQL: "SELECT job_id FROM `region-us`.INFORMATION_SCHEMA.JOBS_BY_PROJECT\n", negSQL: "SELECT graph_name FROM `region-us`.INFORMATION_SCHEMA.PROPERTY_GRAPHS\n", posLine: 1, severity: "warning"},
		{code: "BQP008", posSQL: "WITH h AS (SELECT user_id, COUNT(*) AS c FROM orders GROUP BY user_id) SELECT a.user_id FROM h AS a INNER JOIN h AS b ON a.user_id = b.user_id\n", negSQL: "WITH l AS (SELECT user_id FROM orders) SELECT a.user_id FROM l AS a INNER JOIN l AS b ON a.user_id = b.user_id\n", posLine: 1, severity: "info"},
		{code: "BQP009", posSQL: "SELECT a.order_id FROM orders AS a INNER JOIN (SELECT order_id, MAX(updated_ts) AS mx FROM orders GROUP BY order_id) AS b ON a.order_id = b.order_id AND a.updated_ts = b.mx\n", negSQL: "SELECT order_id FROM orders QUALIFY ROW_NUMBER() OVER (PARTITION BY order_id ORDER BY updated_ts DESC) = 1\n", posLine: 1, severity: "warning"},
		{code: "BQP010", posSQL: "SELECT a.user_id, b.order_id FROM users AS a CROSS JOIN orders AS b\n", negSQL: "WITH tot AS (SELECT COUNT(*) AS n FROM orders) SELECT a.user_id, tot.n FROM users AS a CROSS JOIN tot\n", posLine: 1, severity: "warning"},
		{code: "BQP011", resolve: true, sel: "BQP011", posSQL: "SELECT tenant_id, CAST(SUM(amount) AS FLOAT64) AS s FROM orders WHERE order_dt = DATE '2026-03-01' GROUP BY tenant_id\n", negSQL: "SELECT tenant_id, SUM(CAST(amount AS FLOAT64)) AS s FROM orders WHERE order_dt = DATE '2026-03-01' GROUP BY tenant_id\n", posLine: 1},
		{code: "BQP012", sel: "BQP012", posSQL: "SELECT CAST(1 AS BIGNUMERIC) AS v\n", negSQL: "SELECT CAST(1 AS NUMERIC) AS v\n", posLine: 1, severity: "info"},
		{code: "BQP013", sel: "BQP013", posSQL: "SELECT COUNT(DISTINCT user_id) AS u FROM users\n", negSQL: "SELECT APPROX_COUNT_DISTINCT(user_id) AS u FROM users\n", posLine: 1, severity: "hint"},
		{code: "BQP014", posSQL: "WITH s AS (SELECT user_id FROM users ORDER BY user_id) SELECT user_id FROM s\n", negSQL: "WITH s AS (SELECT user_id FROM users ORDER BY user_id LIMIT 10) SELECT user_id FROM s\n", posLine: 1, severity: "warning"},
		{code: "BQP015", posSQL: "FOR r IN (SELECT user_id FROM users) DO UPDATE orders SET status = 'X' WHERE user_id = r.user_id; END FOR;\n", negSQL: "UPDATE orders SET status = 'X' WHERE user_id IN (SELECT user_id FROM users);\n", posLine: 1, severity: "error"},
		{code: "BQP016", sel: "BQP016", posSQL: "CREATE TABLE p.ds.f (dt DATE, id INT64) PARTITION BY dt;\n", negSQL: "CREATE TABLE p.ds.f (dt DATE, id INT64) PARTITION BY dt OPTIONS(require_partition_filter = TRUE);\n", posLine: 1, severity: "warning"},
		{code: "BQP017", sel: "BQP017", posSQL: "CREATE TABLE p.ds.f (is_active_ind BOOL, id INT64) CLUSTER BY is_active_ind;\n", negSQL: "CREATE TABLE p.ds.f (id INT64, is_active_ind BOOL) CLUSTER BY id;\n", posLine: 1, severity: "warning"},
		{code: "BQP018", posSQL: "SELECT u.user_id FROM users AS u CROSS JOIN UNNEST([1, 2]) AS el\n", negSQL: "SELECT u.user_id, el FROM users AS u CROSS JOIN UNNEST([1, 2]) AS el\n", posLine: 1, severity: "warning"},
		{code: "BQP019", posSQL: "SELECT a.user_id FROM users AS a INNER JOIN orders AS b ON LOWER(a.country) = LOWER(b.status)\n", negSQL: "SELECT a.user_id FROM users AS a INNER JOIN orders AS b ON a.country = b.status\n", posLine: 1, severity: "info"},
		{code: "BQP020", posSQL: "DELETE FROM users WHERE TRUE;\n", negSQL: "TRUNCATE TABLE users;\n", posLine: 1, severity: "info"},
		{code: "BQP021", posSQL: "SELECT user_id FROM `my-proj.analytics.events_*`\n", negSQL: "SELECT user_id FROM `my-proj.analytics.events_*` WHERE _TABLE_SUFFIX = '20260301'\n", posLine: 1, severity: "warning"},

		// Family 9: BQC (14)
		{code: "BQC001", posSQL: "SELECT user_id FROM users WHERE user_id NOT IN (SELECT user_id FROM orders)\n", negSQL: "SELECT user_id FROM users WHERE user_id NOT IN (SELECT user_id FROM orders WHERE user_id IS NOT NULL)\n", posLine: 1, severity: "warning"},
		{code: "BQC002", posSQL: "SELECT u.user_id, el FROM users AS u, UNNEST([1, 2]) AS el\n", negSQL: "SELECT u.user_id, el FROM users AS u LEFT JOIN UNNEST([1, 2]) AS el\n", posLine: 1, severity: "warning"},
		{code: "BQC003", posSQL: "MERGE INTO orders AS t USING stg AS s ON t.order_dt >= DATE '2026-03-01' AND t.order_id = s.order_id WHEN NOT MATCHED BY SOURCE THEN DELETE\n", negSQL: "MERGE INTO orders AS t USING stg AS s ON t.order_id = s.order_id WHEN NOT MATCHED BY SOURCE AND t.order_dt >= DATE '2026-03-01' THEN DELETE\n", posLine: 1, severity: "error"},
		{code: "BQC004", posSQL: "BEGIN BEGIN TRANSACTION; UPDATE users SET country = 'US' WHERE user_id = 1; COMMIT TRANSACTION; EXCEPTION WHEN ERROR THEN ROLLBACK TRANSACTION; END;\n", negSQL: "DECLARE in_tx BOOL DEFAULT FALSE; BEGIN BEGIN TRANSACTION; SET in_tx = TRUE; UPDATE users SET country = 'US' WHERE user_id = 1; COMMIT TRANSACTION; SET in_tx = FALSE; EXCEPTION WHEN ERROR THEN IF in_tx THEN ROLLBACK TRANSACTION; END IF; RAISE USING MESSAGE = @@error.message; END;\n", posLine: 1, severity: "warning"},
		{code: "BQC005", posSQL: "BEGIN BEGIN TRANSACTION; CREATE TABLE p.ds.perm (x INT64); COMMIT TRANSACTION; END;\n", negSQL: "BEGIN BEGIN TRANSACTION; CREATE TEMP TABLE tmp (x INT64); COMMIT TRANSACTION; END;\n", posLine: 1, severity: "error"},
		{code: "BQC006", resolve: true, sel: "BQC006", posSQL: "SELECT a / b AS r FROM metrics\n", negSQL: "SELECT SAFE_DIVIDE(a, b) AS r FROM metrics\n", posLine: 1},
		{code: "BQC007", posSQL: "SELECT user_id, LAST_VALUE(country) OVER (PARTITION BY user_id ORDER BY signup_at) AS c FROM users\n", negSQL: "SELECT user_id, LAST_VALUE(country) OVER (PARTITION BY user_id ORDER BY signup_at ROWS BETWEEN UNBOUNDED PRECEDING AND UNBOUNDED FOLLOWING) AS c FROM users\n", posLine: 1, severity: "info"},
		{code: "BQC008", resolve: true, posSQL: "SELECT a FROM metrics WHERE score = 1.5\n", negSQL: "SELECT a FROM metrics WHERE ABS(score - 1.5) < 1e-6\n", posLine: 1, severity: "warning"},
		{code: "BQC009", posSQL: "WITH RECURSIVE r AS (SELECT 1 AS n UNION DISTINCT SELECT n + 1 FROM r WHERE n < 5) SELECT n FROM r\n", negSQL: "WITH RECURSIVE r AS (SELECT 1 AS n UNION ALL SELECT n + 1 FROM r WHERE n < 5) SELECT n FROM r\n", posLine: 1, severity: "error"},
		{code: "BQC010", posSQL: "SELECT user_id FROM users WHERE country NOT IN ('US', NULL)\n", negSQL: "SELECT user_id FROM users WHERE country NOT IN ('US', 'CA')\n", posLine: 1, severity: "error"},
		{code: "BQC011", sel: "BQC011", posSQL: "SELECT CURRENT_DATE() AS d\n", negSQL: "SELECT CURRENT_DATE('UTC') AS d\n", posLine: 1, severity: "info"},
		{code: "BQC012", resolve: true, sel: "BQC012", posSQL: "SELECT CONCAT('c:', country) AS lbl FROM users\n", negSQL: "SELECT CONCAT('c:', IFNULL(country, '')) AS lbl FROM users\n", posLine: 1},
		{code: "BQC013", posSQL: "INSERT INTO users SELECT 1, 'US', CURRENT_TIMESTAMP()\n", negSQL: "INSERT INTO users (user_id, country, signup_at) SELECT 1, 'US', CURRENT_TIMESTAMP()\n", posLine: 1, severity: "warning"},
		{code: "BQC014", resolve: true, sel: "BQC014", posSQL: "CREATE TABLE my_proj.analytics.out_tbl AS SELECT SAFE_DIVIDE(amount, qty) AS r FROM metrics\n", negSQL: "CREATE TABLE my_proj.analytics.out_tbl AS SELECT SAFE_DIVIDE(amount, qty).ROUND(4) AS r FROM metrics\n", posLine: 1},
		{code: "BQC015", resolve: true, sel: "BQC015", posSQL: "SELECT a FROM metrics WHERE score = amount\n", negSQL: "SELECT a FROM metrics WHERE ABS(score - amount) < 1e-8\n", posLine: 1, severity: "warning"},

		// Family 10: BQM (5)
		{code: "BQM001", posSQL: "CREATE OR REPLACE MODEL m TRANSFORM (ML.STANDARD_SCALER(x) AS sx, y) OPTIONS (model_type = 'LINEAR_REG', input_label_cols = ['y']) AS (SELECT x, y FROM t)\n", negSQL: "CREATE OR REPLACE MODEL m TRANSFORM (ML.STANDARD_SCALER(x) OVER () AS sx, y) OPTIONS (model_type = 'LINEAR_REG', input_label_cols = ['y']) AS (SELECT x, y FROM t)\n", posLine: 1, severity: "error"},
		{code: "BQM002", posSQL: "SELECT id, AI.GENERATE(txt, connection_id => 'us.conn').result AS res FROM feedback\n", negSQL: "SELECT id, AI.GENERATE(txt, connection_id => 'us.conn').result AS res FROM feedback WHERE dt >= DATE '2026-03-01'\n", posLine: 1, severity: "error"},
		{code: "BQM003", posSQL: "WITH emb AS (SELECT id, AI.EMBED(txt, connection_id => 'us.conn', endpoint => 'gemini-embedding-001').result AS v FROM items WHERE id > 0) SELECT a.id FROM emb AS a INNER JOIN emb AS b ON a.id < b.id\n", negSQL: "CREATE TEMP TABLE emb AS SELECT id, AI.EMBED(txt, connection_id => 'us.conn', endpoint => 'gemini-embedding-001').result AS v FROM items WHERE id > 0; SELECT a.id FROM emb AS a INNER JOIN emb AS b ON a.id < b.id;\n", posLine: 1, severity: "error"},
		{code: "BQM004", sel: "BQM004", posSQL: "CREATE MODEL m OPTIONS (model_type = 'LINEAR_REG', input_label_cols = ['y']) AS (SELECT (x - 35.0) / 12.0 AS sx, y FROM t)\n", negSQL: "CREATE MODEL m TRANSFORM (ML.STANDARD_SCALER(x) OVER () AS sx, y) OPTIONS (model_type = 'LINEAR_REG', input_label_cols = ['y']) AS (SELECT x, y FROM t)\n", posLine: 1, severity: "info"},
		{code: "BQM005", posSQL: "CREATE MATERIALIZED VIEW mv AS SELECT user_id, CURRENT_DATE() AS d FROM users\n", negSQL: "CREATE MATERIALIZED VIEW mv AS SELECT country, COUNT(*) AS cnt FROM users GROUP BY country\n", posLine: 1, severity: "error"},

		// Family 11: BQG (4)
		{code: "BQG001", posSQL: "SELECT * FROM GRAPH_TABLE (g MATCH (a:Account)-[e:Transfers]->*(b:Account) RETURN a.id AS src_id)\n", negSQL: "SELECT * FROM GRAPH_TABLE (g MATCH p = (a:Account)-[e:Transfers]->{1, 4}(b:Account) WHERE IS_ACYCLIC(p) RETURN a.id AS src_id)\n", posLine: 1, severity: "error"},
		{code: "BQG002", posSQL: "SELECT * FROM GRAPH_TABLE (g MATCH p = (a:Account)-[e:Transfers]->{1, 4}(b:Account) RETURN a.id AS src_id)\n", negSQL: "SELECT * FROM GRAPH_TABLE (g MATCH p = (a:Account)-[e:Transfers]->{1, 4}(b:Account) WHERE IS_ACYCLIC(p) RETURN a.id AS src_id)\n", posLine: 1, severity: "warning"},
		{code: "BQG003", posSQL: "SELECT * FROM GRAPH_TABLE (g MATCH (n:Account) RETURN n)\n", negSQL: "SELECT * FROM GRAPH_TABLE (g MATCH (n:Account) RETURN n.id AS account_id)\n", posLine: 1, severity: "error"},
		{code: "BQG004", posSQL: "BEGIN DECLARE unused_v INT64 DEFAULT 1; SELECT 1; END;\n", negSQL: "BEGIN DECLARE used_v INT64 DEFAULT 1; SELECT used_v; END;\n", posLine: 1, severity: "warning"},

		// Family 12: BQI (11)
		{code: "BQI001", posSQL: "SELECT user_id FROM (SELECT user_id, ROW_NUMBER() OVER (ORDER BY user_id) AS rn FROM users) WHERE rn = 1\n", negSQL: "SELECT user_id FROM users QUALIFY ROW_NUMBER() OVER (ORDER BY user_id) = 1\n", posLine: 1, severity: "info"},
		{code: "BQI002", posSQL: "SELECT COUNT(CASE WHEN country = 'US' THEN 1 END) AS c FROM users\n", negSQL: "SELECT COUNTIF(country = 'US') AS c FROM users\n", posLine: 1, severity: "info"},
		{code: "BQI003", posSQL: "SELECT user_id FROM orders GROUP BY user_id HAVING MAX(CASE WHEN status = 'PAID' THEN 1 ELSE 0 END) = 1\n", negSQL: "SELECT user_id FROM orders GROUP BY user_id HAVING LOGICAL_OR(status = 'PAID')\n", posLine: 1, severity: "info"},
		{code: "BQI004", sel: "BQI004", posSQL: "SELECT country, user_id, COUNT(*) AS cnt FROM users GROUP BY 1, 2\n", negSQL: "SELECT country, user_id, COUNT(*) AS cnt FROM users GROUP BY ALL\n", posLine: 1},
		{code: "BQI005", sel: "BQI005", posSQL: "SELECT ROUND(GREATEST(IFNULL(SAFE_DIVIDE(a, b), 0.0), 0.0), 4) AS v FROM metrics\n", negSQL: "SELECT SAFE_DIVIDE(a, b).IFNULL(0.0).GREATEST(0.0).ROUND(4) AS v FROM metrics\n", posLine: 1},
		{code: "BQI006", sel: "BQI006", posSQL: "SELECT ROUND(SAFE_DIVIDE((SUM(order_amt) - SUM(refund_amt)) - SUM(fee_amt), SUM(order_amt) - SUM(refund_amt)), 4) AS a, ROUND(((SUM(order_amt) - SUM(refund_amt)) - SUM(fee_amt)) * 0.1, 2) AS b FROM settlement\n", negSQL: "SELECT WITH(net AS SUM(order_amt) - SUM(refund_amt), fee AS SUM(fee_amt), SAFE_DIVIDE(net - fee, net).ROUND(4)) AS a FROM settlement\n", posLine: 1},
		{code: "BQI007", sel: "BQI007", posSQL: "SELECT SUM(a) OVER (PARTITION BY b ORDER BY a) AS s1, AVG(a) OVER (PARTITION BY b ORDER BY a) AS s2 FROM metrics\n", negSQL: "SELECT SUM(a) OVER w AS s1, AVG(a) OVER w AS s2 FROM metrics WINDOW w AS (PARTITION BY b ORDER BY a)\n", posLine: 1},
		{code: "BQI008", sel: "BQI008", posSQL: "SELECT CASE WHEN user_id > 0 THEN 'pos' ELSE 'neg' END AS s FROM users\n", negSQL: "SELECT IF(user_id > 0, 'pos', 'neg') AS s FROM users\n", posLine: 1, severity: "hint"},
		{code: "BQI009", posSQL: "FROM users |> SELECT *, UPPER(country) AS cu\n", negSQL: "FROM users |> EXTEND UPPER(country) AS cu\n", posLine: 1, severity: "info"},
		{code: "BQI010", sel: "BQI010", posSQL: "SELECT CAST('2026-03-01' AS DATE) AS d\n", negSQL: "SELECT DATE '2026-03-01' AS d\n", posLine: 1},
		{code: "BQI011", posSQL: "#legacySQL\nSELECT 1 FROM [my-proj:analytics.users]\n", negSQL: "SELECT 1 FROM `my-proj.analytics.users`\n", posLine: 1, severity: "error"},

		// Family 13: BQN (4)
		{code: "BQN001", sel: "BQN001", posSQL: "CREATE SCHEMA my_proj.bad_dataset;\n", negSQL: "CREATE SCHEMA my_proj.ecom_sales_04_anl;\n", posLine: 1},
		{code: "BQN002", sel: "BQN002", posSQL: "CREATE TABLE my_proj.ecom_sales_04_anl.orders_bad (order_id INT64);\n", negSQL: "CREATE TABLE my_proj.ecom_sales_04_anl.order_fact (order_id INT64);\n", posLine: 1},
		{code: "BQN003", sel: "BQN003", posSQL: "CREATE TABLE my_proj.ecom_sales_04_anl.order_fact (order_id INT64, bad_col STRING);\n", negSQL: "CREATE TABLE my_proj.ecom_sales_04_anl.order_fact (order_id INT64, customer_nm STRING);\n", posLine: 1},
		{code: "BQN004", sel: "BQN004", posSQL: "CREATE TABLE my_proj.ecom_sales_04_anl.order_fact (created_dt TIMESTAMP);\n", negSQL: "CREATE TABLE my_proj.ecom_sales_04_anl.order_fact (created_dt DATE, created_ts TIMESTAMP);\n", posLine: 1},

		// Family 14: BQL (3)
		{code: "BQL001", posSQL: "SELECT user_id FROM users -- noqa: BQP004\n", negSQL: "CREATE TABLE ds.dst AS SELECT * FROM users -- noqa: BQP004\n", posLine: 1, severity: "warning"},
		{code: "BQL002", posSQL: "SELECT user_id FROM users -- noqa: NONEXISTENT_999\n", negSQL: "SELECT * FROM users -- noqa: BQP004\n", posLine: 1, severity: "warning"},
		{code: "BQL003", sel: "BQL003", posSQL: "select   user_id   from   users\n", negSQL: "SELECT user_id\n  FROM users\n", posLine: 1},
	}

	require.Len(t, cases, 109, "must cover all 109 rules")
	seenCodes := make(map[string]bool, len(cases))
	for _, tc := range cases {
		assert.False(t, seenCodes[tc.code], "duplicate rule case %s", tc.code)
		seenCodes[tc.code] = true
	}
	for _, expectedCode := range tier1AllRuleCodes {
		assert.True(t, seenCodes[expectedCode], "missing rule case %s", expectedCode)
	}

	for _, tc := range cases {
		t.Run(tc.code, func(t *testing.T) {
			t.Parallel()

			fileName := tc.filename
			if fileName == "" {
				fileName = "query.sql"
			}

			buildArgs := func(schemaDir string) []string {
				args := []string{"--format", "json"}
				if tc.resolve {
					args = append(args, "--resolve=true", "--schema-dir", schemaDir, "--project", "my-proj", "--dataset", "analytics")
				} else {
					args = append(args, "--resolve=false")
				}
				if tc.sel != "" {
					args = append(args, "--select", tc.sel)
				}
				args = append(args, fileName)

				return args
			}

			t.Run("positive", func(t *testing.T) {
				t.Parallel()

				bin := requireBqlint(t)
				env := newIsolatedEnv(t)
				ws := t.TempDir()
				var schemaDir string
				if tc.resolve {
					schemaDir = tier1SetupResolveSchemas(t, ws)
				}
				if tc.config != "" {
					writeFile(t, filepath.Join(ws, ".bqlang", "config.toml"), tc.config)
				}
				writeFile(t, filepath.Join(ws, fileName), tc.posSQL)

				res := runCLI(t, bin, ws, env.env, "", buildArgs(schemaDir)...)
				assert.LessOrEqual(t, res.exitCode, 1, "rule %s positive stderr: %s", tc.code, res.stderr)
				findings := parseJSONFindings(t, res.stdout)
				matches := tier1FindByCode(findings, tc.code)
				require.NotEmpty(t, matches, "expected %s finding in %+v", tc.code, findings)
				assert.True(t, tier1HasCodeAtLine(findings, tc.code, tc.posLine), "expected %s at line %d, got %+v", tc.code, tc.posLine, matches)
				if tc.severity != "" {
					assert.Equal(t, tc.severity, matches[0].Severity, "rule %s severity", tc.code)
				}
			})

			t.Run("negative", func(t *testing.T) {
				t.Parallel()

				bin := requireBqlint(t)
				env := newIsolatedEnv(t)
				ws := t.TempDir()
				var schemaDir string
				if tc.resolve {
					schemaDir = tier1SetupResolveSchemas(t, ws)
				}
				if tc.config != "" {
					writeFile(t, filepath.Join(ws, ".bqlang", "config.toml"), tc.config)
				}
				writeFile(t, filepath.Join(ws, fileName), tc.negSQL)

				res := runCLI(t, bin, ws, env.env, "", buildArgs(schemaDir)...)
				assert.LessOrEqual(t, res.exitCode, 1, "rule %s negative stderr: %s", tc.code, res.stderr)
				findings := parseJSONFindings(t, res.stdout)
				assert.False(t, tier1HasCode(findings, tc.code), "unexpected %s finding on negative snippet: %+v", tc.code, findings)
			})
		})
	}
}
