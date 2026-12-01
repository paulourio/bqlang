package lintcli

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
)

func TestWalkTargetsGitignoreExcludeSymlinksAndOrdering(t *testing.T) {
	t.Parallel()

	ws := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(ws, ".gitignore"), []byte("ignored_dir/\n*.gen.sql\n!keep.gen.sql\n"), 0o600))
	cfgPath := bqconfig.FolderConfigPath(ws)
	require.NoError(t, os.MkdirAll(filepath.Dir(cfgPath), 0o750))
	require.NoError(t, os.WriteFile(cfgPath, []byte("[lint]\nexclude = [\"target/**\"]\n"), 0o600))

	filesToCreate := []string{
		"b.sql",
		"a.sql.j2",
		"c.bql",
		"d.bql.tpl",
		"README.md",
		"skip.gen.sql",
		"keep.gen.sql",
		filepath.Join("ignored_dir", "hidden_by_git.sql"),
		filepath.Join("target", "build.sql"),
		filepath.Join("cli_skip", "x.sql"),
		filepath.Join(".git", "hook.sql"),
		filepath.Join("node_modules", "pkg.sql"),
		filepath.Join("sub", "z.sql"),
	}

	for _, rel := range filesToCreate {
		p := filepath.Join(ws, rel)
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o750))
		require.NoError(t, os.WriteFile(p, []byte("SELECT 1\n"), 0o600))
	}

	if runtime.GOOS != "windows" {
		require.NoError(t, os.Symlink(filepath.Join(ws, "sub"), filepath.Join(ws, "sub_link")))
	}

	loader, err := bqconfig.NewLoader("")
	require.NoError(t, err)

	res := WalkTargets(t.Context(), []string{ws}, WalkConfig{
		Loader:     loader,
		CWD:        ws,
		CLIExclude: []string{"cli_skip/**"},
	})

	require.Empty(t, res.Errors)

	var relPaths []string
	for _, f := range res.Files {
		rel, relErr := filepath.Rel(ws, f.AbsPath)
		require.NoError(t, relErr)
		relPaths = append(relPaths, filepath.ToSlash(rel))
	}

	expected := []string{
		"a.sql.j2",
		"b.sql",
		"c.bql",
		"d.bql.tpl",
		"keep.gen.sql",
		"sub/z.sql",
	}
	assert.Equal(t, expected, relPaths)
}

func TestWalkTargetsRespectGitignoreFalseAndExplicitFileBypass(t *testing.T) {
	t.Parallel()

	ws := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(ws, ".gitignore"), []byte("ignored.sql\n"), 0o600))
	ignoredPath := filepath.Join(ws, "ignored.sql")
	require.NoError(t, os.WriteFile(ignoredPath, []byte("SELECT 1\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(ws, "ok.sql"), []byte("SELECT 1\n"), 0o600))

	loader, err := bqconfig.NewLoader("")
	require.NoError(t, err)

	respectFalse := false
	resAll := WalkTargets(t.Context(), []string{ws}, WalkConfig{
		Loader:           loader,
		CWD:              ws,
		RespectGitignore: &respectFalse,
	})
	require.Empty(t, resAll.Errors)
	assert.Len(t, resAll.Files, 2)

	// Explicit file targets bypass .gitignore and extension checks, preserving arg order.
	resExplicit := WalkTargets(t.Context(), []string{ignoredPath}, WalkConfig{
		Loader: loader,
		CWD:    ws,
	})
	require.Empty(t, resExplicit.Errors)
	require.Len(t, resExplicit.Files, 1)
	assert.Equal(t, ignoredPath, resExplicit.Files[0].Path)
	assert.True(t, resExplicit.Files[0].Explicit)
}

func TestWalkTargetsAncestorGitignoreAndMissingPath(t *testing.T) {
	t.Parallel()

	ws := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(ws, ".git", "info"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(ws, ".gitignore"), []byte("*.gen.sql\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(ws, ".git", "info", "exclude"), []byte("excluded_by_info.sql\n"), 0o600))

	sub := filepath.Join(ws, "queries")
	require.NoError(t, os.MkdirAll(sub, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(sub, "gen.gen.sql"), []byte("SELECT 1\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(sub, "excluded_by_info.sql"), []byte("SELECT 1\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(sub, "keep.sql"), []byte("SELECT 1\n"), 0o600))

	loader, err := bqconfig.NewLoader("")
	require.NoError(t, err)

	res := WalkTargets(t.Context(), []string{sub, filepath.Join(ws, "does_not_exist.sql")}, WalkConfig{
		Loader: loader,
		CWD:    ws,
	})
	require.Len(t, res.Errors, 1)
	require.Len(t, res.Files, 1)
	assert.Equal(t, filepath.Join(sub, "keep.sql"), res.Files[0].Path)
}

func TestWalkTargetsGitInfoExcludeAtRepoRootAndNoParentGitignoreLeak(t *testing.T) {
	t.Parallel()

	loader, err := bqconfig.NewLoader("")
	require.NoError(t, err)

	collectRel := func(t *testing.T, base string, entries []WalkEntry) []string {
		t.Helper()
		var rels []string
		for _, f := range entries {
			rel, relErr := filepath.Rel(base, f.AbsPath)
			require.NoError(t, relErr)
			rels = append(rels, filepath.ToSlash(rel))
		}

		return rels
	}

	t.Run("repo root git info exclude and outer gitignore isolation", func(t *testing.T) {
		t.Parallel()

		outer := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(outer, ".gitignore"), []byte("*.sql\n"), 0o600))

		repo := filepath.Join(outer, "repo")
		require.NoError(t, os.MkdirAll(filepath.Join(repo, ".git", "info"), 0o750))
		require.NoError(t, os.WriteFile(
			filepath.Join(repo, ".git", "info", "exclude"),
			[]byte("secret_info.sql\ninfo_dir/\n"),
			0o600,
		))

		for _, rel := range []string{
			"ok.sql",
			"secret_info.sql",
			filepath.Join("sub", "keep.sql"),
			filepath.Join("sub", "secret_info.sql"),
			filepath.Join("info_dir", "hidden.sql"),
		} {
			p := filepath.Join(repo, rel)
			require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o750))
			require.NoError(t, os.WriteFile(p, []byte("SELECT 1\n"), 0o600))
		}

		for _, tc := range []struct {
			name string
			cwd  string
		}{
			{name: "cwd equals repo root", cwd: repo},
			{name: "cwd outside repo root", cwd: outer},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				res := WalkTargets(t.Context(), []string{repo}, WalkConfig{
					Loader: loader,
					CWD:    tc.cwd,
				})
				require.Empty(t, res.Errors)
				assert.Equal(t, []string{"ok.sql", "sub/keep.sql"}, collectRel(t, repo, res.Files))
			})
		}

		// Walking a subdir inside the repo with CWD == subdir still honors repo/.git/info/exclude
		// and does not leak outer/.gitignore.
		sub := filepath.Join(repo, "sub")
		resSub := WalkTargets(t.Context(), []string{sub}, WalkConfig{
			Loader: loader,
			CWD:    sub,
		})
		require.Empty(t, resSub.Errors)
		assert.Equal(t, []string{"sub/keep.sql"}, collectRel(t, repo, resSub.Files))
	})

	t.Run("non-git workspace does not climb above cwd when cwd equals root", func(t *testing.T) {
		t.Parallel()

		outer := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(outer, ".gitignore"), []byte("*.sql\n"), 0o600))

		ws := filepath.Join(outer, "ws")
		require.NoError(t, os.MkdirAll(ws, 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(ws, "ok.sql"), []byte("SELECT 1\n"), 0o600))

		res := WalkTargets(t.Context(), []string{ws}, WalkConfig{
			Loader: loader,
			CWD:    ws,
		})
		require.Empty(t, res.Errors)
		assert.Equal(t, []string{"ok.sql"}, collectRel(t, ws, res.Files))
	})
}

func TestWalkTargetsNestedSubrepoGitInfoExclude(t *testing.T) {
	t.Parallel()

	repo := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(repo, ".git", "info"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(repo, ".git", "info", "exclude"), []byte("root_secret.sql\n"), 0o600))

	subrepo := filepath.Join(repo, "subrepo")
	require.NoError(t, os.MkdirAll(filepath.Join(subrepo, ".git", "info"), 0o750))
	require.NoError(t, os.WriteFile(
		filepath.Join(subrepo, ".git", "info", "exclude"),
		[]byte("nested_secret.sql\nnested_skip_dir/\n"),
		0o600,
	))

	for _, rel := range []string{
		"ok.sql",
		"root_secret.sql",
		filepath.Join("subrepo", "sub_ok.sql"),
		filepath.Join("subrepo", "nested_secret.sql"),
		filepath.Join("subrepo", "nested_skip_dir", "hidden.sql"),
	} {
		p := filepath.Join(repo, rel)
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o750))
		require.NoError(t, os.WriteFile(p, []byte("SELECT 1\n"), 0o600))
	}

	loader, err := bqconfig.NewLoader("")
	require.NoError(t, err)

	res := WalkTargets(t.Context(), []string{repo}, WalkConfig{
		Loader: loader,
		CWD:    repo,
	})
	require.Empty(t, res.Errors)

	var rels []string
	for _, f := range res.Files {
		rel, relErr := filepath.Rel(repo, f.AbsPath)
		require.NoError(t, relErr)
		rels = append(rels, filepath.ToSlash(rel))
	}
	assert.Equal(t, []string{"ok.sql", "subrepo/sub_ok.sql"}, rels)
}
