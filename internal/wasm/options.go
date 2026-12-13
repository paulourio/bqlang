package wasm

import (
	"fmt"

	"github.com/goccy/go-googlesql"
)

// Init initializes the underlying go-googlesql WASM runtime.
// Calling Init multiple times is safe and idempotent.
func Init() error {
	if err := googlesql.Init(); err != nil {
		return fmt.Errorf("wasm.Init: %w", err)
	}

	return nil
}

// DefaultParserOptions returns ParserOptions configured with BigQuery and
// modern GoogleSQL language features.
//
// The options carry no arena or IdStringPool, so each parse allocates its
// tree in arenas owned by its ParserOutput, and they are freed with it. See
// NewArenaFreeParserOptions.
//
// DefaultParserOptions does not acquire the shared WASM lock so callers may
// invoke it either inside or outside WithLock.
func DefaultParserOptions() *googlesql.ParserOptions {
	if err := Init(); err != nil {
		panic(err)
	}

	po, err := NewArenaFreeParserOptions(DefaultLanguageOptions())
	if err != nil {
		panic(fmt.Errorf("DefaultParserOptions: %w", err))
	}

	return po
}

// NewArenaFreeParserOptions returns ParserOptions with a copy of lang and
// no arena or IdStringPool.
//
// googlesql.NewParserOptions creates both eagerly. Every parse made with
// such options then allocates its tree in the shared arena, which is freed
// only with the options, so options reused across parses grow the WASM
// linear memory by the size of every tree ever parsed (about 64 KiB per
// 150-level nested query) until go-googlesql's 2 GiB limit is reached.
// Without them, GoogleSQL creates arenas per parse, owned by the
// ParserOutput. AST handles keep their ParserOutput alive, so the tree
// stays valid while any node of it is reachable.
func NewArenaFreeParserOptions(lang *googlesql.LanguageOptions) (*googlesql.ParserOptions, error) {
	po, err := googlesql.NewParserOptions2(nil, nil, lang)
	if err != nil {
		return nil, fmt.Errorf("new parser options: %w", err)
	}

	return po, nil
}

// DefaultLanguageOptions returns LanguageOptions enabled for BigQuery SQL,
// procedural scripting, DDL/DML, Pipe syntax, chained calls, inline WITH()
// expressions, GROUP BY ALL, and property graphs.
func DefaultLanguageOptions() *googlesql.LanguageOptions {
	if err := Init(); err != nil {
		panic(err)
	}

	lang, err := googlesql.NewLanguageOptions()
	if err != nil {
		panic(fmt.Errorf("DefaultLanguageOptions: %w", err))
	}

	if err := lang.SetSupportsAllStatementKinds(); err != nil {
		panic(fmt.Errorf("DefaultLanguageOptions: %w", err))
	}

	for _, feat := range defaultLanguageFeatures {
		if err := lang.EnableLanguageFeature(feat); err != nil {
			panic(fmt.Errorf("DefaultLanguageOptions: enable feature %d: %w", feat, err))
		}
	}

	for _, kw := range defaultReservableKeywords {
		if err := lang.EnableReservableKeyword(kw, true); err != nil {
			panic(fmt.Errorf("DefaultLanguageOptions: enable %s: %w", kw, err))
		}
	}

	if err := lang.SetSupportedGenericEntityTypes(defaultEntityTypes); err != nil {
		panic(fmt.Errorf("DefaultLanguageOptions: set generic entity types: %w", err))
	}

	if err := lang.SetSupportedGenericSubEntityTypes(defaultSubEntityTypes); err != nil {
		panic(fmt.Errorf("DefaultLanguageOptions: set generic sub-entity types: %w", err))
	}

	return lang
}

// DefaultErrorMessageOptions returns standard multi-line caret error options
// with a valid stability mode for go-googlesql.
func DefaultErrorMessageOptions() *googlesql.ErrorMessageOptions {
	return &googlesql.ErrorMessageOptions{
		Mode:                     googlesql.ErrorMessageModeErrorMessageMultiLineWithCaret,
		Stability:                googlesql.ErrorMessageStabilityProduction,
		InputOriginalStartLine:   1,
		InputOriginalStartColumn: 1,
	}
}

var (
	defaultReservableKeywords = []string{
		"QUALIFY",
		"GRAPH_TABLE",
		"MATCH_RECOGNIZE",
	}

	defaultEntityTypes = []string{
		"ASSIGNMENT",
		"BI_CAPACITY",
		"CAPACITY",
		"DATA_POLICY",
		"ORGANIZATION",
		"PROJECT",
		"RESERVATION",
	}

	defaultSubEntityTypes = []string{"REPLICA"}

	defaultLanguageFeatures = []googlesql.LanguageFeature{
		googlesql.LanguageFeatureFeatureAnalyticFunctions,
		googlesql.LanguageFeatureFeatureTablesample,
		googlesql.LanguageFeatureFeatureTableValuedFunctions,
		googlesql.LanguageFeatureFeatureCreateAggregateFunction,
		googlesql.LanguageFeatureFeatureCreateTableFunction,
		googlesql.LanguageFeatureFeatureGroupByRollup,
		googlesql.LanguageFeatureFeatureTemplateFunctions,
		googlesql.LanguageFeatureFeatureCreateTablePartitionBy,
		googlesql.LanguageFeatureFeatureCreateTableClusterBy,
		googlesql.LanguageFeatureFeatureNumericType,
		googlesql.LanguageFeatureFeatureBignumericType,
		googlesql.LanguageFeatureFeatureJsonType,
		googlesql.LanguageFeatureFeatureIntervalType,
		googlesql.LanguageFeatureFeatureGeography,
		googlesql.LanguageFeatureFeatureParameterizedTypes,
		googlesql.LanguageFeatureFeatureNamedArguments,
		googlesql.LanguageFeatureFeatureCreateTableNotNull,
		googlesql.LanguageFeatureFeatureCreateTableLike,
		googlesql.LanguageFeatureFeatureCreateTableClone,
		googlesql.LanguageFeatureFeatureCreateTableCopy,
		googlesql.LanguageFeatureFeatureCreateSnapshotTable,
		googlesql.LanguageFeatureFeatureCreateExternalTableWithTableElementList,
		googlesql.LanguageFeatureFeatureCreateExternalTableWithPartitionColumns,
		googlesql.LanguageFeatureFeatureCreateExternalTableWithConnection,
		googlesql.LanguageFeatureFeatureCreateMaterializedViewPartitionBy,
		googlesql.LanguageFeatureFeatureCreateMaterializedViewClusterBy,
		googlesql.LanguageFeatureFeatureCreateViewWithColumnList,
		googlesql.LanguageFeatureFeatureCreateViewsWithColumnOptions,
		googlesql.LanguageFeatureFeatureUnenforcedPrimaryKeys,
		googlesql.LanguageFeatureFeatureForeignKeys,
		googlesql.LanguageFeatureFeatureCheckConstraint,
		googlesql.LanguageFeatureFeatureAlterColumnSetDataType,
		googlesql.LanguageFeatureFeatureAlterTableRenameColumn,
		googlesql.LanguageFeatureFeatureAllowLegacyRowAccessPolicySyntax,
		googlesql.LanguageFeatureFeatureV11SelectStarExceptReplace,
		googlesql.LanguageFeatureFeatureV11OrderByInAggregate,
		googlesql.LanguageFeatureFeatureV11LimitInAggregate,
		googlesql.LanguageFeatureFeatureV11HavingInAggregate,
		googlesql.LanguageFeatureFeatureV11NullHandlingModifierInAnalytic,
		googlesql.LanguageFeatureFeatureV11NullHandlingModifierInAggregate,
		googlesql.LanguageFeatureFeatureV11ForSystemTimeAsOf,
		googlesql.LanguageFeatureFeatureV12CivilTime,
		googlesql.LanguageFeatureFeatureV12SafeFunctionCall,
		googlesql.LanguageFeatureFeatureV12WeekWithWeekday,
		googlesql.LanguageFeatureFeatureV12GeneratedColumns,
		googlesql.LanguageFeatureFeatureGeneratedByDefault,
		googlesql.LanguageFeatureFeatureIdentityColumns,
		googlesql.LanguageFeatureFeatureAlterColumnSetGeneratedAsIdentity,
		googlesql.LanguageFeatureFeatureAlterColumnDropGenerated,
		googlesql.LanguageFeatureFeatureEnableAlterTableAddColumnGeneratedExpr,
		googlesql.LanguageFeatureFeatureExternalSchemaDdl,
		googlesql.LanguageFeatureFeatureCreateIndexPartitionBy,
		googlesql.LanguageFeatureFeatureCreateTableWithConnection,
		googlesql.LanguageFeatureFeatureCreateMaterializedViewAsReplicaOf,
		googlesql.LanguageFeatureFeatureAlterViewsAlterColumnSetOptions,
		googlesql.LanguageFeatureFeatureAlterMaterializedViewAlterColumnSetOptions,
		googlesql.LanguageFeatureFeatureV13AllowConsecutiveOn,
		googlesql.LanguageFeatureFeatureV13AllowDashesInTableName,
		googlesql.LanguageFeatureFeatureNullsFirstLastInOrderBy,
		googlesql.LanguageFeatureFeatureV13IsDistinct,
		googlesql.LanguageFeatureFeatureV13Qualify,
		googlesql.LanguageFeatureFeatureV13RemoteFunction,
		googlesql.LanguageFeatureFeatureV13Pivot,
		googlesql.LanguageFeatureFeatureV13Unpivot,
		googlesql.LanguageFeatureFeatureV13WithRecursive,
		googlesql.LanguageFeatureFeatureV13FormatInCast,
		googlesql.LanguageFeatureFeatureV13CollationSupport,
		googlesql.LanguageFeatureFeatureV13ForIn,
		googlesql.LanguageFeatureFeatureV13Repeat,
		googlesql.LanguageFeatureFeatureV13CaseStmt,
		googlesql.LanguageFeatureFeatureV13ScriptLabel,
		googlesql.LanguageFeatureFeatureV13ColumnDefaultValue,
		googlesql.LanguageFeatureFeatureV13OmitInsertColumnList,
		googlesql.LanguageFeatureFeaturePipes,
		googlesql.LanguageFeatureFeaturePipeIf,
		googlesql.LanguageFeatureFeaturePipeFork,
		googlesql.LanguageFeatureFeaturePipeTee,
		googlesql.LanguageFeatureFeaturePipeWith,
		googlesql.LanguageFeatureFeaturePipeExportData,
		googlesql.LanguageFeatureFeaturePipeCreateTable,
		googlesql.LanguageFeatureFeaturePipeInsert,
		googlesql.LanguageFeatureFeaturePipeAssert,
		googlesql.LanguageFeatureFeaturePipeLog,
		googlesql.LanguageFeatureFeaturePipeDescribe,
		googlesql.LanguageFeatureFeaturePipeStaticDescribe,
		googlesql.LanguageFeatureFeatureStatementWithPipeOperators,
		googlesql.LanguageFeatureFeatureV14PipeRecursiveUnion,
		googlesql.LanguageFeatureFeatureV14PipeNamedWindows,
		googlesql.LanguageFeatureFeatureV14WithExpression,
		googlesql.LanguageFeatureFeatureV14ChainedFunctionCalls,
		googlesql.LanguageFeatureFeatureV13LikeAnySomeAll,
		googlesql.LanguageFeatureFeatureV14LikeAnySomeAllArray,
		googlesql.LanguageFeatureFeatureV14LikeAnySomeAllSubquery,
		googlesql.LanguageFeatureFeatureGeneralQuantifiedComparisons,
		googlesql.LanguageFeatureFeatureV14GroupByAll,
		googlesql.LanguageFeatureFeatureV14GroupingBuiltin,
		googlesql.LanguageFeatureFeatureV14GroupingSets,
		googlesql.LanguageFeatureFeatureMultiGroupingSets,
		googlesql.LanguageFeatureFeatureV14MultilevelAggregation,
		googlesql.LanguageFeatureFeatureMultilevelAggregationOnUdas,
		googlesql.LanguageFeatureFeatureV14AggregateFiltering,
		googlesql.LanguageFeatureFeatureDifferentialPrivacy,
		googlesql.LanguageFeatureFeatureDifferentialPrivacyReportFunctions,
		googlesql.LanguageFeatureFeatureDifferentialPrivacyNested,
		googlesql.LanguageFeatureFeatureV14LoadDataPartitions,
		googlesql.LanguageFeatureFeatureV14LoadDataTempTable,
		googlesql.LanguageFeatureFeatureV14MatchRecognize,
		googlesql.LanguageFeatureFeatureV14RemoteModel,
		googlesql.LanguageFeatureFeatureV14EnableMeasures,
		googlesql.LanguageFeatureFeatureV14SqlGraph,
		googlesql.LanguageFeatureFeatureV14SqlGraphAdvancedQuery,
		googlesql.LanguageFeatureFeatureV14SqlGraphBoundedPathQuantification,
		googlesql.LanguageFeatureFeatureSqlGraphUnboundedPathQuantification,
		googlesql.LanguageFeatureFeatureV14SqlGraphPathMode,
		googlesql.LanguageFeatureFeatureV14SqlGraphPathType,
		googlesql.LanguageFeatureFeatureGroupByGraphPath,
		googlesql.LanguageFeatureFeatureV14SqlGraphPathSearchPrefixPathCount,
		googlesql.LanguageFeatureFeatureV14SqlGraphCheapestPath,
		googlesql.LanguageFeatureFeatureV14SqlGraphExposeGraphElement,
		googlesql.LanguageFeatureFeatureV14SqlGraphDynamicElementType,
		googlesql.LanguageFeatureFeatureSqlGraphReturnExtensions,
		googlesql.LanguageFeatureFeatureSqlGraphCall,
		googlesql.LanguageFeatureFeatureSqlGraphDefaultLabelAndPropertyDefinitionOptions,
		googlesql.LanguageFeatureFeatureSqlGraphMeasureDdl,
		googlesql.LanguageFeatureFeatureAnnotationFramework,
		googlesql.LanguageFeatureFeatureRangeType,
		googlesql.LanguageFeatureFeatureV14UuidType,
		googlesql.LanguageFeatureFeatureEncryption,
		googlesql.LanguageFeatureFeatureJsonArrayFunctions,
		googlesql.LanguageFeatureFeatureJsonValueExtractionFunctions,
		googlesql.LanguageFeatureFeatureJsonLaxValueExtractionFunctions,
		googlesql.LanguageFeatureFeatureJsonConstructorFunctions,
		googlesql.LanguageFeatureFeatureJsonMutatorFunctions,
		googlesql.LanguageFeatureFeatureJsonContainsFunction,
		googlesql.LanguageFeatureFeatureJsonKeysFunction,
		googlesql.LanguageFeatureFeatureJsonQueryLax,
		googlesql.LanguageFeatureFeatureJsonFlattenFunction,
		googlesql.LanguageFeatureFeatureJsonArrayValueExtractionFunctions,
		googlesql.LanguageFeatureFeatureJsonMoreValueExtractionFunctions,
		googlesql.LanguageFeatureFeatureArrayAggregationFunctions,
		googlesql.LanguageFeatureFeatureArrayFindFunctions,
		googlesql.LanguageFeatureFeatureArrayZip,
		googlesql.LanguageFeatureFeatureArrayDistinct,
		googlesql.LanguageFeatureFeatureArrayGreatestLeast,
		googlesql.LanguageFeatureFeatureEnableEditDistanceBytes,
		googlesql.LanguageFeatureFeatureRoundWithRoundingMode,
		googlesql.LanguageFeatureFeatureCbrtFunctions,
		googlesql.LanguageFeatureFeatureDateTimeConstructors,
		googlesql.LanguageFeatureFeatureDateArithmetics,
		googlesql.LanguageFeatureFeatureAdditionalStringFunctions,
		googlesql.LanguageFeatureFeatureTimeBucketFunctions,
		googlesql.LanguageFeatureFeatureNullifzeroZeroifnull,
		// UPDATE ... FROM, and set operations with BY NAME or CORRESPONDING.
		googlesql.LanguageFeatureFeatureDmlUpdateWithJoin,
		googlesql.LanguageFeatureFeatureV14ByName,
		googlesql.LanguageFeatureFeatureV14Corresponding,
		googlesql.LanguageFeatureFeatureV14CorrespondingFull,
		// PI, TYPEOF, and the KLL_QUANTILES.*_FLOAT64 functions.
		googlesql.LanguageFeatureFeaturePiFunctions,
		googlesql.LanguageFeatureFeatureTypeofFunction,
		googlesql.LanguageFeatureFeatureKllFloat64PrimaryWithDoubleAlias,
		// Additional BigQuery-verified SQL features: subqueries with WITH,
		// GROUP BY STRUCT/ARRAY, DECIMAL/BIGDECIMAL aliases, REGEXP_EXTRACT
		// optional args & REGEXP_SUBSTR, extended date/time & geography
		// signatures, bare array & struct positional accessors, constant JSON
		// paths, mixed-type CONCAT, literal concatenation, CTAS column lists,
		// field annotations, BYTES bitwise aggregates, KLL weights, inverse
		// trig, float distance functions, AGGREGATION_THRESHOLD, recursive
		// collation, pipe CALL INPUT TABLE, CLONE DATA, remote/aliased DDL,
		// and templated/ARRAY_FIRST_N helpers.
		googlesql.LanguageFeatureFeatureWithOnSubquery,
		googlesql.LanguageFeatureFeatureGroupByStruct,
		googlesql.LanguageFeatureFeatureGroupByArray,
		googlesql.LanguageFeatureFeatureDecimalAlias,
		googlesql.LanguageFeatureFeatureAllowRegexpExtractOptionals,
		googlesql.LanguageFeatureFeatureExtendedDateTimeSignatures,
		googlesql.LanguageFeatureFeatureExtendedGeographyParsers,
		googlesql.LanguageFeatureFeatureBareArrayAccess,
		googlesql.LanguageFeatureFeatureStructPositionalAccessor,
		googlesql.LanguageFeatureFeatureEnableConstantExpressionInJsonPath,
		googlesql.LanguageFeatureFeatureConcatMixedTypes,
		googlesql.LanguageFeatureFeatureLiteralConcatenation,
		googlesql.LanguageFeatureFeatureCreateTableAsSelectColumnList,
		googlesql.LanguageFeatureFeatureCreateTableFieldAnnotations,
		googlesql.LanguageFeatureFeatureBitwiseAggregateBytesSignatures,
		googlesql.LanguageFeatureFeatureKllWeights,
		googlesql.LanguageFeatureFeatureInverseTrigFunctions,
		googlesql.LanguageFeatureFeatureEnableFloatDistanceFunctions,
		googlesql.LanguageFeatureFeatureAggregationThreshold,
		googlesql.LanguageFeatureFeatureCollationInWithRecursive,
		googlesql.LanguageFeatureFeaturePipeCallInputTable,
		googlesql.LanguageFeatureFeatureCloneData,
		googlesql.LanguageFeatureFeatureCreateFunctionLanguageWithConnection,
		googlesql.LanguageFeatureFeatureCreateModelWithAliasedQueryList,
		googlesql.LanguageFeatureFeatureTemplatedSqlFunctionResolveWithTypedArgs,
		googlesql.LanguageFeatureFeatureFirstAndLastN,
	}
)
