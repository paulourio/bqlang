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

// relPath returns target relative to baseDir, folding directory prefix case on
// case-insensitive platforms (such as macOS when an LSP client lowercases
// document URIs) while preserving target's own suffix casing.
func relPath(baseDir, target string) (string, error) {
	rel, err := filepath.Rel(baseDir, target)
	if !caseFoldPaths || (err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))) {
		return rel, err
	}

	cleanBase := filepath.Clean(baseDir)
	cleanTarget := filepath.Clean(target)
	if strings.EqualFold(cleanBase, cleanTarget) {
		return ".", nil
	}

	sep := string(filepath.Separator)
	prefix := cleanBase
	if !strings.HasSuffix(prefix, sep) {
		prefix += sep
	}

	if len(cleanTarget) > len(prefix) && strings.EqualFold(cleanTarget[:len(prefix)], prefix) {
		return cleanTarget[len(prefix):], nil
	}

	return filepath.Rel(strings.ToLower(cleanBase), strings.ToLower(cleanTarget))
}
