package rules

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/formatter"
	"github.com/paulourio/bqlang/internal/sqlir"
)

// --- BQI005: inside-out function pyramids -> left-to-right chained calls ---

const (
	bqi005DefaultMinNestingDepth = 3
	bqi005DefaultMinChainDepth   = 1
)

// datePartNames lists bare date/time part keywords accepted as constant
// "parameter" arguments (DATE_TRUNC(d, MONTH), DATE_DIFF(a, b, DAY), ...).
var datePartNames = map[string]struct{}{
	"MICROSECOND": {}, "MILLISECOND": {}, "SECOND": {}, "MINUTE": {}, "HOUR": {},
	"DAY": {}, "DAYOFWEEK": {}, "DAYOFYEAR": {}, "WEEK": {}, "ISOWEEK": {},
	"MONTH": {}, "QUARTER": {}, "YEAR": {}, "ISOYEAR": {}, "DATE": {}, "TIME": {},
	"DATETIME": {}, "NFC": {}, "NFKC": {}, "NFD": {}, "NFKD": {},
}

// chainConvertible reports whether call fnID can be rewritten from F(x, p...)
// into x.F(p...) without changing meaning and while improving readability:
// a plain built-in, non-aggregate, scalar call acting on its first argument,
// whose remaining arguments are constant parameters. Calls such as
// SAFE_DIVIDE(a, b) or COALESCE(a, b) take peer operands and stay as chain
// roots, mirroring the idiomatic SAFE_DIVIDE(a, b).IFNULL(0).ROUND(2).
func chainConvertible(a *sqlir.FlatAST, fnID uint32) bool {
	name, args, ok := plainCall(a, fnID)
	if !ok || len(args) == 0 {
		return false
	}

	parent := a.Nodes[fnID].Parent
	if parent != sqlir.InvalidNode && a.Kind(parent) == googlesql.ASTNodeKindAstAnalyticFunctionCall {
		return false
	}

	callee := a.Nodes[fnID].FirstChild
	if strings.ContainsRune(a.Text(callee), '`') || name == "IF" ||
		isAggregateFunctionName(name) || !formatter.IsBuiltinFunction(name) {
		return false
	}

	switch a.Kind(args[0]) {
	case googlesql.ASTNodeKindAstNamedArgument, googlesql.ASTNodeKindAstStar:
		return false
	default:
	}

	for _, arg := range args[1:] {
		if !isChainParamArg(a, arg) {
			return false
		}
	}

	return true
}

func isChainParamArg(a *sqlir.FlatAST, id uint32) bool {
	k := a.Kind(id)
	switch {
	case isConstantLiteralKind(k), k == googlesql.ASTNodeKindAstNullLiteral,
		k == googlesql.ASTNodeKindAstParameterExpr, k == googlesql.ASTNodeKindAstSystemVariableExpr:
		return true
	case k == googlesql.ASTNodeKindAstUnaryExpression, k == googlesql.ASTNodeKindAstIntervalExpr:
		for c := a.Nodes[id].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
			if a.Kind(c) == googlesql.ASTNodeKindAstIdentifier {
				continue
			}

			if !isChainParamArg(a, c) {
				return false
			}
		}

		return true
	case k == googlesql.ASTNodeKindAstNamedArgument:
		val := a.Nodes[id].FirstChild
		for val != sqlir.InvalidNode && a.Kind(val) == googlesql.ASTNodeKindAstIdentifier {
			val = a.Nodes[val].NextSibling
		}

		return val != sqlir.InvalidNode && isChainParamArg(a, val)
	case k == googlesql.ASTNodeKindAstPathExpression:
		parts := a.PathParts(id)
		if len(parts) != 1 || a.IsQuoted(id) {
			return false
		}

		_, ok := datePartNames[strings.ToUpper(parts[0])]

		return ok
	default:
		return false
	}
}

func firstCallArg(a *sqlir.FlatAST, fnID uint32) uint32 {
	callee := a.Nodes[fnID].FirstChild
	if callee == sqlir.InvalidNode {
		return sqlir.InvalidNode
	}

	return a.Nodes[callee].NextSibling
}

// chainLinks counts the .FN() links of an already chained call expression.
func chainLinks(a *sqlir.FlatAST, id uint32) int {
	n := 0
	for id != sqlir.InvalidNode && a.Kind(id) == googlesql.ASTNodeKindAstFunctionCall &&
		a.Nodes[id].Flags&sqlir.FlagChainedCall != 0 {
		n++
		id = firstCallArg(a, id)
	}

	return n
}

func checkBQI005Node(ctx *ASTContext, nodeIdx uint32) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	if !chainConvertible(a, nodeIdx) {
		return
	}

	// Only the outermost call of a pyramid reports.
	if parent := a.Nodes[nodeIdx].Parent; parent != sqlir.InvalidNode &&
		a.Kind(parent) == googlesql.ASTNodeKindAstFunctionCall &&
		firstCallArg(a, parent) == nodeIdx && chainConvertible(a, parent) {
		return
	}

	spine, root := bqi005Spine(a, nodeIdx)
	minNesting, minChain := bqi005Thresholds(ctx)
	depth := len(spine) + 1
	links := len(spine) + chainLinks(a, root)
	if len(spine) == 0 || depth < minNesting || links < minChain {
		return
	}

	edits := bqi005Edits(a, spine)
	f := Finding{
		Span: nodeSpan(a, nodeIdx),
		Message: fmt.Sprintf(
			"%d nested function calls read inside-out; use left-to-right chained calls such as x.FN()",
			depth,
		),
	}

	if edits != nil {
		f.Fixes = []FixSpec{{
			Description:   "Rewrite nested calls as a chained call expression",
			Applicability: ApplicabilitySafe,
			Edits:         edits,
		}}
	}

	ctx.Report(f)
}

// bqi005Spine descends from the outermost convertible call through first
// arguments. It returns the calls to rewrite as chain links (outermost first)
// and the chain root kept verbatim: the first non-convertible function call
// reached (aggregate, peer-operand, or already chained call), or else the
// innermost convertible call, whose subject is not a call.
func bqi005Spine(a *sqlir.FlatAST, outer uint32) ([]uint32, uint32) {
	spine := []uint32{outer}
	for {
		cur := spine[len(spine)-1]
		f := firstCallArg(a, cur)
		if chainConvertible(a, f) {
			spine = append(spine, f)

			continue
		}

		if bqi005SafeRoot(a, f) {
			return spine, f
		}

		return spine[:len(spine)-1], cur
	}
}

// bqi005SafeRoot reports whether function call f renders with a trailing ')'
// so appending .NEXT() forms a chained call rather than a qualified function
// name (e.g. paren-less CURRENT_TIMESTAMP -> CURRENT_TIMESTAMP.FN()).
func bqi005SafeRoot(a *sqlir.FlatAST, f uint32) bool {
	if a.Kind(f) != googlesql.ASTNodeKindAstFunctionCall {
		return false
	}

	return strings.HasSuffix(strings.TrimSpace(a.Text(f)), ")")
}

// bqi005Edits turns each F(subject, params...) on the spine into
// subject.F(params...) by deleting "F(" before the subject and replacing the
// tail ", params...)" with ".F(params...)". Multi-part names (SAFE.ROUND,
// NET.HOST) need GoogleSQL's parenthesized form .(SAFE.ROUND)(...). It returns
// nil when stray text (a blanked comment) separates a subject from its comma.
func bqi005Edits(a *sqlir.FlatAST, spine []uint32) []EditSpec {
	edits := make([]EditSpec, 0, 2*len(spine))
	for _, call := range spine {
		fs, fe := exprSpan(a, firstCallArg(a, call))
		callee := a.Nodes[call].FirstChild
		nameText := a.Text(callee)
		if a.PathPartCount(callee) > 1 {
			nameText = "(" + nameText + ")"
		}

		rest := strings.TrimLeft(a.SQL[fe:a.Nodes[call].End], " \t\r\n")
		switch {
		case strings.HasPrefix(rest, ","):
			rest = strings.TrimLeft(rest[1:], " \t\r\n")
		case rest != ")":
			return nil
		}

		edits = append(edits,
			EditSpec{Start: int(a.Nodes[call].Start), End: fs, NewText: ""},
			EditSpec{Start: fe, End: int(a.Nodes[call].End), NewText: "." + nameText + "(" + rest},
		)
	}

	return edits
}

func bqi005Thresholds(ctx *ASTContext) (int, int) {
	minNesting, minChain := bqi005DefaultMinNestingDepth, bqi005DefaultMinChainDepth
	opts := ctx.RuleOptions("BQI005")
	if v, ok := opts.Int("min_nesting_depth"); ok && v >= 1 {
		minNesting = v
	}

	if v, ok := opts.Int("min_chain_depth"); ok && v >= 1 {
		minChain = v
	}

	return minNesting, minChain
}

// --- BQI008: CASE WHEN c THEN a ELSE b END -> IF(c, a, b) ---

func checkBQI008Node(ctx *ASTContext, nodeIdx uint32) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	kids := childList(a, nodeIdx)
	if len(kids) != 3 {
		return
	}

	cs, ce := exprSpan(a, kids[0])
	ts, te := exprSpan(a, kids[1])
	es, ee := exprSpan(a, kids[2])
	n := a.Nodes[nodeIdx]
	fn := formatter.FormatFunction("IF", ctx.PrintOpts)

	// CASE WHEN c THEN a ELSE b END and IF(c, a, b) both yield b when c is
	// FALSE or NULL and coerce a and b to the same common supertype.
	ctx.Report(Finding{
		Span:    nodeSpan(a, nodeIdx),
		Message: "single-branch CASE WHEN c THEN a ELSE b END is clearer as IF(c, a, b)",
		Fixes: []FixSpec{{
			Description:   "Replace CASE expression with " + fn + "(...)",
			Applicability: ApplicabilitySafe,
			Edits: []EditSpec{
				{Start: int(n.Start), End: cs, NewText: fn + "("},
				{Start: ce, End: ts, NewText: ", "},
				{Start: te, End: es, NewText: ", "},
				{Start: ee, End: int(n.End), NewText: ")"},
			},
		}},
	})
}

// --- BQI010: CAST('lit' AS DATE|...) -> DATE 'lit' ---

var (
	reDatePart  = `(\d{4})-(\d{1,2})-(\d{1,2})`
	reTimePart  = `(\d{1,2}):(\d{2}):(\d{2})(?:\.\d{1,6})?`
	reDate      = regexp.MustCompile(`^` + reDatePart + `$`)
	reTime      = regexp.MustCompile(`^` + reTimePart + `$`)
	reDatetime  = regexp.MustCompile(`^` + reDatePart + `(?:[ T]` + reTimePart + `)?$`)
	reTimestamp = regexp.MustCompile(`^` + reDatePart + `(?:[ T]` + reTimePart + `)?(.*)$`)
	// reTZSuffix is the strict subset of GoogleSQL timestamp zone suffixes
	// the typed literal accepts: Z/z or a numeric offset directly after the
	// time, or one space then UTC (no space before a numeric offset).
	reTZSuffix = regexp.MustCompile(`^(?:([Zz])| (UTC)|([+-])(\d{1,2})(?::(\d{2}))?)$`)
	reNumeric  = regexp.MustCompile(`^[+-]?(\d*)(?:\.(\d*))?$`)
)

// typedLiteralKeyword maps a CAST target type to its typed literal keyword.
var typedLiteralKeyword = map[string]string{
	"DATE":       "DATE",
	"DATETIME":   "DATETIME",
	"TIME":       "TIME",
	"TIMESTAMP":  "TIMESTAMP",
	"NUMERIC":    "NUMERIC",
	"DECIMAL":    "NUMERIC",
	"BIGNUMERIC": "BIGNUMERIC",
	"BIGDECIMAL": "BIGNUMERIC",
}

func checkBQI010Node(ctx *ASTContext, nodeIdx uint32) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	n := a.Nodes[nodeIdx]
	if n.Flags&sqlir.FlagSafeCast != 0 {
		return
	}

	kids := childList(a, nodeIdx)
	if len(kids) != 2 || a.Kind(kids[0]) != googlesql.ASTNodeKindAstStringLiteral ||
		a.Kind(kids[1]) != googlesql.ASTNodeKindAstSimpleType {
		return
	}

	comps := childList(a, kids[0])
	typeKids := childList(a, kids[1])
	if len(comps) != 1 || len(typeKids) != 1 || a.Kind(typeKids[0]) != googlesql.ASTNodeKindAstPathExpression {
		return
	}

	parts := a.PathParts(typeKids[0])
	if len(parts) != 1 || a.IsQuoted(typeKids[0]) {
		return
	}

	kw, ok := typedLiteralKeyword[strings.ToUpper(parts[0])]
	if !ok {
		return
	}

	// A chained call on the CAST result ((CAST(...)).FN()) keeps its base.
	if parent := n.Parent; parent != sqlir.InvalidNode && a.Nodes[parent].Flags&sqlir.FlagChainedCall != 0 {
		return
	}

	litText := a.Text(kids[0])
	value, ok := stringLiteralValue(litText)
	if !ok {
		return
	}

	app, ok := typedLiteralApplicability(kw, value)
	if !ok {
		return
	}

	kwText := formatter.FormatKeyword(kw, ctx.PrintOpts)
	desc := "Replace CAST with typed literal " + kwText + " " + litText
	if app != ApplicabilitySafe {
		desc += " (timestamp without explicit UTC offset; verify the session time zone)"
	}

	ctx.Report(Finding{
		Span:    nodeSpan(a, nodeIdx),
		Message: fmt.Sprintf("use the typed literal %s %s instead of CAST(... AS %s)", kw, litText, parts[0]),
		Fixes: []FixSpec{{
			Description:   desc,
			Applicability: app,
			Edits:         []EditSpec{{Start: int(n.Start), End: int(n.End), NewText: kwText + " " + litText}},
		}},
	})
}

// stringLiteralValue extracts the content of a single quoted, double quoted,
// triple quoted, or raw GoogleSQL string literal. Non-raw literals holding
// escape sequences are rejected so validation never sees encoded text.
func stringLiteralValue(lit string) (string, bool) {
	raw := false
	if len(lit) > 0 && (lit[0] == 'r' || lit[0] == 'R') {
		raw = true
		lit = lit[1:]
	}

	var body string
	switch {
	case len(lit) >= 6 && (strings.HasPrefix(lit, `'''`) || strings.HasPrefix(lit, `"""`)):
		q := lit[:3]
		if !strings.HasSuffix(lit, q) {
			return "", false
		}

		body = lit[3 : len(lit)-3]
	case len(lit) >= 2 && (lit[0] == '\'' || lit[0] == '"') && lit[len(lit)-1] == lit[0]:
		body = lit[1 : len(lit)-1]
	default:
		return "", false
	}

	if !raw && strings.ContainsRune(body, '\\') {
		return "", false
	}

	return body, true
}

// typedLiteralApplicability validates value against the canonical literal
// grammar of kw. Values the typed literal might reject at compile time (where
// CAST only fails at run time) or parse differently are not reported.
func typedLiteralApplicability(kw, value string) (Applicability, bool) {
	switch kw {
	case "DATE":
		m := reDate.FindStringSubmatch(value)
		return ApplicabilitySafe, m != nil && validDate(m[1], m[2], m[3])
	case "TIME":
		m := reTime.FindStringSubmatch(value)
		return ApplicabilitySafe, m != nil && validClock(m[1], m[2], m[3])
	case "DATETIME":
		m := reDatetime.FindStringSubmatch(value)
		return ApplicabilitySafe, m != nil && validDate(m[1], m[2], m[3]) && (m[4] == "" || validClock(m[4], m[5], m[6]))
	case "TIMESTAMP":
		return timestampLiteralApplicability(value)
	case "NUMERIC":
		return ApplicabilitySafe, validDecimal(value, 29, 9)
	case "BIGNUMERIC":
		return ApplicabilitySafe, validDecimal(value, 38, 38)
	default:
		return ApplicabilityNone, false
	}
}

// Timestamp range bounds in Unix seconds (0001-01-01 and 9999-12-31 UTC).
const (
	minTimestampUnix = -62135596800
	maxTimestampUnix = 253402300799
	// maxZoneOffsetSecs bounds both numeric offsets (+-14:00) and any session
	// time zone a zoneless literal is interpreted in.
	maxZoneOffsetSecs = 14 * 3600
)

// timestampLiteralApplicability validates value as a TIMESTAMP literal: Safe
// with an explicit zone (which requires a time part), Unsafe without one
// (session time zone), and unreported whenever the analyzer could reject it
// at compile time, including instants pushed out of range by the zone.
func timestampLiteralApplicability(value string) (Applicability, bool) {
	m := reTimestamp.FindStringSubmatch(value)
	if m == nil || !validDate(m[1], m[2], m[3]) || (m[4] != "" && !validClock(m[4], m[5], m[6])) {
		return ApplicabilityNone, false
	}

	y, _ := strconv.Atoi(m[1])
	mo, _ := strconv.Atoi(m[2])
	d, _ := strconv.Atoi(m[3])
	h, _ := strconv.Atoi(m[4])
	mi, _ := strconv.Atoi(m[5])
	sec, _ := strconv.Atoi(m[6])
	local := time.Date(y, time.Month(mo), d, h, mi, sec, 0, time.UTC).Unix()

	if m[7] == "" {
		inRange := local-maxZoneOffsetSecs >= minTimestampUnix && local+maxZoneOffsetSecs <= maxTimestampUnix

		return ApplicabilityUnsafe, inRange
	}

	offset, ok := timestampZoneOffset(m[7])
	if !ok || m[4] == "" {
		return ApplicabilityNone, false
	}

	utc := local - int64(offset)

	return ApplicabilitySafe, utc >= minTimestampUnix && utc <= maxTimestampUnix
}

// timestampZoneOffset parses a strict zone suffix into its UTC offset.
func timestampZoneOffset(suffix string) (int, bool) {
	z := reTZSuffix.FindStringSubmatch(suffix)
	if z == nil {
		return 0, false
	}

	if z[1] != "" || z[2] != "" {
		return 0, true
	}

	hh, _ := strconv.Atoi(z[4])
	mm := 0
	if z[5] != "" {
		mm, _ = strconv.Atoi(z[5])
	}

	secs := hh*3600 + mm*60
	if mm >= 60 || secs > maxZoneOffsetSecs {
		return 0, false
	}

	if z[3] == "-" {
		secs = -secs
	}

	return secs, true
}

func validDate(ys, ms, ds string) bool {
	y, _ := strconv.Atoi(ys)
	m, _ := strconv.Atoi(ms)
	d, _ := strconv.Atoi(ds)
	if y < 1 || m < 1 || m > 12 || d < 1 {
		return false
	}

	t := time.Date(y, time.Month(m), d, 0, 0, 0, 0, time.UTC)

	return t.Year() == y && int(t.Month()) == m && t.Day() == d
}

func validClock(hs, ms, ss string) bool {
	h, _ := strconv.Atoi(hs)
	m, _ := strconv.Atoi(ms)
	s, _ := strconv.Atoi(ss)

	return h < 24 && m < 60 && s < 60
}

func validDecimal(value string, maxInt, maxFrac int) bool {
	m := reNumeric.FindStringSubmatch(value)
	if m == nil || (m[1] == "" && m[2] == "") {
		return false
	}

	return len(strings.TrimLeft(m[1], "0")) <= maxInt && len(m[2]) <= maxFrac
}
