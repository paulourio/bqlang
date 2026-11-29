package bqconfig

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func explain(t *testing.T, l *Loader, root, rel, billing string) map[string]Explained {
	t.Helper()

	out, err := l.Explain(filepath.Join(root, filepath.FromSlash(rel)), billing)
	require.NoError(t, err)

	return out
}

func TestExplainFolderFileHidesUserFormat(t *testing.T) {
	t.Parallel()

	root := tree(t, map[string]string{
		"user.toml":                    "[format]\nindentation = 8\n",
		"home/lib/.bqlang/config.toml": "[format]\nkeyword_style = \"LOWER_CASE\"\n",
	})
	l := loaderIn(t, root)
	user, folder := filepath.Join(root, "user.toml"), filepath.Join(root, "home/lib/.bqlang/config.toml")

	got := explain(t, l, root, "home/lib/q.sql", "")
	assert.Equal(t, Explained{Value: int64(2), Source: ""}, got["format.indentation"], "the folder file decides, so the user file's value has no effect")
	assert.Equal(t, Explained{Value: "LOWER_CASE", Source: folder}, got["format.keyword_style"])

	// Control: a query that no folder file governs takes the user file.
	got = explain(t, l, root, "home/other/q.sql", "")
	assert.Equal(t, Explained{Value: int64(8), Source: user}, got["format.indentation"])
	assert.Equal(t, Explained{Value: "UPPER_CASE", Source: ""}, got["format.keyword_style"])
}

func TestExplainThroughExtends(t *testing.T) {
	t.Parallel()

	root := tree(t, map[string]string{
		"home/base/.bqlang/config.toml": "[format]\nsoft_max_cols = 100\nindentation = 4\n[lint]\nfail_on = \"error\"\n",
		"home/mid/.bqlang/config.toml":  "extends = \"../base\"\n[format]\nindentation = 3\n",
		"home/lib/.bqlang/config.toml":  "extends = \"../mid\"\n[format]\nkeyword_style = \"LOWER_CASE\"\n",
	})
	got := explain(t, loaderIn(t, root), root, "home/lib/q.sql", "")

	base := filepath.Join(root, "home/base/.bqlang/config.toml")
	mid := filepath.Join(root, "home/mid/.bqlang/config.toml")
	lib := filepath.Join(root, "home/lib/.bqlang/config.toml")

	assert.Equal(t, Explained{Value: int64(100), Source: base}, got["format.soft_max_cols"], "two files up the chain")
	assert.Equal(t, Explained{Value: "error", Source: base}, got["lint.fail_on"])
	assert.Equal(t, Explained{Value: int64(3), Source: mid}, got["format.indentation"], "the nearer file of the chain wins")
	assert.Equal(t, Explained{Value: "LOWER_CASE", Source: lib}, got["format.keyword_style"])
	assert.Equal(t, Explained{Value: true, Source: ""}, got["lint.enabled"])
}

func TestExplainUnsetKey(t *testing.T) {
	t.Parallel()

	root := tree(t, map[string]string{
		"home/base/.bqlang/config.toml": "[format]\nindentation = 4\n[cost]\nseverity = \"error\"\n",
		"home/lib/.bqlang/config.toml":  "extends = \"../base\"\nunset = [\"format.indentation\"]\n",
		"home/keep/.bqlang/config.toml": "extends = \"../base\"\n",
	})
	l := loaderIn(t, root)
	base := filepath.Join(root, "home/base/.bqlang/config.toml")

	got := explain(t, l, root, "home/lib/q.sql", "")
	assert.Equal(t, Explained{Value: int64(2), Source: ""}, got["format.indentation"], "unset restores the default")
	assert.Equal(t, Explained{Value: "error", Source: base}, got["cost.severity"], "other keys stay")

	got = explain(t, l, root, "home/keep/q.sql", "")
	assert.Equal(t, Explained{Value: int64(4), Source: base}, got["format.indentation"], "control: without unset")
}

func TestExplainStrictestLimit(t *testing.T) {
	t.Parallel()

	root := tree(t, map[string]string{
		"user.toml":                       "[cost]\nmax_bytes_billed = \"10 GB\"\n",
		"home/loose/.bqlang/config.toml":  "[cost]\nmax_bytes_billed = \"50 GB\"\n",
		"home/strict/.bqlang/config.toml": "[cost]\nmax_bytes_billed = \"5 GB\"\n",
	})
	l := loaderIn(t, root)

	got := explain(t, l, root, "home/loose/q.sql", "")
	assert.Equal(t, Explained{Value: "10 GB", Source: filepath.Join(root, "user.toml")}, got["cost.max_bytes_billed"], "the user file's lower limit beats the folder's")

	got = explain(t, l, root, "home/strict/q.sql", "")
	assert.Equal(t, Explained{Value: "5 GB", Source: filepath.Join(root, "home/strict/.bqlang/config.toml")}, got["cost.max_bytes_billed"], "control: a lower folder limit")
}

func TestExplainLabels(t *testing.T) {
	t.Parallel()

	root := tree(t, map[string]string{
		"user.toml":                    "[labels]\nenv = \"dev\"\nowner = \"pat\"\n",
		"home/lib/.bqlang/config.toml": "[billing_labels.acme-prod]\nenv = \"prod\"\n[labels]\nanalysis = \"{folder}\"\n",
	})
	l := loaderIn(t, root)
	user, folder := filepath.Join(root, "user.toml"), filepath.Join(root, "home/lib/.bqlang/config.toml")

	got := explain(t, l, root, "home/lib/q.sql", "acme-prod")
	assert.Equal(t, Explained{Value: "prod", Source: folder}, got["labels.env"], "the billing label overrides the user label")
	assert.Equal(t, Explained{Value: "pat", Source: user}, got["labels.owner"])
	assert.Equal(t, Explained{Value: "lib", Source: folder}, got["labels.analysis"], "placeholders expand")

	got = explain(t, l, root, "home/lib/q.sql", "other")
	assert.Equal(t, Explained{Value: "dev", Source: user}, got["labels.env"], "control: another billing project")
}

func TestExplainStyleOverlay(t *testing.T) {
	t.Parallel()

	root := tree(t, map[string]string{
		"home/lib/.bqlang/config.toml": "[format]\nindentation = 3\n[[format.styles]]\nname = \"models\"\ninclude = \"models/*.sql\"\n[format.styles.options]\nindentation = 4\n",
	})
	l := loaderIn(t, root)
	folder := filepath.Join(root, "home/lib/.bqlang/config.toml")

	got := explain(t, l, root, "home/lib/models/m.sql", "")
	assert.Equal(t, Explained{Value: int64(4), Source: folder}, got["format.indentation"])
	assert.Equal(t, Explained{Value: []string{"models"}, Source: folder}, got["format.styles"])

	got = explain(t, l, root, "home/lib/q.sql", "")
	assert.Equal(t, Explained{Value: int64(3), Source: folder}, got["format.indentation"], "control: a file no style matches")
}

// TestExplainMatchesConfigFor checks that Explain reports the values
// ConfigFor resolves, for every format key.
func TestExplainMatchesConfigFor(t *testing.T) {
	t.Parallel()

	root := tree(t, map[string]string{
		"user.toml":                    "[format]\nindentation = 8\n",
		"home/lib/.bqlang/config.toml": "[format]\nsoft_max_cols = 120\ntable_name_style = \"LOWER_CASE\"\n",
	})
	l := loaderIn(t, root)
	cfg := resolve(t, l, root, "home/lib/q.sql")
	got := explain(t, l, root, "home/lib/q.sql", "")

	keys, err := optionKeys(cfg.PrintOptions)
	require.NoError(t, err)

	for k, v := range keys {
		assert.Equal(t, v, got["format."+k].Value, k)
	}
}
