package lintcli

import (
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/paulourio/bqlang/linter"
)

// sqlfluffConfig is a SQLFluff configuration flattened to INI form: section
// name ("sqlfluff", "sqlfluff:rules", "sqlfluff:rules:aliasing.length") to
// lower-cased key to raw string value.
type sqlfluffConfig map[string]map[string]string

// merge overlays later on c, key by key, mirroring SQLFluff's rule that later
// config files override earlier ones.
func (c sqlfluffConfig) merge(later sqlfluffConfig) sqlfluffConfig {
	out := make(sqlfluffConfig, len(c)+len(later))
	for _, src := range []sqlfluffConfig{c, later} {
		for sec, kv := range src {
			if out[sec] == nil {
				out[sec] = make(map[string]string, len(kv))
			}

			maps.Copy(out[sec], kv)
		}
	}

	return out
}

// parseSQLFluffINI parses a .sqlfluff / setup.cfg / tox.ini file with Python
// configparser semantics: [section] headers, "key = value" or "key: value"
// pairs split at the first delimiter, case-insensitive keys, full-line "#"
// and ";" comments, and indented continuation lines.
func parseSQLFluffINI(src string) (sqlfluffConfig, error) {
	p := iniParser{cfg: make(sqlfluffConfig)}
	for i, raw := range strings.Split(strings.ReplaceAll(src, "\r\n", "\n"), "\n") {
		if err := p.line(raw); err != nil {
			return nil, fmt.Errorf("line %d: %w", i+1, err)
		}
	}

	return p.cfg, nil
}

type iniParser struct {
	cfg     sqlfluffConfig
	section string
	lastKey string
}

func (p *iniParser) line(raw string) error {
	line := strings.TrimSpace(raw)
	switch {
	case line == "" || line[0] == '#' || line[0] == ';':
		return nil
	case (raw[0] == ' ' || raw[0] == '\t') && p.section != "" && p.lastKey != "":
		p.cfg[p.section][p.lastKey] += "\n" + line

		return nil
	case line[0] == '[':
		if !strings.HasSuffix(line, "]") {
			return fmt.Errorf("malformed section header %q", line)
		}

		p.section, p.lastKey = strings.TrimSpace(line[1:len(line)-1]), ""
		if p.cfg[p.section] == nil {
			p.cfg[p.section] = make(map[string]string)
		}

		return nil
	case p.section == "":
		return fmt.Errorf("key outside any section: %q", line)
	}

	cut := strings.IndexAny(line, "=:")
	if cut <= 0 {
		return fmt.Errorf("expected key = value, got %q", line)
	}

	p.lastKey = strings.ToLower(strings.TrimSpace(line[:cut]))
	p.cfg[p.section][p.lastKey] = strings.TrimSpace(line[cut+1:])

	return nil
}

// parseSQLFluffPyproject extracts [tool.sqlfluff] from a pyproject.toml.
// [tool.sqlfluff.core] maps to [sqlfluff]; nested tables map to their
// colon-joined INI section, except below "rules", where the dotted rule name
// is preserved ([tool.sqlfluff.rules.aliasing.length] ->
// [sqlfluff:rules:aliasing.length]). ok is false without a tool.sqlfluff table.
func parseSQLFluffPyproject(src string) (cfg sqlfluffConfig, ok bool, err error) {
	var doc struct {
		Tool map[string]any `toml:"tool"`
	}

	if _, err = toml.Decode(src, &doc); err != nil {
		return nil, false, err
	}

	root, isTable := doc.Tool["sqlfluff"].(map[string]any)
	if !isTable {
		return nil, false, nil
	}

	cfg = make(sqlfluffConfig)
	var walk func(section string, inRules bool, ruleName string, tbl map[string]any)
	walk = func(section string, inRules bool, ruleName string, tbl map[string]any) {
		for _, key := range slices.Sorted(maps.Keys(tbl)) {
			if sub, nested := tbl[key].(map[string]any); nested {
				switch {
				case section == "sqlfluff" && key == "core":
					walk("sqlfluff", false, "", sub)
				case inRules:
					name := strings.TrimPrefix(ruleName+"."+key, ".")
					walk("sqlfluff:rules:"+name, true, name, sub)
				default:
					walk(section+":"+key, section == "sqlfluff" && key == "rules", "", sub)
				}

				continue
			}

			if cfg[section] == nil {
				cfg[section] = make(map[string]string)
			}

			cfg[section][strings.ToLower(key)] = tomlScalarString(tbl[key])
		}
	}
	walk("sqlfluff", false, "", root)

	return cfg, true, nil
}

func tomlScalarString(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case bool:
		if t {
			return "True"
		}

		return "False"
	case int64:
		return strconv.FormatInt(t, 10)
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	case []any:
		parts := make([]string, 0, len(t))
		for _, e := range t {
			parts = append(parts, tomlScalarString(e))
		}

		return strings.Join(parts, ",")
	default:
		return fmt.Sprint(t)
	}
}

// sqlfluffDisposition classifies a SQLFluff code for bqlint.
type sqlfluffDisposition uint8

const (
	dispIncluded  sqlfluffDisposition = iota // implemented by a bqlint rule with the same code
	dispDelegated                            // enforced by bqfmt
	dispExcluded                             // not applicable to BigQuery
)

func classifySQLFluffCode(code string) sqlfluffDisposition {
	switch {
	case strings.HasPrefix(code, "LT"), strings.HasPrefix(code, "CP"),
		code == "CV03", code == "CV06", code == "CV10":
		return dispDelegated
	default:
		if _, ok := linter.LookupRule(code); ok {
			return dispIncluded
		}

		return dispExcluded
	}
}

// sqlfluffRefIndex resolves SQLFluff rule references (code, dotted name,
// legacy alias, category group, or glob) to SQLFluff codes.
type sqlfluffRefIndex struct {
	byKey map[string]string   // lower-cased code/name/alias -> code
	group map[string][]string // category ("aliasing", "layout") -> codes
	codes []string
}

func newSQLFluffRefIndex() sqlfluffRefIndex {
	idx := sqlfluffRefIndex{byKey: make(map[string]string), group: make(map[string][]string)}
	for _, r := range sqlfluffRuleCatalog {
		idx.codes = append(idx.codes, r.code)
		idx.byKey[strings.ToLower(r.code)] = r.code
		idx.byKey[r.name] = r.code
		for _, a := range r.aliases {
			idx.byKey[strings.ToLower(a)] = r.code
		}

		cat, _, _ := strings.Cut(r.name, ".")
		idx.group[cat] = append(idx.group[cat], r.code)
	}

	return idx
}

// resolve returns the codes ref selects; all is true for "all" / "core".
func (idx sqlfluffRefIndex) resolve(ref string) (codes []string, all, ok bool) {
	key := strings.ToLower(strings.TrimSpace(ref))
	switch {
	case key == "all" || key == "core":
		return nil, true, true
	case idx.byKey[key] != "":
		return []string{idx.byKey[key]}, false, true
	case idx.group[key] != nil:
		return idx.group[key], false, true
	case strings.ContainsAny(key, "*?["):
		for _, c := range idx.codes {
			if m, err := path.Match(key, strings.ToLower(c)); err == nil && m {
				codes = append(codes, c)
			}
		}

		return codes, false, len(codes) > 0
	default:
		return nil, false, false
	}
}

func splitSQLFluffList(raw string) []string {
	return strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == '\n' || r == ' ' || r == '\t'
	})
}

func isSQLFluffNone(raw string) bool {
	return raw == "" || strings.EqualFold(raw, "none")
}

// lintMigration is the translated bqlint [lint] configuration plus the notes
// rendered as TOML comments and the warnings reported on stderr.
type lintMigration struct {
	ExtendSelect []string
	Ignore       []string
	Severity     map[string]string
	RuleOptions  map[string]map[string]any // bqlint code -> option -> typed value
	Notes        []string
	Warnings     []string
}

type sqlfluffTranslator struct {
	idx       sqlfluffRefIndex
	m         lintMigration
	delegated map[string]bool
	excluded  map[string]bool
	explicit  bool            // [sqlfluff] rules names specific rules
	disabled  map[string]bool // codes listed in exclude_rules
}

// translateSQLFluff maps a SQLFluff configuration onto bqlint [lint]
// settings. bqlint's own BigQuery-native defaults are left untouched: rule
// selection only adjusts the SQLFluff-compatible rules, so an explicit
// SQLFluff "rules" list becomes extend_select for opt-in rules it names plus
// ignore for default-on rules it omits.
func translateSQLFluff(cfg sqlfluffConfig) lintMigration {
	t := &sqlfluffTranslator{
		idx:       newSQLFluffRefIndex(),
		delegated: make(map[string]bool),
		excluded:  make(map[string]bool),
		disabled:  make(map[string]bool),
		m: lintMigration{
			Severity:    make(map[string]string),
			RuleOptions: make(map[string]map[string]any),
		},
	}

	t.translateCore(cfg["sqlfluff"])
	t.translateShared(cfg["sqlfluff:rules"])

	for _, sec := range slices.Sorted(maps.Keys(cfg)) {
		switch {
		case sec == "sqlfluff" || sec == "sqlfluff:rules":
		case strings.HasPrefix(sec, "sqlfluff:rules:"):
			t.translateRuleSection(strings.TrimPrefix(sec, "sqlfluff:rules:"), cfg[sec])
		case strings.HasPrefix(sec, "sqlfluff:layout"), strings.HasPrefix(sec, "sqlfluff:indentation"):
			t.note(fmt.Sprintf("[%s] is owned by bqfmt formatting options, not bqlint.", sec))
		case strings.HasPrefix(sec, "sqlfluff:templater"):
			t.note(fmt.Sprintf("[%s] has no equivalent: bqlint projects Jinja templates syntactically without rendering them.", sec))
		case strings.HasPrefix(sec, "sqlfluff"):
			t.warn(fmt.Sprintf("ignoring section [%s]: no bqlint equivalent", sec))
		}
	}

	if !t.explicit {
		t.enableConfiguredOptIns()
	}

	t.pinDivergentDefaults()

	if len(t.delegated) > 0 {
		t.note("Layout, capitalisation, and quoting rules are enforced by bqfmt, not bqlint: " +
			strings.Join(slices.Sorted(maps.Keys(t.delegated)), ", ") + ".")
	}

	if len(t.excluded) > 0 {
		t.note("Not applicable to BigQuery and dropped: " + strings.Join(slices.Sorted(maps.Keys(t.excluded)), ", ") + ".")
	}

	slices.Sort(t.m.ExtendSelect)
	slices.Sort(t.m.Ignore)

	return t.m
}

func (t *sqlfluffTranslator) note(s string) { t.m.Notes = append(t.m.Notes, s) }
func (t *sqlfluffTranslator) warn(s string) { t.m.Warnings = append(t.m.Warnings, s) }

// resolveList resolves a comma-separated rule reference list for key,
// recording delegated/excluded codes and warning on unknown references.
func (t *sqlfluffTranslator) resolveList(key, raw string) (included []string, all bool) {
	for _, ref := range splitSQLFluffList(raw) {
		codes, isAll, ok := t.idx.resolve(ref)
		if !ok {
			t.warn(fmt.Sprintf("[sqlfluff] %s: unknown rule reference %q", key, ref))

			continue
		}

		all = all || isAll
		for _, c := range codes {
			switch classifySQLFluffCode(c) {
			case dispIncluded:
				if !slices.Contains(included, c) {
					included = append(included, c)
				}
			case dispDelegated:
				t.delegated[c] = true
			case dispExcluded:
				t.excluded[c] = true
			}
		}
	}

	return included, all
}

func (t *sqlfluffTranslator) translateCore(core map[string]string) {
	for _, key := range slices.Sorted(maps.Keys(core)) {
		t.translateCoreKey(key, core[key])
	}

	t.translateSelection(core)
}

// translateCoreKey handles [sqlfluff] keys other than rule selection.
func (t *sqlfluffTranslator) translateCoreKey(key, val string) {
	switch key {
	case "rules", "exclude_rules", "warnings":
		// translateSelection applies these in dependency order.
	case "dialect":
		if !strings.EqualFold(val, "bigquery") {
			t.warn(fmt.Sprintf("[sqlfluff] dialect = %q: bqlint only lints BigQuery GoogleSQL", val))
		}
	case "templater":
		switch strings.ToLower(val) {
		case "raw", "jinja", "placeholder":
			t.note(fmt.Sprintf("templater = %s: bqlint lints Jinja syntactically (use .sql.j2 for templated files).", val))
		default:
			t.warn(fmt.Sprintf("[sqlfluff] templater = %q is not emulated: bqlint projects Jinja syntactically", val))
		}
	default:
		if target, ok := sqlfluffFormatterKeys[key]; ok {
			t.note(fmt.Sprintf("%s = %s is a bqfmt concern (%s).", key, val, target))
		} else {
			t.warn(fmt.Sprintf("ignoring [sqlfluff] %s: no bqlint equivalent", key))
		}
	}
}

// translateSelection applies rules, then exclude_rules, then warnings.
func (t *sqlfluffTranslator) translateSelection(core map[string]string) {
	if raw, ok := core["rules"]; ok && !isSQLFluffNone(raw) {
		selected, all := t.resolveList("rules", raw)
		if !all {
			t.explicit = true
			t.applyExplicitSelection(selected)
		}
	}

	if raw, ok := core["exclude_rules"]; ok && !isSQLFluffNone(raw) {
		excluded, all := t.resolveList("exclude_rules", raw)
		if all {
			t.warn("[sqlfluff] exclude_rules: excluding \"all\" is not translated; use [lint] select instead")
		}

		for _, c := range excluded {
			t.disabled[c] = true
			t.disable(c)
		}
	}

	if raw, ok := core["warnings"]; ok && !isSQLFluffNone(raw) {
		codes, _ := t.resolveList("warnings", raw)
		for _, c := range codes {
			t.m.Severity[c] = "info"
		}
	}
}

// enableConfiguredOptIns handles SQLFluff's implicit "rules = all": SQLFluff
// runs every rule, while bqlint keeps some parity rules opt-in. Rules the
// config explicitly tunes are clearly wanted, so they are enabled; the other
// opt-in parity rules are listed in a note instead of being switched on.
func (t *sqlfluffTranslator) enableConfiguredOptIns() {
	var others []string
	for _, r := range sqlfluffRuleCatalog {
		meta, ok := linter.LookupRule(r.code)
		if !ok || meta.DefaultEnabled || classifySQLFluffCode(r.code) != dispIncluded || t.disabled[r.code] {
			continue
		}

		opts := t.m.RuleOptions[r.code]
		forced, _ := opts["force_enable"].(bool)
		_, hasForce := opts["force_enable"]
		if forced || len(opts) > 1 || (len(opts) == 1 && !hasForce) {
			t.m.ExtendSelect = append(t.m.ExtendSelect, r.code)
		} else {
			others = append(others, r.code)
		}
	}

	if len(others) > 0 {
		t.note("SQLFluff runs all rules by default; these bqlint parity rules are opt-in and stay off: " +
			strings.Join(others, ", ") + ".")
	}
}

// pinDivergentDefaults writes SQLFluff's default for options whose bqlint
// default differs (sqlfluffDivergentDefaults) when the config leaves them
// unset. Rules removed by exclude_rules, or omitted from an explicit rules
// list, are skipped: neither tool runs them.
func (t *sqlfluffTranslator) pinDivergentDefaults() {
	var pinned []string
	for _, code := range slices.Sorted(maps.Keys(sqlfluffDivergentDefaults)) {
		if classifySQLFluffCode(code) != dispIncluded || t.disabled[code] || (t.explicit && !t.enabled(code)) {
			continue
		}

		defaults := sqlfluffDivergentDefaults[code]
		for _, key := range slices.Sorted(maps.Keys(defaults)) {
			if _, set := t.m.RuleOptions[code][key]; set {
				continue
			}

			if t.m.RuleOptions[code] == nil {
				t.m.RuleOptions[code] = make(map[string]any)
			}

			t.m.RuleOptions[code][key] = defaults[key]
			pinned = append(pinned, fmt.Sprintf("%s %s = %q", code, key, defaults[key]))
		}
	}

	if len(pinned) > 0 {
		t.note("Pinned to SQLFluff defaults because bqlint defaults differ: " + strings.Join(pinned, ", ") + ".")
	}
}

// enabled reports whether the migrated selection turns code on.
func (t *sqlfluffTranslator) enabled(code string) bool {
	if slices.Contains(t.m.ExtendSelect, code) {
		return true
	}

	meta, _ := linter.LookupRule(code)

	return meta.DefaultEnabled && !slices.Contains(t.m.Ignore, code)
}

// applyExplicitSelection reproduces "only these SQLFluff rules" on top of
// bqlint DEFAULT without touching BigQuery-native rules.
func (t *sqlfluffTranslator) applyExplicitSelection(selected []string) {
	for _, r := range sqlfluffRuleCatalog {
		if classifySQLFluffCode(r.code) != dispIncluded {
			continue
		}

		meta, _ := linter.LookupRule(r.code)
		switch on := slices.Contains(selected, r.code); {
		case on && !meta.DefaultEnabled:
			t.m.ExtendSelect = append(t.m.ExtendSelect, r.code)
		case !on && meta.DefaultEnabled:
			t.m.Ignore = append(t.m.Ignore, r.code)
		}
	}
}

func (t *sqlfluffTranslator) disable(code string) {
	if i := slices.Index(t.m.ExtendSelect, code); i >= 0 {
		t.m.ExtendSelect = slices.Delete(t.m.ExtendSelect, i, i+1)

		return
	}

	meta, _ := linter.LookupRule(code)
	if meta.DefaultEnabled && !slices.Contains(t.m.Ignore, code) {
		t.m.Ignore = append(t.m.Ignore, code)
	}
}

func (t *sqlfluffTranslator) translateShared(shared map[string]string) {
	for _, key := range slices.Sorted(maps.Keys(shared)) {
		if code, ok := sqlfluffSharedRuleOptions[key]; ok {
			t.setOption(code, key, shared[key], "[sqlfluff:rules]")

			continue
		}

		if target, ok := sqlfluffFormatterKeys[key]; ok {
			t.note(fmt.Sprintf("%s = %s is a bqfmt concern (%s).", key, shared[key], target))

			continue
		}

		t.warn(fmt.Sprintf("ignoring [sqlfluff:rules] %s: no bqlint equivalent", key))
	}
}

func (t *sqlfluffTranslator) translateRuleSection(ref string, kv map[string]string) {
	where := "[sqlfluff:rules:" + ref + "]"
	codes, _, ok := t.idx.resolve(ref)
	if !ok || len(codes) != 1 {
		t.warn(fmt.Sprintf("ignoring %s: unknown rule", where))

		return
	}

	code := codes[0]
	switch classifySQLFluffCode(code) {
	case dispDelegated:
		t.delegated[code] = true

		return
	case dispExcluded:
		t.excluded[code] = true

		return
	case dispIncluded:
	}

	for _, key := range slices.Sorted(maps.Keys(kv)) {
		t.setOption(code, key, kv[key], where)
	}
}

// setOption converts a raw SQLFluff value to the bqlint option type, warning
// when bqlint has no equivalent option or rejects the value.
func (t *sqlfluffTranslator) setOption(code, key, raw, where string) {
	spec, ok := sqlfluffRuleOptions[code][key]
	if !ok {
		t.warn(fmt.Sprintf("ignoring %s %s: bqlint %s has no equivalent option", where, key, code))

		return
	}

	if isSQLFluffNone(raw) {
		return
	}

	val, err := convertSQLFluffValue(spec, raw)
	if err != nil {
		t.warn(fmt.Sprintf("ignoring %s %s = %q: %v", where, key, raw, err))

		return
	}

	if t.m.RuleOptions[code] == nil {
		t.m.RuleOptions[code] = make(map[string]any)
	}

	t.m.RuleOptions[code][key] = val
}

func convertSQLFluffValue(spec sqlfluffOption, raw string) (any, error) {
	switch spec.kind {
	case optBool:
		switch strings.ToLower(raw) {
		case "true", "yes", "on", "1":
			return true, nil
		case "false", "no", "off", "0":
			return false, nil
		default:
			return nil, errors.New("expected a boolean")
		}
	case optInt:
		n, err := strconv.Atoi(raw)
		if err != nil {
			return nil, errors.New("expected an integer")
		}

		return n, nil
	case optList:
		return splitSQLFluffList(raw), nil
	default:
		if len(spec.allowed) > 0 && !slices.Contains(spec.allowed, strings.ToLower(raw)) {
			return nil, fmt.Errorf("bqlint accepts %s", strings.Join(spec.allowed, ", "))
		}

		if len(spec.allowed) > 0 {
			return strings.ToLower(raw), nil
		}

		return raw, nil
	}
}

// renderLintTOML renders m as a [lint] block ready to paste into .bqlang/config.toml.
func renderLintTOML(m lintMigration, sources []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Translated by `bqlint migrate-sqlfluff` from %s.\n", strings.Join(sources, ", "))
	b.WriteString("# Review before adding to .bqlang/config.toml.\n")
	for _, n := range m.Notes {
		b.WriteString("# " + n + "\n")
	}

	b.WriteString("\n[lint]\n")
	b.WriteString("select = [\"DEFAULT\"]\n")
	if len(m.ExtendSelect) > 0 {
		b.WriteString("extend_select = " + tomlStringList(m.ExtendSelect) + "\n")
	}

	if len(m.Ignore) > 0 {
		b.WriteString("ignore = " + tomlStringList(m.Ignore) + "\n")
	}

	if len(m.Severity) > 0 {
		b.WriteString("\n# SQLFluff warnings: reported at info, which does not fail under fail_on = \"warning\".\n")
		b.WriteString("[lint.severity]\n")
		for _, code := range slices.Sorted(maps.Keys(m.Severity)) {
			fmt.Fprintf(&b, "%s = %q\n", code, m.Severity[code])
		}
	}

	for _, code := range slices.Sorted(maps.Keys(m.RuleOptions)) {
		fmt.Fprintf(&b, "\n[lint.rules.%s]\n", strings.ToLower(code))
		opts := m.RuleOptions[code]
		for _, key := range slices.Sorted(maps.Keys(opts)) {
			fmt.Fprintf(&b, "%s = %s\n", key, tomlValue(opts[key]))
		}
	}

	return b.String()
}

func tomlStringList(items []string) string {
	quoted := make([]string, len(items))
	for i, s := range items {
		quoted[i] = strconv.Quote(s)
	}

	return "[" + strings.Join(quoted, ", ") + "]"
}

func tomlValue(v any) string {
	switch t := v.(type) {
	case []string:
		return tomlStringList(t)
	case string:
		return strconv.Quote(t)
	default:
		return fmt.Sprint(t)
	}
}
