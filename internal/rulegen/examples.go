package rulegen

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/formatter"
	"github.com/paulourio/bqlang/internal/wasm"
	"github.com/paulourio/bqlang/linter"
)

// RuleDocPage is a rule's long-form documentation after its examples were
// linted.
type RuleDocPage struct {
	Rationale string
	Examples  []CheckedExample
}

// CheckedExample is a documented example whose Bad SQL the rule reports and
// whose Good SQL it accepts.
type CheckedExample struct {
	linter.RuleExample
	// Fixed is Bad after bqlint --fix. It is empty when the rule has no
	// autofix or the fix left Bad unchanged.
	Fixed string
	// FixUnsafe reports that producing Fixed applied at least one unsafe
	// fix, so it needs --unsafe-fixes. A rule's fixes can be safe in one
	// context and unsafe in another, as AL05's are without resolution.
	FixUnsafe bool
}

// checkRuleDocs lints every documented example of rules and returns the
// pages keyed by rule code. It fails when an implemented rule has no
// documentation or an example does not behave as documented, naming every
// such problem.
func checkRuleDocs(ctx context.Context, rules []linter.RuleMeta) (map[string]RuleDocPage, error) {
	docs, err := linter.RuleDocs()
	if err != nil {
		return nil, fmt.Errorf("rulegen: %w", err)
	}

	pages := make(map[string]RuleDocPage, len(docs))

	var errs []error
	for _, m := range rules {
		doc, ok := docs[m.Code]
		if !ok {
			if m.Implemented {
				errs = append(errs, fmt.Errorf("%s: no linter/ruledocs/%s.toml", m.Code, m.Code))
			}

			continue
		}

		page := RuleDocPage{Rationale: doc.Rationale, Examples: make([]CheckedExample, 0, len(doc.Examples))}
		for i, ex := range doc.Examples {
			checked, err := checkExample(ctx, m, ex)
			if err != nil {
				errs = append(errs, fmt.Errorf("%s example %d: %w", m.Code, i+1, err))

				continue
			}

			page.Examples = append(page.Examples, checked)
		}

		pages[m.Code] = page
	}

	if len(errs) > 0 {
		return nil, fmt.Errorf("rulegen: rule docs do not match the rules:\n%w", errors.Join(errs...))
	}

	return pages, nil
}

func checkExample(ctx context.Context, m linter.RuleMeta, ex linter.RuleExample) (CheckedExample, error) {
	l, cleanup, err := exampleLinter(m.Code, ex)
	if err != nil {
		return CheckedExample{}, err
	}
	defer cleanup()

	opts := linter.CheckOptions{Filename: ex.ExampleFilename()}

	bad, err := l.Check(ctx, ex.Bad, opts)
	if err != nil {
		return CheckedExample{}, fmt.Errorf("lint bad: %w", err)
	}

	good, err := l.Check(ctx, ex.Good, opts)
	if err != nil {
		return CheckedExample{}, fmt.Errorf("lint good: %w", err)
	}

	problems := append(behaviorProblems(m.Code, ex, bad, good), exampleLayoutProblems(ex)...)

	if len(problems) > 0 {
		return CheckedExample{}, errors.New(strings.Join(problems, "; "))
	}

	out := CheckedExample{RuleExample: ex}
	if m.Fixability != linter.ApplicabilitySafe && m.Fixability != linter.ApplicabilityUnsafe {
		return out, nil
	}

	res, err := l.Fix(ctx, ex.Bad, linter.FixOptions{CheckOptions: opts, UnsafeFixes: true})
	if err != nil {
		return CheckedExample{}, fmt.Errorf("fix bad: %w", err)
	}

	if !res.Changed || res.Source == ex.Bad {
		return out, nil
	}

	out.Fixed = res.Source
	for _, f := range res.Applied {
		if f.Applicability == linter.ApplicabilityUnsafe {
			out.FixUnsafe = true
		}
	}

	return out, nil
}

// exampleLinter builds a linter that selects ex's rules, applies its rule
// options, and resolves against its tables. The cleanup removes the
// temporary configuration and closes the linter and store.
func exampleLinter(code string, ex linter.RuleExample) (*linter.Linter, func(), error) {
	dir, err := os.MkdirTemp("", "rulegen-example-")
	if err != nil {
		return nil, nil, fmt.Errorf("create config dir: %w", err)
	}

	closers := []func(){func() { _ = os.RemoveAll(dir) }}
	cleanup := func() {
		for _, c := range slices.Backward(closers) {
			c()
		}
	}

	cfgPath := filepath.Join(dir, "config.toml")
	if err = os.WriteFile(cfgPath, []byte(exampleConfig(code, ex)), 0o600); err != nil {
		cleanup()

		return nil, nil, fmt.Errorf("write config: %w", err)
	}

	// No user file and a home inside dir, so the machine's own configuration
	// cannot change the generated docs.
	loader, err := bqconfig.NewLoader(cfgPath, bqconfig.WithUserConfig(""), bqconfig.WithHome(dir))
	if err != nil {
		cleanup()

		return nil, nil, fmt.Errorf("load config: %w", err)
	}

	// Examples model the bqlint CLI, which permits CLI-only rules (BQL003).
	opts := []linter.Option{linter.WithCLIOnlyRules(), linter.WithConfigLoader(loader), linter.WithResolve(bqconfig.ResolveModeFalse)}

	if ex.Resolve {
		store, storeErr := exampleStore(ex.Tables)
		if storeErr != nil {
			cleanup()

			return nil, nil, storeErr
		}

		closers = append(closers, func() { _ = store.Close() })
		opts = append(opts, linter.WithResolve(bqconfig.ResolveModeTrue), linter.WithStore(store))
	}

	l, err := linter.New(opts...)
	if err != nil {
		cleanup()

		return nil, nil, fmt.Errorf("create linter: %w", err)
	}

	closers = append(closers, func() { _ = l.Close() })

	return l, cleanup, nil
}

// exampleConfig selects ex's rules and appends its rule option tables.
func exampleConfig(code string, ex linter.RuleExample) string {
	sel := ex.Select
	if len(sel) == 0 {
		sel = []string{code}
	}

	quoted := make([]string, len(sel))
	for i, s := range sel {
		quoted[i] = strconv.Quote(s)
	}

	var b strings.Builder
	fmt.Fprintf(&b, "[lint]\nselect = [%s]\n", strings.Join(quoted, ", "))

	if ex.Config != "" {
		b.WriteString("\n" + ex.Config + "\n")
	}

	return b.String()
}

func exampleStore(tables []*catalog.TableMeta) (*catalog.Store, error) {
	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = linter.ExampleProject
	opts.DefaultDataset = linter.ExampleDataset
	opts.SchemaDirs = nil
	opts.BigQueryAPIEnabled = false
	opts.CacheDir = ""

	store, err := catalog.NewStore(opts)
	if err != nil {
		return nil, fmt.Errorf("create catalog: %w", err)
	}

	for _, t := range tables {
		store.PutTable(t)
	}

	return store, nil
}

// behaviorProblems lists how the rule's findings on bad and good differ
// from what the example documents.
func behaviorProblems(code string, ex linter.RuleExample, bad, good []linter.Diagnostic) []string {
	var problems []string
	switch n := countCode(bad, "syntax"); {
	case ex.BadSyntaxError && n == 0:
		problems = append(problems, "bad parses, but bad_syntax_error is set")
	case !ex.BadSyntaxError && n > 0:
		problems = append(problems, "bad has syntax errors: "+messages(bad, "syntax"))
	}

	if n := countCode(good, "syntax"); n > 0 {
		problems = append(problems, "good has syntax errors: "+messages(good, "syntax"))
	}

	if countCode(bad, code) == 0 {
		problems = append(problems, "the rule does not report bad")
	}

	if n := countCode(good, code); n > 0 {
		problems = append(problems, "the rule reports good: "+messages(good, code))
	}

	return problems
}

// exampleLayoutProblems requires both sides to be bqfmt output unless they
// are marked otherwise. Bad that does not parse cannot be formatted, so it
// needs no marker. Templates are exempt, as BQL003 exempts them: bqfmt's
// Jinja layout is not stable enough to document.
func exampleLayoutProblems(ex linter.RuleExample) []string {
	if strings.HasSuffix(ex.ExampleFilename(), ".j2") {
		return nil
	}

	var problems []string
	if !ex.BadSyntaxError {
		problems = append(problems, layoutProblems("bad", ex.Bad, ex.BadUnformatted)...)
	}

	return append(problems, layoutProblems("good", ex.Good, ex.GoodUnformatted)...)
}

// layoutProblems requires sql to be bqfmt's output, or, when unformatted is
// set, to differ from it, so the marker cannot outlive its reason.
func layoutProblems(side, sql string, unformatted bool) []string {
	formatted, err := bqfmt(sql)
	if err != nil {
		if unformatted {
			// bqfmt cannot format SQL like ST12's `;;` at all.
			return nil
		}

		return []string{fmt.Sprintf("bqfmt cannot format %s: %v", side, err)}
	}

	switch {
	case unformatted && formatted == sql:
		return []string{fmt.Sprintf("%s is bqfmt output, so drop %s_unformatted", side, side)}
	case !unformatted && formatted != sql:
		return []string{fmt.Sprintf("%s is not bqfmt output; bqfmt writes:\n%s", side, formatted)}
	default:
		return nil
	}
}

var (
	bqfmtParserOnce sync.Once
	bqfmtParser     *googlesql.ParserOptions
	errBqfmtParser  error
)

// bqfmt formats sql with bqfmt's default options, the way BQL003 does: under
// the WASM lock, with parser options that hold no arena.
func bqfmt(sql string) (string, error) {
	bqfmtParserOnce.Do(func() {
		bqfmtParser, errBqfmtParser = wasm.NewParserOptions()
	})

	if errBqfmtParser != nil {
		return "", errBqfmtParser
	}

	out, err := wasm.WithLockErr(func() (string, error) {
		return formatter.NewBigQueryFormatter(formatter.WithParserOptions(bqfmtParser)).Format(sql)
	})
	if err != nil {
		return "", fmt.Errorf("format: %w", err)
	}

	return out, nil
}

func countCode(diags []linter.Diagnostic, code string) int {
	n := 0
	for _, d := range diags {
		if d.Code == code {
			n++
		}
	}

	return n
}

func messages(diags []linter.Diagnostic, code string) string {
	var out []string
	for _, d := range diags {
		if d.Code == code {
			out = append(out, strconv.Quote(d.Message))
		}
	}

	return strings.Join(out, ", ")
}
