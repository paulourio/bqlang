package bqconfig

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var checkFolderPath = filepath.Join(string(filepath.Separator), "work", "lib", DirName, FileName)

func TestCheckFileProblemPositions(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		doc     string
		key     string
		line    int
		col     int
		message string
	}{
		"syntax error": {
			doc: "[format]\nindentation = 2\nkeyword_style = \"UPPER_CASE\n", key: "format.keyword_style", line: 3, col: 28,
			message: "strings cannot contain newlines",
		},
		"unknown table": {
			doc: "# team settings\n\n[fromat]\nindentation = 2\n", key: "fromat", line: 3, col: 1, message: `unknown option "fromat"`,
		},
		"unknown key": {
			doc: "[format]\nindentation = 2\nkeyword_styl = \"LOWER_CASE\"\n", key: "format.keyword_styl", line: 3, col: 1,
			message: `unknown option "format.keyword_styl"`,
		},
		"invalid value": {
			doc: "[cost]\nprice_per_tib = 6.25\nmax_bytes_billed = \"lots\"\n", key: "cost.max_bytes_billed", line: 3, col: 1,
			message: `max_bytes_billed "lots": use a size such as "10 GB"`,
		},
		"wrong type": {
			doc: "[lint]\nenabled = true\n  select = \"DEFAULT\"\n", key: "lint.select", line: 3, col: 3, message: "incompatible types",
		},
		"invalid unset path": {
			doc: "unset = [\n  \"labels.client\",\n  \"format.nope\",\n]\n", key: "unset", line: 3, col: 3,
			message: `unset "format.nope": unknown format option "nope"`,
		},
		"unknown rule option": {
			doc: "[lint.rules.AL01]\nnope = 1\n", key: "lint.rules.AL01.nope", line: 2, col: 1, message: `unknown option "lint.rules.AL01.nope"`,
		},
		"invalid label key": {
			doc: "[labels]\nteam = \"growth\"\nTeam = \"x\"\n", key: "labels.Team", line: 3, col: 1, message: `label key "Team"`,
		},
		"legacy table": {
			doc: "[format]\nindentation = 2\n\n[lsp]\ncache_dir = \"x\"\n", key: "lsp", line: 4, col: 1, message: "[lsp] is not part of config.toml",
		},
		"key after a multi-line string": {
			// A scanner that misread the string would place the problem at
			// the severity line inside it.
			doc: "[lint]\ncache_dir = '''\n[cost]\nseverity = \"x\"\n'''\nselect = [\n  \"a\", # ]\n  \"b\",\n]\n" +
				"[cost]\nseverity = \"loud\"\n", key: "cost.severity", line: 11, col: 1,
			message: "use error, warning, info, hint or off",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			got := CheckFile(checkFolderPath, []byte(tc.doc))
			require.Len(t, got, 1, "%+v", got)
			assert.Equal(t, tc.key, got[0].Key)
			assert.Equal(t, tc.line, got[0].Line, "line")
			assert.Equal(t, tc.col, got[0].Column, "column")
			assert.Contains(t, got[0].Message, tc.message)
			assert.NotContains(t, got[0].Message, checkFolderPath, "the message leaves out the file name")
			assert.False(t, got[0].Warning)
		})
	}
}

func TestCheckFileReportsEveryProblem(t *testing.T) {
	t.Parallel()

	doc := "[format]\nkeyword_style = \"SHOUT\"\nindentaton = 2\n[cost]\nseverity = \"loud\"\n"
	got := CheckFile(checkFolderPath, []byte(doc))

	lines := make([]int, len(got))
	for i, p := range got {
		lines[i] = p.Line
	}

	assert.Equal(t, []int{2, 3, 5}, lines, "%+v", got)
}

func TestCheckFileUIInFolderFile(t *testing.T) {
	t.Parallel()

	doc := "[format]\nindentation = 2\n[ui]\ntheme = \"Solarized\"\n"

	got := CheckFile(checkFolderPath, []byte(doc))
	require.Len(t, got, 1)
	assert.Equal(t, Problem{
		Message: "[ui] applies only in your user file; it is ignored in a folder file",
		Key:     "ui", Line: 3, Column: 1, Warning: true,
	}, got[0])

	userPath := filepath.Join(string(filepath.Separator), "home", "u", ".config", "bqlang", FileName)
	assert.Empty(t, CheckFile(userPath, []byte(doc)), "control: the user file may hold [ui]")
}

// TestCheckFileAgreesWithTheLoader checks both directions: a file the
// loader accepts has no problems, and a file it refuses has at least one.
func TestCheckFileAgreesWithTheLoader(t *testing.T) {
	t.Parallel()

	valid := []string{
		"",
		`extends = ".."
unset = ["labels.client"]

[format]                              # bqfmt options
keyword_style = "UPPER_CASE"
soft_max_cols = 100

[[format.styles]]
name = "dbt"
include = "models/**/*.sql"
[format.styles.options]
indentation = 4

[lint]
select = ["DEFAULT", "@ast-only"]
resolve = "auto"
exclude = ["vendor/**"]
[lint.severity]
BQP001 = "error"
[lint.per_file_ignores]
"legacy/*.sql" = ["ALL"]

[cost]
warn_above = "1 TB"
severity = "warning"
price_per_tib = 6.25
max_bytes_billed = "50 GB"

[labels]
team = "growth"
analysis = "{folder}"

[billing_labels.acme-prod]
cost_center = "cc-1234"
`,
		"[format]\nindentation = 4\nkeyword_style = 'LOWER_CASE' # inline comment\n",
		"labels = { team = \"growth\", env = \"dev\" }\n",
		"unset = [\n  \"format.soft_max_cols\", # why\n  'labels.client',\n]\n",
	}

	for _, doc := range valid {
		_, err := parseAnyFile(checkFolderPath, []byte(doc))
		require.NoError(t, err, "fixture must be valid: %q", doc)
		assert.Empty(t, CheckFile(checkFolderPath, []byte(doc)), "%q", doc)
	}

	invalid := []string{
		"[format]\nkeyword_style = \"x\"\n",
		"[fromat]\nx = 1\n",
		"[lint]\nmax_fix_iterations = 0\n",
		"[lint]\nresolve = \"maybe\"\n",
		"[lint]\nexclude = [\" \"]\n",
		"[[format.styles]]\nname = \"a\"\nregex = \"(\"\n",
		"[[format.styles]]\nname = \"a\"\n[format.styles.options]\nindentaton = 2\n",
		"[billing_labels.p]\nTeam = \"x\"\n",
		"extends = 3\n",
		"format = 3\n",
		"styles = []\n",
		"[format]\nkeyword_style = \"UPPER_CASE\"\nkeyword_style = \"x\"\n",
	}

	for _, doc := range invalid {
		_, err := parseAnyFile(checkFolderPath, []byte(doc))
		require.Error(t, err, "fixture must be invalid: %q", doc)

		got := CheckFile(checkFolderPath, []byte(doc))
		require.NotEmpty(t, got, "%q", doc)
		assert.False(t, got[0].Warning, "%q", doc)
		assert.GreaterOrEqual(t, got[0].Line, 1, "%q", doc)
	}
}

// TestCheckFileSizeBound crosses MaxFileBytes with a valid file padded by a
// comment, and keeps a control exactly at the limit.
func TestCheckFileSizeBound(t *testing.T) {
	t.Parallel()

	head := "[format]\nindentation = 4\n#"
	atLimit := head + strings.Repeat("x", MaxFileBytes-len(head))
	require.Len(t, atLimit, MaxFileBytes)

	assert.Empty(t, CheckFile(checkFolderPath, []byte(atLimit)), "control: a file at the limit")

	got := CheckFile(checkFolderPath, []byte(atLimit+"x"))
	require.Len(t, got, 1)
	assert.Contains(t, got[0].Message, "1048576-byte limit")

	// The loader refuses the same file.
	root := tree(t, map[string]string{"home/lib/.bqlang/config.toml": atLimit + "x"})
	_, err := loaderIn(t, root).ConfigFor(filepath.Join(root, "home/lib/q.sql"), false)
	require.Error(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(root, "home/lib/.bqlang/config.toml"), []byte(atLimit), 0o600))
	_, err = loaderIn(t, root).ConfigFor(filepath.Join(root, "home/lib/q.sql"), false)
	require.NoError(t, err, "control: the loader reads a file at the limit")
}
