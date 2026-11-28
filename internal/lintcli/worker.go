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
}

type checkResponse struct {
	Diagnostics []linter.Diagnostic `json:"diagnostics,omitempty"`
	Fix         *linter.FixResult   `json:"fix,omitempty"`
	// TableRefs carries FixResult.TableRefs, which FixResult's own JSON
	// encoding leaves out.
	TableRefs []catalog.TableRef `json:"tableRefs,omitempty"`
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

// handleCheckRequest lints one file without --resolve, resolving its
// configuration the way prepareChunkFile does. Worker processes and the
// pool's local slot both run it.
func (s *session) handleCheckRequest(req []byte) []byte {
	var (
		r    checkRequest
		resp checkResponse
	)

	if err := json.Unmarshal(req, &r); err != nil {
		resp.Err = "decode worker request: " + err.Error()
	} else {
		resp = s.checkLocally(r)
	}

	b, err := json.Marshal(resp)
	if err != nil {
		b, _ = json.Marshal(checkResponse{Err: "encode worker response: " + err.Error()})
	}

	return b
}

func (s *session) checkLocally(r checkRequest) checkResponse {
	loaded, err := s.loader.ConfigFor(r.Path, false)
	if err != nil {
		return checkResponse{Err: err.Error()}
	}

	// The parent sends only files it lints without a catalog store, which
	// includes resolve = "auto" with nothing to resolve against. Making the
	// same store decision here keeps both sides' check options identical.
	resolveMode := s.effectiveResolveMode(loaded)

	store, _, err := s.resolveStoreForConfig(loaded, resolveMode)
	if err != nil {
		return checkResponse{Err: err.Error()}
	}

	if store != nil {
		return checkResponse{Err: "worker cannot lint with a catalog store"}
	}

	if r.Fix {
		res, fixErr := s.linter.Fix(context.Background(), r.Source, s.fixOptions(r.Path, loaded, resolveMode, nil))
		if fixErr != nil {
			return checkResponse{Err: fixErr.Error()}
		}

		return checkResponse{Fix: res, TableRefs: res.TableRefs}
	}

	res, err := s.linter.CheckWithMeta(context.Background(), r.Source, s.buildCheckOptions(r.Path, loaded, resolveMode, nil))
	if err != nil {
		return checkResponse{Err: err.Error()}
	}

	return checkResponse{Diagnostics: res.Diagnostics}
}

// checkFile lints src on whichever parser frees first, this process's or a
// worker's. Without a pool, or when the pool cannot run the request, it
// lints here with checkOpts.
func (s *session) checkFile(ctx context.Context, path, src string, checkOpts linter.CheckOptions) ([]linter.Diagnostic, error) {
	if s.pool != nil {
		if req, err := json.Marshal(checkRequest{Path: path, Source: src}); err == nil {
			if b, callErr := s.pool.Call(ctx, req); callErr == nil {
				var resp checkResponse
				if json.Unmarshal(b, &resp) == nil {
					if resp.Err != "" {
						return nil, errors.New(resp.Err)
					}

					return resp.Diagnostics, nil
				}
			}
		}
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
	if s.pool != nil {
		if req, err := json.Marshal(checkRequest{Path: path, Source: src, Fix: true}); err == nil {
			if b, callErr := s.pool.Call(ctx, req); callErr == nil {
				var resp checkResponse
				if json.Unmarshal(b, &resp) == nil {
					if resp.Err != "" {
						return nil, errors.New(resp.Err)
					}

					if resp.Fix != nil {
						resp.Fix.TableRefs = resp.TableRefs

						return resp.Fix, nil
					}
				}
			}
		}
	}

	return s.linter.Fix(ctx, src, fixOpts)
}

// startPool creates the pool for a run over paths, when Run supplied the
// arguments workers need and more than one parser is wanted. Files that need
// a catalog store, for --resolve, still lint and fix here: the pool only
// takes files linted without one.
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
