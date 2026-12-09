package sqlir_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/goccy/go-googlesql"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang"
	"github.com/paulourio/bqlang/internal/sqlir"
	"github.com/paulourio/bqlang/internal/syntax"
	"github.com/paulourio/bqlang/internal/wasm"
)

func FuzzFlatASTDecoderEquivalence(f *testing.F) {
	require.NoError(f, wasm.Init())

	files, err := filepath.Glob(filepath.Join("..", "..", "formatter", "testdata", "*.toml"))
	require.NoError(f, err)

	for _, path := range files {
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			continue
		}

		var tf corpusTOMLFile
		if toml.Unmarshal(data, &tf) != nil {
			continue
		}

		for _, c := range tf.Cases {
			if strings.TrimSpace(c.Input) != "" {
				f.Add(c.Input)
			}
			if strings.TrimSpace(c.Formatted) != "" {
				f.Add(c.Formatted)
			}
		}
	}

	edgeSeeds := []string{
		"SELECT '''a) [1-2]\nb''', b'''c) [0-1]\nd'''",
		"SELECT '''abc''' || '''abc) [7-13]\nSelect'''",
		"SELECT '''abcde) [7-15]\n  Identifier(fake) [0-1]\n'''",
		"SELECT b'''abcd) [7-15]\n  Identifier(fake) [0-1]\n'''",
		"SELECT `a) [1-2]`, `select` FROM t",
		"CREATE TABLE A0-0 As FROM A-0.A",
		"SELECT * FROM my-project-123.my_dataset.my_table",
		"SELECT * FROM gcp-123.dataset.table",
		"SELECT * FROM my-proj-1.ds.tbl",
		"SHOW MATERIALIZED /* c */ VIEWS",
		"DROP EXTERNAL TABLE IF EXISTS proj.ds.t CASCADE",
		"WITH RECURSIVE r AS (SELECT 1 UNION ALL SELECT 2) SELECT * FROM r",
		"CREATE OR REPLACE PROCEDURE ds.p(IN x INT64 DEFAULT 1) EXTERNAL SECURITY INVOKER BEGIN SELECT x; END",
		"SELECT * FROM a LEFT OUTER JOIN b ON a.id = b.id ORDER BY a.id ASC",
		"SELECT * FROM a JOIN @{foo=outer} b ON a.id = b.id",
		"SELECT * FROM GRAPH_TABLE(g OPTIONAL MATCH ((a)->(b)) RETURN a.id)",
		"FROM t |> WHERE x > 1 |> SELECT DISTINCT(x)",
		"|>AggregAte group BY 0 nulls lAst",
		"SELECT x FROM A JOIN B USING (x)",
		"SELECT * EXCEPT (col) FROM t",
		"CREATE FUNCTION f(x INT64) AS (x * 3)",
		"SELECT * FROM t TABLESAMPLE RESERVOIR (100 ROWS) REPEATABLE(10)",
		"SELECT a, b FROM t GROUP BY GROUPING SETS ((a, b), (a), ())",
		"SELECT x LIKE ANY (SELECT 'a') FROM t",
		"SELECT x LIKE ANY ((SELECT 'a')) FROM t",
		"SELECT x = ANY ((SELECT 1)) FROM t",
		"(SELECT 1) AS x |> SELECT *",
		"FROM ((SELECT 1)) AS x |> SELECT *",
		"select ((select 1)), ((((select 2))))",
		"SELECT EXISTS @{`foo`=COALESCE(1, 2)} (SELECT 1)",
		"SELECT x IN @{`foo`=COALESCE(1, 2)} (SELECT 1) FROM t",
		"EXECUTE IMMEDIATE ('SELECT 1')",
		"EXECUTE IMMEDIATE ('SELECT ?1') INTO x USING (1) AS p, ((2)) AS q",
		"SELECT x IN ((ARRAY(SELECT 1))), x IN ((EXISTS(SELECT 1))), x = ANY ((ARRAY(SELECT 1))) FROM t",
		"SELECT a FROM t GROUP BY GROUPING SETS (((a))), GROUPING SETS ((((a) + 1)))",
		"SELECT 0 GROUP BY GROUPING SETS((0))",
		"SELECT 0 GROUP BY GROUPING SETS(((0)), (1.5), (TRUE), (NULL))",
		"SELECT 0, (0) FROM t GROUP BY GROUPING SETS ((0), ((0)), (((0))))",
		"SELECT 0 GROUP BY GROUPING SETS ((0 /* c */)), ((.5))",
		"SELECT col_a FROM t @{force_index=my_idx}",
		"CREATE OR REPLACE EXTERNAL TABLE ds.t (x INT64) WITH CONNECTION c OPTIONS(max_staleness = STALENESS_INTERVAL)",
		"CREATE TABLE A0(A A)PARTITION BY A,(0)",
		"SELECT SUM(a) OVER (PARTITION BY a, (b)) FROM t",
	}
	for _, s := range edgeSeeds {
		f.Add(s)
	}

	po := wasm.WithLockResult(bqlang.DefaultParserOptions)

	f.Fuzz(func(t *testing.T, sql string) {
		if len(sql) == 0 || len(sql) > 64*1024 {
			return
		}

		tokens := syntax.Scan(sql)
		proj := syntax.ProjectSQL(sql, tokens)
		projTokens := syntax.Scan(proj.SQL)
		spans := syntax.SplitStatements(proj.SQL, projTokens)

		for _, sp := range spans {
			stmtSQL := proj.SQL[sp.Start:sp.End]
			if strings.TrimSpace(stmtSQL) == "" {
				continue
			}

			stmtTokens, stmtMask := syntax.ScanWithFlags(stmtSQL)
			rawDS, flatWalk, chunked, ok := parseAndExtractPair(stmtSQL, po, stmtTokens, stmtMask)
			wasm.MaybeNudgeGC()
			if !ok {
				continue
			}

			flatFast, decErr := sqlir.DecodeDebugString(stmtSQL, rawDS, stmtTokens, stmtMask)
			if decErr != nil {
				t.Fatalf("DecodeDebugString failed on valid parsed statement:\nSQL: %s\nErr: %v\nDebugString:\n%s", stmtSQL, decErr, rawDS)
			}
			if flatFast.UsedFallback {
				t.Fatalf("unexpected UsedFallback on DecodeDebugString for SQL:\n%s", stmtSQL)
			}
			if !flatFast.Equal(flatWalk) {
				t.Fatalf("FlatAST mismatch (fast vs fallback) on SQL:\n%s\nDebugString:\n%s", stmtSQL, rawDS)
			}

			validateArenaInvariants(t, flatFast)

			for i, flatChunked := range chunked {
				if !flatChunked.Equal(flatWalk) {
					t.Fatalf("FlatAST mismatch (chunk depth %d vs fallback) on SQL:\n%s\nDebugString:\n%s",
						fuzzChunkDepths[i], stmtSQL, rawDS)
				}
			}
		}
	})
}

// fuzzChunkDepths includes small chunk depths (1, 2, 5) that force chunk
// splicing on nearly every fuzz input, plus production sqlir.DebugChunkDepth.
var fuzzChunkDepths = []int32{1, 2, 5, sqlir.DebugChunkDepth}

func parseAndExtractPair(
	stmtSQL string,
	po *googlesql.ParserOptions,
	tokens []syntax.Token,
	mask syntax.TokenTriggerMask,
) (string, *sqlir.FlatAST, []*sqlir.FlatAST, bool) {
	type result struct {
		rawDS    string
		flatWalk *sqlir.FlatAST
		chunked  []*sqlir.FlatAST
		ok       bool
	}

	res := wasm.WithLockResult(func() result {
		resume, err := googlesql.NewParseResumeLocationFromString(stmtSQL)
		if err != nil {
			return result{}
		}

		out, err := googlesql.ParseNextScriptStatement(resume, po)
		if err != nil {
			return result{}
		}

		stmt, err := out.Statement()
		if err != nil || stmt == nil {
			return result{}
		}

		rawDS, err := sqlir.ExtractRawDebugStringLocked(stmt)
		if err != nil || rawDS == "" {
			return result{}
		}

		flatWalk, err := sqlir.ExtractFlatASTFallbackLocked(stmtSQL, stmt, tokens, mask)
		if err != nil {
			return result{}
		}

		chunked := make([]*sqlir.FlatAST, 0, len(fuzzChunkDepths))
		for _, depth := range fuzzChunkDepths {
			flat, err := sqlir.ExtractFlatASTChunkedLocked(stmtSQL, stmt, tokens, mask, depth)
			if err != nil {
				// Surface the error as a mismatch: chunked decoding must accept every
				// statement the unbounded decoder and the walk accept.
				flat = &sqlir.FlatAST{SQL: "chunked error: " + err.Error()}
			}
			chunked = append(chunked, flat)
		}

		return result{rawDS: rawDS, flatWalk: flatWalk, chunked: chunked, ok: true}
	})

	return res.rawDS, res.flatWalk, res.chunked, res.ok
}
