package sqlir

import (
	"fmt"
	"reflect"
	"strings"
	"sync"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/internal/foldkey"
	"github.com/paulourio/bqlang/internal/syntax"
	"github.com/paulourio/bqlang/internal/wasm"
)

var (
	walkTypeMu    sync.RWMutex
	walkTypeCache = make(map[reflect.Type]googlesql.ASTNodeKind, 256)
)

// ExtractFlatASTFallback walks root directly inside wasm.WithLockErr using
// GetLocationString() and concrete Go wrapper types/interfaces. It calls
// wasm.MaybeNudgeGC outside the lock and sets UsedFallback = true.
func ExtractFlatASTFallback(
	stmtSQL string,
	root googlesql.ASTNode,
	tokens []syntax.Token,
	mask syntax.TokenTriggerMask,
) (*FlatAST, error) {
	if isNilASTNode(root) {
		return nil, ErrNilASTNode
	}

	flat, err := wasm.WithLockErr(func() (*FlatAST, error) {
		return ExtractFlatASTFallbackLocked(stmtSQL, root, tokens, mask)
	})
	wasm.MaybeNudgeGC()

	return flat, err
}

// ExtractFlatASTFallbackLocked walks root directly assuming the caller already
// holds wasm.WithLock. It must not call wasm.WithLock* or wasm.MaybeNudgeGC.
func ExtractFlatASTFallbackLocked(
	stmtSQL string,
	root googlesql.ASTNode,
	tokens []syntax.Token,
	mask syntax.TokenTriggerMask,
) (*FlatAST, error) {
	if isNilASTNode(root) {
		return nil, ErrNilASTNode
	}

	b := newArenaBuilder(32)
	if err := walkNodeRecursive(root, 0, stmtSQL, b); err != nil {
		return nil, err
	}

	return b.finish(stmtSQL, tokens, mask, true), nil
}

func walkNodeRecursive(
	node googlesql.ASTNode,
	depth int,
	stmtSQL string,
	b *arenaBuilder,
) error {
	if isNilASTNode(node) {
		return nil
	}

	if depth >= maxASTExtractDepth {
		b.truncated = true

		return nil
	}

	kind, err := resolveWalkNodeKind(node)
	if err != nil {
		return err
	}

	start, end, err := parseNodeLocationString(node, intToUint32(len(stmtSQL)))
	if err != nil {
		return err
	}

	var parentKind googlesql.ASTNodeKind
	if depth > 0 {
		parentKind = googlesql.ASTNodeKind(b.nodes[b.stack[depth-1]].Kind)
	}

	flags, payload, err := extractWalkNodePayload(node, kind, parentKind, stmtSQL[start:end])
	if err != nil {
		return err
	}

	reserved, err := extractWalkNodeReserved(node)
	if err != nil {
		return err
	}

	b.pushNode(kind, flags, start, end, payload, depth)
	b.nodes[len(b.nodes)-1].Reserved = reserved

	numChildren, err := node.NumChildren()
	if err != nil {
		return fmt.Errorf("sqlir: NumChildren: %w", err)
	}

	for i := range numChildren {
		child, childErr := node.Child(i)
		if childErr != nil {
			return fmt.Errorf("sqlir: Child(%d): %w", i, childErr)
		}
		if isNilASTNode(child) {
			continue
		}
		if walkErr := walkNodeRecursive(child, depth+1, stmtSQL, b); walkErr != nil {
			return walkErr
		}
	}

	return nil
}

func resolveWalkNodeKind(node googlesql.ASTNode) (googlesql.ASTNodeKind, error) {
	t := reflect.TypeOf(node)
	walkTypeMu.RLock()
	k, ok := walkTypeCache[t]
	walkTypeMu.RUnlock()
	if ok {
		return k, nil
	}

	if t.Kind() == reflect.Pointer {
		name := t.Elem().Name()
		if name == "FakeASTNode" {
			k = googlesql.ASTNodeKindAstFake
			ok = true
		} else if trimmed, has := strings.CutPrefix(name, "AST"); has {
			k, ok = debugNameToKind[trimmed]
			if !ok {
				k, ok = foldkey.Lower(debugNameToKind, trimmed)
			}
		}
	}

	if !ok {
		var err error
		k, err = node.NodeKind()
		if err != nil {
			return googlesql.ASTNodeKindKUnknownAstNodeKind, fmt.Errorf("sqlir: NodeKind: %w", err)
		}
	}

	walkTypeMu.Lock()
	walkTypeCache[t] = k
	walkTypeMu.Unlock()

	return k, nil
}

func parseNodeLocationString(node googlesql.ASTNode, sqlLen uint32) (uint32, uint32, error) {
	locStr, err := node.GetLocationString()
	if err != nil {
		return 0, 0, fmt.Errorf("sqlir: GetLocationString: %w", err)
	}

	if colon := strings.LastIndexByte(locStr, ':'); colon >= 0 {
		locStr = locStr[colon+1:]
	}

	dash := strings.IndexByte(locStr, '-')
	if dash < 0 {
		return 0, 0, fmt.Errorf("sqlir: invalid location %q", locStr)
	}

	start, next, ok1 := parseUint32Digits(locStr, 0)
	if !ok1 || next != dash {
		return 0, 0, fmt.Errorf("sqlir: invalid start location %q", locStr)
	}

	end, next2, ok2 := parseUint32Digits(locStr, dash+1)
	if !ok2 || next2 != len(locStr) {
		return 0, 0, fmt.Errorf("sqlir: invalid end location %q", locStr)
	}

	if start > end || end > sqlLen {
		return 0, 0, fmt.Errorf("sqlir: location [%d-%d) exceeds sql len %d", start, end, sqlLen)
	}

	return start, end, nil
}

func extractWalkNodePayload(
	node googlesql.ASTNode,
	kind googlesql.ASTNodeKind,
	parentKind googlesql.ASTNodeKind,
	rawSQL string,
) (uint16, string, error) {
	flags, payload, handled, err := extractWalkPrimaryPayload(node, kind, parentKind, rawSQL)
	if err != nil {
		return 0, "", err
	}
	if !handled && hasRemainingModifierDebugString(kind) {
		flags, payload, err = extractViaSingleNodeDebugString(node, kind, rawSQL)
		if err != nil {
			return 0, "", err
		}
	}

	flags, err = applyWalkParenthesizedFlag(node, flags)
	if err != nil {
		return 0, "", err
	}

	return flags, payload, nil
}

func extractWalkPrimaryPayload(
	node googlesql.ASTNode,
	_ googlesql.ASTNodeKind,
	parentKind googlesql.ASTNodeKind,
	rawSQL string,
) (uint16, string, bool, error) {
	if flags, payload, handled, err := extractWalkLeafOrExprPayload(node, parentKind, rawSQL); handled || err != nil {
		return flags, payload, handled, err
	}

	if flags, payload, handled, err := extractWalkOrderingOrJoinPayload(node); handled || err != nil {
		return flags, payload, handled, err
	}

	return extractWalkDDLOrQuantifierPayload(node)
}

func applyWalkParenthesizedFlag(node googlesql.ASTNode, flags uint16) (uint16, error) {
	if (flags & FlagParenthesized) != 0 {
		return flags, nil
	}

	switch node.(type) {
	case googlesql.ASTExpressionNode,
		googlesql.ASTQueryExpressionNode,
		googlesql.ASTGraphLabelExpressionNode,
		googlesql.ASTRowPatternExpressionNode,
		*googlesql.ASTGraphPathPattern,
		*googlesql.ASTSubpipeline:
		if pn, ok := node.(interface{ Parenthesized() (bool, error) }); ok {
			paren, err := pn.Parenthesized()
			if err != nil {
				return 0, fmt.Errorf("sqlir: Parenthesized: %w", err)
			}
			if paren {
				flags |= FlagParenthesized
			}
		}
	default:
	}

	return flags, nil
}

func extractWalkLeafOrExprPayload(
	node googlesql.ASTNode,
	parentKind googlesql.ASTNodeKind,
	rawSQL string,
) (uint16, string, bool, error) {
	switch v := node.(type) {
	case *googlesql.ASTMaxLiteral:
		return 0, "", true, nil
	case *googlesql.ASTIndexAllColumns:
		return 0, "ALL COLUMNS", true, nil
	case *googlesql.ASTIntLiteral,
		*googlesql.ASTFloatLiteral,
		*googlesql.ASTBooleanLiteral,
		*googlesql.ASTNullLiteral:
		if parentKind == googlesql.ASTNodeKindAstGroupingSet {
			return 0, trimGroupingSetLeafLiteralPayload(rawSQL), true, nil
		}

		return 0, rawSQL, true, nil
	case googlesql.ASTPrintableLeafNode:
		return 0, rawSQL, true, nil
	case *googlesql.ASTIdentifier:
		s, err := v.GetAsString()
		return 0, s, true, err
	case *googlesql.ASTDateOrTimeLiteral:
		return extractWalkDateOrTime(v)
	case *googlesql.ASTSelect:
		d, err := v.Distinct()
		if d {
			return FlagDistinct, "", true, err
		}

		return 0, "", true, err
	case *googlesql.ASTFunctionCall:
		return extractWalkFunctionCall(v)
	case *googlesql.ASTCastExpression:
		safe, err := v.IsSafeCast()
		if safe {
			return FlagSafeCast, "", true, err
		}

		return 0, "", true, err
	case *googlesql.ASTWithClause:
		rec, err := v.Recursive()
		if rec {
			return FlagRecursive, "", true, err
		}

		return 0, "", true, err
	case *googlesql.ASTInExpression:
		return extractWalkIsNot(v)
	case *googlesql.ASTBetweenExpression:
		return extractWalkIsNot(v)
	case *googlesql.ASTLikeExpression:
		return extractWalkIsNot(v)
	case *googlesql.ASTGraphIsLabeledPredicate:
		return extractWalkIsNot(v)
	case *googlesql.ASTBinaryExpression:
		op, err := v.GetSQLForOperator()
		if err != nil {
			return 0, "", true, err
		}
		flags, payload, _ := parseBinaryOpPayload(0, op)

		return flags, payload, true, nil
	case *googlesql.ASTUnaryExpression:
		op, err := v.GetSQLForOperator()
		return 0, op, true, err
	case *googlesql.ASTBitwiseShiftExpression:
		left, err := v.IsLeftShift()
		if left {
			return 0, "<<", true, err
		}

		return 0, ">>", true, err
	default:
		return 0, "", false, nil
	}
}

func extractWalkDateOrTime(v *googlesql.ASTDateOrTimeLiteral) (uint16, string, bool, error) {
	tk, err := v.TypeKind()
	if err != nil {
		return 0, "", true, err
	}

	switch tk {
	case googlesql.TypeKindTypeDate:
		return 0, "TYPE_DATE", true, nil
	case googlesql.TypeKindTypeTime:
		return 0, "TYPE_TIME", true, nil
	case googlesql.TypeKindTypeDatetime:
		return 0, "TYPE_DATETIME", true, nil
	case googlesql.TypeKindTypeTimestamp:
		return 0, "TYPE_TIMESTAMP", true, nil
	default:
		return 0, "", true, fmt.Errorf("sqlir: unexpected DateOrTimeLiteral TypeKind %v", tk)
	}
}

func extractWalkFunctionCall(v *googlesql.ASTFunctionCall) (uint16, string, bool, error) {
	distinct, err := v.Distinct()
	if err != nil {
		return 0, "", true, err
	}

	chained, err := v.IsChainedCall()
	if err != nil {
		return 0, "", true, err
	}

	var flags uint16
	if distinct {
		flags |= FlagDistinct
	}
	if chained {
		flags |= FlagChainedCall
	}

	return flags, "", true, nil
}

func extractWalkIsNot(v interface{ IsNot() (bool, error) }) (uint16, string, bool, error) {
	isNot, err := v.IsNot()
	if isNot {
		return FlagIsNot, "", true, err
	}

	return 0, "", true, err
}

func extractWalkNodeReserved(node googlesql.ASTNode) (uint32, error) {
	switch v := node.(type) {
	case *googlesql.ASTGraphEdgePattern:
		ori, err := v.Orientation()
		if err != nil {
			return 0, err
		}

		return uint32(ori), nil //nolint:gosec // enum value is non-negative
	case *googlesql.ASTRowPatternAnchor:
		anc, err := v.Anchor()
		if err != nil {
			return 0, err
		}

		return uint32(anc), nil //nolint:gosec // enum value is non-negative
	case *googlesql.ASTRowPatternOperation:
		op, err := v.OpType()
		if err != nil {
			return 0, err
		}

		return uint32(op), nil //nolint:gosec // enum value is non-negative
	default:
		return 0, nil
	}
}

func extractWalkOrderingOrJoinPayload(node googlesql.ASTNode) (uint16, string, bool, error) {
	switch v := node.(type) {
	case *googlesql.ASTNullOrder:
		nf, err := v.NullsFirst()
		if nf {
			return FlagNullsFirst, "", true, err
		}

		return FlagNullsLast, "", true, err
	case *googlesql.ASTOrderingExpression:
		desc, err := v.Descending()
		if desc {
			return FlagOrderDesc, "", true, err
		}

		return 0, "", true, err
	case *googlesql.ASTGroupingItemOrder:
		flags, payload, err := extractViaSingleNodeDebugString(v, googlesql.ASTNodeKindAstGroupingItemOrder, "")
		return flags, payload, true, err
	case *googlesql.ASTPrimaryKeyElement:
		return extractWalkPrimaryKeyElement(v)
	case *googlesql.ASTJoin:
		return extractWalkJoin(v)
	default:
		return 0, "", false, nil
	}
}

func extractWalkPrimaryKeyElement(v *googlesql.ASTPrimaryKeyElement) (uint16, string, bool, error) {
	desc, err := v.Descending()
	if err != nil {
		return 0, "", true, err
	}
	if desc {
		return FlagOrderDesc, "", true, nil
	}

	asc, err := v.Ascending()
	if err != nil {
		return 0, "", true, err
	}
	if asc {
		return FlagOrderAsc, "", true, nil
	}

	return 0, "", true, nil
}

func extractWalkJoin(v *googlesql.ASTJoin) (uint16, string, bool, error) {
	nat, err := v.Natural()
	if err != nil {
		return 0, "", true, err
	}

	jt, err := v.JoinType()
	if err != nil {
		return 0, "", true, err
	}

	jh, err := v.JoinHint()
	if err != nil {
		return 0, "", true, err
	}

	var flags uint16
	if nat {
		flags |= FlagNatural
	}

	var parts [2]string
	n := 0
	if jtStr := joinTypeDebugString(jt); jtStr != "" {
		parts[n] = jtStr
		n++
	}
	if jhStr := joinHintDebugString(jh); jhStr != "" {
		parts[n] = jhStr
		n++
	}

	switch n {
	case 0:
		return flags, "", true, nil
	case 1:
		return flags, parts[0], true, nil
	default:
		return flags, parts[0] + ", " + parts[1], true, nil
	}
}

func joinTypeDebugString(jt googlesql.ASTJoinEnums_JoinType) string {
	switch jt {
	case googlesql.ASTJoinEnums_JoinTypeComma:
		return "COMMA"
	case googlesql.ASTJoinEnums_JoinTypeCross:
		return "CROSS"
	case googlesql.ASTJoinEnums_JoinTypeFull:
		return "FULL"
	case googlesql.ASTJoinEnums_JoinTypeInner:
		return "INNER"
	case googlesql.ASTJoinEnums_JoinTypeLeft:
		return "LEFT"
	case googlesql.ASTJoinEnums_JoinTypeRight:
		return "RIGHT"
	case googlesql.ASTJoinEnums_JoinTypeDefaultJoinType:
		return ""
	default:
		return ""
	}
}

func joinHintDebugString(jh googlesql.ASTJoinEnums_JoinHint) string {
	switch jh {
	case googlesql.ASTJoinEnums_JoinHintHash:
		return "HASH"
	case googlesql.ASTJoinEnums_JoinHintLookup:
		return "LOOKUP"
	case googlesql.ASTJoinEnums_JoinHintNoJoinHint:
		return ""
	default:
		return ""
	}
}

func extractWalkDDLOrQuantifierPayload(node googlesql.ASTNode) (uint16, string, bool, error) {
	switch v := node.(type) {
	case *googlesql.ASTAuxLoadDataStatement:
		flags, payload, err := extractViaSingleNodeDebugString(v, googlesql.ASTNodeKindAstAuxLoadDataStatement, "")
		return flags, payload, true, err
	case *googlesql.ASTCreateIndexStatement:
		return extractWalkCreateIndex(v)
	case *googlesql.ASTCreateFunctionStatement:
		flags, payload, err := extractViaSingleNodeDebugString(v, googlesql.ASTNodeKindAstCreateFunctionStatement, "")
		return flags, payload, true, err
	case *googlesql.ASTCreateProcedureStatement:
		flags, payload, err := extractViaSingleNodeDebugString(v, googlesql.ASTNodeKindAstCreateProcedureStatement, "")
		return flags, payload, true, err
	case googlesql.ASTCreateViewStatementBaseNode:
		return extractWalkCreateView(v)
	case googlesql.ASTCreateStatementNode:
		flags, extra, err := extractWalkCreateBase(v)
		return flags, extra, true, err
	case googlesql.ASTAlterStatementBaseNode:
		ifExists, err := v.IsIfExists()
		if ifExists {
			return FlagIfExists, "", true, err
		}

		return 0, "", true, err
	case googlesql.ASTDropIndexStatementNode:
		ifExists, err := v.IsIfExists()
		if ifExists {
			return FlagIfExists, "", true, err
		}

		return 0, "", true, err
	case googlesql.ASTQuantifierNode:
		rel, err := v.IsReluctant()
		if rel {
			return 0, "is_reluctant=true", true, err
		}

		return 0, "", true, err
	default:
		return 0, "", false, nil
	}
}

func extractWalkCreateIndex(v *googlesql.ASTCreateIndexStatement) (uint16, string, bool, error) {
	uniq, err := v.IsUnique()
	if err != nil {
		return 0, "", true, err
	}
	search, err := v.IsSearch()
	if err != nil {
		return 0, "", true, err
	}
	vec, err := v.IsVector()
	if err != nil {
		return 0, "", true, err
	}

	var b strings.Builder
	if uniq {
		b.WriteString("UNIQUE")
		if search || vec {
			b.WriteByte(',')
		}
	}
	if search {
		b.WriteString("SEARCH")
	}
	if vec {
		b.WriteString("VECTOR")
	}

	return 0, b.String(), true, nil
}

func extractWalkCreateBase(v googlesql.ASTCreateStatementNode) (uint16, string, error) {
	scope, err := v.Scope()
	if err != nil {
		return 0, "", err
	}
	orRep, err := v.IsOrReplace()
	if err != nil {
		return 0, "", err
	}
	ifNotEx, err := v.IsIfNotExists()
	if err != nil {
		return 0, "", err
	}

	var flags uint16
	var extra string
	switch scope {
	case googlesql.ASTCreateStatementEnums_ScopeTemporary:
		flags |= FlagTemp
	case googlesql.ASTCreateStatementEnums_ScopePrivate:
		extra = "is_private"
	case googlesql.ASTCreateStatementEnums_ScopePublic:
		extra = "is_public"
	case googlesql.ASTCreateStatementEnums_ScopeDefaultScope:
	default:
	}

	if orRep {
		flags |= FlagOrReplace
	}
	if ifNotEx {
		flags |= FlagIfExists
	}

	return flags, extra, nil
}

func extractWalkCreateView(v googlesql.ASTCreateViewStatementBaseNode) (uint16, string, bool, error) {
	flags, extra, err := extractWalkCreateBase(v)
	if err != nil {
		return 0, "", true, err
	}

	sec, err := v.GetSqlForSqlSecurity()
	if err != nil {
		return 0, "", true, err
	}

	rec, err := v.Recursive()
	if err != nil {
		return 0, "", true, err
	}
	if rec {
		flags |= FlagRecursive
	}

	if extra != "" && sec != "" {
		return flags, extra + ", " + sec, true, nil
	}
	if sec != "" {
		return flags, sec, true, nil
	}

	return flags, extra, true, nil
}

func trimGroupingSetLeafLiteralPayload(rawSQL string) string {
	toks, _ := syntax.ScanWithFlags(rawSQL)
	if len(toks) == 0 {
		return rawSQL
	}

	tok := toks[0]
	if tok.Mode != syntax.ModeSQL || int(tok.Start) != 0 || (tok.Kind != syntax.TokenNumber && tok.Kind != syntax.TokenIdent) {
		return rawSQL
	}

	literal := tok.Text(rawSQL)
	if isGroupingSetTrailingParens(literal, rawSQL) {
		return literal
	}

	return rawSQL
}

func extractViaSingleNodeDebugString(
	node googlesql.ASTNode,
	kind googlesql.ASTNodeKind,
	rawSQL string,
) (uint16, string, error) {
	s, err := node.SingleNodeDebugString()
	if err != nil {
		return 0, "", fmt.Errorf("sqlir: SingleNodeDebugString: %w", err)
	}

	rawSuffix := extractDebugSuffix(kind, s)
	flags, payload, ok := parseSingleNodeDebugPayload(kind, 0, rawSuffix, rawSQL, googlesql.ASTNodeKindKUnknownAstNodeKind)
	if !ok {
		return 0, "", fmt.Errorf("sqlir: unexpected SingleNodeDebugString %q for kind %s", s, kind)
	}

	return flags, payload, nil
}

func extractDebugSuffix(kind googlesql.ASTNodeKind, s string) string {
	_, afterKind := scanASCIIIdent(s, 0)
	if afterKind >= len(s) {
		return ""
	}

	rest := s[afterKind:]
	if kind == googlesql.ASTNodeKindAstCreateFunctionStatement ||
		kind == googlesql.ASTNodeKindAstCreateProcedureStatement {
		return rest
	}

	if strings.HasPrefix(rest, " (") && strings.HasSuffix(rest, ")") {
		return rest[2 : len(rest)-1]
	}

	if strings.HasPrefix(rest, " ") {
		return rest[1:]
	}

	if strings.HasPrefix(rest, "(") && strings.HasSuffix(rest, ")") {
		return rest[1 : len(rest)-1]
	}

	return rest
}

func hasRemainingModifierDebugString(kind googlesql.ASTNodeKind) bool {
	switch kind {
	case googlesql.ASTNodeKindAstQuery,
		googlesql.ASTNodeKindAstGqlMatch,
		googlesql.ASTNodeKindAstDropStatement,
		googlesql.ASTNodeKindAstExportMetadataStatement,
		googlesql.ASTNodeKindAstFunctionParameter,
		googlesql.ASTNodeKindAstSetOperation,
		googlesql.ASTNodeKindAstQuantifiedComparisonExpression,
		googlesql.ASTNodeKindAstAnySomeAllOp,
		googlesql.ASTNodeKindAstEmptyRowPattern,
		googlesql.ASTNodeKindAstAuxLoadDataStatement,
		googlesql.ASTNodeKindAstSelectAs,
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
		return true
	default:
		return isRemainingIfExistsNode(kind)
	}
}

func isRemainingIfExistsNode(kind googlesql.ASTNodeKind) bool {
	switch kind {
	case googlesql.ASTNodeKindAstDropEntityStatement,
		googlesql.ASTNodeKindAstDropFunctionStatement,
		googlesql.ASTNodeKindAstDropTableFunctionStatement,
		googlesql.ASTNodeKindAstDropRowAccessPolicyStatement,
		googlesql.ASTNodeKindAstDropMaterializedViewStatement,
		googlesql.ASTNodeKindAstDropSnapshotTableStatement,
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

func isNilASTNode(n googlesql.ASTNode) bool {
	if n == nil {
		return true
	}

	v := reflect.ValueOf(n)

	return v.Kind() == reflect.Pointer && v.IsNil()
}
