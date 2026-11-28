package lintcli

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUnifiedDiff(t *testing.T) {
	t.Parallel()

	assert.Empty(t, UnifiedDiff("q.sql", "SELECT 1\n", "SELECT 1\n"))

	diff := UnifiedDiff("q.sql", "SELECT COUNT(1)\nFROM users\n", "SELECT COUNT(*)\nFROM users\n")
	assert.Contains(t, diff, "--- q.sql.orig\n+++ q.sql\n")
	assert.Contains(t, diff, "-SELECT COUNT(1)\n")
	assert.Contains(t, diff, "+SELECT COUNT(*)\n")

	noNL := UnifiedDiff("q.sql", "SELECT COUNT(1)", "SELECT COUNT(*)")
	assert.Contains(t, noNL, `\ No newline at end of file`)
}

func TestWriteFileAtomicPreservesPermAndSymlink(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	target := filepath.Join(dir, "target.sql")
	require.NoError(t, os.WriteFile(target, []byte("SELECT 1\n"), 0o640))

	link := filepath.Join(dir, "link.sql")
	require.NoError(t, os.Symlink(target, link))

	fdSem := make(chan struct{}, 2)
	require.NoError(t, writeFileAtomic(link, "SELECT 2\n", 0o640, fdSem))

	linkInfo, err := os.Lstat(link)
	require.NoError(t, err)
	assert.NotZero(t, linkInfo.Mode()&os.ModeSymlink, "writeFileAtomic must preserve symlinks")

	got, err := os.ReadFile(target)
	require.NoError(t, err)
	assert.Equal(t, "SELECT 2\n", string(got))

	targetInfo, err := os.Stat(target)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o640), targetInfo.Mode().Perm())

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Len(t, entries, 2, "temp files must be cleaned up")
}
