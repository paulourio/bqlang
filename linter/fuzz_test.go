package linter_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/formatter"
	"github.com/paulourio/bqlang/internal/wasm"
	"github.com/paulourio/bqlang/linter"
)

type fuzzTOMLCase struct {
	Input         string `toml:"input"`
	Formatted     string `toml:"formatted"`
	ExpectedFixed string `toml:"expected_fixed"`
}

type fuzzTOMLFile struct {
	Cases []fuzzTOMLCase `toml:"cases"`
}

func FuzzLintFixPreservesSyntaxAndFormat(f *testing.F) {
	require.NoError(f, wasm.Init())

	po, err := wasm.NewParserOptions()
	require.NoError(f, err)

	store := buildFuzzCatalog(f)
	defer func() { _ = store.Close() }()
	lUnres, err := linter.New()
	require.NoError(f, err)
	defer func() { _ = lUnres.Close() }()

	lRes, err := linter.New(linter.WithStore(store), linter.WithResolve(bqconfig.ResolveModeTrue))
	require.NoError(f, err)
	defer func() { _ = lRes.Close() }()

	addTOMLSeeds(f, filepath.Join("..", "formatter", "testdata", "*.toml"), 40)
	addTOMLSeeds(f, filepath.Join("testdata", "rules", "*.toml"), 60)

	edgeSeeds := []string{
		"SELECT COUNT(1) FROM users WHERE country = NULL;",
		"SELECT a AS a, COUNT(0) FROM users AS u;",
		"SELECT a.user_id, country FROM users AS a INNER JOIN orders_tbl AS b ON a.user_id = b.user_id;",
		"SELECT 1 FROM users AS u, UNNEST(u.tags) AS tag;",
		"SELECT 1 FROM users AS a, orders_tbl AS b;",
		"SELECT 1 FROM users AS u WHERE (u.user_id) NOT IN (SELECT o.order_id FROM orders_tbl AS o);",
		"SELECT CASE WHEN user_id > 0 THEN 1 ELSE NULL END FROM users;",
		"WITH unused AS (SELECT 1) SELECT COUNT(1) FROM users;",
		"WITH s AS (FROM users |> ORDER BY user_id) SELECT * FROM s;",
		"FROM users |> ORDER BY user_id |> INSERT INTO ds.orders_tbl;",
		"BEGIN UPDATE users SET country = 'US' WHERE user_id = 1; EXCEPTION WHEN ERROR THEN ROLLBACK TRANSACTION; END;",
		"CREATE MODEL ds.m TRANSFORM(ML.STANDARD_SCALER(price) AS scaled_price) OPTIONS(model_type='linear_reg') AS SELECT price FROM items;",
		"SELECT {{col}} FROM users;; {# noqa: BQP004 #}\n",
		"SELECT /* noqa: BQP004 */user_id FROM users;\n",
		"SELECT/* noqa: BQP004 */user_id FROM users;\n",
		"SELECT 1/* noqa: BQP004 */2;\n",
		"SELECT -/* noqa: BQP004 */-1;\n",
		"SELECT `user_id`/* noqa: BQP004 */`country` FROM users;\n",
		"SELECT 1 FROM users WHERE country = (NULL)AND user_id = 1;\n",
		"SELECT CASE WHEN a THEN x ELSE (NULL)END FROM users;\n",
		"{% if flag %}\nSELECT COUNT(1) FROM users\n{% elif other %}\nSELECT COUNT(0) FROM users\n{% else %}\nSELECT 1\n{% endif %}\n",
		"SELECT /* c */ COUNT(1) FROM users -- noqa: CV04\n",
		"-- bqlint: ignore-next-line CV04\nSELECT COUNT(1) FROM users;\n",
	}
	for _, s := range edgeSeeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, sql string) {
		if strings.TrimSpace(sql) == "" || len(sql) > 16*1024 {
			return
		}

		filename := "fuzz.sql"
		if strings.Contains(sql, "{{") || strings.Contains(sql, "{%") || strings.Contains(sql, "{#") {
			filename = "fuzz.sql.j2"
		}

		for _, l := range []*linter.Linter{lUnres, lRes} {
			checkOpts := linter.CheckOptions{Filename: filename}
			preDiags, preErr := l.Check(t.Context(), sql, checkOpts)
			if preErr != nil {
				t.Fatalf("Check failed: %v", preErr)
			}

			preSyntax := countFuzzCode(preDiags, "syntax")

			res, fixErr := l.Fix(t.Context(), sql, linter.FixOptions{
				CheckOptions:   checkOpts,
				UnsafeFixes:    true,
				FormatAfterFix: bqconfig.FormatAfterFixAuto,
			})
			if fixErr != nil {
				t.Fatalf("Fix failed on %q: %v", sql, fixErr)
			}

			postSyntax := countFuzzCode(res.Remaining, "syntax")
			if postSyntax > preSyntax {
				t.Fatalf("syntax regression on %q:\nbefore=%d after=%d\nfixed=%q", sql, preSyntax, postSyntax, res.Source)
			}

			// Fix idempotence: running Fix again on res.Source must be a no-op.
			res2, fixErr2 := l.Fix(t.Context(), res.Source, linter.FixOptions{
				CheckOptions:   checkOpts,
				UnsafeFixes:    true,
				FormatAfterFix: bqconfig.FormatAfterFixAuto,
			})
			if fixErr2 != nil {
				t.Fatalf("second Fix pass failed on %q: %v", res.Source, fixErr2)
			}

			if res2.Changed || res2.Source != res.Source {
				t.Fatalf("Fix not idempotent:\nfirst=%q\nsecond=%q", res.Source, res2.Source)
			}

			// Check(Format(Fix(s))) commutation & non-oscillation.
			formatted, fmtErr := formatter.NewBigQueryFormatter(formatter.WithParserOptions(po)).Format(res.Source)
			if fmtErr != nil || strings.TrimSpace(formatted) == "" {
				continue
			}

			afterFmtDiags, afterFmtErr := l.Check(t.Context(), formatted, checkOpts)
			if afterFmtErr != nil {
				t.Fatalf("Check after Format failed: %v", afterFmtErr)
			}

			if countFuzzCode(afterFmtDiags, "syntax") > preSyntax {
				t.Fatalf("Format(Fix(s)) introduced syntax regression:\nsrc=%q\nfixed=%q\nformatted=%q", sql, res.Source, formatted)
			}

			for code, applied := range res.AppliedByRule {
				if applied <= 0 {
					continue
				}

				remCount := countFuzzCode(res.Remaining, code)
				fmtCount := countFuzzCode(afterFmtDiags, code)
				if fmtCount > remCount {
					t.Fatalf(
						"rule %s re-triggered after Format(Fix(s)) (remaining=%d afterFmt=%d):\nsrc=%q\nfixed=%q\nformatted=%q",
						code, remCount, fmtCount, sql, res.Source, formatted,
					)
				}
			}

			resAfterFmt, errAfterFmt := l.Fix(t.Context(), formatted, linter.FixOptions{
				CheckOptions:   checkOpts,
				UnsafeFixes:    true,
				FormatAfterFix: bqconfig.FormatAfterFixTrue,
			})
			if errAfterFmt != nil {
				t.Fatalf("Fix(Format(Fix(s))) failed: %v", errAfterFmt)
			}

			if resAfterFmt.Changed && resAfterFmt.Source == res.Source {
				t.Fatalf("Fix <-> Format oscillation detected:\nfixed=%q\nformatted=%q", res.Source, formatted)
			}
		}
	})
}

func addTOMLSeeds(f *testing.F, pattern string, maxSeeds int) {
	f.Helper()

	files, err := filepath.Glob(pattern)
	if err != nil || len(files) == 0 || maxSeeds <= 0 {
		return
	}

	// Sample a bounded, deterministic cross-section of corpus seeds (spreading
	// across files first) so baseline gathering finishes quickly and fuzztime
	// is spent mutating rather than replaying thousands of static test cases.
	perFile := make([][]string, 0, len(files))
	seen := make(map[string]struct{}, maxSeeds)
	for _, path := range files {
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			continue
		}

		var tf fuzzTOMLFile
		if toml.Unmarshal(data, &tf) != nil {
			continue
		}

		var fileSeeds []string
		for _, c := range tf.Cases {
			for _, candidate := range []string{c.Input, c.ExpectedFixed, c.Formatted} {
				if strings.TrimSpace(candidate) == "" {
					continue
				}

				if _, dup := seen[candidate]; dup {
					continue
				}

				seen[candidate] = struct{}{}
				fileSeeds = append(fileSeeds, candidate)
			}
		}

		if len(fileSeeds) > 0 {
			perFile = append(perFile, fileSeeds)
		}
	}

	added := 0
	for round := 0; added < maxSeeds; round++ {
		progressed := false
		for _, seeds := range perFile {
			if round >= len(seeds) {
				continue
			}

			f.Add(seeds[round])
			added++
			progressed = true
			if added >= maxSeeds {
				return
			}
		}

		if !progressed {
			return
		}
	}
}

func buildFuzzCatalog(tb testing.TB) *catalog.Store {
	tb.Helper()

	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "proj"
	opts.DefaultDataset = "ds"
	opts.BigQueryAPIEnabled = false
	opts.CacheDir = ""

	store, err := catalog.NewStore(opts)
	require.NoError(tb, err)

	put := func(tbl string, cols []catalog.ColumnMeta) {
		m := &catalog.TableMeta{
			Ref:    catalog.TableRef{Project: "proj", Dataset: "ds", Table: tbl},
			Type:   catalog.TableTypeTable,
			Schema: cols,
		}
		m.Normalize(m.Ref)
		store.PutTable(m)
	}

	put("users", []catalog.ColumnMeta{
		{Name: "user_id", Type: "INT64", Mode: catalog.ModeRequired},
		{Name: "country", Type: "STRING", Mode: catalog.ModeNullable},
		{Name: "tags", Type: "STRING", Mode: catalog.ModeRepeated},
	})
	put("orders_tbl", []catalog.ColumnMeta{
		{Name: "order_id", Type: "INT64", Mode: catalog.ModeRequired},
		{Name: "user_id", Type: "INT64", Mode: catalog.ModeNullable},
		{Name: "status", Type: "STRING", Mode: catalog.ModeNullable},
	})
	put("items", []catalog.ColumnMeta{
		{Name: "item_id", Type: "INT64", Mode: catalog.ModeRequired},
		{Name: "price", Type: "FLOAT64", Mode: catalog.ModeNullable},
	})

	return store
}

func countFuzzCode(diags []linter.Diagnostic, code string) int {
	n := 0
	for _, d := range diags {
		if strings.EqualFold(d.Code, code) {
			n++
		}
	}

	return n
}
