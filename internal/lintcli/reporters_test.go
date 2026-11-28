package lintcli

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/linter"
)

func TestParseFormatAndFailOn(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		raw  string
		want Format
	}{
		{"text", FormatText},
		{" TEXT ", FormatText},
		{"concise", FormatConcise},
		{"json", FormatJSON},
	} {
		got, err := ParseFormat(tc.raw)
		require.NoError(t, err)
		assert.Equal(t, tc.want, got)
	}

	_, err := ParseFormat("xml")
	require.Error(t, err)

	for _, tc := range []struct {
		raw  string
		want bqconfig.Severity
	}{
		{"error", bqconfig.SeverityError},
		{"warning", bqconfig.SeverityWarning},
		{"info", bqconfig.SeverityInfo},
		{"information", bqconfig.SeverityInfo},
		{"hint", bqconfig.SeverityHint},
	} {
		got, parseErr := ParseFailOn(tc.raw)
		require.NoError(t, parseErr)
		assert.Equal(t, tc.want, got)
	}

	for _, invalid := range []string{"off", "fatal", ""} {
		_, parseErr := ParseFailOn(invalid)
		require.Error(t, parseErr)
	}
}

func TestShouldFailOnOrdering(t *testing.T) {
	t.Parallel()

	assert.True(t, ShouldFailOn(bqconfig.SeverityError, bqconfig.SeverityWarning))
	assert.True(t, ShouldFailOn(bqconfig.SeverityWarning, bqconfig.SeverityWarning))
	assert.False(t, ShouldFailOn(bqconfig.SeverityInfo, bqconfig.SeverityWarning))
	assert.True(t, ShouldFailOn(bqconfig.SeverityInfo, bqconfig.SeverityInfo))
	assert.True(t, ShouldFailOn(bqconfig.SeverityHint, bqconfig.SeverityHint))
	assert.False(t, ShouldFailOn(bqconfig.SeverityOff, bqconfig.SeverityHint))
}

func TestDiagnosticsToFindingsAndWriteFormats(t *testing.T) {
	t.Parallel()

	diags := []linter.Diagnostic{
		{
			Code:     "BQP002",
			Severity: bqconfig.SeverityWarning,
			Range: linter.Range{
				Start: linter.Position{Line: 0, Character: 4},
				End:   linter.Position{Line: 0, Character: 10},
			},
			Message: "missing partition filter",
		},
	}

	findings := DiagnosticsToFindings("q.sql", "bqlint", diags)
	require.Len(t, findings, 1)
	assert.Equal(t, 1, findings[0].Line)
	assert.Equal(t, 5, findings[0].Column)
	assert.Equal(t, 1, findings[0].EndLine)
	assert.Equal(t, 11, findings[0].EndColumn)
	assert.Equal(t, "warning", findings[0].Severity)
	assert.Equal(t, "bqlint", findings[0].Source)

	var textBuf bytes.Buffer
	require.NoError(t, WriteFindings(&textBuf, FormatText, findings))
	assert.Equal(t, "q.sql:1:5: warning[BQP002]: missing partition filter\n", textBuf.String())

	var conciseBuf bytes.Buffer
	require.NoError(t, WriteFindings(&conciseBuf, FormatConcise, findings))
	assert.Equal(t, "q.sql:1:5: BQP002 missing partition filter\n", conciseBuf.String())

	var jsonBuf bytes.Buffer
	require.NoError(t, WriteFindings(&jsonBuf, FormatJSON, findings))
	var decoded []Finding
	require.NoError(t, json.Unmarshal(jsonBuf.Bytes(), &decoded))
	require.Len(t, decoded, 1)
	assert.Equal(t, "BQP002", decoded[0].Code)

	var cleanJSON bytes.Buffer
	require.NoError(t, WriteFindings(&cleanJSON, FormatJSON, nil))
	assert.Equal(t, "[]\n", cleanJSON.String())
}

func TestParseFormatAllSevenAndStructuredFlag(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		raw        string
		want       Format
		structured bool
	}{
		{"text", FormatText, false},
		{"concise", FormatConcise, false},
		{"full", FormatFull, false},
		{"json", FormatJSON, true},
		{"SARIF", FormatSARIF, true},
		{"github", FormatGitHub, true},
		{"gitlab", FormatGitLab, true},
	} {
		got, err := ParseFormat(tc.raw)
		require.NoError(t, err, "raw=%q", tc.raw)
		assert.Equal(t, tc.want, got)
		assert.Equal(t, tc.structured, got.IsStructured())
	}
}

func TestWriteReportFullSARIFGitHubGitLabAndAux(t *testing.T) {
	t.Parallel()

	findings := []Finding{
		{
			File:      "dir,special/q.sql",
			Line:      1,
			Column:    8,
			EndLine:   1,
			EndColumn: 16,
			Severity:  "warning",
			Code:      "CV04",
			Source:    "bqlint",
			Message:   "Use COUNT(*)\nline2:100%",
			RawSev:    bqconfig.SeverityWarning,
		},
		{
			File:      "dir,special/q.sql",
			Line:      1,
			Column:    22,
			EndLine:   1,
			EndColumn: 26,
			Severity:  "info",
			Code:      "AL03",
			Source:    "bqlint",
			Message:   "Unaliased expression",
			RawSev:    bqconfig.SeverityInfo,
		},
	}
	sources := map[string]string{
		"dir,special/q.sql": "SELECT COUNT(1) FROM t\n",
	}

	// Full format with source line + caret.
	var fullBuf bytes.Buffer
	require.NoError(t, WriteReport(&fullBuf, FormatFull, ReportData{
		Findings: findings[:1],
		Sources:  sources,
	}))
	assert.Contains(t, fullBuf.String(), "SELECT COUNT(1) FROM t")
	assert.Contains(t, fullBuf.String(), "^^^^^^^^")

	// SARIF 2.1.0 with rules and non-null empty results.
	var sarifBuf bytes.Buffer
	require.NoError(t, WriteReport(&sarifBuf, FormatSARIF, ReportData{
		ToolName:    "bqlint",
		ToolVersion: "1.2.3",
		Findings:    findings,
	}))
	var sarifDoc map[string]any
	require.NoError(t, json.Unmarshal(sarifBuf.Bytes(), &sarifDoc))
	assert.Equal(t, "2.1.0", sarifDoc["version"])
	runs := sarifDoc["runs"].([]any)
	run0 := runs[0].(map[string]any)
	driver := run0["tool"].(map[string]any)["driver"].(map[string]any)
	assert.NotEmpty(t, driver["rules"])
	assert.Len(t, run0["results"].([]any), 2)

	var emptySarif bytes.Buffer
	require.NoError(t, WriteReport(&emptySarif, FormatSARIF, ReportData{}))
	var emptySarifDoc map[string]any
	require.NoError(t, json.Unmarshal(emptySarif.Bytes(), &emptySarifDoc))
	emptyResults := emptySarifDoc["runs"].([]any)[0].(map[string]any)["results"]
	assert.NotNil(t, emptyResults)
	assert.Empty(t, emptyResults)

	// GitHub workflow commands with property/message escaping and exact title=CODE.
	var ghBuf bytes.Buffer
	require.NoError(t, WriteReport(&ghBuf, FormatGitHub, ReportData{Findings: findings}))
	ghText := ghBuf.String()
	assert.Contains(t, ghText, "::warning file=dir%2Cspecial/q.sql,line=1,col=8,endLine=1,endColumn=16,title=CV04::Use COUNT(*)%0Aline2:100%25\n")
	assert.Contains(t, ghText, "::notice file=dir%2Cspecial/q.sql,line=1,col=22,endLine=1,endColumn=26,title=AL03::Unaliased expression\n")

	var emptyGH bytes.Buffer
	require.NoError(t, WriteReport(&emptyGH, FormatGitHub, ReportData{}))
	assert.Empty(t, emptyGH.String())

	// GitLab Code Quality JSON array with deterministic unique fingerprints.
	var glBuf bytes.Buffer
	require.NoError(t, WriteReport(&glBuf, FormatGitLab, ReportData{Findings: findings}))
	var glIssues []map[string]any
	require.NoError(t, json.Unmarshal(glBuf.Bytes(), &glIssues))
	require.Len(t, glIssues, 2)
	assert.Equal(t, "CV04", glIssues[0]["check_name"])
	assert.Equal(t, "minor", glIssues[0]["severity"])
	assert.Equal(t, "info", glIssues[1]["severity"])
	assert.NotEmpty(t, glIssues[0]["fingerprint"])
	assert.NotEqual(t, glIssues[0]["fingerprint"], glIssues[1]["fingerprint"])

	var emptyGL bytes.Buffer
	require.NoError(t, WriteReport(&emptyGL, FormatGitLab, ReportData{}))
	assert.Equal(t, "[]\n", emptyGL.String())

	// Auxiliary summaries.
	var fixBuf bytes.Buffer
	require.NoError(t, WriteFixesSummary(&fixBuf, []FileFixSummary{{
		File:          "q.sql",
		AppliedByRule: map[string]int{"CV04": 2, "AL09": 1},
	}}))
	assert.Contains(t, fixBuf.String(), "Fixed 3 issue(s) across 1 file(s):")
	assert.Contains(t, fixBuf.String(), "CV04")
	assert.Contains(t, fixBuf.String(), "AL09")

	var statsBuf bytes.Buffer
	require.NoError(t, WriteStatistics(&statsBuf, findings))
	assert.Contains(t, statsBuf.String(), "1\tAL03")
	assert.Contains(t, statsBuf.String(), "1\tCV04")
}
