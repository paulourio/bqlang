//go:build !unix

package fsbound

import "os"

func openNonBlocking(path string) (*os.File, error) {
	return os.Open(path) //nolint:gosec // path is validated by callers
}

func openNonBlockingNoFollow(path string) (*os.File, error) {
	return os.Open(path) //nolint:gosec // path is validated by callers
}
