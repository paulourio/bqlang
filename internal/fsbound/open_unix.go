//go:build unix

package fsbound

import (
	"os"
	"syscall"
)

// openNonBlocking opens path without blocking on a FIFO (named pipe) with no
// writer. Regular files ignore O_NONBLOCK on POSIX, and callers immediately
// reject non-regular files via f.Stat().
func openNonBlocking(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
}

// openNonBlockingNoFollow opens path without following a final symlink and
// without blocking on a FIFO.
func openNonBlockingNoFollow(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
}
