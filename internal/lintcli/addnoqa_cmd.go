package lintcli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"sync"
	"sync/atomic"
)

// maxAddNoqaPasses bounds the lint -> insert -> re-lint loop. A second pass
// only finds work when inserting a comment changed another rule's result.
const maxAddNoqaPasses = 3

type addNoqaResult struct {
	path       string
	directives int
	skipped    []noqaSkip
	err        error
}

// runAddNoqa baselines every target file by inserting suppressions for its
// current findings, writing changed files atomically in place.
func (s *session) runAddNoqa(ctx context.Context, stdout io.Writer) int {
	progName := s.opts.Profile.ProgName()
	cwd, err := os.Getwd()
	if err != nil {
		cwd = "."
	}

	walkRes := WalkTargets(ctx, s.opts.Paths, WalkConfig{
		Loader:           s.loader,
		CWD:              cwd,
		RespectGitignore: s.opts.RespectGitignore,
		CLIExclude:       s.opts.Exclude,
		CLIExtendExclude: s.opts.ExtendExclude,
	})

	hadErr := len(walkRes.Errors) > 0
	for _, we := range walkRes.Errors {
		fmt.Fprintf(s.stderr, "%s: %v\n", progName, we.Err)
	}

	results := make([]addNoqaResult, len(walkRes.Files))
	var next atomic.Int64
	var wg sync.WaitGroup
	workers := min(len(walkRes.Files), max(1, runtime.GOMAXPROCS(0)))
	wg.Add(workers)

	for range workers {
		go func() {
			defer wg.Done()

			for {
				i := int(next.Add(1) - 1)
				if i >= len(walkRes.Files) {
					return
				}

				results[i] = s.addNoqaFile(ctx, walkRes.Files[i])
			}
		}()
	}

	wg.Wait()

	total, files, skipped := 0, 0, 0
	for _, r := range results {
		if r.err != nil {
			fmt.Fprintf(s.stderr, "%s: %v\n", progName, r.err)
			hadErr = true

			continue
		}

		if r.directives > 0 {
			total += r.directives
			files++
		}

		for _, sk := range r.skipped {
			skipped++
			fmt.Fprintf(s.stderr, "%s:%d:%d: %s not baselined: %s\n", r.path, sk.Line+1, sk.Col+1, sk.Code, sk.Reason)
		}
	}

	fmt.Fprintf(stdout, "Added %d noqa suppression(s) to %d file(s).\n", total, files)
	if skipped > 0 {
		fmt.Fprintf(stdout, "%d finding(s) could not be baselined; see messages above.\n", skipped)
	}

	switch {
	case hadErr:
		return 2
	case skipped > 0:
		return 1
	default:
		return 0
	}
}

func (s *session) addNoqaFile(ctx context.Context, entry WalkEntry) addNoqaResult {
	res := addNoqaResult{path: entry.Path}

	_, perm, err := fileStatMeta(entry)
	if err != nil {
		res.err = err

		return res
	}

	raw, err := readBoundedFile(entry, s.fdSem)
	if err != nil {
		res.err = err

		return res
	}

	orig := string(raw)
	src := orig

	job := fileJob{
		s:     s,
		entry: WalkEntry{Path: entry.Path},
	}
	if err := job.loadConfig(entry.Path, false); err != nil {
		res.err = err

		return res
	}

	for range maxAddNoqaPasses {
		job.src = src
		job.parsed = nil
		job.prewarmed = false

		resp, _ := job.runLocal(ctx, false)
		if resp.Err != "" {
			res.err = errors.New(resp.Err)

			return res
		}

		plan := planNoqaBaseline(src, resp.Diagnostics)
		res.skipped = plan.Skipped
		if plan.Source == src {
			break
		}

		for _, a := range plan.Added {
			res.directives += len(a.Codes)
		}

		src = plan.Source
	}

	if src != orig {
		if err := writeFileAtomic(entry.Path, src, perm, s.fdSem); err != nil {
			res.err = err
		}
	}

	return res
}
