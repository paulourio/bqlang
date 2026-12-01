// Command bqlint lints BigQuery SQL and Jinja2/dbt files using pure-Go flat IR
// and optional catalog resolution.
package main

import (
	"context"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/buildinfo"
	"github.com/paulourio/bqlang/internal/lintcli"
	"github.com/paulourio/bqlang/internal/workerpool"
)

var version = "dev"

func main() {
	if workerpool.Role() == lintcli.WorkerRole {
		os.Exit(lintcli.ServeWorker(lintcli.ProfileStandalone, versionString(), os.Stdin, os.Stdout, os.Stderr))
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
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
	return buildinfo.Version(version)
}
