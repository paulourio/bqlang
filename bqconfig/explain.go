package bqconfig

import (
	"path/filepath"
	"reflect"
	"strconv"
)

// Explained is the effective value of one setting for a SQL file, and the
// file that supplied it.
type Explained struct {
	// Value is spelled as a configuration file writes it (see
	// Setting.Default); nil when no level sets the key and it has no
	// default.
	Value any
	// Source is the configuration file that supplied Value, "" for the
	// built-in default.
	Source string
}

// Explain resolves the configuration of filename as ConfigFor does, from the
// same cache, and returns by Schema path the effective value of every
// [format], [lint] and [cost] key with the file that supplied it. A value
// from a [[format.styles]] overlay that matches filename has the file that
// set format.styles as its source, and the strictest max_bytes_billed has
// the file that set that limit.
//
// Labels are reported per key, as labels.<key>, for a job billed to
// billingProject, in the order of docs/config.md section 4 with unset
// applied and placeholders expanded; a billing label that overrides a user
// label has the file of the billing label as its source. The keys extends
// and unset apply only to their own file and [ui] belongs to the app, so
// none of them is reported. An empty filename resolves as text in the
// working directory.
func (l *Loader) Explain(filename, billingProject string) (map[string]Explained, error) {
	r, err := l.resolve(filename, filename == "")
	if err != nil {
		return nil, err
	}

	out := map[string]Explained{}

	sql := r.chain
	if sql == nil {
		sql = r.user
	}

	var sources map[string]string
	if sql != nil {
		sources = sql.sources
	}

	explainFormat(out, sql, sources, r)
	explainFields(out, "lint.", reflect.ValueOf(r.cfg.Lint).Elem(), sources)
	explainCost(out, r, sources)

	_, labels, err := r.cfg.Labels.For(billingProject)
	if err != nil {
		return nil, err
	}

	for _, lbl := range labels {
		out["labels."+lbl.Key] = Explained{Value: lbl.Value, Source: lbl.From}
	}

	return out, nil
}

func explainFormat(out map[string]Explained, sql *parsedConfig, sources map[string]string, r resolved) {
	explainFields(out, "format.", reflect.ValueOf(r.cfg.PrintOptions).Elem(), sources)

	if sql == nil || len(sql.styleDefs) == 0 {
		out["format.styles"] = Explained{}

		return
	}

	names := make([]string, len(sql.styleDefs))
	for i, s := range sql.styleDefs {
		names[i] = s.name
	}

	stylesFrom := sources["format.styles"]
	out["format.styles"] = Explained{Value: names, Source: stylesFrom}

	// The keys of the style that formats the file come from the file that
	// set the styles.
	if i := sql.matchingStyle(r.target, r.isStdin); i >= 0 && i < len(sql.styleDefs) {
		for k := range sql.styleDefs[i].keys {
			if e, ok := out["format."+k]; ok {
				e.Source = stylesFrom
				out["format."+k] = e
			}
		}
	}
}

// explainFields reports each toml-tagged field of v under prefix.
func explainFields(out map[string]Explained, prefix string, v reflect.Value, sources map[string]string) {
	for i, f := range reflect.VisibleFields(v.Type()) {
		if name := tomlName(f); name != "" {
			val := fileValue(v.Field(i))
			src := sources[prefix+name]
			if val == nil {
				src = ""
			}

			out[prefix+name] = Explained{Value: val, Source: src}
		}
	}
}

func explainCost(out map[string]Explained, r resolved, sources map[string]string) {
	lsp := r.cfg.LSP
	sym := lsp.CostCurrencySymbol
	if sym == "" {
		sym = DefaultCostCurrencySymbol
	}

	var warn any

	switch {
	case lsp.CostWarningThresholdUSD > 0:
		warn = sym + strconv.FormatFloat(lsp.CostWarningThresholdUSD, 'f', -1, 64)
	case lsp.CostWarningThresholdBytes > 0:
		warn = FormatBytes(lsp.CostWarningThresholdBytes)
	}

	out["cost.warn_above"] = Explained{Value: warn, Source: sources["cost.warn_above"]}
	out["cost.severity"] = Explained{Value: string(lsp.CostDiagnosticSeverity), Source: sources["cost.severity"]}
	out["cost.price_per_tib"] = Explained{Value: lsp.CostPricePerTiBUSD, Source: sources["cost.price_per_tib"]}
	out["cost.currency_symbol"] = Explained{Value: sym, Source: sources["cost.currency_symbol"]}

	limit := Explained{Source: maxBytesSource(r.user, r.chain)}
	if r.cfg.MaxBytesBilled > 0 {
		limit.Value = FormatBytes(r.cfg.MaxBytesBilled)
	}

	out["cost.max_bytes_billed"] = limit
}

// maxBytesSource returns the file of the strictest limit across the user
// file and the folder chain; the user file wins a tie.
func maxBytesSource(user, chain *parsedConfig) string {
	var u, c int64
	if user != nil {
		u = user.maxBytes
	}

	if chain != nil {
		c = chain.maxBytes
	}

	switch {
	case u != 0 && (c == 0 || u <= c):
		return user.sources["cost.max_bytes_billed"]
	case c != 0:
		return chain.sources["cost.max_bytes_billed"]
	default:
		return ""
	}
}

// matchingStyle returns the index of the style that formats filename, as
// selectOptions picks it, or -1.
func (p *parsedConfig) matchingStyle(filename string, isStdin bool) int {
	if isStdin {
		return -1
	}

	baseName := filepath.Base(filename)

	for i, s := range p.styles {
		if s.matches(matchPathFor(s.baseDir, filename), baseName) {
			return i
		}
	}

	return -1
}

// FormatBytes spells n in the largest unit that divides it exactly, so
// ParseBytes reads it back: 50000000000 is "50 GB" and 1099511627776 is
// "1 TiB".
func FormatBytes(n int64) string {
	for _, u := range []struct {
		name  string
		scale int64
	}{
		{"TiB", 1 << 40},
		{"TB", 1e12},
		{"GiB", 1 << 30},
		{"GB", 1e9},
		{"MiB", 1 << 20},
		{"MB", 1e6},
		{"KiB", 1 << 10},
		{"KB", 1e3},
	} {
		if n >= u.scale && n%u.scale == 0 {
			return strconv.FormatInt(n/u.scale, 10) + " " + u.name
		}
	}

	return strconv.FormatInt(n, 10) + " B"
}
