package lintcli

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/paulourio/bqlang/internal/fsbound"
)

const maxSQLFluffConfigBytes = 1 << 20

// runMigrateSQLFluffSubcommand implements `bqlint migrate-sqlfluff PATH...`:
// it reads SQLFluff configs (.sqlfluff-style INI files, pyproject.toml, or
// directories containing them), prints the translated [lint] block on stdout,
// and reports untranslatable entries as warnings on stderr.
func runMigrateSQLFluffSubcommand(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("bqlint migrate-sqlfluff", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintln(stderr, "usage: bqlint migrate-sqlfluff <.sqlfluff|pyproject.toml|dir> ...")
		fmt.Fprintln(stderr, "Prints a [lint] block for .bqlang/config.toml; later files override earlier ones.")
	}

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}

		return 2
	}

	if fs.NArg() == 0 {
		fs.Usage()

		return 2
	}

	cfg, sources, err := loadSQLFluffConfigs(fs.Args())
	if err != nil {
		fmt.Fprintf(stderr, "bqlint migrate-sqlfluff: %v\n", err)

		return 2
	}

	m := translateSQLFluff(cfg)
	for _, w := range m.Warnings {
		fmt.Fprintf(stderr, "bqlint migrate-sqlfluff: warning: %s\n", w)
	}

	if _, err := io.WriteString(stdout, renderLintTOML(m, sources)); err != nil {
		fmt.Fprintf(stderr, "bqlint migrate-sqlfluff: %v\n", err)

		return 2
	}

	return 0
}

// loadSQLFluffConfigs reads and merges the configs named by paths in order.
func loadSQLFluffConfigs(paths []string) (sqlfluffConfig, []string, error) {
	files, err := expandSQLFluffPaths(paths)
	if err != nil {
		return nil, nil, err
	}

	merged := make(sqlfluffConfig)
	var sources []string
	for _, f := range files {
		cfg, ok, readErr := readSQLFluffFile(f)
		if readErr != nil {
			return nil, nil, fmt.Errorf("%s: %w", f, readErr)
		}

		if ok {
			merged = merged.merge(cfg)
			sources = append(sources, filepath.ToSlash(f))
		}
	}

	if len(sources) == 0 {
		return nil, nil, errors.New("no SQLFluff configuration found")
	}

	return merged, sources, nil
}

// expandSQLFluffPaths keeps file paths and replaces each directory with its
// .sqlfluff and then its pyproject.toml, matching SQLFluff's precedence
// within one directory.
func expandSQLFluffPaths(paths []string) ([]string, error) {
	var files []string
	for _, p := range paths {
		info, err := os.Stat(p)
		if err != nil {
			return nil, err
		}

		if !info.IsDir() {
			files = append(files, p)

			continue
		}

		n := len(files)
		for _, name := range []string{".sqlfluff", "pyproject.toml"} {
			candidate := filepath.Join(p, name)
			if _, statErr := os.Stat(candidate); statErr == nil {
				files = append(files, candidate)
			}
		}

		if len(files) == n {
			return nil, fmt.Errorf("%s: no .sqlfluff or pyproject.toml found", p)
		}
	}

	return files, nil
}

// readSQLFluffFile parses pyproject.toml as TOML ([tool.sqlfluff]) and any
// other file as SQLFluff INI. ok is false for a pyproject.toml without
// SQLFluff settings.
func readSQLFluffFile(path string) (sqlfluffConfig, bool, error) {
	raw, err := fsbound.ReadFile(path, maxSQLFluffConfigBytes)
	if err != nil {
		return nil, false, err
	}

	if strings.EqualFold(filepath.Base(path), "pyproject.toml") {
		return parseSQLFluffPyproject(string(raw))
	}

	cfg, err := parseSQLFluffINI(string(raw))

	return cfg, err == nil, err
}
