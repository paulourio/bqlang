package linter_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/linter"
)

// TestBQL003FormatDriftIsCLIOnly verifies the format-drift bridge only runs
// when the embedder opts into CLI-only rules (bqlint / bqpls check); editor
// sessions such as bqpls serve construct the linter without it and never emit
// BQL003, even under an explicit select.
func TestBQL003FormatDriftIsCLIOnly(t *testing.T) {
	t.Parallel()

	cfgDir := t.TempDir()
	cfgPath := bqconfig.FolderConfigPath(cfgDir)
	require.NoError(t, os.MkdirAll(filepath.Dir(cfgPath), 0o750))
	require.NoError(t, os.WriteFile(cfgPath, []byte("[lint]\nselect = [\"ALL\"]\n"), 0o600))

	newLinter := func(extra ...linter.Option) *linter.Linter {
		loader, err := bqconfig.NewLoader(cfgPath)
		require.NoError(t, err)

		opts := append([]linter.Option{
			linter.WithResolve(bqconfig.ResolveModeFalse),
			linter.WithConfigLoader(loader),
		}, extra...)
		l, err := linter.New(opts...)
		require.NoError(t, err)
		t.Cleanup(func() { _ = l.Close() })

		return l
	}

	const src = "select   user_id   from   users\n"
	opts := linter.CheckOptions{Filename: filepath.Join(cfgDir, "drift.sql")}

	serve := newLinter()
	diags, err := serve.Check(t.Context(), src, opts)
	require.NoError(t, err)
	assert.Zero(t, countRuleDiags(diags, "BQL003"), "editor sessions must never emit BQL003: %+v", diags)

	cli := newLinter(linter.WithCLIOnlyRules())
	diags, err = cli.Check(t.Context(), src, opts)
	require.NoError(t, err)
	assert.Equal(t, 1, countRuleDiags(diags, "BQL003"), "CLI sessions honor select = [\"ALL\"] for BQL003: %+v", diags)

	res, err := cli.Fix(t.Context(), src, linter.FixOptions{CheckOptions: opts})
	require.NoError(t, err)
	assert.Equal(t, "SELECT user_id\n  FROM users\n", res.Source)
	assert.Zero(t, countRuleDiags(res.Remaining, "BQL003"))
}
