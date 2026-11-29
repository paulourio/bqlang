package linter

import (
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"strings"
	"sync"

	"github.com/BurntSushi/toml"

	"github.com/paulourio/bqlang/catalog"
)

// ruleDocFS holds one ruledocs/<CODE>.toml file per documented rule. The
// files are the single source of the rationale and examples that the
// generated rule reference (docs/rules) and bqpls.explainRule show.
//
//go:embed ruledocs/*.toml
var ruleDocFS embed.FS

const ruleDocDir = "ruledocs"

// RuleDoc is the long-form documentation of one rule: why it exists and
// examples of SQL it reports and SQL it accepts.
type RuleDoc struct {
	// Rationale explains why the reported pattern is a problem. Markdown.
	Rationale string
	// Examples pair SQL the rule reports with SQL it accepts.
	Examples []RuleExample
}

// RuleExample is one documented example. internal/rulegen lints Bad and
// Good when it renders the docs and fails unless the rule reports Bad and
// accepts Good, so an example cannot drift from the rule's behavior.
type RuleExample struct {
	// Title optionally names what the example shows.
	Title string
	// Bad is SQL the rule reports.
	Bad string
	// BadSyntaxError marks Bad as SQL that does not parse as GoogleSQL, as
	// legacy SQL does not. Without it, Bad must parse.
	BadSyntaxError bool
	// Good is SQL the rule accepts, usually Bad rewritten.
	Good string
	// BadUnformatted and GoodUnformatted mark SQL kept out of bqfmt's
	// layout because bqfmt would rewrite the very pattern the example
	// shows, such as AL01's implicit alias. Every other example is exactly
	// bqfmt's output.
	BadUnformatted  bool
	GoodUnformatted bool
	// Filename is the file name the example is linted under, such as
	// "model.sql.j2" for a Jinja template. Empty means "example.sql".
	Filename string
	// Select lists the rules selected while linting the example. Empty
	// means the documented rule alone. Meta rules about suppressions need
	// the suppressed rule selected too.
	Select []string
	// Config is TOML for [lint.rules.<CODE>] tables, applied while linting
	// and shown with the example.
	Config string
	// Resolve lints with catalog resolution against Tables.
	Resolve bool
	// Tables is the catalog the example resolves against, in the default
	// project "proj" and dataset "ds".
	Tables []*catalog.TableMeta
}

// ExampleFilename returns the file name ex is linted under.
func (ex RuleExample) ExampleFilename() string {
	if ex.Filename != "" {
		return ex.Filename
	}

	return "example.sql"
}

// Example catalogs live in this project and dataset, matching the defaults
// the example runner configures.
const (
	ExampleProject = "proj"
	ExampleDataset = "ds"
)

type ruleDocFile struct {
	Rationale string            `toml:"rationale"`
	Examples  []ruleExampleFile `toml:"examples"`
}

type ruleExampleFile struct {
	Title     string             `toml:"title"`
	Bad       string             `toml:"bad"`
	BadSyntax bool               `toml:"bad_syntax_error"`
	Good      string             `toml:"good"`
	BadUnfmt  bool               `toml:"bad_unformatted"`
	GoodUnfmt bool               `toml:"good_unformatted"`
	Filename  string             `toml:"filename"`
	Select    []string           `toml:"select"`
	Config    string             `toml:"config"`
	Resolve   bool               `toml:"resolve"`
	Tables    []ruleExampleTable `toml:"tables"`
}

// ruleExampleTable is a table given as BigQuery REST JSON: either a Table
// object or a bare `bq show --schema` field array.
type ruleExampleTable struct {
	Name string `toml:"name"`
	JSON string `toml:"json"`
}

var loadRuleDocs = sync.OnceValues(func() (map[string]RuleDoc, error) {
	return parseRuleDocs(ruleDocFS)
})

// RuleDocs returns the documentation of every documented rule, keyed by
// rule code. The error lists every malformed file.
func RuleDocs() (map[string]RuleDoc, error) {
	docs, err := loadRuleDocs()
	if err != nil {
		return nil, err
	}

	out := make(map[string]RuleDoc, len(docs))
	for code, d := range docs {
		out[code] = d.clone()
	}

	return out, nil
}

// LookupRuleDoc returns the documentation of the rule with the given code.
func LookupRuleDoc(code string) (RuleDoc, bool) {
	docs, err := loadRuleDocs()
	if err != nil {
		return RuleDoc{}, false
	}

	d, ok := docs[code]

	return d.clone(), ok
}

func (d RuleDoc) clone() RuleDoc {
	out := RuleDoc{Rationale: d.Rationale, Examples: make([]RuleExample, len(d.Examples))}
	for i, ex := range d.Examples {
		ex.Select = slices.Clone(ex.Select)
		tables := make([]*catalog.TableMeta, len(ex.Tables))
		for j, t := range ex.Tables {
			tables[j] = t.Clone()
		}

		ex.Tables = tables
		out.Examples[i] = ex
	}

	return out
}

func parseRuleDocs(fsys fs.FS) (map[string]RuleDoc, error) {
	names, err := fs.Glob(fsys, ruleDocDir+"/*.toml")
	if err != nil {
		return nil, fmt.Errorf("linter: list rule docs: %w", err)
	}

	out := make(map[string]RuleDoc, len(names))

	var errs []error
	for _, name := range names {
		code := strings.TrimSuffix(path.Base(name), ".toml")

		doc, err := parseRuleDoc(fsys, name, code)
		if err != nil {
			errs = append(errs, err)

			continue
		}

		out[code] = doc
	}

	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}

	return out, nil
}

func parseRuleDoc(fsys fs.FS, name, code string) (RuleDoc, error) {
	if _, ok := LookupRule(code); !ok {
		return RuleDoc{}, fmt.Errorf("linter: %s: no registered rule %q", name, code)
	}

	data, err := fs.ReadFile(fsys, name)
	if err != nil {
		return RuleDoc{}, fmt.Errorf("linter: read %s: %w", name, err)
	}

	var f ruleDocFile

	md, err := toml.Decode(string(data), &f)
	if err != nil {
		return RuleDoc{}, fmt.Errorf("linter: decode %s: %w", name, err)
	}

	if undecoded := md.Undecoded(); len(undecoded) > 0 {
		return RuleDoc{}, fmt.Errorf("linter: %s: unknown keys %v", name, undecoded)
	}

	if strings.TrimSpace(f.Rationale) == "" {
		return RuleDoc{}, fmt.Errorf("linter: %s: missing rationale", name)
	}

	if len(f.Examples) == 0 {
		return RuleDoc{}, fmt.Errorf("linter: %s: no examples", name)
	}

	doc := RuleDoc{Rationale: strings.TrimSpace(f.Rationale), Examples: make([]RuleExample, 0, len(f.Examples))}
	for i, raw := range f.Examples {
		ex, err := raw.toExample()
		if err != nil {
			return RuleDoc{}, fmt.Errorf("linter: %s: example %d: %w", name, i+1, err)
		}

		doc.Examples = append(doc.Examples, ex)
	}

	return doc, nil
}

func (raw ruleExampleFile) toExample() (RuleExample, error) {
	ex := RuleExample{
		Title:           strings.TrimSpace(raw.Title),
		Bad:             trimExampleSQL(raw.Bad),
		BadSyntaxError:  raw.BadSyntax,
		Good:            trimExampleSQL(raw.Good),
		BadUnformatted:  raw.BadUnfmt,
		GoodUnformatted: raw.GoodUnfmt,
		Filename:        raw.Filename,
		Select:          raw.Select,
		Config:          strings.TrimSpace(raw.Config),
		Resolve:         raw.Resolve,
	}

	if ex.Bad == "" || ex.Good == "" {
		return RuleExample{}, errors.New("bad and good are both required")
	}

	if len(raw.Tables) > 0 && !raw.Resolve {
		return RuleExample{}, errors.New("tables need resolve = true")
	}

	for _, t := range raw.Tables {
		meta, err := t.decode()
		if err != nil {
			return RuleExample{}, err
		}

		ex.Tables = append(ex.Tables, meta)
	}

	return ex, nil
}

func (t ruleExampleTable) decode() (*catalog.TableMeta, error) {
	parts := strings.Split(t.Name, ".")
	if len(parts) != 3 || slices.Contains(parts, "") {
		return nil, fmt.Errorf("table name %q must be project.dataset.table", t.Name)
	}

	ref := catalog.TableRef{Project: parts[0], Dataset: parts[1], Table: parts[2]}

	meta, err := catalog.DecodeTableJSON([]byte(t.JSON), ref)
	if err != nil {
		return nil, fmt.Errorf("table %s: %w", t.Name, err)
	}

	return meta, nil
}

// trimExampleSQL drops the blank lines TOML multi-line strings leave around
// the SQL and keeps one trailing newline.
func trimExampleSQL(s string) string {
	s = strings.Trim(s, "\n")
	if strings.TrimSpace(s) == "" {
		return ""
	}

	return s + "\n"
}
