package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// defaultMaxInputBytes caps single-file and stdin reads to 64 MiB so
// unbounded or adversarial inputs cannot exhaust process memory.
const defaultMaxInputBytes int64 = 64 << 20

func (c *cliRunner) readLimit() int64 {
	if c.maxInputBytes > 0 {
		return c.maxInputBytes
	}

	return defaultMaxInputBytes
}

func (c *cliRunner) acquireFDSem() error {
	if done := c.ctxDone(); done != nil {
		select {
		case c.fdSem <- struct{}{}:
			return nil
		case <-done:
			return c.ctxErr()
		}
	}

	c.fdSem <- struct{}{}

	return nil
}

// readFile reads the contents of filename, described by info, bounded by
// c.readLimit(). If in is non-nil, readFile reads directly from it. Otherwise,
// readFile opens and reads the file itself, with the number of
// concurrently-open files bounded by c.fdSem.
func (c *cliRunner) readFile(filename string, info fs.FileInfo, in io.Reader) ([]byte, error) {
	limit := c.readLimit()

	if info != nil && info.Mode().IsRegular() && info.Size() > limit {
		return nil, fmt.Errorf("read %s: file size %d exceeds maximum allowed %d bytes", filename, info.Size(), limit)
	}

	if in == nil {
		if err := c.acquireFDSem(); err != nil {
			return nil, err
		}

		f, err := os.Open(filename)
		if err != nil {
			<-c.fdSem

			return nil, fmt.Errorf("open %s: %w", filename, err)
		}

		in = f

		defer func() {
			_ = f.Close()

			<-c.fdSem
		}()
	}

	size := -1
	if info != nil && info.Mode().IsRegular() && int64(int(info.Size())) == info.Size() {
		size = int(info.Size())
	}

	if size+1 <= 0 {
		src, err := io.ReadAll(io.LimitReader(in, limit+1))
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", filename, err)
		}

		if int64(len(src)) > limit {
			return nil, fmt.Errorf("read %s: input exceeds maximum allowed %d bytes", filename, limit)
		}

		return src, nil
	}

	src := make([]byte, size+1)

	n, err := io.ReadFull(in, src)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return nil, fmt.Errorf("read %s: %w", filename, err)
	}

	if n < size {
		return nil, fmt.Errorf("error: size of %s changed during reading (from %d to %d bytes)", filename, size, n)
	} else if n > size {
		return nil, fmt.Errorf("error: size of %s changed during reading (from %d to >=%d bytes)", filename, size, len(src))
	}

	return src[:n], nil
}

// writeFile atomically replaces filename (resolving symlinks so the symlink
// itself is preserved and the temp file lives in the target's parent directory)
// with formatted, syncing the temp file before renaming.
func (c *cliRunner) writeFile(
	filename string,
	formatted []byte,
	perm fs.FileMode,
) error {
	target := filename
	if resolved, err := filepath.EvalSymlinks(filename); err == nil {
		target = resolved
	}

	if err := c.acquireFDSem(); err != nil {
		return err
	}
	defer func() { <-c.fdSem }()

	// Verify target is writable before staging so read-only files fail cleanly
	// rather than being replaced via directory write permissions.
	probe, err := os.OpenFile(target, os.O_WRONLY, 0)
	if err != nil {
		return fmt.Errorf("open %s: %w", filename, err)
	}

	_ = probe.Close()

	dir := filepath.Dir(target)
	base := filepath.Base(target)

	tmp, err := os.CreateTemp(dir, base+".*")
	if err != nil {
		return fmt.Errorf("create temp file for %s: %w", filename, err)
	}

	tmpName := tmp.Name()
	cleanup := true

	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if chmodErr := tmp.Chmod(perm); chmodErr != nil {
		_ = tmp.Close()

		return fmt.Errorf("chmod temp file for %s: %w", filename, chmodErr)
	}

	if _, werr := tmp.Write(formatted); werr != nil {
		_ = tmp.Close()

		return fmt.Errorf("write %s: %w", filename, werr)
	}

	if serr := tmp.Sync(); serr != nil {
		_ = tmp.Close()

		return fmt.Errorf("sync %s: %w", filename, serr)
	}

	if cerr := tmp.Close(); cerr != nil {
		return fmt.Errorf("close %s: %w", filename, cerr)
	}

	if rerr := os.Rename(tmpName, target); rerr != nil {
		return fmt.Errorf("rename %s: %w", filename, rerr)
	}

	cleanup = false

	syncDirBestEffort(dir)

	return nil
}

func syncDirBestEffort(dir string) {
	d, err := os.Open(dir)
	if err != nil {
		return
	}

	_ = d.Sync()
	_ = d.Close()
}
