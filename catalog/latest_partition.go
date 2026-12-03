package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	defaultLatestPartitionTTL       = 6 * time.Hour
	defaultLatestPartitionMaxWait   = 15 * time.Second
	defaultLatestPartitionProbeWait = 2 * time.Second
	maxLatestPartitionEntries       = 512
	maxQueryJobPolls                = 10
	queryJobPollDelay               = 250 * time.Millisecond
)

var (
	latestPartitionNarrowWindows = []int{1, 7}
	latestPartitionWidenWindows  = []int{31, 61, 91, 180, 365, 1080}
)

// LatestPartitionOptions configures an on-demand Store.LatestPartition lookup.
type LatestPartitionOptions struct {
	// BillingProject overrides Store.EffectiveBillingProject() for both dry-runs
	// and the INFORMATION_SCHEMA.PARTITIONS query.
	BillingProject string
	// Location sets the BigQuery job location for the INFORMATION_SCHEMA.PARTITIONS
	// query.
	Location string
	// MaxBytesBilled caps billed bytes for the INFORMATION_SCHEMA.PARTITIONS query.
	// Zero leaves BigQuery's default uncapped behavior.
	MaxBytesBilled int64
	// Labels attaches BigQuery job labels to the INFORMATION_SCHEMA.PARTITIONS query.
	Labels map[string]string
	// MaxWait bounds the entire LatestPartition call (metadata fetch, view probe
	// wait, INFORMATION_SCHEMA lookup, and dry-run search). Zero defaults to 15s.
	MaxWait time.Duration
	// ForceRefresh bypasses cached results in memory and cache.db.
	ForceRefresh bool
}

// LatestPartitionSource describes how a LatestPartitionResult was determined.
type LatestPartitionSource string

const (
	// LatestPartitionSourceNone marks a table or view confirmed to have no partition column.
	LatestPartitionSourceNone LatestPartitionSource = "none"
	// LatestPartitionSourceInformationSchema marks an exact answer from INFORMATION_SCHEMA.PARTITIONS.
	LatestPartitionSourceInformationSchema LatestPartitionSource = "information_schema"
	// LatestPartitionSourceDryRunSearch marks a lower bound found by binary/stepped dry-run probing.
	LatestPartitionSourceDryRunSearch LatestPartitionSource = "dry_run_search"
	// LatestPartitionSourceFallback marks a partitioned view/table whose lookback windows all had no data.
	LatestPartitionSourceFallback LatestPartitionSource = "fallback"
)

// LatestPartitionResult reports where the newest data of a table or view lies
// on its partition column, or a definite "none".
type LatestPartitionResult struct {
	// HasPartition reports whether ref has a known partition column.
	HasPartition bool `json:"hasPartition"`
	// Column is the partition column name in ref's schema (or _PARTITIONDATE).
	Column string `json:"column,omitempty"`
	// ColumnType is the normalized BigQuery type of Column (DATE, DATETIME, TIMESTAMP, INT64).
	ColumnType string `json:"columnType,omitempty"`
	// IsRange reports whether Column uses integer-range partitioning.
	IsRange bool `json:"isRange,omitempty"`
	// Since is the lower-bound SQL literal when HasData is true (e.g. "'2026-11-26'" or "1000").
	Since string `json:"since,omitempty"`
	// FilterSQL is the ready-to-use WHERE predicate (e.g. "`dt` >= '2026-11-26'"
	// or "`dt` < CURRENT_DATE()" on fallback).
	FilterSQL string `json:"filterSql,omitempty"`
	// HasData reports whether a partition or window containing data was found.
	HasData bool `json:"hasData"`
	// WindowDays is the dry-run search window in days when Source is dry_run_search.
	WindowDays int `json:"windowDays,omitempty"`
	// Source identifies which step produced the result.
	Source LatestPartitionSource `json:"source,omitempty"`
	// PartitionID is the raw INFORMATION_SCHEMA.PARTITIONS partition_id when Source is information_schema.
	PartitionID string `json:"partitionId,omitempty"`
	// BaseTable is the resolved underlying table when known.
	BaseTable *TableRef `json:"baseTable,omitempty"`
	// FetchedAt records when this result was computed.
	FetchedAt time.Time `json:"fetchedAt"`
}

// Clone returns a deep copy of r.
func (r *LatestPartitionResult) Clone() *LatestPartitionResult {
	if r == nil {
		return nil
	}

	cp := *r
	if r.BaseTable != nil {
		bt := *r.BaseTable
		cp.BaseTable = &bt
	}

	return &cp
}

type latestPartitionCacheEntry struct {
	result      *LatestPartitionResult
	fetchedAt   time.Time
	lastUsedSeq uint64
}

type latestPartitionFlight struct {
	doneCh  chan struct{}
	cancel  context.CancelFunc
	waiters int
	done    bool
	res     *LatestPartitionResult
	err     error
}

// QueryJobRequest configures a lightweight single-cell BigQuery jobs.query call.
type QueryJobRequest struct {
	Project        string
	Location       string
	MaxBytesBilled int64
	Labels         map[string]string
	SQL            string
}

type bqQueryRequestBody struct {
	Query              string            `json:"query"`
	UseLegacySQL       bool              `json:"useLegacySql"`
	MaxResults         int64             `json:"maxResults,omitempty"`
	TimeoutMs          int64             `json:"timeoutMs,omitempty"`
	Location           string            `json:"location,omitempty"`
	MaximumBytesBilled string            `json:"maximumBytesBilled,omitempty"`
	Labels             map[string]string `json:"labels,omitempty"`
}

type bqQueryResponseBody struct {
	JobComplete  bool `json:"jobComplete"`
	JobReference struct {
		ProjectID string `json:"projectId"`
		JobID     string `json:"jobId"`
		Location  string `json:"location"`
	} `json:"jobReference"`
	Rows []struct {
		F []struct {
			V any `json:"v"`
		} `json:"f"`
	} `json:"rows"`
}

// QuerySingleCell runs a bounded SQL query via BigQuery REST v2 jobs.query
// (POST /projects/{projectId}/queries) and returns the first row's first column
// value as a string, or "" when the query returns no rows or NULL.
func (c *RestClient) QuerySingleCell(ctx context.Context, req QueryJobRequest) (string, error) {
	projectID := strings.TrimSpace(req.Project)
	if projectID == "" {
		return "", fmt.Errorf("%w: empty project id", ErrInvalidTableRef)
	}

	if strings.TrimSpace(req.SQL) == "" {
		return "", fmt.Errorf("%w: empty query", ErrDryRunRejected)
	}

	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("QuerySingleCell context: %w", err)
	}

	payload, err := marshalQueryJobRequest(ctx, req, c.timeout)
	if err != nil {
		return "", err
	}

	tokProvider := c.queryTokenProvider()
	endpoint := fmt.Sprintf("%sprojects/%s/queries", c.baseURL, url.PathEscape(projectID))
	raw, err := c.doPOST(ctx, endpoint, payload, tokProvider)
	if err != nil {
		return "", err
	}

	var resp bqQueryResponseBody
	if err = json.Unmarshal(raw, &resp); err != nil {
		return "", fmt.Errorf("%w: decode query response: %w", ErrAPIError, err)
	}

	if !resp.JobComplete {
		resp, err = c.pollQueryJob(ctx, projectID, strings.TrimSpace(req.Location), resp, tokProvider)
		if err != nil {
			return "", err
		}
	}

	return extractQuerySingleCell(resp), nil
}

func (c *RestClient) queryTokenProvider() TokenProvider {
	if c.dryRunTokenProvider != nil {
		return c.dryRunTokenProvider
	}

	return c.tokenProvider
}

func marshalQueryJobRequest(ctx context.Context, req QueryJobRequest, defaultTimeout time.Duration) ([]byte, error) {
	timeoutMs := defaultTimeout.Milliseconds()
	if dl, hasDL := ctx.Deadline(); hasDL {
		if rem := time.Until(dl).Milliseconds(); rem > 0 && (timeoutMs <= 0 || rem < timeoutMs) {
			timeoutMs = rem
		}
	}

	body := bqQueryRequestBody{
		Query:        req.SQL,
		UseLegacySQL: false,
		MaxResults:   1,
		TimeoutMs:    timeoutMs,
		Location:     strings.TrimSpace(req.Location),
	}
	if req.MaxBytesBilled > 0 {
		body.MaximumBytesBilled = strconv.FormatInt(req.MaxBytesBilled, 10)
	}
	if len(req.Labels) > 0 {
		body.Labels = maps.Clone(req.Labels)
	}

	payload, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("%w: marshal query request: %w", ErrAPIError, err)
	}

	return payload, nil
}

func (c *RestClient) pollQueryJob(
	ctx context.Context,
	projectID, fallbackLoc string,
	resp bqQueryResponseBody,
	tokProvider TokenProvider,
) (bqQueryResponseBody, error) {
	for polls := 0; !resp.JobComplete; polls++ {
		if polls >= maxQueryJobPolls {
			return bqQueryResponseBody{}, fmt.Errorf("%w: query job %s did not complete within %d polls", ErrAPIError, resp.JobReference.JobID, maxQueryJobPolls)
		}

		if resp.JobReference.JobID == "" {
			return bqQueryResponseBody{}, fmt.Errorf("%w: incomplete query response missing jobId", ErrAPIError)
		}

		select {
		case <-ctx.Done():
			return bqQueryResponseBody{}, ctx.Err()
		case <-time.After(queryJobPollDelay):
		}

		loc := resp.JobReference.Location
		if loc == "" {
			loc = fallbackLoc
		}

		pollURL := fmt.Sprintf(
			"%sprojects/%s/queries/%s?maxResults=1",
			c.baseURL,
			url.PathEscape(projectID),
			url.PathEscape(resp.JobReference.JobID),
		)
		if loc != "" {
			pollURL += "&location=" + url.QueryEscape(loc)
		}

		pollRaw, pollErr := c.doGETWithToken(ctx, pollURL, tokProvider)
		if pollErr != nil {
			return bqQueryResponseBody{}, pollErr
		}

		resp = bqQueryResponseBody{}
		if err := json.Unmarshal(pollRaw, &resp); err != nil {
			return bqQueryResponseBody{}, fmt.Errorf("%w: decode query poll response: %w", ErrAPIError, err)
		}
	}

	return resp, nil
}

func extractQuerySingleCell(resp bqQueryResponseBody) string {
	if len(resp.Rows) == 0 || len(resp.Rows[0].F) == 0 || resp.Rows[0].F[0].V == nil {
		return ""
	}

	if s, ok := resp.Rows[0].F[0].V.(string); ok {
		return s
	}

	return fmt.Sprint(resp.Rows[0].F[0].V)
}

func (c *RestClient) doGETWithToken(ctx context.Context, endpoint string, tokProvider TokenProvider) ([]byte, error) {
	body, err := c.doGETOnce(ctx, endpoint, tokProvider)
	if err != nil && errors.Is(err, errHTTPUnauthorized) && !c.customAuth && c.defaultAuth != nil {
		if retryTok, ok := c.defaultAuth.fallbackAfterUnauthorized(ctx, true); ok {
			return c.doGETOnce(ctx, endpoint, func(context.Context) (string, error) {
				return retryTok, nil
			})
		}
	}

	return body, err
}

// CachedLatestPartition returns a non-expired cached LatestPartitionResult for
// ref from memory or SQLite cache.db without performing any network calls.
// It is safe to call from interactive paths such as inline completion.
func (s *Store) CachedLatestPartition(ref TableRef) (*LatestPartitionResult, bool) {
	if s == nil {
		return nil, false
	}

	resolved := ref.WithDefaults(s.opts.DefaultProject, s.opts.DefaultDataset)
	if !resolved.IsComplete() {
		return nil, false
	}

	key := resolved.NormalizedKey()
	now := s.now()

	s.mu.Lock()
	if !s.closed {
		if entry, ok := s.latestParts[key]; ok {
			if !isCacheExpired(now, entry.fetchedAt.UnixNano(), defaultLatestPartitionTTL) && !s.isStaleFetch(entry.fetchedAt) {
				s.latestPartSeq++
				entry.lastUsedSeq = s.latestPartSeq
				res := entry.result.Clone()
				s.mu.Unlock()

				return res, true
			}

			delete(s.latestParts, key)
		}
	}
	disk := s.disk
	s.mu.Unlock()

	if disk == nil || isTempDataset(resolved.Dataset) {
		return nil, false
	}

	res, fetchedAt, ok := disk.getLatestPartition(resolved, now, defaultLatestPartitionTTL)
	if !ok || res == nil || s.isStaleFetch(fetchedAt) {
		return nil, false
	}

	s.putLatestPartitionMemory(key, res, fetchedAt, now)

	return res.Clone(), true
}

// LatestPartition determines where the newest data of ref lies on its partition
// column, returning a lower-bound filter (e.g. "`dt` >= '2026-11-26'") or a
// definite "none". It runs only on demand and never starts from background
// probes or completion.
//
// Concurrent callers for the same ref share one in-flight search while each
// caller enforces its own ctx and opts.MaxWait bound. Successful results are
// cached in a bounded LRU memory cache and in cache.db for 6 hours, separate
// from cache_ttl_seconds.
func (s *Store) LatestPartition(
	ctx context.Context,
	ref TableRef,
	opts LatestPartitionOptions,
) (*LatestPartitionResult, error) {
	if s == nil {
		return nil, ErrStoreClosed
	}

	resolved := ref.WithDefaults(s.opts.DefaultProject, s.opts.DefaultDataset)
	if !resolved.IsComplete() {
		return nil, fmt.Errorf("%w: %q needs a project and dataset", ErrInvalidTableRef, ref.FullName())
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if !opts.ForceRefresh {
		if cached, ok := s.CachedLatestPartition(resolved); ok {
			return cached, nil
		}
	}

	if !s.opts.BigQueryAPIEnabled {
		if meta, ok := s.GetTable(resolved); ok && isViewPartitionResolved(meta) && meta.EffectivePartitioning() == nil {
			res := &LatestPartitionResult{
				HasPartition: false,
				Source:       LatestPartitionSourceNone,
				FetchedAt:    s.now(),
			}

			return res, nil
		}

		return nil, fmt.Errorf("%w: BigQuery API is disabled", ErrAPIError)
	}

	billingProject := strings.TrimSpace(opts.BillingProject)
	if billingProject == "" {
		billingProject = s.EffectiveBillingProject()
	}

	if billingProject == "" {
		return nil, fmt.Errorf("%w: billing project is required for LatestPartition", ErrInvalidTableRef)
	}

	maxWait := opts.MaxWait
	if maxWait <= 0 {
		maxWait = defaultLatestPartitionMaxWait
	}

	callCtx, cancel := context.WithTimeout(ctx, maxWait)
	defer cancel()

	key := resolved.NormalizedKey()
	opts.BillingProject = billingProject
	opts.MaxWait = maxWait

	fl, err := s.acquireLatestPartitionFlight(key, resolved, opts)
	if err != nil {
		return nil, err
	}

	select {
	case <-fl.doneCh:
		if fl.err != nil {
			return nil, fl.err
		}

		return fl.res.Clone(), nil
	case <-callCtx.Done():
		s.abandonLatestPartitionFlight(key, fl)

		return nil, callCtx.Err()
	}
}

func (s *Store) acquireLatestPartitionFlight(
	key string,
	resolved TableRef,
	opts LatestPartitionOptions,
) (*latestPartitionFlight, error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()

		return nil, ErrStoreClosed
	}

	if fl, exists := s.latestPartFlights[key]; exists {
		fl.waiters++
		s.mu.Unlock()

		return fl, nil
	}

	flightBudget := max(opts.MaxWait, defaultLatestPartitionMaxWait)
	flightCtx, flightCancel := context.WithTimeout(s.ctx, flightBudget)
	fl := &latestPartitionFlight{
		doneCh:  make(chan struct{}),
		cancel:  flightCancel,
		waiters: 1,
	}
	s.latestPartFlights[key] = fl
	s.mu.Unlock()

	go func() {
		fetchStarted := s.fetchStartTime()
		res, err := s.computeLatestPartition(flightCtx, resolved, opts)
		if err == nil && res != nil {
			now := s.now()
			res.FetchedAt = fetchStarted
			s.putLatestPartitionMemory(key, res, fetchStarted, now)
			if s.disk != nil && !isTempDataset(resolved.Dataset) {
				s.disk.putLatestPartition(resolved, res, fetchStarted)
			}
		}

		s.mu.Lock()
		fl.res = res
		fl.err = err
		fl.done = true
		if s.latestPartFlights[key] == fl {
			delete(s.latestPartFlights, key)
		}
		fl.cancel()
		close(fl.doneCh)
		s.mu.Unlock()
	}()

	return fl, nil
}

func (s *Store) abandonLatestPartitionFlight(key string, fl *latestPartitionFlight) {
	s.mu.Lock()
	fl.waiters--
	if fl.waiters <= 0 && !fl.done {
		if s.latestPartFlights[key] == fl {
			delete(s.latestPartFlights, key)
		}
		fl.cancel()
	}
	s.mu.Unlock()
}

type resolvedPartitionTarget struct {
	meta          *TableMeta
	column        string
	columnType    string
	isRange       bool
	hintBaseTable TableRef
	none          bool
}

func (s *Store) computeLatestPartition(
	ctx context.Context,
	resolved TableRef,
	opts LatestPartitionOptions,
) (*LatestPartitionResult, error) {
	// Step 1: Resolve partition column from metadata / view probe, falling back
	// to an unfiltered dry-run when the probe does not finish in time.
	target, err := s.resolveLatestPartitionColumn(ctx, resolved, opts)
	if err != nil {
		return nil, err
	}

	if target.none {
		return &LatestPartitionResult{
			HasPartition: false,
			Source:       LatestPartitionSourceNone,
			FetchedAt:    s.now(),
		}, nil
	}

	// Step 2: Baseline dry-run (2 years ahead) and referencedTables discovery.
	baselineBytes, refTables, err := s.latestPartitionBaseline(ctx, resolved, opts.BillingProject, target)
	if err != nil {
		return nil, err
	}

	baseRef := s.selectLatestPartitionBaseTable(resolved, target, refTables)
	var baseRefPtr *TableRef
	if baseRef.IsComplete() {
		cp := baseRef
		baseRefPtr = &cp
	}

	// Step 3: Try INFORMATION_SCHEMA.PARTITIONS directly on the underlying table;
	// on any non-canceled failure, silently fall back to working through the view.
	if baseRef.IsComplete() && (target.meta == nil || target.meta.Type != TableTypeView || baseRef.NormalizedKey() != resolved.NormalizedKey()) {
		exactRes, exactHandled, exactErr := s.tryLatestPartitionInformationSchema(ctx, opts, target, baseRef)
		if exactErr != nil {
			return nil, exactErr
		}
		if exactHandled {
			return exactRes, nil
		}
	}

	if target.isRange {
		return nil, fmt.Errorf("%w: range-partitioned %s requires INFORMATION_SCHEMA.PARTITIONS access", ErrAPIError, resolved.FullName())
	}

	// Step 4: Stepped dry-run search through ref.
	return s.searchLatestPartitionByDryRuns(ctx, resolved, opts.BillingProject, target, baselineBytes, baseRefPtr)
}

func (s *Store) resolveLatestPartitionColumn(
	ctx context.Context,
	resolved TableRef,
	opts LatestPartitionOptions,
) (resolvedPartitionTarget, error) {
	probeWait := defaultLatestPartitionProbeWait
	if opts.MaxWait > 0 {
		half := opts.MaxWait / 2
		if half > 0 && half < probeWait {
			probeWait = half
		}
	}

	meta, ok := s.WaitForViewPartition(ctx, resolved, probeWait)
	if err := ctx.Err(); err != nil {
		return resolvedPartitionTarget{}, err
	}

	if meta != nil {
		if part := meta.EffectivePartitioning(); part != nil {
			col, colType, isRange := extractPartitionColumnSpec(meta, part)

			return resolvedPartitionTarget{
				meta:       meta,
				column:     col,
				columnType: colType,
				isRange:    isRange,
			}, nil
		}

		if ok {
			return resolvedPartitionTarget{meta: meta, none: true}, nil
		}
	}

	// Fallback: probe did not finish in time; dry-run SELECT * FROM ref and
	// parse any require_partition_filter rejection.
	_, dryErr := s.rest.DryRunQuery(ctx, opts.BillingProject, "", buildViewProbeBaselineSQL(resolved))
	if err := ctx.Err(); err != nil {
		return resolvedPartitionTarget{}, err
	}

	if dryErr == nil {
		return resolvedPartitionTarget{meta: meta, none: true}, nil
	}

	if errors.Is(dryErr, ErrDryRunRejected) {
		if partErr, matched := ParseRequiredPartitionFilterError(cleanDryRunErrorText(dryErr)); matched {
			col, colType, isRange := pickRequiredPartitionColumn(meta, partErr.Columns)
			if col != "" {
				return resolvedPartitionTarget{
					meta:          meta,
					column:        col,
					columnType:    colType,
					isRange:       isRange,
					hintBaseTable: partErr.Table.WithDefaults(s.opts.DefaultProject, s.opts.DefaultDataset),
				}, nil
			}

			return resolvedPartitionTarget{meta: meta, none: true}, nil
		}
	}

	return resolvedPartitionTarget{}, dryErr
}

func extractPartitionColumnSpec(meta *TableMeta, part *PartitionInfo) (string, string, bool) {
	if part == nil {
		return "", "", false
	}

	isRange := meta != nil && meta.RangePartitioning != nil && part.Field != ""
	if part.Field == "" {
		return "_PARTITIONDATE", "DATE", false
	}

	colName := part.Field
	colType := ""
	if meta != nil {
		if colMeta, found := meta.FindColumn(part.Field); found {
			colName = colMeta.Name
			colType = normalizeTypeName(colMeta.Type)
		}
	}

	if !isRange && (colType == "INT64" || colType == "INTEGER") {
		isRange = true
	}

	return colName, colType, isRange
}

func pickRequiredPartitionColumn(meta *TableMeta, cols []string) (string, string, bool) {
	if len(cols) == 0 {
		return "", "", false
	}

	// Prefer a concrete column matching meta.Schema (preserving view spelling).
	if meta != nil {
		for _, c := range cols {
			if isIngestionPartitionPseudoColumn(c) {
				continue
			}
			if colMeta, ok := meta.FindColumn(c); ok {
				norm := normalizeTypeName(colMeta.Type)
				isRange := norm == "INT64" || norm == "INTEGER"

				return colMeta.Name, norm, isRange
			}
		}
	}

	// Next prefer any concrete column reported in the error message.
	for _, c := range cols {
		if !isIngestionPartitionPseudoColumn(c) {
			return c, "", false
		}
	}

	// Fall back to _PARTITIONDATE when only ingestion-time pseudo-columns were reported.
	for _, c := range cols {
		if strings.EqualFold(c, "_PARTITIONDATE") {
			return "_PARTITIONDATE", "DATE", false
		}
	}

	return cols[0], "", false
}

func (s *Store) latestPartitionBaseline(
	ctx context.Context,
	resolved TableRef,
	billingProject string,
	target resolvedPartitionTarget,
) (int64, []TableRef, error) {
	if target.isRange {
		if target.meta != nil && target.meta.Type == TableTypeTable {
			return 0, []TableRef{resolved}, nil
		}

		//nolint:unqueryvet // BigQuery Capacitor column-invariance requires SELECT * for partition dry-run probes
		sql := fmt.Sprintf("SELECT * FROM %s WHERE %s >= 0", quoteBQTableRef(resolved), formatPartitionColumnSQL(target.column))
		res, err := s.rest.DryRunQuery(ctx, billingProject, "", sql)
		if err != nil {
			if ctx.Err() != nil {
				return 0, nil, ctx.Err()
			}

			return 0, nil, nil
		}

		return 0, res.ReferencedTables, nil
	}

	probeYear := s.now().UTC().Year() + 2
	futureDate := fmt.Sprintf("'%04d-06-15'", probeYear)
	//nolint:unqueryvet // BigQuery Capacitor column-invariance requires SELECT * for baseline and partition-pruning dry-run probes
	sql := fmt.Sprintf("SELECT * FROM %s WHERE %s >= %s", quoteBQTableRef(resolved), formatPartitionColumnSQL(target.column), futureDate)

	res, err := s.rest.DryRunQuery(ctx, billingProject, "", sql)
	if err != nil {
		return 0, nil, err
	}

	return res.TotalBytesProcessed, res.ReferencedTables, nil
}

func (s *Store) selectLatestPartitionBaseTable(
	resolved TableRef,
	target resolvedPartitionTarget,
	refTables []TableRef,
) TableRef {
	if target.meta != nil && target.meta.Type == TableTypeTable {
		return resolved
	}

	if len(refTables) == 1 {
		return refTables[0].WithDefaults(s.opts.DefaultProject, s.opts.DefaultDataset)
	}

	if len(refTables) == 0 && target.hintBaseTable.IsComplete() {
		return target.hintBaseTable
	}

	return TableRef{}
}

func (s *Store) tryLatestPartitionInformationSchema(
	ctx context.Context,
	opts LatestPartitionOptions,
	target resolvedPartitionTarget,
	baseRef TableRef,
) (*LatestPartitionResult, bool, error) {
	partID, err := s.rest.QuerySingleCell(ctx, QueryJobRequest{
		Project:        opts.BillingProject,
		Location:       opts.Location,
		MaxBytesBilled: opts.MaxBytesBilled,
		Labels:         opts.Labels,
		SQL:            latestPartitionSQL(baseRef),
	})
	if err != nil {
		if ctx.Err() != nil {
			return nil, false, ctx.Err()
		}

		s.logger.DebugContext(ctx, "INFORMATION_SCHEMA.PARTITIONS lookup failed; falling back to view dry-run search",
			slog.String("base_table", baseRef.FullName()),
			slog.Any("error", err))

		if target.isRange {
			return nil, false, err
		}

		return nil, false, nil
	}

	bt := baseRef
	if partID == "" {
		return &LatestPartitionResult{
			HasPartition: true,
			Column:       target.column,
			ColumnType:   target.columnType,
			IsRange:      target.isRange,
			HasData:      false,
			Source:       LatestPartitionSourceInformationSchema,
			BaseTable:    &bt,
			FetchedAt:    s.now(),
		}, true, nil
	}

	since, parseErr := partitionStart(target.isRange, partID)
	if parseErr != nil {
		s.logger.DebugContext(ctx, "unrecognized partition_id from INFORMATION_SCHEMA.PARTITIONS; falling back",
			slog.String("base_table", baseRef.FullName()),
			slog.String("partition_id", partID),
			slog.Any("error", parseErr))

		if target.isRange {
			return nil, false, parseErr
		}

		return nil, false, nil
	}

	return &LatestPartitionResult{
		HasPartition: true,
		Column:       target.column,
		ColumnType:   target.columnType,
		IsRange:      target.isRange,
		Since:        since,
		FilterSQL:    formatPartitionColumnSQL(target.column) + " >= " + since,
		HasData:      true,
		Source:       LatestPartitionSourceInformationSchema,
		PartitionID:  partID,
		BaseTable:    &bt,
		FetchedAt:    s.now(),
	}, true, nil
}

func (s *Store) searchLatestPartitionByDryRuns(
	ctx context.Context,
	resolved TableRef,
	billingProject string,
	target resolvedPartitionTarget,
	baselineBytes int64,
	baseRef *TableRef,
) (*LatestPartitionResult, error) {
	nowUTC := s.now().UTC()
	todayUTC := time.Date(nowUTC.Year(), nowUTC.Month(), nowUTC.Day(), 0, 0, 0, 0, time.UTC)
	colSQL := formatPartitionColumnSQL(target.column)
	tblSQL := quoteBQTableRef(resolved)

	probeDays := func(days int) (bool, string, error) {
		since := "'" + todayUTC.AddDate(0, 0, -days).Format("2006-01-02") + "'"
		//nolint:unqueryvet // BigQuery Capacitor column-invariance requires SELECT * for partition-pruning dry-run probes
		sql := fmt.Sprintf("SELECT * FROM %s WHERE %s >= %s", tblSQL, colSQL, since)

		res, err := s.rest.DryRunQuery(ctx, billingProject, "", sql)
		if err != nil {
			return false, "", err
		}

		return res.TotalBytesProcessed > baselineBytes, since, nil
	}

	has15, since15, err := probeDays(15)
	if err != nil {
		return nil, err
	}

	var foundDays int
	var foundSince string
	if has15 {
		foundDays, foundSince = 15, since15
		if d, since, matched, probeErr := findFirstWindowWithData(latestPartitionNarrowWindows, probeDays); probeErr != nil {
			return nil, probeErr
		} else if matched {
			foundDays, foundSince = d, since
		}
	} else {
		d, since, matched, probeErr := findFirstWindowWithData(latestPartitionWidenWindows, probeDays)
		if probeErr != nil {
			return nil, probeErr
		}
		if matched {
			foundDays, foundSince = d, since
		}
	}

	if foundDays > 0 {
		return &LatestPartitionResult{
			HasPartition: true,
			Column:       target.column,
			ColumnType:   target.columnType,
			Since:        foundSince,
			FilterSQL:    colSQL + " >= " + foundSince,
			HasData:      true,
			WindowDays:   foundDays,
			Source:       LatestPartitionSourceDryRunSearch,
			BaseTable:    baseRef,
			FetchedAt:    s.now(),
		}, nil
	}

	return &LatestPartitionResult{
		HasPartition: true,
		Column:       target.column,
		ColumnType:   target.columnType,
		HasData:      false,
		FilterSQL:    colSQL + " < " + fallbackCurrentExpr(target.column, target.columnType),
		Source:       LatestPartitionSourceFallback,
		BaseTable:    baseRef,
		FetchedAt:    s.now(),
	}, nil
}

func findFirstWindowWithData(
	windows []int,
	probe func(days int) (bool, string, error),
) (int, string, bool, error) {
	for _, days := range windows {
		hasData, since, err := probe(days)
		if err != nil {
			return 0, "", false, err
		}

		if hasData {
			return days, since, true, nil
		}
	}

	return 0, "", false, nil
}

func (s *Store) putLatestPartitionMemory(key string, res *LatestPartitionResult, fetchedAt, now time.Time) {
	if res == nil {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed {
		return
	}

	limit := s.latestPartMaxEntries
	if limit <= 0 {
		limit = maxLatestPartitionEntries
	}

	if _, exists := s.latestParts[key]; !exists && len(s.latestParts) >= limit {
		s.evictLatestPartitionsLocked(now, limit)
	}

	s.latestPartSeq++
	s.latestParts[key] = &latestPartitionCacheEntry{
		result:      res.Clone(),
		fetchedAt:   fetchedAt,
		lastUsedSeq: s.latestPartSeq,
	}
}

func (s *Store) evictLatestPartitionsLocked(now time.Time, limit int) {
	for k, e := range s.latestParts {
		if isCacheExpired(now, e.fetchedAt.UnixNano(), defaultLatestPartitionTTL) {
			delete(s.latestParts, k)
		}
	}

	for len(s.latestParts) >= limit {
		victimKey, ok := s.oldestLatestPartitionKeyLocked()
		if !ok {
			return
		}

		delete(s.latestParts, victimKey)
	}
}

func (s *Store) oldestLatestPartitionKeyLocked() (string, bool) {
	var (
		victimKey string
		victimSeq uint64
		hasVictim bool
	)
	for k, e := range s.latestParts {
		if !hasVictim || e.lastUsedSeq < victimSeq || (e.lastUsedSeq == victimSeq && k < victimKey) {
			victimKey = k
			victimSeq = e.lastUsedSeq
			hasVictim = true
		}
	}

	return victimKey, hasVictim
}

func formatPartitionColumnSQL(col string) string {
	if isIngestionPartitionPseudoColumn(col) {
		return col
	}

	return quoteBQIdent(col)
}

func fallbackCurrentExpr(col, colType string) string {
	switch {
	case strings.EqualFold(col, "_PARTITIONTIME") || colType == "TIMESTAMP":
		return "CURRENT_TIMESTAMP()"
	case colType == "DATETIME":
		return "CURRENT_DATETIME()"
	default:
		return "CURRENT_DATE()"
	}
}

// latestPartitionSQL builds the INFORMATION_SCHEMA.PARTITIONS query for table's
// latest non-empty partition. Range partition IDs are integers and time
// partition IDs are fixed-width digit strings, so both order as INT64.
func latestPartitionSQL(table TableRef) string {
	esc := strings.NewReplacer(`\`, `\\`, "`", "\\`")
	partitions := "`" + esc.Replace(table.Project) + "." + esc.Replace(table.Dataset) + ".INFORMATION_SCHEMA.PARTITIONS`"

	return "SELECT partition_id FROM " + partitions + " WHERE table_name = " + sqlStringLiteral(table.Table) +
		" AND partition_id NOT IN ('__NULL__', '__UNPARTITIONED__') AND total_rows > 0" +
		" ORDER BY SAFE_CAST(partition_id AS INT64) DESC LIMIT 1"
}

func sqlStringLiteral(s string) string {
	return "'" + strings.NewReplacer(`\`, `\\`, `'`, `\'`, "\n", `\n`, "\r", `\r`).Replace(s) + "'"
}

// partitionStart converts a BigQuery INFORMATION_SCHEMA.PARTITIONS partition_id
// into a GoogleSQL lower-bound literal: an integer for range partitioning, or a
// string literal GoogleSQL coerces to DATE, DATETIME, or TIMESTAMP.
func partitionStart(isRange bool, id string) (string, error) {
	if isRange {
		if _, err := strconv.ParseInt(id, 10, 64); err != nil {
			return "", fmt.Errorf("range partition %q is not an integer", id)
		}

		return id, nil
	}

	for _, c := range id {
		if c < '0' || c > '9' {
			return "", fmt.Errorf("time partition %q is not a date", id)
		}
	}

	switch len(id) {
	case 4: // YEAR
		return "'" + id + "-01-01'", nil
	case 6: // MONTH
		return "'" + id[:4] + "-" + id[4:] + "-01'", nil
	case 8: // DAY
		return "'" + id[:4] + "-" + id[4:6] + "-" + id[6:] + "'", nil
	case 10: // HOUR
		return "'" + id[:4] + "-" + id[4:6] + "-" + id[6:8] + " " + id[8:] + ":00:00'", nil
	default:
		return "", fmt.Errorf("time partition %q is not a date", id)
	}
}
