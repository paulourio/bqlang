package catalog

import (
	"slices"
	"strings"
)

const (
	// maxPredicateTextTerms caps normalized terms per TextFilter to bound
	// SQL WHERE clause size and parameter counts.
	maxPredicateTextTerms = 32
	// maxPredicateLabelTerms caps normalized LabelFilter entries per SearchPredicate.
	maxPredicateLabelTerms = 16
)

type compiledTextFilter struct {
	must    []string
	mustNot []string
}

func (f compiledTextFilter) empty() bool {
	return len(f.must) == 0 && len(f.mustNot) == 0
}

type compiledLabelFilter struct {
	key     string
	value   string
	negated bool
}

type compiledSearchPredicate struct {
	project        compiledTextFilter
	dataset        compiledTextFilter
	leaf           compiledTextFilter
	any            compiledTextFilter
	labels         []compiledLabelFilter
	hasPosLabel    bool
	collapseShards bool
	truncated      bool
	window         compiledTimeWindow
}

func compileSearchPredicate(p SearchPredicate) compiledSearchPredicate {
	var out compiledSearchPredicate
	out.project, out.truncated = compileTextFilter(p.Project, out.truncated)
	out.dataset, out.truncated = compileTextFilter(p.Dataset, out.truncated)
	out.leaf, out.truncated = compileTextFilter(p.Leaf, out.truncated)
	out.any, out.truncated = compileTextFilter(p.Any, out.truncated)
	out.labels, out.hasPosLabel, out.truncated = compileLabelFilters(p.Labels, out.truncated)
	out.window = compileTimeWindow(p.Window)

	out.collapseShards = !slices.ContainsFunc(out.leaf.must, queryTargetsShardDigits) &&
		!slices.ContainsFunc(out.any.must, queryTargetsShardDigits)

	return out
}

func compileTextFilter(f TextFilter, truncated bool) (compiledTextFilter, bool) {
	if len(f.Must) == 0 && len(f.MustNot) == 0 {
		return compiledTextFilter{}, truncated
	}

	var (
		out   compiledTextFilter
		count int
	)

	add := func(dst *[]string, raw string) {
		term := strings.ToLower(strings.TrimSpace(raw))
		if term == "" {
			return
		}
		if slices.Contains(*dst, term) {
			return
		}
		if count >= maxPredicateTextTerms {
			truncated = true

			return
		}
		*dst = append(*dst, term)
		count++
	}

	for _, s := range f.Must {
		add(&out.must, s)
	}
	for _, s := range f.MustNot {
		add(&out.mustNot, s)
	}

	return out, truncated
}

func compileLabelFilters(filters []LabelFilter, truncated bool) (out []compiledLabelFilter, hasPos, trunc bool) {
	trunc = truncated
	if len(filters) == 0 {
		return nil, false, trunc
	}

	for _, lf := range filters {
		k := strings.ToLower(strings.TrimSpace(lf.Key))
		v := strings.ToLower(strings.TrimSpace(lf.Value))
		if k == "" && v == "" {
			continue
		}
		entry := compiledLabelFilter{key: k, value: v, negated: lf.Negated}
		if slices.Contains(out, entry) {
			continue
		}
		if len(out) >= maxPredicateLabelTerms {
			trunc = true

			continue
		}
		if !entry.negated {
			hasPos = true
		}
		out = append(out, entry)
	}

	return out, hasPos, trunc
}

func (p compiledSearchPredicate) empty() bool {
	return p.project.empty() && p.dataset.empty() && p.leaf.empty() && p.any.empty() && len(p.labels) == 0 && !p.window.set
}

func (p compiledSearchPredicate) hasPositiveTextTerm() bool {
	return len(p.project.must) > 0 || len(p.dataset.must) > 0 || len(p.leaf.must) > 0 || len(p.any.must) > 0
}

// fuzzyTerm returns the single positive leaf or bare term eligible for SIMD
// ordered-abbreviation fallback when req.Query is empty.
func (p compiledSearchPredicate) fuzzyTerm() (string, bool) {
	total := len(p.leaf.must) + len(p.any.must)
	if total != 1 {
		return "", false
	}
	if len(p.leaf.must) == 1 {
		return p.leaf.must[0], true
	}

	return p.any.must[0], true
}

func (f compiledTextFilter) matchesSingle(s string) bool {
	for _, term := range f.must {
		if !containsFoldLower(s, term) {
			return false
		}
	}
	for _, term := range f.mustNot {
		if containsFoldLower(s, term) {
			return false
		}
	}

	return true
}

func (f compiledTextFilter) matchesSingleMustNotOnly(s string) bool {
	for _, term := range f.mustNot {
		if containsFoldLower(s, term) {
			return false
		}
	}

	return true
}

func (f compiledTextFilter) matchesWithFriendly(s, friendly string) bool {
	for _, term := range f.must {
		if !containsFoldLower(s, term) && (friendly == "" || !containsFoldLower(friendly, term)) {
			return false
		}
	}
	for _, term := range f.mustNot {
		if containsFoldLower(s, term) || (friendly != "" && containsFoldLower(friendly, term)) {
			return false
		}
	}

	return true
}

func (f compiledTextFilter) matchesAnyFields(project, dataset, name, friendly string, skipMust bool) bool {
	if !skipMust {
		for _, term := range f.must {
			if !anyFieldContains(term, project, dataset, name, friendly) {
				return false
			}
		}
	}
	for _, term := range f.mustNot {
		if anyFieldContains(term, project, dataset, name, friendly) {
			return false
		}
	}

	return true
}

func anyFieldContains(term, project, dataset, name, friendly string) bool {
	if project != "" && containsFoldLower(project, term) {
		return true
	}
	if dataset != "" && containsFoldLower(dataset, term) {
		return true
	}
	if name != "" && containsFoldLower(name, term) {
		return true
	}

	return friendly != "" && containsFoldLower(friendly, term)
}

func matchesCompiledLabels(filters []compiledLabelFilter, labels map[string]string) bool {
	for _, lf := range filters {
		matched := hasMatchingLabel(labels, lf.key, lf.value)
		if lf.negated {
			if matched {
				return false
			}
		} else if !matched {
			return false
		}
	}

	return true
}

func hasMatchingLabel(labels map[string]string, keySub, valSub string) bool {
	for k, v := range labels {
		if (keySub == "" || containsFoldLower(k, keySub)) && (valSub == "" || containsFoldLower(v, valSub)) {
			return true
		}
	}

	return false
}

func (p compiledSearchPredicate) matchesProject(project, friendly string, skipAnyMust bool) bool {
	if len(p.leaf.must) > 0 || len(p.dataset.must) > 0 || p.hasPosLabel || p.window.set {
		return false
	}
	if !p.project.matchesWithFriendly(project, friendly) {
		return false
	}

	return p.any.matchesAnyFields(project, "", "", friendly, skipAnyMust)
}

func (p compiledSearchPredicate) matchesDataset(
	project, dataset, friendly string, labels map[string]string, times objectTimes, skipAnyMust bool,
) bool {
	if len(p.leaf.must) > 0 || !p.window.matches(times) {
		return false
	}
	if !p.project.matchesSingle(project) {
		return false
	}
	if !p.dataset.matchesWithFriendly(dataset, friendly) {
		return false
	}
	if !p.any.matchesAnyFields(project, dataset, "", friendly, skipAnyMust) {
		return false
	}

	return matchesCompiledLabels(p.labels, labels)
}

func (p compiledSearchPredicate) matchesLeaf(
	project, dataset, name, friendly string, labels map[string]string, times objectTimes, skipFuzzyMust bool,
) bool {
	if !p.window.matches(times) || !p.project.matchesSingle(project) {
		return false
	}
	if !p.dataset.matchesSingle(dataset) {
		return false
	}
	if skipFuzzyMust && len(p.leaf.must) == 1 && len(p.any.must) == 0 {
		if !p.leaf.matchesSingleMustNotOnly(name) {
			return false
		}
	} else if !p.leaf.matchesSingle(name) {
		return false
	}
	skipAnyMust := skipFuzzyMust && len(p.any.must) == 1 && len(p.leaf.must) == 0
	if !p.any.matchesAnyFields(project, dataset, name, friendly, skipAnyMust) {
		return false
	}

	return matchesCompiledLabels(p.labels, labels)
}

// matchesTableStructural evaluates Project, Dataset, Leaf, Labels and Window
// for PickerReader.WalkMetadataFiltered. Predicate.Any is intentionally ignored.
func (p compiledSearchPredicate) matchesTableStructural(ref TableRef, labels map[string]string, times objectTimes) bool {
	if !p.window.matches(times) || !p.project.matchesSingle(ref.Project) {
		return false
	}
	if !p.dataset.matchesSingle(ref.Dataset) {
		return false
	}
	if !p.leaf.matchesSingle(ref.Table) {
		return false
	}

	return matchesCompiledLabels(p.labels, labels)
}

func (p compiledSearchPredicate) allowsProjectForLiveFill(project string) bool {
	if !p.project.matchesSingle(project) {
		return false
	}

	return p.any.matchesSingleMustNotOnly(project)
}

func (p compiledSearchPredicate) allowsDatasetForLiveFill(dataset string) bool {
	if !p.dataset.matchesSingle(dataset) {
		return false
	}

	return p.any.matchesSingleMustNotOnly(dataset)
}

// rankTierForHit computes the ordinary ranking tier (0..4) for a hit when
// req.Query is empty and SearchPredicate drives the search.
func (p compiledSearchPredicate) rankTierForHit(kind SearchObjectKind, nameLower string) int {
	var primary []string
	switch kind {
	case SearchKindProject:
		primary = p.project.must
	case SearchKindDataset:
		primary = p.dataset.must
	default:
		primary = p.leaf.must
	}
	if len(primary) == 0 {
		primary = p.any.must
	}
	if len(primary) == 0 {
		return 1
	}

	best := 4
	for _, term := range primary {
		tier := searchHitRankLower(nameLower, term, "_"+term, "-"+term)
		if tier < best {
			best = tier
			if best == 0 {
				return 0
			}
		}
	}

	return best
}

func selectLongestTerm(terms []string) (term string, idx int) {
	if len(terms) == 0 {
		return "", -1
	}
	bestIdx := 0
	best := terms[0]
	for i := 1; i < len(terms); i++ {
		if len(terms[i]) > len(best) {
			best = terms[i]
			bestIdx = i
		}
	}

	return best, bestIdx
}

func selectDrivingLabel(labels []compiledLabelFilter) (lf compiledLabelFilter, idx int, ok bool) {
	bestIdx := -1
	bestScore := -1
	for i, cur := range labels {
		if cur.negated {
			continue
		}
		score := len(cur.key) + len(cur.value)
		if cur.key != "" && cur.value != "" {
			score += 1000
		} else if cur.key != "" {
			score += 500
		}
		if score > bestScore {
			bestScore = score
			bestIdx = i
		}
	}
	if bestIdx < 0 {
		return compiledLabelFilter{}, -1, false
	}

	return labels[bestIdx], bestIdx, true
}

func appendTextFilterSQL(
	b *strings.Builder,
	args *[]any,
	f compiledTextFilter,
	col, friendlyCol string,
	skipMustIdx int,
) {
	for i, term := range f.must {
		if i == skipMustIdx {
			continue
		}
		if friendlyCol != "" {
			b.WriteString(` AND (instr(`)
			b.WriteString(col)
			b.WriteString(`, ?) > 0 OR instr(`)
			b.WriteString(friendlyCol)
			b.WriteString(`, ?) > 0)`)
			*args = append(*args, term, term)
		} else {
			b.WriteString(` AND instr(`)
			b.WriteString(col)
			b.WriteString(`, ?) > 0`)
			*args = append(*args, term)
		}
	}

	for _, term := range f.mustNot {
		b.WriteString(` AND instr(`)
		b.WriteString(col)
		b.WriteString(`, ?) = 0`)
		*args = append(*args, term)
		if friendlyCol != "" {
			b.WriteString(` AND instr(`)
			b.WriteString(friendlyCol)
			b.WriteString(`, ?) = 0`)
			*args = append(*args, term)
		}
	}
}

func appendAnyFilterSQL(
	b *strings.Builder,
	args *[]any,
	f compiledTextFilter,
	projCol, dsCol, nameCol, friendlyCol string,
	skipMustIdx int,
) {
	cols := anyFilterCols(projCol, dsCol, nameCol, friendlyCol)
	for i, term := range f.must {
		if i == skipMustIdx {
			continue
		}
		appendAnyMustTermSQL(b, args, cols, term)
	}
	for _, term := range f.mustNot {
		appendAnyMustNotTermSQL(b, args, cols, term)
	}
}

func anyFilterCols(projCol, dsCol, nameCol, friendlyCol string) []string {
	cols := make([]string, 0, 4)
	if projCol != "" {
		cols = append(cols, projCol)
	}
	if dsCol != "" {
		cols = append(cols, dsCol)
	}
	if nameCol != "" {
		cols = append(cols, nameCol)
	}
	if friendlyCol != "" {
		cols = append(cols, friendlyCol)
	}

	return cols
}

func appendAnyMustTermSQL(b *strings.Builder, args *[]any, cols []string, term string) {
	b.WriteString(` AND (`)
	for i, expr := range cols {
		if i > 0 {
			b.WriteString(` OR `)
		}
		b.WriteString(`instr(`)
		b.WriteString(expr)
		b.WriteString(`, ?) > 0`)
		*args = append(*args, term)
	}
	b.WriteByte(')')
}

func appendAnyMustNotTermSQL(b *strings.Builder, args *[]any, cols []string, term string) {
	for _, expr := range cols {
		b.WriteString(` AND instr(`)
		b.WriteString(expr)
		b.WriteString(`, ?) = 0`)
		*args = append(*args, term)
	}
}

func appendLabelFiltersSQL(
	b *strings.Builder,
	args *[]any,
	labels []compiledLabelFilter,
	labelKind, projCol, dsCol, nameExpr string,
	skipIdx int,
) {
	for i, lf := range labels {
		if i == skipIdx {
			continue
		}
		if lf.negated {
			b.WriteString(` AND NOT EXISTS (`)
		} else {
			b.WriteString(` AND EXISTS (`)
		}
		b.WriteString(`SELECT 1 FROM object_label_cache l WHERE l.kind = ? AND l.project_lower = `)
		b.WriteString(projCol)
		b.WriteString(` AND l.dataset_lower = `)
		b.WriteString(dsCol)
		b.WriteString(` AND l.name_lower = `)
		b.WriteString(nameExpr)
		*args = append(*args, labelKind)
		if lf.key != "" {
			b.WriteString(` AND instr(l.key_lower, ?) > 0`)
			*args = append(*args, lf.key)
		}
		if lf.value != "" {
			b.WriteString(` AND instr(l.value_lower, ?) > 0`)
			*args = append(*args, lf.value)
		}
		b.WriteByte(')')
	}
}

func appendDrivingLabelSubquerySQL(b *strings.Builder, args *[]any, labelKind string, lf compiledLabelFilter) {
	if labelKind == labelKindDataset {
		b.WriteString(`SELECT DISTINCT project_lower, dataset_lower FROM object_label_cache WHERE kind = ?`)
	} else {
		b.WriteString(`SELECT DISTINCT project_lower, dataset_lower, name_lower FROM object_label_cache WHERE kind = ?`)
	}
	*args = append(*args, labelKind)
	if lf.key != "" {
		b.WriteString(` AND instr(key_lower, ?) > 0`)
		*args = append(*args, lf.key)
	}
	if lf.value != "" {
		b.WriteString(` AND instr(value_lower, ?) > 0`)
		*args = append(*args, lf.value)
	}
}

// structuralTablePredicateSQL builds SQL WHERE clauses for PickerReader.WalkMetadataFiltered.
func (p compiledSearchPredicate) structuralTablePredicateSQL(tableAlias string) (string, []any) {
	var (
		b    strings.Builder
		args []any
	)
	prefix := ""
	if tableAlias != "" {
		prefix = tableAlias + "."
	}
	appendTextFilterSQL(&b, &args, p.project, prefix+"project_lower", "", -1)
	appendTextFilterSQL(&b, &args, p.dataset, prefix+"dataset_lower", "", -1)
	appendTextFilterSQL(&b, &args, p.leaf, prefix+"table_lower", "", -1)
	appendLabelFiltersSQL(&b, &args, p.labels, labelKindTable, prefix+"project_lower", prefix+"dataset_lower", prefix+"table_lower", -1)
	appendTimeWindowSQL(&b, &args, p.window, prefix+"creation_ns", "max("+prefix+"modified_ns, "+prefix+"base_modified_ns)")

	return b.String(), args
}
