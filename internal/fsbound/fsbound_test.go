package fsbound

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func touch(t *testing.T, path string, size int64) {
	t.Helper()

	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}

	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}

	if err := f.Truncate(size); err != nil { // sparse: no disk cost
		t.Fatal(err)
	}

	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func walkNames(t *testing.T, root string, lim Limits) ([]string, bool) {
	t.Helper()

	var got []string

	truncated, err := Walk(root, lim, func(path string, _ fs.DirEntry) error {
		rel, _ := filepath.Rel(root, path)
		got = append(got, filepath.ToSlash(rel))

		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	return got, truncated
}

func TestWalkSkipsHiddenAndDependencyFolders(t *testing.T) {
	root := t.TempDir()
	for _, p := range []string{
		"a.sql", "sub/b.sql",
		".git/objects/x.sql", ".venv/lib/y.sql",
		"node_modules/pkg/z.sql", "sub/vendor/v.sql", "sub/__pycache__/c.sql",
	} {
		touch(t, filepath.Join(root, p), 1)
	}

	got, truncated := walkNames(t, root, DefaultLimits)
	if want := []string{"a.sql", "sub/b.sql"}; !slices.Equal(got, want) || truncated {
		t.Fatalf("got %v truncated=%v, want %v", got, truncated, want)
	}
}

func TestWalkRootNamedLikeSkippedFolderIsWalked(t *testing.T) {
	root := filepath.Join(t.TempDir(), "build")
	touch(t, filepath.Join(root, "q.sql"), 1)

	if got, _ := walkNames(t, root, DefaultLimits); !slices.Equal(got, []string{"q.sql"}) {
		t.Fatalf("got %v", got)
	}
}

func TestWalkStopsAtMaxEntries(t *testing.T) {
	root := t.TempDir()
	for i := range 50 {
		touch(t, filepath.Join(root, strings.Repeat("f", i+1)), 0)
	}

	got, truncated := walkNames(t, root, Limits{MaxEntries: 10, MaxDepth: 8})
	if len(got) != 10 || !truncated {
		t.Fatalf("got %d files truncated=%v, want 10 and true", len(got), truncated)
	}

	// Control: a limit above the count lists everything, uncut.
	if got, truncated := walkNames(t, root, Limits{MaxEntries: 50, MaxDepth: 8}); len(got) != 50 || truncated {
		t.Fatalf("control: got %d truncated=%v", len(got), truncated)
	}
}

func TestWalkStopsAtMaxDepth(t *testing.T) {
	root := t.TempDir()
	touch(t, filepath.Join(root, "1/2/ok.sql"), 0)
	touch(t, filepath.Join(root, "1/2/3/deep.sql"), 0)

	got, truncated := walkNames(t, root, Limits{MaxEntries: 100, MaxDepth: 2})
	if !slices.Equal(got, []string{"1/2/ok.sql"}) || !truncated {
		t.Fatalf("got %v truncated=%v", got, truncated)
	}
}

func TestWalkDoesNotFollowSymlinks(t *testing.T) {
	root := t.TempDir()
	touch(t, filepath.Join(root, "a.sql"), 0)

	// A link back to the root would loop forever if followed.
	if err := os.Symlink(root, filepath.Join(root, "loop")); err != nil {
		t.Skip(err)
	}

	if got, truncated := walkNames(t, root, DefaultLimits); !slices.Equal(got, []string{"a.sql"}) || truncated {
		t.Fatalf("got %v truncated=%v", got, truncated)
	}
}

func TestWalkSkipsUnreadableSubfolders(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads everything")
	}

	root := t.TempDir()
	touch(t, filepath.Join(root, "a.sql"), 0)
	touch(t, filepath.Join(root, "locked/b.sql"), 0)

	if err := os.Chmod(filepath.Join(root, "locked"), 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(root, "locked"), 0o750) })

	if got, _ := walkNames(t, root, DefaultLimits); !slices.Equal(got, []string{"a.sql"}) {
		t.Fatalf("got %v", got)
	}
}

func TestWalkMissingRootAndCallbackError(t *testing.T) {
	if got, truncated := walkNames(t, filepath.Join(t.TempDir(), "missing"), DefaultLimits); len(got) != 0 || truncated {
		t.Fatalf("missing root: got %v", got)
	}

	root := t.TempDir()
	touch(t, filepath.Join(root, "a.sql"), 0)

	stop := errors.New("stop")
	if _, err := Walk(root, DefaultLimits, func(string, fs.DirEntry) error { return stop }); !errors.Is(err, stop) {
		t.Fatalf("err = %v, want stop", err)
	}
}

func TestReadFileLimit(t *testing.T) {
	dir := t.TempDir()
	at, over := filepath.Join(dir, "at"), filepath.Join(dir, "over")
	touch(t, at, 1<<20)
	touch(t, over, 1<<20+1)

	if b, err := ReadFile(at, 1<<20); err != nil || len(b) != 1<<20 {
		t.Fatalf("at limit: %d bytes, %v", len(b), err)
	}

	_, err := ReadFile(over, 1<<20)
	if !errors.Is(err, ErrTooLarge) {
		t.Fatalf("over limit: err = %v, want ErrTooLarge", err)
	}

	if !strings.Contains(err.Error(), "over the 1.0 MiB limit") {
		t.Fatalf("message %q does not name the limit", err)
	}
}

func TestReadFileRejectsNonRegular(t *testing.T) {
	if _, err := ReadFile(t.TempDir(), 1<<20); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("folder: err = %v", err)
	}

	// /dev/zero reports size 0 and never ends.
	if _, err := os.Stat("/dev/zero"); err == nil {
		if _, err := ReadFile("/dev/zero", 1<<20); err == nil {
			t.Fatal("/dev/zero read without error")
		}

		if _, err := ReadHead("/dev/zero", 16); err == nil {
			t.Fatal("/dev/zero head read without error")
		}
	}
}

func TestReadHead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "q.sql")
	if err := os.WriteFile(path, []byte("0123456789"), 0o600); err != nil {
		t.Fatal(err)
	}

	if b, err := ReadHead(path, 4); err != nil || string(b) != "0123" {
		t.Fatalf("got %q, %v", b, err)
	}

	if b, err := ReadHead(path, 64); err != nil || string(b) != "0123456789" {
		t.Fatalf("short file: got %q, %v", b, err)
	}
}

func TestWalkWideDirectory(t *testing.T) {
	root := t.TempDir()
	const count = 512
	for i := range count {
		touch(t, filepath.Join(root, strconv.Itoa(count-i)), 0)
	}

	// Listing the whole directory allocates at least one DirEntry per file.
	// A one-entry walk only needs its entry and one lookahead, even when
	// the directory contains several batches of siblings.
	allocs := testing.AllocsPerRun(3, func() {
		got, cut := walkNames(t, root, Limits{MaxEntries: 1})
		if len(got) != 1 || !cut {
			t.Fatalf("visited %d files, truncated=%v", len(got), cut)
		}
	})
	if allocs >= count {
		t.Fatalf("one-entry walk allocated %.0f objects for %d siblings", allocs, count)
	}

	got, cut := walkNames(t, root, Limits{MaxEntries: count})
	if cut || len(got) != count || !slices.IsSorted(got) {
		t.Fatalf("exact-fit walk failed: %d files, truncated=%v", len(got), cut)
	}

	if names, truncated := walkNames(t, root, Limits{}); len(names) != 0 || !truncated {
		t.Fatalf("zero budget: %d files, truncated=%v", len(names), truncated)
	}
}
