//go:build unix

package fsbound

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestReadFileAndReadHeadRejectFIFOWithoutBlocking(t *testing.T) {
	t.Parallel()

	fifo := filepath.Join(t.TempDir(), "pipe.sql")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}

	for _, tc := range []struct {
		name string
		fn   func() error
	}{
		{"ReadFile", func() error { _, err := ReadFile(fifo, 1024); return err }},
		{"ReadHead", func() error { _, err := ReadHead(fifo, 64); return err }},
	} {
		done := make(chan error, 1)
		go func() { done <- tc.fn() }()

		select {
		case err := <-done:
			if err == nil {
				t.Fatalf("%s: expected error for FIFO, got nil", tc.name)
			}
		case <-time.After(time.Second):
			t.Fatalf("%s: blocked on FIFO", tc.name)
		}
	}
}

func TestWalkDoesNotFollowSymlinkRootWithTrailingSlash(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	if err := os.MkdirAll(target, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "secret.sql"), []byte("SELECT 1"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}

	var visited []string
	_, err := Walk(link+string(filepath.Separator), Limits{MaxEntries: 100, MaxDepth: 4}, func(p string, d os.DirEntry) error {
		if !d.IsDir() {
			visited = append(visited, p)
		}

		return nil
	})
	if err != nil {
		t.Fatalf("Walk: %v", err)
	}
	if len(visited) != 0 {
		t.Fatalf("Walk(link/) followed symlink root and visited %v", visited)
	}
}

func TestReadFileNoFollowRejectsSymlinkWhileReadFileAllowsIt(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	realFile := filepath.Join(dir, "real.json")
	if err := os.WriteFile(realFile, []byte(`{"ok":true}`), 0o600); err != nil {
		t.Fatal(err)
	}

	link := filepath.Join(dir, "link.json")
	if err := os.Symlink(realFile, link); err != nil {
		t.Fatal(err)
	}

	// ReadFile follows symlinks (required for symlinked user dotfiles).
	got, info, err := ReadFileWithInfo(link, 1024)
	if err != nil {
		t.Fatalf("ReadFileWithInfo(link): %v", err)
	}

	if string(got) != `{"ok":true}` || info.Size() != int64(len(got)) {
		t.Fatalf("unexpected ReadFileWithInfo result: %q size=%d", got, info.Size())
	}

	// ReadFileNoFollow rejects symlinks via O_NOFOLLOW.
	if _, noFollowErr := ReadFileNoFollow(link, 1024); noFollowErr == nil {
		t.Fatalf("ReadFileNoFollow(link) succeeded; expected O_NOFOLLOW error")
	}

	// ReadFileNoFollow succeeds on regular files.
	got, err = ReadFileNoFollow(realFile, 1024)
	if err != nil || string(got) != `{"ok":true}` {
		t.Fatalf("ReadFileNoFollow(realFile): err=%v got=%q", err, got)
	}
}
