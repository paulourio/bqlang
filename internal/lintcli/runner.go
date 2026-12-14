package lintcli

import (
	"context"
	"crypto/sha256"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/buildinfo"
	"github.com/paulourio/bqlang/internal/fsbound"
	"github.com/paulourio/bqlang/internal/workerpool"
	"github.com/paulourio/bqlang/linter"
)

const (
	defaultFetchTimeout = 15 * time.Second
	maxOpenFiles        = 200
)

// Profile selects CLI defaults and diagnostic source attribution.
type Profile uint8

const (
	// ProfileStandalone configures bqlint (--resolve=false default, source="bqlint").
	ProfileStandalone Profile = iota
	// ProfileBQPLS configures bqpls check|lint (--resolve=true default, source="bqpls").
	ProfileBQPLS
)

// DefaultResolve returns the profile's default catalog resolution mode.
func (p Profile) DefaultResolve() bqconfig.ResolveMode {
	if p == ProfileBQPLS {
		return bqconfig.ResolveModeTrue
	}

	return bqconfig.ResolveModeFalse
}

// SourceName returns the diagnostic source identifier for p.
func (p Profile) SourceName() string {
	if p == ProfileBQPLS {
		return "bqpls"
	}

	return "bqlint"
}

// ProgName returns the display command name for usage and error messages.
func (p Profile) ProgName() string {
	if p == ProfileBQPLS {
		return "bqpls check"
	}

	return "bqlint"
}

// Options configures a lintcli execution.
type Options struct {
	Profile          Profile
	Version          string
	ConfigPath       string
	Format           Format
	SARIFBaseURI     string // -sarif-base-uri after ParseSARIFBaseURI; empty: the working directory
	FailOn           bqconfig.Severity
	FailOnSet        bool
	StdinFilename    string
	ResolveOverride  *bqconfig.ResolveMode
	Select           []string
	SelectSet        bool
	ExtendSelect     []string
	Ignore           []string
	ExtendIgnore     []string
	Fix              bool
	FixOnly          bool
	UnsafeFixes      bool
	UnsafeFixesSet   bool
	Fixable          []string
	FixableSet       bool
	Unfixable        []string
	FormatAfterFix   bqconfig.FormatAfterFixMode
	Diff             bool
	AddNoqa          bool
	ShowFixes        bool
	Statistics       bool
	NoCache          bool
	CacheOverride    *bool
	RespectGitignore *bool
	Exclude          []string
	ExtendExclude    []string
	Project          string
	Dataset          string
	SchemaDirs       []string
	CacheDir         string
	BigQueryAPI      bool
	BigQueryAPISet   bool
	FetchTimeout     time.Duration
	Paths            []string
	StoreOptions     []catalog.StoreOption
	OnStoreCreate    func(*bqconfig.LSPOptions)
	// Workers is the number of parsers to lint files with: 0 picks one per
	// available CPU up to maxAutoParsers, 1 lints in this process only.
	Workers int
}

// Run parses CLI args for profile and executes the lint pipeline, returning exit code 0, 1, or 2.
func Run(
	ctx context.Context,
	profile Profile,
	version string,
	args []string,
	stdin io.Reader,
	stdout, stderr io.Writer,
	storeOpts ...catalog.StoreOption,
) int {
	opts, exitCode := ParseArgs(profile, version, args, stdout, stderr)
	if exitCode >= 0 {
		return exitCode
	}

	opts.StoreOptions = storeOpts

	return Execute(ctx, opts, stdin, stdout, stderr)
}

// ParseArgs parses CLI arguments for profile.
// A non-negative return code means execution should exit immediately with that code;
// a negative code (-1) means parsing succeeded and Execute should proceed.
func ParseArgs(
	profile Profile,
	version string,
	args []string,
	stdout, stderr io.Writer,
) (Options, int) {
	if version == "" {
		version = "dev"
	}

	if profile == ProfileStandalone && len(args) > 0 {
		switch args[0] {
		case "version":
			return Options{}, buildinfo.RunVersion("bqlint", version, args[1:], stdout, stderr)
		case "rules":
			return Options{}, runRulesSubcommand(args[1:], stdout, stderr)
		case "clean":
			return Options{}, runCleanSubcommand(args[1:], stderr)
		case "migrate-sqlfluff":
			return Options{}, runMigrateSQLFluffSubcommand(args[1:], stdout, stderr)
		case "check", "lint":
			args = args[1:]
		}
	}

	return parseLintFlagSet(profile, version, args, stdout, stderr)
}

type listFlag struct {
	items        []string
	splitComma   bool
	rejectEmpty  bool
	validateGlob bool
}

func (f *listFlag) String() string {
	return strings.Join(f.items, ",")
}

func (f *listFlag) Set(val string) error {
	parts := []string{val}
	if f.splitComma {
		parts = strings.Split(val, ",")
	}

	for _, part := range parts {
		trimmed := strings.TrimSpace(part)
		if trimmed == "" {
			if f.rejectEmpty {
				return errors.New("value must not be empty")
			}

			continue
		}

		if f.validateGlob {
			if err := bqconfig.ValidateGlob(trimmed); err != nil {
				return err
			}
		}

		f.items = append(f.items, trimmed)
	}

	return nil
}

type formatAfterFixFlag struct {
	mode bqconfig.FormatAfterFixMode
}

func (f *formatAfterFixFlag) String() string {
	return string(f.mode)
}

func (f *formatAfterFixFlag) IsBoolFlag() bool {
	return true
}

func (f *formatAfterFixFlag) Set(val string) error {
	if val == "" {
		f.mode = bqconfig.FormatAfterFixTrue

		return nil
	}

	parsed, err := bqconfig.ParseFormatAfterFixMode(val)
	if err != nil {
		return err
	}

	f.mode = parsed

	return nil
}

type flagValues struct {
	configPath       string
	formatRaw        string
	sarifBaseURI     string
	failOnRaw        string
	stdinFilename    string
	resolve          bool
	noResolve        bool
	fix              bool
	fixOnly          bool
	unsafeFixes      bool
	fixable          listFlag
	unfixable        listFlag
	formatAfterFix   formatAfterFixFlag
	diff             bool
	addNoqa          bool
	showFixes        bool
	statistics       bool
	cache            bool
	noCache          bool
	workers          int
	respectGitignore bool
	project          string
	dataset          string
	cacheDir         string
	bigqueryAPI      bool
	timeout          time.Duration
	showVersion      bool
	selectRules      listFlag
	extendSelect     listFlag
	ignoreRules      listFlag
	extendIgnore     listFlag
	excludeGlobs     listFlag
	extendExcludes   listFlag
	schemaDirs       listFlag
}

func parseLintFlagSet(
	profile Profile,
	version string,
	args []string,
	stdout, stderr io.Writer,
) (Options, int) {
	progName := profile.ProgName()
	fs := flag.NewFlagSet(progName, flag.ContinueOnError)
	fs.SetOutput(stderr)

	vals := flagValues{
		cache:          true,
		selectRules:    listFlag{splitComma: true, rejectEmpty: true},
		extendSelect:   listFlag{splitComma: true, rejectEmpty: true},
		ignoreRules:    listFlag{splitComma: true, rejectEmpty: true},
		extendIgnore:   listFlag{splitComma: true, rejectEmpty: true},
		fixable:        listFlag{splitComma: true, rejectEmpty: true},
		unfixable:      listFlag{splitComma: true, rejectEmpty: true},
		excludeGlobs:   listFlag{splitComma: true, rejectEmpty: true, validateGlob: true},
		extendExcludes: listFlag{splitComma: true, rejectEmpty: true, validateGlob: true},
		schemaDirs:     listFlag{rejectEmpty: true},
	}

	registerLintFlags(fs, profile, &vals)
	fs.Usage = func() {
		if profile == ProfileStandalone {
			fmt.Fprintf(stderr, "usage: %s [rules|clean|version|migrate-sqlfluff] [flags] [path ...]\n", progName)
		} else {
			fmt.Fprintf(stderr, "usage: %s [flags] [path ...]\n", progName)
		}

		fs.PrintDefaults()
	}

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return Options{}, 0
		}

		return Options{}, 2
	}

	if vals.showVersion {
		binName := "bqlint"
		if profile == ProfileBQPLS {
			binName = "bqpls"
		}

		fmt.Fprintln(stdout, buildinfo.FormatVersion(binName, version))

		return Options{}, 0
	}

	return buildParsedOptions(fs, profile, version, &vals, stderr)
}

func registerLintFlags(fs *flag.FlagSet, profile Profile, v *flagValues) {
	fs.StringVar(&v.configPath, "config", "", "path to a configuration file (replaces .bqlang/config.toml discovery)")
	fs.StringVar(&v.formatRaw, "format", string(FormatText), "output format (text|concise|full|json|sarif|github|gitlab)")
	fs.StringVar(&v.sarifBaseURI, "sarif-base-uri", "",
		`SARIF %SRCROOT% base: an absolute path or URI, or "none" to leave it out (default: the working directory)`)
	fs.StringVar(&v.failOnRaw, "fail-on", string(bqconfig.SeverityWarning), "minimum severity that exits with code 1 (error|warning|info|hint)")
	fs.StringVar(&v.stdinFilename, "stdin-filename", "", "virtual filename for config discovery and reporting when reading stdin")
	fs.BoolVar(&v.resolve, "resolve", profile == ProfileBQPLS, "enable catalog metadata resolution")
	fs.BoolVar(&v.noResolve, "no-resolve", false, "disable catalog metadata resolution")
	fs.BoolVar(&v.fix, "fix", false, "apply safe autofixes to files in place")
	fs.BoolVar(&v.fixOnly, "fix-only", false, "apply autofixes and exit 0 even when unfixable diagnostics remain")
	fs.BoolVar(&v.unsafeFixes, "unsafe-fixes", false, "enable unsafe autofixes in addition to safe fixes")
	fs.Var(&v.fixable, "fixable", "rule codes, slugs, prefixes, or @rule-sets eligible for autofix (comma-separated or repeatable)")
	fs.Var(&v.unfixable, "unfixable", "rule codes, slugs, prefixes, or @rule-sets excluded from autofix")
	fs.Var(&v.formatAfterFix, "format-after-fix", "reformat modified statements after autofix (auto|true|false)")
	fs.BoolVar(&v.diff, "diff", false, "print unified diff of autofixes without modifying files on disk")
	fs.BoolVar(&v.addNoqa, "add-noqa", false, "baseline files in place by adding noqa suppressions for all current findings")
	fs.BoolVar(&v.showFixes, "show-fixes", false, "display a summary of applied autofixes")
	fs.BoolVar(&v.statistics, "statistics", false, "display aggregated diagnostic counts per rule")
	fs.BoolVar(&v.cache, "cache", true, "enable persistent lint_cache.db caching")
	fs.BoolVar(&v.noCache, "no-cache", false, "disable persistent lint_cache.db reads and writes")
	fs.IntVar(&v.workers, "workers", 0,
		fmt.Sprintf("parsers to lint files with: 0 picks one per CPU, up to %d; 1 lints in this process only", maxAutoParsers))
	fs.BoolVar(&v.respectGitignore, "respect-gitignore", true, "respect .gitignore files during directory traversal")
	fs.Var(&v.selectRules, "select", "rule codes, slugs, prefixes, or @rule-sets to enable (comma-separated or repeatable)")
	fs.Var(&v.extendSelect, "extend-select", "additional rule codes, slugs, prefixes, or @rule-sets to enable")
	fs.Var(&v.ignoreRules, "ignore", "rule codes, slugs, prefixes, or @rule-sets to disable")
	fs.Var(&v.extendIgnore, "extend-ignore", "additional rule codes, slugs, prefixes, or @rule-sets to disable")
	fs.Var(&v.excludeGlobs, "exclude", "glob patterns of paths to exclude")
	fs.Var(&v.extendExcludes, "extend-exclude", "additional glob patterns of paths to exclude")
	fs.StringVar(&v.project, "project", "", "override default GCP project ID")
	fs.StringVar(&v.dataset, "dataset", "", "override default BigQuery dataset ID")
	fs.Var(&v.schemaDirs, "schema-dir", "directory containing offline BigQuery table/schema JSON files (repeatable)")
	fs.StringVar(&v.cacheDir, "cache-dir", "", "override catalog and lint cache directory")
	fs.BoolVar(&v.bigqueryAPI, "bigquery-api", false, "enable BigQuery REST v2 metadata fetching for uncached tables")
	fs.DurationVar(&v.timeout, "timeout", defaultFetchTimeout, "per-table metadata fetch wait timeout when BigQuery API is enabled")
	fs.BoolVar(&v.showVersion, "version", false, "print version information and exit")
}

func buildParsedOptions(
	fs *flag.FlagSet,
	profile Profile,
	version string,
	v *flagValues,
	stderr io.Writer,
) (Options, int) {
	progName := profile.ProgName()
	visited := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) {
		visited[f.Name] = true
	})

	resolveOverride, err := resolveFlagOverride(v.resolve, v.noResolve, visited)
	if err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", progName, err)

		return Options{}, 2
	}

	cacheOverride, err := cacheFlagOverride(v.cache, v.noCache, visited)
	if err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", progName, err)

		return Options{}, 2
	}

	format, err := ParseFormat(v.formatRaw)
	if err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", progName, err)

		return Options{}, 2
	}

	failOn, err := ParseFailOn(v.failOnRaw)
	if err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", progName, err)

		return Options{}, 2
	}

	sarifBaseURI, err := ParseSARIFBaseURI(v.sarifBaseURI)
	if err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", progName, err)

		return Options{}, 2
	}

	paths, err := normalizeCLIPaths(fs.Args(), v.stdinFilename)
	if err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", progName, err)

		return Options{}, 2
	}

	if v.timeout <= 0 {
		fmt.Fprintf(stderr, "%s: -timeout must be positive (got %v)\n", progName, v.timeout)

		return Options{}, 2
	}

	if err := validateSelectorFlags(v); err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", progName, err)

		return Options{}, 2
	}

	if v.addNoqa && (v.fix || v.fixOnly || v.diff) {
		fmt.Fprintf(stderr, "%s: --add-noqa cannot be combined with --fix, --fix-only, or --diff\n", progName)

		return Options{}, 2
	}

	if v.addNoqa && len(paths) == 0 {
		fmt.Fprintf(stderr, "%s: --add-noqa requires file or directory paths\n", progName)

		return Options{}, 2
	}

	var respectGitignorePtr *bool
	if visited["respect-gitignore"] {
		val := v.respectGitignore
		respectGitignorePtr = &val
	}

	return Options{
		Profile:          profile,
		Version:          version,
		ConfigPath:       v.configPath,
		Format:           format,
		SARIFBaseURI:     sarifBaseURI,
		FailOn:           failOn,
		FailOnSet:        visited["fail-on"],
		StdinFilename:    v.stdinFilename,
		ResolveOverride:  resolveOverride,
		Select:           slices.Clone(v.selectRules.items),
		SelectSet:        visited["select"],
		ExtendSelect:     slices.Clone(v.extendSelect.items),
		Ignore:           slices.Clone(v.ignoreRules.items),
		ExtendIgnore:     slices.Clone(v.extendIgnore.items),
		Fix:              v.fix || v.fixOnly,
		FixOnly:          v.fixOnly,
		UnsafeFixes:      v.unsafeFixes,
		UnsafeFixesSet:   visited["unsafe-fixes"],
		Fixable:          slices.Clone(v.fixable.items),
		FixableSet:       visited["fixable"],
		Unfixable:        slices.Clone(v.unfixable.items),
		FormatAfterFix:   v.formatAfterFix.mode,
		Diff:             v.diff,
		AddNoqa:          v.addNoqa,
		ShowFixes:        v.showFixes,
		Statistics:       v.statistics,
		NoCache:          v.noCache,
		Workers:          v.workers,
		CacheOverride:    cacheOverride,
		RespectGitignore: respectGitignorePtr,
		Exclude:          slices.Clone(v.excludeGlobs.items),
		ExtendExclude:    slices.Clone(v.extendExcludes.items),
		Project:          strings.TrimSpace(v.project),
		Dataset:          strings.TrimSpace(v.dataset),
		SchemaDirs:       slices.Clone(v.schemaDirs.items),
		CacheDir:         strings.TrimSpace(v.cacheDir),
		BigQueryAPI:      v.bigqueryAPI,
		BigQueryAPISet:   visited["bigquery-api"],
		FetchTimeout:     v.timeout,
		Paths:            paths,
	}, -1
}

// validateSelectorFlags rejects unknown rule sets ("@name") in the rule
// selector flags, as config validation does for [lint].
func validateSelectorFlags(v *flagValues) error {
	for _, f := range []struct {
		name string
		vals []string
	}{
		{"--select", v.selectRules.items},
		{"--extend-select", v.extendSelect.items},
		{"--ignore", v.ignoreRules.items},
		{"--extend-ignore", v.extendIgnore.items},
		{"--fixable", v.fixable.items},
		{"--unfixable", v.unfixable.items},
	} {
		if err := bqconfig.ValidateRuleSelectors(f.name, f.vals); err != nil {
			return err
		}
	}

	return nil
}

func resolveFlagOverride(resolveVal, noResolveVal bool, visited map[string]bool) (*bqconfig.ResolveMode, error) {
	if visited["resolve"] && visited["no-resolve"] && resolveVal && noResolveVal {
		return nil, errors.New("cannot specify both --resolve=true and --no-resolve")
	}

	if visited["no-resolve"] && noResolveVal {
		rm := bqconfig.ResolveModeFalse

		return &rm, nil
	}

	if visited["resolve"] {
		rm := bqconfig.ResolveModeFalse
		if resolveVal {
			rm = bqconfig.ResolveModeTrue
		}

		return &rm, nil
	}

	return nil, nil //nolint:nilnil // nil means neither --resolve nor --no-resolve was explicitly specified
}

func cacheFlagOverride(cacheVal, noCacheVal bool, visited map[string]bool) (*bool, error) {
	if visited["cache"] && visited["no-cache"] && cacheVal && noCacheVal {
		return nil, errors.New("cannot specify both --cache=true and --no-cache")
	}

	if visited["no-cache"] && noCacheVal {
		b := false

		return &b, nil
	}

	if visited["cache"] {
		b := cacheVal

		return &b, nil
	}

	return nil, nil //nolint:nilnil // nil means neither --cache nor --no-cache was explicitly specified
}

func normalizeCLIPaths(args []string, stdinFilename string) ([]string, error) {
	if len(args) == 1 && args[0] == "-" {
		return nil, nil
	}

	if slices.Contains(args, "-") {
		return nil, errors.New("cannot combine '-' stdin marker with file arguments")
	}

	if stdinFilename != "" && len(args) > 0 {
		return nil, errors.New("cannot use -stdin-filename with file arguments")
	}

	return args, nil
}

type session struct {
	// pool lints and fixes files on worker subprocesses while localSem gates
	// this process's own parser slot so local execution bypasses JSON
	// round-tripping and duplicate catalog store creation. nil lints every
	// file here.
	pool      *workerpool.Pool
	localSem  chan struct{}
	opts      Options
	loader    *bqconfig.Loader
	overrides *bqconfig.LintOverrides
	cliLSP    *bqconfig.LSPOptions
	cliLSPDef bqconfig.LSPDefinedFields
	stmtCache *linter.StmtArenaCache
	linter    *linter.Linter
	fdSem     chan struct{}
	stderr    io.Writer

	storesMu sync.Mutex
	stores   map[string]*catalog.Store
	owned    []*catalog.Store

	lintCachesMu sync.Mutex
	lintCaches   map[string]*linter.LintCache
	// lintCacheWarn reports the first lint cache write error of the run.
	lintCacheWarn sync.Once

	warnMu      sync.Mutex
	warnedRules map[string]bool
	reqRules    []linter.RuleMeta

	// baseDir is the working directory relative display paths resolve
	// against ("" when unknown).
	baseDir string
}

type fileOutcome struct {
	findings   []Finding
	sourceText string
	diffText   string
	fixedSrc   string
	changed    bool
	fixSummary FileFixSummary
	failOn     bqconfig.Severity
	err        error
}

// Execute runs the lint pipeline using pre-parsed Options and returns exit code 0, 1, or 2.
func Execute(ctx context.Context, opts Options, stdin io.Reader, stdout, stderr io.Writer) int {
	opts = normalizeOptions(opts)
	progName := opts.Profile.ProgName()

	if len(opts.Paths) == 1 && opts.Paths[0] == "-" {
		opts.Paths = nil
	} else if slices.Contains(opts.Paths, "-") {
		fmt.Fprintf(stderr, "%s: cannot combine '-' stdin marker with file arguments\n", progName)

		return 2
	}

	sess, err := newSession(opts, stderr)
	if err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", progName, err)

		return 2
	}
	defer sess.closeLintCaches()
	defer sess.closeStores()

	sess.startPool()
	defer sess.closePool()

	if opts.AddNoqa {
		if len(opts.Paths) == 0 {
			fmt.Fprintf(stderr, "%s: --add-noqa requires file or directory paths\n", progName)

			return 2
		}

		return sess.runAddNoqa(ctx, stdout)
	}

	if len(opts.Paths) == 0 {
		return sess.runStdin(ctx, stdin, stdout)
	}

	return sess.runPaths(ctx, stdout)
}

// newSession builds the loader, linter and caches a lint run uses. Worker
// processes call it with the parent's options, so both resolve each file's
// configuration the same way.
func newSession(opts Options, stderr io.Writer) (*session, error) {
	loader, err := bqconfig.NewLoader(opts.ConfigPath)
	if err != nil {
		return nil, err
	}

	overrides := buildLintOverrides(opts)
	stmtCache := linter.NewStmtArenaCache()

	l, err := linter.New(
		linter.WithConfigLoader(loader),
		linter.WithOverrides(overrides),
		linter.WithResolve(opts.Profile.DefaultResolve()),
		linter.WithStmtCache(stmtCache),
		linter.WithCLIOnlyRules(),
	)
	if err != nil {
		return nil, err
	}

	var (
		cliLSP    *bqconfig.LSPOptions
		cliLSPDef bqconfig.LSPDefinedFields
	)
	if len(opts.SchemaDirs) > 0 {
		resolved := make([]string, 0, len(opts.SchemaDirs))
		for _, d := range opts.SchemaDirs {
			resolved = append(resolved, absOrClean(d))
		}

		cliLSP = &bqconfig.LSPOptions{SchemaDirs: resolved}
		cliLSPDef.SchemaDirs = true
	}

	sess := &session{
		opts:        opts,
		loader:      loader,
		overrides:   overrides,
		cliLSP:      cliLSP,
		cliLSPDef:   cliLSPDef,
		stmtCache:   stmtCache,
		linter:      l,
		fdSem:       make(chan struct{}, maxOpenFiles),
		stderr:      stderr,
		stores:      make(map[string]*catalog.Store),
		lintCaches:  make(map[string]*linter.LintCache),
		warnedRules: make(map[string]bool),
		reqRules:    collectExplicitRequiredRules(opts.Select, opts.ExtendSelect),
	}
	if wd, err := os.Getwd(); err == nil {
		sess.baseDir = wd
	}

	return sess, nil
}

func normalizeOptions(opts Options) Options {
	if opts.Version == "" {
		opts.Version = "dev"
	}

	if opts.Format == "" {
		opts.Format = FormatText
	}

	if opts.FailOn == "" {
		opts.FailOn = bqconfig.SeverityWarning
	}

	if opts.FetchTimeout <= 0 {
		opts.FetchTimeout = defaultFetchTimeout
	}

	if opts.FixOnly {
		opts.Fix = true
	}

	if opts.NoCache && opts.CacheOverride == nil {
		b := false
		opts.CacheOverride = &b
	}

	return opts
}

func buildLintOverrides(opts Options) *bqconfig.LintOverrides {
	var failOnPtr *bqconfig.Severity
	if opts.FailOnSet {
		sev := opts.FailOn
		failOnPtr = &sev
	}

	var unsafePtr *bool
	if opts.UnsafeFixesSet || opts.UnsafeFixes {
		u := opts.UnsafeFixes
		unsafePtr = &u
	}

	return &bqconfig.LintOverrides{
		Select:         slices.Clone(opts.Select),
		SelectDefined:  opts.SelectSet,
		ExtendSelect:   slices.Clone(opts.ExtendSelect),
		Ignore:         slices.Clone(opts.Ignore),
		ExtendIgnore:   slices.Clone(opts.ExtendIgnore),
		Fixable:        slices.Clone(opts.Fixable),
		FixableDefined: opts.FixableSet,
		Unfixable:      slices.Clone(opts.Unfixable),
		UnsafeFixes:    unsafePtr,
		Resolve:        opts.ResolveOverride,
		FailOn:         failOnPtr,
	}
}

func collectExplicitRequiredRules(sel, extSel []string) []linter.RuleMeta {
	var out []linter.RuleMeta
	seen := make(map[string]bool)

	for _, raw := range slices.Concat(sel, extSel) {
		meta, ok := linter.LookupRule(raw)
		if !ok || meta.ResolutionMode != linter.ResolutionRequired || seen[meta.Code] {
			continue
		}

		seen[meta.Code] = true
		out = append(out, meta)
	}

	return out
}

func (s *session) isFixMode() bool {
	return s.opts.Fix || s.opts.FixOnly || s.opts.Diff
}

func (s *session) runStdin(ctx context.Context, stdin io.Reader, stdout io.Writer) int {
	progName := s.opts.Profile.ProgName()
	raw, err := readBoundedStdin(stdin, maxBoundedFileBytes)
	if err != nil {
		fmt.Fprintf(s.stderr, "%s: read stdin: %v\n", progName, err)

		return 2
	}

	displayPath := "<stdin>"
	configTarget := ""
	isStdin := true
	if s.opts.StdinFilename != "" {
		displayPath = s.opts.StdinFilename
		configTarget = s.opts.StdinFilename
		isStdin = false
	}

	src := string(raw)
	outcome := s.processSingleContent(ctx, displayPath, configTarget, isStdin, src)
	if outcome.err != nil {
		fmt.Fprintf(s.stderr, "%s: %v\n", progName, outcome.err)

		return 2
	}

	return s.emitStdinOutcome(stdout, displayPath, src, outcome)
}

func (s *session) emitStdinOutcome(stdout io.Writer, displayPath, origSrc string, outcome fileOutcome) int {
	if s.opts.Diff {
		return s.emitStdinDiff(stdout, outcome)
	}

	if s.isFixMode() {
		return s.emitStdinFix(stdout, displayPath, origSrc, outcome)
	}

	return s.emitStdinCheck(stdout, displayPath, origSrc, outcome)
}

func (s *session) emitStdinDiff(stdout io.Writer, outcome fileOutcome) int {
	progName := s.opts.Profile.ProgName()
	if outcome.diffText != "" {
		if _, err := io.WriteString(stdout, outcome.diffText); err != nil {
			fmt.Fprintf(s.stderr, "%s: %v\n", progName, err)

			return 2
		}
	}

	if err := s.writeAuxSummaries(s.stderr, []fileOutcome{outcome}, outcome.findings); err != nil {
		fmt.Fprintf(s.stderr, "%s: %v\n", progName, err)

		return 2
	}

	if outcome.changed || (!s.opts.FixOnly && anyFindingFails(outcome.findings, outcome.failOn)) {
		return 1
	}

	return 0
}

func (s *session) emitStdinFix(stdout io.Writer, displayPath, origSrc string, outcome fileOutcome) int {
	progName := s.opts.Profile.ProgName()
	outSrc := origSrc
	if outcome.changed {
		outSrc = outcome.fixedSrc
	}

	if _, err := io.WriteString(stdout, outSrc); err != nil {
		fmt.Fprintf(s.stderr, "%s: %v\n", progName, err)

		return 2
	}

	if !s.opts.FixOnly && len(outcome.findings) > 0 {
		sources := map[string]string{displayPath: outSrc}
		if err := WriteReport(s.stderr, s.opts.Format, s.reportData(outcome.findings, sources)); err != nil {
			fmt.Fprintf(s.stderr, "%s: %v\n", progName, err)

			return 2
		}
	}

	if err := s.writeAuxSummaries(s.stderr, []fileOutcome{outcome}, outcome.findings); err != nil {
		fmt.Fprintf(s.stderr, "%s: %v\n", progName, err)

		return 2
	}

	if !s.opts.FixOnly && anyFindingFails(outcome.findings, outcome.failOn) {
		return 1
	}

	return 0
}

func (s *session) emitStdinCheck(stdout io.Writer, displayPath, origSrc string, outcome fileOutcome) int {
	progName := s.opts.Profile.ProgName()
	sources := map[string]string{displayPath: origSrc}
	if err := WriteReport(stdout, s.opts.Format, s.reportData(outcome.findings, sources)); err != nil {
		fmt.Fprintf(s.stderr, "%s: %v\n", progName, err)

		return 2
	}

	if err := s.writeAuxSummaries(s.auxWriter(stdout), nil, outcome.findings); err != nil {
		fmt.Fprintf(s.stderr, "%s: %v\n", progName, err)

		return 2
	}

	if anyFindingFails(outcome.findings, outcome.failOn) {
		return 1
	}

	return 0
}

func (s *session) runPaths(ctx context.Context, stdout io.Writer) int {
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

	if len(walkRes.Files) == 0 && len(s.reqRules) > 0 {
		s.warnIfBaselineResolveDisabled()
	}

	outcomes := s.processFilesChunked(ctx, walkRes.Files)

	return s.emitPathOutcomes(stdout, outcomes, hadErr)
}

type aggregatedPathOutcomes struct {
	allFindings []Finding
	sources     map[string]string
	shouldFail  bool
	anyChanged  bool
	hadErr      bool
}

func (s *session) collectPathOutcomes(outcomes []fileOutcome, hadErr bool) aggregatedPathOutcomes {
	progName := s.opts.Profile.ProgName()
	agg := aggregatedPathOutcomes{hadErr: hadErr}
	if s.opts.Format.needsSource() {
		agg.sources = make(map[string]string)
	}

	for _, out := range outcomes {
		if out.err != nil {
			fmt.Fprintf(s.stderr, "%s: %v\n", progName, out.err)
			agg.hadErr = true

			continue
		}

		if out.changed {
			agg.anyChanged = true
		}

		agg.allFindings = append(agg.allFindings, out.findings...)
		if agg.sources != nil && out.sourceText != "" && len(out.findings) > 0 {
			agg.sources[out.findings[0].File] = out.sourceText
		}

		if anyFindingFails(out.findings, out.failOn) {
			agg.shouldFail = true
		}
	}

	return agg
}

func (s *session) emitPathOutcomes(stdout io.Writer, outcomes []fileOutcome, hadErr bool) int {
	progName := s.opts.Profile.ProgName()
	agg := s.collectPathOutcomes(outcomes, hadErr)

	if s.opts.Diff {
		return s.emitPathDiffs(stdout, outcomes, agg)
	}

	if !s.opts.FixOnly {
		if err := WriteReport(stdout, s.opts.Format, s.reportData(agg.allFindings, agg.sources)); err != nil {
			fmt.Fprintf(s.stderr, "%s: %v\n", progName, err)

			return 2
		}
	}

	if err := s.writeAuxSummaries(s.auxWriter(stdout), outcomes, agg.allFindings); err != nil {
		fmt.Fprintf(s.stderr, "%s: %v\n", progName, err)

		return 2
	}

	return s.pathExitCode(agg)
}

func (s *session) emitPathDiffs(stdout io.Writer, outcomes []fileOutcome, agg aggregatedPathOutcomes) int {
	progName := s.opts.Profile.ProgName()
	for _, out := range outcomes {
		if out.err != nil || out.diffText == "" {
			continue
		}

		if _, err := io.WriteString(stdout, out.diffText); err != nil {
			fmt.Fprintf(s.stderr, "%s: %v\n", progName, err)

			return 2
		}
	}

	if err := s.writeAuxSummaries(s.stderr, outcomes, agg.allFindings); err != nil {
		fmt.Fprintf(s.stderr, "%s: %v\n", progName, err)

		return 2
	}

	if agg.hadErr {
		return 2
	}

	if agg.anyChanged || (!s.opts.FixOnly && agg.shouldFail) {
		return 1
	}

	return 0
}

func (s *session) pathExitCode(agg aggregatedPathOutcomes) int {
	if agg.hadErr {
		return 2
	}

	if s.opts.FixOnly {
		return 0
	}

	if agg.shouldFail {
		return 1
	}

	return 0
}

func (s *session) reportData(findings []Finding, sources map[string]string) ReportData {
	return ReportData{
		ToolName:     s.opts.Profile.SourceName(),
		ToolVersion:  s.opts.Version,
		Findings:     findings,
		Sources:      sources,
		BaseDir:      s.baseDir,
		SARIFBaseURI: s.opts.SARIFBaseURI,
	}
}

func (s *session) auxWriter(stdout io.Writer) io.Writer {
	if s.opts.Format.IsStructured() {
		return s.stderr
	}

	return stdout
}

func (s *session) writeAuxSummaries(w io.Writer, outcomes []fileOutcome, findings []Finding) error {
	if s.opts.ShowFixes && len(outcomes) > 0 {
		summaries := make([]FileFixSummary, 0, len(outcomes))
		for _, out := range outcomes {
			if out.err == nil && out.changed && len(out.fixSummary.AppliedByRule) > 0 {
				summaries = append(summaries, out.fixSummary)
			}
		}

		if err := WriteFixesSummary(w, summaries); err != nil {
			return err
		}
	}

	if s.opts.Statistics {
		if err := WriteStatistics(w, findings); err != nil {
			return err
		}
	}

	return nil
}

func anyFindingFails(findings []Finding, failOn bqconfig.Severity) bool {
	for _, f := range findings {
		if ShouldFailOn(f.RawSev, failOn) {
			return true
		}
	}

	return false
}

type fileJobMode uint8

const (
	jobUnresolved fileJobMode = iota
	jobPoolResolve
	jobPrefetchResolve
	jobLocalResolve
)

// fileJob tracks one file through config resolution, lint-cache lookup,
// optional catalog prewarming, local or worker-pool execution, and final
// cache/file/outcome handling.
type fileJob struct {
	s           *session
	entry       WalkEntry
	loaded      *bqconfig.LoadedConfig
	resolveMode bqconfig.ResolveMode
	lspOpts     *bqconfig.LSPOptions
	store       *catalog.Store
	lintCache   *linter.LintCache
	cfgDigest   [32]byte
	stat        linter.FileStat
	perm        os.FileMode
	rawBytes    []byte
	src         string

	mode        fileJobMode
	parsed      *linter.ParsedInput
	prewarmed   bool
	stmtResolve bool
	tableRefs   []catalog.TableRef
	modelRefs   []catalog.TableRef
	routineRefs []catalog.TableRef
}

func (j *fileJob) loadConfig(configTarget string, isStdin bool) error {
	loaded, err := j.s.loader.ConfigFor(configTarget, isStdin)
	if err != nil {
		return err
	}

	resolveMode := j.s.effectiveResolveMode(loaded)

	store, lspOpts, err := j.s.resolveStoreForConfig(loaded, resolveMode)
	if err != nil {
		return err
	}

	j.loaded = loaded
	j.resolveMode = resolveMode
	j.store = store
	j.lspOpts = lspOpts

	return nil
}

func (j *fileJob) applyFileDirectives(src string) (bool, error) {
	if j.loaded == nil || src == "" || !bqconfig.ContainsDirectiveMarker(src) {
		return false, nil
	}

	ov := j.loaded.ResolveDirectives(src)
	if ov == nil || ov.File == nil {
		return false, nil
	}

	changed := ov.File != j.loaded
	fileCfg := ov.File
	resolveMode := j.s.effectiveResolveMode(fileCfg)
	storeMode := j.s.effectiveDirectiveStoreMode(resolveMode, ov.Statements)

	stmtResolve := resolveMode == bqconfig.ResolveModeFalse && storeMode != bqconfig.ResolveModeFalse
	if !changed && storeMode == j.resolveMode && stmtResolve == j.stmtResolve && (storeMode == bqconfig.ResolveModeFalse || j.store != nil) {
		return false, nil
	}

	store, lspOpts, err := j.s.resolveStoreForConfig(fileCfg, storeMode)
	if err != nil {
		return false, err
	}

	j.loaded = fileCfg
	j.resolveMode = resolveMode
	j.stmtResolve = resolveMode == bqconfig.ResolveModeFalse && store != nil
	j.store = store
	j.lspOpts = lspOpts

	return true, nil
}

func (s *session) effectiveDirectiveStoreMode(
	fileMode bqconfig.ResolveMode,
	stmts map[int]*bqconfig.LoadedConfig,
) bqconfig.ResolveMode {
	if fileMode == bqconfig.ResolveModeTrue || len(stmts) == 0 {
		return fileMode
	}

	storeMode := fileMode
	for _, stmtCfg := range stmts {
		switch s.effectiveResolveMode(stmtCfg) {
		case bqconfig.ResolveModeTrue:
			return bqconfig.ResolveModeTrue
		case bqconfig.ResolveModeAuto:
			if storeMode == bqconfig.ResolveModeFalse {
				storeMode = bqconfig.ResolveModeAuto
			}
		case bqconfig.ResolveModeFalse:
		}
	}

	return storeMode
}

func (j *fileJob) checkOptions() linter.CheckOptions {
	return j.s.buildCheckOptions(j.entry.Path, j.loaded, j.resolveMode, j.store)
}

func (j *fileJob) fixOptions() linter.FixOptions {
	return j.s.fixOptions(j.entry.Path, j.loaded, j.resolveMode, j.store)
}

func (j *fileJob) prewarmTarget() *prewarmTarget {
	if j == nil || j.store == nil {
		return nil
	}

	switch {
	case j.parsed != nil:
		return newPrewarmTarget(j.parsed, j.store, j.lspOpts)
	case j.mode == jobPrefetchResolve:
		return newPrewarmTargetFromRefs(j.tableRefs, j.modelRefs, j.routineRefs, j.store, j.lspOpts)
	default:
		return nil
	}
}

func (s *session) processFilesChunked(ctx context.Context, files []WalkEntry) []fileOutcome {
	outcomes := make([]fileOutcome, len(files))
	if len(files) == 0 {
		return outcomes
	}

	for start := 0; start < len(files); start += prewarmBatchFiles {
		end := min(start+prewarmBatchFiles, len(files))
		s.processFileChunk(ctx, files[start:end], outcomes[start:end])
	}

	return outcomes
}

func (s *session) processFileChunk(ctx context.Context, chunk []WalkEntry, out []fileOutcome) {
	workers := min(len(chunk), max(1, runtime.GOMAXPROCS(0)))
	jobs := s.runChunkPrepareWorkers(ctx, chunk, out, workers)
	resolveIndices, resolveTargets := collectChunkPrewarmTargets(jobs)

	if len(resolveTargets) > 0 {
		prewarmBatch(ctx, resolveTargets, s.opts.FetchTimeout)
		for _, idx := range resolveIndices {
			jobs[idx].prewarmed = true
		}
	}

	if len(resolveIndices) > 0 {
		s.runChunkResolveWorkers(ctx, jobs, resolveIndices, out, workers)
	}
}

func (s *session) runChunkPrepareWorkers(
	ctx context.Context,
	chunk []WalkEntry,
	out []fileOutcome,
	workers int,
) []*fileJob {
	jobs := make([]*fileJob, len(chunk))
	var nextIdx atomic.Int64
	var wg sync.WaitGroup
	wg.Add(workers)

	for range workers {
		go func() {
			defer wg.Done()

			for {
				idx := int(nextIdx.Add(1) - 1)
				if idx >= len(chunk) {
					return
				}

				if ctxErr := ctx.Err(); ctxErr != nil {
					out[idx] = fileOutcome{err: ctxErr}

					continue
				}

				job := &fileJob{s: s, entry: chunk[idx]}
				outcome, done := job.prepare(ctx)
				if done {
					out[idx] = outcome
				} else {
					jobs[idx] = job
				}
			}
		}()
	}

	wg.Wait()

	return jobs
}

func collectChunkPrewarmTargets(jobs []*fileJob) ([]int, []*prewarmTarget) {
	var resolveTargets []*prewarmTarget
	var resolveIndices []int

	for idx, job := range jobs {
		if target := job.prewarmTarget(); target != nil {
			resolveIndices = append(resolveIndices, idx)
			resolveTargets = append(resolveTargets, target)
		}
	}

	return resolveIndices, resolveTargets
}

func (s *session) runChunkResolveWorkers(
	ctx context.Context,
	jobs []*fileJob,
	resolveIndices []int,
	out []fileOutcome,
	workers int,
) {
	var nextRes atomic.Int64
	var wg sync.WaitGroup
	resWorkers := min(len(resolveIndices), workers)
	wg.Add(resWorkers)

	for range resWorkers {
		go func() {
			defer wg.Done()

			for {
				pos := int(nextRes.Add(1) - 1)
				if pos >= len(resolveIndices) {
					return
				}

				idx := resolveIndices[pos]
				out[idx] = jobs[idx].finish(ctx)
			}
		}()
	}

	wg.Wait()
}

func (j *fileJob) prepare(ctx context.Context) (fileOutcome, bool) {
	if err := j.prepareMetadata(ctx); err != nil {
		return fileOutcome{err: err}, true
	}

	fixMode := j.s.isFixMode()
	shouldResolve, statOutcome, statHit, statErr := j.tryStatCacheHit(ctx, fixMode)
	if statErr != nil {
		return fileOutcome{err: statErr}, true
	}

	if statHit {
		if j.resolveMode == bqconfig.ResolveModeFalse {
			j.s.warnRequiredRulesWithoutResolve()
		}

		return statOutcome, true
	}

	rawBytes, readErr := readBoundedFile(j.entry, j.s.fdSem)
	if readErr != nil {
		return fileOutcome{err: readErr}, true
	}

	j.rawBytes = rawBytes
	j.src = string(rawBytes)

	dirChanged, dirErr := j.applyFileDirectives(j.src)
	if dirErr != nil {
		return fileOutcome{err: dirErr}, true
	}

	var digestErr error
	shouldResolve, digestErr = j.refreshDirectivesAndCache(dirChanged, shouldResolve)
	if digestErr != nil {
		return fileOutcome{err: digestErr}, true
	}

	if j.lintCache != nil && !fixMode {
		hit := j.lintCache.GetByContent(ctx, j.entry.AbsPath, j.cfgDigest, j.stat, j.rawBytes, shouldResolve, j.store, j.s.opts.FetchTimeout)
		if hit.Hit {
			return j.s.buildCheckOutcome(j.entry.Path, j.src, j.loaded, hit.Diagnostics), true
		}
	}

	return j.prepareUncached(ctx)
}

func (j *fileJob) prepareMetadata(ctx context.Context) error {
	_ = ctx
	if err := j.loadConfig(j.entry.Path, false); err != nil {
		return err
	}

	stat, perm, err := fileStatMeta(j.entry)
	if err != nil {
		return err
	}

	j.stat, j.perm = stat, perm

	lintCache, err := j.s.lintCacheForConfig(j.loaded)
	if err != nil {
		return err
	}

	j.lintCache = lintCache

	return nil
}

func (j *fileJob) prepareUncached(ctx context.Context) (fileOutcome, bool) {
	switch {
	case j.store == nil:
		j.mode = jobUnresolved

		return j.finish(ctx), true
	case j.s.poolResolves(j.lspOpts):
		j.mode = jobPoolResolve

		return j.finish(ctx), true
	case j.s.poolPrefetchResolves(j.lspOpts):
		if resp, ok := j.extractRefs(ctx); ok {
			if resp.Err != "" {
				return fileOutcome{err: errors.New(resp.Err)}, true
			}

			j.mode = jobPrefetchResolve
			j.tableRefs = resp.TableRefs
			j.modelRefs = resp.ModelRefs
			j.routineRefs = resp.RoutineRefs

			return fileOutcome{}, false
		}
	}

	parsed, parseErr := j.s.linter.ParseInput(ctx, j.src, j.checkOptions())
	if parseErr != nil {
		return fileOutcome{err: parseErr}, true
	}

	j.mode = jobLocalResolve
	j.parsed = parsed

	return fileOutcome{}, false
}

func (j *fileJob) refreshDirectivesAndCache(dirChanged, shouldResolve bool) (bool, error) {
	if j.resolveMode == bqconfig.ResolveModeFalse {
		j.s.warnRequiredRulesWithoutResolve()
	}

	if !dirChanged || j.lintCache == nil {
		return shouldResolve, nil
	}

	cfgDigest, nextShouldResolve, err := j.s.linter.CacheConfigDigestForFile(j.s.opts.Version, j.checkOptions(), j.stmtResolve)
	if err != nil {
		return false, err
	}

	j.cfgDigest = cfgDigest

	return nextShouldResolve, nil
}

func (j *fileJob) tryStatCacheHit(ctx context.Context, fixMode bool) (shouldResolve bool, outcome fileOutcome, hit bool, err error) {
	if j.lintCache == nil {
		return false, fileOutcome{}, false, nil
	}

	cfgDigest, shouldResolve, err := j.s.linter.CacheConfigDigest(j.s.opts.Version, j.checkOptions())
	if err != nil {
		return false, fileOutcome{}, false, err
	}

	j.cfgDigest = cfgDigest

	if fixMode {
		return shouldResolve, fileOutcome{}, false, nil
	}

	res := j.lintCache.GetByStat(ctx, j.entry.AbsPath, j.cfgDigest, j.stat, shouldResolve, j.store, j.s.opts.FetchTimeout)
	if !res.Hit {
		return shouldResolve, fileOutcome{}, false, nil
	}

	return shouldResolve, j.s.cachedOutcome(j.entry, j.loaded, res.Diagnostics), true, nil
}

func (j *fileJob) finish(ctx context.Context) fileOutcome {
	fix := j.s.isFixMode()

	var (
		resp       checkResponse
		hasPending bool
	)

	switch j.mode {
	case jobUnresolved:
		resp, hasPending = j.dispatch(ctx, checkRequest{
			Path:   j.entry.Path,
			Source: j.src,
			Fix:    fix,
		}, fix)
	case jobPoolResolve:
		resp, hasPending = j.dispatch(ctx, checkRequest{
			Path:        j.entry.Path,
			Source:      j.src,
			Fix:         fix,
			Resolve:     true,
			ResolveMode: j.resolveMode,
		}, fix)
	case jobPrefetchResolve:
		resp, hasPending = j.dispatchPrefetched(ctx, fix)
	case jobLocalResolve:
		resp, hasPending = j.runLocal(ctx, fix)
	}

	return j.finalizeResponse(ctx, resp, fix, hasPending)
}

func (j *fileJob) dispatch(ctx context.Context, req checkRequest, fix bool) (checkResponse, bool) {
	if j.s.tryAcquireLocal(ctx) {
		defer j.s.releaseLocal()

		return j.runLocal(ctx, fix)
	}

	if resp, ok := j.s.callPool(ctx, req); ok {
		return resp, false
	}

	return j.runLocal(ctx, fix)
}

func (j *fileJob) dispatchPrefetched(ctx context.Context, fix bool) (checkResponse, bool) {
	if j.s.tryAcquireLocal(ctx) {
		defer j.s.releaseLocal()

		return j.runLocal(ctx, fix)
	}

	tables, models, routines, notFound := collectPrefetchedMeta(j.store, j.tableRefs, j.modelRefs, j.routineRefs)
	req := checkRequest{
		Path:               j.entry.Path,
		Source:             j.src,
		Fix:                fix,
		Resolve:            true,
		ResolveMode:        j.resolveMode,
		Prefetched:         true,
		PrefetchedTables:   tables,
		PrefetchedModels:   models,
		PrefetchedRoutines: routines,
		NotFoundRoutines:   notFound,
	}
	if resp, ok := j.s.callPool(ctx, req); ok {
		return resp, false
	}

	return j.runLocal(ctx, fix)
}

func (j *fileJob) extractRefs(ctx context.Context) (checkResponse, bool) {
	if j.s.tryAcquireLocal(ctx) {
		defer j.s.releaseLocal()

		return j.extractRefsLocal(ctx), true
	}

	return j.s.callPool(ctx, checkRequest{
		Path:        j.entry.Path,
		Source:      j.src,
		Resolve:     true,
		ResolveMode: j.resolveMode,
		ExtractRefs: true,
	})
}

func (j *fileJob) extractRefsLocal(ctx context.Context) checkResponse {
	lspOpts := j.lspOpts
	if lspOpts == nil {
		lspOpts = j.s.effectiveLSPOptions(j.loaded)
	}

	parsed, err := j.s.linter.ParseInput(ctx, j.src, j.s.buildCheckOptions(j.entry.Path, j.loaded, j.resolveMode, nil))
	if err != nil {
		return checkResponse{Err: err.Error()}
	}

	return checkResponse{
		TableRefs:   parsed.TableRefs(lspOpts.DefaultProject, lspOpts.DefaultDataset),
		ModelRefs:   parsed.ModelRefs(lspOpts.DefaultProject, lspOpts.DefaultDataset),
		RoutineRefs: parsed.RoutineRefs(lspOpts.DefaultProject, lspOpts.DefaultDataset),
	}
}

// runLocal executes the check or fix pipeline for j in this process using j's
// resolved config and optional catalog store.
func (j *fileJob) runLocal(ctx context.Context, fix bool) (checkResponse, bool) {
	if j.store == nil {
		if fix {
			return fixCheckResponse(j.s.linter.Fix(ctx, j.src, j.fixOptions())), false
		}

		res, err := j.s.linter.CheckWithMeta(ctx, j.src, j.checkOptions())
		if err != nil {
			return checkResponse{Err: err.Error()}, false
		}

		return checkResponse{Diagnostics: res.Diagnostics}, false
	}

	parsed := j.parsed
	if parsed == nil {
		var err error
		parsed, err = j.s.linter.ParseInput(ctx, j.src, j.checkOptions())
		if err != nil {
			return checkResponse{Err: err.Error()}, false
		}
	}

	if !j.prewarmed {
		prewarmBatch(ctx, []*prewarmTarget{newPrewarmTarget(parsed, j.store, j.lspOpts)}, j.s.opts.FetchTimeout)
	}

	prepared, err := j.s.linter.AnalyzeParsed(ctx, parsed, j.store)
	if err != nil {
		return checkResponse{Err: err.Error()}, false
	}

	if fix {
		return fixCheckResponse(j.s.linter.FixPrepared(ctx, prepared, j.fixOptions())), false
	}

	diags, err := j.s.linter.CheckPrepared(ctx, prepared)
	if err != nil {
		return checkResponse{Err: err.Error()}, false
	}

	defProj := j.store.DefaultProject()
	defDS := j.store.DefaultDataset()

	return checkResponse{
		Diagnostics: diags,
		TableRefs:   parsed.TableRefs(defProj, defDS),
		ModelRefs:   parsed.ModelRefs(defProj, defDS),
		RoutineRefs: parsed.RoutineRefs(defProj, defDS),
	}, preparedHasPendingRefs(prepared)
}

func (j *fileJob) finalizeResponse(ctx context.Context, resp checkResponse, fix, hasPending bool) fileOutcome {
	if resp.Err != "" {
		return fileOutcome{err: errors.New(resp.Err)}
	}

	if fix {
		res, err := resp.fixResult()
		if err != nil {
			return fileOutcome{err: err}
		}

		return j.finishFix(ctx, res)
	}

	if j.lintCache != nil && !hasPending {
		if j.store != nil {
			j.putResolvedCheck(ctx, resp.TableRefs, resp.ModelRefs, resp.RoutineRefs, resp.Diagnostics)
		} else {
			j.s.warnLintCache(j.lintCache.Put(
				j.entry.AbsPath,
				j.cfgDigest,
				j.stat,
				sha256.Sum256(j.rawBytes),
				[]byte{},
				nil,
				resp.Diagnostics,
			))
		}
	}

	return j.s.buildCheckOutcome(j.entry.Path, j.src, j.loaded, resp.Diagnostics)
}

// putResolvedCheck records the diagnostics of a file checked against store
// in lintCache, keyed by the schemas of the tables, ML models, and routines referenced.
func (j *fileJob) putResolvedCheck(
	ctx context.Context,
	refs []catalog.TableRef,
	modelRefs []catalog.TableRef,
	routineRefs []catalog.TableRef,
	diags []linter.Diagnostic,
) {
	if j.lintCache == nil || hasPendingCatalogRefs(j.store, refs, modelRefs, routineRefs) {
		return
	}

	schemaHash := linter.ComputeSchemaDigestWithCatalog(ctx, j.store, true, refs, modelRefs, routineRefs, j.s.opts.FetchTimeout)
	if hasPendingCatalogRefs(j.store, refs, modelRefs, routineRefs) {
		return
	}

	j.s.warnLintCache(j.lintCache.PutWithCatalog(j.entry.AbsPath, j.cfgDigest, j.stat, sha256.Sum256(j.rawBytes), schemaHash, refs, modelRefs, routineRefs, diags))
}

func preparedHasPendingRefs(prepared linter.PreparedInput) bool {
	for i := range prepared.Statements {
		if len(prepared.Statements[i].PendingRefs) > 0 {
			return true
		}
	}

	return false
}

func hasPendingCatalogRefs(store *catalog.Store, tableRefs, modelRefs, routineRefs []catalog.TableRef) bool {
	if store == nil {
		return false
	}

	return slices.ContainsFunc(tableRefs, store.IsPending) ||
		slices.ContainsFunc(modelRefs, store.IsModelPending) ||
		slices.ContainsFunc(routineRefs, store.IsRoutinePending)
}

func (s *session) processSingleContent(
	ctx context.Context,
	displayPath, configTarget string,
	isStdin bool,
	src string,
) fileOutcome {
	job := fileJob{
		s:     s,
		entry: WalkEntry{Path: displayPath},
		src:   src,
		mode:  jobLocalResolve,
	}
	if err := job.loadConfig(configTarget, isStdin); err != nil {
		return fileOutcome{err: err}
	}

	if _, err := job.applyFileDirectives(src); err != nil {
		return fileOutcome{err: err}
	}

	if job.resolveMode == bqconfig.ResolveModeFalse {
		s.warnRequiredRulesWithoutResolve()
	}

	if job.store == nil {
		job.mode = jobUnresolved
	}

	return job.finish(ctx)
}

func (j *fileJob) finishFix(ctx context.Context, res *linter.FixResult) fileOutcome {
	var diffText string
	if j.s.opts.Diff && res.Changed {
		diffText = UnifiedDiff(j.entry.Path, j.src, res.Source)
	} else if !j.s.opts.Diff && j.entry.AbsPath != "" {
		if res.Changed {
			if writeErr := writeFileAtomic(j.entry.Path, res.Source, j.perm, j.s.fdSem); writeErr != nil {
				return fileOutcome{err: writeErr}
			}

			if j.lintCache != nil {
				j.cachePostFix(ctx, res)
			}
		} else if j.lintCache != nil && j.rawBytes != nil && !hasPendingCatalogRefs(j.store, res.TableRefs, res.ModelRefs, res.RoutineRefs) {
			schemaHash := linter.ComputeSchemaDigestWithCatalog(ctx, j.store, j.store != nil, res.TableRefs, res.ModelRefs, res.RoutineRefs, j.s.opts.FetchTimeout)
			if !hasPendingCatalogRefs(j.store, res.TableRefs, res.ModelRefs, res.RoutineRefs) {
				j.s.warnLintCache(j.lintCache.PutWithCatalog(j.entry.AbsPath, j.cfgDigest, j.stat, sha256.Sum256(j.rawBytes), schemaHash, res.TableRefs, res.ModelRefs, res.RoutineRefs, res.Remaining))
			}
		}
	}

	outSrc := j.src
	if res.Changed {
		outSrc = res.Source
	}

	out := j.s.buildCheckOutcome(j.entry.Path, outSrc, j.loaded, res.Remaining)
	out.changed = res.Changed
	out.diffText = diffText
	out.fixedSrc = res.Source
	out.fixSummary = FileFixSummary{
		File:          j.entry.Path,
		AppliedByRule: maps.Clone(res.AppliedByRule),
	}

	return out
}

// fixOptions builds the options fileJob and the worker pool pass to
// linter.Fix, so both sides fix a file the same way.
func (s *session) fixOptions(
	filename string,
	loaded *bqconfig.LoadedConfig,
	resolveMode bqconfig.ResolveMode,
	store *catalog.Store,
) linter.FixOptions {
	return linter.FixOptions{
		CheckOptions:   s.buildCheckOptions(filename, loaded, resolveMode, store),
		UnsafeFixes:    s.opts.UnsafeFixes,
		FormatAfterFix: s.opts.FormatAfterFix,
	}
}

func (j *fileJob) cachePostFix(ctx context.Context, res *linter.FixResult) {
	info, err := os.Stat(j.entry.Path)
	if err != nil {
		return
	}

	if hasPendingCatalogRefs(j.store, res.TableRefs, res.ModelRefs, res.RoutineRefs) {
		return
	}

	fixedBytes := []byte(res.Source)
	schemaHash := linter.ComputeSchemaDigestWithCatalog(ctx, j.store, j.store != nil, res.TableRefs, res.ModelRefs, res.RoutineRefs, j.s.opts.FetchTimeout)
	if hasPendingCatalogRefs(j.store, res.TableRefs, res.ModelRefs, res.RoutineRefs) {
		return
	}

	j.s.warnLintCache(j.lintCache.PutWithCatalog(
		j.entry.AbsPath,
		j.cfgDigest,
		linter.FileStatOf(info),
		sha256.Sum256(fixedBytes),
		schemaHash,
		res.TableRefs,
		res.ModelRefs,
		res.RoutineRefs,
		res.Remaining,
	))
}

func (s *session) cachedOutcome(
	entry WalkEntry,
	loaded *bqconfig.LoadedConfig,
	diags []linter.Diagnostic,
) fileOutcome {
	var srcText string
	if (s.opts.Format.needsSource() || !s.opts.FailOnSet) && len(diags) > 0 {
		if raw, err := readBoundedFile(entry, s.fdSem); err == nil {
			srcText = string(raw)
		}
	}

	return s.buildCheckOutcome(entry.Path, srcText, loaded, diags)
}

func (s *session) buildCheckOutcome(
	displayPath, srcText string,
	loaded *bqconfig.LoadedConfig,
	diags []linter.Diagnostic,
) fileOutcome {
	var keepSrc string
	if s.opts.Format.needsSource() && len(diags) > 0 {
		keepSrc = srcText
	}

	failOnLoaded := loaded
	if !s.opts.FailOnSet && srcText != "" && bqconfig.ContainsDirectiveMarker(srcText) {
		if ov := loaded.ResolveDirectives(srcText); ov != nil && ov.File != nil {
			failOnLoaded = ov.File
		}
	}

	return fileOutcome{
		findings:   DiagnosticsToFindings(displayPath, s.opts.Profile.SourceName(), diags),
		sourceText: keepSrc,
		failOn:     s.effectiveFailOn(failOnLoaded),
	}
}

func (s *session) buildCheckOptions(
	filename string,
	loaded *bqconfig.LoadedConfig,
	_ bqconfig.ResolveMode,
	store *catalog.Store,
) linter.CheckOptions {
	return linter.CheckOptions{
		Filename:         filename,
		Config:           loaded,
		Overrides:        s.overrides,
		ClientLSP:        s.cliLSP,
		ClientLSPDefined: s.cliLSPDef,
		Resolve:          s.opts.ResolveOverride,
		Store:            store,
		StmtCache:        s.stmtCache,
	}
}

func (s *session) resolveStoreForConfig(
	loaded *bqconfig.LoadedConfig,
	resolveMode bqconfig.ResolveMode,
) (*catalog.Store, *bqconfig.LSPOptions, error) {
	if resolveMode == bqconfig.ResolveModeFalse {
		return nil, nil, nil
	}

	lspOpts := s.effectiveLSPOptions(loaded)

	if resolveMode == bqconfig.ResolveModeTrue || (resolveMode == bqconfig.ResolveModeAuto && shouldAutoResolve(lspOpts)) {
		store, err := s.getOrCreateStore(lspOpts)
		if err != nil {
			return nil, nil, err
		}

		return store, lspOpts, nil
	}

	return nil, lspOpts, nil
}

func (s *session) effectiveCacheConfig(loaded *bqconfig.LoadedConfig) (enabled bool, dir string, maxMB int) {
	switch {
	case s.opts.NoCache:
		enabled = false
	case s.opts.CacheOverride != nil:
		enabled = *s.opts.CacheOverride
	case loaded != nil && loaded.Lint != nil && loaded.LintDefined.Cache:
		enabled = loaded.Lint.Cache
	default:
		enabled = true
	}

	switch {
	case s.opts.CacheDir != "":
		dir = absOrClean(s.opts.CacheDir)
	case loaded != nil && loaded.Lint != nil && loaded.LintDefined.CacheDir:
		dir = loaded.Lint.CacheDir
	case loaded != nil && loaded.LSP != nil && loaded.LSPDefined.CacheDir:
		dir = loaded.LSP.CacheDir
	default:
		dir = bqconfig.DefaultLintOptions().CacheDir
	}

	if dir == "" {
		enabled = false
	}

	maxMB = bqconfig.DefaultLintOptions().CacheMaxMB
	if loaded != nil && loaded.Lint != nil {
		maxMB = loaded.Lint.CacheMaxMB
	}

	return enabled, dir, maxMB
}

func (s *session) lintCacheForConfig(loaded *bqconfig.LoadedConfig) (*linter.LintCache, error) {
	enabled, dir, maxMB := s.effectiveCacheConfig(loaded)
	if !enabled {
		return nil, nil //nolint:nilnil // nil means lint cache is disabled
	}

	return s.getOrCreateLintCache(dir, maxMB)
}

func (s *session) getOrCreateLintCache(dir string, maxMB int) (*linter.LintCache, error) {
	s.lintCachesMu.Lock()
	defer s.lintCachesMu.Unlock()

	if c, ok := s.lintCaches[dir]; ok {
		return c, nil
	}

	c, err := linter.OpenLintCache(dir, maxMB)
	if err != nil {
		return nil, err
	}

	s.lintCaches[dir] = c

	return c, nil
}

func (s *session) closeLintCaches() {
	s.lintCachesMu.Lock()
	caches := make([]*linter.LintCache, 0, len(s.lintCaches))
	for _, c := range s.lintCaches {
		caches = append(caches, c)
	}
	clear(s.lintCaches)
	s.lintCachesMu.Unlock()

	for _, c := range caches {
		if c != nil {
			s.warnLintCache(c.Close())
		}
	}
}

// warnLintCache reports a failed lint cache write once per run on stderr.
// The run itself goes on: the cache only saves work, so the affected files
// are linted again next time.
func (s *session) warnLintCache(err error) {
	if err == nil || s.stderr == nil {
		return
	}

	s.lintCacheWarn.Do(func() {
		fmt.Fprintf(s.stderr, "%s: warning: lint cache not saved: %v\n", s.opts.Profile.ProgName(), err)
	})
}

// fileStatMeta returns the lint cache stat of entry, observed now and so
// before its content is read, and its permission bits.
func fileStatMeta(entry WalkEntry) (stat linter.FileStat, perm os.FileMode, err error) {
	info := entry.Info
	if info == nil {
		info, err = os.Stat(entry.Path)
		if err != nil {
			return linter.FileStat{}, 0, fmt.Errorf("stat %s: %w", entry.Path, err)
		}
	}

	return linter.FileStatOf(info), info.Mode().Perm(), nil
}

// maxBoundedFileBytes caps one SQL source, whether a file or stdin.
const maxBoundedFileBytes int64 = 64 << 20

func readBoundedStdin(r io.Reader, limit int64) ([]byte, error) {
	raw, err := io.ReadAll(io.LimitReader(r, limit+1))
	if int64(len(raw)) > limit {
		return nil, fmt.Errorf("input exceeds the %d-byte limit: %w", limit, fsbound.ErrTooLarge)
	}

	return raw, err
}

func readBoundedFile(entry WalkEntry, fdSem chan struct{}) ([]byte, error) {
	return readBoundedFileLimit(entry, fdSem, maxBoundedFileBytes)
}

func readBoundedFileLimit(entry WalkEntry, fdSem chan struct{}, limit int64) ([]byte, error) {
	fdSem <- struct{}{}
	defer func() {
		<-fdSem
	}()

	raw, err := fsbound.ReadFile(entry.Path, limit)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", entry.Path, err)
	}

	if entry.Info != nil && entry.Info.Mode().IsRegular() && int64(len(raw)) != entry.Info.Size() {
		return nil, fmt.Errorf("size of %s changed during reading (expected %d, got %d bytes)", entry.Path, entry.Info.Size(), len(raw))
	}

	return raw, nil
}

func (s *session) effectiveResolveMode(loaded *bqconfig.LoadedConfig) bqconfig.ResolveMode {
	if s.opts.ResolveOverride != nil {
		return *s.opts.ResolveOverride
	}

	if loaded != nil && loaded.Lint != nil && loaded.LintDefined.Resolve {
		return loaded.Lint.Resolve
	}

	return s.opts.Profile.DefaultResolve()
}

func (s *session) effectiveFailOn(loaded *bqconfig.LoadedConfig) bqconfig.Severity {
	if s.opts.FailOnSet {
		return s.opts.FailOn
	}

	if loaded != nil && loaded.Lint != nil && loaded.Lint.FailOn.IsValid() {
		return loaded.Lint.FailOn
	}

	return bqconfig.SeverityWarning
}

func (s *session) warnIfBaselineResolveDisabled() {
	loaded, err := s.loader.ConfigFor("", true)
	if err != nil {
		return
	}

	if s.effectiveResolveMode(loaded) == bqconfig.ResolveModeFalse {
		s.warnRequiredRulesWithoutResolve()
	}
}

func (s *session) warnRequiredRulesWithoutResolve() {
	if len(s.reqRules) == 0 {
		return
	}

	progName := s.opts.Profile.ProgName()

	s.warnMu.Lock()
	defer s.warnMu.Unlock()

	for _, meta := range s.reqRules {
		if s.warnedRules[meta.Code] {
			continue
		}

		s.warnedRules[meta.Code] = true
		fmt.Fprintf(s.stderr, "%s: warning: rule %s (%s) requires --resolve=true for catalog resolution\n", progName, meta.Code, meta.Slug)
	}
}

func shouldAutoResolve(lspOpts *bqconfig.LSPOptions) bool {
	if lspOpts == nil {
		return false
	}

	return len(lspOpts.SchemaDirs) > 0 ||
		lspOpts.BigQueryAPIEnabled ||
		lspOpts.DefaultProject != "" ||
		lspOpts.DefaultDataset != ""
}

func (s *session) effectiveLSPOptions(loaded *bqconfig.LoadedConfig) *bqconfig.LSPOptions {
	var base *bqconfig.LSPOptions
	if loaded != nil {
		base = loaded.LSP
	}

	lspOpts := bqconfig.CloneOrDefaultLSPOptions(base)
	applyCLILSPOverrides(lspOpts, s.opts)

	return lspOpts
}

func applyCLILSPOverrides(dst *bqconfig.LSPOptions, opts Options) {
	if opts.Project != "" {
		dst.DefaultProject = opts.Project
	}

	if opts.Dataset != "" {
		dst.DefaultDataset = opts.Dataset
	}

	if len(opts.SchemaDirs) > 0 {
		resolved := make([]string, 0, len(opts.SchemaDirs))
		for _, d := range opts.SchemaDirs {
			resolved = append(resolved, absOrClean(d))
		}

		dst.SchemaDirs = append(dst.SchemaDirs, resolved...)
	}

	if opts.CacheDir != "" {
		dst.CacheDir = absOrClean(opts.CacheDir)
	}

	if opts.BigQueryAPISet {
		dst.BigQueryAPIEnabled = opts.BigQueryAPI
	}
}

func storeCacheKey(opts *bqconfig.LSPOptions) string {
	if opts == nil {
		return ""
	}

	return fmt.Sprintf(
		"%s\x00%s\x00%s\x00%t\x00%s\x00%s\x00%d\x00%s",
		opts.DefaultProject,
		opts.DefaultDataset,
		strings.Join(opts.SchemaDirs, "\x01"),
		opts.BigQueryAPIEnabled,
		opts.GcloudPath,
		opts.CacheDir,
		opts.CacheTTLSeconds,
		formatProjectTTLCacheKey(opts.ProjectCacheTTLSeconds),
	)
}

func formatProjectTTLCacheKey(m map[string]int) string {
	if len(m) == 0 {
		return ""
	}

	norm := bqconfig.NormalizeProjectCacheTTLs(m)
	keys := make([]string, 0, len(norm))
	for k := range norm {
		keys = append(keys, k)
	}

	slices.Sort(keys)

	var b strings.Builder
	for i, k := range keys {
		if i > 0 {
			b.WriteByte('\x01')
		}

		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(strconv.Itoa(norm[k]))
	}

	return b.String()
}

func (s *session) getOrCreateStore(lspOpts *bqconfig.LSPOptions) (*catalog.Store, error) {
	key := storeCacheKey(lspOpts)

	s.storesMu.Lock()
	defer s.storesMu.Unlock()

	if st, ok := s.stores[key]; ok {
		return st, nil
	}

	if s.opts.OnStoreCreate != nil {
		s.opts.OnStoreCreate(lspOpts)
	}

	st, err := catalog.NewStore(lspOpts, s.opts.StoreOptions...)
	if err != nil {
		return nil, fmt.Errorf("open catalog store: %w", err)
	}

	s.stores[key] = st
	s.owned = append(s.owned, st)

	return st, nil
}

func (s *session) closeStores() {
	s.storesMu.Lock()
	owned := slices.Clone(s.owned)
	s.owned = nil
	clear(s.stores)
	s.storesMu.Unlock()

	for _, st := range owned {
		if st != nil {
			_ = st.Close()
		}
	}
}
