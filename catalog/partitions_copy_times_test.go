package catalog

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	copyT1Ref     = TableRef{Project: "corp-prod", Dataset: "ds_a", Table: "t1"}
	copyHiddenRef = TableRef{Project: "other", Dataset: "private", Table: "hidden"}
)

func testPartitionsCopy() *PartitionsCopy {
	return &PartitionsCopy{
		Table:          TableRef{Project: "meta-proj", Dataset: "meta_ds", Table: "partitions"},
		Location:       "US",
		ProjectColumn:  "project_id",
		DatasetColumn:  "dataset_id",
		TableColumn:    "table_id",
		TimeColumn:     "updated_at",
		TimeType:       "TIMESTAMP",
		MaxBytesBilled: 5 << 30,
	}
}

func copyRequest() ObjectTimesRequest {
	return ObjectTimesRequest{PartitionsCopy: testPartitionsCopy()}
}

func storedTableTimes(t *testing.T, s *Store) map[string]int64 {
	t.Helper()

	db := openRawCacheDB(t, s.opts.CacheDir)
	rows, err := db.QueryContext(t.Context(), `SELECT project_lower || '.' || dataset_lower || '.' || table_lower, modified_ns FROM stored_table_times`)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()

	out := map[string]int64{}
	for rows.Next() {
		var (
			k  string
			ns int64
		)
		require.NoError(t, rows.Scan(&k, &ns))
		out[k] = ns
	}
	require.NoError(t, rows.Err())

	return out
}

func TestPartitionsCopyTimesApply(t *testing.T) {
	t.Parallel()

	f := newTimesFake(t)
	f.set(func(f *timesFake) {
		f.copyRows = []copyFakeRow{{copyT1Ref, timesRecent}, {copyHiddenRef, timesRecent.Add(-time.Minute)}}
	})
	clock := newTimesClock()
	s := defaultTimesStore(t, f, clock)

	out, err := s.RefreshObjectTimes(t.Context(), copyRequest())
	require.NoError(t, err)
	assert.True(t, out.CopyQueried)
	assert.Equal(t, 2, out.CopyRows)

	reqs := f.queries(viewCopy)
	require.Len(t, reqs, 1)
	assert.Equal(t, "5368709120", reqs[0].MaximumBytesBilled)
	assert.Equal(t, "US", reqs[0].Location)
	assert.Contains(t, reqs[0].Query, "FROM `meta-proj`.`meta_ds`.`partitions`")

	assert.Equal(t, map[string]int64{
		"corp-prod.ds_a.t1":    timeNS(timesRecent),
		"other.private.hidden": timeNS(timesRecent.Add(-time.Minute)),
	}, storedTableTimes(t, s), "rows for tables the cache never listed are kept")

	assert.Contains(t, lastHourIDs(s, clock), "table:t1")
	hits := s.SearchCached(SearchRequest{Predicate: SearchPredicate{Leaf: TextFilter{Must: []string{"t1"}}, Window: TimeWindow{Since: clock.now().Add(-time.Hour)}}, Limit: 10}).Hits
	h, ok := findHit(hits, SearchKindTable, "t1")
	require.True(t, ok)
	assert.Equal(t, timesRecent.Truncate(time.Millisecond), h.ModifiedTime)
	assert.Empty(t, s.CatalogIndexStatus().ObjectTimes.CopyError)
}

func TestPartitionsCopyNoNewerRowsWritesNothing(t *testing.T) {
	t.Parallel()

	f := newTimesFake(t)
	f.set(func(f *timesFake) { f.copyRows = []copyFakeRow{{copyT1Ref, timesRecent}} })
	clock := newTimesClock()
	s := defaultTimesStore(t, f, clock)

	_, err := s.RefreshObjectTimes(t.Context(), copyRequest())
	require.NoError(t, err)

	sentinel := timeNS(timesNow.Add(-5 * time.Hour))
	db := openRawCacheDB(t, s.opts.CacheDir)
	_, err = db.ExecContext(t.Context(), `UPDATE stored_table_times SET modified_ns = ?`, sentinel)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `UPDATE table_list_entry_cache SET modified_ns = ? WHERE table_lower = 't1'`, sentinel)
	require.NoError(t, err)

	f.set(func(f *timesFake) { f.copyRows = nil })
	clock.advance(24*time.Hour + time.Second)
	out, err := s.RefreshObjectTimes(t.Context(), copyRequest())
	require.NoError(t, err)
	reqs := f.queries(viewCopy)
	require.Len(t, reqs, 2)
	assert.Equal(t, timesRecent.Add(-copyWatermarkSlack).UnixMicro(), paramValue(reqs[1], "w"), "@w is the last max minus a day")
	assert.Zero(t, out.CopyRows)
	assert.Equal(t, map[string]int64{"corp-prod.ds_a.t1": sentinel}, storedTableTimes(t, s))
	assert.Equal(t, sentinel, storedEntryTimes(t, s, "ds_a", "t1").modified)
}

func TestPartitionsCopyCappedResumes(t *testing.T) {
	t.Parallel()

	refs := []TableRef{
		{Project: "corp-prod", Dataset: "ds_a", Table: "c1"},
		{Project: "corp-prod", Dataset: "ds_a", Table: "c2"},
		{Project: "corp-prod", Dataset: "ds_a", Table: "c3"},
	}

	for _, tc := range []struct {
		maxRows, runs int
	}{{2, 2}, {3, 1}} {
		f := newTimesFake(t)
		f.set(func(f *timesFake) {
			for i, ref := range refs {
				f.copyRows = append(f.copyRows, copyFakeRow{ref, timesNow.Add(-time.Duration(3-i) * time.Hour)})
			}
		})
		clock := newTimesClock()
		s := timesStore(t, f, clock, timesStoreOpts{cacheDir: t.TempDir(), useIS: true, maxRows: tc.maxRows})

		for i := range tc.runs {
			out, err := s.RefreshObjectTimes(t.Context(), copyRequest())
			require.NoError(t, err)
			assert.Equal(t, i < tc.runs-1, out.Capped, "cap %d run %d", tc.maxRows, i)
			clock.advance(24*time.Hour + time.Second)
		}
		assert.Len(t, storedTableTimes(t, s), 3, "cap %d", tc.maxRows)
	}
}

func TestPartitionsCopyLatestWins(t *testing.T) {
	t.Parallel()

	early, late := timesNow.Add(-3*time.Hour), timesNow.Add(-time.Hour)

	for _, tc := range []struct {
		name          string
		storage, copy time.Time
	}{
		{"copy older than TABLE_STORAGE", late, early},
		{"copy newer than TABLE_STORAGE", early, late},
	} {
		f := newTimesFake(t)
		f.set(func(f *timesFake) {
			f.storage = []timesFakeRow{{ds: "ds_a", tbl: "t1", created: timesOld, modified: tc.storage}}
			f.copyRows = []copyFakeRow{{copyT1Ref, tc.copy}}
		})
		s := defaultTimesStore(t, f, newTimesClock())

		_, err := s.RefreshObjectTimes(t.Context(), copyRequest())
		require.NoError(t, err)
		assert.Equal(t, timeNS(late), storedEntryTimes(t, s, "ds_a", "t1").modified, tc.name)
	}

	// tables.get after an older copy time keeps the later one too.
	f := newTimesFake(t)
	f.set(func(f *timesFake) { f.copyRows = []copyFakeRow{{copyT1Ref, early}} })
	s := defaultTimesStore(t, f, newTimesClock())
	s.disk.putTable(&TableMeta{Ref: copyT1Ref, Type: TableTypeTable, CreationTime: FlexInt64(timesOld.UnixMilli()), LastModifiedTime: FlexInt64(late.UnixMilli())}, timesNow)
	_, err := s.RefreshObjectTimes(t.Context(), copyRequest())
	require.NoError(t, err)
	db := openRawCacheDB(t, s.opts.CacheDir)
	got := readRowTimes(t, db, `SELECT creation_ns, modified_ns FROM table_cache WHERE table_lower = 't1'`)
	assert.Equal(t, timeNS(late), got.modified)
}

func TestPartitionsCopyLaterListing(t *testing.T) {
	t.Parallel()

	f := newTimesFake(t)
	ref := TableRef{Project: "corp-prod", Dataset: "ds_a", Table: "t9"}
	f.set(func(f *timesFake) { f.copyRows = []copyFakeRow{{ref, timesRecent}} })
	s := defaultTimesStore(t, f, newTimesClock())

	_, err := s.RefreshObjectTimes(t.Context(), copyRequest())
	require.NoError(t, err)

	s.PutTableList("corp-prod", "ds_a", []TableSummary{
		{Ref: copyT1Ref, CreationTime: timesOld},
		{Ref: ref, CreationTime: timesOld},
	})
	assert.Equal(t, timeNS(timesRecent), storedEntryTimes(t, s, "ds_a", "t9").modified, "a later listing picks up the stored copy time")
	assert.Zero(t, storedEntryTimes(t, s, "ds_a", "t1").modified, "control: a table the copy never named")
}

func TestPartitionsCopyTypesAndValidation(t *testing.T) {
	t.Parallel()

	base := *testPartitionsCopy()

	ts := buildPartitionsCopyTimesSQL(base, 10, false)
	assert.Contains(t, ts, "WHERE `updated_at` > TIMESTAMP_MICROS(@w)")
	assert.Contains(t, ts, "UNIX_MICROS(MAX(TIMESTAMP(`updated_at`)))")
	assert.Contains(t, ts, "LIMIT 11")
	assert.NotContains(t, ts, "\n    AND ", "no partition filter without a partition column")

	dt := base
	dt.TimeType = "DATETIME"
	assert.Contains(t, buildPartitionsCopyTimesSQL(dt, 10, false), "`updated_at` > DATETIME(TIMESTAMP_MICROS(@w))")

	d := base
	d.TimeColumn, d.TimeType = "last_modified_date", "DATE"
	d.PartitionColumn, d.PartitionType = "updated_at", "TIMESTAMP"
	sqlText := buildPartitionsCopyTimesSQL(d, 10, false)
	assert.Contains(t, sqlText, "`last_modified_date` >= DATE(TIMESTAMP_MICROS(@w))")
	assert.Contains(t, sqlText, "\n    AND `updated_at` > TIMESTAMP_MICROS(@w)", "the partition column prunes partitions")

	same := base
	same.PartitionColumn, same.PartitionType = "updated_at", "TIMESTAMP"
	assert.NotContains(t, buildPartitionsCopyTimesSQL(same, 10, false), "\n    AND ", "no second filter on the time column itself")

	for name, mutate := range map[string]func(c *PartitionsCopy){
		"column name":    func(c *PartitionsCopy) { c.TableColumn = "table id; --" },
		"time type":      func(c *PartitionsCopy) { c.TimeType = "STRING" },
		"partition type": func(c *PartitionsCopy) { c.PartitionColumn, c.PartitionType = "p", "INT64" },
		"table ref":      func(c *PartitionsCopy) { c.Table.Dataset = "" },
		"location":       func(c *PartitionsCopy) { c.Location = "us east" },
	} {
		f := newTimesFake(t)
		s := defaultTimesStore(t, f, newTimesClock())
		bad := base
		mutate(&bad)

		_, err := s.RefreshObjectTimes(t.Context(), ObjectTimesRequest{PartitionsCopy: &bad})
		require.NoError(t, err, name)
		assert.Empty(t, f.queries(viewCopy), name)
		assert.NotEmpty(t, s.CatalogIndexStatus().ObjectTimes.CopyError, name)
		assert.Len(t, f.queries(viewSchemata), 1, "%s: the INFORMATION_SCHEMA part still runs", name)
	}
}

func TestPartitionsCopyErrors(t *testing.T) {
	t.Parallel()

	t.Run("refusal", func(t *testing.T) {
		t.Parallel()

		f := newTimesFake(t)
		f.set(func(f *timesFake) { f.status[viewCopy], f.reason[viewCopy] = http.StatusForbidden, "accessDenied" })
		clock := newTimesClock()
		s := defaultTimesStore(t, f, clock)

		_, err := s.RefreshObjectTimes(t.Context(), copyRequest())
		require.NoError(t, err)
		st := s.CatalogIndexStatus()
		assert.Contains(t, st.ObjectTimes.CopyError, "PARTITIONS copy meta-proj.meta_ds.partitions")
		assert.Equal(t, clock.now(), st.ObjectTimes.CopyErrorAt)
		assert.Empty(t, st.LastError)

		clock.advance(time.Hour)
		_, err = s.RefreshObjectTimes(t.Context(), copyRequest())
		require.NoError(t, err)
		assert.Len(t, f.queries(viewCopy), 1, "no retry within the day")

		// A success clears the error.
		f.set(func(f *timesFake) { f.status[viewCopy] = 0 })
		clock.advance(24 * time.Hour)
		_, err = s.RefreshObjectTimes(t.Context(), copyRequest())
		require.NoError(t, err)
		assert.Empty(t, s.CatalogIndexStatus().ObjectTimes.CopyError)
	})

	t.Run("server error", func(t *testing.T) {
		t.Parallel()

		f := newTimesFake(t)
		f.set(func(f *timesFake) {
			f.status[viewCopy], f.reason[viewCopy] = http.StatusInternalServerError, "backendError"
		})
		s := defaultTimesStore(t, f, newTimesClock())

		_, err := s.RefreshObjectTimes(t.Context(), copyRequest())
		require.NoError(t, err)
		st := s.CatalogIndexStatus()
		assert.NotEmpty(t, st.ObjectTimes.CopyError)
		assert.Equal(t, "PARTITIONS copy meta-proj.meta_ds.partitions", st.LastErrorScope)

		_, err = s.RefreshObjectTimes(t.Context(), copyRequest())
		require.NoError(t, err)
		assert.Len(t, f.queries(viewCopy), 2, "retried on the next call")
	})

	t.Run("runs with INFORMATION_SCHEMA off", func(t *testing.T) {
		t.Parallel()

		f := newTimesFake(t)
		f.set(func(f *timesFake) { f.copyRows = []copyFakeRow{{copyT1Ref, timesRecent}} })
		s := timesStore(t, f, newTimesClock(), timesStoreOpts{cacheDir: t.TempDir(), useIS: false})

		out, err := s.RefreshObjectTimes(t.Context(), copyRequest())
		require.NoError(t, err)
		assert.Equal(t, 1, out.CopyRows)
		assert.Zero(t, out.Pairs)
		assert.Empty(t, f.queries(viewSchemata), "the INFORMATION_SCHEMA part stays off")

		_, err = s.RefreshObjectTimes(t.Context(), ObjectTimesRequest{})
		require.ErrorIs(t, err, ErrObjectTimesUnavailable, "control: without a copy nothing can run")
	})
}

func TestExternalTableTimesCap(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		rows    int
		evicted bool
	}{{3, false}, {4, true}} {
		f := newTimesFake(t)
		f.set(func(f *timesFake) {
			for i := range tc.rows {
				f.copyRows = append(f.copyRows, copyFakeRow{
					TableRef{Project: "p", Dataset: "d", Table: string(rune('a' + i))},
					timesNow.Add(-time.Duration(tc.rows-i) * time.Hour),
				})
			}
		})
		logs := &safeLogBuffer{}
		s := timesStore(t, f, newTimesClock(), timesStoreOpts{cacheDir: t.TempDir(), useIS: true, logs: logs})
		s.disk.maxStoredTableTimes = 3

		_, err := s.RefreshObjectTimes(t.Context(), copyRequest())
		require.NoError(t, err)

		got := storedTableTimes(t, s)
		assert.Len(t, got, 3, "%d rows", tc.rows)
		_, hasOldest := got["p.d.a"]
		assert.Equal(t, !tc.evicted, hasOldest, "the oldest time goes first")
		assert.Equal(t, tc.evicted, strings.Contains(logs.String(), "max_rows=3"), "%d rows", tc.rows)
	}
}

func TestSchemaV7ToV8Migration(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	s := newTimesTestStore(t, dir, timesNow)
	s.PutTableList("p", "d", []TableSummary{{Ref: TableRef{Project: "p", Dataset: "d", Table: "t"}, CreationTime: timesOld}})
	require.NoError(t, s.Close())

	db := openRawCacheDB(t, dir)
	_, err := db.ExecContext(t.Context(), `DROP TABLE stored_table_times; DROP TABLE stored_dataset_times; PRAGMA user_version = 7;`)
	require.NoError(t, err)

	for range 2 {
		s = newTimesTestStore(t, dir, timesNow)
		s.PutTableList("p", "d", []TableSummary{{Ref: TableRef{Project: "p", Dataset: "d", Table: "t"}, CreationTime: timesOld}})
		require.NoError(t, s.Close())

		var version, n int
		require.NoError(t, db.QueryRowContext(t.Context(), `PRAGMA user_version`).Scan(&version))
		assert.Equal(t, catalogIndexSchemaVersion, version)
		require.NoError(t, db.QueryRowContext(t.Context(), `SELECT count(*) FROM stored_table_times`).Scan(&n))
		assert.Zero(t, n)
	}

	// A v7-style list write (no stored_table_times reference) still works.
	_, err = db.ExecContext(t.Context(), `INSERT INTO table_list_entry_cache (project_lower, dataset_lower, table_lower, project, dataset, table_name, fetched_at)
		VALUES ('p', 'd', 'u', 'p', 'd', 'u', 1)`)
	require.NoError(t, err)
}

// A copy query BigQuery rejects reports an ordinary query rejection, not a
// dry run, in CopyError.
func TestPartitionsCopyRejectionText(t *testing.T) {
	t.Parallel()

	f := newTimesFake(t)
	f.set(func(f *timesFake) { f.status[viewCopy], f.reason[viewCopy] = http.StatusBadRequest, "invalidQuery" })
	s := defaultTimesStore(t, f, newTimesClock())

	_, err := s.RefreshObjectTimes(t.Context(), copyRequest())
	require.NoError(t, err)

	msg := s.CatalogIndexStatus().ObjectTimes.CopyError
	assert.Contains(t, msg, "bigquery query rejected: query refused as invalid")
	assert.NotContains(t, msg, "dry run")
	assert.Empty(t, s.CatalogIndexStatus().LastError, "a rejected copy query is a refusal")
}

// The error bodies BigQuery sent for the refusals seen against the engine
// classify as refusals, also after the rewording.
func TestObjectTimesRealRefusalBodies(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		code int
		body string
	}{
		"TABLE_STORAGE 403": {403, `{"error":{"code":403,"message":"Access Denied: Table p:region-us.INFORMATION_SCHEMA.TABLE_STORAGE: User does not have permission to query table p:region-us.INFORMATION_SCHEMA.TABLE_STORAGE, or perhaps it does not exist.","errors":[{"message":"Access Denied","domain":"global","reason":"accessDenied"}],"status":"PERMISSION_DENIED"}}`},
		"VIEWS 403":         {403, `{"error":{"code":403,"message":"Access Denied: Table p:region-us.INFORMATION_SCHEMA.VIEWS: User does not have the required permissions","errors":[{"message":"Access Denied","domain":"global","reason":"accessDenied"}],"status":"PERMISSION_DENIED"}}`},
		"invalidQuery 400":  {400, `{"error":{"code":400,"message":"Unrecognized name: storage_last_modified_time at [2:23]","errors":[{"message":"Unrecognized name","domain":"global","reason":"invalidQuery"}],"status":"INVALID_ARGUMENT"}}`},
		"notFound 404":      {404, `{"error":{"code":404,"message":"Not found: Dataset p:gone was not found in location US","errors":[{"message":"Not found","domain":"global","reason":"notFound"}],"status":"NOT_FOUND"}}`},
	} {
		err := queryRejection(mapDryRunHTTPStatus(c.code, []byte(c.body)))
		assert.True(t, isObjectTimesRefusal(err), name)
		assert.NotContains(t, err.Error(), "dry run", name)
	}

	// Control: a server error is no refusal.
	assert.False(t, isObjectTimesRefusal(queryRejection(mapDryRunHTTPStatus(500, []byte(`{"error":{"code":500,"message":"backend"}}`)))))
}

// A DATE copy gives every table modified on one day the same midnight time.
// More tables than the row cap on that day still all arrive over runs,
// because a capped run continues after the last table it received.
func TestPartitionsCopyCappedTiesResume(t *testing.T) {
	t.Parallel()

	day := time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)
	f := newTimesFake(t)
	f.set(func(f *timesFake) {
		for _, name := range []string{"c1", "c2", "c3"} {
			f.copyRows = append(f.copyRows, copyFakeRow{TableRef{Project: "corp-prod", Dataset: "ds_a", Table: name}, day})
		}
	})
	clock := newTimesClock()
	s := timesStore(t, f, clock, timesStoreOpts{cacheDir: t.TempDir(), useIS: true, maxRows: 2})
	req := copyRequest()
	req.PartitionsCopy.TimeColumn, req.PartitionsCopy.TimeType = "last_modified_date", "DATE"

	for range 2 {
		_, err := s.RefreshObjectTimes(t.Context(), req)
		require.NoError(t, err)
		clock.advance(24*time.Hour + time.Second)
	}
	assert.Len(t, storedTableTimes(t, s), 3, "the second run continued after c2")

	q := f.queries(viewCopy)
	require.Len(t, q, 2)
	assert.NotContains(t, q[0].Query, "HAVING", "control: an uncapped watermark needs no keyset")
	assert.Contains(t, q[1].Query, "CONCAT(`project_id`, '.', `dataset_id`, '.', `table_id`) > @key")
	key, _ := stringParam(q[1], "key")
	assert.Equal(t, "corp-prod.ds_a.c2", key)
}

// A capped copy read resumes in the order the query sorts by, the same
// string the keyset compares: `acme-prod.d.t2` sorts before `acme.d.t1`
// ('-' < '.'), so a cap of 1 between them still reads both over two runs.
func TestPartitionsCopyResumeOrderMatchesKeyset(t *testing.T) {
	t.Parallel()

	at := timesNow.Add(-time.Hour)
	f := newTimesFake(t)
	f.set(func(f *timesFake) {
		f.copyRows = []copyFakeRow{
			{TableRef{Project: "acme", Dataset: "d", Table: "t1"}, at},
			{TableRef{Project: "acme-prod", Dataset: "d", Table: "t2"}, at},
		}
	})
	clock := newTimesClock()
	s := timesStore(t, f, clock, timesStoreOpts{cacheDir: t.TempDir(), useIS: true, maxRows: 1})

	for range 2 {
		_, err := s.RefreshObjectTimes(t.Context(), copyRequest())
		require.NoError(t, err)
		clock.advance(24*time.Hour + time.Second)
	}

	assert.Equal(t, map[string]int64{"acme.d.t1": timeNS(at), "acme-prod.d.t2": timeNS(at)}, storedTableTimes(t, s))
	q := f.queries(viewCopy)
	require.Len(t, q, 2)
	key, _ := stringParam(q[1], "key")
	assert.Equal(t, "acme-prod.d.t2", key, "the first run read acme-prod first")
}
