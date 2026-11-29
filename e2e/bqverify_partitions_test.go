//go:build bigquery_verify

package e2e_test

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// The partition-filter checks hold one row per partition, dated relative to
// BigQuery's CURRENT_DATE(). Row i has a payload of 1000 * 2^i bytes, so the
// bytes a real job reads identify the set of partitions it scanned. They
// check the filters bqpls' inline completion writes (lsp/PROTOCOL.md §3.6).
var (
	bqvDayOffsets = []int{-1, 0, 1, 10, 40, 400} // days before CURRENT_DATE(); -1 is tomorrow
	bqvPayloads   = func() []int {
		out := make([]int, len(bqvDayOffsets))
		for i := range out {
			out[i] = 1000 << i
		}

		return out
	}()
)

func bqvPartitionTables(t *testing.T, e *bqvEnv) {
	t.Helper()

	var days []string
	for i, o := range bqvDayOffsets {
		days = append(days, fmt.Sprintf("STRUCT(DATE_SUB(CURRENT_DATE(), INTERVAL %d DAY) AS d, %d AS n)", o, bqvPayloads[i]))
	}

	src := "FROM UNNEST([" + strings.Join(days, ", ") + "])"
	for _, s := range []string{
		"CREATE TABLE " + e.table("t_date") + " (dt DATE, payload STRING) PARTITION BY dt",
		"INSERT INTO " + e.table("t_date") + " (dt, payload) SELECT d, REPEAT('x', n) " + src,
		"CREATE TABLE " + e.table("t_ts") + " (ts TIMESTAMP, payload STRING) PARTITION BY DATE(ts)",
		// 12:00 UTC, the middle of each UTC day.
		"INSERT INTO " + e.table("t_ts") + " (ts, payload) SELECT TIMESTAMP_ADD(TIMESTAMP(d), INTERVAL 12 HOUR), REPEAT('x', n) " + src,
		"CREATE TABLE " + e.table("t_dtm") + " (dtm DATETIME, payload STRING) PARTITION BY DATE(dtm)",
		"INSERT INTO " + e.table("t_dtm") + " (dtm, payload) SELECT DATETIME_ADD(DATETIME(d), INTERVAL 12 HOUR), REPEAT('x', n) " + src,
		"CREATE TABLE " + e.table("t_ing") + " (payload STRING) PARTITION BY _PARTITIONDATE",
		"INSERT INTO " + e.table("t_ing") + " (_PARTITIONTIME, payload) SELECT TIMESTAMP(d), REPEAT('x', n) " + src,
		"CREATE TABLE " + e.table("t_mon") + " (dt DATE, payload STRING) PARTITION BY DATE_TRUNC(dt, MONTH)",
		"INSERT INTO " + e.table("t_mon") + " (dt, payload) SELECT d, REPEAT('x', n) " + src,
		"CREATE TABLE " + e.table("t_yr") + " (dt DATE, payload STRING) PARTITION BY DATE_TRUNC(dt, YEAR)",
		"INSERT INTO " + e.table("t_yr") + " (dt, payload) SELECT d, REPEAT('x', n) " + src,
	} {
		e.mustQuery(t, s, bqvRun{})
	}
}

// bqvRowSet maps each result row's payload length back to its row index.
func bqvRowSet(t *testing.T, job *bqvJob, col string) map[int]string {
	t.Helper()

	out := map[int]string{}
	for _, r := range job.Rows {
		s, _ := r["n"].(string)
		n, _ := strconv.Atoi(s)

		i := slices.Index(bqvPayloads, n)
		if i < 0 {
			t.Fatalf("unexpected payload length %q", s)
		}

		v, _ := r[col].(string)
		out[i] = v
	}

	return out
}

// bqvDecodeRead returns the row sets whose bytes equal observed: each read
// row adds its payload (length plus 2) and, when the filter column is read,
// colBytes.
func bqvDecodeRead(observed int64, colBytes int) [][]int {
	var hits [][]int

	n := len(bqvPayloads)
	for mask := range 1 << n {
		for _, extra := range []int{0, colBytes} {
			var sum int64

			var set []int
			for i := range n {
				if mask&(1<<i) != 0 {
					sum += int64(bqvPayloads[i] + 2 + extra)
					set = append(set, i)
				}
			}

			if sum == observed && !slices.ContainsFunc(hits, func(h []int) bool { return slices.Equal(h, set) }) {
				hits = append(hits, set)
			}
		}
	}

	return hits
}

func bqvDays(set []int) []int {
	out := make([]int, len(set))
	for i, r := range set {
		out[i] = bqvDayOffsets[r]
	}

	slices.Sort(out)

	return out
}

func bqvCheckPartitionFilters(t *testing.T, e *bqvEnv) {
	t.Helper()

	bqvPartitionTables(t, e)

	keys := map[string]string{
		"t_date": "CAST(dt AS STRING)", "t_ts": "CAST(DATE(ts) AS STRING)", "t_dtm": "CAST(DATE(dtm) AS STRING)",
		"t_ing": "CAST(_PARTITIONDATE AS STRING)", "t_mon": "CAST(DATE_TRUNC(dt, MONTH) AS STRING)", "t_yr": "CAST(DATE_TRUNC(dt, YEAR) AS STRING)",
	}

	today, yday, week := "CURRENT_DATE()", "DATE_SUB(CURRENT_DATE(), INTERVAL 1 DAY)", "DATE_SUB(CURRENT_DATE(), INTERVAL 7 DAY)"
	for _, pc := range []struct {
		label, table, predicate string
		colBytes                int
		// tz marks a predicate in another time zone than the UTC
		// partitions, which may read one extra partition.
		tz bool
	}{
		{"DATE: dt = CURRENT_DATE()", "t_date", "dt = " + today, 8, false},
		{"DATE: dt = CURRENT_DATE('UTC')", "t_date", "dt = CURRENT_DATE('UTC')", 8, false},
		{"DATE: yesterday", "t_date", "dt = " + yday, 8, false},
		{"DATE: last 7 days", "t_date", "dt >= " + week, 8, false},
		{"TIMESTAMP: DATE(ts) = CURRENT_DATE()", "t_ts", "DATE(ts) = " + today, 8, false},
		{"TIMESTAMP: DATE(ts, 'UTC') = CURRENT_DATE('UTC')", "t_ts", "DATE(ts, 'UTC') = CURRENT_DATE('UTC')", 8, false},
		{"TIMESTAMP: yesterday", "t_ts", "DATE(ts) = " + yday, 8, false},
		{"TIMESTAMP: last 7 days", "t_ts", "DATE(ts) >= " + week, 8, false},
		{"TIMESTAMP: America/Sao_Paulo day", "t_ts", "DATE(ts, 'America/Sao_Paulo') = CURRENT_DATE('America/Sao_Paulo')", 8, true},
		{"DATETIME: DATE(dtm) = CURRENT_DATE()", "t_dtm", "DATE(dtm) = " + today, 8, false},
		{"ingestion time: _PARTITIONDATE = CURRENT_DATE()", "t_ing", "_PARTITIONDATE = " + today, 0, false},
		{"MONTH: dt >= DATE_TRUNC(CURRENT_DATE(), MONTH)", "t_mon", "dt >= DATE_TRUNC(CURRENT_DATE(), MONTH)", 8, false},
		{"YEAR: dt >= DATE_TRUNC(CURRENT_DATE(), YEAR)", "t_yr", "dt >= DATE_TRUNC(CURRENT_DATE(), YEAR)", 8, false},
	} {
		t.Run("partition filter: "+pc.label, func(t *testing.T) {
			tbl := e.table(pc.table)
			parts := bqvRowSet(t, e.mustQuery(t, "SELECT LENGTH(payload) AS n, "+keys[pc.table]+" AS k FROM "+tbl, bqvRun{}), "k")
			match := bqvRowSet(t, e.mustQuery(t, "SELECT LENGTH(payload) AS n FROM "+tbl+" WHERE "+pc.predicate, bqvRun{}), "")

			var needed []int
			for i := range bqvPayloads {
				for m := range match {
					if parts[i] == parts[m] {
						needed = append(needed, i)

						break
					}
				}
			}

			observed := e.mustQuery(t, "SELECT payload FROM "+tbl+" WHERE "+pc.predicate, bqvRun{}).Processed

			sets := bqvDecodeRead(observed, pc.colBytes)
			if len(sets) != 1 {
				t.Fatalf("%d bytes match %d row sets, want 1", observed, len(sets))
			}

			read := sets[0]
			t.Logf("read days ago %v, needed %v (%d bytes)", bqvDays(read), bqvDays(needed), observed)

			for _, n := range needed {
				if !slices.Contains(read, n) {
					t.Fatalf("a partition with matching rows was not read: read %v, needed %v", bqvDays(read), bqvDays(needed))
				}
			}

			switch {
			case !pc.tz && len(read) != len(needed):
				t.Errorf("read %v, want exactly the partitions with matching rows %v", bqvDays(read), bqvDays(needed))
			case pc.tz && len(read) > len(needed)+1:
				t.Errorf("read %v, want the partitions with matching rows %v and at most one more", bqvDays(read), bqvDays(needed))
			}
		})
	}
}
