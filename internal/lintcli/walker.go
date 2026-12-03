// Package lintcli implements the shared CLI file discovery, configuration,
// execution, and reporting pipeline for bqlint and bqpls check/lint.
package lintcli

import (
	"cmp"
	"context"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/internal/fsbound"
)

const maxGitignoreBytes = 1 << 20

// WalkConfig controls file discovery and ignore filtering.
type WalkConfig struct {
	Loader           *bqconfig.Loader
	CWD              string
	RespectGitignore *bool
	CLIExclude       []string
	CLIExtendExclude []string
}

// WalkEntry represents one discovered SQL or template file target.
type WalkEntry struct {
	Path     string
	AbsPath  string
	Info     fs.FileInfo
	Explicit bool
}

// WalkError records a non-fatal stat or directory walk error.
type WalkError struct {
	Path string
	Err  error
}

// WalkResult holds deterministically ordered discovered files and walk errors.
type WalkResult struct {
	Files  []WalkEntry
	Errors []WalkError
}

// WalkTargets resolves explicit file targets and walks directory targets in parallel,
// preserving explicit argument order and sorting directory walk results deterministically.
func WalkTargets(ctx context.Context, paths []string, cfg WalkConfig) WalkResult {
	if cfg.CWD == "" {
		if wd, err := os.Getwd(); err == nil {
			cfg.CWD = wd
		} else {
			cfg.CWD = "."
		}
	}

	var res WalkResult
	seenAbs := make(map[string]struct{})

	for _, target := range paths {
		if ctx.Err() != nil {
			res.Errors = append(res.Errors, WalkError{Path: target, Err: ctx.Err()})

			break
		}

		info, err := os.Stat(target)
		if err != nil {
			res.Errors = append(res.Errors, WalkError{Path: target, Err: err})

			continue
		}

		if !info.IsDir() {
			abs := absOrClean(target)
			if _, dup := seenAbs[abs]; dup {
				continue
			}

			seenAbs[abs] = struct{}{}
			res.Files = append(res.Files, WalkEntry{
				Path:     target,
				AbsPath:  abs,
				Info:     info,
				Explicit: true,
			})

			continue
		}

		entries, errs := walkDirectoryParallel(ctx, target, cfg)
		res.Errors = append(res.Errors, errs...)

		for _, entry := range entries {
			if _, dup := seenAbs[entry.AbsPath]; dup {
				continue
			}

			seenAbs[entry.AbsPath] = struct{}{}
			res.Files = append(res.Files, entry)
		}
	}

	return res
}

type dirTask struct {
	displayDir string
	absDir     string
	gitignore  []gitignoreRule
}

type dirQueue struct {
	mu       sync.Mutex
	cond     *sync.Cond
	items    []dirTask
	inFlight int
	done     bool
}

func newDirQueue(initial dirTask) *dirQueue {
	q := &dirQueue{items: []dirTask{initial}}
	q.cond = sync.NewCond(&q.mu)

	return q
}

func (q *dirQueue) pop() (dirTask, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()

	for len(q.items) == 0 && q.inFlight > 0 && !q.done {
		q.cond.Wait()
	}

	if len(q.items) == 0 {
		return dirTask{}, false
	}

	last := len(q.items) - 1
	item := q.items[last]
	q.items[last] = dirTask{}
	q.items = q.items[:last]
	q.inFlight++

	return item, true
}

func (q *dirQueue) push(children []dirTask) {
	if len(children) == 0 {
		return
	}

	q.mu.Lock()
	q.items = append(q.items, children...)
	q.cond.Broadcast()
	q.mu.Unlock()
}

func (q *dirQueue) complete() {
	q.mu.Lock()
	q.inFlight--
	if len(q.items) == 0 && q.inFlight == 0 {
		q.done = true
		q.cond.Broadcast()
	}
	q.mu.Unlock()
}

func walkDirectoryParallel(ctx context.Context, root string, cfg WalkConfig) ([]WalkEntry, []WalkError) {
	absRoot := absOrClean(root)
	absCWD := absOrClean(cfg.CWD)
	ancestorRules := loadAncestorGitignore(absRoot, absCWD)

	queue := newDirQueue(dirTask{
		displayDir: root,
		absDir:     absRoot,
		gitignore:  ancestorRules,
	})

	var (
		resMu   sync.Mutex
		entries []WalkEntry
		walkErr []WalkError
	)

	workers := max(1, runtime.GOMAXPROCS(0))

	var wg sync.WaitGroup
	wg.Add(workers)

	for range workers {
		go func() {
			defer wg.Done()

			for {
				task, ok := queue.pop()
				if !ok {
					return
				}

				files, children, errs := processDirTask(ctx, task, absRoot, absCWD, cfg)
				queue.push(children)

				if len(files) > 0 || len(errs) > 0 {
					resMu.Lock()
					entries = append(entries, files...)
					walkErr = append(walkErr, errs...)
					resMu.Unlock()
				}

				queue.complete()
			}
		}()
	}

	wg.Wait()

	slices.SortFunc(entries, func(a, b WalkEntry) int {
		if c := cmp.Compare(a.Path, b.Path); c != 0 {
			return c
		}

		return cmp.Compare(a.AbsPath, b.AbsPath)
	})

	slices.SortFunc(walkErr, func(a, b WalkError) int {
		return cmp.Compare(a.Path, b.Path)
	})

	return entries, walkErr
}

func processDirTask(
	ctx context.Context,
	task dirTask,
	absRoot, absCWD string,
	cfg WalkConfig,
) ([]WalkEntry, []dirTask, []WalkError) {
	if err := ctx.Err(); err != nil {
		return nil, nil, []WalkError{{Path: task.displayDir, Err: err}}
	}

	dirCfg := loadDirConfig(cfg.Loader, task.absDir)
	respectGitignore := effectiveRespectGitignore(cfg.RespectGitignore, dirCfg)

	rules := task.gitignore
	if respectGitignore {
		excludeRules := parseRegularGitignoreFile(filepath.Join(task.absDir, ".git", "info", "exclude"), task.absDir)
		localRules := parseGitignoreFile(filepath.Join(task.absDir, ".gitignore"), task.absDir)
		if len(excludeRules) > 0 || len(localRules) > 0 {
			rules = append(slices.Clone(rules), excludeRules...)
			rules = append(rules, localRules...)
		}
	}

	dirEntries, err := os.ReadDir(task.absDir)
	if err != nil {
		return nil, nil, []WalkError{{Path: task.displayDir, Err: err}}
	}

	var (
		files    []WalkEntry
		children []dirTask
		errs     []WalkError
	)

	for _, de := range dirEntries {
		classifyDirEntry(de, task, absRoot, absCWD, dirCfg, cfg, respectGitignore, rules, &files, &children, &errs)
	}

	return files, children, errs
}

func classifyDirEntry(
	de fs.DirEntry,
	task dirTask,
	absRoot, absCWD string,
	dirCfg *bqconfig.LoadedConfig,
	cfg WalkConfig,
	respectGitignore bool,
	rules []gitignoreRule,
	files *[]WalkEntry,
	children *[]dirTask,
	errs *[]WalkError,
) {
	name := de.Name()
	if strings.HasPrefix(name, ".") {
		return
	}

	displayChild := filepath.Join(task.displayDir, name)
	absChild := filepath.Join(task.absDir, name)

	isDir, info, skip, statErr := resolveEntryKind(de, absChild)
	if statErr != nil {
		*errs = append(*errs, WalkError{Path: displayChild, Err: statErr})

		return
	}

	if skip {
		return
	}

	if isDir {
		if !shouldSkipDir(name, absChild, absRoot, absCWD, dirCfg, cfg, respectGitignore, rules) {
			*children = append(*children, dirTask{
				displayDir: displayChild,
				absDir:     absChild,
				gitignore:  rules,
			})
		}

		return
	}

	if !bqconfig.IsBQLFilename(name) || isExcludedCandidate(absChild, absRoot, absCWD, dirCfg, cfg) {
		return
	}

	if respectGitignore && isGitignored(rules, absChild, false) {
		return
	}

	if info == nil {
		var infoErr error
		info, infoErr = de.Info()
		if infoErr != nil {
			*errs = append(*errs, WalkError{Path: displayChild, Err: infoErr})

			return
		}
	}

	if !info.Mode().IsRegular() {
		return
	}

	*files = append(*files, WalkEntry{
		Path:    displayChild,
		AbsPath: absChild,
		Info:    info,
	})
}

func resolveEntryKind(de fs.DirEntry, absPath string) (isDir bool, info fs.FileInfo, skip bool, err error) {
	if de.Type()&fs.ModeSymlink != 0 {
		statInfo, statErr := os.Stat(absPath)
		if statErr != nil {
			return false, nil, false, statErr
		}

		if statInfo.IsDir() || !statInfo.Mode().IsRegular() {
			return statInfo.IsDir(), statInfo, true, nil
		}

		return false, statInfo, false, nil
	}

	if de.IsDir() {
		return true, nil, false, nil
	}

	if !de.Type().IsRegular() {
		return false, nil, true, nil
	}

	return false, nil, false, nil
}

func shouldSkipDir(
	name, absChild, absRoot, absCWD string,
	dirCfg *bqconfig.LoadedConfig,
	cfg WalkConfig,
	respectGitignore bool,
	rules []gitignoreRule,
) bool {
	if name == "node_modules" {
		return true
	}

	if isExcludedCandidate(absChild, absRoot, absCWD, dirCfg, cfg) {
		return true
	}

	return respectGitignore && isGitignored(rules, absChild, true)
}

func loadDirConfig(loader *bqconfig.Loader, absDir string) *bqconfig.LoadedConfig {
	if loader == nil {
		return nil
	}

	cfg, err := loader.ConfigFor(filepath.Join(absDir, "_lintcli_dir.sql"), false)
	if err != nil {
		return nil
	}

	return cfg
}

func effectiveRespectGitignore(cliOverride *bool, loaded *bqconfig.LoadedConfig) bool {
	if cliOverride != nil {
		return *cliOverride
	}

	if loaded != nil && loaded.Lint != nil {
		return loaded.Lint.RespectGitignore
	}

	return true
}

func isExcludedCandidate(
	absCandidate, absRoot, absCWD string,
	loaded *bqconfig.LoadedConfig,
	cfg WalkConfig,
) bool {
	if loaded != nil && loaded.Lint != nil {
		baseDir := loaded.BaseDir
		if baseDir == "" {
			baseDir = absRoot
		}

		relCfg := bqconfig.NormalizeMatchPath(baseDir, absCandidate)
		if matchesAnyGlob(loaded.Lint.Exclude, relCfg) || matchesAnyGlob(loaded.Lint.ExtendExclude, relCfg) {
			return true
		}
	}

	if len(cfg.CLIExclude) > 0 || len(cfg.CLIExtendExclude) > 0 {
		relCLI := bqconfig.NormalizeMatchPath(absCWD, absCandidate)
		if matchesAnyGlob(cfg.CLIExclude, relCLI) || matchesAnyGlob(cfg.CLIExtendExclude, relCLI) {
			return true
		}
	}

	return false
}

func matchesAnyGlob(patterns []string, relSlashPath string) bool {
	if len(patterns) == 0 || relSlashPath == "" {
		return false
	}

	for _, pat := range patterns {
		if bqconfig.MatchGlob(pat, relSlashPath) {
			return true
		}
	}

	return false
}

func absOrClean(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		return filepath.Clean(abs)
	}

	return filepath.Clean(p)
}

type gitignoreRule struct {
	baseDir  string
	neg      bool
	dirOnly  bool
	anchored bool
	patSegs  []string
}

func loadAncestorGitignore(absRoot, absCWD string) []gitignoreRule {
	ancestors := collectAncestorDirs(absRoot, absCWD)
	var rules []gitignoreRule

	for _, dir := range ancestors {
		rules = append(rules, parseRegularGitignoreFile(filepath.Join(dir, ".git", "info", "exclude"), dir)...)
		rules = append(rules, parseGitignoreFile(filepath.Join(dir, ".gitignore"), dir)...)
	}

	return rules
}

func collectAncestorDirs(absRoot, absCWD string) []string {
	if hasGitEntry(absRoot) {
		return nil
	}

	parent := filepath.Dir(absRoot)
	if parent == absRoot {
		return nil
	}

	underStrictCWD := absCWD != absRoot && isSubpath(absCWD, absRoot)
	var gitStack []string
	var cwdStack []string
	reachedCWD := false
	foundGit := false

	for cur := parent; ; {
		gitStack = append(gitStack, cur)
		if underStrictCWD && !reachedCWD {
			cwdStack = append(cwdStack, cur)
			if cur == absCWD {
				reachedCWD = true
			}
		}

		if hasGitEntry(cur) {
			foundGit = true

			break
		}

		next := filepath.Dir(cur)
		if next == cur {
			break
		}

		cur = next
	}

	var stack []string
	switch {
	case foundGit:
		stack = gitStack
	case underStrictCWD:
		stack = cwdStack
	default:
		return nil
	}

	slices.Reverse(stack)

	return stack
}

func hasGitEntry(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, ".git"))

	return err == nil
}

func parseRegularGitignoreFile(filePath, baseDir string) []gitignoreRule {
	info, err := os.Stat(filePath)
	if err != nil || !info.Mode().IsRegular() {
		return nil
	}

	return parseGitignoreFile(filePath, baseDir)
}

func isSubpath(parent, child string) bool {
	rel, err := filepath.Rel(parent, child)
	if err != nil {
		return false
	}

	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func parseGitignoreFile(filePath, baseDir string) []gitignoreRule {
	raw, err := fsbound.ReadFile(filepath.Clean(filePath), maxGitignoreBytes)
	if err != nil {
		return nil
	}

	lines := strings.Split(string(raw), "\n")
	rules := make([]gitignoreRule, 0, len(lines))

	for _, line := range lines {
		line = strings.TrimSuffix(line, "\r")
		if rule, ok := parseGitignoreLine(line, baseDir); ok {
			rules = append(rules, rule)
		}
	}

	return rules
}

func parseGitignoreLine(line, baseDir string) (gitignoreRule, bool) {
	line = trimTrailingUnescapedSpaces(line)
	if line == "" || strings.HasPrefix(line, "#") {
		return gitignoreRule{}, false
	}

	neg := false
	if strings.HasPrefix(line, "!") {
		neg = true
		line = line[1:]
	} else if strings.HasPrefix(line, `\#`) || strings.HasPrefix(line, `\!`) {
		line = line[1:]
	}

	if line == "" {
		return gitignoreRule{}, false
	}

	dirOnly := false
	if strings.HasSuffix(line, "/") {
		dirOnly = true
		line = strings.TrimRight(line, "/")
	}

	if line == "" {
		return gitignoreRule{}, false
	}

	anchored := strings.Contains(line, "/")
	line = strings.TrimLeft(line, "/")

	segs := collapseGitignoreDoubleStars(strings.Split(line, "/"))
	if len(segs) == 0 {
		return gitignoreRule{}, false
	}

	return gitignoreRule{
		baseDir:  baseDir,
		neg:      neg,
		dirOnly:  dirOnly,
		anchored: anchored,
		patSegs:  segs,
	}, true
}

func trimTrailingUnescapedSpaces(s string) string {
	end := len(s)
	for end > 0 && s[end-1] == ' ' {
		if end >= 2 && s[end-2] == '\\' {
			break
		}

		end--
	}

	return s[:end]
}

func collapseGitignoreDoubleStars(segs []string) []string {
	out := make([]string, 0, len(segs))
	for _, s := range segs {
		if s == "" || s == "." {
			continue
		}

		if s == "**" && len(out) > 0 && out[len(out)-1] == "**" {
			continue
		}

		out = append(out, s)
	}

	return out
}

func isGitignored(rules []gitignoreRule, absPath string, isDir bool) bool {
	ignored := false
	baseName := filepath.Base(absPath)

	for _, rule := range rules {
		if rule.dirOnly && !isDir {
			continue
		}

		if matchesGitignoreRule(rule, absPath, baseName) {
			ignored = !rule.neg
		}
	}

	return ignored
}

func matchesGitignoreRule(rule gitignoreRule, absPath, baseName string) bool {
	if !rule.anchored && len(rule.patSegs) == 1 {
		return matchGitignoreSeg(rule.patSegs[0], baseName)
	}

	rel, err := filepath.Rel(rule.baseDir, absPath)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}

	relSlash := filepath.ToSlash(rel)
	relSegs := strings.Split(relSlash, "/")

	return matchGitignoreSegs(rule.patSegs, relSegs)
}

func matchGitignoreSegs(patSegs, pathSegs []string) bool {
	pi, si := 0, 0
	starIdx, matchIdx := -1, 0

	for si < len(pathSegs) {
		if pi < len(patSegs) && patSegs[pi] == "**" {
			starIdx = pi
			matchIdx = si
			pi++

			continue
		}

		if pi < len(patSegs) && matchGitignoreSeg(patSegs[pi], pathSegs[si]) {
			pi++
			si++

			continue
		}

		if starIdx != -1 {
			pi = starIdx + 1
			matchIdx++
			si = matchIdx

			continue
		}

		return false
	}

	for pi < len(patSegs) && patSegs[pi] == "**" {
		pi++
	}

	return pi == len(patSegs)
}

func matchGitignoreSeg(patSeg, pathSeg string) bool {
	if patSeg == "*" {
		return true
	}

	matched, err := path.Match(patSeg, pathSeg)

	return err == nil && matched
}
