package analysis

import (
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/internal/syntax"
)

// TestSplitProjectedStatementsReusesDocumentTokens checks that splitting a
// projection equal to its document returns the spans of a fresh scan
// without scanning again, and that documents whose projection differs
// (comments, Jinja) still get the spans of their projection. It is not
// parallel because it reads the allocation counters of the whole process.
func TestSplitProjectedStatementsReusesDocumentTokens(t *testing.T) {
	docs := map[string]string{
		"plain":   perfDocument(200, false),
		"comment": "SELECT 1; -- note ; here\nSELECT 2 /* ; */;\n",
		"jinja":   perfDocument(30, true),
		"script":  "BEGIN\n  SELECT 1;\n  IF TRUE THEN SELECT 2; END IF;\nEND;\nSELECT 3",
	}

	for name, text := range docs {
		tokens := syntax.Scan(text)
		proj := syntax.ProjectSQL(text, tokens)
		want := syntax.SplitStatements(proj.SQL, nil)
		require.NotEmpty(t, want, name)
		assert.Equal(t, want, splitProjectedStatements(proj.SQL, text, tokens), name)
	}

	text := docs["plain"]
	tokens := syntax.Scan(text)
	proj := syntax.ProjectSQL(text, tokens)
	require.Equal(t, text, proj.SQL, "a document without comments or Jinja projects to itself")

	// The tokens of the whole document are the large allocation a second
	// scan makes; the spans are the same either way.
	scanning := allocatedBytes(func() { _ = syntax.SplitStatements(proj.SQL, nil) })
	reusing := allocatedBytes(func() { _ = splitProjectedStatements(proj.SQL, text, tokens) })
	t.Logf("bytes allocated per split: %d scanning, %d reusing tokens", scanning, reusing)
	assert.Less(t, reusing, scanning/2)
}

// allocatedBytes returns the bytes fn allocates per call, averaged over a
// few calls after one warm-up call.
func allocatedBytes(fn func()) uint64 {
	const runs = 5

	fn()

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for range runs {
		fn()
	}
	runtime.ReadMemStats(&after)

	return (after.TotalAlloc - before.TotalAlloc) / runs
}
