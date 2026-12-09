package sqlir

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/internal/foldkey"
	"github.com/paulourio/bqlang/internal/syntax"
	"github.com/paulourio/bqlang/internal/wasm"
)

var (
	// ErrNilASTNode is returned when a nil ASTNode is passed to extraction.
	ErrNilASTNode = errors.New("sqlir: nil AST node")
	// ErrDebugStringUnsupported is returned when an ASTNode does not expose DebugString.
	ErrDebugStringUnsupported = errors.New("sqlir: AST node does not implement DebugString")
	// ErrInvalidDebugString indicates a structural or validation mismatch while decoding DebugString.
	ErrInvalidDebugString = errors.New("sqlir: invalid DebugString format")
)

var debugNameToKind map[string]googlesql.ASTNodeKind

func init() {
	debugNameToKind = make(map[string]googlesql.ASTNodeKind, NumASTNodeKinds*2)
	debugNameToKind["Fake"] = googlesql.ASTNodeKindAstFake
	debugNameToKind["fake"] = googlesql.ASTNodeKindAstFake
	debugNameToKind["ParenthesizedGraphPathPattern"] = googlesql.ASTNodeKindAstGraphPathPattern
	debugNameToKind["parenthesizedgraphpathpattern"] = googlesql.ASTNodeKindAstGraphPathPattern

	for k := googlesql.ASTNodeKind(2); k <= googlesql.ASTNodeKindKLastAstNodeKind; k++ {
		name := strings.TrimPrefix(k.String(), "ASTNodeKindAst")
		if name != "" {
			debugNameToKind[name] = k
			debugNameToKind[strings.ToLower(name)] = k
		}
	}
}

// ExtractFlatAST converts a parsed statement AST into a pointer-free FlatAST.
// It holds wasm.WithLockErr only around WASM RPCs: one DebugString call for
// any tree shallower than debugChunkDepth, plus one Child/DebugString batch per
// depth-limited subtree for deeper trees (see extractChunked). Decoding and
// token disambiguation run lock-free. wasm.MaybeNudgeGC runs outside the lock.
// If DebugString or decoding fails validation, it falls back to the direct
// wrapper walk inside wasm.WithLockErr.
func ExtractFlatAST(
	stmtSQL string,
	root googlesql.ASTNode,
	tokens []syntax.Token,
	mask syntax.TokenTriggerMask,
) (*FlatAST, error) {
	if isNilASTNode(root) {
		return nil, ErrNilASTNode
	}

	flat, err := extractChunked(stmtSQL, root, tokens, mask, debugChunkDepth, acquireLock)
	wasm.MaybeNudgeGC()

	if err == nil {
		return flat, nil
	}

	flat, fbErr := wasm.WithLockErr(func() (*FlatAST, error) {
		return ExtractFlatASTFallbackLocked(stmtSQL, root, tokens, mask)
	})
	wasm.MaybeNudgeGC()

	return flat, fbErr
}

// ExtractFlatASTLocked converts root into a FlatAST assuming the caller
// already holds wasm.WithLock. It must not call wasm.WithLock* or
// wasm.MaybeNudgeGC.
func ExtractFlatASTLocked(
	stmtSQL string,
	root googlesql.ASTNode,
	tokens []syntax.Token,
	mask syntax.TokenTriggerMask,
) (*FlatAST, error) {
	if isNilASTNode(root) {
		return nil, ErrNilASTNode
	}

	if flat, err := extractChunked(stmtSQL, root, tokens, mask, debugChunkDepth, callerHoldsLock); err == nil {
		return flat, nil
	}

	return ExtractFlatASTFallbackLocked(stmtSQL, root, tokens, mask)
}

// ExtractRawDebugStringLocked invokes the unbounded DebugString(1<<30) on
// root. Its output grows as O(nodes × depth) because every line is indented
// by its depth, so production extraction uses the depth-chunked path instead;
// this entry point exists for decoder tests. Callers must hold wasm.WithLock.
func ExtractRawDebugStringLocked(root googlesql.ASTNode) (string, error) {
	return debugStringDepth(root, 1<<30)
}

func debugStringDepth(root googlesql.ASTNode, maxDepth int32) (string, error) {
	if isNilASTNode(root) {
		return "", ErrNilASTNode
	}

	dumper, ok := root.(interface {
		DebugString(maxDepth int32) (string, error)
	})
	if !ok {
		return "", ErrDebugStringUnsupported
	}

	ds, err := dumper.DebugString(maxDepth)
	if err != nil {
		return "", fmt.Errorf("sqlir: DebugString: %w", err)
	}

	return ds, nil
}

// DecodeDebugString parses complete (unbounded-depth) GoogleSQL
// ASTNode.DebugString output in O(bytes) without regular expressions,
// verifying byte spans and payloads against stmtSQL. Depth-limited output
// containing "Subtree skipped" markers is rejected.
func DecodeDebugString(
	stmtSQL, debugStr string,
	tokens []syntax.Token,
	mask syntax.TokenTriggerMask,
) (*FlatAST, error) {
	if debugStr == "" {
		return nil, fmt.Errorf("%w: empty debug string", ErrInvalidDebugString)
	}

	b := newArenaBuilder(strings.Count(debugStr, "\n") + 1)
	d := chunkDecoder{stmtSQL: stmtSQL, sqlLen: intToUint32(len(stmtSQL))}
	if err := d.decode(b, debugStr, nil); err != nil {
		return nil, err
	}

	if len(b.nodes) == 0 {
		return nil, fmt.Errorf("%w: decoded zero nodes", ErrInvalidDebugString)
	}

	return b.finish(stmtSQL, tokens, mask, false), nil
}

// debugNodeLine is one decoded DebugString node line.
type debugNodeLine struct {
	kind       googlesql.ASTNodeKind
	flags      uint16
	start, end uint32
	payload    string
}

// parseDebugNodeLine decodes the node line whose kind starts at afterIndent.
// rel is the line's depth within its DebugString chunk (it drives line
// boundary checks); abs is the node's depth in the full tree (it selects the
// parent already in b).
func parseDebugNodeLine(
	ds string,
	afterIndent, rel, abs int,
	stmtSQL string,
	sqlLen uint32,
	b *arenaBuilder,
) (debugNodeLine, int, error) {
	kindStr, afterKind := scanASCIIIdent(ds, afterIndent)
	if kindStr == "" || kindStr == "Subtree" {
		return debugNodeLine{}, 0, fmt.Errorf("%w: invalid or truncated node %q", ErrInvalidDebugString, kindStr)
	}

	kind, ok := debugNameToKind[kindStr]
	if !ok {
		kind, ok = foldkey.Lower(debugNameToKind, kindStr)
	}
	if !ok {
		return debugNodeLine{}, 0, fmt.Errorf("%w: unknown node kind %q", ErrInvalidDebugString, kindStr)
	}

	var baseFlags uint16
	if kindStr == "ParenthesizedGraphPathPattern" {
		baseFlags |= FlagParenthesized
	}

	var parentKind googlesql.ASTNodeKind
	var parentStart, parentEnd uint32
	hasParent := abs > 0
	if hasParent {
		pn := b.nodes[b.stack[abs-1]]
		parentKind = googlesql.ASTNodeKind(pn.Kind)
		parentStart = pn.Start
		parentEnd = pn.End
	}

	suffix, start, end, nextPos, err := parseDebugSuffixAndSpan(
		ds, afterKind, rel, kind, stmtSQL, sqlLen,
		parentKind, parentStart, parentEnd, hasParent,
	)
	if err != nil {
		return debugNodeLine{}, 0, err
	}

	flags, payload, ok := parseSingleNodeDebugPayload(kind, baseFlags, suffix, stmtSQL[start:end], parentKind)
	if !ok {
		return debugNodeLine{}, 0, fmt.Errorf("%w: payload mismatch for %s", ErrInvalidDebugString, kindStr)
	}

	return debugNodeLine{kind: kind, flags: flags, start: start, end: end, payload: payload}, nextPos, nil
}

// parseDebugIndent returns the depth encoded by the two-space indentation at
// pos and the offset of the first non-space byte.
func parseDebugIndent(ds string, pos int) (int, int, error) {
	spaces := 0
	for pos+spaces < len(ds) && ds[pos+spaces] == ' ' {
		spaces++
	}

	if spaces%2 != 0 {
		return 0, 0, fmt.Errorf("%w: odd indentation %d", ErrInvalidDebugString, spaces)
	}

	return spaces / 2, pos + spaces, nil
}

func scanASCIIIdent(s string, pos int) (string, int) {
	end := pos
	for end < len(s) {
		c := s[end]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
			end++
		} else {
			break
		}
	}

	return s[pos:end], end
}

func parseDebugSuffixAndSpan(
	ds string,
	pos int,
	depth int,
	kind googlesql.ASTNodeKind,
	stmtSQL string,
	sqlLen uint32,
	parentKind googlesql.ASTNodeKind,
	parentStart uint32,
	parentEnd uint32,
	hasParent bool,
) (string, uint32, uint32, int, error) {
	if pos >= len(ds) {
		return "", 0, 0, 0, fmt.Errorf("%w: unexpected EOF after kind", ErrInvalidDebugString)
	}

	switch ds[pos] {
	case ' ':
		return parseDebugSpaceSuffix(ds, pos, kind, sqlLen)
	case '(':
		if kind == googlesql.ASTNodeKindAstCreateFunctionStatement ||
			kind == googlesql.ASTNodeKindAstCreateProcedureStatement {
			return parseMultiGroupSuffix(ds, pos, sqlLen)
		}

		return parseParenSuffixForward(
			ds, pos, depth, kind, stmtSQL, sqlLen,
			parentKind, parentStart, parentEnd, hasParent,
		)
	default:
		return "", 0, 0, 0, fmt.Errorf("%w: unexpected char %q after kind", ErrInvalidDebugString, ds[pos])
	}
}

func parseDebugSpaceSuffix(
	ds string,
	pos int,
	kind googlesql.ASTNodeKind,
	sqlLen uint32,
) (string, uint32, uint32, int, error) {
	if pos+1 < len(ds) && ds[pos+1] == '[' {
		start, end, nextPos, ok := parseSpanAndNewline(ds, pos+1, sqlLen)
		if !ok {
			return "", 0, 0, 0, fmt.Errorf("%w: invalid span", ErrInvalidDebugString)
		}

		return "", start, end, nextPos, nil
	}

	if kind == googlesql.ASTNodeKindAstDropStatement ||
		kind == googlesql.ASTNodeKindAstExportMetadataStatement {
		return parseDropOrExportSpaceSuffix(ds, pos+1, sqlLen)
	}

	if kind == googlesql.ASTNodeKindAstQuery ||
		kind == googlesql.ASTNodeKindAstGqlMatch ||
		kind == googlesql.ASTNodeKindAstWithClause {
		return parseParenthesizedSpaceModifier(ds, pos+1, kind, sqlLen)
	}

	return "", 0, 0, 0, fmt.Errorf("%w: unexpected space suffix for kind %s", ErrInvalidDebugString, kind)
}

func parseParenthesizedSpaceModifier(
	ds string,
	pos int,
	kind googlesql.ASTNodeKind,
	sqlLen uint32,
) (string, uint32, uint32, int, error) {
	if pos >= len(ds) || ds[pos] != '(' {
		return "", 0, 0, 0, fmt.Errorf("%w: expected '(' space modifier for %s", ErrInvalidDebugString, kind)
	}

	closeIdx := strings.IndexByte(ds[pos+1:], ')')
	if closeIdx < 0 {
		return "", 0, 0, 0, fmt.Errorf("%w: unterminated space modifier for %s", ErrInvalidDebugString, kind)
	}

	afterClose := pos + 1 + closeIdx + 1
	if afterClose >= len(ds) || ds[afterClose] != ' ' {
		return "", 0, 0, 0, fmt.Errorf("%w: missing space after modifier for %s", ErrInvalidDebugString, kind)
	}

	start, end, nextPos, ok := parseSpanAndNewline(ds, afterClose+1, sqlLen)
	if !ok {
		return "", 0, 0, 0, fmt.Errorf("%w: invalid span after space modifier for %s", ErrInvalidDebugString, kind)
	}

	return ds[pos+1 : pos+1+closeIdx], start, end, nextPos, nil
}

func parseDropOrExportSpaceSuffix(ds string, pos int, sqlLen uint32) (string, uint32, uint32, int, error) {
	lineEnd := strings.IndexByte(ds[pos:], '\n')
	if lineEnd < 0 {
		lineEnd = len(ds)
	} else {
		lineEnd += pos
	}

	spanOpen := strings.LastIndex(ds[pos:lineEnd], " [")
	if spanOpen < 0 {
		return "", 0, 0, 0, fmt.Errorf("%w: missing span in drop/export", ErrInvalidDebugString)
	}

	start, end, nextPos, ok := parseSpanAndNewline(ds, pos+spanOpen+1, sqlLen)
	if !ok {
		return "", 0, 0, 0, fmt.Errorf("%w: invalid drop/export span", ErrInvalidDebugString)
	}

	return ds[pos : pos+spanOpen], start, end, nextPos, nil
}

func parseMultiGroupSuffix(ds string, pos int, sqlLen uint32) (string, uint32, uint32, int, error) {
	lineEnd := strings.IndexByte(ds[pos:], '\n')
	if lineEnd < 0 {
		lineEnd = len(ds)
	} else {
		lineEnd += pos
	}

	spanOpen := strings.LastIndex(ds[pos:lineEnd], " [")
	if spanOpen < 0 {
		return "", 0, 0, 0, fmt.Errorf("%w: missing span in create proc/func", ErrInvalidDebugString)
	}

	start, end, nextPos, ok := parseSpanAndNewline(ds, pos+spanOpen+1, sqlLen)
	if !ok {
		return "", 0, 0, 0, fmt.Errorf("%w: invalid create proc/func span", ErrInvalidDebugString)
	}

	return ds[pos : pos+spanOpen], start, end, nextPos, nil
}

func parseParenSuffixForward(
	ds string,
	pos int,
	depth int,
	kind googlesql.ASTNodeKind,
	stmtSQL string,
	sqlLen uint32,
	parentKind googlesql.ASTNodeKind,
	parentStart uint32,
	parentEnd uint32,
	hasParent bool,
) (string, uint32, uint32, int, error) {
	checkParentBounds := hasParent && isMultilineRawLeafKind(kind)
	searchFrom := pos + 1
	for {
		rel := strings.Index(ds[searchFrom:], ") [")
		if rel < 0 {
			return "", 0, 0, 0, fmt.Errorf("%w: unterminated paren payload for %s", ErrInvalidDebugString, kind)
		}

		closeParen := searchFrom + rel
		start, end, nextPos, ok := parseSpanAndNewline(ds, closeParen+2, sqlLen)
		if ok && (!checkParentBounds || (start >= parentStart && end <= parentEnd)) && hasValidNextLineBoundary(ds, nextPos, depth) {
			rawPayload := ds[pos+1 : closeParen]
			if _, _, valid := parseSingleNodeDebugPayload(kind, 0, rawPayload, stmtSQL[start:end], parentKind); valid {
				return rawPayload, start, end, nextPos, nil
			}
		}

		searchFrom = closeParen + 1
	}
}

func isMultilineRawLeafKind(kind googlesql.ASTNodeKind) bool {
	return kind == googlesql.ASTNodeKindAstStringLiteralComponent ||
		kind == googlesql.ASTNodeKindAstBytesLiteralComponent ||
		kind == googlesql.ASTNodeKindAstMacroBody
}

func hasValidNextLineBoundary(ds string, nextPos, curDepth int) bool {
	if nextPos == len(ds) {
		return true
	}

	spaces := 0
	for nextPos+spaces < len(ds) && ds[nextPos+spaces] == ' ' {
		spaces++
	}

	if spaces < 2 || spaces%2 != 0 || spaces/2 > curDepth+1 {
		return false
	}

	after := nextPos + spaces
	if after >= len(ds) {
		return false
	}

	c := ds[after]

	return c >= 'A' && c <= 'Z'
}

func parseSpanAndNewline(ds string, pos int, sqlLen uint32) (uint32, uint32, int, bool) {
	if pos >= len(ds) || ds[pos] != '[' {
		return 0, 0, 0, false
	}

	start, next, ok := parseUint32Digits(ds, pos+1)
	if !ok || next >= len(ds) || ds[next] != '-' {
		return 0, 0, 0, false
	}

	end, next, ok := parseUint32Digits(ds, next+1)
	if !ok || next >= len(ds) || ds[next] != ']' {
		return 0, 0, 0, false
	}

	if start > end || end > sqlLen {
		return 0, 0, 0, false
	}

	next++
	if next < len(ds) {
		if ds[next] != '\n' {
			return 0, 0, 0, false
		}
		next++
	}

	return start, end, next, true
}

func parseUint32Digits(s string, pos int) (uint32, int, bool) {
	if pos >= len(s) || s[pos] < '0' || s[pos] > '9' {
		return 0, pos, false
	}

	var val uint64
	i := pos
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		val = val*10 + uint64(s[i]-'0')
		if val > uint64(^uint32(0)) {
			return 0, i, false
		}
		i++
	}

	return uint32(val), i, true
}

// parseSingleNodeDebugPayload validates rawSuffix (from DebugString) against
// kind and rawSQL, returning canonical NodeFlags and interned payload string.
// It is shared between DebugString decoding and directWalkFallback for rare
// modifier nodes so both paths guarantee identical FlatAST fields.
func parseSingleNodeDebugPayload(
	kind googlesql.ASTNodeKind,
	baseFlags uint16,
	rawSuffix string,
	rawSQL string,
	parentKind googlesql.ASTNodeKind,
) (uint16, string, bool) {
	switch kind {
	case googlesql.ASTNodeKindAstIdentifier:
		idStr, ok := validateIdentifierPayload(rawSuffix, rawSQL, parentKind)
		return baseFlags, idStr, ok

	case googlesql.ASTNodeKindAstStringLiteralComponent,
		googlesql.ASTNodeKindAstBytesLiteralComponent:
		return baseFlags, rawSQL, rawSuffix == rawSQL && isCompleteStringOrBytesToken(kind, rawSQL)

	case googlesql.ASTNodeKindAstIntLiteral,
		googlesql.ASTNodeKindAstFloatLiteral,
		googlesql.ASTNodeKindAstBooleanLiteral,
		googlesql.ASTNodeKindAstNullLiteral:
		if rawSuffix == rawSQL {
			return baseFlags, rawSQL, true
		}
		if parentKind == googlesql.ASTNodeKindAstGroupingSet && isGroupingSetTrailingParens(rawSuffix, rawSQL) {
			return baseFlags, rawSuffix, true
		}

		return 0, "", false

	case googlesql.ASTNodeKindAstStar,
		googlesql.ASTNodeKindAstMacroBody:
		return baseFlags, rawSQL, rawSuffix == rawSQL

	case googlesql.ASTNodeKindAstMaxLiteral:
		return baseFlags, "", rawSuffix == "" && strings.EqualFold(rawSQL, "MAX")

	case googlesql.ASTNodeKindAstIndexAllColumns:
		return baseFlags, "ALL COLUMNS", rawSuffix == "ALL COLUMNS"

	case googlesql.ASTNodeKindAstDateOrTimeLiteral:
		return baseFlags, rawSuffix, isValidDateOrTimeType(rawSuffix)

	case googlesql.ASTNodeKindAstQuery:
		return parseOptionalFlagPayload(baseFlags, rawSuffix, "pivot input", FlagOptionalOrPivot)

	case googlesql.ASTNodeKindAstGqlMatch:
		return parseOptionalFlagPayload(baseFlags, rawSuffix, "optional", FlagOptionalOrPivot)

	case googlesql.ASTNodeKindAstWithClause:
		return parseOptionalFlagPayload(baseFlags, rawSuffix, "recursive", FlagRecursive)

	case googlesql.ASTNodeKindAstGraphPathPattern:
		return baseFlags, "", rawSuffix == ""

	case googlesql.ASTNodeKindAstSelect:
		return parseOptionalFlagPayload(baseFlags, rawSuffix, "distinct=true", FlagDistinct)

	case googlesql.ASTNodeKindAstCastExpression:
		return parseOptionalFlagPayload(baseFlags, rawSuffix, "return_null_on_error=true", FlagSafeCast)

	case googlesql.ASTNodeKindAstFunctionCall:
		return parseFunctionCallPayload(baseFlags, rawSuffix)

	case googlesql.ASTNodeKindAstInExpression:
		return parseNotKeywordPayload(baseFlags, rawSuffix, "IN", "NOT IN")

	case googlesql.ASTNodeKindAstLikeExpression:
		return parseNotKeywordPayload(baseFlags, rawSuffix, "LIKE", "NOT LIKE")

	case googlesql.ASTNodeKindAstBetweenExpression:
		return parseNotKeywordPayload(baseFlags, rawSuffix, "BETWEEN", "NOT BETWEEN")

	case googlesql.ASTNodeKindAstBinaryExpression:
		return parseBinaryOpPayload(baseFlags, rawSuffix)

	case googlesql.ASTNodeKindAstUnaryExpression:
		return baseFlags, rawSuffix, isValidUnaryOp(rawSuffix)

	case googlesql.ASTNodeKindAstBitwiseShiftExpression:
		return baseFlags, rawSuffix, rawSuffix == "<<" || rawSuffix == ">>"

	case googlesql.ASTNodeKindAstQuantifiedComparisonExpression:
		return baseFlags, rawSuffix, isValidQuantifiedOp(rawSuffix)

	case googlesql.ASTNodeKindAstAnySomeAllOp:
		return baseFlags, rawSuffix, isValidAnySomeAllOp(rawSuffix)

	case googlesql.ASTNodeKindAstNullOrder:
		return parseNullOrderPayload(baseFlags, rawSuffix)

	case googlesql.ASTNodeKindAstOrderingExpression,
		googlesql.ASTNodeKindAstGroupingItemOrder,
		googlesql.ASTNodeKindAstPrimaryKeyElement:
		return parseOrderingPayload(baseFlags, rawSuffix)

	case googlesql.ASTNodeKindAstJoin:
		return parseJoinPayload(baseFlags, rawSuffix)

	case googlesql.ASTNodeKindAstSetOperation:
		return parseSetOpPayload(baseFlags, rawSuffix)

	case googlesql.ASTNodeKindAstDropStatement:
		return parseDropStatementPayload(baseFlags, rawSuffix)

	case googlesql.ASTNodeKindAstExportMetadataStatement:
		return baseFlags, rawSuffix, isValidSchemaObjectKind(rawSuffix)

	case googlesql.ASTNodeKindAstCreateIndexStatement:
		return baseFlags, rawSuffix, isValidCreateIndexPayload(rawSuffix)

	case googlesql.ASTNodeKindAstCreateFunctionStatement,
		googlesql.ASTNodeKindAstCreateProcedureStatement:
		return parseCreateMultiGroupPayload(baseFlags, rawSuffix)

	case googlesql.ASTNodeKindAstFunctionParameter:
		return baseFlags, rawSuffix, isValidFunctionParameterPayload(rawSuffix)

	case googlesql.ASTNodeKindAstEmptyRowPattern:
		return parseOptionalFlagPayload(baseFlags, rawSuffix, "parenthesized=true", FlagParenthesized)

	case googlesql.ASTNodeKindAstAuxLoadDataStatement:
		return parseLoadDataPayload(baseFlags, rawSuffix)

	default:
		return parseRemainingModifierPayload(kind, baseFlags, rawSuffix)
	}
}

func parseOptionalFlagPayload(baseFlags uint16, raw, expected string, flag uint16) (uint16, string, bool) {
	if raw == "" {
		return baseFlags, "", true
	}
	if raw == expected {
		return baseFlags | flag, "", true
	}

	return 0, "", false
}

func parseFunctionCallPayload(baseFlags uint16, raw string) (uint16, string, bool) {
	switch raw {
	case "":
		return baseFlags, "", true
	case "distinct=true":
		return baseFlags | FlagDistinct, "", true
	case "is_chained_call=true":
		return baseFlags | FlagChainedCall, "", true
	case "distinct=true, is_chained_call=true":
		return baseFlags | FlagDistinct | FlagChainedCall, "", true
	default:
		return 0, "", false
	}
}

func parseNotKeywordPayload(baseFlags uint16, raw, posStr, negStr string) (uint16, string, bool) {
	switch raw {
	case posStr:
		return baseFlags, "", true
	case negStr:
		return baseFlags | FlagIsNot, "", true
	default:
		return 0, "", false
	}
}

func parseBinaryOpPayload(baseFlags uint16, raw string) (uint16, string, bool) {
	switch raw {
	case "NOT LIKE", "IS NOT", "IS NOT DISTINCT FROM", "IS NOT SOURCE OF", "IS NOT DESTINATION OF":
		return baseFlags | FlagIsNot, raw, true
	case "LIKE", "IS", "=", "!=", "<>", ">", "<", ">=", "<=", "|", "^", "&", "+", "-", "*", "/", "||",
		"IS DISTINCT FROM", "IS SOURCE OF", "IS DESTINATION OF", "<UNKNOWN OPERATOR>":
		return baseFlags, raw, true
	default:
		return 0, "", false
	}
}

func isValidUnaryOp(raw string) bool {
	switch raw {
	case "NOT", "~", "-", "+", "IS UNKNOWN", "IS NOT UNKNOWN", "<UNKNOWN OPERATOR>":
		return true
	default:
		return false
	}
}

func isValidQuantifiedOp(raw string) bool {
	switch raw {
	case "=", "!=", "<>", ">", "<", ">=", "<=", "<UNKNOWN OPERATOR>":
		return true
	default:
		return false
	}
}

func isValidAnySomeAllOp(raw string) bool {
	switch raw {
	case "ANY", "SOME", "ALL", "<UNINITIALIZED ANY/SOME/ALL OPERATOR>":
		return true
	default:
		return false
	}
}

func isValidDateOrTimeType(raw string) bool {
	switch raw {
	case "TYPE_DATE", "TYPE_TIME", "TYPE_DATETIME", "TYPE_TIMESTAMP":
		return true
	default:
		return false
	}
}

func parseNullOrderPayload(baseFlags uint16, raw string) (uint16, string, bool) {
	switch raw {
	case "NULLS FIRST":
		return baseFlags | FlagNullsFirst, "", true
	case "NULLS LAST":
		return baseFlags | FlagNullsLast, "", true
	default:
		return 0, "", false
	}
}

func parseOrderingPayload(baseFlags uint16, raw string) (uint16, string, bool) {
	switch raw {
	case "DESC":
		return baseFlags | FlagOrderDesc, "", true
	case "ASC":
		return baseFlags, "", true
	case "ASC EXPLICITLY":
		return baseFlags | FlagOrderAsc, "", true
	case "UNSPECIFIED":
		return baseFlags, "UNSPECIFIED", true
	default:
		return 0, "", false
	}
}

func parseJoinPayload(baseFlags uint16, raw string) (uint16, string, bool) {
	if raw == "" {
		return baseFlags, "", true
	}

	flags := baseFlags
	rest := raw
	if rest == "NATURAL" {
		return flags | FlagNatural, "", true
	}

	if strings.HasPrefix(rest, "NATURAL, ") {
		flags |= FlagNatural
		rest = rest[len("NATURAL, "):]
	}

	for part := range strings.SplitSeq(rest, ", ") {
		switch part {
		case "COMMA", "CROSS", "FULL", "INNER", "LEFT", "RIGHT", "HASH", "LOOKUP":
		default:
			return 0, "", false
		}
	}

	return flags, rest, true
}

func parseSetOpPayload(baseFlags uint16, raw string) (uint16, string, bool) {
	trimmed := strings.TrimRight(raw, " ")
	if trimmed == "" {
		return 0, "", false
	}

	return baseFlags, trimmed, true
}

func parseDropStatementPayload(baseFlags uint16, raw string) (uint16, string, bool) {
	schemaKind := raw
	var attrs string
	if openIdx := strings.IndexByte(raw, '('); openIdx >= 0 {
		if !strings.HasSuffix(raw, ")") {
			return 0, "", false
		}
		schemaKind = raw[:openIdx]
		attrs = raw[openIdx+1 : len(raw)-1]
	}

	if !isValidSchemaObjectKind(schemaKind) {
		return 0, "", false
	}

	if attrs == "" {
		return baseFlags, schemaKind, true
	}

	flags := baseFlags
	dropMode := ""
	for part := range strings.SplitSeq(attrs, ", ") {
		switch part {
		case "is_if_exists":
			flags |= FlagIfExists
		case "drop_mode=RESTRICT":
			dropMode = "|RESTRICT"
		case "drop_mode=CASCADE":
			dropMode = "|CASCADE"
		default:
			return 0, "", false
		}
	}

	return flags, schemaKind + dropMode, true
}

func isValidSchemaObjectKind(s string) bool {
	switch s {
	case "AGGREGATE FUNCTION", "APPROX VIEW", "CONNECTION", "CONSTANT", "DATABASE",
		"EXTERNAL TABLE", "EXTERNAL SCHEMA", "FUNCTION", "INDEX", "MATERIALIZED VIEW",
		"MODEL", "PROCEDURE", "SCHEMA", "TABLE", "TABLE FUNCTION", "VIEW",
		"PROPERTY GRAPH", "SEQUENCE", "<INVALID SCHEMA OBJECT KIND>":
		return true
	default:
		return false
	}
}

func isValidCreateIndexPayload(s string) bool {
	switch s {
	case "", "UNIQUE", "SEARCH", "VECTOR", "UNIQUE,SEARCH", "UNIQUE,VECTOR":
		return true
	default:
		return false
	}
}

func parseCreateMultiGroupPayload(baseFlags uint16, raw string) (uint16, string, bool) {
	if raw == "" {
		return baseFlags, "", true
	}

	flags := baseFlags
	var extra []string
	i := 0
	for i < len(raw) {
		if raw[i] != '(' {
			return 0, "", false
		}
		closeIdx := strings.IndexByte(raw[i+1:], ')')
		if closeIdx < 0 {
			return 0, "", false
		}

		group := raw[i+1 : i+1+closeIdx]
		var ok bool
		flags, extra, ok = collectCreateModifierGroup(flags, extra, group)
		if !ok {
			return 0, "", false
		}
		i += 1 + closeIdx + 1
	}

	return flags, strings.Join(extra, ", "), true
}

func collectCreateModifierGroup(flags uint16, extra []string, group string) (uint16, []string, bool) {
	for part := range strings.SplitSeq(group, ", ") {
		switch part {
		case "is_temp":
			flags |= FlagTemp
		case "is_or_replace":
			flags |= FlagOrReplace
		case "is_if_not_exists":
			flags |= FlagIfExists
		case "recursive":
			flags |= FlagRecursive
		case "is_private", "is_public", "is_aggregate=true",
			"SQL SECURITY INVOKER", "SQL SECURITY DEFINER",
			"EXTERNAL SECURITY INVOKER", "EXTERNAL SECURITY DEFINER",
			"DETERMINISTIC", "NOT DETERMINISTIC", "VOLATILE", "STABLE", "IMMUTABLE":
			extra = append(extra, part)
		default:
			return 0, nil, false
		}
	}

	return flags, extra, true
}

func isValidFunctionParameterPayload(raw string) bool {
	if raw == "" {
		return true
	}

	if !hasBalancedParensIgnoringBackticks(raw) {
		return false
	}

	if prefix, _, hasDV := strings.Cut(raw, "default_value=("); hasDV {
		if prefix != "" && !strings.HasSuffix(prefix, ", ") {
			return false
		}
		if !strings.HasSuffix(raw, ")") {
			return false
		}

		if prefix != "" {
			return isValidFunctionParamAttrs(strings.TrimSuffix(prefix, ", "))
		}

		return true
	}

	return isValidFunctionParamAttrs(raw)
}

func isValidFunctionParamAttrs(attrs string) bool {
	for part := range strings.SplitSeq(attrs, ", ") {
		switch part {
		case "is_not_aggregate=true", "mode=IN", "mode=OUT", "mode=INOUT":
		default:
			return false
		}
	}

	return true
}

func hasBalancedParensIgnoringBackticks(s string) bool {
	depth := 0
	inBacktick := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '\\' && inBacktick && i+1 < len(s) {
			i++
			continue
		}
		if c == '`' {
			inBacktick = !inBacktick
			continue
		}
		if inBacktick {
			continue
		}
		switch c {
		case '(':
			depth++
		case ')':
			depth--
			if depth < 0 {
				return false
			}
		default:
		}
	}

	return depth == 0 && !inBacktick
}

func parseLoadDataPayload(baseFlags uint16, raw string) (uint16, string, bool) {
	switch raw {
	case "into", "overwrite", "unspecified":
		return baseFlags, raw, true
	case "into, is_temp":
		return baseFlags | FlagTemp, "into", true
	case "overwrite, is_temp":
		return baseFlags | FlagTemp, "overwrite", true
	case "unspecified, is_temp":
		return baseFlags | FlagTemp, "unspecified", true
	default:
		return 0, "", false
	}
}

func parseRemainingModifierPayload(
	kind googlesql.ASTNodeKind,
	baseFlags uint16,
	raw string,
) (uint16, string, bool) {
	if isCreateStatementWithBaseModifiers(kind) {
		if raw == "" {
			return baseFlags, "", true
		}

		return parseCreateMultiGroupPayload(baseFlags, "("+raw+")")
	}

	if isIfExistsOrNotExistsNode(kind) {
		switch raw {
		case "":
			return baseFlags, "", true
		case "is_if_exists", "is_if_not_exists":
			return baseFlags | FlagIfExists, "", true
		default:
			return 0, "", false
		}
	}

	if raw == "" {
		return baseFlags, "", true
	}

	return parseSingleValueModifierPayload(kind, baseFlags, raw)
}

func parseSingleValueModifierPayload(kind googlesql.ASTNodeKind, baseFlags uint16, raw string) (uint16, string, bool) {
	switch kind {
	case googlesql.ASTNodeKindAstSelectAs,
		googlesql.ASTNodeKindAstGroupBy,
		googlesql.ASTNodeKindAstUnpivotClause,
		googlesql.ASTNodeKindAstParameterExpr,
		googlesql.ASTNodeKindAstWindowFrame,
		googlesql.ASTNodeKindAstWindowFrameExpr,
		googlesql.ASTNodeKindAstExpressionSubquery,
		googlesql.ASTNodeKindAstInsertStatement,
		googlesql.ASTNodeKindAstOnConflictClause,
		googlesql.ASTNodeKindAstMergeAction,
		googlesql.ASTNodeKindAstMergeWhenClause,
		googlesql.ASTNodeKindAstBoundedQuantifier,
		googlesql.ASTNodeKindAstFixedQuantifier,
		googlesql.ASTNodeKindAstSymbolQuantifier,
		googlesql.ASTNodeKindAstGeneratedColumnInfo,
		googlesql.ASTNodeKindAstPrimaryKeyColumnAttribute,
		googlesql.ASTNodeKindAstPrimaryKey,
		googlesql.ASTNodeKindAstCheckConstraint,
		googlesql.ASTNodeKindAstForeignKeyReference,
		googlesql.ASTNodeKindAstForeignKeyActions,
		googlesql.ASTNodeKindAstColumnPosition,
		googlesql.ASTNodeKindAstFilterFieldsArg,
		googlesql.ASTNodeKindAstRevokeFromClause,
		googlesql.ASTNodeKindAstGraphNodeTableReference,
		googlesql.ASTNodeKindAstGraphLabelOperation,
		googlesql.ASTNodeKindAstAuxLoadDataPartitionsClause:
		return baseFlags, raw, true
	default:
		return 0, "", false
	}
}

func isCreateStatementWithBaseModifiers(kind googlesql.ASTNodeKind) bool {
	switch kind {
	case googlesql.ASTNodeKindAstCreateConnectionStatement,
		googlesql.ASTNodeKindAstCreateConstantStatement,
		googlesql.ASTNodeKindAstCreateDatabaseStatement,
		googlesql.ASTNodeKindAstCreateSchemaStatement,
		googlesql.ASTNodeKindAstCreateExternalSchemaStatement,
		googlesql.ASTNodeKindAstCreateModelStatement,
		googlesql.ASTNodeKindAstCreateSnapshotStatement,
		googlesql.ASTNodeKindAstCreateSnapshotTableStatement,
		googlesql.ASTNodeKindAstCreateEntityStatement,
		googlesql.ASTNodeKindAstCreatePrivilegeRestrictionStatement,
		googlesql.ASTNodeKindAstCreateRowAccessPolicyStatement,
		googlesql.ASTNodeKindAstCreateTableStatement,
		googlesql.ASTNodeKindAstCreateExternalTableStatement,
		googlesql.ASTNodeKindAstCreateTableFunctionStatement,
		googlesql.ASTNodeKindAstCreatePropertyGraphStatement,
		googlesql.ASTNodeKindAstCreateSequenceStatement,
		googlesql.ASTNodeKindAstCreateViewStatement,
		googlesql.ASTNodeKindAstCreateMaterializedViewStatement,
		googlesql.ASTNodeKindAstCreateApproxViewStatement:
		return true
	default:
		return false
	}
}

func isIfExistsOrNotExistsNode(kind googlesql.ASTNodeKind) bool {
	switch kind {
	case googlesql.ASTNodeKindAstDropEntityStatement,
		googlesql.ASTNodeKindAstDropFunctionStatement,
		googlesql.ASTNodeKindAstDropTableFunctionStatement,
		googlesql.ASTNodeKindAstDropRowAccessPolicyStatement,
		googlesql.ASTNodeKindAstDropSearchIndexStatement,
		googlesql.ASTNodeKindAstDropMaterializedViewStatement,
		googlesql.ASTNodeKindAstDropSnapshotTableStatement,
		googlesql.ASTNodeKindAstDropVectorIndexStatement,
		googlesql.ASTNodeKindAstAlterConnectionStatement,
		googlesql.ASTNodeKindAstAlterDatabaseStatement,
		googlesql.ASTNodeKindAstAlterSchemaStatement,
		googlesql.ASTNodeKindAstAlterExternalSchemaStatement,
		googlesql.ASTNodeKindAstAlterTableStatement,
		googlesql.ASTNodeKindAstAlterViewStatement,
		googlesql.ASTNodeKindAstAlterMaterializedViewStatement,
		googlesql.ASTNodeKindAstAlterApproxViewStatement,
		googlesql.ASTNodeKindAstAlterModelStatement,
		googlesql.ASTNodeKindAstAlterPrivilegeRestrictionStatement,
		googlesql.ASTNodeKindAstAlterRowAccessPolicyStatement,
		googlesql.ASTNodeKindAstAlterEntityStatement,
		googlesql.ASTNodeKindAstAlterIndexStatement,
		googlesql.ASTNodeKindAstAlterSequenceStatement,
		googlesql.ASTNodeKindAstAlterSubEntityAction,
		googlesql.ASTNodeKindAstDropSubEntityAction,
		googlesql.ASTNodeKindAstDropConstraintAction,
		googlesql.ASTNodeKindAstDropPrimaryKeyAction,
		googlesql.ASTNodeKindAstAlterConstraintSetOptionsAction,
		googlesql.ASTNodeKindAstAlterConstraintEnforcementAction,
		googlesql.ASTNodeKindAstAlterColumnOptionsAction,
		googlesql.ASTNodeKindAstAlterColumnTypeAction,
		googlesql.ASTNodeKindAstAlterColumnSetDefaultAction,
		googlesql.ASTNodeKindAstAlterColumnDropDefaultAction,
		googlesql.ASTNodeKindAstAlterColumnDropNotNullAction,
		googlesql.ASTNodeKindAstAlterColumnDropGeneratedAction,
		googlesql.ASTNodeKindAstAlterColumnSetGeneratedAction,
		googlesql.ASTNodeKindAstDropColumnAction,
		googlesql.ASTNodeKindAstRenameColumnAction,
		googlesql.ASTNodeKindAstAddSubEntityAction,
		googlesql.ASTNodeKindAstAddConstraintAction,
		googlesql.ASTNodeKindAstAddColumnAction,
		googlesql.ASTNodeKindAstAddColumnIdentifierAction:
		return true
	default:
		return false
	}
}

func isCompleteStringOrBytesToken(kind googlesql.ASTNodeKind, rawSQL string) bool {
	if rawSQL == "" {
		return false
	}

	toks, _ := syntax.ScanWithFlags(rawSQL)
	if len(toks) != 1 {
		return false
	}

	tok := toks[0]
	if tok.Mode != syntax.ModeSQL || tok.Unclosed || int(tok.Start) != 0 || int(tok.End) != len(rawSQL) {
		return false
	}

	if kind == googlesql.ASTNodeKindAstStringLiteralComponent {
		return tok.Kind == syntax.TokenString
	}

	return tok.Kind == syntax.TokenBytes
}

func isGroupingSetTrailingParens(rawSuffix, rawSQL string) bool {
	if rawSuffix == "" || !strings.HasPrefix(rawSQL, rawSuffix) {
		return false
	}

	rest := rawSQL[len(rawSuffix):]
	toks, _ := syntax.ScanWithFlags(rest)
	hasCloseParen := false
	for _, tok := range toks {
		if tok.IsTrivia() {
			continue
		}
		if tok.Mode != syntax.ModeSQL || tok.Kind != syntax.TokenPunct || tok.Text(rest) != ")" {
			return false
		}
		hasCloseParen = true
	}

	return hasCloseParen
}

func validateIdentifierPayload(payload, rawSQL string, parentKind googlesql.ASTNodeKind) (string, bool) {
	if payload == "" || rawSQL == "" {
		return "", false
	}

	payloadID, ok := decodeIdentifierText(payload)
	if !ok {
		return "", false
	}

	rawID, ok := decodeIdentifierText(rawSQL)
	if !ok {
		return "", false
	}

	if payloadID == rawID {
		return payloadID, true
	}

	if rawSQL[0] == '`' {
		return "", false
	}

	toks, _ := syntax.ScanWithFlags(rawSQL)
	if !allSQLTokensClosed(toks) {
		return "", false
	}

	if joined, ok := joinIdentTokens(rawSQL, toks); ok && strings.EqualFold(payloadID, joined) {
		return payloadID, true
	}

	if parentKind == googlesql.ASTNodeKindAstPathExpression && strings.ContainsAny(rawSQL, ".-") {
		if matchPathSegmentToken(payloadID, rawSQL, toks) {
			return payloadID, true
		}
	}

	return "", false
}

func allSQLTokensClosed(toks []syntax.Token) bool {
	if len(toks) == 0 {
		return false
	}

	for _, tok := range toks {
		if tok.Mode != syntax.ModeSQL || tok.Unclosed || tok.Kind == syntax.TokenInvalid {
			return false
		}
	}

	return true
}

func joinIdentTokens(rawSQL string, toks []syntax.Token) (string, bool) {
	var b strings.Builder
	count := 0
	for _, tok := range toks {
		if tok.IsTrivia() {
			continue
		}
		if tok.Kind != syntax.TokenIdent {
			return "", false
		}
		if count > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(tok.Text(rawSQL))
		count++
	}

	return b.String(), count > 0
}

type pathSegmentMatcher struct {
	payloadID     string
	cur           strings.Builder
	segTokCount   int
	segIsBacktick bool
	prevEnd       int
}

func (m *pathSegmentMatcher) flushAndMatch() bool {
	if m.segTokCount == 0 {
		return false
	}

	seg := m.cur.String()
	m.cur.Reset()
	wasBacktick := m.segIsBacktick
	wasSingle := m.segTokCount == 1
	m.segTokCount = 0
	m.segIsBacktick = false
	m.prevEnd = -1

	if wasBacktick {
		if !wasSingle {
			return false
		}
		decoded, ok := decodeIdentifierText(seg)

		return ok && decoded == m.payloadID
	}

	return seg == m.payloadID
}

func (m *pathSegmentMatcher) feedToken(rawSQL string, tok syntax.Token) (matched, ok bool) {
	txt := tok.Text(rawSQL)
	if tok.Kind == syntax.TokenPunct && txt == "." {
		return m.flushAndMatch(), true
	}

	if tok.Kind == syntax.TokenNumber && strings.ContainsRune(txt, '.') {
		return m.feedDottedNumber(tok, txt)
	}

	if !isAllowedPathSegmentToken(tok.Kind, txt) || (m.segTokCount > 0 && m.prevEnd != int(tok.Start)) {
		return false, false
	}

	if tok.Kind == syntax.TokenBacktickIdent {
		m.segIsBacktick = true
	}
	m.cur.WriteString(txt)
	m.segTokCount++
	m.prevEnd = int(tok.End)

	return false, true
}

func (m *pathSegmentMatcher) feedDottedNumber(tok syntax.Token, txt string) (matched, ok bool) {
	before, after, _ := strings.Cut(txt, ".")
	if m.cur.Len() > 0 && m.prevEnd != int(tok.Start) {
		return false, false
	}

	m.cur.WriteString(before)
	m.segTokCount++
	if m.flushAndMatch() {
		return true, true
	}

	if after != "" {
		m.cur.WriteString(after)
		m.segTokCount = 1
		m.prevEnd = int(tok.End)
	}

	return false, true
}

func matchPathSegmentToken(payloadID, rawSQL string, toks []syntax.Token) bool {
	m := pathSegmentMatcher{payloadID: payloadID, prevEnd: -1}
	for _, tok := range toks {
		if tok.IsTrivia() {
			continue
		}
		matched, ok := m.feedToken(rawSQL, tok)
		if !ok {
			return false
		}
		if matched {
			return true
		}
	}

	return m.flushAndMatch()
}

func isAllowedPathSegmentToken(kind syntax.TokenKind, text string) bool {
	switch kind {
	case syntax.TokenIdent, syntax.TokenBacktickIdent, syntax.TokenNumber:
		return true
	case syntax.TokenOperator:
		return text == "-"
	default:
		return false
	}
}

func decodeIdentifierText(s string) (string, bool) {
	return syntax.UnquoteBacktick(s)
}

func unescapeGoogleSQL(s string) (string, bool) {
	return syntax.UnescapeGoogleSQL(s)
}

func unescapeGoogleSQLBytes(s string) (string, bool) {
	return syntax.UnescapeGoogleSQLBytes(s)
}

// disambiguateWithTokens resolves information lost in DebugString using the
// statement-local []syntax.Token stream (zero WASM RPCs):
//   - FlagOrderAsc on explicit ASC ordering items
//   - FlagOuterJoin on JOINs with explicit OUTER keyword
//   - FlagParenthesized on parenthesized expressions/queries
func disambiguateWithTokens(a *FlatAST) {
	if a == nil || len(a.Nodes) == 0 || len(a.Tokens) == 0 {
		return
	}

	for i := range a.Nodes {
		id := uint32(i)
		kind := googlesql.ASTNodeKind(a.Nodes[i].Kind)

		switch kind {
		case googlesql.ASTNodeKindAstOrderingExpression,
			googlesql.ASTNodeKindAstGroupingItemOrder,
			googlesql.ASTNodeKindAstPrimaryKeyElement:
			disambiguateOrderAsc(a, id)
		case googlesql.ASTNodeKindAstJoin:
			disambiguateJoinOuter(a, id)
		case googlesql.ASTNodeKindAstGraphIsLabeledPredicate:
			disambiguateGraphIsLabeled(a, id)
		case googlesql.ASTNodeKindAstGraphEdgePattern:
			disambiguateGraphEdgeOrientation(a, id)
		case googlesql.ASTNodeKindAstRowPatternAnchor:
			disambiguateRowPatternAnchor(a, id)
		case googlesql.ASTNodeKindAstRowPatternOperation:
			disambiguateRowPatternOperation(a, id)
		default:
		}

		if !a.UsedFallback {
			disambiguateParenthesized(a, id, kind)
		}
	}
}

func disambiguateOrderAsc(a *FlatAST, id uint32) {
	n := a.Nodes[id]
	if (n.Flags & (FlagOrderDesc | FlagOrderAsc)) != 0 {
		return
	}

	start := int(n.Start)
	end := int(n.End)
	if start >= end || end > len(a.SQL) {
		return
	}

	_, tokIdx, ok := syntax.TokenAt(a.Tokens, start)
	if !ok {
		return
	}

	for i := tokIdx; i < len(a.Tokens); i++ {
		tok := a.Tokens[i]
		if int(tok.Start) >= end {
			break
		}
		if tok.Mode != syntax.ModeSQL || tok.Kind != syntax.TokenIdent {
			continue
		}
		if offsetInAnyChild(a, id, intToUint32(int(tok.Start))) {
			continue
		}
		if strings.EqualFold(tok.Text(a.SQL), "ASC") {
			a.Nodes[id].Flags |= FlagOrderAsc
			return
		}
	}
}

func offsetInAnyChild(a *FlatAST, parent, off uint32) bool {
	for c := a.Nodes[parent].FirstChild; c != InvalidNode; c = a.Nodes[c].NextSibling {
		cn := a.Nodes[c]
		if off >= cn.Start && off < cn.End {
			return true
		}
	}

	return false
}

func disambiguateGraphIsLabeled(a *FlatAST, id uint32) {
	if a.UsedFallback || (a.Nodes[id].Flags&FlagIsNot) != 0 {
		return
	}
	n := a.Nodes[id]
	start, end := int(n.Start), int(n.End)
	if start >= end || end > len(a.SQL) {
		return
	}
	_, tokIdx, ok := syntax.TokenAt(a.Tokens, start)
	if !ok {
		return
	}
	for i := tokIdx; i < len(a.Tokens); i++ {
		tok := a.Tokens[i]
		if int(tok.Start) >= end {
			break
		}
		if tok.Mode != syntax.ModeSQL || tok.Kind != syntax.TokenIdent {
			continue
		}
		if offsetInAnyChild(a, id, intToUint32(int(tok.Start))) {
			continue
		}
		if strings.EqualFold(tok.Text(a.SQL), "NOT") {
			a.Nodes[id].Flags |= FlagIsNot
			return
		}
	}
}

func disambiguateGraphEdgeOrientation(a *FlatAST, id uint32) {
	if a.UsedFallback || a.Nodes[id].Reserved != 0 {
		return
	}
	n := a.Nodes[id]
	start, end := int(n.Start), int(n.End)
	if start >= end || end > len(a.SQL) {
		return
	}
	_, tokIdx, ok := syntax.TokenAt(a.Tokens, start)
	if !ok {
		return
	}
	for i := tokIdx; i < len(a.Tokens); i++ {
		tok := a.Tokens[i]
		if int(tok.Start) >= end {
			break
		}
		if tok.Mode != syntax.ModeSQL || tok.IsTrivia() {
			continue
		}
		if offsetInAnyChild(a, id, intToUint32(int(tok.Start))) {
			continue
		}
		txt := tok.Text(a.SQL)
		if strings.HasPrefix(txt, "<") {
			a.Nodes[id].Reserved = uint32(googlesql.ASTGraphEdgePatternEnums_EdgeOrientationLeft)
			return
		}
		if strings.HasSuffix(txt, ">") {
			a.Nodes[id].Reserved = uint32(googlesql.ASTGraphEdgePatternEnums_EdgeOrientationRight)
			return
		}
	}
	a.Nodes[id].Reserved = uint32(googlesql.ASTGraphEdgePatternEnums_EdgeOrientationAny)
}

func disambiguateRowPatternAnchor(a *FlatAST, id uint32) {
	if a.UsedFallback || a.Nodes[id].Reserved != 0 {
		return
	}
	n := a.Nodes[id]
	start, end := int(n.Start), int(n.End)
	if start >= end || end > len(a.SQL) {
		return
	}
	idx := nextNonTriviaSQLToken(a.Tokens, start, end)
	if idx < 0 {
		return
	}
	switch a.Tokens[idx].Text(a.SQL) {
	case "^":
		a.Nodes[id].Reserved = uint32(googlesql.ASTRowPatternAnchorEnums_AnchorStart)
	case "$":
		a.Nodes[id].Reserved = uint32(googlesql.ASTRowPatternAnchorEnums_AnchorEnd)
	}
}

func disambiguateRowPatternOperation(a *FlatAST, id uint32) {
	if a.UsedFallback || a.Nodes[id].Reserved != 0 {
		return
	}

	n := a.Nodes[id]
	start, end := int(n.Start), int(n.End)
	if start >= end || end > len(a.SQL) {
		return
	}

	if op, ok := rowPatternPrefixOp(a, start, end); ok {
		a.Nodes[id].Reserved = op

		return
	}

	if hasTopLevelPipeToken(a, id, start, end) {
		a.Nodes[id].Reserved = uint32(googlesql.ASTRowPatternOperationEnums_OperationTypeAlternate)

		return
	}

	a.Nodes[id].Reserved = uint32(googlesql.ASTRowPatternOperationEnums_OperationTypeConcat)
}

func rowPatternPrefixOp(a *FlatAST, start, end int) (uint32, bool) {
	firstIdx := nextNonTriviaSQLToken(a.Tokens, start, end)
	if firstIdx < 0 {
		return 0, false
	}

	firstTxt := a.Tokens[firstIdx].Text(a.SQL)
	if strings.EqualFold(firstTxt, "PERMUTE") {
		return uint32(googlesql.ASTRowPatternOperationEnums_OperationTypePermute), true
	}

	if firstTxt == "{" || firstTxt == "{-" {
		return uint32(googlesql.ASTRowPatternOperationEnums_OperationTypeExclude), true
	}

	return 0, false
}

func hasTopLevelPipeToken(a *FlatAST, id uint32, start, end int) bool {
	_, tokIdx, ok := syntax.TokenAt(a.Tokens, start)
	if !ok {
		return false
	}

	for i := tokIdx; i < len(a.Tokens); i++ {
		tok := a.Tokens[i]
		if int(tok.Start) >= end {
			return false
		}

		if tok.Mode != syntax.ModeSQL || tok.IsTrivia() || offsetInAnyChild(a, id, intToUint32(int(tok.Start))) {
			continue
		}

		if tok.Text(a.SQL) == "|" {
			return true
		}
	}

	return false
}

func disambiguateJoinOuter(a *FlatAST, id uint32) {
	if a.Payload(id) == "COMMA" {
		return
	}

	lhs := a.Nodes[id].FirstChild
	if lhs == InvalidNode {
		return
	}

	searchStart := int(a.Nodes[lhs].End)
	if googlesql.ASTNodeKind(a.Nodes[lhs].Kind) == googlesql.ASTNodeKindAstPipeJoinLhsPlaceholder {
		searchStart = int(a.Nodes[id].Start)
	}

	rhs := findJoinRHS(a, id, lhs)
	if rhs == InvalidNode {
		return
	}

	searchEnd := int(a.Nodes[rhs].Start)
	if searchStart >= searchEnd || searchEnd > len(a.SQL) {
		return
	}

	_, tokIdx, ok := syntax.TokenAt(a.Tokens, searchStart)
	if !ok {
		return
	}

	for i := tokIdx; i < len(a.Tokens); i++ {
		tok := a.Tokens[i]
		if int(tok.Start) >= searchEnd {
			break
		}
		if tok.Mode != syntax.ModeSQL || tok.Kind != syntax.TokenIdent {
			continue
		}
		if offsetInJoinHint(a, id, intToUint32(int(tok.Start))) {
			continue
		}
		if strings.EqualFold(tok.Text(a.SQL), "OUTER") {
			a.Nodes[id].Flags |= FlagOuterJoin
			return
		}
	}
}

func offsetInJoinHint(a *FlatAST, joinID, off uint32) bool {
	for c := a.Nodes[joinID].FirstChild; c != InvalidNode; c = a.Nodes[c].NextSibling {
		cn := a.Nodes[c]
		if googlesql.ASTNodeKind(cn.Kind) == googlesql.ASTNodeKindAstLocation {
			continue
		}
		if off >= cn.Start && off < cn.End {
			return true
		}
	}

	return false
}

func findJoinRHS(a *FlatAST, joinID, lhs uint32) uint32 {
	for c := a.Nodes[lhs].NextSibling; c != InvalidNode; c = a.Nodes[c].NextSibling {
		ck := googlesql.ASTNodeKind(a.Nodes[c].Kind)
		if ck == googlesql.ASTNodeKindAstHint || ck == googlesql.ASTNodeKindAstLocation {
			continue
		}
		if c != joinID {
			return c
		}
	}

	return InvalidNode
}

func disambiguateParenthesized(a *FlatAST, id uint32, kind googlesql.ASTNodeKind) {
	if kind == googlesql.ASTNodeKindAstGraphPathPattern || (a.Nodes[id].Flags&FlagParenthesized) != 0 {
		return
	}

	if kind == googlesql.ASTNodeKindAstSubpipeline {
		disambiguateParenthesizedSubpipeline(a, id)
		return
	}

	n := a.Nodes[id]
	if n.Parent == InvalidNode || n.Start >= n.End || int(n.End) > len(a.SQL) {
		return
	}

	if kind == googlesql.ASTNodeKindAstQuery && handleSpecialQueryParens(a, id, n) {
		return
	}

	if !canCarryImplicitParens(kind) {
		return
	}

	parent := a.Nodes[n.Parent]
	leftIdx, rightIdx := findSurroundingParenTokens(a, n, parent)
	if leftIdx < 0 || rightIdx < 0 {
		return
	}

	parentKind := googlesql.ASTNodeKind(parent.Kind)
	if (ownsParensDirectly(parentKind) ||
		isQuantifiedQueryWrapper(a, n.Parent, parentKind, kind) ||
		isInsertOnConflictQuery(a, n.Parent, parentKind, kind) ||
		(parentKind == googlesql.ASTNodeKindAstInList &&
			kind == googlesql.ASTNodeKindAstExpressionSubquery &&
			a.Payload(id) == "")) &&
		parentOwnsChildParens(a, n.Parent, id, parentKind, leftIdx, rightIdx) {
		return
	}

	a.Nodes[id].Flags |= FlagParenthesized
}

func disambiguateParenthesizedSubpipeline(a *FlatAST, id uint32) {
	n := a.Nodes[id]
	if n.Start >= n.End || int(n.End) > len(a.SQL) {
		return
	}

	firstIdx := nextNonTriviaSQLToken(a.Tokens, int(n.Start), int(n.End))
	if firstIdx >= 0 && a.Tokens[firstIdx].Text(a.SQL) == "(" {
		a.Nodes[id].Flags |= FlagParenthesized
	}
}

func handleSpecialQueryParens(a *FlatAST, id uint32, n FlatASTNode) bool {
	parent := a.Nodes[n.Parent]
	parentKind := googlesql.ASTNodeKind(parent.Kind)

	switch parentKind {
	case googlesql.ASTNodeKindAstTableSubquery:
		return true
	case googlesql.ASTNodeKindAstExpressionSubquery:
		return a.Payload(n.Parent) == ""
	case googlesql.ASTNodeKindAstQuery:
		return hasPipeOperatorChild(a, n.Parent)
	case googlesql.ASTNodeKindAstPipeSetOperation,
		googlesql.ASTNodeKindAstPipeRecursiveUnion:
		a.Nodes[id].Flags |= FlagParenthesized
		return true
	case googlesql.ASTNodeKindAstAliasedQuery:
		if hasDoubleWrappedParens(a, int(n.Start), int(n.End)) {
			a.Nodes[id].Flags |= FlagParenthesized
		}
		return true
	default:
		return false
	}
}

func hasPipeOperatorChild(a *FlatAST, queryID uint32) bool {
	for c := a.Nodes[queryID].FirstChild; c != InvalidNode; c = a.Nodes[c].NextSibling {
		if strings.HasPrefix(a.Kind(c).String(), "ASTNodeKindAstPipe") {
			return true
		}
	}

	return false
}

func hasDoubleWrappedParens(a *FlatAST, start, end int) bool {
	outerOpen := nextNonTriviaSQLToken(a.Tokens, start, end)
	outerClose := prevNonTriviaSQLToken(a.Tokens, end, start)
	if outerOpen < 0 || outerClose <= outerOpen ||
		a.Tokens[outerOpen].Text(a.SQL) != "(" || a.Tokens[outerClose].Text(a.SQL) != ")" {
		return false
	}

	innerOpen := nextNonTriviaSQLToken(a.Tokens, int(a.Tokens[outerOpen].End), int(a.Tokens[outerClose].Start))
	if innerOpen < 0 || a.Tokens[innerOpen].Text(a.SQL) != "(" {
		return false
	}

	innerClose := findMatchingCloseParen(a, innerOpen, int(a.Tokens[outerClose].Start))

	return innerClose >= 0 && nextNonTriviaSQLToken(a.Tokens, int(a.Tokens[innerClose].End), int(a.Tokens[outerClose].Start)) < 0
}

func findSurroundingParenTokens(a *FlatAST, n, parent FlatASTNode) (int, int) {
	leftIdx := prevNonTriviaSQLToken(a.Tokens, int(n.Start), int(parent.Start))
	if leftIdx < 0 || a.Tokens[leftIdx].Text(a.SQL) != "(" {
		return -1, -1
	}

	rightIdx := nextNonTriviaSQLToken(a.Tokens, int(n.End), int(parent.End))
	if rightIdx >= 0 && a.Tokens[rightIdx].Text(a.SQL) == ")" {
		return leftIdx, rightIdx
	}

	if rightIdx < 0 && n.End == parent.End {
		// GoogleSQL's grouping_set rule uses WithEndLocation($1, @$) so the child
		// expression span includes the trailing ')'.
		if googlesql.ASTNodeKind(parent.Kind) == googlesql.ASTNodeKindAstGroupingSet {
			if closeIdx := findMatchingCloseParen(a, leftIdx, int(n.End)); closeIdx >= 0 {
				return leftIdx, closeIdx
			}
		}

		// GoogleSQL's 2-arg ExtendNodeRight(parent, child) (such as
		// partition_by_clause_prefix) extends parent.End only to child.End,
		// leaving a parenthesized trailing child's closing ')' immediately
		// after parent.End.
		if afterIdx := nextNonTriviaSQLToken(a.Tokens, int(n.End), len(a.SQL)); afterIdx >= 0 &&
			a.Tokens[afterIdx].Text(a.SQL) == ")" {
			return leftIdx, afterIdx
		}
	}

	return -1, -1
}

func isQuantifiedQueryWrapper(
	a *FlatAST,
	parentID uint32,
	parentKind googlesql.ASTNodeKind,
	childKind googlesql.ASTNodeKind,
) bool {
	if parentKind != googlesql.ASTNodeKindAstQuery || childKind != googlesql.ASTNodeKindAstQuery {
		return false
	}

	grandParent := a.Nodes[parentID].Parent
	if grandParent == InvalidNode {
		return false
	}

	gk := a.Kind(grandParent)

	return gk == googlesql.ASTNodeKindAstQuantifiedComparisonExpression ||
		gk == googlesql.ASTNodeKindAstLikeExpression
}

func isInsertOnConflictQuery(
	a *FlatAST,
	parentID uint32,
	parentKind googlesql.ASTNodeKind,
	childKind googlesql.ASTNodeKind,
) bool {
	return parentKind == googlesql.ASTNodeKindAstInsertStatement &&
		childKind == googlesql.ASTNodeKindAstQuery &&
		a.ChildByKind(parentID, googlesql.ASTNodeKindAstOnConflictClause) != InvalidNode
}

func parentOwnsChildParens(
	a *FlatAST,
	parentID uint32,
	childID uint32,
	parentKind googlesql.ASTNodeKind,
	leftIdx int,
	rightIdx int,
) bool {
	if parentKind == googlesql.ASTNodeKindAstCastExpression ||
		parentKind == googlesql.ASTNodeKindAstExtractExpression {
		return false
	}

	parent := a.Nodes[parentID]
	if parentKind == googlesql.ASTNodeKindAstFunctionCall && childID == parent.FirstChild {
		return true
	}

	searchFrom, ok := parenSearchStartOffset(a, parentID, childID, parentKind, parent)
	if !ok {
		return false
	}

	openIdx := nextMatchingPunctToken(a, searchFrom, int(parent.End), "(")
	if openIdx < 0 || openIdx != leftIdx {
		return false
	}

	closeLimit := max(int(parent.End), int(a.Tokens[rightIdx].End))
	closeIdx := findMatchingCloseParen(a, openIdx, closeLimit)

	return closeIdx >= 0 && closeIdx == rightIdx
}

func parenSearchStartOffset(
	a *FlatAST,
	parentID uint32,
	childID uint32,
	parentKind googlesql.ASTNodeKind,
	parent FlatASTNode,
) (int, bool) {
	searchFrom := int(parent.Start)
	switch parentKind {
	case googlesql.ASTNodeKindAstFunctionCall,
		googlesql.ASTNodeKindAstTvf,
		googlesql.ASTNodeKindAstDotGeneralizedField,
		googlesql.ASTNodeKindAstCallStatement,
		googlesql.ASTNodeKindAstForInStatement,
		googlesql.ASTNodeKindAstNewConstructor,
		googlesql.ASTNodeKindAstNewConstructorArg:
		if parent.FirstChild == InvalidNode {
			return 0, false
		}
		searchFrom = int(a.Nodes[parent.FirstChild].End)

	case googlesql.ASTNodeKindAstInExpression:
		if parent.FirstChild == InvalidNode {
			return 0, false
		}
		searchFrom = advancePastHint(a, parentID, int(a.Nodes[parent.FirstChild].End))

	case googlesql.ASTNodeKindAstQuantifiedComparisonExpression,
		googlesql.ASTNodeKindAstLikeExpression:
		opNode := a.ChildByKind(parentID, googlesql.ASTNodeKindAstAnySomeAllOp)
		if opNode == InvalidNode {
			return 0, false
		}
		searchFrom = advancePastHint(a, parentID, int(a.Nodes[opNode].End))

	case googlesql.ASTNodeKindAstExpressionSubquery:
		searchFrom = advancePastHint(a, parentID, searchFrom)

	case googlesql.ASTNodeKindAstStructConstructorWithKeyword:
		if parent.FirstChild != InvalidNode && a.Kind(parent.FirstChild) == googlesql.ASTNodeKindAstStructType {
			searchFrom = int(a.Nodes[parent.FirstChild].End)
		}

	case googlesql.ASTNodeKindAstInsertStatement,
		googlesql.ASTNodeKindAstMatchRecognizeClause:
		childStart := a.Nodes[childID].Start
		for c := parent.FirstChild; c != InvalidNode; c = a.Nodes[c].NextSibling {
			if c != childID && a.Nodes[c].End <= childStart {
				searchFrom = max(searchFrom, int(a.Nodes[c].End))
			}
		}

	default:
	}

	return searchFrom, true
}

func advancePastHint(a *FlatAST, parentID uint32, offset int) int {
	hintNode := a.ChildByKind(parentID, googlesql.ASTNodeKindAstHint)
	if hintNode != InvalidNode {
		return max(offset, int(a.Nodes[hintNode].End))
	}

	return offset
}

func nextMatchingPunctToken(a *FlatAST, fromOffset, maxOffset int, punct string) int {
	idx, _ := slices.BinarySearchFunc(a.Tokens, fromOffset, func(t syntax.Token, target int) int {
		return int(t.Start) - target
	})

	for i := idx; i < len(a.Tokens); i++ {
		tok := a.Tokens[i]
		if int(tok.End) > maxOffset {
			return -1
		}
		if tok.Mode == syntax.ModeSQL && tok.Kind == syntax.TokenPunct && tok.Text(a.SQL) == punct {
			return i
		}
	}

	return -1
}

func findMatchingCloseParen(a *FlatAST, openIdx, maxOffset int) int {
	depth := 0
	for i := openIdx; i < len(a.Tokens); i++ {
		tok := a.Tokens[i]
		if int(tok.End) > maxOffset {
			return -1
		}
		if tok.Mode != syntax.ModeSQL || tok.Kind != syntax.TokenPunct {
			continue
		}
		switch tok.Text(a.SQL) {
		case "(":
			depth++
		case ")":
			depth--
			if depth == 0 {
				return i
			}
		default:
		}
	}

	return -1
}

func canCarryImplicitParens(kind googlesql.ASTNodeKind) bool {
	switch kind {
	case googlesql.ASTNodeKindAstQuery,
		googlesql.ASTNodeKindAstAndExpr,
		googlesql.ASTNodeKindAstOrExpr,
		googlesql.ASTNodeKindAstConcatExpr,
		googlesql.ASTNodeKindAstBinaryExpression,
		googlesql.ASTNodeKindAstUnaryExpression,
		googlesql.ASTNodeKindAstBitwiseShiftExpression,
		googlesql.ASTNodeKindAstInExpression,
		googlesql.ASTNodeKindAstBetweenExpression,
		googlesql.ASTNodeKindAstLikeExpression,
		googlesql.ASTNodeKindAstQuantifiedComparisonExpression,
		googlesql.ASTNodeKindAstCaseValueExpression,
		googlesql.ASTNodeKindAstCaseNoValueExpression,
		googlesql.ASTNodeKindAstCastExpression,
		googlesql.ASTNodeKindAstExtractExpression,
		googlesql.ASTNodeKindAstExpressionSubquery,
		googlesql.ASTNodeKindAstFunctionCall,
		googlesql.ASTNodeKindAstAnalyticFunctionCall,
		googlesql.ASTNodeKindAstPathExpression,
		googlesql.ASTNodeKindAstExtendedPathExpression,
		googlesql.ASTNodeKindAstIdentifier,
		googlesql.ASTNodeKindAstIntLiteral,
		googlesql.ASTNodeKindAstFloatLiteral,
		googlesql.ASTNodeKindAstStringLiteral,
		googlesql.ASTNodeKindAstBytesLiteral,
		googlesql.ASTNodeKindAstBooleanLiteral,
		googlesql.ASTNodeKindAstNullLiteral,
		googlesql.ASTNodeKindAstDefaultLiteral,
		googlesql.ASTNodeKindAstNumericLiteral,
		googlesql.ASTNodeKindAstBignumericLiteral,
		googlesql.ASTNodeKindAstJsonLiteral,
		googlesql.ASTNodeKindAstDateOrTimeLiteral,
		googlesql.ASTNodeKindAstRangeLiteral,
		googlesql.ASTNodeKindAstIntervalExpr,
		googlesql.ASTNodeKindAstArrayConstructor,
		googlesql.ASTNodeKindAstStructConstructorWithParens,
		googlesql.ASTNodeKindAstStructConstructorWithKeyword,
		googlesql.ASTNodeKindAstStructBracedConstructor,
		googlesql.ASTNodeKindAstBracedConstructor,
		googlesql.ASTNodeKindAstBracedNewConstructor,
		googlesql.ASTNodeKindAstNewConstructor,
		googlesql.ASTNodeKindAstUpdateConstructor,
		googlesql.ASTNodeKindAstDotIdentifier,
		googlesql.ASTNodeKindAstDotGeneralizedField,
		googlesql.ASTNodeKindAstDotStar,
		googlesql.ASTNodeKindAstDotStarWithModifiers,
		googlesql.ASTNodeKindAstStarWithModifiers,
		googlesql.ASTNodeKindAstArrayElement,
		googlesql.ASTNodeKindAstParameterExpr,
		googlesql.ASTNodeKindAstSystemVariableExpr,
		googlesql.ASTNodeKindAstLambda,
		googlesql.ASTNodeKindAstWithExpression,
		googlesql.ASTNodeKindAstReplaceFieldsExpression,
		googlesql.ASTNodeKindAstGraphIsLabeledPredicate,
		googlesql.ASTNodeKindAstGraphElementLabel,
		googlesql.ASTNodeKindAstGraphWildcardLabel,
		googlesql.ASTNodeKindAstGraphLabelOperation,
		googlesql.ASTNodeKindAstRowPatternVariable,
		googlesql.ASTNodeKindAstRowPatternQuantification,
		googlesql.ASTNodeKindAstRowPatternOperation,
		googlesql.ASTNodeKindAstEmptyRowPattern,
		googlesql.ASTNodeKindAstRowPatternAnchor:
		return true
	default:
		return false
	}
}

func ownsParensDirectly(kind googlesql.ASTNodeKind) bool {
	switch kind {
	case googlesql.ASTNodeKindAstFunctionCall,
		googlesql.ASTNodeKindAstTvf,
		googlesql.ASTNodeKindAstInExpression,
		googlesql.ASTNodeKindAstQuantifiedComparisonExpression,
		googlesql.ASTNodeKindAstLikeExpression,
		googlesql.ASTNodeKindAstCastExpression,
		googlesql.ASTNodeKindAstExtractExpression,
		googlesql.ASTNodeKindAstExpressionSubquery,
		googlesql.ASTNodeKindAstTableSubquery,
		googlesql.ASTNodeKindAstUnnestExpression,
		googlesql.ASTNodeKindAstStructConstructorWithParens,
		googlesql.ASTNodeKindAstStructConstructorWithKeyword,
		googlesql.ASTNodeKindAstWindowSpecification,
		googlesql.ASTNodeKindAstPivotClause,
		googlesql.ASTNodeKindAstPivotValueList,
		googlesql.ASTNodeKindAstUnpivotClause,
		googlesql.ASTNodeKindAstUnpivotInItemList,
		googlesql.ASTNodeKindAstPathExpressionList,
		googlesql.ASTNodeKindAstOptionsList,
		googlesql.ASTNodeKindAstColumnList,
		googlesql.ASTNodeKindAstFunctionParameters,
		googlesql.ASTNodeKindAstAliasedQuery,
		googlesql.ASTNodeKindAstAliasedQueryExpression,
		googlesql.ASTNodeKindAstUsingClause,
		googlesql.ASTNodeKindAstStarExceptList,
		googlesql.ASTNodeKindAstSqlFunctionBody,
		googlesql.ASTNodeKindAstInsertValuesRow,
		googlesql.ASTNodeKindAstMatchRecognizeClause,
		googlesql.ASTNodeKindAstGranteeList,
		googlesql.ASTNodeKindAstIdentifierList,
		googlesql.ASTNodeKindAstNewConstructorArg,
		googlesql.ASTNodeKindAstAuxLoadDataPartitionsClause,
		googlesql.ASTNodeKindAstRepeatableClause,
		googlesql.ASTNodeKindAstGrantToClause,
		googlesql.ASTNodeKindAstFilterUsingClause,
		googlesql.ASTNodeKindAstDotGeneralizedField,
		googlesql.ASTNodeKindAstRollup,
		googlesql.ASTNodeKindAstCube,
		googlesql.ASTNodeKindAstGroupingSetList,
		googlesql.ASTNodeKindAstForInStatement,
		googlesql.ASTNodeKindAstCallStatement,
		googlesql.ASTNodeKindAstCheckConstraint,
		googlesql.ASTNodeKindAstGeneratedColumnInfo,
		googlesql.ASTNodeKindAstIndexStoringExpressionList,
		googlesql.ASTNodeKindAstNewConstructor,
		googlesql.ASTNodeKindAstWithExpression,
		googlesql.ASTNodeKindAstTtlClause,
		googlesql.ASTNodeKindAstAddTtlAction,
		googlesql.ASTNodeKindAstReplaceTtlAction,
		googlesql.ASTNodeKindAstTypeParameterList:
		return true
	default:
		return false
	}
}

func prevNonTriviaSQLToken(tokens []syntax.Token, beforeOffset, minOffset int) int {
	idx, _ := slices.BinarySearchFunc(tokens, beforeOffset, func(t syntax.Token, target int) int {
		return int(t.Start) - target
	})

	for i := idx - 1; i >= 0; i-- {
		tok := tokens[i]
		if int(tok.Start) < minOffset {
			return -1
		}
		if tok.Mode == syntax.ModeSQL && !tok.IsTrivia() {
			return i
		}
	}

	return -1
}

func nextNonTriviaSQLToken(tokens []syntax.Token, fromOffset, maxOffset int) int {
	idx, _ := slices.BinarySearchFunc(tokens, fromOffset, func(t syntax.Token, target int) int {
		return int(t.Start) - target
	})

	for i := idx; i < len(tokens); i++ {
		tok := tokens[i]
		if int(tok.End) > maxOffset {
			return -1
		}
		if tok.Mode == syntax.ModeSQL && !tok.IsTrivia() {
			return i
		}
	}

	return -1
}
