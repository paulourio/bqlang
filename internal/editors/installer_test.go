package editors_test

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/internal/analysis"
	"github.com/paulourio/bqlang/internal/editors"
)

func TestNormalizeSemver(t *testing.T) {
	t.Parallel()

	cases := []struct {
		in   string
		want string
	}{
		{in: "", want: "0.1.0"},
		{in: "dev", want: "0.1.0"},
		{in: "(devel)", want: "0.1.0"},
		{in: "dev+abc123-dirty", want: "0.1.0"},
		{in: "v0.2.3", want: "0.2.3"},
		{in: "V1.4.0+meta", want: "1.4.0"},
		{in: "2.10.5-rc1", want: "2.10.5"},
		{in: "1.2", want: "0.1.0"},
		{in: "1.x.3", want: "0.1.0"},
	}

	for _, tc := range cases {
		assert.Equal(t, tc.want, editors.NormalizeSemver(tc.in), "input %q", tc.in)
	}
}

func TestParseExportTarget(t *testing.T) {
	t.Parallel()

	tgt, err := editors.ParseExportTarget("vsix")
	require.NoError(t, err)
	assert.Equal(t, editors.TargetVSIX, tgt)

	tgt, err = editors.ParseExportTarget("vscode-dir")
	require.NoError(t, err)
	assert.Equal(t, editors.TargetVSCodeDir, tgt)

	tgt, err = editors.ParseExportTarget("nvim")
	require.NoError(t, err)
	assert.Equal(t, editors.TargetNeovim, tgt)

	_, err = editors.ParseExportTarget("unknown")
	require.ErrorIs(t, err, editors.ErrInvalidExportTarget)
}

func TestBuildVSIXDeterministicAndValid(t *testing.T) {
	t.Parallel()

	opts := editors.Options{
		Version: "dev+abc123",
		BinPath: "/custom/bin/bqpls",
	}

	b1, err := editors.BuildVSIX(opts)
	require.NoError(t, err)
	b2, err := editors.BuildVSIX(opts)
	require.NoError(t, err)

	assert.Equal(t, sha256.Sum256(b1), sha256.Sum256(b2), "VSIX bytes must be deterministic")

	zr, err := zip.NewReader(bytes.NewReader(b1), int64(len(b1)))
	require.NoError(t, err)

	entries := make(map[string][]byte, len(zr.File))
	for _, f := range zr.File {
		rc, openErr := f.Open()
		require.NoError(t, openErr)
		var buf bytes.Buffer
		_, readErr := buf.ReadFrom(rc)
		_ = rc.Close()
		require.NoError(t, readErr)
		entries[f.Name] = buf.Bytes()
	}

	required := []string{
		"[Content_Types].xml",
		"extension.vsixmanifest",
		"extension/package.json",
		"extension/language-configuration.json",
		"extension/syntaxes/bqlang.tmLanguage.json",
		"extension/extension.js",
	}
	for _, name := range required {
		_, ok := entries[name]
		assert.True(t, ok, "missing VSIX entry %s", name)
	}

	var ctDoc any
	ctXML := string(entries["[Content_Types].xml"])
	require.NoError(t, xml.Unmarshal(entries["[Content_Types].xml"], &ctDoc))
	assert.Contains(t, ctXML, `Extension="json"`)
	assert.Contains(t, ctXML, `Extension="js"`)
	assert.Contains(t, ctXML, `Extension="vsixmanifest"`)
	assert.NotContains(t, ctXML, `Extension=".`)

	var manifestDoc any
	manifestXML := string(entries["extension.vsixmanifest"])
	require.NoError(t, xml.Unmarshal(entries["extension.vsixmanifest"], &manifestDoc))
	assert.Contains(t, manifestXML, "paulourio")
	assert.Contains(t, manifestXML, "bqlang")
	assert.Contains(t, manifestXML, "Microsoft.VisualStudio.Code")
	assert.Contains(t, manifestXML, `Version="0.1.0"`)

	var pkg map[string]any
	require.NoError(t, json.Unmarshal(entries["extension/package.json"], &pkg))
	assert.Equal(t, "bqlang", pkg["name"])
	assert.Equal(t, "paulourio", pkg["publisher"])
	assert.Equal(t, "0.1.0", pkg["version"])

	pkgStr := string(entries["extension/package.json"])
	for _, ext := range []string{".bql", ".sql", ".bql.j2", ".sql.j2", ".bql.tpl", ".sql.tpl"} {
		assert.Contains(t, pkgStr, ext)
	}
	assert.Contains(t, pkgStr, "semanticTokenModifiers")
	assert.Contains(t, pkgStr, "partitioned")
	assert.Contains(t, pkgStr, "clustered")
	assert.Contains(t, pkgStr, "pseudo")
	assert.Contains(t, pkgStr, "semanticTokenScopes")
	for _, setting := range []string{
		"bqpls.defaultProject",
		"bqpls.defaultDataset",
		"bqpls.schemaDirs",
		"bqpls.bigqueryApiEnabled",
		"bqpls.gcloudPath",
		"bqpls.cacheDir",
		"bqpls.cacheTtlSeconds",
		"bqpls.projectCacheTtlSeconds",
		"bqpls.diagnosticsEnabled",
		"bqpls.requirePartitionFilterSeverity",
		"bqpls.costEstimationEnabled",
		"bqpls.costCodeLensEnabled",
		"bqpls.costStatusBarEnabled",
		"bqpls.costHoverEnabled",
		"bqpls.costDiagnosticSeverity",
		"bqpls.costWarningThresholdBytes",
		"bqpls.costWarningThresholdUsd",
		"bqpls.costPricePerTibUsd",
		"bqpls.costCurrencySymbol",
		"bqpls.costDryRunDebounceMs",
		"bqpls.refreshCost",
		"bqpls.fixAll",
		"bqpls.lint.fixOnSave",
	} {
		assert.Contains(t, pkgStr, setting)
	}

	var langCfg map[string]any
	require.NoError(t, json.Unmarshal(entries["extension/language-configuration.json"], &langCfg))

	extJS := string(entries["extension/extension.js"])
	assert.Contains(t, extJS, `"/custom/bin/bqpls"`)
	assert.NotContains(t, extJS, `"__BQPLS_BIN_PATH__"`)
	assert.Contains(t, extJS, "initializationOptions")
	assert.Contains(t, extJS, "workspace/didChangeConfiguration")
	assert.Contains(t, extJS, "registerSignatureHelpProvider")
	assert.Contains(t, extJS, "textDocument/signatureHelp")
	assert.Contains(t, extJS, "registerCodeLensProvider")
	assert.Contains(t, extJS, "textDocument/codeLens")
	assert.Contains(t, extJS, "workspace/codeLens/refresh")
	assert.Contains(t, extJS, "bqpls/queryCost")
	assert.Contains(t, extJS, "bqpls/refreshCost")
	assert.Contains(t, extJS, "createStatusBarItem")

	// LSP 3.17 lint integration: capabilities, quick fixes, fix-all, and save hooks.
	for _, want := range []string{
		"tagSupport",
		"codeDescriptionSupport",
		"dataSupport",
		"resolveSupport",
		"codeActionLiteralSupport",
		"documentChanges",
		"registerCodeActionsProvider",
		"resolveCodeAction",
		"textDocument/codeAction",
		"codeAction/resolve",
		"workspace/executeCommand",
		"bqpls.applyFixAll",
		"workspace/applyEdit",
		"vscode.DiagnosticTag.Unnecessary",
		"vscode.DiagnosticTag.Deprecated",
		"rawDiagnostics.get(d)",
		"onWillSaveTextDocument",
		"lint.fixOnSave",
		"source.fixAll",
	} {
		assert.Contains(t, extJS, want)
	}

	// Every command the extension registers is contributed in package.json and
	// vice versa, so the command palette never lists a dead entry.
	var contrib struct {
		Contributes struct {
			Commands []struct {
				Command string `json:"command"`
			} `json:"commands"`
			Configuration struct {
				Properties map[string]json.RawMessage `json:"properties"`
			} `json:"configuration"`
		} `json:"contributes"`
	}
	require.NoError(t, json.Unmarshal(entries["extension/package.json"], &contrib))

	declared := make([]string, 0, len(contrib.Contributes.Commands))
	for _, c := range contrib.Contributes.Commands {
		declared = append(declared, c.Command)
	}

	var registered []string
	for _, m := range regexp.MustCompile(`registerCommand\('([^']+)'`).FindAllStringSubmatch(extJS, -1) {
		registered = append(registered, m[1])
	}
	assert.ElementsMatch(t, declared, registered)

	// Lint settings read by the extension are declared, and none leak into the
	// server settings payload (LSP_SETTING_KEYS).
	assert.Contains(t, contrib.Contributes.Configuration.Properties, "bqpls.lint.fixOnSave")
	keysBlock := regexp.MustCompile(`(?s)const LSP_SETTING_KEYS = \[(.*?)\];`).FindStringSubmatch(extJS)
	require.Len(t, keysBlock, 2)
	assert.NotContains(t, keysBlock[1], "lint.")
}

func TestTextMateGrammarRE2AndSamples(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	require.NoError(t, editors.Export(editors.TargetVSCodeDir, dir, editors.Options{}))

	raw, err := os.ReadFile(filepath.Join(dir, "syntaxes", "bqlang.tmLanguage.json"))
	require.NoError(t, err)

	var grammar map[string]any
	require.NoError(t, json.Unmarshal(raw, &grammar))
	assert.Equal(t, "source.bqlang", grammar["scopeName"])

	var patterns []string
	collectTMPatterns(grammar, &patterns)
	require.NotEmpty(t, patterns)

	forbidden := []string{"(?=", "(?!", "(?<=", "(?<!", "*+", "++", "?+", "(?>", `\1`, `\G`, `\K`}
	compiled := make([]*regexp.Regexp, 0, len(patterns))
	for _, pat := range patterns {
		for _, bad := range forbidden {
			assert.NotContains(t, pat, bad, "pattern %q contains forbidden construct %q", pat, bad)
		}

		re, compErr := regexp.Compile(pat)
		require.NoError(t, compErr, "RE2 compile failed for %q", pat)
		compiled = append(compiled, re)
	}

	samples := []struct {
		text      string
		minPrefix int
	}{
		{text: "-- line comment", minPrefix: 2},
		{text: "# hash comment", minPrefix: 1},
		{text: "// slash comment", minPrefix: 2},
		{text: "/* block comment */", minPrefix: 2},
		{text: "{# jinja comment #}", minPrefix: 2},
		{text: "{{ ref('orders') }}", minPrefix: 2},
		{text: "{% if is_incremental() %}", minPrefix: 2},
		{text: "{% raw %} literal {% endraw %}", minPrefix: 2},
		{text: "|>", minPrefix: 2},
		{text: "r'raw_str'", minPrefix: 2},
		{text: "'''triple'''", minPrefix: 3},
		{text: "@query_param", minPrefix: 2},
		{text: "@@system_var", minPrefix: 2},
	}

	for _, s := range samples {
		matched := false
		for _, re := range compiled {
			loc := re.FindStringIndex(s.text)
			if loc != nil && loc[0] == 0 && loc[1] >= s.minPrefix {
				matched = true

				break
			}
		}

		assert.True(t, matched, "no RE2 pattern matched prefix of %q", s.text)
	}

	// Verify dual-role function-vs-keyword disambiguation and ordering (#dual-role-functions -> #keywords -> #builtins).
	topPatterns, ok := grammar["patterns"].([]any)
	require.True(t, ok)
	idxDual, idxKw, idxBuiltin := -1, -1, -1
	for i, item := range topPatterns {
		m, isMap := item.(map[string]any)
		if !isMap {
			continue
		}
		switch m["include"] {
		case "#dual-role-functions":
			idxDual = i
		case "#keywords":
			idxKw = i
		case "#builtins":
			idxBuiltin = i
		}
	}
	require.GreaterOrEqual(t, idxDual, 0)
	require.Greater(t, idxKw, idxDual, "#dual-role-functions must precede #keywords")
	require.Greater(t, idxBuiltin, idxKw, "#keywords must precede #builtins")

	repo, ok := grammar["repository"].(map[string]any)
	require.True(t, ok)
	dualRepo := repo["dual-role-functions"].(map[string]any)["patterns"].([]any)[0].(map[string]any)
	dualRe := regexp.MustCompile(dualRepo["match"].(string))
	assert.Equal(t, "LEFT", dualRe.FindStringSubmatch("LEFT(s, 2)")[1])
	assert.Nil(t, dualRe.FindStringSubmatch("LEFT JOIN u"))
	assert.Equal(t, "LOG", dualRe.FindStringSubmatch("LOG(10)")[1])
	assert.Nil(t, dualRe.FindStringSubmatch("|> LOG"))
	assert.Equal(t, "REPLACE", dualRe.FindStringSubmatch("REPLACE(s, 'a', 'b')")[1])
	assert.Nil(t, dualRe.FindStringSubmatch("CREATE OR REPLACE TABLE t"))
}

func TestExtensionJSWhitelistLegendAndSyntax(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	require.NoError(t, editors.Export(editors.TargetVSCodeDir, dir, editors.Options{BinPath: ""}))

	jsPath := filepath.Join(dir, "extension.js")
	raw, err := os.ReadFile(jsPath)
	require.NoError(t, err)
	jsStr := string(raw)

	allowed := map[string]bool{
		"vscode":        true,
		"child_process": true,
		"path":          true,
		"fs":            true,
		"os":            true,
		"util":          true,
		"process":       true,
		"events":        true,
		"stream":        true,
	}

	reqRe := regexp.MustCompile(`require\(\s*['"]([^'"]+)['"]\s*\)`)
	matches := reqRe.FindAllStringSubmatch(jsStr, -1)
	require.NotEmpty(t, matches)

	for _, m := range matches {
		mod := strings.TrimPrefix(m[1], "node:")
		assert.True(t, allowed[mod], "unexpected require(%q)", m[1])
	}

	legend := analysis.DefaultSemanticTokensLegend()
	for _, tt := range legend.TokenTypes {
		assert.Contains(t, jsStr, "'"+tt+"'")
	}
	for _, mod := range legend.TokenModifiers {
		assert.Contains(t, jsStr, "'"+mod+"'")
	}

	assert.Contains(t, jsStr, "Number.isInteger(triggerContext.triggerKind)")
	assert.Contains(t, jsStr, "triggerContext.triggerKind + 1")
	assert.Contains(t, jsStr, "/^content-length:")

	if nodeBin, lookErr := exec.LookPath("node"); lookErr == nil {
		cmd := exec.CommandContext(t.Context(), nodeBin, "--check", jsPath)
		out, runErr := cmd.CombinedOutput()
		require.NoError(t, runErr, "node --check failed:\n%s", string(out))
	}
}

func TestExportAllTargetsAndValidation(t *testing.T) {
	t.Parallel()

	ws := t.TempDir()

	vsixPath := filepath.Join(ws, "out", "bqlang.vsix")
	require.NoError(t, editors.Export(editors.TargetVSIX, vsixPath, editors.Options{Version: "1.2.3"}))
	_, err := os.Stat(vsixPath)
	require.NoError(t, err)

	vscDir := filepath.Join(ws, "vscode")
	require.NoError(t, editors.Export(editors.TargetVSCodeDir, vscDir, editors.Options{BinPath: "/tmp/bqpls"}))
	for _, rel := range []string{"package.json", "language-configuration.json", filepath.Join("syntaxes", "bqlang.tmLanguage.json"), "extension.js"} {
		_, statErr := os.Stat(filepath.Join(vscDir, rel))
		require.NoError(t, statErr)
	}

	nvimDir := filepath.Join(ws, "nvim")
	require.NoError(t, editors.Export(editors.TargetNeovim, nvimDir, editors.Options{}))
	for _, rel := range []string{
		filepath.Join("ftdetect", "bqlang.lua"),
		filepath.Join("ftplugin", "bqlang.lua"),
		filepath.Join("syntax", "bqlang.vim"),
		filepath.Join("plugin", "bqpls.lua"),
		filepath.Join("lua", "bqpls", "init.lua"),
	} {
		_, statErr := os.Stat(filepath.Join(nvimDir, rel))
		require.NoError(t, statErr)
	}

	initLua, err := os.ReadFile(filepath.Join(nvimDir, "lua", "bqpls", "init.lua"))
	require.NoError(t, err)
	assert.Contains(t, string(initLua), `local stamped_bin_path = ""`)

	require.ErrorIs(t, editors.Export(editors.TargetVSIX, "", editors.Options{}), editors.ErrInvalidExportPath)
	require.ErrorIs(t, editors.Export(editors.ExportTarget("bad"), filepath.Join(ws, "x"), editors.Options{}), editors.ErrInvalidExportTarget)
}

func TestInstallKiroAndVSCodeHeadlessFallback(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", "/nonexistent")

	require.NoError(t, editors.InstallKiro(t.Context(), editors.Options{
		Version: "0.1.0",
		BinPath: "/usr/local/bin/bqpls",
	}))

	kiroPkg := filepath.Join(home, ".kiro", "extensions", "paulourio.bqlang-0.1.0", "package.json")
	_, err := os.Stat(kiroPkg)
	require.NoError(t, err)

	require.NoError(t, editors.InstallVSCode(t.Context(), editors.Options{
		Version: "0.1.0",
		BinPath: "/usr/local/bin/bqpls",
	}))

	vscPkg := filepath.Join(home, ".vscode", "extensions", "paulourio.bqlang-0.1.0", "package.json")
	_, err = os.Stat(vscPkg)
	require.NoError(t, err)
}

func TestInstallNeovimXDGAndFallback(t *testing.T) {
	home := t.TempDir()
	xdg := t.TempDir()

	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", xdg)

	require.NoError(t, editors.InstallNeovim(editors.Options{BinPath: `/opt/"bqpls"\bin`}))

	packDir := filepath.Join(xdg, "nvim", "site", "pack", "bqlang", "start", "bqpls.nvim")
	initData, err := os.ReadFile(filepath.Join(packDir, "lua", "bqpls", "init.lua"))
	require.NoError(t, err)
	assert.Contains(t, string(initData), `"/opt/\"bqpls\"\\bin"`)
	assert.Contains(t, string(initData), "vim.lsp.start")
	assert.Contains(t, string(initData), "@lsp.mod.partitioned.bqlang")
	assert.Contains(t, string(initData), "@lsp.mod.clustered.bqlang")
	assert.Contains(t, string(initData), "bqpls/queryCost")
	assert.Contains(t, string(initData), "M.statusline")
	assert.Contains(t, string(initData), "M.query_cost")
	assert.Contains(t, string(initData), "M.refresh_cost")
	assert.Contains(t, string(initData), "BqplsRefreshCost")
	assert.Contains(t, string(initData), "BqplsFixAll")
	assert.Contains(t, string(initData), "function M.fix_all(")
	assert.Contains(t, string(initData), "source.fixAll.bqpls")
	assert.Contains(t, string(initData), "BufWritePre")
	assert.Contains(t, string(initData), "fix_on_save")

	// Verify idempotent atomic overwrite on repeat install.
	require.NoError(t, editors.InstallNeovim(editors.Options{BinPath: "/usr/bin/bqpls"}))

	// Verify empty XDG_DATA_HOME falls back to ~/.local/share.
	t.Setenv("XDG_DATA_HOME", "")
	require.NoError(t, editors.InstallNeovim(editors.Options{BinPath: "/usr/bin/bqpls"}))

	fallbackInit := filepath.Join(home, ".local", "share", "nvim", "site", "pack", "bqlang", "start", "bqpls.nvim", "lua", "bqpls", "init.lua")
	_, err = os.Stat(fallbackInit)
	require.NoError(t, err)
}

func TestInstallNeovimSyntaxGroups(t *testing.T) {
	nvimBin, err := exec.LookPath("nvim")
	if err != nil {
		t.Skip("nvim not installed in PATH")
	}

	home := t.TempDir()
	xdgData := t.TempDir()
	xdgCfg := t.TempDir()
	xdgState := t.TempDir()
	xdgCache := t.TempDir()

	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", xdgData)
	t.Setenv("XDG_CONFIG_HOME", xdgCfg)
	t.Setenv("XDG_STATE_HOME", xdgState)
	t.Setenv("XDG_CACHE_HOME", xdgCache)

	// Point stamped binary to a non-existent path so LSP attach skips cleanly while syntax loads.
	require.NoError(t, editors.InstallNeovim(editors.Options{BinPath: filepath.Join(home, "missing-bqpls")}))

	ws := t.TempDir()
	sqlPath := filepath.Join(ws, "syntax_probe.sql")
	sqlSrc := strings.Join([]string{
		"-- c",
		"# c",
		"// c",
		"/* c */",
		"'--'",
		"{% raw %}SELECT {{ untouched }} FROM t{% endraw %}",
		"{% if true %}",
		"{{ a + b }}",
		"|> WHERE x = 1",
		"SELECT CAST('1' AS TIME), LEFT(s, 2) FROM t LEFT JOIN u",
		"GRANT IMMEDIATE OPTIONAL SIMPLE",
		"'''multi",
		"line'''",
		"{%- if a - b == 1 -%}",
		"{{- x - y -}}",
		"{{ 10 % 3 }}",
		`{{ a \ b }}`,
		`SELECT \ FROM t`,
		"'unclosed",
		`"unclosed double`,
		"`unclosed",
		`r'raw\'`,
		`r'raw\\' AS s`,
		"|> LOG",
		"SELECT LOG(10), REPLACE(s, 'a', 'b')",
		"CREATE OR REPLACE TABLE t",
	}, "\n") + "\n"
	require.NoError(t, os.WriteFile(sqlPath, []byte(sqlSrc), 0o600))

	luaPath := filepath.Join(ws, "check_syntax.lua")
	luaScript := fmt.Sprintf(`
local ok, err = xpcall(function()
  vim.cmd("syntax on")
  vim.cmd.edit(vim.fn.fnameescape(%q))
  assert(vim.bo.filetype == "bqlang", "expected filetype=bqlang, got " .. tostring(vim.bo.filetype))
  assert(vim.b.current_syntax == "bqlang", "expected b:current_syntax=bqlang")

  local function syn(line, col)
    return vim.fn.synIDattr(vim.fn.synID(line, col, 1), "name")
  end

  local checks = {
    { 1, 1, "bqlangComment", "-- c col 1" },
    { 1, 4, "bqlangComment", "-- c col 4" },
    { 2, 1, "bqlangComment", "# c col 1" },
    { 2, 3, "bqlangComment", "# c col 3" },
    { 3, 1, "bqlangComment", "// c col 1" },
    { 3, 4, "bqlangComment", "// c col 4" },
    { 4, 1, "bqlangComment", "/* c */ col 1" },
    { 4, 5, "bqlangComment", "/* c */ col 5" },
    { 5, 1, "bqlangString", "'--' col 1" },
    { 5, 2, "bqlangString", "'--' col 2" },
    { 6, 1, "bqlangJinjaRaw", "raw tag start" },
    { 6, 10, "bqlangJinjaRaw", "raw inner SELECT" },
    { 6, 17, "bqlangJinjaRaw", "raw inner {{" },
    { 6, 40, "bqlangJinjaRaw", "raw end tag" },
    { 7, 2, "bqlangJinjaTag", "jinja tag %%" },
    { 7, 4, "bqlangJinjaTagKeyword", "jinja tag if" },
    { 7, 12, "bqlangJinjaTag", "jinja tag closing %%" },
    { 7, 13, "bqlangJinjaTag", "jinja tag closing }" },
    { 8, 2, "bqlangJinjaExpr", "jinja expr {" },
    { 8, 6, "bqlangJinjaOperator", "jinja expr +" },
    { 9, 1, "bqlangPipeOperator", "|>" },
    { 10, 8, "bqlangBuiltin", "CAST(" },
    { 10, 20, "bqlangType", "TIME" },
    { 10, 27, "bqlangBuiltin", "LEFT(" },
    { 10, 45, "bqlangKeyword", "LEFT JOIN" },
    { 11, 1, "bqlangKeyword", "GRANT" },
    { 11, 7, "bqlangKeyword", "IMMEDIATE" },
    { 11, 17, "bqlangKeyword", "OPTIONAL" },
    { 11, 26, "bqlangKeyword", "SIMPLE" },
    { 12, 1, "bqlangString", "triple quote start" },
    { 13, 1, "bqlangString", "triple quote line 2" },
    { 14, 10, "bqlangJinjaOperator", "jinja tag inner -" },
    { 14, 19, "bqlangJinjaTag", "jinja tag closing -" },
    { 14, 20, "bqlangJinjaTag", "jinja tag closing %%" },
    { 15, 7, "bqlangJinjaOperator", "jinja expr inner -" },
    { 15, 11, "bqlangJinjaExpr", "jinja expr closing -" },
    { 15, 12, "bqlangJinjaExpr", "jinja expr closing }" },
    { 16, 7, "bqlangJinjaOperator", "jinja expr %%" },
    { 17, 6, "bqlangJinjaExpr", "jinja standalone backslash (not bqlangJinjaOperator)" },
    { 18, 8, "", "sql standalone backslash" },
    { 19, 1, "bqlangString", "unclosed single quote start" },
    { 19, 5, "bqlangString", "unclosed single quote body" },
    { 20, 1, "bqlangString", "unclosed double quote start" },
    { 20, 12, "bqlangString", "unclosed double quote body" },
    { 21, 1, "bqlangBacktick", "unclosed backtick start" },
    { 21, 5, "bqlangBacktick", "unclosed backtick body" },
    { 22, 1, "bqlangString", "raw escaped quote at EOL start" },
    { 22, 5, "bqlangString", "raw escaped quote at EOL body" },
    { 22, 6, "bqlangEscape", "raw escaped quote at EOL escape" },
    { 23, 1, "bqlangString", "raw double backslash start" },
    { 23, 8, "bqlangString", "raw double backslash close quote" },
    { 23, 10, "bqlangKeyword", "raw double backslash trailing AS" },
    { 24, 1, "bqlangPipeOperator", "pipe |>" },
    { 24, 4, "bqlangKeyword", "pipe LOG keyword" },
    { 25, 8, "bqlangBuiltin", "LOG() builtin" },
    { 25, 17, "bqlangBuiltin", "REPLACE() builtin" },
    { 26, 11, "bqlangKeyword", "CREATE OR REPLACE keyword" },
  }

  for _, c in ipairs(checks) do
    local got = syn(c[1], c[2])
    assert(got == c[3], string.format("%%s (line %%d col %%d): expected %%q, got %%q", c[4], c[1], c[2], c[3], got))
  end
end, debug.traceback)
if not ok then
  io.stderr:write(tostring(err) .. "\n")
  vim.cmd("cquit 1")
end
vim.cmd("qa!")
`, sqlPath)
	require.NoError(t, os.WriteFile(luaPath, []byte(luaScript), 0o600))

	cmd := exec.CommandContext(t.Context(), nvimBin, "--headless", "-u", "NORC", "-i", "NONE", "-S", luaPath)
	out, runErr := cmd.CombinedOutput()
	require.NoError(t, runErr, "nvim --headless failed:\n%s", string(out))
}

func collectTMPatterns(v any, out *[]string) {
	switch node := v.(type) {
	case map[string]any:
		for _, key := range []string{"match", "begin", "end", "while"} {
			if s, ok := node[key].(string); ok {
				*out = append(*out, s)
			}
		}
		for _, child := range node {
			collectTMPatterns(child, out)
		}
	case []any:
		for _, child := range node {
			collectTMPatterns(child, out)
		}
	}
}

func TestInstallVSIXEditorCLIPathSuccessFailureAndNeovimPackDir(t *testing.T) {
	binDir := t.TempDir()
	tmpDir := t.TempDir()
	t.Setenv("TMPDIR", tmpDir)
	t.Setenv("PATH", binDir)

	argsLog := filepath.Join(binDir, "code_args.txt")
	codeBin := filepath.Join(binDir, "code")
	require.NoError(t, os.WriteFile(codeBin, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" > "+argsLog+"\ntest -f \"$2\"\n"), 0o755))

	kiroBin := filepath.Join(binDir, "kiro")
	require.NoError(t, os.WriteFile(kiroBin, []byte("#!/bin/sh\necho 'install denied' >&2\nexit 1\n"), 0o755))

	require.NoError(t, editors.InstallVSCode(t.Context(), editors.Options{Version: "1.2.3", BinPath: "/tmp/bqpls"}))
	logged, err := os.ReadFile(argsLog)
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSpace(string(logged)), "\n")
	require.Len(t, lines, 3)
	assert.Equal(t, "--install-extension", lines[0])
	assert.True(t, strings.HasSuffix(lines[1], ".vsix"), "expected .vsix temp path, got %q", lines[1])
	assert.Equal(t, "--force", lines[2])

	leftover, err := filepath.Glob(filepath.Join(tmpDir, "bqlang-*.vsix"))
	require.NoError(t, err)
	assert.Empty(t, leftover, "temp vsix file should be removed after InstallVSCode")

	err = editors.InstallKiro(t.Context(), editors.Options{Version: "1.2.3"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "kiro --install-extension failed")
	assert.Contains(t, err.Error(), "install denied")

	leftoverAfterErr, err := filepath.Glob(filepath.Join(tmpDir, "bqlang-*.vsix"))
	require.NoError(t, err)
	assert.Empty(t, leftoverAfterErr, "temp vsix file should be removed after failed install")

	// CLI failure with empty stderr/stdout must still return descriptive error.
	require.NoError(t, os.WriteFile(kiroBin, []byte("#!/bin/sh\nexit 1\n"), 0o755))
	err = editors.InstallKiro(t.Context(), editors.Options{Version: "1.2.3"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "kiro --install-extension failed")

	home := t.TempDir()
	xdg := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", xdg)
	packDir, err := editors.NeovimPackDir()
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(xdg, "nvim", "site", "pack", "bqlang", "start", "bqpls.nvim"), packDir)

	t.Setenv("XDG_DATA_HOME", "")
	fallbackDir, err := editors.NeovimPackDir()
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(home, ".local", "share", "nvim", "site", "pack", "bqlang", "start", "bqpls.nvim"), fallbackDir)
}

func TestVSCodeExtensionAdditiveProjectCacheTTLScopeMerge(t *testing.T) {
	t.Parallel()

	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node binary not available on PATH")
	}

	extDir := t.TempDir()
	require.NoError(t, editors.Export(editors.TargetVSCodeDir, extDir, editors.Options{BinPath: "/usr/local/bin/bqpls"}))

	script := `
const fs = require('fs');
const vm = require('vm');
const path = require('path');

const extSource = fs.readFileSync(process.argv[1], 'utf8');
const mockInspected = {
  cacheTtlSeconds: { globalValue: 86400 },
  projectCacheTtlSeconds: {
    globalValue: { 'BigQuery-Public-Data': 2592000, 'shared-proj': 172800 },
    workspaceValue: { 'corp-datalake': 604800, 'shared-proj': 86400 },
    workspaceFolderValue: { 'team-mart': 259200, 'shared-proj': 432000 }
  }
};

const vscodeMock = {
  SemanticTokensLegend: function() {},
  workspace: {
    getConfiguration: () => ({
      inspect: (k) => mockInspected[k],
      get: (k) => (k === 'cacheTtlSeconds' ? 86400 : undefined)
    })
  }
};

const sandbox = {
  require: (mod) => (mod === 'vscode' ? vscodeMock : require(mod)),
  module: { exports: {} },
  exports: {},
  Buffer,
  process,
  setTimeout,
  clearTimeout
};
vm.runInNewContext(extSource + '\nmodule.exports._readLspSettings = readLspSettings;', sandbox);
process.stdout.write(JSON.stringify(sandbox.module.exports._readLspSettings()));
`

	cmd := exec.CommandContext(t.Context(), nodeBin, "-e", script, filepath.Join(extDir, "extension.js"))
	out, runErr := cmd.CombinedOutput()
	require.NoError(t, runErr, "node execution failed: %s", string(out))

	var got struct {
		CacheTTLSeconds        int            `json:"cacheTtlSeconds"`
		ProjectCacheTTLSeconds map[string]int `json:"projectCacheTtlSeconds"`
	}
	require.NoError(t, json.Unmarshal(out, &got))
	assert.Equal(t, 86400, got.CacheTTLSeconds)
	assert.Equal(t, map[string]int{
		"bigquery-public-data": 2592000,
		"corp-datalake":        604800,
		"team-mart":            259200,
		"shared-proj":          432000,
	}, got.ProjectCacheTTLSeconds)
}

func TestVSCodeExtensionCompletionTextEditConfigSaveAndLintSettings(t *testing.T) {
	t.Parallel()

	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; skipping extension.js behavioral contract test")
	}

	extDir := t.TempDir()
	require.NoError(t, editors.Export(editors.TargetVSCodeDir, extDir, editors.Options{}))

	script := `
const fs = require('fs');
const vm = require('vm');

const extSource = fs.readFileSync(process.argv[1], 'utf8');
const mockInspected = {
  'lint.fixOnSave': { globalValue: true },
  'lint.select': { workspaceValue: ['@no-catalog'] },
  'lint.severity': { workspaceValue: { BQP001: 'error' } }
};
const mockValues = {
  'lint.fixOnSave': true,
  'lint.select': ['@no-catalog'],
  'lint.severity': { BQP001: 'error' }
};

class Position {
  constructor(line, character) { this.line = line; this.character = character; }
}
class Range {
  constructor(start, end) { this.start = start; this.end = end; }
}
class SnippetString {
  constructor(value) { this.value = value; this._isSnippet = true; }
}
class CompletionItem {
  constructor(label, kind) { this.label = label; this.kind = kind; }
}
class CompletionList {
  constructor(items, isIncomplete) { this.items = items; this.isIncomplete = isIncomplete; }
}

let completionProvider = null;
const vscodeMock = {
  Position,
  Range,
  SnippetString,
  CompletionItem,
  CompletionList,
  CompletionItemKind: { Keyword: 14, Field: 5, Function: 3, Text: 1 },
  CodeActionKind: {
    QuickFix: { value: 'quickfix', append: (s) => ({ value: 'quickfix.' + s }) },
    SourceFixAll: { value: 'source.fixAll', append: (s) => ({ value: 'source.fixAll.' + s }) }
  },
  SemanticTokensLegend: function() {},
  StatusBarAlignment: { Right: 2 },
  EventEmitter: function() { return { event: () => {}, fire: () => {}, dispose: () => {} }; },
  window: {
    createOutputChannel: () => ({ appendLine: () => {}, dispose: () => {} }),
    createStatusBarItem: () => ({ show: () => {}, hide: () => {}, dispose: () => {} }),
    onDidChangeActiveTextEditor: () => ({ dispose: () => {} }),
    onDidChangeTextEditorSelection: () => ({ dispose: () => {} }),
    activeTextEditor: null
  },
  commands: { registerCommand: () => ({ dispose: () => {} }) },
  languages: {
    createDiagnosticCollection: () => ({ set: () => {}, delete: () => {}, clear: () => {}, dispose: () => {} }),
    registerDocumentSemanticTokensProvider: () => ({ dispose: () => {} }),
    registerDocumentRangeSemanticTokensProvider: () => ({ dispose: () => {} }),
    registerHoverProvider: () => ({ dispose: () => {} }),
    registerCompletionItemProvider: (_sel, prov) => { completionProvider = prov; return { dispose: () => {} }; },
    registerDefinitionProvider: () => ({ dispose: () => {} }),
    registerDocumentSymbolProvider: () => ({ dispose: () => {} }),
    registerSignatureHelpProvider: () => ({ dispose: () => {} }),
    registerCodeLensProvider: () => ({ dispose: () => {} }),
    registerCodeActionsProvider: () => ({ dispose: () => {} }),
    registerDocumentFormattingEditProvider: () => ({ dispose: () => {} }),
    registerInlineCompletionItemProvider: () => ({ dispose: () => {} })
  },
  workspace: {
    textDocuments: [],
    getConfiguration: () => ({
      inspect: (k) => mockInspected[k],
      get: (k) => mockValues[k]
    }),
    onDidOpenTextDocument: () => ({ dispose: () => {} }),
    onDidChangeTextDocument: () => ({ dispose: () => {} }),
    onWillSaveTextDocument: () => ({ dispose: () => {} }),
    onDidSaveTextDocument: () => ({ dispose: () => {} }),
    onDidCloseTextDocument: () => ({ dispose: () => {} }),
    onDidChangeConfiguration: () => ({ dispose: () => {} })
  }
};

const sandbox = {
  require: (mod) => (mod === 'vscode' ? vscodeMock : require(mod)),
  module: { exports: {} },
  exports: {},
  Buffer,
  process,
  setTimeout,
  clearTimeout
};
vm.runInNewContext(
  extSource + '\nmodule.exports._helpers = { readLspSettings, isConfigFileName, activate };',
  sandbox
);

const { readLspSettings, isConfigFileName, activate } = sandbox.module.exports._helpers;
const settings = readLspSettings();
const configChecks = {
  folderConfig: isConfigFileName('/repo/.bqlang/config.toml'),
  userConfig: isConfigFileName('/home/u/.config/bqlang/config.toml'),
  legacyIgnored: isConfigFileName('/repo/.bqfmt.toml'),
  otherTomlIgnored: isConfigFileName('/repo/Cargo.toml')
};

// Patch BqplsClient before activate so it never spawns a child process.
vm.runInNewContext([
  "BqplsClient.prototype.ensureStarted = async () => {};",
  "BqplsClient.prototype.ensureDocumentOpen = async () => {};",
  "BqplsClient.prototype.sendRequest = async (method) => {",
  "  if (method === 'textDocument/completion') {",
  "    return {",
  "      isIncomplete: false,",
  "      items: [",
  "        {",
  "          label: 'ORDER BY',",
  "          kind: 14,",
  "          textEdit: {",
  "            range: { start: { line: 0, character: 10 }, end: { line: 0, character: 17 } },",
  "            newText: 'ORDER BY'",
  "          }",
  "        },",
  "        {",
  "          label: 'COUNT()',",
  "          kind: 3,",
  "          insertTextFormat: 2,",
  "          textEdit: {",
  "            range: { start: { line: 0, character: 7 }, end: { line: 0, character: 12 } },",
  "            newText: 'COUNT($1)'",
  "          }",
  "        }",
  "      ]",
  "    };",
  "  }",
  "  return null;",
  "};"
].join('\n'), sandbox);

activate({ subscriptions: [] });
const fakeDoc = { uri: { toString: () => 'file:///q.sql' }, languageId: 'bqlang' };

completionProvider.provideCompletionItems(fakeDoc, new Position(0, 17), null, {}).then((list) => {
  process.stdout.write(JSON.stringify({
    settings,
    configChecks,
    items: list.items.map((it) => ({
      label: it.label,
      range: it.range,
      insertText: it.insertText
    }))
  }));
  process.exit(0);
}).catch((err) => {
  console.error(err);
  process.exit(1);
});
`

	cmd := exec.CommandContext(t.Context(), nodeBin, "-e", script, filepath.Join(extDir, "extension.js"))
	out, runErr := cmd.CombinedOutput()
	require.NoError(t, runErr, "node execution failed: %s", string(out))

	var got struct {
		Settings struct {
			Lint map[string]any `json:"lint"`
		} `json:"settings"`
		ConfigChecks struct {
			FolderConfig     bool `json:"folderConfig"`
			UserConfig       bool `json:"userConfig"`
			LegacyIgnored    bool `json:"legacyIgnored"`
			OtherTomlIgnored bool `json:"otherTomlIgnored"`
		} `json:"configChecks"`
		Items []struct {
			Label string `json:"label"`
			Range struct {
				Start struct{ Line, Character int } `json:"start"`
				End   struct{ Line, Character int } `json:"end"`
			} `json:"range"`
			InsertText any `json:"insertText"`
		} `json:"items"`
	}
	require.NoError(t, json.Unmarshal(out, &got), "raw output: %s", string(out))

	// Server lint settings include select and severity, and never leak client-only fixOnSave.
	assert.Equal(t, []any{"@no-catalog"}, got.Settings.Lint["select"])
	assert.Equal(t, map[string]any{"BQP001": "error"}, got.Settings.Lint["severity"])
	assert.NotContains(t, got.Settings.Lint, "fixOnSave")

	// Save hook recognizes .bqlang/config.toml and bqlang/config.toml, ignores .bqfmt.toml.
	assert.True(t, got.ConfigChecks.FolderConfig)
	assert.True(t, got.ConfigChecks.UserConfig)
	assert.False(t, got.ConfigChecks.LegacyIgnored)
	assert.False(t, got.ConfigChecks.OtherTomlIgnored)

	// Completion mapping preserves textEdit.range and SnippetString for insertTextFormat=2.
	require.Len(t, got.Items, 2)
	assert.Equal(t, "ORDER BY", got.Items[0].Label)
	assert.Equal(t, 10, got.Items[0].Range.Start.Character)
	assert.Equal(t, 17, got.Items[0].Range.End.Character)
	assert.Equal(t, "ORDER BY", got.Items[0].InsertText)

	assert.Equal(t, "COUNT()", got.Items[1].Label)
	assert.Equal(t, 7, got.Items[1].Range.Start.Character)
	assert.Equal(t, 12, got.Items[1].Range.End.Character)
	snippet, ok := got.Items[1].InsertText.(map[string]any)
	require.True(t, ok, "expected SnippetString object, got %T", got.Items[1].InsertText)
	assert.Equal(t, true, snippet["_isSnippet"])
	assert.Equal(t, "COUNT($1)", snippet["value"])
}

func TestInstallNeovimPreservesInitLuaSetupOptions(t *testing.T) {
	nvimBin, err := exec.LookPath("nvim")
	if err != nil {
		t.Skip("nvim not installed in PATH")
	}

	home := t.TempDir()
	xdgData := t.TempDir()
	xdgCfg := t.TempDir()
	xdgState := t.TempDir()
	xdgCache := t.TempDir()

	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", xdgData)
	t.Setenv("XDG_CONFIG_HOME", xdgCfg)
	t.Setenv("XDG_STATE_HOME", xdgState)
	t.Setenv("XDG_CACHE_HOME", xdgCache)

	require.NoError(t, editors.InstallNeovim(editors.Options{BinPath: filepath.Join(home, "missing-bqpls")}))

	// Simulate user init.lua calling setup({...}) before Neovim sources pack/*/start/*/plugin/bqpls.lua.
	initLua := filepath.Join(xdgCfg, "nvim", "init.lua")
	require.NoError(t, os.MkdirAll(filepath.Dir(initLua), 0o750))
	require.NoError(t, os.WriteFile(initLua, []byte(`
require("bqpls").setup({
  fix_on_save = true,
  settings = { default_project = "my-gcp-proj" },
})
`), 0o600))

	checkLua := filepath.Join(t.TempDir(), "check_setup.lua")
	require.NoError(t, os.WriteFile(checkLua, []byte(`
local ok, err = xpcall(function()
  local bqpls = require("bqpls")
  assert(vim.g.loaded_bqpls == 1, "expected vim.g.loaded_bqpls == 1")
  assert(bqpls._opts.fix_on_save == true, "expected fix_on_save == true after plugin/bqpls.lua ran")
  assert(
    type(bqpls._opts.settings) == "table" and bqpls._opts.settings.default_project == "my-gcp-proj",
    "expected settings.default_project == my-gcp-proj"
  )
  -- Calling setup() with nil afterwards must not wipe existing options.
  bqpls.setup()
  assert(bqpls._opts.fix_on_save == true, "setup(nil) must preserve fix_on_save")
  assert(bqpls._opts.settings.default_project == "my-gcp-proj", "setup(nil) must preserve settings")
end, debug.traceback)
if not ok then
  io.stderr:write(tostring(err) .. "\n")
  vim.cmd("cquit 1")
end
vim.cmd("qa!")
`), 0o600))

	cmd := exec.CommandContext(t.Context(), nvimBin, "--headless", "-u", initLua, "-i", "NONE", "-S", checkLua)
	out, runErr := cmd.CombinedOutput()
	require.NoError(t, runErr, "nvim --headless failed:\n%s", string(out))
}

func TestVSCodeExtensionLifecycleRestartTooltipsAndProviders(t *testing.T) {
	t.Parallel()

	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node binary not available on PATH")
	}

	extDir := t.TempDir()
	require.NoError(t, editors.Export(editors.TargetVSCodeDir, extDir, editors.Options{
		Version: "1.14.0",
		BinPath: "/usr/local/bin/bqpls",
	}))

	// Verify package.json defaults and severity description.
	pkgRaw, err := os.ReadFile(filepath.Join(extDir, "package.json"))
	require.NoError(t, err)
	var pkg struct {
		Contributes struct {
			Configuration struct {
				Properties map[string]struct {
					Default     any    `json:"default"`
					Description string `json:"description"`
				} `json:"properties"`
			} `json:"configuration"`
		} `json:"contributes"`
	}
	require.NoError(t, json.Unmarshal(pkgRaw, &pkg))
	assert.Equal(t, []any{"DEFAULT"}, pkg.Contributes.Configuration.Properties["bqpls.lint.select"].Default)
	assert.Equal(t, []any{"ALL"}, pkg.Contributes.Configuration.Properties["bqpls.lint.fixable"].Default)
	assert.Contains(t, pkg.Contributes.Configuration.Properties["bqpls.lint.severity"].Description, "slugs")
	assert.Contains(t, pkg.Contributes.Configuration.Properties["bqpls.lint.severity"].Description, "aliases")

	script := `
const fs = require('fs');
const vm = require('vm');
const { EventEmitter } = require('events');

const extSource = fs.readFileSync(process.argv[1], 'utf8');

class MarkdownString {
  constructor(val = '') {
    this.parts = [];
    if (val) this.parts.push({ kind: 'md', val });
  }
  appendMarkdown(val) { this.parts.push({ kind: 'md', val }); }
  appendText(val) { this.parts.push({ kind: 'text', val }); }
}
class Position {
  constructor(line, character) { this.line = line; this.character = character; }
}
class Range {
  constructor(start, end) { this.start = start; this.end = end; }
}
class InlineCompletionItem {
  constructor(insertText, range) { this.insertText = insertText; this.range = range; }
}

const spawned = [];
function makeFakeProc() {
  const proc = new EventEmitter();
  proc.stdout = new EventEmitter();
  proc.stderr = new EventEmitter();
  proc.exitCode = null;
  proc.signalCode = null;
  proc.killed = false;
  proc.messages = [];
  let buf = Buffer.alloc(0);
  const reply = (obj) => {
    const body = Buffer.from(JSON.stringify(obj), 'utf8');
    const hdr = Buffer.from('Content-Length: ' + body.length + '\r\n\r\n', 'ascii');
    proc.stdout.emit('data', Buffer.concat([hdr, body]));
  };
  proc.stdin = {
    destroyed: false,
    write(chunk) {
      buf = Buffer.concat([buf, chunk]);
      while (true) {
        const idx = buf.indexOf('\r\n\r\n');
        if (idx < 0) return;
        const len = parseInt(/content-length:\s*(\d+)/i.exec(buf.slice(0, idx).toString('ascii'))[1], 10);
        if (buf.length < idx + 4 + len) return;
        const msg = JSON.parse(buf.slice(idx + 4, idx + 4 + len).toString('utf8'));
        buf = buf.slice(idx + 4 + len);
        proc.messages.push(msg);
        if (msg.method === 'initialize') {
          setImmediate(() => reply({ jsonrpc: '2.0', id: msg.id, result: { capabilities: {} } }));
        } else if (msg.method === 'shutdown') {
          setImmediate(() => reply({ jsonrpc: '2.0', id: msg.id, result: null }));
        } else if (msg.method === 'exit') {
          // Delay exit slightly so stop()/restart() must wait for exit and guard stale listeners.
          setTimeout(() => {
            proc.exitCode = 0;
            proc.emit('exit', 0, null);
          }, 15);
        } else if (msg.method === 'textDocument/inlineCompletion') {
          setImmediate(() => reply({ jsonrpc: '2.0', id: msg.id, result: { items: [{ insertText: 'FROM users' }] } }));
        }
      }
    }
  };
  proc.kill = () => {
    proc.killed = true;
    proc.exitCode = 1;
    proc.emit('exit', 1, 'SIGTERM');
  };
  spawned.push(proc);
  return proc;
}

let inlineProvider = null;
let watchedGlob = null;
const watcherHandlers = {};
const vscodeMock = {
  MarkdownString,
  Position,
  Range,
  InlineCompletionItem,
  CodeActionKind: {
    QuickFix: { value: 'quickfix', append: (s) => ({ value: 'quickfix.' + s }) },
    SourceFixAll: { value: 'source.fixAll', append: (s) => ({ value: 'source.fixAll.' + s }) }
  },
  SemanticTokensLegend: function() {},
  StatusBarAlignment: { Right: 2 },
  EventEmitter: function() { return { event: () => {}, fire: () => {}, dispose: () => {} }; },
  window: {
    createOutputChannel: () => ({ appendLine: () => {}, dispose: () => {} }),
    createStatusBarItem: () => ({ show: () => {}, hide: () => {}, dispose: () => {} }),
    onDidChangeActiveTextEditor: () => ({ dispose: () => {} }),
    onDidChangeTextEditorSelection: () => ({ dispose: () => {} }),
    activeTextEditor: null
  },
  commands: { registerCommand: () => ({ dispose: () => {} }) },
  languages: {
    createDiagnosticCollection: () => ({ set: () => {}, delete: () => {}, clear: () => {}, dispose: () => {} }),
    registerDocumentSemanticTokensProvider: () => ({ dispose: () => {} }),
    registerDocumentRangeSemanticTokensProvider: () => ({ dispose: () => {} }),
    registerHoverProvider: () => ({ dispose: () => {} }),
    registerCompletionItemProvider: () => ({ dispose: () => {} }),
    registerInlineCompletionItemProvider: (_sel, prov) => { inlineProvider = prov; return { dispose: () => {} }; },
    registerDefinitionProvider: () => ({ dispose: () => {} }),
    registerDocumentSymbolProvider: () => ({ dispose: () => {} }),
    registerSignatureHelpProvider: () => ({ dispose: () => {} }),
    registerCodeLensProvider: () => ({ dispose: () => {} }),
    registerCodeActionsProvider: () => ({ dispose: () => {} }),
    registerDocumentFormattingEditProvider: () => ({ dispose: () => {} })
  },
  workspace: {
    workspaceFolders: [],
    textDocuments: [],
    getConfiguration: () => ({ inspect: () => undefined, get: () => undefined }),
    createFileSystemWatcher: (glob) => {
      watchedGlob = glob;
      return {
        onDidCreate: (fn) => { watcherHandlers.create = fn; },
        onDidChange: (fn) => { watcherHandlers.change = fn; },
        onDidDelete: (fn) => { watcherHandlers.delete = fn; },
        dispose: () => {}
      };
    },
    onDidOpenTextDocument: () => ({ dispose: () => {} }),
    onDidChangeTextDocument: () => ({ dispose: () => {} }),
    onWillSaveTextDocument: () => ({ dispose: () => {} }),
    onDidSaveTextDocument: () => ({ dispose: () => {} }),
    onDidCloseTextDocument: () => ({ dispose: () => {} }),
    onDidChangeConfiguration: () => ({ dispose: () => {} })
  }
};

const cpMock = { spawn: () => makeFakeProc() };
const sandbox = {
  require: (mod) => {
    if (mod === 'vscode') return vscodeMock;
    if (mod === 'child_process') return cpMock;
    return require(mod);
  },
  module: { exports: {} },
  exports: {},
  Buffer,
  process,
  setTimeout,
  clearTimeout
};

vm.runInNewContext(
  extSource + '\nmodule.exports._test = { BqplsClient, buildCostErrorTooltip, buildCostTooltip, activate };',
  sandbox
);
const { BqplsClient, buildCostErrorTooltip, buildCostTooltip, activate } = sandbox.module.exports._test;

(async () => {
  const client = new BqplsClient(
    { appendLine: () => {} },
    { set: () => {}, delete: () => {} },
    { fire: () => {} },
    { fire: () => {} },
    null
  );
  // sendNotification before initialized must be ignored.
  client.sendNotification('textDocument/didSave', { textDocument: { uri: 'file:///early.sql' } });

  await client.ensureStarted();
  const proc1 = spawned[0];
  client.resultIds.set('file:///a.sql', 'r1');

  // didOpen deduplication.
  const doc = { uri: { toString: () => 'file:///a.sql' }, languageId: 'bqlang', version: 1, getText: () => 'SELECT 1' };
  client.didOpen(doc);
  client.didOpen(doc);
  const didOpenCount = proc1.messages.filter((m) => m.method === 'textDocument/didOpen').length;

  // Trigger restart; also emit a late stale exit from proc1 after restart to verify guard.
  await client.restart();
  const proc2 = spawned[1];
  proc1.emit('exit', 0, null);
  const proc2ActiveAfterStaleExit = client.proc === proc2 && client.initialized === true;

  // Crash proc2 and verify resultIds is cleared.
  client.resultIds.set('file:///a.sql', 'r2');
  proc2.emit('exit', 1, null);
  const resultIdsClearedOnCrash = client.resultIds.size === 0;

  // Verify clientInfo.version stamped from Options.Version.
  const initMsg = proc1.messages.find((m) => m.method === 'initialize');
  const clientVersion = initMsg.params.clientInfo.version;

  // Verify tooltips use appendText for untrusted error messages.
  const errMd = buildCostErrorTooltip({
    status: 'error',
    errors: [{ source: 'semantic', line: 3, message: 'No matching signature for ARRAY<STRING>' }]
  });
  const unavailMd = buildCostTooltip({
    status: 'unavailable',
    errorMessage: 'Cannot dry-run STRUCT<x INT64>'
  }, null);

  // Verify activate registers inline completion provider and config watcher.
  activate({ subscriptions: [] });
  const fakeDoc = { uri: { toString: () => 'file:///q.sql' }, languageId: 'bqlang', version: 1, getText: () => 'SELECT 1 ' };
  const inlineItems = await inlineProvider.provideInlineCompletionItems(fakeDoc, new Position(0, 9), { triggerKind: 1 }, null);
  watcherHandlers.change({ toString: () => 'file:///repo/.bqlang/config.toml' });
  await new Promise((r) => setTimeout(r, 20));
  const lastProc = spawned[spawned.length - 1];
  const watchedNotif = lastProc.messages.find((m) => m.method === 'workspace/didChangeWatchedFiles');

  process.stdout.write(JSON.stringify({
    spawnedCount: spawned.length,
    didOpenCount,
    proc2ActiveAfterStaleExit,
    resultIdsClearedOnCrash,
    clientVersion,
    errHasTextPart: errMd.parts.some((p) => p.kind === 'text' && p.val.includes('ARRAY<STRING>')),
    errHasRawMdTag: errMd.parts.some((p) => p.kind === 'md' && p.val.includes('ARRAY<STRING>')),
    unavailHasTextPart: unavailMd.parts.some((p) => p.kind === 'text' && p.val.includes('STRUCT<x INT64>')),
    unavailHasRawMdTag: unavailMd.parts.some((p) => p.kind === 'md' && p.val.includes('STRUCT<x INT64>')),
    inlineText: inlineItems.length > 0 ? inlineItems[0].insertText : '',
    watchedGlob,
    watchedNotif
  }));
  process.exit(0);
})().catch((e) => {
  console.error(e);
  process.exit(1);
});
`

	cmd := exec.CommandContext(t.Context(), nodeBin, "-e", script, filepath.Join(extDir, "extension.js"))
	out, runErr := cmd.CombinedOutput()
	require.NoError(t, runErr, "node execution failed: %s", string(out))

	var got struct {
		SpawnedCount              int    `json:"spawnedCount"`
		DidOpenCount              int    `json:"didOpenCount"`
		Proc2ActiveAfterStaleExit bool   `json:"proc2ActiveAfterStaleExit"`
		ResultIDsClearedOnCrash   bool   `json:"resultIdsClearedOnCrash"`
		ClientVersion             string `json:"clientVersion"`
		ErrHasTextPart            bool   `json:"errHasTextPart"`
		ErrHasRawMdTag            bool   `json:"errHasRawMdTag"`
		UnavailHasTextPart        bool   `json:"unavailHasTextPart"`
		UnavailHasRawMdTag        bool   `json:"unavailHasRawMdTag"`
		InlineText                string `json:"inlineText"`
		WatchedGlob               string `json:"watchedGlob"`
		WatchedNotif              struct {
			Params struct {
				Changes []struct {
					URI  string `json:"uri"`
					Type int    `json:"type"`
				} `json:"changes"`
			} `json:"params"`
		} `json:"watchedNotif"`
	}
	require.NoError(t, json.Unmarshal(out, &got), "raw output: %s", string(out))

	assert.Equal(t, 1, got.DidOpenCount, "didOpen must deduplicate against openDocs")
	assert.True(t, got.Proc2ActiveAfterStaleExit, "stale proc1 exit must not clobber proc2")
	assert.True(t, got.ResultIDsClearedOnCrash, "resultIds must be cleared on process exit")
	assert.Equal(t, "1.14.0", got.ClientVersion, "clientInfo.version must be stamped from Options.Version")
	assert.True(t, got.ErrHasTextPart, "error tooltip must append untrusted error via appendText")
	assert.False(t, got.ErrHasRawMdTag, "error tooltip must not pass untrusted error to appendMarkdown")
	assert.True(t, got.UnavailHasTextPart, "unavailable tooltip must append untrusted error via appendText")
	assert.False(t, got.UnavailHasRawMdTag, "unavailable tooltip must not pass untrusted error to appendMarkdown")
	assert.Equal(t, "FROM users", got.InlineText)
	assert.Equal(t, "**/.bqlang/config.toml", got.WatchedGlob)
	require.Len(t, got.WatchedNotif.Params.Changes, 1)
	assert.Equal(t, "file:///repo/.bqlang/config.toml", got.WatchedNotif.Params.Changes[0].URI)
	assert.Equal(t, 2, got.WatchedNotif.Params.Changes[0].Type)
}

func TestInstallHeadlessPrunesStaleVersionsAndUpdatesExtensionsJSON(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", "/nonexistent")

	extRoot := filepath.Join(home, ".vscode", "extensions")
	require.NoError(t, os.MkdirAll(filepath.Join(extRoot, "other.ext-1.0.0"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(extRoot, "extensions.json"), []byte("[]"), 0o600))

	require.NoError(t, editors.InstallVSCode(t.Context(), editors.Options{Version: "1.12.0"}))
	_, err := os.Stat(filepath.Join(extRoot, "paulourio.bqlang-1.12.0", "package.json"))
	require.NoError(t, err)

	// Upgrade to 1.13.0: stale 1.12.0 dir must be pruned, unrelated extension preserved, manifest updated.
	require.NoError(t, editors.InstallVSCode(t.Context(), editors.Options{Version: "1.13.0"}))
	_, err = os.Stat(filepath.Join(extRoot, "paulourio.bqlang-1.13.0", "package.json"))
	require.NoError(t, err)
	_, err = os.Stat(filepath.Join(extRoot, "paulourio.bqlang-1.12.0"))
	assert.True(t, os.IsNotExist(err), "stale paulourio.bqlang-1.12.0 dir must be pruned")
	_, err = os.Stat(filepath.Join(extRoot, "other.ext-1.0.0"))
	require.NoError(t, err, "unrelated extension dir must not be pruned")

	manifestRaw, err := os.ReadFile(filepath.Join(extRoot, "extensions.json"))
	require.NoError(t, err)
	var entries []map[string]any
	require.NoError(t, json.Unmarshal(manifestRaw, &entries))
	require.Len(t, entries, 1)
	assert.Equal(t, "1.13.0", entries[0]["version"])
	loc := entries[0]["location"].(map[string]any)
	assert.True(t, strings.HasPrefix(loc["external"].(string), "file:///"), "external URI must start with file:///")

	// No leftover atomic temp files in extensionsRoot.
	leftover, err := filepath.Glob(filepath.Join(extRoot, ".bqlang-atomic-*.tmp"))
	require.NoError(t, err)
	assert.Empty(t, leftover)
}
