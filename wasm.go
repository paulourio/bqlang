package bqlang

import (
	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/internal/wasm"
)

var (
	// ErrTooManyLanguageOptions is returned when more than one
	// *googlesql.LanguageOptions override is passed to a locked parse helper.
	ErrTooManyLanguageOptions = wasm.ErrTooManyLanguageOptions

	// ErrNilParseResumeLocation is returned when a nil
	// *googlesql.ParseResumeLocation is passed to ParseNextStatementLocked or
	// ParseNextScriptStatementLocked.
	ErrNilParseResumeLocation = wasm.ErrNilParseResumeLocation
)

// WithWASMLock executes fn while holding bqlang's process-wide WASM mutex.
//
// External embedders that invoke go-googlesql APIs directly (for example
// parsing or walking ASTs alongside an embedded bqpls server, linter, or
// formatter) should wrap those calls in WithWASMLock so all callers share one
// serialization domain.
//
// WithWASMLock is non-reentrant: fn must not call WithWASMLock,
// WithWASMLockResult, WithWASMLockErr, or any Parse*Locked helper.
func WithWASMLock(fn func()) {
	wasm.WithLock(fn)
}

// WithWASMLockResult executes fn while holding bqlang's process-wide WASM
// mutex and returns its result. WithWASMLockResult is non-reentrant.
func WithWASMLockResult[T any](fn func() T) T {
	return wasm.WithLockResult(fn)
}

// WithWASMLockErr executes fn while holding bqlang's process-wide WASM mutex
// and returns its result and error. WithWASMLockErr is non-reentrant.
func WithWASMLockErr[T any](fn func() (T, error)) (T, error) {
	return wasm.WithLockErr(fn)
}

// MaybeNudgeWASMGC records one completed WASM operation and triggers a
// synchronous Go GC + finalizer drain once enough operations or SQL bytes
// have accumulated so unreachable *googlesql.ParserOutput and
// *googlesql.AnalyzerOutput wrappers release their C++ arenas before WASM
// linear memory crosses its initial 43.52 MiB reserve.
//
// Callers that know the SQL input size should prefer MaybeReclaimWASM(len(sql)).
func MaybeNudgeWASMGC() {
	wasm.MaybeNudgeGC()
}

// MaybeReclaimWASM records one completed WASM operation covering workBytes
// bytes of SQL input and triggers synchronous GC + finalizer reclamation once
// accumulated operations or bytes reach bqlang's budget.
//
// Drop any temporary *googlesql.ParserOutput, *googlesql.AnalyzerOutput, or
// AST handle references before calling MaybeReclaimWASM so finalizers can
// reclaim their C++ arenas.
func MaybeReclaimWASM(workBytes int) {
	wasm.MaybeReclaim(workBytes)
}

// ReclaimWASM runs a synchronous Go GC cycle and waits for Go's finalizer
// goroutine to drain queued go-googlesql destructors, releasing unreachable
// C++ parse and analysis arenas back to WASM linear memory deterministically.
func ReclaimWASM() {
	wasm.Reclaim()
}

// ParseScriptLocked parses sql as a GoogleSQL script while holding bqlang's
// shared WASM mutex, reusing arena-free default parser options (or the
// optional single LanguageOptions override), invokes fn with the resulting
// *googlesql.ParserOutput while locked, drops the output, and reclaims C++
// arenas via MaybeReclaimWASM(len(sql)) after releasing the lock.
//
// Wrapper lifetime contract: fn MUST NOT retain out or any borrowed AST node
// handles (such as out.Script() or child nodes) after fn returns. Retaining a
// handle keeps the underlying C++ parse arena pinned in WASM linear memory and
// can force permanent linear-memory growth. Extract pure-Go values inside fn.
//
// ParseScriptLocked is non-reentrant: fn must not call WithWASMLock* or any
// Parse*Locked helper.
func ParseScriptLocked(
	sql string,
	fn func(*googlesql.ParserOutput) error,
	langOpts ...*googlesql.LanguageOptions,
) error {
	return wasm.ParseScriptLocked(sql, fn, langOpts...)
}

// ParseStatementLocked parses sql as a single GoogleSQL statement while
// holding bqlang's shared WASM mutex, reusing arena-free default parser
// options (or the optional single LanguageOptions override), invokes fn while
// locked, drops the output, and runs MaybeReclaimWASM(len(sql)) outside the
// lock.
//
// Wrapper lifetime contract: fn MUST NOT retain out or any borrowed AST node
// handles after fn returns. ParseStatementLocked is non-reentrant.
func ParseStatementLocked(
	sql string,
	fn func(*googlesql.ParserOutput) error,
	langOpts ...*googlesql.LanguageOptions,
) error {
	return wasm.ParseStatementLocked(sql, fn, langOpts...)
}

// ParseNextStatementLocked parses the next non-script statement from resume
// while holding bqlang's shared WASM mutex, reusing arena-free default parser
// options (or the optional single LanguageOptions override), invokes fn while
// locked, drops the output, and runs MaybeReclaimWASM for the consumed byte
// span outside the lock.
//
// Wrapper lifetime contract: fn MUST NOT retain out or any borrowed AST node
// handles after fn returns. ParseNextStatementLocked is non-reentrant.
func ParseNextStatementLocked(
	resume *googlesql.ParseResumeLocation,
	fn func(*googlesql.ParserOutput) error,
	langOpts ...*googlesql.LanguageOptions,
) error {
	return wasm.ParseNextStatementLocked(resume, fn, langOpts...)
}

// ParseNextScriptStatementLocked parses the next top-level script statement
// (including procedural BigQuery statements such as DECLARE, IF, BEGIN, and
// LOOP) from resume while holding bqlang's shared WASM mutex, invokes fn while
// locked, drops the output, and runs MaybeReclaimWASM for the consumed byte
// span outside the lock.
//
// Wrapper lifetime contract: fn MUST NOT retain out or any borrowed AST node
// handles after fn returns. ParseNextScriptStatementLocked is non-reentrant.
func ParseNextScriptStatementLocked(
	resume *googlesql.ParseResumeLocation,
	fn func(*googlesql.ParserOutput) error,
	langOpts ...*googlesql.LanguageOptions,
) error {
	return wasm.ParseNextScriptStatementLocked(resume, fn, langOpts...)
}
