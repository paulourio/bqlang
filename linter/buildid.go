package linter

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"runtime/debug"
	"sync"
)

// buildFingerprint identifies the running build for the lint cache's config
// digest. The version string alone is the same across dirty rebuilds,
// -buildvcs=false and "dev" builds, so a change to rule code would keep
// serving diagnostics cached by the previous binary. It is computed once per
// process.
var buildFingerprint = sync.OnceValue(func() [32]byte {
	var buildInfo string
	if info, ok := debug.ReadBuildInfo(); ok {
		buildInfo = info.String()
	}

	exe, err := os.Executable()
	if err == nil {
		if resolved, evalErr := filepath.EvalSymlinks(exe); evalErr == nil {
			exe = resolved
		}
	}

	return buildFingerprintOf(Rules(), buildInfo, exe)
})

// buildFingerprintOf digests the rule registry, the build information (main
// module, dependency versions and sums, build settings including VCS
// stamping) and the identity of the executable file at exePath. The file is
// identified by its stat rather than its content: any rebuild rewrites it and
// so changes its ctime, which no tool can restore, without reading the whole
// binary on every run. An unknown executable contributes nothing, leaving
// the other parts.
func buildFingerprintOf(rules []RuleMeta, buildInfo, exePath string) [32]byte {
	h := sha256.New()

	writeHashInt64(h, int64(len(rules)))
	for _, r := range rules {
		_, _ = fmt.Fprintf(h, "%#v\n", r)
	}
	writeHashString(h, buildInfo)

	writeHashString(h, exePath)
	if exePath != "" {
		if info, statErr := os.Stat(exePath); statErr == nil {
			st := FileStatOf(info)
			writeHashInt64(h, st.MtimeNs)
			writeHashInt64(h, st.Size)
			_, _ = h.Write(st.fileID())
		}
	}

	var out [32]byte
	copy(out[:], h.Sum(nil))

	return out
}
