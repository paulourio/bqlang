package bqconfig

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/paulourio/bqlang/formatter"
	"github.com/paulourio/bqlang/internal/fsbound"
)

// UserConfigEnv overrides the user file path; an empty value disables it.
const UserConfigEnv = "BQLANG_USER_CONFIG"

const (
	// maxExtendsDepth bounds an extends chain, the file itself included.
	maxExtendsDepth = 8
	// maxLoaderCacheEntries bounds Loader's in-memory dir and file caches.
	maxLoaderCacheEntries = 4096
)

// ErrConfigConflict is retained for v1 compatibility. Earlier versions
// returned it when one directory held both .bqlang/config.toml and .bqfmt.toml;
// .bqfmt.toml is no longer discovered at runtime.
var ErrConfigConflict = errors.New("conflicting config files")

// LoadedConfig is the resolved configuration for one SQL file.
type LoadedConfig struct {
	PrintOptions             *formatter.PrintOptions
	FormatIndentationDefined bool
	LSP                      *LSPOptions
	LSPDefined               LSPDefinedFields
	Lint                     *LintOptions
	LintDefined              LintDefinedFields
	// BaseDir and ConfigPath name the folder file that governs the SQL file
	// (or the user file when no folder file exists); both are "" when the
	// built-in defaults apply.
	BaseDir    string
	ConfigPath string

	// MaxBytesBilled is the strictest limit across the user file and the
	// folder chain; 0 means no limit.
	MaxBytesBilled int64
	// Labels computes job labels for a billing project.
	Labels *Labels
	// UI is the [ui] table of the user file, for the bqui app.
	UI map[string]any
	// UserConfigPath is the user file consulted ("" when disabled).
	UserConfigPath string
	// Warnings are non-fatal problems: deprecated file names, skipped files
	// owned by another user, [ui] in a folder file.
	Warnings []string

	// src is the parsed file chain (or builtinDefaults) that Lint and LSP
	// were composed from; srcLint and srcLSP record the composed pointers so
	// RuleSourceKey can tell when a caller has replaced either field.
	src     *parsedConfig
	srcLint *LintOptions
	srcLSP  *LSPOptions
}

// builtinDefaults is the RuleSourceKey of configurations composed from the
// built-in defaults, when no folder or user file applies.
var builtinDefaults = &parsedConfig{}

// DefaultLoadedConfig returns the configuration that applies when no folder
// or user file exists. Its RuleSourceKey equals that of every such
// configuration the Loader composes.
func DefaultLoadedConfig() *LoadedConfig {
	c := &LoadedConfig{
		PrintOptions: formatter.DefaultPrintOptions(),
		LSP:          DefaultLSPOptions(),
		Lint:         DefaultLintOptions(),
		src:          builtinDefaults,
	}
	c.srcLint, c.srcLSP = c.Lint, c.LSP

	return c
}

// RuleSourceKey returns an opaque comparable key for the parsed configuration
// that c's Lint and LSP options were composed from, or nil when c was built
// by hand or either field was replaced after composition. Configurations with
// equal non-nil keys carry equal Lint and LSP contents, so callers may cache
// work derived from them, as long as nobody modifies those option objects in
// place: replace a field instead, as LSP clients do.
func (c *LoadedConfig) RuleSourceKey() any {
	if c == nil || c.src == nil || c.Lint != c.srcLint || c.LSP != c.srcLSP {
		return nil
	}

	return c.src
}

// Clone returns a deep copy of c, or nil when c is nil. If c's Lint and LSP
// fields still match the composed source, the clone preserves RuleSourceKey.
func (c *LoadedConfig) Clone() *LoadedConfig {
	if c == nil {
		return nil
	}

	cp := *c
	if c.PrintOptions != nil {
		cp.PrintOptions = c.PrintOptions.Clone()
	}

	if c.LSP != nil {
		cp.LSP = c.LSP.Clone()
	}

	if c.Lint != nil {
		cp.Lint = c.Lint.Clone()
	}

	cp.Warnings = slices.Clone(c.Warnings)
	if c.UI != nil {
		cp.UI = deepMerge(nil, c.UI)
	}

	if c.src != nil && c.Lint == c.srcLint && c.LSP == c.srcLSP {
		cp.srcLint, cp.srcLSP = cp.Lint, cp.LSP
	} else {
		cp.src, cp.srcLint, cp.srcLSP = nil, nil, nil
	}

	return &cp
}

// LoaderOption configures a Loader.
type LoaderOption func(*Loader)

// WithHome sets the home directory that bounds discovery (default
// os.UserHomeDir).
func WithHome(dir string) LoaderOption {
	return func(l *Loader) { l.home = filepath.Clean(dir) }
}

// WithUserConfig sets the user file path; "" disables the user file. The
// default comes from BQLANG_USER_CONFIG, then
// os.UserConfigDir()/bqlang/config.toml.
func WithUserConfig(path string) LoaderOption {
	return func(l *Loader) { l.userPath, l.userSet = path, true }
}

// Loader resolves .bqlang/config.toml configuration for SQL files
// (docs/config.md).
// It is safe for concurrent use and caches parsed files in memory, revalidated
// by stat identity on every call.
type Loader struct {
	mu           sync.Mutex
	explicitPath string
	home         string
	userPath     string
	userSet      bool
	uid          int

	dirs            map[string]dirEntry
	files           map[string]*fileEntry
	maxCacheEntries int
	// explicitCfg is kept for callers that inspect the explicit file.
	explicitCfg *parsedConfig
}

func (l *Loader) cacheCap() int {
	if l.maxCacheEntries > 0 {
		return l.maxCacheEntries
	}

	return maxLoaderCacheEntries
}

type dirEntry struct {
	id statID
	// sub is the identity of the directory's .bqlang folder; subExists is
	// false when there is none. Adding or removing config.toml inside an
	// existing .bqlang changes only the folder's own mtime.
	sub       statID
	subExists bool
	path      string // config file found for the directory, "" = none
	warning   string
	err       error
}

type fileEntry struct {
	cfg  *parsedConfig
	err  error
	deps []fileDep
}

type fileDep struct {
	path   string
	id     statID
	exists bool
	racy   bool
	sum    [sha256.Size]byte
}

// NewLoader creates a Loader. A non-empty explicitPath replaces discovery for
// every file, as the -config flag does.
func NewLoader(explicitPath string, opts ...LoaderOption) (*Loader, error) {
	l := &Loader{
		explicitPath: explicitPath,
		dirs:         map[string]dirEntry{},
		files:        map[string]*fileEntry{},
		uid:          os.Getuid(),
	}

	for _, opt := range opts {
		opt(l)
	}

	if l.home == "" {
		if home, err := os.UserHomeDir(); err == nil {
			l.home = filepath.Clean(home)
		}
	}

	if !l.userSet {
		l.userPath = defaultUserConfigPath()
	}

	if explicitPath != "" {
		abs, err := filepath.Abs(explicitPath)
		if err != nil {
			abs = explicitPath
		}

		l.explicitPath = abs

		l.mu.Lock()
		cfg, err := l.chainLocked(abs)
		l.mu.Unlock()

		if errors.Is(err, fs.ErrNotExist) {
			err = fmt.Errorf("read config %s: %w", abs, err)
		}

		if err != nil {
			return nil, err
		}

		l.explicitCfg = cfg
	}

	return l, nil
}

func defaultUserConfigPath() string {
	if v, ok := os.LookupEnv(UserConfigEnv); ok {
		return v
	}

	dir, err := os.UserConfigDir()
	if err != nil {
		return ""
	}

	return filepath.Join(dir, "bqlang", FileName)
}

// UserConfigPath is the user file the loader consults ("" when disabled).
// It may not exist yet.
func (l *Loader) UserConfigPath() string { return l.userPath }

// Invalidate drops every cached entry. Callers rarely need it: entries are
// revalidated against the file system on every lookup.
func (l *Loader) Invalidate() error {
	l.mu.Lock()
	defer l.mu.Unlock()

	clear(l.dirs)
	clear(l.files)

	if l.explicitPath != "" {
		cfg, err := l.chainLocked(l.explicitPath)
		if err != nil {
			return err
		}

		l.explicitCfg = cfg
	}

	return nil
}

// ConfigFor resolves the configuration for filename. With isStdin the text is
// treated as a file in the working directory.
func (l *Loader) ConfigFor(filename string, isStdin bool) (*LoadedConfig, error) {
	r, err := l.resolve(filename, isStdin)
	if err != nil {
		return nil, err
	}

	return r.cfg, nil
}

// UserConfig resolves the user configuration file alone (or built-in defaults
// when disabled or missing) without walking any working-directory folder
// chain. When an explicit config file was passed to NewLoader, that explicit
// file takes precedence.
func (l *Loader) UserConfig() (*LoadedConfig, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	user, ok, err := l.userLocked()
	if err != nil {
		return nil, err
	}

	if !ok {
		user = nil
	}

	var chain *parsedConfig
	if l.explicitPath != "" {
		if chain, err = l.chainLocked(l.explicitPath); err != nil {
			return nil, err
		}

		l.explicitCfg = chain
	}

	return l.compose("", true, user, chain, nil), nil
}

// resolved is one resolution of a SQL file's configuration: the composed
// result and the parsed user file and folder chain it came from.
type resolved struct {
	cfg         *LoadedConfig
	target      string
	isStdin     bool
	user, chain *parsedConfig
}

func (l *Loader) resolve(filename string, isStdin bool) (resolved, error) {
	target := filename

	if isStdin || filename == "" {
		wd, err := os.Getwd()
		if err != nil {
			return resolved{}, fmt.Errorf("getwd: %w", err)
		}

		target = filepath.Join(wd, "stdin.sql")
	} else if abs, err := filepath.Abs(filename); err == nil {
		target = abs
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	var warnings []string

	user, ok, err := l.userLocked()
	if err != nil {
		return resolved{}, err
	}

	if !ok {
		user = nil
	}

	var chain *parsedConfig

	if l.explicitPath != "" {
		if chain, err = l.chainLocked(l.explicitPath); err != nil {
			return resolved{}, err
		}

		l.explicitCfg = chain
	} else {
		found, warn, err := l.discoverLocked(filepath.Dir(target))
		if err != nil {
			return resolved{}, err
		}

		warnings = append(warnings, warn...)

		if found != "" {
			if chain, err = l.chainLocked(found); err != nil {
				return resolved{}, err
			}
		}
	}

	return resolved{
		cfg:    l.compose(target, isStdin, user, chain, warnings),
		target: target, isStdin: isStdin, user: user, chain: chain,
	}, nil
}

// OptionsFor returns the resolved formatter options for filename.
func (l *Loader) OptionsFor(filename string, isStdin bool) (*formatter.PrintOptions, error) {
	cfg, err := l.ConfigFor(filename, isStdin)
	if err != nil {
		return nil, err
	}

	return cfg.PrintOptions, nil
}

// compose combines the user file and the folder chain per docs/config.md
// section 1: the chain decides format, lint and cost; the user file fills in
// only when there is no chain; labels add up; the limit is the strictest.
func (l *Loader) compose(target string, isStdin bool, user, chain *parsedConfig, warnings []string) *LoadedConfig {
	sql := chain
	if sql == nil {
		sql = user
	}

	out := &LoadedConfig{
		PrintOptions:   formatter.DefaultPrintOptions(),
		LSP:            DefaultLSPOptions(),
		Lint:           DefaultLintOptions(),
		UserConfigPath: l.userPath,
	}

	out.src = builtinDefaults
	if sql != nil {
		out.PrintOptions, out.FormatIndentationDefined = sql.selectOptions(target, isStdin)
		out.LSP, out.LSPDefined = CloneOrDefaultLSPOptions(sql.lsp), sql.lspDefined
		out.Lint, out.LintDefined = cloneLintOptions(sql.lint), sql.lintDefined
		out.BaseDir, out.ConfigPath = sql.baseDir, sql.configPath
		out.src = sql
	}

	out.srcLint, out.srcLSP = out.Lint, out.LSP

	labels := &Labels{chain: newLabelLayer(), user: newLabelLayer(), file: target}
	if isStdin {
		labels.file = ""
	}

	if user != nil {
		out.UI = deepMerge(nil, user.ui)
		out.MaxBytesBilled = user.maxBytes
		labels.user, labels.userBilling = user.labels, user.billing
		warnings = append(warnings, user.warnings...)
	}

	if chain != nil {
		out.MaxBytesBilled = minLimit(out.MaxBytesBilled, chain.maxBytes)
		labels.chain, labels.chainBill, labels.unset = chain.labels, chain.billing, chain.unset
		warnings = append(warnings, chain.warnings...)

		if len(chain.ui) > 0 {
			warnings = append(warnings, fmt.Sprintf("config %s: [ui] applies only in your user file (%s); ignored here", chain.configPath, l.userPath))
		}
	}

	out.Labels = labels
	slices.Sort(warnings)
	out.Warnings = slices.Compact(warnings)

	return out
}

// userLocked returns the merged user file, or ok=false when disabled or missing.
func (l *Loader) userLocked() (cfg *parsedConfig, ok bool, err error) {
	if l.userPath == "" {
		return nil, false, nil
	}

	cfg, err = l.chainLocked(l.userPath)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}

	if err != nil {
		return nil, false, err
	}

	return cfg, true, nil
}

// discoverLocked walks from dir upward and returns the nearest config file.
// Inside the home directory the walk covers directories strictly below home;
// outside it, it stops at the mount boundary.
func (l *Loader) discoverLocked(dir string) (string, []string, error) {
	dir, start, ok := existingAncestor(dir)
	if !ok {
		return "", nil, nil
	}

	inHome := l.home != "" && within(dir, l.home)

	var warnings []string

	for d := dir; !inHome || !samePath(d, l.home); d = filepath.Dir(d) {
		entry, ok := l.dirLocked(d, start, inHome)
		if !ok {
			break
		}

		if entry.err != nil {
			return "", warnings, entry.err
		}

		if entry.warning != "" {
			warnings = append(warnings, entry.warning)
		}

		if entry.path != "" {
			return entry.path, warnings, nil
		}

		if filepath.Dir(d) == d {
			break
		}
	}

	return "", warnings, nil
}

// existingAncestor returns dir, or its nearest existing ancestor when dir
// does not exist yet (an unsaved buffer in a new folder).
func existingAncestor(dir string) (string, fileInfo, bool) {
	for {
		if info, err := statPath(dir); err == nil {
			return dir, info, true
		}

		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fileInfo{}, false
		}

		dir = parent
	}
}

// dirLocked returns the cached scan of d, rescanning when d changed. ok is
// false when the walk must stop: d is unreadable, or outside home it lies on
// another mount than the start directory.
func (l *Loader) dirLocked(d string, start fileInfo, inHome bool) (dirEntry, bool) {
	info, err := statPath(d)
	if err != nil {
		return dirEntry{}, false
	}

	if !inHome && info.owned && start.owned && info.id.dev != start.id.dev {
		return dirEntry{}, false
	}

	sub, subErr := statPath(filepath.Join(d, DirName))
	subExists := subErr == nil && sub.isDir

	entry, ok := l.dirs[d]
	if !ok || entry.id != info.id || entry.subExists != subExists || (subExists && entry.sub != sub.id) {
		entry = l.scanDir(d, info.id)
		if entry.subExists = subExists; subExists {
			entry.sub = sub.id
		}

		if _, exists := l.dirs[d]; !exists && len(l.dirs) >= l.cacheCap() {
			clear(l.dirs)
		}

		l.dirs[d] = entry
	}

	return entry, true
}

func (l *Loader) scanDir(dir string, id statID) dirEntry {
	entry := dirEntry{id: id}

	path := FolderConfigPath(dir)
	linfo, err := lstatPath(path)
	if err != nil {
		return entry
	}

	if linfo.owned && l.uid >= 0 && linfo.uid != uint32(l.uid) { //nolint:gosec // uid fits
		entry.warning = fmt.Sprintf("config %s: skipped, owned by another user (uid %d)", path, linfo.uid)

		return entry
	}

	info, err := statPath(path)
	if err != nil || info.isDir {
		return entry
	}

	if info.owned && l.uid >= 0 && info.uid != uint32(l.uid) { //nolint:gosec // uid fits
		entry.warning = fmt.Sprintf("config %s: skipped, owned by another user (uid %d)", path, info.uid)

		return entry
	}

	entry.path = path

	return entry
}

// chainLocked returns path merged over its extends chain, from cache when
// every file in the chain is unchanged.
func (l *Loader) chainLocked(path string) (*parsedConfig, error) {
	e, _, err := l.chainEntryLocked(path, nil)
	if err != nil {
		return nil, err
	}

	return e.cfg, nil
}

// chainEntryLocked resolves path's extends chain and returns the fileEntry.
// ctxErr is true when the error depends on seen (cycle or depth overflow),
// so callers do not cache that error on intermediate frames.
func (l *Loader) chainEntryLocked(path string, seen []string) (*fileEntry, bool, error) {
	if slices.Contains(seen, path) {
		return nil, true, fmt.Errorf("config %s: extends cycle: %s", path, strings.Join(append(slices.Clone(seen), path), " -> "))
	}

	if len(seen) >= maxExtendsDepth {
		return nil, true, fmt.Errorf("config %s: extends chain deeper than %d files", path, maxExtendsDepth)
	}

	if e, ok := l.files[path]; ok && l.validLocked(e) {
		if err := checkCachedChainBounds(path, seen, e.deps); err != nil {
			return nil, true, err
		}

		return e, false, e.err
	}

	e, ctxErr, err := l.buildLocked(path, append(slices.Clone(seen), path))
	if ctxErr {
		return nil, true, err
	}

	if _, exists := l.files[path]; !exists && len(l.files) >= l.cacheCap() {
		clear(l.files)
	}

	l.files[path] = e

	return e, false, e.err
}

func checkCachedChainBounds(path string, seen []string, deps []fileDep) error {
	for _, d := range deps {
		if !slices.Contains(seen, d.path) {
			continue
		}

		cycle := make([]string, 0, len(seen)+len(deps))
		cycle = append(cycle, seen...)
		for _, cd := range deps {
			cycle = append(cycle, cd.path)
			if cd.path == d.path {
				break
			}
		}

		return fmt.Errorf("config %s: extends cycle: %s", path, strings.Join(cycle, " -> "))
	}

	if len(seen)+len(deps) > maxExtendsDepth {
		return fmt.Errorf("config %s: extends chain deeper than %d files", path, maxExtendsDepth)
	}

	return nil
}

func (l *Loader) buildLocked(path string, seen []string) (*fileEntry, bool, error) {
	linfo, lerr := lstatPath(path)
	dep, info, data, err := readDep(path)
	e := &fileEntry{deps: []fileDep{dep}}

	if err != nil {
		e.err = err

		return e, false, err
	}

	if ownErr := l.checkFileOwnership(path, dep.exists, linfo, lerr, info, len(seen)); ownErr != nil {
		e.err = ownErr

		return e, false, e.err
	}

	cfg, err := parseAnyFile(path, data)
	if err != nil {
		e.err = err

		return e, false, err
	}

	var parent *parsedConfig

	if cfg.extends != "" {
		target := extendsTarget(cfg.extends)

		parentEntry, ctxErr, perr := l.chainEntryLocked(target, seen)
		if ctxErr {
			return nil, true, perr
		}

		if parentEntry != nil {
			e.deps = append(e.deps, parentEntry.deps...)
		}

		if perr != nil {
			if errors.Is(perr, fs.ErrNotExist) {
				perr = fmt.Errorf("config %s: extends %s: file not found", path, target)
			}

			e.err = perr

			return e, false, perr
		}

		parent = parentEntry.cfg
	}

	e.cfg, e.err = mergeChild(parent, cfg)

	return e, false, e.err
}

func (l *Loader) checkFileOwnership(path string, exists bool, linfo fileInfo, lerr error, info fileInfo, seenLen int) error {
	if !exists || l.uid < 0 {
		return nil
	}

	action := "load"
	if seenLen > 1 {
		action = "extend"
	}

	wantUID := uint32(l.uid) //nolint:gosec // checked >= 0 above
	if lerr == nil && linfo.owned && linfo.uid != wantUID {
		return fmt.Errorf("config %s: owned by another user (uid %d); refusing to %s it", path, linfo.uid, action)
	}

	if info.owned && info.uid != wantUID {
		return fmt.Errorf("config %s: owned by another user (uid %d); refusing to %s it", path, info.uid, action)
	}

	return nil
}

// validLocked reports whether every file an entry depends on is unchanged.
// Racy files are reread and compared by content.
func (l *Loader) validLocked(e *fileEntry) bool {
	for i := range e.deps {
		d := &e.deps[i]

		info, err := statPath(d.path)
		if err != nil {
			if d.exists || !errors.Is(err, fs.ErrNotExist) {
				return false
			}

			continue
		}

		if !d.exists || info.id != d.id {
			return false
		}

		if d.racy {
			data, err := fsbound.ReadFile(d.path, MaxFileBytes)
			if err != nil || sha256.Sum256(data) != d.sum {
				return false
			}

			d.racy = isRacy(info.id, time.Now())
		}
	}

	return true
}

// MaxFileBytes caps a configuration file: the loader refuses a larger one,
// and an app that writes configuration files should refuse to write one.
// Real files are a few KiB.
const MaxFileBytes = 1 << 20

func readDep(path string) (fileDep, fileInfo, []byte, error) {
	dep := fileDep{path: path}

	data, fi, err := fsbound.ReadFileWithInfo(path, MaxFileBytes)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return dep, fileInfo{}, nil, err
		}

		return dep, fileInfo{}, nil, fmt.Errorf("read config %s: %w", path, err)
	}

	info := infoFromStat(fi)

	// Re-stat after reading so a write racing the read is not cached as clean.
	if after, err := statPath(path); err == nil && after.id != info.id {
		data, fi, err = fsbound.ReadFileWithInfo(path, MaxFileBytes)
		if err != nil {
			return dep, fileInfo{}, nil, fmt.Errorf("read config %s: %w", path, err)
		}

		info = infoFromStat(fi)
	}

	dep.id, dep.exists = info.id, true
	dep.sum = sha256.Sum256(data)
	dep.racy = isRacy(info.id, time.Now())

	return dep, info, bytes.Clone(data), nil
}

// extendsTarget resolves an extends value that names a folder to the
// configuration file of that folder: dir/.bqlang/config.toml, or
// dir/config.toml when dir is the .bqlang folder itself. A file, or a path
// that does not exist, is returned unchanged.
func extendsTarget(target string) string {
	info, err := statPath(target)
	if err != nil || !info.isDir {
		return target
	}

	if filepath.Base(target) == DirName {
		return filepath.Join(target, FileName)
	}

	return FolderConfigPath(target)
}

func isRacy(id statID, now time.Time) bool {
	return now.Sub(time.Unix(0, id.mtime)) < racyWindow
}

func (p *parsedConfig) selectOptions(filename string, isStdin bool) (*formatter.PrintOptions, bool) {
	_, baseDefined := p.format["indentation"]
	if i := p.matchingStyle(filename, isStdin); i >= 0 {
		styleDefined := false
		if i < len(p.styleDefs) {
			_, styleDefined = p.styleDefs[i].keys["indentation"]
		}

		return clonePrintOptions(p.styles[i].options), baseDefined || styleDefined
	}

	return clonePrintOptions(p.fallback), baseDefined
}
