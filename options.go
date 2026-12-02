package bqlang

import (
	"fmt"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/internal/wasm"
)

// Init initializes the underlying pure-Go GoogleSQL engine.
// Calling Init multiple times is safe and idempotent.
func Init() error {
	if err := googlesql.Init(); err != nil {
		return fmt.Errorf("bqlang.Init: %w", err)
	}

	return nil
}

// DefaultParserOptions returns ParserOptions configured with BigQuery and
// modern GoogleSQL language features.
//
// The options carry no arena or IdStringPool, so each parse allocates its
// tree in arenas owned by its ParserOutput, and they are freed with it. See
// NewArenaFreeParserOptions.
func DefaultParserOptions() *googlesql.ParserOptions {
	return wasm.DefaultParserOptions()
}

// NewArenaFreeParserOptions returns ParserOptions with a copy of lang and
// no arena or IdStringPool.
//
// googlesql.NewParserOptions creates both eagerly. Every parse made with
// such options then allocates its tree in the shared arena, which is freed
// only with the options, so options reused across parses grow the WASM
// linear memory by the size of every tree ever parsed (about 64 KiB per
// 150-level nested query) until go-googlesql's 2 GiB limit is reached.
// Without them, GoogleSQL creates arenas per parse, owned by the
// ParserOutput. AST handles keep their ParserOutput alive, so the tree
// stays valid while any node of it is reachable.
func NewArenaFreeParserOptions(lang *googlesql.LanguageOptions) (*googlesql.ParserOptions, error) {
	return wasm.NewArenaFreeParserOptions(lang)
}

// DefaultLanguageOptions returns LanguageOptions enabled for BigQuery SQL,
// procedural scripting, DDL/DML, Pipe syntax, chained calls, inline WITH()
// expressions, GROUP BY ALL, and property graphs.
func DefaultLanguageOptions() *googlesql.LanguageOptions {
	return wasm.DefaultLanguageOptions()
}

// DefaultErrorMessageOptions returns standard multi-line caret error options
// with a valid stability mode for go-googlesql.
func DefaultErrorMessageOptions() *googlesql.ErrorMessageOptions {
	return wasm.DefaultErrorMessageOptions()
}
