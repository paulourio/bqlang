package catalog

import (
	"slices"
	"strings"
	"sync"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/internal/syntax"
)

// The catalog approximates two kinds of objects it cannot describe exactly:
// table-valued functions whose output schema depends on a model or on their
// arguments, and script functions with ANY TYPE arguments and no RETURNS
// clause, whose result type BigQuery infers at each call. Analyzing a
// statement that uses one can fail where BigQuery would succeed. The
// analyzer drops such an error, but only when the approximation can explain
// it; a misspelled column or an unrelated type error in the same statement
// stays reported.

// tvfProfile describes the output of an approximated table-valued function.
type tvfProfile struct {
	// open marks an output the catalog cannot enumerate, such as the metric
	// columns of ML.EVALUATE: any unknown name may be one of them.
	open bool
	// forwardsInput marks an output that starts with the columns of the
	// function's table or query argument.
	forwardsInput bool
	// columns and prefixes name the columns the function adds.
	columns  []string
	prefixes []string
}

// builtinTVFProfile returns the profile of a BigQuery table-valued function
// that the catalog stubs, by upper-case name.
func builtinTVFProfile(upperName string) tvfProfile {
	names := func() []string {
		cols := stubTVFOutputColumns(upperName)
		out := make([]string, len(cols))
		for i, c := range cols {
			out[i] = strings.ToLower(c.Name)
		}

		return out
	}

	switch upperName {
	case "ML.PREDICT":
		// Input columns, then predicted_<label> (and its _probs struct),
		// PCA principal_component_<n>, or K-means centroid columns.
		return tvfProfile{
			forwardsInput: true,
			columns:       []string{"centroid_id", "nearest_centroids_distance"},
			prefixes:      []string{"predicted_", "principal_component_"},
		}
	case "ML.GENERATE_TEXT":
		return tvfProfile{forwardsInput: true, columns: names(), prefixes: []string{"ml_generate_text_"}}
	case "ML.FORECAST":
		return tvfProfile{columns: names()}
	case "APPENDS", "CHANGES":
		return tvfProfile{forwardsInput: true, columns: []string{"_change_type", "_change_timestamp"}}
	case "GAP_FILL":
		return tvfProfile{forwardsInput: true}
	default:
		return tvfProfile{open: true}
	}
}

// scriptTVFProfile returns the profile of a script table function whose
// output depends on its arguments.
func scriptTVFProfile(r ScriptRoutine, forwards bool) tvfProfile {
	if !forwards || r.BodyColumns == nil {
		return tvfProfile{open: true}
	}

	return tvfProfile{forwardsInput: true, columns: r.BodyColumns}
}

// approximations records the approximated objects a catalog handed out, in
// order, so that a mark taken before analyzing a statement identifies the
// ones that statement used.
type approximations struct {
	mu     sync.Mutex
	tvfs   []tvfProfile
	opaque [][]string
	// stubs names, upper-case, the stub functions and table-valued
	// functions handed out, whose signatures accept any argument types but
	// cannot declare argument names.
	stubs []string
}

func (a *approximations) addStub(upperName string) {
	a.mu.Lock()
	a.stubs = append(a.stubs, upperName)
	a.mu.Unlock()
}

func (a *approximations) addTVF(p tvfProfile) {
	a.mu.Lock()
	a.tvfs = append(a.tvfs, p)
	a.mu.Unlock()
}

func (a *approximations) addOpaque(path []string) {
	a.mu.Lock()
	a.opaque = append(a.opaque, append([]string(nil), path...))
	a.mu.Unlock()
}

// AnalysisMark records how many approximate catalog objects a Catalog had
// handed out; see IsApproximationError.
type AnalysisMark struct {
	tvfs   int
	opaque int
	stubs  int
	// unresolved and pending index the catalog's miss log; see MissedRefs.
	unresolved int
	pending    int
	// suggested indexes the catalog's suggestion log; see SuggestTargets.
	suggested int
}

// Mark returns the mark to pass to IsApproximationError after analyzing one
// statement with this catalog.
func (c *Catalog) Mark() AnalysisMark {
	if c == nil || c.state == nil {
		return AnalysisMark{}
	}

	c.state.mu.Lock()
	unresolved, pending := len(c.state.missLog.unresolved.keys), len(c.state.missLog.pending.keys)
	suggested := len(c.state.suggested)
	c.state.mu.Unlock()

	a := &c.state.approx
	a.mu.Lock()
	defer a.mu.Unlock()

	return AnalysisMark{
		tvfs:       len(a.tvfs),
		opaque:     len(a.opaque),
		stubs:      len(a.stubs),
		unresolved: unresolved,
		pending:    pending,
		suggested:  suggested,
	}
}

// OpaqueFunctionsSince returns the name paths of the opaque script functions
// looked up since mark, as the statement spelled them.
func (c *Catalog) OpaqueFunctionsSince(mark AnalysisMark) [][]string {
	if c == nil || c.state == nil {
		return nil
	}

	a := &c.state.approx
	a.mu.Lock()
	defer a.mu.Unlock()

	if mark.opaque >= len(a.opaque) {
		return nil
	}

	return append([][]string(nil), a.opaque[mark.opaque:]...)
}

func (c *Catalog) stubsSince(mark AnalysisMark) []string {
	a := &c.state.approx
	a.mu.Lock()
	defer a.mu.Unlock()

	if mark.stubs >= len(a.stubs) {
		return nil
	}

	return append([]string(nil), a.stubs[mark.stubs:]...)
}

func (c *Catalog) tvfsSince(mark AnalysisMark) []tvfProfile {
	a := &c.state.approx
	a.mu.Lock()
	defer a.mu.Unlock()

	if mark.tvfs >= len(a.tvfs) {
		return nil
	}

	return append([]tvfProfile(nil), a.tvfs[mark.tvfs:]...)
}

// ApproximationContext describes the analyzed statement for
// IsApproximationError; the analyzer computes it from the statement's AST.
type ApproximationContext struct {
	// InputColumns lists, lower-case, the columns of the table arguments
	// passed to table-valued functions in the statement.
	InputColumns []string
	// InputsKnown is false when an argument's columns are unknown, as for a
	// subquery or a table missing from the catalog cache.
	InputsKnown bool
	// ErrorBesideOpaqueCall reports that the error lies in a clause, such as
	// a SELECT item or a WHERE clause, that calls an opaque script function.
	ErrorBesideOpaqueCall bool
	// ErrorAtNamedArgumentCall reports that the error lies in a function or
	// table-valued function call that passes named arguments.
	ErrorAtNamedArgumentCall bool
}

// IsApproximationError reports whether err, returned by analyzing a statement
// after Mark returned mark, may be a false error caused by an object the
// catalog can only approximate. Callers drop such an error rather than report
// it. ctx is called only when an approximated object was used.
//
//   - An unknown column or field in a statement that used an approximated
//     table-valued function is an approximation error only when that
//     function could produce the name: a column of its table argument, a
//     column it adds, or any name for a function whose output the catalog
//     cannot enumerate. A misspelling the function cannot produce stays
//     reported.
//   - Any other error, apart from an unknown name, in a statement that
//     called an opaque script function is an approximation error only when
//     it lies in the same clause as the call, where the placeholder result
//     type can cause it.
func (c *Catalog) IsApproximationError(mark AnalysisMark, err error, ctx func() ApproximationContext) bool {
	if err == nil || c == nil || c.state == nil {
		return false
	}

	msg := err.Error()
	name, unknownColumn := unknownNameInError(msg)

	if systemProcedureOptionalArgError(msg) || isUnbackedCatalogObjectError(msg) {
		return true
	}

	if fn, ok := noMatchingSignatureFunction(msg); ok && slices.Contains(c.stubsSince(mark), fn) && ctx().ErrorAtNamedArgumentCall {
		// Stub signatures cannot declare argument names, so a call that
		// names its arguments never matches them.
		return true
	}

	if tvfs := c.tvfsSince(mark); len(tvfs) > 0 && unknownColumn {
		return tvfsExplainName(tvfs, name, ctx)
	}

	if len(c.OpaqueFunctionsSince(mark)) > 0 && !unknownColumn && !strings.Contains(strings.ToLower(msg), "not found: ") {
		return ctx().ErrorBesideOpaqueCall
	}

	return false
}

// isUnbackedCatalogObjectError reports GoogleSQL errors caused by object kinds
// that MultiCatalog does not forward and the table catalog does not store
// (BigQuery connections and sequences).
func isUnbackedCatalogObjectError(msg string) bool {
	return strings.Contains(msg, "Connection not found:") ||
		strings.Contains(msg, "Default connection not found") ||
		strings.Contains(msg, "Sequence not found:")
}

// NamedArgumentStubs returns the upper-case names of the stubs used since
// mark when IsApproximationError accepts err only because a stub cannot
// declare argument names: err is a signature mismatch on one of them, at a
// call that names its arguments. GoogleSQL stops at that error, so the rest
// of the statement is unchecked; sqlir.RetryWithoutStubNames analyzes it
// again with those names blanked.
func (c *Catalog) NamedArgumentStubs(mark AnalysisMark, err error, ctx func() ApproximationContext) ([]string, bool) {
	if err == nil || c == nil || c.state == nil {
		return nil, false
	}

	stubs := c.stubsSince(mark)

	fn, ok := noMatchingSignatureFunction(err.Error())
	if !ok || !slices.Contains(stubs, fn) || !ctx().ErrorAtNamedArgumentCall {
		return nil, false
	}

	return stubs, true
}

func tvfsExplainName(tvfs []tvfProfile, name string, ctx func() ApproximationContext) bool {
	forwards := false
	for _, p := range tvfs {
		if p.open {
			return true
		}

		forwards = forwards || p.forwardsInput
	}

	lower := strings.ToLower(name)
	for _, p := range tvfs {
		if slices.Contains(p.columns, lower) {
			return true
		}

		for _, prefix := range p.prefixes {
			if strings.HasPrefix(lower, prefix) {
				return true
			}
		}
	}

	if !forwards {
		return false
	}

	in := ctx()
	if !in.InputsKnown {
		return true
	}

	return slices.Contains(in.InputColumns, lower)
}

// unknownNameInError extracts the name from GoogleSQL's unknown-column and
// unknown-field messages: "Unrecognized name: X" and "Name X not found inside
// Y".
func unknownNameInError(msg string) (string, bool) {
	if _, rest, ok := strings.Cut(msg, "Unrecognized name: "); ok {
		return leadingName(rest), true
	}

	if _, rest, ok := strings.Cut(msg, "Name "); ok && strings.Contains(rest, " not found inside ") {
		return leadingName(rest), true
	}

	return "", false
}

func leadingName(s string) string {
	if quoted, ok := strings.CutPrefix(s, "`"); ok {
		name, _, _ := strings.Cut(quoted, "`")

		return name
	}

	end := strings.IndexFunc(s, func(r rune) bool {
		return r != '_' && (r < '0' || r > '9') && (r < 'a' || r > 'z') && (r < 'A' || r > 'Z')
	})
	if end < 0 {
		return s
	}

	return s[:end]
}

// bodySelectNames returns the output column names of a table function body:
// the names of its first top-level SELECT list, or nil when they cannot be
// read from the text, as with SELECT * or a pipe query. Items without a name
// cannot be referenced, so they are skipped.
func bodySelectNames(code string) []string {
	if syntax.CheckSourceSize(len(code)) != nil {
		return nil
	}
	toks, _ := syntax.ScanWithFlags(code)

	var sig []syntax.Token
	for _, t := range toks {
		if !t.IsTrivia() {
			sig = append(sig, t)
		}
	}

	items, ok := topSelectItems(code, sig)
	if !ok {
		return nil
	}

	var names []string
	for _, item := range items {
		n, ok := selectItemName(code, item)
		if !ok {
			return nil
		}

		if n != "" {
			names = append(names, strings.ToLower(n))
		}
	}

	return names
}

// topSelectItems splits the first top-level SELECT list of sig into items.
// ok is false for a pipe query, SELECT AS STRUCT or VALUE, or no SELECT.
func topSelectItems(code string, sig []syntax.Token) ([][]syntax.Token, bool) {
	start, ok := selectListStart(code, sig)
	if !ok {
		return nil, false
	}

	var (
		items [][]syntax.Token
		cur   []syntax.Token
	)

	depth := 0
	for i := start; i < len(sig); i++ {
		w := strings.ToUpper(sig[i].Text(code))
		if depth == 0 && slices.Contains(selectListEnd, w) {
			break
		}

		switch {
		case w == "(" || w == "[":
			depth++
		case w == ")" || w == "]":
			depth--
		case depth == 0 && w == ",":
			items, cur = append(items, cur), nil

			continue
		}

		cur = append(cur, sig[i])
	}

	return append(items, cur), true
}

// selectListStart returns the index of the first item of the first
// top-level SELECT list, past DISTINCT or ALL.
func selectListStart(code string, sig []syntax.Token) (int, bool) {
	word := func(i int) string { return strings.ToUpper(sig[i].Text(code)) }

	start, depth := -1, 0
	for i := range sig {
		switch word(i) {
		case "|>":
			// Later pipe operators can change the columns of a pipe query.
			return 0, false
		case "(", "[":
			depth++
		case ")", "]":
			depth--
		case "SELECT":
			if depth == 0 && start < 0 {
				start = i + 1
			}
		}
	}

	if start < 0 {
		return 0, false
	}

	for start < len(sig) && (word(start) == "DISTINCT" || word(start) == "ALL") {
		start++
	}

	return start, start >= len(sig) || word(start) != "AS"
}

// selectListEnd lists the keywords that end a SELECT list at its own level.
var selectListEnd = []string{"FROM", "WHERE", "GROUP", "UNION", "INTERSECT", "EXCEPT", "LIMIT", "ORDER"}

// selectItemName returns the name of one SELECT item: its alias, or the last
// part of a plain column path. An expression without an alias has no name.
// ok is false for a star, whose columns the text does not show.
func selectItemName(code string, item []syntax.Token) (string, bool) {
	if len(item) == 0 {
		return "", true
	}

	text := func(i int) string { return item[i].Text(code) }
	isName := func(i int) bool {
		return item[i].Kind == syntax.TokenIdent || item[i].Kind == syntax.TokenBacktickIdent
	}
	unquote := func(i int) string { return strings.Trim(text(i), "`") }

	for i := range item {
		if text(i) == "*" && (i == 0 || text(i-1) == ".") {
			return "", false
		}
	}

	last := len(item) - 1
	switch {
	case last >= 1 && isName(last) && strings.EqualFold(text(last-1), "AS"):
		return unquote(last), true
	case last >= 1 && isName(last) && text(last-1) != ".":
		// An implicit alias after an expression.
		return unquote(last), true
	}

	for i := range item {
		if (i%2 == 0 && !isName(i)) || (i%2 == 1 && text(i) != ".") {
			return "", true
		}
	}

	if len(item)%2 == 0 {
		return "", true
	}

	return unquote(last), true
}

// TableColumns returns the top-level columns of the table that path names,
// from the script overlay or the store's caches, without waiting on the
// network. ok is false when the table is unknown.
func (c *Catalog) TableColumns(path []string) ([]ColumnMeta, bool) {
	if c == nil || c.state == nil {
		return nil, false
	}

	st := c.state
	parts := normalizePathParts(path)

	var meta *TableMeta
	if entry, ok := st.overlay.lookup(parts, st.store.DefaultProject(), st.store.DefaultDataset()); ok {
		meta = entry.meta
	} else if m, ok := st.store.BorrowTable(normalizeTableParts(parts, st.store.DefaultProject(), st.store.DefaultDataset())); ok {
		meta = m
	}

	if meta == nil {
		return nil, false
	}

	return meta.Schema, true
}

// TableColumnNames returns the lower-case names of TableColumns.
func (c *Catalog) TableColumnNames(path []string) ([]string, bool) {
	cols, ok := c.TableColumns(path)
	if !ok {
		return nil, false
	}

	out := make([]string, len(cols))
	for i, col := range cols {
		out[i] = strings.ToLower(col.Name)
	}

	return out, true
}

// QueryColumns analyzes sql, a query, with this catalog and returns its
// output columns, or false when it does not analyze on its own or yields a
// value table. Analyze a statement's table-valued function arguments with
// it before taking the statement's Mark, so the misses it records stay out
// of that statement's.
func (c *Catalog) QueryColumns(sql string, opts *googlesql.AnalyzerOptions, tf *googlesql.TypeFactory) ([]ColumnMeta, bool) {
	if c == nil || c.state == nil {
		return nil, false
	}

	out, err := googlesql.AnalyzeStatement(sql, opts, c.GoogleSQLCatalog(), tf)
	if err != nil || out == nil {
		return nil, false
	}

	rs, err := out.ResolvedStatement()
	if err != nil {
		return nil, false
	}

	q, ok := rs.(*googlesql.ResolvedQueryStmt)
	if !ok || q == nil {
		return nil, false
	}

	if vt, vtErr := q.IsValueTable(); vtErr != nil || vt {
		return nil, false
	}

	cols, err := q.OutputColumnList()
	if err != nil {
		return nil, false
	}

	metas := make([]ColumnMeta, 0, len(cols))
	for _, oc := range cols {
		name, _ := oc.Name()
		col, colErr := oc.Column()
		if colErr != nil || col == nil {
			return nil, false
		}

		typ, typErr := col.Type()
		if typErr != nil {
			return nil, false
		}

		metas = append(metas, googlesqlTypeToColumnMeta(name, typ))
	}

	return metas, true
}

// SetTVFInputs records, for the statement about to be analyzed, the columns
// of the TABLE arguments of the table-valued functions it calls, keyed by
// upper-case function name. A stub that passes its input through, such as
// ML.PREDICT, then returns those columns with their types ahead of its own,
// so a valid reference to an input column resolves and a misspelled one is
// reported. Calls with the same name share the union of their inputs. Pass
// nil once the statement is analyzed.
func (c *Catalog) SetTVFInputs(inputs map[string][]ColumnMeta) {
	if c == nil || c.state == nil {
		return
	}

	c.state.mu.Lock()
	c.state.tvfInputs = inputs
	c.state.mu.Unlock()
}

// builtinTVFColumns returns the stub output schema of a built-in
// table-valued function: the recorded input columns, for one that forwards
// its input, ahead of the columns it adds.
func (c *catalogState) builtinTVFColumns(upperName string) []ColumnMeta {
	stub := stubTVFOutputColumns(upperName)
	if !builtinTVFProfile(upperName).forwardsInput {
		return stub
	}

	c.mu.Lock()
	inputs := c.tvfInputs[upperName]
	c.mu.Unlock()

	if len(inputs) == 0 {
		return stub
	}

	out := append([]ColumnMeta(nil), inputs...)
	if upperName == "ML.PREDICT" {
		// The stub's generic columns are not ML.PREDICT's; its own columns
		// depend on the model and are matched by prefix instead.
		return out
	}

	seen := make(map[string]bool, len(out))
	for _, col := range out {
		seen[strings.ToLower(col.Name)] = true
	}

	for _, col := range stub {
		if !seen[strings.ToLower(col.Name)] {
			out = append(out, col)
		}
	}

	return out
}

// systemProcedure describes a BigQuery system procedure by its arguments:
// the catalog declares the required ones, as ANY, and optional ones cannot
// be declared through go-googlesql.
type systemProcedure struct {
	required int
	optional bool
}

// systemProcedures lists BigQuery's system procedures, by upper-case name
// (https://cloud.google.com/bigquery/docs/reference/system-procedures).
var systemProcedures = map[string]systemProcedure{
	"BQ.ABORT_SESSION":                   {required: 0, optional: true},
	"BQ.JOBS.CANCEL":                     {required: 1},
	"BQ.CANCEL_INDEX_ALTERATION":         {required: 2},
	"BQ.REFRESH_EXTERNAL_METADATA_CACHE": {required: 1, optional: true},
	"BQ.REFRESH_MATERIALIZED_VIEW":       {required: 1},
	"BQ.SHOW_GRAPH_EXPAND_SCHEMA":        {required: 2},
}

// systemProcedureOptionalArgError reports a signature mismatch on a system
// procedure with an optional argument, which the declared signature omits:
// a call with at most one argument more than the required ones. A call with
// more stays reported.
func systemProcedureOptionalArgError(msg string) bool {
	_, rest, ok := strings.Cut(msg, "No matching signature for procedure ")
	if !ok {
		return false
	}

	sp, known := systemProcedures[strings.ToUpper(leadingPath(rest))]
	if !known || !sp.optional {
		return false
	}

	n, ok := argumentTypeCount(rest)

	return ok && n <= sp.required+1
}

// argumentTypeCount counts the types in GoogleSQL's "for argument types: A,
// B. Supported signature" text, splitting at commas outside <> and ().
func argumentTypeCount(msg string) (int, bool) {
	_, list, ok := strings.Cut(msg, "for argument types: ")
	if !ok {
		return 0, false
	}

	list, _, ok = strings.Cut(list, ". Supported signature")
	if !ok || strings.TrimSpace(list) == "" {
		return 0, false
	}

	n, depth := 1, 0
	for _, r := range list {
		switch r {
		case '<', '(':
			depth++
		case '>', ')':
			depth--
		case ',':
			if depth == 0 {
				n++
			}
		}
	}

	return n, true
}

// noMatchingSignatureFunction extracts the upper-case function name from a
// GoogleSQL signature mismatch on a function or table-valued function, as in
// "No matching signature for function BigQuery:AI.GENERATE" or "No matching
// signature for table valued function : ML.EVALUATE".
func noMatchingSignatureFunction(msg string) (string, bool) {
	for _, lead := range []string{"No matching signature for function ", "No matching signature for table valued function "} {
		if _, rest, ok := strings.Cut(msg, lead); ok {
			rest = strings.TrimLeft(rest, ": ")
			// A function name may carry its group, as in BigQuery:AI.GENERATE.
			if group := leadingPath(rest); group != "" && strings.HasPrefix(rest[len(group):], ":") {
				rest = rest[len(group)+1:]
			}

			if name := leadingPath(rest); name != "" {
				return strings.ToUpper(name), true
			}
		}
	}

	return "", false
}

// leadingPath returns the dotted name at the start of s, without a trailing
// sentence period.
func leadingPath(s string) string {
	end := strings.IndexFunc(s, func(r rune) bool {
		return r != '_' && r != '.' && (r < '0' || r > '9') && (r < 'a' || r > 'z') && (r < 'A' || r > 'Z')
	})
	if end >= 0 {
		s = s[:end]
	}

	return strings.TrimRight(s, ".")
}
