package lsp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/syntax"
)

func buildBench120Stmt3000LineSQL() (sql string, editLine, editChar int) {
	const stmtCount = 120

	var b strings.Builder
	b.Grow(stmtCount * 900)

	for i := range stmtCount {
		if i > 0 {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, "-- Statement %03d: daily order metrics rollup\n", i)
		fmt.Fprintf(&b, "WITH base_%d AS (\n", i)
		fmt.Fprintf(&b, "  SELECT\n")
		fmt.Fprintf(&b, "    o.order_id,\n")
		fmt.Fprintf(&b, "    o.customer_id,\n")
		fmt.Fprintf(&b, "    o.region_code,\n")
		fmt.Fprintf(&b, "    o.amount_usd,\n")
		fmt.Fprintf(&b, "    o.created_date\n")
		fmt.Fprintf(&b, "  FROM `proj.ds.orders_%d` AS o\n", i)
		fmt.Fprintf(&b, "  WHERE\n")
		fmt.Fprintf(&b, "    o.created_date >= DATE '2026-01-01'\n")
		fmt.Fprintf(&b, "    AND o.amount_usd > %d\n", i+1)
		fmt.Fprintf(&b, "),\n")
		fmt.Fprintf(&b, "agg_%d AS (\n", i)
		fmt.Fprintf(&b, "  SELECT\n")
		fmt.Fprintf(&b, "    region_code,\n")
		fmt.Fprintf(&b, "    COUNT(*) AS order_cnt,\n")
		fmt.Fprintf(&b, "    SUM(amount_usd) AS gross_usd\n")
		fmt.Fprintf(&b, "  FROM base_%d\n", i)
		fmt.Fprintf(&b, "  GROUP BY region_code\n")
		fmt.Fprintf(&b, ")\n")
		fmt.Fprintf(&b, "SELECT\n")
		fmt.Fprintf(&b, "  region_code,\n")
		fmt.Fprintf(&b, "  order_cnt,\n")
		fmt.Fprintf(&b, "  gross_usd\n")
		fmt.Fprintf(&b, "FROM agg_%d\n", i)
		fmt.Fprintf(&b, "ORDER BY gross_usd DESC;\n")
	}

	doc := b.String()
	const marker = "o.amount_usd > 61"
	off := strings.Index(doc, marker)
	if off < 0 {
		panic("benchmark marker not found")
	}
	pos := syntax.NewLineIndex(doc).PositionAt(off + len(marker))

	return doc, pos.Line, pos.Character
}

func newBench120StmtServer(tb testing.TB) (*Server, *Transport, string, int, int) {
	tb.Helper()

	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = ""
	opts.DefaultProject = "proj"
	opts.DefaultDataset = "ds"
	opts.BigQueryAPIEnabled = true
	opts.CostDryRunDebounceMs = 60000
	opts.CostWarningThresholdBytes = 10 << 20

	store, err := catalog.NewStore(opts)
	require.NoError(tb, err)
	tb.Cleanup(func() { _ = store.Close() })

	numBytes := catalog.FlexInt64(50 << 20)
	for i := range 120 {
		store.PutTable(&catalog.TableMeta{
			Ref:      catalog.TableRef{Project: "proj", Dataset: "ds", Table: fmt.Sprintf("orders_%d", i)},
			Type:     catalog.TableTypeTable,
			NumBytes: &numBytes,
			Schema: []catalog.ColumnMeta{
				{Name: "order_id", Type: "INT64"},
				{Name: "customer_id", Type: "INT64"},
				{Name: "region_code", Type: "STRING"},
				{Name: "amount_usd", Type: "FLOAT64"},
				{Name: "created_date", Type: "DATE"},
			},
		})
	}

	srv, err := NewServer(ServerOptions{
		Store:             store,
		DefaultLSPOptions: opts,
	})
	require.NoError(tb, err)
	tb.Cleanup(func() { _ = srv.Close() })

	tr := NewTransport(bytes.NewReader(nil), io.Discard)
	doc, editLine, editChar := buildBench120Stmt3000LineSQL()

	const uri = "file:///bench/profile_120x3000.sql"
	openRaw, err := json.Marshal(DidOpenTextDocumentParams{
		TextDocument: TextDocumentItem{
			URI:        uri,
			LanguageID: "bqlang",
			Version:    1,
			Text:       doc,
		},
	})
	require.NoError(tb, err)
	srv.handleDidOpen(context.Background(), tr, openRaw)

	return srv, tr, uri, editLine, editChar
}

// BenchmarkServerHandleDidChange300x120 reproduces bqui's v1.13.2 editor
// profile scenario: 300 single-character inserts into a 120-statement
// (~3,360-line) SQL buffer with lint, cost estimation, and semantic-token
// delta updates all enabled.
func BenchmarkServerHandleDidChange300x120(b *testing.B) {
	const keystrokes = 300

	srv, tr, uri, editLine, editChar := newBench120StmtServer(b)
	ctx := context.Background()

	semInit, err := srv.engine.SemanticTokensFull(ctx, uri)
	require.NoError(b, err)
	lastResultID := semInit.ResultID

	// Pre-encode the 300 alternating single-character insert / single-character
	// replace payloads so JSON marshaling of client test harness frames is
	// excluded from server allocation accounting.
	version := 2
	makePayload := func(ver, startChar, endChar int, text string) json.RawMessage {
		raw, mErr := json.Marshal(DidChangeTextDocumentParams{
			TextDocument: VersionedTextDocumentIdentifier{URI: uri, Version: ver},
			ContentChanges: []TextDocumentContentChangeEvent{{
				Range: &Range{
					Start: Position{Line: editLine, Character: startChar},
					End:   Position{Line: editLine, Character: endChar},
				},
				Text: text,
			}},
		})
		require.NoError(b, mErr)

		return raw
	}

	// Warm up statement lint + cost + semantic caches with one edit before timing.
	srv.handleDidChange(ctx, tr, makePayload(version, editChar, editChar, "0"))
	version++
	if delta, dErr := srv.engine.SemanticTokensFullDelta(ctx, uri, lastResultID); dErr == nil && delta.ResultID != "" {
		lastResultID = delta.ResultID
	}
	srv.handleDidChange(ctx, tr, makePayload(version, editChar, editChar+1, ""))
	version++
	if delta, dErr := srv.engine.SemanticTokensFullDelta(ctx, uri, lastResultID); dErr == nil && delta.ResultID != "" {
		lastResultID = delta.ResultID
	}

	// Pre-encode the 300 single-character edit payloads (150 inserts + 150
	// deletes back to original) so test-harness JSON marshaling is excluded from
	// server allocation accounting.
	payloads := make([]json.RawMessage, keystrokes)
	col := editChar
	for k := range keystrokes {
		if k < keystrokes/2 {
			payloads[k] = makePayload(version, col, col, "1")
			col++
		} else {
			col--
			payloads[k] = makePayload(version, col, col+1, "")
		}
		version++
	}

	b.ReportAllocs()
	b.ResetTimer()

	for range b.N {
		for k := range keystrokes {
			srv.handleDidChange(ctx, tr, payloads[k])
			delta, dErr := srv.engine.SemanticTokensFullDelta(ctx, uri, lastResultID)
			if dErr != nil {
				b.Fatalf("SemanticTokensFullDelta: %v", dErr)
			}
			if delta.ResultID != "" {
				lastResultID = delta.ResultID
			}
		}
	}
}
