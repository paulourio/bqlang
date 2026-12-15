package bqconfig

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRelPathAndMatchGlobCaseFolding(t *testing.T) {
	prev := caseFoldPaths
	caseFoldPaths = true
	t.Cleanup(func() { caseFoldPaths = prev })

	base := filepath.FromSlash("/Users/Alice/Documents/bqui/libraries/default")
	lowerFile := filepath.FromSlash("/users/alice/documents/bqui/libraries/default/myworkbook/query.sql")

	rel, err := relPath(base, lowerFile)
	require.NoError(t, err)
	assert.Equal(t, filepath.FromSlash("myworkbook/query.sql"), rel)
	assert.Equal(t, "myworkbook/query.sql", matchPathFor(base, lowerFile))
	assert.True(t, MatchGlob("MyWorkbook/*.sql", "myworkbook/query.sql"))
	assert.False(t, MatchGlob("OtherWorkbook/*.sql", "myworkbook/query.sql"))
}
