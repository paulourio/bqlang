package bqconfig

import (
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
)

// Problem is one problem CheckFile found in a configuration file.
type Problem struct {
	Message string
	// Key is the dotted key path the problem is about, "" when it concerns
	// the whole file.
	Key string
	// Line and Column are 1-based. A key's problem sits at the first
	// occurrence of the key, or of its nearest enclosing table.
	Line, Column int
	// Warning marks a problem the loader accepts with a warning, such as a
	// [ui] table in a folder file; the others make the loader refuse the
	// file.
	Warning bool
}

// CheckFile runs the strict decode of one configuration file, without
// following extends, and reports each problem with its position: syntax
// errors, unknown keys, invalid values and unset paths, and a [ui] table in
// a folder file. path decides how the file is read (a folder file or not,
// what relative globs resolve against); the file is not read from disk. A
// file the loader accepts has no problems other than warnings.
func CheckFile(path string, data []byte) []Problem {
	if len(data) > MaxFileBytes {
		return []Problem{{Message: fmt.Sprintf("the file is larger than the %d-byte limit", MaxFileBytes), Line: 1, Column: 1}}
	}

	abs, err := filepath.Abs(path)
	if err != nil {
		abs = path
	}

	var doc map[string]any

	if _, err := toml.Decode(string(data), &doc); err != nil {
		return []Problem{syntaxProblem(err, string(data))}
	}

	keys := keyPositions(string(data))
	c := checker{path: abs, keys: keys}

	if filepath.Base(abs) == FileName {
		c.checkTop(doc)
	}

	if !c.hasErrors() {
		if _, err := parseAnyFile(abs, data); err != nil {
			c.add(c.problem(err, ""))
		}
	}

	slices.SortStableFunc(c.problems, func(a, b Problem) int {
		if a.Line != b.Line {
			return a.Line - b.Line
		}

		return a.Column - b.Column
	})

	return c.problems
}

// syntaxProblem places a parse error at the byte it names; the decoder's own
// line counts an error at a line's end on the next line.
func syntaxProblem(err error, src string) Problem {
	var pe toml.ParseError
	if !errors.As(err, &pe) {
		return Problem{Message: err.Error(), Line: 1, Column: 1}
	}

	p := Problem{Message: pe.Message, Key: pe.LastKey, Line: max(pe.Position.Line, 1), Column: max(pe.Position.Col, 1)}
	if start := pe.Position.Start; start > 0 && start < len(src) {
		pos := newKeyScanner(src).pos(start)
		p.Line, p.Column = pos.line, pos.col
	}

	return p
}

type checker struct {
	path     string
	keys     map[string]keyPos
	problems []Problem
}

func (c *checker) add(p Problem) { c.problems = append(c.problems, p) }

func (c *checker) hasErrors() bool {
	return slices.ContainsFunc(c.problems, func(p Problem) bool { return !p.Warning })
}

// legacyKeyError is the error the decoder gives for a .bqfmt.toml key in a
// config.toml file.
func legacyKeyError(cfgPath, key string) error {
	var raw rawFile

	prim := &toml.Primitive{}

	switch key {
	case "lsp":
		raw.LSP = prim
	case "styles":
		raw.Styles = prim
	case "default_style":
		raw.DefaultStyle = prim
	case "options":
		raw.Options = prim
	case "print_options":
		raw.PrintOptions = prim
	}

	return rejectLegacyKeys(cfgPath, &raw)
}

// sections are the tables whose keys are settings of their own.
var sections = []string{"format", "lint", "cost"}

func (c *checker) checkTop(doc map[string]any) {
	for _, k := range slices.Sorted(maps.Keys(doc)) {
		v := doc[k]

		switch {
		case k == "unset":
			c.checkUnset(v)
		case k == "ui":
			if IsFolderConfigPath(c.path) {
				c.add(c.at(k, "[ui] applies only in your user file; it is ignored in a folder file", true))
			}
		case slices.Contains(legacyOnlyKeys, k):
			c.add(c.problem(legacyKeyError(c.path, k), k))
		case slices.Contains(sections, k):
			c.checkSection(k, v)
		case k == "labels":
			c.checkLabels(v)
		case k == "billing_labels":
			c.checkBillingLabels(v)
		default:
			if _, ok := SettingFor(k); ok {
				c.checkValue(k, v)
			} else {
				c.add(c.at(k, fmt.Sprintf("unknown option %q", k), false))
			}
		}
	}
}

func (c *checker) checkSection(section string, v any) {
	table, ok := v.(map[string]any)
	if !ok {
		c.checkValue(section, v) // the decoder names the type error

		return
	}

	for _, k := range slices.Sorted(maps.Keys(table)) {
		path := section + "." + k
		if _, ok := SettingFor(path); ok {
			c.checkValue(path, table[k])
		} else {
			c.add(c.at(path, fmt.Sprintf("unknown option %q", path), false))
		}
	}
}

func (c *checker) checkValue(path string, v any) {
	c.checkValueAt(path, v, path)
}

// checkValueAt validates v for setting and places a problem at key, which
// may name an entry inside the setting.
func (c *checker) checkValueAt(setting string, v any, key string) {
	if err := validateSetting(c.path, setting, v); err != nil {
		c.add(c.problem(err, key))
	}
}

// checkLabels validates each label alone, so its problem sits at its key.
func (c *checker) checkLabels(v any) {
	m, ok := v.(map[string]any)
	if !ok {
		c.checkValue("labels", v)

		return
	}

	for _, k := range slices.Sorted(maps.Keys(m)) {
		c.checkValueAt("labels", map[string]any{k: m[k]}, "labels."+k)
	}
}

func (c *checker) checkBillingLabels(v any) {
	m, ok := v.(map[string]any)
	if !ok {
		c.checkValue("billing_labels", v)

		return
	}

	for _, project := range slices.Sorted(maps.Keys(m)) {
		labels, ok := m[project].(map[string]any)
		if !ok {
			c.checkValueAt("billing_labels", map[string]any{project: m[project]}, "billing_labels."+project)

			continue
		}

		for _, k := range slices.Sorted(maps.Keys(labels)) {
			value := map[string]any{project: map[string]any{k: labels[k]}}
			c.checkValueAt("billing_labels", value, "billing_labels."+project+"."+k)
		}
	}
}

// checkUnset validates each entry, placed at its own line when the entry's
// text can be found after the unset key.
func (c *checker) checkUnset(v any) {
	list, ok := v.([]any)
	if !ok {
		c.checkValue("unset", v)

		return
	}

	for _, e := range list {
		entry, ok := e.(string)
		if !ok {
			c.checkValue("unset", list)

			return
		}

		p, err := parseSettingPath(entry)
		if err == nil {
			err = validateUnsetPath(p)
		}

		if err != nil {
			prob := c.at("unset", fmt.Sprintf("unset %q: %v", entry, err), false)
			if pos, ok := c.keys[unsetEntryKey(entry)]; ok {
				prob.Line, prob.Column = pos.line, pos.col
			}

			c.add(prob)
		}
	}
}

// at builds a problem placed at key, or at its nearest enclosing table.
func (c *checker) at(key, msg string, warning bool) Problem {
	pos := c.locate(key)

	return Problem{Message: msg, Key: key, Line: pos.line, Column: pos.col, Warning: warning}
}

// problem turns a decoder error about key into a problem. The key the
// message names, such as an unknown option inside [lint.rules.AL01], is a
// better place than key.
func (c *checker) problem(err error, key string) Problem {
	msg, decoderKey := problemText(err, c.path)

	if named := unknownOptionRe.FindStringSubmatch(msg); named != nil {
		decoderKey = named[1]
	}

	if decoderKey != "" && (key == "" || strings.HasPrefix(decoderKey, key)) {
		key = decoderKey
	}

	return c.at(key, msg, false)
}

var unknownOptionRe = regexp.MustCompile(`^unknown option "([^"]+)"`)

func (c *checker) locate(key string) keyPos {
	for k := key; k != ""; {
		if pos, ok := c.keys[k]; ok {
			return pos
		}

		i := strings.LastIndexByte(k, '.')
		if i < 0 {
			break
		}

		k = k[:i]
	}

	return keyPos{line: 1, col: 1}
}
