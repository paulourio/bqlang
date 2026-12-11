package catalog

import (
	"maps"
	"slices"
	"strings"
	"time"
)

// SearchObjectKind identifies the catalog object kind represented by a SearchHit.
type SearchObjectKind string

// Supported SearchObjectKind values.
const (
	SearchKindProject    SearchObjectKind = "project"
	SearchKindDataset    SearchObjectKind = "dataset"
	SearchKindTable      SearchObjectKind = "table"
	SearchKindShardGroup SearchObjectKind = "shard_group"
	SearchKindRoutine    SearchObjectKind = "routine"
	SearchKindModel      SearchObjectKind = "model"
)

// SearchSource identifies which storage or API layer produced a SearchHit.
type SearchSource string

// Supported SearchSource values.
const (
	SearchSourceMemory            SearchSource = "memory"
	SearchSourceDiskCache         SearchSource = "cache_db"
	SearchSourceBigQueryList      SearchSource = "bigquery_list"
	SearchSourceInformationSchema SearchSource = "information_schema"
)

// SearchPhase identifies the delivery stage of a SearchUpdate.
type SearchPhase string

// Supported SearchPhase values.
const (
	SearchPhaseLocal  SearchPhase = "local"
	SearchPhaseRemote SearchPhase = "remote"
	SearchPhaseDone   SearchPhase = "done"
)

// ProjectSummary holds lightweight metadata returned by projects.list.
type ProjectSummary struct {
	ID           string `json:"id"`
	FriendlyName string `json:"friendlyName,omitempty"`
}

// DatasetSummary holds lightweight metadata returned by datasets.list.
type DatasetSummary struct {
	Ref          DatasetRef        `json:"datasetReference"`
	FriendlyName string            `json:"friendlyName,omitempty"`
	Location     string            `json:"location,omitempty"`
	Type         string            `json:"type,omitempty"` // DEFAULT, LINKED, EXTERNAL, BIGLAKE_ICEBERG, etc.
	Labels       map[string]string `json:"labels,omitempty"`
	CreationTime time.Time         `json:"creationTime,omitzero"`
	ModifiedTime time.Time         `json:"modifiedTime,omitzero"`
}

// DatasetListPage holds the normalized result of a datasets.list call,
// including any unreachable regions reported by BigQuery during partial outages.
type DatasetListPage struct {
	Datasets    []DatasetSummary
	Unreachable []string
	ETag        string
	Truncated   bool
}

// SearchHit represents a single project, dataset, table, shard group, routine,
// or model matched by Store.SearchCached or Store.Search.
//
// CreationTime and ModifiedTime are the object's times as far as the cache
// knows them; zero means unknown. Hits built from memory always carry the
// times at hand. Times stored only in cache.db are filled when the request's
// SearchPredicate.Window is set, so unwindowed searches pay nothing for them.
// A shard group carries the times of its newest shard.
type SearchHit struct {
	Kind         SearchObjectKind  `json:"kind"`
	Project      string            `json:"project"`
	Dataset      string            `json:"dataset,omitempty"`
	Name         string            `json:"name"`
	NewestShard  string            `json:"newestShard,omitempty"` // concrete latest YYYYMMDD table for shard_group
	TableType    TableType         `json:"tableType,omitempty"`
	RoutineType  string            `json:"routineType,omitempty"`
	ModelType    string            `json:"modelType,omitempty"`
	FriendlyName string            `json:"friendlyName,omitempty"`
	Location     string            `json:"location,omitempty"`
	Labels       map[string]string `json:"labels,omitempty"`
	ShardCount   int               `json:"shardCount,omitempty"`
	Stale        bool              `json:"stale,omitempty"`
	Source       SearchSource      `json:"source"`
	CreationTime time.Time         `json:"creationTime,omitzero"`
	ModifiedTime time.Time         `json:"modifiedTime,omitzero"`
}

// IndexScope targets one project, one dataset, or the full catalog (empty fields)
// for explicit prefetching or refresh.
type IndexScope struct {
	Project string
	Dataset string
	Force   bool // bypass freshness check (used for explicit user refresh)
}

const (
	defaultMaxIndexedProjects       = 250
	defaultIndexRetentionTTL        = 30 * 24 * time.Hour
	defaultHotRefreshTTL            = 1 * time.Hour
	defaultWarmRefreshTTL           = 24 * time.Hour
	defaultColdRefreshTTL           = 7 * 24 * time.Hour
	defaultStaticRefreshTTL         = 7 * 24 * time.Hour
	defaultBulkRefreshThreshold     = 8
	defaultInfoSchemaMaxPerDataset  = 10_000
	defaultInfoSchemaMaxTotalRows   = 50_000
	defaultInfoSchemaMaxBytesBilled = 100 << 20 // 100 MiB
	defaultIndexMaxConcurrency      = 2
	defaultIndexMaxRequestsPerSec   = 3.0
)

// IndexConfig controls cross-project catalog index retention, scope caps,
// adaptive refresh cadences, and optional regional INFORMATION_SCHEMA loading.
type IndexConfig struct {
	Enabled                  bool              // default false (opt-in on coordinator Store only)
	BillingProject           string            // billing project for INFORMATION_SCHEMA jobs
	Location                 string            // optional region filter (e.g. "US"); empty indexes all dataset locations
	PriorityProjects         []string          // pinned/billing/starred projects indexed first
	PriorityDatasets         []DatasetRef      // starred datasets treated as hot
	IncludeProjects          []string          // optional glob allowlist (e.g. "corp-prod-*")
	ExcludeProjects          []string          // optional glob denylist (e.g. "*-dev")
	MaxIndexedProjects       int               // default 250 when <= 0 and UnlimitedProjects is false
	UnlimitedProjects        bool              // true disables the MaxIndexedProjects cap
	RetentionTTL             time.Duration     // disk retention for SWR search index (default 30d)
	HotRefreshTTL            time.Duration     // base refresh cadence for hot dynamic targets (default 1h)
	WarmRefreshTTL           time.Duration     // base refresh cadence for warm dynamic targets (default 24h)
	ColdRefreshTTL           time.Duration     // refresh cadence for cold targets (default 7d)
	StaticRefreshTTL         time.Duration     // backoff cap for stable/distribution targets (default 7d)
	UseInformationSchema     bool              // default false (opt-in; Phase 4)
	BulkRefreshThreshold     int               // min stale datasets in (project, location) for IS (default 8)
	InfoSchemaMaxPerDataset  int               // QUALIFY per-dataset cap (default 10_000)
	InfoSchemaMaxTotalRows   int               // outer LIMIT cap per (project, location) (default 50_000)
	InfoSchemaMaxBytesBilled int64             // maximumBytesBilled safety cap (default 100 MiB)
	InfoSchemaLabels         map[string]string // optional BigQuery job labels
	InfoSchemaLocations      []string          // locations for INFORMATION_SCHEMA.COLUMNS queries; empty: each dataset's own location
	MaxConcurrency           int               // background .list workers (default 2)
	MaxRequestsPerSecond     float64           // background .list token-bucket rate (default 3.0)
}

// DefaultIndexConfig returns the library-default IndexConfig with background
// indexing and INFORMATION_SCHEMA disabled, a 30-day SWR retention window, and
// a 250-project default scope cap.
func DefaultIndexConfig() IndexConfig {
	return IndexConfig{
		Enabled:                  false,
		MaxIndexedProjects:       defaultMaxIndexedProjects,
		RetentionTTL:             defaultIndexRetentionTTL,
		HotRefreshTTL:            defaultHotRefreshTTL,
		WarmRefreshTTL:           defaultWarmRefreshTTL,
		ColdRefreshTTL:           defaultColdRefreshTTL,
		StaticRefreshTTL:         defaultStaticRefreshTTL,
		UseInformationSchema:     false,
		BulkRefreshThreshold:     defaultBulkRefreshThreshold,
		InfoSchemaMaxPerDataset:  defaultInfoSchemaMaxPerDataset,
		InfoSchemaMaxTotalRows:   defaultInfoSchemaMaxTotalRows,
		InfoSchemaMaxBytesBilled: defaultInfoSchemaMaxBytesBilled,
		MaxConcurrency:           defaultIndexMaxConcurrency,
		MaxRequestsPerSecond:     defaultIndexMaxRequestsPerSec,
	}
}

func normalizeIndexConfig(cfg IndexConfig) IndexConfig {
	out := cfg
	out.PriorityProjects = slices.Clone(cfg.PriorityProjects)
	out.PriorityDatasets = slices.Clone(cfg.PriorityDatasets)
	out.IncludeProjects = slices.Clone(cfg.IncludeProjects)
	out.ExcludeProjects = slices.Clone(cfg.ExcludeProjects)
	out.InfoSchemaLocations = slices.Clone(cfg.InfoSchemaLocations)
	if cfg.InfoSchemaLabels != nil {
		out.InfoSchemaLabels = maps.Clone(cfg.InfoSchemaLabels)
	}

	if !out.UnlimitedProjects && out.MaxIndexedProjects <= 0 {
		out.MaxIndexedProjects = defaultMaxIndexedProjects
	}

	if out.RetentionTTL <= 0 {
		out.RetentionTTL = defaultIndexRetentionTTL
	}

	if out.HotRefreshTTL <= 0 {
		out.HotRefreshTTL = defaultHotRefreshTTL
	}

	if out.WarmRefreshTTL <= 0 {
		out.WarmRefreshTTL = defaultWarmRefreshTTL
	}

	if out.ColdRefreshTTL <= 0 {
		out.ColdRefreshTTL = defaultColdRefreshTTL
	}

	if out.StaticRefreshTTL <= 0 {
		out.StaticRefreshTTL = defaultStaticRefreshTTL
	}

	if out.BulkRefreshThreshold <= 0 {
		out.BulkRefreshThreshold = defaultBulkRefreshThreshold
	}

	if out.InfoSchemaMaxPerDataset <= 0 {
		out.InfoSchemaMaxPerDataset = defaultInfoSchemaMaxPerDataset
	}

	if out.InfoSchemaMaxTotalRows <= 0 {
		out.InfoSchemaMaxTotalRows = defaultInfoSchemaMaxTotalRows
	}

	if out.InfoSchemaMaxBytesBilled <= 0 {
		out.InfoSchemaMaxBytesBilled = defaultInfoSchemaMaxBytesBilled
	}

	if out.MaxConcurrency <= 0 {
		out.MaxConcurrency = defaultIndexMaxConcurrency
	}

	if out.MaxRequestsPerSecond <= 0 {
		out.MaxRequestsPerSecond = defaultIndexMaxRequestsPerSec
	}

	return out
}

// IndexCoverage summarizes how many catalog objects are known, indexed, or
// blocked in the local index.
type IndexCoverage struct {
	KnownProjects   int `json:"knownProjects"`
	IndexedProjects int `json:"indexedProjects"`
	BlockedProjects int `json:"blockedProjects"` // VPC-SC, 403, or ExcludeProjects
	KnownDatasets   int `json:"knownDatasets"`
	IndexedDatasets int `json:"indexedDatasets"`
	IndexedTables   int `json:"indexedTables"`
}

// CatalogIndexStatus describes the current state of the background catalog indexer.
//
//nolint:revive // Public API name CatalogIndexStatus is part of the catalog search specification.
type CatalogIndexStatus struct {
	Enabled         bool          `json:"enabled"`
	Running         bool          `json:"running"`
	LeaseHeld       bool          `json:"leaseHeld"`
	Stage           string        `json:"stage,omitempty"`
	ActiveSource    SearchSource  `json:"activeSource"`
	Coverage        IndexCoverage `json:"coverage"`
	LastFullIndexAt time.Time     `json:"lastFullIndexAt,omitzero"`
	RateLimited     bool          `json:"rateLimited,omitempty"`
	// LastError is the newest failure that is not a scope refusal (no
	// access to one project or dataset, one gone since it was listed, a
	// query past its byte cap): those are skipped and only logged. A
	// later successful request or ResetIndexState clears it.
	LastError string `json:"lastError,omitempty"`
	// LastErrorScope names what LastError's request read, such as
	// "tables of p.ds".
	LastErrorScope string    `json:"lastErrorScope,omitempty"`
	LastErrorAt    time.Time `json:"lastErrorAt,omitzero"`
	// ObjectTimes reports Store.RefreshObjectTimes, which runs apart from
	// the background index.
	ObjectTimes ObjectTimesStatus `json:"objectTimes"`
}

// ObjectTimesStatus reports the progress of Store.RefreshObjectTimes.
type ObjectTimesStatus struct {
	Running    bool      `json:"running,omitempty"`
	PairsDone  int       `json:"pairsDone,omitempty"`  // (project, location) pairs finished in the current or last run
	PairsTotal int       `json:"pairsTotal,omitempty"` // pairs the current or last run set out to refresh
	LastRunAt  time.Time `json:"lastRunAt,omitzero"`   // when the last run ended
	// CopyError is the last failure of the PARTITIONS copy query,
	// refusals included: a copy that cannot be read is a setting to fix.
	// A successful copy query clears it.
	CopyError   string    `json:"copyError,omitempty"`
	CopyErrorAt time.Time `json:"copyErrorAt,omitzero"`
}

// TextFilter matches a string case-insensitively: every Must substring must
// appear, and no MustNot substring may appear. Zero value matches everything.
type TextFilter struct {
	Must    []string
	MustNot []string
}

// Empty reports whether the filter has no positive or negative terms.
func (f TextFilter) Empty() bool { return len(f.Must) == 0 && len(f.MustNot) == 0 }

func (f TextFilter) hasEffectiveTerm() bool {
	for _, s := range f.Must {
		if strings.TrimSpace(s) != "" {
			return true
		}
	}
	for _, s := range f.MustNot {
		if strings.TrimSpace(s) != "" {
			return true
		}
	}

	return false
}

// LabelFilter matches BigQuery resource labels case-insensitively.
// Key and Value are substrings; either may be empty:
//   - Key="env", Value="prod" matches a label whose key contains "env" and value contains "prod".
//   - Key="env", Value=""     matches any label whose key contains "env".
//   - Key="",    Value="prod" matches any label whose value contains "prod".
//
// A filter with both Key and Value empty is ignored.
// Negated drops resources that carry a matching label.
type LabelFilter struct {
	Key     string
	Value   string
	Negated bool
}

// SearchPredicate narrows catalog searches across hierarchy levels, free text,
// and labels. All non-empty fields are ANDed.
type SearchPredicate struct {
	Project TextFilter    // matches project ID (and project friendly name on project rows)
	Dataset TextFilter    // matches dataset ID (and dataset friendly name on dataset rows)
	Leaf    TextFilter    // matches any dataset leaf: table, view, MV, external, snapshot, shard group, routine, model
	Any     TextFilter    // bare terms: each term matches project, dataset, name, or friendly name
	Labels  []LabelFilter // matches resource labels
	Window  TimeWindow    // keeps objects created or modified in the window; drops projects
}

// TimeWindow bounds catalog search by object time. A zero Since has no lower
// bound and a zero Until no upper bound; the zero value is unconstrained.
// Both bounds are inclusive and compared at millisecond precision, the
// precision BigQuery reports.
type TimeWindow struct {
	Since, Until time.Time
}

// Empty reports whether w is unconstrained.
func (w TimeWindow) Empty() bool {
	return w.Since.IsZero() && w.Until.IsZero()
}

// Matches reports whether created or modified falls in w. A zero time is
// unknown: an object with neither time fails a non-empty window, and the
// empty window matches everything. Catalog search applies the same test.
func (w TimeWindow) Matches(created, modified time.Time) bool {
	return compileTimeWindow(w).matches(timesOf(created, modified))
}

// Empty reports whether all fields of p are unconstrained.
func (p SearchPredicate) Empty() bool {
	if p.Project.hasEffectiveTerm() || p.Dataset.hasEffectiveTerm() || p.Leaf.hasEffectiveTerm() || p.Any.hasEffectiveTerm() {
		return false
	}

	for _, lf := range p.Labels {
		if strings.TrimSpace(lf.Key) != "" || strings.TrimSpace(lf.Value) != "" {
			return false
		}
	}

	return p.Window.Empty()
}

// SearchKindsLeaf returns every leaf SearchObjectKind matched by SearchPredicate.Leaf.
func SearchKindsLeaf() []SearchObjectKind {
	return []SearchObjectKind{
		SearchKindTable,
		SearchKindShardGroup,
		SearchKindRoutine,
		SearchKindModel,
	}
}

// SearchRequest specifies parameters for Store.SearchCached and Store.Search.
type SearchRequest struct {
	Query                string
	Predicate            SearchPredicate // structured filters (ANDed with Query when both are set)
	Limit                int
	Kinds                []SearchObjectKind
	Projects             []string
	PriorityProjects     []string
	PriorityDatasets     []DatasetRef
	LocalOnly            bool
	DisableShardCollapse bool
}

// SearchUpdate reports local or completed search results alongside coverage
// metadata.
type SearchUpdate struct {
	Phase          SearchPhase    `json:"phase"`
	Hits           []SearchHit    `json:"hits"`
	SourcesQueried []SearchSource `json:"sourcesQueried"`
	Coverage       IndexCoverage  `json:"coverage"`
	Truncated      bool           `json:"truncated,omitempty"`
	Err            error          `json:"-"`
}
