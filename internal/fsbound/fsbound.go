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
	"slices"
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
// Each directory listing spends the remaining entry budget before descent.
// For an oversized directory only a filesystem-selected subset can be sorted.
//
//   - It skips the folders SkipDir names and unreadable subfolders, and
//     does not follow symbolic links.
//   - It stops after lim.MaxEntries entries and does not enter folders
//     deeper than lim.MaxDepth. Truncated reports either cut.
//   - A missing root yields no files and no error. An error from fn ends
//     the walk and is returned.
func Walk(root string, lim Limits, fn func(path string, d fs.DirEntry) error) (truncated bool, err error) {
	root = filepath.Clean(root)
	info, err := os.Lstat(root)
	if errors.Is(err, fs.ErrNotExist) || (err == nil && !info.IsDir()) {
		return false, nil
	}
	if err != nil {
		return false, err
	}

	w := walker{remaining: max(lim.MaxEntries, 0), maxDepth: lim.MaxDepth, fn: fn}
	err = w.walkDir(root, 0)

	return w.truncated, err
}

type walker struct {
	remaining int
	maxDepth  int
	fn        func(path string, d fs.DirEntry) error
	truncated bool
}

func (w *walker) walkDir(path string, depth int) error {
	entries, err := w.readDir(path)
	if err != nil {
		if depth > 0 || errors.Is(err, fs.ErrNotExist) {
			return nil
		}

		return err
	}

	for _, entry := range entries {
		switch {
		case entry.Type().IsRegular():
			err = w.fn(filepath.Join(path, entry.Name()), entry)
		case !entry.IsDir() || SkipDir(entry.Name()):
			continue
		case depth >= w.maxDepth:
			w.truncated = true
		case w.remaining > 0 || !w.truncated:
			// At the exact entry limit, probe for a child before
			// reporting truncation. An empty directory still fits.
			err = w.walkDir(filepath.Join(path, entry.Name()), depth+1)
		}
		if err != nil {
			return err
		}
	}

	return nil
}

func (w *walker) readDir(path string) ([]fs.DirEntry, error) {
	dir, err := openNonBlockingNoFollow(path)
	if err != nil {
		return nil, err
	}
	defer dir.Close()

	var entries []fs.DirEntry
	for {
		// One lookahead distinguishes an exact fit from a truncated directory.
		// ReadDir(0) would load every sibling.
		batch, readErr := dir.ReadDir(min(w.remaining, 255) + 1)
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return nil, readErr
		}
		n := min(w.remaining, len(batch))
		entries = append(entries, batch[:n]...)
		w.remaining -= n
		if n < len(batch) {
			w.truncated = true

			break
		}
		if readErr != nil || n == 0 {
			break
		}
	}
	slices.SortFunc(entries, func(a, b fs.DirEntry) int {
		return strings.Compare(a.Name(), b.Name())
	})

	return entries, nil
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
