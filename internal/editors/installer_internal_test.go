package editors

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/internal/fsbound"
)

func TestAtomicInstallDirRollbackOnActivationFailure(t *testing.T) {
	t.Parallel()

	parent := t.TempDir()
	targetDir := filepath.Join(parent, "bqpls.nvim")
	require.NoError(t, os.MkdirAll(targetDir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(targetDir, "old.lua"), []byte("v1"), 0o644))

	renameCalls := 0
	injectedErr := errors.New("simulated rename failure")
	failingRename := func(oldpath, newpath string) error {
		renameCalls++
		if renameCalls == 2 {
			return injectedErr
		}

		return os.Rename(oldpath, newpath)
	}

	err := atomicInstallDirWithRename(targetDir, []archiveEntry{
		{name: "new.lua", data: []byte("v2")},
	}, failingRename)
	require.Error(t, err)
	require.ErrorIs(t, err, injectedErr)
	assert.Contains(t, err.Error(), "activate staged installation")
	assert.Equal(t, 3, renameCalls, "expected backup, failed activation, and rollback renames")

	// Original installation must be fully restored.
	gotOld, readErr := os.ReadFile(filepath.Join(targetDir, "old.lua"))
	require.NoError(t, readErr)
	assert.Equal(t, "v1", string(gotOld))

	_, statNewErr := os.Stat(filepath.Join(targetDir, "new.lua"))
	assert.True(t, os.IsNotExist(statNewErr), "staged files must not exist in target after rollback")

	// No leftover stage or backup directories in parent.
	stages, globErr := filepath.Glob(filepath.Join(parent, ".bqpls-stage-*"))
	require.NoError(t, globErr)
	assert.Empty(t, stages)

	backups, globErr := filepath.Glob(filepath.Join(parent, ".bqpls-backup-*"))
	require.NoError(t, globErr)
	assert.Empty(t, backups)
}

func TestAtomicInstallDirReplacesExistingAndCleansBackup(t *testing.T) {
	t.Parallel()

	parent := t.TempDir()
	targetDir := filepath.Join(parent, "bqpls.nvim")
	require.NoError(t, os.MkdirAll(targetDir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(targetDir, "old.lua"), []byte("v1"), 0o644))

	err := atomicInstallDir(targetDir, []archiveEntry{
		{name: "new.lua", data: []byte("v2")},
	})
	require.NoError(t, err)

	gotNew, readErr := os.ReadFile(filepath.Join(targetDir, "new.lua"))
	require.NoError(t, readErr)
	assert.Equal(t, "v2", string(gotNew))

	_, statOldErr := os.Stat(filepath.Join(targetDir, "old.lua"))
	assert.True(t, os.IsNotExist(statOldErr), "old installation files should be replaced")

	stages, globErr := filepath.Glob(filepath.Join(parent, ".bqpls-stage-*"))
	require.NoError(t, globErr)
	assert.Empty(t, stages)

	backups, globErr := filepath.Glob(filepath.Join(parent, ".bqpls-backup-*"))
	require.NoError(t, globErr)
	assert.Empty(t, backups)
}

func TestUpsertExtensionsJSONRespectsByteCap(t *testing.T) {
	t.Parallel()

	t.Run("at_limit_succeeds", func(t *testing.T) {
		t.Parallel()

		extRoot := t.TempDir()
		manifestPath := filepath.Join(extRoot, "extensions.json")
		// Valid JSON padded with spaces to exactly maxExtensionsJSONBytes.
		atLimit := make([]byte, maxExtensionsJSONBytes)
		atLimit[0] = '['
		atLimit[1] = ']'
		for i := 2; i < len(atLimit); i++ {
			atLimit[i] = ' '
		}
		require.NoError(t, os.WriteFile(manifestPath, atLimit, 0o644))

		err := upsertExtensionsJSON(extRoot, "paulourio.bqlang-1.15.0", "1.15.0")
		require.NoError(t, err)

		updated, readErr := os.ReadFile(manifestPath)
		require.NoError(t, readErr)
		var entries []map[string]any
		require.NoError(t, json.Unmarshal(updated, &entries))
		require.Len(t, entries, 1)
		assert.Equal(t, "1.15.0", entries[0]["version"])
	})

	t.Run("over_limit_fails_with_ErrTooLarge", func(t *testing.T) {
		t.Parallel()

		extRoot := t.TempDir()
		manifestPath := filepath.Join(extRoot, "extensions.json")
		// Valid JSON padded with spaces to maxExtensionsJSONBytes + 1 so only the bound rejects it.
		overLimit := make([]byte, maxExtensionsJSONBytes+1)
		overLimit[0] = '['
		overLimit[1] = ']'
		for i := 2; i < len(overLimit); i++ {
			overLimit[i] = ' '
		}
		require.NoError(t, os.WriteFile(manifestPath, overLimit, 0o644))

		err := upsertExtensionsJSON(extRoot, "paulourio.bqlang-1.15.0", "1.15.0")
		require.Error(t, err)
		require.ErrorIs(t, err, fsbound.ErrTooLarge)

		// Existing manifest must remain untouched when rejected by the size bound.
		got, readErr := os.ReadFile(manifestPath)
		require.NoError(t, readErr)
		assert.True(t, bytes.Equal(overLimit, got))
	})
}

func TestExportFilePermissionsRespectUmask(t *testing.T) {
	t.Parallel()

	ws := t.TempDir()
	probe := filepath.Join(ws, "probe-0644")
	require.NoError(t, os.WriteFile(probe, []byte("x"), 0o644))
	probeInfo, err := os.Stat(probe)
	require.NoError(t, err)
	wantPerm := probeInfo.Mode().Perm()

	vsixPath := filepath.Join(ws, "bqlang.vsix")
	require.NoError(t, Export(TargetVSIX, vsixPath, Options{Version: "1.15.0"}))
	vsixInfo, err := os.Stat(vsixPath)
	require.NoError(t, err)
	assert.Equal(t, wantPerm, vsixInfo.Mode().Perm(), "VSIX export must use umask-respecting 0o644 permissions")

	vscDir := filepath.Join(ws, "vscode")
	require.NoError(t, Export(TargetVSCodeDir, vscDir, Options{}))
	jsInfo, err := os.Stat(filepath.Join(vscDir, "extension.js"))
	require.NoError(t, err)
	assert.Equal(t, wantPerm, jsInfo.Mode().Perm(), "vscode-dir export must use umask-respecting 0o644 permissions")

	nvimDir := filepath.Join(ws, "nvim")
	require.NoError(t, Export(TargetNeovim, nvimDir, Options{}))
	luaInfo, err := os.Stat(filepath.Join(nvimDir, "lua", "bqpls", "init.lua"))
	require.NoError(t, err)
	assert.Equal(t, wantPerm, luaInfo.Mode().Perm(), "nvim export must use umask-respecting 0o644 permissions")
}
