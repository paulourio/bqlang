// Package wasm serializes access to go-googlesql's shared WASM runtime and
// provides canonical ParserOptions, AnalyzerOptions, locked parse helpers, and
// synchronous GC/finalizer reclamation so C++ arenas stay within the initial
// linear memory reserve.
package wasm

import (
	"errors"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/goccy/go-googlesql"
)

const (
	// DefaultGCOpsInterval is the maximum number of WASM operations between
	// synchronous GC and finalizer reclamation cycles so uncollected C++ parse
	// and analysis arenas do not push WASM linear memory past its initial
	// 43.52 MiB reserve.
	DefaultGCOpsInterval = 32

	// DefaultReclaimBytes is the maximum cumulative SQL input bytes processed
	// between synchronous GC and finalizer reclamation cycles. Because C++
	// AST/ResolvedAST arenas expand SQL text by roughly 30x-50x, reclaiming
	// every 48 KiB of SQL work caps transient uncollected C++ heap at ~2 MiB,
	// well inside the ~8.7 MiB free headroom of googlesqlwasm2go's initial
	// 43.52 MiB linear memory reservation.
	DefaultReclaimBytes = 48 << 10

	reclaimSentinelTimeout = 5 * time.Second
)

var (
	// ErrTooManyLanguageOptions is returned when more than one LanguageOptions
	// override is passed to NewParserOptions, NewAnalyzerOptions, or a locked
	// parse helper.
	ErrTooManyLanguageOptions = errors.New("at most one LanguageOptions override is allowed")

	// ErrNilParseResumeLocation is returned when a nil *googlesql.ParseResumeLocation
	// is passed to ParseNextStatementLocked or ParseNextScriptStatementLocked.
	ErrNilParseResumeLocation = errors.New("nil ParseResumeLocation")
)

var (
	mu sync.Mutex

	sharedParserOpts            *googlesql.ParserOptions
	sharedExceptionAnalyzerOpts *googlesql.AnalyzerOptions
	sharedExceptionAnalyzerTF   *googlesql.TypeFactory

	ops          atomic.Uint64
	pendingOps   atomic.Uint64
	pendingBytes atomic.Uint64
	reclaimCount atomic.Uint64
	reclaimMu    sync.Mutex

	drainFinalizersFn = drainFinalizers
)

// WithLock executes fn while holding the process-wide WASM mutex.
// WithLock is non-reentrant: fn must not call WithLock, WithLockResult,
// WithLockErr, NewParserOptions, NewAnalyzerOptions, or any *Locked helper.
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

// MaybeNudgeGC records one completed WASM operation and triggers a synchronous
// GC + finalizer drain once DefaultGCOpsInterval operations (or
// DefaultReclaimBytes via MaybeReclaim) have accumulated.
//
// Callers that know the SQL input size should prefer MaybeReclaim(len(sql)) so
// large multi-statement scripts reclaim immediately rather than waiting for
// DefaultGCOpsInterval calls.
func MaybeNudgeGC() {
	MaybeReclaim(0)
}

// MaybeReclaim records one completed WASM operation that processed workBytes
// bytes of SQL input. Once accumulated pending work reaches DefaultGCOpsInterval
// operations or DefaultReclaimBytes bytes, MaybeReclaim runs a coalesced
// synchronous Go GC cycle and waits for Go's finalizer goroutine to execute
// queued go-googlesql destructors (reclaiming C++ parse and analysis arenas
// back to WASM's dlmalloc before the next allocation can trigger base.MemoryGrow).
//
// MaybeReclaim never acquires the WASM mutex and is safe to call either outside
// WithLock (preferred for single-shot operations) or between statements inside
// a multi-statement WithLock loop, provided temporary ParserOutput/AnalyzerOutput
// references have been dropped before calling MaybeReclaim.
func MaybeReclaim(workBytes int) {
	ops.Add(1)
	curOps := pendingOps.Add(1)

	var curBytes uint64
	if workBytes > 0 {
		curBytes = pendingBytes.Add(uint64(workBytes))
	} else {
		curBytes = pendingBytes.Load()
	}

	if curOps < DefaultGCOpsInterval && curBytes < DefaultReclaimBytes {
		return
	}

	reclaimCoalesced()
}

// Reclaim runs a synchronous Go GC cycle and waits until Go's finalizer
// goroutine has drained all finalizers queued by that cycle. This forces
// unreachable *googlesql.ParserOutput, *googlesql.AnalyzerOutput, and other
// C++ wrappers to free their WASM linear-memory arenas deterministically.
//
// Reclaim never acquires the WASM mutex.
func Reclaim() {
	reclaimMu.Lock()
	defer reclaimMu.Unlock()

	pendingOps.Store(0)
	pendingBytes.Store(0)
	drainFinalizersFn()
	reclaimCount.Add(1)
}

func reclaimCoalesced() {
	reclaimMu.Lock()
	defer reclaimMu.Unlock()

	if pendingOps.Load() < DefaultGCOpsInterval && pendingBytes.Load() < DefaultReclaimBytes {
		return
	}

	pendingOps.Store(0)
	pendingBytes.Store(0)
	drainFinalizersFn()
	reclaimCount.Add(1)
}

//go:noinline
func enqueueFinalizerSentinel(done chan struct{}) {
	// Allocate 32 bytes (> Go's 16-byte tiny-allocator threshold) inside a
	// non-inlined frame so the sentinel cannot share a tiny block with live
	// allocations and leaves the caller's stack before runtime.GC runs.
	sentinel := new([32]byte)
	runtime.SetFinalizer(sentinel, func(*[32]byte) {
		close(done)
	})
}

// drainFinalizers runs GC to queue finalizers for unreachable go-googlesql
// handles, then queues a FIFO sentinel finalizer on the same runtime finalizer
// queue and waits for it to fire so all prior C++ destructors have completed.
func drainFinalizers() {
	runtime.GC()

	done := make(chan struct{})
	enqueueFinalizerSentinel(done)
	runtime.GC()

	timer := time.NewTimer(reclaimSentinelTimeout)
	defer timer.Stop()

	select {
	case <-done:
	case <-timer.C:
	}
}

func validateLangOpts(caller string, langOpts []*googlesql.LanguageOptions) error {
	if len(langOpts) > 1 {
		return fmt.Errorf("%s: %w", caller, ErrTooManyLanguageOptions)
	}

	return nil
}

func firstLangOpt(langOpts []*googlesql.LanguageOptions) *googlesql.LanguageOptions {
	if len(langOpts) == 1 {
		return langOpts[0]
	}

	return nil
}

// sharedParserOptionsLocked returns a process-wide cached arena-free
// *googlesql.ParserOptions when override is nil, or builds a fresh arena-free
// *googlesql.ParserOptions for override. Caller must hold mu.
func sharedParserOptionsLocked(override *googlesql.LanguageOptions) (*googlesql.ParserOptions, error) {
	if override != nil {
		return NewArenaFreeParserOptions(override)
	}

	if sharedParserOpts == nil {
		po, err := NewArenaFreeParserOptions(DefaultLanguageOptions())
		if err != nil {
			return nil, err
		}

		sharedParserOpts = po
	}

	return sharedParserOpts, nil
}

// ParseScriptLocked parses sql as a GoogleSQL script under the shared WASM
// mutex using arena-free default parser options (or the optional single
// LanguageOptions override), invokes fn with the *googlesql.ParserOutput while
// holding the lock, drops the output, and runs MaybeReclaim(len(sql)) outside
// the lock.
//
// ParseScriptLocked is non-reentrant: fn must not call WithLock* or *Locked
// helpers. To prevent C++ parse arenas from pinning WASM linear memory, fn
// must not retain out or any AST handles obtained from it after fn returns.
func ParseScriptLocked(
	sql string,
	fn func(*googlesql.ParserOutput) error,
	langOpts ...*googlesql.LanguageOptions,
) error {
	if err := validateLangOpts("wasm.ParseScriptLocked", langOpts); err != nil {
		return err
	}

	if err := Init(); err != nil {
		return err
	}

	err := parseScriptOnce(sql, fn, firstLangOpt(langOpts))
	MaybeReclaim(len(sql))

	return err
}

//go:noinline
func parseScriptOnce(
	sql string,
	fn func(*googlesql.ParserOutput) error,
	override *googlesql.LanguageOptions,
) error {
	_, err := WithLockErr(func() (struct{}, error) {
		po, poErr := sharedParserOptionsLocked(override)
		if poErr != nil {
			return struct{}{}, fmt.Errorf("wasm.ParseScriptLocked: %w", poErr)
		}

		out, parseErr := googlesql.ParseScript(sql, po, DefaultErrorMessageOptions())
		if parseErr != nil {
			return struct{}{}, parseErr
		}

		if fn != nil {
			return struct{}{}, fn(out)
		}

		return struct{}{}, nil
	})

	return err
}

// ParseStatementLocked parses sql as a single GoogleSQL statement under the
// shared WASM mutex using arena-free default parser options (or the optional
// single LanguageOptions override), invokes fn while holding the lock, drops
// the output, and runs MaybeReclaim(len(sql)) outside the lock.
//
// ParseStatementLocked is non-reentrant, and fn must not retain out or any
// AST handles past its return.
func ParseStatementLocked(
	sql string,
	fn func(*googlesql.ParserOutput) error,
	langOpts ...*googlesql.LanguageOptions,
) error {
	if err := validateLangOpts("wasm.ParseStatementLocked", langOpts); err != nil {
		return err
	}

	if err := Init(); err != nil {
		return err
	}

	err := parseStatementOnce(sql, fn, firstLangOpt(langOpts))
	MaybeReclaim(len(sql))

	return err
}

//go:noinline
func parseStatementOnce(
	sql string,
	fn func(*googlesql.ParserOutput) error,
	override *googlesql.LanguageOptions,
) error {
	_, err := WithLockErr(func() (struct{}, error) {
		po, poErr := sharedParserOptionsLocked(override)
		if poErr != nil {
			return struct{}{}, fmt.Errorf("wasm.ParseStatementLocked: %w", poErr)
		}

		out, parseErr := googlesql.ParseStatement(sql, po)
		if parseErr != nil {
			return struct{}{}, parseErr
		}

		if fn != nil {
			return struct{}{}, fn(out)
		}

		return struct{}{}, nil
	})

	return err
}

// ParseNextStatementLocked parses the next non-script statement from resume
// under the shared WASM mutex using arena-free default parser options (or the
// optional single LanguageOptions override), invokes fn while holding the lock,
// drops the output, and runs MaybeReclaim with the consumed byte span outside
// the lock.
//
// ParseNextStatementLocked is non-reentrant, and fn must not retain out or any
// AST handles past its return.
func ParseNextStatementLocked(
	resume *googlesql.ParseResumeLocation,
	fn func(*googlesql.ParserOutput) error,
	langOpts ...*googlesql.LanguageOptions,
) error {
	return parseNextLocked("wasm.ParseNextStatementLocked", resume, fn, langOpts, googlesql.ParseNextStatement)
}

// ParseNextScriptStatementLocked parses the next top-level script statement
// (including procedural statements such as DECLARE, IF, BEGIN, and LOOP) from
// resume under the shared WASM mutex using arena-free default parser options
// (or the optional single LanguageOptions override), invokes fn while holding
// the lock, drops the output, and runs MaybeReclaim with the consumed byte span
// outside the lock.
//
// ParseNextScriptStatementLocked is non-reentrant, and fn must not retain out
// or any AST handles past its return.
func ParseNextScriptStatementLocked(
	resume *googlesql.ParseResumeLocation,
	fn func(*googlesql.ParserOutput) error,
	langOpts ...*googlesql.LanguageOptions,
) error {
	return parseNextLocked("wasm.ParseNextScriptStatementLocked", resume, fn, langOpts, googlesql.ParseNextScriptStatement)
}

func parseNextLocked(
	caller string,
	resume *googlesql.ParseResumeLocation,
	fn func(*googlesql.ParserOutput) error,
	langOpts []*googlesql.LanguageOptions,
	parseFn func(*googlesql.ParseResumeLocation, *googlesql.ParserOptions) (*googlesql.ParserOutput, error),
) error {
	if resume == nil {
		return fmt.Errorf("%s: %w", caller, ErrNilParseResumeLocation)
	}

	if err := validateLangOpts(caller, langOpts); err != nil {
		return err
	}

	if err := Init(); err != nil {
		return err
	}

	consumed, err := parseNextOnce(caller, resume, fn, firstLangOpt(langOpts), parseFn)
	MaybeReclaim(consumed)

	return err
}

//go:noinline
func parseNextOnce(
	caller string,
	resume *googlesql.ParseResumeLocation,
	fn func(*googlesql.ParserOutput) error,
	override *googlesql.LanguageOptions,
	parseFn func(*googlesql.ParseResumeLocation, *googlesql.ParserOptions) (*googlesql.ParserOutput, error),
) (int, error) {
	return WithLockErr(func() (int, error) {
		beforePos, posErr := resume.BytePosition()
		if posErr != nil {
			return 0, fmt.Errorf("%s: %w", caller, posErr)
		}

		po, poErr := sharedParserOptionsLocked(override)
		if poErr != nil {
			return 0, fmt.Errorf("%s: %w", caller, poErr)
		}

		out, parseErr := parseFn(resume, po)

		afterPos, afterErr := resume.BytePosition()
		consumed := 0
		if afterErr == nil && afterPos > beforePos {
			consumed = int(afterPos - beforePos)
		}

		if parseErr != nil {
			return consumed, parseErr
		}

		if fn != nil {
			return consumed, fn(out)
		}

		return consumed, nil
	})
}

// NewParserOptions constructs a *googlesql.ParserOptions configured with
// DefaultLanguageOptions (or the optional single override in langOpts).
// The options keep a copy of the LanguageOptions and carry no arena, so a
// long-lived ParserOptions does not retain the trees it parsed.
// Acquires the WASM lock internally; must not be called from inside WithLock.
func NewParserOptions(langOpts ...*googlesql.LanguageOptions) (*googlesql.ParserOptions, error) {
	if err := validateLangOpts("wasm.NewParserOptions", langOpts); err != nil {
		return nil, err
	}

	if err := Init(); err != nil {
		return nil, err
	}

	override := firstLangOpt(langOpts)

	return WithLockErr(func() (*googlesql.ParserOptions, error) {
		lang := override
		if lang == nil {
			lang = DefaultLanguageOptions()
		}

		// Arena-free, so parses do not accumulate in a shared arena that
		// lives as long as these options; see NewArenaFreeParserOptions.
		po, poErr := NewArenaFreeParserOptions(lang)
		if poErr != nil {
			return nil, fmt.Errorf("wasm.NewParserOptions: %w", poErr)
		}

		return po, nil
	})
}

type analyzerBundle struct {
	opts *googlesql.AnalyzerOptions
	tf   *googlesql.TypeFactory
}

// NewAnalyzerOptions constructs canonical *googlesql.AnalyzerOptions and its
// backing *googlesql.TypeFactory configured with DefaultLanguageOptions (or
// the optional single override in langOpts), parse-location recording, named
// undeclared parameters, multi-line caret errors, and BigQuery @@system
// variables. Callers must retain the returned *googlesql.TypeFactory alongside
// AnalyzerOptions for the lifetime of the registered system-variable types.
// Acquires the WASM lock internally; must not be called from inside WithLock.
func NewAnalyzerOptions(langOpts ...*googlesql.LanguageOptions) (*googlesql.AnalyzerOptions, *googlesql.TypeFactory, error) {
	if err := validateLangOpts("wasm.NewAnalyzerOptions", langOpts); err != nil {
		return nil, nil, err
	}

	if err := Init(); err != nil {
		return nil, nil, err
	}

	override := firstLangOpt(langOpts)

	bundle, err := WithLockErr(func() (analyzerBundle, error) {
		tf, tfErr := googlesql.NewTypeFactory()
		if tfErr != nil {
			return analyzerBundle{}, fmt.Errorf("wasm.NewAnalyzerOptions type factory: %w", tfErr)
		}

		lang := override
		if lang == nil {
			lang = DefaultLanguageOptions()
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

// SharedExceptionAnalyzerOptionsLocked returns the shared canonical
// *googlesql.AnalyzerOptions with BigQuery @@error.* system variables
// registered for use inside EXCEPTION WHEN ERROR THEN handlers.
// Caller must hold WithLock.
func SharedExceptionAnalyzerOptionsLocked() (*googlesql.AnalyzerOptions, error) {
	if sharedExceptionAnalyzerOpts != nil && sharedExceptionAnalyzerTF != nil {
		return sharedExceptionAnalyzerOpts, nil
	}

	tf, err := googlesql.NewTypeFactory()
	if err != nil {
		return nil, fmt.Errorf("wasm.SharedExceptionAnalyzerOptionsLocked type factory: %w", err)
	}

	ao, err := googlesql.NewAnalyzerOptions(DefaultLanguageOptions())
	if err != nil {
		return nil, fmt.Errorf("wasm.SharedExceptionAnalyzerOptionsLocked: %w", err)
	}

	if cfgErr := configureAnalyzerOptions(ao, tf); cfgErr != nil {
		return nil, cfgErr
	}

	if err := RegisterBigQueryErrorSystemVariables(ao, tf); err != nil {
		return nil, err
	}

	sharedExceptionAnalyzerOpts = ao
	sharedExceptionAnalyzerTF = tf

	return ao, nil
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
	}

	for _, v := range vars {
		if err := opts.AddSystemVariable(v.path, v.typ); err != nil {
			return fmt.Errorf("RegisterBigQuerySystemVariables %v: %w", v.path, err)
		}
	}

	return nil
}

// RegisterBigQueryErrorSystemVariables registers BigQuery @@error.* system
// variables on opts. These variables are valid only inside EXCEPTION WHEN ERROR
// THEN handler blocks.
func RegisterBigQueryErrorSystemVariables(opts *googlesql.AnalyzerOptions, tf *googlesql.TypeFactory) error {
	if opts == nil {
		return errors.New("RegisterBigQueryErrorSystemVariables: nil AnalyzerOptions")
	}

	if tf == nil {
		var err error
		tf, err = googlesql.NewTypeFactory()
		if err != nil {
			return fmt.Errorf("RegisterBigQueryErrorSystemVariables: %w", err)
		}
	}

	strType, err := tf.GetString()
	if err != nil {
		return fmt.Errorf("RegisterBigQueryErrorSystemVariables string type: %w", err)
	}

	vars := [][]string{
		{"error", "message"},
		{"error", "stack_trace"},
		{"error", "statement_text"},
		{"error", "formatted_stack_trace"},
	}

	for _, path := range vars {
		if err := opts.AddSystemVariable(path, strType); err != nil {
			return fmt.Errorf("RegisterBigQueryErrorSystemVariables %v: %w", path, err)
		}
	}

	return nil
}
