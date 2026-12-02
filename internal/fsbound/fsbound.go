// Package fsbound reads user folders and files within fixed limits, so a
// folder that holds a repository checkout, a dependency tree or a data
// dump cannot stall the language server or exhaust its memory.
//
// Code that runs inside an editor or an embedding app reads user folders
// and files through this package (see CLAUDE.md, "Bounded resources").
// It mirrors bqui's internal/fsbound.
package fsbound

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// ErrTooLarge reports a file over the caller's size limit.
var ErrTooLarge = errors.New("file too large")

// Limits caps a walk. Entries counts files and folders visited; MaxDepth
// counts folders below the root (the root's own files are at depth 0).
type Limits struct {
	MaxEntries int
	MaxDepth   int
}

// DefaultLimits suit a folder of hand-written files.
var DefaultLimits = Limits{MaxEntries: 20_000, MaxDepth: 8}

// skippedDirs are dependency, build and cache trees. Hidden folders (.git,
// .venv, .idea, ...) are skipped by name.
var skippedDirs = map[string]bool{
	"node_modules":     true,
	"bower_components": true,
	"vendor":           true,
	"site-packages":    true,
	"__pycache__":      true,
	"target":           true,
	"dist":             true,
	"build":            true,
}

// SkipDir reports whether a walk leaves out the folder called name.
func SkipDir(name string) bool {
	return strings.HasPrefix(name, ".") || skippedDirs[name]
}

// Walk calls fn for every regular file below root, in lexical order.
//
//   - It skips the folders SkipDir names and unreadable subfolders, and
//     does not follow symbolic links.
//   - It stops after lim.MaxEntries entries and does not enter folders
//     deeper than lim.MaxDepth; truncated reports either cut.
//   - A missing root yields no files and no error. An error from fn ends
//     the walk and is returned.
func Walk(root string, lim Limits, fn func(path string, d fs.DirEntry) error) (truncated bool, err error) {
	root = filepath.Clean(root)
	if info, lerr := os.Lstat(root); lerr == nil && info.Mode()&os.ModeSymlink != 0 {
		return false, nil
	}

	w := walker{root: root, lim: lim, fn: fn}
	err = filepath.WalkDir(root, w.visit)

	return w.truncated, err
}

type walker struct {
	root      string
	lim       Limits
	fn        func(path string, d fs.DirEntry) error
	entries   int
	truncated bool
}

func (w *walker) visit(path string, d fs.DirEntry, werr error) error {
	switch {
	case werr != nil:
		return w.failed(path, d, werr)
	case path == w.root:
		return nil
	}

	if w.entries++; w.entries > w.lim.MaxEntries {
		w.truncated = true

		return filepath.SkipAll
	}

	if d.IsDir() {
		return w.enter(path, d.Name())
	}

	if !d.Type().IsRegular() {
		return nil
	}

	return w.fn(path, d)
}

// failed handles an unreadable entry: a missing root ends the walk
// quietly, another root error is returned, and anything below the root is
// skipped.
func (w *walker) failed(path string, d fs.DirEntry, werr error) error {
	if path == w.root {
		if errors.Is(werr, fs.ErrNotExist) {
			return filepath.SkipAll
		}

		return werr
	}

	if d != nil && d.IsDir() {
		return filepath.SkipDir
	}

	return nil
}

func (w *walker) enter(path, name string) error {
	if SkipDir(name) {
		return filepath.SkipDir
	}

	if depth(w.root, path) > w.lim.MaxDepth {
		w.truncated = true

		return filepath.SkipDir
	}

	return nil
}

// depth counts the folders between root and path (a folder directly in
// root has depth 1).
func depth(root, path string) int {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return 0
	}

	return strings.Count(filepath.ToSlash(rel), "/") + 1
}

// ReadFile reads a regular file of at most limit bytes. A larger file, or a
// device or pipe, fails with ErrTooLarge or an error naming its kind,
// without reading it.
func ReadFile(path string, limit int64) ([]byte, error) {
	b, _, err := ReadFileWithInfo(path, limit)

	return b, err
}

// ReadFileWithInfo behaves like ReadFile and also returns the fs.FileInfo from
// f.Stat() on the open file descriptor so callers can inspect ownership or
// inode identity without a second path-based stat.
func ReadFileWithInfo(path string, limit int64) ([]byte, fs.FileInfo, error) {
	f, err := openNonBlocking(path)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()

	return ReadOpenFile(f, path, limit)
}

// ReadFileNoFollow reads a regular file of at most limit bytes without
// following a final symlink (O_NOFOLLOW on Unix). Use it for workspace and
// schema-directory walks where symlinks must not escape the walked tree.
func ReadFileNoFollow(path string, limit int64) ([]byte, error) {
	f, err := openNonBlockingNoFollow(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	b, _, err := ReadOpenFile(f, path, limit)

	return b, err
}

// ReadOpenFile validates f via f.Stat() (regular file, size <= limit) and
// reads at most limit bytes from it, returning the bytes and the FileInfo.
func ReadOpenFile(f *os.File, path string, limit int64) ([]byte, fs.FileInfo, error) {
	info, err := f.Stat()
	if err != nil {
		return nil, nil, err
	}

	if !info.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("%s is not a regular file", filepath.Base(path))
	}

	if info.Size() > limit {
		return nil, nil, tooLarge(path, info.Size(), limit)
	}

	// The file can grow between Stat and the read.
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, nil, err
	}

	if int64(len(b)) > limit {
		return nil, nil, tooLarge(path, int64(len(b)), limit)
	}

	return b, info, nil
}

// ReadHead reads at most n bytes from the start of a regular file.
func ReadHead(path string, n int) ([]byte, error) {
	f, err := openNonBlocking(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil, err
	}

	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", filepath.Base(path))
	}

	return io.ReadAll(io.LimitReader(f, int64(n)))
}

func tooLarge(path string, size, limit int64) error {
	return fmt.Errorf("%s is %s, over the %s limit: %w", filepath.Base(path), mib(size), mib(limit), ErrTooLarge)
}

func mib(n int64) string {
	const m = 1 << 20
	if n >= m {
		return fmt.Sprintf("%.1f MiB", float64(n)/m)
	}

	return fmt.Sprintf("%d KiB", (n+1023)/1024)
}
