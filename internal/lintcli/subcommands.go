package lintcli

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/linter"
)

type ruleDocJSON struct {
	Code            string   `json:"code"`
	Slug            string   `json:"slug"`
	Aliases         []string `json:"aliases,omitempty"`
	Name            string   `json:"name"`
	Description     string   `json:"description"`
	Category        string   `json:"category"`
	DefaultSeverity string   `json:"defaultSeverity"`
	DefaultEnabled  bool     `json:"defaultEnabled"`
	Resolution      string   `json:"resolution"`
	Fixability      string   `json:"fixability"`
	DocURL          string   `json:"docUrl,omitempty"`
	Implemented     bool     `json:"implemented"`
}

func runRulesSubcommand(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("bqlint rules", flag.ContinueOnError)
	fs.SetOutput(stderr)

	formatRaw := fs.String("format", "text", "output format (text|json)")
	fs.Usage = func() {
		fmt.Fprintln(stderr, "usage: bqlint rules [--format text|json] [CODE|SLUG]")
		fs.PrintDefaults()
	}

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}

		return 2
	}

	format := strings.ToLower(strings.TrimSpace(*formatRaw))
	if format != "text" && format != "json" {
		fmt.Fprintf(stderr, "bqlint rules: invalid format %q (expected text or json)\n", *formatRaw)

		return 2
	}

	if fs.NArg() > 1 {
		fmt.Fprintf(stderr, "bqlint rules: expected at most one rule argument, got %s\n", strings.Join(fs.Args(), " "))

		return 2
	}

	if fs.NArg() == 0 {
		return writeRulesList(format, stdout, stderr)
	}

	query := fs.Arg(0)
	meta, ok := linter.LookupRule(query)
	if !ok {
		fmt.Fprintf(stderr, "bqlint rules: unknown rule %q\n", query)

		return 2
	}

	return writeRuleDetail(format, meta, stdout, stderr)
}

func writeRulesList(format string, stdout, stderr io.Writer) int {
	all := linter.Rules()
	if format == "json" {
		records := make([]ruleDocJSON, 0, len(all))
		for _, m := range all {
			records = append(records, toRuleDocJSON(m))
		}

		encoded, err := json.MarshalIndent(records, "", "  ")
		if err != nil {
			fmt.Fprintf(stderr, "bqlint rules: encode json: %v\n", err)

			return 2
		}

		fmt.Fprintf(stdout, "%s\n", encoded)

		return 0
	}

	for _, m := range all {
		defLabel := "opt-in"
		if m.DefaultEnabled {
			defLabel = "default"
		}

		fmt.Fprintf(
			stdout,
			"%-7s %-36s %-8s %-8s %-13s %s\n",
			m.Code,
			m.Slug,
			defLabel,
			string(m.DefaultSeverity),
			m.Fixability.String(),
			m.Name,
		)
	}

	return 0
}

func writeRuleDetail(format string, m linter.RuleMeta, stdout, stderr io.Writer) int {
	if format == "json" {
		encoded, err := json.MarshalIndent(toRuleDocJSON(m), "", "  ")
		if err != nil {
			fmt.Fprintf(stderr, "bqlint rules: encode json: %v\n", err)

			return 2
		}

		fmt.Fprintf(stdout, "%s\n", encoded)

		return 0
	}

	defStatus := "off (opt-in)"
	if m.DefaultEnabled {
		defStatus = "on"
	}

	fmt.Fprintf(stdout, "Code:             %s\n", m.Code)
	fmt.Fprintf(stdout, "Slug:             %s\n", m.Slug)
	if len(m.Aliases) > 0 {
		fmt.Fprintf(stdout, "Aliases:          %s\n", strings.Join(m.Aliases, ", "))
	}

	fmt.Fprintf(stdout, "Name:             %s\n", m.Name)
	fmt.Fprintf(stdout, "Category:         %s\n", m.Category)
	fmt.Fprintf(stdout, "Default:          %s\n", defStatus)
	fmt.Fprintf(stdout, "Default severity: %s\n", m.DefaultSeverity)
	fmt.Fprintf(stdout, "Resolution:       %s\n", resolutionModeLabel(m.ResolutionMode))
	fmt.Fprintf(stdout, "Fixability:       %s\n", m.Fixability.String())
	fmt.Fprintf(stdout, "Implemented:      %t\n", m.Implemented)
	if m.DocURL != "" {
		fmt.Fprintf(stdout, "Doc URL:          %s\n", m.DocURL)
	}

	fmt.Fprintf(stdout, "Description:      %s\n", m.Description)

	return 0
}

func toRuleDocJSON(m linter.RuleMeta) ruleDocJSON {
	return ruleDocJSON{
		Code:            m.Code,
		Slug:            m.Slug,
		Aliases:         m.Aliases,
		Name:            m.Name,
		Description:     m.Description,
		Category:        string(m.Category),
		DefaultSeverity: string(m.DefaultSeverity),
		DefaultEnabled:  m.DefaultEnabled,
		Resolution:      resolutionModeLabel(m.ResolutionMode),
		Fixability:      m.Fixability.String(),
		DocURL:          m.DocURL,
		Implemented:     m.Implemented,
	}
}

func resolutionModeLabel(mode linter.ResolutionMode) string {
	switch mode {
	case linter.ResolutionNone:
		return "none"
	case linter.ResolutionUpgradable:
		return "upgradable"
	case linter.ResolutionRequired:
		return "required"
	default:
		return "none"
	}
}

func runCleanSubcommand(args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("bqlint clean", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var (
		cacheDirRaw string
		configPath  string
	)

	fs.StringVar(&cacheDirRaw, "cache-dir", "", "override lint cache directory to clean")
	fs.StringVar(&configPath, "config", "", "path to a configuration file (replaces .bqlang/config.toml discovery)")
	fs.Usage = func() {
		fmt.Fprintln(stderr, "usage: bqlint clean [--cache-dir dir] [--config path]")
		fs.PrintDefaults()
	}

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}

		return 2
	}

	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "bqlint clean: unexpected arguments: %s\n", strings.Join(fs.Args(), " "))

		return 2
	}

	cacheDir, err := resolveCleanCacheDir(cacheDirRaw, configPath)
	if err != nil {
		fmt.Fprintf(stderr, "bqlint clean: %v\n", err)

		return 2
	}

	if cacheDir == "" {
		return 0
	}

	if err := linter.CleanLintCache(cacheDir); err != nil {
		fmt.Fprintf(stderr, "bqlint clean: %v\n", err)

		return 2
	}

	return 0
}

func resolveCleanCacheDir(cacheDirRaw, configPath string) (string, error) {
	if trimmed := strings.TrimSpace(cacheDirRaw); trimmed != "" {
		return absOrClean(trimmed), nil
	}

	loader, err := bqconfig.NewLoader(configPath)
	if err != nil {
		return "", err
	}

	loaded, err := loader.ConfigFor("", true)
	if err != nil {
		return "", err
	}

	if loaded != nil && loaded.Lint != nil && loaded.LintDefined.CacheDir {
		return loaded.Lint.CacheDir, nil
	}

	if loaded != nil && loaded.LSP != nil && loaded.LSPDefined.CacheDir {
		return loaded.LSP.CacheDir, nil
	}

	return bqconfig.DefaultLintOptions().CacheDir, nil
}
