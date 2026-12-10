package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestUnifiedDiffEOFNewlineEdgeCases(t *testing.T) {
	t.Parallel()

	t.Run("adding trailing newline emits valid hunk", func(t *testing.T) {
		t.Parallel()

		got := unifiedDiff("q.sql", "SELECT 1", "SELECT 1\n")
		assert.Contains(t, got, "@@ -1 +1 @@\n-SELECT 1\n\\ No newline at end of file\n+SELECT 1\n")
	})

	t.Run("removing trailing newline emits valid hunk", func(t *testing.T) {
		t.Parallel()

		got := unifiedDiff("q.sql", "SELECT 1\n", "SELECT 1")
		assert.Contains(t, got, "@@ -1 +1 @@\n-SELECT 1\n+SELECT 1\n\\ No newline at end of file\n")
	})

	t.Run("both lacking trailing newline stays equal when content matches", func(t *testing.T) {
		t.Parallel()

		got := unifiedDiff("q.sql", "select 1;\nSELECT 2", "SELECT 1;\nSELECT 2")
		assert.Contains(t, got, "-select 1;\n+SELECT 1;\n SELECT 2\n\\ No newline at end of file\n")
	})
}
