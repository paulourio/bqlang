package catalog

import (
	"slices"
	"strings"
	"sync"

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
		// Input columns, then predicted_<label> and its _probs struct.
		return tvfProfile{forwardsInput: true, prefixes: []string{"predicted_"}}
	case "ML.GENERATE_TEXT":
		return tvfProfile{forwardsInput: true, columns: names(), prefixes: []string{"ml_generate_text_"}}
	case "ML.FORECAST":
		return tvfProfile{columns: names()}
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
}

// Mark returns the mark to pass to IsApproximationError after analyzing one
// statement with this catalog.
func (c *Catalog) Mark() AnalysisMark {
	if c == nil || c.state == nil {
		return AnalysisMark{}
	}

	a := &c.state.approx
	a.mu.Lock()
	defer a.mu.Unlock()

	return AnalysisMark{tvfs: len(a.tvfs), opaque: len(a.opaque)}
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

	if tvfs := c.tvfsSince(mark); len(tvfs) > 0 && unknownColumn {
		return tvfsExplainName(tvfs, name, ctx)
	}

	if len(c.OpaqueFunctionsSince(mark)) > 0 && !unknownColumn && !strings.Contains(strings.ToLower(msg), "not found: ") {
		return ctx().ErrorBesideOpaqueCall
	}

	return false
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
	} else if m, ok := st.store.GetTable(normalizeTableParts(parts, st.store.DefaultProject(), st.store.DefaultDataset())); ok {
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
