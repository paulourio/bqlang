//go:build unix

// Command clibench measures bqlint CLI wall time and peak RSS (rusage
// Maxrss) for no-cache, cold-cache, and warm-cache runs over a synthetic
// repository: either replicated seed files (-seed, which the cross-file
// statement cache can deduplicate) or generated unique statements (-gen).
// Check that the host is idle before trusting wall-clock numbers; peak RSS
// and exit codes do not need that.
//
// Usage:
//
//	go run ./internal/benchdata/clibench -bin ./bqlint -gen 300 -trials 5
//	go run ./internal/benchdata/clibench -bin ./bqlint \
//	    -seed e2e/testdata/bqlint_corpus -copies 40 -cpus 2
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"
)

type sample struct {
	wall    time.Duration
	maxRSSB int64
	exit    int
}

type config struct {
	bin      string
	seed     string
	copies   int
	gen      int
	trials   int
	cpus     string
	extra    string
	backdate time.Duration
	settle   time.Duration
}

func main() {
	var c config
	flag.StringVar(&c.bin, "bin", "", "bqlint binary to measure")
	flag.StringVar(&c.seed, "seed", "", "directory of .sql/.sql.j2 seed files to replicate")
	flag.IntVar(&c.copies, "copies", 40, "replication factor for -seed")
	flag.IntVar(&c.gen, "gen", 0, "generate N files of unique statements instead of replicating -seed")
	flag.IntVar(&c.trials, "trials", 5, "trials per mode")
	flag.StringVar(&c.cpus, "cpus", "", "taskset CPU list (empty: unpinned)")
	flag.StringVar(&c.extra, "args", "", "extra bqlint arguments, space separated")
	flag.DurationVar(&c.backdate, "backdate", time.Hour, "set every file mtime this far in the past")
	flag.DurationVar(&c.settle, "settle", 3*time.Second,
		"wait after setup so file ctimes age past the lint cache racy-clean window")
	flag.Parse()

	if err := run(context.Background(), c); err != nil {
		fmt.Fprintln(os.Stderr, "clibench:", err)
		os.Exit(2)
	}
}

func run(ctx context.Context, c config) error {
	if c.bin == "" || (c.seed == "" && c.gen == 0) {
		return errors.New("-bin and one of -seed or -gen are required")
	}

	work, err := os.MkdirTemp("", "clibench-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(work) }()

	repo := filepath.Join(work, "repo")
	if err := prepareRepo(c, repo); err != nil {
		return err
	}

	base := []string{"--format", "concise", "--fail-on", "error"}
	if c.extra != "" {
		base = append(base, strings.Fields(c.extra)...)
	}

	modes := []string{"nocache", "cold", "warm"}
	res := map[string][]sample{}
	for t := range c.trials {
		cacheDir := filepath.Join(work, fmt.Sprintf("cache%d", t))
		for _, m := range modes {
			args := slices.Clone(base)
			if m == "nocache" {
				args = append(args, "--no-cache")
			}
			args = append(args, "--cache-dir", cacheDir, repo)

			s, err := measure(ctx, c.bin, args, c.cpus)
			if err != nil {
				return err
			}
			res[m] = append(res[m], s)
		}
	}

	report(modes, res)

	return nil
}

// prepareRepo writes the synthetic repository, backdates every file, and
// waits c.settle so ctimes leave the lint cache racy-clean window.
func prepareRepo(c config, repo string) error {
	var paths []string
	var err error
	if c.gen > 0 {
		paths, err = genUnique(repo, c.gen)
	} else {
		paths, err = replicate(c.seed, repo, c.copies)
	}
	if err != nil {
		return err
	}

	var bytes int64
	old := time.Now().Add(-c.backdate)
	for _, p := range paths {
		if err := os.Chtimes(p, old, old); err != nil {
			return err
		}
		if st, err := os.Stat(p); err == nil {
			bytes += st.Size()
		}
	}

	time.Sleep(c.settle)
	fmt.Printf("repo: %d files, %.1f KiB\n", len(paths), float64(bytes)/1024)

	return nil
}

func measure(ctx context.Context, bin string, args []string, cpus string) (sample, error) {
	name, argv := bin, args
	if cpus != "" {
		name, argv = "taskset", append([]string{"-c", cpus, bin}, args...)
	}

	cmd := exec.CommandContext(ctx, name, argv...)
	start := time.Now()
	err := cmd.Run()
	wall := time.Since(start)

	exit := 0
	var ee *exec.ExitError
	switch {
	case errors.As(err, &ee):
		exit = ee.ExitCode()
	case err != nil:
		return sample{}, err
	}

	ru, ok := cmd.ProcessState.SysUsage().(*syscall.Rusage)
	if !ok {
		return sample{}, errors.New("rusage unavailable on this platform")
	}

	// Maxrss is KiB on Linux and the BSDs, bytes on macOS.
	rss := int64(ru.Maxrss) * 1024 //nolint:unconvert // Maxrss is int32 on 32-bit targets (linux/386)
	if runtime.GOOS == "darwin" {
		rss = int64(ru.Maxrss) //nolint:unconvert // Maxrss is int32 on 32-bit targets (linux/386)
	}

	return sample{wall: wall, maxRSSB: rss, exit: exit}, nil
}

func replicate(seed, dst string, copies int) ([]string, error) {
	seeds, err := collectSeeds(seed)
	if err != nil {
		return nil, err
	}

	if err = os.MkdirAll(dst, 0o750); err != nil {
		return nil, err
	}

	root, err := os.OpenRoot(dst)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()

	var out []string
	for c := range copies {
		dir := fmt.Sprintf("pkg%03d", c)
		if err := root.Mkdir(dir, 0o750); err != nil {
			return nil, err
		}
		for k, s := range seeds {
			rel := filepath.Join(dir, fmt.Sprintf("f%04d%s", k, s.ext))
			body := fmt.Sprintf("-- copy %d of %s\n%s", c, s.name, s.data)
			if err := root.WriteFile(rel, []byte(body), 0o600); err != nil {
				return nil, err
			}
			out = append(out, filepath.Join(dst, rel))
		}
	}

	return out, nil
}

type seedFile struct {
	name string
	ext  string
	data []byte
}

// collectSeeds reads every .sql and .sql.j2 file under dir in path order.
func collectSeeds(dir string) ([]seedFile, error) {
	var paths []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && (strings.HasSuffix(p, ".sql") || strings.HasSuffix(p, ".sql.j2")) {
			paths = append(paths, p)
		}

		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.Sort(paths)

	out := make([]seedFile, 0, len(paths))
	for _, p := range paths {
		data, err := os.ReadFile(p)
		if err != nil {
			return nil, err
		}
		ext := ".sql"
		if strings.HasSuffix(p, ".sql.j2") {
			ext = ".sql.j2"
		}
		out = append(out, seedFile{name: filepath.Base(p), ext: ext, data: data})
	}

	return out, nil
}

// genUnique writes n files of 3 statements each with globally unique CTE
// names, so the cross-file statement cache cannot deduplicate them.
func genUnique(dst string, n int) ([]string, error) {
	if err := os.MkdirAll(dst, 0o750); err != nil {
		return nil, err
	}

	out := make([]string, 0, n)
	for i := range n {
		var b strings.Builder
		for j := range 3 {
			fmt.Fprintf(&b, uniqueStatement, i*3+j)
		}
		p := filepath.Join(dst, fmt.Sprintf("model_%05d.sql", i))
		if err := os.WriteFile(p, []byte(b.String()), 0o600); err != nil {
			return nil, err
		}
		out = append(out, p)
	}

	return out, nil
}

const uniqueStatement = `WITH orders_%[1]d AS (
  SELECT order_id, user_id, amount, status, created_ts
    FROM ` + "`proj.ds.orders`" + `
   WHERE created_ts >= TIMESTAMP '2026-01-01'
),
ranked_%[1]d AS (
  SELECT o.order_id, o.user_id, o.amount,
         CASE WHEN o.status = 'paid' THEN 'P' ELSE 'O' END AS status_cd,
         ROW_NUMBER() OVER (PARTITION BY o.user_id ORDER BY o.created_ts DESC) AS rn
    FROM orders_%[1]d AS o
)
SELECT r.status_cd, COUNT(*) AS order_cnt, ROUND(SUM(r.amount), 2) AS total_amt
  FROM ranked_%[1]d AS r
 WHERE r.rn <= %[1]d
 GROUP BY r.status_cd;

`

func report(modes []string, res map[string][]sample) {
	fmt.Printf("%-8s %10s %10s %10s %12s %5s\n", "mode", "median", "min", "max", "maxRSS(MiB)", "exit")
	for _, m := range modes {
		xs := slices.Clone(res[m])
		slices.SortFunc(xs, func(a, b sample) int { return int(a.wall - b.wall) })
		var rss int64
		for _, x := range xs {
			rss = max(rss, x.maxRSSB)
		}
		md := xs[len(xs)/2]
		fmt.Printf("%-8s %10s %10s %10s %12.1f %5d\n", m,
			md.wall.Round(time.Millisecond), xs[0].wall.Round(time.Millisecond),
			xs[len(xs)-1].wall.Round(time.Millisecond), float64(rss)/(1<<20), md.exit)
	}
}
