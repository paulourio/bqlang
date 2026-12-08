//go:build bigquery_verify

package e2e_test

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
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

	bqvCheckViewPartitions(t, e)
}

func bqvCheckViewPartitions(t *testing.T, e *bqvEnv) {
	t.Helper()

	var days []string
	for i, o := range bqvDayOffsets {
		days = append(days, fmt.Sprintf("STRUCT(DATE_SUB(CURRENT_DATE(), INTERVAL %d DAY) AS d, %d AS n)", o, bqvPayloads[i]))
	}
	src := "FROM UNNEST([" + strings.Join(days, ", ") + "])"

	for _, s := range []string{
		"CREATE TABLE " + e.table("t_req_date") + " (dt DATE, payload STRING) PARTITION BY dt OPTIONS(require_partition_filter=true)",
		"INSERT INTO " + e.table("t_req_date") + " (dt, payload) SELECT d, REPEAT('x', n) " + src,
		"CREATE VIEW " + e.table("v_req_date") + " AS SELECT dt, payload FROM " + e.table("t_req_date"),
		"CREATE TABLE " + e.table("t_req_dtm") + " (dtm DATETIME, payload STRING) PARTITION BY DATE(dtm) OPTIONS(require_partition_filter=true)",
		"INSERT INTO " + e.table("t_req_dtm") + " (dtm, payload) SELECT DATETIME_ADD(DATETIME(CURRENT_DATE()), INTERVAL 12 HOUR), REPEAT('x', 1000)",
		"CREATE TABLE " + e.table("t_req_ts_hr") + " (ts TIMESTAMP, payload STRING) PARTITION BY TIMESTAMP_TRUNC(ts, HOUR) OPTIONS(require_partition_filter=true)",
		"INSERT INTO " + e.table("t_req_ts_hr") + " (ts, payload) SELECT TIMESTAMP_SUB(CURRENT_TIMESTAMP(), INTERVAL 2 HOUR), REPEAT('x', 1000)",
	} {
		e.mustQuery(t, s, bqvRun{})
	}

	t.Run("view partition: unfiltered dry run names base table and column", func(t *testing.T) {
		job := e.run(t, "SELECT * FROM "+e.table("v_req_date"), bqvRun{Dry: true})
		if job.Err == "" {
			t.Fatalf("expected unfiltered dry run over require_partition_filter view to fail")
		}

		parsed, ok := catalog.ParseRequiredPartitionFilterError(job.Err)
		if !ok {
			t.Fatalf("ParseRequiredPartitionFilterError did not match: %s", job.Err)
		}

		t.Logf("parsed table=%s columns=%v", parsed.Table.FullName(), parsed.Columns)
		if parsed.Table.Table != "t_req_date" {
			t.Errorf("error named table %q, want base table t_req_date", parsed.Table.FullName())
		}

		if !slices.Contains(parsed.Columns, "dt") {
			t.Errorf("error named columns %v, want dt", parsed.Columns)
		}
	})

	t.Run("view partition: dry run totalBytesProcessed drops past newest partition and reports referencedTables", func(t *testing.T) {
		recent := e.mustQuery(t, "SELECT * FROM "+e.table("v_req_date")+" WHERE dt >= DATE_SUB(CURRENT_DATE(), INTERVAL 30 DAY)", bqvRun{Dry: true})
		newest := e.mustQuery(t, "SELECT * FROM "+e.table("v_req_date")+" WHERE dt >= DATE_ADD(CURRENT_DATE(), INTERVAL 1 DAY)", bqvRun{Dry: true})
		pastNewest := e.mustQuery(t, "SELECT * FROM "+e.table("v_req_date")+" WHERE dt >= DATE_ADD(CURRENT_DATE(), INTERVAL 2 DAY)", bqvRun{Dry: true})
		twoYears := e.mustQuery(t, "SELECT * FROM "+e.table("v_req_date")+" WHERE dt >= DATE_ADD(CURRENT_DATE(), INTERVAL 730 DAY)", bqvRun{Dry: true})

		t.Logf("dry-run bytes: recent=%d newest=%d pastNewest=%d twoYears=%d referencedTables=%+v",
			recent.Processed, newest.Processed, pastNewest.Processed, twoYears.Processed, recent.ReferencedTables)

		if recent.Processed <= newest.Processed || newest.Processed <= pastNewest.Processed {
			t.Errorf("expected bytes to fall past newest partition: recent=%d newest=%d pastNewest=%d",
				recent.Processed, newest.Processed, pastNewest.Processed)
		}

		if pastNewest.Processed != twoYears.Processed {
			t.Errorf("past-newest dry run processed %d bytes, want equal to 2-years-ahead %d bytes",
				pastNewest.Processed, twoYears.Processed)
		}

		if len(recent.ReferencedTables) == 0 {
			t.Errorf("expected dry run with satisfying filter to report referencedTables")
		} else if !slices.ContainsFunc(recent.ReferencedTables, func(r bqvTableRef) bool { return r.TableID == "t_req_date" }) {
			t.Errorf("referencedTables = %+v, want base table t_req_date", recent.ReferencedTables)
		}
	})

	t.Run("view partition: string literals satisfy require_partition_filter", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			sql  string
		}{
			{"DATE", "SELECT * FROM " + e.table("t_req_date") + " WHERE dt >= '2026-11-30'"},
			{"DATETIME", "SELECT * FROM " + e.table("t_req_dtm") + " WHERE dtm >= '2026-11-30 11:00:00'"},
			{"hourly TIMESTAMP", "SELECT * FROM " + e.table("t_req_ts_hr") + " WHERE ts >= '2026-11-30 11:00:00'"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				e.mustQuery(t, tc.sql, bqvRun{Dry: true})
			})
		}
	})

	t.Run("view partition: DATE_ADD prunes while FORMAT_DATE stops pruning", func(t *testing.T) {
		// SELECT * holds column projection constant (payload + dt) across unfiltered and filtered runs.
		full := e.mustQuery(t, "SELECT * FROM "+e.table("t_date"), bqvRun{Dry: true}).Processed
		dateAdd := e.mustQuery(t, "SELECT * FROM "+e.table("t_date")+" WHERE DATE_ADD(dt, INTERVAL 0 DAY) = CURRENT_DATE()", bqvRun{Dry: true}).Processed
		formatDate := e.mustQuery(t, "SELECT * FROM "+e.table("t_date")+" WHERE FORMAT_DATE('%F', dt) = FORMAT_DATE('%F', CURRENT_DATE())", bqvRun{Dry: true}).Processed

		t.Logf("t_date dry-run bytes: full=%d DATE_ADD=%d FORMAT_DATE=%d", full, dateAdd, formatDate)
		if dateAdd >= full {
			t.Errorf("expected DATE_ADD(dt, INTERVAL 0 DAY) to prune: got %d bytes vs full %d", dateAdd, full)
		}

		if formatDate != full {
			t.Errorf("expected FORMAT_DATE('%%F', dt) to stop pruning: got %d bytes, want full %d", formatDate, full)
		}
	})

	t.Run("view partition: LatestPartition dry-run search against real partitions", func(t *testing.T) {
		// Create a table and view whose newest partition is 40 days old so the
		// stepped dry-run search exercises widening (15 -> 31 -> 61).
		for _, s := range []string{
			"CREATE TABLE " + e.table("t_old_date") + " (dt DATE, payload STRING) PARTITION BY dt OPTIONS(require_partition_filter=true)",
			"INSERT INTO " + e.table("t_old_date") + " (dt, payload) SELECT DATE_SUB(CURRENT_DATE(), INTERVAL 40 DAY), REPEAT('x', 4000)",
			"CREATE VIEW " + e.table("v_old_date") + " AS SELECT dt, payload FROM " + e.table("t_old_date"),
		} {
			e.mustQuery(t, s, bqvRun{})
		}

		baseline := e.mustQuery(t, "SELECT * FROM "+e.table("v_old_date")+" WHERE dt >= DATE_ADD(CURRENT_DATE(), INTERVAL 730 DAY)", bqvRun{Dry: true}).Processed
		for _, tc := range []struct {
			days     int
			wantData bool
		}{
			{15, false},
			{31, false},
			{61, true},
		} {
			sql := fmt.Sprintf("SELECT * FROM %s WHERE dt >= DATE_SUB(CURRENT_DATE(), INTERVAL %d DAY)", e.table("v_old_date"), tc.days)
			got := e.mustQuery(t, sql, bqvRun{Dry: true}).Processed
			hasData := got > baseline
			t.Logf("v_old_date window=%dd bytes=%d baseline=%d hasData=%v", tc.days, got, baseline, hasData)
			if hasData != tc.wantData {
				t.Errorf("window %dd: hasData=%v (bytes=%d, baseline=%d), want %v", tc.days, hasData, got, baseline, tc.wantData)
			}
		}

		// End-to-end Store.LatestPartition against real BigQuery (metadata + view probe +
		// baseline dry run + INFORMATION_SCHEMA.PARTITIONS via RestClient.QuerySingleCell).
		opts := bqconfig.DefaultLSPOptions()
		opts.DefaultProject = e.c.project
		opts.BigQueryAPIEnabled = true
		opts.CacheDir = t.TempDir()

		store, err := catalog.NewStore(opts)
		if err != nil {
			t.Fatalf("catalog.NewStore: %v", err)
		}
		defer func() { _ = store.Close() }()

		viewRef := catalog.TableRef{Project: e.c.project, Dataset: e.ds.ID, Table: "v_old_date"}
		res, err := store.LatestPartition(t.Context(), viewRef, catalog.LatestPartitionOptions{
			BillingProject: e.c.project,
			Location:       e.c.location,
			MaxBytesBilled: 10 * mib,
			Labels:         map[string]string{bqvLabelKey: bqvLabelValue},
			MaxWait:        30 * time.Second,
		})
		if err != nil {
			t.Fatalf("Store.LatestPartition(%s): %v", viewRef.FullName(), err)
		}

		t.Logf("Store.LatestPartition: source=%s col=%s since=%s filter=%s partID=%s",
			res.Source, res.Column, res.Since, res.FilterSQL, res.PartitionID)
		if !res.HasPartition || !res.HasData || res.Column != "dt" {
			t.Errorf("unexpected LatestPartition result: %+v", res)
		}

		if res.Source != catalog.LatestPartitionSourceInformationSchema {
			t.Errorf("source = %q, want %q when base table INFORMATION_SCHEMA is accessible",
				res.Source, catalog.LatestPartitionSourceInformationSchema)
		}
	})
}

func bqvCheckUnnestPartitionPruning(t *testing.T, e *bqvEnv) {
	t.Helper()

	var rows []string
	for i, o := range bqvDayOffsets {
		rows = append(rows, fmt.Sprintf(
			"STRUCT(DATE_SUB(CURRENT_DATE(), INTERVAL %d DAY) AS d, %d AS cid, ['a', 'b'] AS tags, [STRUCT(DATE_SUB(CURRENT_DATE(), INTERVAL %d DAY) AS dt, %d AS cid)] AS items, %d AS n)",
			o, i+1, o, i+1, bqvPayloads[i],
		))
	}
	src := "FROM UNNEST([" + strings.Join(rows, ", ") + "])"

	tOpt := e.table("t_unnest_opt")
	tReq := e.table("t_unnest_req")
	tDim := e.table("t_unnest_dim")
	todayLit := fmt.Sprintf("DATE '%s'", time.Now().UTC().Format("2006-01-02"))

	for _, s := range []string{
		"CREATE TABLE " + tOpt + " (dt DATE, cid INT64, tags ARRAY<STRING>, items ARRAY<STRUCT<dt DATE, cid INT64>>, payload STRING) PARTITION BY dt CLUSTER BY cid",
		"INSERT INTO " + tOpt + " (dt, cid, tags, items, payload) SELECT d, cid, tags, items, REPEAT('x', n) " + src,
		"CREATE TABLE " + tReq + " (dt DATE, cid INT64, tags ARRAY<STRING>, items ARRAY<STRUCT<dt DATE, cid INT64>>, payload STRING) PARTITION BY dt CLUSTER BY cid OPTIONS(require_partition_filter=true)",
		"INSERT INTO " + tReq + " (dt, cid, tags, items, payload) SELECT d, cid, tags, items, REPEAT('x', n) " + src,
		"CREATE TABLE " + tDim + " (cid INT64, dim_dt DATE, label STRING)",
		"INSERT INTO " + tDim + " (cid, dim_dt, label) VALUES (1, CURRENT_DATE(), 'one'), (2, CURRENT_DATE(), 'two')",
	} {
		e.mustQuery(t, s, bqvRun{})
	}

	fullOpt := e.mustQuery(t, "SELECT payload FROM "+tOpt, bqvRun{}).Processed
	t.Logf("t_unnest_opt full scan bytes=%d", fullOpt)

	cases := []struct {
		name      string
		queryFmt  string
		wantReqOK *bool
		wantPrune *bool
		maxBytes  int64
	}{
		{"comma_unnest_correlated_where_unqual", "SELECT payload, tag FROM %s, UNNEST(tags) AS tag WHERE dt = CURRENT_DATE()", new(true), new(true), 0},
		{"left_join_unnest_correlated_where_unqual", "SELECT payload, tag FROM %s LEFT JOIN UNNEST(tags) AS tag WHERE dt = CURRENT_DATE()", new(true), new(true), 0},
		{"cross_join_unnest_correlated_where", "SELECT t.payload, tag FROM %s AS t CROSS JOIN UNNEST(t.tags) AS tag WHERE t.dt = CURRENT_DATE()", new(true), new(true), 0},
		{"inner_join_unnest_correlated_on_const", "SELECT t.payload, tag FROM %s AS t JOIN UNNEST(t.tags) AS tag ON t.dt = CURRENT_DATE()", new(false), new(false), 0},
		{"inner_join_unnest_correlated_on_lit", "SELECT t.payload, tag FROM %s AS t JOIN UNNEST(t.tags) AS tag ON t.dt = " + todayLit, new(false), new(false), 0},
		{"left_join_unnest_correlated_on_const", "SELECT t.payload, tag FROM %s AS t LEFT JOIN UNNEST(t.tags) AS tag ON t.dt = CURRENT_DATE()", new(false), new(false), 0},
		{"comma_unnest_global_where", "SELECT t.payload, d FROM %s AS t, UNNEST([CURRENT_DATE()]) AS d WHERE t.dt = d", new(false), new(false), 0},
		{"cross_join_unnest_global_where", "SELECT t.payload, d FROM %s AS t CROSS JOIN UNNEST([CURRENT_DATE()]) AS d WHERE t.dt = d", new(false), new(false), 0},
		{"cross_join_unnest_global_lit_where", "SELECT t.payload, d FROM %s AS t CROSS JOIN UNNEST([" + todayLit + "]) AS d WHERE t.dt = d", new(false), new(false), 0},
		{"inner_join_unnest_global_on", "SELECT t.payload, d FROM %s AS t JOIN UNNEST([CURRENT_DATE()]) AS d ON t.dt = d", new(false), new(false), 0},
		{"unnest_lhs_inner_join_table_on", "SELECT t.payload, d FROM UNNEST([CURRENT_DATE()]) AS d JOIN %s AS t ON t.dt = d", new(false), new(false), 0},
		{"unnest_lhs_inner_join_table_lit_on", "SELECT t.payload, d FROM UNNEST([" + todayLit + "]) AS d JOIN %s AS t ON t.dt = d", new(false), new(false), 0},
		{"inner_join_unnest_global_using", "SELECT t.payload FROM %s AS t JOIN UNNEST([STRUCT(CURRENT_DATE() AS dt)]) USING (dt)", new(false), new(false), 0},
		{"left_join_unnest_global_on", "SELECT t.payload, d FROM %s AS t LEFT JOIN UNNEST([CURRENT_DATE()]) AS d ON t.dt = d", new(false), new(false), 0},
		{"in_unnest_scalar", "SELECT payload FROM %s WHERE dt IN UNNEST([CURRENT_DATE()])", new(true), new(true), 0},
		{"in_unnest_tuple", "SELECT payload FROM %s WHERE (dt, cid) IN UNNEST([STRUCT(CURRENT_DATE(), 2)])", new(false), new(false), 0},
		{"exists_unnest_correlated", "SELECT t.payload FROM %s AS t WHERE EXISTS (SELECT 1 FROM UNNEST([CURRENT_DATE()]) AS d WHERE t.dt = d)", new(false), new(false), 0},
		{"same_table_unnest_item_on", "SELECT t.payload FROM %s AS t JOIN UNNEST(t.items) AS item ON t.dt = item.dt", new(false), new(false), 0},
		{"same_table_unnest_item_where", "SELECT t.payload FROM %s AS t CROSS JOIN UNNEST(t.items) AS item WHERE t.dt = item.dt", new(false), new(false), 0},
		{"join_other_table_where_unqual", "SELECT t.payload, d.label FROM %s AS t JOIN " + tDim + " AS d ON t.cid = d.cid WHERE dt = CURRENT_DATE()", new(true), new(true), 30 * mib},
		{"join_other_table_on_part_col", "SELECT t.payload, d.label FROM %s AS t JOIN " + tDim + " AS d ON t.dt = d.dim_dt", new(false), new(false), 30 * mib},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reqJob := e.run(t, fmt.Sprintf(tc.queryFmt, tReq), bqvRun{Dry: true})
			dryOpt := e.mustQuery(t, fmt.Sprintf(tc.queryFmt, tOpt), bqvRun{Dry: true})
			runOpt := e.mustQuery(t, fmt.Sprintf(tc.queryFmt, tOpt), bqvRun{Cap: tc.maxBytes})

			reqOK := reqJob.Err == ""
			dryPruned := dryOpt.Processed < fullOpt
			runPruned := runOpt.Processed < fullOpt

			t.Logf("%-42s req_part_ok=%-5v dry_pruned=%-5v(dry=%d) run_pruned=%-5v(run=%d) full=%d",
				tc.name, reqOK, dryPruned, dryOpt.Processed, runPruned, runOpt.Processed, fullOpt)

			if tc.wantReqOK != nil && reqOK != *tc.wantReqOK {
				t.Errorf("%s: require_partition_filter ok=%v (err=%q), want %v", tc.name, reqOK, reqJob.Err, *tc.wantReqOK)
			}
			if tc.wantPrune != nil && runPruned != *tc.wantPrune {
				t.Errorf("%s: run_pruned=%v (run=%d, full=%d), want %v", tc.name, runPruned, runOpt.Processed, fullOpt, *tc.wantPrune)
			}
		})
	}
}
