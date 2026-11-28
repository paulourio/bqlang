package rules_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/formatter"
	"github.com/paulourio/bqlang/internal/wasm"
	"github.com/paulourio/bqlang/linter"
)

// sfaFixableCodes lists the pack-A rules that emit batch-applicable fixes.
var sfaFixableCodes = []string{"AL01", "AL02", "AM01", "AM03", "AM05", "CV01", "CV02", "CV07", "CV12"}

func newSFALinter(t *testing.T, store *catalog.Store, cfg string) *linter.Linter {
	t.Helper()

	opts := []linter.Option{linter.WithResolve(bqconfig.ResolveModeFalse)}
	if store != nil {
		opts = []linter.Option{linter.WithResolve(bqconfig.ResolveModeTrue), linter.WithStore(store)}
	}

	if strings.TrimSpace(cfg) != "" {
		path := filepath.Join(t.TempDir(), ".bqfmt.toml")
		require.NoError(t, os.WriteFile(path, []byte(cfg), 0o600))
		loader, err := bqconfig.NewLoader(path)
		require.NoError(t, err)
		opts = append(opts, linter.WithConfigLoader(loader))
	}

	l, err := linter.New(opts...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })

	return l
}

func newSFAStore(t *testing.T) *catalog.Store {
	t.Helper()

	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "proj"
	opts.DefaultDataset = "ds"
	opts.SchemaDirs = []string{filepath.Join("..", "testdata", "schemas")}
	opts.BigQueryAPIEnabled = false
	opts.CacheDir = ""

	store, err := catalog.NewStore(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	return store
}

func sfaCodeDiags(diags []linter.Diagnostic, code string) []linter.Diagnostic {
	var out []linter.Diagnostic
	for _, d := range diags {
		if d.Code == code {
			out = append(out, d)
		}
	}

	return out
}

// TestSFAFixFormatCommutation verifies invariant 3 for every fixable pack-A
// rule: formatting the fixed output with bqfmt never re-triggers the rule.
func TestSFAFixFormatCommutation(t *testing.T) {
	t.Parallel()

	require.NoError(t, wasm.Init())
	po, err := wasm.NewParserOptions()
	require.NoError(t, err)

	type fixtureCase struct {
		Kind       string `toml:"kind"`
		Resolve    bool   `toml:"resolve"`
		ConfigTOML string `toml:"config_toml"`
		Input      string `toml:"input"`
	}

	type fixtureFile struct {
		Cases []fixtureCase `toml:"cases"`
	}

	for _, code := range sfaFixableCodes {
		var ff fixtureFile
		_, err := toml.DecodeFile(filepath.Join("..", "testdata", "rules", code+".toml"), &ff)
		require.NoError(t, err)

		for i, tc := range ff.Cases {
			// Implicit aliasing deliberately conflicts with bqfmt, which always
			// renders AS; that mode ships no fix and is excluded here.
			if tc.Resolve || tc.Kind == "jinja" || tc.Kind == "negative" ||
				strings.Contains(tc.ConfigTOML, `aliasing = "implicit"`) {
				continue
			}

			l := newSFALinter(t, nil, tc.ConfigTOML)
			opts := linter.CheckOptions{Filename: "commute.sql"}
			res, err := l.Fix(t.Context(), tc.Input, linter.FixOptions{CheckOptions: opts, UnsafeFixes: true})
			require.NoError(t, err)

			formatted, fmtErr := wasm.WithLockErr(func() (string, error) {
				return formatter.NewBigQueryFormatter(formatter.WithParserOptions(po)).Format(res.Source)
			})
			require.NoError(t, fmtErr, "%s case %d: fixed output must format:\n%s", code, i, res.Source)

			after, err := l.Check(t.Context(), formatted, opts)
			require.NoError(t, err)
			assert.Empty(t, sfaCodeDiags(after, "syntax"), "%s case %d: syntax error after Format(Fix):\n%s", code, i, formatted)
			assert.LessOrEqual(t, len(sfaCodeDiags(after, code)), len(sfaCodeDiags(res.Remaining, code)),
				"%s case %d re-triggered after Format(Fix):\nfixed=%s\nformatted=%s", code, i, res.Source, formatted)
		}
	}
}

func TestSFAFixEdgeCases(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		code   string
		cfg    string
		unsafe bool
		input  string
		want   string
	}{
		{
			name:  "CV07 inserts a space instead of gluing a keyword to the query",
			code:  "CV07",
			input: "IF TRUE THEN(SELECT 1 AS a); END IF;\n",
			want:  "IF TRUE THEN SELECT 1 AS a; END IF;\n",
		},
		{
			name:  "AL01 inserts AS before an alias followed by FOR SYSTEM_TIME",
			code:  "AL01",
			cfg:   "[lint]\nextend_select = [\"AL01\"]\n",
			input: "SELECT x.user_id FROM users x FOR SYSTEM_TIME AS OF CURRENT_TIMESTAMP();\n",
			want:  "SELECT x.user_id FROM users AS x FOR SYSTEM_TIME AS OF CURRENT_TIMESTAMP();\n",
		},
		{
			name:   "CV12 moves a predicate written before the remaining filters",
			code:   "CV12",
			unsafe: true,
			input:  "SELECT 1 AS one FROM users AS u, orders AS o WHERE (u.user_id = o.user_id) AND u.country = 'BR';\n",
			want:   "SELECT 1 AS one FROM users AS u INNER JOIN orders AS o ON (u.user_id = o.user_id) WHERE u.country = 'BR';\n",
		},
		{
			name:   "CV12 leaves RIGHT JOIN chains unfixed",
			code:   "CV12",
			unsafe: true,
			input:  "SELECT 1 AS one FROM users AS u RIGHT JOIN items AS i ON TRUE CROSS JOIN orders AS o WHERE u.user_id = o.user_id;\n",
			want:   "SELECT 1 AS one FROM users AS u RIGHT JOIN items AS i ON TRUE CROSS JOIN orders AS o WHERE u.user_id = o.user_id;\n",
		},
		{
			name:   "AM01 removes DISTINCT before AS STRUCT",
			code:   "AM01",
			unsafe: true,
			input:  "SELECT ARRAY(SELECT DISTINCT AS STRUCT country, COUNT(*) AS n FROM users GROUP BY country) AS a;\n",
			want:   "SELECT ARRAY(SELECT AS STRUCT country, COUNT(*) AS n FROM users GROUP BY country) AS a;\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			cfg := tc.cfg
			if cfg == "" {
				cfg = "[lint]\nselect = [\"" + tc.code + "\"]\n"
			}

			l := newSFALinter(t, nil, cfg)
			opts := linter.CheckOptions{Filename: "edge.sql"}
			res, err := l.Fix(t.Context(), tc.input, linter.FixOptions{CheckOptions: opts, UnsafeFixes: tc.unsafe})
			require.NoError(t, err)
			assert.Equal(t, tc.want, res.Source)
			assert.Empty(t, sfaCodeDiags(res.Remaining, "syntax"))
		})
	}
}

func TestSFAAM04ResolvedExpansion(t *testing.T) {
	t.Parallel()

	store := newSFAStore(t)
	l := newSFALinter(t, store, "[lint]\nextend_select = [\"AM04\"]\n")

	cases := []struct {
		input string
		want  string
	}{
		{"SELECT * FROM users;\n", "user_id, country, tags, created_dt"},
		{"SELECT * EXCEPT (tags) FROM users;\n", "user_id, country, created_dt"},
		{"SELECT u.* FROM users AS u;\n", "u.user_id, u.country, u.tags, u.created_dt"},
		{"SELECT *, 1 AS one FROM users;\n", ""},
		{"SELECT * REPLACE (1 AS user_id) FROM users;\n", ""},
	}

	for _, tc := range cases {
		diags, err := l.Check(t.Context(), tc.input, linter.CheckOptions{Filename: "am04.sql"})
		require.NoError(t, err)

		am04 := sfaCodeDiags(diags, "AM04")
		require.Len(t, am04, 1, tc.input)
		if tc.want == "" {
			assert.Empty(t, am04[0].Fixes, tc.input)
			assert.Contains(t, am04[0].Message, "unknown number of columns", tc.input)

			continue
		}

		// Resolution counts the columns, so the message must not call the
		// count unknown; the finding stays because the schema can change.
		wantCols := strings.Count(tc.want, ",") + 1
		assert.Contains(t, am04[0].Message, fmt.Sprintf("expands to the %d columns of the current catalog schema", wantCols), tc.input)
		assert.NotContains(t, am04[0].Message, "unknown", tc.input)

		require.Len(t, am04[0].Fixes, 1, tc.input)
		fx := am04[0].Fixes[0]
		assert.Equal(t, linter.ApplicabilityDisplayOnly, fx.Applicability)
		require.Len(t, fx.Edits, 1)
		assert.Equal(t, tc.want, fx.Edits[0].NewText, tc.input)
	}

	// Without resolution the same diagnostic carries no expansion.
	lAST := newSFALinter(t, nil, "[lint]\nextend_select = [\"AM04\"]\n")
	diags, err := lAST.Check(t.Context(), "SELECT * FROM users;\n", linter.CheckOptions{Filename: "am04.sql"}) //nolint:unqueryvet // SQL test fixture
	require.NoError(t, err)
	am04 := sfaCodeDiags(diags, "AM04")
	require.Len(t, am04, 1)
	assert.Empty(t, am04[0].Fixes)
	assert.Contains(t, am04[0].Message, "unknown number of columns")
}
