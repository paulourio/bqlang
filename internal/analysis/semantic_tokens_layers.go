package analysis

import (
	"maps"
	"slices"
	"strings"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/formatter"
	"github.com/paulourio/bqlang/internal/foldkey"
	"github.com/paulourio/bqlang/internal/sqlir"
	"github.com/paulourio/bqlang/internal/syntax"
)

const (
	priorityScanner  uint8 = 1
	priorityAST      uint8 = 2
	priorityResolved uint8 = 3
)

var (
	builtinFuncSet = buildBuiltinFuncSet()
	dbtMacroSet    = map[string]struct{}{
		"ref":            {},
		"source":         {},
		"config":         {},
		"var":            {},
		"is_incremental": {},
		"env_var":        {},
		"log":            {},
		"return":         {},
		"exceptions":     {},
		"adapter":        {},
		"this":           {},
		"target":         {},
		"execute":        {},
		"schema":         {},
		"database":       {},
	}
	builtinTypeSet = map[string]struct{}{
		"INT64": {}, "INT": {}, "SMALLINT": {}, "INTEGER": {}, "BIGINT": {},
		"TINYINT": {}, "BYTEINT": {}, "FLOAT64": {}, "FLOAT": {}, "DOUBLE": {},
		"NUMERIC": {}, "DECIMAL": {}, "BIGNUMERIC": {}, "BIGDECIMAL": {},
		"BOOL": {}, "BOOLEAN": {}, "STRING": {}, "BYTES": {}, "DATE": {},
		"DATETIME": {}, "TIME": {}, "TIMESTAMP": {}, "INTERVAL": {}, "GEOGRAPHY": {},
		"JSON": {}, "UUID": {}, "ANY": {}, "ARRAY": {}, "STRUCT": {}, "RANGE": {}, "MAP": {},
	}
	sqlKeywordSet = buildSQLKeywordSet()
	// sqlKeywords holds the words of sqlKeywordSet for the per-token test
	// in extractScannerTokens.
	sqlKeywords = foldkey.NewUpperSet(slices.Collect(maps.Keys(sqlKeywordSet)))
)

func buildBuiltinFuncSet() map[string]struct{} {
	list := formatter.BigQueryBuiltinFunctions()
	out := make(map[string]struct{}, len(list))
	for _, fn := range list {
		out[strings.ToUpper(fn)] = struct{}{}
	}

	return out
}

func buildSQLKeywordSet() map[string]struct{} {
	words := []string{
		"ALL", "ALTER", "AND", "ANY", "ARRAY", "AS", "ASC", "ASSERT",
		"ASSERT_ROWS_MODIFIED", "AT", "BEGIN", "BETWEEN", "BREAK", "BY",
		"CALL", "CASE", "CAST", "CLONE", "CLUSTER", "COLLATE", "CONSTRAINT",
		"CONTINUE", "COPY", "CORRESPONDING", "CREATE", "CROSS", "CUBE",
		"CURRENT", "DATA", "DECLARE", "DEFAULT", "DEFINE", "DELETE", "DESC",
		"DESCRIBE", "DISTINCT", "DO", "DROP", "ELSE", "ELSEIF", "ELSIF", "END",
		"ENFORCED", "ENUM", "EXCEPT", "EXCEPTION", "EXISTS", "EXPORT", "EXTEND",
		"EXTERNAL", "EXTRACT", "FALSE", "FETCH", "FILTER", "FIRST", "FOLLOWING",
		"FOR", "FOREIGN", "FORK", "FROM", "FULL", "FUNCTION", "GENERATED",
		"GRAPH", "GROUP", "GROUPING", "GROUPS", "HAVING", "HIDDEN", "IDENTITY",
		"IF", "IGNORE", "IN", "INNER", "INSERT", "INTERSECT", "INTERVAL", "INTO",
		"IS", "ITERATE", "JOIN", "KEY", "LAST", "LATERAL", "LEAVE", "LEFT",
		"LIKE", "LIMIT", "LOAD", "LOG", "LOOP", "MAP", "MATCH", "MATCHED",
		"MATERIALIZED", "MEASURE", "MERGE", "NATURAL", "NEXT", "NOT", "NULL",
		"NULLS", "OF", "OFFSET", "ON", "ONLY", "OPTIONS", "OR", "ORDER", "OUTER",
		"OVER", "PARTITION", "PERCENT", "PIVOT", "PRECEDING", "PREWHERE",
		"PRIMARY", "PRIVATE", "PROCEDURE", "PROTO", "PUBLIC", "QUALIFY",
		"QUANTIFIER", "RAISE", "RANGE", "RECURSIVE", "REFERENCES", "RENAME",
		"REPEAT", "REPLACE", "RESPECT", "RETURN", "RETURNS", "RIGHT", "ROLLUP",
		"ROW", "ROWS", "SAFE_CAST", "SELECT", "SET", "SETS", "SNAPSHOT", "SOME",
		"SOURCE", "STATIC_DESCRIBE", "STORED", "STRICT", "STRUCT", "SYSTEM",
		"SYSTEM_TIME", "TABLE", "TABLESAMPLE", "TARGET", "TEE", "TEMP",
		"TEMPORARY", "THEN", "TIME", "TOP", "TRUE", "TRUNCATE", "TTL",
		"UNBOUNDED", "UNION", "UNNEST", "UNPIVOT", "UNTIL", "UPDATE", "USING",
		"VALUE", "VALUES", "VIEW", "WHEN", "WHERE", "WHILE", "WINDOW", "WITH",
		"WITHIN", "ZONE",
	}

	out := make(map[string]struct{}, len(words))
	for _, w := range words {
		out[w] = struct{}{}
	}

	return out
}

// scannerKindClass says how extractScannerTokens classifies a token kind.
type scannerKindClass struct {
	typ       SemanticTokenType
	modifiers SemanticTokenModifier
	rule      scannerKindRule
}

type scannerKindRule uint8

const (
	ruleSkip       scannerKindRule = iota // no semantic token
	ruleFixed                             // always typ and modifiers
	ruleSQLIdent                          // a keyword when its text is one
	ruleJinjaIdent                        // classifyJinjaIdent
)

// scannerKindClasses holds the class of every token kind; the kinds it
// leaves out produce no semantic token.
var scannerKindClasses = func() (t [256]scannerKindClass) {
	fixed := func(typ SemanticTokenType, mods SemanticTokenModifier, kinds ...syntax.TokenKind) {
		for _, k := range kinds {
			t[k] = scannerKindClass{typ: typ, modifiers: mods, rule: ruleFixed}
		}
	}

	fixed(TokenComment, 0, syntax.TokenComment, syntax.TokenJinjaComment)
	fixed(TokenString, 0, syntax.TokenString, syntax.TokenBytes, syntax.TokenJinjaString)
	fixed(TokenNumber, 0, syntax.TokenNumber, syntax.TokenJinjaNumber)
	fixed(TokenParameter, 0, syntax.TokenParam)
	fixed(TokenVariable, ModReadonly|ModDefaultLibrary, syntax.TokenSysVar)
	fixed(TokenOperator, 0, syntax.TokenOperator, syntax.TokenJinjaOperator)
	fixed(TokenMacro, 0, syntax.TokenJinjaExprOpen, syntax.TokenJinjaExprClose,
		syntax.TokenJinjaBlockOpen, syntax.TokenJinjaBlockClose, syntax.TokenJinjaTagKeyword)
	fixed(TokenKeyword, 0, syntax.TokenJinjaKeyword)
	t[syntax.TokenIdent] = scannerKindClass{typ: TokenKeyword, rule: ruleSQLIdent}
	t[syntax.TokenJinjaIdent] = scannerKindClass{rule: ruleJinjaIdent}

	return t
}()

// extractScannerTokens classifies the scanner tokens of src. It runs on
// every token of the document after each edit, so it reads each token in
// place and classifies its kind with one table lookup.
func extractScannerTokens(src string, tokens []syntax.Token) []ByteSemanticToken {
	return classifyScannerTokens(src, tokens, collectJinjaMacroNames(src, tokens))
}

// classifyScannerTokens is extractScannerTokens with the document's Jinja
// macro names already collected.
func classifyScannerTokens(src string, tokens []syntax.Token, userMacros map[string]struct{}) []ByteSemanticToken {
	out := make([]ByteSemanticToken, 0, len(tokens))

	for i := range tokens {
		if bt, ok := classifyScannerToken(src, tokens, i, tokens[i], userMacros); ok {
			out = append(out, bt)
		}
	}

	return out
}

// classifyScannerToken returns the semantic token of tok, tokens[i], or
// false when it has none; the semantic-token splice classifies the tokens
// of its window one at a time with it.
func classifyScannerToken(src string, tokens []syntax.Token, i int, tok syntax.Token, userMacros map[string]struct{}) (ByteSemanticToken, bool) {
	if tok.End <= tok.Start {
		return ByteSemanticToken{}, false
	}

	c := &scannerKindClasses[tok.Kind]
	switch c.rule {
	case ruleSkip:
		return ByteSemanticToken{}, false
	case ruleSQLIdent:
		if tok.Mode != syntax.ModeSQL || !sqlKeywords.Has(tok.Text(src)) {
			return ByteSemanticToken{}, false
		}
	case ruleJinjaIdent:
		return classifyJinjaIdent(src, tokens, i, tok, userMacros), true
	case ruleFixed:
	}

	return ByteSemanticToken{
		Start: tok.Start, End: tok.End, Type: c.typ, Modifiers: c.modifiers, Priority: priorityScanner,
	}, true
}

// collectJinjaMacroNames returns the names of the macros src defines, or
// nil when it defines none.
func collectJinjaMacroNames(src string, tokens []syntax.Token) map[string]struct{} {
	var macros map[string]struct{}
	for i := range tokens {
		if tokens[i].Kind != syntax.TokenJinjaTagKeyword || tokens[i].Text(src) != "macro" {
			continue
		}

		if next, ok := nextNonTriviaToken(tokens, i+1); ok && next.Kind == syntax.TokenJinjaIdent {
			if macros == nil {
				macros = make(map[string]struct{})
			}
			macros[next.Text(src)] = struct{}{}
		}
	}

	return macros
}

func classifyJinjaIdent(
	src string,
	tokens []syntax.Token,
	idx int,
	tok syntax.Token,
	userMacros map[string]struct{},
) ByteSemanticToken {
	name := tok.Text(src)
	if _, isMacro := userMacros[name]; isMacro {
		return ByteSemanticToken{Start: tok.Start, End: tok.End, Type: TokenMacro, Priority: priorityScanner}
	}

	if _, isDbt := dbtMacroSet[name]; isDbt {
		return ByteSemanticToken{Start: tok.Start, End: tok.End, Type: TokenMacro, Priority: priorityScanner}
	}

	if next, ok := nextNonTriviaToken(tokens, idx+1); ok && next.Kind == syntax.TokenJinjaPunct && next.Text(src) == "(" {
		return ByteSemanticToken{Start: tok.Start, End: tok.End, Type: TokenMacro, Priority: priorityScanner}
	}

	if prev, ok := prevNonTriviaToken(tokens, idx-1); ok && prev.Kind == syntax.TokenJinjaOperator && prev.Text(src) == "|" {
		return ByteSemanticToken{Start: tok.Start, End: tok.End, Type: TokenFunction, Priority: priorityScanner}
	}

	return ByteSemanticToken{Start: tok.Start, End: tok.End, Type: TokenVariable, Priority: priorityScanner}
}

func nextNonTriviaToken(tokens []syntax.Token, from int) (syntax.Token, bool) {
	for i := from; i < len(tokens); i++ {
		if !tokens[i].IsTrivia() {
			return tokens[i], true
		}
	}

	return syntax.Token{}, false
}

func prevNonTriviaToken(tokens []syntax.Token, from int) (syntax.Token, bool) {
	for i := from; i >= 0; i-- {
		if !tokens[i].IsTrivia() {
			return tokens[i], true
		}
	}

	return syntax.Token{}, false
}

// extractFlatASTTokens walks a FlatAST and returns statement-relative semantic tokens.
func extractFlatASTTokens(flat *sqlir.FlatAST) []ByteSemanticToken {
	if flat == nil || len(flat.Nodes) == 0 {
		return nil
	}

	w := flatASTTokenWalker{flat: flat}
	w.walk(0)

	return w.out
}

type flatASTTokenWalker struct {
	flat *sqlir.FlatAST
	out  []ByteSemanticToken
}

func (w *flatASTTokenWalker) emitNode(id uint32, typ SemanticTokenType, mods SemanticTokenModifier) {
	s, e, ok := w.flat.NodeSpan(id)
	if !ok {
		return
	}

	w.out = append(w.out, ByteSemanticToken{
		Start:     s,
		End:       e,
		Type:      typ,
		Modifiers: mods,
		Priority:  priorityAST,
	})
}

func (w *flatASTTokenWalker) walk(id uint32) {
	if id == sqlir.InvalidNode || int(id) >= len(w.flat.Nodes) {
		return
	}

	if w.handleSpecificNode(id) {
		return
	}

	for c := w.flat.Nodes[id].FirstChild; c != sqlir.InvalidNode; c = w.flat.Nodes[c].NextSibling {
		w.walk(c)
	}
}

func (w *flatASTTokenWalker) walkChildrenExcept(id, skip uint32) {
	for c := w.flat.Nodes[id].FirstChild; c != sqlir.InvalidNode; c = w.flat.Nodes[c].NextSibling {
		if c != skip {
			w.walk(c)
		}
	}
}

func (w *flatASTTokenWalker) handleSpecificNode(id uint32) bool {
	switch w.flat.Kind(id) {
	case googlesql.ASTNodeKindAstSystemVariableExpr, googlesql.ASTNodeKindAstParameterExpr:
		return true
	case googlesql.ASTNodeKindAstAliasedQuery:
		alias := w.flat.ChildByKind(id, googlesql.ASTNodeKindAstIdentifier)
		w.emitNode(alias, TokenClass, ModDeclaration)
		w.walkChildrenExcept(id, alias)
		return true
	case googlesql.ASTNodeKindAstTablePathExpression:
		w.handleTablePathExpr(id)
		return true
	case googlesql.ASTNodeKindAstAlias:
		w.handleAlias(id)
		return true
	case googlesql.ASTNodeKindAstFunctionCall:
		w.handleFunctionCall(id)
		return true
	case googlesql.ASTNodeKindAstExtractExpression:
		w.handleExtractExpr(id)
		return true
	case googlesql.ASTNodeKindAstIntervalExpr:
		w.handleIntervalExpr(id)
		return true
	case googlesql.ASTNodeKindAstNamedArgument:
		nm := w.flat.ChildByKind(id, googlesql.ASTNodeKindAstIdentifier)
		w.emitNode(nm, TokenParameter, 0)
		w.walkChildrenExcept(id, nm)
		return true
	case googlesql.ASTNodeKindAstSimpleType:
		tn := w.flat.ChildByKind(id, googlesql.ASTNodeKindAstPathExpression)
		w.emitPathExpr(tn, TokenType, ModDefaultLibrary)
		return true
	case googlesql.ASTNodeKindAstStructField:
		nm := w.flat.ChildByKind(id, googlesql.ASTNodeKindAstIdentifier)
		w.emitNode(nm, TokenProperty, ModDeclaration)
		w.walkChildrenExcept(id, nm)
		return true
	case googlesql.ASTNodeKindAstVariableDeclaration:
		w.handleVarDeclAST(id)
		return true
	case googlesql.ASTNodeKindAstSingleAssignment:
		v := w.flat.ChildByKind(id, googlesql.ASTNodeKindAstIdentifier)
		w.emitNode(v, TokenVariable, ModModification)
		w.walkChildrenExcept(id, v)
		return true
	case googlesql.ASTNodeKindAstAssignmentFromStruct:
		w.handleAssignmentFromStruct(id)
		return true
	case googlesql.ASTNodeKindAstColumnDefinition:
		nm := w.flat.ChildByKind(id, googlesql.ASTNodeKindAstIdentifier)
		w.emitNode(nm, TokenProperty, ModDeclaration)
		w.walkChildrenExcept(id, nm)
		return true
	case googlesql.ASTNodeKindAstGraphElementLabel:
		nm := w.flat.ChildByKind(id, googlesql.ASTNodeKindAstIdentifier)
		w.emitNode(nm, TokenClass, 0)
		return true
	case googlesql.ASTNodeKindAstPathExpression:
		w.handleGenericPathExpr(id)
		return true
	case googlesql.ASTNodeKindAstDotIdentifier:
		w.handleDotIdentifier(id)
		return true
	default:
		return w.handleTypeOrDMLNode(id)
	}
}

func (w *flatASTTokenWalker) handleDotIdentifier(id uint32) {
	first := w.flat.Nodes[id].FirstChild
	if first == sqlir.InvalidNode {
		return
	}

	w.walk(first)
	if nm := w.flat.Nodes[first].NextSibling; nm != sqlir.InvalidNode {
		w.emitNode(nm, TokenProperty, 0)
	}
}

func (w *flatASTTokenWalker) handleTypeOrDMLNode(id uint32) bool {
	switch w.flat.Kind(id) {
	case googlesql.ASTNodeKindAstArrayType,
		googlesql.ASTNodeKindAstStructType,
		googlesql.ASTNodeKindAstRangeType,
		googlesql.ASTNodeKindAstMapType:
		w.emitLeadingTypeKeyword(id)
		return false
	case googlesql.ASTNodeKindAstCreateTableStatement,
		googlesql.ASTNodeKindAstCreateViewStatement:
		nm := w.flat.ChildByKind(id, googlesql.ASTNodeKindAstPathExpression)
		w.emitPathExpr(nm, TokenClass, ModDeclaration)
		w.walkChildrenExcept(id, nm)
		return true
	case googlesql.ASTNodeKindAstInsertStatement,
		googlesql.ASTNodeKindAstUpdateStatement,
		googlesql.ASTNodeKindAstDeleteStatement,
		googlesql.ASTNodeKindAstMergeStatement,
		googlesql.ASTNodeKindAstDropStatement:
		tp := w.flat.ChildByKind(id, googlesql.ASTNodeKindAstPathExpression)
		w.emitPathExpr(tp, TokenClass, ModModification)
		w.walkChildrenExcept(id, tp)
		return true
	default:
		return false
	}
}

func (w *flatASTTokenWalker) emitLeadingTypeKeyword(id uint32) {
	s, e, ok := w.flat.NodeSpan(id)
	if !ok {
		return
	}

	end := s
	for end < e && isIdentChar(w.flat.SQL[end]) {
		end++
	}

	if end > s {
		if _, isType := builtinTypeSet[strings.ToUpper(w.flat.SQL[s:end])]; isType {
			w.out = append(w.out, ByteSemanticToken{
				Start:     s,
				End:       end,
				Type:      TokenType,
				Modifiers: ModDefaultLibrary,
				Priority:  priorityAST,
			})
		}
	}
}

func (w *flatASTTokenWalker) handleTablePathExpr(id uint32) {
	pe := w.flat.ChildByKind(id, googlesql.ASTNodeKindAstPathExpression)
	w.emitTablePath(pe)

	alias := w.flat.ChildByKind(id, googlesql.ASTNodeKindAstAlias)
	if alias != sqlir.InvalidNode {
		w.emitNode(w.flat.ChildByKind(alias, googlesql.ASTNodeKindAstIdentifier), TokenVariable, ModDeclaration)
	}

	for c := w.flat.Nodes[id].FirstChild; c != sqlir.InvalidNode; c = w.flat.Nodes[c].NextSibling {
		if c == pe || c == alias {
			continue
		}
		w.walk(c)
	}
}

func (w *flatASTTokenWalker) emitTablePath(pe uint32) {
	if pe == sqlir.InvalidNode {
		return
	}

	num := w.flat.PathPartCount(pe)
	if num <= 0 {
		return
	}

	i := 0
	for c := w.flat.Nodes[pe].FirstChild; c != sqlir.InvalidNode; c = w.flat.Nodes[c].NextSibling {
		if w.flat.Kind(c) != googlesql.ASTNodeKindAstIdentifier {
			continue
		}
		if i < num-1 {
			w.emitNode(c, TokenNamespace, 0)
		} else {
			w.emitNode(c, TokenClass, 0)
		}
		i++
	}
}

func (w *flatASTTokenWalker) emitPathExpr(pe uint32, leafType SemanticTokenType, mods SemanticTokenModifier) {
	if pe == sqlir.InvalidNode {
		return
	}

	num := w.flat.PathPartCount(pe)
	if num <= 0 {
		return
	}

	i := 0
	for c := w.flat.Nodes[pe].FirstChild; c != sqlir.InvalidNode; c = w.flat.Nodes[c].NextSibling {
		if w.flat.Kind(c) != googlesql.ASTNodeKindAstIdentifier {
			continue
		}
		if i < num-1 {
			w.emitNode(c, TokenNamespace, mods)
		} else {
			w.emitNode(c, leafType, mods)
		}
		i++
	}
}

func (w *flatASTTokenWalker) handleAlias(id uint32) {
	ident := w.flat.ChildByKind(id, googlesql.ASTNodeKindAstIdentifier)
	parent := w.flat.Nodes[id].Parent
	if w.flat.Kind(parent) == googlesql.ASTNodeKindAstSelectColumn {
		w.emitNode(ident, TokenProperty, ModDeclaration)

		return
	}

	w.emitNode(ident, TokenVariable, ModDeclaration)
}

func (w *flatASTTokenWalker) handleFunctionCall(id uint32) {
	fnPath := w.flat.Nodes[id].FirstChild
	if fnPath == sqlir.InvalidNode {
		return
	}

	fnName := w.emitFunctionPath(fnPath)
	unitArgIdx := positionalUnitArgIndex(fnName)
	argIdx := 0

	for c := w.flat.Nodes[fnPath].NextSibling; c != sqlir.InvalidNode; c = w.flat.Nodes[c].NextSibling {
		if sqlir.IsExpressionKind(w.flat.Kind(c)) {
			if argIdx == unitArgIdx && isFlatUnitIdent(w.flat, c) {
				w.emitNode(c, TokenEnumMember, 0)
			} else {
				w.walk(c)
			}
			argIdx++

			continue
		}

		w.walk(c)
	}
}

func (w *flatASTTokenWalker) emitFunctionPath(pe uint32) string {
	if pe == sqlir.InvalidNode || w.flat.Kind(pe) != googlesql.ASTNodeKindAstPathExpression {
		return ""
	}

	parts := w.flat.PathParts(pe)
	if len(parts) == 0 {
		return ""
	}

	if len(parts) >= 2 && strings.EqualFold(parts[0], "SAFE") {
		return w.emitSafeFunctionPath(pe, parts)
	}

	full := strings.Join(parts, ".")
	var mods SemanticTokenModifier
	if _, isBuiltin := builtinFuncSet[strings.ToUpper(full)]; isBuiltin {
		mods = ModDefaultLibrary
	}

	w.emitPathExpr(pe, TokenFunction, mods)

	return full
}

func (w *flatASTTokenWalker) emitSafeFunctionPath(pe uint32, parts []string) string {
	rest := strings.Join(parts[1:], ".")
	var mods SemanticTokenModifier
	if _, ok := builtinFuncSet[strings.ToUpper(rest)]; ok {
		mods = ModDefaultLibrary
	}

	num := len(parts)
	i := 0
	for c := w.flat.Nodes[pe].FirstChild; c != sqlir.InvalidNode; c = w.flat.Nodes[c].NextSibling {
		if w.flat.Kind(c) != googlesql.ASTNodeKindAstIdentifier {
			continue
		}
		switch {
		case i == 0:
			w.emitNode(c, TokenKeyword, 0)
		case i < num-1:
			w.emitNode(c, TokenNamespace, mods)
		default:
			w.emitNode(c, TokenFunction, mods)
		}
		i++
	}

	return rest
}

func positionalUnitArgIndex(fnName string) int {
	switch strings.ToUpper(fnName) {
	case "DATE_TRUNC", "DATETIME_TRUNC", "TIME_TRUNC", "TIMESTAMP_TRUNC",
		"LAST_DAY", "NORMALIZE", "NORMALIZE_AND_CASEFOLD":
		return 1
	case "DATE_DIFF", "DATETIME_DIFF", "TIME_DIFF", "TIMESTAMP_DIFF":
		return 2
	case "WEEK":
		return 0
	default:
		return -1
	}
}

func isFlatUnitIdent(flat *sqlir.FlatAST, id uint32) bool {
	switch flat.Kind(id) {
	case googlesql.ASTNodeKindAstIdentifier:
		return true
	case googlesql.ASTNodeKindAstPathExpression:
		return flat.PathPartCount(id) == 1
	default:
		return false
	}
}

func (w *flatASTTokenWalker) handleExtractExpr(id uint32) {
	first := w.flat.Nodes[id].FirstChild
	if first == sqlir.InvalidNode {
		return
	}

	if isFlatUnitIdent(w.flat, first) {
		w.emitNode(first, TokenEnumMember, 0)
	} else {
		w.walk(first)
	}

	for c := w.flat.Nodes[first].NextSibling; c != sqlir.InvalidNode; c = w.flat.Nodes[c].NextSibling {
		w.walk(c)
	}
}

func (w *flatASTTokenWalker) handleIntervalExpr(id uint32) {
	first := w.flat.Nodes[id].FirstChild
	if first == sqlir.InvalidNode {
		return
	}

	w.walk(first)
	for c := w.flat.Nodes[first].NextSibling; c != sqlir.InvalidNode; c = w.flat.Nodes[c].NextSibling {
		if w.flat.Kind(c) == googlesql.ASTNodeKindAstIdentifier {
			w.emitNode(c, TokenEnumMember, 0)
		} else {
			w.walk(c)
		}
	}
}

func (w *flatASTTokenWalker) handleVarDeclAST(id uint32) {
	vl := w.flat.ChildByKind(id, googlesql.ASTNodeKindAstIdentifierList)
	if vl != sqlir.InvalidNode {
		for c := w.flat.Nodes[vl].FirstChild; c != sqlir.InvalidNode; c = w.flat.Nodes[c].NextSibling {
			w.emitNode(c, TokenVariable, ModDeclaration)
		}
	}

	w.walkChildrenExcept(id, vl)
}

func (w *flatASTTokenWalker) handleAssignmentFromStruct(id uint32) {
	vl := w.flat.ChildByKind(id, googlesql.ASTNodeKindAstIdentifierList)
	if vl != sqlir.InvalidNode {
		for c := w.flat.Nodes[vl].FirstChild; c != sqlir.InvalidNode; c = w.flat.Nodes[c].NextSibling {
			w.emitNode(c, TokenVariable, ModModification)
		}
	}

	w.walkChildrenExcept(id, vl)
}

func (w *flatASTTokenWalker) handleGenericPathExpr(pe uint32) {
	num := w.flat.PathPartCount(pe)
	if num <= 0 {
		return
	}

	if num == 1 {
		for c := w.flat.Nodes[pe].FirstChild; c != sqlir.InvalidNode; c = w.flat.Nodes[c].NextSibling {
			if w.flat.Kind(c) == googlesql.ASTNodeKindAstIdentifier {
				w.emitNode(c, TokenProperty, 0)
				return
			}
		}

		return
	}

	i := 0
	for c := w.flat.Nodes[pe].FirstChild; c != sqlir.InvalidNode; c = w.flat.Nodes[c].NextSibling {
		if w.flat.Kind(c) != googlesql.ASTNodeKindAstIdentifier {
			continue
		}
		if i == 0 {
			w.emitNode(c, TokenVariable, 0)
		} else {
			w.emitNode(c, TokenProperty, 0)
		}
		i++
	}
}

type colOrigin struct {
	meta     *catalog.TableMeta
	colName  string
	isPseudo bool
	path     []string
}

// extractFlatResolvedTokens produces statement-relative semantic tokens from
// a FlatResolved arena without re-crossing the WASM boundary.
func extractFlatResolvedTokens(flatAST *sqlir.FlatAST, fr *sqlir.FlatResolved) []ByteSemanticToken {
	if fr == nil {
		return nil
	}

	var stmtTokens []syntax.Token
	if flatAST != nil && flatAST.SQL == fr.SQL && len(flatAST.Tokens) > 0 {
		stmtTokens = flatAST.Tokens
	} else {
		stmtTokens = syntax.Scan(fr.SQL)
	}

	out := make([]ByteSemanticToken, 0, len(fr.ColRefs)+len(fr.StructFields))

	for i := range fr.StructFields {
		sf := &fr.StructFields[i]
		if int(sf.ExprID) < len(fr.Exprs) &&
			fr.ExprKind(fr.Exprs[sf.ExprID].Parent) == googlesql.ResolvedNodeKindResolvedGetStructField {
			continue
		}

		if tok, ok := resolveFlatStructFieldToken(fr, stmtTokens, sf); ok {
			out = append(out, tok)
		}
	}

	for i := range fr.ColRefs {
		ref := &fr.ColRefs[i]
		if int(ref.ExprID) < len(fr.Exprs) &&
			fr.ExprKind(fr.Exprs[ref.ExprID].Parent) == googlesql.ResolvedNodeKindResolvedGetStructField {
			continue
		}

		if tok, ok := resolveFlatColumnRefToken(fr, stmtTokens, ref); ok {
			out = append(out, tok)
		}
	}

	return appendFlatResolvedConstantTokens(fr, stmtTokens, out)
}

func appendFlatResolvedConstantTokens(
	fr *sqlir.FlatResolved,
	stmtTokens []syntax.Token,
	out []ByteSemanticToken,
) []ByteSemanticToken {
	for i := range fr.Exprs {
		if googlesql.ResolvedNodeKind(fr.Exprs[i].Kind) != googlesql.ResolvedNodeKindResolvedConstant {
			continue
		}

		e := fr.Exprs[i]
		if s, end, has := resolvedLeafIdentSpanBytes(fr.SQL, stmtTokens, int(e.Start), int(e.End)); has {
			out = append(out, ByteSemanticToken{Start: s, End: end, Type: TokenVariable, Priority: priorityResolved})
		}
	}

	return out
}

func resolveFlatStructFieldToken(
	fr *sqlir.FlatResolved,
	stmtTokens []syntax.Token,
	sf *sqlir.StructFieldRef,
) (ByteSemanticToken, bool) {
	if sf.BaseColID == 0 {
		return ByteSemanticToken{}, false
	}

	var (
		meta     *catalog.TableMeta
		fullPath string
		isPseudo bool
	)

	if sf.ScanID != 0 && sf.FieldPath != "" {
		if sc, ok := fr.ScanByID(sf.ScanID); ok && sc.Meta != nil {
			meta = sc.Meta
			fullPath = sf.FieldPath
		}
		if origins := fr.OriginsForColumn(sf.BaseColID); len(origins) > 0 {
			isPseudo = origins[0].IsPseudo
		}
	} else if origins := fr.OriginsForColumn(sf.BaseColID); len(origins) > 0 {
		orig := origins[0]
		if sc, ok := fr.ScanByID(orig.ScanID); ok && sc.Meta != nil && orig.ColPath != "" {
			meta = sc.Meta
			isPseudo = orig.IsPseudo
			fullPath = resolveFieldPathFromIndices(colOrigin{
				meta:     sc.Meta,
				colName:  orig.ColPath,
				isPseudo: orig.IsPseudo,
				path:     strings.Split(orig.ColPath, "."),
			}, sf.FieldIdxs)
		}
	}

	if meta == nil || fullPath == "" {
		return ByteSemanticToken{}, false
	}

	s, e, hasLoc := resolvedLeafIdentSpanBytes(fr.SQL, stmtTokens, int(sf.Start), int(sf.End))
	if !hasLoc {
		return ByteSemanticToken{}, false
	}

	return ByteSemanticToken{
		Start:     s,
		End:       e,
		Type:      TokenProperty,
		Modifiers: modifiersForColumn(meta, fullPath, isPseudo),
		Priority:  priorityResolved,
	}, true
}

func resolveFlatColumnRefToken(
	fr *sqlir.FlatResolved,
	stmtTokens []syntax.Token,
	ref *sqlir.ResolvedColRefInfo,
) (ByteSemanticToken, bool) {
	origins := fr.OriginsForColumn(ref.ColumnID)
	if len(origins) == 0 {
		return ByteSemanticToken{}, false
	}

	orig := origins[0]
	var meta *catalog.TableMeta
	if sc, ok := fr.ScanByID(orig.ScanID); ok {
		meta = sc.Meta
	}

	s, e, hasLoc := resolvedLeafIdentSpanBytes(fr.SQL, stmtTokens, int(ref.Start), int(ref.End))
	if !hasLoc {
		return ByteSemanticToken{}, false
	}

	return ByteSemanticToken{
		Start:     s,
		End:       e,
		Type:      TokenProperty,
		Modifiers: modifiersForColumn(meta, orig.ColPath, orig.IsPseudo),
		Priority:  priorityResolved,
	}, true
}

func resolveFieldPathFromIndices(origin colOrigin, fieldIdxs []int32) string {
	baseCol, ok := origin.meta.FindField(origin.path...)
	if !ok {
		return ""
	}

	parts := append([]string(nil), origin.path...)
	cur := baseCol
	for _, idx := range fieldIdxs {
		next, found := cur.FieldAt(int(idx))
		if !found {
			return ""
		}

		parts = append(parts, next.Name)
		cur = next
	}

	return strings.Join(parts, ".")
}

func modifiersForColumn(meta *catalog.TableMeta, colPath string, isPseudo bool) SemanticTokenModifier {
	var mods SemanticTokenModifier
	if isPseudo || strings.EqualFold(colPath, "_PARTITIONTIME") ||
		strings.EqualFold(colPath, "_PARTITIONDATE") ||
		strings.EqualFold(colPath, "_TABLE_SUFFIX") {
		mods |= ModPseudo
	}

	if meta != nil && meta.IsPartitionColumn(colPath) {
		mods |= ModPartitioned
	}

	if meta != nil {
		if _, ok := meta.ClusterRank(colPath); ok {
			mods |= ModClustered
		}
	}

	return mods
}

const maxOriginPropIters = 64

func resolvedLeafIdentSpanBytes(stmtSQL string, stmtTokens []syntax.Token, s, e int) (int, int, bool) {
	if s < 0 || e > len(stmtSQL) || s >= e {
		return 0, 0, false
	}

	_, idx, found := syntax.TokenAt(stmtTokens, e-1)
	if !found {
		return 0, 0, false
	}

	for idx >= 0 && stmtTokens[idx].Start >= s && stmtTokens[idx].IsTrivia() {
		idx--
	}

	if idx < 0 {
		return 0, 0, false
	}

	tok := stmtTokens[idx]
	if tok.Start >= s && tok.End <= e &&
		(tok.Kind == syntax.TokenIdent || tok.Kind == syntax.TokenBacktickIdent) {
		return tok.Start, tok.End, true
	}

	return 0, 0, false
}

func buildColumnOriginMap(rs googlesql.ResolvedNode, cat *catalog.Catalog) map[int32]colOrigin {
	origins := make(map[int32]colOrigin)
	withEntries := make(map[string][]*googlesql.ResolvedColumn)

	// Pass 1: collect direct table scans and WITH entry output columns.
	walkResolvedNodes(rs, func(n googlesql.ResolvedNode) bool {
		switch node := n.(type) {
		case *googlesql.ResolvedTableScan:
			collectTableScanOrigins(node, cat, origins)
		case *googlesql.ResolvedWithEntry:
			qname, _ := node.WithQueryName()
			sub, _ := node.WithSubquery()
			if !isNilNode(sub) && qname != "" {
				withEntries[strings.ToLower(qname)] = scanColumnList(sub)
			}
		default:
		}

		return true
	})

	// Pass 2: propagate origins across projections, WITH refs, set ops, and array scans until fixed point.
	changed := true
	for iter := 0; changed && iter < maxOriginPropIters; iter++ {
		changed = false
		walkResolvedNodes(rs, func(n googlesql.ResolvedNode) bool {
			if propagateNodeOrigins(n, origins, withEntries) {
				changed = true
			}

			return true
		})
	}

	return origins
}

func collectTableScanOrigins(scan *googlesql.ResolvedTableScan, cat *catalog.Catalog, origins map[int32]colOrigin) {
	tbl, err := scan.Table()
	if err != nil || isNilNode(tbl) {
		return
	}

	meta, _ := cat.LookupTable(tbl)
	colList, _ := scan.ColumnList()
	idxList, _ := scan.ColumnIndexList()
	tblColList, _ := scan.TableColumnList()

	for i, rc := range colList {
		if isNilNode(rc) {
			continue
		}

		colID, _ := rc.ColumnId()
		colName, _ := rc.Name()
		isPseudo := false

		if tblCol := resolveScanTableColumn(tbl, i, idxList, tblColList); !isNilNode(tblCol) {
			if tn, nErr := tblCol.Name(); nErr == nil && tn != "" {
				colName = tn
			}

			if ps, pErr := tblCol.IsPseudoColumn(); pErr == nil {
				isPseudo = ps
			}
		}

		origins[colID] = colOrigin{
			meta:     meta,
			colName:  colName,
			isPseudo: isPseudo,
			path:     []string{colName},
		}
	}
}

func resolveScanTableColumn(
	tbl googlesql.TableNode,
	i int,
	idxList []int32,
	tblColList []googlesql.Googlesql_ColumnNode,
) googlesql.Googlesql_ColumnNode {
	if i < len(idxList) {
		if col, err := tbl.GetColumn(idxList[i]); err == nil && !isNilNode(col) {
			return col
		}
	}

	if i < len(tblColList) && !isNilNode(tblColList[i]) {
		return tblColList[i]
	}

	return nil
}

func propagateNodeOrigins(
	n googlesql.ResolvedNode,
	origins map[int32]colOrigin,
	withEntries map[string][]*googlesql.ResolvedColumn,
) bool {
	changed := false

	switch node := n.(type) {
	case *googlesql.ResolvedProjectScan:
		exprs, _ := node.ExprList()
		for _, cc := range exprs {
			if propagateComputedCol(cc, origins) {
				changed = true
			}
		}
	case *googlesql.ResolvedAggregateScan:
		groups, _ := node.GroupByList()
		for _, cc := range groups {
			if propagateComputedCol(cc, origins) {
				changed = true
			}
		}
	case *googlesql.ResolvedWithRefScan:
		qname, _ := node.WithQueryName()
		refCols, _ := node.ColumnList()
		changed = linkOriginCols(refCols, withEntries[strings.ToLower(qname)], origins)
	case *googlesql.ResolvedSetOperationScan:
		outCols, _ := node.ColumnList()
		items, _ := node.InputItemList()
		for _, item := range items {
			if !isNilNode(item) {
				inCols, _ := item.OutputColumnList()
				if linkOriginCols(outCols, inCols, origins) {
					changed = true
				}
			}
		}
	case *googlesql.ResolvedArrayScan:
		changed = propagateArrayScan(node, origins)
	default:
	}

	return changed
}

func setColOrigin(origins map[int32]colOrigin, dstID int32, orig colOrigin) bool {
	if _, exists := origins[dstID]; exists {
		return false
	}

	origins[dstID] = orig

	return true
}

func linkOriginCols(dstCols, srcCols []*googlesql.ResolvedColumn, origins map[int32]colOrigin) bool {
	changed := false
	for i := 0; i < len(dstCols) && i < len(srcCols); i++ {
		if isNilNode(dstCols[i]) || isNilNode(srcCols[i]) {
			continue
		}

		srcID, _ := srcCols[i].ColumnId()
		dstID, _ := dstCols[i].ColumnId()
		if orig, ok := origins[srcID]; ok {
			if setColOrigin(origins, dstID, orig) {
				changed = true
			}
		}
	}

	return changed
}

func propagateComputedCol(cc *googlesql.ResolvedComputedColumn, origins map[int32]colOrigin) bool {
	if isNilNode(cc) {
		return false
	}

	dstCol, _ := cc.Column()
	expr, _ := cc.Expr()
	if isNilNode(dstCol) || isNilNode(expr) {
		return false
	}

	if orig, ok := extractExprOrigin(expr, origins); ok {
		dstID, _ := dstCol.ColumnId()
		return setColOrigin(origins, dstID, orig)
	}

	return false
}

func propagateArrayScan(node *googlesql.ResolvedArrayScan, origins map[int32]colOrigin) bool {
	arrExpr, _ := node.ArrayExpr()
	elemCol, _ := node.ElementColumn()
	if isNilNode(arrExpr) || isNilNode(elemCol) {
		return false
	}

	if orig, ok := extractExprOrigin(arrExpr, origins); ok {
		elemID, _ := elemCol.ColumnId()
		return setColOrigin(origins, elemID, orig)
	}

	return false
}

func extractExprOrigin(expr googlesql.ResolvedExprNode, origins map[int32]colOrigin) (colOrigin, bool) {
	var fieldIdxs []int32
	cur := expr

	for !isNilNode(cur) {
		switch node := cur.(type) {
		case *googlesql.ResolvedGetStructField:
			idx, err := node.FieldIdx()
			if err != nil {
				return colOrigin{}, false
			}
			fieldIdxs = append(fieldIdxs, idx)
			cur, _ = node.Expr()
		case *googlesql.ResolvedColumnRef:
			rc, err := node.Column()
			if err != nil || isNilNode(rc) {
				return colOrigin{}, false
			}
			colID, _ := rc.ColumnId()
			orig, ok := origins[colID]
			if !ok {
				return colOrigin{}, false
			}
			if len(fieldIdxs) == 0 {
				return orig, true
			}
			slices.Reverse(fieldIdxs)
			return extendOriginWithFields(orig, fieldIdxs)
		default:
			return colOrigin{}, false
		}
	}

	return colOrigin{}, false
}

func extendOriginWithFields(orig colOrigin, fieldIdxs []int32) (colOrigin, bool) {
	if orig.meta == nil {
		return colOrigin{}, false
	}

	cur, ok := orig.meta.FindField(orig.path...)
	if !ok {
		return colOrigin{}, false
	}

	path := append([]string(nil), orig.path...)
	for _, idx := range fieldIdxs {
		next, found := cur.FieldAt(int(idx))
		if !found {
			return colOrigin{}, false
		}
		path = append(path, next.Name)
		cur = next
	}

	return colOrigin{
		meta:     orig.meta,
		colName:  cur.Name,
		isPseudo: orig.isPseudo,
		path:     path,
	}, true
}

func walkResolvedNodes(root googlesql.ResolvedNode, fn func(googlesql.ResolvedNode) bool) {
	if isNilNode(root) {
		return
	}

	if !fn(root) {
		return
	}

	children, err := root.GetChildNodes()
	if err != nil {
		return
	}

	for _, c := range children {
		walkResolvedNodes(c, fn)
	}
}

func isIdentChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}
