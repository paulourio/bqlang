package sqlir_test

import (
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/goccy/go-googlesql"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang"
	"github.com/paulourio/bqlang/internal/benchdata"
	"github.com/paulourio/bqlang/internal/sqlir"
	"github.com/paulourio/bqlang/internal/syntax"
	"github.com/paulourio/bqlang/internal/wasm"
)

type benchStmt struct {
	sql    string
	root   googlesql.ASTNode
	keep   any
	tokens []syntax.Token
	mask   syntax.TokenTriggerMask
}

// parseBenchStatements parses every statement of src once, outside the timer,
// keeping parser outputs alive so extraction can be measured in isolation.
func parseBenchStatements(b *testing.B, src string) []benchStmt {
	b.Helper()
	require.NoError(b, wasm.Init())

	po := wasm.WithLockResult(bqlang.DefaultParserOptions)
	tokens := syntax.Scan(src)
	proj := syntax.ProjectSQL(src, tokens)
	spans := syntax.SplitStatements(proj.SQL, syntax.Scan(proj.SQL))

	var out []benchStmt
	for _, sp := range spans {
		stmtSQL := proj.SQL[sp.Start:sp.End]
		if strings.TrimSpace(stmtSQL) == "" {
			continue
		}

		stmtTokens, mask := syntax.ScanWithFlags(stmtSQL)
		st := wasm.WithLockResult(func() benchStmt {
			resume, err := googlesql.NewParseResumeLocationFromString(stmtSQL)
			if err != nil {
				return benchStmt{}
			}

			po2, err := googlesql.ParseNextScriptStatement(resume, po)
			if err != nil {
				return benchStmt{}
			}

			stmt, err := po2.Statement()
			if err != nil || stmt == nil {
				return benchStmt{}
			}

			return benchStmt{sql: stmtSQL, root: stmt, keep: po2, tokens: stmtTokens, mask: mask}
		})
		if st.root != nil {
			out = append(out, st)
		}
	}

	require.NotEmpty(b, out, "benchmark input must parse")

	return out
}

// BenchmarkASTExtract compares the 2-RPC-per-node wrapper walk against the
// 1-RPC DebugString arena decoder over the shared benchdata matrix.
func BenchmarkASTExtract(b *testing.B) {
	for _, c := range benchdata.Cases() {
		stmts := parseBenchStatements(b, c.SQL)

		b.Run("WrapperWalk/"+c.Name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				for _, st := range stmts {
					if _, err := sqlir.ExtractFlatASTFallback(st.sql, st.root, st.tokens, st.mask); err != nil {
						b.Fatal(err)
					}
				}
			}
		})

		b.Run("DebugStringArena/"+c.Name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				for _, st := range stmts {
					if _, err := sqlir.ExtractFlatAST(st.sql, st.root, st.tokens, st.mask); err != nil {
						b.Fatal(err)
					}
				}
			}
		})
	}
}

// BenchmarkASTExtractDeep measures both extraction paths on
// SELECT x FROM (SELECT x FROM ... (SELECT 1 AS x)) nested N deep, the input
// on which an unbounded DebugString costs O(nodes × depth) bytes. B/op is the
// load-independent signal; peak-heap-MB is the process HeapSys high-water mark
// (go-googlesql's WASM linear memory lives in the Go heap and never shrinks).
func BenchmarkASTExtractDeep(b *testing.B) {
	for _, n := range []int{250, 500, 1000, 2000} {
		stmts := parseBenchStatements(b, nestedSubqueries(n))
		name := "subq" + strconv.Itoa(n)

		b.Run("WrapperWalk/"+name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := sqlir.ExtractFlatASTFallback(stmts[0].sql, stmts[0].root, stmts[0].tokens, stmts[0].mask); err != nil {
					b.Fatal(err)
				}
			}
			reportPeakHeap(b)
		})

		b.Run("DebugStringArena/"+name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				flat, err := sqlir.ExtractFlatAST(stmts[0].sql, stmts[0].root, stmts[0].tokens, stmts[0].mask)
				if err != nil || flat.UsedFallback {
					b.Fatalf("err=%v fallback=%v", err, flat != nil && flat.UsedFallback)
				}
			}
			reportPeakHeap(b)
		})
	}
}

func reportPeakHeap(b *testing.B) {
	b.Helper()

	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	b.ReportMetric(float64(ms.HeapSys)/(1<<20), "peak-heap-MB")
}
