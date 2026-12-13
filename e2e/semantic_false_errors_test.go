//go:build bqlint_e2e

package e2e_test

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// semanticCase is one script analyzed with catalog resolution. wantSemantic
// lists substrings of the semantic errors it must report, in order; an empty
// list means the script is valid BigQuery and must report none.
type semanticCase struct {
	name         string
	sql          string
	wantSemantic []string
}

func semanticFalseErrorCases() []semanticCase {
	return []semanticCase{
		{
			name: "update_from",
			sql:  "UPDATE users AS u SET country = o.country FROM users AS o WHERE u.user_id = o.user_id;\n",
		},
		{
			name: "union_by_name",
			sql:  "SELECT user_id, country FROM users\nUNION ALL BY NAME\nSELECT country, user_id FROM users;\n",
		},
		{
			name: "union_corresponding",
			sql:  "SELECT user_id, country FROM users\nUNION DISTINCT CORRESPONDING\nSELECT country, user_id FROM users;\n",
		},
		{
			name: "order_by_nulls_first_last",
			sql: "SELECT user_id, country\n  FROM users\n" +
				" ORDER BY SAFE_CAST(country AS INT64) DESC NULLS LAST, user_id ASC NULLS FIRST;\n" +
				"SELECT user_id,\n" +
				"       ROW_NUMBER() OVER (PARTITION BY country ORDER BY SAFE_CAST(country AS INT64) DESC NULLS LAST) AS rn\n" +
				"  FROM users;\n" +
				"SELECT country,\n" +
				"       ARRAY_AGG(user_id ORDER BY SAFE_CAST(country AS INT64) DESC NULLS LAST) AS ids\n" +
				"  FROM users\n" +
				" GROUP BY country;\n" +
				"FROM users\n" +
				"|> ORDER BY SAFE_CAST(country AS INT64) DESC NULLS LAST;\n",
		},
		{
			name: "bigquery_language_features_batch",
			sql: "SELECT * FROM (WITH c AS (SELECT user_id, country FROM users) SELECT user_id FROM c);\n" +
				"SELECT s, COUNT(*) FROM (SELECT STRUCT(user_id, country) AS s FROM users) GROUP BY s;\n" +
				"SELECT a, COUNT(*) FROM (SELECT [user_id] AS a FROM users) GROUP BY a;\n" +
				"SELECT CAST(user_id AS DECIMAL), CAST(user_id AS BIGDECIMAL) FROM users;\n" +
				"SELECT REGEXP_EXTRACT(country, r'\\w+', 1, 2), REGEXP_SUBSTR(country, r'\\w+', 1, 1) FROM users;\n" +
				"SELECT [user_id, 2][0], STRUCT(user_id AS id)[OFFSET(0)], CONCAT(country, user_id), 'a' 'b' FROM users;\n" +
				"SELECT CSC(1.0), SEC(1.0), COSINE_DISTANCE([1.0, 2.0], [3.0, 4.0]), ARRAY_FIRST_N([1, 2, 3], 2);\n",
		},
		{
			name: "bigquery_tvfs_udfs_and_infoschema",
			sql: "SELECT * FROM EXTERNAL_QUERY('my-proj.us.conn', 'SELECT 1');\n" +
				"SELECT * FROM APPENDS(TABLE users, TIMESTAMP '2026-01-01 00:00:00 UTC', NULL);\n" +
				"SELECT * FROM CHANGES(TABLE users, TIMESTAMP '2026-01-01 00:00:00 UTC', NULL);\n" +
				"SELECT * FROM GAP_FILL(TABLE users, ts_column => 'signup_at', bucket_width => INTERVAL 1 HOUR);\n" +
				"SELECT * FROM ML.WEIGHTS(MODEL analytics.churn);\n" +
				"SELECT * FROM ML.EXPLAIN_PREDICT(MODEL analytics.churn, TABLE users);\n" +
				"SELECT analytics.custom_udf(user_id) FROM users;\n" +
				"SELECT * FROM analytics.custom_tvf(1);\n" +
				"SELECT table_name FROM `my-proj.analytics.INFORMATION_SCHEMA.TABLES`;\n" +
				"SELECT table_name FROM my-proj.analytics.INFORMATION_SCHEMA.TABLES;\n",
		},
		{
			name: "declare_inferred_and_positional_params",
			sql: "DECLARE n DEFAULT 1;\n" +
				"DECLARE s DEFAULT 'US';\n" +
				"DECLARE cnt DEFAULT (SELECT COUNT(*) FROM users);\n" +
				"SELECT user_id + n + cnt FROM users WHERE country = s;\n" +
				"SELECT user_id FROM users WHERE user_id = ?;\n",
		},
		{
			name:         "control_mixed_positional_and_named_params",
			sql:          "SELECT user_id FROM users WHERE user_id = ? AND country = @c;\n",
			wantSemantic: []string{"Named parameters are not supported"},
		},
		{
			name: "ml_forecast",
			sql:  "SELECT forecast_timestamp, forecast_value FROM ML.FORECAST(MODEL analytics.arima, STRUCT(7 AS horizon));\n",
		},
		{
			name: "ml_generate_text_pass_through",
			sql:  "SELECT country, ml_generate_text_llm_result\n  FROM ML.GENERATE_TEXT(MODEL analytics.llm, TABLE users, STRUCT(TRUE AS flatten_json_output));\n",
		},
		{
			name: "ml_predict_query_input",
			sql:  "SELECT * FROM ML.PREDICT(MODEL analytics.churn, (SELECT user_id, country FROM users));\n",
		},
		{
			name: "documented_stub_return_types",
			sql: "SELECT user_id, ML.STANDARD_SCALER(user_id) OVER () * 2\n  FROM users\n" +
				" WHERE CONTAINS_SUBSTR(country, 'B')\n   AND ARRAY_LENGTH(TEXT_ANALYZE(country)) > 0;\n",
		},
		{
			name:         "control_documented_stub_return_type_misuse",
			sql:          "SELECT CONTAINS_SUBSTR(country, 'B') + 1 FROM users;\n",
			wantSemantic: []string{"operator +"},
		},
		{
			name: "temp_function",
			sql:  "CREATE TEMP FUNCTION sq(x FLOAT64) RETURNS FLOAT64 AS (x * x);\nSELECT sq(1.5) + 1 FROM users;\n",
		},
		{
			name: "templated_temp_function",
			sql:  "CREATE TEMP FUNCTION echo(x ANY TYPE) AS (x);\nSELECT echo(country) FROM users;\n",
		},
		{
			name: "temp_table_function",
			sql:  "CREATE TEMP TABLE FUNCTION by_country(c STRING) AS (SELECT user_id FROM users WHERE country = c);\nSELECT user_id + 1 FROM by_country('BR');\n",
		},
		{
			name: "procedure",
			sql:  "CREATE OR REPLACE PROCEDURE analytics.touch(x INT64)\nBEGIN\n  SELECT x;\nEND;\nCALL analytics.touch(1);\n",
		},
		{
			name: "for_in_record_fields",
			sql:  "FOR rec IN (SELECT user_id, country FROM users)\nDO\n  SELECT rec.user_id + 1, rec.country;\nEND FOR;\n",
		},
		{
			name: "for_in_nested",
			sql: "BEGIN\n  DECLARE n INT64 DEFAULT 0;\n  FOR u IN (SELECT user_id FROM users) DO\n" +
				"    FOR v IN (SELECT country FROM users WHERE user_id = u.user_id) DO\n" +
				"      SET n = n + u.user_id + LENGTH(v.country);\n    END FOR;\n  END FOR;\nEND;\n",
		},
		{
			name: "for_in_missing_table",
			sql:  "FOR rec IN (SELECT x FROM analytics.not_in_schema_dir)\nDO\n  SELECT rec.x;\nEND FOR;\n",
		},
		{
			name:         "control_for_in_unknown_field",
			sql:          "FOR rec IN (SELECT user_id FROM users)\nDO\n  SELECT rec.nope;\nEND FOR;\n",
			wantSemantic: []string{"Field name nope does not exist"},
		},
		{
			name:         "control_for_in_variable_after_loop",
			sql:          "FOR rec IN (SELECT user_id FROM users)\nDO\n  SELECT rec.user_id;\nEND FOR;\nSELECT rec.user_id;\n",
			wantSemantic: []string{"Unrecognized name: rec"},
		},
		{
			// The query's error is reported once, without a follow-on error
			// for the loop variable it leaves untyped.
			name:         "control_for_in_invalid_query",
			sql:          "FOR rec IN (SELECT nope FROM users)\nDO\n  SELECT rec.nope;\nEND FOR;\n",
			wantSemantic: []string{"Unrecognized name: nope"},
		},
		{
			name:         "control_function_called_before_definition",
			sql:          "SELECT sq(1.5);\nCREATE TEMP FUNCTION sq(x FLOAT64) AS (x * x);\n",
			wantSemantic: []string{"function not found: sq"},
		},
		{
			name:         "control_unknown_column",
			sql:          "SELECT no_such_col FROM users;\n",
			wantSemantic: []string{"Unrecognized name: no_such_col"},
		},
		{
			// echo's result type is a placeholder, which can only cause type
			// errors, so a misspelled column beside its call is reported.
			name:         "control_unknown_column_beside_any_type_function",
			sql:          "CREATE TEMP FUNCTION echo(x ANY TYPE) AS (x);\nSELECT echo(country), no_such_col FROM users;\n",
			wantSemantic: []string{"Unrecognized name: no_such_col"},
		},
		{
			name:         "control_type_error_beside_stub_tvf",
			sql:          "SELECT 1 + TRUE FROM ML.FORECAST(MODEL analytics.arima);\n",
			wantSemantic: []string{"operator +"},
		},
		// Stub table functions pass their TABLE input's columns through, so
		// a valid input column resolves and a misspelled one is reported.
		{
			name: "ml_predict_input_and_model_columns",
			sql:  "SELECT user_id, country, predicted_label FROM ML.PREDICT(MODEL analytics.churn, TABLE users);\n",
		},
		{
			name:         "control_misspelled_ml_predict_input_column",
			sql:          "SELECT user_id, contry, predicted_label FROM ML.PREDICT(MODEL analytics.churn, TABLE users);\n",
			wantSemantic: []string{"Unrecognized name: contry"},
		},
		// A query input analyzes on its own first, so its columns pass
		// through typed, as a table input's do.
		{
			name: "ml_predict_query_input_columns",
			sql:  "SELECT user_id, predicted_label FROM ML.PREDICT(MODEL analytics.churn, (SELECT user_id, country FROM users));\n",
		},
		{
			name:         "control_misspelled_ml_predict_query_input_column",
			sql:          "SELECT contry FROM ML.PREDICT(MODEL analytics.churn, (SELECT user_id, country FROM users));\n",
			wantSemantic: []string{"Unrecognized name: contry"},
		},
		{
			name:         "control_column_the_query_input_does_not_select",
			sql:          "SELECT country FROM ML.PREDICT(MODEL analytics.churn, (SELECT user_id FROM users));\n",
			wantSemantic: []string{"Unrecognized name: country"},
		},
		{
			name:         "control_query_input_reading_a_cte",
			sql:          "WITH u AS (SELECT user_id FROM users)\nSELECT user_idd FROM ML.PREDICT(MODEL analytics.churn, (SELECT user_id FROM u));\n",
			wantSemantic: []string{"Unrecognized name: user_idd"},
		},
		{
			name:         "control_misspelled_ml_generate_text_input_column",
			sql:          "SELECT country, ml_generate_text_llm_result, sigup_at\n  FROM ML.GENERATE_TEXT(MODEL analytics.llm, TABLE users, STRUCT(TRUE AS flatten_json_output));\n",
			wantSemantic: []string{"Unrecognized name: sigup_at"},
		},
		{
			name:         "control_misspelled_ml_forecast_column",
			sql:          "SELECT forecast_valu FROM ML.FORECAST(MODEL analytics.arima, STRUCT(7 AS horizon));\n",
			wantSemantic: []string{"Unrecognized name: forecast_valu"},
		},
		// A type error in a clause without the ANY TYPE call is reported.
		{
			name:         "control_type_error_beside_any_type_call",
			sql:          "CREATE TEMP FUNCTION echo(x ANY TYPE) AS (x);\nSELECT 1 + TRUE AS bad, echo(user_id) + 1 AS ok FROM users;\n",
			wantSemantic: []string{"operator +"},
		},
		// An ANY TABLE function forwards its input, and its body names the
		// columns it adds, so only names neither can produce are reported.
		{
			name: "any_table_function_body_columns",
			sql:  "CREATE TEMP TABLE FUNCTION by_country(t ANY TABLE) AS (SELECT country, COUNT(*) AS n FROM t GROUP BY country);\nSELECT n FROM by_country(TABLE users);\n",
		},
		{
			name:         "control_misspelled_any_table_function_column",
			sql:          "CREATE TEMP TABLE FUNCTION by_country(t ANY TABLE) AS (SELECT country, COUNT(*) AS n FROM t GROUP BY country);\nSELECT nn FROM by_country(TABLE users);\n",
			wantSemantic: []string{"Unrecognized name: nn"},
		},
		// ML.PREDICT on a model the script trains returns the model's columns
		// with their types, then the input's, so no name gets a pass.
		{
			name: "ml_predict_script_models",
			sql: "CREATE OR REPLACE MODEL analytics.churn2 OPTIONS (model_type = 'LOGISTIC_REG', input_label_cols = ['country']) AS SELECT user_id, country FROM users;\n" +
				"SELECT predicted_country, predicted_country_probs[OFFSET(0)].prob, user_id FROM ML.PREDICT(MODEL analytics.churn2, TABLE users);\n" +
				"CREATE OR REPLACE MODEL analytics.seg OPTIONS (model_type = 'KMEANS', num_clusters = 3) AS SELECT user_id FROM users;\n" +
				"SELECT centroid_id, nearest_centroids_distance[OFFSET(0)].distance FROM ML.PREDICT(MODEL analytics.seg, TABLE users);\n" +
				"CREATE OR REPLACE MODEL analytics.reg OPTIONS (model_type = 'LINEAR_REG', input_label_cols = ['user_id']) AS SELECT user_id, country FROM users;\n" +
				"SELECT predicted_user_id * 2.0 AS doubled FROM ML.PREDICT(MODEL analytics.reg, (SELECT country FROM users));\n",
		},
		{
			name: "control_misspelling_after_a_predicted_column",
			sql: "CREATE OR REPLACE MODEL analytics.churn2 OPTIONS (model_type = 'LOGISTIC_REG', input_label_cols = ['country']) AS SELECT user_id, country FROM users;\n" +
				"SELECT predicted_country, contry FROM ML.PREDICT(MODEL analytics.churn2, TABLE users);\n",
			wantSemantic: []string{"Unrecognized name: contry"},
		},
		{
			name: "control_predicted_column_of_another_label",
			sql: "CREATE OR REPLACE MODEL analytics.churn2 OPTIONS (model_type = 'LOGISTIC_REG', input_label_cols = ['country']) AS SELECT user_id, country FROM users;\n" +
				"SELECT predicted_label FROM ML.PREDICT(MODEL analytics.churn2, TABLE users);\n",
			wantSemantic: []string{"Unrecognized name: predicted_label"},
		},
		{
			name: "control_predicted_column_type",
			sql: "CREATE OR REPLACE MODEL analytics.churn2 OPTIONS (model_type = 'LOGISTIC_REG', input_label_cols = ['country']) AS SELECT user_id, country FROM users;\n" +
				"SELECT predicted_country + 1 FROM ML.PREDICT(MODEL analytics.churn2, TABLE users);\n",
			wantSemantic: []string{"operator +"},
		},
		// A PCA model adds principal_component_<i> columns and drops the
		// input columns it reads unless the call keeps them.
		{
			name: "ml_predict_script_pca",
			sql: "CREATE OR REPLACE MODEL analytics.emb OPTIONS (model_type = 'PCA', num_principal_components = 2) AS SELECT user_id FROM users;\n" +
				"SELECT principal_component_1 + principal_component_2 AS s, country FROM ML.PREDICT(MODEL analytics.emb, TABLE users);\n" +
				"SELECT user_id FROM ML.PREDICT(MODEL analytics.emb, TABLE users, STRUCT(TRUE AS keep_original_columns));\n",
		},
		{
			name: "control_misspelling_after_a_principal_component",
			sql: "CREATE OR REPLACE MODEL analytics.emb OPTIONS (model_type = 'PCA', num_principal_components = 2) AS SELECT user_id FROM users;\n" +
				"SELECT principal_component_2, contry FROM ML.PREDICT(MODEL analytics.emb, TABLE users);\n",
			wantSemantic: []string{"Unrecognized name: contry"},
		},
		{
			name: "control_pca_feature_left_out",
			sql: "CREATE OR REPLACE MODEL analytics.emb OPTIONS (model_type = 'PCA', num_principal_components = 2) AS SELECT user_id FROM users;\n" +
				"SELECT user_id FROM ML.PREDICT(MODEL analytics.emb, TABLE users);\n",
			wantSemantic: []string{"Unrecognized name: user_id"},
		},
		// A call that passes an ANY TABLE function a known table gets the
		// schema its body selects from that table, typed.
		{
			name: "any_table_function_output_schema",
			sql: "CREATE OR REPLACE TABLE FUNCTION analytics.pick(t ANY TABLE, k INT64) AS (SELECT user_id * k AS scaled, country FROM t);\n" +
				"SELECT scaled, country FROM analytics.pick(TABLE users, 2);\n" +
				"SELECT scaled FROM analytics.pick((SELECT user_id, country FROM users), 3);\n",
		},
		{
			name: "control_input_column_the_body_does_not_select",
			sql: "CREATE OR REPLACE TABLE FUNCTION analytics.pick(t ANY TABLE, k INT64) AS (SELECT user_id * k AS scaled, country FROM t);\n" +
				"SELECT user_id FROM analytics.pick(TABLE users, 2);\n",
			wantSemantic: []string{"Unrecognized name: user_id"},
		},
		{
			name: "control_any_table_function_output_type",
			sql: "CREATE OR REPLACE TABLE FUNCTION analytics.pick(t ANY TABLE, k INT64) AS (SELECT user_id * k AS scaled, country FROM t);\n" +
				"SELECT STARTS_WITH(scaled, 'x') FROM analytics.pick(TABLE users, 2);\n",
			wantSemantic: []string{"STARTS_WITH"},
		},
		// Stub signatures cannot declare argument names, so a call that
		// names its arguments is accepted; its arguments are still checked.
		{
			name: "named_arguments_to_stub_function",
			sql:  "SELECT AI.GENERATE(country, connection_id => 'us.conn', endpoint => 'gemini-2.0-flash').result AS r FROM users;\n",
		},
		{
			name:         "control_misspelled_argument_of_named_argument_call",
			sql:          "SELECT AI.GENERATE(contry, connection_id => 'us.conn').result AS r FROM users;\n",
			wantSemantic: []string{"Unrecognized name: contry"},
		},
		// The rest of the statement is checked too: the call's names are
		// blanked and the statement analyzed again.
		{
			name:         "control_error_after_named_argument_call",
			sql:          "SELECT AI.GENERATE(country, connection_id => 'us.conn').result AS r, sigup_at FROM users;\n",
			wantSemantic: []string{"Unrecognized name: sigup_at"},
		},
		{
			name:         "control_type_error_around_named_argument_call",
			sql:          "SELECT AI.GENERATE_BOOL(country, connection_id => 'us.conn') + 1 AS r FROM users;\n",
			wantSemantic: []string{"operator +"},
		},
		{
			name: "ml_entity_features_at_time",
			sql:  "SELECT user_id FROM ML.ENTITY_FEATURES_AT_TIME(TABLE users, TABLE users, num_rows => 1, ignore_feature_nulls => TRUE);\n",
		},
		{
			name: "ml_evaluate_model_only",
			sql:  "SELECT * FROM ML.EVALUATE(MODEL analytics.churn);\n",
		},
		{
			name: "bq_system_procedures",
			sql: "CALL BQ.REFRESH_MATERIALIZED_VIEW('my-proj.analytics.mv');\nCALL BQ.ABORT_SESSION();\nCALL BQ.ABORT_SESSION('session-id');\nCALL BQ.JOBS.CANCEL('my-proj.US.job_1');\n" +
				"CALL BQ.REFRESH_EXTERNAL_METADATA_CACHE('my-proj.analytics.ext', ['gs://bucket/d1/*']);\n",
		},
		{
			name:         "control_bq_system_procedure_extra_argument",
			sql:          "CALL BQ.ABORT_SESSION('session-id', 'extra');\n",
			wantSemantic: []string{"No matching signature for procedure BQ.ABORT_SESSION"},
		},
		{
			name:         "control_bq_system_procedure_missing_argument",
			sql:          "CALL BQ.JOBS.CANCEL();\n",
			wantSemantic: []string{"No matching signature for procedure BQ.JOBS.CANCEL"},
		},
		// The catalog does not fetch routines, so a stored procedure the
		// script does not create gets a stub; its arguments are checked.
		{
			name: "stored_procedure_call",
			sql:  "CALL analytics.refresh_daily(DATE '2026-11-29', 3);\nCALL `my-proj.analytics.refresh_all`();\n",
		},
		{
			name:         "control_stored_procedure_argument_error",
			sql:          "CALL analytics.refresh_daily(DATE '2026-11-29', nope);\n",
			wantSemantic: []string{"Unrecognized name: nope"},
		},
		{
			name:         "control_unknown_bq_procedure",
			sql:          "CALL BQ.NO_SUCH_PROCEDURE();\n",
			wantSemantic: []string{"procedure not found: BQ.NO_SUCH_PROCEDURE"},
		},
		// A routine whose CREATE fails is reported once; later calls are
		// checked against its declared signature.
		{
			name:         "call_of_routine_whose_create_fails",
			sql:          "CREATE TEMP FUNCTION f(x INT64) RETURNS INT64 AS (x + missing_col);\nSELECT f(user_id) + 1 AS v FROM users;\n",
			wantSemantic: []string{"Unrecognized name: missing_col"},
		},
		{
			name:         "control_bad_call_of_routine_whose_create_fails",
			sql:          "CREATE TEMP FUNCTION f(x INT64) RETURNS INT64 AS (x + missing_col);\nSELECT f('s') AS v FROM users;\n",
			wantSemantic: []string{"Unrecognized name: missing_col", "No matching signature for function Script:f"},
		},
		{
			name:         "call_of_table_function_whose_create_fails",
			sql:          "CREATE TEMP TABLE FUNCTION tf(n INT64) RETURNS TABLE<a INT64> AS (SELECT nope AS a);\nSELECT a FROM tf(1);\n",
			wantSemantic: []string{"Unrecognized name: nope"},
		},
		{
			name:         "control_bad_column_of_table_function_whose_create_fails",
			sql:          "CREATE TEMP TABLE FUNCTION tf(n INT64) RETURNS TABLE<a INT64> AS (SELECT nope AS a);\nSELECT zz FROM tf(1);\n",
			wantSemantic: []string{"Unrecognized name: nope", "Unrecognized name: zz"},
		},
	}
}

// TestSemanticFalseErrorsAcrossSurfaces checks that valid BigQuery scripts
// analyze without semantic errors, and that genuine errors are still reported,
// in bqlint --resolve, bqpls check, and editor diagnostics.
func TestSemanticFalseErrorsAcrossSurfaces(t *testing.T) {
	t.Parallel()

	lintBin := requireBqlint(t)
	plsBin := requireBqpls(t)
	env := newIsolatedEnv(t)
	ws, _ := setupStandardWorkspace(t, "")

	cases := semanticFalseErrorCases()
	for _, tc := range cases {
		writeFile(t, filepath.Join(ws, tc.name+".sql"), tc.sql)
	}

	semanticMessages := func(findings []cliFinding) []string {
		var out []string
		for _, f := range tier4FindByCode(findings, "semantic") {
			out = append(out, f.Message)
		}

		return out
	}

	assertMessages := func(t *testing.T, surface string, tc semanticCase, got []string) {
		t.Helper()

		require.Len(t, got, len(tc.wantSemantic), "%s semantic errors for %s: %q", surface, tc.name, got)
		for i, want := range tc.wantSemantic {
			assert.Contains(t, got[i], want, "%s semantic error for %s", surface, tc.name)
		}
	}

	for _, tc := range cases {
		file := tc.name + ".sql"

		resLint := runCLI(t, lintBin, ws, env.env, "", "--resolve=true", "--project", "my-proj", "--dataset", "analytics", "--schema-dir", "./schemas", "--select", "semantic", "--format", "json", file)
		assertMessages(t, "bqlint --resolve", tc, semanticMessages(parseJSONFindings(t, resLint.stdout)))

		resCheck := runCLI(t, plsBin, ws, env.env, "", "check", "--project", "my-proj", "--dataset", "analytics", "--schema-dir", "./schemas", "--format", "json", file)
		assertMessages(t, "bqpls check", tc, semanticMessages(parseJSONFindings(t, resCheck.stdout)))
	}

	client := startLSP(t, ws, env.env)
	defer func() { assert.Equal(t, 0, client.shutdownAndExit(t)) }()

	client.initializeWithLintCaps(t, ws, standardLSPInitOptions())
	for _, tc := range cases {
		uri := pathToURI(t, filepath.Join(ws, tc.name+".sql"))
		cursor := client.diagCursor()
		client.didOpen(t, uri, "bqlang", tc.sql, 1)
		_, diags, _ := client.waitDiagnostics317(t, uri, cursor, 10*time.Second)

		var got []string
		for _, d := range diags {
			if fmt.Sprint(d.Code) == "semantic" {
				got = append(got, d.Message)
			}
		}
		assertMessages(t, "editor", tc, got)
	}
}
