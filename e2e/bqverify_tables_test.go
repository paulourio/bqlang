//go:build bigquery_verify

package e2e_test

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// bqvTables creates the small tables the table checks read. Each orders
// and events row holds about 500 bytes, so the bytes a real job reads show
// which partitions it scanned.
func bqvTables(t *testing.T, e *bqvEnv) {
	t.Helper()

	for _, s := range []string{
		"CREATE TABLE " + e.table("orders") + " (order_id INT64, order_date DATE, status STRING, amount NUMERIC) PARTITION BY order_date",
		"CREATE TABLE " + e.table("orders_rpf") + " (order_id INT64, order_date DATE) PARTITION BY order_date OPTIONS (require_partition_filter = TRUE)",
		"CREATE TABLE " + e.table("events") + " (event_id STRING, event_ts TIMESTAMP, payload STRING) PARTITION BY DATE(event_ts)",
		"CREATE TABLE " + e.table("staged") + " (order_id INT64, order_date DATE)",
		"CREATE TABLE " + e.table("counter") + " (id INT64, n INT64)",
		"INSERT INTO " + e.table("counter") + " (id, n) VALUES (1, 0)",
		"INSERT INTO " + e.table("orders_rpf") + " (order_id, order_date) VALUES (1, '2026-01-01'), (2, '2026-03-05')",
		"INSERT INTO " + e.table("events") + " (event_id, event_ts, payload) VALUES " +
			"('a', '2026-01-01 10:00:00', REPEAT('x', 500)), ('b', '2026-02-01 10:00:00', REPEAT('x', 500)), ('c', '2026-03-05 10:00:00', REPEAT('x', 500))",
		"INSERT INTO " + e.table("staged") + " (order_id, order_date) VALUES (3, '2026-03-05')",
	} {
		e.mustQuery(t, s, bqvRun{})
	}

	bqvResetOrders(t, e)
}

func bqvResetOrders(t *testing.T, e *bqvEnv) {
	t.Helper()

	e.mustQuery(t, "TRUNCATE TABLE "+e.table("orders"), bqvRun{})
	e.mustQuery(t, "INSERT INTO "+e.table("orders")+" (order_id, order_date, status, amount) VALUES "+
		"(1, '2026-01-01', REPEAT('p', 500), 10), (2, '2026-02-01', REPEAT('p', 500), 20), (3, '2026-03-05', REPEAT('p', 500), 30)", bqvRun{})
}

// bqvScalar runs sql and returns the single value of its first row.
func bqvScalar(t *testing.T, e *bqvEnv, sql string) string {
	t.Helper()

	job := e.mustQuery(t, sql, bqvRun{})
	if len(job.Rows) != 1 || len(job.Rows[0]) != 1 {
		t.Fatalf("want one value, got %v\n%s", job.Rows, sql)
	}

	for _, v := range job.Rows[0] {
		s, _ := v.(string)

		return s
	}

	return ""
}

// bqvPrunes compares the bytes two real jobs read: the query without and
// with a filter, both reading the same columns. It reports whether the
// filter read fewer bytes.
func bqvPrunes(t *testing.T, e *bqvEnv, full, filtered string) bool {
	t.Helper()

	a := e.mustQuery(t, full, bqvRun{}).Processed
	b := e.mustQuery(t, filtered, bqvRun{}).Processed
	t.Logf("full %d bytes, filtered %d bytes", a, b)

	if b > a {
		t.Fatalf("the filtered query read more than the full one (%d > %d)\n%s", b, a, filtered)
	}

	return b < a
}

func bqvCheckTables(t *testing.T, e *bqvEnv) {
	t.Helper()

	bqvTables(t, e)

	o, ev := e.table("orders"), e.table("events")

	t.Run("BQP001/BQP016: require_partition_filter rejects a query without a partition filter", func(t *testing.T) {
		sql := "SELECT order_id FROM " + e.table("orders_rpf") + " WHERE order_id = 1"
		bqvExpect(t, e.run(t, sql, bqvRun{}), nil, "without a filter over column", sql)
	})
	t.Run("BQP001: the same query with a partition filter runs", func(t *testing.T) {
		e.mustQuery(t, "SELECT order_id FROM "+e.table("orders_rpf")+" WHERE order_id = 1 AND order_date >= '2026-03-01'", bqvRun{})
	})

	orderCols := "SELECT order_id, status, order_date FROM " + o
	eventCols := "SELECT event_id, payload, event_ts FROM " + ev

	for _, pc := range []struct {
		claim, full, filtered string
		prunes                bool
	}{
		{"BQP002: a partition filter prunes", orderCols, orderCols + " WHERE order_date >= '2026-03-01'", true},
		{"BQP006: a range on the partition column prunes", orderCols, orderCols + " WHERE order_date BETWEEN '2026-03-01' AND '2026-03-31'", true},
		{"BQP006: FORMAT_DATE on the partition column scans every partition", orderCols, orderCols + " WHERE FORMAT_DATE('%Y%m', order_date) = '202603'", false},
		{"BQP006: DATE(ts) on a DATE(ts)-partitioned table prunes", eventCols, eventCols + " WHERE DATE(event_ts) >= '2026-03-01'", true},
		{"BQP006: TIMESTAMP_TRUNC(ts, DAY) prunes", eventCols, eventCols + " WHERE TIMESTAMP_TRUNC(event_ts, DAY) >= TIMESTAMP '2026-03-01'", true},
		{"BQP006: EXTRACT(DATE FROM ts) prunes", eventCols, eventCols + " WHERE EXTRACT(DATE FROM event_ts) >= '2026-03-01'", true},
		{"BQP006: UNIX_SECONDS(ts) scans every partition", eventCols, eventCols + " WHERE UNIX_SECONDS(event_ts) >= 1772323200", false},
	} {
		t.Run(pc.claim, func(t *testing.T) {
			if got := bqvPrunes(t, e, pc.full, pc.filtered); got != pc.prunes {
				t.Errorf("prunes = %v, want %v", got, pc.prunes)
			}
		})
	}

	t.Run("BQC003: an ON-clause partition filter does not limit NOT MATCHED BY SOURCE DELETE", func(t *testing.T) {
		merge := "MERGE INTO " + o + " AS t USING " + e.table("staged") + " AS s ON t.order_date >= DATE '2026-03-01' AND t.order_id = s.order_id WHEN NOT MATCHED BY SOURCE"
		older := "SELECT COUNT(*) AS n FROM " + o + " WHERE order_date < '2026-03-01'"

		bqvResetOrders(t, e)
		e.mustQuery(t, merge+" THEN DELETE", bqvRun{Cap: 50 * mib})
		if got := bqvScalar(t, e, older); got != "0" {
			t.Errorf("unguarded DELETE left %s older rows, want 0", got)
		}

		bqvResetOrders(t, e)
		e.mustQuery(t, merge+" AND t.order_date >= DATE '2026-03-01' THEN DELETE", bqvRun{Cap: 50 * mib})
		if got := bqvScalar(t, e, older); got != "2" {
			t.Errorf("guarded DELETE left %s older rows, want 2", got)
		}
	})

	for _, ddl := range []string{
		"CREATE TABLE " + e.table("tx_new") + " (a INT64)",
		"ALTER TABLE " + e.table("staged") + " ADD COLUMN extra INT64",
		"DROP TABLE " + e.table("counter_missing"),
	} {
		verb := strings.Fields(ddl)[0] + " " + strings.Fields(ddl)[1]
		t.Run("BQC005: "+verb+" inside a transaction fails", func(t *testing.T) {
			sql := "BEGIN TRANSACTION; " + ddl + "; COMMIT TRANSACTION;"
			bqvExpect(t, e.run(t, sql, bqvRun{}), nil, "DDL statements", sql)
		})
	}

	t.Run("BQC005: CREATE TEMP TABLE inside a transaction is allowed", func(t *testing.T) {
		e.mustQuery(t, "BEGIN TRANSACTION; CREATE TEMP TABLE tx_tmp AS SELECT 1 AS a; COMMIT TRANSACTION;", bqvRun{})
	})

	t.Run("BQP020: TRUNCATE TABLE runs inside a transaction", func(t *testing.T) {
		e.mustQuery(t, "BEGIN TRANSACTION; TRUNCATE TABLE "+e.table("staged")+"; COMMIT TRANSACTION;", bqvRun{})
		if got := bqvScalar(t, e, "SELECT COUNT(*) AS n FROM "+e.table("staged")); got != "0" {
			t.Errorf("%s rows left, want 0", got)
		}

		e.mustQuery(t, "INSERT INTO "+e.table("staged")+" (order_id, order_date) VALUES (3, '2026-03-05')", bqvRun{})
	})

	t.Run("BQP020: DELETE WHERE TRUE bills a scan, TRUNCATE bills nothing", func(t *testing.T) {
		big := e.table("big")
		e.mustQuery(t, "CREATE TABLE "+big+" (id INT64, payload STRING)", bqvRun{})
		fill := "INSERT INTO " + big + " SELECT x, REPEAT('x', 1000) FROM UNNEST(GENERATE_ARRAY(1, 2000)) AS x"

		e.mustQuery(t, fill, bqvRun{})
		del := e.mustQuery(t, "DELETE FROM "+big+" WHERE TRUE", bqvRun{})
		e.mustQuery(t, fill, bqvRun{})
		trunc := e.mustQuery(t, "TRUNCATE TABLE "+big, bqvRun{})
		t.Logf("DELETE processed %d, billed %d; TRUNCATE processed %d, billed %d", del.Processed, del.Billed, trunc.Processed, trunc.Billed)

		if del.Processed < 2000*1000 || del.Billed < 10*mib {
			t.Errorf("DELETE WHERE TRUE processed %d and billed %d; want the table's 2 MB, billed at the 10 MiB minimum", del.Processed, del.Billed)
		}

		if trunc.Processed != 0 || trunc.Billed != 0 {
			t.Errorf("TRUNCATE processed %d and billed %d; want 0", trunc.Processed, trunc.Billed)
		}
	})

	t.Run("BQP017: CLUSTER BY with five columns fails", func(t *testing.T) {
		sql := "CREATE TABLE " + e.table("c5") + " (a INT64, b INT64, c INT64, d INT64, e INT64) CLUSTER BY a, b, c, d, e"
		bqvExpect(t, e.run(t, sql, bqvRun{}), nil, "clustering fields", sql)
	})

	mv := func(name, body string) string {
		return "CREATE MATERIALIZED VIEW " + e.table("mv_"+name) + " AS " + body
	}
	for _, mc := range []struct{ claim, sql, wantErr string }{
		{"BQM005: CURRENT_DATE() in a materialized view fails", mv("cd", "SELECT order_date, SUM(amount) AS total, CURRENT_DATE() AS d FROM "+o+" GROUP BY order_date"), "materialized"},
		{"BQM005: RAND() in a materialized view fails", mv("rand", "SELECT order_id, RAND() AS r FROM "+o), "Non-deterministic"},
		{"BQM005: an analytic window in a materialized view fails", mv("win", "SELECT order_id, SUM(amount) OVER (PARTITION BY order_date) AS t FROM "+o), "materialized"},
		{"BQM005: ORDER BY with LIMIT in a materialized view fails", mv("lim", "SELECT order_id FROM "+o+" ORDER BY order_id LIMIT 10"), "materialized"},
		{"BQM005: a deterministic aggregate materialized view is created", mv("ok", "SELECT order_date, SUM(amount) AS total FROM "+o+" GROUP BY order_date"), ""},
		{
			"BQM005: allow_non_incremental_definition accepts an analytic window",
			"CREATE MATERIALIZED VIEW " + e.table("mv_nonincr") + " OPTIONS (allow_non_incremental_definition = TRUE, max_staleness = INTERVAL '4' HOUR) AS " +
				"SELECT order_id, ROW_NUMBER() OVER (ORDER BY order_id) AS rn FROM " + o, "",
		},
	} {
		t.Run(mc.claim, func(t *testing.T) {
			bqvExpect(t, e.run(t, mc.sql, bqvRun{}), nil, mc.wantErr, mc.sql)
		})
	}

	t.Run("BQP007: a creation_time filter reduces the bytes INFORMATION_SCHEMA.JOBS_BY_PROJECT reads", func(t *testing.T) {
		view := fmt.Sprintf("`region-%s`.INFORMATION_SCHEMA.JOBS_BY_PROJECT", strings.ToLower(e.c.location))
		full := "SELECT job_id, creation_time FROM " + view
		filtered := full + " WHERE creation_time >= TIMESTAMP_SUB(CURRENT_TIMESTAMP(), INTERVAL 1 DAY)"

		a := e.mustQuery(t, full, bqvRun{Cap: 1 << 30}).Processed
		b := e.mustQuery(t, filtered, bqvRun{Cap: 1 << 30}).Processed
		t.Logf("full %d bytes, filtered %d bytes", a, b)

		if b >= a {
			t.Errorf("the creation_time filter read %d bytes, the full query %d", b, a)
		}
	})

	t.Run("BQC004: the losing transaction of two is aborted at its UPDATE", func(t *testing.T) {
		bqvConcurrentTransactions(t, e)
	})
}

var bqvErrPos = regexp.MustCompile(`concurrent update[^\[]*\[1:(\d+)\]`)

// bqvConcurrentTransactions runs two scripts that update one row in a
// transaction, the first holding its transaction open in a loop. One must
// commit and the other fail; the position in the loser's error shows which
// statement BigQuery aborted.
func bqvConcurrentTransactions(t *testing.T, e *bqvEnv) {
	t.Helper()

	script := "DECLARE in_tx BOOL DEFAULT FALSE; DECLARE i INT64 DEFAULT 0; " +
		"BEGIN BEGIN TRANSACTION; SET in_tx = TRUE; " +
		"UPDATE " + e.table("counter") + " SET n = n + 1 WHERE id = 1; " +
		"LOOP SET i = i + 1; IF i > 40 THEN LEAVE; END IF; END LOOP; " +
		"COMMIT TRANSACTION; SET in_tx = FALSE; " +
		"EXCEPTION WHEN ERROR THEN IF in_tx THEN ROLLBACK TRANSACTION; END IF; " +
		"RAISE USING MESSAGE = CONCAT('original: ', @@error.message); END"

	var (
		wg   sync.WaitGroup
		jobs [2]*bqvJob
		errs [2]error
	)

	for i := range jobs {
		wg.Go(func() {
			if i == 1 {
				// The second script starts while the first holds its
				// transaction open.
				time.Sleep(2 * time.Second)
			}

			jobs[i], errs[i] = e.c.query(t.Context(), script, bqvRun{Cap: 50 * mib})
		})
	}

	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("script %d: %v", i, err)
		}
	}

	var failed []string
	for _, j := range jobs {
		if j.Err != "" {
			failed = append(failed, j.Err)
		}
	}

	if len(failed) != 1 {
		t.Fatalf("%d of 2 scripts failed, want exactly 1: %q", len(failed), failed)
	}

	t.Logf("loser's error: %s", failed[0])

	m := bqvErrPos.FindStringSubmatch(failed[0])
	if m == nil {
		t.Fatalf("the loser's error does not name a concurrent update with a position: %s", failed[0])
	}

	col, _ := strconv.Atoi(m[1])
	if col < 1 || col > len(script) || !strings.HasPrefix(script[col-1:], "UPDATE") {
		t.Errorf("the abort is at column %d, %q; want the UPDATE", col, script[max(col-1, 0):min(col+19, len(script))])
	}

	if got := bqvScalar(t, e, "SELECT n FROM "+e.table("counter")+" WHERE id = 1"); got != "1" {
		t.Errorf("counter is %s after one committed update, want 1", got)
	}
}
