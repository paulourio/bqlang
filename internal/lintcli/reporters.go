package lintcli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/internal/syntax"
	"github.com/paulourio/bqlang/linter"
)

// Format identifies a CLI output format.
type Format string

// Supported CLI output formats.
const (
	FormatText    Format = "text"
	FormatConcise Format = "concise"
	FormatFull    Format = "full"
	FormatJSON    Format = "json"
	FormatSARIF   Format = "sarif"
	FormatGitHub  Format = "github"
	FormatGitLab  Format = "gitlab"
)

const sarifSchemaURL = "https://json.schemastore.org/sarif-2.1.0.json"

// ErrInvalidCLIArg is returned when a CLI flag value fails validation.
var ErrInvalidCLIArg = errors.New("invalid cli argument")

// ParseFormat validates and normalizes a --format string.
func ParseFormat(raw string) (Format, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case string(FormatText):
		return FormatText, nil
	case string(FormatConcise):
		return FormatConcise, nil
	case string(FormatFull):
		return FormatFull, nil
	case string(FormatJSON):
		return FormatJSON, nil
	case string(FormatSARIF):
		return FormatSARIF, nil
	case string(FormatGitHub):
		return FormatGitHub, nil
	case string(FormatGitLab):
		return FormatGitLab, nil
	default:
		return "", fmt.Errorf(
			"invalid format %q (expected text, concise, full, json, sarif, github, or gitlab): %w",
			raw,
			ErrInvalidCLIArg,
		)
	}
}

// IsStructured reports whether f emits machine-oriented output on stdout where
// auxiliary summaries (--show-fixes, --statistics) must route to stderr.
func (f Format) IsStructured() bool {
	switch f {
	case FormatJSON, FormatSARIF, FormatGitHub, FormatGitLab:
		return true
	case FormatText, FormatConcise, FormatFull:
		return false
	default:
		return false
	}
}

// ParseFailOn validates and normalizes a --fail-on severity threshold string.
func ParseFailOn(raw string) (bqconfig.Severity, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "error":
		return bqconfig.SeverityError, nil
	case "warning":
		return bqconfig.SeverityWarning, nil
	case "info", "information":
		return bqconfig.SeverityInfo, nil
	case "hint":
		return bqconfig.SeverityHint, nil
	default:
		return "", fmt.Errorf("invalid fail-on severity %q (expected error, warning, info, or hint): %w", raw, ErrInvalidCLIArg)
	}
}

// SeverityRank returns an ordinal severity rank (1=error, 2=warning, 3=info, 4=hint, 0=off/unknown).
func SeverityRank(sev bqconfig.Severity) int {
	switch sev {
	case bqconfig.SeverityError:
		return 1
	case bqconfig.SeverityWarning:
		return 2
	case bqconfig.SeverityInfo:
		return 3
	case bqconfig.SeverityHint:
		return 4
	case bqconfig.SeverityOff:
		return 0
	default:
		return 0
	}
}

// ShouldFailOn reports whether sev meets or exceeds the fail-on threshold.
func ShouldFailOn(sev, threshold bqconfig.Severity) bool {
	r := SeverityRank(sev)
	t := SeverityRank(threshold)

	return r > 0 && t > 0 && r <= t
}

// Finding is the canonical CLI finding record using 1-based line and column coordinates.
type Finding struct {
	File      string            `json:"file"`
	Line      int               `json:"line"`
	Column    int               `json:"column"`
	EndLine   int               `json:"endLine"`
	EndColumn int               `json:"endColumn"`
	Severity  string            `json:"severity"`
	Code      string            `json:"code"`
	Source    string            `json:"source,omitempty"`
	Message   string            `json:"message"`
	RawSev    bqconfig.Severity `json:"-"`
}

// ReportData supplies findings and optional source/tool context for WriteReport.
type ReportData struct {
	ToolName    string
	ToolVersion string
	Findings    []Finding
	Sources     map[string]string
	Rules       []linter.RuleMeta
	// BaseDir is the absolute directory relative Finding.File paths resolve
	// against. SARIF reports it as originalUriBaseIds["%SRCROOT%"]; empty
	// omits it.
	BaseDir string
	// SARIFBaseURI, from ParseSARIFBaseURI, replaces BaseDir as SARIF's
	// %SRCROOT% when set; SARIFBaseURINone leaves %SRCROOT% undefined.
	SARIFBaseURI string
}

// FileFixSummary captures per-file autofix counts for --show-fixes output.
type FileFixSummary struct {
	File          string
	AppliedByRule map[string]int
}

// DiagnosticsToFindings converts linter diagnostics into 1-based CLI Findings.
func DiagnosticsToFindings(displayFile, sourceName string, diags []linter.Diagnostic) []Finding {
	out := make([]Finding, 0, len(diags))
	for _, d := range diags {
		out = append(out, Finding{
			File:      displayFile,
			Line:      d.Range.Start.Line + 1,
			Column:    d.Range.Start.Character + 1,
			EndLine:   d.Range.End.Line + 1,
			EndColumn: d.Range.End.Character + 1,
			Severity:  severityLabel(d.Severity),
			Code:      d.Code,
			Source:    sourceName,
			Message:   d.Message,
			RawSev:    d.Severity,
		})
	}

	return out
}

// needsSource reports whether the format reads file text from
// ReportData.Sources: full prints snippets, and gitlab fingerprints the
// source line.
func (f Format) needsSource() bool {
	return f == FormatFull || f == FormatGitLab
}

// WriteFindings renders findings in the requested Format to w.
func WriteFindings(w io.Writer, format Format, findings []Finding) error {
	return WriteReport(w, format, ReportData{Findings: findings})
}

// WriteReport renders data in the requested Format to w.
func WriteReport(w io.Writer, format Format, data ReportData) error {
	switch format {
	case FormatJSON:
		return writeJSONFindings(w, data.Findings)
	case FormatConcise:
		return writeConciseFindings(w, data.Findings)
	case FormatText:
		return writeTextFindings(w, data.Findings)
	case FormatFull:
		return writeFullFindings(w, data.Findings, data.Sources)
	case FormatSARIF:
		return writeSARIFFindings(w, data)
	case FormatGitHub:
		return writeGitHubFindings(w, data.Findings)
	case FormatGitLab:
		return writeGitLabFindings(w, data.Findings, data.Sources)
	default:
		return fmt.Errorf("unsupported output format %q: %w", format, ErrInvalidCLIArg)
	}
}

func writeJSONFindings(w io.Writer, findings []Finding) error {
	if findings == nil {
		findings = []Finding{}
	}

	data, err := json.MarshalIndent(findings, "", "  ")
	if err != nil {
		return fmt.Errorf("encode json findings: %w", err)
	}

	if _, err := fmt.Fprintf(w, "%s\n", data); err != nil {
		return fmt.Errorf("write json findings: %w", err)
	}

	return nil
}

func writeConciseFindings(w io.Writer, findings []Finding) error {
	for _, f := range findings {
		var err error
		if f.Code != "" {
			_, err = fmt.Fprintf(w, "%s:%d:%d: %s %s\n", f.File, f.Line, f.Column, f.Code, f.Message)
		} else {
			_, err = fmt.Fprintf(w, "%s:%d:%d: %s\n", f.File, f.Line, f.Column, f.Message)
		}

		if err != nil {
			return fmt.Errorf("write concise finding: %w", err)
		}
	}

	return nil
}

func writeTextFindings(w io.Writer, findings []Finding) error {
	for _, f := range findings {
		codePart := ""
		if f.Code != "" {
			codePart = "[" + f.Code + "]"
		}

		if _, err := fmt.Fprintf(w, "%s:%d:%d: %s%s: %s\n", f.File, f.Line, f.Column, f.Severity, codePart, f.Message); err != nil {
			return fmt.Errorf("write text finding: %w", err)
		}
	}

	return nil
}

func writeFullFindings(w io.Writer, findings []Finding, sources map[string]string) error {
	lineIdxCache := make(map[string]*syntax.LineIndex)

	for _, f := range findings {
		codePart := ""
		if f.Code != "" {
			codePart = "[" + f.Code + "]"
		}

		if _, err := fmt.Fprintf(w, "%s:%d:%d: %s%s: %s\n", f.File, f.Line, f.Column, f.Severity, codePart, f.Message); err != nil {
			return fmt.Errorf("write full finding header: %w", err)
		}

		if err := writeFullSnippet(w, f, sources, lineIdxCache); err != nil {
			return err
		}
	}

	return nil
}

func writeFullSnippet(
	w io.Writer,
	f Finding,
	sources map[string]string,
	lineIdxCache map[string]*syntax.LineIndex,
) error {
	if f.Line <= 0 {
		return nil
	}

	li, ok := lineIdxCache[f.File]
	if !ok {
		src, hasSrc := sources[f.File]
		if !hasSrc {
			return nil
		}

		li = syntax.NewLineIndex(src)
		lineIdxCache[f.File] = li
	}

	line0 := f.Line - 1
	if line0 >= li.LineCount() {
		return nil
	}

	src := sources[f.File]
	lineText := src[li.LineStart(line0):li.LineEnd(line0)]
	prefix, carets := buildSnippetCaret(lineText, f.Column, f.EndLine, f.Line, f.EndColumn)
	lineNum := strconv.Itoa(f.Line)
	pad := strings.Repeat(" ", len(lineNum))

	if _, err := fmt.Fprintf(w, " %s |\n %s | %s\n %s | %s%s\n", pad, lineNum, lineText, pad, prefix, carets); err != nil {
		return fmt.Errorf("write full finding snippet: %w", err)
	}

	return nil
}

func buildSnippetCaret(lineText string, col1, endLine, startLine, endCol1 int) (prefix, carets string) {
	runes := []rune(lineText)
	startIdx := min(utf16ColToRuneIndex(runes, col1-1), len(runes))

	endIdx := len(runes)
	if endLine == startLine && endCol1 > col1 {
		endIdx = utf16ColToRuneIndex(runes, endCol1-1)
	} else if endLine == startLine && endCol1 <= col1 {
		endIdx = min(startIdx+1, len(runes))
	}

	var pre strings.Builder
	for i := range startIdx {
		if runes[i] == '\t' {
			pre.WriteByte('\t')
		} else {
			pre.WriteByte(' ')
		}
	}

	width := max(1, endIdx-startIdx)

	return pre.String(), strings.Repeat("^", width)
}

func utf16ColToRuneIndex(runes []rune, utf16Target int) int {
	if utf16Target <= 0 {
		return 0
	}

	units := 0
	for i, r := range runes {
		if units >= utf16Target {
			return i
		}

		units += utf16.RuneLen(r)
	}

	return len(runes)
}

type sarifReport struct {
	Schema  string     `json:"$schema"`
	Version string     `json:"version"`
	Runs    []sarifRun `json:"runs"`
}

type sarifRun struct {
	Tool               sarifTool                        `json:"tool"`
	OriginalURIBaseIDs map[string]sarifArtifactLocation `json:"originalUriBaseIds,omitempty"`
	Results            []sarifResult                    `json:"results"`
}

type sarifTool struct {
	Driver sarifDriver `json:"driver"`
}

type sarifDriver struct {
	Name           string      `json:"name"`
	Version        string      `json:"version,omitempty"`
	InformationURI string      `json:"informationUri,omitempty"`
	Rules          []sarifRule `json:"rules"`
}

type sarifRule struct {
	ID                   string           `json:"id"`
	Name                 string           `json:"name,omitempty"`
	ShortDescription     *sarifMessage    `json:"shortDescription,omitempty"`
	FullDescription      *sarifMessage    `json:"fullDescription,omitempty"`
	HelpURI              string           `json:"helpUri,omitempty"`
	DefaultConfiguration *sarifRuleConfig `json:"defaultConfiguration,omitempty"`
}

type sarifRuleConfig struct {
	Level string `json:"level"`
}

type sarifResult struct {
	RuleID    string          `json:"ruleId"`
	Level     string          `json:"level"`
	Message   sarifMessage    `json:"message"`
	Locations []sarifLocation `json:"locations"`
}

type sarifMessage struct {
	Text string `json:"text"`
}

type sarifLocation struct {
	PhysicalLocation *sarifPhysicalLocation `json:"physicalLocation"`
}

type sarifPhysicalLocation struct {
	ArtifactLocation sarifArtifactLocation `json:"artifactLocation"`
	Region           *sarifRegion          `json:"region"`
}

type sarifArtifactLocation struct {
	URI       string `json:"uri"`
	URIBaseID string `json:"uriBaseId,omitempty"`
}

type sarifRegion struct {
	StartLine   int `json:"startLine"`
	StartColumn int `json:"startColumn"`
	EndLine     int `json:"endLine"`
	EndColumn   int `json:"endColumn"`
}

func writeSARIFFindings(w io.Writer, data ReportData) error {
	toolName := resolveToolName(data)
	rules := buildSARIFRules(data.Rules, data.Findings)
	results := make([]sarifResult, 0, len(data.Findings))

	for _, f := range data.Findings {
		ruleID := f.Code
		if ruleID == "" {
			ruleID = toolName
		}

		results = append(results, sarifResult{
			RuleID:  ruleID,
			Level:   sarifLevel(f.RawSev, f.Severity),
			Message: sarifMessage{Text: f.Message},
			Locations: []sarifLocation{{
				PhysicalLocation: &sarifPhysicalLocation{
					ArtifactLocation: sarifArtifactURI(f.File),
					Region: &sarifRegion{
						StartLine:   max(1, f.Line),
						StartColumn: max(1, f.Column),
						EndLine:     max(1, f.EndLine),
						EndColumn:   max(1, f.EndColumn),
					},
				},
			}},
		})
	}

	rep := sarifReport{
		Schema:  sarifSchemaURL,
		Version: "2.1.0",
		Runs: []sarifRun{{
			Tool: sarifTool{
				Driver: sarifDriver{
					Name:           toolName,
					Version:        data.ToolVersion,
					InformationURI: "https://bqlang.dev",
					Rules:          rules,
				},
			},
			OriginalURIBaseIDs: sarifBaseURIs(data.BaseDir, data.SARIFBaseURI),
			Results:            results,
		}},
	}

	encoded, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		return fmt.Errorf("encode sarif report: %w", err)
	}

	if _, err := fmt.Fprintf(w, "%s\n", encoded); err != nil {
		return fmt.Errorf("write sarif report: %w", err)
	}

	return nil
}

func resolveToolName(data ReportData) string {
	if data.ToolName != "" {
		return data.ToolName
	}

	for _, f := range data.Findings {
		if f.Source != "" {
			return f.Source
		}
	}

	return "bqlint"
}

func buildSARIFRules(metaList []linter.RuleMeta, findings []Finding) []sarifRule {
	if len(metaList) == 0 {
		metaList = linter.Rules()
	}

	out := make([]sarifRule, 0, len(metaList)+2)
	seen := make(map[string]bool, len(metaList)+2)

	for _, m := range metaList {
		seen[m.Code] = true
		short := m.Name
		if short == "" {
			short = m.Description
		}

		var full *sarifMessage
		if m.Description != "" {
			full = &sarifMessage{Text: m.Description}
		}

		out = append(out, sarifRule{
			ID:                   m.Code,
			Name:                 m.Slug,
			ShortDescription:     &sarifMessage{Text: short},
			FullDescription:      full,
			HelpURI:              m.DocURL,
			DefaultConfiguration: &sarifRuleConfig{Level: sarifLevel(m.DefaultSeverity, string(m.DefaultSeverity))},
		})
	}

	for _, f := range findings {
		if f.Code == "" || seen[f.Code] {
			continue
		}

		seen[f.Code] = true
		out = append(out, sarifRule{
			ID:                   f.Code,
			Name:                 f.Code,
			ShortDescription:     &sarifMessage{Text: "GoogleSQL " + f.Code + " diagnostic"},
			DefaultConfiguration: &sarifRuleConfig{Level: "error"},
		})
	}

	return out
}

func sarifLevel(raw bqconfig.Severity, label string) string {
	sev := string(raw)
	if sev == "" {
		sev = label
	}

	switch strings.ToLower(sev) {
	case "error":
		return "error"
	case "warning":
		return "warning"
	case "info", "information", "hint":
		return "note"
	default:
		return "warning"
	}
}

func writeGitHubFindings(w io.Writer, findings []Finding) error {
	for _, f := range findings {
		level := githubLevel(f.RawSev, f.Severity)
		titleAttr := ""
		if f.Code != "" {
			titleAttr = ",title=" + escapeGitHubProperty(f.Code)
		}

		_, err := fmt.Fprintf(
			w,
			"::%s file=%s,line=%d,col=%d,endLine=%d,endColumn=%d%s::%s\n",
			level,
			escapeGitHubProperty(filepath.ToSlash(f.File)),
			max(1, f.Line),
			max(1, f.Column),
			max(1, f.EndLine),
			max(1, f.EndColumn),
			titleAttr,
			escapeGitHubMessage(f.Message),
		)
		if err != nil {
			return fmt.Errorf("write github annotation: %w", err)
		}
	}

	return nil
}

func githubLevel(raw bqconfig.Severity, label string) string {
	sev := string(raw)
	if sev == "" {
		sev = label
	}

	switch strings.ToLower(sev) {
	case "error":
		return "error"
	case "warning":
		return "warning"
	case "info", "information", "hint":
		return "notice"
	default:
		return "warning"
	}
}

func escapeGitHubProperty(s string) string {
	r := strings.NewReplacer(
		"%", "%25",
		"\r", "%0D",
		"\n", "%0A",
		":", "%3A",
		",", "%2C",
	)

	return r.Replace(s)
}

func escapeGitHubMessage(s string) string {
	r := strings.NewReplacer(
		"%", "%25",
		"\r", "%0D",
		"\n", "%0A",
	)

	return r.Replace(s)
}

type gitlabLines struct {
	Begin int `json:"begin"`
}

type gitlabLocation struct {
	Path  string      `json:"path"`
	Lines gitlabLines `json:"lines"`
}

type gitlabIssue struct {
	Description string         `json:"description"`
	CheckName   string         `json:"check_name"`
	Fingerprint string         `json:"fingerprint"`
	Severity    string         `json:"severity"`
	Location    gitlabLocation `json:"location"`
}

func writeGitLabFindings(w io.Writer, findings []Finding, sources map[string]string) error {
	issues := make([]gitlabIssue, 0, len(findings))
	fingerprints := gitlabFingerprints(findings, sources)

	for i, f := range findings {
		slashPath := filepath.ToSlash(f.File)
		checkName := f.Code
		if checkName == "" {
			checkName = "bqlint"
		}

		issues = append(issues, gitlabIssue{
			Description: f.Message,
			CheckName:   checkName,
			Fingerprint: fingerprints[i],
			Severity:    gitlabSeverity(f.RawSev, f.Severity),
			Location: gitlabLocation{
				Path:  slashPath,
				Lines: gitlabLines{Begin: max(1, f.Line)},
			},
		})
	}

	encoded, err := json.MarshalIndent(issues, "", "  ")
	if err != nil {
		return fmt.Errorf("encode gitlab findings: %w", err)
	}

	if _, err := fmt.Fprintf(w, "%s\n", encoded); err != nil {
		return fmt.Errorf("write gitlab findings: %w", err)
	}

	return nil
}

func gitlabSeverity(raw bqconfig.Severity, label string) string {
	sev := string(raw)
	if sev == "" {
		sev = label
	}

	switch strings.ToLower(sev) {
	case "error":
		return "critical"
	case "warning":
		return "minor"
	case "info", "information", "hint":
		return "info"
	default:
		return "minor"
	}
}

type ruleCount struct {
	code  string
	slug  string
	count int
}

// WriteFixesSummary renders an aggregated summary of applied autofixes to w.
func WriteFixesSummary(w io.Writer, summaries []FileFixSummary) error {
	counts := make(map[string]int)
	filesChanged := 0
	totalFixes := 0

	for _, s := range summaries {
		if len(s.AppliedByRule) == 0 {
			continue
		}

		fileHasFix := false
		for code, n := range s.AppliedByRule {
			if n <= 0 {
				continue
			}

			fileHasFix = true
			counts[code] += n
			totalFixes += n
		}

		if fileHasFix {
			filesChanged++
		}
	}

	if totalFixes == 0 {
		return nil
	}

	sorted := sortRuleCounts(counts)
	if _, err := fmt.Fprintf(w, "Fixed %d issue(s) across %d file(s):\n", totalFixes, filesChanged); err != nil {
		return fmt.Errorf("write fix summary header: %w", err)
	}

	for _, rc := range sorted {
		label := rc.code
		if rc.slug != "" {
			label = fmt.Sprintf("%s (%s)", rc.code, rc.slug)
		}

		if _, err := fmt.Fprintf(w, "  %d\t%s\n", rc.count, label); err != nil {
			return fmt.Errorf("write fix summary row: %w", err)
		}
	}

	return nil
}

// WriteStatistics renders aggregated finding counts grouped by rule code to w.
func WriteStatistics(w io.Writer, findings []Finding) error {
	if len(findings) == 0 {
		_, err := fmt.Fprintln(w, "0 findings.")

		return err
	}

	counts := make(map[string]int)
	for _, f := range findings {
		code := f.Code
		if code == "" {
			code = "unknown"
		}

		counts[code]++
	}

	sorted := sortRuleCounts(counts)
	for _, rc := range sorted {
		if rc.slug != "" {
			if _, err := fmt.Fprintf(w, "%d\t%s\t(%s)\n", rc.count, rc.code, rc.slug); err != nil {
				return fmt.Errorf("write statistics row: %w", err)
			}

			continue
		}

		if _, err := fmt.Fprintf(w, "%d\t%s\n", rc.count, rc.code); err != nil {
			return fmt.Errorf("write statistics row: %w", err)
		}
	}

	return nil
}

func sortRuleCounts(counts map[string]int) []ruleCount {
	out := make([]ruleCount, 0, len(counts))
	for code, n := range counts {
		slug := ""
		if meta, ok := linter.LookupRule(code); ok {
			slug = meta.Slug
		}

		out = append(out, ruleCount{code: code, slug: slug, count: n})
	}

	slices.SortFunc(out, func(a, b ruleCount) int {
		if a.count != b.count {
			return b.count - a.count
		}

		return strings.Compare(a.code, b.code)
	})

	return out
}

func severityLabel(sev bqconfig.Severity) string {
	switch sev {
	case bqconfig.SeverityError:
		return "error"
	case bqconfig.SeverityWarning:
		return "warning"
	case bqconfig.SeverityInfo:
		return "info"
	case bqconfig.SeverityHint:
		return "hint"
	case bqconfig.SeverityOff:
		return "off"
	default:
		return "warning"
	}
}
