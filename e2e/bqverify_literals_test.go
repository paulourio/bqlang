//go:build bigquery_verify

package e2e_test

import (
	"reflect"
	"strings"
	"testing"
)

// bqvLiteral is one engine claim checked on literals only. Each job caps
// billing at 1 byte, so a query that would read a table fails instead of
// costing anything.
type bqvLiteral struct {
	claim string
	sql   string
	// want lists columns of the last statement's first row; wantErr is a
	// substring of the error the statement must fail with. With neither,
	// the statement must succeed.
	want    map[string]any
	wantErr string
}

var bqvLiterals = []bqvLiteral{
	// FLOAT64 equality (BQC008, BQC015).
	{claim: "float: 0.1 + 0.2 = 0.3 is false", sql: "SELECT 0.1 + 0.2 = 0.3 AS v", want: map[string]any{"v": "false"}},
	{claim: "float: 0.3 - (0.1 + 0.2) is not 0", sql: "SELECT 0.3 - (0.1 + 0.2) = 0.0 AS is_zero", want: map[string]any{"is_zero": "false"}},
	{claim: "float: -0.0 = 0.0 and 0.0 = 0", sql: "SELECT -0.0 = 0.0 AS neg, CAST(0 AS FLOAT64) = 0.0 AS int_zero", want: map[string]any{"neg": "true", "int_zero": "true"}},
	{claim: "float: a stored zero compares equal to 0.0", sql: "SELECT LOGICAL_AND(x = 0.0) AS v FROM UNNEST([CAST(0 AS FLOAT64), 0.0, -0.0, 0e0]) AS x", want: map[string]any{"v": "true"}},
	{claim: "float: 1.0 and 0.5 are exact; 0.1 * 3 != 0.3", sql: "SELECT 2.0 / 2 = 1.0 AS one, 1 / 2 = 0.5 AS half, 0.1 * 3 = 0.3 AS tenth", want: map[string]any{"one": "true", "half": "true", "tenth": "false"}},
	{claim: "float: an absolute tolerance of 1e-8 is plain equality near 1e9", sql: "SELECT 1e9 + 1e-8 = 1e9 AS absorbed", want: map[string]any{"absorbed": "true"}},
	{claim: "float: an absolute tolerance of 1e-8 equates 1e-10 and 2e-10", sql: "SELECT ABS(1e-10 - 2e-10) < 1e-8 AS loose", want: map[string]any{"loose": "true"}},
	{claim: "float: +inf = +inf", sql: "SELECT IEEE_DIVIDE(1, 0) = IEEE_DIVIDE(1, 0) AS v", want: map[string]any{"v": "true"}},
	{
		claim: "float: ABS(inf - inf) is NaN, so the tolerance test is false",
		sql:   "SELECT IS_NAN(ABS(IEEE_DIVIDE(1, 0) - IEEE_DIVIDE(1, 0))) AS is_nan, ABS(IEEE_DIVIDE(1, 0) - IEEE_DIVIDE(1, 0)) < 1e-8 AS tol",
		want:  map[string]any{"is_nan": "true", "tol": "false"},
	},
	{
		claim: "float: NaN = NaN is false and NaN != NaN is true",
		sql:   "SELECT IEEE_DIVIDE(0, 0) = IEEE_DIVIDE(0, 0) AS eq, IEEE_DIVIDE(0, 0) != IEEE_DIVIDE(0, 0) AS ne, ABS(IEEE_DIVIDE(0, 0) - IEEE_DIVIDE(0, 0)) >= 1e-8 AS tol_ne",
		want:  map[string]any{"eq": "false", "ne": "true", "tol_ne": "false"},
	},
	{claim: "float: NUMERIC 0.1 + 0.2 = 0.3 is exact", sql: "SELECT NUMERIC '0.1' + NUMERIC '0.2' = NUMERIC '0.3' AS v", want: map[string]any{"v": "true"}},
	{claim: "float: an exact-zero guard never divides by zero", sql: "SELECT ARRAY_AGG(IF(d = 0.0, NULL, 1 / d) IGNORE NULLS) AS v FROM UNNEST([0.0, -0.0, 2.0]) AS d", want: map[string]any{"v": []any{"0.5"}}},

	// Division (BQC006).
	{claim: "BQC006: x / 0 raises an error", sql: "SELECT x / y AS v FROM UNNEST([STRUCT(1 AS x, 0 AS y)])", wantErr: "division by zero"},
	{claim: "BQC006: SAFE_DIVIDE(x, 0) is NULL", sql: "SELECT SAFE_DIVIDE(1, 0) IS NULL AS v", want: map[string]any{"v": "true"}},

	// NULL traps.
	{claim: "BQC012: CONCAT with a NULL argument is NULL", sql: "SELECT CONCAT('a', CAST(NULL AS STRING)) IS NULL AS f, ('a' || CAST(NULL AS STRING)) IS NULL AS op", want: map[string]any{"f": "true", "op": "true"}},
	{claim: "BQC010: x NOT IN ('US', NULL) is NULL", sql: "SELECT ('BR' NOT IN ('US', NULL)) IS NULL AS v", want: map[string]any{"v": "true"}},
	{claim: "BQC010: so a WHERE with it returns no rows", sql: "SELECT COUNT(*) AS n FROM UNNEST(['BR', 'US']) AS c WHERE c NOT IN ('US', NULL)", want: map[string]any{"n": "0"}},
	{
		claim: "BQC001: NOT IN over a subquery with a NULL returns no rows; NOT EXISTS returns them",
		sql: "SELECT (SELECT COUNT(*) FROM UNNEST([1, 3]) AS x WHERE x NOT IN (SELECT y FROM UNNEST([2, NULL]) AS y)) AS not_in, " +
			"(SELECT COUNT(*) FROM UNNEST([1, 3]) AS x WHERE NOT EXISTS (SELECT 1 FROM UNNEST([2, NULL]) AS y WHERE y = x)) AS not_exists",
		want: map[string]any{"not_in": "0", "not_exists": "2"},
	},
	{claim: "CV05: column = NULL is rejected", sql: "SELECT COUNT(*) AS n FROM UNNEST(['a', NULL]) AS c WHERE c = NULL", wantErr: "cannot be literal NULL"},
	{claim: "CV05: column != NULL is rejected", sql: "SELECT COUNT(*) AS n FROM UNNEST(['a', NULL]) AS c WHERE c != NULL", wantErr: "cannot be literal NULL"},
	{claim: "CV05: NULL <> column is rejected", sql: "SELECT COUNT(*) AS n FROM UNNEST(['a', NULL]) AS c WHERE NULL <> c", wantErr: "cannot be literal NULL"},
	{claim: "CV05: column = CAST(NULL AS STRING) runs and matches nothing", sql: "SELECT COUNT(*) AS n FROM UNNEST(['a', NULL]) AS c WHERE c = CAST(NULL AS STRING)", want: map[string]any{"n": "0"}},
	{claim: "ST02: CASE WHEN NULL THEN TRUE ELSE FALSE END is FALSE", sql: "SELECT CASE WHEN CAST(NULL AS BOOL) THEN TRUE ELSE FALSE END AS v", want: map[string]any{"v": "false"}},
	{
		claim: "BQI002: COUNTIF on empty input is 0, SUM(IF) is NULL",
		sql:   "SELECT (SELECT COUNTIF(b) FROM UNNEST(ARRAY<BOOL>[]) AS b) AS countif, (SELECT SUM(IF(b, 1, 0)) FROM UNNEST(ARRAY<BOOL>[]) AS b) IS NULL AS sum_null",
		want:  map[string]any{"countif": "0", "sum_null": "true"},
	},
	{
		claim: "BQI003: MAX(CASE ...) = 1 and LOGICAL_OR differ on an all-NULL predicate",
		sql:   "SELECT MAX(CASE WHEN b THEN 1 ELSE 0 END) = 1 AS max_form, LOGICAL_OR(b) IS NULL AS logical_or_null FROM UNNEST([CAST(NULL AS BOOL), NULL]) AS b",
		want:  map[string]any{"max_form": "false", "logical_or_null": "true"},
	},
	{
		claim: "BQC002: comma UNNEST drops rows with empty arrays; LEFT JOIN keeps them",
		sql: "WITH t AS (SELECT 1 AS id, ['a'] AS tags UNION ALL SELECT 2, ARRAY<STRING>[]) " +
			"SELECT (SELECT COUNT(*) FROM t, UNNEST(t.tags) AS g) AS comma_rows, (SELECT COUNT(*) FROM t LEFT JOIN UNNEST(t.tags) AS g) AS left_rows",
		want: map[string]any{"comma_rows": "1", "left_rows": "2"},
	},

	// Window frames and time zones.
	{
		claim: "BQC007: the default frame groups ties in a running SUM",
		sql:   "SELECT ARRAY_AGG(s ORDER BY id) AS v FROM (SELECT id, SUM(x) OVER (ORDER BY k) AS s FROM UNNEST([STRUCT(1 AS id, 1 AS k, 10 AS x), (2, 1, 20), (3, 2, 30)]))",
		want:  map[string]any{"v": []any{"30", "30", "60"}},
	},
	{
		claim: "BQC011: DATE(ts) uses UTC",
		sql:   "SELECT DATE(TIMESTAMP '2026-03-01 01:00:00+00') = DATE '2026-03-01' AS utc, DATE(TIMESTAMP '2026-03-01 01:00:00+00', 'America/Sao_Paulo') = DATE '2026-02-28' AS sp",
		want:  map[string]any{"utc": "true", "sp": "true"},
	},
	{claim: "BQC011: CURRENT_DATE() equals CURRENT_DATE('UTC')", sql: "SELECT CURRENT_DATE() = CURRENT_DATE('UTC') AS v", want: map[string]any{"v": "true"}},

	// Names and errors the rules predict.
	{claim: "AL03: an unaliased expression is named f0_", sql: "SELECT 1 + 1, 'x' AS named", want: map[string]any{"f0_": "2", "named": "x"}},
	{claim: "AL08: a query renames output columns that differ only in case", sql: "SELECT 1 AS id, 2 AS ID", want: map[string]any{"id": "1", "ID_1": "2"}},
	{claim: "AL08: CREATE TEMP TABLE outside a script is rejected", sql: "CREATE TEMP TABLE t AS SELECT 1 AS id, 2 AS ID", wantErr: "CREATE TEMPORARY TABLE"},
	{claim: "AL08: a table write rejects columns that differ only in case", sql: "BEGIN CREATE TEMP TABLE t AS SELECT 1 AS id, 2 AS ID; END", wantErr: "duplicate name ID"},
	{claim: "AM07: a set operation with different column counts is rejected", sql: "SELECT 1 AS a, 2 AS b UNION ALL SELECT 3", wantErr: "mismatched column count"},
	{
		claim: "BQC009: a recursive CTE with UNION DISTINCT is rejected",
		sql:   "WITH RECURSIVE r AS (SELECT 1 AS n UNION DISTINCT SELECT n + 1 FROM r WHERE n < 3) SELECT n FROM r", wantErr: "Only UNION ALL is supported",
	},
	{
		claim: "RF07: a window cannot see a sibling alias",
		sql:   "SELECT LOWER(x) AS k, COUNT(*) OVER (PARTITION BY k) AS n FROM UNNEST(['A', 'a']) AS x", wantErr: "Unrecognized name: k",
	},
	{
		claim: "RF07: a same-named input column is used instead of the alias",
		sql:   "SELECT ARRAY_AGG(n ORDER BY k) AS v FROM (SELECT UPPER(k) AS k, COUNT(*) OVER (PARTITION BY k) AS n FROM UNNEST(['a', 'A', 'a']) AS k)",
		want:  map[string]any{"v": []any{"1", "2", "2"}},
	},
	{claim: "ST08: DISTINCT(col), other applies to the whole row", sql: "SELECT COUNT(*) AS v FROM (SELECT DISTINCT(c), d FROM UNNEST([STRUCT('x' AS c, 1 AS d), ('x', 2)]))", want: map[string]any{"v": "2"}},
	{claim: "AM09: ORDER BY with LIMIT and OFFSET runs", sql: "SELECT x FROM UNNEST([3, 1, 2]) AS x ORDER BY x LIMIT 1 OFFSET 1", want: map[string]any{"x": "2"}},

	// Transactions in exception handlers (BQC004).
	{claim: "BQC004: ROLLBACK outside a script or session is rejected", sql: "ROLLBACK TRANSACTION", wantErr: "Transaction control statements are supported only in scripts or sessions"},
	{claim: "BQC004: there is no @@in_transaction variable", sql: "SELECT @@in_transaction AS v", wantErr: "Unrecognized name: @@in_transaction"},
	{
		claim: "BQC004: a handler ROLLBACK with no transaction open replaces the original error",
		sql:   "BEGIN SELECT ERROR('original'); EXCEPTION WHEN ERROR THEN ROLLBACK TRANSACTION; END", wantErr: "no active transaction to rollback",
	},
	{
		claim:   "BQC004: a handler ROLLBACK inside an open transaction works, and RAISE re-raises the original error",
		sql:     "BEGIN BEGIN TRANSACTION; SELECT ERROR('original'); COMMIT TRANSACTION; EXCEPTION WHEN ERROR THEN ROLLBACK TRANSACTION; RAISE USING MESSAGE = @@error.message; END",
		wantErr: "original",
	},
	{
		claim: "BQC004: a nested BEGIN/EXCEPTION does not catch a failed ROLLBACK inside a handler",
		sql:   "BEGIN SELECT ERROR('original'); EXCEPTION WHEN ERROR THEN BEGIN ROLLBACK TRANSACTION; EXCEPTION WHEN ERROR THEN SELECT 'swallowed' AS s; END; END", wantErr: "no active transaction to rollback",
	},
	{
		claim: "BQC004: a variable declared in the block is not visible in its handler",
		sql: "BEGIN DECLARE msg STRING; SELECT ERROR('original'); EXCEPTION WHEN ERROR THEN SET msg = @@error.message; " +
			"BEGIN ROLLBACK TRANSACTION; EXCEPTION WHEN ERROR THEN SELECT 1 AS ignored; END; RAISE USING MESSAGE = msg; END", wantErr: "Undeclared variable: msg",
	},
	{claim: "BQC004: a handler ROLLBACK with no error raised does not run", sql: "BEGIN SELECT 1 AS x; EXCEPTION WHEN ERROR THEN ROLLBACK TRANSACTION; END", want: map[string]any{"x": "1"}},
	{
		claim: "BQC004: an error after COMMIT makes a bare handler ROLLBACK fail",
		sql:   "BEGIN BEGIN TRANSACTION; COMMIT TRANSACTION; SELECT ERROR('after commit'); EXCEPTION WHEN ERROR THEN ROLLBACK TRANSACTION; END", wantErr: "no active transaction to rollback",
	},
	{
		claim: "BQC004: an error before BEGIN TRANSACTION makes a bare handler ROLLBACK fail",
		sql:   "BEGIN SELECT ERROR('before'); BEGIN TRANSACTION; COMMIT TRANSACTION; EXCEPTION WHEN ERROR THEN ROLLBACK TRANSACTION; END", wantErr: "no active transaction to rollback",
	},
	{
		claim: "BQC004: the documented shape rolls back an error inside the transaction",
		sql:   "BEGIN BEGIN TRANSACTION; SELECT ERROR('inside'); COMMIT TRANSACTION; EXCEPTION WHEN ERROR THEN ROLLBACK TRANSACTION; SELECT @@error.message AS m; END",
		want:  map[string]any{"m": "Query error: inside at [1:26]"},
	},
	{
		claim: "BQC004: a nested shield outside a handler does not catch a failed ROLLBACK",
		sql:   "BEGIN BEGIN ROLLBACK TRANSACTION; EXCEPTION WHEN ERROR THEN SELECT 'caught' AS c; END; END", wantErr: "no active transaction to rollback",
	},
	{
		claim: "BQC004: the nested shape succeeds when the error is inside the transaction",
		sql:   "BEGIN BEGIN TRANSACTION; SELECT ERROR('inside'); COMMIT TRANSACTION; EXCEPTION WHEN ERROR THEN BEGIN ROLLBACK TRANSACTION; EXCEPTION WHEN ERROR THEN SELECT 'inner' AS s; END; END",
	},
	{
		claim:   "BQC004: the nested shape fails when the error is after COMMIT",
		sql:     "BEGIN BEGIN TRANSACTION; COMMIT TRANSACTION; SELECT ERROR('after commit'); EXCEPTION WHEN ERROR THEN BEGIN ROLLBACK TRANSACTION; EXCEPTION WHEN ERROR THEN SELECT 'inner' AS s; END; END",
		wantErr: "no active transaction to rollback",
	},
	{
		claim:   "BQC004: a message captured before ROLLBACK is re-raised",
		sql:     "DECLARE msg STRING; BEGIN BEGIN TRANSACTION; SELECT ERROR('inside'); COMMIT TRANSACTION; EXCEPTION WHEN ERROR THEN SET msg = @@error.message; ROLLBACK TRANSACTION; RAISE USING MESSAGE = msg; END",
		wantErr: "inside",
	},
	{claim: "BQC004: the flag guard re-raises an error after COMMIT", sql: bqvFlagGuard("BEGIN TRANSACTION; SET in_tx = TRUE; COMMIT TRANSACTION; SET in_tx = FALSE; SELECT ERROR('after commit');"), wantErr: "after commit"},
	{claim: "BQC004: the flag guard re-raises an error before BEGIN TRANSACTION", sql: bqvFlagGuard("SELECT ERROR('before'); BEGIN TRANSACTION; SET in_tx = TRUE; COMMIT TRANSACTION; SET in_tx = FALSE;"), wantErr: "before"},
	{claim: "BQC004: the flag guard rolls back and re-raises an error inside the transaction", sql: bqvFlagGuard("BEGIN TRANSACTION; SET in_tx = TRUE; SELECT ERROR('inside'); COMMIT TRANSACTION; SET in_tx = FALSE;"), wantErr: "inside"},
}

// bqvFlagGuard wraps body in the exception handler BQC004's fix writes.
func bqvFlagGuard(body string) string {
	return "DECLARE in_tx BOOL DEFAULT FALSE; BEGIN " + body +
		" EXCEPTION WHEN ERROR THEN IF in_tx THEN ROLLBACK TRANSACTION; END IF; RAISE USING MESSAGE = @@error.message; END"
}

func bqvCheckLiterals(t *testing.T, e *bqvEnv) {
	t.Helper()

	for _, lc := range bqvLiterals {
		t.Run(lc.claim, func(t *testing.T) {
			job := e.run(t, lc.sql, bqvRun{Cap: 1})
			bqvExpect(t, job, lc.want, lc.wantErr, lc.sql)
		})
	}
}

// bqvExpect checks a job against an expected first row or error substring.
func bqvExpect(t *testing.T, job *bqvJob, want map[string]any, wantErr, sql string) {
	t.Helper()

	if wantErr != "" {
		if job.Err == "" {
			t.Fatalf("succeeded; want an error containing %q\n%s", wantErr, sql)
		}

		if !strings.Contains(job.Err, wantErr) {
			t.Fatalf("error %q does not contain %q\n%s", job.Err, wantErr, sql)
		}

		return
	}

	if job.Err != "" {
		t.Fatalf("failed: %s\n%s", job.Err, sql)
	}

	if len(want) == 0 {
		return
	}

	if len(job.Rows) == 0 {
		t.Fatalf("no rows; want %v\n%s", want, sql)
	}

	for k, v := range want {
		if got := job.Rows[0][k]; !reflect.DeepEqual(got, v) {
			t.Errorf("column %s = %#v, want %#v\n%s", k, got, v, sql)
		}
	}
}
