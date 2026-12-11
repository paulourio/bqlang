package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/paulourio/bqlang/internal/syntax"
)

const (
	externalMetaQueryTimeoutMs        = 30_000
	externalMetaPageSize              = 10_000
	maxExternalMetaQueryPages         = 50
	maxExternalMetaPollAttempts       = 30
	defaultExternalMetaPollDelay      = 250 * time.Millisecond
	defaultExternalMetaMaxBytesBilled = 5 << 30 // 5 GiB safety cap for daily snapshot scan.
	maxExternalMetaRows               = 500_000
	maxExternalMetaTables             = 200_000
	externalMetaWaitTimeout           = 15 * time.Second
	externalMetaDeterministicCooldown = 10 * time.Minute
	maxViewQueryExtractBytes          = 256 << 10
)

// ExternalTableLayout holds authoritative partition and clustering metadata for
// a BigQuery table ingested from an external INFORMATION_SCHEMA.COLUMNS snapshot.
type ExternalTableLayout struct {
	Ref             TableRef `json:"ref"`
	PartitionColumn string   `json:"partitionColumn,omitempty"`
	Clustering      []string `json:"clustering,omitempty"`
}

// Clone returns a deep copy of l.
func (l ExternalTableLayout) Clone() ExternalTableLayout {
	l.Clustering = slices.Clone(l.Clustering)

	return l
}

// WithExternalMetadataMaxBytesBilled overrides the maximumBytesBilled safety cap
// applied to external INFORMATION_SCHEMA.COLUMNS queries (default 5 GiB).
func WithExternalMetadataMaxBytesBilled(bytes int64) StoreOption {
	return func(s *Store) {
		if bytes > 0 {
			s.extMeta.maxBytesBilled = bytes
		}
	}
}

func withExternalMetadataMaxTables(limit int) StoreOption {
	return func(s *Store) {
		if limit > 0 {
			s.extMeta.maxTables = limit
		}
	}
}

func withExternalMetadataMaxRows(limit int) StoreOption {
	return func(s *Store) {
		if limit > 0 {
			s.extMeta.maxRows = limit
		}
	}
}

type externalMetaState struct {
	configured     bool
	tableRef       TableRef
	partitionCol   string
	sourceKey      string
	maxBytesBilled int64
	maxTables      int
	maxRows        int

	// Protected by Store.mu.
	loaded    bool
	loading   bool
	truncated bool
	fetchedAt time.Time
	layouts   map[string]ExternalTableLayout
	checked   map[string]struct{}
	retryAt   time.Time
	failures  int32
	doneCh    chan struct{}
	// retryAfterLoad records a ClearNegativeCache that arrived while a load
	// was in flight: that load's failure sets no backoff and reloads at once.
	retryAfterLoad bool

	// Buffered channel (cap 1) carrying forceRefresh (true = bypass disk cache).
	triggerCh chan bool
}

type externalColumnsMetadataRequest struct {
	BillingProject string
	TableRef       TableRef
	PartitionCol   string
	MaxRows        int
	MaxTables      int
	MaxBytesBilled int64
	Labels         map[string]string
}

type externalColumnsMetadataResult struct {
	Layouts   map[string]ExternalTableLayout
	RowsRead  int
	Truncated bool
	PagesRead int
}

type externalColumnsSchemaSpec struct {
	projectCol    string
	datasetCol    string
	tableCol      string
	columnCol     string
	isPartCol     string
	clusterPosCol string
	isPartBool    bool
	partColName   string
	partColIsDate bool
	location      string
}

type bqExternalMetaQueryRequest struct {
	Query              string            `json:"query"`
	UseLegacySQL       bool              `json:"useLegacySql"`
	JobCreationMode    string            `json:"jobCreationMode"`
	MaxResults         int64             `json:"maxResults"`
	TimeoutMs          int64             `json:"timeoutMs"`
	Location           string            `json:"location,omitempty"`
	MaximumBytesBilled string            `json:"maximumBytesBilled,omitempty"`
	Labels             map[string]string `json:"labels,omitempty"`
}

type bqExternalMetaRow struct {
	F []bqInfoSchemaCell `json:"f"`
}

type bqExternalMetaQueryResponse struct {
	JobComplete  bool                `json:"jobComplete"`
	PageToken    string              `json:"pageToken"`
	Errors       []bqQueryErrorProto `json:"errors"`
	JobReference struct {
		ProjectID string `json:"projectId"`
		JobID     string `json:"jobId"`
		Location  string `json:"location"`
	} `json:"jobReference"`
	Rows []bqExternalMetaRow `json:"rows"`
}

func defaultExternalColumnsSchemaSpec(partitionCol string) externalColumnsSchemaSpec {
	return externalColumnsSchemaSpec{
		projectCol:    "project_id",
		datasetCol:    "dataset_id",
		tableCol:      "table_id",
		columnCol:     "column_id",
		isPartCol:     "column_is_partitioning_column",
		clusterPosCol: "column_clustering_ordinal_position",
		partColName:   strings.TrimSpace(partitionCol),
	}
}

func detectExternalColumnsSchemaSpec(meta *TableMeta, partitionCol string) externalColumnsSchemaSpec {
	spec := defaultExternalColumnsSchemaSpec(partitionCol)
	if meta == nil {
		return spec
	}

	spec.location = strings.TrimSpace(meta.Location)
	if len(meta.Schema) == 0 {
		return spec
	}

	if col, ok := findFirstColumn(meta, "project_id", "table_catalog"); ok {
		spec.projectCol = col.Name
	}
	if col, ok := findFirstColumn(meta, "dataset_id", "table_schema"); ok {
		spec.datasetCol = col.Name
	}
	if col, ok := findFirstColumn(meta, "table_id", "table_name"); ok {
		spec.tableCol = col.Name
	}
	if col, ok := findFirstColumn(meta, "column_id", "column_name"); ok {
		spec.columnCol = col.Name
	}
	if col, ok := findFirstColumn(meta, "column_is_partitioning_column", "is_partitioning_column"); ok {
		spec.isPartCol = col.Name
		spec.isPartBool = strings.EqualFold(normalizeTypeName(col.Type), "BOOL")
	}
	if col, ok := findFirstColumn(meta, "column_clustering_ordinal_position", "clustering_ordinal_position"); ok {
		spec.clusterPosCol = col.Name
	}
	if spec.partColName != "" {
		if col, ok := meta.FindColumn(spec.partColName); ok {
			spec.partColName = col.Name
			spec.partColIsDate = strings.EqualFold(normalizeTypeName(col.Type), "DATE")
		}
	}

	return spec
}

func findFirstColumn(meta *TableMeta, names ...string) (*ColumnMeta, bool) {
	for _, name := range names {
		if col, ok := meta.FindColumn(name); ok {
			return col, true
		}
	}

	return nil, false
}

func buildExternalColumnsMetadataSQL(
	tableRef TableRef,
	spec externalColumnsSchemaSpec,
	daysAgo int,
	maxRows int,
) string {
	if daysAgo <= 0 {
		daysAgo = 1
	}

	if maxRows <= 0 {
		maxRows = maxExternalMetaRows
	}

	tempCond := "NOT STARTS_WITH(" + quoteBQIdent(spec.datasetCol) + ", '_')"
	partCond := quoteBQIdent(spec.isPartCol) + " = 'YES'"
	if spec.isPartBool {
		partCond = quoteBQIdent(spec.isPartCol) + " = TRUE"
	}

	clusterCond := quoteBQIdent(spec.clusterPosCol) + " IS NOT NULL"
	filterCond := tempCond + "\n  AND (" + partCond + " OR " + clusterCond + ")"

	var whereClause string
	if spec.partColName != "" {
		var dateExpr string
		if spec.partColIsDate {
			dateExpr = quoteBQIdent(spec.partColName)
		} else {
			dateExpr = "DATE(" + quoteBQIdent(spec.partColName) + ")"
		}
		whereClause = fmt.Sprintf(
			"WHERE %s = DATE_SUB(CURRENT_DATE(), INTERVAL %d DAY)\n  AND %s",
			dateExpr,
			daysAgo,
			filterCond,
		)
	} else {
		whereClause = "WHERE " + filterCond
	}

	return fmt.Sprintf(
		"SELECT %s, %s, %s, %s, %s, %s\nFROM %s\n%s\nLIMIT %d",
		quoteBQIdent(spec.projectCol),
		quoteBQIdent(spec.datasetCol),
		quoteBQIdent(spec.tableCol),
		quoteBQIdent(spec.columnCol),
		quoteBQIdent(spec.isPartCol),
		quoteBQIdent(spec.clusterPosCol),
		quoteBQTableRef(tableRef),
		whereClause,
		maxRows,
	)
}

func (c *RestClient) queryExternalColumnsMetadata(
	ctx context.Context,
	req externalColumnsMetadataRequest,
) (externalColumnsMetadataResult, error) {
	billing := strings.TrimSpace(req.BillingProject)
	if billing == "" || !req.TableRef.IsComplete() {
		return externalColumnsMetadataResult{}, fmt.Errorf("%w: billing project and complete external metadata table ref are required", ErrInvalidTableRef)
	}

	if err := ctx.Err(); err != nil {
		return externalColumnsMetadataResult{}, fmt.Errorf("queryExternalColumnsMetadata context: %w", err)
	}

	maxRows := req.MaxRows
	if maxRows <= 0 {
		maxRows = maxExternalMetaRows
	}
	maxTables := req.MaxTables
	if maxTables <= 0 {
		maxTables = maxExternalMetaTables
	}
	maxBytes := req.MaxBytesBilled
	if maxBytes <= 0 {
		maxBytes = defaultExternalMetaMaxBytesBilled
	}

	// Best-effort schema lookup on the external table/view to adapt column names,
	// partition column type (DATE vs TIMESTAMP/DATETIME), and job location.
	var meta *TableMeta
	if fetched, err := c.FetchTable(ctx, req.TableRef); err == nil && fetched != nil {
		fetched = fetched.Clone()
		fetched.Normalize(req.TableRef)
		meta = fetched
	}

	spec := detectExternalColumnsSchemaSpec(meta, req.PartitionCol)

	res, err := c.runExternalColumnsMetadataQuery(ctx, billing, req.TableRef, spec, 1, maxRows, maxTables, maxBytes, req.Labels)
	if err != nil {
		return externalColumnsMetadataResult{}, err
	}

	// If yesterday's snapshot partition returned zero rows (for example, before
	// today's daily export lands), fall back once to two days ago.
	if spec.partColName != "" && res.RowsRead == 0 {
		fallbackRes, fallbackErr := c.runExternalColumnsMetadataQuery(ctx, billing, req.TableRef, spec, 2, maxRows, maxTables, maxBytes, req.Labels)
		if fallbackErr == nil && fallbackRes.RowsRead > 0 {
			return fallbackRes, nil
		}
	}

	return res, nil
}

func (c *RestClient) runExternalColumnsMetadataQuery(
	ctx context.Context,
	billing string,
	tableRef TableRef,
	spec externalColumnsSchemaSpec,
	daysAgo int,
	maxRows, maxTables int,
	maxBytesBilled int64,
	labels map[string]string,
) (externalColumnsMetadataResult, error) {
	return c.runColumnsLayoutQuery(ctx, columnsLayoutQuery{
		billing:        billing,
		sql:            buildExternalColumnsMetadataSQL(tableRef, spec, daysAgo, maxRows),
		location:       spec.location,
		source:         tableRef.FullName(),
		maxRows:        maxRows,
		maxTables:      maxTables,
		maxBytesBilled: maxBytesBilled,
		labels:         labels,
	})
}

// columnsLayoutQuery is one bounded query whose rows have the six columns
// project, dataset, table, column, is-partitioning flag and clustering
// ordinal, in that order, as both the external snapshot query and the
// regional INFORMATION_SCHEMA.COLUMNS query return them.
type columnsLayoutQuery struct {
	billing        string
	sql            string
	location       string
	source         string // names the source in log lines
	maxRows        int
	maxTables      int
	maxBytesBilled int64
	labels         map[string]string
}

func (c *RestClient) runColumnsLayoutQuery(
	ctx context.Context,
	q columnsLayoutQuery,
) (externalColumnsMetadataResult, error) {
	billing := q.billing
	maxRows, maxTables := q.maxRows, q.maxTables

	body := bqExternalMetaQueryRequest{
		Query:              q.sql,
		UseLegacySQL:       false,
		JobCreationMode:    "JOB_CREATION_REQUIRED",
		MaxResults:         externalMetaPageSize,
		TimeoutMs:          externalMetaQueryTimeoutMs,
		Location:           q.location,
		MaximumBytesBilled: strconv.FormatInt(q.maxBytesBilled, 10),
	}
	if len(q.labels) > 0 {
		body.Labels = maps.Clone(q.labels)
	}

	payload, err := json.Marshal(body)
	if err != nil {
		return externalColumnsMetadataResult{}, fmt.Errorf("%w: marshal external metadata query: %w", ErrAPIError, err)
	}

	tokProvider := c.queryTokenProvider()
	endpoint := fmt.Sprintf("%sprojects/%s/queries", c.baseURL, url.PathEscape(billing))
	httpTimeout := max(c.timeout, time.Duration(externalMetaQueryTimeoutMs)*time.Millisecond+5*time.Second)

	raw, err := c.doPOSTWithTimeout(ctx, endpoint, payload, tokProvider, httpTimeout)
	if err != nil {
		return externalColumnsMetadataResult{}, err
	}

	resp, err := decodeAndCheckExternalMetaResponse(raw)
	if err != nil {
		return externalColumnsMetadataResult{}, err
	}

	if !resp.JobComplete {
		resp, err = c.pollExternalMetaQueryJob(ctx, billing, q.location, resp, tokProvider)
		if err != nil {
			return externalColumnsMetadataResult{}, err
		}
	}

	return c.collectExternalMetaPages(ctx, billing, q.source, q.location, maxRows, maxTables, resp, tokProvider)
}

func decodeAndCheckExternalMetaResponse(raw []byte) (bqExternalMetaQueryResponse, error) {
	var resp bqExternalMetaQueryResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return bqExternalMetaQueryResponse{}, fmt.Errorf("%w: decode external metadata query response: %w", ErrAPIError, err)
	}

	if err := classifyQueryResponseErrors(resp.Errors); err != nil {
		return bqExternalMetaQueryResponse{}, err
	}

	return resp, nil
}

func (c *RestClient) pollExternalMetaQueryJob(
	ctx context.Context,
	billingProject, fallbackLoc string,
	resp bqExternalMetaQueryResponse,
	tokProvider TokenProvider,
) (bqExternalMetaQueryResponse, error) {
	pollDelay := defaultExternalMetaPollDelay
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
		if polls >= maxExternalMetaPollAttempts {
			return bqExternalMetaQueryResponse{}, fmt.Errorf(
				"%w: external metadata query job %s did not complete within %d polls",
				ErrAPIError, resp.JobReference.JobID, maxExternalMetaPollAttempts,
			)
		}

		if resp.JobReference.JobID == "" {
			return bqExternalMetaQueryResponse{}, fmt.Errorf("%w: incomplete external metadata response missing jobId", ErrAPIError)
		}

		timer := time.NewTimer(pollDelay)
		select {
		case <-ctx.Done():
			timer.Stop()

			return bqExternalMetaQueryResponse{}, ctx.Err()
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

		pollURL := buildExternalMetaQueryResultsURL(c.baseURL, jobProj, resp.JobReference.JobID, loc, "", pollTimeoutMs)
		pollRaw, err := c.doGETWithToken(ctx, pollURL, tokProvider)
		if err != nil {
			return bqExternalMetaQueryResponse{}, err
		}

		resp, err = decodeAndCheckExternalMetaResponse(pollRaw)
		if err != nil {
			return bqExternalMetaQueryResponse{}, err
		}
	}

	return resp, nil
}

func buildExternalMetaQueryResultsURL(
	baseURL, billingProject, jobID, location, pageToken string,
	timeoutMs int64,
) string {
	endpoint := fmt.Sprintf(
		"%sprojects/%s/queries/%s?maxResults=%d",
		baseURL,
		url.PathEscape(billingProject),
		url.PathEscape(jobID),
		externalMetaPageSize,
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

type externalClusterCol struct {
	pos  int
	name string
}

type externalLayoutBuilder struct {
	ref             TableRef
	partitionColumn string
	clustering      []externalClusterCol
}

type externalMetaAccumulator struct {
	source           string
	maxRows          int
	maxTables        int
	logger           *slog.Logger
	builders         map[string]*externalLayoutBuilder
	rowsRead         int
	truncated        bool
	tableLimitWarned bool
}

func (a *externalMetaAccumulator) consumeRows(ctx context.Context, wireRows []bqExternalMetaRow) {
	for i := range wireRows {
		if a.rowsRead >= a.maxRows {
			a.truncated = true

			return
		}
		a.rowsRead++
		a.consumeRow(ctx, wireRows[i].F)
	}
}

func (a *externalMetaAccumulator) consumeRow(ctx context.Context, row []bqInfoSchemaCell) {
	if len(row) < 6 {
		return
	}

	proj := strings.TrimSpace(row[0].V.asString())
	ds := strings.TrimSpace(row[1].V.asString())
	tbl := strings.TrimSpace(row[2].V.asString())
	col := strings.TrimSpace(row[3].V.asString())
	if proj == "" || ds == "" || tbl == "" || col == "" || isTempDataset(ds) {
		return
	}

	isPart := parseExternalPartitionFlag(&row[4].V)
	clusterPos := parseExternalClusterOrdinal(&row[5].V)
	if !isPart && clusterPos <= 0 {
		return
	}

	b := a.builderFor(ctx, TableRef{Project: proj, Dataset: ds, Table: tbl})
	if b == nil {
		return
	}

	if isPart && b.partitionColumn == "" {
		b.partitionColumn = col
	}
	if clusterPos > 0 {
		b.clustering = append(b.clustering, externalClusterCol{pos: clusterPos, name: col})
	}
}

func (a *externalMetaAccumulator) builderFor(ctx context.Context, ref TableRef) *externalLayoutBuilder {
	key := ref.NormalizedKey()
	if b, exists := a.builders[key]; exists {
		return b
	}

	if len(a.builders) >= a.maxTables {
		a.truncated = true
		if !a.tableLimitWarned {
			a.tableLimitWarned = true
			a.logger.WarnContext(ctx, "external metadata table cap reached; remaining tables omitted",
				slog.String("source", a.source),
				slog.Int("max_tables", a.maxTables))
		}

		return nil
	}

	b := &externalLayoutBuilder{ref: ref}
	a.builders[key] = b

	return b
}

func (c *RestClient) collectExternalMetaPages(
	ctx context.Context,
	billingProject string,
	source string,
	fallbackLoc string,
	maxRows, maxTables int,
	firstResp bqExternalMetaQueryResponse,
	tokProvider TokenProvider,
) (externalColumnsMetadataResult, error) {
	acc := externalMetaAccumulator{
		source:    source,
		maxRows:   maxRows,
		maxTables: maxTables,
		logger:    c.log(),
		builders:  make(map[string]*externalLayoutBuilder),
	}

	acc.consumeRows(ctx, firstResp.Rows)
	pagesRead := 1
	pageToken := firstResp.PageToken
	jobID := firstResp.JobReference.JobID
	jobProj := cmpNonEmpty(firstResp.JobReference.ProjectID, billingProject)
	loc := cmpNonEmpty(firstResp.JobReference.Location, fallbackLoc)

	for pageToken != "" && acc.rowsRead < maxRows {
		if pagesRead >= maxExternalMetaQueryPages {
			acc.truncated = true
			c.log().WarnContext(ctx, "external metadata query truncated at page limit",
				slog.String("source", source),
				slog.Int("max_pages", maxExternalMetaQueryPages),
				slog.Int("rows_read", acc.rowsRead))

			break
		}

		pageResp, err := c.fetchExternalMetaPage(ctx, jobProj, jobID, loc, pageToken, tokProvider)
		if err != nil {
			return externalColumnsMetadataResult{}, err
		}

		pagesRead++
		acc.consumeRows(ctx, pageResp.Rows)
		pageToken = pageResp.PageToken
	}

	if acc.rowsRead >= maxRows && pageToken != "" {
		acc.truncated = true
		c.log().WarnContext(ctx, "external metadata query truncated at row limit",
			slog.String("source", source),
			slog.Int("max_rows", maxRows),
			slog.Int("tables_loaded", len(acc.builders)))
	}

	layouts := make(map[string]ExternalTableLayout, len(acc.builders))
	for key, b := range acc.builders {
		layouts[key] = finalizeExternalLayoutBuilder(b)
	}

	return externalColumnsMetadataResult{
		Layouts:   layouts,
		RowsRead:  acc.rowsRead,
		Truncated: acc.truncated,
		PagesRead: pagesRead,
	}, nil
}

func (c *RestClient) fetchExternalMetaPage(
	ctx context.Context,
	jobProj, jobID, loc, pageToken string,
	tokProvider TokenProvider,
) (bqExternalMetaQueryResponse, error) {
	if jobID == "" {
		return bqExternalMetaQueryResponse{}, fmt.Errorf("%w: paginated external metadata response missing jobId", ErrAPIError)
	}

	if err := ctx.Err(); err != nil {
		return bqExternalMetaQueryResponse{}, fmt.Errorf("collectExternalMetaPages context: %w", err)
	}

	pageURL := buildExternalMetaQueryResultsURL(c.baseURL, jobProj, jobID, loc, pageToken, 0)
	raw, err := c.doGETWithToken(ctx, pageURL, tokProvider)
	if err != nil {
		return bqExternalMetaQueryResponse{}, err
	}

	return decodeAndCheckExternalMetaResponse(raw)
}

func cmpNonEmpty(primary, fallback string) string {
	if primary != "" {
		return primary
	}

	return fallback
}

func finalizeExternalLayoutBuilder(b *externalLayoutBuilder) ExternalTableLayout {
	var clustering []string
	if len(b.clustering) > 0 {
		slices.SortFunc(b.clustering, func(a, c externalClusterCol) int {
			if a.pos != c.pos {
				return a.pos - c.pos
			}

			return strings.Compare(strings.ToLower(a.name), strings.ToLower(c.name))
		})

		clustering = make([]string, 0, len(b.clustering))
		seen := make(map[string]struct{}, len(b.clustering))
		for _, item := range b.clustering {
			lower := strings.ToLower(item.name)
			if _, dup := seen[lower]; dup {
				continue
			}
			seen[lower] = struct{}{}
			clustering = append(clustering, item.name)
		}
	}

	return ExternalTableLayout{
		Ref:             b.ref,
		PartitionColumn: b.partitionColumn,
		Clustering:      clustering,
	}
}

func (c *bqCellValue) asString() string {
	if c.hasNum {
		return strconv.FormatInt(c.num, 10)
	}

	return c.str
}

func parseExternalPartitionFlag(v *bqCellValue) bool {
	if v.hasNum {
		return v.num == 1
	}

	s := strings.TrimSpace(v.str)

	return strings.EqualFold(s, "YES") || strings.EqualFold(s, "TRUE") || s == "1"
}

func parseExternalClusterOrdinal(v *bqCellValue) int {
	if v.hasNum {
		if v.num > 0 {
			return int(v.num)
		}

		return 0
	}

	s := strings.TrimSpace(v.str)
	if s == "" {
		return 0
	}

	n, err := strconv.Atoi(s)
	if err != nil || n <= 0 {
		return 0
	}

	return n
}

// Store external metadata lifecycle methods.

func (s *Store) initExternalMetadata() {
	s.extMeta.doneCh = make(chan struct{})
	s.extMeta.triggerCh = make(chan bool, 1)
	if s.extMeta.maxBytesBilled <= 0 {
		s.extMeta.maxBytesBilled = defaultExternalMetaMaxBytesBilled
	}
	if s.extMeta.maxTables <= 0 {
		s.extMeta.maxTables = maxExternalMetaTables
	}
	if s.extMeta.maxRows <= 0 {
		s.extMeta.maxRows = maxExternalMetaRows
	}

	rawID := strings.TrimSpace(s.opts.ExternalInfoSchemaColumnsID)
	if rawID == "" {
		return
	}

	parsed, err := ParseTableRef(rawID)
	if err != nil {
		s.logger.Warn("invalid external_information_schema_columns_id; external metadata disabled",
			slog.String("value", rawID),
			slog.Any("error", err))

		return
	}

	resolved := parsed.WithDefaults(s.opts.DefaultProject, s.opts.DefaultDataset)
	if !resolved.IsComplete() {
		s.logger.Warn("external_information_schema_columns_id is incomplete; set project.dataset.table or default_project/default_dataset",
			slog.String("value", rawID))

		return
	}

	partCol := strings.TrimSpace(s.opts.ExternalInfoSchemaColumnsPartition)
	s.extMeta.configured = true
	s.extMeta.tableRef = resolved
	s.extMeta.partitionCol = partCol
	s.extMeta.sourceKey = resolved.NormalizedKey() + "\x00" + strings.ToLower(partCol)
}

func (s *Store) startExternalMetadataLoader() {
	if !s.extMeta.configured {
		return
	}

	// Mark loading=true before spawning so immediate callers know cold-load is
	// starting and wait briefly instead of running Stage 3 heuristics first.
	s.mu.Lock()
	s.extMeta.loading = true
	s.mu.Unlock()

	s.wg.Add(1)
	go s.runExternalMetadataLoader()

	s.triggerExternalMetadataLoad(false)
}

func (s *Store) triggerExternalMetadataLoad(forceRefresh bool) {
	if !s.extMeta.configured {
		return
	}

	select {
	case s.extMeta.triggerCh <- forceRefresh:
	default:
		if forceRefresh {
			select {
			case <-s.extMeta.triggerCh:
			default:
			}
			select {
			case s.extMeta.triggerCh <- true:
			default:
			}
		}
	}
}

func (s *Store) runExternalMetadataLoader() {
	defer s.wg.Done()

	for {
		select {
		case <-s.ctx.Done():
			s.finishExternalMetadataLoadNoop()

			return
		case forceRefresh := <-s.extMeta.triggerCh:
			if s.ctx.Err() != nil {
				s.finishExternalMetadataLoadNoop()

				return
			}

			s.loadExternalMetadata(forceRefresh)
		}
	}
}

func (s *Store) finishExternalMetadataLoadNoop() {
	s.mu.Lock()
	if s.extMeta.loading {
		s.extMeta.loading = false
		s.broadcastExternalMetaDoneLocked()
	}
	s.mu.Unlock()
}

func (s *Store) broadcastExternalMetaDoneLocked() {
	if s.extMeta.doneCh != nil {
		close(s.extMeta.doneCh)
		s.extMeta.doneCh = make(chan struct{})
	}
}

func (s *Store) externalMetaTTL() time.Duration {
	if s.policy.baseTTL > 0 {
		return s.policy.baseTTL
	}

	return defaultDisabledPruneFloor
}

func (s *Store) loadExternalMetadata(forceRefresh bool) {
	s.mu.Lock()
	if s.closed {
		s.extMeta.loading = false
		s.broadcastExternalMetaDoneLocked()
		s.mu.Unlock()

		return
	}
	s.extMeta.loading = true
	s.mu.Unlock()

	now := s.now()
	ttl := s.externalMetaTTL()

	// Step 1: Warm load from SQLite cache.db unless forceRefresh was requested.
	if !forceRefresh && s.disk != nil && s.policy.baseTTL > 0 {
		if layouts, fetchedAt, truncated, ok := s.disk.getExternalMetadata(s.extMeta.sourceKey, now, ttl, s.extMeta.maxTables); ok && !s.isStaleFetch(fetchedAt) {
			s.commitExternalMetadata(layouts, fetchedAt, truncated)

			return
		}
	}

	// Step 2: Offline mode has no network fallback; mark loaded with empty layouts
	// so subsequent lookups do not re-query SQLite until RefreshAll resets loaded.
	if !s.opts.BigQueryAPIEnabled {
		s.mu.Lock()
		s.extMeta.layouts = nil
		s.extMeta.fetchedAt = time.Time{}
		s.extMeta.truncated = false
		s.extMeta.loaded = true
		s.extMeta.loading = false
		s.broadcastExternalMetaDoneLocked()
		s.mu.Unlock()

		return
	}

	billingProject := s.EffectiveBillingProject()
	if billingProject == "" {
		s.logger.Debug("external metadata cold load skipped: no billing project resolved")
		s.recordExternalMetaFailure(false)

		return
	}

	fetchStarted := s.fetchStartTime()
	res, err := s.rest.queryExternalColumnsMetadata(s.ctx, externalColumnsMetadataRequest{
		BillingProject: billingProject,
		TableRef:       s.extMeta.tableRef,
		PartitionCol:   s.extMeta.partitionCol,
		MaxRows:        s.extMeta.maxRows,
		MaxTables:      s.extMeta.maxTables,
		MaxBytesBilled: s.extMeta.maxBytesBilled,
	})
	if s.ctx.Err() != nil {
		s.finishExternalMetadataLoadNoop()

		return
	}

	if err != nil {
		deterministic := errors.Is(err, ErrUnauthorized) ||
			errors.Is(err, ErrTableNotFound) ||
			errors.Is(err, ErrVPCServiceControls) ||
			errors.Is(err, errQueryLimitExceeded)
		s.logger.Warn("external metadata query failed",
			slog.String("table", s.extMeta.tableRef.FullName()),
			slog.Any("error", err))
		s.recordExternalMetaFailure(deterministic)

		return
	}

	if s.disk != nil && s.policy.baseTTL > 0 {
		s.disk.putExternalMetadata(s.extMeta.sourceKey, res.Layouts, fetchStarted, res.Truncated, s.extMeta.maxTables)
	}

	s.commitExternalMetadata(res.Layouts, fetchStarted, res.Truncated)
}

func (s *Store) commitExternalMetadata(
	layouts map[string]ExternalTableLayout,
	fetchedAt time.Time,
	truncated bool,
) {
	s.mu.Lock()
	s.extMeta.layouts = layouts
	s.extMeta.fetchedAt = fetchedAt
	s.extMeta.truncated = truncated
	s.extMeta.loaded = true
	s.extMeta.loading = false
	s.extMeta.retryAt = time.Time{}
	s.extMeta.failures = 0
	s.extMeta.checked = nil
	s.extMeta.retryAfterLoad = false
	s.broadcastExternalMetaDoneLocked()
	s.mu.Unlock()

	if len(layouts) > 0 {
		s.reconcileCachedViewsWithExternalMeta()
	}
}

func (s *Store) recordExternalMetaFailure(deterministic bool) {
	now := s.now()

	s.mu.Lock()
	s.extMeta.loading = false
	if s.extMeta.retryAfterLoad {
		s.extMeta.retryAfterLoad = false
		s.broadcastExternalMetaDoneLocked()
		s.mu.Unlock()
		s.maybeRetryExternalMetadataLoad()

		return
	}

	if deterministic {
		s.extMeta.retryAt = now.Add(externalMetaDeterministicCooldown)
	} else {
		shift := min(s.extMeta.failures, 4)
		backoff := min(baseNegBackoff<<shift, maxNegBackoff)
		if s.extMeta.failures < 4 {
			s.extMeta.failures++
		}
		s.extMeta.retryAt = now.Add(backoff)
	}
	s.broadcastExternalMetaDoneLocked()
	s.mu.Unlock()
}

// maybeRetryExternalMetadataLoad triggers a load/reload if external metadata is
// configured, not currently loading, and either not yet loaded, expired, or
// invalidated by RefreshAll (after any failure backoff has elapsed).
func (s *Store) maybeRetryExternalMetadataLoad() {
	if !s.extMeta.configured {
		return
	}

	now := s.now()
	ttl := s.externalMetaTTL()

	// Fast path under the read lock: GetTable calls this on every cache hit.
	s.mu.RLock()
	settled := s.closed || s.extMeta.loading ||
		(s.extMeta.loaded && (!s.opts.BigQueryAPIEnabled ||
			(!isCacheExpired(now, s.extMeta.fetchedAt.UnixNano(), ttl) && !s.isStaleFetch(s.extMeta.fetchedAt))))
	s.mu.RUnlock()

	if settled {
		return
	}

	s.mu.Lock()
	if s.closed || s.extMeta.loading {
		s.mu.Unlock()

		return
	}

	if !s.opts.BigQueryAPIEnabled {
		if s.extMeta.loaded {
			s.mu.Unlock()

			return
		}
		s.extMeta.loading = true
		s.mu.Unlock()
		s.triggerExternalMetadataLoad(false)

		return
	}

	if s.extMeta.loaded && !isCacheExpired(now, s.extMeta.fetchedAt.UnixNano(), ttl) && !s.isStaleFetch(s.extMeta.fetchedAt) {
		s.mu.Unlock()

		return
	}

	if !s.extMeta.retryAt.IsZero() && now.Before(s.extMeta.retryAt) {
		s.mu.Unlock()

		return
	}

	s.extMeta.loading = true
	s.mu.Unlock()

	s.triggerExternalMetadataLoad(false)
}

func (s *Store) waitForExternalMetadata(ctx context.Context, maxWait time.Duration) {
	if !s.extMeta.configured {
		return
	}

	if maxWait <= 0 {
		maxWait = externalMetaWaitTimeout
	}

	_, _ = waitForCond(ctx, maxWait, func() (struct{}, bool, bool, <-chan struct{}) {
		s.mu.RLock()
		loading := s.extMeta.loading
		closed := s.closed
		ch := s.extMeta.doneCh
		s.mu.RUnlock()

		if !loading || closed || ch == nil {
			return struct{}{}, true, true, nil
		}

		return struct{}{}, false, false, ch
	})
}

// LookupExternalTableLayout returns the cached external INFORMATION_SCHEMA.COLUMNS
// layout for ref, if configured and loaded.
func (s *Store) LookupExternalTableLayout(ref TableRef) (ExternalTableLayout, bool) {
	if s == nil || !s.layoutSourcesConfigured() {
		return ExternalTableLayout{}, false
	}

	resolved := ref.WithDefaults(s.opts.DefaultProject, s.opts.DefaultDataset)
	if !resolved.IsComplete() {
		return ExternalTableLayout{}, false
	}

	s.mu.RLock()
	layout, ok := s.lookupExternalLayoutLocked(resolved)
	s.mu.RUnlock()

	if !ok {
		return ExternalTableLayout{}, false
	}

	return layout.Clone(), true
}

// lookupExternalLayoutLocked returns the layout for ref from the regional
// INFORMATION_SCHEMA.COLUMNS results, which are current, and otherwise from
// the external snapshot, which is up to a day old.
func (s *Store) lookupExternalLayoutLocked(ref TableRef) (ExternalTableLayout, bool) {
	if layout, ok := s.lookupLiveLayoutLocked(ref); ok {
		return layout, true
	}

	if !s.extMeta.loaded || len(s.extMeta.layouts) == 0 {
		return ExternalTableLayout{}, false
	}

	layout, ok := s.extMeta.layouts[ref.NormalizedKey()]

	return layout, ok
}

func (s *Store) hasExternalMetadataEntriesLocked() bool {
	return (s.extMeta.configured && s.extMeta.loaded && len(s.extMeta.layouts) > 0) ||
		(s.liveCols.enabled.Load() && s.liveCols.tables > 0)
}

func (s *Store) isExternalMetaCheckedLocked(viewKey string) bool {
	if len(s.extMeta.checked) == 0 {
		return false
	}

	_, ok := s.extMeta.checked[viewKey]

	return ok
}

func (s *Store) markExternalMetaCheckedLocked(viewKey string) {
	if !s.hasExternalMetadataEntriesLocked() || viewKey == "" {
		return
	}

	if s.extMeta.checked == nil {
		s.extMeta.checked = make(map[string]struct{})
	}
	if _, exists := s.extMeta.checked[viewKey]; !exists && len(s.extMeta.checked) >= s.memLimit() {
		clear(s.extMeta.checked)
	}
	s.extMeta.checked[viewKey] = struct{}{}
}

func (s *Store) needsExternalMetadataUpgradeLocked(meta *TableMeta) bool {
	if meta == nil || meta.Type != TableTypeView || !s.layoutSourcesConfigured() {
		return false
	}

	if meta.PartitionSource == PartitionSourceExternal {
		return false
	}

	if s.extMeta.loading {
		return true
	}

	if !s.hasExternalMetadataEntriesLocked() {
		return false
	}

	ref := meta.Ref.WithDefaults(s.opts.DefaultProject, s.opts.DefaultDataset)
	if !ref.IsComplete() {
		return false
	}

	return !s.isExternalMetaCheckedLocked(ref.NormalizedKey())
}

// resolveExternalLayoutForView resolves the authoritative external layout for
// viewMeta using (1) direct lookup on viewRef, (2) Stage 1 ReferencedTables, or
// (3) single base table extracted from viewMeta.View.Query when refTables is empty.
func (s *Store) resolveExternalLayoutForView(
	viewMeta *TableMeta,
	viewRef TableRef,
	refTables []TableRef,
) (layout ExternalTableLayout, includeClustering, ok bool) {
	if s == nil || viewMeta == nil || !s.layoutSourcesConfigured() {
		return ExternalTableLayout{}, false, false
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	return s.resolveExternalLayoutForViewLocked(viewMeta, viewRef, refTables)
}

func (s *Store) resolveExternalLayoutForViewLocked(
	viewMeta *TableMeta,
	viewRef TableRef,
	refTables []TableRef,
) (layout ExternalTableLayout, includeClustering, ok bool) {
	if !s.hasExternalMetadataEntriesLocked() || viewMeta == nil {
		return ExternalTableLayout{}, false, false
	}

	// 1. Direct match on the view's own ref (for snapshots that also catalog views).
	if direct, found := s.lookupExternalLayoutLocked(viewRef); found {
		return direct.Clone(), true, true
	}

	// 2. Match against BigQuery-resolved ReferencedTables (excluding viewRef itself).
	if len(refTables) > 0 {
		return s.resolveExternalLayoutFromRefTablesLocked(viewMeta, viewRef, refTables)
	}

	// 3. Fallback: single base table parsed from viewMeta.View.Query.
	if viewMeta.View != nil && viewMeta.View.Query != "" {
		if baseRef, foundBase := extractSingleViewBaseTable(
			viewMeta.View.Query,
			s.opts.DefaultProject,
			s.opts.DefaultDataset,
			viewRef,
		); foundBase {
			if foundLayout, found := s.lookupExternalLayoutLocked(baseRef); found {
				return foundLayout.Clone(), true, true
			}
		}
	}

	return ExternalTableLayout{}, false, false
}

func (s *Store) resolveExternalLayoutFromRefTablesLocked(
	viewMeta *TableMeta,
	viewRef TableRef,
	refTables []TableRef,
) (layout ExternalTableLayout, includeClustering, ok bool) {
	baseRefs := s.uniqueNonSelfBaseRefs(viewRef, refTables)
	if len(baseRefs) == 1 {
		if foundLayout, found := s.lookupExternalLayoutLocked(baseRefs[0]); found {
			return foundLayout.Clone(), true, true
		}

		return ExternalTableLayout{}, false, false
	}

	if len(baseRefs) > 1 {
		return s.resolveAgreedMultiTablePartitionLocked(viewMeta, baseRefs)
	}

	return ExternalTableLayout{}, false, false
}

func (s *Store) uniqueNonSelfBaseRefs(viewRef TableRef, refTables []TableRef) []TableRef {
	var baseRefs []TableRef
	seen := make(map[string]struct{}, len(refTables))
	viewKey := viewRef.NormalizedKey()

	for _, r := range refTables {
		resolved := r.WithDefaults(s.opts.DefaultProject, s.opts.DefaultDataset)
		if !resolved.IsComplete() {
			continue
		}
		k := resolved.NormalizedKey()
		if k == viewKey {
			continue
		}
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		baseRefs = append(baseRefs, resolved)
	}

	return baseRefs
}

func (s *Store) resolveAgreedMultiTablePartitionLocked(
	viewMeta *TableMeta,
	baseRefs []TableRef,
) (layout ExternalTableLayout, includeClustering, ok bool) {
	// For multi-table views (JOIN / UNION), accept a partition column only
	// when every partitioned base table present in external metadata agrees
	// on a single column name exposed by the view. Clustering is omitted.
	var agreedPart string
	for _, br := range baseRefs {
		fl, found := s.lookupExternalLayoutLocked(br)
		if !found || fl.PartitionColumn == "" {
			continue
		}
		if agreedPart == "" {
			agreedPart = fl.PartitionColumn
		} else if !strings.EqualFold(agreedPart, fl.PartitionColumn) {
			return ExternalTableLayout{}, false, false
		}
	}

	if agreedPart != "" {
		if _, hasCol := viewMeta.FindColumn(agreedPart); hasCol {
			return ExternalTableLayout{PartitionColumn: agreedPart}, false, true
		}
	}

	return ExternalTableLayout{}, false, false
}

// externalOverlayLocked returns meta with the loaded external
// INFORMATION_SCHEMA.COLUMNS layout applied, as a clone, or meta itself when no
// layout applies or applying it changes nothing. The external layout ranks
// above tables.get, the disk cache and every view probe heuristic, so it is
// applied to every non-static entry entering memory. Callers hold s.mu.
func (s *Store) externalOverlayLocked(meta *TableMeta) (*TableMeta, bool) {
	if meta == nil || !s.hasExternalMetadataEntriesLocked() {
		return meta, false
	}

	ref := meta.Ref.WithDefaults(s.opts.DefaultProject, s.opts.DefaultDataset)
	if !ref.IsComplete() {
		return meta, false
	}

	var cloned *TableMeta

	if meta.Type == TableTypeView {
		layout, includeClustering, found := s.resolveExternalLayoutForViewLocked(meta, ref, nil)
		if !found {
			return meta, false
		}

		cloned = meta.Clone()
		if applied, _ := applyExternalLayoutToView(cloned, layout, nil, includeClustering); !applied {
			return meta, false
		}

		// Online, a view never probed still runs the Stage 1 dry-run: it alone
		// tells whether the view requires a partition filter.
		if s.opts.BigQueryAPIEnabled && !meta.PartitionProbed {
			cloned.PartitionProbed = false
		}
	} else {
		layout, found := s.lookupExternalLayoutLocked(ref)
		if !found {
			return meta, false
		}

		cloned = meta.Clone()
		if !applyExternalLayoutToTable(cloned, layout) {
			return meta, false
		}
	}

	if !externalLayoutStateChanged(meta, cloned) {
		return meta, false
	}

	return cloned, true
}

// externalOverlay is externalOverlayLocked for callers not holding s.mu.
func (s *Store) externalOverlay(meta *TableMeta) *TableMeta {
	if s == nil || meta == nil || !s.layoutSourcesConfigured() {
		return meta
	}

	s.mu.RLock()
	overlaid, _ := s.externalOverlayLocked(meta)
	s.mu.RUnlock()

	return overlaid
}

// tryUpgradeWithExternalMetaSyncLocked applies the loaded external layout to
// the in-memory entry at exactKey without network calls. Callers must hold
// s.mu.Lock.
func (s *Store) tryUpgradeWithExternalMetaSyncLocked(
	entry cacheEntry,
	exactKey string,
) (updated *TableMeta, fetchedAt time.Time, changed bool) {
	if entry.static || entry.meta == nil {
		return nil, time.Time{}, false
	}

	overlaid, changed := s.externalOverlayLocked(entry.meta)
	if !changed {
		return nil, time.Time{}, false
	}

	entry.meta = overlaid
	s.mem[exactKey] = entry
	s.memLower[strings.ToLower(exactKey)] = exactKey
	s.costGen.Add(1)

	return overlaid, entry.fetchedAt, true
}

// reconcileCachedViewsWithExternalMeta applies a freshly loaded external
// snapshot to every table and view already in memory, notifying subscribers of
// changed entries and enqueuing upgrade probes for views whose base table needs
// a Stage 1 lookup.
func (s *Store) reconcileCachedViewsWithExternalMeta() {
	now := s.now()

	s.mu.Lock()
	closed := s.closed
	upgraded, toEnqueue := s.collectExternalReconcileUpdatesLocked(now)
	subs := s.snapshotUpdateSubscribersLocked()
	s.mu.Unlock()

	if closed || s.ctx.Err() != nil {
		return
	}

	for _, upd := range upgraded {
		// Tables get the overlay again on every read; only views keep it on
		// disk, since their probe results live there.
		if upd.meta.Type == TableTypeView {
			s.writeDiskCache(upd.meta, upd.fetchedAt)
		}
		if len(subs) > 0 {
			notifyUpdateSubscribers(subs, upd.meta.Ref)
		}
	}

	for _, meta := range toEnqueue {
		s.enqueueViewProbeIfNeeded(meta)
	}
}

func (s *Store) collectExternalReconcileUpdatesLocked(now time.Time) ([]enrichedTableUpdate, []*TableMeta) {
	if s.closed || !s.hasExternalMetadataEntriesLocked() {
		return nil, nil
	}

	var (
		upgraded  []enrichedTableUpdate
		toEnqueue []*TableMeta
	)

	for exactKey, entry := range s.mem {
		if entry.static || entry.meta == nil || s.isMemEntryExpiredLocked(entry, now) {
			continue
		}

		if updMeta, fetchedAt, changed := s.tryUpgradeWithExternalMetaSyncLocked(entry, exactKey); changed {
			upgraded = append(upgraded, enrichedTableUpdate{
				meta:      updMeta,
				fetchedAt: fetchedAt,
			})

			continue
		}

		if s.opts.BigQueryAPIEnabled && entry.meta.Type == TableTypeView &&
			entry.meta.PartitionSource != PartitionSourceExternal {
			toEnqueue = append(toEnqueue, entry.meta)
		}
	}

	if len(upgraded) > 0 {
		s.broadcastViewProbeDoneLocked()
	}

	return upgraded, toEnqueue
}

// extractSingleViewBaseTable scans viewSQL with the pure-Go syntax scanner and
// returns the single base TableRef referenced by the view (excluding CTEs,
// subqueries, UNNEST, TVFs, and viewRef itself). Returns (TableRef{}, false)
// when zero or multiple base tables are referenced or the query exceeds bounds.
func extractSingleViewBaseTable(
	viewSQL, defaultProject, defaultDataset string,
	viewRef TableRef,
) (TableRef, bool) {
	refs, ok := extractBaseTables(viewSQL, defaultProject, defaultDataset, viewRef, 2, false)
	if !ok || len(refs) != 1 {
		return TableRef{}, false
	}

	return refs[0], true
}

// extractViewBaseTables returns every distinct base table viewSQL reads, in
// order of first appearance, resolved against the defaults. CTE names,
// subqueries, UNNEST, array paths of a FROM item in scope (`t, t.arr`),
// INFORMATION_SCHEMA views and viewRef itself are left out. A table-valued
// function is not a base table, but the tables passed to it as `TABLE x`
// are. A wildcard table (`d.events_*`) is kept as written. It returns false
// when a reference is ambiguous or unresolvable, when there are more than
// maxRefs, or when the SQL is larger than maxViewQueryExtractBytes.
func extractViewBaseTables(viewSQL, defaultProject, defaultDataset string, viewRef TableRef) ([]TableRef, bool) {
	return extractBaseTables(viewSQL, defaultProject, defaultDataset, viewRef, maxViewBaseTables, true)
}

// extractBaseTables scans viewSQL for base tables. The single-table probe
// passes lineage=false and keeps its stricter rules: any table-valued
// function or second reference fails it.
func extractBaseTables(
	viewSQL, defaultProject, defaultDataset string,
	viewRef TableRef,
	maxRefs int,
	lineage bool,
) ([]TableRef, bool) {
	if len(viewSQL) == 0 || len(viewSQL) > maxViewQueryExtractBytes {
		return nil, false
	}

	code := scanSQLCodeTokens(viewSQL)
	if len(code) == 0 {
		return nil, false
	}

	ex := viewBaseTableExtractor{
		src:            viewSQL,
		code:           code,
		defaultProject: defaultProject,
		defaultDataset: defaultDataset,
		viewKey:        viewRef.WithDefaults(defaultProject, defaultDataset).NormalizedKey(),
		cteNames:       collectViewCTENames(code, viewSQL),
		inFromList:     []bool{false},
		maxRefs:        maxRefs,
		lineage:        lineage,
	}

	return ex.extract()
}

func scanSQLCodeTokens(src string) []syntax.Token {
	tokens := syntax.Scan(src)
	if len(tokens) == 0 {
		return nil
	}

	code := make([]syntax.Token, 0, len(tokens)/2+1)
	for _, tok := range tokens {
		if tok.IsSQLCode() {
			code = append(code, tok)
		}
	}

	return code
}

type viewBaseTableExtractor struct {
	src            string
	code           []syntax.Token
	defaultProject string
	defaultDataset string
	viewKey        string
	cteNames       map[string]struct{}

	maxRefs int
	refs    []TableRef
	seen    map[string]struct{}
	// lineage enables the rules of extractViewBaseTables: TVF arguments,
	// array paths of FROM items in scope, INFORMATION_SCHEMA skipped.
	lineage    bool
	aliases    map[string]struct{} // FROM item aliases and table names seen
	parenFuncs []string
	inFromList []bool
	depth      int
}

func (e *viewBaseTableExtractor) extract() ([]TableRef, bool) {
	for i := 0; i < len(e.code); i++ {
		next, ok := e.step(i)
		if !ok {
			return nil, false
		}
		i = next
	}

	return e.refs, true
}

func (e *viewBaseTableExtractor) step(i int) (int, bool) {
	tok := e.code[i]

	if tok.IsSQLPunct(e.src, "(") {
		e.pushParen(i)

		return i, true
	}

	if tok.IsSQLPunct(e.src, ")") {
		e.popParen()

		return i, true
	}

	if tok.IsSQLWord(e.src, "FROM") {
		if len(e.parenFuncs) > 0 && isExprFromFunction(e.parenFuncs[len(e.parenFuncs)-1]) {
			return i, true
		}
		e.inFromList[e.depth] = true

		return e.consumeTableAfter(i)
	}

	if tok.IsSQLWord(e.src, "JOIN") {
		return e.consumeTableAfter(i)
	}

	// TABLE x passed to a table-valued function: ML.PREDICT(MODEL m,
	// TABLE x), GAP_FILL(TABLE x, ...).
	if e.lineage && e.depth > 0 && tok.IsSQLWord(e.src, "TABLE") {
		return e.consumeTableAfter(i)
	}

	if e.inFromList[e.depth] {
		if tok.IsSQLPunct(e.src, ",") {
			return e.consumeTableAfter(i)
		}
		if isFromClauseTerminator(tok, e.src) {
			e.inFromList[e.depth] = false
		}
	}

	return i, true
}

func (e *viewBaseTableExtractor) pushParen(i int) {
	fnName := ""
	if i > 0 && e.code[i-1].Kind == syntax.TokenIdent {
		fnName = strings.ToUpper(e.code[i-1].Text(e.src))
	}
	e.parenFuncs = append(e.parenFuncs, fnName)
	e.depth++
	e.inFromList = append(e.inFromList, false)
}

func (e *viewBaseTableExtractor) popParen() {
	if len(e.parenFuncs) > 0 {
		e.parenFuncs = e.parenFuncs[:len(e.parenFuncs)-1]
	}
	if e.depth > 0 {
		e.depth--
		e.inFromList = e.inFromList[:len(e.inFromList)-1]
	}
}

func (e *viewBaseTableExtractor) consumeTableAfter(i int) (int, bool) {
	nextIdx, ref, hasRef, ambiguous := parseTableRefAt(e.code, e.src, i+1)
	if ambiguous {
		// A table-valued function is not a base table; the step loop
		// reads the TABLE arguments inside its parentheses.
		if e.lineage && nextIdx < len(e.code) && e.code[nextIdx].IsSQLPunct(e.src, "(") {
			return nextIdx - 1, true
		}

		return i, false
	}

	if hasRef && e.lineage {
		skip := e.isArrayPath(ref) || isInformationSchemaRef(ref)
		e.recordAlias(ref, nextIdx)
		if skip {
			return nextIdx - 1, true
		}
	}

	if hasRef && !e.recordRef(ref) {
		return i, false
	}

	return nextIdx - 1, true
}

// isArrayPath reports a FROM item that reads an array of an earlier item in
// scope (`FROM t, t.arr` or `CROSS JOIN t.arr`), not a table.
func (e *viewBaseTableExtractor) isArrayPath(ref TableRef) bool {
	first := ref.Dataset
	if ref.Project != "" {
		first = ref.Project
	}

	_, ok := e.aliases[strings.ToLower(first)]

	return ok && first != ""
}

func isInformationSchemaRef(ref TableRef) bool {
	return strings.EqualFold(ref.Dataset, "INFORMATION_SCHEMA") ||
		strings.EqualFold(ref.Table, "INFORMATION_SCHEMA") ||
		strings.HasPrefix(strings.ToLower(ref.Dataset), "region-") ||
		strings.HasPrefix(strings.ToLower(ref.Project), "region-")
}

// recordAlias remembers the name a FROM item is known by: its explicit
// alias (`AS t` or `t`) after idx, and its table name.
func (e *viewBaseTableExtractor) recordAlias(ref TableRef, idx int) {
	if e.aliases == nil {
		e.aliases = map[string]struct{}{}
	}
	e.aliases[strings.ToLower(ref.Table)] = struct{}{}

	if idx < len(e.code) && e.code[idx].IsSQLWord(e.src, "AS") {
		idx++
	}
	if idx >= len(e.code) {
		return
	}

	tok := e.code[idx]
	if (tok.Kind == syntax.TokenIdent || tok.Kind == syntax.TokenBacktickIdent) && !isFromItemKeyword(tok, e.src) {
		e.aliases[strings.ToLower(strings.Trim(tok.Text(e.src), "`"))] = struct{}{}
	}
}

// isFromItemKeyword reports a word that may follow a FROM item and is not
// its alias.
func isFromItemKeyword(tok syntax.Token, src string) bool {
	if isFromClauseTerminator(tok, src) {
		return true
	}

	switch strings.ToUpper(tok.Text(src)) {
	case "JOIN", "INNER", "LEFT", "RIGHT", "FULL", "CROSS", "OUTER", "ON", "USING", "FOR",
		"TABLESAMPLE", "PIVOT", "UNPIVOT", "MATCH_RECOGNIZE", "AS", "WITH":
		return true
	default:
		return false
	}
}

func (e *viewBaseTableExtractor) recordRef(ref TableRef) bool {
	if ref.Table == "" {
		return true
	}

	if ref.Project == "" && ref.Dataset == "" {
		if _, isCTE := e.cteNames[strings.ToLower(ref.Table)]; isCTE {
			return true
		}
	}

	resolved := ref.WithDefaults(e.defaultProject, e.defaultDataset)
	if !resolved.IsComplete() {
		return false
	}

	key := resolved.NormalizedKey()
	if key == e.viewKey {
		return true
	}

	if _, dup := e.seen[key]; dup {
		return true
	}

	if len(e.refs) >= e.maxRefs {
		return false
	}

	if e.seen == nil {
		e.seen = make(map[string]struct{}, e.maxRefs)
	}
	e.seen[key] = struct{}{}
	e.refs = append(e.refs, resolved)

	return true
}

func isExprFromFunction(upperName string) bool {
	switch upperName {
	case "EXTRACT", "SUBSTRING", "SUBSTR", "TRIM":
		return true
	default:
		return false
	}
}

func isFromClauseTerminator(tok syntax.Token, src string) bool {
	if tok.Kind == syntax.TokenPunct && tok.Text(src) == ";" {
		return true
	}

	if tok.Kind != syntax.TokenIdent {
		return false
	}

	switch strings.ToUpper(tok.Text(src)) {
	case "WHERE", "GROUP", "HAVING", "QUALIFY", "WINDOW", "ORDER", "LIMIT",
		"UNION", "INTERSECT", "EXCEPT", "SELECT", "SET", "INTO", "VALUES":
		return true
	default:
		return false
	}
}

func collectViewCTENames(code []syntax.Token, src string) map[string]struct{} {
	var ctes map[string]struct{}

	for i := range code {
		if !code[i].IsSQLWord(src, "WITH") {
			continue
		}

		j := i + 1
		if j < len(code) && code[j].IsSQLWord(src, "RECURSIVE") {
			j++
		}

		ctes = collectWithClauseCTEs(code, src, j, ctes)
	}

	return ctes
}

func collectWithClauseCTEs(code []syntax.Token, src string, start int, ctes map[string]struct{}) map[string]struct{} {
	for j := start; j+2 < len(code); {
		name, ok := matchCTEHeader(code, src, j)
		if !ok {
			return ctes
		}

		if name != "" {
			if ctes == nil {
				ctes = make(map[string]struct{})
			}
			ctes[strings.ToLower(name)] = struct{}{}
		}

		after := skipBalancedParens(code, src, j+2)
		if after < len(code) && code[after].IsSQLPunct(src, ",") {
			j = after + 1

			continue
		}

		return ctes
	}

	return ctes
}

func matchCTEHeader(code []syntax.Token, src string, idx int) (string, bool) {
	nameTok := code[idx]
	if nameTok.Kind != syntax.TokenIdent && nameTok.Kind != syntax.TokenBacktickIdent {
		return "", false
	}
	if !code[idx+1].IsSQLWord(src, "AS") || !code[idx+2].IsSQLPunct(src, "(") {
		return "", false
	}

	return strings.Trim(nameTok.Text(src), "`"), true
}

func skipBalancedParens(code []syntax.Token, src string, openIdx int) int {
	depth := 1
	k := openIdx + 1
	for k < len(code) && depth > 0 {
		if code[k].IsSQLPunct(src, "(") {
			depth++
		} else if code[k].IsSQLPunct(src, ")") {
			depth--
		}
		k++
	}

	return k
}

func parseTableRefAt(
	code []syntax.Token,
	src string,
	start int,
) (nextIdx int, ref TableRef, hasRef, ambiguous bool) {
	if start >= len(code) {
		return start, TableRef{}, false, false
	}

	tok := code[start]

	// Subquery: FROM (SELECT ...)
	if tok.IsSQLPunct(src, "(") {
		return start, TableRef{}, false, false
	}

	// UNNEST(...) table source is not a base table.
	if tok.IsSQLWord(src, "UNNEST") && start+1 < len(code) && code[start+1].IsSQLPunct(src, "(") {
		return start + 1, TableRef{}, false, false
	}

	if tok.Kind != syntax.TokenIdent && tok.Kind != syntax.TokenBacktickIdent {
		return start, TableRef{}, false, false
	}

	// Consume contiguous table path tokens: ident / backtick_ident / '.' / ':' / '-' (for unquoted project-id).
	end := start + 1
	for end < len(code) {
		prev := code[end-1]
		cur := code[end]
		if cur.Start != prev.End {
			// Allow whitespace only around '.' if desired? Standard BigQuery SQL
			// writes table paths contiguously (e.g. `p.d.t`, `p`.`d`.`t`, p-1.d.t).
			break
		}

		isSep := (cur.Kind == syntax.TokenPunct && (cur.Text(src) == "." || cur.Text(src) == ":")) ||
			(cur.Kind == syntax.TokenOperator && cur.Text(src) == "-")
		isPart := cur.Kind == syntax.TokenIdent || cur.Kind == syntax.TokenBacktickIdent || cur.Kind == syntax.TokenNumber
		if !isSep && !isPart {
			break
		}

		end++
	}

	// Table-valued function call like `FROM ds.my_tvf(...)`: treat as ambiguous.
	if end < len(code) && code[end].IsSQLPunct(src, "(") {
		return end, TableRef{}, false, true
	}

	raw := src[code[start].Start:code[end-1].End]
	parsed, err := ParseTableRef(raw)
	if err != nil {
		return end, TableRef{}, false, true
	}

	return end, parsed, true, false
}
