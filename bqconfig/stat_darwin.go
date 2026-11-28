//go:build darwin

package bqconfig

import (
	"io/fs"
	"syscall"
)

func infoFromStat(info fs.FileInfo) fileInfo {
	out := fileInfo{
		id:    statID{mtime: modTime(info), size: info.Size()},
		isDir: info.IsDir(),
	}

	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		out.id.ctime = st.Ctimespec.Nano()
		out.id.ino = st.Ino
		out.id.dev = uint64(st.Dev) //nolint:gosec // device numbers are non-negative
		out.uid = st.Uid
		out.owned = true
	}

	return out
}
