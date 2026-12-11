package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
)

const (
	defaultBigQueryBaseURL = "https://bigquery.googleapis.com/bigquery/v2/"
	bigqueryReadonlyScope  = "https://www.googleapis.com/auth/bigquery.readonly"
	bigqueryScope          = "https://www.googleapis.com/auth/bigquery"
	defaultHTTPTimeout     = 5 * time.Second
	gcloudCommandTimeout   = 15 * time.Second
	defaultMaxResponseSize = 16 << 20 // 16 MiB
	maxListPages           = 50
	gcloudTokenTTL         = 5 * time.Minute
	projectsListFields     = "etag,nextPageToken,projects(id,projectReference/projectId,friendlyName)"
	datasetsListFields     = "etag,nextPageToken,unreachable,datasets(datasetReference,friendlyName,location,type,labels)"
	tablesListFields       = "etag,nextPageToken,tables(tableReference,type,friendlyName,creationTime,labels)"
)

// Sentinel errors returned by RestClient.
var (
	ErrTableNotFound      = errors.New("bigquery table not found")
	ErrUnauthorized       = errors.New("bigquery request unauthorized")
	ErrInvalidTableRef    = errors.New("invalid bigquery table reference")
	ErrDryRunRejected     = errors.New("bigquery dry run rejected")
	ErrAPIError           = errors.New("bigquery api error")
	ErrRateLimited        = errors.New("bigquery rate limit exceeded")
	ErrVPCServiceControls = fmt.Errorf("%w: vpc service controls", ErrUnauthorized)
)

// TokenProvider supplies OAuth2 bearer tokens for BigQuery REST requests.
type TokenProvider func(ctx context.Context) (string, error)

// DatasetRef identifies a BigQuery dataset.
type DatasetRef struct {
	Project string `json:"projectId,omitempty"`
	Dataset string `json:"datasetId,omitempty"`
}

// TableSummary holds lightweight metadata returned by tables.list.
type TableSummary struct {
	Ref          TableRef          `json:"tableReference"`
	Type         TableType         `json:"type,omitempty"`
	FriendlyName string            `json:"friendlyName,omitempty"`
	CreationTime time.Time         `json:"creationTime,omitzero"`
	ModifiedTime time.Time         `json:"modifiedTime,omitzero"`
	Labels       map[string]string `json:"labels,omitempty"`
}

type projectListResponse struct {
	Etag          string             `json:"etag,omitempty"`
	Projects      []projectListEntry `json:"projects,omitempty"`
	NextPageToken string             `json:"nextPageToken,omitempty"`
}

type projectListEntry struct {
	ID               string           `json:"id,omitempty"`
	ProjectReference projectReference `json:"projectReference"`
	FriendlyName     string           `json:"friendlyName,omitempty"`
}

type projectReference struct {
	ProjectID string `json:"projectId,omitempty"`
}

type datasetListResponse struct {
	Etag          string                `json:"etag,omitempty"`
	Datasets      []datasetListWireItem `json:"datasets,omitempty"`
	Unreachable   []string              `json:"unreachable,omitempty"`
	NextPageToken string                `json:"nextPageToken,omitempty"`
}

type tableListWireItem struct {
	Ref          TableRef          `json:"tableReference"`
	Type         TableType         `json:"type,omitempty"`
	FriendlyName string            `json:"friendlyName,omitempty"`
	CreationTime FlexInt64         `json:"creationTime,omitempty"`
	Labels       map[string]string `json:"labels,omitempty"`
}

type tableListResponse struct {
	Etag          string              `json:"etag,omitempty"`
	Tables        []tableListWireItem `json:"tables,omitempty"`
	NextPageToken string              `json:"nextPageToken,omitempty"`
}

// ProjectListPage holds the normalized result of a projects.list call.
type ProjectListPage struct {
	Projects  []ProjectSummary
	ETag      string
	Truncated bool
}

// TableListPage holds the normalized result of a tables.list call.
type TableListPage struct {
	Tables    []TableSummary
	ETag      string
	Truncated bool
}

type googleAPIErrorEnvelope struct {
	Error *googleAPIErrorBody `json:"error,omitempty"`
}

type googleAPIErrorBody struct {
	Code    int                  `json:"code,omitempty"`
	Status  string               `json:"status,omitempty"`
	Message string               `json:"message,omitempty"`
	Errors  []googleAPIErrorItem `json:"errors,omitempty"`
}

type googleAPIErrorItem struct {
	Domain  string `json:"domain,omitempty"`
	Reason  string `json:"reason,omitempty"`
	Message string `json:"message,omitempty"`
}

// RestClientOption configures a RestClient.
type RestClientOption func(*RestClient)

// WithBaseURL overrides the BigQuery REST v2 base URL (useful for httptest).
func WithBaseURL(baseURL string) RestClientOption {
	return func(c *RestClient) {
		if baseURL != "" {
			c.baseURL = strings.TrimRight(baseURL, "/") + "/"
		}
	}
}

// WithHTTPClient sets a custom *http.Client on the RestClient.
func WithHTTPClient(client *http.Client) RestClientOption {
	return func(c *RestClient) {
		if client != nil {
			c.httpClient = client
		}
	}
}

// WithTimeout overrides the per-request HTTP timeout (default 5s).
func WithTimeout(d time.Duration) RestClientOption {
	return func(c *RestClient) {
		if d > 0 {
			c.timeout = d
		}
	}
}

// WithTokenProvider overrides OAuth2 token acquisition.
func WithTokenProvider(provider TokenProvider) RestClientOption {
	return func(c *RestClient) {
		c.tokenProvider = provider
		c.dryRunTokenProvider = provider
		c.customAuth = true
	}
}

// WithGcloudPath overrides the path to the gcloud CLI executable used for
// authentication fallback when ADC is unavailable or unauthorized.
func WithGcloudPath(path string) RestClientOption {
	return func(c *RestClient) {
		c.defaultAuth.gcloudPath = strings.TrimSpace(path)
	}
}

// withRestLogger sets the structured logger used by RestClient for non-fatal warnings.
func withRestLogger(logger *slog.Logger) RestClientOption {
	return func(c *RestClient) {
		if logger != nil {
			c.logger = logger
		}
	}
}

// RestClient fetches BigQuery metadata via the BigQuery REST v2 HTTP API.
type RestClient struct {
	baseURL             string
	httpClient          *http.Client
	timeout             time.Duration
	tokenProvider       TokenProvider
	dryRunTokenProvider TokenProvider
	customAuth          bool
	logger              *slog.Logger
	maxListPages        int
	maxResponseSize     int64
	flights             flightGroup
	defaultAuth         *defaultTokenCache
}

// NewRestClient constructs a BigQuery REST v2 client with a 5s timeout,
// ADC + gcloud auth fallback, and in-flight request deduplication.
func NewRestClient(opts ...RestClientOption) *RestClient {
	c := &RestClient{
		baseURL:         defaultBigQueryBaseURL,
		httpClient:      &http.Client{},
		timeout:         defaultHTTPTimeout,
		logger:          slog.New(slog.DiscardHandler),
		maxListPages:    maxListPages,
		maxResponseSize: defaultMaxResponseSize,
		defaultAuth:     &defaultTokenCache{},
	}
	c.tokenProvider = c.defaultAuth.Token
	c.dryRunTokenProvider = c.defaultAuth.DryRunToken

	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}

	c.defaultAuth.httpTimeout = c.timeout

	return c
}

// FetchTable retrieves canonical TableMeta for ref via tables.get.
func (c *RestClient) FetchTable(ctx context.Context, ref TableRef) (*TableMeta, error) {
	if !ref.IsComplete() {
		return nil, fmt.Errorf("%w: %q", ErrInvalidTableRef, ref.FullName())
	}

	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("FetchTable context: %w", err)
	}

	key := "table:" + ref.FullName()

	meta, err := restDoFlight(ctx, c, key, func(flightCtx context.Context) (*TableMeta, error) {
		endpoint := fmt.Sprintf(
			"%sprojects/%s/datasets/%s/tables/%s",
			c.baseURL,
			url.PathEscape(ref.Project),
			url.PathEscape(ref.Dataset),
			url.PathEscape(ref.Table),
		)

		body, err := c.doGET(flightCtx, endpoint)
		if err != nil {
			return nil, err
		}

		return DecodeTableJSON(body, ref)
	})
	if err != nil {
		return nil, err
	}

	return meta.Clone(), nil
}

// ListProjects retrieves all BigQuery-accessible GCP projects via projects.list.
func (c *RestClient) ListProjects(ctx context.Context) ([]ProjectSummary, error) {
	page, _, err := c.ListProjectsWithETag(ctx, "")
	if err != nil {
		return nil, err
	}

	return page.Projects, nil
}

// ListProjectsWithETag retrieves BigQuery-accessible projects via projects.list,
// sending If-None-Match on page 0 when etag is non-empty. When BigQuery returns
// HTTP 304 Not Modified, notModified is true and page is zero-valued.
func (c *RestClient) ListProjectsWithETag(ctx context.Context, etag string) (ProjectListPage, bool, error) {
	if err := ctx.Err(); err != nil {
		return ProjectListPage{}, false, fmt.Errorf("ListProjects context: %w", err)
	}

	etag = strings.TrimSpace(etag)
	key := "projects"
	if etag != "" {
		key = "projects_etag:" + etag
	}

	type projectListFlightResult struct {
		page        ProjectListPage
		notModified bool
	}

	res, err := restDoFlight(ctx, c, key, func(flightCtx context.Context) (projectListFlightResult, error) {
		p, nm, fetchErr := c.fetchAllProjects(flightCtx, etag)

		return projectListFlightResult{page: p, notModified: nm}, fetchErr
	})
	if err != nil {
		return ProjectListPage{}, false, err
	}

	res.page.Projects = slices.Clone(res.page.Projects)

	return res.page, res.notModified, nil
}

func (c *RestClient) fetchListPageJSON(
	ctx context.Context,
	baseEndpoint, pageToken string,
	pageNum int,
	ifNoneMatch string,
	out any,
) (string, bool, error) {
	if err := ctx.Err(); err != nil {
		return "", false, err
	}

	endpoint := baseEndpoint
	if pageToken != "" {
		endpoint += "&pageToken=" + url.QueryEscape(pageToken)
	}

	condETag := ""
	if pageNum == 0 {
		condETag = ifNoneMatch
	}

	reqCtx, cancel := context.WithTimeout(ctx, c.timeout)
	body, hdrETag, nm, err := c.doGETWithETag(reqCtx, endpoint, condETag)
	cancel()
	if err != nil || nm {
		return hdrETag, nm, err
	}

	if err := json.Unmarshal(body, out); err != nil {
		return "", false, fmt.Errorf("%w: decode list response: %w", ErrAPIError, err)
	}

	return hdrETag, false, nil
}

func (c *RestClient) fetchAllProjects(ctx context.Context, ifNoneMatch string) (ProjectListPage, bool, error) {
	var (
		all       []ProjectSummary
		firstETag string
	)
	pageToken := ""
	limit := c.listPageLimit()
	truncated := false
	multiPage := false
	baseEndpoint := fmt.Sprintf("%sprojects?maxResults=1000&fields=%s", c.baseURL, url.QueryEscape(projectsListFields))

	for pageNum := range limit {
		var page projectListResponse
		respETag, notModified, err := c.fetchListPageJSON(ctx, baseEndpoint, pageToken, pageNum, ifNoneMatch, &page)
		if err != nil {
			return ProjectListPage{}, false, err
		}
		if notModified {
			return ProjectListPage{ETag: respETag}, true, nil
		}

		if pageNum == 0 {
			firstETag = firstNonEmpty(page.Etag, respETag)
		}

		all = appendProjectEntries(all, page.Projects)

		if page.NextPageToken == "" {
			break
		}

		multiPage = true
		pageToken = page.NextPageToken
		if pageNum == limit-1 {
			truncated = true
		}
	}

	if truncated {
		c.log().WarnContext(ctx, "bigquery projects.list truncated at page limit",
			slog.Int("max_pages", limit),
			slog.Int("projects_returned", len(all)))
	}

	outETag := firstETag
	if multiPage || truncated {
		outETag = ""
	}

	return ProjectListPage{
		Projects:  all,
		ETag:      outETag,
		Truncated: truncated,
	}, false, nil
}

func appendProjectEntries(dst []ProjectSummary, items []projectListEntry) []ProjectSummary {
	for _, entry := range items {
		id := strings.TrimSpace(entry.ProjectReference.ProjectID)
		if id == "" {
			id = strings.TrimSpace(entry.ID)
		}
		if id == "" {
			continue
		}

		dst = append(dst, ProjectSummary{
			ID:           id,
			FriendlyName: strings.TrimSpace(entry.FriendlyName),
		})
	}

	return dst
}

// ListDatasetSummaries retrieves datasets in projectID via datasets.list with
// sparse fields (datasetReference, friendlyName, location, type) and any
// unreachable regions reported on partial outages.
func (c *RestClient) ListDatasetSummaries(ctx context.Context, projectID string) (DatasetListPage, error) {
	page, _, err := c.ListDatasetSummariesWithETag(ctx, projectID, "")
	if err != nil {
		return DatasetListPage{}, err
	}

	return page, nil
}

// ListDatasetSummariesWithETag retrieves dataset summaries via datasets.list,
// sending If-None-Match on page 0 when etag is non-empty. When BigQuery returns
// HTTP 304 Not Modified, notModified is true and page is zero-valued.
func (c *RestClient) ListDatasetSummariesWithETag(
	ctx context.Context,
	projectID, etag string,
) (DatasetListPage, bool, error) {
	if projectID == "" {
		return DatasetListPage{}, false, fmt.Errorf("%w: empty project id", ErrInvalidTableRef)
	}

	if err := ctx.Err(); err != nil {
		return DatasetListPage{}, false, fmt.Errorf("ListDatasetSummaries context: %w", err)
	}

	etag = strings.TrimSpace(etag)
	key := "dataset_summaries:" + projectID
	if etag != "" {
		key = "dataset_summaries_etag:" + projectID + ":" + etag
	}

	type datasetListFlightResult struct {
		page        DatasetListPage
		notModified bool
	}

	res, err := restDoFlight(ctx, c, key, func(flightCtx context.Context) (datasetListFlightResult, error) {
		p, nm, fetchErr := c.fetchAllDatasetSummaries(flightCtx, projectID, etag)

		return datasetListFlightResult{page: p, notModified: nm}, fetchErr
	})
	if err != nil {
		return DatasetListPage{}, false, err
	}

	res.page.Datasets = slices.Clone(res.page.Datasets)
	res.page.Unreachable = slices.Clone(res.page.Unreachable)

	return res.page, res.notModified, nil
}

// ListDatasets retrieves all datasets in projectID via datasets.list.
func (c *RestClient) ListDatasets(ctx context.Context, projectID string) ([]DatasetRef, error) {
	page, err := c.ListDatasetSummaries(ctx, projectID)
	if err != nil {
		return nil, err
	}

	refs := make([]DatasetRef, 0, len(page.Datasets))
	for _, ds := range page.Datasets {
		refs = append(refs, ds.Ref)
	}

	return refs, nil
}

func (c *RestClient) listPageLimit() int {
	if c.maxListPages > 0 {
		return c.maxListPages
	}

	return maxListPages
}

func (c *RestClient) log() *slog.Logger {
	if c.logger != nil {
		return c.logger
	}

	return slog.New(slog.DiscardHandler)
}

func (c *RestClient) fetchAllDatasetSummaries(ctx context.Context, projectID, ifNoneMatch string) (DatasetListPage, bool, error) {
	var (
		all         []DatasetSummary
		unreachable []string
		seenUnreach map[string]struct{}
		firstETag   string
	)

	pageToken := ""
	limit := c.listPageLimit()
	truncated := false
	multiPage := false
	baseEndpoint := fmt.Sprintf(
		"%sprojects/%s/datasets?maxResults=1000&fields=%s",
		c.baseURL,
		url.PathEscape(projectID),
		url.QueryEscape(datasetsListFields),
	)

	for pageNum := range limit {
		var page datasetListResponse
		respETag, notModified, err := c.fetchListPageJSON(ctx, baseEndpoint, pageToken, pageNum, ifNoneMatch, &page)
		if err != nil {
			return DatasetListPage{}, false, err
		}
		if notModified {
			return DatasetListPage{ETag: respETag}, true, nil
		}

		if pageNum == 0 {
			firstETag = firstNonEmpty(page.Etag, respETag)
		}

		all = appendDatasetSummaries(all, projectID, page.Datasets)
		unreachable, seenUnreach = appendUniqueStrings(unreachable, seenUnreach, page.Unreachable)

		if page.NextPageToken == "" {
			break
		}

		multiPage = true
		pageToken = page.NextPageToken
		if pageNum == limit-1 {
			truncated = true
		}
	}

	if truncated {
		c.log().WarnContext(ctx, "bigquery datasets.list truncated at page limit",
			slog.String("project", projectID),
			slog.Int("max_pages", limit),
			slog.Int("datasets_returned", len(all)))
	}

	etag := firstETag
	if multiPage || truncated || len(unreachable) > 0 {
		etag = ""
	}

	return DatasetListPage{
		Datasets:    all,
		Unreachable: unreachable,
		ETag:        etag,
		Truncated:   truncated,
	}, false, nil
}

// datasetListWireItem is one datasets.list entry. It has no time fields:
// datasets.list returns none, and decoding straight into DatasetSummary would
// fail on a reply that carried creationTime as a millisecond string.
type datasetListWireItem struct {
	Ref          DatasetRef        `json:"datasetReference"`
	FriendlyName string            `json:"friendlyName,omitempty"`
	Location     string            `json:"location,omitempty"`
	Type         string            `json:"type,omitempty"`
	Labels       map[string]string `json:"labels,omitempty"`
}

func appendDatasetSummaries(dst []DatasetSummary, projectID string, items []datasetListWireItem) []DatasetSummary {
	for _, wire := range items {
		entry := DatasetSummary{
			Ref:          wire.Ref,
			FriendlyName: wire.FriendlyName,
			Location:     wire.Location,
			Type:         wire.Type,
			Labels:       wire.Labels,
		}
		if entry.Ref.Project == "" {
			entry.Ref.Project = projectID
		}
		entry.FriendlyName = strings.TrimSpace(entry.FriendlyName)
		entry.Location = strings.TrimSpace(entry.Location)
		entry.Type = strings.ToUpper(strings.TrimSpace(entry.Type))
		entry.Labels = normalizeLabels(entry.Labels)
		dst = append(dst, entry)
	}

	return dst
}

func appendUniqueStrings(dst []string, seen map[string]struct{}, items []string) ([]string, map[string]struct{}) {
	for _, raw := range items {
		val := strings.TrimSpace(raw)
		if val == "" {
			continue
		}

		if seen == nil {
			seen = make(map[string]struct{}, len(items))
		}

		if _, dup := seen[val]; dup {
			continue
		}

		seen[val] = struct{}{}
		dst = append(dst, val)
	}

	return dst, seen
}

// ListTables retrieves all tables in (projectID, datasetID) via tables.list.
func (c *RestClient) ListTables(ctx context.Context, projectID, datasetID string) ([]TableSummary, error) {
	page, err := c.listTablesPage(ctx, projectID, datasetID)
	if err != nil {
		return nil, err
	}

	return page.Tables, nil
}

func (c *RestClient) listTablesPage(ctx context.Context, projectID, datasetID string) (TableListPage, error) {
	page, _, err := c.ListTablesWithETag(ctx, projectID, datasetID, "")

	return page, err
}

// ListTablesWithETag retrieves tables in (projectID, datasetID) via tables.list,
// sending If-None-Match on page 0 when etag is non-empty. When BigQuery returns
// HTTP 304 Not Modified, notModified is true and page is zero-valued.
func (c *RestClient) ListTablesWithETag(
	ctx context.Context,
	projectID, datasetID, etag string,
) (TableListPage, bool, error) {
	if projectID == "" || datasetID == "" {
		return TableListPage{}, false, fmt.Errorf("%w: empty project or dataset id", ErrInvalidTableRef)
	}

	if err := ctx.Err(); err != nil {
		return TableListPage{}, false, fmt.Errorf("ListTables context: %w", err)
	}

	etag = strings.TrimSpace(etag)
	key := "tables:" + projectID + "." + datasetID
	if etag != "" {
		key = "tables_etag:" + projectID + "." + datasetID + ":" + etag
	}

	type tableListFlightResult struct {
		page        TableListPage
		notModified bool
	}

	res, err := restDoFlight(ctx, c, key, func(flightCtx context.Context) (tableListFlightResult, error) {
		p, nm, fetchErr := c.fetchAllTablesPage(flightCtx, projectID, datasetID, etag)

		return tableListFlightResult{page: p, notModified: nm}, fetchErr
	})
	if err != nil {
		return TableListPage{}, false, err
	}

	res.page.Tables = slices.Clone(res.page.Tables)

	return res.page, res.notModified, nil
}

func (c *RestClient) fetchAllTablesPage(ctx context.Context, projectID, datasetID, ifNoneMatch string) (TableListPage, bool, error) {
	var (
		all       []TableSummary
		firstETag string
	)

	pageToken := ""
	limit := c.listPageLimit()
	truncated := false
	multiPage := false
	baseEndpoint := fmt.Sprintf(
		"%sprojects/%s/datasets/%s/tables?maxResults=1000&fields=%s",
		c.baseURL,
		url.PathEscape(projectID),
		url.PathEscape(datasetID),
		url.QueryEscape(tablesListFields),
	)

	for pageNum := range limit {
		var page tableListResponse
		respETag, notModified, err := c.fetchListPageJSON(ctx, baseEndpoint, pageToken, pageNum, ifNoneMatch, &page)
		if err != nil {
			return TableListPage{}, false, err
		}
		if notModified {
			return TableListPage{ETag: respETag}, true, nil
		}

		if pageNum == 0 {
			firstETag = firstNonEmpty(page.Etag, respETag)
		}

		all = appendTableWireItems(all, projectID, datasetID, page.Tables)

		if page.NextPageToken == "" {
			break
		}

		multiPage = true
		pageToken = page.NextPageToken
		if pageNum == limit-1 {
			truncated = true
		}
	}

	if truncated {
		c.log().WarnContext(ctx, "bigquery tables.list truncated at page limit",
			slog.String("project", projectID),
			slog.String("dataset", datasetID),
			slog.Int("max_pages", limit),
			slog.Int("tables_returned", len(all)))
	}

	etag := firstETag
	if multiPage || truncated {
		etag = ""
	}

	return TableListPage{
		Tables:    all,
		ETag:      etag,
		Truncated: truncated,
	}, false, nil
}

func appendTableWireItems(dst []TableSummary, projectID, datasetID string, items []tableListWireItem) []TableSummary {
	for _, wire := range items {
		var createdAt time.Time
		if wire.CreationTime > 0 {
			createdAt = time.UnixMilli(wire.CreationTime.Int64()).UTC()
		}

		dst = append(dst, TableSummary{
			Ref:          wire.Ref.WithDefaults(projectID, datasetID),
			Type:         wire.Type,
			FriendlyName: wire.FriendlyName,
			CreationTime: createdAt,
			Labels:       normalizeLabels(wire.Labels),
		})
	}

	return dst
}

func restDoFlight[T any](
	ctx context.Context,
	c *RestClient,
	key string,
	fn func(context.Context) (T, error),
) (T, error) {
	val, err := doFlight(ctx, &c.flights, key, func() (context.Context, context.CancelFunc) {
		return context.WithCancel(context.Background())
	}, fn)
	if err != nil && ctx.Err() != nil && errors.Is(err, ctx.Err()) {
		var zero T

		return zero, fmt.Errorf("request canceled: %w", err)
	}

	return val, err
}

func firstNonEmpty(a, b string) string {
	if s := strings.TrimSpace(a); s != "" {
		return s
	}

	return strings.TrimSpace(b)
}

func (c *RestClient) doGET(ctx context.Context, endpoint string) ([]byte, error) {
	body, _, _, err := c.doGETWithETag(ctx, endpoint, "")

	return body, err
}

func (c *RestClient) doGETWithETag(
	ctx context.Context,
	endpoint, ifNoneMatch string,
) (body []byte, respETag string, notModified bool, err error) {
	body, respETag, notModified, err = c.doGETOnceWithETag(ctx, endpoint, c.tokenProvider, ifNoneMatch)
	if err != nil && errors.Is(err, errHTTPUnauthorized) && !c.customAuth && c.defaultAuth != nil {
		if retryTok, ok := c.defaultAuth.fallbackAfterUnauthorized(ctx, false); ok {
			return c.doGETOnceWithETag(ctx, endpoint, func(context.Context) (string, error) {
				return retryTok, nil
			}, ifNoneMatch)
		}
	}

	return body, respETag, notModified, err
}

func (c *RestClient) tokenTimeout() time.Duration {
	if c.timeout > 0 && c.timeout < defaultHTTPTimeout {
		return c.timeout
	}

	return max(c.timeout, gcloudCommandTimeout)
}

func (c *RestClient) doGETOnce(ctx context.Context, endpoint string, tokProvider TokenProvider) ([]byte, error) {
	body, _, _, err := c.doGETOnceWithETag(ctx, endpoint, tokProvider, "")

	return body, err
}

func (c *RestClient) doGETOnceWithETag(
	ctx context.Context,
	endpoint string,
	tokProvider TokenProvider,
	ifNoneMatch string,
) (body []byte, respETag string, notModified bool, err error) {
	var authHeader string
	if tokProvider != nil {
		tokCtx, tokCancel := context.WithTimeout(ctx, c.tokenTimeout())
		tok, tokErr := tokProvider(tokCtx)
		tokCancel()
		if tokErr != nil {
			return nil, "", false, fmt.Errorf("%w: %w", ErrUnauthorized, tokErr)
		}

		if tok != "" {
			authHeader = "Bearer " + tok
		}
	}

	reqCtx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, http.NoBody)
	if err != nil {
		return nil, "", false, fmt.Errorf("%w: build request: %w", ErrAPIError, err)
	}

	req.Header.Set("Accept", "application/json")
	if authHeader != "" {
		req.Header.Set("Authorization", authHeader)
	}
	if ifNoneMatch != "" {
		req.Header.Set("If-None-Match", ifNoneMatch)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, "", false, fmt.Errorf("%w: request failed: %w", ErrAPIError, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotModified {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))

		return nil, strings.TrimSpace(resp.Header.Get("ETag")), true, nil
	}

	body, readErr := c.readBoundedResponse(resp.Body)
	if readErr != nil {
		return nil, "", false, readErr
	}

	if err := mapHTTPStatus(resp.StatusCode, body); err != nil {
		return nil, "", false, err
	}

	return body, strings.TrimSpace(resp.Header.Get("ETag")), false, nil
}

func (c *RestClient) readBoundedResponse(r io.Reader) ([]byte, error) {
	limit := c.maxResponseSize
	if limit <= 0 {
		limit = defaultMaxResponseSize
	}

	body, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, fmt.Errorf("%w: read response: %w", ErrAPIError, err)
	}

	if int64(len(body)) > limit {
		return nil, fmt.Errorf("%w: response body exceeds limit of %d bytes", ErrAPIError, limit)
	}

	return body, nil
}

// errHTTPUnauthorized marks HTTP 401 responses so REST callers can distinguish
// authentication failures (eligible for gcloud fallback) from HTTP 403 IAM
// permission denials (which must not hijack global ADC credentials).
var errHTTPUnauthorized = errors.New("http 401 unauthorized")

// errAccessDenied marks a permission denial on one object (HTTP 403, or an
// accessDenied job error). Credentials that fail (HTTP 401, or no token)
// refuse every request instead, and never carry it.
var errAccessDenied = errors.New("access denied")

// errInvalidObject marks an HTTP 400 "invalid" on a metadata request: the
// request names one object and BigQuery refuses that object in its
// current state, such as a linked dataset whose link was removed
// ("Linked dataset p:ds is unlinked"). Requests to other objects work.
var errInvalidObject = errors.New("object refused as invalid")

// errInvalidQuery marks an HTTP 400 "invalidQuery" on jobs.query: BigQuery
// rejected the SQL, such as an INFORMATION_SCHEMA view that is not enabled
// in a project. It is not a scope refusal; callers that expect it for one
// view classify it themselves.
var errInvalidQuery = errors.New("query refused as invalid")

func mapHTTPStatus(statusCode int, body []byte) error {
	if statusCode == http.StatusOK {
		return nil
	}

	env := decodeGoogleErrorEnvelope(body)
	detail := googleErrorDetail(env, body)

	if statusCode == http.StatusBadRequest && hasErrorReason(env, "invalid") {
		return fmt.Errorf("%w: %w: http %d: %s", ErrAPIError, errInvalidObject, statusCode, detail)
	}

	switch statusCode {
	case http.StatusNotFound:
		if detail != "" {
			return fmt.Errorf("%w: http %d: %s", ErrTableNotFound, statusCode, detail)
		}

		return fmt.Errorf("%w: http %d", ErrTableNotFound, statusCode)
	case http.StatusUnauthorized:
		if detail != "" {
			return fmt.Errorf("%w: %w: http %d: %s", ErrUnauthorized, errHTTPUnauthorized, statusCode, detail)
		}

		return fmt.Errorf("%w: %w: http %d", ErrUnauthorized, errHTTPUnauthorized, statusCode)
	case http.StatusTooManyRequests:
		if detail != "" {
			return fmt.Errorf("%w: http %d: %s", ErrRateLimited, statusCode, detail)
		}

		return fmt.Errorf("%w: http %d", ErrRateLimited, statusCode)
	case http.StatusForbidden:
		return classifyForbiddenError(statusCode, env, detail)
	default:
		if detail != "" {
			return fmt.Errorf("%w: http %d: %s", ErrAPIError, statusCode, detail)
		}

		return fmt.Errorf("%w: http %d", ErrAPIError, statusCode)
	}
}

func decodeGoogleErrorEnvelope(body []byte) *googleAPIErrorBody {
	if len(body) == 0 {
		return nil
	}

	var env googleAPIErrorEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		return nil
	}

	return env.Error
}

func googleErrorDetail(env *googleAPIErrorBody, body []byte) string {
	var snippet string
	if env != nil {
		snippet = strings.TrimSpace(env.Message)
		if snippet == "" && len(env.Errors) > 0 {
			snippet = strings.TrimSpace(env.Errors[0].Message)
		}
		if snippet == "" && len(env.Errors) > 0 {
			snippet = strings.TrimSpace(env.Errors[0].Reason)
		}
	}

	if snippet == "" {
		snippet = strings.TrimSpace(string(body))
	}

	return capErrorSnippet(snippet)
}

// maxErrorSnippetBytes bounds the server text an error keeps: room for
// BigQuery's longest messages (a permission denial names the object and
// every permission it lacks), small enough to log and show whole.
const maxErrorSnippetBytes = 1024

// capErrorSnippet cuts s to maxErrorSnippetBytes at a rune boundary.
func capErrorSnippet(s string) string {
	if len(s) <= maxErrorSnippetBytes {
		return s
	}

	cut := maxErrorSnippetBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}

	return s[:cut]
}

func classifyForbiddenError(statusCode int, env *googleAPIErrorBody, detail string) error {
	if env != nil {
		if isRateLimitErrorBody(env) {
			if detail != "" {
				return fmt.Errorf("%w: http %d: %s", ErrRateLimited, statusCode, detail)
			}

			return fmt.Errorf("%w: http %d", ErrRateLimited, statusCode)
		}

		if isVPCServiceControlsErrorBody(env) {
			if detail != "" {
				return fmt.Errorf("%w: http %d: %s", ErrVPCServiceControls, statusCode, detail)
			}

			return fmt.Errorf("%w: http %d", ErrVPCServiceControls, statusCode)
		}
	}

	if detail != "" {
		return fmt.Errorf("%w: %w: http %d: %s", ErrUnauthorized, errAccessDenied, statusCode, detail)
	}

	return fmt.Errorf("%w: %w: http %d", ErrUnauthorized, errAccessDenied, statusCode)
}

// hasErrorReason reports whether env lists reason among its errors.
func hasErrorReason(env *googleAPIErrorBody, reason string) bool {
	if env == nil {
		return false
	}

	for _, item := range env.Errors {
		if strings.EqualFold(strings.TrimSpace(item.Reason), reason) {
			return true
		}
	}

	return false
}

func isRateLimitErrorBody(env *googleAPIErrorBody) bool {
	if env == nil {
		return false
	}

	if strings.EqualFold(strings.TrimSpace(env.Status), "RESOURCE_EXHAUSTED") {
		return true
	}

	for _, item := range env.Errors {
		if isRateLimitReason(item.Reason) {
			return true
		}
	}

	return false
}

func isRateLimitReason(reason string) bool {
	switch strings.ToLower(strings.TrimSpace(reason)) {
	case "ratelimitexceeded", "quotaexceeded", "userratelimitexceeded":
		return true
	default:
		return false
	}
}

func isVPCServiceControlsErrorBody(env *googleAPIErrorBody) bool {
	if env == nil {
		return false
	}

	if isVPCServiceControlsMessage(env.Message) {
		return true
	}

	for _, item := range env.Errors {
		if strings.EqualFold(strings.TrimSpace(item.Reason), "vpcServiceControls") ||
			isVPCServiceControlsMessage(item.Message) {
			return true
		}
	}

	return false
}

func isVPCServiceControlsMessage(msg string) bool {
	lower := strings.ToLower(msg)

	return strings.Contains(lower, "vpcservicecontrols") ||
		strings.Contains(lower, "vpc service controls") ||
		strings.Contains(lower, "prohibited by organization's policy")
}

type adcScopeState struct {
	source  oauth2.TokenSource
	retryAt time.Time
}

type defaultTokenCache struct {
	httpTimeout      time.Duration
	gcloudPath       string
	mu               sync.Mutex
	adcByScope       map[string]*adcScopeState
	gcloudToken      string
	gcloudExp        time.Time
	preferUserGcloud bool
}

// NewDefaultTokenProvider returns a cached ADC→gcloud token provider for the
// given OAuth scopes (default: bigquery.readonly).
func NewDefaultTokenProvider(scopes ...string) TokenProvider {
	return NewDefaultTokenProviderWithGcloudPath("", scopes...)
}

// NewDefaultTokenProviderWithGcloudPath behaves like NewDefaultTokenProvider
// while using gcloudPath as the explicit gcloud executable path for CLI
// fallback (empty string auto-detects gcloud via ResolveGcloudBinary).
func NewDefaultTokenProviderWithGcloudPath(gcloudPath string, scopes ...string) TokenProvider {
	resolved := normalizeAuthScopes(scopes)
	cache := &defaultTokenCache{
		gcloudPath: strings.TrimSpace(gcloudPath),
	}

	return func(ctx context.Context) (string, error) {
		return cache.TokenForScopes(ctx, resolved...)
	}
}

type adcCredentialMetadata struct {
	Type        string `json:"type"`
	ClientEmail string `json:"client_email"`
}

// DescribeCredentials reports, best-effort, which credential the default chain
// resolves to, for UI display, e.g. "authorized_user (ADC)",
// "service_account sa@proj.iam (ADC)", or "gcloud (user@example.com)".
// It returns "" if unknown.
func DescribeCredentials(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}

	adcClient := &http.Client{Timeout: defaultHTTPTimeout}
	adcCtx := context.WithValue(ctx, oauth2.HTTPClient, adcClient)
	creds, err := google.FindDefaultCredentials(adcCtx, bigqueryReadonlyScope)
	if err == nil && creds != nil {
		return describeADCCredentials(creds), nil
	}

	if ctx.Err() != nil {
		return "", ctx.Err()
	}

	return describeGcloudCredentials(ctx)
}

func describeADCCredentials(creds *google.Credentials) string {
	if len(creds.JSON) == 0 {
		return "metadata_server (ADC)"
	}

	var meta adcCredentialMetadata
	if err := json.Unmarshal(creds.JSON, &meta); err != nil {
		return "ADC"
	}

	credType := strings.TrimSpace(meta.Type)
	switch credType {
	case "service_account":
		if email := strings.TrimSpace(meta.ClientEmail); email != "" {
			return fmt.Sprintf("service_account %s (ADC)", email)
		}

		return "service_account (ADC)"
	case "authorized_user":
		return "authorized_user (ADC)"
	case "":
		return "ADC"
	default:
		return credType + " (ADC)"
	}
}

func describeGcloudCredentials(ctx context.Context) (string, error) {
	bin := ResolveGcloudBinary("")
	if !isExecutableFile(bin) {
		if _, err := exec.LookPath(bin); err != nil {
			return "", nil
		}
	}

	cmdCtx, cancel := context.WithTimeout(ctx, gcloudCommandTimeout)
	defer cancel()

	cmd := exec.CommandContext(cmdCtx, bin, "auth", "list", "--filter=status:ACTIVE", "--format=value(account)")
	out, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}

		return "", nil
	}

	for line := range strings.SplitSeq(string(out), "\n") {
		if acct := strings.TrimSpace(line); acct != "" {
			return fmt.Sprintf("gcloud (%s)", acct), nil
		}
	}

	return "", nil
}

func normalizeAuthScopes(scopes []string) []string {
	out := make([]string, 0, max(1, len(scopes)))
	for _, s := range scopes {
		trimmed := strings.TrimSpace(s)
		if trimmed == "" || slices.Contains(out, trimmed) {
			continue
		}

		out = append(out, trimmed)
	}

	if len(out) == 0 {
		return []string{bigqueryReadonlyScope}
	}

	return out
}

func scopeCacheKey(scopes []string) string {
	return strings.Join(scopes, "\x00")
}

func (d *defaultTokenCache) scopeStateLocked(key string) *adcScopeState {
	if d.adcByScope == nil {
		d.adcByScope = make(map[string]*adcScopeState)
	}

	st, ok := d.adcByScope[key]
	if !ok {
		st = &adcScopeState{}
		d.adcByScope[key] = st
	}

	return st
}

func (d *defaultTokenCache) timeout() time.Duration {
	if d != nil && d.httpTimeout > 0 {
		return d.httpTimeout
	}

	return defaultHTTPTimeout
}

func (d *defaultTokenCache) gcloudTimeout() time.Duration {
	t := d.timeout()
	if t < defaultHTTPTimeout {
		return t
	}

	return max(t, gcloudCommandTimeout)
}

// WarmAuth proactively resolves and caches an OAuth2 access token so the first
// interactive BigQuery metadata lookup does not pay cold credential/CLI startup latency.
func (c *RestClient) WarmAuth(ctx context.Context) {
	if c == nil || c.tokenProvider == nil {
		return
	}

	warmCtx, cancel := context.WithTimeout(ctx, c.tokenTimeout())
	defer cancel()

	_, _ = c.tokenProvider(warmCtx)
}

func (d *defaultTokenCache) Token(ctx context.Context) (string, error) {
	return d.TokenForScopes(ctx, bigqueryReadonlyScope)
}

func (d *defaultTokenCache) DryRunToken(ctx context.Context) (string, error) {
	return d.TokenForScopes(ctx, bigqueryScope)
}

func (d *defaultTokenCache) TokenForScopes(ctx context.Context, scopes ...string) (string, error) {
	norm := normalizeAuthScopes(scopes)
	key := scopeCacheKey(norm)
	now := time.Now()

	if tok, skipADC, ok := d.cachedOrSkipADC(now, key); ok {
		return tok, nil
	} else if !skipADC {
		tok, adcErr := d.tryADCToken(norm, key)
		if adcErr == nil {
			return tok, nil
		}

		gcloudTok, gcloudErr := d.gcloudFallback(ctx)
		if gcloudErr != nil {
			return "", fmt.Errorf("adc (%w) and %w", adcErr, gcloudErr)
		}

		return gcloudTok, nil
	}

	return d.gcloudFallback(ctx)
}

func (d *defaultTokenCache) fallbackAfterUnauthorized(ctx context.Context, fullScope bool) (string, bool) {
	now := time.Now()
	key := bigqueryReadonlyScope
	if fullScope {
		key = bigqueryScope
	}

	d.mu.Lock()
	st := d.scopeStateLocked(key)
	scopeUsedGcloud := now.Before(st.retryAt)
	hasValidUserGcloud := d.gcloudToken != "" && now.Before(d.gcloudExp) && d.preferUserGcloud
	cachedTok := d.gcloudToken
	st.retryAt = now.Add(gcloudTokenTTL)
	d.mu.Unlock()

	if scopeUsedGcloud && hasValidUserGcloud {
		return "", false
	}

	if hasValidUserGcloud {
		return cachedTok, true
	}

	cmdCtx, cancel := context.WithTimeout(ctx, d.gcloudTimeout())
	defer cancel()

	tok, err := d.runGcloudTokenCommand(cmdCtx, "auth", "print-access-token")
	if err != nil || tok == "" {
		return "", false
	}

	d.cacheGcloudToken(tok, true)

	return tok, true
}

func (d *defaultTokenCache) cachedOrSkipADC(now time.Time, key string) (tok string, skipADC, hit bool) {
	d.mu.Lock()
	defer d.mu.Unlock()

	st, ok := d.adcByScope[key]
	if !ok || !now.Before(st.retryAt) {
		return "", false, false
	}

	if d.gcloudToken != "" && now.Before(d.gcloudExp) {
		return d.gcloudToken, true, true
	}

	return "", true, false
}

func (d *defaultTokenCache) tryADCToken(scopes []string, key string) (string, error) {
	src, err := d.getOrInitADC(scopes, key)
	if err == nil && src != nil {
		tok, tokErr := src.Token()
		if tokErr == nil && tok.AccessToken != "" {
			return tok.AccessToken, nil
		}

		if tokErr != nil {
			err = tokErr
		} else {
			err = errors.New("adc returned empty access token")
		}
	}

	d.mu.Lock()
	d.scopeStateLocked(key).retryAt = time.Now().Add(gcloudTokenTTL)
	d.mu.Unlock()

	return "", err
}

func (d *defaultTokenCache) getOrInitADC(scopes []string, key string) (oauth2.TokenSource, error) {
	d.mu.Lock()
	var src oauth2.TokenSource
	if st, ok := d.adcByScope[key]; ok {
		src = st.source
	}
	d.mu.Unlock()

	if src != nil {
		return src, nil
	}

	// Bind a long-lived background context with a bounded HTTP client timeout so
	// future OAuth2 token refreshes never inherit a canceled per-request context.
	adcClient := &http.Client{Timeout: d.timeout()}
	adcCtx := context.WithValue(context.Background(), oauth2.HTTPClient, adcClient)

	creds, err := google.FindDefaultCredentials(adcCtx, scopes...)
	if err != nil {
		return nil, fmt.Errorf("find default credentials: %w", err)
	}

	if creds == nil || creds.TokenSource == nil {
		return nil, errors.New("find default credentials returned nil token source")
	}

	d.mu.Lock()
	st := d.scopeStateLocked(key)
	if st.source == nil {
		st.source = creds.TokenSource
	}
	src = st.source
	d.mu.Unlock()

	return src, nil
}

func (d *defaultTokenCache) gcloudFallback(ctx context.Context) (string, error) {
	now := time.Now()

	d.mu.Lock()
	if d.gcloudToken != "" && now.Before(d.gcloudExp) {
		tok := d.gcloudToken
		d.mu.Unlock()

		return tok, nil
	}
	preferUser := d.preferUserGcloud
	d.mu.Unlock()

	if preferUser {
		if tok, err := d.runGcloudWithTimeout(ctx, "auth", "print-access-token"); err == nil {
			d.cacheGcloudToken(tok, true)
			return tok, nil
		}
	}

	tok, err := d.runGcloudWithTimeout(ctx, "auth", "application-default", "print-access-token")
	if err == nil {
		d.cacheGcloudToken(tok, false)
		return tok, nil
	}

	if !preferUser {
		userTok, userErr := d.runGcloudWithTimeout(ctx, "auth", "print-access-token")
		if userErr == nil {
			d.cacheGcloudToken(userTok, true)
			return userTok, nil
		}

		return "", fmt.Errorf("gcloud print-access-token failed: %w (user fallback: %w)", err, userErr)
	}

	return "", err
}

func (d *defaultTokenCache) runGcloudWithTimeout(ctx context.Context, args ...string) (string, error) {
	cmdCtx, cancel := context.WithTimeout(ctx, d.gcloudTimeout())
	defer cancel()

	return d.runGcloudTokenCommand(cmdCtx, args...)
}

func (d *defaultTokenCache) cacheGcloudToken(tok string, preferUser bool) {
	d.mu.Lock()
	d.gcloudToken = tok
	d.gcloudExp = time.Now().Add(gcloudTokenTTL)
	d.preferUserGcloud = preferUser
	d.mu.Unlock()
}

func (d *defaultTokenCache) runGcloudTokenCommand(ctx context.Context, args ...string) (string, error) {
	bin := ResolveGcloudBinary(d.gcloudPath)
	cmd := exec.CommandContext(ctx, bin, args...)

	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("gcloud (%s) %s: %w", bin, strings.Join(args, " "), err)
	}

	tok := strings.TrimSpace(string(out))
	if tok == "" {
		return "", errors.New("gcloud returned empty access token")
	}

	return tok, nil
}

// ResolveGcloudBinary returns the gcloud CLI executable path.
// If configuredPath is non-empty, it expands a leading "~/" and returns it.
// Otherwise it checks PATH and falls back to common Google Cloud SDK install locations
// so GUI editors launched with a minimal desktop PATH still locate gcloud.
func ResolveGcloudBinary(configuredPath string) string {
	if trimmed := strings.TrimSpace(configuredPath); trimmed != "" {
		return expandHomePath(trimmed)
	}

	if found, err := exec.LookPath("gcloud"); err == nil && found != "" {
		return found
	}

	for _, candidate := range commonGcloudCandidates() {
		if isExecutableFile(candidate) {
			return candidate
		}
	}

	return "gcloud"
}

func expandHomePath(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") || (runtime.GOOS == "windows" && strings.HasPrefix(p, `~\`)) {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			if p == "~" {
				return home
			}

			return filepath.Join(home, p[2:])
		}
	}

	return p
}

func commonGcloudCandidates() []string {
	binNames := []string{"gcloud"}
	if runtime.GOOS == "windows" {
		binNames = []string{"gcloud.cmd", "gcloud.exe"}
	}

	var dirs []string
	if sdkRoot := strings.TrimSpace(os.Getenv("CLOUDSDK_ROOT_DIR")); sdkRoot != "" {
		dirs = append(dirs, filepath.Join(sdkRoot, "bin"))
	}

	if home, err := os.UserHomeDir(); err == nil && home != "" {
		dirs = append(dirs,
			filepath.Join(home, "google-cloud-sdk", "bin"),
			filepath.Join(home, ".gcloudsdk", "bin"),
			filepath.Join(home, ".local", "share", "google-cloud-sdk", "bin"),
			filepath.Join(home, ".local", "bin"),
			filepath.Join(home, "bin"),
		)
	}

	if runtime.GOOS == "windows" {
		if localAppData := strings.TrimSpace(os.Getenv("LOCALAPPDATA")); localAppData != "" {
			dirs = append(dirs, filepath.Join(localAppData, "Google", "Cloud SDK", "google-cloud-sdk", "bin"))
		}
		if progFiles := strings.TrimSpace(os.Getenv("ProgramFiles")); progFiles != "" {
			dirs = append(dirs, filepath.Join(progFiles, "Google", "Cloud SDK", "google-cloud-sdk", "bin"))
		}
	} else {
		dirs = append(dirs,
			"/usr/local/google-cloud-sdk/bin",
			"/opt/google-cloud-sdk/bin",
			"/opt/homebrew/share/google-cloud-sdk/bin",
			"/usr/local/share/google-cloud-sdk/bin",
			"/snap/bin",
			"/usr/lib/google-cloud-sdk/bin",
		)
	}

	out := make([]string, 0, len(dirs)*len(binNames))
	for _, dir := range dirs {
		for _, name := range binNames {
			out = append(out, filepath.Join(dir, name))
		}
	}

	return out
}

func isExecutableFile(path string) bool {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return false
	}

	if runtime.GOOS == "windows" {
		return true
	}

	return info.Mode().Perm()&0o111 != 0
}
