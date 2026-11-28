//go:build linux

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
		out.id.ctime = st.Ctim.Nano()
		out.id.ino = st.Ino
		out.id.dev = st.Dev
		out.uid = st.Uid
		out.owned = true
	}

	return out
}
