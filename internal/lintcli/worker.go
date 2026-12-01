package lintcli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"sync/atomic"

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
	Resolve bool `json:"resolve,omitempty"`
}

type checkResponse struct {
	Diagnostics []linter.Diagnostic `json:"diagnostics,omitempty"`
	Fix         *linter.FixResult   `json:"fix,omitempty"`
	// TableRefs and ModelRefs carry FixResult.{TableRefs,ModelRefs}, which
	// FixResult's own JSON encoding leaves out, or, for a resolved check, the
	// tables and ML models the file reads, which the parent's lint cache digests.
	TableRefs []catalog.TableRef `json:"tableRefs,omitempty"`
	ModelRefs []catalog.TableRef `json:"modelRefs,omitempty"`
	Err       string             `json:"err,omitempty"`
}

// ServeWorker runs a lint worker for profile: it rebuilds the parent's
// session from envWorkerArgs and answers check requests from stdin until it
// closes. Warnings the session would print are dropped; the parent prints
// its own.
func ServeWorker(profile Profile, version string, stdin io.Reader, stdout, stderr io.Writer) int {
	var args []string
	if err := json.Unmarshal([]byte(os.Getenv(envWorkerArgs)), &args); err != nil {
		fmt.Fprintf(stderr, "%s worker: decode arguments: %v\n", profile.ProgName(), err)

		return 2
	}

	opts, code := ParseArgs(profile, version, args, io.Discard, io.Discard)
	if code >= 0 {
		fmt.Fprintf(stderr, "%s worker: arguments did not parse\n", profile.ProgName())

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
// the way prepareChunkFile does. Worker processes and the pool's local slot
// both run it.
func (s *session) handleCheckRequest(req []byte) []byte {
	var (
		r    checkRequest
		resp checkResponse
	)

	if err := json.Unmarshal(req, &r); err != nil {
		resp.Err = "decode worker request: " + err.Error()
	} else {
		resp = s.checkLocally(context.Background(), r)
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

		return checkResponse{Fix: res, TableRefs: res.TableRefs, ModelRefs: res.ModelRefs}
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

	prepared, err := s.linter.AnalyzeParsed(ctx, parsed, store)
	if err != nil {
		return checkResponse{Err: err.Error()}
	}

	if r.Fix {
		res, fixErr := s.linter.FixPrepared(ctx, prepared, s.fixOptions(r.Path, loaded, resolveMode, store))
		if fixErr != nil {
			return checkResponse{Err: fixErr.Error()}
		}

		return checkResponse{Fix: res, TableRefs: res.TableRefs, ModelRefs: res.ModelRefs}
	}

	diags, err := s.linter.CheckPrepared(ctx, prepared)
	if err != nil {
		return checkResponse{Err: err.Error()}
	}

	return checkResponse{Diagnostics: diags, TableRefs: refs, ModelRefs: modelRefs}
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

// checkFile lints src on whichever parser frees first, this process's or a
// worker's. Without a pool, or when the pool cannot run the request, it
// lints here with checkOpts.
func (s *session) checkFile(ctx context.Context, path, src string, checkOpts linter.CheckOptions) ([]linter.Diagnostic, error) {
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
	if resp, ok := s.callPool(ctx, checkRequest{Path: path, Source: src, Fix: true}); ok {
		if resp.Err != "" {
			return nil, errors.New(resp.Err)
		}

		if resp.Fix != nil {
			resp.Fix.TableRefs = resp.TableRefs
			resp.Fix.ModelRefs = resp.ModelRefs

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
	return s.pool != nil && lspOpts != nil && !lspOpts.BigQueryAPIEnabled && len(s.opts.StoreOptions) == 0
}

// startPool creates the pool for a run over paths, when Run supplied the
// arguments workers need and more than one parser is wanted. Files linted
// against a catalog store go to the pool only when poolResolves allows it.
func (s *session) startPool() {
	o := s.opts
	if len(o.Paths) == 0 || o.AddNoqa || len(o.workerArgs) == 0 {
		return
	}

	n := workerpool.Size(o.Workers, maxAutoParsers, runtime.GOMAXPROCS(0))
	if n < 2 {
		return
	}

	args, err := json.Marshal(o.workerArgs)
	if err != nil {
		return
	}

	s.pool = workerpool.NewWithLocal(WorkerRole, n-1, s.handleCheckRequest).
		WithEnv(envWorkerArgs + "=" + string(args))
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
