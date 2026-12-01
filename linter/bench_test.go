package linter_test

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/benchdata"
	"github.com/paulourio/bqlang/linter"
)

type benchProfile struct {
	name    string
	resolve bool
	config  string
}

var benchProfiles = []benchProfile{
	{name: "default"},
	{name: "all", config: "[lint]\nselect = [\"ALL\"]\n"},
	{name: "default_resolved", resolve: true},
}

func newBenchLinter(b *testing.B, p benchProfile) *linter.Linter {
	b.Helper()

	var opts []linter.Option
	if p.resolve {
		lspOpts := bqconfig.DefaultLSPOptions()
		lspOpts.DefaultProject = "proj"
		lspOpts.DefaultDataset = "ds"
		lspOpts.SchemaDirs = []string{filepath.Join("testdata", "schemas")}
		lspOpts.BigQueryAPIEnabled = false
		lspOpts.CacheDir = ""

		store, err := catalog.NewStore(lspOpts)
		require.NoError(b, err)
		b.Cleanup(func() { _ = store.Close() })

		opts = append(opts, linter.WithResolve(bqconfig.ResolveModeTrue), linter.WithStore(store))
	} else {
		opts = append(opts, linter.WithResolve(bqconfig.ResolveModeFalse))
	}

	if p.config != "" {
		cfgPath := bqconfig.FolderConfigPath(b.TempDir())
		require.NoError(b, os.MkdirAll(filepath.Dir(cfgPath), 0o750))
		require.NoError(b, os.WriteFile(cfgPath, []byte(p.config), 0o600))
		loader, err := bqconfig.NewLoader(cfgPath)
		require.NoError(b, err)
		opts = append(opts, linter.WithConfigLoader(loader))
	}

	l, err := linter.New(opts...)
	require.NoError(b, err)
	b.Cleanup(func() { _ = l.Close() })

	return l
}

// BenchmarkLinterEndToEnd measures linter.Check (scan, parse, extract,
// dispatch, noqa) per input for default, all-rules, and resolved profiles.
func BenchmarkLinterEndToEnd(b *testing.B) {
	for _, p := range benchProfiles {
		l := newBenchLinter(b, p)
		for _, c := range benchdata.Cases() {
			opts := linter.CheckOptions{Filename: c.Filename}
			b.Run(p.name+"/"+c.Name, func(b *testing.B) {
				b.ReportAllocs()
				b.SetBytes(int64(len(c.SQL)))
				for b.Loop() {
					if _, err := l.Check(b.Context(), c.SQL, opts); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}

// BenchmarkLinterJinjaScaling doubles the number of {% if %}/{% else %}
// blocks per step; allocations and time per op must grow linearly.
func BenchmarkLinterJinjaScaling(b *testing.B) {
	l := newBenchLinter(b, benchProfile{name: "default"})
	for _, n := range []int{25, 50, 100, 200, 400} {
		src := benchdata.JinjaHeavy(n)
		b.Run(fmt.Sprintf("n%d", n), func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(src)))
			for b.Loop() {
				if _, err := l.Check(b.Context(), src, linter.CheckOptions{Filename: "model.sql.j2"}); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkCacheConfigDigest measures the per-file config digest that every
// warm-cache CLI lookup computes before it can reuse a stored result.
func BenchmarkCacheConfigDigest(b *testing.B) {
	profiles := []benchProfile{
		benchProfiles[0],
		benchProfiles[1],
		{name: "select_list", config: "[lint]\nselect = [\"AL\", \"BQP001\", \"structure.distinct\"]\nignore = [\"AL05\"]\n"},
	}
	for _, p := range profiles {
		l := newBenchLinter(b, p)
		b.Run(p.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, _, err := l.CacheConfigDigest("bench", linter.CheckOptions{Filename: "models/m.sql"}); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkLinterFix measures the multi-pass safe fixer on inputs that carry
// fixable findings.
func BenchmarkLinterFix(b *testing.B) {
	l := newBenchLinter(b, benchProfile{name: "all", config: "[lint]\nselect = [\"ALL\"]\n"})
	for _, c := range benchdata.Cases() {
		opts := linter.CheckOptions{Filename: c.Filename}
		b.Run(c.Name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := l.Fix(b.Context(), c.SQL, linter.FixOptions{CheckOptions: opts}); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkPerRule runs each implemented rule alone on the best-case,
// typical, and deep-nesting inputs. "_noop" selects only BQP001, which needs
// --resolve and so does nothing here: it measures the scan, parse, and
// pipeline cost that every selection pays, so a rule's own cost is its
// result minus _noop.
func BenchmarkPerRule(b *testing.B) {
	codes := []string{"_noop"}
	for _, m := range linter.Rules() {
		if m.Implemented {
			codes = append(codes, m.Code)
		}
	}

	var cases []benchdata.Case
	for _, c := range benchdata.Cases() {
		switch c.Name {
		case "small", "typical", "deep150":
			cases = append(cases, c)
		}
	}

	for _, code := range codes {
		sel := code
		if code == "_noop" {
			sel = "BQP001"
		}

		l := newBenchLinter(b, benchProfile{name: code, config: fmt.Sprintf("[lint]\nselect = [%q]\n", sel)})
		for _, c := range cases {
			opts := linter.CheckOptions{Filename: c.Filename}
			b.Run(code+"/"+c.Name, func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					if _, err := l.Check(b.Context(), c.SQL, opts); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}
