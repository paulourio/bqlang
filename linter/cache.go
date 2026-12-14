package linter

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite" // Register pure-Go SQLite driver for lint_cache.db.

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/formatter"
	"github.com/paulourio/bqlang/internal/sqlir"
)

// LintCacheFilename is the SQLite WAL database filename for persistent lint caching.
// It is strictly separate from catalog's cache.db.
const LintCacheFilename = "lint_cache.db"

const (
	lintCacheDriver          = "sqlite"
	lintCacheDirPerm         = 0o750
	lintCacheFilePerm        = 0o600
	lintCacheOpTimeout       = 5 * time.Second
	maxLintCachePayloadBytes = 32 << 20
	gzipMagicByte0           = 0x1f
	gzipMagicByte1           = 0x8b
	numStmtArenaShards       = 64
	defaultMaxStmtsPerShard  = 4096
	statTouchThrottleNs      = int64(time.Minute)
	evictBatchSize           = 64
	// evictLowWaterPercent is the share of cache_max_mb that eviction
	// shrinks the cache to once it exceeds the cap.
	evictLowWaterPercent        = 85
	sqliteAutoVacuumIncremental = 2
)

var (
	errLintCacheClosed     = errors.New("linter: lint cache closed")
	errLintCacheNotCreated = errors.New("linter: lint cache not created")
)

const lintCacheSchemaSQL = `
CREATE TABLE IF NOT EXISTS lint_file_cache (
	path_key       TEXT NOT NULL,
	config_hash    BLOB NOT NULL,
	mtime_ns       INTEGER NOT NULL,
	file_size      INTEGER NOT NULL,
	file_id        BLOB NOT NULL,
	stat_ns        INTEGER NOT NULL,
	content_hash   BLOB NOT NULL,
	schema_hash    BLOB NOT NULL,
	table_refs     BLOB,
	payload        BLOB NOT NULL,
	updated_at     INTEGER NOT NULL,
	last_access_ns INTEGER NOT NULL,
	PRIMARY KEY (path_key, config_hash)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_lint_file_cache_lru
	ON lint_file_cache (last_access_ns, path_key, config_hash);
`

const lintCacheProbeSQL = `
SELECT path_key, config_hash, mtime_ns, file_size, file_id, stat_ns,
       content_hash, schema_hash, table_refs, payload, updated_at,
       last_access_ns
  FROM lint_file_cache
 LIMIT 0`

const lintCacheGetSQL = `
SELECT mtime_ns, file_size, file_id, stat_ns, content_hash, schema_hash,
       table_refs, payload, last_access_ns
  FROM lint_file_cache
 WHERE path_key = ? AND config_hash = ?`

const lintCacheUpsertSQL = `
INSERT INTO lint_file_cache (
	path_key, config_hash, mtime_ns, file_size, file_id, stat_ns,
	content_hash, schema_hash, table_refs, payload, updated_at,
	last_access_ns
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(path_key, config_hash) DO UPDATE SET
	mtime_ns       = excluded.mtime_ns,
	file_size      = excluded.file_size,
	file_id        = excluded.file_id,
	stat_ns        = excluded.stat_ns,
	content_hash   = excluded.content_hash,
	schema_hash    = excluded.schema_hash,
	table_refs     = excluded.table_refs,
	payload        = excluded.payload,
	updated_at     = excluded.updated_at,
	last_access_ns = excluded.last_access_ns`

// The touch statements only apply while the row still holds the content
// the touch was decided on; another process may have rewritten it since.
const lintCacheTouchAccessSQL = `
UPDATE lint_file_cache
   SET last_access_ns = ?
 WHERE path_key = ? AND config_hash = ? AND content_hash = ?`

const lintCacheTouchStatSQL = `
UPDATE lint_file_cache
   SET mtime_ns = ?, file_id = ?, stat_ns = ?, last_access_ns = ?
 WHERE path_key = ? AND config_hash = ? AND content_hash = ? AND file_size = ?`

// CacheConfigInput captures all effective settings that can alter diagnostics for a file.
type CacheConfigInput struct {
	Version string
	// Build identifies the running build beyond Version (see
	// buildFingerprint); CacheConfigDigest fills it in.
	Build              [32]byte
	Resolve            bool
	StatementResolve   bool
	DefaultProject     string
	DefaultDataset     string
	BigQueryAPIEnabled bool
	SchemaDirs         []string
	PrintOptions       *formatter.PrintOptions
	UnsafeFixes        bool
	FormatAfterFix     bqconfig.FormatAfterFixMode
	MaxFixIters        int
	EnabledRules       RuleSet
	FixableRules       RuleSet
	Severities         [MaxRules]bqconfig.Severity
	RuleOptions        map[string]bqconfig.RuleOptions
}

// ComputeConfigDigest computes a deterministic SHA-256 digest over CacheConfigInput.
func ComputeConfigDigest(in CacheConfigInput) [32]byte {
	h := &hashBuf{b: make([]byte, 0, 4096)}
	writeHashString(h, in.Version)
	_, _ = h.Write(in.Build[:])
	writeHashBool(h, in.Resolve)
	if in.StatementResolve {
		writeHashBool(h, true)
	}

	if in.Resolve || in.StatementResolve {
		writeHashString(h, in.DefaultProject)
		writeHashString(h, in.DefaultDataset)
		writeHashBool(h, in.BigQueryAPIEnabled)
		writeSchemaDirsHash(h, in.SchemaDirs)
	}

	writeHashJSON(h, in.PrintOptions)
	writeHashBool(h, in.UnsafeFixes)
	writeHashString(h, string(in.FormatAfterFix))
	writeHashInt64(h, int64(in.MaxFixIters))

	for _, word := range in.EnabledRules {
		writeHashUint64(h, word)
	}

	for _, word := range in.FixableRules {
		writeHashUint64(h, word)
	}

	for i := range MaxRules {
		writeHashString(h, string(in.Severities[i]))
	}

	writeRuleOptionsHash(h, in.RuleOptions)

	var out [32]byte
	copy(out[:], h.Sum(nil))

	return out
}

func writeSchemaDirsHash(h *hashBuf, dirs []string) {
	norm := normalizeSchemaDirs(dirs)
	writeHashInt64(h, int64(len(norm)))
	for _, d := range norm {
		writeHashString(h, d)
	}
}

// normalizeSchemaDirs cleans, deduplicates, and sorts schema directories into
// a new slice without mutating the caller's slice.
func normalizeSchemaDirs(dirs []string) []string {
	if len(dirs) == 0 {
		return nil
	}

	out := make([]string, 0, len(dirs))
	for _, d := range dirs {
		d = strings.TrimSpace(d)
		if d == "" {
			continue
		}

		out = append(out, filepath.Clean(d))
	}

	if len(out) == 0 {
		return nil
	}

	slices.Sort(out)

	return slices.Compact(out)
}

func effectiveSchemaDirs(eff effectiveConfig, includeCatalog bool) []string {
	if !includeCatalog {
		return nil
	}

	if eff.store != nil {
		if getter, ok := any(eff.store).(interface{ SchemaDirs() []string }); ok {
			return normalizeSchemaDirs(getter.SchemaDirs())
		}
	}

	var combined []string
	if eff.loaded != nil && eff.loaded.LSP != nil && len(eff.loaded.LSP.SchemaDirs) > 0 {
		combined = append(combined, eff.loaded.LSP.SchemaDirs...)
	}

	if eff.precInput.ClientLSP != nil && eff.precInput.ClientLSPDefined.SchemaDirs && len(eff.precInput.ClientLSP.SchemaDirs) > 0 {
		combined = append(combined, eff.precInput.ClientLSP.SchemaDirs...)
	}

	return normalizeSchemaDirs(combined)
}

func writeRuleOptionsHash(h *hashBuf, opts map[string]bqconfig.RuleOptions) {
	writeHashInt64(h, int64(len(opts)))
	if len(opts) == 0 {
		return
	}

	keys := make([]string, 0, len(opts))
	for k := range opts {
		keys = append(keys, k)
	}

	slices.Sort(keys)

	for _, k := range keys {
		writeHashString(h, k)
		writeHashJSON(h, opts[k])
	}
}

// CacheConfigDigest computes the per-file config digest and effective resolution flag
// using the exact same precedence rules as Check.
func (l *Linter) CacheConfigDigest(version string, opts CheckOptions) ([32]byte, bool, error) {
	return l.CacheConfigDigestForFile(version, opts, false)
}

// CacheConfigDigestForFile computes the per-file config digest and whether
// schema-digest validation applies, accounting for files whose file-level
// resolve mode is false while one or more statements enable lint.resolve via a
// statement-level directive.
func (l *Linter) CacheConfigDigestForFile(version string, opts CheckOptions, hasStmtResolve bool) ([32]byte, bool, error) {
	if l == nil {
		return [32]byte{}, false, errors.New("linter: nil Linter")
	}

	eff, err := l.resolveEffectiveConfig(opts)
	if err != nil {
		return [32]byte{}, false, err
	}

	stmtRes := !eff.resolve && hasStmtResolve && eff.store != nil
	in := cacheConfigInputFromEffective(version, eff, stmtRes)

	return ComputeConfigDigest(in), eff.resolve || stmtRes, nil
}

func cacheConfigInputFromEffective(version string, eff effectiveConfig, stmtResolve bool) CacheConfigInput {
	var (
		defProj   string
		defDS     string
		bqAPI     bool
		printOpts *formatter.PrintOptions
	)

	includeCatalog := eff.resolve || stmtResolve
	if includeCatalog {
		defProj, defDS = effectiveDefaultProjectDataset(eff, eff.store)
		if eff.store != nil {
			bqAPI = eff.store.BigQueryAPIEnabled()
		}
	}

	if eff.loaded != nil {
		printOpts = eff.loaded.PrintOptions
	}

	var (
		unsafeFixes    bool
		formatAfterFix bqconfig.FormatAfterFixMode
		maxFixIters    int
		ruleOpts       map[string]bqconfig.RuleOptions
	)

	if eff.lint != nil {
		unsafeFixes = eff.lint.UnsafeFixes
		formatAfterFix = eff.lint.FormatAfterFix
		maxFixIters = eff.lint.MaxFixIterations
		ruleOpts = eff.lint.Rules
	}

	return CacheConfigInput{
		Version:            version,
		Build:              buildFingerprint(),
		Resolve:            eff.resolve,
		StatementResolve:   stmtResolve,
		DefaultProject:     defProj,
		DefaultDataset:     defDS,
		BigQueryAPIEnabled: bqAPI,
		SchemaDirs:         effectiveSchemaDirs(eff, includeCatalog),
		PrintOptions:       printOpts,
		UnsafeFixes:        unsafeFixes,
		FormatAfterFix:     formatAfterFix,
		MaxFixIters:        maxFixIters,
		EnabledRules:       eff.enabledRules,
		FixableRules:       eff.fixableRules,
		Severities:         eff.severities,
		RuleOptions:        ruleOpts,
	}
}

// ComputeSchemaDigest computes a deterministic digest over sorted unique catalog refs.
// When resolve is false or store is nil, it returns an empty non-nil slice ([]byte{}).
func ComputeSchemaDigest(
	ctx context.Context,
	store *catalog.Store,
	resolve bool,
	refs []catalog.TableRef,
	waitTimeout time.Duration,
) []byte {
	return ComputeSchemaDigestWithModels(ctx, store, resolve, refs, nil, waitTimeout)
}

// ComputeSchemaDigestWithModels computes a deterministic digest over sorted
// unique catalog table refs and BigQuery ML model refs. When resolve is false
// or store is nil, it returns an empty non-nil slice ([]byte{}).
func ComputeSchemaDigestWithModels(
	ctx context.Context,
	store *catalog.Store,
	resolve bool,
	refs []catalog.TableRef,
	modelRefs []catalog.TableRef,
	waitTimeout time.Duration,
) []byte {
	return ComputeSchemaDigestWithCatalog(ctx, store, resolve, refs, modelRefs, nil, waitTimeout)
}

// ComputeSchemaDigestWithCatalog computes a deterministic digest over sorted
// unique catalog table refs, BigQuery ML model refs, and stored procedure refs.
// When resolve is false or store is nil, it returns an empty non-nil slice ([]byte{}).
func ComputeSchemaDigestWithCatalog(
	ctx context.Context,
	store *catalog.Store,
	resolve bool,
	refs []catalog.TableRef,
	modelRefs []catalog.TableRef,
	routineRefs []catalog.TableRef,
	waitTimeout time.Duration,
) []byte {
	if !resolve || store == nil {
		return []byte{}
	}

	sorted := sortUniqueTableRefs(refs)
	h := &hashBuf{}
	writeHashInt64(h, int64(len(sorted)))

	for _, ref := range sorted {
		writeHashString(h, casePreservingTableKey(ref))

		meta, ok := lookupRefForSchemaDigest(ctx, store, ref, waitTimeout)
		if !ok || meta == nil {
			writeHashString(h, "missing")
			hashMissingTableSuggestions(h, store, ref)

			continue
		}

		writeHashString(h, "present")
		hashTableMeta(h, meta)
	}

	hashModelDigestSection(ctx, h, store, modelRefs, waitTimeout)
	hashRoutineDigestSection(ctx, h, store, routineRefs, waitTimeout)

	return h.Sum(nil)
}

func hashMissingTableSuggestions(h *hashBuf, store *catalog.Store, ref catalog.TableRef) {
	if store == nil || ref.Table == "" {
		return
	}

	writeHashString(h, store.SuggestTableName([]string{ref.Table}))
	if ref.Dataset != "" {
		writeHashString(h, store.SuggestTableName([]string{ref.Dataset, ref.Table}))
		if ref.Project != "" {
			writeHashString(h, store.SuggestTableName([]string{ref.Project, ref.Dataset, ref.Table}))
		}
	}
}

func hashModelDigestSection(
	ctx context.Context,
	h *hashBuf,
	store *catalog.Store,
	modelRefs []catalog.TableRef,
	waitTimeout time.Duration,
) {
	sortedModels := sortUniqueTableRefs(modelRefs)
	if len(sortedModels) == 0 {
		return
	}

	writeHashString(h, "models")
	writeHashInt64(h, int64(len(sortedModels)))

	for _, ref := range sortedModels {
		writeHashString(h, ref.NormalizedKey())

		meta, ok := lookupModelForSchemaDigest(ctx, store, ref, waitTimeout)
		if !ok || meta == nil {
			writeHashString(h, "missing")

			continue
		}

		writeHashString(h, "present")
		hashModelMeta(h, meta)
	}
}

func hashRoutineDigestSection(
	ctx context.Context,
	h *hashBuf,
	store *catalog.Store,
	routineRefs []catalog.TableRef,
	waitTimeout time.Duration,
) {
	sortedRoutines := sortUniqueTableRefs(routineRefs)
	if len(sortedRoutines) == 0 {
		return
	}

	writeHashString(h, "routines")
	writeHashInt64(h, int64(len(sortedRoutines)))

	for _, ref := range sortedRoutines {
		writeHashString(h, ref.NormalizedKey())

		meta, ok := lookupRoutineForSchemaDigest(ctx, store, ref, waitTimeout)
		if !ok || meta == nil {
			if store.IsRoutineNotFound(ref) {
				writeHashString(h, "not_found")
			} else {
				writeHashString(h, "missing")
			}

			continue
		}

		writeHashString(h, "present")
		hashRoutineMeta(h, meta)
	}
}

func lookupRoutineForSchemaDigest(
	ctx context.Context,
	store *catalog.Store,
	ref catalog.TableRef,
	waitTimeout time.Duration,
) (*catalog.RoutineMeta, bool) {
	if meta, ok := store.GetRoutine(ref); ok {
		return meta, true
	}

	if store.IsRoutineNotFound(ref) {
		return nil, false
	}

	if waitTimeout > 0 && ctx.Err() == nil {
		return store.WaitForRoutine(ctx, ref, waitTimeout)
	}

	return nil, false
}

func hashRoutineMeta(h *hashBuf, meta *catalog.RoutineMeta) {
	writeHashString(h, meta.Ref.NormalizedKey())
	writeHashString(h, meta.RoutineType)
	writeHashInt64(h, int64(len(meta.Args)))

	for _, arg := range meta.Args {
		writeHashString(h, arg.Name)
		writeHashBool(h, arg.IsTable)
		if arg.Type == nil {
			writeHashBool(h, false)

			continue
		}

		writeHashBool(h, true)
		hashColumns(h, []catalog.ColumnMeta{*arg.Type})
	}
}

func lookupModelForSchemaDigest(
	ctx context.Context,
	store *catalog.Store,
	ref catalog.TableRef,
	waitTimeout time.Duration,
) (*catalog.ModelMeta, bool) {
	if meta, ok := store.GetModel(ref); ok {
		return meta, true
	}

	if waitTimeout > 0 && ctx.Err() == nil {
		return store.WaitForModel(ctx, ref, waitTimeout)
	}

	return nil, false
}

func hashModelMeta(h *hashBuf, meta *catalog.ModelMeta) {
	writeHashString(h, meta.Ref.NormalizedKey())
	writeHashString(h, meta.ModelType)
	writeHashInt64(h, int64(meta.Components))
	hashColumns(h, meta.LabelColumns)
	hashColumns(h, meta.FeatureColumns)
}

func sortUniqueTableRefs(refs []catalog.TableRef) []catalog.TableRef {
	if len(refs) == 0 {
		return nil
	}

	seen := make(map[string]catalog.TableRef, len(refs))
	keys := make([]string, 0, len(refs))

	for _, ref := range refs {
		k := casePreservingTableKey(ref)
		if k == "" {
			continue
		}

		if _, exists := seen[k]; !exists {
			seen[k] = ref
			keys = append(keys, k)
		}
	}

	slices.Sort(keys)

	out := make([]catalog.TableRef, 0, len(keys))
	for _, k := range keys {
		out = append(out, seen[k])
	}

	return out
}

func lookupRefForSchemaDigest(
	ctx context.Context,
	store *catalog.Store,
	ref catalog.TableRef,
	waitTimeout time.Duration,
) (*catalog.TableMeta, bool) {
	if prefix, isWild := strings.CutSuffix(ref.Table, "*"); isWild {
		if meta, ok := store.MatchWildcardTable(ref.Project, ref.Dataset, prefix); ok {
			return meta, true
		}

		if waitTimeout > 0 && ctx.Err() == nil {
			return store.WaitForTable(ctx, ref, waitTimeout)
		}

		return nil, false
	}

	if meta, ok := store.BorrowTable(ref); ok {
		return meta, true
	}

	if waitTimeout > 0 && ctx.Err() == nil {
		return store.WaitForTable(ctx, ref, waitTimeout)
	}

	return nil, false
}

func hashTableMeta(h *hashBuf, meta *catalog.TableMeta) {
	writeHashString(h, casePreservingTableKey(meta.Ref))
	writeHashString(h, string(meta.Type))
	writeHashBool(h, meta.EffectiveRequirePartitionFilter())
	hashPartitionInfo(h, meta.EffectivePartitioning())
	hashClustering(h, meta.Clustering)
	hashColumns(h, meta.Schema)

	if meta.View != nil {
		writeHashBool(h, true)
		writeHashString(h, meta.View.Query)
		writeHashBool(h, meta.View.UseLegacySQL)
	} else {
		writeHashBool(h, false)
	}

	if meta.MaterializedView != nil {
		writeHashBool(h, true)
		writeHashString(h, meta.MaterializedView.Query)
	} else {
		writeHashBool(h, false)
	}

	if meta.ExternalDataConfig != nil {
		writeHashBool(h, true)
		writeHashString(h, meta.ExternalDataConfig.SourceFormat)
	} else {
		writeHashBool(h, false)
	}
}

func hashPartitionInfo(h *hashBuf, p *catalog.PartitionInfo) {
	if p == nil {
		writeHashBool(h, false)

		return
	}

	writeHashBool(h, true)
	writeHashString(h, string(p.Kind))
	writeHashString(h, p.Type)
	writeHashString(h, p.Field)
	writeHashBool(h, p.RequireFilter)

	if p.Range != nil {
		writeHashBool(h, true)
		writeHashInt64(h, int64(p.Range.Start))
		writeHashInt64(h, int64(p.Range.End))
		writeHashInt64(h, int64(p.Range.Interval))
	} else {
		writeHashBool(h, false)
	}
}

func hashClustering(h *hashBuf, c *catalog.ClusteringInfo) {
	if c == nil {
		writeHashInt64(h, 0)

		return
	}

	writeHashInt64(h, int64(len(c.Fields)))
	for _, f := range c.Fields {
		writeHashString(h, f)
	}
}

func hashColumns(h *hashBuf, cols []catalog.ColumnMeta) {
	writeHashInt64(h, int64(len(cols)))
	for i := range cols {
		col := &cols[i]
		writeHashString(h, col.Name)
		writeHashString(h, col.Type)
		writeHashString(h, string(col.EffectiveMode()))
		writeHashInt64(h, int64(col.MaxLength))
		writeHashInt64(h, int64(col.Precision))
		writeHashInt64(h, int64(col.Scale))
		writeHashInt64(h, int64(col.TimestampPrecision))

		if col.RangeElementType != nil {
			writeHashString(h, col.RangeElementType.Type)
		} else {
			writeHashString(h, "")
		}

		hashColumns(h, col.Fields)
	}
}

// CacheLookupResult describes the result of a LintCache stat or content lookup.
type CacheLookupResult struct {
	Hit         bool
	Diagnostics []Diagnostic
	NeedsTouch  bool
}

type lintCacheKey struct {
	pathKey    string
	configHash [32]byte
}

type pendingCacheWrite struct {
	key         lintCacheKey
	stat        FileStat
	contentHash [32]byte
	schemaHash  []byte
	tableRefs   []byte
	payload     []byte
	updatedAtNs int64
}

// pendingCacheTouch refreshes a row's access time and, with updateStat,
// re-keys its stat fast path to stat after the content was found unchanged.
type pendingCacheTouch struct {
	key          lintCacheKey
	contentHash  []byte
	stat         FileStat
	lastAccessNs int64
	updateStat   bool
}

type lintCacheRow struct {
	mtimeNs      int64
	fileSize     int64
	fileID       []byte
	statNs       int64
	contentHash  []byte
	schemaHash   []byte
	tableRefs    []byte
	payload      []byte
	lastAccessNs int64
}

// LintCache persists per-file lint diagnostics inside <cacheDir>/lint_cache.db
// using SQLite WAL mode and batched single-transaction writes on Flush/Close.
type LintCache struct {
	dir      string
	maxBytes int64

	mu      sync.Mutex
	db      *sql.DB
	closed  bool
	pending map[lintCacheKey]*pendingCacheWrite
	touches map[lintCacheKey]pendingCacheTouch
}

// OpenLintCache initializes a lazy LintCache backed by <cacheDir>/lint_cache.db.
// It never opens or creates lint_cache.db on disk until an entry is queried against
// an existing DB or flushed via Put/Flush.
func OpenLintCache(cacheDir string, maxMB int) (*LintCache, error) {
	cleaned := strings.TrimSpace(cacheDir)
	if cleaned == "" {
		return nil, errors.New("linter: empty cache directory")
	}

	var maxBytes int64
	if maxMB > 0 {
		maxBytes = int64(maxMB) << 20
	}

	return &LintCache{
		dir:      filepath.Clean(cleaned),
		maxBytes: maxBytes,
		pending:  make(map[lintCacheKey]*pendingCacheWrite),
		touches:  make(map[lintCacheKey]pendingCacheTouch),
	}, nil
}

// CleanLintCache removes lint_cache.db and its SQLite sidecar files (-wal, -shm, -journal)
// inside cacheDir while leaving catalog's cache.db untouched. Absent files return nil.
func CleanLintCache(cacheDir string) error {
	cleaned := strings.TrimSpace(cacheDir)
	if cleaned == "" {
		return nil
	}

	base := filepath.Join(filepath.Clean(cleaned), LintCacheFilename)
	for _, path := range []string{base, base + "-wal", base + "-shm", base + "-journal"} {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove %s: %w", path, err)
		}
	}

	return nil
}

// DBPath returns the full filesystem path to lint_cache.db.
func (c *LintCache) DBPath() string {
	return filepath.Join(c.dir, LintCacheFilename)
}

// GetByStat checks lint_cache.db using file stat metadata (mtime, size,
// ctime, inode and device) without reading file contents. It misses when the
// entry's stat was racy, that is observed within lintCacheRacyWindow of the
// file's mtime or ctime, so a same-size edit inside the timestamp granularity
// cannot be served from the cache; GetByContent then re-validates it.
func (c *LintCache) GetByStat(
	ctx context.Context,
	absPath string,
	configHash [32]byte,
	st FileStat,
	resolve bool,
	store *catalog.Store,
	waitTimeout time.Duration,
) CacheLookupResult {
	row, ok := c.lookupRow(ctx, absPath, configHash)
	if !ok {
		return CacheLookupResult{}
	}

	written := st
	written.ObservedNs = row.statNs
	if row.mtimeNs != st.MtimeNs || row.fileSize != st.Size || !bytes.Equal(row.fileID, st.fileID()) || written.racy() {
		return CacheLookupResult{}
	}

	diags, valid := c.validateAndDecodeRow(ctx, row, resolve, store, waitTimeout)
	if !valid {
		return CacheLookupResult{}
	}

	nowNs := time.Now().UnixNano()
	if nowNs-row.lastAccessNs > statTouchThrottleNs {
		c.queueTouch(lintCacheKey{pathKey: absPath, configHash: configHash}, row.contentHash, st, nowNs, false)
	}

	return CacheLookupResult{
		Hit:         true,
		Diagnostics: diags,
	}
}

// GetByContent checks lint_cache.db using SHA-256 over srcBytes, read after
// st was observed, as a fallback when the stat changed or was racy without
// the content changing. A hit re-keys the stat fast path to st.
func (c *LintCache) GetByContent(
	ctx context.Context,
	absPath string,
	configHash [32]byte,
	st FileStat,
	srcBytes []byte,
	resolve bool,
	store *catalog.Store,
	waitTimeout time.Duration,
) CacheLookupResult {
	row, ok := c.lookupRow(ctx, absPath, configHash)
	if !ok {
		return CacheLookupResult{}
	}

	sum := sha256.Sum256(srcBytes)
	if row.fileSize != int64(len(srcBytes)) || !bytes.Equal(sum[:], row.contentHash) {
		return CacheLookupResult{}
	}

	diags, valid := c.validateAndDecodeRow(ctx, row, resolve, store, waitTimeout)
	if !valid {
		return CacheLookupResult{}
	}

	c.queueTouch(lintCacheKey{pathKey: absPath, configHash: configHash}, row.contentHash, st, time.Now().UnixNano(), true)

	return CacheLookupResult{
		Hit:         true,
		Diagnostics: diags,
		NeedsTouch:  true,
	}
}

// Put compresses diagnostics in the caller goroutine and buffers a cache
// upsert for Flush. st must have been observed before the content hashed
// into contentHash was read.
func (c *LintCache) Put(
	absPath string,
	configHash [32]byte,
	st FileStat,
	contentHash [32]byte,
	schemaHash []byte,
	tableRefs []catalog.TableRef,
	diags []Diagnostic,
) error {
	return c.PutWithModels(absPath, configHash, st, contentHash, schemaHash, tableRefs, nil, diags)
}

type cacheRefsEnvelope struct {
	Tables   []catalog.TableRef `json:"tables,omitempty"`
	Models   []catalog.TableRef `json:"models,omitempty"`
	Routines []catalog.TableRef `json:"routines,omitempty"`
}

func encodeCacheRefs(tableRefs, modelRefs, routineRefs []catalog.TableRef) ([]byte, error) {
	sortedTables := sortUniqueTableRefs(tableRefs)
	sortedModels := sortUniqueTableRefs(modelRefs)
	sortedRoutines := sortUniqueTableRefs(routineRefs)
	if len(sortedModels) > 0 || len(sortedRoutines) > 0 {
		return json.Marshal(cacheRefsEnvelope{
			Tables:   sortedTables,
			Models:   sortedModels,
			Routines: sortedRoutines,
		})
	}

	if len(sortedTables) == 0 {
		return nil, nil
	}

	return json.Marshal(sortedTables)
}

func decodeCacheRefs(raw []byte) (tables, models, routines []catalog.TableRef, err error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, nil, nil, nil
	}

	if trimmed[0] == '{' {
		var env cacheRefsEnvelope
		if err := json.Unmarshal(trimmed, &env); err != nil {
			return nil, nil, nil, err
		}

		return env.Tables, env.Models, env.Routines, nil
	}

	if err := json.Unmarshal(trimmed, &tables); err != nil {
		return nil, nil, nil, err
	}

	return tables, nil, nil, nil
}

// PutWithModels is Put with optional BigQuery ML model references tracked
// alongside tableRefs for schema-digest invalidation.
func (c *LintCache) PutWithModels(
	absPath string,
	configHash [32]byte,
	st FileStat,
	contentHash [32]byte,
	schemaHash []byte,
	tableRefs []catalog.TableRef,
	modelRefs []catalog.TableRef,
	diags []Diagnostic,
) error {
	return c.PutWithCatalog(absPath, configHash, st, contentHash, schemaHash, tableRefs, modelRefs, nil, diags)
}

// PutWithCatalog is Put with optional BigQuery ML model and stored procedure
// references tracked alongside tableRefs for schema-digest invalidation.
func (c *LintCache) PutWithCatalog(
	absPath string,
	configHash [32]byte,
	st FileStat,
	contentHash [32]byte,
	schemaHash []byte,
	tableRefs []catalog.TableRef,
	modelRefs []catalog.TableRef,
	routineRefs []catalog.TableRef,
	diags []Diagnostic,
) error {
	if c == nil {
		return nil
	}

	if diags == nil {
		diags = []Diagnostic{}
	}

	rawDiags, err := json.Marshal(diags)
	if err != nil {
		return fmt.Errorf("marshal lint cache diagnostics: %w", err)
	}

	compressed, err := compressCachePayload(rawDiags)
	if err != nil {
		return err
	}

	encodedRefs, err := encodeCacheRefs(tableRefs, modelRefs, routineRefs)
	if err != nil {
		return fmt.Errorf("marshal lint cache table refs: %w", err)
	}

	sh := bytes.Clone(schemaHash)
	if sh == nil {
		sh = []byte{}
	}

	key := lintCacheKey{pathKey: absPath, configHash: configHash}
	entry := &pendingCacheWrite{
		key:         key,
		stat:        st,
		contentHash: contentHash,
		schemaHash:  sh,
		tableRefs:   encodedRefs,
		payload:     compressed,
		updatedAtNs: time.Now().UnixNano(),
	}

	c.mu.Lock()
	if !c.closed {
		c.pending[key] = entry
		delete(c.touches, key)
	}
	c.mu.Unlock()

	return nil
}

// Flush writes all buffered upserts and touches in a single BEGIN IMMEDIATE WAL transaction.
func (c *LintCache) Flush(ctx context.Context) error {
	if c == nil {
		return nil
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.closed || (len(c.pending) == 0 && len(c.touches) == 0) {
		return nil
	}

	pending := c.pending
	touches := c.touches
	c.pending = make(map[lintCacheKey]*pendingCacheWrite)
	c.touches = make(map[lintCacheKey]pendingCacheTouch)

	create := len(pending) > 0
	if err := c.flushLocked(ctx, pending, touches, create); err != nil {
		if isCorruptLintCacheErr(err) {
			c.resetDBLocked()
			removeLintCacheFiles(c.DBPath())

			if create {
				return c.flushLocked(ctx, pending, touches, true)
			}

			return nil
		}

		return err
	}

	return nil
}

// Close flushes pending writes and closes the underlying SQLite connection.
func (c *LintCache) Close() error {
	if c == nil {
		return nil
	}

	flushErr := c.Flush(context.Background())

	c.mu.Lock()
	c.closed = true
	closeErr := c.closeDBLocked()
	c.mu.Unlock()

	return errors.Join(flushErr, closeErr)
}

func (c *LintCache) lookupRow(ctx context.Context, absPath string, configHash [32]byte) (lintCacheRow, bool) {
	if c == nil || absPath == "" {
		return lintCacheRow{}, false
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.closed {
		return lintCacheRow{}, false
	}

	if err := c.ensureDBLocked(false); err != nil {
		return lintCacheRow{}, false
	}

	qCtx, cancel := context.WithTimeout(ctx, lintCacheOpTimeout)
	defer cancel()

	var row lintCacheRow
	err := c.db.QueryRowContext(qCtx, lintCacheGetSQL, absPath, configHash[:]).Scan(
		&row.mtimeNs,
		&row.fileSize,
		&row.fileID,
		&row.statNs,
		&row.contentHash,
		&row.schemaHash,
		&row.tableRefs,
		&row.payload,
		&row.lastAccessNs,
	)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) && isCorruptLintCacheErr(err) {
			c.resetDBLocked()
			removeLintCacheFiles(c.DBPath())
		}

		return lintCacheRow{}, false
	}

	return row, true
}

func (c *LintCache) validateAndDecodeRow(
	ctx context.Context,
	row lintCacheRow,
	resolve bool,
	store *catalog.Store,
	waitTimeout time.Duration,
) ([]Diagnostic, bool) {
	if !resolve {
		if len(row.schemaHash) != 0 {
			return nil, false
		}
	} else {
		refs, modelRefs, routineRefs, err := decodeCacheRefs(row.tableRefs)
		if err != nil {
			return nil, false
		}

		curSchema := ComputeSchemaDigestWithCatalog(ctx, store, true, refs, modelRefs, routineRefs, waitTimeout)
		if !bytes.Equal(curSchema, row.schemaHash) {
			return nil, false
		}
	}

	raw, err := decompressCachePayload(row.payload)
	if err != nil {
		return nil, false
	}

	var diags []Diagnostic
	if err := json.Unmarshal(raw, &diags); err != nil {
		return nil, false
	}

	return diags, true
}

func (c *LintCache) queueTouch(key lintCacheKey, contentHash []byte, st FileStat, lastAccessNs int64, updateStat bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if _, hasPending := c.pending[key]; c.closed || hasPending {
		return
	}

	touch := pendingCacheTouch{
		key:          key,
		contentHash:  contentHash,
		stat:         st,
		lastAccessNs: lastAccessNs,
		updateStat:   updateStat,
	}
	// An access-only touch must not drop a queued stat update for the same
	// content.
	if prev, ok := c.touches[key]; ok && prev.updateStat && !updateStat && bytes.Equal(prev.contentHash, contentHash) {
		prev.lastAccessNs = max(prev.lastAccessNs, lastAccessNs)
		touch = prev
	}
	c.touches[key] = touch
}

func (c *LintCache) flushLocked(
	ctx context.Context,
	pending map[lintCacheKey]*pendingCacheWrite,
	touches map[lintCacheKey]pendingCacheTouch,
	create bool,
) error {
	if err := c.ensureDBLocked(create); err != nil {
		if errors.Is(err, errLintCacheNotCreated) {
			return nil
		}

		return err
	}

	opCtx, cancel := context.WithTimeout(ctx, lintCacheOpTimeout)
	defer cancel()

	if _, err := c.db.ExecContext(opCtx, "BEGIN IMMEDIATE"); err != nil {
		return fmt.Errorf("begin lint cache flush: %w", err)
	}

	committed := false
	defer func() {
		if !committed {
			_, _ = c.db.ExecContext(context.Background(), "ROLLBACK")
		}
	}()

	if err := c.execPendingUpsertsLocked(opCtx, pending); err != nil {
		return err
	}

	if err := c.execPendingTouchesLocked(opCtx, touches); err != nil {
		return err
	}

	evicted := false
	if c.maxBytes > 0 && len(pending) > 0 {
		var err error
		evicted, err = c.enforceSizeLimitLocked(opCtx)
		if err != nil {
			return err
		}
	}

	if _, err := c.db.ExecContext(opCtx, "COMMIT"); err != nil {
		return fmt.Errorf("commit lint cache flush: %w", err)
	}

	committed = true

	if evicted {
		_, _ = c.db.ExecContext(opCtx, "PRAGMA incremental_vacuum")
		_, _ = c.db.ExecContext(opCtx, "PRAGMA wal_checkpoint(TRUNCATE)")
	}

	return nil
}

func (c *LintCache) execPendingUpsertsLocked(ctx context.Context, pending map[lintCacheKey]*pendingCacheWrite) error {
	if len(pending) == 0 {
		return nil
	}

	stmt, err := c.db.PrepareContext(ctx, lintCacheUpsertSQL)
	if err != nil {
		return fmt.Errorf("prepare lint cache upsert: %w", err)
	}
	defer func() { _ = stmt.Close() }()

	for _, item := range pending {
		_, err := stmt.ExecContext(
			ctx,
			item.key.pathKey,
			item.key.configHash[:],
			item.stat.MtimeNs,
			item.stat.Size,
			item.stat.fileID(),
			item.stat.ObservedNs,
			item.contentHash[:],
			item.schemaHash,
			item.tableRefs,
			item.payload,
			item.updatedAtNs,
			item.updatedAtNs,
		)
		if err != nil {
			return fmt.Errorf("upsert lint cache entry: %w", err)
		}
	}

	return nil
}

func (c *LintCache) execPendingTouchesLocked(ctx context.Context, touches map[lintCacheKey]pendingCacheTouch) error {
	if len(touches) == 0 {
		return nil
	}

	for _, item := range touches {
		var err error
		if item.updateStat {
			_, err = c.db.ExecContext(ctx, lintCacheTouchStatSQL,
				item.stat.MtimeNs, item.stat.fileID(), item.stat.ObservedNs, item.lastAccessNs,
				item.key.pathKey, item.key.configHash[:], item.contentHash, item.stat.Size)
		} else {
			_, err = c.db.ExecContext(ctx, lintCacheTouchAccessSQL,
				item.lastAccessNs, item.key.pathKey, item.key.configHash[:], item.contentHash)
		}

		if err != nil {
			return fmt.Errorf("touch lint cache entry: %w", err)
		}
	}

	return nil
}

// enforceSizeLimitLocked evicts least recently used entries once the pages
// in use exceed maxBytes, down to evictLowWaterPercent of it, so the next
// flushes have headroom instead of evicting again. Free pages do not count:
// Flush returns them to the filesystem with incremental_vacuum.
func (c *LintCache) enforceSizeLimitLocked(ctx context.Context) (bool, error) {
	used, err := querySQLiteUsedBytes(ctx, c.db)
	if err != nil || used <= c.maxBytes {
		return false, err
	}

	lowWater := c.maxBytes * evictLowWaterPercent / 100
	evicted := false

	for {
		batch, err := selectOldestLintCacheEntries(ctx, c.db, evictBatchSize)
		if err != nil || len(batch) == 0 {
			return evicted, err
		}

		for _, victim := range batch {
			if _, err = c.db.ExecContext(
				ctx,
				"DELETE FROM lint_file_cache WHERE path_key = ? AND config_hash = ?",
				victim.pathKey,
				victim.configHash,
			); err != nil {
				return evicted, fmt.Errorf("evict lint cache entry: %w", err)
			}

			evicted = true

			if used, err = querySQLiteUsedBytes(ctx, c.db); err != nil || used <= lowWater {
				return evicted, err
			}
		}
	}
}

type lruVictim struct {
	pathKey    string
	configHash []byte
}

// querySQLiteUsedBytes returns the bytes of the database pages holding data,
// excluding pages on the freelist.
func querySQLiteUsedBytes(ctx context.Context, db *sql.DB) (int64, error) {
	var pageCount, freePages, pageSize int64
	if err := db.QueryRowContext(ctx, "PRAGMA page_count").Scan(&pageCount); err != nil {
		return 0, fmt.Errorf("query page_count: %w", err)
	}

	if err := db.QueryRowContext(ctx, "PRAGMA freelist_count").Scan(&freePages); err != nil {
		return 0, fmt.Errorf("query freelist_count: %w", err)
	}

	if err := db.QueryRowContext(ctx, "PRAGMA page_size").Scan(&pageSize); err != nil {
		return 0, fmt.Errorf("query page_size: %w", err)
	}

	return (pageCount - freePages) * pageSize, nil
}

func selectOldestLintCacheEntries(ctx context.Context, db *sql.DB, limit int) ([]lruVictim, error) {
	rows, err := db.QueryContext(
		ctx,
		`SELECT path_key, config_hash
		   FROM lint_file_cache
		  ORDER BY last_access_ns ASC, path_key ASC
		  LIMIT ?`,
		limit,
	)
	if err != nil {
		return nil, fmt.Errorf("select oldest lint cache entries: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []lruVictim
	for rows.Next() {
		var v lruVictim
		if scanErr := rows.Scan(&v.pathKey, &v.configHash); scanErr != nil {
			return nil, fmt.Errorf("scan oldest lint cache entry: %w", scanErr)
		}

		out = append(out, v)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate oldest lint cache entries: %w", err)
	}

	return out, nil
}

func (c *LintCache) ensureDBLocked(create bool) error {
	if c.closed {
		return errLintCacheClosed
	}

	if c.db != nil {
		return nil
	}

	dbPath := c.DBPath()
	if !create {
		if _, err := os.Stat(dbPath); os.IsNotExist(err) {
			return errLintCacheNotCreated
		}
	}

	db, err := c.openAndInitSQLite(dbPath, create)
	if err == nil {
		c.db = db

		return nil
	}

	if !isCorruptLintCacheErr(err) {
		return err
	}

	removeLintCacheFiles(dbPath)
	if !create {
		return errLintCacheNotCreated
	}

	db, retryErr := c.openAndInitSQLite(dbPath, true)
	if retryErr != nil {
		return retryErr
	}

	c.db = db

	return nil
}

func (c *LintCache) openAndInitSQLite(dbPath string, create bool) (*sql.DB, error) {
	if create {
		if mkErr := os.MkdirAll(c.dir, lintCacheDirPerm); mkErr != nil {
			return nil, fmt.Errorf("create lint cache dir: %w", mkErr)
		}
	}

	if create {
		if f, openErr := os.OpenFile(filepath.Clean(dbPath), os.O_CREATE|os.O_EXCL|os.O_WRONLY, lintCacheFilePerm); openErr == nil {
			_ = f.Close()
		}
	}

	db, err := sql.Open(lintCacheDriver, lintCacheDSN(dbPath))
	if err != nil {
		return nil, fmt.Errorf("open lint cache sqlite: %w", err)
	}

	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0)

	ctx, cancel := context.WithTimeout(context.Background(), lintCacheOpTimeout)
	defer cancel()

	if _, err = db.ExecContext(ctx, lintCacheSchemaSQL); err != nil {
		_ = db.Close()

		return nil, fmt.Errorf("init lint cache schema: %w", err)
	}

	if _, err = db.ExecContext(ctx, lintCacheProbeSQL); err != nil {
		_ = db.Close()

		return nil, fmt.Errorf("probe lint cache schema: %w", err)
	}

	migrateAutoVacuum(ctx, db)

	return db, nil
}

// migrateAutoVacuum rebuilds a lint cache created without incremental
// auto_vacuum, which the DSN can only set before page 1 exists. Without it
// evicted pages stay in the file for good. A failed VACUUM (for example
// while another process holds the database) leaves the cache usable and is
// retried on the next open.
func migrateAutoVacuum(ctx context.Context, db *sql.DB) {
	var mode int
	if err := db.QueryRowContext(ctx, "PRAGMA auto_vacuum").Scan(&mode); err != nil || mode == sqliteAutoVacuumIncremental {
		return
	}

	_, _ = db.ExecContext(ctx, "VACUUM")
}

func (c *LintCache) resetDBLocked() {
	_ = c.closeDBLocked()
}

func (c *LintCache) closeDBLocked() error {
	if c.db != nil {
		err := c.db.Close()
		c.db = nil

		return err
	}

	return nil
}

func lintCacheDSN(dbPath string) string {
	absPath, err := filepath.Abs(dbPath)
	if err != nil {
		absPath = filepath.Clean(dbPath)
	}

	slashPath := filepath.ToSlash(absPath)
	if !strings.HasPrefix(slashPath, "/") {
		slashPath = "/" + slashPath
	}

	escaped := (&url.URL{Path: slashPath}).EscapedPath()

	return "file://" + escaped +
		"?_busy_timeout=5000" +
		"&_auto_vacuum=INCREMENTAL" +
		"&_journal_mode=WAL" +
		"&_synchronous=NORMAL" +
		"&_foreign_keys=OFF" +
		"&_defensive=1" +
		"&_pragma=temp_store(MEMORY)"
}

func compressCachePayload(raw []byte) ([]byte, error) {
	var buf bytes.Buffer
	gw, err := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
	if err != nil {
		return nil, fmt.Errorf("create gzip writer: %w", err)
	}

	if _, err := gw.Write(raw); err != nil {
		_ = gw.Close()

		return nil, fmt.Errorf("write gzip payload: %w", err)
	}

	if err := gw.Close(); err != nil {
		return nil, fmt.Errorf("close gzip payload: %w", err)
	}

	return buf.Bytes(), nil
}

func decompressCachePayload(blob []byte) ([]byte, error) {
	if len(blob) >= 2 && blob[0] == gzipMagicByte0 && blob[1] == gzipMagicByte1 {
		gr, err := gzip.NewReader(bytes.NewReader(blob))
		if err != nil {
			return nil, fmt.Errorf("open gzip payload: %w", err)
		}
		defer func() { _ = gr.Close() }()

		out, err := io.ReadAll(io.LimitReader(gr, maxLintCachePayloadBytes+1))
		if err != nil {
			return nil, fmt.Errorf("read gzip payload: %w", err)
		}

		if len(out) > maxLintCachePayloadBytes {
			return nil, fmt.Errorf("gzip payload exceeds %d bytes", maxLintCachePayloadBytes)
		}

		return out, nil
	}

	return blob, nil
}

func isCorruptLintCacheErr(err error) bool {
	if err == nil {
		return false
	}

	msg := strings.ToLower(err.Error())

	return strings.Contains(msg, "not a database") ||
		strings.Contains(msg, "malformed") ||
		strings.Contains(msg, "corrupt") ||
		strings.Contains(msg, "unsupported file format") ||
		strings.Contains(msg, "no such column") ||
		strings.Contains(msg, "no such table")
}

func removeLintCacheFiles(dbPath string) {
	_ = os.Remove(dbPath)
	_ = os.Remove(dbPath + "-wal")
	_ = os.Remove(dbPath + "-shm")
	_ = os.Remove(dbPath + "-journal")
}

// StmtArenaEntry holds the cached immutable FlatAST or parse error for a single statement.
type StmtArenaEntry struct {
	FlatAST      *sqlir.FlatAST
	ParseErr     error
	ParseErrLine int
	ParseErrCol  int
	ParseErrMsg  string
}

type stmtArenaShard struct {
	mu      sync.RWMutex
	entries map[[32]byte]StmtArenaEntry
}

// StmtArenaCache deduplicates parsed FlatAST arenas and parse errors across files
// in a single run using 64 lock-sharded maps keyed by statement SHA-256.
type StmtArenaCache struct {
	shards      [numStmtArenaShards]stmtArenaShard
	maxPerShard int
}

// NewStmtArenaCache creates a 64-shard statement arena deduplication cache.
// When maxPerShard <= 0, each shard defaults to 4096 entries.
func NewStmtArenaCache(maxPerShard ...int) *StmtArenaCache {
	limit := defaultMaxStmtsPerShard
	if len(maxPerShard) > 0 && maxPerShard[0] > 0 {
		limit = maxPerShard[0]
	}

	c := &StmtArenaCache{maxPerShard: limit}
	for i := range c.shards {
		c.shards[i].entries = make(map[[32]byte]StmtArenaEntry)
	}

	return c
}

// StmtCacheKey computes the SHA-256 lookup key for stmtSQL under parser option key optsKey.
func StmtCacheKey(stmtSQL, optsKey string) [32]byte {
	if optsKey == "" {
		optsKey = "default"
	}

	kh := acquireStmtKeyHasher()
	defer releaseStmtKeyHasher(kh)

	for s := optsKey; len(s) > 0; {
		n := copy(kh.buf[:], s)
		_, _ = kh.h.Write(kh.buf[:n])
		s = s[n:]
	}

	kh.writeByte(0)

	for s := stmtSQL; len(s) > 0; {
		n := copy(kh.buf[:], s)
		_, _ = kh.h.Write(kh.buf[:n])
		s = s[n:]
	}

	return kh.sum()
}

// Get returns a cached statement entry if present.
func (c *StmtArenaCache) Get(key [32]byte) (StmtArenaEntry, bool) {
	if c == nil {
		return StmtArenaEntry{}, false
	}

	shard := &c.shards[key[0]&(numStmtArenaShards-1)]
	shard.mu.RLock()
	entry, ok := shard.entries[key]
	shard.mu.RUnlock()

	return entry, ok
}

// Put stores a parsed FlatAST or parse error entry in the shard for key.
func (c *StmtArenaCache) Put(key [32]byte, entry StmtArenaEntry) {
	if c == nil {
		return
	}

	shard := &c.shards[key[0]&(numStmtArenaShards-1)]
	shard.mu.Lock()

	if _, exists := shard.entries[key]; !exists && c.maxPerShard > 0 && len(shard.entries) >= c.maxPerShard {
		for k := range shard.entries {
			delete(shard.entries, k)

			break
		}
	}

	shard.entries[key] = entry
	shard.mu.Unlock()
}

// hashBuf accumulates digest input in memory and hashes it once in Sum.
// Writing through hash.Hash made every small integer and string write
// heap-allocate its scratch buffer, because the buffer escaped through the
// interface; the bytes, and so the digests, are unchanged.
type hashBuf struct {
	b []byte
}

func (w *hashBuf) Write(p []byte) (int, error) {
	w.b = append(w.b, p...)

	return len(p), nil
}

// Sum returns the SHA-256 of everything written, like hash.Hash.Sum(nil).
func (w *hashBuf) Sum(_ []byte) []byte {
	sum := sha256.Sum256(w.b)

	return sum[:]
}

func writeHashString(h *hashBuf, s string) {
	writeHashInt64(h, int64(len(s)))
	h.b = append(h.b, s...)
}

func writeHashBool(h *hashBuf, v bool) {
	if v {
		h.b = append(h.b, 1)

		return
	}

	h.b = append(h.b, 0)
}

func writeHashInt64(h *hashBuf, v int64) {
	h.b = binary.LittleEndian.AppendUint64(h.b, uint64(v)) //nolint:gosec // two's-complement bits, as binary.Encode wrote
}

func writeHashUint64(h *hashBuf, v uint64) {
	h.b = binary.LittleEndian.AppendUint64(h.b, v)
}

func writeHashJSON(h *hashBuf, v any) {
	if v == nil {
		writeHashString(h, "nil")

		return
	}

	b, err := json.Marshal(v)
	if err != nil {
		writeHashString(h, "marshal_err")

		return
	}

	writeHashInt64(h, int64(len(b)))
	_, _ = h.Write(b)
}
