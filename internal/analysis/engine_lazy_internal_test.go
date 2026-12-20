package analysis

import (
	"runtime"
	"strings"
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
		tokens, mask := syntax.ScanWithFlags(text)
		proj := syntax.ProjectSQL(text, tokens)
		want := syntax.SplitStatements(proj.SQL, nil)
		require.NotEmpty(t, want, name)
		assert.Equal(t, want, splitProjectedStatements(proj.SQL, text, tokens, mask), name)
	}

	for _, tc := range []struct {
		name string
		text string
	}{
		{name: "plain", text: docs["plain"]},
		{name: "commented", text: "-- header comment\n" + docs["plain"]},
	} {
		tokens, mask := syntax.ScanWithFlags(tc.text)
		proj := syntax.ProjectSQL(tc.text, tokens)

		// The tokens of the whole document are the large allocation a second
		// scan makes; the spans are the same either way.
		scanning := allocatedBytes(func() { _ = syntax.SplitStatements(proj.SQL, nil) })
		reusing := allocatedBytes(func() { _ = splitProjectedStatements(proj.SQL, tc.text, tokens, mask) })
		t.Logf("%s bytes allocated per split: %d scanning, %d reusing tokens", tc.name, scanning, reusing)
		assert.Less(t, reusing, scanning/2, tc.name)
	}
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

// TestReplacementTextChecksFinalText checks that a recovering full
// replacement follows the batch rule: only its final text must fit the
// limit, and no step may pass twice the limit.
func TestReplacementTextChecksFinalText(t *testing.T) {
	t.Parallel()

	eng, err := NewEngine(nil, nil)
	require.NoError(t, err)

	shrinkTo := func(text string) []syntax.TextChange {
		li := syntax.NewLineIndex(text)
		r := li.RangeAt(9, len(text))

		return []syntax.TextChange{{Range: &r}}
	}

	for _, tc := range []struct {
		name   string
		text   string
		shrink bool
		ok     bool
	}{
		{"over the limit, shrunk", "select 3;" + strings.Repeat("x", MaxDocumentBytes+100), true, true},
		{"at twice the limit, shrunk", "select 3;" + strings.Repeat("x", 2*MaxDocumentBytes-9), true, true},
		{"past twice the limit", "select 3;" + strings.Repeat("x", 2*MaxDocumentBytes-8), true, false},
		{"over the limit at the end", "select 3;" + strings.Repeat("x", MaxDocumentBytes), false, false},
		{"at the limit", "select 3;" + strings.Repeat("x", MaxDocumentBytes-9), false, true},
	} {
		var suffix []syntax.TextChange
		if tc.shrink {
			suffix = shrinkTo(tc.text)
		}

		got, err := eng.ReplacementText(tc.text, suffix)
		if !tc.ok {
			require.ErrorIs(t, err, ErrDocumentTooLarge, tc.name)

			continue
		}

		require.NoError(t, err, tc.name)
		if tc.shrink {
			assert.Equal(t, "select 3;", got, tc.name)
		} else {
			assert.Len(t, got, len(tc.text), tc.name)
		}
	}
}
