// Package wasm serializes access to go-googlesql's shared WASM runtime and
// provides canonical ParserOptions, AnalyzerOptions, and GC finalizer nudges.
package wasm

import (
	"errors"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang"
	"github.com/paulourio/bqlang/catalog"
)

// DefaultGCOpsInterval is the number of WASM operations between non-blocking
// Go runtime.GC() nudges so finalizers reclaim C++ arenas before linear
// WASM memory grows.
const DefaultGCOpsInterval = 64

// ErrTooManyLanguageOptions is returned when more than one LanguageOptions
// override is passed to NewParserOptions or NewAnalyzerOptions.
var ErrTooManyLanguageOptions = errors.New("at most one LanguageOptions override is allowed")

var (
	mu        sync.Mutex
	ops       atomic.Uint64
	gcPending atomic.Bool
)

// Init initializes the underlying go-googlesql WASM runtime.
// Calling Init multiple times is safe and idempotent.
func Init() error {
	if err := bqlang.Init(); err != nil {
		return fmt.Errorf("wasm.Init: %w", err)
	}

	return nil
}

// WithLock executes fn while holding the process-wide WASM mutex.
// WithLock is non-reentrant: fn must not call WithLock, WithLockResult,
// WithLockErr, NewParserOptions, or NewAnalyzerOptions.
func WithLock(fn func()) {
	if fn == nil {
		return
	}

	mu.Lock()
	defer mu.Unlock()

	fn()
}

// WithLockResult executes fn while holding the process-wide WASM mutex and
// returns its result. WithLockResult is non-reentrant.
func WithLockResult[T any](fn func() T) T {
	if fn == nil {
		var zero T

		return zero
	}

	mu.Lock()
	defer mu.Unlock()

	return fn()
}

// WithLockErr executes fn while holding the process-wide WASM mutex and
// returns its result and error. WithLockErr is non-reentrant.
func WithLockErr[T any](fn func() (T, error)) (T, error) {
	if fn == nil {
		var zero T

		return zero, nil
	}

	mu.Lock()
	defer mu.Unlock()

	return fn()
}

// MaybeNudgeGC triggers a non-blocking Go GC cycle every DefaultGCOpsInterval
// calls so go-googlesql finalizers reclaim C++ AST and ResolvedAST arenas.
// Callers should invoke MaybeNudgeGC outside WithLock.
func MaybeNudgeGC() {
	if ops.Add(1)%DefaultGCOpsInterval != 0 {
		return
	}

	if !gcPending.CompareAndSwap(false, true) {
		return
	}

	go func() {
		defer gcPending.Store(false)
		runtime.GC()
	}()
}

// NewParserOptions constructs a *googlesql.ParserOptions configured with
// catalog.DefaultLSPLanguageOptions (or the optional single override in langOpts).
// ParserOptions.SetLanguageOptions consumes the passed LanguageOptions handle,
// so callers must not reuse the same pointer across option constructors.
// Acquires the WASM lock internally; must not be called from inside WithLock.
func NewParserOptions(langOpts ...*googlesql.LanguageOptions) (*googlesql.ParserOptions, error) {
	if len(langOpts) > 1 {
		return nil, fmt.Errorf("wasm.NewParserOptions: %w", ErrTooManyLanguageOptions)
	}

	var override *googlesql.LanguageOptions
	if len(langOpts) == 1 {
		override = langOpts[0]
	}

	if err := Init(); err != nil {
		return nil, err
	}

	return WithLockErr(func() (*googlesql.ParserOptions, error) {
		lang := override
		if lang == nil {
			lang = catalog.DefaultLSPLanguageOptions()
		}

		po, err := googlesql.NewParserOptions()
		if err != nil {
			return nil, fmt.Errorf("wasm.NewParserOptions: %w", err)
		}

		if setErr := po.SetLanguageOptions(lang); setErr != nil {
			return nil, fmt.Errorf("wasm.NewParserOptions set language options: %w", setErr)
		}

		return po, nil
	})
}

type analyzerBundle struct {
	opts *googlesql.AnalyzerOptions
	tf   *googlesql.TypeFactory
}

// NewAnalyzerOptions constructs canonical *googlesql.AnalyzerOptions and its
// backing *googlesql.TypeFactory configured with catalog.DefaultLSPLanguageOptions
// (or the optional single override in langOpts), parse-location recording,
// named undeclared parameters, multi-line caret errors, and BigQuery @@system
// variables. Callers must retain the returned *googlesql.TypeFactory alongside
// AnalyzerOptions for the lifetime of the registered system-variable types.
// Acquires the WASM lock internally; must not be called from inside WithLock.
func NewAnalyzerOptions(langOpts ...*googlesql.LanguageOptions) (*googlesql.AnalyzerOptions, *googlesql.TypeFactory, error) {
	if len(langOpts) > 1 {
		return nil, nil, fmt.Errorf("wasm.NewAnalyzerOptions: %w", ErrTooManyLanguageOptions)
	}

	var override *googlesql.LanguageOptions
	if len(langOpts) == 1 {
		override = langOpts[0]
	}

	if err := Init(); err != nil {
		return nil, nil, err
	}

	bundle, err := WithLockErr(func() (analyzerBundle, error) {
		tf, tfErr := googlesql.NewTypeFactory()
		if tfErr != nil {
			return analyzerBundle{}, fmt.Errorf("wasm.NewAnalyzerOptions type factory: %w", tfErr)
		}

		lang := override
		if lang == nil {
			lang = catalog.DefaultLSPLanguageOptions()
		}

		ao, aoErr := googlesql.NewAnalyzerOptions(lang)
		if aoErr != nil {
			return analyzerBundle{}, fmt.Errorf("wasm.NewAnalyzerOptions: %w", aoErr)
		}

		if cfgErr := configureAnalyzerOptions(ao, tf); cfgErr != nil {
			return analyzerBundle{}, cfgErr
		}

		return analyzerBundle{opts: ao, tf: tf}, nil
	})
	if err != nil {
		return nil, nil, err
	}

	return bundle.opts, bundle.tf, nil
}

func configureAnalyzerOptions(ao *googlesql.AnalyzerOptions, tf *googlesql.TypeFactory) error {
	if err := ao.SetRecordParseLocations(true); err != nil {
		return fmt.Errorf("wasm.NewAnalyzerOptions record parse locations: %w", err)
	}

	if err := ao.SetCreateNewColumnForEachProjectedOutput(true); err != nil {
		return fmt.Errorf("wasm.NewAnalyzerOptions create new column: %w", err)
	}

	if err := ao.SetErrorMessageMode(googlesql.ErrorMessageModeErrorMessageMultiLineWithCaret); err != nil {
		return fmt.Errorf("wasm.NewAnalyzerOptions error message mode: %w", err)
	}

	if err := ao.SetAllowUndeclaredParameters(true); err != nil {
		return fmt.Errorf("wasm.NewAnalyzerOptions undeclared parameters: %w", err)
	}

	if err := ao.SetParameterMode(googlesql.ParameterModeParameterNamed); err != nil {
		return fmt.Errorf("wasm.NewAnalyzerOptions parameter mode: %w", err)
	}

	if err := catalog.RegisterBigQuerySystemVariables(ao, tf); err != nil {
		return fmt.Errorf("wasm.NewAnalyzerOptions system variables: %w", err)
	}

	return nil
}
