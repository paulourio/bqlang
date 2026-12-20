package analysis

import (
	"context"
	"crypto/sha256"
	"fmt"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/sqlir"
	"github.com/paulourio/bqlang/internal/syntax"
)

const (
	// BytesPerTiB is the number of bytes in one tebibyte (2^40), the unit used
	// for BigQuery on-demand query pricing.
	BytesPerTiB = int64(1 << 40)

	// DefaultPricePerTiBUSD is the default BigQuery on-demand query price per TiB.
	DefaultPricePerTiBUSD = 6.25

	// DefaultCurrencySymbol is the default currency symbol prepended to formatted costs.
	DefaultCurrencySymbol = bqconfig.DefaultCostCurrencySymbol

	// CommandRefreshCost is the LSP command identifier attached to cost CodeLenses.
	CommandRefreshCost = "bqpls.refreshCost"
)

// CostSource identifies how a query cost estimate was produced.
type CostSource string

// Supported CostSource values.
const (
	CostSourceDryRun  CostSource = "dry_run"
	CostSourceOffline CostSource = "offline"
	accuracyPartial              = "PARTIAL"
)

// CostStatus describes the overall validation and cost-estimation state of a document.
type CostStatus string

// Supported CostStatus values.
const (
	CostStatusEmpty       CostStatus = ""
	CostStatusOK          CostStatus = "ok"
	CostStatusError       CostStatus = "error"
	CostStatusPending     CostStatus = "pending"
	CostStatusUnavailable CostStatus = "unavailable"
)

// CostErrorDetail describes a syntax, semantic, or BigQuery dry-run error blocking cost estimation.
type CostErrorDetail struct {
	Line    int    `json:"line,omitempty"`
	Column  int    `json:"column,omitempty"`
	Source  string `json:"source"`
	Message string `json:"message"`
}

// TableCostBreakdown describes a single table's contribution to an offline estimate.
type TableCostBreakdown struct {
	Table             string `json:"table"`
	NumBytes          int64  `json:"numBytes"`
	HasNumBytes       bool   `json:"hasNumBytes"`
	Partitioned       bool   `json:"partitioned,omitempty"`
	PartitionFiltered bool   `json:"partitionFiltered,omitempty"`
	fromOverlay       bool
}

// StatementCostEstimate holds the estimated bytes processed and USD cost for one statement.
type StatementCostEstimate struct {
	Index             int                  `json:"index"`
	Range             syntax.Range         `json:"range"`
	HeaderRange       syntax.Range         `json:"-"`
	BytesProcessed    int64                `json:"bytesProcessed"`
	BytesBilled       int64                `json:"bytesBilled"`
	EstimatedCostUSD  float64              `json:"estimatedCostUsd"`
	FormattedBytes    string               `json:"formattedBytes"`
	FormattedCost     string               `json:"formattedCost"`
	Label             string               `json:"label"`
	Source            CostSource           `json:"source"`
	Accuracy          string               `json:"accuracy,omitempty"`
	StatementType     string               `json:"statementType,omitempty"`
	CacheHit          bool                 `json:"cacheHit,omitempty"`
	PartitionFiltered bool                 `json:"partitionFiltered,omitempty"`
	ExceedsThreshold  bool                 `json:"exceedsThreshold"`
	ThresholdReason   string               `json:"thresholdReason,omitempty"`
	ReferencedTables  []TableCostBreakdown `json:"referencedTables,omitempty"`
}

// DocumentCostSummary aggregates cost estimates across all statements in an open document.
type DocumentCostSummary struct {
	// Unknown scans need a threshold diagnostic but have no numeric estimate.
	unpriced              []int
	URI                   string                  `json:"uri"`
	Version               int                     `json:"version"`
	Enabled               bool                    `json:"enabled"`
	Status                CostStatus              `json:"status,omitempty"`
	Pending               bool                    `json:"pending,omitempty"`
	Partial               bool                    `json:"partial,omitempty"`
	TotalBytesProcessed   int64                   `json:"totalBytesProcessed"`
	TotalBytesBilled      int64                   `json:"totalBytesBilled"`
	TotalEstimatedCostUSD float64                 `json:"totalEstimatedCostUsd"`
	FormattedBytes        string                  `json:"formattedBytes"`
	FormattedCost         string                  `json:"formattedCost"`
	Summary               string                  `json:"summary"`
	Source                CostSource              `json:"source,omitempty"`
	ExceedsThreshold      bool                    `json:"exceedsThreshold"`
	ErrorCount            int                     `json:"errorCount,omitempty"`
	ErrorMessage          string                  `json:"errorMessage,omitempty"`
	Errors                []CostErrorDetail       `json:"errors,omitempty"`
	Statements            []StatementCostEstimate `json:"statements"`
}

// EstimateCostUSD computes the on-demand USD cost for scanning bytes at pricePerTiBUSD per TiB.
func EstimateCostUSD(bytes int64, pricePerTiBUSD float64) float64 {
	if bytes <= 0 || pricePerTiBUSD <= 0 || math.IsNaN(pricePerTiBUSD) || math.IsInf(pricePerTiBUSD, 0) {
		return 0
	}

	return (float64(bytes) / float64(BytesPerTiB)) * pricePerTiBUSD
}

// FormatBytes formats a byte count using binary IEC units matching BigQuery TiB pricing.
func FormatBytes(bytes int64) string {
	if bytes <= 0 {
		return "0 B"
	}

	const unit = 1024.0
	if bytes < 1024 {
		return strconv.FormatInt(bytes, 10) + " B"
	}

	units := [...]string{"KiB", "MiB", "GiB", "TiB", "PiB", "EiB"}
	val := float64(bytes) / unit
	idx := 0
	for val >= unit && idx < len(units)-1 {
		val /= unit
		idx++
	}

	if val >= 100 {
		return fmt.Sprintf("%.1f %s", val, units[idx])
	}

	return fmt.Sprintf("%.2f %s", val, units[idx])
}

// FormatCost formats a monetary cost concisely using symbol for CodeLens,
// hover cards, diagnostics, and status bars. An invalid or empty symbol falls
// back to DefaultCurrencySymbol.
func FormatCost(amount float64, symbol string) string {
	sym, _ := bqconfig.NormalizeCurrencySymbol(symbol)

	if amount <= 0 || math.IsNaN(amount) || math.IsInf(amount, 0) {
		return sym + "0.00"
	}

	if amount < 0.005 {
		return "<" + sym + "0.01"
	}

	return fmt.Sprintf("%s%.2f", sym, amount)
}

// FormatUSD formats a USD cost concisely for CodeLens, hover cards, and status bars.
func FormatUSD(usd float64) string {
	return FormatCost(usd, DefaultCurrencySymbol)
}

// FormatRowCount formats a non-negative integer row count with comma thousands separators.
func FormatRowCount(rows int64) string {
	s := strconv.FormatInt(rows, 10)
	neg := strings.HasPrefix(s, "-")
	if neg {
		s = s[1:]
	}

	if len(s) <= 3 {
		if neg {
			return "-" + s
		}

		return s
	}

	var b strings.Builder
	if neg {
		b.WriteByte('-')
	}

	rem := len(s) % 3
	if rem > 0 {
		b.WriteString(s[:rem])
	}

	for i := rem; i < len(s); i += 3 {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(s[i : i+3])
	}

	return b.String()
}

// DocumentCost computes the current cost summary for uri using cached dry-run
// results when available and marking incomplete offline table-size sums as partial.
func (e *Engine) DocumentCost(ctx context.Context, uri string) (*DocumentCostSummary, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	snap, err := e.Snapshot(uri)
	if err != nil {
		return nil, err
	}

	return snap.DocumentCost(ctx)
}

// DocumentCost computes the cost summary for this snapshot using cached dry-run
// results when available and marking incomplete offline table-size sums as partial.
func (s *Snapshot) DocumentCost(ctx context.Context) (*DocumentCostSummary, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if !s.valid() {
		return nil, ErrDocumentNotOpen
	}

	return cloneDocumentCostSummary(s.documentCost()), nil
}

// Cost reads outside analysis can populate the shared statement cache,
// even from a previous snapshot. Release the memo lock before taking entry.mu.
func (s *Snapshot) documentCost() *DocumentCostSummary {
	summary := s.snap.documentCost()
	s.entry.mu.Lock()
	if s.entry.costCache != nil {
		s.engine.refreshEntryRetainedBytesLocked(s.entry)
	}
	s.entry.mu.Unlock()
	s.engine.enforceRetainedCacheBudget(s.snap.URI)
	return summary
}

func cloneDocumentCostSummary(src *DocumentCostSummary) *DocumentCostSummary {
	if src == nil {
		return nil
	}

	cp := *src
	cp.unpriced = nil
	cp.Errors = slices.Clone(src.Errors)
	if src.Statements != nil {
		cp.Statements = make([]StatementCostEstimate, len(src.Statements))
		for i, st := range src.Statements {
			st.ReferencedTables = slices.Clone(st.ReferencedTables)
			cp.Statements[i] = st
		}
	}

	return &cp
}

const (
	// maxStmtCostCacheEntries caps the number of per-statement cost entries
	// retained per document across edits.
	maxStmtCostCacheEntries = 4096

	// maxStmtCostCacheBytes caps the estimated heap bytes retained by one
	// document's per-statement cost cache.
	maxStmtCostCacheBytes = 4 << 20
)

const (
	stmtCostFlagDryRunEligible uint8 = 1 << iota
	stmtCostFlagParseErr
	stmtCostFlagExprPlaceholder
	stmtCostFlagAPIEnabled
	stmtCostFlagHasScannedTables
	stmtCostFlagHasASTTableRefs
)

type stmtCostKey struct {
	stmtHash         [32]byte
	overlayDigest    [32]byte
	store            *catalog.Store
	storeCostGen     uint64
	billingProject   string
	defaultProject   string
	defaultDataset   string
	dryRunDataset    string
	currencySymbol   string
	priceBits        uint64
	thresholdBytes   int64
	thresholdUSDBits uint64
	flags            uint8
}

type cachedStmtCost struct {
	est                 StatementCostEstimate
	hasEstimate         bool
	scannedTables       []TableCostBreakdown
	dryRunEligibleQuery bool
	pending             bool
	dryErr              *catalog.DryRunError
	hasDryRunState      bool
	dryRunVer           catalog.DryRunVersion
	approxBytes         int
}

// stmtCostCache caches per-statement cost calculations across successive
// snapshots of one document. It is safe for concurrent use by multiple
// snapshot readers and strictly bounded by entry count and estimated bytes.
type stmtCostCache struct {
	mu              sync.Mutex
	entries         map[stmtCostKey]cachedStmtCost
	order           []stmtCostKey
	head            int
	approxBytes     int
	maxEntries      int
	maxBytes        int
	lastStore       *catalog.Store
	lastStoreGen    uint64
	prevPricedCount int
}

func newStmtCostCache() *stmtCostCache {
	return &stmtCostCache{
		maxEntries: maxStmtCostCacheEntries,
		maxBytes:   maxStmtCostCacheBytes,
	}
}

func (c *stmtCostCache) preparePass(store *catalog.Store, storeCostGen uint64) int {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.lastStore == store && c.lastStoreGen != storeCostGen && len(c.entries) > 0 {
		clear(c.entries)
		clear(c.order)
		c.order = c.order[:0]
		c.head = 0
		c.approxBytes = 0
	}

	c.lastStore = store
	c.lastStoreGen = storeCostGen

	return c.prevPricedCount
}

func (c *stmtCostCache) lookup(key stmtCostKey) (cachedStmtCost, bool) {
	c.mu.Lock()
	entry, ok := c.entries[key]
	c.mu.Unlock()

	return entry, ok
}

func (c *stmtCostCache) put(key stmtCostKey, val cachedStmtCost) {
	c.mu.Lock()
	defer c.mu.Unlock()

	// Do not re-insert obsolete entries from an older store generation when a
	// newer snapshot has already moved the cache forward.
	if c.lastStore == key.store && key.storeCostGen < c.lastStoreGen {
		return
	}

	maxEntries := c.maxEntries
	if maxEntries <= 0 {
		maxEntries = maxStmtCostCacheEntries
	}
	maxBytes := c.maxBytes
	if maxBytes <= 0 {
		maxBytes = maxStmtCostCacheBytes
	}

	if val.approxBytes > maxBytes {
		return
	}

	if c.entries == nil {
		c.entries = make(map[stmtCostKey]cachedStmtCost)
	}

	if prev, exists := c.entries[key]; exists {
		c.approxBytes -= prev.approxBytes
		c.entries[key] = val
		c.approxBytes += val.approxBytes
		c.evictLocked(maxEntries, maxBytes)

		return
	}

	c.entries[key] = val
	c.order = append(c.order, key)
	c.approxBytes += val.approxBytes
	c.evictLocked(maxEntries, maxBytes)
}

func (c *stmtCostCache) evictLocked(maxEntries, maxBytes int) {
	for (len(c.entries) > maxEntries || c.approxBytes > maxBytes) && c.head < len(c.order) {
		victim := c.order[c.head]
		c.order[c.head] = stmtCostKey{}
		c.head++
		if prev, ok := c.entries[victim]; ok {
			delete(c.entries, victim)
			c.approxBytes -= prev.approxBytes
		}
	}

	if c.approxBytes < 0 {
		c.approxBytes = 0
	}

	if c.head > 0 && (c.head >= len(c.order) || (c.head >= 64 && c.head*2 >= len(c.order))) {
		rem := copy(c.order, c.order[c.head:])
		clear(c.order[rem:])
		c.order = c.order[:rem]
		c.head = 0
	}
}

func (c *stmtCostCache) recordPricedCount(n int) {
	c.mu.Lock()
	c.prevPricedCount = n
	c.mu.Unlock()
}

func (c *stmtCostCache) clear() {
	c.mu.Lock()
	clear(c.entries)
	c.entries = nil
	clear(c.order)
	c.order = nil
	c.head = 0
	c.approxBytes = 0
	c.lastStore = nil
	c.lastStoreGen = 0
	c.prevPricedCount = 0
	c.mu.Unlock()
}

func (c *stmtCostCache) estimatedBytes() int64 {
	if c == nil {
		return 0
	}

	c.mu.Lock()
	n := int64(c.approxBytes) + int64(cap(c.order))*160
	c.mu.Unlock()

	return n
}

func approxStmtCostEntryBytes(key stmtCostKey, val cachedStmtCost) int {
	n := 256
	n += len(key.billingProject) + len(key.defaultProject) + len(key.defaultDataset) + len(key.dryRunDataset) + len(key.currencySymbol)
	n += len(val.est.FormattedBytes) + len(val.est.FormattedCost) + len(val.est.Label) +
		len(val.est.Accuracy) + len(val.est.StatementType) + len(val.est.ThresholdReason)
	for _, tbl := range val.est.ReferencedTables {
		n += 48 + len(tbl.Table)
	}
	for _, tbl := range val.scannedTables {
		n += 48 + len(tbl.Table)
	}
	if val.dryErr != nil {
		n += 48 + len(val.dryErr.Message)
	}

	return n
}

// costMemo holds the cost summary of one snapshot and a handle to the
// document's bounded per-statement cost cache carried forward across edits.
// Diagnostics, the bqpls/queryCost notification and code lenses all ask for
// it, and it depends only on the snapshot and the store's catalog/dry-run
// state, so it is reused while Store.CostGeneration and DryRunVersion report
// those unchanged.
type costMemo struct {
	mu      sync.Mutex
	snap    *DocumentSnapshot
	costGen uint64
	version catalog.DryRunVersion
	summary *DocumentCostSummary
	stmts   *stmtCostCache
}

// newCostMemo creates a snapshot cost memo that carries forward prev's bounded
// per-statement cost cache while keeping snapshot-level summary memoization
// isolated so concurrent readers of old and new snapshots remain race-free.
func newCostMemo(prev *costMemo) *costMemo {
	if prev == nil {
		return &costMemo{stmts: newStmtCostCache()}
	}

	prev.mu.Lock()
	if prev.stmts == nil {
		prev.stmts = newStmtCostCache()
	}
	cache := prev.stmts
	prev.mu.Unlock()

	return &costMemo{stmts: cache}
}

// clear drops the memoized document summary and empties the shared
// per-statement cost cache so closing or evicting a document retains zero heap.
func (m *costMemo) clear() {
	if m == nil {
		return
	}

	m.mu.Lock()
	m.snap = nil
	m.costGen = 0
	m.version = catalog.DryRunVersion{}
	m.summary = nil
	cache := m.stmts
	m.stmts = nil
	m.mu.Unlock()

	if cache != nil {
		cache.clear()
	}
}

func (m *costMemo) estimatedBytes() int64 {
	if m == nil {
		return 0
	}

	m.mu.Lock()
	cache := m.stmts
	var summaryBytes int64
	if m.summary != nil {
		summaryBytes = int64(len(m.summary.Statements))*256 + int64(cap(m.summary.unpriced))*8
	}
	m.mu.Unlock()

	return summaryBytes + cache.estimatedBytes()
}

// documentCost returns computeDocumentCost(snap), reusing the memoized
// summary. The summary is shared, so callers must not modify it.
func (snap *DocumentSnapshot) documentCost() *DocumentCostSummary {
	m := snap.cost
	costGen := snap.Store.CostGeneration()
	v := snap.Store.DryRunVersion()
	if m == nil {
		return computeDocumentCostWithCache(snap, nil, costGen, v)
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	// A copied snapshot shares the memo, so the memo records whose it is.
	if m.summary != nil && m.snap == snap && m.costGen == costGen && m.version.Unchanged(v) {
		return m.summary
	}

	summary := computeDocumentCostWithCache(snap, m.stmts, costGen, v)
	m.snap, m.costGen, m.version, m.summary = snap, costGen, v, summary

	return m.summary
}

// CodeLenses returns LSP 3.17 CodeLens items displaying estimated query costs
// above each eligible statement in uri.
func (e *Engine) CodeLenses(ctx context.Context, uri string) ([]CodeLens, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	entry, snap, err := e.ensureSnapshot(uri)
	if err != nil {
		return nil, err
	}

	s := Snapshot{engine: e, entry: entry, snap: snap}

	return s.CodeLenses(ctx)
}

// CodeLenses returns LSP 3.17 CodeLens items displaying estimated query costs
// above each eligible statement in this snapshot.
func (s *Snapshot) CodeLenses(ctx context.Context) ([]CodeLens, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if !s.valid() {
		return nil, ErrDocumentNotOpen
	}

	snap := s.snap
	if !isCostCodeLensEnabled(snap.Options) {
		return []CodeLens{}, nil
	}

	summary := s.documentCost()
	if len(summary.Statements) == 0 {
		return []CodeLens{}, nil
	}

	lenses := make([]CodeLens, 0, len(summary.Statements))
	for _, st := range summary.Statements {
		lineRange := syntax.Range{
			Start: st.Range.Start,
			End:   st.Range.Start,
		}
		lenses = append(lenses, CodeLens{
			Range: lineRange,
			Command: &Command{
				Title:     st.Label,
				Command:   CommandRefreshCost,
				Arguments: []any{snap.URI},
			},
		})
	}

	return lenses, nil
}

// DryRunTarget describes a SQL statement eligible for BigQuery dry-run
// estimation along with the catalog tables and views it references.
type DryRunTarget struct {
	SQL              string
	ReferencedTables []catalog.TableRef
}

// DryRunTargets returns the billing project, default dataset, and SQL statements
// eligible for asynchronous BigQuery dry-run estimation in uri.
func (e *Engine) DryRunTargets(uri string) (project, dataset string, queries []string, ok bool) {
	project, dataset, targets, ok := e.DryRunTargetSpecs(uri)
	if !ok || len(targets) == 0 {
		return project, dataset, nil, false
	}

	queries = make([]string, len(targets))
	for i, t := range targets {
		queries[i] = t.SQL
	}

	return project, dataset, queries, true
}

// DryRunTargetSpecs returns the billing project, default dataset, and dry-run
// targets (SQL plus referenced tables/views) eligible for uri.
func (e *Engine) DryRunTargetSpecs(uri string) (project, dataset string, targets []DryRunTarget, ok bool) {
	snap, err := e.Snapshot(uri)
	if err != nil {
		return "", "", nil, false
	}

	return snap.DryRunTargetSpecs()
}

// DryRunTargetSpecs returns the billing project, default dataset, and dry-run
// targets (SQL plus referenced tables/views) eligible for this snapshot.
func (s *Snapshot) DryRunTargetSpecs() (project, dataset string, targets []DryRunTarget, ok bool) {
	if s == nil || s.snap == nil || s.snap.Store == nil {
		return "", "", nil, false
	}

	snap := s.snap
	if !isCostEstimationEnabled(snap.Options) || !snap.Options.BigQueryAPIEnabled {
		return "", "", nil, false
	}

	hasSemanticErr := snap.Options.DiagnosticsEnabled && snapshotHasSemanticDiagnostic(snap)

	project = snap.Store.EffectiveBillingProject()
	if project == "" {
		return "", "", nil, false
	}

	dataset = snap.Store.DefaultDataset()
	targets = collectDryRunTargets(snap, true, hasSemanticErr)
	if len(targets) == 0 {
		return project, dataset, nil, false
	}

	return project, dataset, targets, true
}

func collectDryRunTargets(snap *DocumentSnapshot, costEnabled, hasSemanticErr bool) []DryRunTarget {
	if snap == nil || len(snap.Statements) == 0 {
		return nil
	}

	defProj, defDS := storeDefaultProjectDataset(snap)
	if isScriptDocument(snap) {
		return collectWholeScriptDryRunTarget(snap, defProj, defDS)
	}

	targets := make([]DryRunTarget, 0, len(snap.Statements))
	seen := make(map[string]struct{}, len(snap.Statements))
	for _, st := range snap.Statements {
		trimmed, ok := dryRunSQLForStmt(snap, st, costEnabled, hasSemanticErr)
		if !ok {
			continue
		}

		if _, dup := seen[trimmed]; dup {
			continue
		}
		seen[trimmed] = struct{}{}

		targets = append(targets, DryRunTarget{
			SQL:              trimmed,
			ReferencedTables: appendStatementTableRefs(nil, st, defProj, defDS),
		})
	}

	return targets
}

func collectWholeScriptDryRunTarget(snap *DocumentSnapshot, defProj, defDS string) []DryRunTarget {
	scriptSQL, ok := wholeScriptDryRunSQL(snap)
	if !ok {
		return nil
	}

	var refs []catalog.TableRef
	for _, st := range snap.Statements {
		refs = appendStatementTableRefs(refs, st, defProj, defDS)
	}

	return []DryRunTarget{{
		SQL:              scriptSQL,
		ReferencedTables: refs,
	}}
}

func dryRunSQLForStmt(snap *DocumentSnapshot, st *AnalyzedStatement, costEnabled, hasSemanticErr bool) (string, bool) {
	if st.ParseErr != nil || st.HasExprPlaceholder || strings.Contains(st.SQL, "__bqpls_expr_") {
		return "", false
	}

	costEligible := costEnabled && st.DryRunEligible
	semEligible := hasSemanticErr && stmtHasLocalSemanticError(snap, st)
	if !costEligible && !semEligible {
		return "", false
	}

	trimmed := strings.TrimSpace(st.SQL)

	return trimmed, trimmed != ""
}

func snapshotHasSemanticDiagnostic(snap *DocumentSnapshot) bool {
	for _, d := range snap.Diagnostics {
		if d.Code == DiagCodeSemantic {
			return true
		}
	}

	return false
}

func stmtHasLocalSemanticError(snap *DocumentSnapshot, st *AnalyzedStatement) bool {
	if st == nil || snap == nil || snap.LineIndex == nil {
		return false
	}

	for _, d := range snap.Diagnostics {
		if d.Code != DiagCodeSemantic {
			continue
		}

		off := snap.LineIndex.ByteOffset(d.Range.Start)
		if off >= st.OrigSpan.Start && off <= st.OrigSpan.End {
			return true
		}
	}

	return false
}

func appendStatementTableRefs(dst []catalog.TableRef, st *AnalyzedStatement, defProj, defDS string) []catalog.TableRef {
	if st == nil || len(st.ASTTableRefs) == 0 {
		return dst
	}

	for _, parts := range st.ASTTableRefs {
		ref := tableRefFromPath(parts, defProj, defDS)
		if ref.Table == "" {
			continue
		}

		dst = appendUniqueTableRefs(dst, []catalog.TableRef{ref})
	}

	return dst
}

func isScriptDocument(snap *DocumentSnapshot) bool {
	return len(snap.DeclaredVars) > 0 || len(snap.TempTables) > 0 || len(snap.Routines) > 0
}

func wholeScriptDryRunSQL(snap *DocumentSnapshot) (string, bool) {
	if snap == nil || strings.Contains(snap.Projected.SQL, "__bqpls_expr_") {
		return "", false
	}

	for _, st := range snap.Statements {
		if st.ParseErr != nil || st.HasExprPlaceholder {
			return "", false
		}
	}

	trimmed := strings.TrimSpace(snap.Projected.SQL)
	if trimmed == "" {
		return "", false
	}

	return trimmed, true
}

func isCostEstimationEnabled(opts *bqconfig.LSPOptions) bool {
	return opts == nil || opts.CostEstimationEnabled
}

func isCostCodeLensEnabled(opts *bqconfig.LSPOptions) bool {
	return opts == nil || (opts.CostEstimationEnabled && opts.CostCodeLensEnabled)
}

func isCostHoverEnabled(opts *bqconfig.LSPOptions) bool {
	return opts == nil || (opts.CostEstimationEnabled && opts.CostHoverEnabled)
}

func writeTableHoverStats(b *strings.Builder, opts *bqconfig.LSPOptions, meta *catalog.TableMeta) {
	b.WriteString("\n**Stats:**")

	if !isCostHoverEnabled(opts) {
		if meta.NumRows != nil {
			fmt.Fprintf(b, " %d rows", *meta.NumRows)
		}
		if meta.NumBytes != nil {
			fmt.Fprintf(b, " (%d bytes)", *meta.NumBytes)
		}
		b.WriteByte('\n')

		return
	}

	var parts []string
	if meta.NumRows != nil {
		parts = append(parts, FormatRowCount(meta.NumRows.Int64())+" rows")
	}
	if meta.NumBytes != nil {
		numBytes := meta.NumBytes.Int64()
		costUSD := EstimateCostUSD(numBytes, effectivePricePerTiB(opts))
		parts = append(parts, fmt.Sprintf("%s (full scan %s)", FormatBytes(numBytes), FormatCost(costUSD, effectiveCurrencySymbol(opts))))
	}

	fmt.Fprintf(b, " %s\n", strings.Join(parts, " · "))
}

func effectivePricePerTiB(opts *bqconfig.LSPOptions) float64 {
	if opts == nil {
		return DefaultPricePerTiBUSD
	}

	return opts.CostPricePerTiBUSD
}

func effectiveCurrencySymbol(opts *bqconfig.LSPOptions) string {
	if opts == nil {
		return DefaultCurrencySymbol
	}

	sym, _ := bqconfig.NormalizeCurrencySymbol(opts.CostCurrencySymbol)

	return sym
}

type docCostPass struct {
	snap           *DocumentSnapshot
	cache          *stmtCostCache
	store          *catalog.Store
	storeCostGen   uint64
	dryRunVer      catalog.DryRunVersion
	billingProject string
	storeDefaultDS string
	defProj        string
	defDS          string
	apiEnabled     bool
	isScript       bool
}

type docDryRunAccum struct {
	dryErrs        []CostErrorDetail
	unavailErr     *CostErrorDetail
	anyPending     bool
	anyDryRunQuery bool
}

func (a *docDryRunAccum) record(entry *cachedStmtCost) {
	a.anyDryRunQuery = true
	if entry.pending {
		a.anyPending = true
	}
	if entry.dryErr == nil {
		return
	}
	if entry.dryErr.Rejected {
		a.dryErrs = append(a.dryErrs, CostErrorDetail{
			Source:  "dry_run",
			Message: entry.dryErr.Message,
		})
	} else if a.unavailErr == nil {
		a.unavailErr = &CostErrorDetail{
			Source:  "dry_run",
			Message: entry.dryErr.Message,
		}
	}
}

func newDocCostPass(
	snap *DocumentSnapshot,
	cache *stmtCostCache,
	storeCostGen uint64,
	dryRunVer catalog.DryRunVersion,
) docCostPass {
	p := docCostPass{
		snap:         snap,
		cache:        cache,
		store:        snap.Store,
		storeCostGen: storeCostGen,
		dryRunVer:    dryRunVer,
		apiEnabled:   snap.Options != nil && snap.Options.BigQueryAPIEnabled,
		isScript:     isScriptDocument(snap),
	}
	if p.store != nil {
		p.billingProject = p.store.EffectiveBillingProject()
		p.storeDefaultDS = p.store.DefaultDataset()
	}
	p.defProj, p.defDS = storeDefaultProjectDataset(snap)

	return p
}

func (p *docCostPass) evalStatement(i int, st *AnalyzedStatement) cachedStmtCost {
	opts := statementCostOptions(p.snap, i)
	price := effectivePricePerTiB(opts)
	if p.cache == nil {
		return computeStatementCostEntry(p.snap, st, p.billingProject, p.storeDefaultDS, p.defProj, p.defDS, opts, price, p.dryRunVer)
	}

	key := buildStmtCostKey(
		st, st.OverlayDigest, p.store, p.storeCostGen,
		p.billingProject, p.defProj, p.defDS, p.storeDefaultDS,
		opts, price, p.apiEnabled,
	)
	if cached, ok := p.cache.lookup(key); ok &&
		(!cached.hasDryRunState || cached.dryRunVer.Unchanged(p.dryRunVer)) &&
		slices.Equal(cached.scannedTables, st.ScannedTables) {
		return cached
	}

	entry := computeStatementCostEntry(p.snap, st, p.billingProject, p.storeDefaultDS, p.defProj, p.defDS, opts, price, p.dryRunVer)
	entry.approxBytes = approxStmtCostEntryBytes(key, entry)
	p.cache.put(key, entry)

	return entry
}

func (p *docCostPass) evalStatements(summary *DocumentCostSummary) docDryRunAccum {
	if p.cache != nil {
		if prevPriced := p.cache.preparePass(p.store, p.storeCostGen); prevPriced > 0 {
			summary.Statements = make([]StatementCostEstimate, 0, min(prevPriced, len(p.snap.Statements)))
		}
	}

	var accum docDryRunAccum

	for i, st := range p.snap.Statements {
		entry := p.evalStatement(i, st)
		if entry.est.Accuracy == accuracyPartial {
			summary.Partial = true
			if !entry.hasEstimate {
				summary.unpriced = append(summary.unpriced, i)
			}
		}
		if entry.hasEstimate {
			est := entry.est
			est.Index = i
			est.Range, est.HeaderRange = statementRanges(p.snap, st)
			summary.Statements = append(summary.Statements, est)
		}

		if !p.isScript && p.apiEnabled && entry.dryRunEligibleQuery {
			accum.record(&entry)
		}
	}

	if p.cache != nil {
		p.cache.recordPricedCount(len(summary.Statements))
	}

	return accum
}

func computeDocumentCostWithCache(
	snap *DocumentSnapshot,
	cache *stmtCostCache,
	storeCostGen uint64,
	dryRunVer catalog.DryRunVersion,
) *DocumentCostSummary {
	summary := &DocumentCostSummary{
		URI:        snap.URI,
		Version:    snap.Version,
		Enabled:    isCostEstimationEnabled(snap.Options),
		Statements: []StatementCostEstimate{},
	}

	if !summary.Enabled || len(snap.Statements) == 0 {
		return summary
	}

	localErrors := collectLocalSQLErrors(snap)
	pass := newDocCostPass(snap, cache, storeCostGen, dryRunVer)
	apiActive := pass.apiEnabled && pass.store != nil

	var (
		scriptLookup catalog.DryRunLookup
		hasScriptSQL bool
	)
	if pass.isScript {
		var (
			scriptEst StatementCostEstimate
			hit       bool
		)
		scriptEst, scriptLookup, hasScriptSQL, hit = tryScriptDryRunEstimate(snap, pass.billingProject, pass.storeDefaultDS)
		if hit {
			summary.Statements = []StatementCostEstimate{scriptEst}
			finalizeDocumentSummary(summary, snap)
			applyScriptDocumentCostStatus(summary, localErrors, apiActive, pass.billingProject, hasScriptSQL, scriptLookup)

			return summary
		}
	}

	accum := pass.evalStatements(summary)
	finalizeDocumentSummary(summary, snap)
	if pass.isScript {
		applyScriptDocumentCostStatus(summary, localErrors, apiActive, pass.billingProject, hasScriptSQL, scriptLookup)
	} else {
		applyDocumentCostStatusWithDryRun(summary, localErrors, apiActive, pass.billingProject, accum.anyDryRunQuery, accum.dryErrs, accum.unavailErr, accum.anyPending)
	}

	return summary
}

func buildStmtCostKey(
	st *AnalyzedStatement,
	overlayDigest [32]byte,
	store *catalog.Store,
	storeCostGen uint64,
	billingProject, defProj, defDS, storeDefaultDS string,
	opts *bqconfig.LSPOptions, price float64, apiEnabled bool,
) stmtCostKey {
	stmtHash := st.Hash
	if stmtHash == ([32]byte{}) && st.SQL != "" {
		stmtHash = hashSQLString(st.SQL)
	}

	var flags uint8
	if st.DryRunEligible {
		flags |= stmtCostFlagDryRunEligible
	}
	if st.ParseErr != nil {
		flags |= stmtCostFlagParseErr
	}
	if st.HasExprPlaceholder {
		flags |= stmtCostFlagExprPlaceholder
	}
	if apiEnabled {
		flags |= stmtCostFlagAPIEnabled
	}
	if len(st.ScannedTables) > 0 {
		flags |= stmtCostFlagHasScannedTables
	}
	if len(st.ASTTableRefs) > 0 {
		flags |= stmtCostFlagHasASTTableRefs
	}

	var thresholdBytes int64
	var thresholdUSDBits uint64
	if opts != nil {
		thresholdBytes = opts.CostWarningThresholdBytes
		thresholdUSDBits = math.Float64bits(opts.CostWarningThresholdUSD)
	}
	return stmtCostKey{
		stmtHash:         stmtHash,
		overlayDigest:    overlayDigest,
		store:            store,
		storeCostGen:     storeCostGen,
		billingProject:   billingProject,
		defaultProject:   defProj,
		defaultDataset:   defDS,
		dryRunDataset:    storeDefaultDS,
		currencySymbol:   effectiveCurrencySymbol(opts),
		priceBits:        math.Float64bits(price),
		thresholdBytes:   thresholdBytes,
		thresholdUSDBits: thresholdUSDBits,
		flags:            flags,
	}
}

func hashSQLString(s string) [32]byte {
	const stackLimit = 1024
	if len(s) <= stackLimit {
		var buf [stackLimit]byte
		n := copy(buf[:], s)

		return sha256.Sum256(buf[:n])
	}

	return sha256.Sum256([]byte(s))
}

func computeStatementCostEntry(
	snap *DocumentSnapshot,
	st *AnalyzedStatement,
	billingProject, storeDefaultDS, defProj, defDS string,
	stmtOpts *bqconfig.LSPOptions,
	price float64,
	dryRunVer catalog.DryRunVersion,
) cachedStmtCost {
	var entry cachedStmtCost
	if len(st.ScannedTables) > 0 {
		entry.scannedTables = st.ScannedTables
	}

	eligible := st.DryRunEligible && st.ParseErr == nil && !st.HasExprPlaceholder
	var trimmed string
	if eligible {
		trimmed = strings.TrimSpace(st.SQL)
		if trimmed != "" && !strings.Contains(st.SQL, "__bqpls_expr_") {
			entry.dryRunEligibleQuery = true
		}
	}

	if snap.Store != nil && eligible && billingProject != "" && trimmed != "" {
		lookup := snap.Store.LookupDryRun(billingProject, storeDefaultDS, trimmed)
		entry.pending = lookup.Pending
		entry.dryErr = lookup.Error
		if lookup.Result != nil || lookup.Error != nil || lookup.Pending {
			entry.hasDryRunState = true
			entry.dryRunVer = dryRunVer
		}

		if lookup.Result != nil {
			entry.est = buildDryRunStatementEstimateValues(stmtOpts, lookup.Result, price, false)
			entry.hasEstimate = true

			return entry
		}

		if lookup.Error != nil && lookup.Error.Rejected {
			return entry
		}
	}

	entry.est, entry.hasEstimate = buildOfflineStatementEstimateValues(snap, st, defProj, defDS, stmtOpts, price)

	return entry
}

func collectLocalSQLErrors(snap *DocumentSnapshot) []CostErrorDetail {
	var errs []CostErrorDetail
	for _, st := range snap.Statements {
		errs = appendStatementSQLErrors(errs, snap, st)
	}

	for _, br := range snap.Branches {
		if br.HasParseErr {
			pos := snap.LineIndex.PositionAt(br.ParseErrOrig)
			errs = append(errs, CostErrorDetail{
				Line:    pos.Line + 1,
				Column:  pos.Character + 1,
				Source:  "syntax",
				Message: br.ParseErrMsg,
			})
		}
	}

	return errs
}

func appendStatementSQLErrors(errs []CostErrorDetail, snap *DocumentSnapshot, st *AnalyzedStatement) []CostErrorDetail {
	if st.ParseErr != nil {
		if d, ok := buildSyntaxOrSemanticDiag(snap, st, st.ParseErrLine, st.ParseErrCol, st.ParseErrMsg, "syntax"); ok {
			errs = append(errs, CostErrorDetail{
				Line:    d.Range.Start.Line + 1,
				Column:  d.Range.Start.Character + 1,
				Source:  "syntax",
				Message: d.Message,
			})
		}

		return errs
	}

	if len(st.InnerResults) == 0 {
		if st.AnalyzeErr != nil && !shouldSuppressAnalyzeErr(st) {
			if d, ok := buildSyntaxOrSemanticDiag(snap, st, st.AnalyzeErrLine, st.AnalyzeErrCol, st.AnalyzeErrMsg, "semantic"); ok {
				errs = append(errs, CostErrorDetail{
					Line:    d.Range.Start.Line + 1,
					Column:  d.Range.Start.Character + 1,
					Source:  "semantic",
					Message: d.Message,
				})
			}
		}

		return errs
	}

	for _, ir := range st.InnerResults {
		if ir.Err != nil && !shouldSuppressInnerErr(ir) {
			if d, ok := buildSyntaxOrSemanticDiag(snap, st, ir.Line, ir.Col, ir.Message, "semantic"); ok {
				errs = append(errs, CostErrorDetail{
					Line:    d.Range.Start.Line + 1,
					Column:  d.Range.Start.Character + 1,
					Source:  "semantic",
					Message: d.Message,
				})
			}
		}
	}

	return errs
}

func applyScriptDocumentCostStatus(
	summary *DocumentCostSummary,
	localErrors []CostErrorDetail,
	apiActive bool,
	billingProject string,
	hasScriptSQL bool,
	lookup catalog.DryRunLookup,
) {
	var (
		dryErrs    []CostErrorDetail
		unavailErr *CostErrorDetail
		anyPending bool
	)

	if apiActive && hasScriptSQL && billingProject != "" {
		anyPending = lookup.Pending
		if lookup.Error != nil {
			if lookup.Error.Rejected {
				dryErrs = []CostErrorDetail{{Source: "dry_run", Message: lookup.Error.Message}}
			} else {
				unavailErr = &CostErrorDetail{Source: "dry_run", Message: lookup.Error.Message}
			}
		}
	}

	applyDocumentCostStatusWithDryRun(summary, localErrors, apiActive, billingProject, hasScriptSQL, dryErrs, unavailErr, anyPending)
}

func applyDocumentCostStatusWithDryRun(
	summary *DocumentCostSummary,
	localErrors []CostErrorDetail,
	apiActive bool,
	billingProject string,
	anyDryRunQuery bool,
	dryErrs []CostErrorDetail,
	unavailErr *CostErrorDetail,
	anyPending bool,
) {
	summary.Pending = anyPending

	if len(localErrors) > 0 {
		summary.Status = CostStatusError
		summary.Errors = localErrors
		summary.ErrorCount = len(localErrors)
		summary.ErrorMessage = localErrors[0].Message
		if len(localErrors) == 1 {
			if localErrors[0].Line > 0 {
				summary.Summary = fmt.Sprintf("Invalid SQL (Ln %d)", localErrors[0].Line)
			} else {
				summary.Summary = "Invalid SQL"
			}
		} else {
			summary.Summary = fmt.Sprintf("Invalid SQL (%d errors)", len(localErrors))
		}

		return
	}

	if apiActive && anyDryRunQuery && billingProject == "" && unavailErr == nil {
		unavailErr = &CostErrorDetail{
			Source:  "config",
			Message: "No GCP project found (set bqpls.defaultProject, GOOGLE_CLOUD_PROJECT, or run gcloud config set project).",
		}
	}

	if len(dryErrs) > 0 {
		summary.Status = CostStatusError
		summary.Errors = dryErrs
		summary.ErrorCount = len(dryErrs)
		summary.ErrorMessage = dryErrs[0].Message
		summary.Summary = "Dry run error"

		return
	}

	if len(summary.Statements) > 0 {
		summary.Status = CostStatusOK

		return
	}

	if anyPending {
		summary.Status = CostStatusPending
		summary.Summary = "Estimating..."

		return
	}

	if unavailErr != nil {
		summary.Status = CostStatusUnavailable
		summary.ErrorMessage = unavailErr.Message
		summary.Errors = []CostErrorDetail{*unavailErr}
		summary.Summary = "Cost unavailable"
	}
}

func tryScriptDryRunEstimate(
	snap *DocumentSnapshot,
	billingProject, storeDefaultDS string,
) (StatementCostEstimate, catalog.DryRunLookup, bool, bool) {
	if snap.Store == nil {
		return StatementCostEstimate{}, catalog.DryRunLookup{}, false, false
	}

	scriptSQL, ok := wholeScriptDryRunSQL(snap)
	if !ok {
		return StatementCostEstimate{}, catalog.DryRunLookup{}, false, false
	}

	if billingProject == "" {
		return StatementCostEstimate{}, catalog.DryRunLookup{}, true, false
	}

	lookup := snap.Store.LookupDryRun(billingProject, storeDefaultDS, scriptSQL)
	if lookup.Result == nil {
		return StatementCostEstimate{}, lookup, true, false
	}

	// The script is priced and checked with the first statement's cost
	// settings, its own directives included.
	firstStmt := snap.Statements[0]
	opts := statementCostOptions(snap, 0)
	est := buildDryRunStatementEstimateValues(opts, lookup.Result, effectivePricePerTiB(opts), true)
	est.Index = 0
	est.Range, est.HeaderRange = statementRanges(snap, firstStmt)

	return est, lookup, true, true
}

func buildDryRunStatementEstimateValues(
	opts *bqconfig.LSPOptions,
	res *catalog.DryRunResult,
	price float64,
	isScript bool,
) StatementCostEstimate {
	bytesProcessed := max(res.TotalBytesProcessed, 0)
	bytesBilled := max(res.TotalBytesBilled, bytesProcessed)
	usd := EstimateCostUSD(bytesBilled, price)
	if res.CacheHit {
		bytesBilled = 0
		usd = 0
	}

	exceeds, reason := checkCostThreshold(opts, bytesProcessed, usd)
	est := StatementCostEstimate{
		BytesProcessed:   bytesProcessed,
		BytesBilled:      bytesBilled,
		EstimatedCostUSD: usd,
		FormattedBytes:   FormatBytes(bytesProcessed),
		FormattedCost:    FormatCost(usd, effectiveCurrencySymbol(opts)),
		Source:           CostSourceDryRun,
		Accuracy:         res.Accuracy,
		StatementType:    res.StatementType,
		CacheHit:         res.CacheHit,
		ExceedsThreshold: exceeds,
		ThresholdReason:  reason,
	}
	est.Label = formatEstimateLabel(&est, isScript)

	return est
}

func buildOfflineStatementEstimateValues(
	snap *DocumentSnapshot,
	st *AnalyzedStatement,
	defProj, defDS string,
	stmtOpts *bqconfig.LSPOptions,
	price float64,
) (StatementCostEstimate, bool) {
	if st == nil {
		return StatementCostEstimate{}, false
	}

	tables := collectOfflineTablesForStmt(snap, st, defProj, defDS)
	if len(tables) == 0 {
		return StatementCostEstimate{}, false
	}

	var (
		totalBytes        int64
		knownCount        int
		partitionFiltered bool
	)

	for _, tbl := range tables {
		if tbl.HasNumBytes {
			totalBytes += max(tbl.NumBytes, 0)
			knownCount++
		}

		if tbl.PartitionFiltered {
			partitionFiltered = true
		}
	}

	if knownCount == 0 {
		// Keep the document total partial without presenting a zero-byte estimate.
		return StatementCostEstimate{Accuracy: accuracyPartial}, false
	}
	accuracy := "UPPER_BOUND"
	if knownCount != len(tables) {
		accuracy = accuracyPartial
	}

	usd := EstimateCostUSD(totalBytes, price)
	exceeds, reason := checkCostThreshold(stmtOpts, totalBytes, usd)

	est := StatementCostEstimate{
		BytesProcessed:    totalBytes,
		BytesBilled:       totalBytes,
		EstimatedCostUSD:  usd,
		FormattedBytes:    FormatBytes(totalBytes),
		FormattedCost:     FormatCost(usd, effectiveCurrencySymbol(stmtOpts)),
		Source:            CostSourceOffline,
		Accuracy:          accuracy,
		PartitionFiltered: partitionFiltered,
		ExceedsThreshold:  exceeds,
		ThresholdReason:   reason,
		ReferencedTables:  tables,
	}
	est.Label = formatEstimateLabel(&est, false)

	return est, true
}

func parseFullNameTableRef(fullName string) catalog.TableRef {
	last := strings.LastIndexByte(fullName, '.')
	if last < 0 {
		return catalog.TableRef{Table: fullName}
	}

	tbl := fullName[last+1:]
	rest := fullName[:last]
	prev := strings.LastIndexByte(rest, '.')
	if prev < 0 {
		return catalog.TableRef{Dataset: rest, Table: tbl}
	}

	return catalog.TableRef{
		Project: rest[:prev],
		Dataset: rest[prev+1:],
		Table:   tbl,
	}
}

func refreshScannedTables(snap *DocumentSnapshot, scanned []TableCostBreakdown) []TableCostBreakdown {
	out := slices.Clone(scanned)
	if snap.Store == nil {
		return out
	}

	for i := range out {
		if out[i].fromOverlay {
			continue
		}
		ref := parseFullNameTableRef(out[i].Table)
		meta, ok := snap.Store.BorrowCachedTable(ref)
		if !ok || meta == nil {
			continue
		}

		out[i].Partitioned = meta.EffectivePartitioning() != nil
		if meta.NumBytes != nil {
			out[i].NumBytes = meta.NumBytes.Int64()
			out[i].HasNumBytes = true
		} else {
			out[i].NumBytes = 0
			out[i].HasNumBytes = false
		}
	}

	return out
}

func collectOfflineTablesForStmt(snap *DocumentSnapshot, st *AnalyzedStatement, defProj, defDS string) []TableCostBreakdown {
	if len(st.ScannedTables) > 0 {
		return refreshScannedTables(snap, st.ScannedTables)
	}

	// When semantic analysis succeeded with zero data-reading scans (for example
	// CREATE VIEW, CLONE, TRUNCATE TABLE, or INSERT ... VALUES), do not fall back
	// to AST table references.
	if len(st.FlatResolved) > 0 {
		return nil
	}

	if st.FlatAST != nil && !isOfflineCostEligibleFlatAST(st.FlatAST) {
		return nil
	}

	if snap.Store == nil || len(st.ASTTableRefs) == 0 {
		return nil
	}

	seen := make(map[string]bool)
	var out []TableCostBreakdown

	for _, parts := range st.ASTTableRefs {
		ref := tableRefFromPath(parts, defProj, defDS)
		key := ref.IdentityKey()
		if ref.Table == "" || seen[key] {
			continue
		}

		seen[key] = true
		meta, ok := snap.Store.BorrowTable(ref)
		if !ok || meta == nil {
			out = append(out, TableCostBreakdown{Table: ref.FullName()})
			continue
		}

		entry := TableCostBreakdown{
			Table:       meta.Ref.FullName(),
			Partitioned: meta.EffectivePartitioning() != nil,
		}
		if meta.NumBytes != nil {
			entry.NumBytes = meta.NumBytes.Int64()
			entry.HasNumBytes = true
		}

		out = append(out, entry)
	}

	return out
}

// mixedCurrencies is the document cost shown when statements use different
// cost.currency_symbol values, since their sum has no single currency.
const mixedCurrencies = "mixed currencies"

// documentCurrency returns the currency symbol shared by the priced
// statements, the file's when none is priced, and mixed=true when they differ.
func documentCurrency(snap *DocumentSnapshot, ests []StatementCostEstimate) (symbol string, mixed bool) {
	for i, est := range ests {
		sym := effectiveCurrencySymbol(statementCostOptions(snap, est.Index))
		if i == 0 {
			symbol = sym
		} else if sym != symbol {
			return "", true
		}
	}

	if len(ests) == 0 {
		symbol = effectiveCurrencySymbol(snap.Options)
	}

	return symbol, false
}

func finalizeDocumentSummary(summary *DocumentCostSummary, snap *DocumentSnapshot) {
	if len(summary.Statements) == 0 {
		return
	}

	allDryRun := true
	for _, st := range summary.Statements {
		summary.TotalBytesProcessed += st.BytesProcessed
		summary.TotalBytesBilled += st.BytesBilled
		summary.TotalEstimatedCostUSD += st.EstimatedCostUSD
		if st.ExceedsThreshold {
			summary.ExceedsThreshold = true
		}
		if st.Source != CostSourceDryRun {
			allDryRun = false
		}
	}

	summary.FormattedBytes = FormatBytes(summary.TotalBytesProcessed)
	if symbol, mixed := documentCurrency(snap, summary.Statements); mixed {
		summary.FormattedCost = mixedCurrencies
	} else {
		summary.FormattedCost = FormatCost(summary.TotalEstimatedCostUSD, symbol)
	}

	if allDryRun {
		summary.Source = CostSourceDryRun
	} else {
		summary.Source = CostSourceOffline
	}

	if len(summary.Statements) == 1 && !summary.Partial {
		summary.Summary = summary.Statements[0].Label

		return
	}

	prefix := "Est."
	if summary.ExceedsThreshold {
		prefix = "⚠ Est."
	}

	switch {
	case summary.Partial:
		summary.Summary = fmt.Sprintf("%s %s (%s, partial)", prefix, summary.FormattedBytes, summary.FormattedCost)
	case allDryRun:
		summary.Summary = fmt.Sprintf("%s %s (%s)", prefix, summary.FormattedBytes, summary.FormattedCost)
	default:
		summary.Summary = fmt.Sprintf("%s ≤ %s (%s, offline)", prefix, summary.FormattedBytes, summary.FormattedCost)
	}
}

func formatEstimateLabel(est *StatementCostEstimate, isScript bool) string {
	prefix := "Est."
	if isScript {
		prefix = "Script est."
	}
	if est.ExceedsThreshold {
		prefix = "⚠ " + prefix
	}

	if est.Source == CostSourceDryRun {
		if est.CacheHit {
			return fmt.Sprintf("%s %s (cached)", prefix, est.FormattedBytes)
		}

		bound := ""
		switch est.Accuracy {
		case "LOWER_BOUND":
			bound = "≥ "
		case "UPPER_BOUND":
			bound = "≤ "
		}

		return fmt.Sprintf("%s %s%s (%s)", prefix, bound, est.FormattedBytes, est.FormattedCost)
	}

	if est.Accuracy == accuracyPartial {
		return fmt.Sprintf("%s %s (%s, offline, partial)", prefix, est.FormattedBytes, est.FormattedCost)
	}
	if est.PartitionFiltered {
		return fmt.Sprintf("%s ≤ %s (%s, offline, partition-filtered)", prefix, est.FormattedBytes, est.FormattedCost)
	}

	return fmt.Sprintf("%s ≤ %s (%s, offline)", prefix, est.FormattedBytes, est.FormattedCost)
}

func checkCostThreshold(opts *bqconfig.LSPOptions, bytes int64, usd float64) (exceeds bool, reason string) {
	if opts == nil {
		return false, ""
	}

	if opts.CostWarningThresholdBytes > 0 && bytes > opts.CostWarningThresholdBytes {
		return true, FormatBytes(opts.CostWarningThresholdBytes)
	}

	if opts.CostWarningThresholdUSD > 0 && usd > opts.CostWarningThresholdUSD {
		return true, FormatCost(opts.CostWarningThresholdUSD, effectiveCurrencySymbol(opts))
	}

	return false, ""
}

// tokensFrom returns the tokens from the first one that ends after start.
// Scanner tokens are sorted and do not overlap, so their ends never
// decrease and a binary search finds it; a walk from the first token made
// pricing every statement of a document quadratic in its length.
func tokensFrom(tokens []syntax.Token, start int) []syntax.Token {
	return tokens[sort.Search(len(tokens), func(i int) bool { return int(tokens[i].End) > start }):]
}

func statementRanges(snap *DocumentSnapshot, st *AnalyzedStatement) (origRange, headerRange syntax.Range) {
	start := max(st.OrigSpan.Start, 0)
	end := max(st.OrigSpan.End, start)

	for _, tok := range tokensFrom(snap.Tokens, start) {
		if int(tok.Start) >= end {
			break
		}
		if !tok.IsTrivia() {
			origRange = snap.LineIndex.RangeAt(int(tok.Start), end)
			if int(tok.End) > int(tok.Start) {
				return origRange, snap.LineIndex.RangeAt(int(tok.Start), int(tok.End))
			}

			for _, htok := range tokensFrom(snap.Tokens, int(tok.End)) {
				if int(htok.Start) >= end {
					break
				}
				if !htok.IsTrivia() && int(htok.End) > int(htok.Start) {
					return origRange, snap.LineIndex.RangeAt(int(htok.Start), int(htok.End))
				}
			}

			return origRange, tokenRangeAtOffset(snap.LineIndex, snap.Tokens, snap.Text, start)
		}
	}

	return snap.LineIndex.RangeAt(start, end), tokenRangeAtOffset(snap.LineIndex, snap.Tokens, snap.Text, start)
}

func statementOrigRange(snap *DocumentSnapshot, st *AnalyzedStatement) syntax.Range {
	start := max(st.OrigSpan.Start, 0)
	end := max(st.OrigSpan.End, start)

	for _, tok := range tokensFrom(snap.Tokens, start) {
		if int(tok.Start) >= end {
			break
		}
		if !tok.IsTrivia() {
			start = int(tok.Start)

			break
		}
	}

	return snap.LineIndex.RangeAt(start, end)
}

func statementHeaderRange(snap *DocumentSnapshot, st *AnalyzedStatement) syntax.Range {
	start := max(st.OrigSpan.Start, 0)
	end := max(st.OrigSpan.End, start)

	for _, tok := range tokensFrom(snap.Tokens, start) {
		if int(tok.Start) >= end {
			break
		}
		if !tok.IsTrivia() && int(tok.End) > int(tok.Start) {
			return snap.LineIndex.RangeAt(int(tok.Start), int(tok.End))
		}
	}

	return tokenRangeAtOffset(snap.LineIndex, snap.Tokens, snap.Text, start)
}

func appendCostDiagnostics(out []Diagnostic, snap *DocumentSnapshot) []Diagnostic {
	if snap == nil || !isCostEstimationEnabled(snap.Options) {
		return out
	}

	hasStmtCostOv := snap.DirectiveOverlay != nil && len(snap.DirectiveOverlay.Statements) > 0
	if !hasStmtCostOv {
		if _, enabled := mapCostDiagnosticSeverity(snap.Options); !enabled {
			return out
		}

		if snap.Options == nil || (snap.Options.CostWarningThresholdBytes <= 0 && snap.Options.CostWarningThresholdUSD <= 0) {
			return out
		}
	}

	summary := snap.documentCost()
	out = appendUnpricedDiagnostics(out, snap, summary.unpriced)
	for _, st := range summary.Statements {
		stmtOpts := statementCostOptions(snap, st.Index)
		if !st.ExceedsThreshold && (st.Accuracy != accuracyPartial || stmtOpts == nil ||
			(stmtOpts.CostWarningThresholdBytes <= 0 && stmtOpts.CostWarningThresholdUSD <= 0)) {
			continue
		}
		sev, enabled := mapCostDiagnosticSeverity(stmtOpts)
		if !enabled {
			continue
		}

		out = append(out, Diagnostic{
			Range:    st.HeaderRange,
			Severity: sev,
			Source:   "bqpls",
			Code:     DiagCodeEstimatedCost,
			Message:  costDiagnosticMessage(&st),
		})
	}

	return out
}

func appendUnpricedDiagnostics(out []Diagnostic, snap *DocumentSnapshot, indices []int) []Diagnostic {
	for _, i := range indices {
		opts := statementCostOptions(snap, i)
		if opts == nil || (opts.CostWarningThresholdBytes <= 0 && opts.CostWarningThresholdUSD <= 0) {
			continue
		}
		sev, enabled := mapCostDiagnosticSeverity(opts)
		if !enabled {
			continue
		}
		_, header := statementRanges(snap, snap.Statements[i])
		out = append(out, Diagnostic{
			Range:    header,
			Severity: sev,
			Source:   "bqpls",
			Code:     DiagCodeEstimatedCost,
			Message:  "cannot check cost threshold without table size metadata",
		})
	}

	return out
}

func costDiagnosticMessage(st *StatementCostEstimate) string {
	switch {
	case st.Accuracy == accuracyPartial && !st.ExceedsThreshold:
		return fmt.Sprintf("cannot check cost threshold with a partial offline scan estimate of %s (%s)", st.FormattedBytes, st.FormattedCost)
	case st.Accuracy == accuracyPartial:
		return fmt.Sprintf("partial offline scan estimate %s (%s) exceeds threshold (%s)", st.FormattedBytes, st.FormattedCost, st.ThresholdReason)
	case st.Source == CostSourceOffline:
		return fmt.Sprintf("estimated query scan ≤ %s (%s, offline upper bound) exceeds threshold (%s)", st.FormattedBytes, st.FormattedCost, st.ThresholdReason)
	default:
		return fmt.Sprintf("estimated query scan %s (%s) exceeds threshold (%s)", st.FormattedBytes, st.FormattedCost, st.ThresholdReason)
	}
}

func mapCostDiagnosticSeverity(opts *bqconfig.LSPOptions) (DiagnosticSeverity, bool) {
	if opts == nil {
		return SeverityWarning, true
	}

	return mapConfigSeverity(opts.CostDiagnosticSeverity)
}

func isOfflineCostEligibleFlatAST(flat *sqlir.FlatAST) bool {
	if flat == nil || len(flat.Nodes) == 0 {
		return false
	}

	root := uint32(0)
	if flat.Kind(root) == googlesql.ASTNodeKindAstHintedStatement {
		if inner := flat.Nodes[root].FirstChild; inner != sqlir.InvalidNode {
			for c := inner; c != sqlir.InvalidNode; c = flat.Nodes[c].NextSibling {
				if flat.Kind(c) != googlesql.ASTNodeKindAstHint {
					root = c
					break
				}
			}
		}
	}

	switch flat.Kind(root) {
	case googlesql.ASTNodeKindAstQueryStatement,
		googlesql.ASTNodeKindAstStatementWithPipeOperators,
		googlesql.ASTNodeKindAstInsertStatement,
		googlesql.ASTNodeKindAstUpdateStatement,
		googlesql.ASTNodeKindAstDeleteStatement,
		googlesql.ASTNodeKindAstMergeStatement,
		googlesql.ASTNodeKindAstExportDataStatement,
		googlesql.ASTNodeKindAstCreateModelStatement,
		googlesql.ASTNodeKindAstVariableDeclaration,
		googlesql.ASTNodeKindAstSingleAssignment,
		googlesql.ASTNodeKindAstBeginEndBlock,
		googlesql.ASTNodeKindAstIfStatement,
		googlesql.ASTNodeKindAstCaseStatement,
		googlesql.ASTNodeKindAstWhileStatement,
		googlesql.ASTNodeKindAstRepeatStatement,
		googlesql.ASTNodeKindAstForInStatement:
		return true
	case googlesql.ASTNodeKindAstCreateTableStatement:
		return flat.ChildByKind(root, googlesql.ASTNodeKindAstQuery) != sqlir.InvalidNode
	default:
		return false
	}
}

func isDryRunEligibleFlatAST(flat *sqlir.FlatAST) bool {
	if flat == nil || len(flat.Nodes) == 0 {
		return false
	}

	root := uint32(0)
	if flat.Kind(root) == googlesql.ASTNodeKindAstHintedStatement {
		if inner := flat.Nodes[root].FirstChild; inner != sqlir.InvalidNode {
			for c := inner; c != sqlir.InvalidNode; c = flat.Nodes[c].NextSibling {
				if flat.Kind(c) != googlesql.ASTNodeKindAstHint {
					root = c
					break
				}
			}
		}
	}

	switch flat.Kind(root) {
	case googlesql.ASTNodeKindAstQueryStatement,
		googlesql.ASTNodeKindAstStatementWithPipeOperators,
		googlesql.ASTNodeKindAstInsertStatement,
		googlesql.ASTNodeKindAstUpdateStatement,
		googlesql.ASTNodeKindAstDeleteStatement,
		googlesql.ASTNodeKindAstMergeStatement,
		googlesql.ASTNodeKindAstCreateViewStatement,
		googlesql.ASTNodeKindAstCreateMaterializedViewStatement,
		googlesql.ASTNodeKindAstExportDataStatement:
		return true
	case googlesql.ASTNodeKindAstCreateTableStatement:
		return flat.ChildByKind(root, googlesql.ASTNodeKindAstQuery) != sqlir.InvalidNode
	default:
		return false
	}
}

func collectFlatASTTablePartsList(flat *sqlir.FlatAST) [][]string {
	if flat == nil || !flat.HasKind(googlesql.ASTNodeKindAstTablePathExpression) {
		return nil
	}

	raw := flat.TablePaths()
	if len(raw) == 0 {
		return nil
	}

	out := make([][]string, 0, len(raw))
	for _, parts := range raw {
		norm := normalizeASTTableParts(parts)
		if len(norm) > 0 {
			out = append(out, norm)
		}
	}

	return out
}

func collectScannedTablesFromFlatResolved(fr *sqlir.FlatResolved) []TableCostBreakdown {
	if fr == nil || len(fr.TableScans) == 0 {
		return nil
	}

	filteredScans := sqlir.CollectSargablePartitionScans(fr)
	byKey := make(map[string]int, len(fr.TableScans))
	out := make([]TableCostBreakdown, 0, len(fr.TableScans))

	for _, sc := range fr.TableScans {
		meta := sc.Meta
		if !sc.IsDataReadScan() {
			continue
		}
		if meta == nil {
			out = append(out, TableCostBreakdown{Table: sc.FullName})
			continue
		}

		fullName := meta.Ref.FullName()
		key := meta.Ref.IdentityKey()
		if idx, exists := byKey[key]; exists {
			if filteredScans[sc.ScanID] {
				out[idx].PartitionFiltered = true
			}

			continue
		}

		entry := TableCostBreakdown{
			Table:             fullName,
			Partitioned:       meta.EffectivePartitioning() != nil,
			PartitionFiltered: filteredScans[sc.ScanID],
			fromOverlay:       meta.IsOverlay,
		}
		if meta.NumBytes != nil {
			entry.NumBytes = meta.NumBytes.Int64()
			entry.HasNumBytes = true
		}

		byKey[key] = len(out)
		out = append(out, entry)
	}

	return out
}
