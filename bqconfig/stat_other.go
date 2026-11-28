//go:build !linux && !darwin

package bqconfig

import "io/fs"

// infoFromStat falls back to mtime and size where no Unix stat is available;
// ownership checks and mount boundaries are then skipped.
func infoFromStat(info fs.FileInfo) fileInfo {
	return fileInfo{
		id:    statID{mtime: modTime(info), size: info.Size()},
		isDir: info.IsDir(),
	}
}
