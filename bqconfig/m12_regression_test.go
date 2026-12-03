package bqconfig

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestM12LoaderDeepClonesUIAndSortsDedupsWarnings(t *testing.T) {
	t.Parallel()

	root := tree(t, map[string]string{
		"user.toml": "[ui.editor]\nfont_size = 14\n",
	})
	l := loaderIn(t, root)

	cfg1 := resolve(t, l, root, "home/lib/q.sql")
	editor1, ok := cfg1.UI["editor"].(map[string]any)
	require.True(t, ok)
	editor1["font_size"] = int64(999)
	cfg1.UI["injected"] = "mutated"

	cfg2 := resolve(t, l, root, "home/lib/q.sql")
	editor2, ok := cfg2.UI["editor"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, int64(14), editor2["font_size"], "mutating caller's UI map must not corrupt Loader cache")
	assert.NotContains(t, cfg2.UI, "injected")

	// Compose sorts and deduplicates non-adjacent identical warnings.
	composed := l.compose(
		filepath.Join(root, "home/lib/q.sql"),
		false,
		&parsedConfig{warnings: []string{"warn-b", "warn-a"}},
		&parsedConfig{warnings: []string{"warn-b", "warn-c", "warn-a"}},
		[]string{"warn-c"},
	)
	assert.Equal(t, []string{"warn-a", "warn-b", "warn-c"}, composed.Warnings)
}

func TestM12OwnershipCheckedForSymlinksAndDirectLoads(t *testing.T) {
	t.Parallel()

	t.Run("direct load refuses foreign-owned config even when len(seen)==1", func(t *testing.T) {
		t.Parallel()

		root := tree(t, map[string]string{
			"user.toml": "[format]\nindentation = 4\n",
		})
		l := loaderIn(t, root)
		l.uid = os.Getuid() + 1

		_, err := l.ConfigFor(filepath.Join(root, "home/lib/q.sql"), false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "owned by another user")
	})

	t.Run("symlinked folder config works for owner and is skipped when foreign", func(t *testing.T) {
		t.Parallel()

		root := tree(t, map[string]string{
			"real.toml": "[format]\nindentation = 6\n",
		})
		cfgDir := filepath.Join(root, "home", "lib", DirName)
		require.NoError(t, os.MkdirAll(cfgDir, 0o750))
		linkPath := filepath.Join(cfgDir, FileName)
		require.NoError(t, os.Symlink(filepath.Join(root, "real.toml"), linkPath))

		// Owned by current user: succeeds.
		lOwner := loaderIn(t, root)
		cfg := resolve(t, lOwner, root, "home/lib/q.sql")
		assert.Equal(t, 6, cfg.PrintOptions.Indentation)

		// Foreign uid: skipped with warning via lstatPath.
		lForeign := loaderIn(t, root)
		lForeign.uid = os.Getuid() + 1
		cfgForeign := resolve(t, lForeign, root, "home/lib/q.sql")
		assert.Empty(t, cfgForeign.ConfigPath)
		require.NotEmpty(t, cfgForeign.Warnings)
		assert.Contains(t, cfgForeign.Warnings[0], "owned by another user")
	})
}

func TestM12MaxFixIterationsCap(t *testing.T) {
	t.Parallel()

	okOpts := DefaultLintOptions()
	okOpts.MaxFixIterations = maxAllowedFixIterations
	require.NoError(t, okOpts.Validate())

	badOpts := DefaultLintOptions()
	badOpts.MaxFixIterations = maxAllowedFixIterations + 1
	err := badOpts.Validate()
	require.ErrorIs(t, err, ErrInvalidLintOption)

	probs := CheckFile("/proj/.bqlang/config.toml", []byte("[lint]\nmax_fix_iterations = 101\n"))
	require.NotEmpty(t, probs)
	assert.False(t, probs[0].Warning)
	assert.Equal(t, 2, probs[0].Line)
}

func TestM12RebaseGlobSegmentsMemoized(t *testing.T) {
	t.Parallel()

	// Pathological alternating **/* pattern over a deep directory triggers
	// exponential backtracking without memoization.
	pat := strings.Split("**/*/**/**/*/**/**/*/**/**/*/**/**/*/a.sql", "/")
	dir := strings.Split("a/b/c/d/e/f/g/h/i/j/k/l/m/n/o/p/q/r/s/t", "/")

	start := time.Now()
	got := rebaseGlobSegments(collapseDoubleStars(pat), dir)
	elapsed := time.Since(start)

	assert.NotEmpty(t, got)
	assert.Less(t, elapsed, 200*time.Millisecond, "memoized rebaseGlobSegments must avoid exponential blowup")
}

func TestM12KeyScannerUnescapesQuotedTOMLKeys(t *testing.T) {
	t.Parallel()

	src := strings.Join([]string{
		"[lint.per_file_ignores]",
		`"dir\\file.sql" = [""]`,
		"",
		"[format]",
		`"\u0062ad_key" = 1`,
		`"bad\"quote" = 2`,
		"",
	}, "\n")

	probs := CheckFile("/proj/.bqlang/config.toml", []byte(src))
	require.Len(t, probs, 3)

	assert.Equal(t, 2, probs[0].Line, "escaped backslash key should report exact line 2")
	assert.Equal(t, 1, probs[0].Column)

	assert.Equal(t, 5, probs[1].Line, "unicode-escaped key should report exact line 5")
	assert.Equal(t, 1, probs[1].Column)
	assert.Equal(t, "format.bad_key", probs[1].Key)

	assert.Equal(t, 6, probs[2].Line, "escaped quote key should report exact line 6")
	assert.Equal(t, 1, probs[2].Column)
	assert.Equal(t, `format.bad"quote`, probs[2].Key)
}
