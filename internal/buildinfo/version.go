// Package buildinfo formats CLI version strings from ldflags or Go VCS build
// info so bqfmt, bqlint, and bqpls share one canonical implementation.
package buildinfo

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"runtime/debug"
	"strings"
)

// Version returns override when non-empty and not "dev", otherwise derives
// the version from runtime/debug.ReadBuildInfo.
func Version(override string) string {
	if override != "" && override != "dev" {
		return override
	}

	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "dev"
	}

	if info.Main.Version != "" && info.Main.Version != "(devel)" {
		return info.Main.Version
	}

	var (
		rev      string
		modified bool
	)

	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			rev = s.Value
		case "vcs.modified":
			modified = s.Value == "true"
		}
	}

	if rev == "" {
		return "dev"
	}

	if len(rev) > 12 {
		rev = rev[:12]
	}

	if modified {
		return "dev+" + rev + "-dirty"
	}

	return "dev+" + rev
}

// FormatVersion formats "<binary> <version>" using Version(override).
// When binary is empty, it returns Version(override) directly.
func FormatVersion(binary, override string) string {
	ver := Version(override)
	if binary == "" {
		return ver
	}

	return binary + " " + ver
}

// RunVersion implements the shared "version" subcommand for CLI binaries.
func RunVersion(binary, override string, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet(binary+" version", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintf(stderr, "usage: %s version\n", binary)
	}

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}

		return 2
	}

	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "%s version: unexpected arguments: %s\n", binary, strings.Join(fs.Args(), " "))
		fs.Usage()

		return 2
	}

	fmt.Fprintln(stdout, FormatVersion(binary, override))

	return 0
}
