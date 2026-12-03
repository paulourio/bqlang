package catalog_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
)

type queryJobPayload struct {
	Query              string            `json:"query"`
	UseLegacySQL       bool              `json:"useLegacySql"`
	MaxResults         int64             `json:"maxResults"`
	Location           string            `json:"location"`
	MaximumBytesBilled string            `json:"maximumBytesBilled"`
	Labels             map[string]string `json:"labels"`
}

var sqlDateGEPattern = regexp.MustCompile(`>=\s*'(\d{4}-\d{2}-\d{2})'`)

func TestLatestPartitionExactInformationSchemaAndOptions(t *testing.T) {
	t.Parallel()

	viewRef := catalog.TableRef{Project: "proj", Dataset: "analytics", Table: "v_events"}
	baseRef := catalog.TableRef{Project: "proj", Dataset: "raw", Table: "events"}

	var (
		mu             sync.Mutex
		capturedQuery  queryJobPayload
		pollCount      atomic.Int32
		queryPostCount atomic.Int32
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/queries"):
			queryPostCount.Add(1)
			var p queryJobPayload
			_ = json.NewDecoder(r.Body).Decode(&p)
			mu.Lock()
			capturedQuery = p
			mu.Unlock()

			// First call returns incomplete job to verify polling GET /queries/{jobId}.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jobComplete": false,
				"jobReference": map[string]string{
					"projectId": "bill-proj",
					"jobId":     "job-part-1",
					"location":  "US",
				},
			})

		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/queries/job-part-1"):
			pollCount.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jobComplete": true,
				"rows": []map[string]any{
					{"f": []map[string]any{{"v": "20261126"}}},
				},
			})

		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/jobs"):
			sql := decodeDryRunSQL(r)
			if !strings.Contains(sql, "WHERE") {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"error": map[string]any{
						"code":    400,
						"message": "Cannot query over table 'proj.raw.events' without a filter over column(s) 'event_date' that can be used for partition elimination",
					},
				})
				return
			}

			// Baseline dry run returns referencedTables = [baseRef].
			writeDryRunOK(w, 0, baseRef)

		default:
			writeTableMetaJSON(w, &catalog.TableMeta{
				Ref:  viewRef,
				Type: catalog.TableTypeView,
				Schema: []catalog.ColumnMeta{
					{Name: "event_date", Type: "DATE"},
					{Name: "payload", Type: "STRING"},
				},
			})
		}
	}))
	t.Cleanup(srv.Close)

	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	store := newViewProbeTestStore(t, srv.URL, t.TempDir(), catalog.WithClock(func() time.Time { return now }))
	t.Cleanup(func() { _ = store.Close() })

	res, err := store.LatestPartition(t.Context(), viewRef, catalog.LatestPartitionOptions{
		BillingProject: "bill-proj",
		Location:       "US",
		MaxBytesBilled: 1 << 30,
		Labels:         map[string]string{"client": "bqui", "op": "preview"},
		MaxWait:        5 * time.Second,
	})
	require.NoError(t, err)
	require.NotNil(t, res)

	assert.True(t, res.HasPartition)
	assert.True(t, res.HasData)
	assert.Equal(t, "event_date", res.Column)
	assert.Equal(t, "'2026-11-26'", res.Since)
	assert.Equal(t, "`event_date` >= '2026-11-26'", res.FilterSQL)
	assert.Equal(t, catalog.LatestPartitionSourceInformationSchema, res.Source)
	assert.Equal(t, "20261126", res.PartitionID)
	require.NotNil(t, res.BaseTable)
	assert.Equal(t, baseRef, *res.BaseTable)

	assert.Equal(t, int32(1), queryPostCount.Load())
	assert.Equal(t, int32(1), pollCount.Load())

	mu.Lock()
	gotQuery := capturedQuery
	mu.Unlock()
	assert.Contains(t, gotQuery.Query, "`proj.raw.INFORMATION_SCHEMA.PARTITIONS`")
	assert.Contains(t, gotQuery.Query, "table_name = 'events'")
	assert.False(t, gotQuery.UseLegacySQL)
	assert.Equal(t, int64(1), gotQuery.MaxResults)
	assert.Equal(t, "US", gotQuery.Location)
	assert.Equal(t, "1073741824", gotQuery.MaximumBytesBilled)
	assert.Equal(t, map[string]string{"client": "bqui", "op": "preview"}, gotQuery.Labels)
}

func TestLatestPartitionSilentFallbackAndSearchOrder(t *testing.T) {
	t.Parallel()

	today := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	todayMidnight := time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)

	cases := []struct {
		name           string
		dataAgeDays    int // -1 means no data in any window
		colType        string
		baselineBytes  int64
		infoSchemaCode int
		wantOrder      []int
		wantHasData    bool
		wantWindow     int
		wantSource     catalog.LatestPartitionSource
		wantFilterSQL  string
	}{
		{
			name:           "recent today narrows 15 -> 1",
			dataAgeDays:    0,
			colType:        "DATE",
			baselineBytes:  50_000, // simulates joined unpartitioned table
			infoSchemaCode: http.StatusForbidden,
			wantOrder:      []int{15, 1},
			wantHasData:    true,
			wantWindow:     1,
			wantSource:     catalog.LatestPartitionSourceDryRunSearch,
			wantFilterSQL:  "`event_date` >= '2026-12-02'",
		},
		{
			name:           "5 days ago narrows 15 -> 1 -> 7",
			dataAgeDays:    5,
			colType:        "DATE",
			baselineBytes:  0,
			infoSchemaCode: http.StatusNotFound,
			wantOrder:      []int{15, 1, 7},
			wantHasData:    true,
			wantWindow:     7,
			wantSource:     catalog.LatestPartitionSourceDryRunSearch,
			wantFilterSQL:  "`event_date` >= '2026-11-26'",
		},
		{
			name:           "12 days ago narrows 15 -> 1 -> 7 and keeps 15",
			dataAgeDays:    12,
			colType:        "DATE",
			baselineBytes:  0,
			infoSchemaCode: http.StatusInternalServerError, // any failure silently falls back
			wantOrder:      []int{15, 1, 7},
			wantHasData:    true,
			wantWindow:     15,
			wantSource:     catalog.LatestPartitionSourceDryRunSearch,
			wantFilterSQL:  "`event_date` >= '2026-11-18'",
		},
		{
			name:           "25 days ago widens 15 -> 31",
			dataAgeDays:    25,
			colType:        "DATE",
			baselineBytes:  0,
			infoSchemaCode: http.StatusForbidden,
			wantOrder:      []int{15, 31},
			wantHasData:    true,
			wantWindow:     31,
			wantSource:     catalog.LatestPartitionSourceDryRunSearch,
			wantFilterSQL:  "`event_date` >= '2026-11-02'",
		},
		{
			name:           "80 days ago widens 15 -> 31 -> 61 -> 91",
			dataAgeDays:    80,
			colType:        "DATE",
			baselineBytes:  10_000,
			infoSchemaCode: http.StatusForbidden,
			wantOrder:      []int{15, 31, 61, 91},
			wantHasData:    true,
			wantWindow:     91,
			wantSource:     catalog.LatestPartitionSourceDryRunSearch,
			wantFilterSQL:  "`event_date` >= '2026-09-03'",
		},
		{
			name:           "500 days ago widens all the way to 1080",
			dataAgeDays:    500,
			colType:        "DATE",
			baselineBytes:  0,
			infoSchemaCode: http.StatusForbidden,
			wantOrder:      []int{15, 31, 61, 91, 180, 365, 1080},
			wantHasData:    true,
			wantWindow:     1080,
			wantSource:     catalog.LatestPartitionSourceDryRunSearch,
			wantFilterSQL:  "`event_date` >= '2023-12-19'",
		},
		{
			name:           "no data in 1080 days returns DATE fallback filter",
			dataAgeDays:    -1,
			colType:        "DATE",
			baselineBytes:  25_000,
			infoSchemaCode: http.StatusForbidden,
			wantOrder:      []int{15, 31, 61, 91, 180, 365, 1080},
			wantHasData:    false,
			wantWindow:     0,
			wantSource:     catalog.LatestPartitionSourceFallback,
			wantFilterSQL:  "`event_date` < CURRENT_DATE()",
		},
		{
			name:           "no data on TIMESTAMP column returns CURRENT_TIMESTAMP fallback",
			dataAgeDays:    -1,
			colType:        "TIMESTAMP",
			baselineBytes:  0,
			infoSchemaCode: http.StatusForbidden,
			wantOrder:      []int{15, 31, 61, 91, 180, 365, 1080},
			wantHasData:    false,
			wantWindow:     0,
			wantSource:     catalog.LatestPartitionSourceFallback,
			wantFilterSQL:  "`event_date` < CURRENT_TIMESTAMP()",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			viewRef := catalog.TableRef{Project: "proj", Dataset: "ds", Table: "v_auth"}
			baseRef := catalog.TableRef{Project: "proj", Dataset: "private", Table: "base"}

			var (
				orderMu sync.Mutex
				order   []int
			)

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")

				switch {
				case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/queries"):
					w.WriteHeader(tc.infoSchemaCode)
					_, _ = w.Write([]byte(`{"error":{"code":403,"message":"Access Denied"}}`))

				case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/jobs"):
					sql := decodeDryRunSQL(r)
					if !strings.Contains(sql, "WHERE") {
						w.WriteHeader(http.StatusBadRequest)
						_ = json.NewEncoder(w).Encode(map[string]any{
							"error": map[string]any{
								"code":    400,
								"message": "Cannot query over table 'proj.private.base' without a filter over column(s) 'event_date' that can be used for partition elimination",
							},
						})
						return
					}

					m := sqlDateGEPattern.FindStringSubmatch(sql)
					if len(m) != 2 {
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					dt, err := time.Parse("2006-01-02", m[1])
					if err != nil {
						w.WriteHeader(http.StatusBadRequest)
						return
					}

					// Baseline query targets +2 years (2028-06-15).
					if dt.After(todayMidnight) {
						writeDryRunOK(w, tc.baselineBytes, baseRef)
						return
					}

					days := int(todayMidnight.Sub(dt).Hours() / 24)
					orderMu.Lock()
					order = append(order, days)
					orderMu.Unlock()

					bytes := tc.baselineBytes
					if tc.dataAgeDays >= 0 && days >= tc.dataAgeDays {
						bytes += 1024 * 1024 // partition has data strictly above baseline
					}

					writeDryRunOK(w, bytes, baseRef)

				default:
					writeTableMetaJSON(w, &catalog.TableMeta{
						Ref:  viewRef,
						Type: catalog.TableTypeView,
						Schema: []catalog.ColumnMeta{
							{Name: "event_date", Type: tc.colType},
							{Name: "payload", Type: "STRING"},
						},
					})
				}
			}))
			t.Cleanup(srv.Close)

			store := newViewProbeTestStore(t, srv.URL, t.TempDir(), catalog.WithClock(func() time.Time { return today }))
			t.Cleanup(func() { _ = store.Close() })

			res, err := store.LatestPartition(t.Context(), viewRef, catalog.LatestPartitionOptions{MaxWait: 5 * time.Second})
			require.NoError(t, err)
			require.NotNil(t, res)

			orderMu.Lock()
			gotOrder := append([]int(nil), order...)
			orderMu.Unlock()

			assert.Equal(t, tc.wantOrder, gotOrder)
			assert.True(t, res.HasPartition)
			assert.Equal(t, tc.wantHasData, res.HasData)
			assert.Equal(t, tc.wantWindow, res.WindowDays)
			assert.Equal(t, tc.wantSource, res.Source)
			assert.Equal(t, tc.wantFilterSQL, res.FilterSQL)
		})
	}
}

func TestLatestPartitionStep1FallbackUnpartitionedAndRange(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)

	t.Run("unpartitioned view returns definite none", func(t *testing.T) {
		t.Parallel()

		viewRef := catalog.TableRef{Project: "proj", Dataset: "ds", Table: "v_plain"}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost {
				writeDryRunOK(w, 10*giB)
				return
			}
			writeTableMetaJSON(w, &catalog.TableMeta{
				Ref:    viewRef,
				Type:   catalog.TableTypeView,
				Schema: []catalog.ColumnMeta{{Name: "id", Type: "INT64"}},
			})
		}))
		t.Cleanup(srv.Close)

		store := newViewProbeTestStore(t, srv.URL, t.TempDir(), catalog.WithClock(func() time.Time { return now }))
		t.Cleanup(func() { _ = store.Close() })

		res, err := store.LatestPartition(t.Context(), viewRef, catalog.LatestPartitionOptions{MaxWait: 3 * time.Second})
		require.NoError(t, err)
		assert.False(t, res.HasPartition)
		assert.False(t, res.HasData)
		assert.Equal(t, catalog.LatestPartitionSourceNone, res.Source)
	})

	t.Run("range-partitioned table uses exact lookup and skips dry-run search", func(t *testing.T) {
		t.Parallel()

		tblRef := catalog.TableRef{Project: "proj", Dataset: "ds", Table: "t_range"}
		var dryRunCount atomic.Int32

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/queries"):
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jobComplete": true,
					"rows":        []map[string]any{{"f": []map[string]any{{"v": "1000"}}}},
				})
			case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/jobs"):
				dryRunCount.Add(1)
				w.WriteHeader(http.StatusInternalServerError)
			default:
				writeTableMetaJSON(w, &catalog.TableMeta{
					Ref:               tblRef,
					Type:              catalog.TableTypeTable,
					RangePartitioning: &catalog.RangePartitioning{Field: "bucket_id"},
					Schema:            []catalog.ColumnMeta{{Name: "bucket_id", Type: "INT64"}},
				})
			}
		}))
		t.Cleanup(srv.Close)

		store := newViewProbeTestStore(t, srv.URL, t.TempDir(), catalog.WithClock(func() time.Time { return now }))
		t.Cleanup(func() { _ = store.Close() })

		res, err := store.LatestPartition(t.Context(), tblRef, catalog.LatestPartitionOptions{MaxWait: 3 * time.Second})
		require.NoError(t, err)
		assert.True(t, res.HasPartition)
		assert.True(t, res.IsRange)
		assert.True(t, res.HasData)
		assert.Equal(t, "1000", res.Since)
		assert.Equal(t, "`bucket_id` >= 1000", res.FilterSQL)
		assert.Equal(t, catalog.LatestPartitionSourceInformationSchema, res.Source)
		assert.Equal(t, int32(0), dryRunCount.Load(), "range-partitioned physical table must not issue dry runs")
	})

	t.Run("step 1 falls back to direct dry run when view probe queue is blocked", func(t *testing.T) {
		t.Parallel()

		blockerRef := catalog.TableRef{Project: "proj", Dataset: "ds", Table: "v_blocker"}
		targetRef := catalog.TableRef{Project: "proj", Dataset: "ds", Table: "v_target"}
		blockerStarted := make(chan struct{})
		releaseBlocker := make(chan struct{})
		var blockerOnce sync.Once

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/queries"):
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jobComplete": true,
					"rows":        []map[string]any{{"f": []map[string]any{{"v": "20261202"}}}},
				})
			case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/jobs"):
				sql := decodeDryRunSQL(r)
				if strings.Contains(sql, "v_blocker") {
					blockerOnce.Do(func() { close(blockerStarted) })
					select {
					case <-releaseBlocker:
					case <-r.Context().Done():
						return
					}
					writeDryRunOK(w, 10*giB)
					return
				}

				if !strings.Contains(sql, "WHERE") {
					w.WriteHeader(http.StatusBadRequest)
					_ = json.NewEncoder(w).Encode(map[string]any{
						"error": map[string]any{
							"code":    400,
							"message": "Cannot query over table 'proj.raw.target' without a filter over column(s) 'dt' that can be used for partition elimination",
						},
					})
					return
				}

				writeDryRunOK(w, 0, catalog.TableRef{Project: "proj", Dataset: "raw", Table: "target"})
			default:
				if strings.Contains(r.URL.Path, "v_blocker") {
					writeTableMetaJSON(w, &catalog.TableMeta{
						Ref:    blockerRef,
						Type:   catalog.TableTypeView,
						Schema: []catalog.ColumnMeta{{Name: "dt", Type: "DATE"}},
					})
					return
				}
				writeTableMetaJSON(w, &catalog.TableMeta{
					Ref:    targetRef,
					Type:   catalog.TableTypeView,
					Schema: []catalog.ColumnMeta{{Name: "dt", Type: "DATE"}},
				})
			}
		}))
		t.Cleanup(func() {
			select {
			case <-releaseBlocker:
			default:
				close(releaseBlocker)
			}
			srv.Close()
		})

		store := newViewProbeTestStore(t, srv.URL, t.TempDir(), catalog.WithClock(func() time.Time { return now }))
		t.Cleanup(func() { _ = store.Close() })

		// Occupy the single background view-probe worker with v_blocker.
		_, ok := store.WaitForTable(t.Context(), blockerRef, 2*time.Second)
		require.True(t, ok)
		<-blockerStarted

		// MaxWait=300ms -> Step 1 waits 150ms for the probe, falls back to direct dry-run, and finishes in time.
		res, err := store.LatestPartition(t.Context(), targetRef, catalog.LatestPartitionOptions{MaxWait: 400 * time.Millisecond})
		require.NoError(t, err)
		assert.True(t, res.HasPartition)
		assert.True(t, res.HasData)
		assert.Equal(t, "'2026-12-02'", res.Since)
		assert.Equal(t, catalog.LatestPartitionSourceInformationSchema, res.Source)
	})
}

func TestLatestPartitionWaitBoundConcurrencyAndCacheTTL(t *testing.T) {
	t.Parallel()

	viewRef := catalog.TableRef{Project: "proj", Dataset: "ds", Table: "v_bound"}
	baseRef := catalog.TableRef{Project: "proj", Dataset: "raw", Table: "bound"}
	baseNow := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)

	t.Run("crosses MaxWait bound with a control just under it", func(t *testing.T) {
		t.Parallel()

		probeGate := make(chan struct{})
		queryEntered := make(chan struct{}, 1)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/queries"):
				select {
				case queryEntered <- struct{}{}:
				default:
				}
				select {
				case <-probeGate:
				case <-r.Context().Done():
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jobComplete": true,
					"rows":        []map[string]any{{"f": []map[string]any{{"v": "20261201"}}}},
				})
			case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/jobs"):
				sql := decodeDryRunSQL(r)
				if !strings.Contains(sql, "WHERE") {
					w.WriteHeader(http.StatusBadRequest)
					_ = json.NewEncoder(w).Encode(map[string]any{
						"error": map[string]any{
							"code":    400,
							"message": "Cannot query over table 'proj.raw.bound' without a filter over column(s) 'dt' that can be used for partition elimination",
						},
					})
					return
				}
				writeDryRunOK(w, 0, baseRef)
			default:
				writeTableMetaJSON(w, &catalog.TableMeta{
					Ref:    viewRef,
					Type:   catalog.TableTypeView,
					Schema: []catalog.ColumnMeta{{Name: "dt", Type: "DATE"}},
				})
			}
		}))
		t.Cleanup(func() {
			select {
			case <-probeGate:
			default:
				close(probeGate)
			}
			srv.Close()
		})

		store := newViewProbeTestStore(t, srv.URL, t.TempDir(), catalog.WithClock(func() time.Time { return baseNow }))
		t.Cleanup(func() { _ = store.Close() })

		// Pre-probe the view so the test isolates the LatestPartition wait bound.
		_, ok := store.WaitForViewPartition(t.Context(), viewRef, 2*time.Second)
		require.True(t, ok)

		// Bound crossed: INFORMATION_SCHEMA stays blocked past MaxWait.
		_, err := store.LatestPartition(t.Context(), viewRef, catalog.LatestPartitionOptions{MaxWait: 60 * time.Millisecond})
		require.ErrorIs(t, err, context.DeadlineExceeded)

		// Control just under bound: release immediately and wait within MaxWait.
		close(probeGate)
		res, err := store.LatestPartition(t.Context(), viewRef, catalog.LatestPartitionOptions{MaxWait: 2 * time.Second})
		require.NoError(t, err)
		assert.True(t, res.HasData)
		assert.Equal(t, "'2026-12-01'", res.Since)
	})

	t.Run("two concurrent callers cause one search", func(t *testing.T) {
		t.Parallel()

		var queryCount atomic.Int32
		release := make(chan struct{})
		entered := make(chan struct{}, 1)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/queries"):
				queryCount.Add(1)
				select {
				case entered <- struct{}{}:
				default:
				}
				select {
				case <-release:
				case <-r.Context().Done():
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jobComplete": true,
					"rows":        []map[string]any{{"f": []map[string]any{{"v": "20261202"}}}},
				})
			case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/jobs"):
				sql := decodeDryRunSQL(r)
				if !strings.Contains(sql, "WHERE") {
					w.WriteHeader(http.StatusBadRequest)
					_ = json.NewEncoder(w).Encode(map[string]any{
						"error": map[string]any{
							"code":    400,
							"message": "Cannot query over table 'proj.raw.bound' without a filter over column(s) 'dt' that can be used for partition elimination",
						},
					})
					return
				}
				writeDryRunOK(w, 0, baseRef)
			default:
				writeTableMetaJSON(w, &catalog.TableMeta{
					Ref:    viewRef,
					Type:   catalog.TableTypeView,
					Schema: []catalog.ColumnMeta{{Name: "dt", Type: "DATE"}},
				})
			}
		}))
		t.Cleanup(func() {
			select {
			case <-release:
			default:
				close(release)
			}
			srv.Close()
		})

		store := newViewProbeTestStore(t, srv.URL, t.TempDir(), catalog.WithClock(func() time.Time { return baseNow }))
		t.Cleanup(func() { _ = store.Close() })

		_, ok := store.WaitForViewPartition(t.Context(), viewRef, 2*time.Second)
		require.True(t, ok)

		type outcome struct {
			res *catalog.LatestPartitionResult
			err error
		}
		outcomes := make([]outcome, 2)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := range 2 {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				r, err := store.LatestPartition(t.Context(), viewRef, catalog.LatestPartitionOptions{MaxWait: 3 * time.Second})
				outcomes[idx] = outcome{res: r, err: err}
			}(i)
		}

		close(start)
		<-entered
		time.Sleep(40 * time.Millisecond)
		close(release)
		wg.Wait()

		for i, o := range outcomes {
			require.NoError(t, o.err, "caller %d", i)
			require.NotNil(t, o.res, "caller %d", i)
			assert.Equal(t, "'2026-12-02'", o.res.Since)
		}
		assert.Equal(t, int32(1), queryCount.Load(), "two concurrent callers must share one search")
	})

	t.Run("6h cache TTL in cache.db is separate from cache_ttl_seconds and CachedLatestPartition never hits network", func(t *testing.T) {
		t.Parallel()

		var networkHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			networkHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/queries"):
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jobComplete": true,
					"rows":        []map[string]any{{"f": []map[string]any{{"v": "20261201"}}}},
				})
			case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/jobs"):
				sql := decodeDryRunSQL(r)
				if !strings.Contains(sql, "WHERE") {
					w.WriteHeader(http.StatusBadRequest)
					_ = json.NewEncoder(w).Encode(map[string]any{
						"error": map[string]any{
							"code":    400,
							"message": "Cannot query over table 'proj.raw.bound' without a filter over column(s) 'dt' that can be used for partition elimination",
						},
					})
					return
				}
				writeDryRunOK(w, 0, baseRef)
			default:
				writeTableMetaJSON(w, &catalog.TableMeta{
					Ref:    viewRef,
					Type:   catalog.TableTypeView,
					Schema: []catalog.ColumnMeta{{Name: "dt", Type: "DATE"}},
				})
			}
		}))
		t.Cleanup(srv.Close)

		cacheDir := t.TempDir()
		var clockMu sync.Mutex
		curNow := baseNow
		clock := func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return curNow
		}
		setClock := func(ts time.Time) {
			clockMu.Lock()
			curNow = ts
			clockMu.Unlock()
		}

		openStore := func() *catalog.Store {
			opts := bqconfig.DefaultLSPOptions()
			opts.DefaultProject = "proj"
			opts.CacheDir = cacheDir
			opts.BigQueryAPIEnabled = true
			opts.CacheTTLSeconds = 7 * 86400 // 7d table metadata TTL, much longer than 6h latest-partition TTL

			rest := catalog.NewRestClient(
				catalog.WithBaseURL(srv.URL),
				catalog.WithHTTPClient(srv.Client()),
				catalog.WithTokenProvider(func(context.Context) (string, error) { return "tok", nil }),
			)
			st, err := catalog.NewStore(opts, catalog.WithRestClient(rest), catalog.WithClock(clock))
			require.NoError(t, err)
			return st
		}

		// Cold CachedLatestPartition never touches the network.
		store1 := openStore()
		_, ok := store1.CachedLatestPartition(viewRef)
		assert.False(t, ok)
		assert.Equal(t, int32(0), networkHits.Load())

		res, err := store1.LatestPartition(t.Context(), viewRef, catalog.LatestPartitionOptions{MaxWait: 3 * time.Second})
		require.NoError(t, err)
		assert.Equal(t, "'2026-12-01'", res.Since)
		require.NoError(t, store1.Close())

		// Restart at +5h: survives through cache.db with zero network hits.
		setClock(baseNow.Add(5 * time.Hour))
		networkHits.Store(0)
		store2 := openStore()
		cached, ok := store2.CachedLatestPartition(viewRef)
		require.True(t, ok, "latest partition must survive restart within 6h TTL")
		assert.Equal(t, "'2026-12-01'", cached.Since)
		assert.Equal(t, int32(0), networkHits.Load())
		require.NoError(t, store2.Close())

		// Restart at +7h: latest partition expired after 6h even though table metadata still lives under 7d cache_ttl_seconds.
		setClock(baseNow.Add(7 * time.Hour))
		networkHits.Store(0)
		store3 := openStore()
		defer func() { _ = store3.Close() }()

		_, ok = store3.CachedLatestPartition(viewRef)
		assert.False(t, ok, "latest partition must expire after 6h separately from 7d cache_ttl_seconds")
		meta, metaOK := store3.GetTable(viewRef)
		require.True(t, metaOK, "table metadata must still be valid under 7d cache_ttl_seconds")
		assert.True(t, meta.PartitionProbed)
		assert.Equal(t, int32(0), networkHits.Load())
	})
}
