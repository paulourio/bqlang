//go:build bigquery_verify

package e2e_test

import (
	"fmt"
	"math"
	"strconv"
	"testing"
)

// bqvClusterRows generates 2,000,000 rows from literals, about 1 GB with
// the padding, so a clustered table spans many storage blocks.
const bqvClusterRows = `SELECT id, MOD(id * 7919, 100000) AS customer_id, MOD(id, 10) AS region,
       CONCAT('p', CAST(MOD(id * 104729, 1000) AS STRING)) AS page, MOD(id, 2) = 0 AS is_active,
       id AS k, REPEAT('x', 500) AS pad
  FROM (SELECT a * 1000 + b AS id FROM UNNEST(GENERATE_ARRAY(0, 1999)) AS a, UNNEST(GENERATE_ARRAY(0, 999)) AS b)`

func bqvClusterTables(t *testing.T, e *bqvEnv) {
	t.Helper()

	for name, cluster := range map[string]string{
		"clu_customer": "customer_id, page",
		"clu_region":   "region, page",
		"clu_bool":     "is_active, customer_id",
		"clu_bool_2nd": "customer_id, is_active",
	} {
		e.mustQuery(t, "CREATE TABLE "+e.table(name)+" CLUSTER BY "+cluster+" AS "+bqvClusterRows, bqvRun{Cap: 100 * mib})
	}
}

// bqvReadFraction runs a filtered query and its unfiltered twin over the
// same columns and returns the filtered one's share of the bytes.
func bqvReadFraction(t *testing.T, e *bqvEnv, table, cols, filter string) float64 {
	t.Helper()

	base := "SELECT " + cols + " FROM " + e.table(table)
	full := e.mustQuery(t, base, bqvRun{Cap: 100 * mib}).Processed
	part := e.mustQuery(t, base+" WHERE "+filter, bqvRun{Cap: 100 * mib}).Processed

	if full == 0 {
		t.Fatalf("the unfiltered query read 0 bytes")
	}

	f := float64(part) / float64(full)
	t.Logf("%s WHERE %s: %d of %d bytes (%.3f)", table, filter, part, full, f)

	return f
}

func bqvCheckClaims(t *testing.T, e *bqvEnv) {
	t.Helper()

	bqvClusterTables(t, e)

	t.Run("BQP003: a filter on the leading cluster column skips blocks", func(t *testing.T) {
		if f := bqvReadFraction(t, e, "clu_customer", "SUM(k), MAX(customer_id)", "customer_id = 4242"); f > 0.5 {
			t.Errorf("read %.3f of the table, want well under half", f)
		}
	})

	t.Run("BQP003: a filter on a later cluster column alone reads every block", func(t *testing.T) {
		if f := bqvReadFraction(t, e, "clu_customer", "SUM(k), MAX(page)", "page = 'p42'"); f < 0.95 {
			t.Errorf("read %.3f of the table, want all of it", f)
		}
	})

	t.Run("BQP003: a filter on a later cluster column behind a low-cardinality leading one skips few blocks", func(t *testing.T) {
		// Behind 10 leading values, each value's run spans several blocks
		// sorted by the second column, so a few blocks are skipped: about
		// 5% on 2026-11-29.
		if f := bqvReadFraction(t, e, "clu_region", "SUM(k), MAX(page)", "page = 'p42'"); f < 0.85 {
			t.Errorf("read %.3f of the table, want most of it", f)
		}
	})

	t.Run("BQP017: a filter on a leading BOOL cluster column skips at most half", func(t *testing.T) {
		if f := bqvReadFraction(t, e, "clu_bool", "SUM(k), LOGICAL_OR(is_active)", "is_active"); f < 0.4 || f > 0.6 {
			t.Errorf("read %.3f of the table, want about half", f)
		}
	})

	t.Run("BQP017: a leading BOOL weakens pruning on the next cluster column", func(t *testing.T) {
		behind := bqvReadFraction(t, e, "clu_bool", "SUM(k), MAX(customer_id)", "customer_id = 4242")
		leading := bqvReadFraction(t, e, "clu_bool_2nd", "SUM(k), MAX(customer_id)", "customer_id = 4242")

		if behind <= leading {
			t.Errorf("behind a BOOL the filter read %.3f, as the leading column %.3f; want more behind the BOOL", behind, leading)
		}
	})

	for _, distinct := range []int{100_000, 1_000_000, 5_000_000} {
		t.Run(fmt.Sprintf("BQP013: APPROX_COUNT_DISTINCT is within about 1%% at %d distinct values", distinct), func(t *testing.T) {
			sql := fmt.Sprintf(`SELECT COUNT(DISTINCT v) AS exact, APPROX_COUNT_DISTINCT(v) AS approx
  FROM (SELECT MOD((a * 3000 + b) * 2654435761, %d) AS v
          FROM UNNEST(GENERATE_ARRAY(0, 2999)) AS a, UNNEST(GENERATE_ARRAY(0, 2999)) AS b)`, distinct)

			job := e.mustQuery(t, sql, bqvRun{Cap: 1})
			exact, _ := strconv.ParseFloat(job.Rows[0]["exact"].(string), 64)
			approx, _ := strconv.ParseFloat(job.Rows[0]["approx"].(string), 64)
			rel := math.Abs(approx-exact) / exact
			t.Logf("exact %.0f, approximate %.0f, relative error %.4f", exact, approx, rel)

			if rel > 0.02 {
				t.Errorf("relative error %.4f, want about 1%% or less", rel)
			}
		})
	}

	t.Run("BQP008/BQM003: a non-deterministic CTE referenced twice is evaluated twice", func(t *testing.T) {
		job := e.mustQuery(t, "WITH c AS (SELECT RAND() AS r) SELECT (SELECT r FROM c) = (SELECT r FROM c) AS same", bqvRun{Cap: 1})
		if got := job.Rows[0]["same"]; got != "false" {
			t.Errorf("same = %v, want false: the two references saw one evaluation", got)
		}
	})

	t.Run("BQP008: on-demand pricing bills a CTE's table once, however often the CTE is referenced", func(t *testing.T) {
		cte := "WITH c AS (SELECT customer_id, SUM(k) AS s FROM " + e.table("clu_customer") + " GROUP BY customer_id) "
		once := e.mustQuery(t, cte+"SELECT COUNT(*) AS n FROM c", bqvRun{Cap: 100 * mib}).Processed
		twice := e.mustQuery(t, cte+"SELECT COUNT(*) AS n FROM c AS a JOIN c AS b USING (customer_id)", bqvRun{Cap: 200 * mib}).Processed
		t.Logf("one reference %d bytes, two references %d bytes", once, twice)

		if twice != once {
			t.Errorf("two references read %d bytes, one %d; want the same", twice, once)
		}
	})
}
