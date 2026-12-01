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
// The options keep a copy of the LanguageOptions and carry no arena, so a
// long-lived ParserOptions does not retain the trees it parsed.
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
			lang = bqlang.DefaultLanguageOptions()
		}

		// Arena-free, so parses do not accumulate in a shared arena that
		// lives as long as these options; see bqlang.NewArenaFreeParserOptions.
		po, err := bqlang.NewArenaFreeParserOptions(lang)
		if err != nil {
			return nil, fmt.Errorf("wasm.NewParserOptions: %w", err)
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
			lang = bqlang.DefaultLanguageOptions()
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

	if err := RegisterBigQuerySystemVariables(ao, tf); err != nil {
		return fmt.Errorf("wasm.NewAnalyzerOptions system variables: %w", err)
	}

	return nil
}

// RegisterBigQuerySystemVariables registers BigQuery @@system variables on opts.
func RegisterBigQuerySystemVariables(opts *googlesql.AnalyzerOptions, tf *googlesql.TypeFactory) error {
	if opts == nil {
		return errors.New("RegisterBigQuerySystemVariables: nil AnalyzerOptions")
	}

	if tf == nil {
		var err error
		tf, err = googlesql.NewTypeFactory()
		if err != nil {
			return fmt.Errorf("RegisterBigQuerySystemVariables: %w", err)
		}
	}

	strType, err := tf.GetString()
	if err != nil {
		return fmt.Errorf("RegisterBigQuerySystemVariables string type: %w", err)
	}

	int64Type, err := tf.GetInt64()
	if err != nil {
		return fmt.Errorf("RegisterBigQuerySystemVariables int64 type: %w", err)
	}

	tsType, err := tf.GetTimestamp()
	if err != nil {
		return fmt.Errorf("RegisterBigQuerySystemVariables timestamp type: %w", err)
	}

	vars := []struct {
		path []string
		typ  googlesql.Googlesql_TypeNode
	}{
		{[]string{"project_id"}, strType},
		{[]string{"dataset_id"}, strType},
		{[]string{"time_zone"}, strType},
		{[]string{"max_bytes_billed"}, int64Type},
		{[]string{"query_label"}, strType},
		{[]string{"row_count"}, int64Type},
		{[]string{"script", "creation_time"}, tsType},
		{[]string{"script", "bytes_billed"}, int64Type},
		{[]string{"script", "bytes_processed"}, int64Type},
		{[]string{"script", "bytes_scanned"}, int64Type},
		{[]string{"script", "job_id"}, strType},
		{[]string{"script", "label"}, strType},
		{[]string{"script", "statement_text"}, strType},
		{[]string{"error", "message"}, strType},
		{[]string{"error", "stack_trace"}, strType},
		{[]string{"error", "statement_text"}, strType},
		{[]string{"error", "formatted_stack_trace"}, strType},
	}

	for _, v := range vars {
		if err := opts.AddSystemVariable(v.path, v.typ); err != nil {
			return fmt.Errorf("RegisterBigQuerySystemVariables %v: %w", v.path, err)
		}
	}

	return nil
}
