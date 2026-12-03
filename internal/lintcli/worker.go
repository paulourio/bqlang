package lintcli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
	"sync/atomic"
	"time"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/workerpool"
	"github.com/paulourio/bqlang/linter"
)

// WorkerRole names the worker processes bqlint and bqpls check start. Their
// main functions call ServeWorker when workerpool.Role returns it.
const WorkerRole = "lint-check"

// envWorkerArgs carries the parent's command-line arguments, JSON-encoded,
// so a worker rebuilds the same session.
const envWorkerArgs = "BQLANG_LINT_WORKER_ARGS"

// maxAutoParsers caps the number of parsers --workers 0 picks.
const maxAutoParsers = 8

// maxPrefetchPayloadBytes bounds the JSON request sent to a worker with
// parent-prefetched catalog metadata; larger files fall back to the parent.
const maxPrefetchPayloadBytes = 8 << 20

type checkRequest struct {
	Path   string `json:"path"`
	Source string `json:"source"`
	// Fix asks for linter.Fix instead of a check; the parent still writes
	// the result, prints diffs and fills the lint cache.
	Fix bool `json:"fix,omitempty"`
	// Resolve marks a file the parent lints against a catalog store. The
	// handler opens its own store from the same configuration, then parses,
	// analyzes and checks the file on one parser, so analysis runs on the
	// instance that parsed each statement and sees the script's temp
	// tables and variables.
	Resolve     bool                 `json:"resolve,omitempty"`
	ResolveMode bqconfig.ResolveMode `json:"resolveMode,omitempty"`
	// ExtractRefs parses the file on a worker parser and returns only its
	// external TableRefs and ModelRefs so the parent can prefetch them once
	// across the whole chunk via BigQuery API.
	ExtractRefs bool `json:"extractRefs,omitempty"`
	// Prefetched marks a resolved request whose BigQuery API metadata has
	// already been fetched by the parent and attached below. Workers open an
	// offline store and seed it with PrefetchedTables, PrefetchedModels, and
	// PrefetchedRoutines so they answer lookups identically without dialing BigQuery.
	Prefetched         bool                   `json:"prefetched,omitempty"`
	PrefetchedTables   []*catalog.TableMeta   `json:"prefetchedTables,omitempty"`
	PrefetchedModels   []*catalog.ModelMeta   `json:"prefetchedModels,omitempty"`
	PrefetchedRoutines []*catalog.RoutineMeta `json:"prefetchedRoutines,omitempty"`
	NotFoundRoutines   []catalog.TableRef     `json:"notFoundRoutines,omitempty"`
}

type checkResponse struct {
	Diagnostics []linter.Diagnostic `json:"diagnostics,omitempty"`
	Fix         *linter.FixResult   `json:"fix,omitempty"`
	// TableRefs, ModelRefs, and RoutineRefs carry FixResult.{TableRefs,ModelRefs,RoutineRefs},
	// which FixResult's own JSON encoding leaves out, or, for a resolved check, the
	// tables, ML models, and stored procedures the file reads, which the parent's lint cache digests.
	TableRefs   []catalog.TableRef `json:"tableRefs,omitempty"`
	ModelRefs   []catalog.TableRef `json:"modelRefs,omitempty"`
	RoutineRefs []catalog.TableRef `json:"routineRefs,omitempty"`
	Err         string             `json:"err,omitempty"`
}

// workerSessionOptions carries only the flag/configuration fields needed by a
// worker subprocess to rebuild the parent's session. Positional Paths are
// never serialized so large file lists never exceed Linux MAX_ARG_STRLEN
// (128 KiB E2BIG), and programmatic Execute calls can spawn workers too.
type workerSessionOptions struct {
	Profile         Profile                     `json:"profile,omitempty"`
	Version         string                      `json:"version,omitempty"`
	ConfigPath      string                      `json:"configPath,omitempty"`
	FailOn          bqconfig.Severity           `json:"failOn,omitempty"`
	FailOnSet       bool                        `json:"failOnSet,omitempty"`
	ResolveOverride *bqconfig.ResolveMode       `json:"resolveOverride,omitempty"`
	Select          []string                    `json:"select,omitempty"`
	SelectSet       bool                        `json:"selectSet,omitempty"`
	ExtendSelect    []string                    `json:"extendSelect,omitempty"`
	Ignore          []string                    `json:"ignore,omitempty"`
	ExtendIgnore    []string                    `json:"extendIgnore,omitempty"`
	Fix             bool                        `json:"fix,omitempty"`
	FixOnly         bool                        `json:"fixOnly,omitempty"`
	UnsafeFixes     bool                        `json:"unsafeFixes,omitempty"`
	UnsafeFixesSet  bool                        `json:"unsafeFixesSet,omitempty"`
	Fixable         []string                    `json:"fixable,omitempty"`
	FixableSet      bool                        `json:"fixableSet,omitempty"`
	Unfixable       []string                    `json:"unfixable,omitempty"`
	FormatAfterFix  bqconfig.FormatAfterFixMode `json:"formatAfterFix,omitempty"`
	Project         string                      `json:"project,omitempty"`
	Dataset         string                      `json:"dataset,omitempty"`
	SchemaDirs      []string                    `json:"schemaDirs,omitempty"`
	CacheDir        string                      `json:"cacheDir,omitempty"`
	BigQueryAPI     bool                        `json:"bigQueryAPI,omitempty"`
	BigQueryAPISet  bool                        `json:"bigQueryAPISet,omitempty"`
	FetchTimeout    time.Duration               `json:"fetchTimeout,omitempty"`
}

func encodeWorkerOptions(o Options) ([]byte, error) {
	return json.Marshal(workerSessionOptions{
		Profile:         o.Profile,
		Version:         o.Version,
		ConfigPath:      o.ConfigPath,
		FailOn:          o.FailOn,
		FailOnSet:       o.FailOnSet,
		ResolveOverride: o.ResolveOverride,
		Select:          o.Select,
		SelectSet:       o.SelectSet,
		ExtendSelect:    o.ExtendSelect,
		Ignore:          o.Ignore,
		ExtendIgnore:    o.ExtendIgnore,
		Fix:             o.Fix,
		FixOnly:         o.FixOnly,
		UnsafeFixes:     o.UnsafeFixes,
		UnsafeFixesSet:  o.UnsafeFixesSet,
		Fixable:         o.Fixable,
		FixableSet:      o.FixableSet,
		Unfixable:       o.Unfixable,
		FormatAfterFix:  o.FormatAfterFix,
		Project:         o.Project,
		Dataset:         o.Dataset,
		SchemaDirs:      o.SchemaDirs,
		CacheDir:        o.CacheDir,
		BigQueryAPI:     o.BigQueryAPI,
		BigQueryAPISet:  o.BigQueryAPISet,
		FetchTimeout:    o.FetchTimeout,
	})
}

func decodeWorkerOptions(profile Profile, version string, raw []byte) (Options, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) > 0 && trimmed[0] == '[' {
		var args []string
		if err := json.Unmarshal(trimmed, &args); err != nil {
			return Options{}, fmt.Errorf("decode arguments: %w", err)
		}

		opts, code := ParseArgs(profile, version, args, io.Discard, io.Discard)
		if code >= 0 {
			return Options{}, errors.New("arguments did not parse")
		}

		return opts, nil
	}

	var w workerSessionOptions
	if err := json.Unmarshal(trimmed, &w); err != nil {
		return Options{}, fmt.Errorf("decode worker options: %w", err)
	}

	ver := w.Version
	if ver == "" {
		ver = version
	}

	return Options{
		Profile:         w.Profile,
		Version:         ver,
		ConfigPath:      w.ConfigPath,
		FailOn:          w.FailOn,
		FailOnSet:       w.FailOnSet,
		ResolveOverride: w.ResolveOverride,
		Select:          w.Select,
		SelectSet:       w.SelectSet,
		ExtendSelect:    w.ExtendSelect,
		Ignore:          w.Ignore,
		ExtendIgnore:    w.ExtendIgnore,
		Fix:             w.Fix,
		FixOnly:         w.FixOnly,
		UnsafeFixes:     w.UnsafeFixes,
		UnsafeFixesSet:  w.UnsafeFixesSet,
		Fixable:         w.Fixable,
		FixableSet:      w.FixableSet,
		Unfixable:       w.Unfixable,
		FormatAfterFix:  w.FormatAfterFix,
		Project:         w.Project,
		Dataset:         w.Dataset,
		SchemaDirs:      w.SchemaDirs,
		CacheDir:        w.CacheDir,
		BigQueryAPI:     w.BigQueryAPI,
		BigQueryAPISet:  w.BigQueryAPISet,
		FetchTimeout:    w.FetchTimeout,
	}, nil
}

// ServeWorker runs a lint worker for profile: it rebuilds the parent's
// session from envWorkerArgs and answers check requests from stdin until it
// closes. Warnings the session would print are dropped; the parent prints
// its own.
func ServeWorker(profile Profile, version string, stdin io.Reader, stdout, stderr io.Writer) int {
	opts, err := decodeWorkerOptions(profile, version, []byte(os.Getenv(envWorkerArgs)))
	if err != nil {
		fmt.Fprintf(stderr, "%s worker: %v\n", profile.ProgName(), err)

		return 2
	}

	sess, err := newSession(normalizeOptions(opts), io.Discard)
	if err != nil {
		fmt.Fprintf(stderr, "%s worker: %v\n", profile.ProgName(), err)

		return 2
	}
	defer sess.closeLintCaches()
	defer sess.closeStores()

	if err := workerpool.Serve(stdin, stdout, sess.handleCheckRequest); err != nil {
		fmt.Fprintf(stderr, "%s worker: %v\n", profile.ProgName(), err)

		return 1
	}

	return 0
}

// handleCheckRequest lints or fixes one file, resolving its configuration
// the way prepareChunkFile does. Worker processes run it with a background
// context; the pool's local slot runs handleCheckRequestContext with the
// caller's context.
func (s *session) handleCheckRequest(req []byte) []byte {
	return s.handleCheckRequestContext(context.Background(), req)
}

func (s *session) handleCheckRequestContext(ctx context.Context, req []byte) []byte {
	var (
		r    checkRequest
		resp checkResponse
	)

	if err := json.Unmarshal(req, &r); err != nil {
		resp.Err = "decode worker request: " + err.Error()
	} else {
		resp = s.checkLocally(ctx, r)
	}

	b, err := json.Marshal(resp)
	if err != nil {
		b, _ = json.Marshal(checkResponse{Err: "encode worker response: " + err.Error()})
	}

	return b
}

func (s *session) checkLocally(ctx context.Context, r checkRequest) checkResponse {
	loaded, err := s.loader.ConfigFor(r.Path, false)
	if err != nil {
		return checkResponse{Err: err.Error()}
	}

	// The parent marks the files it lints against a catalog store; the
	// others include resolve = "auto" with nothing to resolve against.
	// Making the same store decision here keeps both sides' check options
	// identical.
	resolveMode := s.effectiveResolveMode(loaded)
	if r.ResolveMode != "" {
		resolveMode = r.ResolveMode
	}

	if r.ExtractRefs {
		return s.extractRefsLocally(ctx, r, loaded, resolveMode)
	}

	if r.Prefetched {
		if resolveMode == bqconfig.ResolveModeFalse {
			resolveMode = bqconfig.ResolveModeTrue
		}

		return s.resolvePrefetchedLocally(ctx, r, loaded, resolveMode)
	}

	store, lspOpts, err := s.resolveStoreForConfig(loaded, resolveMode)
	if err != nil {
		return checkResponse{Err: err.Error()}
	}

	switch {
	case store != nil && !r.Resolve:
		return checkResponse{Err: "worker opened a catalog store for a file the parent lints without one"}
	case store == nil && r.Resolve:
		return checkResponse{Err: "worker opened no catalog store for a file the parent resolves"}
	case store != nil:
		return s.resolveLocally(ctx, r, loaded, resolveMode, store, lspOpts)
	}

	if r.Fix {
		res, fixErr := s.linter.Fix(ctx, r.Source, s.fixOptions(r.Path, loaded, resolveMode, nil))
		if fixErr != nil {
			return checkResponse{Err: fixErr.Error()}
		}

		return checkResponse{Fix: res, TableRefs: res.TableRefs, ModelRefs: res.ModelRefs, RoutineRefs: res.RoutineRefs}
	}

	res, err := s.linter.CheckWithMeta(ctx, r.Source, s.buildCheckOptions(r.Path, loaded, resolveMode, nil))
	if err != nil {
		return checkResponse{Err: err.Error()}
	}

	return checkResponse{Diagnostics: res.Diagnostics}
}

// resolveLocally runs, for one file, the steps the serial --resolve path
// runs: parse, prewarm, analyze, then check or fix.
func (s *session) resolveLocally(
	ctx context.Context,
	r checkRequest,
	loaded *bqconfig.LoadedConfig,
	resolveMode bqconfig.ResolveMode,
	store *catalog.Store,
	lspOpts *bqconfig.LSPOptions,
) checkResponse {
	parsed, err := s.linter.ParseInput(ctx, r.Source, s.buildCheckOptions(r.Path, loaded, resolveMode, store))
	if err != nil {
		return checkResponse{Err: err.Error()}
	}

	prewarmBatch(ctx, []*prewarmTarget{newPrewarmTarget(parsed, store, lspOpts)}, s.opts.FetchTimeout)
	defProj := store.DefaultProject()
	defDS := store.DefaultDataset()
	refs := parsed.TableRefs(defProj, defDS)
	modelRefs := parsed.ModelRefs(defProj, defDS)
	routineRefs := parsed.RoutineRefs(defProj, defDS)

	prepared, err := s.linter.AnalyzeParsed(ctx, parsed, store)
	if err != nil {
		return checkResponse{Err: err.Error()}
	}

	if r.Fix {
		res, fixErr := s.linter.FixPrepared(ctx, prepared, s.fixOptions(r.Path, loaded, resolveMode, store))
		if fixErr != nil {
			return checkResponse{Err: fixErr.Error()}
		}

		return checkResponse{Fix: res, TableRefs: res.TableRefs, ModelRefs: res.ModelRefs, RoutineRefs: res.RoutineRefs}
	}

	diags, err := s.linter.CheckPrepared(ctx, prepared)
	if err != nil {
		return checkResponse{Err: err.Error()}
	}

	return checkResponse{Diagnostics: diags, TableRefs: refs, ModelRefs: modelRefs, RoutineRefs: routineRefs}
}

func (s *session) extractRefsLocally(
	ctx context.Context,
	r checkRequest,
	loaded *bqconfig.LoadedConfig,
	resolveMode bqconfig.ResolveMode,
) checkResponse {
	lspOpts := cloneLSPOptions(loaded)
	applyCLILSPOverrides(lspOpts, s.opts)

	parsed, err := s.linter.ParseInput(ctx, r.Source, s.buildCheckOptions(r.Path, loaded, resolveMode, nil))
	if err != nil {
		return checkResponse{Err: err.Error()}
	}

	return checkResponse{
		TableRefs:   parsed.TableRefs(lspOpts.DefaultProject, lspOpts.DefaultDataset),
		ModelRefs:   parsed.ModelRefs(lspOpts.DefaultProject, lspOpts.DefaultDataset),
		RoutineRefs: parsed.RoutineRefs(lspOpts.DefaultProject, lspOpts.DefaultDataset),
	}
}

func (s *session) resolvePrefetchedLocally(
	ctx context.Context,
	r checkRequest,
	loaded *bqconfig.LoadedConfig,
	resolveMode bqconfig.ResolveMode,
) checkResponse {
	lspOpts := cloneLSPOptions(loaded)
	applyCLILSPOverrides(lspOpts, s.opts)

	offlineOpts := lspOpts.Clone()
	offlineOpts.BigQueryAPIEnabled = false
	offlineOpts.CacheDir = ""

	// Create a fresh per-request offline store so prefetched metadata from one
	// file can never contaminate MatchWildcardTable or SuggestTableName on
	// subsequent files handled by the same worker subprocess.
	store, err := catalog.NewStore(offlineOpts)
	if err != nil {
		return checkResponse{Err: fmt.Sprintf("open catalog store: %v", err)}
	}
	defer func() {
		_ = store.Close()
	}()

	for _, tm := range r.PrefetchedTables {
		store.PutTable(tm)
	}

	for _, mm := range r.PrefetchedModels {
		store.PutModel(mm)
	}

	for _, rm := range r.PrefetchedRoutines {
		store.PutRoutine(rm)
	}

	if len(r.NotFoundRoutines) > 0 {
		if marker, ok := any(store).(interface{ MarkRoutineNotFound(catalog.TableRef) }); ok {
			for _, ref := range r.NotFoundRoutines {
				marker.MarkRoutineNotFound(ref)
			}
		}
	}

	return s.resolveLocally(ctx, r, loaded, resolveMode, store, offlineOpts)
}

// callPool runs r on whichever parser frees first, this process's or a
// worker's. It reports false when there is no pool or the pool could not
// run the request; the caller then does the work here.
func (s *session) callPool(ctx context.Context, r checkRequest) (checkResponse, bool) {
	if s.pool == nil {
		return checkResponse{}, false
	}

	req, err := json.Marshal(r)
	if err != nil {
		return checkResponse{}, false
	}

	if r.Prefetched && len(req) > maxPrefetchPayloadBytes {
		return checkResponse{}, false
	}

	b, err := s.pool.Call(ctx, req)
	if err != nil {
		return checkResponse{}, false
	}

	var resp checkResponse
	if json.Unmarshal(b, &resp) != nil {
		return checkResponse{}, false
	}

	return resp, true
}

func (s *session) tryAcquireLocal(ctx context.Context) bool {
	if s.localSem == nil || ctx.Err() != nil {
		return false
	}

	select {
	case s.localSem <- struct{}{}:
		return true
	default:
		return false
	}
}

func (s *session) releaseLocal() {
	if s.localSem != nil {
		<-s.localSem
	}
}

// checkFile lints src on whichever parser frees first, this process's or a
// worker's. Without a pool, or when the pool cannot run the request, it
// lints here with checkOpts.
func (s *session) checkFile(ctx context.Context, path, src string, checkOpts linter.CheckOptions) ([]linter.Diagnostic, error) {
	if s.tryAcquireLocal(ctx) {
		defer s.releaseLocal()

		res, err := s.linter.CheckWithMeta(ctx, src, checkOpts)
		if err != nil {
			return nil, err
		}

		return res.Diagnostics, nil
	}

	if resp, ok := s.callPool(ctx, checkRequest{Path: path, Source: src}); ok {
		if resp.Err != "" {
			return nil, errors.New(resp.Err)
		}

		return resp.Diagnostics, nil
	}

	res, err := s.linter.CheckWithMeta(ctx, src, checkOpts)
	if err != nil {
		return nil, err
	}

	return res.Diagnostics, nil
}

// fixFile runs linter.Fix on src on whichever parser frees first, this
// process's or a worker's, for a file linted without a catalog store.
// Without a pool, or when the pool cannot run the request, it fixes here
// with fixOpts.
func (s *session) fixFile(ctx context.Context, path, src string, fixOpts linter.FixOptions) (*linter.FixResult, error) {
	if s.tryAcquireLocal(ctx) {
		defer s.releaseLocal()

		return s.linter.Fix(ctx, src, fixOpts)
	}

	if resp, ok := s.callPool(ctx, checkRequest{Path: path, Source: src, Fix: true}); ok {
		if resp.Err != "" {
			return nil, errors.New(resp.Err)
		}

		if resp.Fix != nil {
			resp.Fix.TableRefs = resp.TableRefs
			resp.Fix.ModelRefs = resp.ModelRefs
			resp.Fix.RoutineRefs = resp.RoutineRefs

			return resp.Fix, nil
		}
	}

	return s.linter.Fix(ctx, src, fixOpts)
}

// resolveFile checks or fixes src against its catalog store on whichever
// parser frees first. Without a pool, or when the pool cannot run the
// request, it runs the same steps here on this process's store.
func (s *session) resolveFile(ctx context.Context, path, src string, fix bool) checkResponse {
	r := checkRequest{Path: path, Source: src, Fix: fix, Resolve: true}
	if s.tryAcquireLocal(ctx) {
		defer s.releaseLocal()

		return s.checkLocally(ctx, r)
	}

	if resp, ok := s.callPool(ctx, r); ok {
		return resp
	}

	return s.checkLocally(ctx, r)
}

// resolveFixFile fixes src against its catalog store through resolveFile.
func (s *session) resolveFixFile(ctx context.Context, path, src string) (*linter.FixResult, error) {
	resp := s.resolveFile(ctx, path, src, true)
	if resp.Err != "" {
		return nil, errors.New(resp.Err)
	}

	if resp.Fix == nil {
		return nil, errors.New("worker returned no fix result")
	}

	resp.Fix.TableRefs = resp.TableRefs
	resp.Fix.ModelRefs = resp.ModelRefs
	resp.Fix.RoutineRefs = resp.RoutineRefs

	return resp.Fix, nil
}

// poolResolves reports whether files linted against a store opened with
// lspOpts go to the pool. A worker opens its own store from the same
// schema_dirs and disk cache, and that store answers each lookup as the
// parent's does only while nothing reaches BigQuery. With the API enabled,
// the parent's store is where fetches are shared and awaited, so those
// files stay here; so do files of a caller that injects store options,
// which workers cannot rebuild.
func (s *session) poolResolves(lspOpts *bqconfig.LSPOptions) bool {
	return s.pool != nil && lspOpts != nil && !lspOpts.BigQueryAPIEnabled && len(s.opts.StoreOptions) == 0 && s.opts.OnStoreCreate == nil
}

// poolPrefetchResolves reports whether API-enabled --resolve files use the
// worker pool via two-phase parent prefetching: workers extract refs in
// parallel, the parent fetches and deduplicates tables/models once via its
// shared BigQuery store, and workers analyze/check/fix with the prefetched
// metadata seeded into an offline store.
func (s *session) poolPrefetchResolves(lspOpts *bqconfig.LSPOptions) bool {
	return s.pool != nil && lspOpts != nil && lspOpts.BigQueryAPIEnabled
}

func (s *session) extractRefsFile(ctx context.Context, path, src string, resolveMode bqconfig.ResolveMode) (checkResponse, bool) {
	r := checkRequest{
		Path:        path,
		Source:      src,
		Resolve:     true,
		ResolveMode: resolveMode,
		ExtractRefs: true,
	}
	if s.tryAcquireLocal(ctx) {
		defer s.releaseLocal()

		return s.checkLocally(ctx, r), true
	}

	return s.callPool(ctx, r)
}

func (s *session) resolvePrefetchedFile(
	ctx context.Context,
	path, src string,
	resolveMode bqconfig.ResolveMode,
	fix bool,
	tables []*catalog.TableMeta,
	models []*catalog.ModelMeta,
	routines []*catalog.RoutineMeta,
	notFoundRoutines []catalog.TableRef,
) (checkResponse, bool) {
	return s.callPool(ctx, checkRequest{
		Path:               path,
		Source:             src,
		Fix:                fix,
		Resolve:            true,
		ResolveMode:        resolveMode,
		Prefetched:         true,
		PrefetchedTables:   tables,
		PrefetchedModels:   models,
		PrefetchedRoutines: routines,
		NotFoundRoutines:   notFoundRoutines,
	})
}

func collectPrefetchedMeta(
	store *catalog.Store,
	tableRefs []catalog.TableRef,
	modelRefs []catalog.TableRef,
	routineRefs []catalog.TableRef,
) ([]*catalog.TableMeta, []*catalog.ModelMeta, []*catalog.RoutineMeta, []catalog.TableRef) {
	if store == nil {
		return nil, nil, nil, nil
	}

	var (
		tables []*catalog.TableMeta
		models []*catalog.ModelMeta
	)

	seenTables := make(map[string]struct{}, len(tableRefs))
	for _, ref := range tableRefs {
		var (
			meta *catalog.TableMeta
			ok   bool
		)

		if prefix, isWild := strings.CutSuffix(ref.Table, "*"); isWild {
			meta, ok = store.MatchWildcardTable(ref.Project, ref.Dataset, prefix)
		} else {
			meta, ok = store.GetTable(ref)
		}

		if !ok || meta == nil {
			continue
		}

		key := meta.Ref.NormalizedKey()
		if _, dup := seenTables[key]; dup {
			continue
		}

		seenTables[key] = struct{}{}
		tables = append(tables, meta)
	}

	seenModels := make(map[string]struct{}, len(modelRefs))
	for _, ref := range modelRefs {
		meta, ok := store.GetModel(ref)
		if !ok || meta == nil {
			continue
		}

		key := meta.Ref.NormalizedKey()
		if _, dup := seenModels[key]; dup {
			continue
		}

		seenModels[key] = struct{}{}
		models = append(models, meta)
	}

	routines, notFoundRoutines := collectPrefetchedRoutines(store, routineRefs)

	return tables, models, routines, notFoundRoutines
}

func collectPrefetchedRoutines(
	store *catalog.Store,
	routineRefs []catalog.TableRef,
) ([]*catalog.RoutineMeta, []catalog.TableRef) {
	var (
		routines         []*catalog.RoutineMeta
		notFoundRoutines []catalog.TableRef
	)

	seenRoutines := make(map[string]struct{}, len(routineRefs))
	seenNotFound := make(map[string]struct{})
	for _, ref := range routineRefs {
		if meta, ok := store.GetRoutine(ref); ok && meta != nil {
			key := meta.Ref.NormalizedKey()
			if _, dup := seenRoutines[key]; !dup {
				seenRoutines[key] = struct{}{}
				routines = append(routines, meta)
			}

			continue
		}

		if store.IsRoutineNotFound(ref) {
			key := ref.NormalizedKey()
			if _, dup := seenNotFound[key]; !dup {
				seenNotFound[key] = struct{}{}
				notFoundRoutines = append(notFoundRoutines, ref)
			}
		}
	}

	return routines, notFoundRoutines
}

// startPool creates the pool for a run over paths when more than one parser is
// wanted. Only flag/session options (never positional Paths) are serialized
// into envWorkerArgs, so both CLI Run and programmatic Execute work at any
// file count without hitting MAX_ARG_STRLEN (E2BIG).
func (s *session) startPool() {
	o := s.opts
	if len(o.Paths) == 0 || o.AddNoqa {
		return
	}

	n := workerpool.Size(o.Workers, maxAutoParsers, runtime.GOMAXPROCS(0))
	if n < 2 {
		return
	}

	encoded, err := encodeWorkerOptions(o)
	if err != nil {
		return
	}

	s.localSem = make(chan struct{}, 1)
	s.pool = workerpool.New(WorkerRole, n-1).
		WithEnv(envWorkerArgs + "=" + string(encoded))
}

func (s *session) closePool() {
	if s.pool != nil {
		workersStarted.Store(int64(s.pool.Started()))
		s.pool.Close()
	}
}

// workersStarted records how many worker processes the last run started, so
// tests can tell a parallel run from one that linted everything here.
var workersStarted atomic.Int64
