package catalog

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	infoSchemaQueryTimeoutMs       = 15_000
	infoSchemaPageSize             = 2_500
	maxInfoSchemaQueryPages        = 20
	maxInfoSchemaPollAttempts      = 20
	defaultInfoSchemaPollDelay     = 250 * time.Millisecond
	infoSchemaTombstoneTTL         = 24 * time.Hour
	maxAllowedInfoSchemaPerDataset = 100_000
	maxAllowedInfoSchemaTotalRows  = 500_000
)

var errQueryLimitExceeded = errors.New("bigquery query limit exceeded")

type infoSchemaTablesRequest struct {
	BillingProject string
	TargetProject  string
	Location       string
	MaxPerDataset  int
	MaxTotalRows   int
	MaxBytesBilled int64
	Labels         map[string]string
}

type infoSchemaTablesResult struct {
	Rows      []TableSummary
	Truncated bool
	PagesRead int
}

type bqInfoSchemaQueryRequest struct {
	Query              string            `json:"query"`
	UseLegacySQL       bool              `json:"useLegacySql"`
	JobCreationMode    string            `json:"jobCreationMode"`
	MaxResults         int64             `json:"maxResults"`
	TimeoutMs          int64             `json:"timeoutMs"`
	Location           string            `json:"location"`
	MaximumBytesBilled string            `json:"maximumBytesBilled,omitempty"`
	Labels             map[string]string `json:"labels,omitempty"`
	ParameterMode      string            `json:"parameterMode,omitempty"`
	QueryParameters    []bqQueryParam    `json:"queryParameters,omitempty"`
}

// bqQueryParam is one named scalar query parameter.
type bqQueryParam struct {
	Name           string             `json:"name"`
	ParameterType  bqQueryParamType   `json:"parameterType"`
	ParameterValue bqQueryParamScalar `json:"parameterValue"`
}

type bqQueryParamType struct {
	Type      string            `json:"type"`
	ArrayType *bqQueryParamType `json:"arrayType,omitempty"`
}

type bqQueryParamScalar struct {
	Value       string               `json:"value,omitempty"`
	ArrayValues []bqQueryParamScalar `json:"arrayValues,omitempty"`
}

// stringQueryParam returns the named STRING parameter name = v.
func stringQueryParam(name, v string) bqQueryParam {
	return bqQueryParam{
		Name:           name,
		ParameterType:  bqQueryParamType{Type: "STRING"},
		ParameterValue: bqQueryParamScalar{Value: v},
	}
}

// stringArrayQueryParam returns the named ARRAY<STRING> parameter name = vals.
func stringArrayQueryParam(name string, vals []string) bqQueryParam {
	values := make([]bqQueryParamScalar, len(vals))
	for i, v := range vals {
		values[i] = bqQueryParamScalar{Value: v}
	}

	return bqQueryParam{
		Name:           name,
		ParameterType:  bqQueryParamType{Type: "ARRAY", ArrayType: &bqQueryParamType{Type: "STRING"}},
		ParameterValue: bqQueryParamScalar{ArrayValues: values},
	}
}

// int64QueryParam returns the named INT64 parameter name = v.
func int64QueryParam(name string, v int64) bqQueryParam {
	return bqQueryParam{
		Name:           name,
		ParameterType:  bqQueryParamType{Type: "INT64"},
		ParameterValue: bqQueryParamScalar{Value: strconv.FormatInt(v, 10)},
	}
}

type bqQueryErrorProto struct {
	Reason   string `json:"reason"`
	Location string `json:"location"`
	Message  string `json:"message"`
}

type bqCellValue struct {
	str     string
	num     int64
	hasNum  bool
	present bool
}

// UnmarshalJSON decodes a BigQuery QueryResponse cell value directly without
// boxing into any/interface{} (P1-2). Common BigQuery table_type constants are
// interned and decimal integers (such as UNIX_MICROS timestamps) are parsed
// without allocating a string copy.
func (c *bqCellValue) UnmarshalJSON(data []byte) error {
	c.present = true
	data = bytes.TrimSpace(data)
	if len(data) == 0 || bytes.Equal(data, []byte("null")) {
		c.str = ""
		c.num = 0
		c.hasNum = false

		return nil
	}

	if len(data) >= 2 && data[0] == '"' && data[len(data)-1] == '"' {
		inner := data[1 : len(data)-1]
		if bytes.IndexByte(inner, '\\') < 0 {
			c.decodeUnescapedBytes(inner)

			return nil
		}

		var s string
		if err := json.Unmarshal(data, &s); err != nil {
			return err
		}
		c.str = s
		c.hasNum = false

		return nil
	}

	if n, ok := parseDecimalInt64Bytes(data); ok {
		c.num = n
		c.hasNum = true
		c.str = ""

		return nil
	}

	c.str = string(data)
	c.hasNum = false

	return nil
}

func (c *bqCellValue) decodeUnescapedBytes(inner []byte) {
	switch string(inner) {
	case "BASE TABLE":
		c.str = "BASE TABLE"
		c.hasNum = false

		return
	case "VIEW":
		c.str = "VIEW"
		c.hasNum = false

		return
	case "MATERIALIZED VIEW":
		c.str = "MATERIALIZED VIEW"
		c.hasNum = false

		return
	case "EXTERNAL":
		c.str = "EXTERNAL"
		c.hasNum = false

		return
	case "SNAPSHOT":
		c.str = "SNAPSHOT"
		c.hasNum = false

		return
	case "CLONE":
		c.str = "CLONE"
		c.hasNum = false

		return
	}

	if n, ok := parseDecimalInt64Bytes(inner); ok {
		c.num = n
		c.hasNum = true
		c.str = ""

		return
	}

	c.str = string(inner)
	c.hasNum = false
}

func parseDecimalInt64Bytes(b []byte) (int64, bool) {
	if len(b) == 0 {
		return 0, false
	}

	neg := false
	i := 0
	switch b[0] {
	case '-':
		neg = true
		i = 1
	case '+':
		i = 1
	}

	if i >= len(b) {
		return 0, false
	}

	var val uint64
	for ; i < len(b); i++ {
		ch := b[i]
		if ch < '0' || ch > '9' {
			return 0, false
		}

		digit := uint64(ch - '0')
		if val > (math.MaxInt64-digit)/10 {
			return 0, false
		}
		val = val*10 + digit
	}

	if neg {
		return -int64(val), true
	}

	return int64(val), true
}

type bqInfoSchemaCell struct {
	V bqCellValue `json:"v"`
}

type bqInfoSchemaRow struct {
	F [4]bqInfoSchemaCell `json:"f"`
}

type bqInfoSchemaQueryResponse struct {
	JobComplete  bool                `json:"jobComplete"`
	PageToken    string              `json:"pageToken"`
	Errors       []bqQueryErrorProto `json:"errors"`
	JobReference struct {
		ProjectID string `json:"projectId"`
		JobID     string `json:"jobId"`
		Location  string `json:"location"`
	} `json:"jobReference"`
	Rows []bqInfoSchemaRow `json:"rows"`
}

func isQueryLimitExceededReason(reason string) bool {
	switch strings.ToLower(strings.TrimSpace(reason)) {
	case "bytesbilledlimitexceeded", "resourcesexceeded", "billingtierlimitexceeded":
		return true
	default:
		return false
	}
}

func isQueryLimitExceededErrorBody(env *googleAPIErrorBody) bool {
	if env == nil {
		return false
	}

	for _, item := range env.Errors {
		if isQueryLimitExceededReason(item.Reason) {
			return true
		}
	}

	return false
}

// classifyQueryResponseErrors inspects HTTP 200 OK BigQuery QueryResponse /
// GetQueryResultsResponse in-body errors before accepting rows (C1).
func classifyQueryResponseErrors(errs []bqQueryErrorProto) error {
	if len(errs) == 0 {
		return nil
	}

	firstMsg := strings.TrimSpace(errs[0].Message)
	if firstMsg == "" {
		firstMsg = strings.TrimSpace(errs[0].Reason)
	}
	if firstMsg == "" {
		firstMsg = "query returned errors"
	}

	for _, e := range errs {
		if isRateLimitReason(e.Reason) {
			return fmt.Errorf("%w: query response error (%s): %s", ErrRateLimited, e.Reason, firstMsg)
		}
	}

	for _, e := range errs {
		if strings.EqualFold(strings.TrimSpace(e.Reason), "vpcServiceControls") ||
			strings.Contains(strings.ToLower(e.Message), "vpc service controls") {
			return fmt.Errorf("%w: query response error (%s): %s", ErrVPCServiceControls, e.Reason, firstMsg)
		}
	}

	for _, e := range errs {
		switch strings.ToLower(strings.TrimSpace(e.Reason)) {
		case "accessdenied", "forbidden":
			return fmt.Errorf("%w: %w: query response error (%s): %s", ErrUnauthorized, errAccessDenied, e.Reason, firstMsg)
		}
	}

	for _, e := range errs {
		if isQueryLimitExceededReason(e.Reason) {
			return fmt.Errorf("%w: query response error (%s): %s", errQueryLimitExceeded, e.Reason, firstMsg)
		}
	}

	for _, e := range errs {
		if strings.EqualFold(strings.TrimSpace(e.Reason), "invalidQuery") {
			return fmt.Errorf("%w: %w: query response error (%s): %s", ErrAPIError, errInvalidQuery, e.Reason, firstMsg)
		}
	}

	return fmt.Errorf("%w: query response error (%s): %s", ErrAPIError, errs[0].Reason, firstMsg)
}

func isValidInfoSchemaRegion(loc string) bool {
	if loc == "" || len(loc) > 64 {
		return false
	}

	for _, r := range loc {
		isAlphaNum := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
		if !isAlphaNum && r != '-' && r != '_' {
			return false
		}
	}

	return true
}

func isValidInfoSchemaProject(project string) bool {
	if project == "" || len(project) > 256 {
		return false
	}

	for _, r := range project {
		isAlphaNum := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
		if !isAlphaNum && r != '.' && r != '_' && r != ':' && r != '-' {
			return false
		}
	}

	return true
}

// buildInfoSchemaTablesSQL constructs the bounded regional INFORMATION_SCHEMA.TABLES
// query using inline validated integer literals, lowercase region-<loc>, and a
// backtick-escaped project identifier supporting domain-scoped projects (e.g.
// example.com:proj).
func buildInfoSchemaTablesSQL(projectID, location string, maxPerDataset, maxTotalRows int) (string, error) {
	proj, loc, err := infoSchemaRegionTarget(projectID, location)
	if err != nil {
		return "", err
	}

	perDS := clampInfoSchemaCap(maxPerDataset, defaultInfoSchemaMaxPerDataset, maxAllowedInfoSchemaPerDataset)
	total := clampInfoSchemaCap(maxTotalRows, defaultInfoSchemaMaxTotalRows, maxAllowedInfoSchemaTotalRows)

	return fmt.Sprintf(
		" SELECT table_schema, table_name, table_type, UNIX_MICROS(creation_time) AS created_us\n"+
			"   FROM `%s`.`region-%s`.INFORMATION_SCHEMA.TABLES\n"+
			"  WHERE NOT STARTS_WITH(table_schema, '_')\n"+
			"QUALIFY ROW_NUMBER() OVER (\n"+
			"          PARTITION BY table_schema\n"+
			"              ORDER BY creation_time DESC, table_name DESC\n"+
			"        ) <= %d\n"+
			"  ORDER BY creation_time DESC, table_schema, table_name\n"+
			"  LIMIT %d",
		proj,
		strings.ToLower(loc),
		perDS,
		total,
	), nil
}

func clampInfoSchemaCap(val, fallback, maxVal int) int {
	if val <= 0 {
		val = fallback
	}

	return min(val, maxVal)
}

func mapInfoSchemaTableType(raw string) TableType {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "BASE TABLE", "TABLE":
		return TableTypeTable
	case "VIEW":
		return TableTypeView
	case "MATERIALIZED VIEW", "MATERIALIZED_VIEW":
		return TableTypeMaterializedView
	case "EXTERNAL":
		return TableTypeExternal
	case "SNAPSHOT":
		return TableTypeSnapshot
	case "CLONE":
		return TableTypeClone
	default:
		return TableTypeTable
	}
}

func isNativeInfoSchemaDataset(dsType string) bool {
	switch strings.ToUpper(strings.TrimSpace(dsType)) {
	case "", "DEFAULT", "PUBLIC":
		return true
	default:
		return false
	}
}

func (c *RestClient) queryInfoSchemaTables(ctx context.Context, req infoSchemaTablesRequest) (infoSchemaTablesResult, error) {
	billing := strings.TrimSpace(req.BillingProject)
	target := strings.TrimSpace(req.TargetProject)
	loc := strings.TrimSpace(req.Location)
	if billing == "" || target == "" || loc == "" {
		return infoSchemaTablesResult{}, fmt.Errorf("%w: billing project, target project, and location are required", ErrInvalidTableRef)
	}

	maxTotal := clampInfoSchemaCap(req.MaxTotalRows, defaultInfoSchemaMaxTotalRows, maxAllowedInfoSchemaTotalRows)
	sqlText, err := buildInfoSchemaTablesSQL(target, loc, req.MaxPerDataset, maxTotal)
	if err != nil {
		return infoSchemaTablesResult{}, err
	}

	var rows []TableSummary
	pages, truncated, err := c.runInfoSchemaRowsQuery(ctx, infoSchemaRowsQuery{
		billing:        billing,
		location:       loc,
		source:         target + " region-" + strings.ToLower(loc) + " INFORMATION_SCHEMA.TABLES",
		sql:            sqlText,
		maxBytesBilled: req.MaxBytesBilled,
		labels:         req.Labels,
	}, func(page []bqInfoSchemaRow, more bool) {
		if rows == nil {
			initCap := len(page)
			if more {
				initCap = min(maxTotal, max(initCap*4, infoSchemaPageSize*2))
			}
			rows = make([]TableSummary, 0, initCap)
		}
		rows = appendInfoSchemaRows(rows, target, page)
	})
	if err != nil {
		return infoSchemaTablesResult{}, err
	}

	if len(rows) >= maxTotal {
		truncated = true
		if len(rows) > maxTotal {
			rows = rows[:maxTotal]
		}
	}

	return infoSchemaTablesResult{
		Rows:      rows,
		Truncated: truncated,
		PagesRead: pages,
	}, nil
}

// infoSchemaRowsQuery is one bounded INFORMATION_SCHEMA query whose rows have
// at most four columns (bqInfoSchemaRow).
type infoSchemaRowsQuery struct {
	billing        string
	location       string
	source         string // names the query in log lines
	sql            string
	maxBytesBilled int64
	labels         map[string]string
	params         []bqQueryParam // named parameters (@name in sql)
	pageSize       int64          // rows per page; 0: infoSchemaPageSize
}

func (q infoSchemaRowsQuery) rowsPerPage() int64 {
	if q.pageSize > 0 {
		return q.pageSize
	}

	return infoSchemaPageSize
}

// runInfoSchemaRowsQuery runs q in its location, polls the job until it
// completes, and passes each page of rows to visit, with more set while
// another page follows. It reads at most maxInfoSchemaQueryPages pages;
// truncated reports that the page cap cut the result. Row caps belong to the
// caller, through the SQL LIMIT and visit.
func (c *RestClient) runInfoSchemaRowsQuery(
	ctx context.Context,
	q infoSchemaRowsQuery,
	visit func(rows []bqInfoSchemaRow, more bool),
) (pages int, truncated bool, err error) {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return 0, false, fmt.Errorf("INFORMATION_SCHEMA query context: %w", ctxErr)
	}

	payload, err := marshalInfoSchemaQueryRequest(q.sql, q.location, q.maxBytesBilled, q.labels, q.params, q.rowsPerPage())
	if err != nil {
		return 0, false, err
	}

	tokProvider := c.queryTokenProvider()
	endpoint := fmt.Sprintf("%sprojects/%s/queries", c.baseURL, url.PathEscape(q.billing))
	httpTimeout := max(c.timeout, time.Duration(infoSchemaQueryTimeoutMs)*time.Millisecond+5*time.Second)
	raw, err := c.doPOSTWithTimeout(ctx, endpoint, payload, tokProvider, httpTimeout)
	if err != nil {
		return 0, false, err
	}

	resp, err := decodeAndCheckInfoSchemaResponse(raw)
	if err != nil {
		return 0, false, err
	}

	if !resp.JobComplete {
		resp, err = c.pollInfoSchemaQueryJob(ctx, q.billing, q.location, q.rowsPerPage(), resp, tokProvider)
		if err != nil {
			return 0, false, err
		}
	}

	return c.collectInfoSchemaPages(ctx, q, resp, tokProvider, visit)
}

func marshalInfoSchemaQueryRequest(
	sqlText, location string,
	maxBytesBilled int64,
	labels map[string]string,
	params []bqQueryParam,
	pageSize int64,
) ([]byte, error) {
	if maxBytesBilled <= 0 {
		maxBytesBilled = defaultInfoSchemaMaxBytesBilled
	}

	body := bqInfoSchemaQueryRequest{
		Query:              sqlText,
		UseLegacySQL:       false,
		JobCreationMode:    "JOB_CREATION_REQUIRED",
		MaxResults:         pageSize,
		TimeoutMs:          infoSchemaQueryTimeoutMs,
		Location:           location,
		MaximumBytesBilled: strconv.FormatInt(maxBytesBilled, 10),
	}
	if len(labels) > 0 {
		body.Labels = maps.Clone(labels)
	}
	if len(params) > 0 {
		body.ParameterMode = "NAMED"
		body.QueryParameters = params
	}

	payload, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("%w: marshal INFORMATION_SCHEMA query: %w", ErrAPIError, err)
	}

	return payload, nil
}

func decodeAndCheckInfoSchemaResponse(raw []byte) (bqInfoSchemaQueryResponse, error) {
	var resp bqInfoSchemaQueryResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return bqInfoSchemaQueryResponse{}, fmt.Errorf("%w: decode INFORMATION_SCHEMA query response: %w", ErrAPIError, err)
	}

	if err := classifyQueryResponseErrors(resp.Errors); err != nil {
		return bqInfoSchemaQueryResponse{}, err
	}

	return resp, nil
}

func (c *RestClient) pollInfoSchemaQueryJob(
	ctx context.Context,
	billingProject, fallbackLoc string,
	pageSize int64,
	resp bqInfoSchemaQueryResponse,
	tokProvider TokenProvider,
) (bqInfoSchemaQueryResponse, error) {
	pollDelay := defaultInfoSchemaPollDelay
	if c.timeout > 0 && c.timeout < pollDelay {
		pollDelay = max(c.timeout/4, time.Millisecond)
	}

	pollTimeoutMs := int64(2000)
	if c.timeout > 0 {
		if half := c.timeout.Milliseconds() / 2; half < pollTimeoutMs {
			pollTimeoutMs = max(half, 1)
		}
	}

	for polls := 0; !resp.JobComplete; polls++ {
		if polls >= maxInfoSchemaPollAttempts {
			return bqInfoSchemaQueryResponse{}, fmt.Errorf(
				"%w: INFORMATION_SCHEMA job %s did not complete within %d polls",
				ErrAPIError, resp.JobReference.JobID, maxInfoSchemaPollAttempts,
			)
		}

		if resp.JobReference.JobID == "" {
			return bqInfoSchemaQueryResponse{}, fmt.Errorf("%w: incomplete INFORMATION_SCHEMA response missing jobId", ErrAPIError)
		}

		timer := time.NewTimer(pollDelay)
		select {
		case <-ctx.Done():
			timer.Stop()

			return bqInfoSchemaQueryResponse{}, ctx.Err()
		case <-timer.C:
		}

		jobProj := resp.JobReference.ProjectID
		if jobProj == "" {
			jobProj = billingProject
		}
		loc := resp.JobReference.Location
		if loc == "" {
			loc = fallbackLoc
		}

		pollURL := buildQueryResultsURL(c.baseURL, jobProj, resp.JobReference.JobID, loc, "", pageSize, pollTimeoutMs)
		pollRaw, err := c.doGETWithToken(ctx, pollURL, tokProvider)
		if err != nil {
			return bqInfoSchemaQueryResponse{}, err
		}

		resp, err = decodeAndCheckInfoSchemaResponse(pollRaw)
		if err != nil {
			return bqInfoSchemaQueryResponse{}, err
		}
	}

	return resp, nil
}

func (c *RestClient) collectInfoSchemaPages(
	ctx context.Context,
	q infoSchemaRowsQuery,
	firstResp bqInfoSchemaQueryResponse,
	tokProvider TokenProvider,
	visit func(rows []bqInfoSchemaRow, more bool),
) (pagesRead int, truncated bool, err error) {
	visit(firstResp.Rows, firstResp.PageToken != "")
	pagesRead = 1
	rowsRead := len(firstResp.Rows)
	pageToken := firstResp.PageToken
	jobID := firstResp.JobReference.JobID
	jobProj := firstResp.JobReference.ProjectID
	if jobProj == "" {
		jobProj = q.billing
	}
	loc := firstResp.JobReference.Location
	if loc == "" {
		loc = q.location
	}

	for pageToken != "" {
		if pagesRead >= maxInfoSchemaQueryPages {
			c.log().WarnContext(ctx, "bigquery INFORMATION_SCHEMA query truncated at page limit",
				slog.String("source", q.source),
				slog.String("location", loc),
				slog.Int("max_pages", maxInfoSchemaQueryPages),
				slog.Int("rows_returned", rowsRead))

			return pagesRead, true, nil
		}

		if jobID == "" {
			return pagesRead, false, fmt.Errorf("%w: paginated INFORMATION_SCHEMA response missing jobId", ErrAPIError)
		}

		if err := ctx.Err(); err != nil {
			return pagesRead, false, fmt.Errorf("collectInfoSchemaPages context: %w", err)
		}

		pageURL := buildQueryResultsURL(c.baseURL, jobProj, jobID, loc, pageToken, q.rowsPerPage(), 0)
		raw, err := c.doGETWithToken(ctx, pageURL, tokProvider)
		if err != nil {
			return pagesRead, false, err
		}

		pageResp, err := decodeAndCheckInfoSchemaResponse(raw)
		if err != nil {
			return pagesRead, false, err
		}

		pagesRead++
		rowsRead += len(pageResp.Rows)
		pageToken = pageResp.PageToken
		visit(pageResp.Rows, pageToken != "")
	}

	return pagesRead, false, nil
}

func buildQueryResultsURL(baseURL, billingProject, jobID, location, pageToken string, pageSize, timeoutMs int64) string {
	endpoint := fmt.Sprintf(
		"%sprojects/%s/queries/%s?maxResults=%d",
		baseURL,
		url.PathEscape(billingProject),
		url.PathEscape(jobID),
		pageSize,
	)
	if location != "" {
		endpoint += "&location=" + url.QueryEscape(location)
	}
	if pageToken != "" {
		endpoint += "&pageToken=" + url.QueryEscape(pageToken)
	}
	if timeoutMs > 0 {
		endpoint += "&timeoutMs=" + strconv.FormatInt(timeoutMs, 10)
	}

	return endpoint
}

func appendInfoSchemaRows(
	dst []TableSummary,
	targetProject string,
	wireRows []bqInfoSchemaRow,
) []TableSummary {
	for i := range wireRows {
		row := &wireRows[i]
		if !row.F[2].V.present {
			continue
		}

		dsName := strings.TrimSpace(queryCellString(row.F[0].V))
		tblName := strings.TrimSpace(queryCellString(row.F[1].V))
		if dsName == "" || tblName == "" || isTempDataset(dsName) {
			continue
		}

		tblType := mapInfoSchemaTableType(queryCellString(row.F[2].V))

		var createdAt time.Time
		if row.F[3].V.present {
			if us, ok := queryCellInt64(row.F[3].V); ok && us > 0 {
				createdAt = unixMicrosToTableTime(us)
			}
		}

		dst = append(dst, TableSummary{
			Ref: TableRef{
				Project: targetProject,
				Dataset: dsName,
				Table:   tblName,
			},
			Type:         tblType,
			CreationTime: createdAt,
		})
	}

	return dst
}

func queryCellString(v bqCellValue) string {
	if !v.present {
		return ""
	}

	if v.hasNum && v.str == "" {
		return strconv.FormatInt(v.num, 10)
	}

	return v.str
}

func queryCellInt64(v bqCellValue) (int64, bool) {
	if !v.present {
		return 0, false
	}

	if v.hasNum {
		return v.num, true
	}

	s := strings.TrimSpace(v.str)
	if s == "" {
		return 0, false
	}

	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		return n, true
	}

	if f, err := strconv.ParseFloat(s, 64); err == nil {
		return int64(f), true
	}

	return 0, false
}

type infoSchemaRegionGroup struct {
	project  string
	location string
	due      []DatasetSummary
}

func (idx *catalogIndexer) infoSchemaBillingProject(cfg IndexConfig) string {
	if bp := strings.TrimSpace(cfg.BillingProject); bp != "" {
		return bp
	}

	return strings.TrimSpace(idx.store.opts.DefaultProject)
}

func (idx *catalogIndexer) isInfoSchemaTombstoned(billingProject, project string, now time.Time) bool {
	if idx.store.disk == nil {
		return false
	}

	row, ok := idx.store.disk.getIndexMeta("info_schema", billingProject, project, "")
	if !ok {
		return false
	}

	return row.ExpiresAt > now.UnixNano()
}

func (idx *catalogIndexer) setActiveSource(src SearchSource) {
	idx.mu.Lock()
	changed := idx.activeSource != src
	idx.activeSource = src
	idx.mu.Unlock()

	if changed {
		idx.store.notifyIndexStatusSubscribers()
	}
}

// refreshMissingLocationsForInfoSchema performs a single datasets.list refresh
// per qualifying project (>= threshold due datasets) whose v2-backfilled rows
// have empty locations so regional INFORMATION_SCHEMA grouping can see each
// dataset's location and type.
func (idx *catalogIndexer) refreshMissingLocationsForInfoSchema(
	ctx context.Context,
	cfg IndexConfig,
	due []DatasetSummary,
	threshold int,
) (refreshedAny, ok bool) {
	dueCountByProj := make(map[string]int)
	for _, ds := range due {
		dueCountByProj[strings.ToLower(ds.Ref.Project)]++
	}

	seenProj := make(map[string]struct{})
	now := idx.store.now()

	for _, ds := range due {
		if ds.Location != "" {
			continue
		}

		projLow := strings.ToLower(ds.Ref.Project)
		if dueCountByProj[projLow] < threshold {
			continue
		}
		if _, checked := seenProj[projLow]; checked {
			continue
		}
		seenProj[projLow] = struct{}{}

		if idx.isLocationRefreshDone(projLow) {
			continue
		}

		if idx.isProjectSkippedForLocationRefresh(ds.Ref.Project, now) {
			idx.markLocationRefreshDone(projLow)

			continue
		}

		if !idx.refreshProjectDatasets(ctx, cfg, ds.Ref.Project, true) {
			return refreshedAny, false
		}
		idx.markLocationRefreshDone(projLow)
		refreshedAny = true
	}

	return refreshedAny, true
}

func (idx *catalogIndexer) isProjectSkippedForLocationRefresh(project string, now time.Time) bool {
	if idx.store.disk == nil {
		return false
	}

	if idx.store.disk.isVPCBlocked(project, now) {
		return true
	}

	prev, hasPrev := idx.store.disk.getIndexMeta("project", "", project, "")

	return hasPrev && prev.ExpiresAt > now.UnixNano() && prev.Status == "forbidden"
}

func (idx *catalogIndexer) isLocationRefreshDone(projLow string) bool {
	idx.mu.Lock()
	_, done := idx.locationRefreshed[projLow]
	idx.mu.Unlock()

	return done
}

func (idx *catalogIndexer) markLocationRefreshDone(projLow string) {
	idx.mu.Lock()
	if len(idx.locationRefreshed) >= maxDiskCacheProjects {
		clear(idx.locationRefreshed)
	}
	idx.locationRefreshed[projLow] = struct{}{}
	idx.mu.Unlock()
}

func (idx *catalogIndexer) clearLocationRefreshed(projLower string) {
	idx.mu.Lock()
	if projLower == "" {
		clear(idx.locationRefreshed)
	} else {
		delete(idx.locationRefreshed, projLower)
	}
	idx.mu.Unlock()
}

// runStageTablesInfoSchema partitions due datasets into qualifying regional
// INFORMATION_SCHEMA groups (strictly sequential, concurrency = 1) and returns
// the remaining datasets that should be fetched via throttled tables.list.
func (idx *catalogIndexer) runStageTablesInfoSchema(
	ctx context.Context,
	cfg IndexConfig,
	activeProjects []string,
	due []DatasetSummary,
	force bool,
) (remaining []DatasetSummary, ok bool) {
	if !cfg.UseInformationSchema {
		return due, true
	}

	billingProject := idx.infoSchemaBillingProject(cfg)
	if billingProject == "" {
		return due, true
	}

	threshold := cfg.BulkRefreshThreshold
	if threshold <= 0 {
		threshold = defaultBulkRefreshThreshold
	}

	refreshedLoc, locOK := idx.refreshMissingLocationsForInfoSchema(ctx, cfg, due, threshold)
	if !locOK {
		return nil, false
	}
	if refreshedLoc {
		if !idx.canContinue(ctx) {
			return nil, false
		}
		due = idx.collectDueDatasets(cfg, activeProjects, force)
		if len(due) == 0 {
			return nil, true
		}
	}

	groups, fallback := idx.partitionInfoSchemaGroups(billingProject, due, threshold, idx.store.now())
	if len(groups) == 0 {
		return due, true
	}

	idx.setActiveSource(SearchSourceInformationSchema)
	defer idx.setActiveSource(SearchSourceBigQueryList)

	return idx.runInfoSchemaGroups(ctx, cfg, billingProject, groups, fallback)
}

func (idx *catalogIndexer) runInfoSchemaGroups(
	ctx context.Context,
	cfg IndexConfig,
	billingProject string,
	groups []infoSchemaRegionGroup,
	fallback []DatasetSummary,
) ([]DatasetSummary, bool) {
	var tailPartial []DatasetSummary

	for _, grp := range groups {
		if idx.hasPrefetch() {
			if _, pfOK := idx.drainPrefetch(ctx, cfg, false); !pfOK {
				return nil, false
			}
		}

		if !idx.canContinue(ctx) {
			return nil, false
		}

		// Re-check tombstone in case an earlier location of the same project
		// tombstoned (billing, project).
		if idx.isInfoSchemaTombstoned(billingProject, grp.project, idx.store.now()) {
			fallback = append(fallback, grp.due...)

			continue
		}

		grpFallback, grpPartial, grpOK := idx.executeInfoSchemaRegion(ctx, cfg, billingProject, grp)
		if !grpOK {
			return nil, false
		}
		fallback = append(fallback, grpFallback...)
		tailPartial = append(tailPartial, grpPartial...)
	}

	return append(fallback, tailPartial...), true
}

func (idx *catalogIndexer) isDatasetPendingISPartialFollowUp(project, dataset string, now time.Time) bool {
	if idx.store.disk == nil {
		return false
	}

	prev, ok := idx.store.disk.getIndexMeta("dataset", "", project, dataset)

	return ok && prev.Status == "is_partial" && prev.ExpiresAt > now.UnixNano()
}

func (idx *catalogIndexer) partitionInfoSchemaGroups(
	billingProject string,
	due []DatasetSummary,
	threshold int,
	now time.Time,
) (qualifying []infoSchemaRegionGroup, fallback []DatasetSummary) {
	type groupKey struct {
		projLower string
		locLower  string
	}

	byKey := make(map[groupKey]*infoSchemaRegionGroup)
	order := make([]groupKey, 0)

	for _, ds := range due {
		loc := strings.TrimSpace(ds.Location)
		if loc == "" ||
			idx.isInfoSchemaTombstoned(billingProject, ds.Ref.Project, now) ||
			idx.isDatasetPendingISPartialFollowUp(ds.Ref.Project, ds.Ref.Dataset, now) {
			fallback = append(fallback, ds)

			continue
		}

		key := groupKey{
			projLower: strings.ToLower(ds.Ref.Project),
			locLower:  strings.ToLower(loc),
		}
		grp, exists := byKey[key]
		if !exists {
			grp = &infoSchemaRegionGroup{
				project:  ds.Ref.Project,
				location: loc,
			}
			byKey[key] = grp
			order = append(order, key)
		}
		grp.due = append(grp.due, ds)
	}

	for _, key := range order {
		grp := byKey[key]
		if len(grp.due) >= threshold {
			qualifying = append(qualifying, *grp)
		} else {
			fallback = append(fallback, grp.due...)
		}
	}

	return qualifying, fallback
}

func (idx *catalogIndexer) executeInfoSchemaRegion(
	ctx context.Context,
	cfg IndexConfig,
	billingProject string,
	grp infoSchemaRegionGroup,
) (fallback, partialFollowUp []DatasetSummary, ok bool) {
	if err := idx.limiter.wait(ctx); err != nil {
		return nil, nil, false
	}

	fetchStarted := idx.store.fetchStartTime()
	res, err := idx.store.rest.queryInfoSchemaTables(ctx, infoSchemaTablesRequest{
		BillingProject: billingProject,
		TargetProject:  grp.project,
		Location:       grp.location,
		MaxPerDataset:  cfg.InfoSchemaMaxPerDataset,
		MaxTotalRows:   cfg.InfoSchemaMaxTotalRows,
		MaxBytesBilled: cfg.InfoSchemaMaxBytesBilled,
		Labels:         cfg.InfoSchemaLabels,
	})
	if err != nil {
		if !idx.handleInfoSchemaError(billingProject, grp, err, idx.store.now()) {
			return nil, nil, false
		}

		return grp.due, nil, true
	}

	idx.recordSuccess()
	fallback, partialFollowUp = idx.persistInfoSchemaRegion(cfg, grp, res, fetchStarted)

	return fallback, partialFollowUp, true
}

func (idx *catalogIndexer) handleInfoSchemaError(billingProject string, grp infoSchemaRegionGroup, err error, now time.Time) bool {
	if errors.Is(err, context.Canceled) {
		return false
	}

	scope := "INFORMATION_SCHEMA.TABLES of " + grp.project + " in " + grp.location

	if errors.Is(err, ErrRateLimited) {
		idx.recordRateLimit(scope, err)

		return false
	}

	idx.recordError(scope, err)

	// Failed credentials (HTTP 401, no token) are no reason to stop
	// asking for a day.
	shouldTombstone := isAccessDenied(err) || errors.Is(err, errQueryLimitExceeded)

	if shouldTombstone && idx.store.disk != nil {
		idx.store.disk.putIndexMeta(indexMetaRow{
			ScopeKind:    "info_schema",
			BillingLower: strings.ToLower(billingProject),
			ProjectLower: strings.ToLower(grp.project),
			Status:       "forbidden",
			Reason:       err.Error(),
			FetchedAt:    now.UnixNano(),
			ExpiresAt:    now.Add(infoSchemaTombstoneTTL).UnixNano(),
		}, now)
	}

	return true
}

func (idx *catalogIndexer) persistInfoSchemaRegion(
	cfg IndexConfig,
	grp infoSchemaRegionGroup,
	res infoSchemaTablesResult,
	fetchStarted time.Time,
) (fallback, partialFollowUp []DatasetSummary) {
	liveByLower := idx.liveDatasetsInProject(grp.project)
	byDataset := make(map[string][]TableSummary, len(grp.due))

	for _, tbl := range res.Rows {
		dsLow := strings.ToLower(tbl.Ref.Dataset)
		// Filter against live datasets from datasets.list to remove time-travel
		// ghosts of deleted datasets (M3).
		if liveDS, isLive := liveByLower[dsLow]; isLive {
			tbl.Ref.Project = grp.project
			tbl.Ref.Dataset = liveDS.Ref.Dataset
			byDataset[dsLow] = append(byDataset[dsLow], tbl)
		}
	}

	maxPerDS := clampInfoSchemaCap(cfg.InfoSchemaMaxPerDataset, defaultInfoSchemaMaxPerDataset, maxAllowedInfoSchemaPerDataset)

	for _, ds := range grp.due {
		dsLow := strings.ToLower(ds.Ref.Dataset)
		tables := byDataset[dsLow]

		if len(tables) > 0 {
			isPartial := res.Truncated || len(tables) >= maxPerDS
			if len(tables) > maxPerDS {
				tables = tables[:maxPerDS]
			}
			idx.persistInfoSchemaDatasetTables(cfg, grp.project, ds.Ref.Dataset, tables, isPartial, fetchStarted)
			if isPartial {
				partialFollowUp = append(partialFollowUp, ds)
			}

			continue
		}

		// Zero rows returned for this dataset:
		// Only mark native (DEFAULT/PUBLIC/"") datasets as is_empty=1 when the
		// regional query did NOT truncate; otherwise enqueue for throttled tables.list (M3).
		if !res.Truncated && isNativeInfoSchemaDataset(ds.Type) {
			idx.persistInfoSchemaDatasetTables(cfg, grp.project, ds.Ref.Dataset, nil, false, fetchStarted)

			continue
		}

		fallback = append(fallback, ds)
	}

	return fallback, partialFollowUp
}

func (idx *catalogIndexer) liveDatasetsInProject(project string) map[string]DatasetSummary {
	live := make(map[string]DatasetSummary)
	idx.collectProjectDatasetsForStage3(project, func(ds DatasetSummary) {
		low := strings.ToLower(ds.Ref.Dataset)
		if low != "" {
			if _, exists := live[low]; !exists {
				live[low] = ds
			}
		}
	})

	return live
}

func (idx *catalogIndexer) persistInfoSchemaDatasetTables(
	cfg IndexConfig,
	project, dataset string,
	tables []TableSummary,
	isPartial bool,
	fetchStarted time.Time,
) {
	slices.SortFunc(tables, func(a, b TableSummary) int {
		return strings.Compare(strings.ToLower(a.Ref.Table), strings.ToLower(b.Ref.Table))
	})

	var (
		prev    indexMetaRow
		hasPrev bool
	)
	if idx.store.disk != nil {
		prev, hasPrev = idx.store.disk.getIndexMeta("dataset", "", project, dataset)
	}

	statusOverride := ""
	if isPartial {
		statusOverride = "is_partial"
	}

	idx.persistDatasetTablesPage(cfg, project, dataset, TableListPage{
		Tables:    tables,
		Truncated: isPartial,
	}, prev, hasPrev, fetchStarted, false, statusOverride)
}
