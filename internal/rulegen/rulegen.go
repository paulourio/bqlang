// Package rulegen renders the bqlint rule reference documentation and the
// [lint] JSON Schema from the canonical rule registry (linter.Rules) and the
// bqconfig option schemas. Rendering is pure; Generate, Write, and Stale are
// the only functions that touch the file system.
package rulegen

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/linter"
)

// Output locations, relative to the repository root, in slash form.
const (
	RulesDocDir = "docs/rules"
	SchemaPath  = "docs/schemas/bqlang-lint.schema.json"

	optionSourceDir = "bqconfig"
	indexName       = "README.md"
	familyBQN       = "BQN"
)

// GenerateCommand is the command that refreshes every generated artifact.
const GenerateCommand = "go generate ./linter/..."

// Files maps a slash-separated path relative to the repository root to the
// generated file content.
type Files map[string][]byte

// Input is everything the renderers read: the registry rules, the option
// schemas of their [lint.rules.<rule>] tables, and the rule docs whose
// examples were linted.
type Input struct {
	Rules   []linter.RuleMeta
	Options OptionCatalog
	// Docs maps a rule code to its checked documentation. A rule without an
	// entry gets a page without rationale and examples.
	Docs map[string]RuleDocPage
}

// Generate loads the canonical inputs from the repository at root, lints the
// documented rule examples, and renders every artifact.
func Generate(root string) (Files, error) {
	sources, err := readOptionSources(root)
	if err != nil {
		return nil, err
	}

	opts, err := ParseOptionCatalog(sources)
	if err != nil {
		return nil, err
	}

	rules := linter.Rules()

	docs, err := checkRuleDocs(context.Background(), rules)
	if err != nil {
		return nil, err
	}

	return Render(Input{Rules: rules, Options: opts, Docs: docs})
}

// readOptionSources reads the non-test Go files of package bqconfig.
func readOptionSources(root string) (map[string][]byte, error) {
	dir := filepath.Join(root, optionSourceDir)

	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("rulegen: list option schema sources: %w", err)
	}

	out := make(map[string][]byte, len(entries))
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}

		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return nil, fmt.Errorf("rulegen: read option schema source: %w", err)
		}

		out[name] = data
	}

	return out, nil
}

// Render produces every generated artifact from in.
func Render(in Input) (Files, error) {
	if err := validateInput(in); err != nil {
		return nil, err
	}

	keys, err := lintKeys()
	if err != nil {
		return nil, err
	}

	files := make(Files, len(in.Rules)+2)
	files[path.Join(RulesDocDir, indexName)] = renderIndex(in.Rules)

	for _, m := range in.Rules {
		doc, hasDoc := in.Docs[m.Code]
		files[rulePagePath(m.Code)] = renderRulePage(m, in.Options[m.Code], in.Options[familyBQN], doc, hasDoc)
	}

	schema, err := renderLintSchema(in, keys)
	if err != nil {
		return nil, err
	}

	files[SchemaPath] = schema

	return files, nil
}

// Write stores files under root and deletes generated pages in RulesDocDir
// that files no longer contains, so a removed rule cannot leave a page behind.
func Write(root string, files Files) error {
	stale, err := orphanedPages(root, files)
	if err != nil {
		return err
	}

	for _, rel := range stale {
		if err := os.Remove(filepath.Join(root, filepath.FromSlash(rel))); err != nil {
			return fmt.Errorf("rulegen: remove %s: %w", rel, err)
		}
	}

	for _, rel := range sortedPaths(files) {
		dst := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
			return fmt.Errorf("rulegen: create directory for %s: %w", rel, err)
		}

		if err := os.WriteFile(dst, files[rel], 0o644); err != nil { //nolint:gosec // G306: umask-respecting permissions for generated docs and schema
			return fmt.Errorf("rulegen: write %s: %w", rel, err)
		}
	}

	return nil
}

// Stale lists the paths whose content under root differs from files, plus
// pages in RulesDocDir that files does not contain. An empty result means the
// checked-in artifacts are current.
func Stale(root string, files Files) ([]string, error) {
	var out []string

	for _, rel := range sortedPaths(files) {
		got, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
		switch {
		case errors.Is(err, fs.ErrNotExist):
			out = append(out, rel+" (missing)")
		case err != nil:
			return nil, fmt.Errorf("rulegen: read %s: %w", rel, err)
		case !bytes.Equal(got, files[rel]):
			out = append(out, rel+" (differs)")
		}
	}

	orphans, err := orphanedPages(root, files)
	if err != nil {
		return nil, err
	}

	for _, rel := range orphans {
		out = append(out, rel+" (not generated)")
	}

	return out, nil
}

func orphanedPages(root string, files Files) ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(root, filepath.FromSlash(RulesDocDir)))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}

	if err != nil {
		return nil, fmt.Errorf("rulegen: list %s: %w", RulesDocDir, err)
	}

	var out []string
	for _, e := range entries {
		rel := path.Join(RulesDocDir, e.Name())
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".md") && files[rel] == nil {
			out = append(out, rel)
		}
	}

	return out, nil
}

func sortedPaths(files Files) []string {
	out := make([]string, 0, len(files))
	for rel := range files {
		out = append(out, rel)
	}

	slices.Sort(out)

	return out
}

func rulePagePath(code string) string {
	return path.Join(RulesDocDir, strings.ToLower(code)+".md")
}

// validateInput rejects registry/option drift: every registry rule needs a
// bqconfig option entry, and every option entry must name a registry rule or
// the BQN family table.
func validateInput(in Input) error {
	if len(in.Rules) == 0 {
		return errors.New("rulegen: empty rule registry")
	}

	codes := make(map[string]bool, len(in.Rules))
	for _, m := range in.Rules {
		codes[m.Code] = true
		if _, ok := in.Options[m.Code]; !ok {
			return fmt.Errorf("rulegen: rule %s has no bqconfig option schema entry", m.Code)
		}
	}

	for key := range in.Options {
		if !codes[key] && key != familyBQN {
			return fmt.Errorf("rulegen: bqconfig option schema %s names no registry rule", key)
		}
	}

	return nil
}

// selectorSpellings lists every selector that names rule m: code, slug, and
// legacy aliases.
func selectorSpellings(m linter.RuleMeta) []string {
	out := []string{m.Code}
	if m.Slug != "" {
		out = append(out, m.Slug)
	}

	return append(out, m.Aliases...)
}

// rulePrefixes lists the domain prefixes in registry order.
func rulePrefixes(rules []linter.RuleMeta) []string {
	var out []string
	for _, m := range rules {
		if p := bqconfig.RulePrefix(m.Code); p != "" && !slices.Contains(out, p) {
			out = append(out, p)
		}
	}

	return out
}
