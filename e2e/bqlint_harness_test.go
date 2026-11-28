//go:build bqlint_e2e

package e2e_test

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var bqlintBin = sync.OnceValues(func() (string, error) {
	return buildBinary("bqlint")
})

func requireBqlint(t *testing.T) string {
	t.Helper()

	bin, err := bqlintBin()
	require.NoError(t, err, "build ./cmd/bqlint")

	return bin
}

// --- CLI Output Types & Parsers ---

type cliFinding struct {
	File      string `json:"file"`
	Line      int    `json:"line"`
	Column    int    `json:"column"`
	EndLine   int    `json:"endLine"`
	EndColumn int    `json:"endColumn"`
	Severity  string `json:"severity"`
	Code      string `json:"code"`
	Source    string `json:"source,omitempty"`
	Message   string `json:"message"`
}

func parseJSONFindings(t *testing.T, raw string) []cliFinding {
	t.Helper()

	trimmed := strings.TrimSpace(raw)
	require.True(t, strings.HasPrefix(trimmed, "["), "expected JSON array (never null), got: %q", raw)

	var findings []cliFinding
	require.NoError(t, json.Unmarshal([]byte(trimmed), &findings))

	return findings
}

type sarifMessage struct {
	Text string `json:"text"`
}

type sarifRule struct {
	ID               string        `json:"id"`
	Name             string        `json:"name,omitempty"`
	ShortDescription *sarifMessage `json:"shortDescription,omitempty"`
	HelpURI          string        `json:"helpUri,omitempty"`
}

type sarifDriver struct {
	Name  string      `json:"name"`
	Rules []sarifRule `json:"rules,omitempty"`
}

type sarifTool struct {
	Driver sarifDriver `json:"driver"`
}

type sarifArtifactLocation struct {
	URI string `json:"uri"`
}

type sarifRegion struct {
	StartLine   int `json:"startLine,omitempty"`
	StartColumn int `json:"startColumn,omitempty"`
	EndLine     int `json:"endLine,omitempty"`
	EndColumn   int `json:"endColumn,omitempty"`
}

type sarifPhysicalLocation struct {
	ArtifactLocation sarifArtifactLocation `json:"artifactLocation"`
	Region           *sarifRegion          `json:"region,omitempty"`
}

type sarifLocation struct {
	PhysicalLocation *sarifPhysicalLocation `json:"physicalLocation,omitempty"`
}

type sarifResult struct {
	RuleID    string          `json:"ruleId"`
	Level     string          `json:"level,omitempty"`
	Message   sarifMessage    `json:"message"`
	Locations []sarifLocation `json:"locations,omitempty"`
}

type sarifRun struct {
	Tool    sarifTool     `json:"tool"`
	Results []sarifResult `json:"results"`
}

type sarifReport struct {
	Schema  string     `json:"$schema,omitempty"`
	Version string     `json:"version"`
	Runs    []sarifRun `json:"runs"`
}

func parseSARIFReport(t *testing.T, raw string) sarifReport {
	t.Helper()

	var rep sarifReport
	require.NoError(t, json.Unmarshal([]byte(raw), &rep))
	require.Equal(t, "2.1.0", rep.Version)
	require.NotEmpty(t, rep.Runs)

	return rep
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

func parseGitLabReport(t *testing.T, raw string) []gitlabIssue {
	t.Helper()

	trimmed := strings.TrimSpace(raw)
	require.True(t, strings.HasPrefix(trimmed, "["), "expected GitLab JSON array, got: %q", raw)

	var issues []gitlabIssue
	require.NoError(t, json.Unmarshal([]byte(trimmed), &issues))

	return issues
}

type githubAnnotation struct {
	Level   string
	File    string
	Line    int
	Col     int
	EndLine int
	EndCol  int
	Title   string
	Message string
}

var githubAnnotationRe = regexp.MustCompile(`^::(error|warning|notice)(?:\s+(.*?))?::(.*)$`)

func parseGitHubAnnotations(t *testing.T, raw string) []githubAnnotation {
	t.Helper()

	var out []githubAnnotation

	for line := range strings.SplitSeq(raw, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}

		m := githubAnnotationRe.FindStringSubmatch(trimmed)
		require.NotNil(t, m, "invalid GitHub annotation line: %q", trimmed)

		ann := githubAnnotation{
			Level:   m[1],
			Message: m[3],
		}

		if m[2] != "" {
			for prop := range strings.SplitSeq(m[2], ",") {
				k, v, ok := strings.Cut(strings.TrimSpace(prop), "=")
				if !ok {
					continue
				}

				switch k {
				case "file":
					ann.File = v
				case "line":
					n, convErr := strconv.Atoi(v)
					require.NoError(t, convErr)
					ann.Line = n
				case "col":
					n, convErr := strconv.Atoi(v)
					require.NoError(t, convErr)
					ann.Col = n
				case "endLine":
					n, convErr := strconv.Atoi(v)
					require.NoError(t, convErr)
					ann.EndLine = n
				case "endColumn":
					n, convErr := strconv.Atoi(v)
					require.NoError(t, convErr)
					ann.EndCol = n
				case "title":
					ann.Title = v
				}
			}
		}

		out = append(out, ann)
	}

	return out
}

// --- LSP 3.17 Types & *lspClient Methods ---

const (
	diagTagUnnecessary = 1
	diagTagDeprecated  = 2
)

type lspCodeDescription struct {
	Href string `json:"href"`
}

// lspByteEdit is one UTF-8 byte replacement [S, E) inside Diagnostic.data.
type lspByteEdit struct {
	Start   int    `json:"s"`
	End     int    `json:"e"`
	NewText string `json:"t"`
}

type lspFixData struct {
	Title         string        `json:"title"`
	Applicability string        `json:"applicability"`
	Edits         []lspByteEdit `json:"edits"`
}

// lspDiagnosticFixData mirrors the DiagnosticFixData wire schema of
// lsp/PROTOCOL.md section 5.2. This suite was drafted before that schema
// existed and assumed {uri, version, ruleCode, fixTitle, edits, noqaEdit}
// with LSP ranges; the shipped payload uses short keys and byte offsets so
// large documents stay cheap to publish, and it is opaque to clients. Version
// is the schema version "v" (always 1), DocVersion the document version the
// offsets refer to, and RuleCode the diagnostic code.
type lspDiagnosticFixData struct {
	Version    int          `json:"v"`
	DocVersion int          `json:"docVersion"`
	RuleCode   string       `json:"code"`
	Fixes      []lspFixData `json:"fixes,omitempty"`
	Noqa       *lspByteEdit `json:"noqa,omitempty"`
}

type lspDiagnostic317 struct {
	Range           lspRange            `json:"range"`
	Severity        int                 `json:"severity,omitempty"`
	Code            any                 `json:"code,omitempty"`
	CodeDescription *lspCodeDescription `json:"codeDescription,omitempty"`
	Source          string              `json:"source,omitempty"`
	Message         string              `json:"message"`
	Tags            []int               `json:"tags,omitempty"`
	Data            json.RawMessage     `json:"data,omitempty"`
}

type lspVersionedTextDocID struct {
	URI     string `json:"uri"`
	Version *int   `json:"version"`
}

type lspTextDocumentEdit struct {
	TextDocument lspVersionedTextDocID `json:"textDocument"`
	Edits        []lspTextEdit         `json:"edits"`
}

type lspWorkspaceEdit struct {
	Changes         map[string][]lspTextEdit `json:"changes,omitempty"`
	DocumentChanges []lspTextDocumentEdit    `json:"documentChanges,omitempty"`
}

func (w lspWorkspaceEdit) editsForURI(uri string) []lspTextEdit {
	if edits, ok := w.Changes[uri]; ok {
		return edits
	}

	var out []lspTextEdit
	for _, dc := range w.DocumentChanges {
		if dc.TextDocument.URI == uri {
			out = append(out, dc.Edits...)
		}
	}

	return out
}

type lspCodeActionDisabled struct {
	Reason string `json:"reason"`
}

type lspCodeActionCommand struct {
	Title     string `json:"title"`
	Command   string `json:"command"`
	Arguments []any  `json:"arguments,omitempty"`
}

type lspCodeAction struct {
	Title       string                 `json:"title"`
	Kind        string                 `json:"kind,omitempty"`
	Diagnostics []lspDiagnostic317     `json:"diagnostics,omitempty"`
	IsPreferred bool                   `json:"isPreferred,omitempty"`
	Disabled    *lspCodeActionDisabled `json:"disabled,omitempty"`
	Edit        *lspWorkspaceEdit      `json:"edit,omitempty"`
	Command     *lspCodeActionCommand  `json:"command,omitempty"`
	Data        json.RawMessage        `json:"data,omitempty"`
}

//nolint:unparam // initOpts allows tests with and without custom initializationOptions
func (c *lspClient) initializeWithLintCaps(t *testing.T, workspaceDir string, initOpts any) map[string]any {
	t.Helper()

	rootURI := ""
	if workspaceDir != "" {
		rootURI = pathToURI(t, workspaceDir)
	}

	params := map[string]any{
		"processId": nil,
		"rootUri":   rootURI,
		"capabilities": map[string]any{
			// applyEdit: LSP 3.17 forbids a server from sending
			// workspace/applyEdit unless the client advertises it. The client
			// answers every server request (dispatchIncoming), so it declares
			// the capability that bqpls.applyFixAll needs.
			"workspace": map[string]any{
				"applyEdit":      true,
				"semanticTokens": map[string]any{"refreshSupport": true},
				"workspaceEdit":  map[string]any{"documentChanges": true},
			},
			"textDocument": map[string]any{
				"synchronization": map[string]any{
					"didSave":             true,
					"dynamicRegistration": false,
				},
				"publishDiagnostics": map[string]any{
					"tagSupport":             map[string]any{"valueSet": []int{diagTagUnnecessary, diagTagDeprecated}},
					"codeDescriptionSupport": true,
					"dataSupport":            true,
				},
				"codeAction": map[string]any{
					"codeActionLiteralSupport": map[string]any{
						"codeActionKind": map[string]any{
							"valueSet": []string{"quickfix", "source.fixAll", "source.fixAll.bqpls"},
						},
					},
					"isPreferredSupport": true,
					"disabledSupport":    true,
					"dataSupport":        true,
					"resolveSupport":     map[string]any{"properties": []string{"edit"}},
				},
				"formatting": map[string]any{},
			},
		},
	}
	if initOpts != nil {
		params["initializationOptions"] = initOpts
	}

	raw := c.call(t, "initialize", params)

	var result map[string]any
	require.NoError(t, json.Unmarshal(raw, &result))

	c.notify(t, "initialized", map[string]any{})

	return result
}

//nolint:unparam // timeout parameter allows per-test deadline tuning
func (c *lspClient) waitDiagnostics317(t *testing.T, uri string, afterIdx int, timeout time.Duration) (int, []lspDiagnostic317, json.RawMessage) {
	t.Helper()

	deadline := time.Now().Add(timeout)

	for {
		c.stateMu.Lock()
		for i := afterIdx; i < len(c.diags); i++ {
			if c.diags[i].URI == uri {
				ev := c.diags[i]
				c.stateMu.Unlock()

				if len(ev.RawDiagnostics) == 0 || string(ev.RawDiagnostics) == "null" {
					return i + 1, nil, ev.RawDiagnostics
				}

				var diags []lspDiagnostic317
				require.NoError(t, json.Unmarshal(ev.RawDiagnostics, &diags))

				return i + 1, diags, ev.RawDiagnostics
			}
		}
		c.stateMu.Unlock()

		rem := time.Until(deadline)
		if rem <= 0 {
			t.Fatalf("timed out waiting for publishDiagnostics on %s (afterIdx=%d); stderr:\n%s", uri, afterIdx, c.stderrString())
		}

		select {
		case <-c.notifyCh:
		case <-c.doneCh:
			t.Fatalf("LSP server exited while waiting for publishDiagnostics (readErr=%q); stderr:\n%s", c.readError(), c.stderrString())
		case <-time.After(rem):
		}
	}
}

// waitDiagnostics317Until returns the first publish for uri after afterIdx
// whose diagnostics satisfy ok. A server may still deliver publishes from an
// analysis that started before the change under test; clients keep only the
// latest, so tests must wait for the expected state, not the next publish.
func (c *lspClient) waitDiagnostics317Until(
	t *testing.T,
	uri string,
	afterIdx int,
	timeout time.Duration,
	ok func([]lspDiagnostic317) bool,
) []lspDiagnostic317 {
	t.Helper()

	deadline := time.Now().Add(timeout)
	idx := afterIdx

	for {
		next, diags, _ := c.waitDiagnostics317(t, uri, idx, time.Until(deadline))
		if ok(diags) {
			return diags
		}

		idx = next
	}
}

func (c *lspClient) codeAction(t *testing.T, uri string, rng lspRange, diags []lspDiagnostic317, only ...string) ([]lspCodeAction, *rpcError) {
	t.Helper()

	if diags == nil {
		diags = []lspDiagnostic317{}
	}

	ctxObj := map[string]any{
		"diagnostics": diags,
	}
	if len(only) > 0 {
		ctxObj["only"] = only
	}

	raw, rpcErr := c.callRaw(t, "textDocument/codeAction", map[string]any{
		"textDocument": map[string]any{"uri": uri},
		"range":        rng,
		"context":      ctxObj,
	})
	if rpcErr != nil {
		return nil, rpcErr
	}

	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil, nil
	}

	var actions []lspCodeAction
	require.NoError(t, json.Unmarshal(raw, &actions))

	return actions, nil
}

func (c *lspClient) resolveCodeAction(t *testing.T, action lspCodeAction) (lspCodeAction, *rpcError) {
	t.Helper()

	raw, rpcErr := c.callRaw(t, "codeAction/resolve", action)
	if rpcErr != nil {
		return lspCodeAction{}, rpcErr
	}

	var resolved lspCodeAction
	require.NoError(t, json.Unmarshal(raw, &resolved))

	return resolved, nil
}

func (c *lspClient) executeCommand(t *testing.T, command string, args ...any) (json.RawMessage, *rpcError) {
	t.Helper()

	params := map[string]any{
		"command": command,
	}
	if len(args) > 0 {
		params["arguments"] = args
	}

	return c.callRaw(t, "workspace/executeCommand", params)
}

// --- Cache Inspection Helpers (lint_cache.db vs cache.db) ---

type lintCacheStats struct {
	Tables       []string
	EntryCount   int
	SchemaHashes [][]byte
}

func lintCacheExists(cacheDir string) bool {
	_, err := os.Stat(filepath.Join(cacheDir, "lint_cache.db"))

	return err == nil
}

func catalogCacheExists(cacheDir string) bool {
	_, err := os.Stat(filepath.Join(cacheDir, "cache.db"))

	return err == nil
}

func inspectLintCacheDB(t *testing.T, cacheDir string) lintCacheStats {
	t.Helper()

	dbPath := filepath.Join(cacheDir, "lint_cache.db")
	_, statErr := os.Stat(dbPath)
	require.NoError(t, statErr, "expected lint_cache.db at %s", dbPath)

	db, err := sql.Open("sqlite", dbPath)
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()

	rows, err := db.QueryContext(t.Context(), `SELECT name FROM sqlite_master WHERE type = 'table' ORDER BY name`)
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()

	var stats lintCacheStats
	for rows.Next() {
		var name string
		require.NoError(t, rows.Scan(&name))
		stats.Tables = append(stats.Tables, name)
	}
	require.NoError(t, rows.Err())

	if len(stats.Tables) == 0 {
		return stats
	}

	hasFileCache := slices.Contains(stats.Tables, "lint_file_cache")

	if hasFileCache {
		entryRows, qErr := db.QueryContext(t.Context(), `SELECT schema_hash FROM lint_file_cache`)
		require.NoError(t, qErr)
		defer func() { require.NoError(t, entryRows.Close()) }()

		for entryRows.Next() {
			var sh []byte
			require.NoError(t, entryRows.Scan(&sh))
			stats.EntryCount++
			stats.SchemaHashes = append(stats.SchemaHashes, sh)
		}
		require.NoError(t, entryRows.Err())
	}

	return stats
}

// --- Portable Corpus Loader Helpers ---

type corpusFile struct {
	Name    string
	AbsPath string
	Content string
}

func corpusDir(t *testing.T) string {
	t.Helper()

	root, err := repoRoot()
	require.NoError(t, err, "locate repo root")

	dir := filepath.Join(root, "e2e", "testdata", "bqlint_corpus")
	info, statErr := os.Stat(dir)
	require.NoError(t, statErr, "stat corpus dir %s", dir)
	require.True(t, info.IsDir(), "expected corpus dir %s to be a directory", dir)

	return dir
}

func loadCorpusFiles(t *testing.T, subdir string) []corpusFile {
	t.Helper()

	dir := filepath.Join(corpusDir(t), subdir)
	entries, err := os.ReadDir(dir)
	require.NoError(t, err, "read corpus subdir %s", dir)

	files := make([]corpusFile, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}

		absPath := filepath.Join(dir, entry.Name())
		data, readErr := os.ReadFile(absPath)
		require.NoError(t, readErr, "read corpus file %s", absPath)

		files = append(files, corpusFile{
			Name:    entry.Name(),
			AbsPath: absPath,
			Content: string(data),
		})
	}

	sort.Slice(files, func(i, j int) bool {
		return files[i].Name < files[j].Name
	})

	return files
}

// --- Self-Test Exercising Harness Parsers, Cache Helpers & Corpus Counts ---

func TestBqlintHarnessHelpers(t *testing.T) {
	t.Parallel()

	t.Run("cli_parsers", func(t *testing.T) {
		t.Parallel()

		findings := parseJSONFindings(t, `[{"file":"q.sql","line":1,"column":8,"endLine":1,"endColumn":9,"severity":"warning","code":"BQP004","source":"bqlint","message":"SELECT *"}]`)
		require.Len(t, findings, 1)
		assert.Equal(t, "q.sql", findings[0].File)
		assert.Equal(t, "BQP004", findings[0].Code)
		assert.Equal(t, "bqlint", findings[0].Source)
		assert.Empty(t, parseJSONFindings(t, "[]"))

		sarifRaw := `{
			"$schema": "https://json.schemastore.org/sarif-2.1.0.json",
			"version": "2.1.0",
			"runs": [{
				"tool": {"driver": {"name": "bqlint", "rules": [{"id": "CV04", "name": "count-rows-style", "shortDescription": {"text": "Use COUNT(*)"}, "helpUri": "https://example.invalid/CV04"}]}},
				"results": [{"ruleId": "CV04", "level": "warning", "message": {"text": "Use COUNT(*)"}, "locations": [{"physicalLocation": {"artifactLocation": {"uri": "q.sql"}, "region": {"startLine": 1, "startColumn": 8, "endLine": 1, "endColumn": 16}}}]}]
			}]
		}`
		rep := parseSARIFReport(t, sarifRaw)
		assert.Contains(t, rep.Schema, "sarif-2.1.0")
		require.Len(t, rep.Runs[0].Tool.Driver.Rules, 1)
		assert.Equal(t, "count-rows-style", rep.Runs[0].Tool.Driver.Rules[0].Name)
		assert.Equal(t, "Use COUNT(*)", rep.Runs[0].Tool.Driver.Rules[0].ShortDescription.Text)
		assert.Contains(t, rep.Runs[0].Tool.Driver.Rules[0].HelpURI, "CV04")
		require.Len(t, rep.Runs[0].Results, 1)
		loc := rep.Runs[0].Results[0].Locations[0].PhysicalLocation
		assert.Equal(t, "q.sql", loc.ArtifactLocation.URI)
		assert.Equal(t, 8, loc.Region.StartColumn)
		assert.Equal(t, 1, loc.Region.EndLine)
		assert.Equal(t, 16, loc.Region.EndColumn)

		gl := parseGitLabReport(t, `[{"description":"Use COUNT(*)","check_name":"CV04","fingerprint":"abc123","severity":"minor","location":{"path":"q.sql","lines":{"begin":1}}}]`)
		require.Len(t, gl, 1)
		assert.Equal(t, "CV04", gl[0].CheckName)
		assert.Equal(t, "q.sql", gl[0].Location.Path)
		assert.Equal(t, 1, gl[0].Location.Lines.Begin)

		anns := parseGitHubAnnotations(t, "::warning file=q.sql,line=1,col=8,endLine=1,endColumn=16,title=CV04::Prefer COUNT(*)\n::error file=dir:sub/q.sql,line=2,title=BQP001: require-partition-filter::Missing partition filter: add WHERE\n")
		require.Len(t, anns, 2)
		assert.Equal(t, "warning", anns[0].Level)
		assert.Equal(t, "q.sql", anns[0].File)
		assert.Equal(t, 1, anns[0].Line)
		assert.Equal(t, 8, anns[0].Col)
		assert.Equal(t, 1, anns[0].EndLine)
		assert.Equal(t, 16, anns[0].EndCol)
		assert.Equal(t, "CV04", anns[0].Title)
		assert.Equal(t, "Prefer COUNT(*)", anns[0].Message)
		assert.Equal(t, "error", anns[1].Level)
		assert.Equal(t, "dir:sub/q.sql", anns[1].File)
		assert.Equal(t, 2, anns[1].Line)
		assert.Equal(t, "BQP001: require-partition-filter", anns[1].Title)
		assert.Equal(t, "Missing partition filter: add WHERE", anns[1].Message)
	})

	t.Run("lsp317_types", func(t *testing.T) {
		t.Parallel()

		ver := 2
		uri := "file:///tmp/test.sql"
		edit := lspTextEdit{
			Range:   lspRange{Start: lspPosition{Line: 0, Character: 7}, End: lspPosition{Line: 0, Character: 15}},
			NewText: "COUNT(*)",
		}
		we := lspWorkspaceEdit{
			DocumentChanges: []lspTextDocumentEdit{
				{
					TextDocument: lspVersionedTextDocID{URI: uri, Version: &ver},
					Edits:        []lspTextEdit{edit},
				},
			},
		}
		assert.Len(t, we.editsForURI(uri), 1)
		assert.Equal(t, ver, *we.DocumentChanges[0].TextDocument.Version)

		weChanges := lspWorkspaceEdit{
			Changes: map[string][]lspTextEdit{uri: {edit}},
		}
		assert.Len(t, weChanges.editsForURI(uri), 1)

		act := lspCodeAction{
			Title:       "Fix CV04",
			Kind:        "quickfix",
			IsPreferred: true,
			Disabled:    &lspCodeActionDisabled{Reason: "none"},
			Command:     &lspCodeActionCommand{Title: "Explain", Command: "bqpls.explainRule", Arguments: []any{"CV04"}},
			Data:        json.RawMessage(`{"v":1,"docVersion":2,"code":"CV04","fixes":[{"title":"CV04: Use COUNT(*)","applicability":"safe","edits":[{"s":13,"e":14,"t":"*"}]}],"noqa":{"s":26,"e":26,"t":" -- noqa: CV04"}}`),
		}
		assert.Equal(t, "none", act.Disabled.Reason)
		assert.Equal(t, "bqpls.explainRule", act.Command.Command)

		var fixData lspDiagnosticFixData
		require.NoError(t, json.Unmarshal(act.Data, &fixData))
		assert.Equal(t, 1, fixData.Version)
		assert.Equal(t, 2, fixData.DocVersion)
		assert.Equal(t, "CV04", fixData.RuleCode)
		require.Len(t, fixData.Fixes, 1)
		assert.Equal(t, "CV04: Use COUNT(*)", fixData.Fixes[0].Title)
		assert.Equal(t, "safe", fixData.Fixes[0].Applicability)
		assert.Equal(t, lspByteEdit{Start: 13, End: 14, NewText: "*"}, fixData.Fixes[0].Edits[0])
		require.NotNil(t, fixData.Noqa)
		assert.Equal(t, " -- noqa: CV04", fixData.Noqa.NewText)
	})

	t.Run("cache_helpers", func(t *testing.T) {
		t.Parallel()

		cacheDir := t.TempDir()
		assert.False(t, lintCacheExists(cacheDir))
		assert.False(t, catalogCacheExists(cacheDir))

		dbPath := filepath.Join(cacheDir, "lint_cache.db")
		db, err := sql.Open("sqlite", dbPath)
		require.NoError(t, err)
		defer func() { require.NoError(t, db.Close()) }()

		_, execErr := db.ExecContext(t.Context(), `
			CREATE TABLE lint_file_cache (
				path_key TEXT PRIMARY KEY,
				schema_hash BLOB NOT NULL
			);
			INSERT INTO lint_file_cache (path_key, schema_hash) VALUES ('a.sql', X'DEADBEEF');
		`)
		require.NoError(t, execErr)

		assert.True(t, lintCacheExists(cacheDir))
		assert.False(t, catalogCacheExists(cacheDir))

		stats := inspectLintCacheDB(t, cacheDir)
		assert.Equal(t, []string{"lint_file_cache"}, stats.Tables)
		assert.Equal(t, 1, stats.EntryCount)
		require.Len(t, stats.SchemaHashes, 1)
		assert.Equal(t, []byte{0xDE, 0xAD, 0xBE, 0xEF}, stats.SchemaHashes[0])
	})

	t.Run("corpus_counts", func(t *testing.T) {
		t.Parallel()

		dir := corpusDir(t)
		cfgBytes, err := os.ReadFile(filepath.Join(dir, "dot_bqfmt.toml"))
		require.NoError(t, err)
		assert.Contains(t, string(cfgBytes), "default_style")

		antiPatterns := loadCorpusFiles(t, "anti_patterns")
		compliant := loadCorpusFiles(t, "compliant")
		examples := loadCorpusFiles(t, "examples")
		schemas := loadCorpusFiles(t, "schemas")
		schemasStrict := loadCorpusFiles(t, "schemas_strict")

		assert.Len(t, antiPatterns, 27)
		assert.Len(t, compliant, 27)
		assert.Len(t, examples, 7)
		assert.Len(t, schemas, 42)
		assert.Len(t, schemasStrict, 1)

		for _, ap := range antiPatterns {
			assert.NotEmpty(t, ap.AbsPath)
			assert.NotEmpty(t, ap.Content)
		}
	})
}
