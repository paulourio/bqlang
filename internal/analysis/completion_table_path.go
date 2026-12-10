package analysis

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/syntax"
	"github.com/paulourio/bqlang/internal/tokscan"
)

const (
	tableDiscoveryTimeout        = 3 * time.Second
	maxRootTableSearchItems      = 50
	maxQualifiedTableSearchItems = 200

	// maxHotTableDatasets and maxHotTablesPerDataset bound the tables an
	// empty root table path offers from starred and most-used datasets.
	maxHotTableDatasets    = 8
	maxHotTablesPerDataset = 25
)

// Sort keys of a root table path (FROM, JOIN, ...), which expects a table: CTEs
// and temp tables first, then tables and date-shard groups, then datasets,
// then projects, which are only steps toward a table. Within tables, the
// default dataset's come first, then tables with cached metadata (tables
// queries used), then catalog search hits in the search's own ranking, then
// the tables of starred and most-used datasets (empty prefix only).
const (
	rootSortLocal        = "0_"
	rootSortDefaultTable = "1_0_"
	rootSortUsedTable    = "1_1_"
	rootSortSearchTable  = "1_2_"
	rootSortHotTable     = "1_3_"
	rootSortDataset      = "2_"
	rootSortProject      = "3_"
)

var (
	rootTableSearchKinds     = []catalog.SearchObjectKind{catalog.SearchKindProject, catalog.SearchKindDataset, catalog.SearchKindTable, catalog.SearchKindShardGroup}
	oneSegTableSearchKinds   = []catalog.SearchObjectKind{catalog.SearchKindDataset, catalog.SearchKindTable, catalog.SearchKindShardGroup}
	twoSegTableSearchKinds   = []catalog.SearchObjectKind{catalog.SearchKindTable, catalog.SearchKindShardGroup}
	datasetOnlySearchKinds   = []catalog.SearchObjectKind{catalog.SearchKindDataset}
	tableAndShardSearchKinds = []catalog.SearchObjectKind{catalog.SearchKindTable, catalog.SearchKindShardGroup}
)

type tablePathContext struct {
	segs           []string
	partial        string
	insideBacktick bool
	pathStartLocal int
}

type tablePathEditContext struct {
	src           string
	lineIndex     *syntax.LineIndex
	partialStart  int
	fullPathStart int
	origOff       int
}

// detectTablePathContext reports whether localOff in stmtSQL is positioned
// inside a BigQuery table reference (project, project.dataset, or
// project.dataset.table) following FROM, JOIN, INTO, UPDATE, or TABLE,
// handling both unquoted and backtick-quoted (unclosed or auto-closed) paths.
func detectTablePathContext(stmtSQL string, localOff int) (tablePathContext, bool) {
	if localOff <= 0 || localOff > len(stmtSQL) {
		return tablePathContext{}, false
	}

	prefix := stmtSQL[:localOff]
	toks := syntax.Scan(prefix)
	if len(toks) == 0 {
		return tablePathContext{}, false
	}

	// Case 1: cursor is inside an unclosed backtick segment (e.g. FROM `proj.ds.| or FROM `proj.ds.|`).
	if ctx, ok := detectUnclosedBacktickTablePath(prefix, toks); ok {
		return ctx, true
	}

	// Case 2: cursor is after whitespace (e.g. "FROM |").
	last := toks[len(toks)-1]
	if last.IsTrivia() {
		kwIdx := tokscan.PrevNonTrivia(toks, len(toks)-1)
		if kwIdx >= 0 && isTableIntroKeywordAt(prefix, toks, kwIdx) {
			return tablePathContext{pathStartLocal: localOff}, true
		}

		return tablePathContext{}, false
	}

	// Case 3: unquoted or mixed dotted path (e.g. "FROM proj.ds.|", "FROM `proj`.ds.|", "FROM ev|").
	return detectDottedTablePath(prefix, toks)
}

func detectUnclosedBacktickTablePath(prefix string, toks []syntax.Token) (tablePathContext, bool) {
	lastIdx := len(toks) - 1
	raw := toks[lastIdx].Text(prefix)
	if !strings.HasPrefix(raw, "`") {
		return tablePathContext{}, false
	}

	if len(raw) >= 2 && strings.HasSuffix(raw, "`") {
		return tablePathContext{}, false
	}

	inner := raw[1:]
	innerSegs, partial := splitBacktickCompletedSegments(inner)

	prevIdx := tokscan.PrevNonTrivia(toks, lastIdx-1)
	if prevIdx < 0 {
		return tablePathContext{}, false
	}

	if isTableIntroKeywordAt(prefix, toks, prevIdx) {
		return tablePathContext{
			segs:           innerSegs,
			partial:        partial,
			insideBacktick: true,
			pathStartLocal: int(toks[lastIdx].Start) + 1,
		}, true
	}

	// Support mixed syntax like FROM `proj`.`ds.|`
	if toks[prevIdx].Kind == syntax.TokenPunct && toks[prevIdx].Text(prefix) == "." {
		leadSegs, kwIdx, ok := walkPrecedingDottedPath(prefix, toks, prevIdx)
		if ok && kwIdx >= 0 && isTableIntroKeywordAt(prefix, toks, kwIdx) {
			return tablePathContext{
				segs:           append(leadSegs, innerSegs...),
				partial:        partial,
				insideBacktick: true,
				pathStartLocal: firstPathTokenStart(toks, kwIdx),
			}, true
		}
	}

	return tablePathContext{}, false
}

// splitBacktickCompletedSegments splits the text after an opening backtick up
// to the cursor into already-completed path segments (before the final '.')
// and any trailing partial identifier after the final '.'.
// It preserves dots inside domain-scoped GCP project prefixes like "example.com:my-proj".
func splitBacktickCompletedSegments(inner string) (segs []string, partial string) {
	if inner == "" {
		return nil, ""
	}

	// Everything up to and including ':' belongs to the project ID, even if it contains dots.
	colonIdx := strings.IndexByte(inner, ':')
	searchStart := 0
	if colonIdx >= 0 {
		searchStart = colonIdx + 1
	}

	lastDotRel := strings.LastIndexByte(inner[searchStart:], '.')
	if lastDotRel < 0 {
		return nil, inner
	}

	splitIdx := searchStart + lastDotRel
	completed := inner[:splitIdx]
	partial = inner[splitIdx+1:]
	if completed == "" {
		return nil, partial
	}

	if colonIdx >= 0 {
		firstDotRel := strings.IndexByte(completed[searchStart:], '.')
		if firstDotRel < 0 {
			return []string{completed}, partial
		}

		proj := completed[:searchStart+firstDotRel]
		rest := completed[searchStart+firstDotRel+1:]
		segs = []string{proj}
		for p := range strings.SplitSeq(rest, ".") {
			if p != "" {
				segs = append(segs, p)
			}
		}

		return segs, partial
	}

	for p := range strings.SplitSeq(completed, ".") {
		if p != "" {
			segs = append(segs, p)
		}
	}

	return segs, partial
}

func detectDottedTablePath(prefix string, toks []syntax.Token) (tablePathContext, bool) {
	idx := len(toks) - 1
	partial := ""

	// Handle TokenNumber with an interior dot (e.g. "FROM acme-419203.2026|"
	// where scanSQLNumber scanned "419203.2026" as one floating-point token).
	if seg, tail, prevIdx, ok := splitDottedNumberSeg(prefix, toks, idx); ok {
		segs, kwIdx, leadOK := collectPrecedingDottedPath(prefix, toks, prevIdx, []string{seg})
		if !leadOK || kwIdx < 0 || !isTableIntroKeywordAt(prefix, toks, kwIdx) {
			return tablePathContext{}, false
		}

		return tablePathContext{
			segs:           segs,
			partial:        tail,
			pathStartLocal: firstPathTokenStart(toks, kwIdx),
		}, true
	}

	// If cursor is on a trailing partial path segment (e.g. "FROM proj.ds.sh|", "FROM my-proj|", or "FROM sh|"), step past it.
	if seg, nextIdx, ok := walkBackwardTablePathSeg(prefix, toks, idx, true); ok && toks[idx].Kind != syntax.TokenBacktickIdent {
		partial = seg
		idx = nextIdx
		if idx < 0 {
			return tablePathContext{}, false
		}

		if isTableIntroKeywordAt(prefix, toks, idx) {
			return tablePathContext{
				partial:        partial,
				pathStartLocal: firstPathTokenStart(toks, idx),
			}, true
		}
	}

	// Must now be sitting on a '.' or a dot-terminated number (e.g. "419203.") that separates path segments.
	if !isPathDotToken(prefix, toks[idx]) {
		return tablePathContext{}, false
	}

	segs, kwIdx, ok := walkPrecedingDottedPath(prefix, toks, idx)
	if !ok || kwIdx < 0 || !isTableIntroKeywordAt(prefix, toks, kwIdx) {
		return tablePathContext{}, false
	}

	return tablePathContext{
		segs:           segs,
		partial:        partial,
		pathStartLocal: firstPathTokenStart(toks, kwIdx),
	}, true
}

func firstPathTokenStart(toks []syntax.Token, kwIdx int) int {
	for i := kwIdx + 1; i < len(toks); i++ {
		if !toks[i].IsTrivia() {
			return int(toks[i].Start)
		}
	}

	return -1
}

func isPathDotToken(prefix string, tok syntax.Token) bool {
	if tok.Kind == syntax.TokenPunct && tok.Text(prefix) == "." {
		return true
	}

	return isDotTerminatedNumber(prefix, tok)
}

func isDotTerminatedNumber(prefix string, tok syntax.Token) bool {
	if tok.Kind != syntax.TokenNumber {
		return false
	}

	txt := tok.Text(prefix)

	return len(txt) > 1 && strings.HasSuffix(txt, ".") && strings.Count(txt, ".") == 1
}

// splitDottedNumberSeg handles a trailing TokenNumber that contains an interior
// dot (e.g. "419203.2026" in "FROM acme-analytics-419203.2026|"), returning the
// completed segment before the dot ("acme-analytics-419203") and the partial
// segment after the dot ("2026").
func splitDottedNumberSeg(prefix string, toks []syntax.Token, endIdx int) (seg, partial string, prevIdx int, ok bool) {
	if endIdx < 0 || endIdx >= len(toks) || toks[endIdx].Kind != syntax.TokenNumber {
		return "", "", -1, false
	}

	txt := toks[endIdx].Text(prefix)
	dotOff := strings.IndexByte(txt, '.')
	if dotOff <= 0 || dotOff >= len(txt)-1 || strings.Count(txt, ".") != 1 {
		return "", "", -1, false
	}

	startIdx := walkBackwardHyphenStart(prefix, toks, endIdx)
	if toks[startIdx].Kind != syntax.TokenIdent {
		return "", "", -1, false
	}

	raw := prefix[int(toks[startIdx].Start) : int(toks[endIdx].Start)+dotOff]

	return raw, txt[dotOff+1:], tokscan.PrevNonTrivia(toks, startIdx-1), true
}

func walkPrecedingDottedPath(prefix string, toks []syntax.Token, dotIdx int) (segs []string, kwIdx int, ok bool) {
	return collectPrecedingDottedPath(prefix, toks, dotIdx, nil)
}

func collectPrecedingDottedPath(prefix string, toks []syntax.Token, startIdx int, rev []string) (segs []string, kwIdx int, ok bool) {
	idx := startIdx

	for idx >= 0 {
		if toks[idx].Kind == syntax.TokenPunct && toks[idx].Text(prefix) == "." {
			segIdx := tokscan.PrevNonTrivia(toks, idx-1)
			rawSeg, prevIdx, segOK := walkBackwardTablePathSeg(prefix, toks, segIdx, false)
			if !segOK || rawSeg == "" {
				return nil, -1, false
			}

			rev = append(rev, rawSeg)
			idx = prevIdx
			continue
		}

		if isDotTerminatedNumber(prefix, toks[idx]) {
			rawSeg, prevIdx, segOK := walkBackwardDotTerminatedNumberSeg(prefix, toks, idx)
			if !segOK || rawSeg == "" {
				return nil, -1, false
			}

			rev = append(rev, rawSeg)
			idx = prevIdx
			continue
		}

		break
	}

	if len(rev) == 0 {
		return nil, -1, false
	}

	reverseStrings(rev)

	return mergeColonProjectSegments(normalizeASTTableParts(rev)), idx, true
}

func isUnquotedPathSegPart(prefix string, tok syntax.Token) bool {
	switch tok.Kind {
	case syntax.TokenIdent:
		return true
	case syntax.TokenNumber:
		return !strings.Contains(tok.Text(prefix), ".")
	case syntax.TokenOperator:
		return tok.Text(prefix) == "-"
	case syntax.TokenPunct:
		return tok.Text(prefix) == ":"
	default:
		return false
	}
}

func walkBackwardHyphenStart(prefix string, toks []syntax.Token, endIdx int) int {
	startIdx := endIdx
	for startIdx > 0 {
		prev := toks[startIdx-1]
		if int(prev.End) != int(toks[startIdx].Start) || !isUnquotedPathSegPart(prefix, prev) {
			break
		}

		startIdx--
	}

	return startIdx
}

func walkBackwardDotTerminatedNumberSeg(prefix string, toks []syntax.Token, endIdx int) (seg string, prevIdx int, ok bool) {
	startIdx := walkBackwardHyphenStart(prefix, toks, endIdx)
	if toks[startIdx].Kind != syntax.TokenIdent {
		return "", -1, false
	}

	raw := prefix[int(toks[startIdx].Start) : int(toks[endIdx].End)-1]

	return raw, tokscan.PrevNonTrivia(toks, startIdx-1), true
}

// walkBackwardTablePathSeg reads the path segment ending at token endIdx.
// With partial, the segment is the one being typed and may start with a
// digit ("FROM 3040|" lexes as a number): table search matches it as a
// substring or subsequence, and the completion inserts a full path.
func walkBackwardTablePathSeg(prefix string, toks []syntax.Token, endIdx int, partial bool) (seg string, prevIdx int, ok bool) {
	if endIdx < 0 || endIdx >= len(toks) {
		return "", -1, false
	}

	if toks[endIdx].Kind == syntax.TokenBacktickIdent {
		trimmed := strings.Trim(toks[endIdx].Text(prefix), "`")
		if trimmed == "" {
			return "", -1, false
		}

		return trimmed, tokscan.PrevNonTrivia(toks, endIdx-1), true
	}

	if !isUnquotedPathSegPart(prefix, toks[endIdx]) {
		return "", -1, false
	}

	startIdx := walkBackwardHyphenStart(prefix, toks, endIdx)
	if k := toks[startIdx].Kind; k != syntax.TokenIdent && (!partial || k != syntax.TokenNumber) {
		return "", -1, false
	}

	raw := prefix[toks[startIdx].Start:toks[endIdx].End]

	return raw, tokscan.PrevNonTrivia(toks, startIdx-1), true
}

func mergeColonProjectSegments(segs []string) []string {
	for i, s := range segs {
		if i > 0 && strings.Contains(s, ":") {
			merged := make([]string, 0, len(segs)-i)
			merged = append(merged, strings.Join(segs[:i+1], "."))
			merged = append(merged, segs[i+1:]...)

			return merged
		}
	}

	return segs
}

func isTableIntroKeywordAt(prefix string, toks []syntax.Token, kwIdx int) bool {
	if kwIdx < 0 || kwIdx >= len(toks) || toks[kwIdx].Kind != syntax.TokenIdent {
		return false
	}

	kw := strings.ToUpper(toks[kwIdx].Text(prefix))
	switch kw {
	case "JOIN", "INTO", "UPDATE", "TABLE":
		return true
	case "FROM":
		return !isExpressionFromKeyword(prefix, toks, kwIdx)
	default:
		return false
	}
}

// isExpressionFromKeyword distinguishes EXTRACT(part FROM x), SUBSTRING(s FROM n),
// and TRIM(c FROM s) from a table-introducing FROM clause.
func isExpressionFromKeyword(prefix string, toks []syntax.Token, fromIdx int) bool {
	var openCallers []string
	for i := range fromIdx {
		if toks[i].Kind != syntax.TokenPunct {
			continue
		}

		switch toks[i].Text(prefix) {
		case "(":
			openCallers = append(openCallers, strings.ToUpper(extractCalleeBeforeOpenParen(prefix, toks, i)))
		case ")":
			if len(openCallers) > 0 {
				openCallers = openCallers[:len(openCallers)-1]
			}
		default:
		}
	}

	if len(openCallers) == 0 {
		return false
	}

	top := openCallers[len(openCallers)-1]

	return top == "EXTRACT" || top == "SUBSTRING" || top == "SUBSTR" || top == "TRIM"
}

func completeTablePathContext(
	ctx context.Context,
	snap *DocumentSnapshot,
	stmtSQL string,
	tpCtx tablePathContext,
	ec tablePathEditContext,
	hooks CompletionHooks,
) *CompletionList {
	return completeTablePathWithin(ctx, snap, stmtSQL, tpCtx, ec, tableDiscoveryTimeout, hooks)
}

// completeTablePathWithin completes a table path using the catalog search
// index, waiting at most maxWait for live fills; with 0 it reads the catalog
// cache only.
func completeTablePathWithin(
	ctx context.Context,
	snap *DocumentSnapshot,
	stmtSQL string,
	tpCtx tablePathContext,
	ec tablePathEditContext,
	maxWait time.Duration,
	hooks CompletionHooks,
) *CompletionList {
	var (
		items        []CompletionItem
		isIncomplete bool
	)

	defProj, defDS := storeDefaultProjectDataset(snap)

	switch len(tpCtx.segs) {
	case 0:
		items, isIncomplete = completeRootTablePath(ctx, snap, stmtSQL, defProj, defDS, tpCtx, ec, maxWait, hooks)
	case 1:
		items, isIncomplete = completeAfterOneTableSeg(ctx, snap, defProj, tpCtx, ec, maxWait, hooks)
	case 2:
		items, isIncomplete = completeTablesInDataset(ctx, snap, tpCtx, ec, maxWait, hooks)
	default:
		return &CompletionList{IsIncomplete: false, Items: []CompletionItem{}}
	}

	if snap.Options != nil && snap.Options.BigQueryAPIEnabled {
		// Mark table-path lists incomplete when live discovery is enabled so
		// editors re-query completion if the user types an uncached dataset/table prefix.
		isIncomplete = true
	}

	return finalizeCompletions(items, isIncomplete)
}

// completeTablePathFromCache completes a table path from the catalog cache
// alone, for inline completion, which never waits on the network. The list
// is marked incomplete unless the cache holds a fresh listing of every
// scope its candidates come from, so a name unique among cached ones is
// unique among all of them.
func completeTablePathFromCache(
	ctx context.Context,
	snap *DocumentSnapshot,
	stmtSQL string,
	tpCtx tablePathContext,
	ec tablePathEditContext,
) *CompletionList {
	list := completeTablePathWithin(ctx, snap, stmtSQL, tpCtx, ec, 0, CompletionHooks{})
	list.IsIncomplete = !tablePathListingsCached(ctx, snap, tpCtx)

	return list
}

// tablePathListingsCached reports whether the cache lists every candidate
// of a table path: the default project's datasets and the default
// dataset's tables for a bare name, the tables of a dataset of the default
// project for dataset.name, and the tables of project.dataset for a full
// path. A first segment that is also a listed project is ambiguous.
func tablePathListingsCached(ctx context.Context, snap *DocumentSnapshot, tpCtx tablePathContext) bool {
	st := snap.Store
	if st == nil {
		return false
	}

	defProj, defDS := storeDefaultProjectDataset(snap)

	switch len(tpCtx.segs) {
	case 0:
		return defProj != "" && defDS != "" && st.DatasetListCached(defProj) && st.TableListCached(defProj, defDS)
	case 1:
		seg := tpCtx.segs[0]
		if defProj == "" || !st.DatasetListCached(defProj) || st.DatasetListCached(seg) || !st.TableListCached(defProj, seg) {
			return false
		}

		datasets, _ := st.DiscoverDatasetsMatching(ctx, defProj, "", 0)

		return slices.ContainsFunc(datasets, func(ds string) bool { return strings.EqualFold(ds, seg) })
	case 2:
		return st.TableListCached(tpCtx.segs[0], tpCtx.segs[1])
	default:
		return false
	}
}

func tablePathSearchRequest(
	store *catalog.Store,
	query string,
	limit int,
	kinds []catalog.SearchObjectKind,
	localOnly bool,
) catalog.SearchRequest {
	var (
		prioProjs []string
		prioDS    []catalog.DatasetRef
	)
	if store != nil {
		cfg := store.IndexConfig()
		prioProjs = cfg.PriorityProjects
		prioDS = cfg.PriorityDatasets
	}

	return catalog.SearchRequest{
		Query:            query,
		Limit:            limit,
		Kinds:            kinds,
		PriorityProjects: prioProjs,
		PriorityDatasets: prioDS,
		LocalOnly:        localOnly,
	}
}

func emitCatalogSearchProgress(hooks CompletionHooks, query string, phase catalog.SearchPhase, matches int, cov catalog.IndexCoverage, err error) {
	if hooks.OnCatalogSearch == nil {
		return
	}

	hooks.OnCatalogSearch(CatalogSearchProgress{
		Query:    query,
		Phase:    phase,
		Matches:  matches,
		Coverage: cov,
		Err:      err,
	})
}

func runTablePathCatalogSearch(
	ctx context.Context,
	snap *DocumentSnapshot,
	tpCtx tablePathContext,
	req catalog.SearchRequest,
	maxWait time.Duration,
	hooks CompletionHooks,
) (update catalog.SearchUpdate, scheduledBG bool) {
	local := snap.Store.SearchCached(req)
	apiEnabled := snap.Options != nil && snap.Options.BigQueryAPIEnabled
	canLive := maxWait > 0 && !req.LocalOnly && apiEnabled

	if !canLive {
		return local, false
	}

	if hooks.ScheduleLiveFill != nil {
		// For any non-empty prefix (or when cached hits already exist on a
		// trailing-dot path), return cached hits immediately and start or reuse
		// the background network phase of Store.Search, whether or not the cache
		// matched. Cold trailing-dot misses (e.g. "FROM unlisted-proj.") still
		// resolve synchronously so initial container listings appear immediately.
		if tpCtx.partial != "" || len(local.Hits) > 0 {
			if hooks.ScheduleLiveFill(snap.Store, req) {
				emitCatalogSearchProgress(hooks, req.Query, catalog.SearchPhaseLocal, len(local.Hits), local.Coverage, nil)

				return local, true
			}

			// A matching live search just finished (reused) or the server cannot
			// schedule: re-read the local cache to pick up any landed entries.
			return snap.Store.SearchCached(req), false
		}
	}

	emitCatalogSearchProgress(hooks, req.Query, catalog.SearchPhaseLocal, len(local.Hits), local.Coverage, nil)

	searchCtx, cancel := context.WithTimeout(ctx, maxWait)
	defer cancel()

	return snap.Store.Search(searchCtx, req, nil), false
}

func completeRootTablePath(
	ctx context.Context,
	snap *DocumentSnapshot,
	stmtSQL, defProj, defDS string,
	tpCtx tablePathContext,
	ec tablePathEditContext,
	maxWait time.Duration,
	hooks CompletionHooks,
) ([]CompletionItem, bool) {
	var items []CompletionItem

	for _, cte := range collectCTENamesFromTokens(stmtSQL) {
		items = append(items, CompletionItem{
			Label:        cte,
			LabelDetails: &CompletionItemLabelDetails{Description: "CTE"},
			Kind:         CompletionKindStruct,
			Detail:       "CTE",
			SortText:     rootSortLocal + cte,
		})
	}

	for _, tt := range activeTempTablesAt(snap, ec.origOff) {
		if !tt.IsTemp && (tt.Meta == nil || !tt.Meta.IsTemp) {
			continue
		}
		items = append(items, CompletionItem{
			Label:        tt.Ref.Table,
			LabelDetails: &CompletionItemLabelDetails{Description: "TEMP TABLE"},
			Kind:         CompletionKindClass,
			Detail:       "TEMP TABLE",
			SortText:     rootSortLocal + tt.Ref.Table,
		})
	}

	if snap.Store == nil {
		return items, false
	}

	for _, proj := range snap.Store.ListProjects() {
		items = append(items, CompletionItem{
			Label:        proj,
			LabelDetails: &CompletionItemLabelDetails{Description: "GCP Project"},
			Kind:         CompletionKindModule,
			Detail:       "GCP Project",
			SortText:     rootSortProject + proj,
		})
	}

	var isIncomplete bool
	if tpCtx.partial == "" {
		items, isIncomplete = appendRootDefaultScopeItems(ctx, snap, defProj, defDS, items, ec)
		items = appendRootHotTableItems(snap, defProj, defDS, tpCtx.insideBacktick, items)
	}

	for _, tbl := range snap.Store.ListCachedTables() {
		items = appendRootCachedMemTableItems(items, snap.Store, tbl, defProj, defDS, tpCtx.insideBacktick)
	}

	items, searchIncomplete := appendRootCatalogIndexItems(
		ctx,
		snap,
		defProj,
		defDS,
		tpCtx,
		items,
		maxWait,
		hooks,
	)

	return items, isIncomplete || searchIncomplete
}

// appendRootHotTableItems offers, for an empty root table path, the cached
// tables of the starred and most-used datasets (catalog.Store.HotDatasets),
// so a FROM lists tables before a character is typed. It reads the catalog
// cache only; the default dataset is left to appendRootDefaultScopeItems.
func appendRootHotTableItems(snap *DocumentSnapshot, defProj, defDS string, insideBacktick bool, items []CompletionItem) []CompletionItem {
	for i, ds := range snap.Store.HotDatasets(maxHotTableDatasets) {
		if isTableInDefaultDataset(catalog.TableRef{Project: ds.Project, Dataset: ds.Dataset}, defProj, defDS) {
			continue
		}

		req := tablePathSearchRequest(snap.Store, ds.Project+"."+ds.Dataset+".", maxHotTablesPerDataset, tableAndShardSearchKinds, true)
		for j, hit := range snap.Store.SearchCached(req).Hits {
			sortText := fmt.Sprintf("%s%02d_%03d_", rootSortHotTable, i, j)

			switch hit.Kind {
			case catalog.SearchKindTable:
				ts := catalog.TableSummary{
					Ref:          catalog.TableRef{Project: hit.Project, Dataset: hit.Dataset, Table: hit.Name},
					Type:         hit.TableType,
					FriendlyName: hit.FriendlyName,
				}
				if ts.Ref.IsComplete() {
					items = append(items, qualifiedTableCompletionItem(snap.Store, ts, sortText+ts.Ref.FullName(), insideBacktick))
				}
			case catalog.SearchKindShardGroup:
				items = append(items, qualifiedShardGroupCompletionItem(hit, sortText+hit.Name+"*", insideBacktick))
			default:
			}
		}
	}

	return items
}

func isTableInDefaultProject(ref catalog.TableRef, defProj string) bool {
	return ref.Project == "" || (defProj != "" && strings.EqualFold(ref.Project, defProj))
}

func isTableInDefaultDataset(ref catalog.TableRef, defProj, defDS string) bool {
	if ref.Project == "" && ref.Dataset == "" {
		return true
	}

	return defProj != "" && defDS != "" &&
		strings.EqualFold(ref.Project, defProj) &&
		strings.EqualFold(ref.Dataset, defDS)
}

func appendRootCachedMemTableItems(
	items []CompletionItem,
	store *catalog.Store,
	tbl *catalog.TableMeta,
	defProj, defDS string,
	insideBacktick bool,
) []CompletionItem {
	if tbl == nil || tbl.Ref.Table == "" {
		return items
	}

	if isTableInDefaultDataset(tbl.Ref, defProj, defDS) {
		items = append(items, tableMetaCompletionItem(tbl, tbl.Ref.Table, rootSortUsedTable))
	} else if tbl.Ref.IsComplete() {
		ts := catalog.TableSummary{
			Ref:          tbl.Ref,
			Type:         tbl.Type,
			FriendlyName: tbl.FriendlyName,
		}
		items = append(items, qualifiedTableCompletionItem(store, ts, rootSortUsedTable+tbl.Ref.FullName(), insideBacktick))
	}

	if tbl.Ref.Dataset != "" && isTableInDefaultProject(tbl.Ref, defProj) {
		items = append(items, tableMetaCompletionItem(tbl, tbl.Ref.Dataset+"."+tbl.Ref.Table, rootSortUsedTable))
	}

	return items
}

func appendRootCatalogIndexItems(
	ctx context.Context,
	snap *DocumentSnapshot,
	defProj, defDS string,
	tpCtx tablePathContext,
	items []CompletionItem,
	maxWait time.Duration,
	hooks CompletionHooks,
) ([]CompletionItem, bool) {
	if snap.Store == nil {
		return items, false
	}

	if tpCtx.partial == "" {
		// Wait until the user types at least one character before searching
		// across every indexed project and dataset, and mark the list
		// incomplete so editors re-query as soon as they start typing.
		return items, true
	}

	req := tablePathSearchRequest(snap.Store, tpCtx.partial, maxRootTableSearchItems, rootTableSearchKinds, maxWait == 0)
	res, scheduledBG := runTablePathCatalogSearch(ctx, snap, tpCtx, req, maxWait, hooks)

	for i, hit := range res.Hits {
		if it, ok := rootSearchHitCompletionItem(snap.Store, hit, i, defProj, defDS, tpCtx.insideBacktick); ok {
			items = append(items, it)
		}
	}

	if !scheduledBG {
		emitCatalogSearchProgress(hooks, req.Query, catalog.SearchPhaseDone, len(res.Hits), res.Coverage, res.Err)
	}

	// Single-character queries only match prefixes and background live searches
	// may still be running; mark incomplete so editors re-query for new hits.
	return items, scheduledBG || res.Truncated || len(tpCtx.partial) < 2
}

func rootSearchHitCompletionItem(
	store *catalog.Store,
	hit catalog.SearchHit,
	rank int,
	defProj, defDS string,
	insideBacktick bool,
) (CompletionItem, bool) {
	switch hit.Kind {
	case catalog.SearchKindProject:
		if hit.Project == "" {
			return CompletionItem{}, false
		}

		return CompletionItem{
			Label:         hit.Project,
			LabelDetails:  &CompletionItemLabelDetails{Description: "GCP Project"},
			Kind:          CompletionKindModule,
			Detail:        "GCP Project",
			Documentation: friendlyNameDoc(hit.FriendlyName),
			SortText:      fmt.Sprintf("%s%03d_%s", rootSortProject, rank, hit.Project),
		}, true

	case catalog.SearchKindDataset:
		if hit.Project == "" || hit.Dataset == "" {
			return CompletionItem{}, false
		}

		return rootDatasetCompletionItem(hit, fmt.Sprintf("%s%03d_%s.%s", rootSortDataset, rank, hit.Project, hit.Dataset), defProj, insideBacktick), true

	case catalog.SearchKindTable:
		ref := catalog.TableRef{Project: hit.Project, Dataset: hit.Dataset, Table: hit.Name}
		if !ref.IsComplete() {
			return CompletionItem{}, false
		}

		ts := catalog.TableSummary{
			Ref:          ref,
			Type:         hit.TableType,
			FriendlyName: hit.FriendlyName,
		}
		sortText := fmt.Sprintf("%s%03d_%s", rootSortSearchTable, rank, ref.FullName())
		if isTableInDefaultDataset(ref, defProj, defDS) {
			return tableSummaryCompletionItem(store, ts, fmt.Sprintf("%s%03d_", rootSortDefaultTable, rank)), true
		}

		return qualifiedTableCompletionItem(store, ts, sortText, insideBacktick), true

	case catalog.SearchKindShardGroup:
		if hit.Project == "" || hit.Dataset == "" || hit.Name == "" {
			return CompletionItem{}, false
		}

		sortText := fmt.Sprintf("%s%03d_%s.%s.%s*", rootSortSearchTable, rank, hit.Project, hit.Dataset, hit.Name)

		return qualifiedShardGroupCompletionItem(hit, sortText, insideBacktick), true

	default:
		return CompletionItem{}, false
	}
}

func rootDatasetCompletionItem(hit catalog.SearchHit, sortText, defProj string, insideBacktick bool) CompletionItem {
	if isTableInDefaultProject(catalog.TableRef{Project: hit.Project}, defProj) {
		return CompletionItem{
			Label:         hit.Dataset,
			LabelDetails:  &CompletionItemLabelDetails{Description: "Dataset"},
			Kind:          CompletionKindModule,
			Detail:        "Dataset (" + hit.Project + ")",
			Documentation: friendlyNameDoc(hit.FriendlyName),
			SortText:      sortText,
		}
	}

	fullName := hit.Project + "." + hit.Dataset
	needsBT := quoteName(hit.Project) != hit.Project || quoteName(hit.Dataset) != hit.Dataset

	return CompletionItem{
		Label:         hit.Dataset,
		LabelDetails:  &CompletionItemLabelDetails{Description: fullName},
		Kind:          CompletionKindModule,
		Detail:        fullName,
		Documentation: friendlyNameDoc(hit.FriendlyName),
		SortText:      sortText,
		FilterText:    hit.Dataset + " " + fullName,
		InsertText:    formatQualifiedPathInsertText(fullName, needsBT, insideBacktick),
	}
}

func qualifiedShardGroupCompletionItem(hit catalog.SearchHit, sortText string, insideBacktick bool) CompletionItem {
	wildcardName := hit.Name + "*"
	ref := catalog.TableRef{Project: hit.Project, Dataset: hit.Dataset, Table: wildcardName}
	fullName := ref.FullName()

	desc := fullName
	if hit.ShardCount > 0 {
		desc = fmt.Sprintf("%s (%d shards)", fullName, hit.ShardCount)
	}

	return CompletionItem{
		Label:         wildcardName,
		LabelDetails:  &CompletionItemLabelDetails{Description: desc},
		Kind:          CompletionKindClass,
		Detail:        fullName,
		Documentation: shardGroupDoc(hit),
		SortText:      sortText,
		FilterText:    wildcardName + " " + fullName,
		InsertText:    formatQualifiedTableInsertText(ref, insideBacktick),
	}
}

func shardGroupDoc(hit catalog.SearchHit) *MarkupContent {
	var parts []string
	if hit.FriendlyName != "" {
		parts = append(parts, hit.FriendlyName)
	}
	if hit.ShardCount > 0 && hit.NewestShard != "" {
		parts = append(parts, fmt.Sprintf("Date-sharded table (%d shards, newest: `%s`)", hit.ShardCount, hit.NewestShard))
	} else if hit.ShardCount > 0 {
		parts = append(parts, fmt.Sprintf("Date-sharded table (%d shards)", hit.ShardCount))
	}
	if len(parts) == 0 {
		return nil
	}

	return &MarkupContent{Kind: "markdown", Value: strings.Join(parts, "\n\n")}
}

func friendlyNameDoc(friendlyName string) *MarkupContent {
	if friendlyName == "" {
		return nil
	}

	return &MarkupContent{Kind: "markdown", Value: friendlyName}
}

func qualifiedTableCompletionItem(
	store *catalog.Store,
	ts catalog.TableSummary,
	sortText string,
	insideBacktick bool,
) CompletionItem {
	fullName := ts.Ref.FullName()
	insertText := formatQualifiedTableInsertText(ts.Ref, insideBacktick)
	filterText := ts.Ref.Table + " " + fullName

	var doc *MarkupContent
	if store != nil {
		for _, meta := range store.ListTables(ts.Ref.Project, ts.Ref.Dataset) {
			if strings.EqualFold(meta.Ref.Table, ts.Ref.Table) {
				if meta.Description != "" {
					doc = &MarkupContent{Kind: "markdown", Value: meta.Description}
				}

				break
			}
		}
	}

	if doc == nil && ts.FriendlyName != "" {
		doc = &MarkupContent{Kind: "markdown", Value: ts.FriendlyName}
	}

	return CompletionItem{
		Label:         ts.Ref.Table,
		LabelDetails:  &CompletionItemLabelDetails{Description: fullName},
		Kind:          CompletionKindClass,
		Detail:        fullName,
		Documentation: doc,
		SortText:      sortText,
		FilterText:    filterText,
		InsertText:    insertText,
	}
}

func formatQualifiedTableInsertText(ref catalog.TableRef, insideBacktick bool) string {
	return formatQualifiedPathInsertText(ref.FullName(), needsTablePathBackticks(ref), insideBacktick)
}

func formatQualifiedPathInsertText(fullName string, needsBackticks, insideBacktick bool) string {
	if insideBacktick || !needsBackticks {
		return fullName
	}

	escaped := strings.ReplaceAll(fullName, `\`, `\\`)
	escaped = strings.ReplaceAll(escaped, "`", "\\`")

	return "`" + escaped + "`"
}

func needsTablePathBackticks(ref catalog.TableRef) bool {
	return quoteName(ref.Project) != ref.Project ||
		quoteName(ref.Dataset) != ref.Dataset ||
		quoteName(ref.Table) != ref.Table
}

func attachFullPathReplacement(item CompletionItem, fullName string, ec tablePathEditContext) CompletionItem {
	if ec.lineIndex == nil || ec.fullPathStart < 0 || ec.fullPathStart > ec.origOff || ec.origOff > len(ec.src) {
		return item
	}

	prefixEnd := min(max(ec.partialStart, ec.fullPathStart), ec.origOff)
	typedPrefix := ec.src[ec.fullPathStart:prefixEnd]
	filter := typedPrefix + item.Label
	if !strings.EqualFold(filter, fullName) {
		filter += " " + fullName
	}

	item.FilterText = filter
	item.TextEdit = &TextEdit{
		Range:   ec.lineIndex.RangeAt(ec.fullPathStart, ec.origOff),
		NewText: item.InsertText,
	}

	return item
}

func fullPathReplaceInsideBacktick(tpCtx tablePathContext, ec tablePathEditContext) bool {
	return tpCtx.insideBacktick &&
		ec.fullPathStart > 0 &&
		ec.fullPathStart <= ec.origOff &&
		ec.origOff <= len(ec.src) &&
		ec.src[ec.fullPathStart-1] == '`' &&
		!strings.Contains(ec.src[ec.fullPathStart:ec.origOff], "`")
}

func appendRootDefaultScopeItems(
	ctx context.Context,
	snap *DocumentSnapshot,
	defProj, defDS string,
	items []CompletionItem,
	ec tablePathEditContext,
) ([]CompletionItem, bool) {
	if defProj == "" {
		return items, false
	}

	// Empty prefix stays strictly cache-only (no BigQuery API requests).
	// SWR-cached datasets in default project (covers entries older than cache_ttl_seconds).
	dsReq := tablePathSearchRequest(snap.Store, defProj+".", maxQualifiedTableSearchItems, datasetOnlySearchKinds, true)
	dsRes := snap.Store.SearchCached(dsReq)
	for _, hit := range dsRes.Hits {
		if hit.Kind == catalog.SearchKindDataset && hit.Dataset != "" {
			items = append(items, CompletionItem{
				Label:         hit.Dataset,
				LabelDetails:  &CompletionItemLabelDetails{Description: "Dataset"},
				Kind:          CompletionKindModule,
				Detail:        "Dataset (" + defProj + ")",
				Documentation: friendlyNameDoc(hit.FriendlyName),
				SortText:      rootSortDataset + hit.Dataset,
			})
		}
	}

	datasets, isIncomplete := snap.Store.DiscoverDatasetsMatching(ctx, defProj, "", 0)
	for _, ds := range datasets {
		items = append(items, CompletionItem{
			Label:        ds,
			LabelDetails: &CompletionItemLabelDetails{Description: "Dataset"},
			Kind:         CompletionKindModule,
			Detail:       "Dataset (" + defProj + ")",
			SortText:     rootSortDataset + ds,
		})
	}

	if defDS == "" {
		return items, isIncomplete || dsRes.Truncated
	}

	tblReq := tablePathSearchRequest(snap.Store, defProj+"."+defDS+".", maxQualifiedTableSearchItems, tableAndShardSearchKinds, true)
	tblRes := snap.Store.SearchCached(tblReq)
	for i, hit := range tblRes.Hits {
		switch hit.Kind {
		case catalog.SearchKindTable:
			ts := catalog.TableSummary{
				Ref:          catalog.TableRef{Project: hit.Project, Dataset: hit.Dataset, Table: hit.Name},
				Type:         hit.TableType,
				FriendlyName: hit.FriendlyName,
			}
			items = append(items, tableSummaryCompletionItem(snap.Store, ts, rootSortDefaultTable))
		case catalog.SearchKindShardGroup:
			items = append(items, qualifiedShardGroupCompletionItem(hit, fmt.Sprintf("%s%03d_%s*", rootSortDefaultTable, i, hit.Name), false))
		default:
		}
	}

	tbls, incT := snap.Store.DiscoverTablesMatching(ctx, defProj, defDS, "", 0)
	for _, ts := range tbls {
		items = append(items, tableSummaryCompletionItem(snap.Store, ts, rootSortDefaultTable))
	}

	_ = ec

	return items, isIncomplete || incT || dsRes.Truncated || tblRes.Truncated
}

func hasCompletionItemPrefix(items []CompletionItem, prefix string) bool {
	lower := strings.ToLower(prefix)
	for _, it := range items {
		if strings.HasPrefix(strings.ToLower(it.Label), lower) {
			return true
		}
	}

	return false
}

func completeAfterOneTableSeg(
	ctx context.Context,
	snap *DocumentSnapshot,
	defProj string,
	tpCtx tablePathContext,
	ec tablePathEditContext,
	maxWait time.Duration,
	hooks CompletionHooks,
) ([]CompletionItem, bool) {
	if snap.Store == nil {
		return nil, false
	}

	seg0 := tpCtx.segs[0]
	partial := tpCtx.partial

	items, hasDSHit := appendMemDatasetsForSegment(nil, snap.Store, seg0, partial)

	query := seg0 + "." + partial
	req := tablePathSearchRequest(snap.Store, query, maxQualifiedTableSearchItems, oneSegTableSearchKinds, maxWait == 0)
	res, scheduledBG := runTablePathCatalogSearch(ctx, snap, tpCtx, req, maxWait, hooks)

	replaceInsideBT := fullPathReplaceInsideBacktick(tpCtx, ec)
	items, searchDSHit, hasTblHit := appendOneSegSearchHits(items, snap.Store, res.Hits, defProj, tpCtx, ec, replaceInsideBT)
	hasDSHit = hasDSHit || searchDSHit

	isIncomplete := scheduledBG || res.Truncated
	apiEnabled := snap.Options != nil && snap.Options.BigQueryAPIEnabled
	if !scheduledBG && maxWait > 0 && apiEnabled && partial != "" && !hasDSHit && !hasTblHit {
		var incExt bool
		items, incExt = appendOneSegExternalFallback(ctx, snap.Store, defProj, seg0, partial, maxWait, items)
		isIncomplete = isIncomplete || incExt
	}

	if !scheduledBG {
		emitCatalogSearchProgress(hooks, req.Query, catalog.SearchPhaseDone, len(items), res.Coverage, res.Err)
	}

	return items, isIncomplete
}

func appendMemDatasetsForSegment(items []CompletionItem, store *catalog.Store, seg0, partial string) ([]CompletionItem, bool) {
	partialLow := strings.ToLower(partial)
	hasHit := false

	// Include datasets inferred from in-memory tables (e.g. schema_dirs or PutTable)
	// which do not populate dataset_list_entry_cache.
	for _, ds := range store.ListDatasets(seg0) {
		dsLow := strings.ToLower(ds)
		if partialLow != "" && !strings.HasPrefix(dsLow, partialLow) && (len(partialLow) < 2 || !strings.Contains(dsLow, partialLow)) {
			continue
		}
		hasHit = true
		items = append(items, CompletionItem{
			Label:        ds,
			LabelDetails: &CompletionItemLabelDetails{Description: "Dataset"},
			Kind:         CompletionKindModule,
			Detail:       "Dataset (" + seg0 + ")",
			SortText:     "0_mem_" + ds,
		})
	}

	return items, hasHit
}

func appendOneSegSearchHits(
	items []CompletionItem,
	store *catalog.Store,
	hits []catalog.SearchHit,
	defProj string,
	tpCtx tablePathContext,
	ec tablePathEditContext,
	replaceInsideBT bool,
) ([]CompletionItem, bool, bool) {
	var hasDSHit, hasTblHit bool

	for i, hit := range hits {
		switch hit.Kind {
		case catalog.SearchKindDataset:
			if hit.Dataset == "" {
				continue
			}
			hasDSHit = true
			items = append(items, CompletionItem{
				Label:         hit.Dataset,
				LabelDetails:  &CompletionItemLabelDetails{Description: "Dataset"},
				Kind:          CompletionKindModule,
				Detail:        "Dataset (" + hit.Project + ")",
				Documentation: friendlyNameDoc(hit.FriendlyName),
				SortText:      fmt.Sprintf("0_%03d_%s", i, hit.Dataset),
			})

		case catalog.SearchKindTable:
			ref := catalog.TableRef{Project: hit.Project, Dataset: hit.Dataset, Table: hit.Name}
			if !ref.IsComplete() {
				continue
			}
			hasTblHit = true
			ts := catalog.TableSummary{
				Ref:          ref,
				Type:         hit.TableType,
				FriendlyName: hit.FriendlyName,
			}
			if isTableInDefaultProject(ref, defProj) {
				items = append(items, tableSummaryCompletionItem(store, ts, fmt.Sprintf("1_%03d_", i)))
			} else {
				it := qualifiedTableCompletionItem(store, ts, fmt.Sprintf("2_%03d_%s", i, ref.FullName()), replaceInsideBT)
				items = append(items, attachFullPathReplacement(it, ref.FullName(), ec))
			}

		case catalog.SearchKindShardGroup:
			if hit.Project == "" || hit.Dataset == "" || hit.Name == "" {
				continue
			}
			hasTblHit = true
			sameProj := isTableInDefaultProject(catalog.TableRef{Project: hit.Project}, defProj)
			items = append(items, qualifiedOrLocalShardItem(hit, fmt.Sprintf("2_%03d_%s*", i, hit.Name), sameProj, tpCtx, ec, replaceInsideBT))

		default:
		}
	}

	return items, hasDSHit, hasTblHit
}

// appendOneSegExternalFallback preserves external-miss fallback when the cache
// had no match for a non-empty prefix (e.g. a newly created dataset or table
// added after the listing was cached).
func appendOneSegExternalFallback(
	ctx context.Context,
	store *catalog.Store,
	defProj, seg0, partial string,
	maxWait time.Duration,
	items []CompletionItem,
) ([]CompletionItem, bool) {
	datasets, isIncomplete := store.DiscoverDatasetsMatching(ctx, seg0, partial, maxWait)
	hasDSHit := len(datasets) > 0
	for _, ds := range datasets {
		items = append(items, CompletionItem{
			Label:        ds,
			LabelDetails: &CompletionItemLabelDetails{Description: "Dataset"},
			Kind:         CompletionKindModule,
			Detail:       "Dataset (" + seg0 + ")",
			SortText:     "0_" + ds,
		})
	}

	if defProj != "" && (!hasDSHit || !hasCompletionItemPrefix(items, partial)) {
		tbls, incTbl := store.DiscoverTablesMatching(ctx, defProj, seg0, partial, maxWait)
		isIncomplete = isIncomplete || incTbl
		for _, ts := range tbls {
			items = append(items, tableSummaryCompletionItem(store, ts, "1_"))
		}
	}

	return items, isIncomplete
}

func completeTablesInDataset(
	ctx context.Context,
	snap *DocumentSnapshot,
	tpCtx tablePathContext,
	ec tablePathEditContext,
	maxWait time.Duration,
	hooks CompletionHooks,
) ([]CompletionItem, bool) {
	if snap.Store == nil {
		return nil, false
	}

	project, dataset, partial := tpCtx.segs[0], tpCtx.segs[1], tpCtx.partial
	query := project + "." + dataset + "." + partial
	req := tablePathSearchRequest(snap.Store, query, maxQualifiedTableSearchItems, twoSegTableSearchKinds, maxWait == 0)
	res, scheduledBG := runTablePathCatalogSearch(ctx, snap, tpCtx, req, maxWait, hooks)

	items := make([]CompletionItem, 0, len(res.Hits))
	isIncomplete := scheduledBG || res.Truncated
	replaceInsideBT := fullPathReplaceInsideBacktick(tpCtx, ec)

	for i, hit := range res.Hits {
		switch hit.Kind {
		case catalog.SearchKindTable:
			ref := catalog.TableRef{Project: hit.Project, Dataset: hit.Dataset, Table: hit.Name}
			if !ref.IsComplete() {
				continue
			}
			ts := catalog.TableSummary{
				Ref:          ref,
				Type:         hit.TableType,
				FriendlyName: hit.FriendlyName,
			}
			items = append(items, tableSummaryCompletionItem(snap.Store, ts, fmt.Sprintf("0_%03d_", i)))

		case catalog.SearchKindShardGroup:
			if hit.Project == "" || hit.Dataset == "" || hit.Name == "" {
				continue
			}
			items = append(items, qualifiedOrLocalShardItem(hit, fmt.Sprintf("0_%03d_%s*", i, hit.Name), true, tpCtx, ec, replaceInsideBT))

		default:
		}
	}

	apiEnabled := snap.Options != nil && snap.Options.BigQueryAPIEnabled
	if !scheduledBG && maxWait > 0 && apiEnabled && partial != "" && len(items) == 0 {
		tables, inc := snap.Store.DiscoverTablesMatching(ctx, project, dataset, partial, maxWait)
		isIncomplete = isIncomplete || inc
		for _, ts := range tables {
			items = append(items, tableSummaryCompletionItem(snap.Store, ts, "0_"))
		}
	}

	if !scheduledBG {
		emitCatalogSearchProgress(hooks, req.Query, catalog.SearchPhaseDone, len(items), res.Coverage, res.Err)
	}

	return items, isIncomplete
}

func qualifiedOrLocalShardItem(
	hit catalog.SearchHit,
	sortText string,
	sameProject bool,
	tpCtx tablePathContext,
	ec tablePathEditContext,
	replaceInsideBT bool,
) CompletionItem {
	wildcardName := hit.Name + "*"
	ref := catalog.TableRef{Project: hit.Project, Dataset: hit.Dataset, Table: wildcardName}
	fullName := ref.FullName()

	// Inside an open backtick in the same project/dataset, inserting just "events_*"
	// stays inside the existing backticks and produces valid BigQuery wildcard SQL.
	if sameProject && tpCtx.insideBacktick {
		desc := "SHARD GROUP"
		if hit.ShardCount > 0 {
			desc = fmt.Sprintf("%d shards", hit.ShardCount)
		}

		return CompletionItem{
			Label:         wildcardName,
			LabelDetails:  &CompletionItemLabelDetails{Description: desc},
			Kind:          CompletionKindClass,
			Detail:        fullName,
			Documentation: shardGroupDoc(hit),
			SortText:      sortText,
		}
	}

	// Unquoted or cross-project wildcard paths must replace the full path so the
	// wildcard identifier is backtick-quoted and properly qualified.
	it := qualifiedShardGroupCompletionItem(hit, sortText, replaceInsideBT)

	return attachFullPathReplacement(it, fullName, ec)
}

func tableSummaryCompletionItem(store *catalog.Store, ts catalog.TableSummary, sortPrefix string) CompletionItem {
	if store != nil {
		// Enrich with full metadata if already in memory (without triggering a REST fetch).
		for _, meta := range store.ListTables(ts.Ref.Project, ts.Ref.Dataset) {
			if strings.EqualFold(meta.Ref.Table, ts.Ref.Table) {
				return tableMetaCompletionItem(meta, meta.Ref.Table, sortPrefix)
			}
		}
	}

	detail := ts.Ref.FullName()
	if ts.Type != "" {
		detail = fmt.Sprintf("%s (%s)", ts.Ref.FullName(), ts.Type)
	}

	var doc *MarkupContent
	if ts.FriendlyName != "" {
		doc = &MarkupContent{Kind: "markdown", Value: ts.FriendlyName}
	}

	kindLabel := string(ts.Type)
	if kindLabel == "" {
		kindLabel = "TABLE"
	}

	return CompletionItem{
		Label:         ts.Ref.Table,
		LabelDetails:  &CompletionItemLabelDetails{Description: kindLabel},
		Kind:          CompletionKindClass,
		Detail:        detail,
		Documentation: doc,
		SortText:      sortPrefix + ts.Ref.Table,
	}
}

// collectCTENamesFromTokens extracts CTE names from WITH clauses even when the
// statement is incomplete and cannot be parsed into a full AST yet.
func collectCTENamesFromTokens(sql string) []string {
	toks := tokscan.NonTrivia(syntax.Scan(sql))
	pIdx := tokscan.BuildParenScopeIndex(sql, toks)
	ctes := tokscan.ScanCTEs(sql, toks, &pIdx, nil)

	var names []string
	seen := make(map[string]struct{}, len(ctes))
	for _, cte := range ctes {
		if cte.Depth != 0 {
			continue
		}
		key := strings.ToLower(cte.Name)
		if _, exists := seen[key]; !exists {
			seen[key] = struct{}{}
			names = append(names, cte.Name)
		}
	}

	return names
}
