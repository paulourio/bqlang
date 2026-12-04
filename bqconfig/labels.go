package bqconfig

import (
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// MaxJobLabels is BigQuery's limit on labels per job.
const MaxJobLabels = 64

const maxLabelLen = 63

// ErrTooManyLabels is returned when the effective labels exceed MaxJobLabels.
var ErrTooManyLabels = errors.New("too many labels")

var placeholderRe = regexp.MustCompile(`\{[^{}]*\}`)

// LabelSource records where one effective label came from.
type LabelSource struct {
	Key, Value string
	// From is the config file path that set the value.
	From string
	// Replaced describes the value it overrode ("" when it overrode nothing),
	// for example `prod (/home/u/.config/bqlang/config.toml)`.
	Replaced string
}

// Labels holds the label layers that apply to one SQL file. The billing
// project is only known when a job runs, so the final set is computed by
// [Labels.For].
type Labels struct {
	user        labelLayer
	userBilling map[string]labelLayer
	chain       labelLayer
	chainBill   map[string]labelLayer
	directive   labelLayer
	unset       labelUnset
	file        string // the SQL file, for placeholders
}

type labelLayer struct {
	values map[string]string
	from   map[string]string // key -> config path
}

// labelUnset lists label keys a folder chain removed from less specific levels.
type labelUnset struct {
	labels  map[string]bool
	billing map[string]map[string]bool // project -> keys; nil inner map = all
}

// For returns the labels for a job billed to billingProject, in the order of
// docs/config.md section 4: user labels, billing labels (user, then folder
// chain), then the chain's own labels. SQL-level SET @@query_label is applied
// by BigQuery and is not included.
func (l *Labels) For(billingProject string) (map[string]string, []LabelSource, error) {
	out := map[string]string{}
	src := map[string]LabelSource{}

	apply := func(layer labelLayer) error {
		for _, k := range slices.Sorted(maps.Keys(layer.values)) {
			v, err := expandLabelValue(layer.values[k], l.file)
			if err != nil {
				return fmt.Errorf("label %q in %s: %w", k, layer.from[k], err)
			}

			s := LabelSource{Key: k, Value: v, From: layer.from[k]}
			if prev, ok := src[k]; ok && (prev.Value != v || prev.From != s.From) {
				s.Replaced = fmt.Sprintf("%s (%s)", prev.Value, prev.From)
			}

			out[k] = v
			src[k] = s
		}

		return nil
	}

	if l == nil {
		return out, nil, nil
	}

	if err := apply(l.user); err != nil {
		return nil, nil, err
	}

	for k := range l.unset.labels {
		delete(out, k)
		delete(src, k)
	}

	if err := apply(l.unset.filterBilling(billingProject, l.userBilling[billingProject])); err != nil {
		return nil, nil, err
	}

	if err := apply(l.chainBill[billingProject]); err != nil {
		return nil, nil, err
	}

	if err := apply(l.chain); err != nil {
		return nil, nil, err
	}

	if err := apply(l.directive); err != nil {
		return nil, nil, err
	}

	if len(out) > MaxJobLabels {
		return nil, nil, fmt.Errorf("%w: %d labels, BigQuery allows %d", ErrTooManyLabels, len(out), MaxJobLabels)
	}

	sources := make([]LabelSource, 0, len(src))
	for _, k := range slices.Sorted(maps.Keys(src)) {
		sources = append(sources, src[k])
	}

	return out, sources, nil
}

// withDirectiveLabel returns a shallow-cloned Labels with k=v added to the
// directive layer (which overrides folder and user labels).
func (l *Labels) withDirectiveLabel(k, v string) *Labels {
	var cp Labels
	if l != nil {
		cp = *l
		cp.directive = labelLayer{
			values: maps.Clone(l.directive.values),
			from:   maps.Clone(l.directive.from),
		}
	}

	if cp.directive.values == nil {
		cp.directive.values = make(map[string]string)
		cp.directive.from = make(map[string]string)
	}

	cp.directive.values[k] = v
	cp.directive.from[k] = "directive"

	return &cp
}

// validateLabelKey checks BigQuery's key rules: 1-63 characters, starting
// with a lowercase letter, then lowercase letters, digits, '_' or '-'.
func validateLabelKey(k string) error {
	n := utf8.RuneCountInString(k)
	if n == 0 || n > maxLabelLen {
		return fmt.Errorf("label key %q: use 1 to %d characters", k, maxLabelLen)
	}

	first, _ := utf8.DecodeRuneInString(k)
	if !unicode.IsLower(first) && !isUncasedLetter(first) {
		return fmt.Errorf("label key %q: must start with a lowercase letter", k)
	}

	for _, r := range k {
		if !labelRune(r) {
			return fmt.Errorf("label key %q: use lowercase letters, digits, '_' and '-'", k)
		}
	}

	return nil
}

// validateLabelValue checks a literal value; placeholders are checked by name
// here and their expansion is sanitized later.
func validateLabelValue(k, v string) error {
	for _, m := range placeholderRe.FindAllString(v, -1) {
		if m != "{folder}" && m != "{file}" {
			return fmt.Errorf("label %q: unknown placeholder %s (use {folder} or {file})", k, m)
		}
	}

	literal := placeholderRe.ReplaceAllString(v, "")
	if strings.ContainsAny(literal, "{}") {
		return fmt.Errorf("label %q: unbalanced braces in %q", k, v)
	}

	if utf8.RuneCountInString(literal) > maxLabelLen {
		return fmt.Errorf("label %q: value longer than %d characters", k, maxLabelLen)
	}

	for _, r := range literal {
		if !labelRune(r) {
			return fmt.Errorf("label %q: value %q may contain only lowercase letters, digits, '_' and '-'", k, v)
		}
	}

	return nil
}

func labelRune(r rune) bool {
	return unicode.IsLower(r) || isUncasedLetter(r) || unicode.IsDigit(r) || r == '_' || r == '-'
}

// isUncasedLetter accepts letters without case (for example CJK), which
// BigQuery allows in labels.
func isUncasedLetter(r rune) bool {
	return unicode.IsLetter(r) && !unicode.IsUpper(r) && !unicode.IsLower(r) && !unicode.IsTitle(r)
}

// expandLabelValue replaces {folder} and {file} for the SQL file at path and
// sanitizes the result to BigQuery's label rules.
func expandLabelValue(v, path string) (string, error) {
	if !strings.Contains(v, "{") {
		return v, nil
	}

	if path == "" {
		return "", errors.New("placeholders need a file path")
	}

	out := placeholderRe.ReplaceAllStringFunc(v, func(m string) string {
		switch m {
		case "{folder}":
			return filepath.Base(filepath.Dir(path))
		case "{file}":
			return trimBQLSuffix(filepath.Base(path))
		}

		return m
	})

	return sanitizeLabel(out), nil
}

// sanitizeLabel lowercases s, replaces characters BigQuery rejects with '_'
// and truncates it to 63 characters.
func sanitizeLabel(s string) string {
	var b strings.Builder

	n := 0
	for _, r := range strings.ToLower(s) {
		if n == maxLabelLen {
			break
		}

		if !labelRune(r) {
			r = '_'
		}

		b.WriteRune(r)
		n++
	}

	return b.String()
}

func trimBQLSuffix(name string) string {
	for _, suffix := range bqlSuffixes {
		if trimmed, ok := strings.CutSuffix(name, suffix); ok {
			return trimmed
		}
	}

	return name
}

// filterBilling drops the user's billing labels for project that the folder
// chain unset, so a removed billing label reveals the user's plain label.
func (u labelUnset) filterBilling(project string, layer labelLayer) labelLayer {
	keys, ok := u.billing[project]
	if !ok {
		return layer
	}

	out := newLabelLayer()

	for k, v := range layer.values {
		if keys != nil && !keys[k] {
			out.values[k] = v
			out.from[k] = layer.from[k]
		}
	}

	return out
}

func (u labelUnset) clone() labelUnset {
	out := labelUnset{labels: maps.Clone(u.labels), billing: make(map[string]map[string]bool, len(u.billing))}
	for p, keys := range u.billing {
		out.billing[p] = maps.Clone(keys)
	}

	return out
}

func newLabelLayer() labelLayer {
	return labelLayer{values: map[string]string{}, from: map[string]string{}}
}

func (l labelLayer) clone() labelLayer {
	return labelLayer{values: maps.Clone(l.values), from: maps.Clone(l.from)}
}

func cloneBilling(m map[string]labelLayer) map[string]labelLayer {
	out := make(map[string]labelLayer, len(m))
	for p, layer := range m {
		out[p] = layer.clone()
	}

	return out
}
