package linter

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
)

func TestBuildFingerprintTracksRulesBuildInfoAndExecutable(t *testing.T) {
	t.Parallel()

	exe := filepath.Join(t.TempDir(), "bqlint")
	require.NoError(t, os.WriteFile(exe, []byte("binary v1"), 0o600))

	rules := Rules()
	base := buildFingerprintOf(rules, "build info", exe)
	assert.Equal(t, base, buildFingerprintOf(Rules(), "build info", exe), "deterministic for one build")

	changedRule := Rules()
	changedRule[0].DefaultSeverity = bqconfig.SeverityError
	if rules[0].DefaultSeverity == bqconfig.SeverityError {
		changedRule[0].DefaultSeverity = bqconfig.SeverityWarning
	}
	assert.NotEqual(t, base, buildFingerprintOf(changedRule, "build info", exe), "rule registry")

	assert.NotEqual(t, base, buildFingerprintOf(rules, "build info, vcs.modified=true", exe), "build info")

	// A rebuild writes a new file over the executable; same-size content is
	// told apart by its stat.
	tmp := exe + ".new"
	require.NoError(t, os.WriteFile(tmp, []byte("binary v2"), 0o600))
	require.NoError(t, os.Rename(tmp, exe))
	assert.NotEqual(t, base, buildFingerprintOf(rules, "build info", exe), "rebuilt executable")

	missing := filepath.Join(t.TempDir(), "gone")
	assert.NotEqual(t, base, buildFingerprintOf(rules, "build info", missing),
		"an unreadable executable falls back to the other parts")
	assert.NotEqual(t, [32]byte{}, buildFingerprint())
}
