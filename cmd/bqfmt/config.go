package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/formatter"
	"github.com/paulourio/bqlang/internal/fsbound"
)

// configLoader resolves formatting options and prints each configuration
// warning once.
type configLoader struct {
	inner *bqconfig.Loader

	mu     sync.Mutex
	warn   io.Writer
	warned map[string]bool
}

func newConfigLoader(explicitPath string, warn io.Writer) (*configLoader, error) {
	inner, err := bqconfig.NewLoader(explicitPath)
	if err != nil {
		return nil, err
	}

	return &configLoader{inner: inner, warn: warn, warned: map[string]bool{}}, nil
}

func (c *configLoader) optionsFor(filename string, isStdin bool) (*formatter.PrintOptions, error) {
	cfg, err := c.inner.ConfigFor(filename, isStdin)
	if err != nil {
		return nil, err
	}

	c.mu.Lock()
	for _, w := range cfg.Warnings {
		if !c.warned[w] {
			c.warned[w] = true
			fmt.Fprintf(c.warn, "bqfmt: warning: %s\n", w)
		}
	}
	c.mu.Unlock()

	return cfg.PrintOptions, nil
}

// runConfigCommand handles `bqfmt config migrate [dir]`: it writes
// dir/.bqlang/config.toml from dir/.bqfmt.toml and keeps the old file as
// .bqfmt.toml.bak.
func runConfigCommand(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] != "migrate" || len(args) > 2 {
		fmt.Fprintln(stderr, "usage: bqfmt config migrate [dir]")

		return 2
	}

	dir := "."
	if rest := args[1:]; len(rest) == 1 {
		dir = rest[0]
	}

	// The directory is the user's own command-line argument; every file
	// operation goes through an os.Root so it stays inside that directory.
	legacy := filepath.Join(filepath.Clean(dir), bqconfig.LegacyFileName)
	target := bqconfig.FolderConfigPath(filepath.Clean(dir))

	root, err := os.OpenRoot(dir)
	if err != nil {
		fmt.Fprintf(stderr, "bqfmt: %v\n", err)

		return 1
	}
	defer root.Close()

	relTarget := filepath.Join(bqconfig.DirName, bqconfig.FileName)

	if _, statErr := root.Stat(relTarget); statErr == nil {
		fmt.Fprintf(stderr, "bqfmt: %s already exists; not overwriting it\n", target)

		return 1
	} else if !errors.Is(statErr, fs.ErrNotExist) {
		fmt.Fprintf(stderr, "bqfmt: %v\n", statErr)

		return 1
	}

	legacyFile, err := root.Open(bqconfig.LegacyFileName)
	if err != nil {
		fmt.Fprintf(stderr, "bqfmt: read config %s: %v\n", legacy, err)

		return 1
	}

	legacyData, _, readErr := fsbound.ReadOpenFile(legacyFile, legacy, bqconfig.MaxFileBytes)
	_ = legacyFile.Close()
	if readErr != nil {
		fmt.Fprintf(stderr, "bqfmt: read config %s: %v\n", legacy, readErr)

		return 1
	}

	content, notes, err := bqconfig.MigrateLegacyBytes(legacy, legacyData)
	if err != nil {
		fmt.Fprintf(stderr, "bqfmt: %v\n", err)

		return 1
	}

	// A folder meant to be committed, like .vscode.
	mkErr := root.Mkdir(bqconfig.DirName, 0o755)
	createdDir := mkErr == nil

	if mkErr != nil && !errors.Is(mkErr, fs.ErrExist) {
		fmt.Fprintf(stderr, "bqfmt: %v\n", mkErr)

		return 1
	}

	if err := root.WriteFile(relTarget, content, 0o644); err != nil {
		fmt.Fprintf(stderr, "bqfmt: %v\n", err)

		return 1
	}

	if err := root.Rename(bqconfig.LegacyFileName, bqconfig.LegacyFileName+".bak"); err != nil {
		_ = root.Remove(relTarget)
		if createdDir {
			_ = root.Remove(bqconfig.DirName)
		}

		fmt.Fprintf(stderr, "bqfmt: %v\n", err)

		return 1
	}

	fmt.Fprintf(stdout, "wrote %s; the old file is now %s.bak\n", target, legacy)

	for _, n := range notes {
		fmt.Fprintf(stdout, "note: %s\n", n)
	}

	return 0
}
