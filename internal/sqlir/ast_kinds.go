package sqlir

import "github.com/goccy/go-googlesql"

var (
	ddlStatementKindMask    = buildKindMask(ddlStatementKinds...)
	scriptStatementKindMask = buildKindMask(scriptStatementKinds...)
	pipeOperatorKindMask    = buildKindMask(pipeOperatorKinds...)
	expressionKindMask      = buildKindMask(expressionKinds...)
)

func buildKindMask(kinds ...googlesql.ASTNodeKind) [8]uint64 {
	var mask [8]uint64
	SetKindMask(&mask, kinds...)

	return mask
}

func kindInMask(mask *[8]uint64, kind googlesql.ASTNodeKind) bool {
	if kind < 0 || int(kind) >= NumASTNodeKinds {
		return false
	}

	k := uint32(kind)

	return (mask[k>>6] & (uint64(1) << (k & 63))) != 0
}

// IsDDLStatementKind reports whether kind is a concrete ASTDdlStatement node.
func IsDDLStatementKind(kind googlesql.ASTNodeKind) bool {
	return kindInMask(&ddlStatementKindMask, kind)
}

// IsScriptStatementKind reports whether kind is a concrete ASTScriptStatement node.
func IsScriptStatementKind(kind googlesql.ASTNodeKind) bool {
	return kindInMask(&scriptStatementKindMask, kind)
}

// IsPipeOperatorKind reports whether kind is a concrete ASTPipeOperator node.
func IsPipeOperatorKind(kind googlesql.ASTNodeKind) bool {
	return kindInMask(&pipeOperatorKindMask, kind)
}

// IsExpressionKind reports whether kind is a concrete ASTExpression node.
func IsExpressionKind(kind googlesql.ASTNodeKind) bool {
	return kindInMask(&expressionKindMask, kind)
}

var ddlStatementKinds = []googlesql.ASTNodeKind{
	googlesql.ASTNodeKindAstAlterApproxViewStatement,
	googlesql.ASTNodeKindAstAlterConnectionStatement,
	googlesql.ASTNodeKindAstAlterDatabaseStatement,
	googlesql.ASTNodeKindAstAlterEntityStatement,
	googlesql.ASTNodeKindAstAlterExternalSchemaStatement,
	googlesql.ASTNodeKindAstAlterIndexStatement,
	googlesql.ASTNodeKindAstAlterMaterializedViewStatement,
	googlesql.ASTNodeKindAstAlterModelStatement,
	googlesql.ASTNodeKindAstAlterPrivilegeRestrictionStatement,
	googlesql.ASTNodeKindAstAlterRowAccessPolicyStatement,
	googlesql.ASTNodeKindAstAlterSchemaStatement,
	googlesql.ASTNodeKindAstAlterSequenceStatement,
	googlesql.ASTNodeKindAstAlterTableStatement,
	googlesql.ASTNodeKindAstAlterViewStatement,
	googlesql.ASTNodeKindAstAuxLoadDataStatement,
	googlesql.ASTNodeKindAstCreateApproxViewStatement,
	googlesql.ASTNodeKindAstCreateConnectionStatement,
	googlesql.ASTNodeKindAstCreateConstantStatement,
	googlesql.ASTNodeKindAstCreateEntityStatement,
	googlesql.ASTNodeKindAstCreateExternalSchemaStatement,
	googlesql.ASTNodeKindAstCreateExternalTableStatement,
	googlesql.ASTNodeKindAstCreateFunctionStatement,
	googlesql.ASTNodeKindAstCreateIndexStatement,
	googlesql.ASTNodeKindAstCreateMaterializedViewStatement,
	googlesql.ASTNodeKindAstCreateModelStatement,
	googlesql.ASTNodeKindAstCreatePrivilegeRestrictionStatement,
	googlesql.ASTNodeKindAstCreateProcedureStatement,
	googlesql.ASTNodeKindAstCreatePropertyGraphStatement,
	googlesql.ASTNodeKindAstCreateRowAccessPolicyStatement,
	googlesql.ASTNodeKindAstCreateSchemaStatement,
	googlesql.ASTNodeKindAstCreateSequenceStatement,
	googlesql.ASTNodeKindAstCreateSnapshotStatement,
	googlesql.ASTNodeKindAstCreateSnapshotTableStatement,
	googlesql.ASTNodeKindAstCreateTableFunctionStatement,
	googlesql.ASTNodeKindAstCreateTableStatement,
	googlesql.ASTNodeKindAstCreateViewStatement,
	googlesql.ASTNodeKindAstDropEntityStatement,
	googlesql.ASTNodeKindAstDropFunctionStatement,
	googlesql.ASTNodeKindAstDropMaterializedViewStatement,
	googlesql.ASTNodeKindAstDropPrivilegeRestrictionStatement,
	googlesql.ASTNodeKindAstDropRowAccessPolicyStatement,
	googlesql.ASTNodeKindAstDropSearchIndexStatement,
	googlesql.ASTNodeKindAstDropSnapshotTableStatement,
	googlesql.ASTNodeKindAstDropStatement,
	googlesql.ASTNodeKindAstDropTableFunctionStatement,
	googlesql.ASTNodeKindAstDropVectorIndexStatement,
	googlesql.ASTNodeKindAstUndropStatement,
}

var scriptStatementKinds = []googlesql.ASTNodeKind{
	googlesql.ASTNodeKindAstAssignmentFromStruct,
	googlesql.ASTNodeKindAstBeginEndBlock,
	googlesql.ASTNodeKindAstBreakStatement,
	googlesql.ASTNodeKindAstCaseStatement,
	googlesql.ASTNodeKindAstContinueStatement,
	googlesql.ASTNodeKindAstForInStatement,
	googlesql.ASTNodeKindAstIfStatement,
	googlesql.ASTNodeKindAstRaiseStatement,
	googlesql.ASTNodeKindAstRepeatStatement,
	googlesql.ASTNodeKindAstReturnStatement,
	googlesql.ASTNodeKindAstSingleAssignment,
	googlesql.ASTNodeKindAstVariableDeclaration,
	googlesql.ASTNodeKindAstWhileStatement,
}

var pipeOperatorKinds = []googlesql.ASTNodeKind{
	googlesql.ASTNodeKindAstPipeAggregate,
	googlesql.ASTNodeKindAstPipeAs,
	googlesql.ASTNodeKindAstPipeAssert,
	googlesql.ASTNodeKindAstPipeCall,
	googlesql.ASTNodeKindAstPipeCreateTable,
	googlesql.ASTNodeKindAstPipeDescribe,
	googlesql.ASTNodeKindAstPipeDistinct,
	googlesql.ASTNodeKindAstPipeDrop,
	googlesql.ASTNodeKindAstPipeExportData,
	googlesql.ASTNodeKindAstPipeExtend,
	googlesql.ASTNodeKindAstPipeFork,
	googlesql.ASTNodeKindAstPipeIf,
	googlesql.ASTNodeKindAstPipeIfCase,
	googlesql.ASTNodeKindAstPipeInsert,
	googlesql.ASTNodeKindAstPipeJoin,
	googlesql.ASTNodeKindAstPipeLimitOffset,
	googlesql.ASTNodeKindAstPipeLog,
	googlesql.ASTNodeKindAstPipeMatchRecognize,
	googlesql.ASTNodeKindAstPipeOrderBy,
	googlesql.ASTNodeKindAstPipePivot,
	googlesql.ASTNodeKindAstPipeRecursiveUnion,
	googlesql.ASTNodeKindAstPipeRename,
	googlesql.ASTNodeKindAstPipeRenameItem,
	googlesql.ASTNodeKindAstPipeSelect,
	googlesql.ASTNodeKindAstPipeSet,
	googlesql.ASTNodeKindAstPipeSetOperation,
	googlesql.ASTNodeKindAstPipeStaticDescribe,
	googlesql.ASTNodeKindAstPipeTablesample,
	googlesql.ASTNodeKindAstPipeTee,
	googlesql.ASTNodeKindAstPipeUnpivot,
	googlesql.ASTNodeKindAstPipeWhere,
	googlesql.ASTNodeKindAstPipeWindow,
	googlesql.ASTNodeKindAstPipeWith,
}

var expressionKinds = []googlesql.ASTNodeKind{
	googlesql.ASTNodeKindAstAnalyticFunctionCall,
	googlesql.ASTNodeKindAstAndExpr,
	googlesql.ASTNodeKindAstArrayConstructor,
	googlesql.ASTNodeKindAstArrayElement,
	googlesql.ASTNodeKindAstBetweenExpression,
	googlesql.ASTNodeKindAstBignumericLiteral,
	googlesql.ASTNodeKindAstBinaryExpression,
	googlesql.ASTNodeKindAstBitwiseShiftExpression,
	googlesql.ASTNodeKindAstBooleanLiteral,
	googlesql.ASTNodeKindAstBracedConstructor,
	googlesql.ASTNodeKindAstBracedConstructorLhs,
	googlesql.ASTNodeKindAstBracedNewConstructor,
	googlesql.ASTNodeKindAstBytesLiteral,
	googlesql.ASTNodeKindAstBytesLiteralComponent,
	googlesql.ASTNodeKindAstCaseNoValueExpression,
	googlesql.ASTNodeKindAstCaseValueExpression,
	googlesql.ASTNodeKindAstCastExpression,
	googlesql.ASTNodeKindAstConcatExpr,
	googlesql.ASTNodeKindAstDateOrTimeLiteral,
	googlesql.ASTNodeKindAstDefaultLiteral,
	googlesql.ASTNodeKindAstDotGeneralizedField,
	googlesql.ASTNodeKindAstDotIdentifier,
	googlesql.ASTNodeKindAstDotStar,
	googlesql.ASTNodeKindAstDotStarWithModifiers,
	googlesql.ASTNodeKindAstExpressionSubquery,
	googlesql.ASTNodeKindAstExpressionWithAlias,
	googlesql.ASTNodeKindAstExtendedPathExpression,
	googlesql.ASTNodeKindAstExtractExpression,
	googlesql.ASTNodeKindAstFloatLiteral,
	googlesql.ASTNodeKindAstFunctionCall,
	googlesql.ASTNodeKindAstGraphIsLabeledPredicate,
	googlesql.ASTNodeKindAstIdentifier,
	googlesql.ASTNodeKindAstInExpression,
	googlesql.ASTNodeKindAstIndexAllColumns,
	googlesql.ASTNodeKindAstInputTableArgument,
	googlesql.ASTNodeKindAstIntLiteral,
	googlesql.ASTNodeKindAstIntOrUnbounded,
	googlesql.ASTNodeKindAstIntervalExpr,
	googlesql.ASTNodeKindAstJsonLiteral,
	googlesql.ASTNodeKindAstLambda,
	googlesql.ASTNodeKindAstLikeExpression,
	googlesql.ASTNodeKindAstMacroBody,
	googlesql.ASTNodeKindAstMaxLiteral,
	googlesql.ASTNodeKindAstNamedArgument,
	googlesql.ASTNodeKindAstNewConstructor,
	googlesql.ASTNodeKindAstNullLiteral,
	googlesql.ASTNodeKindAstNumericLiteral,
	googlesql.ASTNodeKindAstOrExpr,
	googlesql.ASTNodeKindAstParameterExpr,
	googlesql.ASTNodeKindAstPathExpression,
	googlesql.ASTNodeKindAstQuantifiedComparisonExpression,
	googlesql.ASTNodeKindAstRangeLiteral,
	googlesql.ASTNodeKindAstReplaceFieldsExpression,
	googlesql.ASTNodeKindAstSequenceArg,
	googlesql.ASTNodeKindAstStar,
	googlesql.ASTNodeKindAstStarWithModifiers,
	googlesql.ASTNodeKindAstStringLiteral,
	googlesql.ASTNodeKindAstStringLiteralComponent,
	googlesql.ASTNodeKindAstStructBracedConstructor,
	googlesql.ASTNodeKindAstStructConstructorWithKeyword,
	googlesql.ASTNodeKindAstStructConstructorWithParens,
	googlesql.ASTNodeKindAstSystemVariableExpr,
	googlesql.ASTNodeKindAstUnaryExpression,
	googlesql.ASTNodeKindAstUpdateConstructor,
	googlesql.ASTNodeKindAstWithExpression,
}
