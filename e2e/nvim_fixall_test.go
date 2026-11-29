package e2e_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestNeovimFixAllAndFixOnSave drives the installed Neovim bundle against a
// real bqpls process: diagnostics carry LSP 3.17 tags and fix data,
// :BqplsFixAll / M.fix_all apply source.fixAll.bqpls, and fix_on_save runs
// fix-all before formatting on :write.
func TestNeovimFixAllAndFixOnSave(t *testing.T) {
	t.Parallel()

	nvimBin, err := exec.LookPath("nvim")
	if err != nil {
		t.Skip("nvim not installed in PATH")
	}

	bin := requireBqpls(t)
	env := newIsolatedEnv(t)
	ws := t.TempDir()

	res := runCLI(t, bin, ws, env.env, "", "install", "nvim", "-bin-path", bin)
	require.Equal(t, 0, res.exitCode, res.stderr)

	sqlPath := filepath.Join(ws, "query.sql")
	writeFile(t, sqlPath, "SELECT COUNT(1) AS n, a AS a FROM t\n")

	luaPath := filepath.Join(t.TempDir(), "fixall.lua")
	luaScript := fmt.Sprintf(`
local ok, err = xpcall(function()
  local bqpls = require("bqpls")
  -- A loaded machine can take longer than the 3 s default per request.
  bqpls.setup({ fix_on_save = true, format_on_save = true, fix_all_timeout_ms = 30000 })
  vim.cmd.edit(vim.fn.fnameescape(%[1]q))
  local bufnr = vim.api.nvim_get_current_buf()
  assert(vim.bo[bufnr].filetype == "bqlang", "filetype " .. vim.bo[bufnr].filetype)
  assert(vim.fn.exists(":BqplsFixAll") == 2, ":BqplsFixAll missing")

  assert(vim.wait(60000, function()
    for _, d in ipairs(vim.diagnostic.get(bufnr)) do
      if d.code == "AL09" then return true end
    end
    return false
  end, 50), "no AL09 diagnostic from bqpls")

  local al09
  for _, d in ipairs(vim.diagnostic.get(bufnr)) do
    if d.code == "AL09" then al09 = d.user_data and d.user_data.lsp end
  end
  assert(al09, "raw LSP diagnostic not retained")
  assert(type(al09.tags) == "table" and al09.tags[1] == 1, "AL09 lacks DiagnosticTag.Unnecessary")
  assert(type(al09.data) == "table" and al09.data.code == "AL09", "AL09 lacks fix data")

  assert(bqpls.fix_all(bufnr), "fix_all applied nothing")
  local text = table.concat(vim.api.nvim_buf_get_lines(bufnr, 0, -1, false), "\n")
  assert(text:find("COUNT(*)", 1, true), "COUNT(1) not fixed: " .. text)
  assert(not text:find("a AS a", 1, true), "self alias not fixed: " .. text)
  assert(not bqpls.fix_all(bufnr), "second fix_all must be a no-op")

  vim.api.nvim_buf_set_lines(bufnr, 0, -1, false, { "SELECT COUNT(0) AS m FROM t" })
  vim.cmd("write")
  local saved = table.concat(vim.fn.readfile(%[1]q), "\n")
  assert(saved:find("COUNT(*)", 1, true), "fix_on_save did not run: " .. saved)
end, debug.traceback)
if not ok then
  io.stderr:write(tostring(err) .. "\n")
  vim.cmd("cquit 1")
end
vim.cmd("qa!")
`, sqlPath)
	require.NoError(t, os.WriteFile(luaPath, []byte(luaScript), 0o600))

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()

	cmd := exec.CommandContext(ctx, nvimBin, "--headless", "-u", "NORC", "-i", "NONE", "-S", luaPath)
	cmd.Dir = ws
	cmd.Env = env.env
	out, runErr := cmd.CombinedOutput()
	require.NoError(t, runErr, "nvim --headless failed:\n%s", string(out))

	saved, err := os.ReadFile(sqlPath)
	require.NoError(t, err)
	assert.Contains(t, string(saved), "COUNT(*)")
}
