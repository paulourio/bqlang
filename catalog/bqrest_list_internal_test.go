package catalog

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
)

func TestMapHTTPStatusGoogleErrorClassification(t *testing.T) {
	t.Parallel()

	t.Run("http 403 rateLimitExceeded maps to ErrRateLimited and not ErrUnauthorized", func(t *testing.T) {
		t.Parallel()

		body := []byte(`{"error":{"code":403,"message":"Exceeded rate limits","errors":[{"domain":"usageLimits","reason":"rateLimitExceeded","message":"Too many requests"}]}}`)
		err := mapHTTPStatus(http.StatusForbidden, body)
		require.ErrorIs(t, err, ErrRateLimited)
		require.NotErrorIs(t, err, ErrUnauthorized)
		require.NotErrorIs(t, err, ErrVPCServiceControls)
	})

	t.Run("http 403 quotaExceeded maps to ErrRateLimited and not ErrUnauthorized", func(t *testing.T) {
		t.Parallel()

		body := []byte(`{"error":{"code":403,"status":"RESOURCE_EXHAUSTED","message":"Quota exceeded","errors":[{"domain":"global","reason":"quotaExceeded"}]}}`)
		err := mapHTTPStatus(http.StatusForbidden, body)
		require.ErrorIs(t, err, ErrRateLimited)
		require.NotErrorIs(t, err, ErrUnauthorized)
	})

	t.Run("http 429 maps to ErrRateLimited", func(t *testing.T) {
		t.Parallel()

		body := []byte(`{"error":{"code":429,"message":"Too many requests"}}`)
		err := mapHTTPStatus(http.StatusTooManyRequests, body)
		require.ErrorIs(t, err, ErrRateLimited)
		require.NotErrorIs(t, err, ErrUnauthorized)
	})

	t.Run("http 403 vpcServiceControls reason maps to ErrVPCServiceControls wrapping ErrUnauthorized", func(t *testing.T) {
		t.Parallel()

		body := []byte(`{"error":{"code":403,"status":"PERMISSION_DENIED","message":"Request is prohibited by organization's policy","errors":[{"domain":"global","reason":"vpcServiceControls"}]}}`)
		err := mapHTTPStatus(http.StatusForbidden, body)
		require.ErrorIs(t, err, ErrVPCServiceControls)
		require.ErrorIs(t, err, ErrUnauthorized)
		require.NotErrorIs(t, err, ErrRateLimited)
		require.NotErrorIs(t, err, errHTTPUnauthorized)
	})

	t.Run("http 403 org policy message without reason maps to ErrVPCServiceControls", func(t *testing.T) {
		t.Parallel()

		body := []byte(`{"error":{"code":403,"message":"Request is prohibited by organization's policy. vpcServiceControlsUniqueIdentifier: abc"}}`)
		err := mapHTTPStatus(http.StatusForbidden, body)
		require.ErrorIs(t, err, ErrVPCServiceControls)
		require.ErrorIs(t, err, ErrUnauthorized)
	})

	t.Run("http 403 accessDenied maps to ErrUnauthorized only", func(t *testing.T) {
		t.Parallel()

		body := []byte(`{"error":{"code":403,"message":"Access Denied: Project p","errors":[{"domain":"global","reason":"accessDenied"}]}}`)
		err := mapHTTPStatus(http.StatusForbidden, body)
		require.ErrorIs(t, err, ErrUnauthorized)
		require.NotErrorIs(t, err, ErrRateLimited)
		require.NotErrorIs(t, err, ErrVPCServiceControls)
		require.NotErrorIs(t, err, errHTTPUnauthorized)
	})

	t.Run("mapDryRunHTTPStatus delegates HTTP 403 to full C1 classification", func(t *testing.T) {
		t.Parallel()

		rlBody := []byte(`{"error":{"code":403,"message":"Rate limit exceeded","errors":[{"reason":"rateLimitExceeded"}]}}`)
		rlErr := mapDryRunHTTPStatus(http.StatusForbidden, rlBody)
		require.ErrorIs(t, rlErr, ErrRateLimited)
		require.NotErrorIs(t, rlErr, ErrUnauthorized)

		vpcBody := []byte(`{"error":{"code":403,"message":"Request is prohibited by organization's policy","errors":[{"reason":"vpcServiceControls"}]}}`)
		vpcErr := mapDryRunHTTPStatus(http.StatusForbidden, vpcBody)
		require.ErrorIs(t, vpcErr, ErrVPCServiceControls)
		require.ErrorIs(t, vpcErr, ErrUnauthorized)

		deniedBody := []byte(`{"error":{"code":403,"message":"Access Denied: jobs.create","errors":[{"reason":"accessDenied"}]}}`)
		deniedErr := mapDryRunHTTPStatus(http.StatusForbidden, deniedBody)
		require.ErrorIs(t, deniedErr, ErrUnauthorized)
		require.NotErrorIs(t, deniedErr, ErrRateLimited)
		require.NotErrorIs(t, deniedErr, ErrVPCServiceControls)
		assert.Contains(t, deniedErr.Error(), "Access Denied: jobs.create")
	})
}

func TestRestClientSparseListEndpointsAndCreationTimeParity(t *testing.T) {
	t.Parallel()

	const createdMs int64 = 1764921600123 // 2025-12-05T08:00:00.123Z

	var (
		gotProjFields string
		gotDSFields   string
		gotTblFields  string
		projPages     atomic.Int32
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case "/projects":
			gotProjFields = r.URL.Query().Get("fields")
			page := projPages.Add(1)
			switch r.URL.Query().Get("pageToken") {
			case "":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"etag":          "p-etag-1",
					"nextPageToken": "p2",
					"projects": []map[string]any{
						{"id": "proj-alpha", "projectReference": map[string]string{"projectId": "proj-alpha"}, "friendlyName": "Alpha"},
						{"id": "proj-id-only", "friendlyName": "Fallback ID"},
					},
				})
			case "p2":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"projects": []map[string]any{
						{"projectReference": map[string]string{"projectId": "example.com:corp"}, "friendlyName": "Corp"},
					},
				})
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"nextPageToken": "p-extra",
					"projects":      []map[string]any{{"id": "extra-" + strconv.Itoa(int(page))}},
				})
			}
		case "/projects/proj-alpha/datasets":
			gotDSFields = r.URL.Query().Get("fields")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"etag":        "ds-etag-1",
				"unreachable": []string{"projects/proj-alpha/locations/eu"},
				"datasets": []map[string]any{
					{
						"datasetReference": map[string]string{"projectId": "proj-alpha", "datasetId": "core"},
						"friendlyName":     "Core Analytics",
						"location":         "US",
						"type":             "DEFAULT",
					},
					{
						"datasetReference": map[string]string{"datasetId": "shared_link"},
						"location":         "US",
						"type":             "LINKED",
					},
				},
			})
		case "/projects/proj-alpha/datasets/core/tables":
			gotTblFields = r.URL.Query().Get("fields")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"etag": "tbl-etag-1",
				"tables": []map[string]any{
					{
						"tableReference": map[string]string{"projectId": "proj-alpha", "datasetId": "core", "tableId": "orders_20261205"},
						"type":           "TABLE",
						"friendlyName":   "Orders",
						"creationTime":   "1764921600123",
					},
					{
						"tableReference": map[string]string{"tableId": "orders_clone"},
						"type":           "CLONE",
						"creationTime":   createdMs,
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	client := NewRestClient(
		WithBaseURL(srv.URL),
		WithHTTPClient(srv.Client()),
		WithTokenProvider(func(context.Context) (string, error) { return "", nil }),
	)

	// projects.list pagination + sparse fields.
	projects, err := client.ListProjects(t.Context())
	require.NoError(t, err)
	assert.Equal(t, projectsListFields, gotProjFields)
	require.Len(t, projects, 3)
	assert.Equal(t, ProjectSummary{ID: "proj-alpha", FriendlyName: "Alpha"}, projects[0])
	assert.Equal(t, ProjectSummary{ID: "proj-id-only", FriendlyName: "Fallback ID"}, projects[1])
	assert.Equal(t, ProjectSummary{ID: "example.com:corp", FriendlyName: "Corp"}, projects[2])

	// Control vs over-bound on maxListPages for projects.list.
	client.maxListPages = 1
	bounded, err := client.ListProjects(t.Context())
	require.NoError(t, err)
	assert.Len(t, bounded, 2, "projects.list must stop at maxListPages bound")
	client.maxListPages = maxListPages

	// datasets.list sparse fields + type + location + unreachable.
	dsPage, err := client.ListDatasetSummaries(t.Context(), "proj-alpha")
	require.NoError(t, err)
	assert.Equal(t, datasetsListFields, gotDSFields)
	assert.Empty(t, dsPage.ETag, "unreachable regions must suppress reusable ETag")
	assert.Equal(t, []string{"projects/proj-alpha/locations/eu"}, dsPage.Unreachable)
	require.Len(t, dsPage.Datasets, 2)
	assert.Equal(t, DatasetSummary{
		Ref:          DatasetRef{Project: "proj-alpha", Dataset: "core"},
		FriendlyName: "Core Analytics",
		Location:     "US",
		Type:         "DEFAULT",
	}, dsPage.Datasets[0])
	assert.Equal(t, DatasetSummary{
		Ref:      DatasetRef{Project: "proj-alpha", Dataset: "shared_link"},
		Location: "US",
		Type:     "LINKED",
	}, dsPage.Datasets[1])

	// tables.list sparse fields + ms -> time.Time decoding + TableTypeClone.
	tables, err := client.ListTables(t.Context(), "proj-alpha", "core")
	require.NoError(t, err)
	assert.Equal(t, tablesListFields, gotTblFields)
	require.Len(t, tables, 2)
	wantCreated := time.UnixMilli(createdMs).UTC()
	assert.Equal(t, wantCreated, tables[0].CreationTime)
	assert.Equal(t, wantCreated, tables[1].CreationTime)
	assert.Equal(t, TableTypeClone, tables[1].Type)
	assert.Equal(t, "proj-alpha", tables[1].Ref.Project)
	assert.Equal(t, "core", tables[1].Ref.Dataset)
}

func TestDatasetListUnreachableMarksPartialNotEmpty(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/projects/degraded-proj/datasets" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"datasets":    []any{},
				"unreachable": []string{"projects/degraded-proj/locations/us"},
			})
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)

	now := time.Date(2030, 5, 1, 12, 0, 0, 0, time.UTC)
	opts := bqconfig.DefaultLSPOptions()
	opts.BigQueryAPIEnabled = true
	opts.CacheDir = t.TempDir()
	opts.CacheTTLSeconds = 3600

	store, err := NewStore(
		opts,
		WithClock(func() time.Time { return now }),
		WithRestClient(NewRestClient(
			WithBaseURL(srv.URL),
			WithHTTPClient(srv.Client()),
			WithTokenProvider(func(context.Context) (string, error) { return "", nil }),
		)),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	datasets, incomplete := store.DiscoverDatasets(t.Context(), "degraded-proj", 2*time.Second)
	assert.Empty(t, datasets)
	assert.True(t, incomplete, "unreachable region must report incomplete")
	assert.False(t, store.DatasetListCached("degraded-proj"), "partial dataset list must not masquerade as authoritative empty cache")

	db, release, err := store.disk.acquireDB(false)
	require.NoError(t, err)
	defer release()

	var isEmpty, isPartial int
	require.NoError(t, db.QueryRowContext(
		t.Context(),
		`SELECT is_empty, is_partial FROM dataset_list_cache WHERE project_lower = 'degraded-proj'`,
	).Scan(&isEmpty, &isPartial))
	assert.Equal(t, 0, isEmpty, "unreachable outage with 0 datasets must NOT be marked is_empty = 1")
	assert.Equal(t, 1, isPartial, "unreachable outage must be marked is_partial = 1")
}
