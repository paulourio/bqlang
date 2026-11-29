package analysis

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
)

// completionStatementSliceFresh is completionStatementSlice with a fresh
// split, as it ran before the snapshot kept the pass's spans.
func completionStatementSliceFresh(snap *DocumentSnapshot, origOff int) (string, int) {
	cp := *snap
	cp.split = projectedSplit{}

	return completionStatementSlice(&cp, origOff)
}

// TestCompletionStatementSliceReusesPassSpans checks, at every offset, that
// the statement slice completion and signature help work on is the one a
// fresh split gives, for plain, commented, Jinja and script documents and
// for a Jinja branch, whose projection differs from the snapshot's. It is
// not parallel, since it analyzes on the shared WASM runtime.
func TestCompletionStatementSliceReusesPassSpans(t *testing.T) {
	docs := map[string]string{
		"plain":   "SELECT a FROM t;\nSELECT b, c FROM u WHERE b = 1;\nSELECT",
		"comment": "SELECT a FROM t; -- note\n/* x */ SELECT b FROM u;\nSELECT ",
		"jinja":   "{% if x %}SELECT a FROM t;{% else %}SELECT b FROM u;{% endif %}\nSELECT c FROM v;",
		"script":  "BEGIN\n  SELECT 1;\n  IF TRUE THEN SELECT 2; END IF;\nEND;\nSELECT 3",
	}

	eng, err := NewEngine(nil, bqconfig.DefaultLSPOptions())
	require.NoError(t, err)

	for name, text := range docs {
		uri := "untitled:" + name + ".sql"
		eng.OpenDocument(uri, text, 1, nil)
		_, snap, err := eng.ensureSnapshot(uri)
		require.NoError(t, err)
		require.NotNil(t, snap.split.spans, name)

		for off := 0; off <= len(text); off++ {
			wantSQL, wantOff := completionStatementSliceFresh(snap, off)
			gotSQL, gotOff := completionStatementSlice(snap, off)
			require.Equal(t, wantSQL, gotSQL, "%s at %d", name, off)
			require.Equal(t, wantOff, gotOff, "%s at %d", name, off)

			branchSnap, branchSQL, branchOff := completionBranchAndStatementSlice(snap, off)
			if branchSnap != snap {
				freshSQL, freshOff := completionStatementSliceFresh(branchSnap, off)
				require.Equal(t, freshSQL, branchSQL, "%s branch at %d", name, off)
				require.Equal(t, freshOff, branchOff, "%s branch at %d", name, off)
			}
		}
	}
}

// TestCompletionRequestsAllocsDoNotGrowWithDocument checks that completion
// and signature help on an unchanged document reuse the pass's statement
// spans: splitting the document on each request made them allocate in
// proportion to its length (signature help: 412 allocations at 100
// statements, 12,019 at 3,000).
func TestCompletionRequestsAllocsDoNotGrowWithDocument(t *testing.T) {
	if testing.Short() {
		t.Skip("analyzes two documents")
	}

	measure := func(n int) (complete, signature float64) {
		eng, uri, pos := newInlinePerfEngine(t, n, false)
		ctx := t.Context()

		complete = testing.AllocsPerRun(10, func() {
			_, err := eng.Complete(ctx, uri, pos)
			require.NoError(t, err)
		})
		signature = testing.AllocsPerRun(10, func() {
			_, err := eng.SignatureHelp(ctx, uri, pos, true)
			require.NoError(t, err)
		})

		return complete, signature
	}

	smallComplete, smallSignature := measure(100)
	largeComplete, largeSignature := measure(1000)
	assert.LessOrEqual(t, largeComplete, smallComplete*1.1+50, "completion at 100 and 1,000 statements")
	assert.LessOrEqual(t, largeSignature, smallSignature+50, "signature help at 100 and 1,000 statements")
}
