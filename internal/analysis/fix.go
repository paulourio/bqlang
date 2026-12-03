package analysis

import (
	"context"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/internal/syntax"
	"github.com/paulourio/bqlang/linter"
)

// LintState is a consistent view of one analyzed document version: the text,
// its UTF-16 line index, and the diagnostics (with fixes and noqa edits in
// byte offsets of Text) computed for exactly that text.
type LintState struct {
	Version     int
	ContentGen  uint64
	Text        string
	LineIndex   *syntax.LineIndex
	Diagnostics []Diagnostic
}

// LintState returns the current version, text, and diagnostics of uri as one
// consistent snapshot, so byte offsets in Diagnostics always refer to Text.
func (e *Engine) LintState(ctx context.Context, uri string) (LintState, error) {
	if err := ctx.Err(); err != nil {
		return LintState{}, err
	}

	snap, err := e.Snapshot(uri)
	if err != nil {
		return LintState{}, err
	}

	return snap.LintState(ctx)
}

// LintState returns the version, text, and diagnostics captured in this snapshot
// so byte offsets in Diagnostics always refer to Text.
func (s *Snapshot) LintState(ctx context.Context) (LintState, error) {
	if err := ctx.Err(); err != nil {
		return LintState{}, err
	}

	if !s.valid() {
		return LintState{}, ErrDocumentNotOpen
	}

	snap := s.snap

	return LintState{
		Version:     snap.Version,
		ContentGen:  snap.ContentGen,
		Text:        snap.Text,
		LineIndex:   lineIndexOf(snap),
		Diagnostics: cloneAnalysisDiagnostics(snap.Diagnostics),
	}, nil
}

// FixAllResult is the outcome of running the safe multi-pass fixer over one
// document version.
type FixAllResult struct {
	Version    int
	ContentGen uint64
	Original   string
	LineIndex  *syntax.LineIndex
	Fixed      string
	Changed    bool
	Applied    int
}

// FixAll runs the linter's multi-pass autofix engine with safe fixes only over
// the current text of uri, reusing the snapshot's parsed and resolved IR for the
// first pass. Unsafe and display-only fixes are never applied, regardless of
// lint.unsafe_fixes, because fix-all runs unattended (for example on save).
func (e *Engine) FixAll(ctx context.Context, uri string) (FixAllResult, error) {
	if err := ctx.Err(); err != nil {
		return FixAllResult{}, err
	}

	snap, err := e.Snapshot(uri)
	if err != nil {
		return FixAllResult{}, err
	}

	return snap.FixAll(ctx)
}

// FixAll runs the linter's multi-pass autofix engine with safe fixes only over
// this snapshot's text, reusing its parsed and resolved IR for the first pass.
func (s *Snapshot) FixAll(ctx context.Context) (FixAllResult, error) {
	if err := ctx.Err(); err != nil {
		return FixAllResult{}, err
	}

	if !s.valid() {
		return FixAllResult{}, ErrDocumentNotOpen
	}

	snap := s.snap
	base := FixAllResult{
		Version:    snap.Version,
		ContentGen: snap.ContentGen,
		Original:   snap.Text,
		LineIndex:  lineIndexOf(snap),
		Fixed:      snap.Text,
	}

	if snap.Options != nil && !snap.Options.DiagnosticsEnabled {
		return base, nil
	}

	l, err := s.engine.lintEngine()
	if err != nil {
		return FixAllResult{}, err
	}

	safeOnly := false
	resolveMode := bqconfig.ResolveModeTrue
	res, err := l.FixPrepared(ctx, preparedInputFor(snap), linter.FixOptions{
		CheckOptions: linter.CheckOptions{
			Overrides: &bqconfig.LintOverrides{UnsafeFixes: &safeOnly},
			Store:     snap.Store,
			Resolve:   &resolveMode,
		},
	})
	if err != nil {
		return FixAllResult{}, err
	}

	base.Fixed = res.Source
	base.Changed = res.Changed && res.Source != snap.Text
	base.Applied = len(res.Applied)

	return base, nil
}

func lineIndexOf(snap *DocumentSnapshot) *syntax.LineIndex {
	if snap.LineIndex != nil {
		return snap.LineIndex
	}

	return syntax.NewLineIndex(snap.Text)
}
