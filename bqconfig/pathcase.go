package bqconfig

import (
	"path/filepath"
	"runtime"
	"strings"
)

// caseFoldPaths reports whether paths compare case-insensitively here.
// macOS and Windows volumes are case-insensitive by default, and some
// clients (Monaco's LSP client) lowercase document URIs, so a home check
// must not depend on case there.
var caseFoldPaths = runtime.GOOS == "darwin" || runtime.GOOS == "windows"

func samePath(a, b string) bool {
	if caseFoldPaths {
		return strings.EqualFold(a, b)
	}

	return a == b
}

// within reports whether path is inside dir (or equal to it).
func within(path, dir string) bool {
	if caseFoldPaths {
		path, dir = strings.ToLower(path), strings.ToLower(dir)
	}

	rel, err := filepath.Rel(dir, path)

	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
