package sqlir

import (
	"slices"
	"strings"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/catalog"
)

const maxOriginPropIters = 64

// FallbackTableSpan represents an ASTTablePathExpression or DML target byte
// span extracted from FlatAST or ASTStatementNode for table scans without a
// resolved span.
type FallbackTableSpan struct {
	Name        string
	Start       uint32
	End         uint32
	IsDMLTarget bool
}

// SargableTarget identifies a prunable partition or clustering target on a scan.
type SargableTarget struct {
	ScanID      uint32
	IsPartition bool
	ClusterRank int
}

// ScanFilterState records whether a scan's partition and clustering columns
// are referenced or sargably filtered in statement predicates.
type ScanFilterState struct {
	PartSargable      bool
	PartReferenced    bool
	PartInArrayJoinOn bool
	ClusterSargable   map[int]bool
	ClusterRef        map[int]bool
}

// NewScanFilterState allocates an empty ScanFilterState.
func NewScanFilterState() *ScanFilterState {
	return &ScanFilterState{
		ClusterSargable: make(map[int]bool),
		ClusterRef:      make(map[int]bool),
	}
}

func finalizeFlatResolved(fr *FlatResolved) {
	if fr == nil {
		return
	}

	updateWithEntryRefCounts(fr)
	PropagateScanColOrigins(fr)
	PropagateColumnModes(fr)
	EvaluateScanPredicateStates(fr)
	enrichResolvedRefsAndOutputs(fr)
}

func resolveWithEntryIndex(fr *FlatResolved, wr WithRefInfo, fallbackByName map[string]int) int {
	if fr != nil && int(wr.NodeIdx) < len(fr.Exprs) && fr.Exprs[wr.NodeIdx].Parent != InvalidNode {
		for cur := fr.Exprs[wr.NodeIdx].Parent; cur != InvalidNode && int(cur) < len(fr.Exprs); cur = fr.Exprs[cur].Parent {
			if fr.ExprKind(cur) != googlesql.ResolvedNodeKindResolvedWithScan {
				continue
			}

			for i, we := range fr.WithEntries {
				if int(we.NodeIdx) < len(fr.Exprs) &&
					fr.Exprs[we.NodeIdx].Parent == cur &&
					we.LowerName == wr.LowerName &&
					wr.NodeIdx >= fr.Exprs[we.NodeIdx].SubtreeEnd {
					return i
				}
			}
		}
	}

	if idx, ok := fallbackByName[wr.LowerName]; ok {
		return idx
	}

	return -1
}

func updateWithEntryRefCounts(fr *FlatResolved) {
	if len(fr.WithEntries) == 0 || len(fr.WithRefs) == 0 {
		return
	}

	byName := make(map[string]int, len(fr.WithEntries))
	for i := range fr.WithEntries {
		fr.WithEntries[i].RefCount = 0
		byName[fr.WithEntries[i].LowerName] = i
	}

	for _, ref := range fr.WithRefs {
		if idx := resolveWithEntryIndex(fr, ref, byName); idx >= 0 {
			fr.WithEntries[idx].RefCount++
		}
	}
}

func enrichResolvedRefsAndOutputs(fr *FlatResolved) {
	for i := range fr.ColRefs {
		ref := &fr.ColRefs[i]
		if mode := fr.ColumnMode(ref.ColumnID); mode != "" {
			ref.Mode = mode
		}

		origins := fr.ColOrigins[ref.ColumnID]
		if len(origins) == 1 {
			ref.OriginScanID = origins[0].ScanID
			ref.OriginColPath = origins[0].ColPath
		}
	}

	for i := range fr.StructFields {
		enrichStructFieldRef(fr, &fr.StructFields[i])
	}

	for i := range fr.OutputColumns {
		oc := &fr.OutputColumns[i]
		if oc.ColID != 0 {
			oc.NotNull = !fr.IsColumnNullable(oc.ColID)
		}

		origins := fr.ColOrigins[oc.ColID]
		if len(origins) == 1 {
			oc.OriginScanID = origins[0].ScanID
			oc.OriginColPath = origins[0].ColPath
		}
	}
}

func enrichStructFieldRef(fr *FlatResolved, sf *StructFieldRef) {
	var fieldIdxs []int32
	cur := sf.ExprID
	for cur != InvalidNode && fr.ExprKind(cur) == googlesql.ResolvedNodeKindResolvedGetStructField {
		fieldIdxs = append(fieldIdxs, fr.Exprs[cur].FieldIdx)
		innerSF, ok := fr.structFieldForExpr(cur)
		if !ok {
			break
		}
		cur = unwrapLosslessCast(fr, innerSF.InnerExprID)
	}

	if cur == InvalidNode || fr.ExprKind(cur) != googlesql.ResolvedNodeKindResolvedColumnRef {
		return
	}

	baseColID := fr.Exprs[cur].ColID
	sf.BaseColID = baseColID
	slices.Reverse(fieldIdxs)
	sf.FieldIdxs = fieldIdxs

	origins := fr.ColOrigins[baseColID]
	if len(origins) == 0 {
		return
	}

	aggregateStructFieldRefOrigins(fr, sf, baseColID, fieldIdxs, origins)
}

func aggregateStructFieldRefOrigins(
	fr *FlatResolved,
	sf *StructFieldRef,
	baseColID int32,
	fieldIdxs []int32,
	origins []ColOrigin,
) {
	var (
		commonScanID uint32
		commonPath   string
		commonMode   catalog.FieldMode
		sameScanID   = true
		samePath     = true
		allResolved  = true
		sawNullable  = false
		modeMismatch = false
	)

	for i, base := range origins {
		if base.PartitionOnly || base.ColPath == "" {
			allResolved = false
			samePath = false
			sameScanID = false

			continue
		}

		if i == 0 {
			commonScanID = base.ScanID
		} else if commonScanID != base.ScanID {
			sameScanID = false
		}

		extended := extendScanColPath(fr, base, fieldIdxs)
		if extended == "" {
			allResolved = false
			samePath = false

			continue
		}

		if i == 0 {
			commonPath = extended
		} else if commonPath != extended {
			samePath = false
		}

		mode, ok := resolveStructFieldMode(fr, baseColID, base.ScanID, extended)
		if !ok || mode == "" {
			allResolved = false

			continue
		}
		if mode == catalog.ModeNullable {
			sawNullable = true
		}
		if commonMode == "" {
			commonMode = mode
		} else if commonMode != mode {
			modeMismatch = true
		}
	}

	applyAggregatedStructFieldRef(fr, sf, baseColID, commonScanID, commonPath, commonMode, sameScanID, samePath, allResolved, sawNullable, modeMismatch)
}

func applyAggregatedStructFieldRef(
	fr *FlatResolved,
	sf *StructFieldRef,
	baseColID int32,
	commonScanID uint32,
	commonPath string,
	commonMode catalog.FieldMode,
	sameScanID, samePath, allResolved, sawNullable, modeMismatch bool,
) {
	if sameScanID {
		sf.ScanID = commonScanID
	}
	if samePath {
		sf.FieldPath = commonPath
	}
	switch {
	case sawNullable:
		sf.Mode = catalog.ModeNullable
	case allResolved && !modeMismatch && commonMode != "":
		sf.Mode = commonMode
	case fr.ColumnMode(baseColID) == catalog.ModeNullable:
		sf.Mode = catalog.ModeNullable
	}
}

func resolveStructFieldMode(fr *FlatResolved, baseColID int32, scanID uint32, fieldPath string) (catalog.FieldMode, bool) {
	scan, ok := fr.ScanByID(scanID)
	if !ok || scan.Meta == nil {
		return "", false
	}

	parts := strings.Split(fieldPath, ".")
	cm, found := scan.Meta.FindField(parts...)
	if !found {
		return "", false
	}

	mode := cm.EffectiveMode()
	baseMode := fr.ColumnMode(baseColID)
	if (mode == catalog.ModeRequired || mode == catalog.ModeRepeated) &&
		(baseMode != catalog.ModeRequired || hasNullableParentField(scan.Meta, parts)) {
		mode = catalog.ModeNullable
	}

	return mode, true
}

func hasNullableParentField(meta *catalog.TableMeta, parts []string) bool {
	if meta == nil || len(parts) <= 1 {
		return false
	}

	for i := 1; i < len(parts); i++ {
		cm, found := meta.FindField(parts[:i]...)
		if !found || cm.EffectiveMode() != catalog.ModeRequired {
			return true
		}
	}

	return false
}

// ResolveFallbackTableSpans is a best-effort defensive fallback that fills
// Start/End spans on TableScans lacking a resolved parse location range from
// astSpans (for single-scan or rare unlocated ResolvedTableScans). Callers must
// configure AnalyzerOptions via wasm.NewAnalyzerOptions()
// (SetRecordParseLocations(true) with default GoogleSQL rewrites) for exact
// multi-scan/subquery span attribution.
func ResolveFallbackTableSpans(fr *FlatResolved, astSpans []FallbackTableSpan) {
	if fr == nil || len(fr.TableScans) == 0 || len(astSpans) == 0 {
		return
	}

	used := make([]bool, len(astSpans))
	var cursors [2]int
	for i := range fr.TableScans {
		sc := &fr.TableScans[i]
		wantDMLTarget := isDMLTargetScan(fr, *sc)
		roleIdx := 0
		if wantDMLTarget {
			roleIdx = 1
		}
		cursor := cursors[roleIdx]

		if sc.HasResolvedSpan {
			advanceFallbackTableSpanIdx(sc.Meta, sc.FullName, wantDMLTarget, sc.Start, sc.End, astSpans, used, &cursor)
			cursors[roleIdx] = cursor

			continue
		}

		if s, e, ok := matchFallbackTableSpan(fr, i, *sc, wantDMLTarget, astSpans, used, &cursor); ok {
			sc.Start = s
			sc.End = e
		}
		cursors[roleIdx] = cursor
	}
}

func isDMLTargetScan(fr *FlatResolved, sc TableScanInfo) bool {
	if fr == nil || int(sc.NodeIdx) >= len(fr.Exprs) {
		return false
	}

	return FlatResolvedNodeRole(fr.Exprs[sc.NodeIdx].Role) == ResolvedRoleTargetScan
}

func canonicalFallbackScanName(sc TableScanInfo) string {
	if sc.FullName != "" {
		return strings.ToLower(sc.FullName)
	}
	if sc.Meta != nil {
		if fn := sc.Meta.Ref.FullName(); fn != "" {
			return strings.ToLower(fn)
		}
		if sc.Meta.Ref.Table != "" {
			return strings.ToLower(sc.Meta.Ref.Table)
		}
	}

	return ""
}

func countRemainingFallbackScans(
	fr *FlatResolved,
	idx int,
	wantDMLTarget bool,
	requireRoleMatch bool,
) int {
	key := canonicalFallbackScanName(fr.TableScans[idx])
	if key == "" {
		return 1
	}

	count := 0
	for j := idx; j < len(fr.TableScans); j++ {
		if fr.TableScans[j].HasResolvedSpan {
			continue
		}
		if requireRoleMatch && isDMLTargetScan(fr, fr.TableScans[j]) != wantDMLTarget {
			continue
		}
		if canonicalFallbackScanName(fr.TableScans[j]) == key {
			count++
		}
	}

	return max(count, 1)
}

func fallbackNameCandidates(meta *catalog.TableMeta, fullName string) []string {
	var candidates []string
	addPathCandidates := func(path string) {
		p := strings.ToLower(strings.TrimSpace(path))
		for p != "" {
			if !slices.Contains(candidates, p) {
				candidates = append(candidates, p)
			}
			dot := strings.IndexByte(p, '.')
			if dot < 0 || dot+1 >= len(p) {
				break
			}
			p = p[dot+1:]
		}
	}

	addPathCandidates(fullName)
	if meta != nil && meta.Ref.Table != "" {
		if meta.Ref.Project != "" && meta.Ref.Dataset != "" {
			addPathCandidates(meta.Ref.Project + "." + meta.Ref.Dataset + "." + meta.Ref.Table)
		} else if meta.Ref.Dataset != "" {
			addPathCandidates(meta.Ref.Dataset + "." + meta.Ref.Table)
		}
		addPathCandidates(meta.Ref.Table)
	}

	// Order candidates from most-qualified (most dots) to least-qualified so
	// qualified base table refs (e.g. "proj.ds.orders", "ds.orders") always
	// match before unqualified CTE names ("orders").
	slices.SortStableFunc(candidates, func(a, b string) int {
		return strings.Count(b, ".") - strings.Count(a, ".")
	})

	return candidates
}

func matchesAnyFallbackCandidate(spanName string, candidates []string) bool {
	return slices.Contains(candidates, spanName)
}

func advanceFallbackTableSpanIdx(
	meta *catalog.TableMeta,
	fullName string,
	wantDMLTarget bool,
	start, end uint32,
	astSpans []FallbackTableSpan,
	used []bool,
	astIdx *int,
) {
	if len(astSpans) == 0 {
		return
	}

	if start < end {
		if idx, ok := findExactFallbackSpanIdx(astSpans, used, start, end, *astIdx); ok {
			used[idx] = true
			if idx >= *astIdx {
				*astIdx = idx + 1
			}

			return
		}
	}

	if *astIdx >= len(astSpans) {
		return
	}

	candidates := fallbackNameCandidates(meta, fullName)
	if len(candidates) == 0 {
		return
	}

	cur := strings.ToLower(astSpans[*astIdx].Name)
	if !used[*astIdx] && astSpans[*astIdx].IsDMLTarget == wantDMLTarget && matchesAnyFallbackCandidate(cur, candidates) {
		used[*astIdx] = true
		*astIdx++
	}
}

func findExactFallbackSpanIdx(
	astSpans []FallbackTableSpan,
	used []bool,
	start, end uint32,
	startIdx int,
) (int, bool) {
	for _, passUnusedOnly := range []bool{true, false} {
		for i := max(startIdx, 0); i < len(astSpans); i++ {
			if (!passUnusedOnly || !used[i]) && astSpans[i].Start == start && astSpans[i].End == end {
				return i, true
			}
		}
		for i := range min(startIdx, len(astSpans)) {
			if (!passUnusedOnly || !used[i]) && astSpans[i].Start == start && astSpans[i].End == end {
				return i, true
			}
		}
	}

	return -1, false
}

func matchFallbackTableSpan(
	fr *FlatResolved,
	scanSliceIdx int,
	sc TableScanInfo,
	wantDMLTarget bool,
	astSpans []FallbackTableSpan,
	used []bool,
	astIdx *int,
) (uint32, uint32, bool) {
	if len(astSpans) == 0 {
		return 0, 0, false
	}

	candidates := fallbackNameCandidates(sc.Meta, sc.FullName)
	startIdx := min(max(*astIdx, 0), len(astSpans))

	if len(candidates) > 0 {
		return matchNamedFallbackSpan(fr, scanSliceIdx, candidates, wantDMLTarget, astSpans, used, astIdx, startIdx)
	}

	return matchAnonFallbackSpan(wantDMLTarget, astSpans, used, astIdx)
}

func matchNamedFallbackSpan(
	fr *FlatResolved,
	scanSliceIdx int,
	candidates []string,
	wantDMLTarget bool,
	astSpans []FallbackTableSpan,
	used []bool,
	astIdx *int,
	startIdx int,
) (uint32, uint32, bool) {
	for _, loose := range []bool{false, true} {
		for _, requireUnused := range []bool{true, false} {
			for _, requireRoleMatch := range []bool{true, false} {
				minDots := 0
				if !loose && requireUnused {
					remaining := countRemainingFallbackScans(fr, scanSliceIdx, wantDMLTarget, requireRoleMatch)
					minDots = minDotThresholdForRemaining(astSpans, used, candidates, remaining, wantDMLTarget, requireRoleMatch)
				}
				if idx, ok := matchFallbackPass(astSpans, used, requireUnused, startIdx, candidates, loose, minDots, wantDMLTarget, requireRoleMatch); ok {
					used[idx] = true
					*astIdx = idx + 1

					return astSpans[idx].Start, astSpans[idx].End, true
				}
			}
		}
	}

	return 0, 0, false
}

func matchAnonFallbackSpan(
	wantDMLTarget bool,
	astSpans []FallbackTableSpan,
	used []bool,
	astIdx *int,
) (uint32, uint32, bool) {
	for _, requireUnused := range []bool{true, false} {
		for _, requireRoleMatch := range []bool{true, false} {
			for i := range astSpans {
				if (!requireUnused || !used[i]) && (!requireRoleMatch || astSpans[i].IsDMLTarget == wantDMLTarget) {
					used[i] = true
					*astIdx = i + 1

					return astSpans[i].Start, astSpans[i].End, true
				}
			}
		}
	}

	return astSpans[0].Start, astSpans[0].End, true
}

func minDotThresholdForRemaining(
	astSpans []FallbackTableSpan,
	used []bool,
	candidates []string,
	remainingSameScans int,
	wantDMLTarget bool,
	requireRoleMatch bool,
) int {
	if remainingSameScans <= 0 {
		return 0
	}

	var dotCounts []int
	for i, sp := range astSpans {
		if used[i] || (requireRoleMatch && sp.IsDMLTarget != wantDMLTarget) {
			continue
		}
		name := strings.ToLower(sp.Name)
		if slices.Contains(candidates, name) {
			dotCounts = append(dotCounts, strings.Count(name, "."))
		}
	}

	if len(dotCounts) <= remainingSameScans {
		return 0
	}

	slices.SortFunc(dotCounts, func(a, b int) int {
		return b - a
	})

	return dotCounts[remainingSameScans-1]
}

func matchFallbackPass(
	astSpans []FallbackTableSpan,
	used []bool,
	requireUnused bool,
	startIdx int,
	candidates []string,
	loose bool,
	minDots int,
	wantDMLTarget bool,
	requireRoleMatch bool,
) (int, bool) {
	if idx, ok := matchFallbackSpanRange(astSpans, used, requireUnused, startIdx, len(astSpans), candidates, loose, minDots, wantDMLTarget, requireRoleMatch); ok {
		return idx, true
	}

	return matchFallbackSpanRange(astSpans, used, requireUnused, 0, startIdx, candidates, loose, minDots, wantDMLTarget, requireRoleMatch)
}

func matchFallbackSpanRange(
	astSpans []FallbackTableSpan,
	used []bool,
	requireUnused bool,
	lo, hi int,
	candidates []string,
	looseSuffix bool,
	minDots int,
	wantDMLTarget bool,
	requireRoleMatch bool,
) (int, bool) {
	for i := lo; i < hi; i++ {
		if (requireUnused && used[i]) || (requireRoleMatch && astSpans[i].IsDMLTarget != wantDMLTarget) {
			continue
		}
		name := strings.ToLower(astSpans[i].Name)
		if !looseSuffix {
			if strings.Count(name, ".") >= minDots && slices.Contains(candidates, name) {
				return i, true
			}
		} else if matchesLooseFallbackSuffix(name, candidates) {
			return i, true
		}
	}

	return -1, false
}

func matchesLooseFallbackSuffix(spanName string, candidates []string) bool {
	for _, cand := range candidates {
		if strings.HasSuffix(spanName, "."+cand) {
			return true
		}
	}

	return false
}

// PropagateScanColOrigins seeds base table scan column origins and runs
// fixed-point propagation (up to 64 iterations) across projections, aggregates,
// CTE entries/references, set operations, and recursive scans in pure Go.
func PropagateScanColOrigins(fr *FlatResolved) {
	if fr == nil {
		return
	}

	colOrigins := seedTableScanColOrigins(fr)
	withByName := make(map[string]int, len(fr.WithEntries))
	for i, we := range fr.WithEntries {
		if we.LowerName != "" {
			withByName[we.LowerName] = i
		}
	}

	recOutByNode := make(map[uint32][]int32, len(fr.RecursiveScans))
	for _, rs := range fr.RecursiveScans {
		recOutByNode[rs.NodeIdx] = rs.OutputColIDs
	}

	changed := true
	for iter := 0; changed && iter < maxOriginPropIters; iter++ {
		changed = false
		if propagateComputedColOrigins(fr, colOrigins) {
			changed = true
		}
		if propagateWithRefOrigins(fr, colOrigins, withByName) {
			changed = true
		}
		if propagateSetOpOrigins(fr, colOrigins) {
			changed = true
		}
		if propagateRecursiveScanOrigins(fr, colOrigins) {
			changed = true
		}
		if propagateRecursiveRefOrigins(fr, colOrigins, recOutByNode) {
			changed = true
		}
	}

	fr.ColOrigins = colOrigins
	fr.arrayColScanDeps, fr.standaloneArrayCols = buildArrayColScanDeps(fr, colOrigins, withByName, recOutByNode)
}

// buildArrayColScanDeps tracks:
//  1. base TableScan IDs that UNNEST element and offset columns depend on (via
//     their array expressions), propagated across projections, CTEs, set
//     operations, and recursive scans, so same-table comparisons (e.g.
//     e.dt = unnest_item.dt or e.id = offset) are recognized as referencing scan e;
//  2. standalone UNNEST element/offset columns whose array expression references
//     no base table scan (e.g. CROSS JOIN UNNEST([DATE '...']) AS d), because
//     BigQuery does not prune partitions when comparing a partition column to d
//     in WHERE or JOIN ON (verified in e2e/bqverify_partitions_test.go).
func buildArrayColScanDeps(
	fr *FlatResolved,
	colOrigins map[int32][]ColOrigin,
	withByName map[string]int,
	recOutByNode map[uint32][]int32,
) (map[int32][]uint32, map[int32]bool) {
	if fr == nil || len(fr.ArrayScans) == 0 {
		return nil, nil
	}

	deps := propagateAllArrayColScanDeps(fr, colOrigins, withByName, recOutByNode)
	standalone := collectStandaloneArrayCols(fr, colOrigins, deps)

	return deps, standalone
}

func propagateAllArrayColScanDeps(
	fr *FlatResolved,
	colOrigins map[int32][]ColOrigin,
	withByName map[string]int,
	recOutByNode map[uint32][]int32,
) map[int32][]uint32 {
	deps := make(map[int32][]uint32)
	changed := true
	for iter := 0; changed && iter < maxOriginPropIters; iter++ {
		changed = propagateArrayScanDeps(fr, colOrigins, deps)
		if len(deps) == 0 {
			return nil
		}
		changed = propagateComputedColDeps(fr, deps) || changed
		changed = propagateWithRefDeps(fr, deps, withByName) || changed
		changed = propagateSetOpDeps(fr, deps) || changed
		changed = propagateRecursiveScanDeps(fr, deps) || changed
		changed = propagateRecursiveRefDeps(fr, deps, recOutByNode) || changed
	}

	if len(deps) == 0 {
		return nil
	}

	return deps
}

func collectStandaloneArrayCols(
	fr *FlatResolved,
	colOrigins map[int32][]ColOrigin,
	deps map[int32][]uint32,
) map[int32]bool {
	var standalone map[int32]bool
	for _, as := range fr.ArrayScans {
		var scans []uint32
		for _, exprID := range as.ArrayExprIDs {
			scans = collectExprScanDeps(fr, exprID, colOrigins, deps, scans)
		}
		if len(scans) > 0 {
			continue
		}

		if standalone == nil {
			standalone = make(map[int32]bool)
		}
		if as.ElemColID != 0 {
			standalone[as.ElemColID] = true
		}
		markNonZeroColIDs(standalone, as.ElementColIDs)
		if as.OffsetColID != 0 {
			standalone[as.OffsetColID] = true
		}
	}

	return standalone
}

func propagateArrayScanDeps(
	fr *FlatResolved,
	colOrigins map[int32][]ColOrigin,
	deps map[int32][]uint32,
) bool {
	changed := false
	for _, as := range fr.ArrayScans {
		var scans []uint32
		for _, exprID := range as.ArrayExprIDs {
			scans = collectExprScanDeps(fr, exprID, colOrigins, deps, scans)
		}
		if len(scans) == 0 {
			continue
		}

		if as.ElemColID != 0 && mergeColScanDeps(deps, as.ElemColID, scans) {
			changed = true
		}
		for _, elemID := range as.ElementColIDs {
			if elemID != 0 && mergeColScanDeps(deps, elemID, scans) {
				changed = true
			}
		}
		if as.OffsetColID != 0 && mergeColScanDeps(deps, as.OffsetColID, scans) {
			changed = true
		}
	}

	return changed
}

func collectExprScanDeps(
	fr *FlatResolved,
	exprID uint32,
	colOrigins map[int32][]ColOrigin,
	deps map[int32][]uint32,
	dst []uint32,
) []uint32 {
	if exprID == InvalidNode || int(exprID) >= len(fr.Exprs) {
		return dst
	}

	subEnd := fr.Exprs[exprID].SubtreeEnd
	for i := exprID; i < subEnd && int(i) < len(fr.Exprs); i++ {
		if fr.ExprKind(i) != googlesql.ResolvedNodeKindResolvedColumnRef {
			continue
		}

		colID := fr.Exprs[i].ColID
		for _, orig := range colOrigins[colID] {
			if !slices.Contains(dst, orig.ScanID) {
				dst = append(dst, orig.ScanID)
			}
		}
		for _, scanID := range deps[colID] {
			if !slices.Contains(dst, scanID) {
				dst = append(dst, scanID)
			}
		}
	}

	return dst
}

func propagateComputedColDeps(fr *FlatResolved, deps map[int32][]uint32) bool {
	changed := false
	for _, cc := range fr.ComputedCols {
		if cc.ColID == 0 || cc.ExprID == InvalidNode || int(cc.ExprID) >= len(fr.Exprs) {
			continue
		}

		subEnd := fr.Exprs[cc.ExprID].SubtreeEnd
		for i := cc.ExprID; i < subEnd && int(i) < len(fr.Exprs); i++ {
			if fr.ExprKind(i) != googlesql.ResolvedNodeKindResolvedColumnRef {
				continue
			}

			if refDeps := deps[fr.Exprs[i].ColID]; len(refDeps) > 0 && mergeColScanDeps(deps, cc.ColID, refDeps) {
				changed = true
			}
		}
	}

	return changed
}

func propagateWithRefDeps(fr *FlatResolved, deps map[int32][]uint32, withByName map[string]int) bool {
	changed := false
	for _, wr := range fr.WithRefs {
		idx := resolveWithEntryIndex(fr, wr, withByName)
		if idx < 0 || idx >= len(fr.WithEntries) {
			continue
		}
		if linkColScanSliceDeps(wr.ColIDs, fr.WithEntries[idx].OutputColIDs, deps) {
			changed = true
		}
	}

	return changed
}

func propagateSetOpDeps(fr *FlatResolved, deps map[int32][]uint32) bool {
	changed := false
	for _, op := range fr.SetOps {
		for _, inCols := range op.InputColIDLists {
			if linkColScanSliceDeps(op.OutputColIDs, inCols, deps) {
				changed = true
			}
		}
	}

	return changed
}

func propagateRecursiveScanDeps(fr *FlatResolved, deps map[int32][]uint32) bool {
	changed := false
	for _, rs := range fr.RecursiveScans {
		if linkColScanSliceDeps(rs.OutputColIDs, rs.NonRecursiveColIDs, deps) {
			changed = true
		}
		if linkColScanSliceDeps(rs.OutputColIDs, rs.RecursiveColIDs, deps) {
			changed = true
		}
	}

	return changed
}

func propagateRecursiveRefDeps(
	fr *FlatResolved,
	deps map[int32][]uint32,
	recOutByNode map[uint32][]int32,
) bool {
	changed := false
	for _, rr := range fr.RecursiveRefs {
		outCols, ok := recOutByNode[rr.RecursiveScanNode]
		if !ok {
			continue
		}
		if linkColScanSliceDeps(rr.ColIDs, outCols, deps) {
			changed = true
		}
	}

	return changed
}

func linkColScanSliceDeps(dstCols, srcCols []int32, deps map[int32][]uint32) bool {
	changed := false
	for i := 0; i < len(dstCols) && i < len(srcCols); i++ {
		srcID := srcCols[i]
		dstID := dstCols[i]
		if srcID == 0 || dstID == 0 {
			continue
		}

		if mergeColScanDeps(deps, dstID, deps[srcID]) {
			changed = true
		}
	}

	return changed
}

func mergeColScanDeps(deps map[int32][]uint32, dstID int32, add []uint32) bool {
	changed := false
	for _, scanID := range add {
		if !slices.Contains(deps[dstID], scanID) {
			deps[dstID] = append(deps[dstID], scanID)
			changed = true
		}
	}

	return changed
}

func seedTableScanColOrigins(fr *FlatResolved) map[int32][]ColOrigin {
	colOrigins := make(map[int32][]ColOrigin, len(fr.Columns))
	for _, sc := range fr.TableScans {
		for i, colID := range sc.ColumnIDs {
			var colName string
			if i < len(sc.TableColNames) {
				colName = sc.TableColNames[i]
			}
			if colName == "" {
				continue
			}

			isPseudo := i < len(sc.IsPseudo) && sc.IsPseudo[i]
			orig := ColOrigin{
				ScanID:   sc.ScanID,
				ColPath:  colName,
				IsPseudo: isPseudo,
			}
			if !slices.Contains(colOrigins[colID], orig) {
				colOrigins[colID] = append(colOrigins[colID], orig)
			}
		}
	}

	return colOrigins
}

func propagateComputedColOrigins(fr *FlatResolved, colOrigins map[int32][]ColOrigin) bool {
	changed := false
	for _, cc := range fr.ComputedCols {
		if cc.ColID == 0 || cc.ExprID == InvalidNode {
			continue
		}

		origins := ExtractPrunableScanOrigins(fr, cc.ExprID, colOrigins)
		if len(origins) > 0 && mergeScanColOrigins(colOrigins, cc.ColID, origins) {
			changed = true
		}
	}

	return changed
}

func propagateWithRefOrigins(
	fr *FlatResolved,
	colOrigins map[int32][]ColOrigin,
	withByName map[string]int,
) bool {
	changed := false
	for _, wr := range fr.WithRefs {
		idx := resolveWithEntryIndex(fr, wr, withByName)
		if idx < 0 || idx >= len(fr.WithEntries) {
			continue
		}
		if linkScanColSliceOrigins(wr.ColIDs, fr.WithEntries[idx].OutputColIDs, colOrigins) {
			changed = true
		}
	}

	return changed
}

func propagateSetOpOrigins(fr *FlatResolved, colOrigins map[int32][]ColOrigin) bool {
	changed := false
	for _, op := range fr.SetOps {
		for _, inCols := range op.InputColIDLists {
			if linkScanColSliceOrigins(op.OutputColIDs, inCols, colOrigins) {
				changed = true
			}
		}
	}

	return changed
}

func propagateRecursiveScanOrigins(fr *FlatResolved, colOrigins map[int32][]ColOrigin) bool {
	changed := false
	for _, rs := range fr.RecursiveScans {
		if linkScanColSliceOrigins(rs.OutputColIDs, rs.NonRecursiveColIDs, colOrigins) {
			changed = true
		}
		if linkScanColSliceOrigins(rs.OutputColIDs, rs.RecursiveColIDs, colOrigins) {
			changed = true
		}
	}

	return changed
}

func propagateRecursiveRefOrigins(
	fr *FlatResolved,
	colOrigins map[int32][]ColOrigin,
	recOutByNode map[uint32][]int32,
) bool {
	changed := false
	for _, rr := range fr.RecursiveRefs {
		outCols, ok := recOutByNode[rr.RecursiveScanNode]
		if !ok {
			continue
		}
		if linkScanColSliceOrigins(rr.ColIDs, outCols, colOrigins) {
			changed = true
		}
	}

	return changed
}

// PropagateColumnModes propagates catalog FieldMode and nullability from base
// TableScans across pass-through ComputedCols, WithEntries/WithRefs, SetOps,
// and RecursiveScans while honoring outer-join and outer-ArrayScan nullification.
func PropagateColumnModes(fr *FlatResolved) {
	if fr == nil || len(fr.Columns) == 0 {
		return
	}

	nullifiedCols := collectOuterNullifiedCols(fr)
	for colID := range nullifiedCols {
		if idx, ok := fr.ColByID[colID]; ok && int(idx) < len(fr.Columns) {
			fr.Columns[idx].Mode = catalog.ModeNullable
			fr.Columns[idx].HasNullability = true
		}
	}

	withByName := make(map[string]int, len(fr.WithEntries))
	for i, we := range fr.WithEntries {
		if we.LowerName != "" {
			withByName[we.LowerName] = i
		}
	}

	for range maxOriginPropIters {
		runColumnModeFixedPoint(fr, nullifiedCols, withByName)
		if !propagateRecursiveModes(fr, nullifiedCols, withByName) {
			return
		}
	}
	runColumnModeFixedPoint(fr, nullifiedCols, withByName)
}

func runColumnModeFixedPoint(
	fr *FlatResolved,
	nullifiedCols map[int32]bool,
	withByName map[string]int,
) {
	lookup := func(colID int32) (catalog.FieldMode, bool) {
		return storedColumnMode(fr, colID)
	}

	changed := true
	for iter := 0; changed && iter < maxOriginPropIters; iter++ {
		changed = false
		if propagateComputedColModes(fr, nullifiedCols, lookup, nil, 0, 0) {
			changed = true
		}
		if propagateWithRefModes(fr, nullifiedCols, withByName, lookup, nil, 0, 0) {
			changed = true
		}
		if propagateSetOpModes(fr, nullifiedCols, lookup, nil, 0, 0) {
			changed = true
		}
	}
}

func collectOuterNullifiedCols(fr *FlatResolved) map[int32]bool {
	nullified := make(map[int32]bool)
	for _, js := range fr.JoinScans {
		if js.JoinType == googlesql.ResolvedJoinScanEnums_JoinTypeLeft ||
			js.JoinType == googlesql.ResolvedJoinScanEnums_JoinTypeFull {
			markNonZeroColIDs(nullified, js.RightColIDs)
		}
		if js.JoinType == googlesql.ResolvedJoinScanEnums_JoinTypeRight ||
			js.JoinType == googlesql.ResolvedJoinScanEnums_JoinTypeFull {
			markNonZeroColIDs(nullified, js.LeftColIDs)
		}
	}

	for _, as := range fr.ArrayScans {
		if !as.IsOuter {
			continue
		}
		if as.ElemColID != 0 {
			nullified[as.ElemColID] = true
		}
		markNonZeroColIDs(nullified, as.ElementColIDs)
		if as.OffsetColID != 0 {
			nullified[as.OffsetColID] = true
		}
	}

	for _, cc := range fr.ComputedCols {
		if cc.IsGroupingSetNullified && cc.ColID != 0 {
			nullified[cc.ColID] = true
		}
	}

	return nullified
}

func markNonZeroColIDs(dst map[int32]bool, ids []int32) {
	for _, id := range ids {
		if id != 0 {
			dst[id] = true
		}
	}
}

type colModeLookupFn func(int32) (catalog.FieldMode, bool)

func storedColumnMode(fr *FlatResolved, colID int32) (catalog.FieldMode, bool) {
	if fr == nil || colID == 0 {
		return "", false
	}

	idx, ok := fr.ColByID[colID]
	if !ok || int(idx) >= len(fr.Columns) {
		return "", false
	}

	col := fr.Columns[idx]
	if !col.HasNullability || col.Mode == "" {
		return "", false
	}

	return col.Mode, true
}

func setColumnMode(fr *FlatResolved, colID int32, mode catalog.FieldMode) bool {
	if fr == nil || colID == 0 || mode == "" {
		return false
	}

	idx, ok := fr.ColByID[colID]
	if !ok || int(idx) >= len(fr.Columns) {
		return false
	}

	cur := &fr.Columns[idx]
	if cur.HasNullability {
		if cur.Mode == mode || cur.Mode == catalog.ModeNullable {
			return false
		}
		if mode == catalog.ModeNullable {
			cur.Mode = catalog.ModeNullable

			return true
		}

		return false
	}

	cur.Mode = mode
	cur.HasNullability = true

	return true
}

func setModeTarget(
	fr *FlatResolved,
	colID int32,
	mode catalog.FieldMode,
	overlay map[int32]catalog.FieldMode,
) bool {
	if overlay == nil {
		return setColumnMode(fr, colID, mode)
	}

	if cur, ok := overlay[colID]; ok {
		if cur == mode || cur == catalog.ModeNullable {
			return false
		}
		if mode != catalog.ModeNullable {
			return false
		}
	}
	overlay[colID] = mode

	return true
}

func nodeInSubtreeRange(nodeIdx, lo, hi uint32) bool {
	if hi == 0 {
		return true
	}

	return nodeIdx >= lo && nodeIdx < hi
}

func propagateComputedColModes(
	fr *FlatResolved,
	nullifiedCols map[int32]bool,
	lookup colModeLookupFn,
	overlay map[int32]catalog.FieldMode,
	subLo, subHi uint32,
) bool {
	changed := false
	for _, cc := range fr.ComputedCols {
		if cc.ColID == 0 || cc.ExprID == InvalidNode || !nodeInSubtreeRange(cc.NodeIdx, subLo, subHi) {
			continue
		}
		if nullifiedCols[cc.ColID] {
			continue
		}

		mode, ok := evalExprColumnMode(fr, cc.ExprID, nullifiedCols, lookup)
		if ok && setModeTarget(fr, cc.ColID, mode, overlay) {
			changed = true
		}
	}

	return changed
}

func propagateWithRefModes(
	fr *FlatResolved,
	nullifiedCols map[int32]bool,
	withByName map[string]int,
	lookup colModeLookupFn,
	overlay map[int32]catalog.FieldMode,
	subLo, subHi uint32,
) bool {
	changed := false
	for _, wr := range fr.WithRefs {
		if !nodeInSubtreeRange(wr.NodeIdx, subLo, subHi) {
			continue
		}

		idx := resolveWithEntryIndex(fr, wr, withByName)
		if idx < 0 || idx >= len(fr.WithEntries) {
			continue
		}

		srcCols := fr.WithEntries[idx].OutputColIDs
		for i := 0; i < len(wr.ColIDs) && i < len(srcCols); i++ {
			dst := wr.ColIDs[i]
			src := srcCols[i]
			if dst == 0 || src == 0 || nullifiedCols[dst] {
				continue
			}

			if srcMode, ok := lookup(src); ok && setModeTarget(fr, dst, srcMode, overlay) {
				changed = true
			}
		}
	}

	return changed
}

func propagateSetOpModes(
	fr *FlatResolved,
	nullifiedCols map[int32]bool,
	lookup colModeLookupFn,
	overlay map[int32]catalog.FieldMode,
	subLo, subHi uint32,
) bool {
	changed := false
	for _, op := range fr.SetOps {
		if len(op.InputColIDLists) == 0 || !nodeInSubtreeRange(op.NodeIdx, subLo, subHi) {
			continue
		}

		for colIdx, dst := range op.OutputColIDs {
			if dst == 0 || nullifiedCols[dst] {
				continue
			}

			mode, ok := combineSetOpColumnMode(op.InputColIDLists, colIdx, nullifiedCols, lookup)
			if ok && setModeTarget(fr, dst, mode, overlay) {
				changed = true
			}
		}
	}

	return changed
}

func combineSetOpColumnMode(
	inLists [][]int32,
	colIdx int,
	nullifiedCols map[int32]bool,
	lookup colModeLookupFn,
) (catalog.FieldMode, bool) {
	if len(inLists) == 0 {
		return "", false
	}

	allRequired := true
	allRepeated := true
	for _, inCols := range inLists {
		if colIdx >= len(inCols) || inCols[colIdx] == 0 {
			return "", false
		}
		inID := inCols[colIdx]
		if nullifiedCols[inID] {
			return catalog.ModeNullable, true
		}
		m, ok := lookup(inID)
		if ok && m == catalog.ModeNullable {
			return catalog.ModeNullable, true
		}
		if !ok || m != catalog.ModeRequired {
			allRequired = false
		}
		if !ok || m != catalog.ModeRepeated {
			allRepeated = false
		}
	}

	if allRequired {
		return catalog.ModeRequired, true
	}
	if allRepeated {
		return catalog.ModeRepeated, true
	}

	return "", false
}

func propagateRecursiveModes(
	fr *FlatResolved,
	nullifiedCols map[int32]bool,
	withByName map[string]int,
) bool {
	if len(fr.RecursiveScans) == 0 {
		return false
	}

	changed := false
	for _, rs := range fr.RecursiveScans {
		if propagateSingleRecursiveScanModes(fr, rs, nullifiedCols, withByName) {
			changed = true
		}
	}

	return changed
}

func propagateSingleRecursiveScanModes(
	fr *FlatResolved,
	rs RecursiveScanInfo,
	nullifiedCols map[int32]bool,
	withByName map[string]int,
) bool {
	candidates, changed := seedRecursiveModeCandidates(fr, rs, nullifiedCols)
	if len(candidates) == 0 {
		return changed
	}

	subLo := rs.RecursiveNode
	var subHi uint32
	if subLo != InvalidNode && int(subLo) < len(fr.Exprs) {
		subHi = fr.Exprs[subLo].SubtreeEnd
	}

	for len(candidates) > 0 {
		overlay := buildRecursiveOverlay(fr, rs, candidates, nullifiedCols, withByName, subLo, subHi)
		removed, downgraded := pruneRecursiveModeCandidates(fr, rs, candidates, overlay, nullifiedCols)
		if downgraded {
			changed = true
		}
		if !removed {
			break
		}
	}

	for j, candMode := range candidates {
		if j < len(rs.OutputColIDs) && setColumnMode(fr, rs.OutputColIDs[j], candMode) {
			changed = true
		}
	}

	return changed
}

func seedRecursiveModeCandidates(
	fr *FlatResolved,
	rs RecursiveScanInfo,
	nullifiedCols map[int32]bool,
) (map[int]catalog.FieldMode, bool) {
	changed := false
	candidates := make(map[int]catalog.FieldMode)
	for j, dst := range rs.OutputColIDs {
		if dst == 0 || nullifiedCols[dst] || j >= len(rs.NonRecursiveColIDs) {
			continue
		}
		nrID := rs.NonRecursiveColIDs[j]
		if nrID == 0 {
			continue
		}

		m, ok := storedColumnMode(fr, nrID)
		if (ok && m == catalog.ModeNullable) || nullifiedCols[nrID] {
			if setColumnMode(fr, dst, catalog.ModeNullable) {
				changed = true
			}

			continue
		}
		if ok && (m == catalog.ModeRequired || m == catalog.ModeRepeated) {
			candidates[j] = m
		}
	}

	return candidates, changed
}

func buildRecursiveOverlay(
	fr *FlatResolved,
	rs RecursiveScanInfo,
	candidates map[int]catalog.FieldMode,
	nullifiedCols map[int32]bool,
	withByName map[string]int,
	subLo, subHi uint32,
) map[int32]catalog.FieldMode {
	overlay := make(map[int32]catalog.FieldMode, len(candidates)*2)
	for j, candMode := range candidates {
		if j < len(rs.OutputColIDs) {
			overlay[rs.OutputColIDs[j]] = candMode
		}
	}

	lookup := func(colID int32) (catalog.FieldMode, bool) {
		if m, ok := overlay[colID]; ok {
			return m, true
		}

		return storedColumnMode(fr, colID)
	}

	localChanged := true
	for iter := 0; localChanged && iter < maxOriginPropIters; iter++ {
		localChanged = propagateRecursiveRefOverlay(fr, rs, nullifiedCols, lookup, overlay)
		if propagateComputedColModes(fr, nullifiedCols, lookup, overlay, subLo, subHi) {
			localChanged = true
		}
		if propagateWithRefModes(fr, nullifiedCols, withByName, lookup, overlay, subLo, subHi) {
			localChanged = true
		}
		if propagateSetOpModes(fr, nullifiedCols, lookup, overlay, subLo, subHi) {
			localChanged = true
		}
	}

	return overlay
}

func propagateRecursiveRefOverlay(
	fr *FlatResolved,
	rs RecursiveScanInfo,
	nullifiedCols map[int32]bool,
	lookup colModeLookupFn,
	overlay map[int32]catalog.FieldMode,
) bool {
	changed := false
	for _, rr := range fr.RecursiveRefs {
		if rr.RecursiveScanNode != rs.NodeIdx {
			continue
		}
		for i := 0; i < len(rr.ColIDs) && i < len(rs.OutputColIDs); i++ {
			dst := rr.ColIDs[i]
			src := rs.OutputColIDs[i]
			if dst == 0 || src == 0 || nullifiedCols[dst] {
				continue
			}
			if m, ok := lookup(src); ok && setModeTarget(fr, dst, m, overlay) {
				changed = true
			}
		}
	}

	return changed
}

func pruneRecursiveModeCandidates(
	fr *FlatResolved,
	rs RecursiveScanInfo,
	candidates map[int]catalog.FieldMode,
	overlay map[int32]catalog.FieldMode,
	nullifiedCols map[int32]bool,
) (removed, downgraded bool) {
	for j, candMode := range candidates {
		if j >= len(rs.RecursiveColIDs) || rs.RecursiveColIDs[j] == 0 {
			delete(candidates, j)
			removed = true

			continue
		}

		recID := rs.RecursiveColIDs[j]
		if nullifiedCols[recID] {
			if setColumnMode(fr, rs.OutputColIDs[j], catalog.ModeNullable) {
				downgraded = true
			}
			delete(candidates, j)
			removed = true

			continue
		}

		recMode, ok := overlay[recID]
		if !ok {
			recMode, ok = storedColumnMode(fr, recID)
		}
		if ok && recMode == candMode {
			continue
		}

		if ok && recMode == catalog.ModeNullable && setColumnMode(fr, rs.OutputColIDs[j], catalog.ModeNullable) {
			downgraded = true
		}
		delete(candidates, j)
		removed = true
	}

	return removed, downgraded
}

func evalExprColumnMode(
	fr *FlatResolved,
	exprID uint32,
	nullifiedCols map[int32]bool,
	lookup colModeLookupFn,
) (catalog.FieldMode, bool) {
	cur := unwrapLosslessCast(fr, exprID)
	if cur == InvalidNode {
		return "", false
	}

	switch fr.ExprKind(cur) {
	case googlesql.ResolvedNodeKindResolvedLiteral:
		if (fr.Exprs[cur].Flags & ResolvedExprFlagIsNull) != 0 {
			return catalog.ModeNullable, true
		}

		return "", false
	case googlesql.ResolvedNodeKindResolvedColumnRef:
		refColID := fr.Exprs[cur].ColID
		if nullifiedCols[refColID] {
			return catalog.ModeNullable, true
		}

		return lookup(refColID)
	case googlesql.ResolvedNodeKindResolvedGetStructField:
		return evalStructFieldChainMode(fr, cur, nullifiedCols, lookup)
	default:
		return "", false
	}
}

func evalStructFieldChainMode(
	fr *FlatResolved,
	exprID uint32,
	nullifiedCols map[int32]bool,
	lookup colModeLookupFn,
) (catalog.FieldMode, bool) {
	baseColID, fieldIdxs, ok := collectStructFieldChain(fr, exprID)
	if !ok {
		return "", false
	}
	if nullifiedCols[baseColID] {
		return catalog.ModeNullable, true
	}

	baseMode, baseOK := lookup(baseColID)
	if !baseOK {
		return "", false
	}
	if baseMode == catalog.ModeNullable {
		return catalog.ModeNullable, true
	}
	if baseMode != catalog.ModeRequired {
		return "", false
	}

	return aggregateStructOriginsMode(fr, fr.ColOrigins[baseColID], fieldIdxs)
}

func collectStructFieldChain(fr *FlatResolved, exprID uint32) (int32, []int32, bool) {
	var fieldIdxs []int32
	cur := exprID
	for cur != InvalidNode && fr.ExprKind(cur) == googlesql.ResolvedNodeKindResolvedGetStructField {
		sf, ok := fr.structFieldForExpr(cur)
		if !ok || sf.FieldIdx < 0 {
			return 0, nil, false
		}
		fieldIdxs = append(fieldIdxs, sf.FieldIdx)
		cur = unwrapLosslessCast(fr, sf.InnerExprID)
	}

	if cur == InvalidNode || fr.ExprKind(cur) != googlesql.ResolvedNodeKindResolvedColumnRef || len(fieldIdxs) == 0 {
		return 0, nil, false
	}

	slices.Reverse(fieldIdxs)

	return fr.Exprs[cur].ColID, fieldIdxs, true
}

func aggregateStructOriginsMode(
	fr *FlatResolved,
	baseOrigins []ColOrigin,
	fieldIdxs []int32,
) (catalog.FieldMode, bool) {
	if len(baseOrigins) == 0 {
		return "", false
	}

	var commonMode catalog.FieldMode
	for i, base := range baseOrigins {
		m, ok := resolveStructChainOriginMode(fr, base, fieldIdxs)
		if !ok {
			return "", false
		}
		if m == catalog.ModeNullable {
			return catalog.ModeNullable, true
		}
		if i == 0 {
			commonMode = m
		} else if commonMode != m {
			return "", false
		}
	}

	if commonMode == "" {
		return "", false
	}

	return commonMode, true
}

func resolveStructChainOriginMode(
	fr *FlatResolved,
	base ColOrigin,
	fieldIdxs []int32,
) (catalog.FieldMode, bool) {
	if base.PartitionOnly || base.ColPath == "" {
		return "", false
	}

	scan, ok := fr.ScanByID(base.ScanID)
	if !ok || scan.Meta == nil {
		return "", false
	}

	parts := strings.Split(base.ColPath, ".")
	curField, prefixMode, ok := verifyStructOriginPrefix(scan.Meta, parts)
	if !ok {
		return "", false
	}
	if prefixMode != catalog.ModeRequired {
		return prefixMode, true
	}

	return walkStructOriginFields(curField, fieldIdxs)
}

func verifyStructOriginPrefix(meta *catalog.TableMeta, parts []string) (*catalog.ColumnMeta, catalog.FieldMode, bool) {
	for i := 1; i <= len(parts); i++ {
		cm, found := meta.FindField(parts[:i]...)
		if !found {
			return nil, "", false
		}
		mode := cm.EffectiveMode()
		if mode == catalog.ModeNullable {
			return nil, catalog.ModeNullable, true
		}
		if mode != catalog.ModeRequired {
			return nil, "", false
		}
	}

	curField, found := meta.FindField(parts...)
	if !found {
		return nil, "", false
	}

	return curField, catalog.ModeRequired, true
}

func walkStructOriginFields(curField *catalog.ColumnMeta, fieldIdxs []int32) (catalog.FieldMode, bool) {
	for i, fIdx := range fieldIdxs {
		next, okNext := curField.FieldAt(int(fIdx))
		if !okNext {
			return "", false
		}

		mode := next.EffectiveMode()
		if i == len(fieldIdxs)-1 {
			return mode, true
		}
		if mode == catalog.ModeNullable {
			return catalog.ModeNullable, true
		}
		if mode != catalog.ModeRequired {
			return "", false
		}

		curField = next
	}

	return "", false
}

func linkScanColSliceOrigins(dstCols, srcCols []int32, colOrigins map[int32][]ColOrigin) bool {
	changed := false
	for i := 0; i < len(dstCols) && i < len(srcCols); i++ {
		srcID := srcCols[i]
		dstID := dstCols[i]
		if srcID == 0 || dstID == 0 {
			continue
		}

		if mergeScanColOrigins(colOrigins, dstID, colOrigins[srcID]) {
			changed = true
		}
	}

	return changed
}

func mergeScanColOrigins(colOrigins map[int32][]ColOrigin, dstID int32, add []ColOrigin) bool {
	changed := false
	for _, item := range add {
		if !slices.Contains(colOrigins[dstID], item) {
			colOrigins[dstID] = append(colOrigins[dstID], item)
			changed = true
		}
	}

	return changed
}

// ExtractPrunableScanOrigins resolves base scan column origins for exprID,
// unwrapping lossless casts, BigQuery partition-prunable temporal wrappers, and
// nested STRUCT field chains.
func ExtractPrunableScanOrigins(
	fr *FlatResolved,
	exprID uint32,
	colOrigins map[int32][]ColOrigin,
) []ColOrigin {
	if fr == nil || exprID == InvalidNode {
		return nil
	}

	cur := unwrapLosslessCast(fr, exprID)
	if cur == InvalidNode {
		return nil
	}

	if inner, ok := unwrapPartitionTemporalCast(fr, cur); ok {
		return markOriginsPartitionOnly(ExtractPrunableScanOrigins(fr, inner, colOrigins), nil)
	}

	if inner, blockedScans, ok := unwrapPartitionTemporalCall(fr, cur, colOrigins); ok {
		return markOriginsPartitionOnly(ExtractPrunableScanOrigins(fr, inner, colOrigins), blockedScans)
	}

	return extractDirectScanOrigins(fr, cur, colOrigins)
}

func unwrapPartitionTemporalCast(fr *FlatResolved, exprID uint32) (uint32, bool) {
	if fr.ExprKind(exprID) != googlesql.ResolvedNodeKindResolvedCast {
		return InvalidNode, false
	}

	castInfo, ok := fr.castForExpr(exprID)
	if !ok || castInfo.ReturnNullOnError || castInfo.HasFormat || castInfo.InnerExprID == InvalidNode {
		return InvalidNode, false
	}

	if !isTemporalBaseType(fr.typeBaseName(castInfo.SrcTypeID)) ||
		!isTemporalBaseType(fr.typeBaseName(castInfo.DstTypeID)) {
		return InvalidNode, false
	}

	return castInfo.InnerExprID, true
}

func unwrapPartitionTemporalCall(
	fr *FlatResolved,
	exprID uint32,
	colOrigins map[int32][]ColOrigin,
) (uint32, map[uint32]bool, bool) {
	if fr.ExprKind(exprID) != googlesql.ResolvedNodeKindResolvedFunctionCall {
		return InvalidNode, nil, false
	}

	fc, ok := fr.funcCallForExpr(exprID)
	if !ok || fc.IsSafeErrorMode || len(fc.ArgExprIDs) == 0 {
		return InvalidNode, nil, false
	}

	if !isTemporalBaseType(fr.ExprBaseType(fc.ArgExprIDs[0])) {
		return InvalidNode, nil, false
	}

	if !isPartitionPrunableTemporalFunc(fr, fc.FuncKey, fc.ArgExprIDs) {
		return InvalidNode, nil, false
	}

	return fc.ArgExprIDs[0], referencedScanSetForSlice(fr, fc.ArgExprIDs[1:], colOrigins), true
}

func isPartitionPrunableTemporalFunc(fr *FlatResolved, fnKey string, argIDs []uint32) bool {
	switch fnKey {
	case "date", "$extract_date", "timestamp":
		return len(argIDs) >= 1 && len(argIDs) <= 2
	case "datetime":
		return len(argIDs) == 1 && fr.ExprBaseType(argIDs[0]) == "DATE"
	case "timestamp_trunc", "date_trunc", "datetime_trunc":
		return len(argIDs) >= 2 && len(argIDs) <= 3
	case "timestamp_add", "timestamp_sub", "date_add", "date_sub", "datetime_add", "datetime_sub":
		return len(argIDs) == 3
	default:
		return false
	}
}

func isTemporalBaseType(base string) bool {
	switch base {
	case "DATE", "DATETIME", "TIMESTAMP":
		return true
	default:
		return false
	}
}

func markOriginsPartitionOnly(origins []ColOrigin, blockedScans map[uint32]bool) []ColOrigin {
	if len(origins) == 0 {
		return nil
	}

	out := make([]ColOrigin, 0, len(origins))
	for _, orig := range origins {
		if blockedScans[orig.ScanID] {
			continue
		}

		orig.PartitionOnly = true
		if !slices.Contains(out, orig) {
			out = append(out, orig)
		}
	}

	return out
}

func extractDirectScanOrigins(
	fr *FlatResolved,
	exprID uint32,
	colOrigins map[int32][]ColOrigin,
) []ColOrigin {
	cur := unwrapLosslessCast(fr, exprID)
	var fieldIdxs []int32

	for cur != InvalidNode && fr.ExprKind(cur) == googlesql.ResolvedNodeKindResolvedGetStructField {
		sf, ok := fr.structFieldForExpr(cur)
		if !ok || sf.FieldIdx < 0 {
			return nil
		}

		fieldIdxs = append(fieldIdxs, sf.FieldIdx)
		cur = unwrapLosslessCast(fr, sf.InnerExprID)
	}

	if cur == InvalidNode || fr.ExprKind(cur) != googlesql.ResolvedNodeKindResolvedColumnRef {
		return nil
	}

	baseOrigins := colOrigins[fr.Exprs[cur].ColID]
	if len(baseOrigins) == 0 || len(fieldIdxs) == 0 {
		return baseOrigins
	}

	return extendOriginsWithFields(fr, baseOrigins, fieldIdxs)
}

func extendOriginsWithFields(fr *FlatResolved, baseOrigins []ColOrigin, fieldIdxs []int32) []ColOrigin {
	slices.Reverse(fieldIdxs)
	var extended []ColOrigin
	for _, base := range baseOrigins {
		if base.PartitionOnly {
			continue
		}

		if subPath := extendScanColPath(fr, base, fieldIdxs); subPath != "" {
			extended = append(extended, ColOrigin{
				ScanID:   base.ScanID,
				ColPath:  subPath,
				IsPseudo: base.IsPseudo,
			})
		}
	}

	return extended
}

func extendScanColPath(fr *FlatResolved, base ColOrigin, fieldIdxs []int32) string {
	scan, ok := fr.ScanByID(base.ScanID)
	if !ok || scan.Meta == nil || base.ColPath == "" {
		return ""
	}

	parts := strings.Split(base.ColPath, ".")
	cur, found := scan.Meta.FindField(parts...)
	if !found {
		return ""
	}

	for _, idx := range fieldIdxs {
		next, okNext := cur.FieldAt(int(idx))
		if !okNext {
			return ""
		}

		parts = append(parts, next.Name)
		cur = next
	}

	return strings.Join(parts, ".")
}

func unwrapLosslessCast(fr *FlatResolved, exprID uint32) uint32 {
	for exprID != InvalidNode && fr.ExprKind(exprID) == googlesql.ResolvedNodeKindResolvedCast {
		castInfo, ok := fr.castForExpr(exprID)
		if !ok || castInfo.ReturnNullOnError || castInfo.HasFormat || castInfo.InnerExprID == InvalidNode {
			return exprID
		}

		if !isLosslessUpcastPair(fr.typeName(castInfo.SrcTypeID), fr.typeName(castInfo.DstTypeID)) {
			return exprID
		}

		exprID = castInfo.InnerExprID
	}

	return exprID
}

func isLosslessUpcastPair(src, dst string) bool {
	src = strings.ToUpper(strings.TrimSpace(src))
	dst = strings.ToUpper(strings.TrimSpace(dst))
	if src == "" || dst == "" {
		return false
	}

	if src == dst {
		return true
	}

	if src == "DATE" && dst == "DATETIME" {
		return true
	}

	if src == "INT32" {
		return dst == "INT64" || dst == "NUMERIC" || dst == "BIGNUMERIC" || dst == "FLOAT64"
	}

	if src == "INT64" {
		return dst == "NUMERIC" || dst == "BIGNUMERIC"
	}

	return false
}

// EvaluateScanPredicateStates evaluates all PredicateRoots in fr in pure Go,
// populating PartitionSargable, PartitionReferenced, ClusterSargableMask, and
// ClusterRefMask on fr.TableScans and returning per-scan ScanFilterState.
func EvaluateScanPredicateStates(fr *FlatResolved) map[uint32]*ScanFilterState {
	if fr == nil {
		return nil
	}

	if fr.ColOrigins == nil {
		PropagateScanColOrigins(fr)
	}

	states := make(map[uint32]*ScanFilterState, len(fr.TableScans))
	for i := range fr.TableScans {
		sc := &fr.TableScans[i]
		sc.PartitionSargable = false
		sc.PartitionReferenced = false
		sc.PartitionInArrayJoinOn = false
		sc.ClusterSargableMask = 0
		sc.ClusterRefMask = 0
		states[sc.ScanID] = NewScanFilterState()
	}

	refsByEntry := collectWithRefsByEntry(fr)
	multiRefScans := buildMultiRefCTEScanMap(fr, refsByEntry)
	multiRefTargets := make(map[uint32]map[SargableTarget]struct{})

	for _, pred := range fr.PredicateRoots {
		predScope := enclosingSubqueryScan(fr, pred.ExprID)
		allowedScans := allowedScansForSubqueryScope(fr, predScope)
		inArrayJoinOn := pred.OwnerKind == googlesql.ResolvedNodeKindResolvedArrayScan
		markAnyReferencedScanCols(fr, pred.ExprID, allowedScans, inArrayJoinOn, fr.ColOrigins, states)

		joinAllowed, hasJoinConstraint := allowedScansForJoinOnPredicate(fr, pred)
		if hasJoinConstraint {
			allowedScans = intersectScanSets(allowedScans, joinAllowed)
		}

		mergeTargetScanID := mergeTargetScanForPredicate(fr, pred)

		for tgt := range EvalSargableTargets(fr, pred.ExprID, false, fr.ColOrigins) {
			if mergeTargetScanID != 0 && tgt.ScanID == mergeTargetScanID {
				// MERGE target pruning depends jointly on ON and every target-reading WHEN clause;
				// handled by evaluateMergeTargetPredicates below.
				continue
			}

			if allowedScans != nil && !allowedScans[tgt.ScanID] {
				continue
			}

			if entryIdx, isMultiCTE := multiRefScans[tgt.ScanID]; isMultiCTE &&
				!nodeInsideWithEntry(fr, pred.OwnerNodeIdx, entryIdx) {
				recordMultiRefCTETarget(fr, pred, entryIdx, refsByEntry[entryIdx], tgt, multiRefTargets)
				continue
			}

			applySargableTarget(states, tgt)
		}
	}

	evaluateMergeTargetPredicates(fr, states)
	applyIntersectedMultiRefCTETargets(fr, refsByEntry, multiRefTargets, states)

	syncScanMasksFromStates(fr, states)
	fr.predicatesEvaluated = true

	return states
}

func mergeTargetScanForPredicate(fr *FlatResolved, pred PredicateRootInfo) uint32 {
	if pred.OwnerKind != googlesql.ResolvedNodeKindResolvedMergeStmt || len(fr.MergeStmts) == 0 {
		return 0
	}

	for i := range fr.MergeStmts {
		if fr.MergeStmts[i].NodeIdx == pred.OwnerNodeIdx {
			return fr.MergeStmts[i].TargetScanID
		}
	}

	return 0
}

func isLiteralFalseExpr(fr *FlatResolved, exprID uint32) bool {
	if fr == nil || exprID == InvalidNode || uint64(exprID) >= uint64(len(fr.Exprs)) {
		return false
	}

	e := fr.Exprs[exprID]
	if fr.ExprKind(exprID) != googlesql.ResolvedNodeKindResolvedLiteral || e.AuxIdx == InvalidNode || int(e.AuxIdx) >= len(fr.Literals) {
		return false
	}

	lit := fr.Literals[e.AuxIdx]

	return !lit.IsNull && strings.EqualFold(lit.SQLLiteral, "false")
}

func mergeTargetSargableSet(fr *FlatResolved, exprID, targetScanID uint32) map[SargableTarget]bool {
	if exprID == InvalidNode || targetScanID == 0 {
		return nil
	}

	var out map[SargableTarget]bool
	for tgt := range EvalSargableTargets(fr, exprID, false, fr.ColOrigins) {
		if tgt.ScanID != targetScanID {
			continue
		}
		if out == nil {
			out = make(map[SargableTarget]bool)
		}
		out[tgt] = true
	}

	return out
}

// evaluateMergeTargetPredicates applies BigQuery's MERGE target pruning rules:
//   - WHEN NOT MATCHED BY SOURCE evaluates target rows where ON is false, so
//     every such clause must independently constrain the target partition/cluster
//     column (an ON predicate alone cannot prune it).
//   - WHEN MATCHED is pruned if ON is literal FALSE, ON constrains the target,
//     or every WHEN MATCHED clause constrains the target.
//   - WHEN NOT MATCHED BY TARGET requires scanning target rows matching ON
//     unless ON is literal FALSE, so target pruning requires ON to constrain it.
func evaluateMergeTargetPredicates(fr *FlatResolved, states map[uint32]*ScanFilterState) {
	for i := range fr.MergeStmts {
		evaluateSingleMergeTarget(fr, &fr.MergeStmts[i], states)
	}
}

type mergeWhenAnalysis struct {
	hasNotMatchedByTarget  bool
	matchedWhenTargets     []map[SargableTarget]bool
	notMatchedBySrcTargets []map[SargableTarget]bool
}

func evaluateSingleMergeTarget(fr *FlatResolved, ms *MergeStmtInfo, states map[uint32]*ScanFilterState) {
	if ms.TargetScanID == 0 {
		return
	}

	onFalse := isLiteralFalseExpr(fr, ms.MergeExprID)
	onTargets := mergeTargetSargableSet(fr, ms.MergeExprID, ms.TargetScanID)
	candidates := make(map[SargableTarget]struct{}, len(onTargets))
	addSargableCandidates(candidates, onTargets)

	whens := collectMergeWhenTargets(fr, ms, states, candidates)

	for tgt := range candidates {
		if mergeTargetPrunedByClauseSet(tgt, onFalse, onTargets, whens) {
			applySargableTarget(states, tgt)
		}
	}
}

func collectMergeWhenTargets(
	fr *FlatResolved,
	ms *MergeStmtInfo,
	states map[uint32]*ScanFilterState,
	candidates map[SargableTarget]struct{},
) mergeWhenAnalysis {
	var out mergeWhenAnalysis
	for _, w := range ms.Whens {
		switch w.MatchType {
		case googlesql.ResolvedMergeWhenEnums_MatchTypeNotMatchedByTarget:
			out.hasNotMatchedByTarget = true
		case googlesql.ResolvedMergeWhenEnums_MatchTypeMatched:
			wt := extractMergeWhenTargets(fr, w.MatchExprID, ms.TargetScanID, states, candidates)
			out.matchedWhenTargets = append(out.matchedWhenTargets, wt)
		case googlesql.ResolvedMergeWhenEnums_MatchTypeNotMatchedBySource:
			wt := extractMergeWhenTargets(fr, w.MatchExprID, ms.TargetScanID, states, candidates)
			out.notMatchedBySrcTargets = append(out.notMatchedBySrcTargets, wt)
		default:
		}
	}

	return out
}

func extractMergeWhenTargets(
	fr *FlatResolved,
	matchExprID, targetScanID uint32,
	states map[uint32]*ScanFilterState,
	candidates map[SargableTarget]struct{},
) map[SargableTarget]bool {
	if matchExprID != InvalidNode {
		markAnyReferencedScanCols(fr, matchExprID, nil, false, fr.ColOrigins, states)
	}

	wt := mergeTargetSargableSet(fr, matchExprID, targetScanID)
	addSargableCandidates(candidates, wt)

	return wt
}

func addSargableCandidates(dst map[SargableTarget]struct{}, src map[SargableTarget]bool) {
	for tgt := range src {
		dst[tgt] = struct{}{}
	}
}

func mergeTargetPrunedByClauseSet(
	tgt SargableTarget,
	onFalse bool,
	onTargets map[SargableTarget]bool,
	whens mergeWhenAnalysis,
) bool {
	if whens.hasNotMatchedByTarget && !onFalse && !onTargets[tgt] {
		return false
	}

	if len(whens.matchedWhenTargets) > 0 && !onFalse && !onTargets[tgt] {
		if !allTargetSetsContain(whens.matchedWhenTargets, tgt) {
			return false
		}
	}

	if len(whens.notMatchedBySrcTargets) > 0 && !allTargetSetsContain(whens.notMatchedBySrcTargets, tgt) {
		return false
	}

	return true
}

func allTargetSetsContain(sets []map[SargableTarget]bool, tgt SargableTarget) bool {
	for _, s := range sets {
		if !s[tgt] {
			return false
		}
	}

	return true
}

func applySargableTarget(states map[uint32]*ScanFilterState, tgt SargableTarget) {
	st, ok := states[tgt.ScanID]
	if !ok {
		return
	}

	if tgt.IsPartition {
		st.PartSargable = true
	}
	if tgt.ClusterRank > 0 {
		st.ClusterSargable[tgt.ClusterRank] = true
	}
}

func allowedScansForJoinOnPredicate(fr *FlatResolved, pred PredicateRootInfo) (map[uint32]bool, bool) {
	switch pred.OwnerKind {
	case googlesql.ResolvedNodeKindResolvedJoinScan:
		return allowedScansForJoinScanOn(fr, pred.OwnerNodeIdx)
	case googlesql.ResolvedNodeKindResolvedArrayScan:
		// BigQuery does not push ResolvedArrayScan.JoinExpr predicates onto
		// the input table scan for partition elimination, even on inner joins
		// with constant filters (verified in e2e/bqverify_partitions_test.go).
		return map[uint32]bool{}, true
	default:
		return nil, false
	}
}

func allowedScansForJoinScanOn(fr *FlatResolved, ownerNodeIdx uint32) (map[uint32]bool, bool) {
	var js *JoinScanInfo
	for i := range fr.JoinScans {
		if fr.JoinScans[i].NodeIdx == ownerNodeIdx {
			js = &fr.JoinScans[i]
			break
		}
	}
	if js == nil {
		return nil, false
	}

	switch js.JoinType {
	case googlesql.ResolvedJoinScanEnums_JoinTypeInner:
		return nil, false
	case googlesql.ResolvedJoinScanEnums_JoinTypeLeft:
		return scansInSubtree(fr, js.RightScanNode), true
	case googlesql.ResolvedJoinScanEnums_JoinTypeRight:
		return scansInSubtree(fr, js.LeftScanNode), true
	case googlesql.ResolvedJoinScanEnums_JoinTypeFull:
		return map[uint32]bool{}, true
	default:
		return nil, false
	}
}

func scansInSubtree(fr *FlatResolved, rootNode uint32) map[uint32]bool {
	out := make(map[uint32]bool)
	if rootNode == InvalidNode || uint64(rootNode) >= uint64(len(fr.Exprs)) {
		return out
	}

	subEnd := fr.Exprs[rootNode].SubtreeEnd
	addScansInNodeRange(fr, rootNode, subEnd, out)
	if len(fr.WithEntries) > 0 && len(fr.WithRefs) > 0 {
		addSubqueryExclusiveWithScans(fr, rootNode, subEnd, out)
	}

	return out
}

func intersectScanSets(a, b map[uint32]bool) map[uint32]bool {
	if a == nil {
		return b
	}

	out := make(map[uint32]bool, len(b))
	for id := range b {
		if a[id] {
			out[id] = true
		}
	}

	return out
}

func buildMultiRefCTEScanMap(fr *FlatResolved, refsByEntry [][]uint32) map[uint32]int {
	if len(fr.WithEntries) == 0 {
		return nil
	}

	out := make(map[uint32]int)
	for entryIdx, refs := range refsByEntry {
		if len(refs) <= 1 {
			continue
		}
		weNode := fr.WithEntries[entryIdx].SubqueryNode
		if weNode == InvalidNode || uint64(weNode) >= uint64(len(fr.Exprs)) {
			continue
		}
		weEnd := fr.Exprs[weNode].SubtreeEnd
		for _, sc := range fr.TableScans {
			if sc.NodeIdx != InvalidNode && sc.NodeIdx >= weNode && sc.NodeIdx < weEnd {
				out[sc.ScanID] = entryIdx
			}
		}
	}

	return out
}

func nodeInsideWithEntry(fr *FlatResolved, nodeIdx uint32, entryIdx int) bool {
	if nodeIdx == InvalidNode || entryIdx < 0 || entryIdx >= len(fr.WithEntries) {
		return false
	}
	weNode := fr.WithEntries[entryIdx].SubqueryNode
	if weNode == InvalidNode || uint64(weNode) >= uint64(len(fr.Exprs)) {
		return false
	}

	return nodeIdx >= weNode && nodeIdx < fr.Exprs[weNode].SubtreeEnd
}

func recordMultiRefCTETarget(
	fr *FlatResolved,
	pred PredicateRootInfo,
	_ int,
	refs []uint32,
	tgt SargableTarget,
	dst map[uint32]map[SargableTarget]struct{},
) {
	rangeStart, rangeEnd, ok := predicatePushdownRange(fr, pred)
	if !ok {
		return
	}

	for _, refNode := range refs {
		if refNode < rangeStart || refNode >= rangeEnd {
			continue
		}

		set := dst[refNode]
		if set == nil {
			set = make(map[SargableTarget]struct{})
			dst[refNode] = set
		}

		set[tgt] = struct{}{}
	}
}

func predicatePushdownRange(fr *FlatResolved, pred PredicateRootInfo) (start, end uint32, ok bool) {
	owner := pred.OwnerNodeIdx
	if owner == InvalidNode || uint64(owner) >= uint64(len(fr.Exprs)) {
		return 0, 0, false
	}

	switch pred.OwnerKind {
	case googlesql.ResolvedNodeKindResolvedJoinScan:
		for i := range fr.JoinScans {
			js := &fr.JoinScans[i]
			if js.NodeIdx != owner {
				continue
			}

			return joinPushdownRange(fr, js)
		}
	case googlesql.ResolvedNodeKindResolvedArrayScan:
		return 0, 0, false
	default:
	}

	return owner, fr.Exprs[owner].SubtreeEnd, true
}

func joinPushdownRange(fr *FlatResolved, js *JoinScanInfo) (start, end uint32, ok bool) {
	switch js.JoinType {
	case googlesql.ResolvedJoinScanEnums_JoinTypeLeft:
		if js.RightScanNode != InvalidNode && uint64(js.RightScanNode) < uint64(len(fr.Exprs)) {
			return js.RightScanNode, fr.Exprs[js.RightScanNode].SubtreeEnd, true
		}
	case googlesql.ResolvedJoinScanEnums_JoinTypeRight:
		if js.LeftScanNode != InvalidNode && uint64(js.LeftScanNode) < uint64(len(fr.Exprs)) {
			return js.LeftScanNode, fr.Exprs[js.LeftScanNode].SubtreeEnd, true
		}
	case googlesql.ResolvedJoinScanEnums_JoinTypeFull:
		return 0, 0, false
	default:
	}

	return js.NodeIdx, fr.Exprs[js.NodeIdx].SubtreeEnd, true
}

func applyIntersectedMultiRefCTETargets(
	_ *FlatResolved,
	refsByEntry [][]uint32,
	multiRefTargets map[uint32]map[SargableTarget]struct{},
	states map[uint32]*ScanFilterState,
) {
	for _, refs := range refsByEntry {
		if len(refs) <= 1 {
			continue
		}

		first := multiRefTargets[refs[0]]
		if len(first) == 0 {
			continue
		}

		for tgt := range first {
			allCovered := true
			for _, refNode := range refs[1:] {
				if _, ok := multiRefTargets[refNode][tgt]; !ok {
					allCovered = false
					break
				}
			}
			if allCovered {
				applySargableTarget(states, tgt)
			}
		}
	}
}

func enclosingSubqueryScan(fr *FlatResolved, nodeIdx uint32) uint32 {
	if fr == nil || nodeIdx == InvalidNode || uint64(nodeIdx) >= uint64(len(fr.Exprs)) {
		return InvalidNode
	}

	best := InvalidNode
	for _, sub := range fr.Subqueries {
		if sub.SubqueryNode == InvalidNode || uint64(sub.SubqueryNode) >= uint64(len(fr.Exprs)) {
			continue
		}

		subEnd := fr.Exprs[sub.SubqueryNode].SubtreeEnd
		if nodeIdx >= sub.SubqueryNode && nodeIdx < subEnd {
			if best == InvalidNode || sub.SubqueryNode > best {
				best = sub.SubqueryNode
			}
		}
	}

	return best
}

func allowedScansForSubqueryScope(fr *FlatResolved, scopeSubqueryNode uint32) map[uint32]bool {
	if scopeSubqueryNode == InvalidNode || uint64(scopeSubqueryNode) >= uint64(len(fr.Exprs)) {
		return nil
	}

	subEnd := fr.Exprs[scopeSubqueryNode].SubtreeEnd
	allowed := make(map[uint32]bool)
	for _, sc := range fr.TableScans {
		if sc.NodeIdx != InvalidNode && sc.NodeIdx >= scopeSubqueryNode && sc.NodeIdx < subEnd {
			allowed[sc.ScanID] = true
		}
	}

	if len(fr.WithEntries) > 0 && len(fr.WithRefs) > 0 {
		addSubqueryExclusiveWithScans(fr, scopeSubqueryNode, subEnd, allowed)
	}

	return allowed
}

func addSubqueryExclusiveWithScans(
	fr *FlatResolved,
	subNode, subEnd uint32,
	allowed map[uint32]bool,
) {
	refsByEntry := collectWithRefsByEntry(fr)
	exclusive := make([]bool, len(fr.WithEntries))
	changed := true
	for iter := 0; changed && iter < maxOriginPropIters; iter++ {
		changed = false
		for idx, refNodes := range refsByEntry {
			if !exclusive[idx] && len(refNodes) > 0 &&
				allWithRefsInExclusiveScope(fr, idx, refNodes, subNode, subEnd, exclusive) {
				exclusive[idx] = true
				changed = true
			}
		}
	}

	addExclusiveWithEntryScans(fr, exclusive, allowed)
}

func collectWithRefsByEntry(fr *FlatResolved) [][]uint32 {
	byName := make(map[string]int, len(fr.WithEntries))
	for i, we := range fr.WithEntries {
		if we.LowerName != "" {
			byName[we.LowerName] = i
		}
	}

	refsByEntry := make([][]uint32, len(fr.WithEntries))
	for _, wr := range fr.WithRefs {
		idx := resolveWithEntryIndex(fr, wr, byName)
		if idx >= 0 && idx < len(fr.WithEntries) {
			refsByEntry[idx] = append(refsByEntry[idx], wr.NodeIdx)
		}
	}

	return refsByEntry
}

func addExclusiveWithEntryScans(fr *FlatResolved, exclusive []bool, allowed map[uint32]bool) {
	for idx, isExcl := range exclusive {
		if !isExcl {
			continue
		}

		weNode := fr.WithEntries[idx].SubqueryNode
		if weNode == InvalidNode || uint64(weNode) >= uint64(len(fr.Exprs)) {
			continue
		}
		addScansInNodeRange(fr, weNode, fr.Exprs[weNode].SubtreeEnd, allowed)
	}
}

func allWithRefsInExclusiveScope(
	fr *FlatResolved,
	entryIdx int,
	refNodes []uint32,
	subNode, subEnd uint32,
	exclusive []bool,
) bool {
	for _, refNode := range refNodes {
		if refNode == InvalidNode {
			return false
		}
		if refNode >= subNode && refNode < subEnd {
			continue
		}
		if !nodeInExclusiveCTE(fr, entryIdx, refNode, exclusive) {
			return false
		}
	}

	return true
}

func nodeInExclusiveCTE(fr *FlatResolved, entryIdx int, refNode uint32, exclusive []bool) bool {
	for otherIdx, isExcl := range exclusive {
		if !isExcl || otherIdx == entryIdx {
			continue
		}

		weNode := fr.WithEntries[otherIdx].SubqueryNode
		if weNode != InvalidNode && uint64(weNode) < uint64(len(fr.Exprs)) &&
			refNode >= weNode && refNode < fr.Exprs[weNode].SubtreeEnd {
			return true
		}
	}

	return false
}

func addScansInNodeRange(fr *FlatResolved, lo, hi uint32, allowed map[uint32]bool) {
	for _, sc := range fr.TableScans {
		if sc.NodeIdx != InvalidNode && sc.NodeIdx >= lo && sc.NodeIdx < hi {
			allowed[sc.ScanID] = true
		}
	}
}

func syncScanMasksFromStates(fr *FlatResolved, states map[uint32]*ScanFilterState) {
	for i := range fr.TableScans {
		sc := &fr.TableScans[i]
		st, ok := states[sc.ScanID]
		if !ok {
			continue
		}

		sc.PartitionSargable = st.PartSargable
		sc.PartitionReferenced = st.PartReferenced
		sc.PartitionInArrayJoinOn = st.PartInArrayJoinOn

		var sargMask, refMask uint64
		for rank := range st.ClusterSargable {
			if rank >= 1 && rank <= 64 {
				sargMask |= uint64(1) << (rank - 1)
			}
		}
		for rank := range st.ClusterRef {
			if rank >= 1 && rank <= 64 {
				refMask |= uint64(1) << (rank - 1)
			}
		}

		sc.ClusterSargableMask = sargMask
		sc.ClusterRefMask = refMask
	}
}

// AnalyzeScanTargets returns all partition/clustering lint target scans from fr
// along with their evaluated ScanFilterState map.
func AnalyzeScanTargets(fr *FlatResolved) ([]TableScanInfo, map[uint32]*ScanFilterState) {
	if fr == nil || len(fr.TableScans) == 0 {
		return nil, nil
	}

	var states map[uint32]*ScanFilterState
	if fr.predicatesEvaluated {
		states = scanFilterStatesFromTableScans(fr.TableScans)
	} else {
		if fr.ColOrigins == nil {
			PropagateScanColOrigins(fr)
		}
		states = EvaluateScanPredicateStates(fr)
	}

	var targets []TableScanInfo
	for _, sc := range fr.TableScans {
		if !sc.IsDataReadScan() || sc.Meta == nil || (!sc.PartitionRequired && !sc.PartitionOptional && !sc.HasClustering) {
			continue
		}

		targets = append(targets, sc)
	}

	return targets, states
}

func scanFilterStatesFromTableScans(scans []TableScanInfo) map[uint32]*ScanFilterState {
	states := make(map[uint32]*ScanFilterState, len(scans))
	for _, sc := range scans {
		st := NewScanFilterState()
		st.PartSargable = sc.PartitionSargable
		st.PartReferenced = sc.PartitionReferenced
		st.PartInArrayJoinOn = sc.PartitionInArrayJoinOn
		for bit := range 64 {
			mask := uint64(1) << bit
			if (sc.ClusterSargableMask & mask) != 0 {
				st.ClusterSargable[bit+1] = true
			}
			if (sc.ClusterRefMask & mask) != 0 {
				st.ClusterRef[bit+1] = true
			}
		}
		states[sc.ScanID] = st
	}

	return states
}

// CollectSargablePartitionScans returns the set of ScanIDs that have a
// sargable partition predicate.
func CollectSargablePartitionScans(fr *FlatResolved) map[uint32]bool {
	out := make(map[uint32]bool)
	if fr == nil || len(fr.TableScans) == 0 {
		return out
	}

	if !fr.predicatesEvaluated {
		if fr.ColOrigins == nil {
			PropagateScanColOrigins(fr)
		}
		EvaluateScanPredicateStates(fr)
	}

	for _, sc := range fr.TableScans {
		if sc.IsDataReadScan() && sc.PartitionSargable {
			out[sc.ScanID] = true
		}
	}

	return out
}

func markAnyReferencedScanCols(
	fr *FlatResolved,
	exprID uint32,
	allowedScans map[uint32]bool,
	inArrayJoinOn bool,
	colOrigins map[int32][]ColOrigin,
	states map[uint32]*ScanFilterState,
) {
	if exprID == InvalidNode || uint64(exprID) >= uint64(len(fr.Exprs)) {
		return
	}

	subEnd := fr.Exprs[exprID].SubtreeEnd
	for i := exprID; i < subEnd && uint64(i) < uint64(len(fr.Exprs)); {
		kind := fr.ExprKind(i)
		if kind == googlesql.ResolvedNodeKindResolvedSubqueryExpr {
			if sub, ok := fr.subqueryForExpr(i); ok && sub.InExprID != InvalidNode {
				markAnyReferencedScanCols(fr, sub.InExprID, allowedScans, inArrayJoinOn, colOrigins, states)
			}
			i = fr.Exprs[i].SubtreeEnd
			continue
		}
		if kind == googlesql.ResolvedNodeKindResolvedGetStructField ||
			kind == googlesql.ResolvedNodeKindResolvedColumnRef {
			if !hasCorrelatedBaseRef(fr, i) {
				recordReferencedOrigins(fr, extractDirectScanOrigins(fr, i, colOrigins), allowedScans, inArrayJoinOn, states)
			}
			i = fr.Exprs[i].SubtreeEnd
			continue
		}
		i++
	}
}

func recordReferencedOrigins(
	fr *FlatResolved,
	origins []ColOrigin,
	allowedScans map[uint32]bool,
	inArrayJoinOn bool,
	states map[uint32]*ScanFilterState,
) {
	for _, orig := range origins {
		if allowedScans != nil && !allowedScans[orig.ScanID] {
			continue
		}

		st, ok := states[orig.ScanID]
		if !ok {
			continue
		}

		scan, scanOK := fr.ScanByID(orig.ScanID)
		if !scanOK || scan.Meta == nil {
			continue
		}

		if scan.Meta.IsPartitionColumn(orig.ColPath) {
			st.PartReferenced = true
			if inArrayJoinOn {
				st.PartInArrayJoinOn = true
			}
		}

		if rank, isCluster := scan.Meta.ClusterRank(orig.ColPath); isCluster {
			st.ClusterRef[rank] = true
		}
	}
}

// EvalSargableTargets recursively evaluates predicate expression exprID using
// De Morgan rules to identify sargable partition and clustering targets.
func EvalSargableTargets(
	fr *FlatResolved,
	exprID uint32,
	negated bool,
	colOrigins map[int32][]ColOrigin,
) map[SargableTarget]struct{} {
	if fr == nil || exprID == InvalidNode || int(exprID) >= len(fr.Exprs) {
		return nil
	}

	switch fr.ExprKind(exprID) {
	case googlesql.ResolvedNodeKindResolvedWithExpr:
		if we, ok := fr.withExprForExpr(exprID); ok {
			return EvalSargableTargets(fr, we.BodyExprID, negated, colOrigins)
		}
		return nil
	case googlesql.ResolvedNodeKindResolvedSubqueryExpr:
		if negated {
			return nil
		}
		if sub, ok := fr.subqueryForExpr(exprID); ok && sub.InExprID != InvalidNode {
			return targetsFromPrunableExpr(fr, sub.InExprID, colOrigins)
		}
		return nil
	case googlesql.ResolvedNodeKindResolvedFunctionCall:
		return evalFunctionSargableTargets(fr, exprID, negated, colOrigins)
	case googlesql.ResolvedNodeKindResolvedColumnRef, googlesql.ResolvedNodeKindResolvedGetStructField:
		return targetsFromPrunableExpr(fr, exprID, colOrigins)
	default:
		return nil
	}
}

func evalFunctionSargableTargets(
	fr *FlatResolved,
	exprID uint32,
	negated bool,
	colOrigins map[int32][]ColOrigin,
) map[SargableTarget]struct{} {
	fc, ok := fr.funcCallForExpr(exprID)
	if !ok {
		return nil
	}

	args := fc.ArgExprIDs
	switch fc.FuncKey {
	case "$not":
		if len(args) == 1 {
			return EvalSargableTargets(fr, args[0], !negated, colOrigins)
		}
		return nil
	case "$and":
		if negated {
			return intersectArgTargets(fr, args, true, colOrigins)
		}
		return unionArgTargets(fr, args, false, colOrigins)
	case "$or":
		if negated {
			return unionArgTargets(fr, args, true, colOrigins)
		}
		return intersectArgTargets(fr, args, false, colOrigins)
	case "$equal", "$is_not_distinct_from", "range_contains", "range_overlaps":
		return evalPositiveBinaryTargets(fr, args, negated, colOrigins)
	case "$not_equal", "$is_distinct_from":
		return evalPositiveBinaryTargets(fr, args, !negated, colOrigins)
	case "$less", "$less_or_equal", "$greater", "$greater_or_equal":
		return evalBinaryComparisonTargets(fr, args, colOrigins)
	case "$between":
		if negated {
			return nil
		}

		return evalBetweenTargets(fr, args, colOrigins)
	case "$is_null", "$is_true", "$is_false":
		if negated {
			return nil
		}

		return collectArgsPrunableTargets(fr, args, colOrigins)
	case "$like":
		return evalLikeTargets(fr, args, negated, colOrigins)
	case "$in", "$in_array", "$like_any", "$like_all",
		"$like_any_array", "$like_all_array", "starts_with":
		if negated || len(args) == 0 {
			return nil
		}
		out := make(map[SargableTarget]struct{})
		addFilteredSideTargets(fr, out, args[0], referencedScanSetForSlice(fr, args[1:], colOrigins), referencesStandaloneArrayColSlice(fr, args[1:]), colOrigins)

		return out
	default:
		return nil
	}
}

func evalPositiveBinaryTargets(
	fr *FlatResolved,
	args []uint32,
	negated bool,
	colOrigins map[int32][]ColOrigin,
) map[SargableTarget]struct{} {
	if negated {
		return nil
	}

	return evalBinaryComparisonTargets(fr, args, colOrigins)
}

func evalLikeTargets(
	fr *FlatResolved,
	args []uint32,
	negated bool,
	colOrigins map[int32][]ColOrigin,
) map[SargableTarget]struct{} {
	if negated || len(args) < 2 || hasLeadingWildcardLikeLiteral(fr, args[1]) {
		return nil
	}

	out := make(map[SargableTarget]struct{})
	addFilteredSideTargets(fr, out, args[0], referencedScanSetForSlice(fr, args[1:], colOrigins), referencesStandaloneArrayColSlice(fr, args[1:]), colOrigins)

	return out
}

func hasLeadingWildcardLikeLiteral(fr *FlatResolved, exprID uint32) bool {
	if fr == nil || exprID == InvalidNode || int(exprID) >= len(fr.Exprs) {
		return false
	}

	if fr.ExprKind(exprID) != googlesql.ResolvedNodeKindResolvedLiteral {
		return false
	}

	aux := fr.Exprs[exprID].AuxIdx
	if int(aux) >= len(fr.Literals) {
		return false
	}

	lit := fr.Literals[aux]
	if lit.IsNull {
		return true
	}

	s := strings.TrimSpace(lit.SQLLiteral)
	// Strip optional leading R/r or B/b prefix (e.g. r'%foo', b'%foo').
	isRaw := false
	for len(s) > 0 && (s[0] == 'r' || s[0] == 'R' || s[0] == 'b' || s[0] == 'B') {
		if s[0] == 'r' || s[0] == 'R' {
			isRaw = true
		}
		s = s[1:]
	}
	if len(s) < 2 || (s[0] != '\'' && s[0] != '"') || s[len(s)-1] != s[0] {
		return false
	}

	inner := s[1 : len(s)-1]
	if !isRaw {
		if unq, ok := unescapeGoogleSQL(inner); ok {
			inner = unq
		}
	}

	return len(inner) == 0 || inner[0] == '%' || inner[0] == '_'
}

func evalBinaryComparisonTargets(
	fr *FlatResolved,
	args []uint32,
	colOrigins map[int32][]ColOrigin,
) map[SargableTarget]struct{} {
	if len(args) != 2 {
		return collectArgsPrunableTargets(fr, args, colOrigins)
	}

	lhsScans := referencedScanSet(fr, args[0], colOrigins)
	rhsScans := referencedScanSet(fr, args[1], colOrigins)
	lhsStandaloneArr := referencesStandaloneArrayCol(fr, args[0])
	rhsStandaloneArr := referencesStandaloneArrayCol(fr, args[1])

	out := make(map[SargableTarget]struct{})
	addFilteredSideTargets(fr, out, args[0], rhsScans, rhsStandaloneArr, colOrigins)
	addFilteredSideTargets(fr, out, args[1], lhsScans, lhsStandaloneArr, colOrigins)

	return out
}

func evalBetweenTargets(
	fr *FlatResolved,
	args []uint32,
	colOrigins map[int32][]ColOrigin,
) map[SargableTarget]struct{} {
	if len(args) != 3 {
		return collectArgsPrunableTargets(fr, args, colOrigins)
	}

	valScans := referencedScanSet(fr, args[0], colOrigins)
	boundScans := referencedScanSetForSlice(fr, args[1:], colOrigins)
	valStandaloneArr := referencesStandaloneArrayCol(fr, args[0])
	boundStandaloneArr := referencesStandaloneArrayColSlice(fr, args[1:])

	out := make(map[SargableTarget]struct{})
	addFilteredSideTargets(fr, out, args[0], boundScans, boundStandaloneArr, colOrigins)
	addFilteredSideTargets(fr, out, args[1], valScans, valStandaloneArr, colOrigins)
	addFilteredSideTargets(fr, out, args[2], valScans, valStandaloneArr, colOrigins)

	return out
}

func addFilteredSideTargets(
	fr *FlatResolved,
	dst map[SargableTarget]struct{},
	sideExprID uint32,
	otherSideScans map[uint32]bool,
	otherSideStandaloneArray bool,
	colOrigins map[int32][]ColOrigin,
) {
	for tgt := range targetsFromPrunableExpr(fr, sideExprID, colOrigins) {
		if otherSideScans[tgt.ScanID] {
			continue
		}
		if tgt.IsPartition && otherSideStandaloneArray {
			continue
		}
		dst[tgt] = struct{}{}
	}
}

func referencesStandaloneArrayColSlice(fr *FlatResolved, exprIDs []uint32) bool {
	if fr == nil || len(fr.standaloneArrayCols) == 0 {
		return false
	}

	for _, exprID := range exprIDs {
		if referencesStandaloneArrayCol(fr, exprID) {
			return true
		}
	}

	return false
}

func referencesStandaloneArrayCol(fr *FlatResolved, exprID uint32) bool {
	if fr == nil || len(fr.standaloneArrayCols) == 0 || exprID == InvalidNode || int(exprID) >= len(fr.Exprs) {
		return false
	}

	subEnd := fr.Exprs[exprID].SubtreeEnd
	for i := exprID; i < subEnd && int(i) < len(fr.Exprs); i++ {
		if fr.ExprKind(i) == googlesql.ResolvedNodeKindResolvedColumnRef &&
			fr.standaloneArrayCols[fr.Exprs[i].ColID] {
			return true
		}
	}

	return false
}

func referencedScanSetForSlice(
	fr *FlatResolved,
	exprIDs []uint32,
	colOrigins map[int32][]ColOrigin,
) map[uint32]bool {
	scans := make(map[uint32]bool)
	for _, exprID := range exprIDs {
		for id := range referencedScanSet(fr, exprID, colOrigins) {
			scans[id] = true
		}
	}

	return scans
}

func referencedScanSet(fr *FlatResolved, exprID uint32, colOrigins map[int32][]ColOrigin) map[uint32]bool {
	scans := make(map[uint32]bool)
	if fr == nil || exprID == InvalidNode || int(exprID) >= len(fr.Exprs) {
		return scans
	}

	subEnd := fr.Exprs[exprID].SubtreeEnd
	for i := exprID; i < subEnd && int(i) < len(fr.Exprs); i++ {
		if fr.ExprKind(i) != googlesql.ResolvedNodeKindResolvedColumnRef {
			continue
		}

		colID := fr.Exprs[i].ColID
		for _, orig := range colOrigins[colID] {
			scans[orig.ScanID] = true
		}
		for _, scanID := range fr.arrayColScanDeps[colID] {
			scans[scanID] = true
		}
	}

	return scans
}

func collectArgsPrunableTargets(
	fr *FlatResolved,
	args []uint32,
	colOrigins map[int32][]ColOrigin,
) map[SargableTarget]struct{} {
	var out map[SargableTarget]struct{}
	for _, arg := range args {
		for tgt := range targetsFromPrunableExpr(fr, arg, colOrigins) {
			if out == nil {
				out = make(map[SargableTarget]struct{})
			}
			out[tgt] = struct{}{}
		}
	}

	return out
}

func hasCorrelatedBaseRef(fr *FlatResolved, exprID uint32) bool {
	cur := unwrapLosslessCast(fr, exprID)
	for cur != InvalidNode {
		if inner, ok := unwrapPartitionTemporalCast(fr, cur); ok {
			cur = unwrapLosslessCast(fr, inner)

			continue
		}
		if inner, _, ok := unwrapPartitionTemporalCall(fr, cur, nil); ok {
			cur = unwrapLosslessCast(fr, inner)

			continue
		}
		if fr.ExprKind(cur) == googlesql.ResolvedNodeKindResolvedGetStructField {
			sf, ok := fr.structFieldForExpr(cur)
			if !ok {
				return false
			}
			cur = unwrapLosslessCast(fr, sf.InnerExprID)

			continue
		}

		break
	}

	if cur != InvalidNode && fr.ExprKind(cur) == googlesql.ResolvedNodeKindResolvedColumnRef {
		return (fr.Exprs[cur].Flags & ResolvedExprFlagCorrelated) != 0
	}

	return false
}

func targetsFromPrunableExpr(
	fr *FlatResolved,
	exprID uint32,
	colOrigins map[int32][]ColOrigin,
) map[SargableTarget]struct{} {
	if hasCorrelatedBaseRef(fr, exprID) {
		return nil
	}

	origins := ExtractPrunableScanOrigins(fr, exprID, colOrigins)
	if len(origins) == 0 {
		return nil
	}

	out := make(map[SargableTarget]struct{})
	for _, orig := range origins {
		addOriginTargets(fr, out, orig)
	}

	return out
}

func addOriginTargets(fr *FlatResolved, out map[SargableTarget]struct{}, orig ColOrigin) {
	scan, ok := fr.ScanByID(orig.ScanID)
	if !ok || scan.Meta == nil {
		return
	}

	if scan.Meta.IsPartitionColumn(orig.ColPath) {
		out[SargableTarget{ScanID: orig.ScanID, IsPartition: true}] = struct{}{}
	}

	if !orig.PartitionOnly {
		if rank, isCluster := scan.Meta.ClusterRank(orig.ColPath); isCluster {
			out[SargableTarget{ScanID: orig.ScanID, ClusterRank: rank}] = struct{}{}
		}
	}
}

func unionArgTargets(
	fr *FlatResolved,
	args []uint32,
	negated bool,
	colOrigins map[int32][]ColOrigin,
) map[SargableTarget]struct{} {
	var out map[SargableTarget]struct{}
	for _, arg := range args {
		for tgt := range EvalSargableTargets(fr, arg, negated, colOrigins) {
			if out == nil {
				out = make(map[SargableTarget]struct{})
			}
			out[tgt] = struct{}{}
		}
	}

	return out
}

func intersectArgTargets(
	fr *FlatResolved,
	args []uint32,
	negated bool,
	colOrigins map[int32][]ColOrigin,
) map[SargableTarget]struct{} {
	if len(args) == 0 {
		return nil
	}

	first := EvalSargableTargets(fr, args[0], negated, colOrigins)
	if len(first) == 0 {
		return nil
	}

	out := make(map[SargableTarget]struct{}, len(first))
	for tgt := range first {
		out[tgt] = struct{}{}
	}

	for _, arg := range args[1:] {
		cur := EvalSargableTargets(fr, arg, negated, colOrigins)
		for tgt := range out {
			if _, ok := cur[tgt]; !ok {
				delete(out, tgt)
			}
		}

		if len(out) == 0 {
			return nil
		}
	}

	return out
}

func (r *FlatResolved) castForExpr(exprID uint32) (CastInfo, bool) {
	if r == nil || int(exprID) >= len(r.Exprs) {
		return CastInfo{}, false
	}

	aux := r.Exprs[exprID].AuxIdx
	if aux == InvalidNode || int(aux) >= len(r.Casts) {
		return CastInfo{}, false
	}

	return r.Casts[aux], true
}

func (r *FlatResolved) funcCallForExpr(exprID uint32) (FunctionCallInfo, bool) {
	if r == nil || int(exprID) >= len(r.Exprs) {
		return FunctionCallInfo{}, false
	}

	aux := r.Exprs[exprID].AuxIdx
	if aux == InvalidNode || int(aux) >= len(r.FunctionCalls) {
		return FunctionCallInfo{}, false
	}

	return r.FunctionCalls[aux], true
}

func (r *FlatResolved) structFieldForExpr(exprID uint32) (StructFieldRef, bool) {
	if r == nil || int(exprID) >= len(r.Exprs) {
		return StructFieldRef{}, false
	}

	aux := r.Exprs[exprID].AuxIdx
	if aux == InvalidNode || int(aux) >= len(r.StructFields) {
		return StructFieldRef{}, false
	}

	return r.StructFields[aux], true
}

func (r *FlatResolved) subqueryForExpr(exprID uint32) (SubqueryInfo, bool) {
	if r == nil || int(exprID) >= len(r.Exprs) {
		return SubqueryInfo{}, false
	}

	aux := r.Exprs[exprID].AuxIdx
	if aux == InvalidNode || int(aux) >= len(r.Subqueries) {
		return SubqueryInfo{}, false
	}

	return r.Subqueries[aux], true
}

func (r *FlatResolved) withExprForExpr(exprID uint32) (WithExprInfo, bool) {
	if r == nil || int(exprID) >= len(r.Exprs) {
		return WithExprInfo{}, false
	}

	aux := r.Exprs[exprID].AuxIdx
	if aux == InvalidNode || int(aux) >= len(r.WithExprs) {
		return WithExprInfo{}, false
	}

	return r.WithExprs[aux], true
}

func (r *FlatResolved) typeName(typeID uint32) string {
	if r == nil || int(typeID) >= len(r.Types) {
		return ""
	}

	return r.Types[typeID].Name
}

func (r *FlatResolved) typeBaseName(typeID uint32) string {
	if r == nil || int(typeID) >= len(r.Types) {
		return ""
	}

	return r.Types[typeID].BaseName
}
