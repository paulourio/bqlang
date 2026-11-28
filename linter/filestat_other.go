//go:build !linux && !darwin

package linter

import "io/fs"

// sysFileID has no Unix stat to read here; the stat fast path then relies
// on mtime and size, still guarded by the racy-window rule.
func sysFileID(fs.FileInfo) (ctimeNs int64, ino, dev uint64) {
	return 0, 0, 0
}
