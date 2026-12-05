package sqlir

import (
	"slices"
	"strings"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/syntax"
)

// ApproximationContext describes the statement a in which analysis failed
// with an error at errLine:errCol (GoogleSQL's 1-based position in stmtSQL),
// for catalog.Catalog.IsApproximationError. opaque lists the name paths of
// the opaque script functions the statement called, columns resolves a
// table path to its column names, and queryArgs holds the columns of the
// query arguments that analyzed on their own.
func ApproximationContext(
	a *FlatAST,
	stmtSQL string,
	errLine, errCol int,
	opaque [][]string,
	columns func(path []string) ([]string, bool),
	queryArgs QueryArgColumns,
) catalog.ApproximationContext {
	out := catalog.ApproximationContext{InputsKnown: true}
	if a == nil {
		// Without an AST nothing narrows the approximation.
		return catalog.ApproximationContext{ErrorBesideOpaqueCall: true}
	}

	for i := range a.Nodes {
		if a.Kind(uint32(i)) == googlesql.ASTNodeKindAstTvf {
			out.InputColumns, out.InputsKnown = tvfInputColumns(a, uint32(i), columns, queryArgs, out.InputColumns, out.InputsKnown)
		}
	}

	if len(opaque) > 0 {
		out.ErrorBesideOpaqueCall = errorBesideOpaqueCall(a, stmtSQL, errLine, errCol, opaque)
	}

	if errLine > 0 && a.HasKind(googlesql.ASTNodeKindAstNamedArgument) {
		off := syntax.NewLineIndex(stmtSQL).ByteOffsetFromGoogleSQL(errLine, errCol)
		out.ErrorAtNamedArgumentCall = callPassesNamedArguments(a, enclosingCall(a, deepestNodeAt(a, off)))
	}

	return out
}

// CallArgumentCount returns the number of arguments of a CALL statement,
// or -1 for any other statement.
func CallArgumentCount(a *FlatAST) int {
	if a == nil || len(a.Nodes) == 0 || a.Kind(0) != googlesql.ASTNodeKindAstCallStatement {
		return -1
	}

	n := 0
	for c := a.Nodes[0].FirstChild; c != InvalidNode; c = a.Nodes[c].NextSibling {
		if a.Kind(c) == googlesql.ASTNodeKindAstTvfArgument {
			n++
		}
	}

	return n
}

// RetryWithoutStubNames returns the error that analyzing the statement a
// gives once the names of its named arguments to stubs are blanked, when
// cat accepts err only because of those names (Catalog.NamedArgumentStubs):
// stubs take any positional arguments, so a remaining error lies elsewhere
// in the statement and is real unless the catalog can explain it. The
// blanks keep every offset, so the error's position holds in a.SQL.
// Otherwise, and when the retry finds nothing, it returns err.
func RetryWithoutStubNames(
	cat *catalog.Catalog,
	mark catalog.AnalysisMark,
	err error,
	a *FlatAST,
	opts *googlesql.AnalyzerOptions,
	tf *googlesql.TypeFactory,
	ctx func(error) catalog.ApproximationContext,
) error {
	stubs, ok := cat.NamedArgumentStubs(mark, err, func() catalog.ApproximationContext { return ctx(err) })
	if !ok {
		return err
	}

	blanked, changed := BlankStubNamedArguments(a, stubs)
	if !changed {
		return err
	}

	_, retryErr := googlesql.AnalyzeStatement(blanked, opts, cat.GoogleSQLCatalog(), tf)
	if retryErr == nil || cat.IsApproximationError(mark, retryErr, func() catalog.ApproximationContext { return ctx(retryErr) }) {
		return err
	}

	return retryErr
}

// BlankStubNamedArguments returns a.SQL with "name =>" replaced by spaces
// in every named argument of a call to one of stubs, upper-case names, and
// whether it blanked any.
func BlankStubNamedArguments(a *FlatAST, stubs []string) (string, bool) {
	if a == nil || !a.HasKind(googlesql.ASTNodeKindAstNamedArgument) {
		return "", false
	}

	sql := []byte(a.SQL)
	changed := false

	for i := range a.Nodes {
		id := uint32(i)
		if a.Kind(id) != googlesql.ASTNodeKindAstNamedArgument {
			continue
		}

		name := a.Nodes[id].FirstChild
		if name == InvalidNode || a.Nodes[name].NextSibling == InvalidNode {
			continue
		}

		if !slices.Contains(stubs, callName(a, enclosingCall(a, a.Nodes[id].Parent))) {
			continue
		}

		val := a.Nodes[name].NextSibling
		blankEnd := a.Nodes[val].Start
		if arrowEnd, ok := namedArgArrowEnd(a, a.Nodes[name].End, blankEnd); ok {
			blankEnd = arrowEnd
		}

		for j := a.Nodes[id].Start; j < blankEnd && int(j) < len(sql); j++ {
			if sql[j] != '\n' {
				sql[j] = ' '
			}
		}

		changed = true
	}

	return string(sql), changed
}

// namedArgArrowEnd returns the byte offset immediately after the "=>" token
// between nameEnd and valStart so parenthesized values like `horizon => (10)`
// keep their opening parenthesis intact when blanking the argument name.
func namedArgArrowEnd(a *FlatAST, nameEnd, valStart uint32) (uint32, bool) {
	start, end := int(nameEnd), int(valStart)
	if start >= end || end > len(a.SQL) {
		return 0, false
	}

	if len(a.Tokens) > 0 {
		if _, idx, ok := syntax.TokenAt(a.Tokens, start); ok {
			for i := idx; i < len(a.Tokens) && int(a.Tokens[i].Start) < end; i++ {
				tok := a.Tokens[i]
				if tok.Mode != syntax.ModeSQL || tok.IsTrivia() {
					continue
				}
				if tok.Text(a.SQL) == "=>" {
					return intToUint32(int(tok.End)), true
				}
			}
		}
	}

	if idx := strings.Index(a.SQL[start:end], "=>"); idx >= 0 {
		return intToUint32(start + idx + 2), true
	}

	return 0, false
}

// callName returns the upper-case name of the function or table-valued
// function call id, or "".
func callName(a *FlatAST, call uint32) string {
	if call == InvalidNode {
		return ""
	}

	name := a.Nodes[call].FirstChild
	if name == InvalidNode || a.Kind(name) != googlesql.ASTNodeKindAstPathExpression {
		return ""
	}

	return strings.ToUpper(strings.Join(a.PathParts(name), "."))
}

// enclosingCall returns the innermost function or table-valued function
// call that contains id.
func enclosingCall(a *FlatAST, id uint32) uint32 {
	for cur := id; cur != InvalidNode; cur = a.Nodes[cur].Parent {
		if k := a.Kind(cur); k == googlesql.ASTNodeKindAstFunctionCall || k == googlesql.ASTNodeKindAstTvf {
			return cur
		}
	}

	return InvalidNode
}

// callPassesNamedArguments reports that the call passes an argument by name,
// directly or, for a table-valued function, inside a TVF argument.
func callPassesNamedArguments(a *FlatAST, call uint32) bool {
	if call == InvalidNode {
		return false
	}

	for arg := a.Nodes[call].FirstChild; arg != InvalidNode; arg = a.Nodes[arg].NextSibling {
		switch a.Kind(arg) {
		case googlesql.ASTNodeKindAstNamedArgument:
			return true
		case googlesql.ASTNodeKindAstTvfArgument:
			if c := a.Nodes[arg].FirstChild; c != InvalidNode && a.Kind(c) == googlesql.ASTNodeKindAstNamedArgument {
				return true
			}
		default:
		}
	}

	return false
}

// tvfInputColumns adds the columns of the table arguments of the TVF call id.
// A query argument, whose columns the AST alone does not show, or a table the
// catalog does not know, makes the inputs unknown.
func tvfInputColumns(a *FlatAST, id uint32, columns func([]string) ([]string, bool), queryArgs QueryArgColumns, acc []string, known bool) ([]string, bool) {
	for arg := a.Nodes[id].FirstChild; arg != InvalidNode; arg = a.Nodes[arg].NextSibling {
		if a.Kind(arg) != googlesql.ASTNodeKindAstTvfArgument || a.Nodes[arg].FirstChild == InvalidNode {
			continue
		}

		cols, ok := tvfArgColumns(a, a.Nodes[arg].FirstChild, columns, queryArgs)
		acc = append(acc, cols...)
		known = known && ok
	}

	return acc, known
}

// tvfArgColumns returns the lower-case columns of one TVF argument c, and
// whether they are known: a TABLE argument's from columns, a query
// argument's from queryArgs. An argument holding a query that did not
// analyze makes the input unknown.
func tvfArgColumns(a *FlatAST, c uint32, columns func([]string) ([]string, bool), queryArgs QueryArgColumns) ([]string, bool) {
	switch a.Kind(c) {
	case googlesql.ASTNodeKindAstTableClause:
		path := a.Nodes[c].FirstChild
		if path == InvalidNode || a.Kind(path) != googlesql.ASTNodeKindAstPathExpression {
			return nil, false
		}

		return columns(a.PathParts(path))
	case googlesql.ASTNodeKindAstQuery, googlesql.ASTNodeKindAstExpressionSubquery:
		metas, ok := queryArgs[c]

		names := make([]string, len(metas))
		for i, col := range metas {
			names[i] = strings.ToLower(col.Name)
		}

		return names, ok
	default:
		return nil, !a.HasKind(googlesql.ASTNodeKindAstQuery) || !subtreeHasKind(a, c, googlesql.ASTNodeKindAstQuery)
	}
}

// opaqueClauseKinds are the clauses whose result an opaque call's placeholder
// type can make ill-typed: an error elsewhere has another cause.
var opaqueClauseKinds = map[googlesql.ASTNodeKind]bool{
	googlesql.ASTNodeKindAstSelectColumn:         true,
	googlesql.ASTNodeKindAstWhereClause:          true,
	googlesql.ASTNodeKindAstHaving:               true,
	googlesql.ASTNodeKindAstQualify:              true,
	googlesql.ASTNodeKindAstOnClause:             true,
	googlesql.ASTNodeKindAstGroupingItem:         true,
	googlesql.ASTNodeKindAstOrderingExpression:   true,
	googlesql.ASTNodeKindAstUpdateItem:           true,
	googlesql.ASTNodeKindAstWhenThenClause:       true,
	googlesql.ASTNodeKindAstSetOperation:         true,
	googlesql.ASTNodeKindAstInsertValuesRow:      true,
	googlesql.ASTNodeKindAstAssignmentFromStruct: true,
}

func errorBesideOpaqueCall(a *FlatAST, stmtSQL string, errLine, errCol int, opaque [][]string) bool {
	if errLine <= 0 {
		// An error without a position cannot be placed: keep dropping it.
		return true
	}

	off := syntax.NewLineIndex(stmtSQL).ByteOffsetFromGoogleSQL(errLine, errCol)
	clause := enclosingClause(a, deepestNodeAt(a, off))

	for i := range a.Nodes {
		id := uint32(i)
		if a.Kind(id) != googlesql.ASTNodeKindAstFunctionCall || !callsOpaque(a, id, opaque) {
			continue
		}

		if clause == InvalidNode || clause == id || a.Contains(clause, id) {
			return true
		}
	}

	return false
}

func callsOpaque(a *FlatAST, call uint32, opaque [][]string) bool {
	name := a.Nodes[call].FirstChild
	if name == InvalidNode || a.Kind(name) != googlesql.ASTNodeKindAstPathExpression {
		return false
	}

	got := strings.ToLower(strings.Join(a.PathParts(name), "."))
	for _, p := range opaque {
		if strings.ToLower(strings.Join(p, ".")) == got {
			return true
		}
	}

	return false
}

// deepestNodeAt returns the innermost node whose span holds off.
func deepestNodeAt(a *FlatAST, off int) uint32 {
	best := InvalidNode
	for i := range a.Nodes {
		n := a.Nodes[i]
		if int(n.Start) <= off && off < int(n.End) && n.End > n.Start {
			if best == InvalidNode || n.End-n.Start <= a.Nodes[best].End-a.Nodes[best].Start {
				best = uint32(i)
			}
		}
	}

	return best
}

// enclosingClause returns the nearest ancestor of id, or id itself, that is
// one of opaqueClauseKinds, or InvalidNode at statement level.
func enclosingClause(a *FlatAST, id uint32) uint32 {
	for cur := id; cur != InvalidNode; cur = a.Nodes[cur].Parent {
		if opaqueClauseKinds[a.Kind(cur)] {
			return cur
		}
	}

	return InvalidNode
}

func subtreeHasKind(a *FlatAST, root uint32, kind googlesql.ASTNodeKind) bool {
	for i := range a.Nodes {
		id := uint32(i)
		if a.Kind(id) == kind && (id == root || a.Contains(root, id)) {
			return true
		}
	}

	return false
}

// TVFTableInputs returns, keyed by upper-case function name, the columns of
// the TABLE arguments that the statement passes to table-valued functions,
// for catalog.Catalog.SetTVFInputs. Arguments the catalog does not know are
// left out.
func TVFTableInputs(a *FlatAST, columns func(path []string) ([]catalog.ColumnMeta, bool), queryArgs QueryArgColumns) map[string][]catalog.ColumnMeta {
	if a == nil || !a.HasKind(googlesql.ASTNodeKindAstTvf) {
		return nil
	}

	var out map[string][]catalog.ColumnMeta

	for i := range a.Nodes {
		id := uint32(i)
		name := a.Nodes[id].FirstChild
		if a.Kind(id) != googlesql.ASTNodeKindAstTvf || name == InvalidNode || a.Kind(name) != googlesql.ASTNodeKindAstPathExpression {
			continue
		}

		key := strings.ToUpper(strings.Join(a.PathParts(name), "."))
		add := func(cols []catalog.ColumnMeta) {
			if out == nil {
				out = make(map[string][]catalog.ColumnMeta)
			}

			out[key] = appendNewColumns(out[key], cols)
		}

		for _, path := range tvfTableArgPaths(a, id) {
			if cols, ok := columns(path); ok {
				add(cols)
			}
		}

		for _, q := range tvfQueryArgNodes(a, id) {
			if cols, ok := queryArgs[q]; ok {
				add(cols)
			}
		}
	}

	return out
}

// TVFTableArgPaths returns the table paths of the TABLE arguments of every
// table-valued function call in a, such as the users of
// ML.PREDICT(MODEL m, TABLE users), which the scope index does not list
// among the statement's table references.
func TVFTableArgPaths(a *FlatAST) [][]string {
	if a == nil || !a.HasKind(googlesql.ASTNodeKindAstTvf) {
		return nil
	}

	var out [][]string

	for i := range a.Nodes {
		if a.Kind(uint32(i)) == googlesql.ASTNodeKindAstTvf {
			out = append(out, tvfTableArgPaths(a, uint32(i))...)
		}
	}

	return out
}

// tvfTableArgPaths returns the table paths of the TABLE arguments of the TVF
// call id.
func tvfTableArgPaths(a *FlatAST, id uint32) [][]string {
	var out [][]string

	for arg := a.Nodes[id].FirstChild; arg != InvalidNode; arg = a.Nodes[arg].NextSibling {
		if a.Kind(arg) != googlesql.ASTNodeKindAstTvfArgument {
			continue
		}

		clause := a.ChildByKind(arg, googlesql.ASTNodeKindAstTableClause)
		if clause == InvalidNode {
			if named := a.ChildByKind(arg, googlesql.ASTNodeKindAstNamedArgument); named != InvalidNode {
				clause = a.ChildByKind(named, googlesql.ASTNodeKindAstTableClause)
			}
		}

		if clause == InvalidNode {
			continue
		}

		if path := a.ChildByKind(clause, googlesql.ASTNodeKindAstPathExpression); path != InvalidNode {
			out = append(out, a.PathParts(path))
		}
	}

	return out
}

// QueryArgColumns maps the query node of a table-valued function's query
// argument to the columns that query outputs, for the arguments that
// analyzed on their own (see TVFQueryArgs).
type QueryArgColumns map[uint32][]catalog.ColumnMeta

// TVFQueryArg is a query passed to a table-valued function, as a statement
// that analyzes it on its own.
type TVFQueryArg struct {
	// Node is the argument's query node.
	Node uint32
	// SQL is the query, after the WITH entries of the statement that end
	// before the call, which it may read; BigQuery allows WITH only on the
	// outermost query, so there is at most one clause.
	SQL string
}

// TVFQueryArgs returns the query arguments of the table-valued function
// calls in a, such as the (SELECT ...) of ML.PREDICT(MODEL m, (SELECT ...)).
func TVFQueryArgs(a *FlatAST) []TVFQueryArg {
	if a == nil || !a.HasKind(googlesql.ASTNodeKindAstTvf) {
		return nil
	}

	var out []TVFQueryArg

	for i := range a.Nodes {
		id := uint32(i)
		if a.Kind(id) != googlesql.ASTNodeKindAstTvf {
			continue
		}

		for _, q := range tvfQueryArgNodes(a, id) {
			out = append(out, TVFQueryArg{Node: q, SQL: withEntriesBefore(a, id) + a.Text(q)})
		}
	}

	return out
}

// AnalyzeTVFQueryArgs returns the columns of each query argument in a that
// columns, which analyzes one TVFQueryArg.SQL, can resolve.
func AnalyzeTVFQueryArgs(a *FlatAST, columns func(sql string) ([]catalog.ColumnMeta, bool)) QueryArgColumns {
	var out QueryArgColumns

	for _, q := range TVFQueryArgs(a) {
		cols, ok := columns(q.SQL)
		if !ok {
			continue
		}

		if out == nil {
			out = make(QueryArgColumns)
		}

		out[q.Node] = cols
	}

	return out
}

// TVFCall is one table-valued function call, as TVFOutputs passes it.
type TVFCall = catalog.TVFCall

// TVFOutputs returns, by catalog.TVFOutputKey, the output schema of each
// table-valued function in a that output can compute exactly for every one
// of its calls, such as a script function's body or ML.PREDICT on a known
// model. A call's input comes from a TABLE argument, through columns, or
// from a query argument, through queryArgs. A function with a call whose
// input is unknown, or whose calls yield different schemas, is left out,
// since the catalog looks it up by name.
func TVFOutputs(
	a *FlatAST,
	columns func(path []string) ([]catalog.ColumnMeta, bool),
	queryArgs QueryArgColumns,
	output func(call TVFCall) ([]catalog.ColumnMeta, bool),
) map[string][]catalog.ColumnMeta {
	if a == nil || !a.HasKind(googlesql.ASTNodeKindAstTvf) {
		return nil
	}

	out := make(map[string][]catalog.ColumnMeta)
	dropped := make(map[string]bool)

	for i := range a.Nodes {
		id := uint32(i)
		name := a.Nodes[id].FirstChild
		if a.Kind(id) != googlesql.ASTNodeKindAstTvf || name == InvalidNode || a.Kind(name) != googlesql.ASTNodeKindAstPathExpression {
			continue
		}

		call := TVFCall{Path: a.PathParts(name), Model: tvfModelPath(a, id)}
		call.Settings, call.SettingsOpaque = tvfSettings(a, id)
		key := catalog.TVFOutputKey(call.Path)
		if dropped[key] {
			continue
		}

		var (
			cols  []catalog.ColumnMeta
			known bool
		)

		call.Input, known = firstRelationInput(a, id, columns, queryArgs)

		ok := known
		if ok {
			cols, ok = output(call)
		}

		if prev, seen := out[key]; !ok || (seen && !sameColumns(prev, cols)) {
			dropped[key] = true
			delete(out, key)

			continue
		}

		out[key] = cols
	}

	if len(out) == 0 {
		return nil
	}

	return out
}

// PredictModelPaths returns the MODEL paths of the ML.PREDICT calls in a,
// whose output is exact once the catalog has the model.
func PredictModelPaths(a *FlatAST) [][]string {
	if a == nil || !a.HasKind(googlesql.ASTNodeKindAstTvf) {
		return nil
	}

	var out [][]string

	for i := range a.Nodes {
		id := uint32(i)
		if a.Kind(id) != googlesql.ASTNodeKindAstTvf || callName(a, id) != "ML.PREDICT" {
			continue
		}

		if path := tvfModelPath(a, id); path != nil {
			out = append(out, path)
		}
	}

	return out
}

// tvfModelPath returns the path of the MODEL argument of the TVF call id,
// or nil.
func tvfModelPath(a *FlatAST, id uint32) []string {
	for arg := a.Nodes[id].FirstChild; arg != InvalidNode; arg = a.Nodes[arg].NextSibling {
		c := a.Nodes[arg].FirstChild
		if a.Kind(arg) != googlesql.ASTNodeKindAstTvfArgument || c == InvalidNode || a.Kind(c) != googlesql.ASTNodeKindAstModelClause {
			continue
		}

		if path := a.Nodes[c].FirstChild; path != InvalidNode && a.Kind(path) == googlesql.ASTNodeKindAstPathExpression {
			return a.PathParts(path)
		}
	}

	return nil
}

// tvfSettings returns the fields of the STRUCT(value AS name, ...)
// arguments of the TVF call id, by lower-case name, as the source text of
// each value, such as ML.PREDICT's STRUCT(TRUE AS keep_original_columns).
// opaque reports an argument besides the MODEL and the first relation that
// is not such a STRUCT, whose settings the text does not show.
func tvfSettings(a *FlatAST, id uint32) (settings map[string]string, opaque bool) {
	relation := false

	for arg := a.Nodes[id].FirstChild; arg != InvalidNode; arg = a.Nodes[arg].NextSibling {
		c := a.Nodes[arg].FirstChild
		if a.Kind(arg) != googlesql.ASTNodeKindAstTvfArgument || c == InvalidNode {
			continue
		}

		switch a.Kind(c) {
		case googlesql.ASTNodeKindAstModelClause:
			continue
		case googlesql.ASTNodeKindAstTableClause, googlesql.ASTNodeKindAstQuery, googlesql.ASTNodeKindAstExpressionSubquery:
			if !relation {
				relation = true

				continue
			}
		case googlesql.ASTNodeKindAstStructConstructorWithKeyword:
			if structSettings(a, c, &settings) {
				continue
			}
		default:
		}

		opaque = true
	}

	return settings, opaque
}

// structSettings adds the fields of the STRUCT constructor id to *settings
// and reports whether each field has a name and no field repeats one.
func structSettings(a *FlatAST, id uint32, settings *map[string]string) bool {
	for field := range a.Children(id) {
		if a.Kind(field) != googlesql.ASTNodeKindAstStructConstructorArg {
			// A STRUCT<...> type ahead of the fields.
			return false
		}

		value, alias := a.Nodes[field].FirstChild, a.ChildByKind(field, googlesql.ASTNodeKindAstAlias)
		if value == InvalidNode || alias == InvalidNode {
			return false
		}

		ident := a.Nodes[alias].FirstChild
		if ident == InvalidNode {
			return false
		}

		name := strings.ToLower(a.pathPart(ident))
		if *settings == nil {
			*settings = make(map[string]string)
		}

		if _, dup := (*settings)[name]; dup {
			return false
		}

		(*settings)[name] = a.Text(value)
	}

	return true
}

// firstRelationInput returns the columns of the first TABLE or query
// argument of the TVF call id, and whether they are known.
func firstRelationInput(a *FlatAST, id uint32, columns func([]string) ([]catalog.ColumnMeta, bool), queryArgs QueryArgColumns) ([]catalog.ColumnMeta, bool) {
	for arg := a.Nodes[id].FirstChild; arg != InvalidNode; arg = a.Nodes[arg].NextSibling {
		c := a.Nodes[arg].FirstChild
		if a.Kind(arg) != googlesql.ASTNodeKindAstTvfArgument || c == InvalidNode {
			continue
		}

		switch a.Kind(c) {
		case googlesql.ASTNodeKindAstTableClause:
			path := a.Nodes[c].FirstChild
			if path == InvalidNode || a.Kind(path) != googlesql.ASTNodeKindAstPathExpression {
				return nil, false
			}

			return columns(a.PathParts(path))
		case googlesql.ASTNodeKindAstQuery, googlesql.ASTNodeKindAstExpressionSubquery:
			cols, ok := queryArgs[c]

			return cols, ok
		default:
		}
	}

	return nil, false
}

func sameColumns(x, y []catalog.ColumnMeta) bool {
	return slices.EqualFunc(x, y, func(a, b catalog.ColumnMeta) bool {
		return strings.EqualFold(a.Name, b.Name) && strings.EqualFold(a.Type, b.Type) && a.Mode == b.Mode && sameColumns(a.Fields, b.Fields)
	})
}

// tvfQueryArgNodes returns the query nodes of the query arguments of the TVF
// call id.
func tvfQueryArgNodes(a *FlatAST, id uint32) []uint32 {
	var out []uint32

	for arg := a.Nodes[id].FirstChild; arg != InvalidNode; arg = a.Nodes[arg].NextSibling {
		c := a.Nodes[arg].FirstChild
		if a.Kind(arg) != googlesql.ASTNodeKindAstTvfArgument || c == InvalidNode {
			continue
		}

		if k := a.Kind(c); k == googlesql.ASTNodeKindAstQuery || k == googlesql.ASTNodeKindAstExpressionSubquery {
			out = append(out, c)
		}
	}

	return out
}

// withEntriesBefore returns "WITH <entries> " for the WITH clause entries in
// ancestor ASTQuery scopes enclosing nodeID that end before nodeID, or "".
func withEntriesBefore(a *FlatAST, nodeID uint32) string {
	if nodeID == InvalidNode || int(nodeID) >= len(a.Nodes) {
		return ""
	}

	off := a.Nodes[nodeID].Start
	ancestorQueries := enclosingQueryAncestors(a, nodeID)

	var (
		entries   []string
		recursive bool
	)

	for _, qid := range ancestorQueries {
		entries, recursive = appendQueryWithEntriesBefore(a, qid, off, entries, recursive)
	}

	if len(entries) == 0 {
		return ""
	}

	head := "WITH "
	if recursive {
		head = "WITH RECURSIVE "
	}

	return head + strings.Join(entries, ", ") + " "
}

func enclosingQueryAncestors(a *FlatAST, nodeID uint32) []uint32 {
	var ancestorQueries []uint32
	for p := a.Nodes[nodeID].Parent; p != InvalidNode; p = a.Nodes[p].Parent {
		if a.Kind(p) == googlesql.ASTNodeKindAstQuery {
			ancestorQueries = append(ancestorQueries, p)
		}
	}

	slices.Reverse(ancestorQueries)

	return ancestorQueries
}

func appendQueryWithEntriesBefore(a *FlatAST, qid, off uint32, entries []string, recursive bool) ([]string, bool) {
	for c := a.Nodes[qid].FirstChild; c != InvalidNode; c = a.Nodes[c].NextSibling {
		if a.Kind(c) != googlesql.ASTNodeKindAstWithClause {
			continue
		}

		if !recursive {
			recursive = (a.Nodes[c].Flags&FlagRecursive) != 0 ||
				strings.HasPrefix(strings.ToUpper(strings.Join(strings.Fields(a.Text(c)), " ")), "WITH RECURSIVE")
		}

		for e := a.Nodes[c].FirstChild; e != InvalidNode; e = a.Nodes[e].NextSibling {
			if a.Nodes[e].End <= off {
				entries = append(entries, a.Text(e))
			}
		}
	}

	return entries, recursive
}

func appendNewColumns(dst, add []catalog.ColumnMeta) []catalog.ColumnMeta {
	for _, col := range add {
		dup := false
		for _, have := range dst {
			if strings.EqualFold(have.Name, col.Name) {
				dup = true

				break
			}
		}

		if !dup {
			dst = append(dst, col)
		}
	}

	return dst
}
