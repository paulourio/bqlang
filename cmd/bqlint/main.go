// Command bqlint lints BigQuery SQL and Jinja2/dbt files using pure-Go flat IR
// and optional catalog resolution.
package main

import (
	"context"
	"io"
	"os"
	"runtime/debug"

	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/lintcli"
	"github.com/paulourio/bqlang/internal/workerpool"
)

var version = "dev"

func main() {
	if workerpool.Role() == lintcli.WorkerRole {
		os.Exit(lintcli.ServeWorker(lintcli.ProfileStandalone, versionString(), os.Stdin, os.Stdout, os.Stderr))
	}

	os.Exit(run(context.Background(), os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func run(
	ctx context.Context,
	args []string,
	stdin io.Reader,
	stdout, stderr io.Writer,
	storeOpts ...catalog.StoreOption,
) int {
	return lintcli.Run(ctx, lintcli.ProfileStandalone, versionString(), args, stdin, stdout, stderr, storeOpts...)
}

func versionString() string {
	if version != "" && version != "dev" {
		return version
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
