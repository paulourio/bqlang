package sqlir

import (
	"cmp"
	"errors"
	"math"
	"reflect"
	"slices"
	"strings"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/funcdocs"
	"github.com/paulourio/bqlang/internal/syntax"
	"github.com/paulourio/bqlang/internal/wasm"
)

var (
	// ErrNilResolvedNode is returned when a nil ResolvedNode is passed to extraction.
	ErrNilResolvedNode = errors.New("sqlir: nil resolved node")
	// ErrNilAnalyzerOutput is returned when a nil AnalyzerOutput is passed to extraction.
	ErrNilAnalyzerOutput = errors.New("sqlir: nil analyzer output")
)

// FlatResolvedNodeRole identifies the semantic role of a resolved node within
// its parent.
type FlatResolvedNodeRole uint8

// Semantic roles assigned to nodes in FlatResolved.Exprs during single-pass extraction.
const (
	ResolvedRoleRoot FlatResolvedNodeRole = iota
	ResolvedRoleInputScan
	ResolvedRoleLeftScan
	ResolvedRoleRightScan
	ResolvedRoleTargetScan
	ResolvedRoleFromScan
	ResolvedRoleQuery
	ResolvedRoleSubqueryScan
	ResolvedRoleFilterExpr
	ResolvedRoleJoinExpr
	ResolvedRoleWhereExpr
	ResolvedRoleMergeExpr
	ResolvedRoleMatchExpr
	ResolvedRoleSubqueryInExpr
	ResolvedRoleComputedExpr
	ResolvedRoleWithExprBody
	ResolvedRoleFuncArg
	ResolvedRoleCastExpr
	ResolvedRoleStructExpr
	ResolvedRoleArrayExpr
	ResolvedRoleWindowPartition
	ResolvedRoleWindowOrder
	ResolvedRoleOther
)

// Bit flags packed into FlatResolvedExpr.Flags.
const (
	ResolvedExprFlagSafe uint16 = 1 << iota
	ResolvedExprFlagHasFormat
	ResolvedExprFlagHasTimeZone
	ResolvedExprFlagCorrelated
	ResolvedExprFlagIsNull
	ResolvedExprFlagIsConstant
	ResolvedExprFlagPositional
	ResolvedExprFlagDistinct
	ResolvedExprFlagOuter
	ResolvedExprFlagUsing
	ResolvedExprFlagLateral
	ResolvedExprFlagRecursive
)

// FlatResolvedExpr is a pointer-free resolved node stored in preorder DFS
// sequence inside FlatResolved.Exprs. Containing zero Go pointers allows the Go
// runtime to place []FlatResolvedExpr in noscan spans.
type FlatResolvedExpr struct {
	Kind        uint16
	Flags       uint16
	Role        uint8
	Start       uint32
	End         uint32
	Parent      uint32
	FirstChild  uint32
	NextSibling uint32
	SubtreeEnd  uint32
	ColID       int32
	FieldIdx    int32
	TypeID      uint32
	StrIdx      uint32
	AuxIdx      uint32
}

// ResolvedStructField describes one field of a STRUCT type in FlatResolved.Types.
type ResolvedStructField struct {
	Name   string
	TypeID uint32
}

// ResolvedTypeInfo describes a deduplicated GoogleSQL type in FlatResolved.Types.
type ResolvedTypeInfo struct {
	Kind       googlesql.TypeKind
	Name       string
	BaseName   string
	ElemTypeID uint32
	Fields     []ResolvedStructField
}

// ResolvedColumnInfo describes a unique ResolvedColumn indexed by ColumnID.
type ResolvedColumnInfo struct {
	ColumnID       int32
	Name           string
	TableName      string
	TypeID         uint32
	Mode           catalog.FieldMode
	HasNullability bool
	IsPseudo       bool
}

// ColOrigin identifies a base table column (or nested STRUCT path) from which
// a ResolvedColumn originates.
type ColOrigin struct {
	ScanID        uint32
	ColPath       string
	IsPseudo      bool
	PartitionOnly bool
}

// TableScanUsage classifies why a ResolvedTableScan appears in a statement.
type TableScanUsage uint8

const (
	// ScanUsageQueryRead is a regular data-reading scan (FROM, JOIN, subquery,
	// CTAS/EXPORT/INSERT query source).
	ScanUsageQueryRead TableScanUsage = iota
	// ScanUsageDMLReadWriteTarget is a filterable DML target scan (UPDATE,
	// DELETE, MERGE, or conditional TRUNCATE TABLE ... WHERE).
	ScanUsageDMLReadWriteTarget
	// ScanUsageWriteOnlyTarget is a write-only DML target that reads no target
	// rows and accepts no target partition filter (INSERT INTO, unconditional
	// TRUNCATE TABLE).
	ScanUsageWriteOnlyTarget
	// ScanUsageDDLMetadata is a non-query DDL table reference (CLONE, SNAPSHOT,
	// COPY, CLONE DATA, CREATE/ALTER INDEX, CREATE/ALTER ROW ACCESS POLICY,
	// ALTER TABLE, CREATE PROPERTY GRAPH).
	ScanUsageDDLMetadata
	// ScanUsageDeferredDefinition is a scan inside a stored definition DDL
	// statement (CREATE VIEW, CREATE MATERIALIZED VIEW, CREATE TABLE FUNCTION)
	// that is not executed as an ad-hoc query scan at DDL time.
	ScanUsageDeferredDefinition
)

// TableScanInfo describes one resolved table scan with 1-based ScanID.
type TableScanInfo struct {
	ScanID                 uint32
	NodeIdx                uint32
	Meta                   *catalog.TableMeta
	TableRef               catalog.TableRef
	FullName               string
	Alias                  string
	Start                  uint32
	End                    uint32
	Usage                  TableScanUsage
	HasResolvedSpan        bool
	IsTemp                 bool
	IsWildcard             bool
	ReadAsRowType          bool
	IsValueTable           bool
	ForSystemTime          bool
	PartitionField         string
	PartitionRequired      bool
	PartitionOptional      bool
	HasClustering          bool
	PartitionSargable      bool
	PartitionReferenced    bool
	PartitionInArrayJoinOn bool
	ClusterSargableMask    uint64
	ClusterRefMask         uint64
	ColumnIDs              []int32
	TableColNames          []string
	IsPseudo               []bool
}

// IsDataReadScan reports whether the scan reads base table rows at execution
// time and is subject to partition/clustering pruning and scan cost estimation.
func (s TableScanInfo) IsDataReadScan() bool {
	return s.Usage == ScanUsageQueryRead || s.Usage == ScanUsageDMLReadWriteTarget
}

// LocalSpan returns the statement-local byte span of the table scan.
func (s TableScanInfo) LocalSpan() syntax.ByteSpan {
	return syntax.ByteSpan{Start: int(s.Start), End: int(s.End)}
}

// IsClusterSargable reports whether the 1-based clustering column rank has a
// prunable predicate.
func (s TableScanInfo) IsClusterSargable(rank int) bool {
	if rank < 1 || rank > 64 {
		return false
	}

	return (s.ClusterSargableMask & (uint64(1) << (rank - 1))) != 0
}

// IsClusterReferenced reports whether the 1-based clustering column rank is
// referenced in any predicate.
func (s TableScanInfo) IsClusterReferenced(rank int) bool {
	if rank < 1 || rank > 64 {
		return false
	}

	return (s.ClusterRefMask & (uint64(1) << (rank - 1))) != 0
}

// LowestReferencedSecondaryCluster returns the smallest secondary clustering
// column rank (2..fieldCount) referenced or sargable, or 0 if none.
func (s TableScanInfo) LowestReferencedSecondaryCluster(fieldCount int) int {
	limit := min(fieldCount, 64)
	for rank := 2; rank <= limit; rank++ {
		if s.IsClusterSargable(rank) || s.IsClusterReferenced(rank) {
			return rank
		}
	}

	return 0
}

// ResolvedColRefInfo describes a ResolvedColumnRef expression node.
type ResolvedColRefInfo struct {
	ExprID        uint32
	Start         uint32
	End           uint32
	ColumnID      int32
	Name          string
	TypeID        uint32
	TypeName      string
	Mode          catalog.FieldMode
	IsCorrelated  bool
	OriginScanID  uint32
	OriginColPath string
}

// Nullable reports whether the referenced column may evaluate to NULL.
func (c ResolvedColRefInfo) Nullable() bool {
	return c.Mode != catalog.ModeRequired && c.Mode != catalog.ModeRepeated
}

// StructFieldRef describes a ResolvedGetStructField expression node.
type StructFieldRef struct {
	ExprID       uint32
	InnerExprID  uint32
	Start        uint32
	End          uint32
	BaseColID    int32
	FieldIdx     int32
	FieldIdxs    []int32
	FieldName    string
	FieldPath    string
	TypeID       uint32
	TypeName     string
	Mode         catalog.FieldMode
	IsPositional bool
	ScanID       uint32
}

// Nullable reports whether the struct field may evaluate to NULL.
func (f StructFieldRef) Nullable() bool {
	return f.Mode != catalog.ModeRequired && f.Mode != catalog.ModeRepeated
}

// OutputColumnInfo describes a statement output column from ResolvedQueryStmt or DDL CTAS/View.
type OutputColumnInfo struct {
	Name          string
	ColID         int32
	TypeID        uint32
	TypeName      string
	NotNull       bool
	IsValueTable  bool
	OriginScanID  uint32
	OriginColPath string
}

// JoinScanInfo describes a ResolvedJoinScan node.
type JoinScanInfo struct {
	NodeIdx       uint32
	Start         uint32
	End           uint32
	JoinType      googlesql.ResolvedJoinScanEnums_JoinType
	HasUsing      bool
	IsLateral     bool
	LeftScanNode  uint32
	RightScanNode uint32
	JoinExprID    uint32
	OutputColIDs  []int32
	LeftColIDs    []int32
	RightColIDs   []int32
}

// ArrayScanInfo describes a ResolvedArrayScan (UNNEST) node.
type ArrayScanInfo struct {
	NodeIdx       uint32
	Start         uint32
	End           uint32
	InputScanNode uint32
	ElemColID     int32
	ElementColIDs []int32
	OffsetColID   int32
	ArrayExprID   uint32
	ArrayExprIDs  []uint32
	JoinExprID    uint32
	IsOuter       bool
}

// WithEntryInfo describes a ResolvedWithEntry (CTE definition).
type WithEntryInfo struct {
	NodeIdx      uint32
	Name         string
	LowerName    string
	SubqueryNode uint32
	OutputColIDs []int32
	RefCount     int
}

// WithRefInfo describes a ResolvedWithRefScan (CTE reference).
type WithRefInfo struct {
	NodeIdx   uint32
	Name      string
	LowerName string
	ColIDs    []int32
}

// SetOpInfo describes a ResolvedSetOperationScan node.
type SetOpInfo struct {
	NodeIdx         uint32
	OpType          googlesql.ResolvedSetOperationScanEnums_SetOperationType
	MatchMode       googlesql.ResolvedSetOperationScanEnums_SetOperationColumnMatchMode
	PropagationMode googlesql.ResolvedSetOperationScanEnums_SetOperationColumnPropagationMode
	OutputColIDs    []int32
	InputColIDLists [][]int32
}

// RecursiveScanInfo describes a ResolvedRecursiveScan node inside WITH RECURSIVE
// or pipe RECURSIVE UNION.
type RecursiveScanInfo struct {
	NodeIdx            uint32
	OpType             googlesql.ResolvedRecursiveScanEnums_RecursiveSetOperationType
	OutputColIDs       []int32
	NonRecursiveColIDs []int32
	RecursiveColIDs    []int32
	NonRecursiveNode   uint32
	RecursiveNode      uint32
}

// RecursiveRefInfo describes a ResolvedRecursiveRefScan self-reference node.
type RecursiveRefInfo struct {
	NodeIdx           uint32
	RecursiveScanNode uint32
	ColIDs            []int32
}

// SubqueryInfo describes a ResolvedSubqueryExpr node.
type SubqueryInfo struct {
	ExprID       uint32
	Start        uint32
	End          uint32
	SubqueryType googlesql.ResolvedSubqueryExprEnums_SubqueryType
	InExprID     uint32
	SubqueryNode uint32
	OutputColIDs []int32
	ParamColIDs  []int32
}

// MergeWhenInfo describes one WHEN clause inside a ResolvedMergeStmt.
type MergeWhenInfo struct {
	MatchType       googlesql.ResolvedMergeWhenEnums_MatchType
	ActionType      googlesql.ResolvedMergeWhenEnums_ActionType
	MatchExprID     uint32
	InsertColIDs    []int32
	UpdateItemCount int
}

// MergeStmtInfo describes a ResolvedMergeStmt node.
type MergeStmtInfo struct {
	NodeIdx                              uint32
	TargetScanID                         uint32
	FromScanNode                         uint32
	MergeExprID                          uint32
	Whens                                []MergeWhenInfo
	HasNotMatchedBySourceDelete          bool
	HasUnguardedNotMatchedBySourceDelete bool
}

// InsertStmtInfo describes a ResolvedInsertStmt node.
type InsertStmtInfo struct {
	NodeIdx            uint32
	TargetScanID       uint32
	HasExplicitColumns bool
	InsertColCount     int
	InsertColIDs       []int32
	QueryNode          uint32
	QueryOutputColIDs  []int32
	RowCount           int
}

// ComputedColKind classifies whether a ComputedColInfo comes from a regular
// projection/GROUP BY expression, an aggregate call, or a window/analytic call.
type ComputedColKind uint8

// ComputedColKind values for ComputedColInfo.Kind.
const (
	ComputedColKindExpr ComputedColKind = iota
	ComputedColKindAggregate
	ComputedColKindWindow
)

// ComputedColInfo describes a ResolvedComputedColumn or ResolvedDeferredComputedColumn.
type ComputedColInfo struct {
	NodeIdx                uint32
	ColID                  int32
	ExprID                 uint32
	OwnerNodeIdx           uint32
	Kind                   ComputedColKind
	IsAggregateGroup       bool
	IsGroupingSetNullified bool
}

// ScanOutputInfo records the output column IDs of a ResolvedScanNode inside the
// flat FlatResolved.ScanColIDs backing slice. Entries are sorted by NodeIdx.
type ScanOutputInfo struct {
	NodeIdx  uint32
	ColStart uint32
	ColLen   uint32
}

// FunctionCallInfo describes a scalar, aggregate, or analytic resolved function call.
type FunctionCallInfo struct {
	ExprID          uint32
	FuncKey         string
	FullName        string
	SQLName         string
	Signatures      string
	IsAggregate     bool
	IsAnalytic      bool
	IsSafeErrorMode bool
	IsDistinct      bool
	ArgExprIDs      []uint32
	ReturnTypeID    uint32
}

// CastInfo describes a ResolvedCast expression node.
type CastInfo struct {
	ExprID            uint32
	InnerExprID       uint32
	SrcTypeID         uint32
	DstTypeID         uint32
	ReturnNullOnError bool
	HasFormat         bool
	HasTimeZone       bool
}

// LiteralInfo describes a ResolvedLiteral expression node.
type LiteralInfo struct {
	ExprID          uint32
	Start           uint32
	End             uint32
	TypeID          uint32
	IsNull          bool
	HasExplicitType bool
	SQLLiteral      string
}

// WithExprInfo describes a ResolvedWithExpr node.
type WithExprInfo struct {
	ExprID     uint32
	BodyExprID uint32
}

// PredicateRootInfo describes a filter/join/WHERE/MERGE predicate expression root.
type PredicateRootInfo struct {
	OwnerNodeIdx uint32
	OwnerKind    googlesql.ResolvedNodeKind
	ExprID       uint32
}

// GraphPathScanInfo describes a GQL ResolvedGraphPathScan node.
type GraphPathScanInfo struct {
	NodeIdx          uint32
	Start            uint32
	End              uint32
	HasQuantifier    bool
	HasLowerBound    bool
	LowerBoundExprID uint32
	HasUpperBound    bool
	UpperBoundExprID uint32
	HasPathMode      bool
	PathMode         googlesql.ResolvedGraphPathModeEnums_PathMode
	FilterExprID     uint32
}

// FlatResolved is a self-contained, lock-free pure-Go representation of a
// single resolved statement or expression extracted from go-googlesql.
type FlatResolved struct {
	SQL            string
	Exprs          []FlatResolvedExpr
	Strings        []string
	Types          []ResolvedTypeInfo
	Columns        []ResolvedColumnInfo
	ColByID        map[int32]uint32
	TableScans     []TableScanInfo
	ColOrigins     map[int32][]ColOrigin
	ColRefs        []ResolvedColRefInfo
	StructFields   []StructFieldRef
	OutputColumns  []OutputColumnInfo
	JoinScans      []JoinScanInfo
	ArrayScans     []ArrayScanInfo
	WithEntries    []WithEntryInfo
	WithRefs       []WithRefInfo
	SetOps         []SetOpInfo
	RecursiveScans []RecursiveScanInfo
	RecursiveRefs  []RecursiveRefInfo
	Subqueries     []SubqueryInfo
	MergeStmts     []MergeStmtInfo
	InsertStmts    []InsertStmtInfo
	ComputedCols   []ComputedColInfo
	FunctionCalls  []FunctionCallInfo
	Casts          []CastInfo
	Literals       []LiteralInfo
	WithExprs      []WithExprInfo
	PredicateRoots []PredicateRootInfo
	GraphPathScans []GraphPathScanInfo
	ScanOutputs    []ScanOutputInfo
	ScanColIDs     []int32
	IsValueTable   bool

	predicatesEvaluated bool
	arrayColScanDeps    map[int32][]uint32
	standaloneArrayCols map[int32]bool
}

// EstimatedBytes returns an approximate Go heap byte footprint of r.
func (r *FlatResolved) EstimatedBytes() int {
	if r == nil {
		return 0
	}

	total := 512 +
		len(r.SQL) +
		cap(r.Exprs)*48 +
		cap(r.Strings)*16 +
		cap(r.Types)*64 +
		cap(r.Columns)*56 +
		len(r.ColByID)*16 +
		cap(r.TableScans)*160 +
		len(r.ColOrigins)*48 +
		cap(r.ColRefs)*88 +
		cap(r.StructFields)*96 +
		cap(r.OutputColumns)*80 +
		cap(r.JoinScans)*112 +
		cap(r.ArrayScans)*64 +
		cap(r.WithEntries)*64 +
		cap(r.WithRefs)*48 +
		cap(r.SetOps)*64 +
		cap(r.RecursiveScans)*64 +
		cap(r.RecursiveRefs)*48 +
		cap(r.Subqueries)*64 +
		cap(r.MergeStmts)*64 +
		cap(r.InsertStmts)*64 +
		cap(r.ComputedCols)*64 +
		cap(r.FunctionCalls)*112 +
		cap(r.Casts)*48 +
		cap(r.Literals)*64 +
		cap(r.WithExprs)*48 +
		cap(r.PredicateRoots)*48 +
		cap(r.GraphPathScans)*64 +
		cap(r.ScanOutputs)*12 +
		cap(r.ScanColIDs)*4

	for _, s := range r.Strings {
		total += len(s)
	}
	for _, origins := range r.ColOrigins {
		total += cap(origins) * 32
	}

	return total
}

// ScanByID returns the TableScanInfo for a 1-based scanID.
func (r *FlatResolved) ScanByID(scanID uint32) (TableScanInfo, bool) {
	if r == nil || scanID == 0 || uint64(scanID-1) >= uint64(len(r.TableScans)) {
		return TableScanInfo{}, false
	}

	return r.TableScans[scanID-1], true
}

// OriginsForColumn returns the resolved base table origins for colID.
func (r *FlatResolved) OriginsForColumn(colID int32) []ColOrigin {
	if r == nil || colID == 0 {
		return nil
	}

	return r.ColOrigins[colID]
}

// ColumnByID returns the ResolvedColumnInfo for colID, if present.
func (r *FlatResolved) ColumnByID(colID int32) (ResolvedColumnInfo, bool) {
	if r == nil || colID == 0 {
		return ResolvedColumnInfo{}, false
	}

	idx, ok := r.ColByID[colID]
	if !ok || uint64(idx) >= uint64(len(r.Columns)) {
		return ResolvedColumnInfo{}, false
	}

	return r.Columns[idx], true
}

// TypeByID returns the ResolvedTypeInfo for typeID, if present.
func (r *FlatResolved) TypeByID(typeID uint32) (ResolvedTypeInfo, bool) {
	if r == nil || typeID == 0 || uint64(typeID) >= uint64(len(r.Types)) {
		return ResolvedTypeInfo{}, false
	}

	return r.Types[typeID], true
}

// TypeName returns the formatted type name for typeID, or "UNKNOWN".
func (r *FlatResolved) TypeName(typeID uint32) string {
	if ti, ok := r.TypeByID(typeID); ok && ti.Name != "" {
		return ti.Name
	}

	return "UNKNOWN"
}

// ScanOutputCols returns the output column IDs of the ResolvedScanNode at
// nodeIdx (empty slice if nodeIdx is not a scan or has no columns).
func (r *FlatResolved) ScanOutputCols(nodeIdx uint32) []int32 {
	if r == nil || len(r.ScanOutputs) == 0 {
		return nil
	}

	i, found := slices.BinarySearchFunc(r.ScanOutputs, nodeIdx, func(so ScanOutputInfo, target uint32) int {
		return cmp.Compare(so.NodeIdx, target)
	})
	if !found {
		return nil
	}

	so := r.ScanOutputs[i]
	end := uint64(so.ColStart) + uint64(so.ColLen)
	if end > uint64(len(r.ScanColIDs)) {
		return nil
	}

	return r.ScanColIDs[so.ColStart:end]
}

// SubtreeByteRange computes the minimal covering byte range [start, end) across
// nodeIdx and all of its descendants that carry a non-empty source range.
func (r *FlatResolved) SubtreeByteRange(nodeIdx uint32) (start, end int, ok bool) {
	if r == nil || nodeIdx == InvalidNode || int(nodeIdx) >= len(r.Exprs) {
		return 0, 0, false
	}

	subEnd := min(int(r.Exprs[nodeIdx].SubtreeEnd), len(r.Exprs))
	minStart := math.MaxInt
	maxEnd := -1
	for i := int(nodeIdx); i < subEnd; i++ {
		e := r.Exprs[i]
		if e.Start < e.End && int(e.End) <= len(r.SQL) {
			if int(e.Start) < minStart {
				minStart = int(e.Start)
			}
			if int(e.End) > maxEnd {
				maxEnd = int(e.End)
			}
		}
	}

	if maxEnd <= minStart {
		return 0, 0, false
	}

	return minStart, maxEnd, true
}

// ColumnMode returns the catalog FieldMode for colID if known.
func (r *FlatResolved) ColumnMode(colID int32) catalog.FieldMode {
	if r == nil || colID == 0 {
		return ""
	}

	idx, ok := r.ColByID[colID]
	if !ok || uint64(idx) >= uint64(len(r.Columns)) {
		return ""
	}

	return r.Columns[idx].Mode
}

// IsColumnNullable reports whether colID may evaluate to NULL.
func (r *FlatResolved) IsColumnNullable(colID int32) bool {
	mode := r.ColumnMode(colID)

	return mode != catalog.ModeRequired && mode != catalog.ModeRepeated
}

// ExprKind returns the googlesql.ResolvedNodeKind for exprID.
func (r *FlatResolved) ExprKind(id uint32) googlesql.ResolvedNodeKind {
	if r == nil || id == InvalidNode || uint64(id) >= uint64(len(r.Exprs)) {
		return googlesql.ResolvedNodeKindResolvedNodeKindSwitchMustHaveDefault
	}

	return googlesql.ResolvedNodeKind(r.Exprs[id].Kind)
}

// ExprType returns the formatted type name for exprID, or "".
func (r *FlatResolved) ExprType(id uint32) string {
	if r == nil || id == InvalidNode || uint64(id) >= uint64(len(r.Exprs)) {
		return ""
	}

	tid := r.Exprs[id].TypeID
	if uint64(tid) >= uint64(len(r.Types)) {
		return ""
	}

	return r.Types[tid].Name
}

// ExprBaseType returns the uppercased base type name (without parameters) for exprID.
func (r *FlatResolved) ExprBaseType(id uint32) string {
	if r == nil || id == InvalidNode || uint64(id) >= uint64(len(r.Exprs)) {
		return ""
	}

	tid := r.Exprs[id].TypeID
	if uint64(tid) >= uint64(len(r.Types)) {
		return ""
	}

	return r.Types[tid].BaseName
}

// ExprFunc returns the lowercased function key for exprID, or "".
func (r *FlatResolved) ExprFunc(id uint32) string {
	if r == nil || id == InvalidNode || uint64(id) >= uint64(len(r.Exprs)) {
		return ""
	}

	idx := r.Exprs[id].StrIdx
	if uint64(idx) >= uint64(len(r.Strings)) {
		return ""
	}

	return r.Strings[idx]
}

// ExprText returns the statement-local source slice for exprID, or "".
func (r *FlatResolved) ExprText(id uint32) string {
	if r == nil || id == InvalidNode || uint64(id) >= uint64(len(r.Exprs)) {
		return ""
	}

	e := r.Exprs[id]
	if e.Start >= e.End || uint64(e.End) > uint64(len(r.SQL)) {
		return ""
	}

	return r.SQL[e.Start:e.End]
}

// ForEachExprChild invokes fn for each direct child of exprID in preorder order.
func (r *FlatResolved) ForEachExprChild(id uint32, fn func(uint32) bool) {
	if r == nil || id == InvalidNode || uint64(id) >= uint64(len(r.Exprs)) {
		return
	}

	for c := r.Exprs[id].FirstChild; c != InvalidNode && uint64(c) < uint64(len(r.Exprs)); c = r.Exprs[c].NextSibling {
		if !fn(c) {
			return
		}
	}
}

// ExtractFlatResolved acquires wasm.WithLockErr solely for single-pass WASM
// extraction from root, calls wasm.MaybeNudgeGC outside the lock, and runs
// pure-Go origin propagation and sargability evaluation lock-free.
//
// Callers must configure AnalyzerOptions via wasm.NewAnalyzerOptions()
// (SetRecordParseLocations(true) with default GoogleSQL rewrites) for exact
// multi-scan, subquery, and expression span attribution.
func ExtractFlatResolved(
	stmtSQL string,
	flatAST *FlatAST,
	root googlesql.ResolvedNode,
	cat *catalog.Catalog,
) (*FlatResolved, error) {
	if isNilResolvedNode(root) {
		return nil, ErrNilResolvedNode
	}

	fr, err := wasm.WithLockErr(func() (*FlatResolved, error) {
		return extractRawResolvedLocked(stmtSQL, flatAST, root, cat, false)
	})
	wasm.MaybeNudgeGC()
	if err != nil {
		return nil, err
	}

	finishFlatResolvedExtraction(fr, flatAST)

	return fr, nil
}

// ExtractFlatResolvedLocked performs single-pass extraction from root assuming
// the caller already holds wasm.WithLock. It must not call wasm.WithLock* or
// wasm.MaybeNudgeGC.
//
// Callers must configure AnalyzerOptions via wasm.NewAnalyzerOptions()
// (SetRecordParseLocations(true) with default GoogleSQL rewrites) for exact
// multi-scan, subquery, and expression span attribution.
func ExtractFlatResolvedLocked(
	stmtSQL string,
	flatAST *FlatAST,
	root googlesql.ResolvedNode,
	cat *catalog.Catalog,
) (*FlatResolved, error) {
	return extractFlatResolvedLockedWithMode(stmtSQL, flatAST, root, cat, false)
}

// ExtractFlatResolvedForLintLocked performs single-pass extraction from root
// for linter rules, omitting editor-only hover/navigation/signature metadata
// (ScanOutputs, ScanColIDs, function SQLName/Signatures, constant/sysvar/param
// names, TVF full names, and DML array offset columns). Callers must already
// hold wasm.WithLock.
func ExtractFlatResolvedForLintLocked(
	stmtSQL string,
	flatAST *FlatAST,
	root googlesql.ResolvedNode,
	cat *catalog.Catalog,
) (*FlatResolved, error) {
	return extractFlatResolvedLockedWithMode(stmtSQL, flatAST, root, cat, true)
}

func extractFlatResolvedLockedWithMode(
	stmtSQL string,
	flatAST *FlatAST,
	root googlesql.ResolvedNode,
	cat *catalog.Catalog,
	forLint bool,
) (*FlatResolved, error) {
	if isNilResolvedNode(root) {
		return nil, ErrNilResolvedNode
	}

	fr, err := extractRawResolvedLocked(stmtSQL, flatAST, root, cat, forLint)
	if err != nil {
		return nil, err
	}

	finishFlatResolvedExtraction(fr, flatAST)

	return fr, nil
}

// ExtractFlatResolvedOutput acquires wasm.WithLockErr solely for extracting
// from out, calls wasm.MaybeNudgeGC outside the lock, and finishes pure-Go
// propagation outside the lock.
//
// Callers must configure AnalyzerOptions via wasm.NewAnalyzerOptions()
// (SetRecordParseLocations(true) with default GoogleSQL rewrites) for exact
// multi-scan, subquery, and expression span attribution.
func ExtractFlatResolvedOutput(
	stmtSQL string,
	flatAST *FlatAST,
	out *googlesql.AnalyzerOutput,
	cat *catalog.Catalog,
) (*FlatResolved, error) {
	if out == nil {
		return nil, ErrNilAnalyzerOutput
	}

	fr, err := wasm.WithLockErr(func() (*FlatResolved, error) {
		root, rootErr := analyzerOutputRootLocked(out)
		if rootErr != nil {
			return nil, rootErr
		}

		return extractRawResolvedLocked(stmtSQL, flatAST, root, cat, false)
	})
	wasm.MaybeNudgeGC()
	if err != nil {
		return nil, err
	}

	finishFlatResolvedExtraction(fr, flatAST)

	return fr, nil
}

// ExtractFlatResolvedOutputLocked extracts from out assuming the caller already
// holds wasm.WithLock. It must not call wasm.WithLock* or wasm.MaybeNudgeGC.
//
// Callers must configure AnalyzerOptions via wasm.NewAnalyzerOptions()
// (SetRecordParseLocations(true) with default GoogleSQL rewrites) for exact
// multi-scan, subquery, and expression span attribution.
func ExtractFlatResolvedOutputLocked(
	stmtSQL string,
	flatAST *FlatAST,
	out *googlesql.AnalyzerOutput,
	cat *catalog.Catalog,
) (*FlatResolved, error) {
	if out == nil {
		return nil, ErrNilAnalyzerOutput
	}

	root, err := analyzerOutputRootLocked(out)
	if err != nil {
		return nil, err
	}

	return ExtractFlatResolvedLocked(stmtSQL, flatAST, root, cat)
}

// ExtractFlatResolvedOutputForLintLocked extracts from out for linter rules
// without editor-only metadata. Callers must already hold wasm.WithLock.
func ExtractFlatResolvedOutputForLintLocked(
	stmtSQL string,
	flatAST *FlatAST,
	out *googlesql.AnalyzerOutput,
	cat *catalog.Catalog,
) (*FlatResolved, error) {
	if out == nil {
		return nil, ErrNilAnalyzerOutput
	}

	root, err := analyzerOutputRootLocked(out)
	if err != nil {
		return nil, err
	}

	return ExtractFlatResolvedForLintLocked(stmtSQL, flatAST, root, cat)
}

func finishFlatResolvedExtraction(fr *FlatResolved, flatAST *FlatAST) {
	if flatAST != nil && hasUnresolvedTableSpan(fr) {
		ResolveFallbackTableSpans(fr, collectFallbackSpansFromAST(flatAST))
	}
	if len(fr.InsertStmts) > 0 {
		resolveInsertColumnsInfo(fr, collectInsertASTInfosFromAST(flatAST))
	}
	finalizeFlatResolved(fr)
}

func hasUnresolvedTableSpan(fr *FlatResolved) bool {
	if fr == nil {
		return false
	}

	for _, sc := range fr.TableScans {
		if !sc.HasResolvedSpan {
			return true
		}
	}

	return false
}

func analyzerOutputRootLocked(out *googlesql.AnalyzerOutput) (googlesql.ResolvedNode, error) {
	if out == nil {
		return nil, ErrNilAnalyzerOutput
	}

	if rs, err := out.ResolvedStatement(); err == nil && !isNilResolvedNode(rs) {
		return rs, nil
	}

	if re, err := out.ResolvedExpr(); err == nil && !isNilResolvedNode(re) {
		return re, nil
	}

	if rn, err := out.ResolvedNode(); err == nil && !isNilResolvedNode(rn) {
		return rn, nil
	}

	return nil, ErrNilResolvedNode
}

type insertASTInfo struct {
	start      uint32
	end        uint32
	hasColList bool
	colCount   int
}

func collectInsertASTInfosFromAST(flatAST *FlatAST) []insertASTInfo {
	if flatAST == nil || !flatAST.HasKind(googlesql.ASTNodeKindAstInsertStatement) {
		return nil
	}

	var infos []insertASTInfo
	for i := range flatAST.Nodes {
		if googlesql.ASTNodeKind(flatAST.Nodes[i].Kind) != googlesql.ASTNodeKindAstInsertStatement {
			continue
		}

		n := flatAST.Nodes[i]
		colListNode := flatAST.ChildByKind(uint32(i), googlesql.ASTNodeKindAstColumnList)
		hasColList := colListNode != InvalidNode
		colCount := 0
		if hasColList {
			flatAST.ForEachChild(colListNode, func(cid uint32) bool {
				if flatAST.Kind(cid) == googlesql.ASTNodeKindAstIdentifier {
					colCount++
				}

				return true
			})
		}

		infos = append(infos, insertASTInfo{
			start:      n.Start,
			end:        n.End,
			hasColList: hasColList,
			colCount:   colCount,
		})
	}

	return infos
}

func collectFallbackSpansFromAST(flatAST *FlatAST) []FallbackTableSpan {
	if flatAST == nil {
		return nil
	}

	scope := flatAST.Scope()
	refs := scope.TableRefs()
	if len(refs) == 0 {
		return nil
	}

	spans := make([]FallbackTableSpan, 0, len(refs))
	for _, ref := range refs {
		kind := flatAST.Kind(ref.Node)
		if len(ref.Parts) == 1 && kind == googlesql.ASTNodeKindAstTablePathExpression {
			if _, isCTE := scope.LookupCTE(ref.Parts[0], ref.Node); isCTE {
				continue
			}
		}

		isDMLTarget := kind == googlesql.ASTNodeKindAstDeleteStatement ||
			kind == googlesql.ASTNodeKindAstUpdateStatement ||
			kind == googlesql.ASTNodeKindAstMergeStatement ||
			kind == googlesql.ASTNodeKindAstInsertStatement ||
			kind == googlesql.ASTNodeKindAstTruncateStatement
		spans = append(spans, FallbackTableSpan{
			Name:        strings.ToLower(strings.Join(ref.Parts, ".")),
			Start:       ref.Start,
			End:         ref.End,
			IsDMLTarget: isDMLTarget,
		})
	}

	return spans
}

type typeCacheKey struct {
	kind googlesql.TypeKind
	name string
}

const maxResolvedVisitDepth = 4096

type rawResolvedBuilder struct {
	sql          string
	sqlLen       uint32
	cat          *catalog.Catalog
	recScanStack []uint32
	depth        int

	exprs        []FlatResolvedExpr
	lastChild    []uint32
	strings      []string
	strIndex     map[string]uint32
	types        []ResolvedTypeInfo
	typePtrCache map[uintptr]uint32
	typeKeyCache map[typeCacheKey]uint32

	columns  []ResolvedColumnInfo
	colByID  map[int32]uint32
	colModes map[int32]catalog.FieldMode

	tableScans     []TableScanInfo
	colRefs        []ResolvedColRefInfo
	structFields   []StructFieldRef
	outputColumns  []OutputColumnInfo
	joinScans      []JoinScanInfo
	arrayScans     []ArrayScanInfo
	withEntries    []WithEntryInfo
	withRefs       []WithRefInfo
	setOps         []SetOpInfo
	recursiveScans []RecursiveScanInfo
	recursiveRefs  []RecursiveRefInfo
	subqueries     []SubqueryInfo
	mergeStmts     []MergeStmtInfo
	insertStmts    []InsertStmtInfo
	computedCols   []ComputedColInfo
	functionCalls  []FunctionCallInfo
	casts          []CastInfo
	literals       []LiteralInfo
	withExprs      []WithExprInfo
	predicateRoots []PredicateRootInfo
	graphPathScans []GraphPathScanInfo
	scanOutputs    []ScanOutputInfo
	scanColIDs     []int32
	isValueTable   bool
	forLint        bool
	scanUsage      TableScanUsage
}

func (b *rawResolvedBuilder) withScanUsageLocked(usage TableScanUsage, fn func()) {
	prev := b.scanUsage
	b.scanUsage = usage
	fn()
	b.scanUsage = prev
}

func (b *rawResolvedBuilder) visitChildNodesLocked(n googlesql.ResolvedNode, idx uint32) {
	children, err := n.GetChildNodes()
	if err != nil {
		return
	}

	for _, child := range children {
		b.visitNodeLocked(child, idx, ResolvedRoleOther)
	}
}

func extractRawResolvedLocked(
	stmtSQL string,
	flatAST *FlatAST,
	root googlesql.ResolvedNode,
	cat *catalog.Catalog,
	forLint bool,
) (*FlatResolved, error) {
	if isNilResolvedNode(root) {
		return nil, ErrNilResolvedNode
	}

	nodeCap := 16
	fnCap := 0
	if flatAST != nil && len(flatAST.Nodes) >= 64 {
		nodeCap = min(len(flatAST.Nodes)/2, 2048)
		fnKind := kindToUint16(googlesql.ASTNodeKindAstFunctionCall)
		binKind := kindToUint16(googlesql.ASTNodeKindAstBinaryExpression)
		for i := range flatAST.Nodes {
			k := flatAST.Nodes[i].Kind
			if k == fnKind || k == binKind {
				fnCap++
			}
		}

		fnCap = min(fnCap, 2048)
	}

	b := &rawResolvedBuilder{
		sql:           stmtSQL,
		sqlLen:        intToUint32(len(stmtSQL)),
		cat:           cat,
		exprs:         make([]FlatResolvedExpr, 0, nodeCap),
		lastChild:     make([]uint32, 0, nodeCap),
		strings:       []string{""},
		strIndex:      make(map[string]uint32, 8),
		types:         []ResolvedTypeInfo{{}},
		typePtrCache:  make(map[uintptr]uint32, 8),
		typeKeyCache:  make(map[typeCacheKey]uint32, 8),
		colByID:       make(map[int32]uint32, 8),
		colModes:      make(map[int32]catalog.FieldMode, 8),
		functionCalls: make([]FunctionCallInfo, 0, fnCap),
		forLint:       forLint,
	}

	b.visitNodeLocked(root, InvalidNode, ResolvedRoleRoot)

	var colByID map[int32]uint32
	if len(b.colByID) > 0 {
		colByID = b.colByID
	}

	return &FlatResolved{
		SQL:            b.sql,
		Exprs:          compactSlice(b.exprs),
		Strings:        compactSlice(b.strings),
		Types:          compactSlice(b.types),
		Columns:        compactSlice(b.columns),
		ColByID:        colByID,
		TableScans:     compactSlice(b.tableScans),
		ColRefs:        compactSlice(b.colRefs),
		StructFields:   compactSlice(b.structFields),
		OutputColumns:  compactSlice(b.outputColumns),
		JoinScans:      compactSlice(b.joinScans),
		ArrayScans:     compactSlice(b.arrayScans),
		WithEntries:    compactSlice(b.withEntries),
		WithRefs:       compactSlice(b.withRefs),
		SetOps:         compactSlice(b.setOps),
		RecursiveScans: compactSlice(b.recursiveScans),
		RecursiveRefs:  compactSlice(b.recursiveRefs),
		Subqueries:     compactSlice(b.subqueries),
		MergeStmts:     compactSlice(b.mergeStmts),
		InsertStmts:    compactSlice(b.insertStmts),
		ComputedCols:   compactSlice(b.computedCols),
		FunctionCalls:  compactSlice(b.functionCalls),
		Casts:          compactSlice(b.casts),
		Literals:       compactSlice(b.literals),
		WithExprs:      compactSlice(b.withExprs),
		PredicateRoots: compactSlice(b.predicateRoots),
		GraphPathScans: compactSlice(b.graphPathScans),
		ScanOutputs:    compactSlice(b.scanOutputs),
		ScanColIDs:     compactSlice(b.scanColIDs),
		IsValueTable:   b.isValueTable,
	}, nil
}

func (b *rawResolvedBuilder) internString(s string) uint32 {
	if s == "" {
		return 0
	}

	if idx, ok := b.strIndex[s]; ok {
		return idx
	}

	idx := intToUint32(len(b.strings))
	b.strings = append(b.strings, s)
	b.strIndex[s] = idx

	return idx
}

func (b *rawResolvedBuilder) allocNode(
	kind googlesql.ResolvedNodeKind,
	parent uint32,
	role FlatResolvedNodeRole,
	start, end uint32,
	typeID uint32,
) uint32 {
	idx := intToUint32(len(b.exprs))
	b.exprs = append(b.exprs, FlatResolvedExpr{
		Kind:        resolvedKindToUint16(kind),
		Role:        uint8(role),
		Start:       start,
		End:         end,
		Parent:      parent,
		FirstChild:  InvalidNode,
		NextSibling: InvalidNode,
		SubtreeEnd:  idx + 1,
		FieldIdx:    -1,
		TypeID:      typeID,
		AuxIdx:      InvalidNode,
	})

	b.lastChild = append(b.lastChild, InvalidNode)

	if parent != InvalidNode && int(parent) < len(b.exprs) {
		if b.exprs[parent].FirstChild == InvalidNode {
			b.exprs[parent].FirstChild = idx
		} else {
			b.exprs[b.lastChild[parent]].NextSibling = idx
		}

		b.lastChild[parent] = idx
	}

	return idx
}

func (b *rawResolvedBuilder) finishNode(idx uint32) {
	if int(idx) < len(b.exprs) {
		b.exprs[idx].SubtreeEnd = intToUint32(len(b.exprs))
	}
}

func (b *rawResolvedBuilder) visitNodeLocked(
	n googlesql.ResolvedNode,
	parent uint32,
	role FlatResolvedNodeRole,
) uint32 {
	if isNilResolvedNode(n) || b.depth >= maxResolvedVisitDepth {
		return InvalidNode
	}

	b.depth++

	kind := resolvedKindForNodeLocked(n)
	start, end, _ := resolvedNodeByteRangeLocked(n, b.sqlLen)

	var typeID uint32
	if expr, ok := n.(googlesql.ResolvedExprNode); ok {
		if t, err := expr.Type(); err == nil && !isNilResolvedNode(t) {
			typeID = b.internTypeLocked(t)
		}
	}

	idx := b.allocNode(kind, parent, role, start, end, typeID)
	if !b.forLint {
		if scan, isScan := n.(googlesql.ResolvedScanNode); isScan {
			b.recordScanOutputColsLocked(idx, scan)
		}
	}
	b.dispatchNodeLocked(n, idx, kind)
	b.finishNode(idx)
	b.depth--

	return idx
}

func (b *rawResolvedBuilder) recordScanOutputColsLocked(idx uint32, scan googlesql.ResolvedScanNode) {
	cols := scanColumnListLocked(scan)
	if len(cols) == 0 {
		return
	}

	colStart := intToUint32(len(b.scanColIDs))
	for _, rc := range cols {
		if id := b.internColLocked(rc); id != 0 {
			b.scanColIDs = append(b.scanColIDs, id)
		}
	}

	colLen := intToUint32(len(b.scanColIDs)) - colStart
	if colLen > 0 {
		b.scanOutputs = append(b.scanOutputs, ScanOutputInfo{
			NodeIdx:  idx,
			ColStart: colStart,
			ColLen:   colLen,
		})
	}
}

func (b *rawResolvedBuilder) dispatchNodeLocked(
	n googlesql.ResolvedNode,
	idx uint32,
	kind googlesql.ResolvedNodeKind,
) {
	if b.dispatchScanOrStmtLocked(n, idx, kind) {
		return
	}

	if b.dispatchExprOrAuxLocked(n, idx) {
		return
	}

	children, err := n.GetChildNodes()
	if err != nil {
		return
	}

	for _, child := range children {
		b.visitNodeLocked(child, idx, ResolvedRoleOther)
	}
}

func (b *rawResolvedBuilder) dispatchScanOrStmtLocked(
	n googlesql.ResolvedNode,
	idx uint32,
	kind googlesql.ResolvedNodeKind,
) bool {
	switch node := n.(type) {
	case *googlesql.ResolvedTableScan:
		b.extractTableScanLocked(idx, node)
	case *googlesql.ResolvedFilterScan:
		b.extractFilterScanLocked(idx, kind, node)
	case *googlesql.ResolvedJoinScan:
		b.extractJoinScanLocked(idx, kind, node)
	case *googlesql.ResolvedProjectScan:
		b.extractProjectScanLocked(idx, node)
	case *googlesql.ResolvedAggregateScan:
		b.extractAggregateScanLocked(idx, node)
	case *googlesql.ResolvedAnalyticScan:
		b.extractAnalyticScanLocked(idx, node)
	case *googlesql.ResolvedWithScan:
		b.extractWithScanLocked(idx, node)
	case *googlesql.ResolvedWithEntry:
		b.extractWithEntryLocked(idx, node)
	case *googlesql.ResolvedWithRefScan:
		b.extractWithRefScanLocked(idx, node)
	case *googlesql.ResolvedSetOperationScan:
		b.extractSetOpScanLocked(idx, node)
	case *googlesql.ResolvedRecursiveScan:
		b.extractRecursiveScanLocked(idx, node)
	case *googlesql.ResolvedRecursiveRefScan:
		b.extractRecursiveRefScanLocked(idx, node)
	case *googlesql.ResolvedArrayScan:
		b.extractArrayScanLocked(idx, node)
	case *googlesql.ResolvedGraphPathScan:
		b.extractGraphPathScanLocked(idx, node)
	case *googlesql.ResolvedGraphTableScan:
		b.extractGraphTableScanLocked(idx, node)
	case *googlesql.ResolvedTVFScan:
		b.extractTVFScanLocked(idx, node)
	case *googlesql.ResolvedQueryStmt:
		b.extractQueryStmtLocked(idx, node)
	case *googlesql.ResolvedDeleteStmt:
		b.extractDeleteStmtLocked(idx, kind, node)
	case *googlesql.ResolvedTruncateStmt:
		b.extractTruncateStmtLocked(idx, kind, node)
	case *googlesql.ResolvedUpdateStmt:
		b.extractUpdateStmtLocked(idx, kind, node)
	case *googlesql.ResolvedMergeStmt:
		b.extractMergeStmtLocked(idx, kind, node)
	case *googlesql.ResolvedInsertStmt:
		b.extractInsertStmtLocked(idx, node)
	case *googlesql.ResolvedCreateTableAsSelectStmt:
		b.extractCTASStmtLocked(idx, node)
	case *googlesql.ResolvedCreateViewStmt,
		*googlesql.ResolvedCreateMaterializedViewStmt,
		*googlesql.ResolvedCreateTableFunctionStmt,
		*googlesql.ResolvedCreateTableStmt,
		*googlesql.ResolvedCreateSnapshotTableStmt,
		*googlesql.ResolvedCloneDataStmt,
		*googlesql.ResolvedCreateIndexStmt,
		*googlesql.ResolvedAlterIndexStmt,
		*googlesql.ResolvedCreateRowAccessPolicyStmt,
		*googlesql.ResolvedAlterRowAccessPolicyStmt,
		*googlesql.ResolvedAlterAllRowAccessPoliciesStmt,
		*googlesql.ResolvedAlterTableStmt,
		*googlesql.ResolvedCreatePropertyGraphStmt:
		b.dispatchDDLStmtLocked(n, idx)
	case *googlesql.ResolvedPipeIfScan:
		b.extractPipeIfScanLocked(idx, node)
	case *googlesql.ResolvedPipeCreateTableScan:
		if s, err := node.CreateTableAsSelectStmt(); err == nil {
			b.visitNodeLocked(s, idx, ResolvedRoleOther)
		}
	case *googlesql.ResolvedPipeExportDataScan:
		if s, err := node.ExportDataStmt(); err == nil {
			b.visitNodeLocked(s, idx, ResolvedRoleOther)
		}
	case *googlesql.ResolvedPipeInsertScan:
		if s, err := node.InsertStmt(); err == nil {
			b.visitNodeLocked(s, idx, ResolvedRoleOther)
		}
	case *googlesql.ResolvedGeneralizedQueryStmt:
		if q, err := node.Query(); err == nil {
			b.visitNodeLocked(q, idx, ResolvedRoleQuery)
		}
	case *googlesql.ResolvedStatementWithPipeOperatorsStmt:
		if s, err := node.Statement(); err == nil {
			b.visitNodeLocked(s, idx, ResolvedRoleOther)
		}
	default:
		return false
	}

	return true
}

func (b *rawResolvedBuilder) visitOptionalNodeLocked(
	n googlesql.ResolvedNode,
	err error,
	parentIdx uint32,
	role FlatResolvedNodeRole,
) {
	if err == nil && !isNilResolvedNode(n) {
		b.visitNodeLocked(n, parentIdx, role)
	}
}

func (b *rawResolvedBuilder) dispatchDDLStmtLocked(n googlesql.ResolvedNode, idx uint32) {
	switch node := n.(type) {
	case *googlesql.ResolvedCreateViewStmt:
		b.withScanUsageLocked(ScanUsageDeferredDefinition, func() {
			b.extractCreateViewBaseLocked(idx, node.ResolvedCreateViewBase)
		})
	case *googlesql.ResolvedCreateMaterializedViewStmt:
		b.withScanUsageLocked(ScanUsageDeferredDefinition, func() {
			b.extractCreateViewBaseLocked(idx, node.ResolvedCreateViewBase)
			rs, err := node.ReplicaSource()
			b.visitOptionalNodeLocked(rs, err, idx, ResolvedRoleInputScan)
			b.visitExprSliceLocked(idx, func() ([]googlesql.ResolvedExprNode, error) { return node.PartitionByList() })
			b.visitExprSliceLocked(idx, func() ([]googlesql.ResolvedExprNode, error) { return node.ClusterByList() })
		})
	case *googlesql.ResolvedCreateTableFunctionStmt:
		b.withScanUsageLocked(ScanUsageDeferredDefinition, func() {
			q, err := node.Query()
			b.visitOptionalNodeLocked(q, err, idx, ResolvedRoleQuery)
		})
	case *googlesql.ResolvedCreateTableStmt:
		b.extractCreateTableStmtLocked(idx, node)
	case *googlesql.ResolvedCreateSnapshotTableStmt:
		b.withScanUsageLocked(ScanUsageDDLMetadata, func() {
			cf, err := node.CloneFrom()
			b.visitOptionalNodeLocked(cf, err, idx, ResolvedRoleInputScan)
		})
	case *googlesql.ResolvedCloneDataStmt:
		b.withScanUsageLocked(ScanUsageDDLMetadata, func() {
			tt, ttErr := node.TargetTable()
			b.visitOptionalNodeLocked(tt, ttErr, idx, ResolvedRoleTargetScan)
			cf, cfErr := node.CloneFrom()
			b.visitOptionalNodeLocked(cf, cfErr, idx, ResolvedRoleInputScan)
		})
	default:
		b.withScanUsageLocked(ScanUsageDDLMetadata, func() {
			b.visitChildNodesLocked(n, idx)
		})
	}
}

func (b *rawResolvedBuilder) dispatchExprOrAuxLocked(n googlesql.ResolvedNode, idx uint32) bool {
	switch node := n.(type) {
	case *googlesql.ResolvedColumnRef:
		b.extractColumnRefLocked(idx, node)
	case *googlesql.ResolvedGetStructField:
		b.extractGetStructFieldLocked(idx, node)
	case *googlesql.ResolvedCast:
		b.extractCastLocked(idx, node)
	case *googlesql.ResolvedFunctionCall:
		b.extractFunctionCallLocked(idx, node.ResolvedFunctionCallBase, false, false, false)
	case *googlesql.ResolvedAggregateFunctionCall:
		b.extractAggregateFunctionCallLocked(idx, node)
	case *googlesql.ResolvedAnalyticFunctionCall:
		b.extractAnalyticFunctionCallLocked(idx, node)
	case *googlesql.ResolvedSubqueryExpr:
		b.extractSubqueryExprLocked(idx, node)
	case *googlesql.ResolvedWithExpr:
		b.extractWithExprLocked(idx, node)
	case *googlesql.ResolvedLiteral:
		b.extractLiteralLocked(idx, node)
	case *googlesql.ResolvedConstant:
		b.extractConstantLocked(idx, node)
	case *googlesql.ResolvedSystemVariable:
		b.extractSysVarLocked(idx, node)
	case *googlesql.ResolvedParameter:
		b.extractParameterLocked(idx, node)
	case *googlesql.ResolvedOrderByItem:
		b.extractOrderByItemLocked(idx, node)
	case *googlesql.ResolvedAnalyticFunctionGroup:
		b.extractAnalyticFunctionGroupLocked(idx, node)
	case *googlesql.ResolvedComputedColumn:
		b.extractComputedColLocked(idx, node, false)
	case *googlesql.ResolvedDeferredComputedColumn:
		b.extractComputedColLocked(idx, node, true)
	default:
		return false
	}

	return true
}

func (b *rawResolvedBuilder) extractTableScanLocked(idx uint32, scan *googlesql.ResolvedTableScan) {
	tbl, tblErr := scan.Table()
	alias, _ := scan.Alias()
	readAsRowType, _ := scan.ReadAsRowType()

	var (
		meta         *catalog.TableMeta
		fullName     string
		isValueTable bool
		hasSysTime   bool
	)

	if tblErr == nil && !isNilResolvedNode(tbl) {
		fullName, _ = tbl.FullName()
		isValueTable, _ = tbl.IsValueTable()
		if b.cat != nil {
			if m, found := b.cat.LookupTable(tbl); found && m != nil {
				meta = m
			}
		}
	}

	scanUsage := b.scanUsage
	hasSysTime = b.visitTableScanSystemTimeLocked(idx, scan, scanUsage)

	if meta != nil && meta.Ref.FullName() != "" {
		fullName = meta.Ref.FullName()
	}

	spanStart, spanEnd, hasResolved := b.resolveTableScanSpan(idx)
	scanID := intToUint32(len(b.tableScans) + 1)

	isWildcard := meta != nil && strings.HasSuffix(meta.Ref.Table, "*")
	reqPart := meta != nil && meta.EffectiveRequirePartitionFilter()
	optPart := meta != nil && !reqPart && !isWildcard && meta.EffectivePartitioning() != nil
	hasCluster := meta != nil && !isWildcard && meta.Clustering != nil && len(meta.Clustering.Fields) > 0

	info := TableScanInfo{
		ScanID:            scanID,
		NodeIdx:           idx,
		Meta:              meta,
		FullName:          fullName,
		Alias:             alias,
		Start:             spanStart,
		End:               spanEnd,
		Usage:             scanUsage,
		HasResolvedSpan:   hasResolved,
		IsTemp:            meta != nil && meta.IsTemp,
		IsWildcard:        isWildcard,
		ReadAsRowType:     readAsRowType,
		IsValueTable:      isValueTable,
		ForSystemTime:     hasSysTime,
		PartitionField:    effectivePartitionFieldName(meta),
		PartitionRequired: reqPart,
		PartitionOptional: optPart,
		HasClustering:     hasCluster,
	}
	if meta != nil {
		info.TableRef = meta.Ref
	}

	colList, _ := scan.ColumnList()
	idxList, _ := scan.ColumnIndexList()
	tblColList, _ := scan.TableColumnList()
	b.populateTableScanColumnsLocked(&info, tbl, meta, colList, idxList, tblColList)

	b.exprs[idx].AuxIdx = intToUint32(len(b.tableScans))
	b.tableScans = append(b.tableScans, info)
}

func (b *rawResolvedBuilder) visitTableScanSystemTimeLocked(
	idx uint32,
	scan *googlesql.ResolvedTableScan,
	scanUsage TableScanUsage,
) bool {
	forSysTime, err := scan.ForSystemTimeExpr()
	if err != nil || isNilResolvedNode(forSysTime) {
		return false
	}

	if scanUsage == ScanUsageDDLMetadata {
		b.withScanUsageLocked(ScanUsageQueryRead, func() {
			b.visitNodeLocked(forSysTime, idx, ResolvedRoleOther)
		})

		return true
	}

	b.visitNodeLocked(forSysTime, idx, ResolvedRoleOther)

	return true
}

func (b *rawResolvedBuilder) populateTableScanColumnsLocked(
	info *TableScanInfo,
	tbl googlesql.TableNode,
	meta *catalog.TableMeta,
	colList []*googlesql.ResolvedColumn,
	idxList []int32,
	tblColList []googlesql.Googlesql_ColumnNode,
) {
	info.ColumnIDs = make([]int32, 0, len(colList))
	info.TableColNames = make([]string, 0, len(colList))
	info.IsPseudo = make([]bool, 0, len(colList))

	for i, rc := range colList {
		if isNilResolvedNode(rc) {
			continue
		}

		colID := b.internColLocked(rc)
		colName := b.columnName(colID)
		isPseudo := false

		if !isNilResolvedNode(tbl) {
			if tblCol := resolveScanTableColumn(tbl, i, idxList, tblColList); !isNilResolvedNode(tblCol) {
				if tn, nErr := tblCol.Name(); nErr == nil && tn != "" {
					colName = tn
				}
				if ps, pErr := tblCol.IsPseudoColumn(); pErr == nil {
					isPseudo = ps
				}
			}
		}

		b.enrichColumnFromTableMeta(colID, colName, isPseudo, meta)
		info.ColumnIDs = append(info.ColumnIDs, colID)
		info.TableColNames = append(info.TableColNames, colName)
		info.IsPseudo = append(info.IsPseudo, isPseudo)
	}
}

func (b *rawResolvedBuilder) resolveTableScanSpan(nodeIdx uint32) (start, end uint32, hasResolved bool) {
	e := b.exprs[nodeIdx]
	if e.Start < e.End && (b.sqlLen == 0 || e.End <= b.sqlLen) {
		return e.Start, e.End, true
	}

	return 0, b.sqlLen, false
}

func (b *rawResolvedBuilder) extractFilterScanLocked(
	idx uint32,
	kind googlesql.ResolvedNodeKind,
	node *googlesql.ResolvedFilterScan,
) {
	if inScan, err := node.InputScan(); err == nil {
		b.visitNodeLocked(inScan, idx, ResolvedRoleInputScan)
	}

	if fe, err := node.FilterExpr(); err == nil && !isNilResolvedNode(fe) {
		feIdx := b.visitNodeLocked(fe, idx, ResolvedRoleFilterExpr)
		if feIdx != InvalidNode {
			b.predicateRoots = append(b.predicateRoots, PredicateRootInfo{
				OwnerNodeIdx: idx,
				OwnerKind:    kind,
				ExprID:       feIdx,
			})
		}
	}
}

func (b *rawResolvedBuilder) extractJoinScanLocked(
	idx uint32,
	kind googlesql.ResolvedNodeKind,
	node *googlesql.ResolvedJoinScan,
) {
	joinType, _ := node.JoinType()
	hasUsing, _ := node.HasUsing()
	isLateral, _ := node.IsLateral()

	if hasUsing {
		b.exprs[idx].Flags |= ResolvedExprFlagUsing
	}
	if isLateral {
		b.exprs[idx].Flags |= ResolvedExprFlagLateral
	}

	var leftColIDs, rightColIDs []int32
	leftNode := InvalidNode
	if ls, err := node.LeftScan(); err == nil && !isNilResolvedNode(ls) {
		leftColIDs = b.collectScanColIDsLocked(ls)
		leftNode = b.visitNodeLocked(ls, idx, ResolvedRoleLeftScan)
	}

	rightNode := InvalidNode
	if rs, err := node.RightScan(); err == nil && !isNilResolvedNode(rs) {
		rightColIDs = b.collectScanColIDsLocked(rs)
		rightNode = b.visitNodeLocked(rs, idx, ResolvedRoleRightScan)
	}

	joinExprIdx := InvalidNode
	if je, err := node.JoinExpr(); err == nil && !isNilResolvedNode(je) {
		joinExprIdx = b.visitNodeLocked(je, idx, ResolvedRoleJoinExpr)
		if joinExprIdx != InvalidNode {
			b.predicateRoots = append(b.predicateRoots, PredicateRootInfo{
				OwnerNodeIdx: idx,
				OwnerKind:    kind,
				ExprID:       joinExprIdx,
			})
		}
	}

	outColIDs := b.collectScanColIDsLocked(node)
	b.exprs[idx].AuxIdx = intToUint32(len(b.joinScans))
	b.joinScans = append(b.joinScans, JoinScanInfo{
		NodeIdx:       idx,
		Start:         b.exprs[idx].Start,
		End:           b.exprs[idx].End,
		JoinType:      joinType,
		HasUsing:      hasUsing,
		IsLateral:     isLateral,
		LeftScanNode:  leftNode,
		RightScanNode: rightNode,
		JoinExprID:    joinExprIdx,
		OutputColIDs:  outColIDs,
		LeftColIDs:    leftColIDs,
		RightColIDs:   rightColIDs,
	})
}

func (b *rawResolvedBuilder) extractProjectScanLocked(idx uint32, node *googlesql.ResolvedProjectScan) {
	if inScan, err := node.InputScan(); err == nil {
		b.visitNodeLocked(inScan, idx, ResolvedRoleInputScan)
	}

	if exprList, err := node.ExprList(); err == nil {
		for _, cc := range exprList {
			b.visitNodeLocked(cc, idx, ResolvedRoleComputedExpr)
		}
	}
}

func (b *rawResolvedBuilder) extractAggregateScanLocked(idx uint32, node *googlesql.ResolvedAggregateScan) {
	if inScan, err := node.InputScan(); err == nil {
		b.visitNodeLocked(inScan, idx, ResolvedRoleInputScan)
	}

	groups, gErr := node.GroupByList()
	aggs, aErr := node.AggregateList()

	// Visit AggregateList before GroupByList so SQL order is preserved for both
	// classic SELECT <aggs> ... GROUP BY <groups> and pipe |> AGGREGATE <aggs> GROUP BY <groups>.
	if aErr == nil {
		b.visitAggregateCallsLocked(idx, aggs)
	}
	var (
		groupByColIDs  []int32
		groupByAuxIdxs []uint32
	)
	if gErr == nil {
		groupByColIDs, groupByAuxIdxs = b.visitAggregateGroupsLocked(idx, groups)
	}

	b.markAggregateGroupingNullabilityLocked(node, groupByColIDs, groupByAuxIdxs)

	if gcalls, err := node.GroupingCallList(); err == nil {
		for _, gc := range gcalls {
			b.visitNodeLocked(gc, idx, ResolvedRoleOther)
		}
	}
}

func (b *rawResolvedBuilder) visitAggregateCallsLocked(
	idx uint32,
	aggs []googlesql.ResolvedComputedColumnBaseNode,
) {
	for _, cc := range aggs {
		ccIdx := b.visitNodeLocked(cc, idx, ResolvedRoleComputedExpr)
		if ccIdx != InvalidNode {
			aux := b.exprs[ccIdx].AuxIdx
			if aux != InvalidNode && int(aux) < len(b.computedCols) {
				b.computedCols[aux].Kind = ComputedColKindAggregate
				b.computedCols[aux].OwnerNodeIdx = idx
			}
		}
	}
}

func (b *rawResolvedBuilder) extractAnalyticScanLocked(idx uint32, node *googlesql.ResolvedAnalyticScan) {
	if inScan, err := node.InputScan(); err == nil && !isNilResolvedNode(inScan) {
		b.visitNodeLocked(inScan, idx, ResolvedRoleInputScan)
	}

	if groups, err := node.FunctionGroupList(); err == nil {
		for _, grp := range groups {
			b.visitNodeLocked(grp, idx, ResolvedRoleOther)
		}
	}
}

func (b *rawResolvedBuilder) extractAnalyticFunctionGroupLocked(idx uint32, grp *googlesql.ResolvedAnalyticFunctionGroup) {
	if pb, err := grp.PartitionBy(); err == nil && !isNilResolvedNode(pb) {
		b.visitNodeLocked(pb, idx, ResolvedRoleWindowPartition)
	}

	if ob, err := grp.OrderBy(); err == nil && !isNilResolvedNode(ob) {
		b.visitNodeLocked(ob, idx, ResolvedRoleWindowOrder)
	}

	if fns, err := grp.AnalyticFunctionList(); err == nil {
		for _, cc := range fns {
			ccIdx := b.visitNodeLocked(cc, idx, ResolvedRoleComputedExpr)
			if ccIdx != InvalidNode {
				aux := b.exprs[ccIdx].AuxIdx
				if aux != InvalidNode && int(aux) < len(b.computedCols) {
					b.computedCols[aux].Kind = ComputedColKindWindow
					b.computedCols[aux].OwnerNodeIdx = idx
				}
			}
		}
	}
}

func (b *rawResolvedBuilder) extractConstantLocked(idx uint32, node *googlesql.ResolvedConstant) {
	b.exprs[idx].Flags |= ResolvedExprFlagIsConstant
	if b.forLint {
		return
	}

	if cn, err := node.Constant(); err == nil && !isNilResolvedNode(cn) {
		if name, nErr := cn.FullName(); nErr == nil && name != "" {
			b.exprs[idx].StrIdx = b.internString(name)
		}
	}
}

func (b *rawResolvedBuilder) extractSysVarLocked(idx uint32, node *googlesql.ResolvedSystemVariable) {
	if b.forLint {
		return
	}

	if parts, err := node.NamePath(); err == nil && len(parts) > 0 {
		b.exprs[idx].StrIdx = b.internString("@@" + strings.Join(parts, "."))
	}
}

func (b *rawResolvedBuilder) extractParameterLocked(idx uint32, node *googlesql.ResolvedParameter) {
	if b.forLint {
		return
	}

	if name, err := node.Name(); err == nil && name != "" {
		b.exprs[idx].StrIdx = b.internString(name)
	} else {
		b.exprs[idx].Flags |= ResolvedExprFlagPositional
	}
}

func (b *rawResolvedBuilder) extractOrderByItemLocked(idx uint32, node *googlesql.ResolvedOrderByItem) {
	if cr, err := node.ColumnRef(); err == nil && !isNilResolvedNode(cr) {
		crIdx := b.visitNodeLocked(cr, idx, ResolvedRoleOther)
		if crIdx != InvalidNode {
			b.exprs[idx].ColID = b.exprs[crIdx].ColID
		}
	}
}

func (b *rawResolvedBuilder) visitAggregateGroupsLocked(
	idx uint32,
	groups []*googlesql.ResolvedComputedColumn,
) (colIDs []int32, auxIdxs []uint32) {
	colIDs = make([]int32, 0, len(groups))
	auxIdxs = make([]uint32, 0, len(groups))
	for _, cc := range groups {
		ccIdx := b.visitNodeLocked(cc, idx, ResolvedRoleComputedExpr)
		if ccIdx != InvalidNode {
			aux := b.exprs[ccIdx].AuxIdx
			if aux != InvalidNode && int(aux) < len(b.computedCols) {
				b.computedCols[aux].IsAggregateGroup = true
				b.computedCols[aux].OwnerNodeIdx = idx
				colIDs = append(colIDs, b.computedCols[aux].ColID)
				auxIdxs = append(auxIdxs, aux)
			}
		}
	}

	return colIDs, auxIdxs
}

func (b *rawResolvedBuilder) markAggregateGroupingNullabilityLocked(
	node *googlesql.ResolvedAggregateScan,
	groupByColIDs []int32,
	groupByAuxIdxs []uint32,
) {
	if len(groupByColIDs) == 0 {
		return
	}

	gsets, gsErr := node.GroupingSetList()
	rollupCols, rcErr := node.RollupColumnList()
	gcalls, gcErr := node.GroupingCallList()

	hasGSets := gsErr == nil && len(gsets) > 0
	hasRollup := rcErr == nil && len(rollupCols) > 0
	hasGCalls := gcErr == nil && len(gcalls) > 0
	if !hasGSets && !hasRollup && !hasGCalls {
		return
	}

	nullified := make(map[int32]bool, len(groupByColIDs))
	switch {
	case hasGSets:
		b.collectGroupingSetNullifiedColsLocked(gsets, groupByColIDs, nullified)
	case hasRollup:
		b.collectColRefSliceIDsLocked(rollupCols, groupByColIDs, nullified)
	case hasGCalls:
		b.collectGroupingCallNullifiedColsLocked(gcalls, nullified)
	}

	for i, aux := range groupByAuxIdxs {
		if nullified[groupByColIDs[i]] {
			b.computedCols[aux].IsGroupingSetNullified = true
		}
	}
}

func (b *rawResolvedBuilder) collectGroupingCallNullifiedColsLocked(
	gcalls []*googlesql.ResolvedGroupingCall,
	nullified map[int32]bool,
) {
	for _, gc := range gcalls {
		if isNilResolvedNode(gc) {
			continue
		}
		ref, err := gc.GroupByColumn()
		if err != nil || isNilResolvedNode(ref) {
			continue
		}
		if col, cErr := ref.Column(); cErr == nil && !isNilResolvedNode(col) {
			if cid := b.internColLocked(col); cid != 0 {
				nullified[cid] = true
			}
		}
	}
}

func (b *rawResolvedBuilder) collectGroupingSetNullifiedColsLocked(
	gsets []googlesql.ResolvedGroupingSetBaseNode,
	groupByColIDs []int32,
	nullified map[int32]bool,
) {
	counts := make(map[int32]int, len(groupByColIDs))
	expandedSets := 0
	allExpanded := true

	for _, item := range gsets {
		expanded, ok := b.recordGroupingSetItemLocked(item, counts, groupByColIDs, nullified)
		if !ok {
			markAllGroupColsNullified(groupByColIDs, nullified)
			return
		}
		if expanded {
			expandedSets++
		} else {
			allExpanded = false
		}
	}

	if !allExpanded {
		if len(gsets) > 1 {
			markAllGroupColsNullified(groupByColIDs, nullified)
		}
		return
	}

	for _, cid := range groupByColIDs {
		if counts[cid] < expandedSets {
			nullified[cid] = true
		}
	}
}

func (b *rawResolvedBuilder) recordGroupingSetItemLocked(
	item googlesql.ResolvedGroupingSetBaseNode,
	counts map[int32]int,
	groupByColIDs []int32,
	nullified map[int32]bool,
) (expanded, ok bool) {
	if isNilResolvedNode(item) {
		return false, true
	}

	switch gs := item.(type) {
	case *googlesql.ResolvedGroupingSet:
		cols, err := gs.GroupByColumnList()
		if err != nil {
			return false, false
		}
		b.countUniqueGroupingSetColsLocked(cols, counts)

		return true, true
	case *googlesql.ResolvedRollup:
		mcs, err := gs.RollupColumnList()
		if err != nil {
			return false, false
		}
		b.collectMultiColNullifiedLocked(mcs, groupByColIDs, nullified)

		return false, true
	case *googlesql.ResolvedCube:
		mcs, err := gs.CubeColumnList()
		if err != nil {
			return false, false
		}
		b.collectMultiColNullifiedLocked(mcs, groupByColIDs, nullified)

		return false, true
	default:
		return false, false
	}
}

func (b *rawResolvedBuilder) countUniqueGroupingSetColsLocked(
	refs []*googlesql.ResolvedColumnRef,
	counts map[int32]int,
) {
	seen := make(map[int32]bool, len(refs))
	for _, ref := range refs {
		if isNilResolvedNode(ref) {
			continue
		}
		col, err := ref.Column()
		if err != nil || isNilResolvedNode(col) {
			continue
		}
		if cid := b.internColLocked(col); cid != 0 && !seen[cid] {
			seen[cid] = true
			counts[cid]++
		}
	}
}

func (b *rawResolvedBuilder) collectMultiColNullifiedLocked(
	mcs []*googlesql.ResolvedGroupingSetMultiColumn,
	groupByColIDs []int32,
	nullified map[int32]bool,
) {
	for _, mc := range mcs {
		if isNilResolvedNode(mc) {
			continue
		}
		cols, err := mc.ColumnList()
		if err != nil {
			markAllGroupColsNullified(groupByColIDs, nullified)
			return
		}
		b.collectColRefSliceIDsLocked(cols, groupByColIDs, nullified)
	}
}

func (b *rawResolvedBuilder) collectColRefSliceIDsLocked(
	refs []*googlesql.ResolvedColumnRef,
	groupByColIDs []int32,
	nullified map[int32]bool,
) {
	for _, ref := range refs {
		if isNilResolvedNode(ref) {
			continue
		}
		col, err := ref.Column()
		if err != nil || isNilResolvedNode(col) {
			markAllGroupColsNullified(groupByColIDs, nullified)
			return
		}
		if cid := b.internColLocked(col); cid != 0 {
			nullified[cid] = true
		}
	}
}

func markAllGroupColsNullified(groupByColIDs []int32, nullified map[int32]bool) {
	for _, cid := range groupByColIDs {
		if cid != 0 {
			nullified[cid] = true
		}
	}
}

func (b *rawResolvedBuilder) extractWithScanLocked(idx uint32, node *googlesql.ResolvedWithScan) {
	if rec, err := node.Recursive(); err == nil && rec {
		b.exprs[idx].Flags |= ResolvedExprFlagRecursive
	}

	if entries, err := node.WithEntryList(); err == nil {
		for _, entry := range entries {
			b.visitNodeLocked(entry, idx, ResolvedRoleOther)
		}
	}

	if query, err := node.Query(); err == nil {
		b.visitNodeLocked(query, idx, ResolvedRoleQuery)
	}
}

func (b *rawResolvedBuilder) extractWithEntryLocked(idx uint32, node *googlesql.ResolvedWithEntry) {
	qname, _ := node.WithQueryName()
	var subColIDs []int32
	subNode := InvalidNode

	if sub, err := node.WithSubquery(); err == nil && !isNilResolvedNode(sub) {
		subColIDs = b.collectScanColIDsLocked(sub)
		subNode = b.visitNodeLocked(sub, idx, ResolvedRoleSubqueryScan)
	}

	if qname != "" {
		b.exprs[idx].AuxIdx = intToUint32(len(b.withEntries))
		b.withEntries = append(b.withEntries, WithEntryInfo{
			NodeIdx:      idx,
			Name:         qname,
			LowerName:    strings.ToLower(qname),
			SubqueryNode: subNode,
			OutputColIDs: subColIDs,
		})
	}
}

func (b *rawResolvedBuilder) extractWithRefScanLocked(idx uint32, node *googlesql.ResolvedWithRefScan) {
	qname, _ := node.WithQueryName()
	colIDs := b.collectScanColIDsLocked(node)

	b.exprs[idx].AuxIdx = intToUint32(len(b.withRefs))
	b.withRefs = append(b.withRefs, WithRefInfo{
		NodeIdx:   idx,
		Name:      qname,
		LowerName: strings.ToLower(qname),
		ColIDs:    colIDs,
	})
}

func (b *rawResolvedBuilder) extractSetOpScanLocked(idx uint32, node *googlesql.ResolvedSetOperationScan) {
	opType, _ := node.OpType()
	matchMode, _ := node.ColumnMatchMode()
	propMode, _ := node.ColumnPropagationMode()
	outColIDs := b.collectScanColIDsLocked(node)

	items, _ := node.InputItemList()
	inLists := make([][]int32, 0, len(items))
	for _, item := range items {
		if isNilResolvedNode(item) {
			continue
		}

		inCols, _ := item.OutputColumnList()
		ids := make([]int32, 0, len(inCols))
		for _, rc := range inCols {
			ids = append(ids, b.internColLocked(rc))
		}
		inLists = append(inLists, ids)

		if scan, err := item.Scan(); err == nil && !isNilResolvedNode(scan) {
			b.visitNodeLocked(scan, idx, ResolvedRoleInputScan)
		}
	}

	b.exprs[idx].AuxIdx = intToUint32(len(b.setOps))
	b.setOps = append(b.setOps, SetOpInfo{
		NodeIdx:         idx,
		OpType:          opType,
		MatchMode:       matchMode,
		PropagationMode: propMode,
		OutputColIDs:    outColIDs,
		InputColIDLists: inLists,
	})
}

func (b *rawResolvedBuilder) extractRecursiveScanLocked(idx uint32, node *googlesql.ResolvedRecursiveScan) {
	opType, _ := node.OpType()
	outColIDs := b.collectScanColIDsLocked(node)

	b.recScanStack = append(b.recScanStack, idx)
	defer func() {
		b.recScanStack = b.recScanStack[:len(b.recScanStack)-1]
	}()

	nonRecNode := InvalidNode
	var nonRecColIDs []int32
	if item, err := node.NonRecursiveTerm(); err == nil && !isNilResolvedNode(item) {
		nonRecColIDs = b.collectColIDsFromSliceLocked(func() ([]*googlesql.ResolvedColumn, error) {
			return item.OutputColumnList()
		})
		if scan, sErr := item.Scan(); sErr == nil && !isNilResolvedNode(scan) {
			nonRecNode = b.visitNodeLocked(scan, idx, ResolvedRoleInputScan)
		}
	}

	recNode := InvalidNode
	var recColIDs []int32
	if item, err := node.RecursiveTerm(); err == nil && !isNilResolvedNode(item) {
		recColIDs = b.collectColIDsFromSliceLocked(func() ([]*googlesql.ResolvedColumn, error) {
			return item.OutputColumnList()
		})
		if scan, sErr := item.Scan(); sErr == nil && !isNilResolvedNode(scan) {
			recNode = b.visitNodeLocked(scan, idx, ResolvedRoleInputScan)
		}
	}

	if mod, err := node.RecursionDepthModifier(); err == nil && !isNilResolvedNode(mod) {
		b.visitNodeLocked(mod, idx, ResolvedRoleOther)
	}

	b.exprs[idx].AuxIdx = intToUint32(len(b.recursiveScans))
	b.recursiveScans = append(b.recursiveScans, RecursiveScanInfo{
		NodeIdx:            idx,
		OpType:             opType,
		OutputColIDs:       outColIDs,
		NonRecursiveColIDs: nonRecColIDs,
		RecursiveColIDs:    recColIDs,
		NonRecursiveNode:   nonRecNode,
		RecursiveNode:      recNode,
	})
}

func (b *rawResolvedBuilder) extractRecursiveRefScanLocked(idx uint32, node *googlesql.ResolvedRecursiveRefScan) {
	colIDs := b.collectScanColIDsLocked(node)
	recScanNode := InvalidNode
	if len(b.recScanStack) > 0 {
		recScanNode = b.recScanStack[len(b.recScanStack)-1]
	}

	b.exprs[idx].AuxIdx = intToUint32(len(b.recursiveRefs))
	b.recursiveRefs = append(b.recursiveRefs, RecursiveRefInfo{
		NodeIdx:           idx,
		RecursiveScanNode: recScanNode,
		ColIDs:            colIDs,
	})
}

func (b *rawResolvedBuilder) extractArrayScanLocked(idx uint32, node *googlesql.ResolvedArrayScan) {
	isOuter, _ := node.IsOuter()
	if isOuter {
		b.exprs[idx].Flags |= ResolvedExprFlagOuter
	}

	inNode := InvalidNode
	if inScan, err := node.InputScan(); err == nil && !isNilResolvedNode(inScan) {
		inNode = b.visitNodeLocked(inScan, idx, ResolvedRoleInputScan)
	}

	arrExprIDs := b.visitArrayExprsLocked(idx, node)
	firstArr := InvalidNode
	if len(arrExprIDs) > 0 {
		firstArr = arrExprIDs[0]
	}

	elemIDs := b.collectArrayElemColIDsLocked(node)
	firstElem := int32(0)
	if len(elemIDs) > 0 {
		firstElem = elemIDs[0]
	}

	var offsetColID int32
	if holder, err := node.ArrayOffsetColumn(); err == nil && !isNilResolvedNode(holder) {
		if col, cErr := holder.Column(); cErr == nil && !isNilResolvedNode(col) {
			offsetColID = b.internColLocked(col)
		}
	}

	joinExprID := InvalidNode
	if je, err := node.JoinExpr(); err == nil && !isNilResolvedNode(je) {
		joinExprID = b.visitNodeLocked(je, idx, ResolvedRoleJoinExpr)
		if joinExprID != InvalidNode {
			b.predicateRoots = append(b.predicateRoots, PredicateRootInfo{
				OwnerNodeIdx: idx,
				OwnerKind:    googlesql.ResolvedNodeKindResolvedArrayScan,
				ExprID:       joinExprID,
			})
		}
	}

	b.exprs[idx].AuxIdx = intToUint32(len(b.arrayScans))
	b.arrayScans = append(b.arrayScans, ArrayScanInfo{
		NodeIdx:       idx,
		Start:         b.exprs[idx].Start,
		End:           b.exprs[idx].End,
		InputScanNode: inNode,
		ElemColID:     firstElem,
		ElementColIDs: elemIDs,
		OffsetColID:   offsetColID,
		ArrayExprID:   firstArr,
		ArrayExprIDs:  arrExprIDs,
		JoinExprID:    joinExprID,
		IsOuter:       isOuter,
	})
}

func (b *rawResolvedBuilder) visitArrayExprsLocked(idx uint32, node *googlesql.ResolvedArrayScan) []uint32 {
	exprList, err := node.ArrayExprList()
	if err == nil && len(exprList) > 0 {
		ids := make([]uint32, 0, len(exprList))
		for _, ae := range exprList {
			if id := b.visitNodeLocked(ae, idx, ResolvedRoleArrayExpr); id != InvalidNode {
				ids = append(ids, id)
			}
		}

		return ids
	}

	if ae, aErr := node.ArrayExpr(); aErr == nil && !isNilResolvedNode(ae) {
		if id := b.visitNodeLocked(ae, idx, ResolvedRoleArrayExpr); id != InvalidNode {
			return []uint32{id}
		}
	}

	return nil
}

func (b *rawResolvedBuilder) collectArrayElemColIDsLocked(node *googlesql.ResolvedArrayScan) []int32 {
	if cols, err := node.ElementColumnList(); err == nil && len(cols) > 0 {
		ids := make([]int32, 0, len(cols))
		for _, c := range cols {
			if id := b.internColLocked(c); id != 0 {
				ids = append(ids, id)
			}
		}

		return ids
	}

	if c, err := node.ElementColumn(); err == nil && !isNilResolvedNode(c) {
		if id := b.internColLocked(c); id != 0 {
			return []int32{id}
		}
	}

	return nil
}

func (b *rawResolvedBuilder) extractGraphTableScanLocked(idx uint32, node *googlesql.ResolvedGraphTableScan) {
	if inScan, err := node.InputScan(); err == nil && !isNilResolvedNode(inScan) {
		b.visitNodeLocked(inScan, idx, ResolvedRoleInputScan)
	}

	if shapes, err := node.ShapeExprList(); err == nil {
		for _, cc := range shapes {
			b.visitNodeLocked(cc, idx, ResolvedRoleComputedExpr)
		}
	}
}

func (b *rawResolvedBuilder) recordTVFNameLocked(idx uint32, node *googlesql.ResolvedTVFScan) {
	if b.forLint {
		return
	}

	if tvf, err := node.Tvf(); err == nil && !isNilResolvedNode(tvf) {
		if name, nErr := tvf.FullName(false); nErr == nil && name != "" {
			b.exprs[idx].StrIdx = b.internString(name)
		}
	}
}

func (b *rawResolvedBuilder) extractTVFScanLocked(idx uint32, node *googlesql.ResolvedTVFScan) {
	b.recordTVFNameLocked(idx, node)

	args, err := node.ArgumentList()
	if err != nil {
		return
	}

	for _, arg := range args {
		if isNilResolvedNode(arg) {
			continue
		}

		if s, sErr := arg.Scan(); sErr == nil && !isNilResolvedNode(s) {
			b.visitNodeLocked(s, idx, ResolvedRoleInputScan)
		}

		if e, eErr := arg.Expr(); eErr == nil && !isNilResolvedNode(e) {
			b.visitNodeLocked(e, idx, ResolvedRoleOther)
		}

		if lam, lErr := arg.InlineLambda(); lErr == nil && !isNilResolvedNode(lam) {
			b.visitNodeLocked(lam, idx, ResolvedRoleOther)
		}
	}
}

func (b *rawResolvedBuilder) extractGraphPathScanLocked(idx uint32, node *googlesql.ResolvedGraphPathScan) {
	info := GraphPathScanInfo{
		NodeIdx:          idx,
		Start:            b.exprs[idx].Start,
		End:              b.exprs[idx].End,
		LowerBoundExprID: InvalidNode,
		UpperBoundExprID: InvalidNode,
		FilterExprID:     InvalidNode,
	}

	if q, err := node.Quantifier(); err == nil && !isNilResolvedNode(q) {
		info.HasQuantifier = true
		if lb, lErr := q.LowerBound(); lErr == nil && !isNilResolvedNode(lb) {
			info.HasLowerBound = true
			info.LowerBoundExprID = b.visitNodeLocked(lb, idx, ResolvedRoleOther)
		}
		if ub, uErr := q.UpperBound(); uErr == nil && !isNilResolvedNode(ub) {
			info.HasUpperBound = true
			info.UpperBoundExprID = b.visitNodeLocked(ub, idx, ResolvedRoleOther)
		}
	}

	if pm, err := node.PathMode(); err == nil && !isNilResolvedNode(pm) {
		info.HasPathMode = true
		if mode, mErr := pm.PathMode(); mErr == nil {
			info.PathMode = mode
		}
	}

	if fe, err := node.FilterExpr(); err == nil && !isNilResolvedNode(fe) {
		info.FilterExprID = b.visitNodeLocked(fe, idx, ResolvedRoleFilterExpr)
	}

	if scans, err := node.InputScanList(); err == nil {
		for _, s := range scans {
			b.visitNodeLocked(s, idx, ResolvedRoleInputScan)
		}
	}

	b.exprs[idx].AuxIdx = intToUint32(len(b.graphPathScans))
	b.graphPathScans = append(b.graphPathScans, info)
}

func (b *rawResolvedBuilder) extractQueryStmtLocked(idx uint32, node *googlesql.ResolvedQueryStmt) {
	if isVT, err := node.IsValueTable(); err == nil && isVT {
		b.isValueTable = true
		b.exprs[idx].Flags |= ResolvedExprFlagOuter
	}

	if outCols, err := node.OutputColumnList(); err == nil {
		b.appendOutputColumnsLocked(outCols, b.isValueTable)
	}

	if q, err := node.Query(); err == nil {
		b.visitNodeLocked(q, idx, ResolvedRoleQuery)
	}
}

func (b *rawResolvedBuilder) extractCTASStmtLocked(idx uint32, node *googlesql.ResolvedCreateTableAsSelectStmt) {
	isVT, _ := node.IsValueTable()
	if isVT {
		b.isValueTable = true
	}

	if outCols, err := node.OutputColumnList(); err == nil {
		b.appendOutputColumnsLocked(outCols, isVT)
	}

	if q, err := node.Query(); err == nil {
		b.visitNodeLocked(q, idx, ResolvedRoleQuery)
	}

	b.visitExprSliceLocked(idx, func() ([]googlesql.ResolvedExprNode, error) { return node.PartitionByList() })
	b.visitExprSliceLocked(idx, func() ([]googlesql.ResolvedExprNode, error) { return node.ClusterByList() })
}

func (b *rawResolvedBuilder) extractCreateViewBaseLocked(idx uint32, node *googlesql.ResolvedCreateViewBase) {
	if isNilResolvedNode(node) {
		return
	}

	isVT, _ := node.IsValueTable()
	if isVT {
		b.isValueTable = true
	}

	if outCols, err := node.OutputColumnList(); err == nil {
		b.appendOutputColumnsLocked(outCols, isVT)
	}

	if q, err := node.Query(); err == nil {
		b.visitNodeLocked(q, idx, ResolvedRoleQuery)
	}
}

func (b *rawResolvedBuilder) extractCreateTableStmtLocked(idx uint32, node *googlesql.ResolvedCreateTableStmt) {
	b.withScanUsageLocked(ScanUsageDDLMetadata, func() {
		if cf, err := node.CloneFrom(); err == nil && !isNilResolvedNode(cf) {
			b.visitNodeLocked(cf, idx, ResolvedRoleInputScan)
		}

		if cf, err := node.CopyFrom(); err == nil && !isNilResolvedNode(cf) {
			b.visitNodeLocked(cf, idx, ResolvedRoleInputScan)
		}
	})

	b.visitExprSliceLocked(idx, func() ([]googlesql.ResolvedExprNode, error) { return node.PartitionByList() })
	b.visitExprSliceLocked(idx, func() ([]googlesql.ResolvedExprNode, error) { return node.ClusterByList() })
}

func (b *rawResolvedBuilder) extractPipeIfScanLocked(idx uint32, node *googlesql.ResolvedPipeIfScan) {
	if inScan, err := node.InputScan(); err == nil {
		b.visitNodeLocked(inScan, idx, ResolvedRoleInputScan)
	}

	if selScan, err := node.GetSelectedCaseScan(); err == nil && !isNilResolvedNode(selScan) {
		b.visitNodeLocked(selScan, idx, ResolvedRoleOther)
	}
}

func (b *rawResolvedBuilder) extractDeleteStmtLocked(
	idx uint32,
	kind googlesql.ResolvedNodeKind,
	node *googlesql.ResolvedDeleteStmt,
) {
	if ts, err := node.TableScan(); err == nil {
		b.withScanUsageLocked(ScanUsageDMLReadWriteTarget, func() {
			b.visitNodeLocked(ts, idx, ResolvedRoleTargetScan)
		})
	}

	if we, err := node.WhereExpr(); err == nil && !isNilResolvedNode(we) {
		weIdx := b.visitNodeLocked(we, idx, ResolvedRoleWhereExpr)
		if weIdx != InvalidNode {
			b.predicateRoots = append(b.predicateRoots, PredicateRootInfo{
				OwnerNodeIdx: idx,
				OwnerKind:    kind,
				ExprID:       weIdx,
			})
		}
	}

	if !b.forLint {
		if holder, err := node.ArrayOffsetColumn(); err == nil && !isNilResolvedNode(holder) {
			if col, cErr := holder.Column(); cErr == nil && !isNilResolvedNode(col) {
				b.exprs[idx].ColID = b.internColLocked(col)
			}
		}
	}

	if ret, err := node.Returning(); err == nil && !isNilResolvedNode(ret) {
		b.visitNodeLocked(ret, idx, ResolvedRoleOther)
	}
}

func (b *rawResolvedBuilder) extractTruncateStmtLocked(
	idx uint32,
	kind googlesql.ResolvedNodeKind,
	node *googlesql.ResolvedTruncateStmt,
) {
	we, weErr := node.WhereExpr()
	hasWhere := weErr == nil && !isNilResolvedNode(we)

	if ts, err := node.TableScan(); err == nil {
		targetUsage := ScanUsageWriteOnlyTarget
		if hasWhere {
			targetUsage = ScanUsageDMLReadWriteTarget
		}
		b.withScanUsageLocked(targetUsage, func() {
			b.visitNodeLocked(ts, idx, ResolvedRoleTargetScan)
		})
	}

	if hasWhere {
		weIdx := b.visitNodeLocked(we, idx, ResolvedRoleWhereExpr)
		if weIdx != InvalidNode {
			b.predicateRoots = append(b.predicateRoots, PredicateRootInfo{
				OwnerNodeIdx: idx,
				OwnerKind:    kind,
				ExprID:       weIdx,
			})
		}
	}
}

func (b *rawResolvedBuilder) extractUpdateStmtLocked(
	idx uint32,
	kind googlesql.ResolvedNodeKind,
	node *googlesql.ResolvedUpdateStmt,
) {
	if ts, err := node.TableScan(); err == nil {
		b.withScanUsageLocked(ScanUsageDMLReadWriteTarget, func() {
			b.visitNodeLocked(ts, idx, ResolvedRoleTargetScan)
		})
	}

	if items, err := node.UpdateItemList(); err == nil {
		for _, item := range items {
			b.visitNodeLocked(item, idx, ResolvedRoleOther)
		}
	}

	if fs, err := node.FromScan(); err == nil && !isNilResolvedNode(fs) {
		b.visitNodeLocked(fs, idx, ResolvedRoleFromScan)
	}

	if we, err := node.WhereExpr(); err == nil && !isNilResolvedNode(we) {
		weIdx := b.visitNodeLocked(we, idx, ResolvedRoleWhereExpr)
		if weIdx != InvalidNode {
			b.predicateRoots = append(b.predicateRoots, PredicateRootInfo{
				OwnerNodeIdx: idx,
				OwnerKind:    kind,
				ExprID:       weIdx,
			})
		}
	}

	if !b.forLint {
		if holder, err := node.ArrayOffsetColumn(); err == nil && !isNilResolvedNode(holder) {
			if col, cErr := holder.Column(); cErr == nil && !isNilResolvedNode(col) {
				b.exprs[idx].ColID = b.internColLocked(col)
			}
		}
	}

	if ret, err := node.Returning(); err == nil && !isNilResolvedNode(ret) {
		b.visitNodeLocked(ret, idx, ResolvedRoleOther)
	}
}

func (b *rawResolvedBuilder) extractMergeStmtLocked(
	idx uint32,
	kind googlesql.ResolvedNodeKind,
	node *googlesql.ResolvedMergeStmt,
) {
	var targetScanID uint32
	if ts, err := node.TableScan(); err == nil && !isNilResolvedNode(ts) {
		var tsIdx uint32
		b.withScanUsageLocked(ScanUsageDMLReadWriteTarget, func() {
			tsIdx = b.visitNodeLocked(ts, idx, ResolvedRoleTargetScan)
		})
		if tsIdx != InvalidNode && b.exprs[tsIdx].AuxIdx != InvalidNode {
			targetScanID = b.exprs[tsIdx].AuxIdx + 1
		}
	}

	fromScanNode := InvalidNode
	if fs, err := node.FromScan(); err == nil && !isNilResolvedNode(fs) {
		fromScanNode = b.visitNodeLocked(fs, idx, ResolvedRoleFromScan)
	}

	mergeExprID := InvalidNode
	if me, err := node.MergeExpr(); err == nil && !isNilResolvedNode(me) {
		mergeExprID = b.visitNodeLocked(me, idx, ResolvedRoleMergeExpr)
		if mergeExprID != InvalidNode {
			b.predicateRoots = append(b.predicateRoots, PredicateRootInfo{
				OwnerNodeIdx: idx,
				OwnerKind:    kind,
				ExprID:       mergeExprID,
			})
		}
	}

	info := MergeStmtInfo{
		NodeIdx:      idx,
		TargetScanID: targetScanID,
		FromScanNode: fromScanNode,
		MergeExprID:  mergeExprID,
	}

	if whens, err := node.WhenClauseList(); err == nil {
		b.populateMergeWhensLocked(&info, idx, whens)
	}

	b.exprs[idx].AuxIdx = intToUint32(len(b.mergeStmts))
	b.mergeStmts = append(b.mergeStmts, info)
}

func (b *rawResolvedBuilder) populateMergeWhensLocked(
	info *MergeStmtInfo,
	mergeIdx uint32,
	whens []*googlesql.ResolvedMergeWhen,
) {
	info.Whens = make([]MergeWhenInfo, 0, len(whens))
	for _, w := range whens {
		if isNilResolvedNode(w) {
			continue
		}
		mw := b.extractMergeWhenLocked(mergeIdx, w)
		if mw.MatchType == googlesql.ResolvedMergeWhenEnums_MatchTypeNotMatchedBySource &&
			mw.ActionType == googlesql.ResolvedMergeWhenEnums_ActionTypeDelete {
			info.HasNotMatchedBySourceDelete = true
			if mw.MatchExprID == InvalidNode {
				info.HasUnguardedNotMatchedBySourceDelete = true
			}
		}
		info.Whens = append(info.Whens, mw)
	}
}

func (b *rawResolvedBuilder) extractMergeWhenLocked(
	parentIdx uint32,
	w *googlesql.ResolvedMergeWhen,
) MergeWhenInfo {
	matchType, _ := w.MatchType()
	actionType, _ := w.ActionType()
	wIdx := b.allocNode(googlesql.ResolvedNodeKindResolvedMergeWhen, parentIdx, ResolvedRoleOther, 0, 0, 0)

	matchExprID := InvalidNode
	if me, err := w.MatchExpr(); err == nil && !isNilResolvedNode(me) {
		matchExprID = b.visitNodeLocked(me, wIdx, ResolvedRoleMatchExpr)
	}

	var insertColIDs []int32
	if cols, err := w.InsertColumnList(); err == nil {
		for _, c := range cols {
			if id := b.internColLocked(c); id != 0 {
				insertColIDs = append(insertColIDs, id)
			}
		}
	}

	if row, err := w.InsertRow(); err == nil && !isNilResolvedNode(row) {
		b.visitNodeLocked(row, wIdx, ResolvedRoleOther)
	}

	updateCount := 0
	if items, err := w.UpdateItemList(); err == nil {
		updateCount = len(items)
		for _, item := range items {
			b.visitNodeLocked(item, wIdx, ResolvedRoleOther)
		}
	}

	b.finishNode(wIdx)

	return MergeWhenInfo{
		MatchType:       matchType,
		ActionType:      actionType,
		MatchExprID:     matchExprID,
		InsertColIDs:    insertColIDs,
		UpdateItemCount: updateCount,
	}
}

func (b *rawResolvedBuilder) extractInsertStmtLocked(idx uint32, node *googlesql.ResolvedInsertStmt) {
	var targetScanID uint32
	if ts, err := node.TableScan(); err == nil && !isNilResolvedNode(ts) {
		var tsIdx uint32
		b.withScanUsageLocked(ScanUsageWriteOnlyTarget, func() {
			tsIdx = b.visitNodeLocked(ts, idx, ResolvedRoleTargetScan)
		})
		if tsIdx != InvalidNode && b.exprs[tsIdx].AuxIdx != InvalidNode {
			targetScanID = b.exprs[tsIdx].AuxIdx + 1
		}
	}

	insertColIDs := b.collectColIDsFromSliceLocked(func() ([]*googlesql.ResolvedColumn, error) {
		return node.InsertColumnList()
	})

	queryNode := InvalidNode
	if q, err := node.Query(); err == nil && !isNilResolvedNode(q) {
		queryNode = b.visitNodeLocked(q, idx, ResolvedRoleQuery)
	}

	qOutIDs := b.collectColIDsFromSliceLocked(func() ([]*googlesql.ResolvedColumn, error) {
		return node.QueryOutputColumnList()
	})

	rowCount := 0
	if rows, err := node.RowList(); err == nil {
		rowCount = len(rows)
		for _, r := range rows {
			b.visitNodeLocked(r, idx, ResolvedRoleOther)
		}
	}

	if oc, err := node.OnConflictClause(); err == nil && !isNilResolvedNode(oc) {
		b.visitNodeLocked(oc, idx, ResolvedRoleOther)
	}

	if ret, err := node.Returning(); err == nil && !isNilResolvedNode(ret) {
		b.visitNodeLocked(ret, idx, ResolvedRoleOther)
	}

	b.exprs[idx].AuxIdx = intToUint32(len(b.insertStmts))
	b.insertStmts = append(b.insertStmts, InsertStmtInfo{
		NodeIdx:           idx,
		TargetScanID:      targetScanID,
		InsertColIDs:      insertColIDs,
		QueryNode:         queryNode,
		QueryOutputColIDs: qOutIDs,
		RowCount:          rowCount,
	})
}

func resolveInsertColumnsInfo(fr *FlatResolved, insertASTInfos []insertASTInfo) {
	if fr == nil || len(fr.InsertStmts) == 0 {
		return
	}

	var (
		tokens        []syntax.Token
		tokensScanned bool
	)
	ensureTokens := func() []syntax.Token {
		if !tokensScanned {
			tokens = syntax.Scan(fr.SQL)
			tokensScanned = true
		}

		return tokens
	}

	for i := range fr.InsertStmts {
		stmt := &fr.InsertStmts[i]
		hasExplicit, count := computeInsertExplicitColumns(
			fr,
			stmt,
			i,
			insertASTInfos,
			ensureTokens,
		)
		stmt.HasExplicitColumns = hasExplicit
		stmt.InsertColCount = count
	}
}

func computeInsertExplicitColumns(
	fr *FlatResolved,
	stmt *InsertStmtInfo,
	ordinal int,
	insertASTInfos []insertASTInfo,
	ensureTokens func() []syntax.Token,
) (bool, int) {
	insertColCount := len(stmt.InsertColIDs)
	if stmt.TargetScanID == 0 && insertColCount == 0 {
		return false, 0
	}

	var (
		tsStart         uint32
		tsEnd           uint32
		hasResolvedSpan bool
	)
	if stmt.TargetScanID > 0 && int(stmt.TargetScanID) <= len(fr.TableScans) {
		sc := fr.TableScans[stmt.TargetScanID-1]
		tsStart, tsEnd, hasResolvedSpan = sc.Start, sc.End, sc.HasResolvedSpan
	}
	hasTableSpan := hasResolvedSpan || (tsStart > 0 && tsStart < tsEnd)

	if len(insertASTInfos) > 0 {
		var stmtStart, stmtEnd uint32
		if int(stmt.NodeIdx) < len(fr.Exprs) {
			stmtStart = fr.Exprs[stmt.NodeIdx].Start
			stmtEnd = fr.Exprs[stmt.NodeIdx].End
		}
		if info, ok := matchInsertASTInfo(
			insertASTInfos,
			stmtStart,
			stmtEnd,
			tsStart,
			tsEnd,
			hasTableSpan,
			ordinal,
		); ok {
			if !info.hasColList {
				return false, 0
			}
			if insertColCount > 0 {
				return true, insertColCount
			}

			return true, info.colCount
		}
	}

	if fr.SQL == "" {
		return false, 0
	}

	if hasExplicitInsertColsFromSQL(fr.SQL, ensureTokens, tsStart, tsEnd, hasResolvedSpan) {
		return true, insertColCount
	}

	return false, 0
}

func matchInsertASTInfo(
	infos []insertASTInfo,
	stmtStart, stmtEnd uint32,
	tsStart, tsEnd uint32,
	hasTableSpan bool,
	ordinal int,
) (insertASTInfo, bool) {
	if stmtStart < stmtEnd {
		for _, info := range infos {
			if info.start <= stmtStart && stmtEnd <= info.end {
				return info, true
			}
		}
	}

	if hasTableSpan && tsStart < tsEnd {
		if info, ok := matchInsertASTByTableSpan(infos, tsStart, tsEnd); ok {
			return info, true
		}
	}

	if ordinal >= 0 && ordinal < len(infos) {
		return infos[ordinal], true
	}

	return insertASTInfo{}, false
}

func matchInsertASTByTableSpan(infos []insertASTInfo, tsStart, tsEnd uint32) (insertASTInfo, bool) {
	bestIdx := -1
	for i, info := range infos {
		if info.start <= tsStart && tsEnd <= info.end {
			if bestIdx < 0 || (info.end-info.start) < (infos[bestIdx].end-infos[bestIdx].start) {
				bestIdx = i
			}
		}
	}
	if bestIdx >= 0 {
		return infos[bestIdx], true
	}

	return insertASTInfo{}, false
}

func hasExplicitInsertColsFromSQL(
	sql string,
	ensureTokens func() []syntax.Token,
	tsStart, tsEnd uint32,
	hasResolvedSpan bool,
) bool {
	if !hasResolvedSpan && tsStart >= tsEnd {
		return false
	}

	if tsEnd == 0 || int(tsEnd) > len(sql) {
		return false
	}

	tokens := ensureTokens()
	if len(tokens) == 0 {
		return false
	}

	for i, tok := range tokens {
		if int(tok.Start) >= int(tsEnd) {
			j := nextNonTriviaTokenIdx(tokens, i)
			j = skipOptionalInsertHint(sql, tokens, j)

			return checkParenColumnListAfterTable(sql, tokens, j)
		}
	}

	return false
}

func skipOptionalInsertHint(src string, tokens []syntax.Token, j int) int {
	if nextIdx, ok := skipGoogleSQLHint(src, tokens, j); ok {
		return nextIdx
	}

	return j
}

func skipGoogleSQLHint(src string, tokens []syntax.Token, atIdx int) (int, bool) {
	if atIdx < 0 || atIdx >= len(tokens) || tokens[atIdx].Kind != syntax.TokenPunct || tokens[atIdx].Text(src) != "@" {
		return atIdx, false
	}

	k := nextNonTriviaTokenIdx(tokens, atIdx+1)
	if k >= len(tokens) {
		return atIdx, false
	}

	if tokens[k].Kind == syntax.TokenNumber {
		afterNum := nextNonTriviaTokenIdx(tokens, k+1)
		if afterNum < len(tokens) && tokens[afterNum].Kind == syntax.TokenPunct && tokens[afterNum].Text(src) == "@" {
			openBrace := nextNonTriviaTokenIdx(tokens, afterNum+1)
			if openBrace < len(tokens) && tokens[openBrace].Kind == syntax.TokenPunct && tokens[openBrace].Text(src) == "{" {
				return skipBalancedBraces(src, tokens, openBrace), true
			}
		}

		return afterNum, true
	}

	if tokens[k].Kind == syntax.TokenPunct && tokens[k].Text(src) == "{" {
		return skipBalancedBraces(src, tokens, k), true
	}

	return atIdx, false
}

func skipBalancedBraces(src string, tokens []syntax.Token, openBraceIdx int) int {
	depth := 0
	for i := openBraceIdx; i < len(tokens); i++ {
		if tokens[i].Kind != syntax.TokenPunct {
			continue
		}
		switch tokens[i].Text(src) {
		case "{":
			depth++
		case "}":
			depth--
			if depth == 0 {
				return nextNonTriviaTokenIdx(tokens, i+1)
			}
		}
	}

	return len(tokens)
}

func checkParenColumnListAfterTable(src string, tokens []syntax.Token, idx int) bool {
	j := nextNonTriviaTokenIdx(tokens, idx)
	if j >= len(tokens) || tokens[j].Kind != syntax.TokenPunct || tokens[j].Text(src) != "(" {
		return false
	}

	k := nextNonTriviaTokenIdx(tokens, j+1)
	if k >= len(tokens) {
		return false
	}

	if tokens[k].Kind == syntax.TokenBacktickIdent {
		return true
	}
	if tokens[k].Kind != syntax.TokenIdent {
		return false
	}

	switch strings.ToUpper(tokens[k].Text(src)) {
	case "SELECT", "WITH", "FROM":
		return false
	default:
		return true
	}
}

func nextNonTriviaTokenIdx(tokens []syntax.Token, idx int) int {
	for idx < len(tokens) && tokens[idx].IsTrivia() {
		idx++
	}

	return idx
}

func (b *rawResolvedBuilder) collectColIDsFromSliceLocked(
	getter func() ([]*googlesql.ResolvedColumn, error),
) []int32 {
	cols, err := getter()
	if err != nil || len(cols) == 0 {
		return nil
	}

	ids := make([]int32, 0, len(cols))
	for _, c := range cols {
		if id := b.internColLocked(c); id != 0 {
			ids = append(ids, id)
		}
	}

	return ids
}

func (b *rawResolvedBuilder) extractColumnRefLocked(idx uint32, node *googlesql.ResolvedColumnRef) {
	isCorr, _ := node.IsCorrelated()
	if isCorr {
		b.exprs[idx].Flags |= ResolvedExprFlagCorrelated
	}

	var (
		colID    int32
		colName  string
		typeID   = b.exprs[idx].TypeID
		typeName = b.typeNameByID(typeID)
	)

	if rc, err := node.Column(); err == nil && !isNilResolvedNode(rc) {
		colID = b.internColLocked(rc)
		colName = b.columnName(colID)
		if typeID == 0 {
			typeID = b.columnTypeID(colID)
			typeName = b.typeNameByID(typeID)
			b.exprs[idx].TypeID = typeID
		}
	}

	b.exprs[idx].ColID = colID
	b.exprs[idx].AuxIdx = intToUint32(len(b.colRefs))
	b.colRefs = append(b.colRefs, ResolvedColRefInfo{
		ExprID:       idx,
		Start:        b.exprs[idx].Start,
		End:          b.exprs[idx].End,
		ColumnID:     colID,
		Name:         colName,
		TypeID:       typeID,
		TypeName:     typeName,
		IsCorrelated: isCorr,
	})
}

func (b *rawResolvedBuilder) extractGetStructFieldLocked(idx uint32, node *googlesql.ResolvedGetStructField) {
	fieldIdx, err := node.FieldIdx()
	if err != nil {
		fieldIdx = -1
	}

	isPos, _ := node.FieldExprIsPositional()
	if isPos {
		b.exprs[idx].Flags |= ResolvedExprFlagPositional
	}

	innerIdx := InvalidNode
	var fieldName string
	if inner, iErr := node.Expr(); iErr == nil && !isNilResolvedNode(inner) {
		innerIdx = b.visitNodeLocked(inner, idx, ResolvedRoleStructExpr)
		if innerIdx != InvalidNode && fieldIdx >= 0 {
			innerTypeID := b.exprs[innerIdx].TypeID
			if int(innerTypeID) < len(b.types) {
				fields := b.types[innerTypeID].Fields
				if int(fieldIdx) < len(fields) {
					fieldName = fields[fieldIdx].Name
				}
			}
		}
	}

	b.exprs[idx].FieldIdx = fieldIdx
	b.exprs[idx].AuxIdx = intToUint32(len(b.structFields))
	typeID := b.exprs[idx].TypeID
	b.structFields = append(b.structFields, StructFieldRef{
		ExprID:       idx,
		InnerExprID:  innerIdx,
		Start:        b.exprs[idx].Start,
		End:          b.exprs[idx].End,
		FieldIdx:     fieldIdx,
		FieldName:    fieldName,
		TypeID:       typeID,
		TypeName:     b.typeNameByID(typeID),
		IsPositional: isPos,
	})
}

func (b *rawResolvedBuilder) extractCastLocked(idx uint32, node *googlesql.ResolvedCast) {
	retNull, err := node.ReturnNullOnError()
	if err != nil {
		retNull = true
	}

	fmtExpr, _ := node.Format()
	hasFormat := !isNilResolvedNode(fmtExpr)

	tzExpr, _ := node.TimeZone()
	hasTZ := !isNilResolvedNode(tzExpr)

	if retNull {
		b.exprs[idx].Flags |= ResolvedExprFlagSafe
	}
	if hasFormat {
		b.exprs[idx].Flags |= ResolvedExprFlagHasFormat
	}
	if hasTZ {
		b.exprs[idx].Flags |= ResolvedExprFlagHasTimeZone
	}

	innerIdx := InvalidNode
	var srcTypeID uint32
	if inner, iErr := node.Expr(); iErr == nil && !isNilResolvedNode(inner) {
		innerIdx = b.visitNodeLocked(inner, idx, ResolvedRoleCastExpr)
		if innerIdx != InvalidNode {
			srcTypeID = b.exprs[innerIdx].TypeID
		}
	}

	if hasFormat {
		b.visitNodeLocked(fmtExpr, idx, ResolvedRoleOther)
	}
	if hasTZ {
		b.visitNodeLocked(tzExpr, idx, ResolvedRoleOther)
	}

	b.exprs[idx].AuxIdx = intToUint32(len(b.casts))
	b.casts = append(b.casts, CastInfo{
		ExprID:            idx,
		InnerExprID:       innerIdx,
		SrcTypeID:         srcTypeID,
		DstTypeID:         b.exprs[idx].TypeID,
		ReturnNullOnError: retNull,
		HasFormat:         hasFormat,
		HasTimeZone:       hasTZ,
	})
}

var cachedSigLangOpts *googlesql.LanguageOptions

func sigLangOptsLocked() *googlesql.LanguageOptions {
	if cachedSigLangOpts == nil {
		cachedSigLangOpts = catalog.DefaultLSPLanguageOptions()
	}

	return cachedSigLangOpts
}

func extractFunctionMetaLocked(base *googlesql.ResolvedFunctionCallBase, forLint bool) (funcKey, fullName, sqlName, sigs string) {
	fn, err := base.Function()
	if err != nil || isNilResolvedNode(fn) {
		return "", "", "", ""
	}

	if n, nErr := fn.Name(); nErr == nil {
		funcKey = strings.ToLower(n)
	}
	if fnFull, fErr := fn.FullName(false); fErr == nil {
		fullName = fnFull
	}
	if forLint {
		return funcKey, fullName, "", ""
	}

	if sn, sErr := fn.SQLName(); sErr == nil && sn != "" {
		sqlName = sn
	} else {
		sqlName = fullName
	}

	// Skip internal operators ($equal, $greater_or_equal, $and, $add, etc.)
	// whose SQLName ("=", ">=", "+") does not start with "$".
	if funcKey != "" && !strings.HasPrefix(funcKey, "$") && sqlName != "" && !strings.HasPrefix(sqlName, "$") {
		if doc, _, ok := funcdocs.LookupWithSafe(sqlName); !ok || len(doc.Signatures) == 0 {
			if sigText, sigErr := fn.GetSupportedSignaturesUserFacingText(
				sigLangOptsLocked(),
				googlesql.NamePrintingStyleKIfNamedOnly,
				false,
			); sigErr == nil {
				sigs = sigText
			}
		}
	}

	return funcKey, fullName, sqlName, sigs
}

func (b *rawResolvedBuilder) extractFunctionCallLocked(
	idx uint32,
	base *googlesql.ResolvedFunctionCallBase,
	isAgg, isAnalytic, isDistinct bool,
) {
	if isNilResolvedNode(base) {
		return
	}

	funcKey, fullName, sqlName, sigs := extractFunctionMetaLocked(base, b.forLint)

	isSafe := false
	if mode, err := base.ErrorMode(); err == nil &&
		mode == googlesql.ResolvedFunctionCallBaseEnums_ErrorModeSafeErrorMode {
		isSafe = true
		b.exprs[idx].Flags |= ResolvedExprFlagSafe
	}

	if isDistinct {
		b.exprs[idx].Flags |= ResolvedExprFlagDistinct
	}

	b.exprs[idx].StrIdx = b.internString(funcKey)

	args, _ := base.ArgumentList()
	genArgs, _ := base.GenericArgumentList()
	argIDs := make([]uint32, 0, len(args)+len(genArgs))
	for _, arg := range args {
		argIDs = append(argIDs, b.visitNodeLocked(arg, idx, ResolvedRoleFuncArg))
	}
	for _, ga := range genArgs {
		argIDs = append(argIDs, b.visitNodeLocked(ga, idx, ResolvedRoleFuncArg))
	}

	b.exprs[idx].AuxIdx = intToUint32(len(b.functionCalls))
	b.functionCalls = append(b.functionCalls, FunctionCallInfo{
		ExprID:          idx,
		FuncKey:         funcKey,
		FullName:        fullName,
		SQLName:         sqlName,
		Signatures:      sigs,
		IsAggregate:     isAgg,
		IsAnalytic:      isAnalytic,
		IsSafeErrorMode: isSafe,
		IsDistinct:      isDistinct,
		ArgExprIDs:      argIDs,
		ReturnTypeID:    b.exprs[idx].TypeID,
	})
}

func (b *rawResolvedBuilder) extractAggregateFunctionCallLocked(
	idx uint32,
	node *googlesql.ResolvedAggregateFunctionCall,
) {
	isDistinct, _ := node.Distinct()
	b.extractFunctionCallLocked(idx, node.ResolvedFunctionCallBase, true, false, isDistinct)

	if we, err := node.WhereExpr(); err == nil && !isNilResolvedNode(we) {
		b.visitNodeLocked(we, idx, ResolvedRoleWhereExpr)
	}

	if hm, err := node.HavingModifier(); err == nil && !isNilResolvedNode(hm) {
		b.visitNodeLocked(hm, idx, ResolvedRoleOther)
	}

	if groups, err := node.GroupByList(); err == nil {
		for _, cc := range groups {
			ccIdx := b.visitNodeLocked(cc, idx, ResolvedRoleComputedExpr)
			if ccIdx != InvalidNode {
				aux := b.exprs[ccIdx].AuxIdx
				if aux != InvalidNode && int(aux) < len(b.computedCols) {
					b.computedCols[aux].IsAggregateGroup = true
				}
			}
		}
	}

	if groupAggs, err := node.GroupByAggregateList(); err == nil {
		for _, cc := range groupAggs {
			b.visitNodeLocked(cc, idx, ResolvedRoleComputedExpr)
		}
	}

	if he, err := node.HavingExpr(); err == nil && !isNilResolvedNode(he) {
		b.visitNodeLocked(he, idx, ResolvedRoleFilterExpr)
	}

	b.extractAggregateOrderAndLimitLocked(idx, node)
}

func (b *rawResolvedBuilder) extractAggregateOrderAndLimitLocked(
	idx uint32,
	node *googlesql.ResolvedAggregateFunctionCall,
) {
	if obs, err := node.OrderByItemList(); err == nil {
		for _, ob := range obs {
			b.visitNodeLocked(ob, idx, ResolvedRoleOther)
		}
	}

	if lim, err := node.Limit(); err == nil && !isNilResolvedNode(lim) {
		b.visitNodeLocked(lim, idx, ResolvedRoleOther)
	}
}

func (b *rawResolvedBuilder) extractAnalyticFunctionCallLocked(
	idx uint32,
	node *googlesql.ResolvedAnalyticFunctionCall,
) {
	isDistinct, _ := node.Distinct()
	b.extractFunctionCallLocked(idx, node.ResolvedFunctionCallBase, false, true, isDistinct)

	if wf, err := node.WindowFrame(); err == nil && !isNilResolvedNode(wf) {
		b.visitNodeLocked(wf, idx, ResolvedRoleOther)
	}
}

func (b *rawResolvedBuilder) extractSubqueryExprLocked(idx uint32, node *googlesql.ResolvedSubqueryExpr) {
	subType, _ := node.SubqueryType()

	inExprID := InvalidNode
	if ie, err := node.InExpr(); err == nil && !isNilResolvedNode(ie) {
		inExprID = b.visitNodeLocked(ie, idx, ResolvedRoleSubqueryInExpr)
	}

	subNode := InvalidNode
	var outColIDs []int32
	if sub, err := node.Subquery(); err == nil && !isNilResolvedNode(sub) {
		outColIDs = b.collectScanColIDsLocked(sub)
		subNode = b.visitNodeLocked(sub, idx, ResolvedRoleSubqueryScan)
	}

	var paramColIDs []int32
	if params, err := node.ParameterList(); err == nil {
		for _, p := range params {
			if isNilResolvedNode(p) {
				continue
			}
			if rc, cErr := p.Column(); cErr == nil && !isNilResolvedNode(rc) {
				paramColIDs = append(paramColIDs, b.internColLocked(rc))
			}
		}
	}

	b.exprs[idx].AuxIdx = intToUint32(len(b.subqueries))
	b.subqueries = append(b.subqueries, SubqueryInfo{
		ExprID:       idx,
		Start:        b.exprs[idx].Start,
		End:          b.exprs[idx].End,
		SubqueryType: subType,
		InExprID:     inExprID,
		SubqueryNode: subNode,
		OutputColIDs: outColIDs,
		ParamColIDs:  paramColIDs,
	})
}

func (b *rawResolvedBuilder) extractWithExprLocked(idx uint32, node *googlesql.ResolvedWithExpr) {
	if assigns, err := node.AssignmentList(); err == nil {
		for _, cc := range assigns {
			b.visitNodeLocked(cc, idx, ResolvedRoleComputedExpr)
		}
	}

	bodyID := InvalidNode
	if body, err := node.Expr(); err == nil && !isNilResolvedNode(body) {
		bodyID = b.visitNodeLocked(body, idx, ResolvedRoleWithExprBody)
	}

	b.exprs[idx].AuxIdx = intToUint32(len(b.withExprs))
	b.withExprs = append(b.withExprs, WithExprInfo{
		ExprID:     idx,
		BodyExprID: bodyID,
	})
}

func (b *rawResolvedBuilder) extractLiteralLocked(idx uint32, node *googlesql.ResolvedLiteral) {
	b.exprs[idx].Flags |= ResolvedExprFlagIsConstant
	hasExplicit, _ := node.HasExplicitType()

	var (
		isNull     bool
		sqlLiteral string
	)

	if val, err := node.Value(); err == nil && !isNilResolvedNode(val) {
		isNull, _ = val.IsNull()
		if isNull {
			b.exprs[idx].Flags |= ResolvedExprFlagIsNull
		}
		sqlLiteral, _ = val.GetSQLLiteral()
	}

	b.exprs[idx].AuxIdx = intToUint32(len(b.literals))
	b.literals = append(b.literals, LiteralInfo{
		ExprID:          idx,
		Start:           b.exprs[idx].Start,
		End:             b.exprs[idx].End,
		TypeID:          b.exprs[idx].TypeID,
		IsNull:          isNull,
		HasExplicitType: hasExplicit,
		SQLLiteral:      sqlLiteral,
	})
}

func (b *rawResolvedBuilder) extractComputedColLocked(
	idx uint32,
	node googlesql.ResolvedComputedColumnBaseNode,
	isDeferred bool,
) {
	var colID int32
	if rc, err := node.Column(); err == nil && !isNilResolvedNode(rc) {
		colID = b.internColLocked(rc)
	}

	_ = isDeferred
	exprID := InvalidNode
	if expr, err := node.Expr(); err == nil && !isNilResolvedNode(expr) {
		exprID = b.visitNodeLocked(expr, idx, ResolvedRoleComputedExpr)
	}

	b.exprs[idx].ColID = colID
	b.exprs[idx].AuxIdx = intToUint32(len(b.computedCols))
	b.computedCols = append(b.computedCols, ComputedColInfo{
		NodeIdx:      idx,
		ColID:        colID,
		ExprID:       exprID,
		OwnerNodeIdx: InvalidNode,
	})
}

func (b *rawResolvedBuilder) appendOutputColumnsLocked(outCols []*googlesql.ResolvedOutputColumn, isValueTable bool) {
	for _, oc := range outCols {
		if isNilResolvedNode(oc) {
			continue
		}

		name, _ := oc.Name()
		var (
			colID    int32
			typeID   uint32
			typeName string
		)

		if rc, err := oc.Column(); err == nil && !isNilResolvedNode(rc) {
			colID = b.internColLocked(rc)
			typeID = b.columnTypeID(colID)
			typeName = b.typeNameByID(typeID)
		}

		b.outputColumns = append(b.outputColumns, OutputColumnInfo{
			Name:         name,
			ColID:        colID,
			TypeID:       typeID,
			TypeName:     typeName,
			IsValueTable: isValueTable,
		})
	}
}

func (b *rawResolvedBuilder) visitExprSliceLocked(
	parentIdx uint32,
	getter func() ([]googlesql.ResolvedExprNode, error),
) {
	exprs, err := getter()
	if err != nil {
		return
	}

	for _, e := range exprs {
		b.visitNodeLocked(e, parentIdx, ResolvedRoleOther)
	}
}

func (b *rawResolvedBuilder) collectScanColIDsLocked(scan googlesql.ResolvedScanNode) []int32 {
	cols := scanColumnListLocked(scan)
	if len(cols) == 0 {
		return nil
	}

	ids := make([]int32, 0, len(cols))
	for _, rc := range cols {
		if id := b.internColLocked(rc); id != 0 {
			ids = append(ids, id)
		}
	}

	return ids
}

func (b *rawResolvedBuilder) internColLocked(rc *googlesql.ResolvedColumn) int32 {
	if isNilResolvedNode(rc) {
		return 0
	}

	colID, err := rc.ColumnId()
	if err != nil {
		return 0
	}

	if _, exists := b.colByID[colID]; exists {
		return colID
	}

	name, _ := rc.Name()
	tblName, _ := rc.TableName()
	var typeID uint32
	if t, tErr := rc.Type(); tErr == nil && !isNilResolvedNode(t) {
		typeID = b.internTypeLocked(t)
	}

	idx := intToUint32(len(b.columns))
	b.colByID[colID] = idx
	b.columns = append(b.columns, ResolvedColumnInfo{
		ColumnID:  colID,
		Name:      name,
		TableName: tblName,
		TypeID:    typeID,
	})

	return colID
}

func (b *rawResolvedBuilder) enrichColumnFromTableMeta(
	colID int32,
	colName string,
	isPseudo bool,
	meta *catalog.TableMeta,
) {
	idx, ok := b.colByID[colID]
	if !ok || int(idx) >= len(b.columns) {
		return
	}

	if isPseudo {
		b.columns[idx].IsPseudo = true
	}

	if meta != nil && colName != "" {
		if cm, found := meta.FindColumn(colName); found {
			mode := cm.EffectiveMode()
			b.columns[idx].Mode = mode
			b.columns[idx].HasNullability = true
			b.colModes[colID] = mode
		}
	}
}

func (b *rawResolvedBuilder) columnName(colID int32) string {
	if idx, ok := b.colByID[colID]; ok && int(idx) < len(b.columns) {
		return b.columns[idx].Name
	}

	return ""
}

func (b *rawResolvedBuilder) columnTypeID(colID int32) uint32 {
	if idx, ok := b.colByID[colID]; ok && int(idx) < len(b.columns) {
		return b.columns[idx].TypeID
	}

	return 0
}

func (b *rawResolvedBuilder) typeNameByID(typeID uint32) string {
	if int(typeID) < len(b.types) {
		return b.types[typeID].Name
	}

	return ""
}

func (b *rawResolvedBuilder) internTypeLocked(t googlesql.Googlesql_TypeNode) uint32 {
	if isNilResolvedNode(t) {
		return 0
	}

	var ptr uintptr
	if rv := reflect.ValueOf(t); rv.Kind() == reflect.Pointer {
		ptr = rv.Pointer()
		if cached, ok := b.typePtrCache[ptr]; ok {
			return cached
		}
	}

	name := formatGoogleSQLTypeLocked(t)
	kind, _ := t.Kind()
	key := typeCacheKey{kind: kind, name: name}
	if cached, ok := b.typeKeyCache[key]; ok {
		if ptr != 0 {
			b.typePtrCache[ptr] = cached
		}

		return cached
	}

	id := intToUint32(len(b.types))
	b.types = append(b.types, ResolvedTypeInfo{
		Kind:     kind,
		Name:     name,
		BaseName: normalizeBaseTypeName(name),
	})
	if ptr != 0 {
		b.typePtrCache[ptr] = id
	}
	b.typeKeyCache[key] = id

	b.populateCompositeTypeLocked(id, kind, t)

	return id
}

func (b *rawResolvedBuilder) populateCompositeTypeLocked(
	id uint32,
	kind googlesql.TypeKind,
	t googlesql.Googlesql_TypeNode,
) {
	switch kind {
	case googlesql.TypeKindTypeArray:
		if arr, err := t.AsArray(); err == nil && !isNilResolvedNode(arr) {
			if elem, eErr := arr.ElementType(); eErr == nil {
				b.types[id].ElemTypeID = b.internTypeLocked(elem)
			}
		}
	case googlesql.TypeKindTypeRange:
		if rng, err := t.AsRange(); err == nil && !isNilResolvedNode(rng) {
			if elem, eErr := rng.ElementType(); eErr == nil {
				b.types[id].ElemTypeID = b.internTypeLocked(elem)
			}
		}
	case googlesql.TypeKindTypeStruct:
		b.populateStructFieldsLocked(id, t)
	default:
	}
}

func (b *rawResolvedBuilder) populateStructFieldsLocked(id uint32, t googlesql.Googlesql_TypeNode) {
	st, err := t.AsStruct()
	if err != nil || isNilResolvedNode(st) {
		return
	}

	rawFields, fErr := st.Fields()
	if fErr != nil || len(rawFields) == 0 {
		return
	}

	fields := make([]ResolvedStructField, 0, len(rawFields))
	for _, sf := range rawFields {
		if sf == nil {
			continue
		}
		fields = append(fields, ResolvedStructField{
			Name:   sf.Name,
			TypeID: b.internTypeLocked(sf.Type_),
		})
	}
	b.types[id].Fields = fields
}

func formatGoogleSQLTypeLocked(t googlesql.Googlesql_TypeNode) string {
	if isNilResolvedNode(t) {
		return "UNKNOWN"
	}

	if tnNode, ok := t.(interface {
		TypeName(googlesql.ProductMode) (string, error)
	}); ok {
		if tn, err := tnNode.TypeName(googlesql.ProductModeProductExternal); err == nil && tn != "" {
			return tn
		}
	}

	if dbg, err := t.DebugString(false); err == nil && dbg != "" {
		return dbg
	}

	return "UNKNOWN"
}

func normalizeBaseTypeName(typeName string) string {
	name := strings.ToUpper(strings.TrimSpace(typeName))
	if idx := strings.IndexByte(name, '('); idx > 0 {
		name = strings.TrimSpace(name[:idx])
	}

	return name
}

func resolvedNodeByteRangeLocked(n googlesql.ResolvedNode, sqlLen uint32) (start, end uint32, ok bool) {
	if isNilResolvedNode(n) {
		return 0, 0, false
	}

	loc, err := n.GetParseLocationRangeOrNULL()
	if err != nil || loc == nil {
		return 0, 0, false
	}

	if s, sErr := loc.GetString(); sErr == nil && s != "" {
		if st, en, parsed := parseLocationRangeString(s, sqlLen); parsed {
			return st, en, true
		}
	}

	sp, err := loc.Start()
	if err != nil || sp == nil {
		return 0, 0, false
	}

	ep, err := loc.End()
	if err != nil || ep == nil {
		return 0, 0, false
	}

	sOff, err := sp.GetByteOffset()
	if err != nil || sOff < 0 {
		return 0, 0, false
	}

	eOff, err := ep.GetByteOffset()
	if err != nil || eOff < sOff {
		return 0, 0, false
	}

	st := intToUint32(int(sOff))
	en := intToUint32(int(eOff))
	if sqlLen > 0 && en > sqlLen {
		return 0, 0, false
	}

	return st, en, true
}

func parseLocationRangeString(locStr string, sqlLen uint32) (uint32, uint32, bool) {
	if colon := strings.LastIndexByte(locStr, ':'); colon >= 0 {
		locStr = locStr[colon+1:]
	}

	dash := strings.IndexByte(locStr, '-')
	if dash < 0 {
		return 0, 0, false
	}

	start, next, ok1 := parseUint32Digits(locStr, 0)
	if !ok1 || next != dash {
		return 0, 0, false
	}

	end, next2, ok2 := parseUint32Digits(locStr, dash+1)
	if !ok2 || next2 != len(locStr) || start > end {
		return 0, 0, false
	}

	if sqlLen > 0 && end > sqlLen {
		return 0, 0, false
	}

	return start, end, true
}

func resolvedKindForNodeLocked(n googlesql.ResolvedNode) googlesql.ResolvedNodeKind {
	if kind, ok := knownResolvedKind(n); ok {
		return kind
	}

	if kind, ok := knownResolvedScanOrStmtKind(n); ok {
		return kind
	}

	k, err := n.NodeKind()
	if err != nil {
		return googlesql.ResolvedNodeKindResolvedNodeKindSwitchMustHaveDefault
	}

	return k
}

func knownResolvedKind(n googlesql.ResolvedNode) (googlesql.ResolvedNodeKind, bool) {
	switch n.(type) {
	case *googlesql.ResolvedColumnRef:
		return googlesql.ResolvedNodeKindResolvedColumnRef, true
	case *googlesql.ResolvedGetStructField:
		return googlesql.ResolvedNodeKindResolvedGetStructField, true
	case *googlesql.ResolvedCast:
		return googlesql.ResolvedNodeKindResolvedCast, true
	case *googlesql.ResolvedFunctionCall:
		return googlesql.ResolvedNodeKindResolvedFunctionCall, true
	case *googlesql.ResolvedAggregateFunctionCall:
		return googlesql.ResolvedNodeKindResolvedAggregateFunctionCall, true
	case *googlesql.ResolvedAnalyticFunctionCall:
		return googlesql.ResolvedNodeKindResolvedAnalyticFunctionCall, true
	case *googlesql.ResolvedSubqueryExpr:
		return googlesql.ResolvedNodeKindResolvedSubqueryExpr, true
	case *googlesql.ResolvedWithExpr:
		return googlesql.ResolvedNodeKindResolvedWithExpr, true
	case *googlesql.ResolvedLiteral:
		return googlesql.ResolvedNodeKindResolvedLiteral, true
	case *googlesql.ResolvedConstant:
		return googlesql.ResolvedNodeKindResolvedConstant, true
	case *googlesql.ResolvedSystemVariable:
		return googlesql.ResolvedNodeKindResolvedSystemVariable, true
	case *googlesql.ResolvedParameter:
		return googlesql.ResolvedNodeKindResolvedParameter, true
	case *googlesql.ResolvedOrderByItem:
		return googlesql.ResolvedNodeKindResolvedOrderByItem, true
	case *googlesql.ResolvedMakeStruct:
		return googlesql.ResolvedNodeKindResolvedMakeStruct, true
	case *googlesql.ResolvedAnalyticFunctionGroup:
		return googlesql.ResolvedNodeKindResolvedAnalyticFunctionGroup, true
	case *googlesql.ResolvedComputedColumn:
		return googlesql.ResolvedNodeKindResolvedComputedColumn, true
	case *googlesql.ResolvedDeferredComputedColumn:
		return googlesql.ResolvedNodeKindResolvedDeferredComputedColumn, true
	default:
		return 0, false
	}
}

func knownResolvedScanOrStmtKind(n googlesql.ResolvedNode) (googlesql.ResolvedNodeKind, bool) {
	switch n.(type) {
	case *googlesql.ResolvedTableScan:
		return googlesql.ResolvedNodeKindResolvedTableScan, true
	case *googlesql.ResolvedFilterScan:
		return googlesql.ResolvedNodeKindResolvedFilterScan, true
	case *googlesql.ResolvedJoinScan:
		return googlesql.ResolvedNodeKindResolvedJoinScan, true
	case *googlesql.ResolvedProjectScan:
		return googlesql.ResolvedNodeKindResolvedProjectScan, true
	case *googlesql.ResolvedAggregateScan:
		return googlesql.ResolvedNodeKindResolvedAggregateScan, true
	case *googlesql.ResolvedAnalyticScan:
		return googlesql.ResolvedNodeKindResolvedAnalyticScan, true
	case *googlesql.ResolvedWithScan:
		return googlesql.ResolvedNodeKindResolvedWithScan, true
	case *googlesql.ResolvedWithEntry:
		return googlesql.ResolvedNodeKindResolvedWithEntry, true
	case *googlesql.ResolvedWithRefScan:
		return googlesql.ResolvedNodeKindResolvedWithRefScan, true
	case *googlesql.ResolvedSetOperationScan:
		return googlesql.ResolvedNodeKindResolvedSetOperationScan, true
	case *googlesql.ResolvedRecursiveScan:
		return googlesql.ResolvedNodeKindResolvedRecursiveScan, true
	case *googlesql.ResolvedRecursiveRefScan:
		return googlesql.ResolvedNodeKindResolvedRecursiveRefScan, true
	case *googlesql.ResolvedArrayScan:
		return googlesql.ResolvedNodeKindResolvedArrayScan, true
	case *googlesql.ResolvedGraphPathScan:
		return googlesql.ResolvedNodeKindResolvedGraphPathScan, true
	case *googlesql.ResolvedGraphTableScan:
		return googlesql.ResolvedNodeKindResolvedGraphTableScan, true
	case *googlesql.ResolvedTVFScan:
		return googlesql.ResolvedNodeKindResolvedTvfscan, true
	case *googlesql.ResolvedQueryStmt:
		return googlesql.ResolvedNodeKindResolvedQueryStmt, true
	case *googlesql.ResolvedDeleteStmt:
		return googlesql.ResolvedNodeKindResolvedDeleteStmt, true
	case *googlesql.ResolvedTruncateStmt:
		return googlesql.ResolvedNodeKindResolvedTruncateStmt, true
	case *googlesql.ResolvedUpdateStmt:
		return googlesql.ResolvedNodeKindResolvedUpdateStmt, true
	case *googlesql.ResolvedMergeStmt:
		return googlesql.ResolvedNodeKindResolvedMergeStmt, true
	case *googlesql.ResolvedInsertStmt:
		return googlesql.ResolvedNodeKindResolvedInsertStmt, true
	case *googlesql.ResolvedCreateTableAsSelectStmt:
		return googlesql.ResolvedNodeKindResolvedCreateTableAsSelectStmt, true
	case *googlesql.ResolvedCreateViewStmt:
		return googlesql.ResolvedNodeKindResolvedCreateViewStmt, true
	case *googlesql.ResolvedCreateMaterializedViewStmt:
		return googlesql.ResolvedNodeKindResolvedCreateMaterializedViewStmt, true
	case *googlesql.ResolvedCreateTableStmt:
		return googlesql.ResolvedNodeKindResolvedCreateTableStmt, true
	case *googlesql.ResolvedPipeIfScan:
		return googlesql.ResolvedNodeKindResolvedPipeIfScan, true
	case *googlesql.ResolvedPipeCreateTableScan:
		return googlesql.ResolvedNodeKindResolvedPipeCreateTableScan, true
	case *googlesql.ResolvedPipeExportDataScan:
		return googlesql.ResolvedNodeKindResolvedPipeExportDataScan, true
	case *googlesql.ResolvedPipeInsertScan:
		return googlesql.ResolvedNodeKindResolvedPipeInsertScan, true
	case *googlesql.ResolvedGeneralizedQueryStmt:
		return googlesql.ResolvedNodeKindResolvedGeneralizedQueryStmt, true
	case *googlesql.ResolvedStatementWithPipeOperatorsStmt:
		return googlesql.ResolvedNodeKindResolvedStatementWithPipeOperatorsStmt, true
	default:
		return 0, false
	}
}

func scanColumnListLocked(scan googlesql.ResolvedScanNode) []*googlesql.ResolvedColumn {
	if isNilResolvedNode(scan) {
		return nil
	}

	if cl, ok := scan.(interface {
		ColumnList() ([]*googlesql.ResolvedColumn, error)
	}); ok {
		cols, _ := cl.ColumnList()

		return cols
	}

	cols, _ := scan.MutableColumnList()

	return cols
}

func resolveScanTableColumn(
	tbl googlesql.TableNode,
	i int,
	idxList []int32,
	tblColList []googlesql.Googlesql_ColumnNode,
) googlesql.Googlesql_ColumnNode {
	if i < len(idxList) {
		if col, err := tbl.GetColumn(idxList[i]); err == nil && !isNilResolvedNode(col) {
			return col
		}
	}

	if i < len(tblColList) && !isNilResolvedNode(tblColList[i]) {
		return tblColList[i]
	}

	return nil
}

func isNilResolvedNode(v any) bool {
	if v == nil {
		return true
	}

	rv := reflect.ValueOf(v)

	return rv.Kind() == reflect.Pointer && rv.IsNil()
}

func effectivePartitionFieldName(meta *catalog.TableMeta) string {
	if meta == nil {
		return "partition column"
	}

	if p := meta.EffectivePartitioning(); p != nil && p.Field != "" {
		return p.Field
	}

	if meta.TimePartitioning != nil && meta.TimePartitioning.Field != "" {
		return meta.TimePartitioning.Field
	}

	if meta.RangePartitioning != nil && meta.RangePartitioning.Field != "" {
		return meta.RangePartitioning.Field
	}

	if meta.IsIngestionTimePartitioned() {
		return "_PARTITIONTIME/_PARTITIONDATE"
	}

	return "partition column"
}

func resolvedKindToUint16(kind googlesql.ResolvedNodeKind) uint16 {
	if kind < 0 || int(kind) > math.MaxUint16 {
		return 0
	}

	return uint16(kind)
}
