package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
)

// timesFake serves corp-prod's datasets and tables and answers the object
// times queries from rows it holds, honouring @w (only rows past the
// watermark), the ascending order and the SQL LIMIT, as BigQuery would.
type timesFake struct {
	mu        sync.Mutex
	srv       *httptest.Server
	schemata  []timesFakeRow
	storage   []timesFakeRow
	tables    []timesFakeRow    // __TABLES__ rows
	copyRows  []copyFakeRow     // PARTITIONS copy rows, one per table
	viewDefs  map[string]string // "dataset.view" -> SQL, for INFORMATION_SCHEMA.VIEWS
	requests  map[string][]bqInfoSchemaQueryRequest
	status    map[string]int    // HTTP status per view
	reason    map[string]string // error reason per view
	inBody    map[string]string // HTTP 200 job error reason per view
	badDS     map[string]bool   // __TABLES__ batches naming these fail with 403
	block     chan struct{}     // when set, TABLE_STORAGE waits on it
	blocked   chan struct{}     // closed when a TABLE_STORAGE request is waiting
	otherPost atomic.Int32
}

type timesFakeRow struct {
	ds, tbl           string
	created, modified time.Time
}

type copyFakeRow struct {
	ref      TableRef
	modified time.Time
}

const (
	viewSchemata = "SCHEMATA"
	viewStorage  = "TABLE_STORAGE"
	viewTables   = "__TABLES__"
	viewCopy     = "COPY"
	viewViews    = "VIEWS"
)

var (
	timesNow    = time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	timesOld    = timesNow.Add(-90 * 24 * time.Hour)
	timesRecent = timesNow.Add(-30 * time.Minute)
)

func newTimesFake(t *testing.T) *timesFake {
	t.Helper()

	f := &timesFake{
		requests: map[string][]bqInfoSchemaQueryRequest{},
		status:   map[string]int{},
		reason:   map[string]string{},
		inBody:   map[string]string{},
		badDS:    map[string]bool{},
	}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/projects/corp-prod/datasets":
			_, _ = w.Write([]byte(`{"datasets":[` +
				`{"datasetReference":{"projectId":"corp-prod","datasetId":"ds_a"},"location":"US","type":"DEFAULT"},` +
				`{"datasetReference":{"projectId":"corp-prod","datasetId":"ds_b"},"location":"US","type":"DEFAULT"}]}`))
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/tables"):
			ds := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/projects/corp-prod/datasets/"), "/tables")
			tbl := map[string]string{"ds_a": "t1", "ds_b": "t2"}[ds]
			_, _ = fmt.Fprintf(w, `{"tables":[{"tableReference":{"projectId":"corp-prod","datasetId":%q,"tableId":%q},"type":"TABLE","creationTime":"%d"}]}`,
				ds, tbl, timesOld.UnixMilli())
		case r.Method == http.MethodPost && r.URL.Path == "/projects/bill-proj/queries":
			f.serveQuery(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.srv.Close)

	return f
}

var (
	limitRE     = regexp.MustCompile(`LIMIT (\d+)`)
	defCapRE    = regexp.MustCompile(`LENGTH\(view_definition\) <= (\d+)`)
	tablesDSRE  = regexp.MustCompile("`([A-Za-z0-9_]+)`\\.__TABLES__\\s+WHERE last_modified_time > @(w\\d+)")
	emptyResult = `{"jobComplete":true,"rows":[]}`
)

func timesViewOf(query string) string {
	switch {
	case strings.Contains(query, "`meta_ds`.`partitions`"):
		return viewCopy
	case strings.Contains(query, "INFORMATION_SCHEMA.VIEWS"):
		return viewViews
	case strings.Contains(query, "INFORMATION_SCHEMA.SCHEMATA"):
		return viewSchemata
	case strings.Contains(query, "INFORMATION_SCHEMA.TABLE_STORAGE"):
		return viewStorage
	case strings.Contains(query, "__TABLES__"):
		return viewTables
	default:
		return ""
	}
}

func paramValue(req bqInfoSchemaQueryRequest, name string) int64 {
	for _, p := range req.QueryParameters {
		if p.Name == name {
			v, _ := strconv.ParseInt(p.ParameterValue.Value, 10, 64)

			return v
		}
	}

	return -1
}

func (f *timesFake) serveQuery(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)

	var req bqInfoSchemaQueryRequest
	_ = json.Unmarshal(body, &req)

	view := timesViewOf(req.Query)
	if view == "" {
		f.otherPost.Add(1)
		_, _ = w.Write([]byte(emptyResult))

		return
	}

	f.mu.Lock()
	f.requests[view] = append(f.requests[view], req)
	status, reason, inBody := f.status[view], f.reason[view], f.inBody[view]
	if st, ok := f.status[view+"@"+req.Location]; ok {
		status, reason = st, f.reason[view+"@"+req.Location]
	}
	block, blocked := f.block, f.blocked
	var bad bool
	for ds := range f.badDS {
		datasetView := view == viewTables || (view == viewViews && !strings.Contains(req.Query, "`region-"))
		if datasetView && strings.Contains(req.Query, "`"+ds+"`") {
			bad = true
		}
	}
	if view == viewViews && strings.Contains(req.Query, "`region-") && f.status[viewViews+"_region"] != 0 {
		status, reason = f.status[viewViews+"_region"], "accessDenied"
	}
	f.mu.Unlock()

	if view == viewStorage && block != nil {
		close(blocked)
		select {
		case <-block:
		case <-r.Context().Done():
			return
		}
	}

	if bad {
		status, reason = http.StatusForbidden, "accessDenied"
	}

	if status != 0 {
		w.WriteHeader(status)
		_, _ = fmt.Fprintf(w, `{"error":{"code":%d,"message":"refused","errors":[{"reason":%q,"message":"refused"}]}}`, status, reason)

		return
	}

	if inBody != "" {
		_, _ = fmt.Fprintf(w, `{"jobComplete":true,"errors":[{"reason":%q,"message":"refused"}]}`, inBody)

		return
	}

	limit := 1 << 30
	if m := limitRE.FindStringSubmatch(req.Query); m != nil {
		limit, _ = strconv.Atoi(m[1])
	}

	_, _ = w.Write([]byte(f.rowsJSON(view, req, limit)))
}

func stringParam(req bqInfoSchemaQueryRequest, name string) (string, bool) {
	for _, p := range req.QueryParameters {
		if p.Name == name {
			return p.ParameterValue.Value, true
		}
	}

	return "", false
}

// keysParam returns the @keys array a VIEWS query sends.
func keysParam(req bqInfoSchemaQueryRequest) []string {
	const name = "keys"

	var out []string
	for _, p := range req.QueryParameters {
		if p.Name == name {
			for _, v := range p.ParameterValue.ArrayValues {
				out = append(out, v.Value)
			}
		}
	}

	return out
}

func (f *timesFake) rowsJSON(view string, req bqInfoSchemaQueryRequest, limit int) string {
	f.mu.Lock()
	defer f.mu.Unlock()

	type out struct {
		at   time.Time
		json string
		key  string // secondary sort key
	}

	var rows []out

	micros := func(t time.Time) string {
		if t.IsZero() {
			return "null"
		}

		return strconv.Quote(strconv.FormatInt(t.UnixMicro(), 10))
	}
	newest := func(r timesFakeRow) time.Time {
		if r.modified.After(r.created) {
			return r.modified
		}

		return r.created
	}

	switch view {
	case viewSchemata:
		w := paramValue(req, "w")
		key, resume := stringParam(req, "key")
		for _, r := range f.schemata {
			if us := newest(r).UnixMicro(); us > w || (resume && us == w && r.ds > key) {
				rows = append(rows, out{at: newest(r), key: r.ds, json: fmt.Sprintf(`{"f":[{"v":%q},{"v":%s},{"v":%s},{"v":null}]}`, r.ds, micros(r.created), micros(r.modified))})
			}
		}
	case viewStorage:
		w := paramValue(req, "w")
		key, resume := stringParam(req, "key")
		for _, r := range f.storage {
			k := r.ds + "." + r.tbl
			if us := newest(r).UnixMicro(); us > w || (resume && us == w && k > key) {
				rows = append(rows, out{at: newest(r), key: k, json: fmt.Sprintf(`{"f":[{"v":%q},{"v":%q},{"v":%s},{"v":%s}]}`, r.ds, r.tbl, micros(r.created), micros(r.modified))})
			}
		}
	case viewViews:
		// The query returns NULL for a definition past its LENGTH cap.
		maxDef := 1 << 30
		if m := defCapRE.FindStringSubmatch(req.Query); m != nil {
			maxDef, _ = strconv.Atoi(m[1])
		}
		for _, k := range keysParam(req) {
			if q, ok := f.viewDefs[k]; ok {
				ds, tbl, _ := strings.Cut(k, ".")
				def := strconv.Quote(q)
				if len(q) > maxDef {
					def = "null"
				}
				rows = append(rows, out{at: time.Time{}, json: fmt.Sprintf(`{"f":[{"v":%q},{"v":%q},{"v":%s},{"v":"YES"}]}`, ds, tbl, def)})
			}
		}
	case viewCopy:
		// The copy query orders by millisecond, then by the string
		// project.dataset.table when its ORDER BY says CONCAT, else column
		// by column; after a capped run it continues past @key within the
		// watermark's millisecond.
		w := paramValue(req, "w")
		key, keyset := stringParam(req, "key")
		byConcat := strings.Contains(req.Query, "ORDER BY DIV(modified_us, 1000) ASC, CONCAT(")
		for _, r := range f.copyRows {
			ms, wms := r.modified.UnixMilli(), w/1000
			k := r.ref.Project + "." + r.ref.Dataset + "." + r.ref.Table
			pass := r.modified.UnixMicro() > w
			if keyset {
				pass = ms > wms || (ms == wms && k > key)
			}
			if pass {
				sortKey := k
				if !byConcat {
					sortKey = r.ref.Project + "\x00" + r.ref.Dataset + "\x00" + r.ref.Table
				}
				rows = append(rows, out{r.modified.Truncate(time.Millisecond), fmt.Sprintf(`{"f":[{"v":%q},{"v":%q},{"v":%q},{"v":"%d"}]}`,
					r.ref.Project, r.ref.Dataset, r.ref.Table, r.modified.UnixMicro()), sortKey})
			}
		}
	case viewTables:
		marks := map[string]int64{}
		keys := map[string]string{}
		for _, m := range tablesDSRE.FindAllStringSubmatch(req.Query, -1) {
			marks[m[1]] = paramValue(req, m[2])
			if key, ok := stringParam(req, "key"+m[2][1:]); ok {
				keys[m[1]] = key
			}
		}
		for _, r := range f.tables {
			w, ok := marks[r.ds]
			if !ok {
				continue
			}
			key, resume := keys[r.ds]
			if ms := newest(r).UnixMilli(); ms > w || (resume && ms == w && r.tbl > key) {
				rows = append(rows, out{at: newest(r).Truncate(time.Millisecond), key: r.ds + "." + r.tbl, json: fmt.Sprintf(`{"f":[{"v":%q},{"v":%q},{"v":"%d"},{"v":"%d"}]}`,
					r.ds, r.tbl, r.created.UnixMilli()*1000, r.modified.UnixMilli()*1000)})
			}
		}
	}

	slices.SortStableFunc(rows, func(a, b out) int {
		if c := a.at.Compare(b.at); c != 0 {
			return c
		}

		return strings.Compare(a.key, b.key)
	})
	if len(rows) > limit {
		rows = rows[:limit]
	}

	parts := make([]string, 0, len(rows))
	for _, r := range rows {
		parts = append(parts, r.json)
	}

	return `{"jobComplete":true,"rows":[` + strings.Join(parts, ",") + `]}`
}

func (f *timesFake) queries(view string) []bqInfoSchemaQueryRequest {
	f.mu.Lock()
	defer f.mu.Unlock()

	return slices.Clone(f.requests[view])
}

func (f *timesFake) set(fn func(f *timesFake)) {
	f.mu.Lock()
	defer f.mu.Unlock()

	fn(f)
}

type timesClock struct{ ns atomic.Int64 }

func newTimesClock() *timesClock {
	c := &timesClock{}
	c.ns.Store(timesNow.UnixNano())

	return c
}

func (c *timesClock) now() time.Time          { return time.Unix(0, c.ns.Load()).UTC() }
func (c *timesClock) advance(d time.Duration) { c.ns.Add(int64(d)) }

type timesStoreOpts struct {
	cacheDir  string
	useIS     bool
	noBilling bool
	indexOn   bool
	maxRows   int
	logs      *safeLogBuffer
}

// timesStore opens a store on f with corp-prod's datasets ds_a and ds_b (US)
// listed, holding t1 and t2 created long ago.
func timesStore(t *testing.T, f *timesFake, clock *timesClock, o timesStoreOpts) *Store {
	t.Helper()

	opts := bqconfig.DefaultLSPOptions()
	opts.BigQueryAPIEnabled = true
	opts.CacheDir = o.cacheDir
	opts.CacheTTLSeconds = 7 * 86400

	billing := "bill-proj"
	if o.noBilling {
		billing = ""
	}

	storeOpts := []StoreOption{
		WithClock(clock.now),
		WithIndexConfig(IndexConfig{
			Enabled:                o.indexOn,
			BillingProject:         billing,
			PriorityProjects:       []string{"corp-prod"},
			UseInformationSchema:   o.useIS,
			InfoSchemaLocations:    []string{"US"},
			InfoSchemaMaxTotalRows: cmpOr(o.maxRows, 50_000),
			MaxConcurrency:         2,
			MaxRequestsPerSecond:   1000,
		}),
		WithRestClient(NewRestClient(
			WithBaseURL(f.srv.URL),
			WithHTTPClient(f.srv.Client()),
			WithTokenProvider(func(context.Context) (string, error) { return "", nil }),
		)),
	}
	if o.logs != nil {
		storeOpts = append(storeOpts, WithLogger(slog.New(slog.NewTextHandler(o.logs, &slog.HandlerOptions{Level: slog.LevelInfo}))))
	}

	store, err := NewStore(opts, storeOpts...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	store.PutDatasetList("corp-prod", []DatasetSummary{
		{Ref: DatasetRef{Project: "corp-prod", Dataset: "ds_a"}, Location: "US", CreationTime: timesOld},
		{Ref: DatasetRef{Project: "corp-prod", Dataset: "ds_b"}, Location: "US", CreationTime: timesOld},
	})
	store.PutTableList("corp-prod", "ds_a", []TableSummary{{Ref: TableRef{Project: "corp-prod", Dataset: "ds_a", Table: "t1"}, Type: TableTypeTable, CreationTime: timesOld}})
	store.PutTableList("corp-prod", "ds_b", []TableSummary{{Ref: TableRef{Project: "corp-prod", Dataset: "ds_b", Table: "t2"}, Type: TableTypeTable, CreationTime: timesOld}})

	return store
}

func cmpOr(v, fallback int) int {
	if v != 0 {
		return v
	}

	return fallback
}

func defaultTimesStore(t *testing.T, f *timesFake, clock *timesClock) *Store {
	t.Helper()

	return timesStore(t, f, clock, timesStoreOpts{cacheDir: t.TempDir(), useIS: true})
}

func lastHourIDs(s *Store, clock *timesClock) []string {
	now := clock.now()
	hits := s.SearchCached(SearchRequest{
		Predicate: SearchPredicate{Window: TimeWindow{Since: now.Add(-time.Hour), Until: now}},
		Limit:     50,
	}).Hits

	return windowHitIDs(hits)
}

func storedEntryTimes(t *testing.T, s *Store, ds, tbl string) objectTimes {
	t.Helper()

	db := openRawCacheDB(t, s.opts.CacheDir)
	if tbl == "" {
		return readRowTimes(t, db, fmt.Sprintf(
			`SELECT creation_ns, modified_ns FROM dataset_list_entry_cache WHERE project_lower = 'corp-prod' AND dataset_lower = %q`, ds))
	}

	return readRowTimes(t, db, fmt.Sprintf(
		`SELECT creation_ns, modified_ns FROM table_list_entry_cache WHERE project_lower = 'corp-prod' AND dataset_lower = %q AND table_lower = %q`, ds, tbl))
}

func TestObjectTimesFromSchemataAndTableStorage(t *testing.T) {
	t.Parallel()

	f := newTimesFake(t)
	f.set(func(f *timesFake) {
		f.schemata = []timesFakeRow{{ds: "ds_a", created: timesOld, modified: timesRecent}, {ds: "ds_b", created: timesOld, modified: timesOld}}
		f.storage = []timesFakeRow{
			{ds: "ds_a", tbl: "t1", created: timesOld, modified: timesRecent},
			{ds: "ds_b", tbl: "t2", created: timesOld, modified: timesOld.Add(time.Hour)},
		}
	})
	clock := newTimesClock()
	s := timesStore(t, f, clock, timesStoreOpts{cacheDir: t.TempDir(), useIS: true, indexOn: true})

	// Negative control: a full background index cycle sends no times query.
	require.True(t, s.indexer.ensureLease(clock.now(), true))
	s.indexer.runCycle(s.currentIndexConfig())
	for _, v := range []string{viewSchemata, viewStorage, viewTables} {
		assert.Empty(t, f.queries(v), "the background index must not query %s", v)
	}
	assert.Empty(t, lastHourIDs(s, clock), "nothing is recent before the refresh")

	out, err := s.RefreshObjectTimes(t.Context(), ObjectTimesRequest{})
	require.NoError(t, err)
	assert.Equal(t, ObjectTimesRefresh{Pairs: 1, Queried: 1, Queries: 2, Rows: 4}, out)
	assert.Len(t, f.queries(viewSchemata), 1)
	assert.Len(t, f.queries(viewStorage), 1)
	assert.Empty(t, f.queries(viewTables))

	req := f.queries(viewStorage)[0]
	assert.Contains(t, req.Query, "FROM `corp-prod`.`region-us`.INFORMATION_SCHEMA.TABLE_STORAGE")
	assert.Equal(t, "US", req.Location)
	assert.Equal(t, "NAMED", req.ParameterMode)
	assert.Equal(t, int64(0), paramValue(req, "w"), "the first run reads from the epoch")

	assert.Equal(t, []string{"dataset:ds_a", "table:t1"}, lastHourIDs(s, clock))
	hits := s.SearchCached(SearchRequest{Predicate: SearchPredicate{Window: TimeWindow{Since: clock.now().Add(-time.Hour)}}, Limit: 10}).Hits
	h, ok := findHit(hits, SearchKindTable, "t1")
	require.True(t, ok)
	assert.Equal(t, timesRecent.Truncate(time.Millisecond), h.ModifiedTime)

	all := s.SearchCached(SearchRequest{Predicate: SearchPredicate{Dataset: TextFilter{Must: []string{"ds_"}}}, Limit: 50}).Hits
	assert.Len(t, all, 4, "the zero window keeps everything")

	st := s.CatalogIndexStatus().ObjectTimes
	assert.Equal(t, 1, st.PairsDone)
	assert.Equal(t, 1, st.PairsTotal)
	assert.False(t, st.Running)
	assert.Equal(t, clock.now(), st.LastRunAt)
}

func TestObjectTimesTTL(t *testing.T) {
	t.Parallel()

	f := newTimesFake(t)
	clock := newTimesClock()
	s := timesStore(t, f, clock, timesStoreOpts{cacheDir: t.TempDir(), useIS: true})

	_, err := s.RefreshObjectTimes(t.Context(), ObjectTimesRequest{})
	require.NoError(t, err)
	require.Len(t, f.queries(viewSchemata), 1)

	s.RefreshAll()
	clock.advance(23 * time.Hour)
	out, err := s.RefreshObjectTimes(t.Context(), ObjectTimesRequest{})
	require.NoError(t, err)
	assert.Equal(t, ObjectTimesRefresh{Pairs: 1, Fresh: 1}, out, "a fresh pair sends nothing, RefreshAll or not")
	assert.Len(t, f.queries(viewSchemata), 1)
	assert.Equal(t, 1, s.CatalogIndexStatus().ObjectTimes.PairsTotal, "the fast path starts no run")

	clock.advance(time.Hour + time.Second)
	_, err = s.RefreshObjectTimes(t.Context(), ObjectTimesRequest{})
	require.NoError(t, err)
	assert.Len(t, f.queries(viewSchemata), 2, "a stale pair is queried again")

	// Two pairs, one fresh: only the stale one is queried.
	out, err = s.RefreshObjectTimes(t.Context(), ObjectTimesRequest{Locations: []string{"US", "EU"}})
	require.NoError(t, err)
	assert.Equal(t, 2, out.Pairs)
	assert.Equal(t, 1, out.Fresh)
	assert.Equal(t, 1, out.Queried)
	reqs := f.queries(viewSchemata)
	require.Len(t, reqs, 3)
	assert.Equal(t, "EU", reqs[2].Location)
}

func TestObjectTimesIncremental(t *testing.T) {
	t.Parallel()

	f := newTimesFake(t)
	first := timesNow.Add(-2 * time.Hour)
	f.set(func(f *timesFake) {
		f.schemata = []timesFakeRow{{ds: "ds_a", created: timesOld, modified: first}}
		f.storage = []timesFakeRow{{ds: "ds_a", tbl: "t1", created: timesOld, modified: first}}
		f.tables = []timesFakeRow{{ds: "ds_b", tbl: "t2", created: timesOld, modified: first}}
	})
	clock := newTimesClock()
	s := defaultTimesStore(t, f, clock)

	_, err := s.RefreshObjectTimes(t.Context(), ObjectTimesRequest{})
	require.NoError(t, err)
	assert.Equal(t, int64(0), paramValue(f.queries(viewSchemata)[0], "w"))
	assert.Equal(t, int64(0), paramValue(f.queries(viewStorage)[0], "w"))

	// A sentinel edit older than the watermark must survive the next run.
	db := openRawCacheDB(t, s.opts.CacheDir)
	sentinel := timeNS(timesNow.Add(-5 * time.Hour))
	_, err = db.ExecContext(t.Context(), `UPDATE table_list_entry_cache SET modified_ns = ? WHERE table_lower = 't2'`, sentinel)
	require.NoError(t, err)

	clock.advance(24*time.Hour + time.Second)
	later := clock.now().Add(-10 * time.Minute)
	f.set(func(f *timesFake) {
		f.schemata = append(f.schemata, timesFakeRow{ds: "ds_b", created: timesOld, modified: later})
		f.storage = append(f.storage, timesFakeRow{ds: "ds_b", tbl: "t2", created: timesOld, modified: later})
	})

	out, err := s.RefreshObjectTimes(t.Context(), ObjectTimesRequest{})
	require.NoError(t, err)
	wantW := first.Add(-objectTimesWatermarkSlack).UnixMicro()
	assert.Equal(t, wantW, paramValue(f.queries(viewSchemata)[1], "w"), "@w is the newest time received minus the slack, not the clock")
	assert.Equal(t, wantW, paramValue(f.queries(viewStorage)[1], "w"))
	// first is inside the slack, so the old rows come back once more.
	assert.Equal(t, 4, out.Rows)
	assert.Equal(t, timeNS(later), storedEntryTimes(t, s, "ds_b", "t2").modified)
	assert.Equal(t, timeNS(later), storedEntryTimes(t, s, "ds_b", "").modified)

	// __TABLES__ batches carry one watermark per dataset (@w<i>, ms).
	f.set(func(f *timesFake) {
		f.status[viewStorage], f.reason[viewStorage] = http.StatusForbidden, "accessDenied"
	})
	clock.advance(24*time.Hour + time.Second)
	_, err = s.RefreshObjectTimes(t.Context(), ObjectTimesRequest{})
	require.NoError(t, err)
	clock.advance(24*time.Hour + time.Second)
	_, err = s.RefreshObjectTimes(t.Context(), ObjectTimesRequest{})
	require.NoError(t, err)
	tq := f.queries(viewTables)
	require.Len(t, tq, 2)
	assert.Equal(t, int64(0), paramValue(tq[0], "w1"), "ds_b has no __TABLES__ watermark yet")
	assert.Equal(t, first.Add(-objectTimesWatermarkSlack).UnixMilli(), paramValue(tq[1], "w1"))
	assert.Equal(t, int64(0), paramValue(tq[1], "w0"), "ds_a's batch returned no row, so it keeps no watermark")
	assert.Equal(t, timeNS(later), storedEntryTimes(t, s, "ds_b", "t2").modified, "an older __TABLES__ time does not move it back")

	// Negative control on the sentinel: a run whose rows are all newer
	// than it leaves an unrelated row untouched.
	_, err = db.ExecContext(t.Context(), `UPDATE table_list_entry_cache SET modified_ns = ? WHERE table_lower = 't1'`, sentinel)
	require.NoError(t, err)
	f.set(func(f *timesFake) { f.tables, f.schemata = nil, nil })
	clock.advance(24*time.Hour + time.Second)
	out, err = s.RefreshObjectTimes(t.Context(), ObjectTimesRequest{})
	require.NoError(t, err)
	assert.Zero(t, out.Rows)
	assert.Equal(t, sentinel, storedEntryTimes(t, s, "ds_a", "t1").modified)
}

func TestObjectTimesCappedRunResumes(t *testing.T) {
	t.Parallel()

	t1, t2, t3 := timesNow.Add(-3*time.Hour), timesNow.Add(-2*time.Hour), timesNow.Add(-time.Hour)
	seed := func(f *timesFake) {
		f.storage = []timesFakeRow{
			{ds: "ds_b", tbl: "t2", created: timesOld, modified: t2},
			{ds: "ds_a", tbl: "t1", created: timesOld, modified: t1},
			{ds: "ds_a", tbl: "t3", created: timesOld, modified: t3},
		}
	}

	t.Run("cap 2 resumes", func(t *testing.T) {
		t.Parallel()

		f := newTimesFake(t)
		f.set(seed)
		clock := newTimesClock()
		s := timesStore(t, f, clock, timesStoreOpts{cacheDir: t.TempDir(), useIS: true, maxRows: 2})
		s.PutTableList("corp-prod", "ds_a", []TableSummary{
			{Ref: TableRef{Project: "corp-prod", Dataset: "ds_a", Table: "t1"}, CreationTime: timesOld},
			{Ref: TableRef{Project: "corp-prod", Dataset: "ds_a", Table: "t3"}, CreationTime: timesOld},
		})

		out, err := s.RefreshObjectTimes(t.Context(), ObjectTimesRequest{})
		require.NoError(t, err)
		assert.True(t, out.Capped)
		assert.Contains(t, f.queries(viewStorage)[0].Query, "LIMIT 3", "one row past the cap tells a cut result from a full one")
		assert.Equal(t, timeNS(t1), storedEntryTimes(t, s, "ds_a", "t1").modified)
		assert.Equal(t, timeNS(t2), storedEntryTimes(t, s, "ds_b", "t2").modified)
		assert.Zero(t, storedEntryTimes(t, s, "ds_a", "t3").modified)

		clock.advance(24*time.Hour + time.Second)
		_, err = s.RefreshObjectTimes(t.Context(), ObjectTimesRequest{})
		require.NoError(t, err)
		assert.Equal(t, t2.UnixMicro(), paramValue(f.queries(viewStorage)[1], "w"), "after a capped run the slack is left out, so the run makes progress")
		assert.Equal(t, timeNS(t3), storedEntryTimes(t, s, "ds_a", "t3").modified)
	})

	t.Run("cap 3 control", func(t *testing.T) {
		t.Parallel()

		f := newTimesFake(t)
		f.set(seed)
		clock := newTimesClock()
		s := timesStore(t, f, clock, timesStoreOpts{cacheDir: t.TempDir(), useIS: true, maxRows: 3})
		s.PutTableList("corp-prod", "ds_a", []TableSummary{
			{Ref: TableRef{Project: "corp-prod", Dataset: "ds_a", Table: "t1"}, CreationTime: timesOld},
			{Ref: TableRef{Project: "corp-prod", Dataset: "ds_a", Table: "t3"}, CreationTime: timesOld},
		})

		out, err := s.RefreshObjectTimes(t.Context(), ObjectTimesRequest{})
		require.NoError(t, err)
		assert.False(t, out.Capped)
		assert.Equal(t, timeNS(t3), storedEntryTimes(t, s, "ds_a", "t3").modified)
	})
}

func TestObjectTimesFutureWatermarkWritesNothing(t *testing.T) {
	t.Parallel()

	f := newTimesFake(t)
	f.set(func(f *timesFake) {
		f.schemata = []timesFakeRow{{ds: "ds_a", created: timesOld, modified: timesRecent}}
		f.storage = []timesFakeRow{{ds: "ds_a", tbl: "t1", created: timesOld, modified: timesRecent}}
	})
	clock := newTimesClock()
	s := defaultTimesStore(t, f, clock)

	future := timeNS(timesNow.Add(365 * 24 * time.Hour))
	for _, key := range []string{"us#schemata", "us#table_storage"} {
		s.disk.putIndexMeta(indexMetaRow{
			ScopeKind: objectTimesWatermarkScope, ProjectLower: "corp-prod", DatasetLower: key,
			NewestTableNS: future, Status: "ok", ExpiresAt: timesNow.Add(objectTimesWatermarkTTL).UnixNano(),
		}, timesNow)
	}

	out, err := s.RefreshObjectTimes(t.Context(), ObjectTimesRequest{})
	require.NoError(t, err)
	assert.Zero(t, out.Rows)
	assert.Zero(t, storedEntryTimes(t, s, "ds_a", "t1").modified)
	assert.Zero(t, storedEntryTimes(t, s, "ds_a", "").modified)

	row, ok := s.disk.getIndexMeta(objectTimesWatermarkScope, "", "corp-prod", "us#table_storage")
	require.True(t, ok)
	assert.Equal(t, future, row.NewestTableNS)
	assert.True(t, s.indexer.objectTimesFresh("bill-proj", liveColumnsTarget{project: "corp-prod", location: "US"}, clock.now()))
}

func TestObjectTimesCancellation(t *testing.T) {
	t.Parallel()

	f := newTimesFake(t)
	f.set(func(f *timesFake) {
		f.schemata = []timesFakeRow{{ds: "ds_a", created: timesOld, modified: timesRecent}}
		f.block, f.blocked = make(chan struct{}), make(chan struct{})
	})
	clock := newTimesClock()
	s := defaultTimesStore(t, f, clock)

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		_, err := s.RefreshObjectTimes(ctx, ObjectTimesRequest{})
		done <- err
	}()

	f.mu.Lock()
	blocked := f.blocked
	f.mu.Unlock()
	<-blocked
	cancel()

	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("a cancelled call must return within a second")
	}

	require.Eventually(t, func() bool { return !s.CatalogIndexStatus().ObjectTimes.Running }, 3*time.Second, 5*time.Millisecond)
	assert.Len(t, f.queries(viewStorage), 1)
	assert.Empty(t, f.queries(viewTables), "no query after the cancel")
	assert.False(t, s.indexer.objectTimesFresh("bill-proj", liveColumnsTarget{project: "corp-prod", location: "US"}, clock.now()))
	assert.Empty(t, s.CatalogIndexStatus().LastError)

	f.set(func(f *timesFake) { f.block = nil })
	_, err := s.RefreshObjectTimes(t.Context(), ObjectTimesRequest{})
	require.NoError(t, err)
	schemata := f.queries(viewSchemata)
	require.Len(t, schemata, 2)
	assert.Equal(t, timesRecent.Add(-objectTimesWatermarkSlack).UnixMicro(), paramValue(schemata[1], "w"),
		"the next call resumes from the SCHEMATA watermark the cancelled run advanced")
}

func TestObjectTimesCoalesce(t *testing.T) {
	t.Parallel()

	f := newTimesFake(t)
	f.set(func(f *timesFake) {
		f.storage = []timesFakeRow{{ds: "ds_a", tbl: "t1", created: timesOld, modified: timesRecent}}
		f.block, f.blocked = make(chan struct{}), make(chan struct{})
	})
	clock := newTimesClock()
	s := defaultTimesStore(t, f, clock)

	type result struct {
		out ObjectTimesRefresh
		err error
	}
	call := func(ctx context.Context, req ObjectTimesRequest) chan result {
		ch := make(chan result, 1)
		go func() {
			out, err := s.RefreshObjectTimes(ctx, req)
			ch <- result{out, err}
		}()

		return ch
	}

	first := call(t.Context(), ObjectTimesRequest{})
	f.mu.Lock()
	blocked := f.blocked
	f.mu.Unlock()
	<-blocked
	second := call(t.Context(), ObjectTimesRequest{})
	third := call(t.Context(), ObjectTimesRequest{Locations: []string{"EU"}})

	require.Eventually(t, func() bool {
		s.objectTimes.mu.Lock()
		defer s.objectTimes.mu.Unlock()

		return s.objectTimes.run != nil && s.objectTimes.run.waiters == 2
	}, 3*time.Second, 5*time.Millisecond, "the second call joins the run")

	f.set(func(f *timesFake) {
		close(f.block)
		f.block = nil
	})
	r1, r2, r3 := <-first, <-second, <-third
	require.NoError(t, r1.err)
	require.NoError(t, r2.err)
	require.NoError(t, r3.err)
	assert.Equal(t, r1.out, r2.out, "joined calls get the same report")
	assert.Equal(t, 1, r3.out.Queried, "the third call ran its own pair after waiting")
	assert.Len(t, f.queries(viewSchemata), 2)
	assert.Len(t, f.queries(viewStorage), 2)
	assert.Equal(t, "EU", f.queries(viewStorage)[1].Location)

	// Cancelling one of two joined callers does not stop the run;
	// cancelling both does.
	f.set(func(f *timesFake) { f.block, f.blocked = make(chan struct{}), make(chan struct{}) })
	clock.advance(24*time.Hour + time.Second)
	ctxA, cancelA := context.WithCancel(t.Context())
	ctxB, cancelB := context.WithCancel(t.Context())
	a := call(ctxA, ObjectTimesRequest{Locations: []string{"US"}})
	f.mu.Lock()
	blocked = f.blocked
	f.mu.Unlock()
	<-blocked
	b := call(ctxB, ObjectTimesRequest{Locations: []string{"US"}})
	require.Eventually(t, func() bool {
		s.objectTimes.mu.Lock()
		defer s.objectTimes.mu.Unlock()

		return s.objectTimes.run != nil && s.objectTimes.run.waiters == 2
	}, 3*time.Second, 5*time.Millisecond)

	cancelA()
	require.ErrorIs(t, (<-a).err, context.Canceled)
	s.objectTimes.mu.Lock()
	running := s.objectTimes.run != nil
	s.objectTimes.mu.Unlock()
	assert.True(t, running, "one caller left: the run goes on")

	cancelB()
	require.ErrorIs(t, (<-b).err, context.Canceled)
	require.Eventually(t, func() bool { return !s.CatalogIndexStatus().ObjectTimes.Running }, 3*time.Second, 5*time.Millisecond)
}

func TestObjectTimesUnavailable(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		o    timesStoreOpts
	}{
		{"INFORMATION_SCHEMA off", timesStoreOpts{useIS: false}},
		{"no billing project", timesStoreOpts{useIS: true, noBilling: true}},
		{"no cache dir", timesStoreOpts{useIS: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			f := newTimesFake(t)
			o := tc.o
			if tc.name != "no cache dir" {
				o.cacheDir = t.TempDir()
			}
			s := timesStore(t, f, newTimesClock(), o)

			_, err := s.RefreshObjectTimes(t.Context(), ObjectTimesRequest{})
			require.ErrorIs(t, err, ErrObjectTimesUnavailable)
			assert.Empty(t, f.queries(viewSchemata))
			assert.Empty(t, f.queries(viewStorage))
		})
	}
}

func TestObjectTimesPairCap(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		locations []string
		capped    bool
	}{
		{[]string{"US", "EU", "asia-northeast1"}, true},
		{[]string{"US", "EU"}, false},
	} {
		f := newTimesFake(t)
		logs := &safeLogBuffer{}
		s := timesStore(t, f, newTimesClock(), timesStoreOpts{cacheDir: t.TempDir(), useIS: true, logs: logs})
		s.objectTimes.maxPairs = 2

		out, err := s.RefreshObjectTimes(t.Context(), ObjectTimesRequest{Locations: tc.locations})
		require.NoError(t, err)
		assert.Equal(t, tc.capped, out.Capped)
		assert.Equal(t, 2, out.Pairs)
		assert.Len(t, f.queries(viewSchemata), 2)
		assert.Equal(t, tc.capped, strings.Contains(logs.String(), "max_pairs=2"))
	}
}

func TestObjectTimesTableStorageRefusedUsesTables(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name           string
		status         int
		reason, inBody string
	}{
		{"http 403", http.StatusForbidden, "accessDenied", ""},
		{"job resourcesExceeded", 0, "", "resourcesExceeded"},
		{"http 400 bytesBilledLimitExceeded", http.StatusBadRequest, "bytesBilledLimitExceeded", ""},
		{"http 400 invalidQuery", http.StatusBadRequest, "invalidQuery", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			f := newTimesFake(t)
			f.set(func(f *timesFake) {
				f.status[viewStorage], f.reason[viewStorage], f.inBody[viewStorage] = tc.status, tc.reason, tc.inBody
				f.tables = []timesFakeRow{{ds: "ds_a", tbl: "t1", created: timesOld, modified: timesRecent}}
			})
			clock := newTimesClock()
			s := defaultTimesStore(t, f, clock)

			_, err := s.RefreshObjectTimes(t.Context(), ObjectTimesRequest{})
			require.NoError(t, err)
			tq := f.queries(viewTables)
			require.Len(t, tq, 1)
			assert.Contains(t, tq[0].Query, "`corp-prod`.`ds_a`.__TABLES__")
			assert.Contains(t, tq[0].Query, "`corp-prod`.`ds_b`.__TABLES__")
			assert.Equal(t, timeNS(timesRecent), storedEntryTimes(t, s, "ds_a", "t1").modified)
			assert.True(t, s.indexer.hasIndexMetaScope(storageRegionScope, "bill-proj", "corp-prod", "US", clock.now()))
			assert.Empty(t, s.CatalogIndexStatus().LastError)

			// The refusal is remembered past the daily TTL ...
			clock.advance(24*time.Hour + time.Second)
			_, err = s.RefreshObjectTimes(t.Context(), ObjectTimesRequest{})
			require.NoError(t, err)
			assert.Len(t, f.queries(viewStorage), 1, "TABLE_STORAGE is not retried daily")
			assert.Len(t, f.queries(viewTables), 2)

			// ... until RefreshInformationSchema.
			_, _ = s.RefreshInformationSchema(t.Context(), []string{"US"})
			clock.advance(24*time.Hour + time.Second)
			_, err = s.RefreshObjectTimes(t.Context(), ObjectTimesRequest{})
			require.NoError(t, err)
			assert.Len(t, f.queries(viewStorage), 2, "a metadata refresh lets TABLE_STORAGE be tried again")
		})
	}
}

func TestObjectTimesStorageRefusalExpires(t *testing.T) {
	t.Parallel()

	f := newTimesFake(t)
	f.set(func(f *timesFake) {
		f.status[viewStorage], f.reason[viewStorage] = http.StatusForbidden, "accessDenied"
	})
	clock := newTimesClock()
	s := defaultTimesStore(t, f, clock)

	_, err := s.RefreshObjectTimes(t.Context(), ObjectTimesRequest{})
	require.NoError(t, err)

	clock.advance(29 * 24 * time.Hour)
	_, err = s.RefreshObjectTimes(t.Context(), ObjectTimesRequest{})
	require.NoError(t, err)
	assert.Len(t, f.queries(viewStorage), 1, "control: day 29 still skips it")

	clock.advance(24*time.Hour + time.Second)
	_, err = s.RefreshObjectTimes(t.Context(), ObjectTimesRequest{})
	require.NoError(t, err)
	assert.Len(t, f.queries(viewStorage), 2, "after 30 days TABLE_STORAGE is tried again")
}

func TestObjectTimesTablesBatchSplitsAndTombstones(t *testing.T) {
	t.Parallel()

	f := newTimesFake(t)
	t1, t2 := timesNow.Add(-2*time.Hour), timesNow.Add(-time.Hour)
	f.set(func(f *timesFake) {
		f.status[viewStorage], f.reason[viewStorage] = http.StatusForbidden, "accessDenied"
		f.badDS["ds_bad"] = true
		f.tables = []timesFakeRow{
			{ds: "ds_a", tbl: "t1", created: timesOld, modified: t1},
			{ds: "ds_b", tbl: "t2", created: timesOld, modified: t2},
		}
	})
	clock := newTimesClock()
	s := defaultTimesStore(t, f, clock)
	s.PutDatasetList("corp-prod", []DatasetSummary{
		{Ref: DatasetRef{Project: "corp-prod", Dataset: "ds_a"}, Location: "US"},
		{Ref: DatasetRef{Project: "corp-prod", Dataset: "ds_b"}, Location: "US"},
		{Ref: DatasetRef{Project: "corp-prod", Dataset: "ds_bad"}, Location: "US"},
	})
	s.objectTimes.datasetBatch = 4

	_, err := s.RefreshObjectTimes(t.Context(), ObjectTimesRequest{})
	require.NoError(t, err)
	assert.LessOrEqual(t, len(f.queries(viewTables)), 1+2+2)
	assert.Equal(t, timeNS(t1), storedEntryTimes(t, s, "ds_a", "t1").modified)
	assert.Equal(t, timeNS(t2), storedEntryTimes(t, s, "ds_b", "t2").modified)
	assert.True(t, s.indexer.hasIndexMetaScope(storageDatasetScope, "bill-proj", "corp-prod", "ds_bad", clock.now()))
	assert.Empty(t, s.CatalogIndexStatus().LastError)

	for ds, want := range map[string]time.Time{"ds_a": t1, "ds_b": t2} {
		row, ok := s.disk.getIndexMeta(objectTimesWatermarkScope, "", "corp-prod", datasetTablesWatermarkKey(ds))
		require.True(t, ok, ds)
		assert.Equal(t, timeNS(want), row.NewestTableNS, "%s's watermark is its own newest row", ds)
	}
}

func TestObjectTimesBothRefusedCreationOnly(t *testing.T) {
	t.Parallel()

	f := newTimesFake(t)
	f.set(func(f *timesFake) {
		f.status[viewStorage], f.reason[viewStorage] = http.StatusForbidden, "accessDenied"
		f.status[viewTables], f.reason[viewTables] = http.StatusForbidden, "accessDenied"
		f.tables = []timesFakeRow{{ds: "ds_a", tbl: "t1", created: timesOld, modified: timesRecent}}
	})
	clock := newTimesClock()
	s := defaultTimesStore(t, f, clock)

	_, err := s.RefreshObjectTimes(t.Context(), ObjectTimesRequest{})
	require.NoError(t, err)
	assert.Empty(t, s.CatalogIndexStatus().LastError)

	search := func(w TimeWindow) bool {
		hits := s.SearchCached(SearchRequest{Predicate: SearchPredicate{Leaf: TextFilter{Must: []string{"t1"}}, Window: w}, Limit: 10}).Hits
		_, ok := findHit(hits, SearchKindTable, "t1")

		return ok
	}
	assert.True(t, search(TimeWindow{Since: timesOld.Add(-time.Hour), Until: timesOld.Add(time.Hour)}), "creation time still matches")
	assert.False(t, search(TimeWindow{Since: timesNow.Add(-time.Hour), Until: timesNow}), "the true modification time is unknown")
}

func TestObjectTimesServerErrorRetries(t *testing.T) {
	t.Parallel()

	f := newTimesFake(t)
	f.set(func(f *timesFake) {
		f.status[viewStorage], f.reason[viewStorage] = http.StatusInternalServerError, "backendError"
	})
	clock := newTimesClock()
	s := defaultTimesStore(t, f, clock)

	out, err := s.RefreshObjectTimes(t.Context(), ObjectTimesRequest{})
	require.NoError(t, err)
	assert.Equal(t, 1, out.Failed)
	assert.Empty(t, f.queries(viewTables), "a server error is no reason to fall back")

	st := s.CatalogIndexStatus()
	assert.NotEmpty(t, st.LastError)
	assert.Equal(t, "INFORMATION_SCHEMA.TABLE_STORAGE of corp-prod in US", st.LastErrorScope)
	assert.False(t, s.indexer.objectTimesFresh("bill-proj", liveColumnsTarget{project: "corp-prod", location: "US"}, clock.now()))

	_, err = s.RefreshObjectTimes(t.Context(), ObjectTimesRequest{})
	require.NoError(t, err)
	assert.Len(t, f.queries(viewStorage), 2, "the pair stays due")
}

func TestObjectTimesBounds(t *testing.T) {
	t.Parallel()

	rows := func(n int) []timesFakeRow {
		out := make([]timesFakeRow, n)
		for i := range out {
			out[i] = timesFakeRow{ds: "ds_a", tbl: fmt.Sprintf("x%d", i), created: timesOld, modified: timesNow.Add(-time.Duration(n-i) * time.Minute)}
		}

		return out
	}

	t.Run("row cap", func(t *testing.T) {
		t.Parallel()

		for _, tc := range []struct {
			rows   int
			capped bool
		}{{3, false}, {4, true}} {
			f := newTimesFake(t)
			f.set(func(f *timesFake) { f.storage = rows(tc.rows) })
			logs := &safeLogBuffer{}
			s := timesStore(t, f, newTimesClock(), timesStoreOpts{cacheDir: t.TempDir(), useIS: true, maxRows: 3, logs: logs})

			out, err := s.RefreshObjectTimes(t.Context(), ObjectTimesRequest{})
			require.NoError(t, err)
			assert.Contains(t, f.queries(viewStorage)[0].Query, "LIMIT 4")
			assert.Equal(t, tc.capped, out.Capped, "%d rows", tc.rows)
			assert.Equal(t, tc.capped, strings.Contains(logs.String(), "stopped at its cap"), "%d rows", tc.rows)
		}
	})

	t.Run("query cap", func(t *testing.T) {
		t.Parallel()

		for _, tc := range []struct {
			datasets int
			capped   bool
		}{{3, true}, {2, false}} {
			f := newTimesFake(t)
			f.set(func(f *timesFake) {
				f.status[viewStorage], f.reason[viewStorage] = http.StatusForbidden, "accessDenied"
			})
			logs := &safeLogBuffer{}
			s := timesStore(t, f, newTimesClock(), timesStoreOpts{cacheDir: t.TempDir(), useIS: true, logs: logs})
			var dss []DatasetSummary
			for i := range tc.datasets {
				dss = append(dss, DatasetSummary{Ref: DatasetRef{Project: "corp-prod", Dataset: fmt.Sprintf("ds_%d", i)}, Location: "US"})
			}
			s.PutDatasetList("corp-prod", dss)
			s.objectTimes.datasetBatch = 1
			s.objectTimes.maxDatasetQueries = 2

			out, err := s.RefreshObjectTimes(t.Context(), ObjectTimesRequest{})
			require.NoError(t, err)
			assert.Len(t, f.queries(viewTables), 2)
			assert.Equal(t, tc.capped, out.Capped, "%d datasets", tc.datasets)
			assert.Equal(t, tc.capped, strings.Contains(logs.String(), "max_queries=2"), "%d datasets", tc.datasets)
		}
	})

	t.Run("only listed rows", func(t *testing.T) {
		t.Parallel()

		f := newTimesFake(t)
		f.set(func(f *timesFake) {
			f.schemata = []timesFakeRow{{ds: "ds_a", created: timesOld, modified: timesRecent}, {ds: "ds_unlisted", created: timesRecent}}
			f.storage = []timesFakeRow{{ds: "ds_a", tbl: "t_unlisted", created: timesRecent}}
		})
		s := defaultTimesStore(t, f, newTimesClock())

		_, err := s.RefreshObjectTimes(t.Context(), ObjectTimesRequest{})
		require.NoError(t, err)

		db := openRawCacheDB(t, s.opts.CacheDir)
		var n int
		require.NoError(t, db.QueryRowContext(t.Context(), `SELECT count(*) FROM dataset_list_entry_cache WHERE dataset_lower = 'ds_unlisted'`).Scan(&n))
		assert.Zero(t, n, "a time row creates no listing")
		require.NoError(t, db.QueryRowContext(t.Context(), `SELECT count(*) FROM table_list_entry_cache WHERE table_lower = 't_unlisted'`).Scan(&n))
		assert.Zero(t, n)
		assert.Equal(t, timeNS(timesRecent), storedEntryTimes(t, s, "ds_a", "").modified)
	})
}

func TestBuildInfoSchemaTimesSQL(t *testing.T) {
	t.Parallel()

	for _, build := range []func(string, string, int, bool) (string, error){buildSchemataTimesSQL, buildTableStorageTimesSQL} {
		sqlText, err := build("example.com:proj", "region-EU", 10, true)
		require.NoError(t, err)
		assert.Contains(t, sqlText, "`example.com:proj`.`region-eu`.INFORMATION_SCHEMA.")
		assert.Contains(t, sqlText, "TIMESTAMP_MICROS(@w)")
		identity := "schema_name"
		if strings.Contains(sqlText, "TABLE_STORAGE") {
			identity = "CONCAT(table_schema, '.', table_name)"
		}
		assert.Contains(t, sqlText, "= TIMESTAMP_MICROS(@w) AND "+identity+" > @key")
		assert.Contains(t, sqlText, "ASC, "+identity+" ASC")
		assert.Contains(t, sqlText, "LIMIT 11")

		_, err = build("proj", "us; DROP", 10, false)
		require.ErrorIs(t, err, ErrInvalidTableRef)
	}

	sqlText, params, err := buildDatasetTablesTimesSQL("proj", []string{"a", "_temp", "b"}, []timesWatermark{{ns: int64(objectTimesWatermarkSlack + 5*time.Millisecond)}, {}, {ns: int64(objectTimesWatermarkSlack + 7*time.Millisecond)}}, 9)
	require.NoError(t, err)
	assert.Contains(t, sqlText, "`proj`.`a`.__TABLES__")
	assert.NotContains(t, sqlText, "_temp", "temporary datasets are skipped")
	assert.Contains(t, sqlText, "`proj`.`b`.__TABLES__\n          WHERE last_modified_time > @w2")
	assert.Contains(t, sqlText, "LIMIT 10")
	assert.Contains(t, sqlText, "ORDER BY t_ms ASC, dataset_id ASC, table_id ASC")
	assert.Equal(t, []bqQueryParam{int64QueryParam("w0", 5), int64QueryParam("w2", 7)}, params)

	_, _, err = buildDatasetTablesTimesSQL("proj", []string{"bad-ds"}, []timesWatermark{{}}, 9)
	require.ErrorIs(t, err, ErrInvalidTableRef)
	_, _, err = buildDatasetTablesTimesSQL("proj", nil, nil, 9)
	require.ErrorIs(t, err, ErrInvalidTableRef)
	_, _, err = buildDatasetTablesTimesSQL("proj", []string{"_temp"}, []timesWatermark{{}}, 9)
	require.ErrorIs(t, err, ErrInvalidTableRef)
}

// A time received for a table or dataset the cache has not listed yet is
// kept and applied when the listing arrives, even after the watermark has
// moved past it.
func TestObjectTimesKeptForObjectsListedLater(t *testing.T) {
	t.Parallel()

	t3Mod := timesNow.Add(-5 * time.Hour)
	seed := func(f *timesFake) {
		f.storage = []timesFakeRow{
			{ds: "ds_a", tbl: "t3", created: timesOld, modified: t3Mod},
			{ds: "ds_a", tbl: "t1", created: timesOld, modified: timesRecent},
		}
		f.schemata = []timesFakeRow{{ds: "ds_c", created: timesOld, modified: t3Mod}}
	}
	listLater := func(s *Store) {
		s.PutTableList("corp-prod", "ds_a", []TableSummary{
			{Ref: viewRef("t1"), Type: TableTypeTable, CreationTime: timesOld},
			{Ref: viewRef("t3"), Type: TableTypeTable, CreationTime: timesOld},
		})
		s.PutDatasetList("corp-prod", []DatasetSummary{
			{Ref: DatasetRef{Project: "corp-prod", Dataset: "ds_a"}, Location: "US", CreationTime: timesOld},
			{Ref: DatasetRef{Project: "corp-prod", Dataset: "ds_c"}, Location: "US", CreationTime: timesOld},
		})
	}
	window := TimeWindow{Since: t3Mod.Add(-time.Minute), Until: t3Mod.Add(time.Minute)}

	for _, listedFirst := range []bool{false, true} {
		f := newTimesFake(t)
		f.set(seed)
		clock := newTimesClock()
		s := defaultTimesStore(t, f, clock)
		if listedFirst {
			listLater(s) // control: listed before the run
		}

		_, err := s.RefreshObjectTimes(t.Context(), ObjectTimesRequest{})
		require.NoError(t, err)
		if !listedFirst {
			listLater(s)
		}

		clock.advance(24*time.Hour + time.Second)
		_, err = s.RefreshObjectTimes(t.Context(), ObjectTimesRequest{})
		require.NoError(t, err)
		require.Greater(t, paramValue(f.queries(viewStorage)[1], "w"), t3Mod.UnixMicro(), "the second run no longer reads t3")

		assert.Equal(t, timeNS(t3Mod), storedEntryTimes(t, s, "ds_a", "t3").modified, "listed first: %v", listedFirst)
		assert.Equal(t, timeNS(t3Mod), storedEntryTimes(t, s, "ds_c", "").modified, "listed first: %v", listedFirst)
		ids := windowHitIDs(s.SearchCached(SearchRequest{Predicate: SearchPredicate{Window: window}, Limit: 50}).Hits)
		assert.Contains(t, ids, "table:t3", "listed first: %v", listedFirst)
		assert.Contains(t, ids, "dataset:ds_c", "listed first: %v", listedFirst)
	}
}

// A stored time for an earlier incarnation of a table (another creation
// time) does not reach the table listed now.
func TestStoredTimesIgnoreEarlierIncarnation(t *testing.T) {
	t.Parallel()

	f := newTimesFake(t)
	f.set(func(f *timesFake) {
		f.storage = []timesFakeRow{{ds: "ds_a", tbl: "t9", created: timesOld, modified: timesRecent}}
	})
	s := defaultTimesStore(t, f, newTimesClock())
	_, err := s.RefreshObjectTimes(t.Context(), ObjectTimesRequest{})
	require.NoError(t, err)

	recreated := timesNow.Add(-time.Minute)
	s.PutTableList("corp-prod", "ds_a", []TableSummary{{Ref: viewRef("t9"), Type: TableTypeTable, CreationTime: recreated}})
	got := storedEntryTimes(t, s, "ds_a", "t9")
	assert.Equal(t, timeNS(recreated), got.created)
	assert.Zero(t, got.modified)
}

// RefreshInformationSchema makes the next run a full one, which restores
// times an older bqlang erased when it rewrote a listing.
func TestRefreshInformationSchemaResetsTimesWatermarks(t *testing.T) {
	t.Parallel()

	f := newTimesFake(t)
	f.set(func(f *timesFake) {
		f.storage = []timesFakeRow{{ds: "ds_a", tbl: "t1", created: timesOld, modified: timesRecent}}
	})
	clock := newTimesClock()
	s := defaultTimesStore(t, f, clock)
	_, err := s.RefreshObjectTimes(t.Context(), ObjectTimesRequest{})
	require.NoError(t, err)

	// An older bqlang rewrote the listing without the time columns.
	_, err = openRawCacheDB(t, s.opts.CacheDir).ExecContext(t.Context(),
		`UPDATE table_list_entry_cache SET creation_ns = 0, modified_ns = 0; DELETE FROM stored_table_times`)
	require.NoError(t, err)

	clock.advance(24*time.Hour + time.Second)
	_, _ = s.RefreshInformationSchema(t.Context(), []string{"US"})
	// The fake answers the TABLES query with no rows; list t1 again.
	s.PutTableList("corp-prod", "ds_a", []TableSummary{{Ref: viewRef("t1"), Type: TableTypeTable, CreationTime: timesOld}})
	_, err = s.RefreshObjectTimes(t.Context(), ObjectTimesRequest{})
	require.NoError(t, err)

	q := f.queries(viewStorage)
	require.Len(t, q, 2)
	assert.Equal(t, int64(0), paramValue(q[1], "w"), "a full read after RefreshInformationSchema")
	assert.Equal(t, timeNS(timesRecent), storedEntryTimes(t, s, "ds_a", "t1").modified)
}

// A caller whose pairs a cancelled run covers waits for that run to end and
// then runs its own, instead of joining it and getting its cancellation.
func TestObjectTimesDoesNotJoinCancelledRun(t *testing.T) {
	t.Parallel()

	f := newTimesFake(t)
	s := defaultTimesStore(t, f, newTimesClock())

	stale := &objectTimesRun{
		pairs:     map[string]struct{}{liveColumnsKey("corp-prod", "US"): {}},
		done:      make(chan struct{}),
		cancel:    func() {},
		cancelled: true,
	}
	s.objectTimes.mu.Lock()
	s.objectTimes.run = stale
	s.objectTimes.mu.Unlock()

	done := make(chan error, 1)
	go func() {
		_, err := s.RefreshObjectTimes(t.Context(), ObjectTimesRequest{})
		done <- err
	}()

	select {
	case err := <-done:
		t.Fatalf("the call joined a cancelled run: %v", err)
	case <-time.After(100 * time.Millisecond):
	}

	s.objectTimes.mu.Lock()
	s.objectTimes.run = nil
	s.objectTimes.mu.Unlock()
	close(stale.done)

	require.NoError(t, <-done)
	assert.Len(t, f.queries(viewSchemata), 1, "it ran the pair itself")
}

// Times applied before a run stops (here, a rate limit on the next pair)
// still reach the views that read those tables.
func TestObjectTimesEarlyStopStillRecomputesViews(t *testing.T) {
	t.Parallel()

	f := newTimesFake(t)
	first, later := timesNow.Add(-5*time.Hour), timesNow.Add(-time.Hour)
	f.set(func(f *timesFake) {
		f.storage = []timesFakeRow{{ds: "ds_a", tbl: "t1", created: timesOld, modified: first}}
	})
	clock := newTimesClock()
	s := defaultTimesStore(t, f, clock)
	s.PutTableList("corp-prod", "ds_a", []TableSummary{
		{Ref: viewRef("t1"), Type: TableTypeTable, CreationTime: timesOld},
		{Ref: viewRef("v"), Type: TableTypeView},
	})
	putView(s, viewRef("v"), "SELECT * FROM `corp-prod.ds_a.t1`", time.Time{})

	_, err := s.RefreshObjectTimes(t.Context(), ObjectTimesRequest{Locations: []string{"US"}})
	require.NoError(t, err)
	_, base := lineageStatus(t, s, viewRef("v"))
	require.Equal(t, timeNS(first), base)

	f.set(func(f *timesFake) {
		f.storage = []timesFakeRow{{ds: "ds_a", tbl: "t1", created: timesOld, modified: later}}
		f.status[viewSchemata+"@EU"], f.reason[viewSchemata+"@EU"] = http.StatusTooManyRequests, "rateLimitExceeded"
	})
	clock.advance(24*time.Hour + time.Second)
	_, err = s.RefreshObjectTimes(t.Context(), ObjectTimesRequest{Locations: []string{"US", "EU"}})
	require.ErrorIs(t, err, ErrRateLimited)

	_, base = lineageStatus(t, s, viewRef("v"))
	assert.Equal(t, timeNS(later), base)
}

// The copy error goes once the caller stops passing a copy.
func TestPartitionsCopyErrorClearedWithoutCopy(t *testing.T) {
	t.Parallel()

	f := newTimesFake(t)
	f.set(func(f *timesFake) { f.status[viewCopy], f.reason[viewCopy] = http.StatusForbidden, "accessDenied" })
	s := defaultTimesStore(t, f, newTimesClock())

	_, err := s.RefreshObjectTimes(t.Context(), copyRequest())
	require.NoError(t, err)
	require.NotEmpty(t, s.CatalogIndexStatus().ObjectTimes.CopyError)

	_, err = s.RefreshObjectTimes(t.Context(), copyRequest())
	require.NoError(t, err)
	assert.NotEmpty(t, s.CatalogIndexStatus().ObjectTimes.CopyError, "control: still configured")

	_, err = s.RefreshObjectTimes(t.Context(), ObjectTimesRequest{})
	require.NoError(t, err)
	assert.Empty(t, s.CatalogIndexStatus().ObjectTimes.CopyError)
}

func TestObjectTimesResumeTiesAfterRestart(t *testing.T) {
	t.Parallel()
	for _, fallback := range []bool{false, true} {
		t.Run(fmt.Sprintf("fallback=%t", fallback), func(t *testing.T) {
			t.Parallel()
			f := newTimesFake(t)
			clock := newTimesClock()
			opts := timesStoreOpts{cacheDir: t.TempDir(), useIS: true, maxRows: 1}
			f.set(func(f *timesFake) {
				f.schemata = []timesFakeRow{{ds: "ds_b", created: timesRecent}, {ds: "ds_a", created: timesRecent}}
				rows := []timesFakeRow{{ds: "ds_b", tbl: "t2", created: timesOld, modified: timesRecent}, {ds: "ds_a", tbl: "t3", created: timesOld, modified: timesRecent}, {ds: "ds_a", tbl: "t1", created: timesOld, modified: timesRecent}}
				if fallback {
					f.status[viewStorage], f.reason[viewStorage] = http.StatusForbidden, "accessDenied"
					f.tables = rows
				} else {
					f.storage = rows
				}
			})
			for i := range 3 {
				s := timesStore(t, f, clock, opts)
				s.PutTableList("corp-prod", "ds_a", []TableSummary{{Ref: viewRef("t1"), CreationTime: timesOld}, {Ref: viewRef("t3"), CreationTime: timesOld}})
				out, err := s.RefreshObjectTimes(t.Context(), ObjectTimesRequest{})
				require.NoError(t, err)
				require.Zero(t, out.Failed)
				if i == 0 {
					require.True(t, out.Capped)
					assert.Zero(t, storedEntryTimes(t, s, "ds_a", "t3").modified)
				}
				if i == 1 {
					assert.Equal(t, timeNS(timesRecent), storedEntryTimes(t, s, "ds_b", "").created)
					assert.Equal(t, timeNS(timesRecent), storedEntryTimes(t, s, "ds_a", "t3").modified)
				}
				if i == 2 {
					assert.Equal(t, timeNS(timesRecent), storedEntryTimes(t, s, "ds_b", "t2").modified)
				}
				require.NoError(t, s.Close())
				clock.advance(25 * time.Hour)
			}
		})
	}
}

func TestObjectTimesRotateAfterRestart(t *testing.T) {
	t.Parallel()
	for _, delay := range []time.Duration{0, 25 * time.Hour} {
		t.Run(delay.String(), func(t *testing.T) {
			t.Parallel()
			f := newTimesFake(t)
			clock := newTimesClock()
			opts := timesStoreOpts{cacheDir: t.TempDir(), useIS: true}
			req := ObjectTimesRequest{Locations: []string{"US", "EU", "asia-northeast1"}}
			for range 2 {
				s := timesStore(t, f, clock, opts)
				s.objectTimes.maxPairs = 2
				out, err := s.RefreshObjectTimes(t.Context(), req)
				require.NoError(t, err)
				require.LessOrEqual(t, out.Queried, 2)
				require.NoError(t, s.Close())
				clock.advance(delay)
			}
			queries := f.queries(viewSchemata)
			require.GreaterOrEqual(t, len(queries), 3)
			assert.Equal(t, "asia-northeast1", queries[2].Location)
		})
	}
}

func TestObjectTimesFallbackRotateAfterRestart(t *testing.T) {
	t.Parallel()
	for _, denied := range []bool{false, true} {
		t.Run(fmt.Sprintf("denied=%t", denied), func(t *testing.T) {
			t.Parallel()
			f := newTimesFake(t)
			clock := newTimesClock()
			opts := timesStoreOpts{cacheDir: t.TempDir(), useIS: true}
			f.set(func(f *timesFake) {
				f.status[viewStorage], f.reason[viewStorage] = http.StatusForbidden, "accessDenied"
				f.badDS["ds_a"] = denied
				f.tables = []timesFakeRow{{ds: "ds_b", tbl: "t2", created: timesOld, modified: timesRecent}}
			})
			for i := range 2 {
				s := timesStore(t, f, clock, opts)
				s.objectTimes.maxDatasetQueries = 1
				if !denied {
					s.objectTimes.datasetBatch = 1
				}
				out, err := s.RefreshObjectTimes(t.Context(), ObjectTimesRequest{})
				require.NoError(t, err)
				require.Len(t, f.queries(viewTables), i+1)
				if i == 0 {
					assert.True(t, out.Capped)
				} else {
					assert.Equal(t, timeNS(timesRecent), storedEntryTimes(t, s, "ds_b", "t2").modified)
				}
				require.NoError(t, s.Close())
				clock.advance(25 * time.Hour)
			}
		})
	}
}

func TestObjectTimesCappedInsideSlack(t *testing.T) {
	t.Parallel()
	f := newTimesFake(t)
	clock := newTimesClock()
	s := timesStore(t, f, clock, timesStoreOpts{cacheDir: t.TempDir(), useIS: true, maxRows: 1})
	first := timesRecent.Add(-time.Minute)
	s.writeWatermarkAfter("corp-prod", "us#table_storage", timeNS(timesRecent), false, "")
	f.set(func(f *timesFake) {
		f.storage = []timesFakeRow{{ds: "ds_a", tbl: "t1", created: timesOld, modified: first}, {ds: "ds_b", tbl: "t2", created: timesOld, modified: first}}
	})
	for range 2 {
		out, err := s.RefreshObjectTimes(t.Context(), ObjectTimesRequest{})
		require.NoError(t, err)
		require.Equal(t, 1, out.Rows)
		clock.advance(25 * time.Hour)
	}
	assert.Equal(t, timeNS(first), storedEntryTimes(t, s, "ds_b", "t2").modified)
	mark := s.readWatermark("corp-prod", "us#table_storage")
	assert.False(t, mark.capped)
	assert.Equal(t, timeNS(timesRecent), mark.ns)
}

func TestObjectTimesPlanningBounds(t *testing.T) {
	t.Parallel()
	opts := bqconfig.DefaultLSPOptions()
	opts.BigQueryAPIEnabled = true
	opts.CacheDir = t.TempDir()
	s, err := NewStore(opts, WithIndexConfig(IndexConfig{BillingProject: "synthetic-billing", UseInformationSchema: true}))
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	const width = 128
	projects := make([]string, maxObjectTimesCandidates/width)
	locations := make([]string, width+1)
	for i := range projects {
		projects[i] = fmt.Sprintf("synthetic-project-%d", i)
	}
	for i := range locations {
		locations[i] = fmt.Sprintf("region-%d", i)
	}
	req := ObjectTimesRequest{Projects: projects, Locations: locations[:width]}
	plan, err := s.planObjectTimes(req)
	require.NoError(t, err)
	assert.Len(t, plan.pairs, maxObjectTimesCandidates)
	assert.Len(t, plan.due, maxObjectTimesPairs)
	assert.True(t, plan.report.Capped)
	req.Locations = locations
	_, err = s.RefreshObjectTimes(t.Context(), req)
	require.ErrorIs(t, err, ErrObjectTimesUnavailable)
	require.ErrorContains(t, err, strconv.Itoa(maxObjectTimesCandidates))

	name := strings.Repeat("a", maxObjectTimesNameBytes)
	_, err = s.objectTimesTargets([]string{name}, []string{name})
	require.NoError(t, err)
	for _, pair := range [][2]string{{name + "b", name}, {name, name + "b"}} {
		_, err = s.objectTimesTargets([]string{pair[0]}, []string{pair[1]})
		require.ErrorIs(t, err, ErrObjectTimesUnavailable)
		require.ErrorContains(t, err, strconv.Itoa(maxObjectTimesNameBytes))
	}
}

func TestObjectTimesInferredBounds(t *testing.T) {
	t.Parallel()
	s := newDiskOnlyStore(t, t.TempDir(), newTimesClock().now)
	const project = "synthetic-project"
	rows := make([]DatasetSummary, maxObjectTimesDatasetChecks+1)
	for i := range rows {
		rows[i] = DatasetSummary{Ref: DatasetRef{Project: project, Dataset: "synthetic_ds"}, Location: "US"}
	}
	infer := func(n int) ([]liveColumnsTarget, error) {
		s.mu.Lock()
		s.datasetLists[project] = datasetListCacheEntry{summaries: rows[:n]}
		s.mu.Unlock()
		return s.objectTimesTargets([]string{project}, nil)
	}
	pairs, err := infer(maxObjectTimesDatasetChecks)
	require.NoError(t, err)
	assert.Equal(t, []liveColumnsTarget{{project: project, location: "US"}}, pairs)
	_, err = infer(maxObjectTimesDatasetChecks + 1)
	require.ErrorIs(t, err, ErrObjectTimesUnavailable)
	require.ErrorContains(t, err, strconv.Itoa(maxObjectTimesDatasetChecks))
	for i := range maxObjectTimesCandidates + 1 {
		rows[i].Location = fmt.Sprintf("region-%d", i)
	}
	pairs, err = infer(maxObjectTimesCandidates)
	require.NoError(t, err)
	assert.Len(t, pairs, maxObjectTimesCandidates)
	_, err = infer(maxObjectTimesCandidates + 1)
	require.ErrorIs(t, err, ErrObjectTimesUnavailable)
	require.ErrorContains(t, err, strconv.Itoa(maxObjectTimesCandidates))
}

func TestObjectTimesDatasetCursorAfterRemoval(t *testing.T) {
	t.Parallel()
	names := []string{"ds_a", "ds_c", "ds_d"}
	for _, last := range []string{"ds_a", "ds_b"} {
		assert.Equal(t, []string{"ds_c", "ds_d", "ds_a"}, datasetsAfter(names, last))
	}
	assert.Equal(t, names, datasetsAfter(names, "ds_d"))
}

func TestObjectTimesResumePartialDatasetBatch(t *testing.T) {
	t.Parallel()
	f := newTimesFake(t)
	clock := newTimesClock()
	opts := timesStoreOpts{cacheDir: t.TempDir(), useIS: true, maxRows: 1}
	next := timesRecent.Add(time.Minute)
	f.set(func(f *timesFake) {
		f.status[viewStorage], f.reason[viewStorage] = http.StatusForbidden, "accessDenied"
		f.tables = []timesFakeRow{
			{ds: "ds_a", tbl: "a1", created: timesOld, modified: timesRecent},
			{ds: "ds_a", tbl: "a2", created: timesOld, modified: timesRecent},
			{ds: "ds_b", tbl: "t2", created: timesOld, modified: next},
			{ds: "ds_c", tbl: "c1", created: timesOld, modified: timesRecent},
		}
	})
	for day, want := range []string{"", "", "ds_b", ""} {
		s := timesStore(t, f, clock, opts)
		s.objectTimes.datasetBatch = 2
		project := s.currentIndexConfig().PriorityProjects[0]
		s.PutDatasetList(project, []DatasetSummary{
			{Ref: DatasetRef{Project: project, Dataset: "ds_a"}, Location: "US"},
			{Ref: DatasetRef{Project: project, Dataset: "ds_b"}, Location: "US"},
			{Ref: DatasetRef{Project: project, Dataset: "ds_c"}, Location: "US"},
		})
		if day == 3 {
			f.set(func(f *timesFake) { f.tables = nil })
		}
		out, err := s.RefreshObjectTimes(t.Context(), ObjectTimesRequest{})
		require.NoError(t, err)
		require.Equal(t, day < 3, out.Capped)
		require.Equal(t, want, s.readWatermark(project, "us#tables_batch").lastKey)
		if day == 2 {
			require.Equal(t, timeNS(next), storedEntryTimes(t, s, "ds_b", "t2").modified)
		}
		require.NoError(t, s.Close())
		clock.advance(25 * time.Hour)
	}
}

func TestObjectTimesPairCursorFollowsIdentity(t *testing.T) {
	t.Parallel()
	f := newTimesFake(t)
	clock := newTimesClock()
	opts := timesStoreOpts{cacheDir: t.TempDir(), useIS: true}
	req := ObjectTimesRequest{Projects: []string{"synthetic-first"}, Locations: []string{"US", "EU"}}
	s := timesStore(t, f, clock, opts)
	s.objectTimes.maxPairs = 1
	out, err := s.RefreshObjectTimes(t.Context(), req)
	require.NoError(t, err)
	require.True(t, out.Capped)
	require.NoError(t, s.Close())

	clock.advance(25 * time.Hour)
	s = timesStore(t, f, clock, opts)
	req.Projects = []string{"synthetic-second", "synthetic-first"}
	req.Locations = []string{"EU", "US"}
	plan, err := s.planObjectTimes(req)
	require.NoError(t, err)
	require.NotEmpty(t, plan.due)
	require.Equal(t, liveColumnsTarget{project: "synthetic-first", location: "EU"}, plan.due[0])
	out, err = s.RefreshObjectTimes(t.Context(), req)
	require.NoError(t, err)
	require.False(t, out.Capped)
	require.Empty(t, s.readWatermark(plan.billing, "#pairs#").lastKey)
}

func TestObjectTimesInferredCacheOverlap(t *testing.T) {
	t.Parallel()
	s := newDiskOnlyStore(t, t.TempDir(), newTimesClock().now)
	const project = "synthetic-project"
	ds := DatasetSummary{Ref: DatasetRef{Project: project, Dataset: "Sales"}, Location: "US"}
	s.PutDatasetList(project, []DatasetSummary{ds})
	require.Len(t, s.disk.listCachedDatasetSummariesForProject(project, 1), 1)
	rows := make([]DatasetSummary, maxObjectTimesDatasetChecks)
	for i := range rows {
		rows[i] = DatasetSummary{Ref: DatasetRef{Project: project, Dataset: fmt.Sprintf("d_%d", i)}, Location: "EU"}
	}
	rows[0] = ds
	s.mu.Lock()
	s.datasetLists[project] = datasetListCacheEntry{summaries: rows}
	s.mu.Unlock()
	pairs, err := s.objectTimesTargets([]string{project}, nil)
	require.NoError(t, err)
	require.Len(t, pairs, 2)
	// The disk row is now distinct, pushing the total over the limit.
	s.mu.Lock()
	rows[0].Ref.Dataset = "sales"
	s.mu.Unlock()
	_, err = s.objectTimesTargets([]string{project}, nil)
	require.ErrorIs(t, err, ErrObjectTimesUnavailable)
}

func TestDatasetFallbackCaseSensitive(t *testing.T) {
	t.Parallel()
	clock := newTimesClock()
	s := newDiskOnlyStore(t, t.TempDir(), clock.now)
	const project = "synthetic-project"
	s.PutDatasetList(project, []DatasetSummary{
		{Ref: DatasetRef{Project: project, Dataset: "Sales"}, Location: "US"},
		{Ref: DatasetRef{Project: project, Dataset: "sales"}, Location: "US"},
	})
	target := liveColumnsTarget{project: project, location: "US"}
	for _, scope := range []string{infoSchemaColumnsDatasetScope, storageDatasetScope, viewsDatasetScope} {
		list := func() []string { return s.indexer.liveColumnsDatasets(project, target, clock.now(), scope) }
		require.Equal(t, []string{"Sales", "sales"}, list())
		s.indexer.putIndexMetaScope(scope, project, project, "Sales", errAccessDenied, clock.now())
		require.Equal(t, []string{"sales"}, list())
	}
	for _, ds := range []string{"Sales", "sales"} {
		s.writeWatermarkAfter(project, datasetTablesWatermarkKey(ds), timeNS(timesRecent), true, ds+"_fact")
	}
	for _, ds := range []string{"Sales", "sales"} {
		require.Equal(t, ds+"_fact", s.readWatermark(project, datasetTablesWatermarkKey(ds)).lastKey)
	}
}
