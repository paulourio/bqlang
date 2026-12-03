package bqconfig

import (
	"io/fs"
	"os"
	"time"
)

// statID is the identity of a file or directory as far as cache validation
// is concerned. Two equal statIDs mean the entry was not edited, replaced,
// moved or restored in between.
type statID struct {
	mtime int64 // modification time, ns since the epoch
	ctime int64 // status change time, ns; 0 where the platform has none
	size  int64
	ino   uint64
	dev   uint64
}

// fileInfo is what discovery needs from one stat call.
type fileInfo struct {
	id    statID
	isDir bool
	// uid is the owner; owned reports whether uid is meaningful here.
	uid   uint32
	owned bool
}

// statPath stats path, following symlinks.
func statPath(path string) (fileInfo, error) {
	info, err := os.Stat(path)
	if err != nil {
		return fileInfo{}, err
	}

	return infoFromStat(info), nil
}

// lstatPath stats path without following a final symlink, so callers can
// inspect the link's own ownership before opening its target.
func lstatPath(path string) (fileInfo, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return fileInfo{}, err
	}

	return infoFromStat(info), nil
}

func modTime(info fs.FileInfo) int64 { return info.ModTime().UnixNano() }

// racyWindow is how close to its own parse time a file's mtime may be before
// the cache stops trusting the timestamp alone (Git's racy-index rule for
// coarse clocks: HFS+ has 1 s and FAT 2 s resolution).
const racyWindow = 2 * time.Second
