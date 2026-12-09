package sqlir_test

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"unsafe"

	"github.com/BurntSushi/toml"
	"github.com/goccy/go-googlesql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang"
	"github.com/paulourio/bqlang/internal/sqlir"
	"github.com/paulourio/bqlang/internal/syntax"
	"github.com/paulourio/bqlang/internal/wasm"
)

type corpusTOMLFile struct {
	Setup *struct {
		LanguageOptions *struct {
			DisableQualifyAsKeyword bool `toml:"disable_qualify_as_keyword"`
		} `toml:"language_options"`
	} `toml:"setup"`
	Cases []*struct {
		Description string `toml:"description"`
		Input       string `toml:"input"`
		Formatted   string `toml:"formatted"`
	} `toml:"cases"`
}

func TestFlatASTNodeSizeAndNoPointers(t *testing.T) {
	t.Parallel()

	assert.Equal(t, uintptr(32), unsafe.Sizeof(sqlir.FlatASTNode{}))
	assert.LessOrEqual(t, sqlir.NumASTNodeKinds, len(sqlir.FlatAST{}.KindPresent)*64)

	typ := reflect.TypeFor[sqlir.FlatASTNode]()
	for f := range typ.Fields() {
		assert.False(t, containsPointerType(f.Type), "field %s must not contain pointers", f.Name)
	}
}

func containsPointerType(t reflect.Type) bool {
	switch t.Kind() {
	case reflect.Pointer, reflect.UnsafePointer, reflect.Chan, reflect.Func,
		reflect.Interface, reflect.Map, reflect.Slice, reflect.String:
		return true
	case reflect.Array:
		return containsPointerType(t.Elem())
	case reflect.Struct:
		for f := range t.Fields() {
			if containsPointerType(f.Type) {
				return true
			}
		}

		return false
	default:
		return false
	}
}

func TestDebugStringEdgeCases(t *testing.T) {
	t.Parallel()

	require.NoError(t, wasm.Init())
	po := bqlang.DefaultParserOptions()

	cases := []struct {
		name  string
		sql   string
		check func(t *testing.T, ast *sqlir.FlatAST)
	}{
		{
			name: "multiline string and bytes with fake span terminator",
			sql:  "SELECT '''a) [1-2]\n  IntLiteral(1) [0-1]\nb''', b'''c) [0-1]\nd'''",
			check: func(t *testing.T, ast *sqlir.FlatAST) {
				assert.True(t, ast.HasKind(googlesql.ASTNodeKindAstStringLiteralComponent))
				assert.True(t, ast.HasKind(googlesql.ASTNodeKindAstBytesLiteralComponent))
			},
		},
		{
			name: "backticked identifier with fake span and reserved keyword",
			sql:  "SELECT `a) [1-2]`, `select`, `line1\\nline2` FROM t",
			check: func(t *testing.T, ast *sqlir.FlatAST) {
				var payloads []string
				var quoted int
				for i := range ast.Nodes {
					if ast.Kind(uint32(i)) == googlesql.ASTNodeKindAstIdentifier {
						payloads = append(payloads, ast.Payload(uint32(i)))
						if ast.IsQuoted(uint32(i)) {
							quoted++
						}
					}
				}
				assert.Contains(t, payloads, "a) [1-2]")
				assert.Contains(t, payloads, "select")
				assert.Contains(t, payloads, "line1\nline2")
				assert.Equal(t, 3, quoted)
			},
		},
		{
			name: "show materialized views uppercase synthesized identifier",
			sql:  "SHOW MATERIALIZED VIEWS FROM catalog.adwords LIKE 'KitchenSync%'",
			check: func(t *testing.T, ast *sqlir.FlatAST) {
				var payloads []string
				for i := range ast.Nodes {
					if ast.Kind(uint32(i)) == googlesql.ASTNodeKindAstIdentifier {
						payloads = append(payloads, ast.Payload(uint32(i)))
					}
				}
				assert.Contains(t, payloads, "MATERIALIZED VIEWS")
			},
		},
		{
			name: "drop statement two-word kind and cascade",
			sql:  "DROP EXTERNAL TABLE IF EXISTS proj.ds.t",
			check: func(t *testing.T, ast *sqlir.FlatAST) {
				assert.NotZero(t, ast.Nodes[0].Flags&sqlir.FlagIfExists)
				assert.Equal(t, "EXTERNAL TABLE", ast.Payload(0))
			},
		},
		{
			name: "drop schema with cascade",
			sql:  "DROP SCHEMA IF EXISTS proj.ds CASCADE",
			check: func(t *testing.T, ast *sqlir.FlatAST) {
				assert.NotZero(t, ast.Nodes[0].Flags&sqlir.FlagIfExists)
				assert.Equal(t, "SCHEMA|CASCADE", ast.Payload(0))
			},
		},
		{
			name: "export metadata statement",
			sql:  "EXPORT TABLE METADATA FROM proj.ds.t OPTIONS(uri='gs://bucket/meta')",
			check: func(t *testing.T, ast *sqlir.FlatAST) {
				assert.Equal(t, googlesql.ASTNodeKindAstExportMetadataStatement, ast.Kind(0))
				assert.Equal(t, "TABLE", ast.Payload(0))
			},
		},
		{
			name: "query pivot input",
			sql:  "SELECT * FROM (SELECT 1 AS x, 2 AS y) PIVOT(SUM(x) FOR y IN (2))",
			check: func(t *testing.T, ast *sqlir.FlatAST) {
				found := false
				for i := range ast.Nodes {
					if ast.Kind(uint32(i)) == googlesql.ASTNodeKindAstQuery &&
						(ast.Nodes[i].Flags&sqlir.FlagOptionalOrPivot) != 0 {
						found = true
					}
				}
				assert.True(t, found)
			},
		},
		{
			name: "with recursive and set operations",
			sql:  "WITH RECURSIVE r AS (SELECT 1 AS n UNION ALL SELECT n + 1 FROM r WHERE n < 2) SELECT n FROM r UNION DISTINCT SELECT 3",
			check: func(t *testing.T, ast *sqlir.FlatAST) {
				assert.True(t, ast.HasKind(googlesql.ASTNodeKindAstWithClause))
				var hasRec bool
				var setOps []string
				for i := range ast.Nodes {
					if ast.Kind(uint32(i)) == googlesql.ASTNodeKindAstWithClause &&
						(ast.Nodes[i].Flags&sqlir.FlagRecursive) != 0 {
						hasRec = true
					}
					if ast.Kind(uint32(i)) == googlesql.ASTNodeKindAstSetOperation {
						setOps = append(setOps, ast.Payload(uint32(i)))
					}
				}
				assert.True(t, hasRec)
				assert.Contains(t, setOps, "UNION ALL")
				assert.Contains(t, setOps, "UNION DISTINCT")
			},
		},
		{
			name: "gql optional match and parenthesized graph path pattern",
			sql:  "SELECT * FROM GRAPH_TABLE(g OPTIONAL MATCH ((a)->(b)) RETURN a.id)",
			check: func(t *testing.T, ast *sqlir.FlatAST) {
				var optMatch, parenPath bool
				for i := range ast.Nodes {
					if ast.Kind(uint32(i)) == googlesql.ASTNodeKindAstGqlMatch &&
						(ast.Nodes[i].Flags&sqlir.FlagOptionalOrPivot) != 0 {
						optMatch = true
					}
					if ast.Kind(uint32(i)) == googlesql.ASTNodeKindAstGraphPathPattern &&
						(ast.Nodes[i].Flags&sqlir.FlagParenthesized) != 0 {
						parenPath = true
					}
				}
				assert.True(t, optMatch)
				assert.True(t, parenPath)
			},
		},
		{
			name: "create function 4-group and function parameter default_value",
			sql:  "CREATE TEMP AGGREGATE FUNCTION ds.f(x INT64 DEFAULT 1, y STRING DEFAULT `a)b`) RETURNS INT64 SQL SECURITY INVOKER DETERMINISTIC AS (1)",
			check: func(t *testing.T, ast *sqlir.FlatAST) {
				assert.NotZero(t, ast.Nodes[0].Flags&sqlir.FlagTemp)
				assert.Contains(t, ast.Payload(0), "is_aggregate=true")
				assert.Contains(t, ast.Payload(0), "SQL SECURITY INVOKER")
				assert.Contains(t, ast.Payload(0), "DETERMINISTIC")
				assert.True(t, ast.HasKind(googlesql.ASTNodeKindAstFunctionParameter))
			},
		},
		{
			name: "create procedure 2-group",
			sql:  "CREATE OR REPLACE PROCEDURE ds.p(IN x INT64, OUT y INT64) EXTERNAL SECURITY INVOKER BEGIN SET y = x; END",
			check: func(t *testing.T, ast *sqlir.FlatAST) {
				assert.NotZero(t, ast.Nodes[0].Flags&sqlir.FlagOrReplace)
				assert.Equal(t, "EXTERNAL SECURITY INVOKER", ast.Payload(0))
			},
		},
		{
			name: "create table function vs create index",
			sql:  "CREATE TEMP TABLE FUNCTION ds.tf() AS SELECT 1",
			check: func(t *testing.T, ast *sqlir.FlatAST) {
				assert.NotZero(t, ast.Nodes[0].Flags&sqlir.FlagTemp)
				assert.Empty(t, ast.Payload(0))
			},
		},
		{
			name: "create search index all columns",
			sql:  "CREATE SEARCH INDEX idx ON ds.t(ALL COLUMNS)",
			check: func(t *testing.T, ast *sqlir.FlatAST) {
				assert.Equal(t, "SEARCH", ast.Payload(0))
				assert.True(t, ast.HasKind(googlesql.ASTNodeKindAstIndexAllColumns))
			},
		},
		{
			name: "date time datetime timestamp and max literal",
			sql:  "CREATE TABLE t(s STRING(MAX)) AS SELECT DATE '2026-01-01', TIME '12:00:00', DATETIME '2026-01-01 00:00:00', TIMESTAMP '2026-01-01 00:00:00Z'",
			check: func(t *testing.T, ast *sqlir.FlatAST) {
				assert.True(t, ast.HasKind(googlesql.ASTNodeKindAstMaxLiteral))
				var types []string
				for i := range ast.Nodes {
					if ast.Kind(uint32(i)) == googlesql.ASTNodeKindAstDateOrTimeLiteral {
						types = append(types, ast.Payload(uint32(i)))
					}
				}
				assert.Equal(t, []string{"TYPE_DATE", "TYPE_TIME", "TYPE_DATETIME", "TYPE_TIMESTAMP"}, types)
			},
		},
		{
			name: "ordering asc implicit vs explicit vs desc and null order",
			sql:  "SELECT a, b, c FROM t ORDER BY a, b ASC NULLS FIRST, c DESC NULLS LAST",
			check: func(t *testing.T, ast *sqlir.FlatAST) {
				var orderFlags []uint16
				var nullFlags []uint16
				for i := range ast.Nodes {
					switch ast.Kind(uint32(i)) {
					case googlesql.ASTNodeKindAstOrderingExpression:
						orderFlags = append(orderFlags, ast.Nodes[i].Flags&(sqlir.FlagOrderAsc|sqlir.FlagOrderDesc))
					case googlesql.ASTNodeKindAstNullOrder:
						nullFlags = append(nullFlags, ast.Nodes[i].Flags&(sqlir.FlagNullsFirst|sqlir.FlagNullsLast))
					default:
					}
				}
				assert.Equal(t, []uint16{0, sqlir.FlagOrderAsc, sqlir.FlagOrderDesc}, orderFlags)
				assert.Equal(t, []uint16{sqlir.FlagNullsFirst, sqlir.FlagNullsLast}, nullFlags)
			},
		},
		{
			name: "join variants and outer keyword",
			sql:  "SELECT * FROM a JOIN b ON a.id = b.id LEFT OUTER JOIN c ON a.id = c.id LEFT JOIN d ON a.id = d.id NATURAL RIGHT OUTER JOIN e, f",
			check: func(t *testing.T, ast *sqlir.FlatAST) {
				var outerCount, naturalCount int
				var payloads []string
				for i := range ast.Nodes {
					if ast.Kind(uint32(i)) == googlesql.ASTNodeKindAstJoin {
						if (ast.Nodes[i].Flags & sqlir.FlagOuterJoin) != 0 {
							outerCount++
						}
						if (ast.Nodes[i].Flags & sqlir.FlagNatural) != 0 {
							naturalCount++
						}
						payloads = append(payloads, ast.Payload(uint32(i)))
					}
				}
				assert.Equal(t, 2, outerCount)
				assert.Equal(t, 1, naturalCount)
				assert.Contains(t, payloads, "LEFT")
				assert.Contains(t, payloads, "RIGHT")
				assert.Contains(t, payloads, "COMMA")
			},
		},
		{
			name: "parenthesized expressions and distinct",
			sql:  "SELECT DISTINCT(a), (a + b) * c, COUNT((a)), COUNT(a) FROM t",
			check: func(t *testing.T, ast *sqlir.FlatAST) {
				var parenExprs []string
				for i := range ast.Nodes {
					if (ast.Nodes[i].Flags & sqlir.FlagParenthesized) != 0 {
						parenExprs = append(parenExprs, ast.Text(uint32(i)))
					}
				}
				assert.Equal(t, []string{"a", "a + b", "a"}, parenExprs)
				var aCount int
				for _, expr := range parenExprs {
					if expr == "a" {
						aCount++
					}
				}
				assert.Equal(t, 2, aCount)
			},
		},
		{
			name: "unquoted dashed multi-part bigquery paths",
			sql:  "CREATE TABLE A0-0 As FROM A-0.A",
			check: func(t *testing.T, ast *sqlir.FlatAST) {
				assert.Equal(t, [][]string{{"A-0", "A"}}, ast.TablePaths())
			},
		},
		{
			name: "unquoted dashed project dataset table 3-part",
			sql:  "SELECT * FROM my-project-123.my_dataset.my_table",
			check: func(t *testing.T, ast *sqlir.FlatAST) {
				assert.Equal(t, [][]string{{"my-project-123", "my_dataset", "my_table"}}, ast.TablePaths())
			},
		},
		{
			name: "unquoted dashed gcp-123 and my-proj-1 paths",
			sql:  "SELECT * FROM gcp-123.dataset.table JOIN my-proj-1.ds.tbl ON TRUE",
			check: func(t *testing.T, ast *sqlir.FlatAST) {
				assert.Equal(t, [][]string{
					{"gcp-123", "dataset", "table"},
					{"my-proj-1", "ds", "tbl"},
				}, ast.TablePaths())
			},
		},
		{
			name: "show materialized views with inline comment",
			sql:  "SHOW MATERIALIZED /* c */ VIEWS",
			check: func(t *testing.T, ast *sqlir.FlatAST) {
				var payloads []string
				for i := range ast.Nodes {
					if ast.Kind(uint32(i)) == googlesql.ASTNodeKindAstIdentifier {
						payloads = append(payloads, ast.Payload(uint32(i)))
					}
				}
				assert.Contains(t, payloads, "MATERIALIZED VIEWS")
			},
		},
		{
			name: "crafted multiline string and bytes prefix collision",
			sql:  "SELECT '''abc''' || '''abc) [7-13]\nSelect''', '''abcde) [7-15]\n  Identifier(fake) [0-1]\n''', b'''abcd) [7-15]\n  Identifier(fake) [0-1]\n'''",
			check: func(t *testing.T, ast *sqlir.FlatAST) {
				var strCount, bytesCount int
				for i := range ast.Nodes {
					switch ast.Kind(uint32(i)) {
					case googlesql.ASTNodeKindAstStringLiteralComponent:
						strCount++
					case googlesql.ASTNodeKindAstBytesLiteralComponent:
						bytesCount++
					default:
					}
				}
				assert.Equal(t, 3, strCount)
				assert.Equal(t, 1, bytesCount)
			},
		},
		{
			name: "pipe aggregate group by nulls last grouping item order unspecified",
			sql:  "|>AggregAte group BY 0 nulls lAst",
			check: func(t *testing.T, ast *sqlir.FlatAST) {
				var found bool
				for i := range ast.Nodes {
					if ast.Kind(uint32(i)) == googlesql.ASTNodeKindAstGroupingItemOrder {
						found = true
						assert.Equal(t, "UNSPECIFIED", ast.Payload(uint32(i)))
					}
				}
				assert.True(t, found)
			},
		},
		{
			name: "join with outer inside hint does not set FlagOuterJoin",
			sql:  "SELECT * FROM a JOIN @{`outer`=1, foo='outer'} b ON a.id = b.id",
			check: func(t *testing.T, ast *sqlir.FlatAST) {
				for i := range ast.Nodes {
					if ast.Kind(uint32(i)) == googlesql.ASTNodeKindAstJoin {
						assert.Zero(t, ast.Nodes[i].Flags&sqlir.FlagOuterJoin)
					}
				}
			},
		},
		{
			name: "parenthesized chained call multi-arg cast extract in array window",
			sql:  "SELECT (raw_name).trim(), COALESCE((a), b), COALESCE(a, (b)), CAST((a) AS INT64), EXTRACT(DAY FROM (d)), x IN (1, 2), x IN ((1), 2), x IN (SELECT 1), x IN ((SELECT 1)), x = ANY (SELECT 1), x = ANY ((SELECT 1)), ARRAY[(1)], SUM(x) OVER (PARTITION BY (a)) FROM t",
			check: func(t *testing.T, ast *sqlir.FlatAST) {
				var parenExprs []string
				var parenQueryCount int
				for i := range ast.Nodes {
					n := ast.Nodes[i]
					if (n.Flags & sqlir.FlagParenthesized) != 0 {
						parenExprs = append(parenExprs, ast.Text(uint32(i)))
						if ast.Kind(uint32(i)) == googlesql.ASTNodeKindAstQuery {
							parenQueryCount++
						}
					}
				}
				assert.Contains(t, parenExprs, "raw_name")
				assert.Contains(t, parenExprs, "b")
				assert.Contains(t, parenExprs, "d")
				assert.Contains(t, parenExprs, "1")
				assert.Contains(t, parenExprs, "SELECT 1")
				assert.Equal(t, 1, parenQueryCount, "only x IN ((SELECT 1)) should set FlagParenthesized on ASTQuery")
				assert.Equal(t, 3, countStringOccurrences(parenExprs, "a"))
				assert.Equal(t, 2, countStringOccurrences(parenExprs, "1"))
			},
		},
		{
			name: "mandatory clause parens do not set FlagParenthesized",
			sql:  "SELECT x FROM A JOIN B USING (x)",
			check: func(t *testing.T, ast *sqlir.FlatAST) {
				assert.Empty(t, collectParenthesizedTexts(ast))
			},
		},
		{
			name: "star except list parens do not set FlagParenthesized",
			sql:  "SELECT * EXCEPT (col) FROM t",
			check: func(t *testing.T, ast *sqlir.FlatAST) {
				assert.Empty(t, collectParenthesizedTexts(ast))
			},
		},
		{
			name: "create function sql body parens do not set FlagParenthesized",
			sql:  "CREATE FUNCTION f(x INT64) AS (x * 3)",
			check: func(t *testing.T, ast *sqlir.FlatAST) {
				assert.Empty(t, collectParenthesizedTexts(ast))
			},
		},
		{
			name: "tablesample repeatable parens do not set FlagParenthesized",
			sql:  "SELECT * FROM t TABLESAMPLE RESERVOIR (100 ROWS) REPEATABLE(10)",
			check: func(t *testing.T, ast *sqlir.FlatAST) {
				assert.Empty(t, collectParenthesizedTexts(ast))
			},
		},
		{
			name: "grouping sets single-expr parens set FlagParenthesized",
			sql:  "SELECT a, b, SUM(x) FROM t GROUP BY GROUPING SETS ((a, b), (a), ())",
			check: func(t *testing.T, ast *sqlir.FlatAST) {
				var parenKinds []googlesql.ASTNodeKind
				for i := range ast.Nodes {
					if (ast.Nodes[i].Flags & sqlir.FlagParenthesized) != 0 {
						parenKinds = append(parenKinds, ast.Kind(uint32(i)))
					}
				}
				assert.Equal(t, []googlesql.ASTNodeKind{googlesql.ASTNodeKindAstPathExpression}, parenKinds)
			},
		},
		{
			name: "like any single and double subquery parens",
			sql:  "SELECT x LIKE ANY (SELECT 'a'), x LIKE ANY ((SELECT 'a')), x = ANY ((SELECT 1)) FROM t",
			check: func(t *testing.T, ast *sqlir.FlatAST) {
				assert.Empty(t, collectParenthesizedTexts(ast))
			},
		},
		{
			name: "pipe aliased query expression and double paren table subquery",
			sql:  "FROM ((SELECT 1)) AS x |> SELECT *",
			check: func(t *testing.T, ast *sqlir.FlatAST) {
				assert.Empty(t, collectParenthesizedTexts(ast))
			},
		},
		{
			name: "pipe outer aliased query expression",
			sql:  "(SELECT 1) AS x |> SELECT *",
			check: func(t *testing.T, ast *sqlir.FlatAST) {
				assert.Empty(t, collectParenthesizedTexts(ast))
			},
		},
		{
			name: "double and quadruple parenthesized scalar subqueries",
			sql:  "SELECT ((SELECT 1)), ((((SELECT 2))))",
			check: func(t *testing.T, ast *sqlir.FlatAST) {
				assert.Empty(t, collectParenthesizedTexts(ast))
			},
		},
		{
			name: "parenthesized exists and array expression subqueries",
			sql:  "SELECT (EXISTS (SELECT 1)), (ARRAY (SELECT 1))",
			check: func(t *testing.T, ast *sqlir.FlatAST) {
				var parenKinds []googlesql.ASTNodeKind
				for i := range ast.Nodes {
					if (ast.Nodes[i].Flags & sqlir.FlagParenthesized) != 0 {
						parenKinds = append(parenKinds, ast.Kind(uint32(i)))
					}
				}
				assert.Equal(t, []googlesql.ASTNodeKind{
					googlesql.ASTNodeKindAstExpressionSubquery,
					googlesql.ASTNodeKindAstExpressionSubquery,
				}, parenKinds)
			},
		},
		{
			name: "exists and in with parenthesized hint expressions",
			sql:  "SELECT EXISTS @{`foo`=COALESCE(1, 2)} (SELECT 1), x IN @{`foo`=COALESCE(1, 2)} (SELECT 1) FROM t",
			check: func(t *testing.T, ast *sqlir.FlatAST) {
				assert.Empty(t, collectParenthesizedTexts(ast))
			},
		},
		{
			name: "execute immediate parenthesized sql and using args",
			sql:  "EXECUTE IMMEDIATE ('SELECT ?1') INTO x USING (1) AS p, ((2)) AS q",
			check: func(t *testing.T, ast *sqlir.FlatAST) {
				assert.Equal(t, []string{"'SELECT ?1'", "1", "2"}, collectParenthesizedTexts(ast))
			},
		},
		{
			name: "in and any with parenthesized array and exists subqueries",
			sql:  "SELECT x IN ((ARRAY(SELECT 1))), x IN ((EXISTS(SELECT 1))), x = ANY ((ARRAY(SELECT 1))) FROM t",
			check: func(t *testing.T, ast *sqlir.FlatAST) {
				var parenExprSubqueries, parenQueries int
				for i := range ast.Nodes {
					if (ast.Nodes[i].Flags & sqlir.FlagParenthesized) == 0 {
						continue
					}
					switch ast.Kind(uint32(i)) {
					case googlesql.ASTNodeKindAstExpressionSubquery:
						parenExprSubqueries++
					case googlesql.ASTNodeKindAstQuery:
						parenQueries++
					default:
					}
				}
				assert.Equal(t, 3, parenExprSubqueries)
				assert.Zero(t, parenQueries)
			},
		},
		{
			name: "grouping sets double and triple parenthesized expressions",
			sql:  "SELECT a FROM t GROUP BY GROUPING SETS (((a))), GROUPING SETS ((((a) + 1)))",
			check: func(t *testing.T, ast *sqlir.FlatAST) {
				var parenKinds []googlesql.ASTNodeKind
				for i := range ast.Nodes {
					if (ast.Nodes[i].Flags & sqlir.FlagParenthesized) != 0 {
						parenKinds = append(parenKinds, ast.Kind(uint32(i)))
					}
				}
				assert.Equal(t, []googlesql.ASTNodeKind{
					googlesql.ASTNodeKindAstPathExpression,
					googlesql.ASTNodeKindAstBinaryExpression,
					googlesql.ASTNodeKindAstPathExpression,
				}, parenKinds)
			},
		},
		{
			name: "grouping sets parenthesized leaf literals",
			sql:  "SELECT 0 GROUP BY GROUPING SETS((0), ((0)), (((0))), ((0 /* c */)), (1.5), (TRUE), (NULL))",
			check: func(t *testing.T, ast *sqlir.FlatAST) {
				var parenKinds []googlesql.ASTNodeKind
				var leafPayloads []string
				for i := range ast.Nodes {
					id := uint32(i)
					k := ast.Kind(id)
					switch k {
					case googlesql.ASTNodeKindAstIntLiteral,
						googlesql.ASTNodeKindAstFloatLiteral,
						googlesql.ASTNodeKindAstBooleanLiteral,
						googlesql.ASTNodeKindAstNullLiteral:
						leafPayloads = append(leafPayloads, ast.Payload(id))
					default:
					}
					if (ast.Nodes[i].Flags & sqlir.FlagParenthesized) != 0 {
						parenKinds = append(parenKinds, k)
					}
				}
				assert.Equal(t, []googlesql.ASTNodeKind{
					googlesql.ASTNodeKindAstIntLiteral,
					googlesql.ASTNodeKindAstIntLiteral,
					googlesql.ASTNodeKindAstIntLiteral,
					googlesql.ASTNodeKindAstIntLiteral,
					googlesql.ASTNodeKindAstFloatLiteral,
					googlesql.ASTNodeKindAstBooleanLiteral,
					googlesql.ASTNodeKindAstNullLiteral,
				}, parenKinds)
				assert.Equal(t, []string{"0", "0", "0", "0", "0", "1.5", "TRUE", "NULL"}, leafPayloads)
			},
		},
		{
			name: "extend right trailing parenthesized partition by and cluster by",
			sql:  "CREATE TABLE A0(A A)PARTITION BY A,(0) CLUSTER BY A,((1))",
			check: func(t *testing.T, ast *sqlir.FlatAST) {
				var parenKinds []googlesql.ASTNodeKind
				for i := range ast.Nodes {
					if (ast.Nodes[i].Flags & sqlir.FlagParenthesized) != 0 {
						parenKinds = append(parenKinds, ast.Kind(uint32(i)))
					}
				}
				assert.Equal(t, []googlesql.ASTNodeKind{
					googlesql.ASTNodeKindAstIntLiteral,
					googlesql.ASTNodeKindAstIntLiteral,
				}, parenKinds)
			},
		},
		{
			name: "window partition by trailing parenthesized expression and unparenthesized control",
			sql:  "SELECT SUM(a) OVER (PARTITION BY a, (b)), SUM(a) OVER (PARTITION BY a, b) FROM t",
			check: func(t *testing.T, ast *sqlir.FlatAST) {
				var parenKinds []googlesql.ASTNodeKind
				for i := range ast.Nodes {
					if (ast.Nodes[i].Flags & sqlir.FlagParenthesized) != 0 {
						parenKinds = append(parenKinds, ast.Kind(uint32(i)))
					}
				}
				assert.Equal(t, []googlesql.ASTNodeKind{
					googlesql.ASTNodeKindAstPathExpression,
				}, parenKinds)
			},
		},
		{
			name: "pipe assert trailing parenthesized expression",
			sql:  "FROM t |> ASSERT TRUE, (FALSE)",
			check: func(t *testing.T, ast *sqlir.FlatAST) {
				var parenKinds []googlesql.ASTNodeKind
				for i := range ast.Nodes {
					if (ast.Nodes[i].Flags & sqlir.FlagParenthesized) != 0 {
						parenKinds = append(parenKinds, ast.Kind(uint32(i)))
					}
				}
				assert.Equal(t, []googlesql.ASTNodeKind{
					googlesql.ASTNodeKindAstBooleanLiteral,
				}, parenKinds)
			},
		},
		{
			name: "set operation trailing parenthesized query",
			sql:  "SELECT 1 UNION ALL (SELECT 2) UNION ALL (SELECT 3)",
			check: func(t *testing.T, ast *sqlir.FlatAST) {
				var parenKinds []googlesql.ASTNodeKind
				for i := range ast.Nodes {
					if (ast.Nodes[i].Flags & sqlir.FlagParenthesized) != 0 {
						parenKinds = append(parenKinds, ast.Kind(uint32(i)))
					}
				}
				assert.Equal(t, []googlesql.ASTNodeKind{
					googlesql.ASTNodeKindAstQuery,
					googlesql.ASTNodeKindAstQuery,
				}, parenKinds)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			tokens, mask := syntax.ScanWithFlags(tc.sql)
			stmt, err := parseSingleStatementForTest(tc.sql, po)
			require.NoError(t, err)

			flatFast, err := sqlir.ExtractFlatAST(tc.sql, stmt, tokens, mask)
			require.NoError(t, err)
			assert.False(t, flatFast.UsedFallback)

			flatWalk, err := sqlir.ExtractFlatASTFallback(tc.sql, stmt, tokens, mask)
			require.NoError(t, err)
			assert.True(t, flatWalk.UsedFallback)

			assert.True(t, flatFast.Equal(flatWalk), "fast vs fallback mismatch for %s", tc.name)
			validateArenaInvariants(t, flatFast)

			if tc.check != nil {
				tc.check(t, flatFast)
			}
		})
	}

	t.Run("direct decode macro body and trailing-space set op", func(t *testing.T) {
		t.Parallel()

		macroSQL := "DEFINE MACRO m a) [1-2]\nb"
		macroDS := "DefineMacroStatement [0-25]\n  Identifier(m) [13-14]\n  MacroBody(a) [1-2]\nb) [15-25]\n"
		macroAST, err := sqlir.DecodeDebugString(macroSQL, macroDS, nil, 0)
		require.NoError(t, err)
		assert.True(t, macroAST.HasKind(googlesql.ASTNodeKindAstMacroBody))
		assert.Equal(t, "a) [1-2]\nb", macroAST.Payload(2))

		unionDS := "QueryStatement [0-24]\n  Query [0-24]\n    SetOperation(UNION ) [0-24]\n"
		unionAST, err := sqlir.DecodeDebugString("SELECT 1 UNION SELECT 2 ", unionDS, nil, 0)
		require.NoError(t, err)
		assert.Equal(t, "UNION", unionAST.Payload(2))
	})

	t.Run("custom language features parenthesized parity", func(t *testing.T) {
		t.Parallel()

		customPO := makeCustomFeaturesParserOptions(t,
			googlesql.LanguageFeatureFeatureTtl,
			googlesql.LanguageFeatureFeatureInsertOnConflictClause,
			googlesql.LanguageFeatureFeatureBracedProtoConstructors,
			googlesql.LanguageFeatureFeatureV14UpdateConstructor,
		)

		featureCases := []struct {
			name  string
			sql   string
			check func(t *testing.T, ast *sqlir.FlatAST)
		}{
			{
				name: "create table ttl mandatory parens",
				sql:  "CREATE TABLE t (ts TIMESTAMP) ROW DELETION POLICY (ts < CURRENT_TIMESTAMP())",
				check: func(t *testing.T, ast *sqlir.FlatAST) {
					assert.Empty(t, collectParenthesizedTexts(ast))
				},
			},
			{
				name: "create table ttl double parens",
				sql:  "CREATE TABLE t (ts TIMESTAMP) ROW DELETION POLICY ((ts < CURRENT_TIMESTAMP()))",
				check: func(t *testing.T, ast *sqlir.FlatAST) {
					var parenKinds []googlesql.ASTNodeKind
					for i := range ast.Nodes {
						if (ast.Nodes[i].Flags & sqlir.FlagParenthesized) != 0 {
							parenKinds = append(parenKinds, ast.Kind(uint32(i)))
						}
					}
					assert.Equal(t, []googlesql.ASTNodeKind{googlesql.ASTNodeKindAstBinaryExpression}, parenKinds)
				},
			},
			{
				name: "alter table add and replace ttl mandatory parens",
				sql:  "ALTER TABLE t ADD ROW DELETION POLICY IF NOT EXISTS (ts < CURRENT_TIMESTAMP()), REPLACE ROW DELETION POLICY IF EXISTS (ts < CURRENT_TIMESTAMP())",
				check: func(t *testing.T, ast *sqlir.FlatAST) {
					assert.Empty(t, collectParenthesizedTexts(ast))
				},
			},
			{
				name: "insert on conflict single query parens",
				sql:  "INSERT INTO t (a) (SELECT 1) ON CONFLICT DO NOTHING",
				check: func(t *testing.T, ast *sqlir.FlatAST) {
					assert.Empty(t, collectParenthesizedTexts(ast))
				},
			},
			{
				name: "insert on conflict double query parens",
				sql:  "INSERT INTO t (a) ((SELECT 1)) ON CONFLICT DO NOTHING",
				check: func(t *testing.T, ast *sqlir.FlatAST) {
					var parenKinds []googlesql.ASTNodeKind
					for i := range ast.Nodes {
						if (ast.Nodes[i].Flags & sqlir.FlagParenthesized) != 0 {
							parenKinds = append(parenKinds, ast.Kind(uint32(i)))
						}
					}
					assert.Equal(t, []googlesql.ASTNodeKind{googlesql.ASTNodeKindAstQuery}, parenKinds)
				},
			},
			{
				name: "parenthesized update constructor",
				sql:  "SELECT (f(x){a: 1})",
				check: func(t *testing.T, ast *sqlir.FlatAST) {
					var parenKinds []googlesql.ASTNodeKind
					for i := range ast.Nodes {
						if (ast.Nodes[i].Flags & sqlir.FlagParenthesized) != 0 {
							parenKinds = append(parenKinds, ast.Kind(uint32(i)))
						}
					}
					assert.Equal(t, []googlesql.ASTNodeKind{googlesql.ASTNodeKindAstUpdateConstructor}, parenKinds)
				},
			},
		}

		for _, tc := range featureCases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				tokens, mask := syntax.ScanWithFlags(tc.sql)
				stmt, err := parseSingleStatementForTest(tc.sql, customPO)
				require.NoError(t, err)

				flatFast, err := sqlir.ExtractFlatAST(tc.sql, stmt, tokens, mask)
				require.NoError(t, err)
				assert.False(t, flatFast.UsedFallback)

				flatWalk, err := sqlir.ExtractFlatASTFallback(tc.sql, stmt, tokens, mask)
				require.NoError(t, err)
				assert.True(t, flatWalk.UsedFallback)

				assert.True(t, flatFast.Equal(flatWalk), "fast vs fallback mismatch for %s", tc.name)
				validateArenaInvariants(t, flatFast)

				if tc.check != nil {
					tc.check(t, flatFast)
				}
			})
		}
	})
}

func TestFlatASTEquivalenceFormatterCorpus(t *testing.T) {
	t.Parallel()

	require.NoError(t, wasm.Init())

	files, err := filepath.Glob(filepath.Join("..", "..", "formatter", "testdata", "*.toml"))
	require.NoError(t, err)
	require.Len(t, files, 71)

	defaultPO := bqlang.DefaultParserOptions()
	noQualifyPO := makeNoQualifyParserOptions(t)

	stmtCount := 0
	for _, path := range files {
		data, readErr := os.ReadFile(path)
		require.NoError(t, readErr, path)

		var tf corpusTOMLFile
		require.NoError(t, toml.Unmarshal(data, &tf), path)

		po := defaultPO
		if tf.Setup != nil && tf.Setup.LanguageOptions != nil && tf.Setup.LanguageOptions.DisableQualifyAsKeyword {
			po = noQualifyPO
		}

		for idx, c := range tf.Cases {
			for _, sqlText := range []string{c.Input, c.Formatted} {
				if strings.TrimSpace(sqlText) == "" {
					continue
				}

				stmtCount += verifyCorpusSQL(t, path, idx, sqlText, po)
			}
		}
	}

	assert.Greater(t, stmtCount, 500)
}

func verifyCorpusSQL(t *testing.T, path string, caseIdx int, rawSQL string, po *googlesql.ParserOptions) int {
	t.Helper()

	tokens := syntax.Scan(rawSQL)
	proj := syntax.ProjectSQL(rawSQL, tokens)
	projTokens, projMask := syntax.ScanWithFlags(proj.SQL)
	spans := syntax.SplitStatements(proj.SQL, projTokens)

	count := 0
	for _, sp := range spans {
		stmtSQL := proj.SQL[sp.Start:sp.End]
		if strings.TrimSpace(stmtSQL) == "" {
			continue
		}

		stmtTokens, stmtMask := syntax.ScanWithFlags(stmtSQL)
		stmt, parseErr := parseSingleStatementForTest(stmtSQL, po)
		if parseErr != nil {
			continue
		}

		flatFast, err := sqlir.ExtractFlatAST(stmtSQL, stmt, stmtTokens, stmtMask)
		require.NoError(t, err, "%s case %d: %s", path, caseIdx, stmtSQL)
		assert.False(t, flatFast.UsedFallback, "%s case %d triggered fallback on %s", path, caseIdx, stmtSQL)

		flatWalk, err := sqlir.ExtractFlatASTFallback(stmtSQL, stmt, stmtTokens, stmtMask)
		require.NoError(t, err, "%s case %d fallback: %s", path, caseIdx, stmtSQL)

		assert.True(t, flatFast.Equal(flatWalk), "%s case %d mismatch on:\n%s", path, caseIdx, stmtSQL)
		validateArenaInvariants(t, flatFast)
		assertChunkedMatchesWalk(t, stmtSQL, stmt, stmtTokens, stmtMask, flatWalk)
		_ = flatFast.Scope()
		_ = projMask
		count++
	}

	return count
}

// assertChunkedMatchesWalk checks that depth-chunked DebugString extraction
// with tiny chunk depths (forcing a cut at almost every level) reproduces the
// wrapper walk exactly.
func assertChunkedMatchesWalk(
	t *testing.T,
	stmtSQL string,
	stmt googlesql.ASTNode,
	tokens []syntax.Token,
	mask syntax.TokenTriggerMask,
	flatWalk *sqlir.FlatAST,
) {
	t.Helper()

	for _, depth := range []int32{1, 3} {
		flat, err := wasm.WithLockErr(func() (*sqlir.FlatAST, error) {
			return sqlir.ExtractFlatASTChunkedLocked(stmtSQL, stmt, tokens, mask, depth)
		})
		require.NoError(t, err, "chunk depth %d: %s", depth, stmtSQL)
		assert.True(t, flat.Equal(flatWalk), "chunk depth %d mismatch on:\n%s", depth, stmtSQL)
	}
}

func TestMerkleExprHashes(t *testing.T) {
	t.Parallel()

	require.NoError(t, wasm.Init())
	po := bqlang.DefaultParserOptions()

	parse := func(sql string) *sqlir.FlatAST {
		tokens, mask := syntax.ScanWithFlags(sql)
		stmt, err := parseSingleStatementForTest(sql, po)
		require.NoError(t, err)
		flat, err := sqlir.ExtractFlatAST(sql, stmt, tokens, mask)
		require.NoError(t, err)

		return flat
	}

	// Cosmetic invariance: parens, case, backticks, simple quotes, OUTER, ASC.
	a := parse("SELECT (a + b), `FOO`, 'abc' FROM t1 LEFT OUTER JOIN t2 ON t1.id = t2.id ORDER BY x ASC")
	b := parse("SELECT a + b, foo, \"abc\" FROM t1 LEFT JOIN t2 ON t1.id = t2.id ORDER BY x")
	assert.Equal(t, a.ExprHashes[0], b.ExprHashes[0])
	assert.True(t, sqlir.EqualSubtreeAcross(a, 0, b, 0))

	// Duplicate subtree detection within one statement.
	dup := parse("SELECT (a + 1), a + 1 FROM t")
	var addNodes []uint32
	for i := range dup.Nodes {
		if dup.Kind(uint32(i)) == googlesql.ASTNodeKindAstBinaryExpression && dup.Payload(uint32(i)) == "+" {
			addNodes = append(addNodes, uint32(i))
		}
	}
	require.Len(t, addNodes, 2)
	assert.Equal(t, dup.ExprHashes[addNodes[0]], dup.ExprHashes[addNodes[1]])
	assert.True(t, sqlir.EqualSubtree(dup, addNodes[0], addNodes[1]))

	// Semantic differences must not collide.
	c := parse("SELECT a - b, `FOO`, 'abc' FROM t1 LEFT JOIN t2 ON t1.id = t2.id ORDER BY x DESC")
	assert.NotEqual(t, a.ExprHashes[0], c.ExprHashes[0])
	assert.False(t, sqlir.EqualSubtreeAcross(a, 0, c, 0))

	// Escaped bytes literal normalization: b'a\'b' vs b"a'b".
	b1 := parse(`SELECT b'a\'b'`)
	b2 := parse(`SELECT b"a'b"`)
	assert.Equal(t, b1.ExprHashes[0], b2.ExprHashes[0])
	assert.True(t, sqlir.EqualSubtreeAcross(b1, 0, b2, 0))

	// Raw-byte hex/octal unescaping for bytes literals vs raw bytes and strings.
	bUTF8 := parse(`SELECT b'é'`)
	bHex := parse(`SELECT b'\xc3\xa9'`)
	bOct := parse(`SELECT b'\303\251'`)
	assert.Equal(t, bUTF8.ExprHashes[0], bHex.ExprHashes[0])
	assert.Equal(t, bUTF8.ExprHashes[0], bOct.ExprHashes[0])
	assert.True(t, sqlir.EqualSubtreeAcross(bUTF8, 0, bHex, 0))
	assert.True(t, sqlir.EqualSubtreeAcross(bUTF8, 0, bOct, 0))

	rbUTF8 := parse(`SELECT rb'é'`)
	rbHex := parse(`SELECT rb'\xc3\xa9'`)
	assert.False(t, sqlir.EqualSubtreeAcross(rbUTF8, 0, rbHex, 0))

	sUTF8 := parse(`SELECT 'é'`)
	sHex := parse(`SELECT '\xc3\xa9'`)
	assert.False(t, sqlir.EqualSubtreeAcross(sUTF8, 0, sHex, 0))

	// Grouping-set leaf literals must keep canonical Payload and paren-invariant ExprHashes.
	gs := parse("SELECT 0, (0), 1.5, .5, TRUE, NULL FROM t GROUP BY GROUPING SETS ((0), ((0)), (((0))), ((0 /* c */)), (1.5), (.5), (TRUE), (NULL))")
	gsTokens, gsMask := syntax.ScanWithFlags(gs.SQL)
	gsStmt, err := parseSingleStatementForTest(gs.SQL, po)
	require.NoError(t, err)
	gsWalk, err := sqlir.ExtractFlatASTFallback(gs.SQL, gsStmt, gsTokens, gsMask)
	require.NoError(t, err)
	assert.True(t, gs.Equal(gsWalk))

	findLiterals := func(ast *sqlir.FlatAST, kind googlesql.ASTNodeKind) []uint32 {
		var ids []uint32
		for i := range ast.Nodes {
			if ast.Kind(uint32(i)) == kind {
				ids = append(ids, uint32(i))
			}
		}

		return ids
	}

	intIDs := findLiterals(gs, googlesql.ASTNodeKindAstIntLiteral)
	require.Len(t, intIDs, 6)
	for _, id := range intIDs {
		assert.Equal(t, "0", gs.Payload(id))
		assert.Equal(t, "0", gsWalk.Payload(id))
		assert.Equal(t, gs.ExprHashes[intIDs[0]], gs.ExprHashes[id])
		assert.True(t, sqlir.EqualSubtree(gs, intIDs[0], id))
	}

	floatIDs := findLiterals(gs, googlesql.ASTNodeKindAstFloatLiteral)
	require.Len(t, floatIDs, 4)
	assert.Equal(t, "1.5", gs.Payload(floatIDs[2]))
	assert.Equal(t, "1.5", gsWalk.Payload(floatIDs[2]))
	assert.Equal(t, gs.ExprHashes[floatIDs[0]], gs.ExprHashes[floatIDs[2]])
	assert.True(t, sqlir.EqualSubtree(gs, floatIDs[0], floatIDs[2]))
	assert.Equal(t, ".5", gs.Payload(floatIDs[3]))
	assert.Equal(t, ".5", gsWalk.Payload(floatIDs[3]))
	assert.Equal(t, gs.ExprHashes[floatIDs[1]], gs.ExprHashes[floatIDs[3]])
	assert.True(t, sqlir.EqualSubtree(gs, floatIDs[1], floatIDs[3]))

	boolIDs := findLiterals(gs, googlesql.ASTNodeKindAstBooleanLiteral)
	require.Len(t, boolIDs, 2)
	assert.Equal(t, "TRUE", gs.Payload(boolIDs[1]))
	assert.Equal(t, "TRUE", gsWalk.Payload(boolIDs[1]))
	assert.Equal(t, gs.ExprHashes[boolIDs[0]], gs.ExprHashes[boolIDs[1]])
	assert.True(t, sqlir.EqualSubtree(gs, boolIDs[0], boolIDs[1]))

	nullIDs := findLiterals(gs, googlesql.ASTNodeKindAstNullLiteral)
	require.Len(t, nullIDs, 2)
	assert.Equal(t, "NULL", gs.Payload(nullIDs[1]))
	assert.Equal(t, "NULL", gsWalk.Payload(nullIDs[1]))
	assert.Equal(t, gs.ExprHashes[nullIDs[0]], gs.ExprHashes[nullIDs[1]])
	assert.True(t, sqlir.EqualSubtree(gs, nullIDs[0], nullIDs[1]))
}

func TestScopeIndex(t *testing.T) {
	t.Parallel()

	require.NoError(t, wasm.Init())
	po := bqlang.DefaultParserOptions()

	sql := `
BEGIN
  DECLARE v1, v2 INT64 DEFAULT 0;
  CREATE TEMP TABLE tmp_users AS SELECT 1 AS id;
  WITH
    cte_a AS (SELECT id FROM proj.ds.users AS u),
    cte_b AS (SELECT cte_a.id FROM cte_a)
  SELECT
    b.id AS user_id,
    u2.name
  FROM cte_b AS b
  JOIN UNNEST([1, 2]) AS elem WITH OFFSET AS off
  WINDOW w AS (PARTITION BY b.id);
END`

	tokens, mask := syntax.ScanWithFlags(sql)
	stmt, err := parseSingleStatementForTest(sql, po)
	require.NoError(t, err)

	flat, err := sqlir.ExtractFlatAST(sql, stmt, tokens, mask)
	require.NoError(t, err)

	// Concurrent Scope() access must be race-free.
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			sc := flat.Scope()
			assert.NotNil(t, sc)
		})
	}
	wg.Wait()

	sc := flat.Scope()
	assert.Len(t, sc.CTEs(), 2)
	assert.True(t, sc.IsTempTable([]string{"tmp_users"}))
	assert.True(t, sc.IsTempTable([]string{"TMP_USERS"}))
	assert.True(t, sc.IsTempTable([]string{"_SESSION", "tmp_users"}))
	assert.True(t, sc.IsTempTable([]string{"_session.tmp_users"}))
	assert.False(t, sc.IsTempTable([]string{"users"}))
	assert.Len(t, sc.DeclaredVars(), 2)

	// Check variable lookup from last node inside BEGIN..END.
	lastNode := uint32(flat.NodeCount() - 1)
	v, ok := sc.LookupDeclaredVar("V1", lastNode)
	require.True(t, ok)
	assert.Equal(t, "v1", v.Name)

	// Check non-recursive CTE self-exclusion vs downstream visibility.
	cteA := sc.CTEs()[0]
	cteB := sc.CTEs()[1]
	_, selfVisible := sc.LookupCTE("cte_a", cteA.QueryNode)
	assert.False(t, selfVisible)
	resolved, bVisible := sc.LookupCTE("cte_a", cteB.QueryNode)
	require.True(t, bVisible)
	assert.Equal(t, cteA.EntryNode, resolved.EntryNode)

	// Check FROM table aliases including UNNEST + WITH OFFSET.
	selectNode := sqlir.InvalidNode
	for i := range flat.Nodes {
		if flat.Kind(uint32(i)) == googlesql.ASTNodeKindAstSelect {
			selectNode = uint32(i)
		}
	}
	require.NotEqual(t, sqlir.InvalidNode, selectNode)

	_, hasB := sc.LookupTableAlias("b", selectNode)
	assert.True(t, hasB)
	_, hasElem := sc.LookupTableAlias("elem", selectNode)
	assert.True(t, hasElem)
	_, hasOff := sc.LookupTableAlias("off", selectNode)
	assert.True(t, hasOff)
	assert.Len(t, sc.WindowDefs(selectNode), 1)
	assert.Len(t, sc.SelectAliases(selectNode), 2)
	assert.NotEmpty(t, sc.ColumnRefs(selectNode))
	assert.NotEmpty(t, sc.TableRefs())
}

func TestScopeIndexExclusionsAndDML(t *testing.T) {
	t.Parallel()

	require.NoError(t, wasm.Init())
	po := bqlang.DefaultParserOptions()

	extract := func(sql string) *sqlir.FlatAST {
		tokens, mask := syntax.ScanWithFlags(sql)
		stmt, err := parseSingleStatementForTest(sql, po)
		require.NoError(t, err)
		flat, err := sqlir.ExtractFlatAST(sql, stmt, tokens, mask)
		require.NoError(t, err)

		return flat
	}

	colRefStrings := func(ast *sqlir.FlatAST) []string {
		var out []string
		for _, ref := range ast.Scope().ColumnRefs(sqlir.InvalidNode) {
			out = append(out, strings.Join(ref.Parts, "."))
		}

		return out
	}

	t.Run("extract star replace graph model and pipe exclusions", func(t *testing.T) {
		t.Parallel()

		exclusionCases := []struct {
			name     string
			sql      string
			expected []string
		}{
			{
				name:     "extract date part excluded",
				sql:      "SELECT EXTRACT(DAY FROM d) FROM t",
				expected: []string{"d"},
			},
			{
				name:     "star except and replace alias excluded",
				sql:      "SELECT * EXCEPT(col1) REPLACE(x + 1 AS col3) FROM t",
				expected: []string{"col1", "x"},
			},
			{
				name:     "graph table path and pattern variables excluded",
				sql:      "SELECT * FROM GRAPH_TABLE(g MATCH (a:Person)-[e:Knows]->(b:Person) RETURN a.name)",
				expected: []string{"a.name"},
			},
			{
				name:     "model clause excluded",
				sql:      "SELECT * FROM ML.PREDICT(MODEL m, TABLE t)",
				expected: nil,
			},
			{
				name:     "pipe call tvf path excluded",
				sql:      "FROM t |> CALL my_tvf(col)",
				expected: []string{"col"},
			},
			{
				name:     "pipe insert target excluded",
				sql:      "FROM t |> INSERT INTO dst",
				expected: nil,
			},
			{
				name:     "pipe create table target excluded",
				sql:      "FROM t |> CREATE TABLE dst",
				expected: nil,
			},
			{
				name:     "graph path variable excluded",
				sql:      "SELECT * FROM GRAPH_TABLE(proj.ds.g MATCH p = (a:Person WHERE a.age > 10)-[e:Knows]->(b:Person) LET x = a.name FILTER x != '' RETURN x AS out_x)",
				expected: []string{"a.age", "a.name", "x", "x"},
			},
			{
				name:     "unpivot single output and for column excluded",
				sql:      "SELECT * FROM t UNPIVOT(val FOR col IN (a, b)) AS u",
				expected: []string{"a", "b"},
			},
			{
				name:     "unpivot tuple output and for column excluded",
				sql:      "SELECT * FROM t UNPIVOT((v1, v2) FOR col IN ((a, b) AS 'ab')) AS u",
				expected: []string{"a", "b"},
			},
			{
				name:     "insert target column list excluded",
				sql:      "INSERT INTO target_tbl (a, b) VALUES (1, 2)",
				expected: nil,
			},
			{
				name:     "merge insert target column list excluded",
				sql:      "MERGE target_tbl AS u USING src_tbl AS v ON u.id = v.id WHEN NOT MATCHED THEN INSERT (a, b) VALUES (v.a, v.b)",
				expected: []string{"u.id", "v.id", "v.a", "v.b"},
			},
			{
				name:     "cte name excluded",
				sql:      "WITH my_cte AS (SELECT col_a FROM t) SELECT col_a FROM my_cte",
				expected: []string{"col_a", "col_a"},
			},
			{
				name:     "recursive cte name excluded",
				sql:      "WITH RECURSIVE r AS (SELECT 1 AS n UNION ALL SELECT n + 1 FROM r WHERE n < 10) SELECT n FROM r",
				expected: []string{"n", "n", "n"},
			},
			{
				name:     "named arguments exclude parameter name",
				sql:      "SELECT my_func(named_arg => col_a, other_arg => 123) FROM t",
				expected: []string{"col_a"},
			},
			{
				name:     "interval date parts excluded while column preserved",
				sql:      "SELECT INTERVAL col_n DAY, INTERVAL 1 WEEK, INTERVAL '1-2' YEAR TO MONTH FROM t",
				expected: []string{"col_n"},
			},
			{
				name:     "tablesample method excluded",
				sql:      "SELECT * FROM t TABLESAMPLE SYSTEM (10 PERCENT)",
				expected: nil,
			},
			{
				name:     "gql property names and for loop tag excluded",
				sql:      "SELECT * FROM GRAPH_TABLE(g MATCH p = (a:Person {id: 123, active: TRUE, prop: col_x}) FOR tag IN a.tags RETURN a.name)",
				expected: []string{"col_x", "a.tags", "a.name"},
			},
			{
				name:     "for in loop variables excluded with and without label",
				sql:      "BEGIN FOR r IN (SELECT x FROM t) DO SELECT r.x; END FOR; lbl: FOR r2 IN (SELECT y FROM t) DO SELECT r2.y; END FOR; END",
				expected: []string{"x", "r.x", "y", "r2.y"},
			},
			{
				name:     "create view column list excluded",
				sql:      "CREATE VIEW v (a, b) AS SELECT c, d FROM t",
				expected: []string{"c", "d"},
			},
			{
				name:     "set single assignment lhs excluded",
				sql:      "BEGIN DECLARE x INT64 DEFAULT 1; SET x = y + 1; END",
				expected: []string{"y"},
			},
			{
				name:     "new constructor arg target field and path excluded",
				sql:      "SELECT NEW T(col_a, col_b AS field_alias, col_c AS (field_path)) FROM t",
				expected: []string{"col_a", "col_b", "col_c"},
			},
			{
				name:     "lambda parameters excluded while body refs preserved",
				sql:      "SELECT ARRAY_TRANSFORM([1, 2], elem -> elem + col_b), ARRAY_TRANSFORM([1], (a, b) -> a + b + col_c), ARRAY_TRANSFORM([1], x -> (x, col_d)) FROM t",
				expected: []string{"elem", "col_b", "a", "b", "col_c", "x", "col_d"},
			},
			{
				name:     "match recognize pattern variables excluded",
				sql:      "SELECT * FROM t MATCH_RECOGNIZE (ORDER BY ts MEASURES SUM(x) AS s PATTERN (A (B | C)+) DEFINE B AS x > 1, C AS y < 0)",
				expected: []string{"ts", "x", "x", "y"},
			},
			{
				name:     "tvf returns table schema columns excluded",
				sql:      "CREATE TABLE FUNCTION ds.tf() RETURNS TABLE<name STRING, val INT64> AS SELECT 'a', col_z FROM t",
				expected: []string{"col_z"},
			},
			{
				name:     "select as typename excluded",
				sql:      "SELECT AS MyProto col_a FROM t",
				expected: []string{"col_a"},
			},
			{
				name:     "ddl foreign key constraint excluded while check expr preserved",
				sql:      "CREATE TABLE child (id INT64, CONSTRAINT fk FOREIGN KEY (id) REFERENCES parent(id), CHECK (id > 0))",
				expected: []string{"id"},
			},
			{
				name:     "load data statement excluded",
				sql:      "LOAD DATA INTO ds.tbl FROM FILES (uris = ['gs://b/f.parquet'])",
				expected: nil,
			},
			{
				name:     "show materialized views excluded",
				sql:      "SHOW MATERIALIZED VIEWS FROM catalog.adwords LIKE 'K%'",
				expected: nil,
			},
			{
				name:     "insert select source columns preserved",
				sql:      "INSERT INTO target_tbl (a, b) SELECT src_a, src_b FROM src_tbl",
				expected: []string{"src_a", "src_b"},
			},
			{
				name:     "define table options excluded",
				sql:      "DEFINE TABLE t (format=CSV, uris=['gs://b/f.csv'])",
				expected: nil,
			},
			{
				name:     "create table options excluded",
				sql:      "CREATE TABLE t (x INT64) OPTIONS(format=CSV)",
				expected: nil,
			},
			{
				name:     "create external table options excluded",
				sql:      "CREATE OR REPLACE EXTERNAL TABLE ds.t (x INT64) WITH CONNECTION c OPTIONS(max_staleness = STALENESS_INTERVAL)",
				expected: nil,
			},
			{
				name:     "analyze options excluded",
				sql:      "ANALYZE OPTIONS(p1=a1, p2=a2) t(a, b)",
				expected: nil,
			},
			{
				name:     "export data options excluded",
				sql:      "EXPORT DATA OPTIONS(format=PARQUET, uri='gs://b/*') AS SELECT 1",
				expected: nil,
			},
			{
				name:     "table hint unquoted value excluded",
				sql:      "SELECT col_a FROM t @{force_index=my_idx}",
				expected: []string{"col_a"},
			},
			{
				name:     "join hint unquoted value excluded",
				sql:      "SELECT * FROM a HASH JOIN @{join_method=HASH_JOIN} b ON a.id = b.id",
				expected: []string{"a.id", "b.id"},
			},
		}

		for _, tc := range exclusionCases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				assert.Equal(t, tc.expected, colRefStrings(extract(tc.sql)))
			})
		}
	})

	t.Run("dml target tables and aliases", func(t *testing.T) {
		t.Parallel()

		delAST := extract("DELETE FROM target_tbl AS u WHERE u.id = 1")
		delScope := delAST.Scope()
		require.Len(t, delScope.TableRefs(), 1)
		assert.Equal(t, []string{"target_tbl"}, delScope.TableRefs()[0].Parts)
		entry, ok := delScope.LookupTableAlias("u", 0)
		require.True(t, ok)
		assert.Equal(t, []string{"target_tbl"}, entry.Parts)

		updAST := extract("UPDATE target_tbl AS u SET u.x = s.x FROM src_tbl AS s WHERE u.id = s.id")
		updScope := updAST.Scope()
		require.Len(t, updScope.TableRefs(), 2)
		assert.Equal(t, []string{"target_tbl"}, updScope.TableRefs()[0].Parts)
		assert.Equal(t, []string{"src_tbl"}, updScope.TableRefs()[1].Parts)
		entryU, okU := updScope.LookupTableAlias("u", 0)
		require.True(t, okU)
		assert.Equal(t, []string{"target_tbl"}, entryU.Parts)
		entryS, okS := updScope.LookupTableAlias("s", 0)
		require.True(t, okS)
		assert.Equal(t, []string{"src_tbl"}, entryS.Parts)

		mrgAST := extract("MERGE target_tbl AS u USING src_tbl AS v ON u.id = v.id WHEN MATCHED THEN DELETE")
		mrgScope := mrgAST.Scope()
		require.Len(t, mrgScope.TableRefs(), 2)
		assert.Equal(t, []string{"target_tbl"}, mrgScope.TableRefs()[0].Parts)
		assert.Equal(t, []string{"src_tbl"}, mrgScope.TableRefs()[1].Parts)
		mU, okMU := mrgScope.LookupTableAlias("u", 0)
		require.True(t, okMU)
		assert.Equal(t, []string{"target_tbl"}, mU.Parts)
		mV, okMV := mrgScope.LookupTableAlias("v", 0)
		require.True(t, okMV)
		assert.Equal(t, []string{"src_tbl"}, mV.Parts)

		insSelAST := extract("INSERT INTO target_tbl (dt, k, v) SELECT dt, k, v FROM src_tbl")
		insSelRefs := insSelAST.Scope().TableRefs()
		require.Len(t, insSelRefs, 2)
		assert.Equal(t, []string{"target_tbl"}, insSelRefs[0].Parts)
		assert.Equal(t, googlesql.ASTNodeKindAstInsertStatement, insSelAST.Kind(insSelRefs[0].Node))
		assert.Equal(t, []string{"src_tbl"}, insSelRefs[1].Parts)
		assert.Equal(t, googlesql.ASTNodeKindAstTablePathExpression, insSelAST.Kind(insSelRefs[1].Node))

		insValAST := extract("INSERT INTO proj.ds.target_tbl (a, b) VALUES (1, 2)")
		insValRefs := insValAST.Scope().TableRefs()
		require.Len(t, insValRefs, 1)
		assert.Equal(t, []string{"proj", "ds", "target_tbl"}, insValRefs[0].Parts)

		truncAST := extract("TRUNCATE TABLE target_tbl")
		truncRefs := truncAST.Scope().TableRefs()
		require.Len(t, truncRefs, 1)
		assert.Equal(t, []string{"target_tbl"}, truncRefs[0].Parts)
		assert.Equal(t, googlesql.ASTNodeKindAstTruncateStatement, truncAST.Kind(truncRefs[0].Node))

		truncWhereAST := extract("TRUNCATE TABLE target_tbl WHERE flag")
		truncWhereRefs := truncWhereAST.Scope().TableRefs()
		require.Len(t, truncWhereRefs, 1)
		assert.Equal(t, []string{"target_tbl"}, truncWhereRefs[0].Parts)
	})

	t.Run("declare variable initializer does not self-match", func(t *testing.T) {
		t.Parallel()

		sql := "BEGIN DECLARE x INT64 DEFAULT 1; BEGIN DECLARE x INT64 DEFAULT x; END; END"
		ast := extract(sql)
		sc := ast.Scope()
		vars := sc.DeclaredVars()
		require.Len(t, vars, 2)

		var innerDefaultX uint32
		for i := range ast.Nodes {
			if ast.Kind(uint32(i)) == googlesql.ASTNodeKindAstPathExpression &&
				ast.Text(uint32(i)) == "x" &&
				ast.Contains(vars[1].DeclNode, uint32(i)) {
				innerDefaultX = uint32(i)
			}
		}
		require.NotZero(t, innerDefaultX)

		resolved, ok := sc.LookupDeclaredVar("x", innerDefaultX)
		require.True(t, ok)
		assert.Equal(t, vars[0].DeclNode, resolved.DeclNode)
	})
}

func collectParenthesizedTexts(ast *sqlir.FlatAST) []string {
	var out []string
	for i := range ast.Nodes {
		if (ast.Nodes[i].Flags & sqlir.FlagParenthesized) != 0 {
			out = append(out, ast.Text(uint32(i)))
		}
	}

	return out
}

func countStringOccurrences(items []string, target string) int {
	count := 0
	for _, item := range items {
		if item == target {
			count++
		}
	}

	return count
}

func TestFallbackOnCorruptDebugString(t *testing.T) {
	t.Parallel()

	corruptCases := []string{
		"",
		"QueryStatement [0-5]\n  Subtree skipped (reached max depth 10)\n",
		"QueryStatement [0-5]\n   Select [0-5]\n",
		"UnknownNodeKind [0-5]\n",
		"QueryStatement [10-5]\n",
		"IntLiteral(999) [0-1]\n",
		"QueryStatement [0-1]\nQueryStatement [0-1]\n",
	}

	for _, ds := range corruptCases {
		_, err := sqlir.DecodeDebugString("1", ds, nil, 0)
		require.Error(t, err)
	}

	// Verify DecodeDebugString error path + ExtractFlatASTFallback parity on valid AST.
	require.NoError(t, wasm.Init())
	po := bqlang.DefaultParserOptions()
	sql := "SELECT 1 AS one"
	tokens, mask := syntax.ScanWithFlags(sql)
	stmt, err := parseSingleStatementForTest(sql, po)
	require.NoError(t, err)

	fb, err := sqlir.ExtractFlatASTFallback(sql, stmt, tokens, mask)
	require.NoError(t, err)
	assert.True(t, fb.UsedFallback)
	validateArenaInvariants(t, fb)
}

func TestParseScriptRootEquivalenceAndScope(t *testing.T) {
	t.Parallel()

	require.NoError(t, wasm.Init())
	po := wasm.WithLockResult(bqlang.DefaultParserOptions)

	parseScript := func(sql string) googlesql.ASTNode {
		script, err := wasm.WithLockErr(func() (googlesql.ASTNode, error) {
			parsed, err := googlesql.ParseScript(sql, po, bqlang.DefaultErrorMessageOptions())
			if err != nil {
				return nil, err
			}

			return parsed.Script()
		})
		require.NoError(t, err)

		return script
	}

	t.Run("multi-statement script", func(t *testing.T) {
		t.Parallel()

		sql := "DECLARE x INT64 DEFAULT 1; SELECT x; SELECT 2;"
		tokens, mask := syntax.ScanWithFlags(sql)
		script := parseScript(sql)

		flatFast, err := sqlir.ExtractFlatAST(sql, script, tokens, mask)
		require.NoError(t, err)
		assert.False(t, flatFast.UsedFallback)

		flatWalk, err := sqlir.ExtractFlatASTFallback(sql, script, tokens, mask)
		require.NoError(t, err)
		assert.True(t, flatWalk.UsedFallback)

		assert.True(t, flatFast.Equal(flatWalk))
		validateArenaInvariants(t, flatFast)

		sc := flatFast.Scope()
		require.Len(t, sc.DeclaredVars(), 1)
		assert.Equal(t, "x", sc.DeclaredVars()[0].Name)

		var xRefNode uint32
		for i := range flatFast.Nodes {
			if flatFast.Kind(uint32(i)) == googlesql.ASTNodeKindAstPathExpression && flatFast.Text(uint32(i)) == "x" {
				xRefNode = uint32(i)
				break
			}
		}
		require.NotZero(t, xRefNode)
		decl, ok := sc.LookupDeclaredVar("x", xRefNode)
		require.True(t, ok)
		assert.Equal(t, sc.DeclaredVars()[0].DeclNode, decl.DeclNode)
	})

	t.Run("comment-only script", func(t *testing.T) {
		t.Parallel()

		sql := "-- comment only\n"
		tokens, mask := syntax.ScanWithFlags(sql)
		script := parseScript(sql)

		flatFast, err := sqlir.ExtractFlatAST(sql, script, tokens, mask)
		require.NoError(t, err)
		assert.False(t, flatFast.UsedFallback)

		flatWalk, err := sqlir.ExtractFlatASTFallback(sql, script, tokens, mask)
		require.NoError(t, err)
		assert.True(t, flatWalk.UsedFallback)

		assert.True(t, flatFast.Equal(flatWalk))
		validateArenaInvariants(t, flatFast)
		assert.Empty(t, flatFast.Scope().ColumnRefs(sqlir.InvalidNode))
	})
}

func parseSingleStatementForTest(stmtSQL string, po *googlesql.ParserOptions) (googlesql.ASTStatementNode, error) {
	return wasm.WithLockErr(func() (googlesql.ASTStatementNode, error) {
		resume, err := googlesql.NewParseResumeLocationFromString(stmtSQL)
		if err != nil {
			return nil, err
		}

		out, err := googlesql.ParseNextScriptStatement(resume, po)
		if err != nil {
			return nil, err
		}

		return out.Statement()
	})
}

func makeNoQualifyParserOptions(t *testing.T) *googlesql.ParserOptions {
	t.Helper()

	return wasm.WithLockResult(func() *googlesql.ParserOptions {
		po := bqlang.DefaultParserOptions()
		lang, err := po.LanguageOptions()
		require.NoError(t, err)
		require.NoError(t, lang.EnableReservableKeyword("QUALIFY", false))
		require.NoError(t, po.SetLanguageOptions(lang))

		return po
	})
}

func makeCustomFeaturesParserOptions(t *testing.T, features ...googlesql.LanguageFeature) *googlesql.ParserOptions {
	t.Helper()

	return wasm.WithLockResult(func() *googlesql.ParserOptions {
		po := bqlang.DefaultParserOptions()
		lang, err := po.LanguageOptions()
		require.NoError(t, err)
		for _, feat := range features {
			require.NoError(t, lang.EnableLanguageFeature(feat))
		}
		require.NoError(t, po.SetLanguageOptions(lang))

		return po
	})
}

func validateArenaInvariants(t *testing.T, a *sqlir.FlatAST) {
	t.Helper()

	n := uint32(len(a.Nodes))
	require.Positive(t, n)
	assert.Len(t, a.ExprHashes, int(n))
	assert.Len(t, a.AuxPayloads, int(n))
	assert.NotEmpty(t, a.Strings)
	assert.Empty(t, a.Strings[0])

	root := a.Nodes[0]
	assert.Equal(t, sqlir.InvalidNode, root.Parent)
	assert.Equal(t, sqlir.InvalidNode, root.NextSibling)
	assert.Equal(t, n, root.SubtreeEnd)

	sqlLen := uint32(len(a.SQL))
	var expectedPresence [8]uint64

	for i := range n {
		node := a.Nodes[i]
		assert.LessOrEqual(t, node.Start, node.End)
		assert.LessOrEqual(t, node.End, sqlLen)
		assert.Greater(t, node.SubtreeEnd, i)
		assert.LessOrEqual(t, node.SubtreeEnd, n)
		assert.Less(t, int(a.AuxPayloads[i]), len(a.Strings))

		if int(node.Kind) < sqlir.NumASTNodeKinds {
			expectedPresence[node.Kind>>6] |= uint64(1) << (node.Kind & 63)
		}

		if node.FirstChild == sqlir.InvalidNode {
			assert.Equal(t, i+1, node.SubtreeEnd)
		} else {
			assert.Equal(t, i+1, node.FirstChild)
		}

		for c := node.FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
			assert.Equal(t, i, a.Nodes[c].Parent)
			assert.True(t, a.Contains(i, c))
			if a.Nodes[c].NextSibling != sqlir.InvalidNode {
				assert.Equal(t, a.Nodes[c].SubtreeEnd, a.Nodes[c].NextSibling)
			} else {
				assert.Equal(t, node.SubtreeEnd, a.Nodes[c].SubtreeEnd)
			}
		}
	}

	assert.Equal(t, expectedPresence, a.KindPresent)
}

func TestM1BQConstructsDecoderEquivalence(t *testing.T) {
	t.Parallel()

	require.NoError(t, wasm.Init())
	po := wasm.WithLockResult(bqlang.DefaultParserOptions)

	queries := []string{
		"SELECT * EXCEPT(a, b) REPLACE(1 AS c) FROM t;",
		"SELECT t.* EXCEPT(a) FROM t;",
		"FROM t |> SELECT *, UPPER(x) AS ux |> ORDER BY ux |> LIMIT 5;",
		"FROM t |> INSERT INTO target;",
		"FOR r IN (SELECT 1) DO UPDATE t SET x = 1 WHERE TRUE; END FOR;",
		"WHILE x > 0 DO DELETE FROM t WHERE TRUE; END WHILE;",
		"LOOP INSERT INTO t VALUES (1); END LOOP;",
		"REPEAT UPDATE t SET x = 2 WHERE TRUE; UNTIL x = 0 END REPEAT;",
		"SELECT * FROM GRAPH_TABLE (g MATCH (a)-[e]->*(b), (a)-[e2]->+(c), (a)-[e3]->{1, 10}(f), (a)-[e4]->{2}(h), (a)-[e5]->{1,}(k) RETURN a.id);",
		"CREATE MODEL m TRANSFORM (ML.STANDARD_SCALER(x) OVER () AS sx) OPTIONS (model_type = 'LINEAR_REG') AS (SELECT x FROM t);",
		"MERGE INTO t AS tgt USING s AS src ON tgt.dt >= '2026-01-01' AND tgt.id = src.id WHEN NOT MATCHED BY SOURCE THEN DELETE;",
	}

	for _, sql := range queries {
		tokens, mask := syntax.ScanWithFlags(sql)
		stmt, err := parseSingleStatementForTest(sql, po)
		require.NoError(t, err, "SQL: %s", sql)

		flatFast, err := sqlir.ExtractFlatAST(sql, stmt, tokens, mask)
		require.NoError(t, err, "SQL: %s", sql)
		assert.False(t, flatFast.UsedFallback, "expected fast decode for %s", sql)

		flatWalk, err := sqlir.ExtractFlatASTFallback(sql, stmt, tokens, mask)
		require.NoError(t, err, "SQL: %s", sql)
		assert.True(t, flatWalk.UsedFallback)

		assert.True(t, flatFast.Equal(flatWalk), "Fast vs Fallback mismatch for %s", sql)
		validateArenaInvariants(t, flatFast)
	}
}

func TestScopeIndexSessionTempTableNormalization(t *testing.T) {
	t.Parallel()

	require.NoError(t, wasm.Init())
	po := wasm.WithLockResult(bqlang.DefaultParserOptions)

	sql := "BEGIN CREATE TEMP TABLE _SESSION.tmp_a AS SELECT 1 AS id; CREATE TEMP TABLE tmp_b AS SELECT 2 AS id; END;"
	tokens, mask := syntax.ScanWithFlags(sql)
	stmt, err := parseSingleStatementForTest(sql, po)
	require.NoError(t, err)

	flat, err := sqlir.ExtractFlatAST(sql, stmt, tokens, mask)
	require.NoError(t, err)

	sc := flat.Scope()
	assert.True(t, sc.IsTempTable([]string{"tmp_a"}))
	assert.True(t, sc.IsTempTable([]string{"_SESSION", "tmp_a"}))
	assert.True(t, sc.IsTempTable([]string{"_session.tmp_a"}))
	assert.True(t, sc.IsTempTable([]string{"tmp_b"}))
	assert.True(t, sc.IsTempTable([]string{"_SESSION", "tmp_b"}))
	assert.True(t, sc.IsTempTable([]string{"_session.tmp_b"}))
}
