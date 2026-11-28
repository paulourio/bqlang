package e2e_test

import (
	"context"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/internal/editors"
)

// TestVSCodeExtensionCodeActionGlue activates the bundled extension.js under a
// stubbed `vscode` module (testdata/vscode/harness.js) against a real bqpls
// process, verifying diagnostic tag/codeDescription mapping, data forwarding to
// quick fixes, deferred fix-all resolution, workspace/applyEdit, and
// bqpls.lint.fixOnSave.
func TestVSCodeExtensionCodeActionGlue(t *testing.T) {
	t.Parallel()

	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed in PATH")
	}

	bin := requireBqpls(t)
	env := newIsolatedEnv(t)

	extDir := t.TempDir()
	require.NoError(t, editors.Export(editors.TargetVSCodeDir, extDir, editors.Options{BinPath: bin}))

	root, err := repoRoot()
	require.NoError(t, err)

	ws := t.TempDir()
	sqlPath := filepath.Join(ws, "query.sql")
	writeFile(t, sqlPath, "SELECT 'é😀' AS s, COUNT(1) AS n, a AS a FROM t\n")

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()

	cmd := exec.CommandContext(ctx, nodeBin,
		filepath.Join(root, "e2e", "testdata", "vscode", "harness.js"),
		filepath.Join(extDir, "extension.js"), ws, sqlPath)
	cmd.Dir = ws
	cmd.Env = env.env
	out, runErr := cmd.CombinedOutput()
	require.NoError(t, runErr, "vscode harness failed:\n%s", string(out))
	assert.Contains(t, string(out), "HARNESS OK")
}
