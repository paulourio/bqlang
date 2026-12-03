package main

import (
	"context"
	"io"

	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/buildinfo"
	"github.com/paulourio/bqlang/internal/lintcli"
)

func runCheck(
	ctx context.Context,
	args []string,
	stdin io.Reader,
	stdout, stderr io.Writer,
	storeOpts ...catalog.StoreOption,
) int {
	return lintcli.Run(ctx, lintcli.ProfileBQPLS, buildinfo.Version(version), args, stdin, stdout, stderr, storeOpts...)
}
