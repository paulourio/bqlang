package linter

import (
	"encoding/binary"
	"io/fs"
	"time"
)

// lintCacheRacyWindow is how close to the time it was observed a file's
// mtime or ctime may be before the lint cache stops trusting the stat alone
// (Git's racy-index rule): a write within the filesystem's timestamp
// granularity of the read can leave both unchanged. HFS+ has 1 s and FAT
// 2 s resolution.
const lintCacheRacyWindow = 2 * time.Second

// FileStat identifies one version of a file for the lint cache's stat fast
// path. Two equal stats, other than ObservedNs, mean the file was not
// edited, replaced or restored in between, unless the stat was racy when
// the entry was written.
type FileStat struct {
	MtimeNs int64
	Size    int64
	// CtimeNs, Ino and Dev are zero where the platform has no Unix stat.
	// Unlike mtime, ctime cannot be set from user space, so it catches
	// tools that preserve mtime (cp -p, rsync -t, touch -d).
	CtimeNs int64
	Ino     uint64
	Dev     uint64
	// ObservedNs is when the stat was taken; it must not be later than the
	// read of the content the entry is written for.
	ObservedNs int64
}

// FileStatOf returns the FileStat of info, observed now.
func FileStatOf(info fs.FileInfo) FileStat {
	st := FileStat{
		MtimeNs:    info.ModTime().UnixNano(),
		Size:       info.Size(),
		ObservedNs: time.Now().UnixNano(),
	}
	st.CtimeNs, st.Ino, st.Dev = sysFileID(info)

	return st
}

// fileID encodes the parts of st beyond mtime and size.
func (st FileStat) fileID() []byte {
	out := make([]byte, 0, 24)
	out = binary.LittleEndian.AppendUint64(out, uint64(st.CtimeNs)) //nolint:gosec // bit pattern only, compared for equality
	out = binary.LittleEndian.AppendUint64(out, st.Ino)
	out = binary.LittleEndian.AppendUint64(out, st.Dev)

	return out
}

// racy reports whether a write after ObservedNs could have left the stat
// unchanged, so it cannot vouch for the content read after it.
func (st FileStat) racy() bool {
	limit := st.ObservedNs - int64(lintCacheRacyWindow)

	return st.MtimeNs >= limit || st.CtimeNs >= limit
}
