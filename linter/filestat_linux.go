//go:build linux

package linter

import (
	"io/fs"
	"syscall"
)

func sysFileID(info fs.FileInfo) (ctimeNs int64, ino, dev uint64) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, 0
	}

	return st.Ctim.Nano(), st.Ino, st.Dev
}
