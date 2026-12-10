package linter

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/formatter"
	"github.com/paulourio/bqlang/internal/syntax"
)

// ErrFixCycleDetected is returned by Fix/FixPrepared when autofix iterations
// reproduce an already-seen source state.
var ErrFixCycleDetected = errors.New("linter: autofix cycle detected")

// FixOptions configures multi-pass autofix execution.
type FixOptions struct {
	CheckOptions
	UnsafeFixes    bool
	FormatAfterFix bqconfig.FormatAfterFixMode
	MaxIterations  int
}

// AppliedFix records one autofix applied during a Fix or FixPrepared execution.
type AppliedFix struct {
	Code          string        `json:"code"`
	Description   string        `json:"description,omitempty"`
	Iteration     int           `json:"iteration"`
	Applicability Applicability `json:"applicability"`
	Edits         []Edit        `json:"edits,omitempty"`
}

// SkippedFix records a candidate fix that was withheld or blocked during autofix.
type SkippedFix struct {
	Code          string        `json:"code"`
	Description   string        `json:"description,omitempty"`
	Reason        string        `json:"reason"`
	Applicability Applicability `json:"applicability,omitempty"`
}

// QuarantinedRule records a rule quarantined for the remainder of a file fix
// because its edits triggered a safety invariant failure (such as I4 or I5).
type QuarantinedRule struct {
	Code   string `json:"code"`
	Reason string `json:"reason"`
}

// FixResult summarizes edits applied and diagnostics remaining after Fix or FixPrepared.
type FixResult struct {
	Source        string             `json:"source"`
	Changed       bool               `json:"changed"`
	Iterations    int                `json:"iterations"`
	AppliedByRule map[string]int     `json:"appliedByRule"`
	Remaining     []Diagnostic       `json:"remaining"`
	Applied       []AppliedFix       `json:"applied,omitempty"`
	Skipped       []SkippedFix       `json:"skipped,omitempty"`
	Quarantined   []QuarantinedRule  `json:"quarantined,omitempty"`
	Formatted     bool               `json:"formatted,omitempty"`
	Converged     bool               `json:"converged,omitempty"`
	TableRefs     []catalog.TableRef `json:"-"`
	ModelRefs     []catalog.TableRef `json:"-"`
	RoutineRefs   []catalog.TableRef `json:"-"`
}

// Fix applies eligible autofixes to src iteratively until convergence or MaxIterations.
func (l *Linter) Fix(ctx context.Context, src string, opts FixOptions) (*FixResult, error) {
	if l == nil {
		return nil, errors.New("linter: nil Linter")
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	return l.runFixLoop(ctx, src, nil, opts)
}

// FixPrepared applies eligible autofixes starting from pre-prepared input on
// iteration 0 and re-checking subsequent passes if further edits remain.
func (l *Linter) FixPrepared(ctx context.Context, input PreparedInput, opts FixOptions) (*FixResult, error) {
	if l == nil {
		return nil, errors.New("linter: nil Linter")
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if opts.Filename == "" {
		opts.Filename = input.Filename
	}

	if opts.Config == nil {
		opts.Config = input.Config
	}

	if opts.Overrides == nil {
		opts.Overrides = input.Overrides
	}

	if opts.ClientLint == nil {
		opts.ClientLint = input.ClientLint
		opts.ClientLintDefined = input.ClientLintDefined
	}

	if opts.ClientLSP == nil {
		opts.ClientLSP = input.ClientLSP
		opts.ClientLSPDefined = input.ClientLSPDefined
	}

	if opts.Store == nil {
		opts.Store = input.Store
	}

	if opts.Resolve == nil && input.ResolveMode != "" {
		rm := input.ResolveMode
		opts.fallbackResolve = &rm
	}

	return l.runFixLoop(ctx, input.Source, &input, opts)
}

type fixLoopSettings struct {
	unsafeFixes    bool
	maxIterations  int
	formatAfterFix bqconfig.FormatAfterFixMode
}

type fixLoopState struct {
	origSrc          string
	curSrc           string
	origInput        PreparedInput
	curInput         PreparedInput
	cachedPrepared   *PreparedInput
	curEff           effectiveConfig
	curStmtEffs      map[int]effectiveConfig
	curDirOverlay    *bqconfig.DirectiveOverlay
	seenHashes       map[[32]byte]struct{}
	appliedByRule    map[string]int
	appliedFixes     []AppliedFix
	quarantinedSet   RuleSet
	quarantinedCodes map[string]string
	quarantinedList  []QuarantinedRule
	iterations       int
	converged        bool
	formatted        bool
	diags            []Diagnostic
}

func (s *fixLoopState) addQuarantine(id RuleID, code, reason string) {
	if id != InvalidRuleID {
		s.quarantinedSet = s.quarantinedSet.With(id)
	}

	key := strings.ToUpper(strings.TrimSpace(code))
	if _, exists := s.quarantinedCodes[key]; !exists {
		s.quarantinedCodes[key] = reason
		s.quarantinedList = append(s.quarantinedList, QuarantinedRule{
			Code:   code,
			Reason: reason,
		})
	}
}

func (l *Linter) runFixLoop(
	ctx context.Context,
	origSrc string,
	initialPrepared *PreparedInput,
	opts FixOptions,
) (*FixResult, error) {
	if err := syntax.CheckSourceSize(len(origSrc)); err != nil {
		return nil, err
	}
	eff, err := l.resolveEffectiveConfig(opts.CheckOptions)
	if err != nil {
		return nil, err
	}

	if syntax.ContainsDirectiveMarker(origSrc) {
		if ov := eff.loaded.ResolveDirectives(origSrc); ov != nil && ov.File != eff.loaded {
			eff = l.resolveEffectiveConfigForLoaded(opts.CheckOptions, ov.File)
		}
	}

	settings := resolveFixLoopSettings(opts, eff)
	state := &fixLoopState{
		origSrc:          origSrc,
		curSrc:           origSrc,
		curEff:           eff,
		seenHashes:       map[[32]byte]struct{}{sha256.Sum256([]byte(origSrc)): {}},
		appliedByRule:    make(map[string]int),
		quarantinedCodes: make(map[string]string),
	}

	for iter := range settings.maxIterations {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}

		done, cycleErr := l.stepFixIteration(ctx, iter, initialPrepared, opts, eff, state)
		if cycleErr != nil {
			return state.result(), cycleErr
		}

		if done {
			state.converged = true

			break
		}
	}

	if err := l.finalizeFixLoop(ctx, opts, eff, state); err != nil {
		return nil, err
	}

	return state.result(), nil
}

func (l *Linter) stepFixIteration(
	ctx context.Context,
	iter int,
	initialPrepared *PreparedInput,
	opts FixOptions,
	eff effectiveConfig,
	state *fixLoopState,
) (done bool, err error) {
	curInput, diags, curEff, curStmtEffs, curDirOverlay, err := l.prepareForFixIteration(
		ctx, iter, state.curSrc, initialPrepared, state.cachedPrepared, opts.CheckOptions, eff,
	)
	if err != nil {
		return false, err
	}

	state.curInput = curInput
	state.cachedPrepared = nil
	state.curEff = curEff
	state.curStmtEffs = curStmtEffs
	state.curDirOverlay = curDirOverlay
	state.diags = diags
	if iter == 0 {
		state.origInput = curInput
	}

	return l.planAndApplyBatch(ctx, opts, curEff, state)
}

func (l *Linter) planAndApplyBatch(
	ctx context.Context,
	opts FixOptions,
	eff effectiveConfig,
	state *fixLoopState,
) (done bool, err error) {
	for {
		batchCands, batchEdits := selectFixBatchWithOverlay(
			state.curInput,
			state.diags,
			opts,
			eff,
			state.curStmtEffs,
			state.curDirOverlay,
			state.quarantinedSet,
			state.quarantinedCodes,
		)
		if len(batchEdits) == 0 {
			return true, nil
		}

		if err := l.ensureStatementBaseline(ctx, opts.CheckOptions, eff, state); err != nil {
			return false, err
		}

		nextSrc := applyEdits(state.curSrc, batchEdits)
		if nextSrc == state.curSrc {
			return true, nil
		}

		nextInput, badCand, reason, safetyErr := l.verifyBatchSafetyI4I5(
			ctx, state.curInput, opts, eff, batchCands, batchEdits, nextSrc,
		)
		if safetyErr != nil {
			return false, safetyErr
		}

		if badCand != nil {
			state.addQuarantine(badCand.ruleID, badCand.code, reason)

			continue
		}

		sum := sha256.Sum256([]byte(nextSrc))
		if _, seen := state.seenHashes[sum]; seen {
			return false, ErrFixCycleDetected
		}

		reconciledCands, _ := reconcileBatchCandidatesI3(state.curSrc, batchCands)
		state.seenHashes[sum] = struct{}{}
		state.curSrc = nextSrc
		state.curInput = nextInput
		// verifyBatchSafetyI4I5 prepared nextInput exactly as the next
		// iteration would (with analysis when resolution is on).
		cached := nextInput
		state.cachedPrepared = &cached

		state.iterations++
		for _, cand := range reconciledCands {
			state.appliedByRule[cand.code]++
			state.appliedFixes = append(state.appliedFixes, AppliedFix{
				Code:          cand.code,
				Description:   cand.fix.Description,
				Iteration:     state.iterations,
				Applicability: cand.fix.Applicability,
				Edits:         slices.Clone(cand.fix.Edits),
			})
		}

		return false, nil
	}
}

func (l *Linter) ensureStatementBaseline(
	ctx context.Context,
	opts CheckOptions,
	eff effectiveConfig,
	state *fixLoopState,
) error {
	if len(state.curInput.Statements) > 0 || strings.TrimSpace(state.curSrc) == "" {
		return nil
	}

	baseline, err := l.fastReparseForFix(ctx, state.curSrc, opts, eff)
	if err != nil {
		return err
	}

	state.curInput.Statements = baseline.Statements
	state.curInput.BranchErrors = baseline.BranchErrors
	if state.iterations == 0 && len(state.origInput.Statements) == 0 {
		state.origInput.Statements = baseline.Statements
		state.origInput.BranchErrors = baseline.BranchErrors
	}

	return nil
}

func (l *Linter) finalizeFixLoop(
	ctx context.Context,
	opts FixOptions,
	eff effectiveConfig,
	state *fixLoopState,
) error {
	var (
		preFormatSrc    string
		preFormatInput  PreparedInput
		preFormatDiags  []Diagnostic
		preFormatCached *PreparedInput
	)
	formatEff := state.curEff
	var (
		preFormatEff        effectiveConfig
		preFormatStmtEffs   map[int]effectiveConfig
		preFormatDirOverlay *bqconfig.DirectiveOverlay
	)
	if state.curSrc != state.origSrc {
		formatSettings := resolveFixLoopSettings(opts, formatEff)
		formattedSrc, formattedChanged := l.applyFormatAfterFix(
			state.origSrc, state.curSrc, state.origInput, state.curInput, formatEff, formatSettings,
		)
		if formattedChanged {
			preFormatSrc = state.curSrc
			preFormatInput = state.curInput
			preFormatDiags = state.diags
			preFormatCached = state.cachedPrepared
			preFormatEff = state.curEff
			preFormatStmtEffs = state.curStmtEffs
			preFormatDirOverlay = state.curDirOverlay
			state.curSrc = formattedSrc
			state.formatted = true
			state.cachedPrepared = nil
		}
	}

	if state.iterations == 0 || (state.converged && !state.formatted) {
		return nil
	}

	curInput, diags, curEff, curStmtEffs, curDirOverlay, err := l.checkFixLoopSource(
		ctx, state.curSrc, state.cachedPrepared, opts.CheckOptions, eff,
	)
	if err != nil {
		return err
	}

	state.curInput = curInput
	state.curEff = curEff
	state.curStmtEffs = curStmtEffs
	state.curDirOverlay = curDirOverlay
	if !state.formatted {
		state.diags = diags

		return nil
	}

	return l.finishFormattedFixCheck(
		ctx, opts, eff, state,
		preFormatSrc, preFormatInput, preFormatDiags, preFormatCached,
		preFormatEff, preFormatStmtEffs, preFormatDirOverlay, diags,
	)
}

func (l *Linter) finishFormattedFixCheck(
	ctx context.Context,
	opts FixOptions,
	eff effectiveConfig,
	state *fixLoopState,
	preFormatSrc string,
	preFormatInput PreparedInput,
	preFormatDiags []Diagnostic,
	preFormatCached *PreparedInput,
	preFormatEff effectiveConfig,
	preFormatStmtEffs map[int]effectiveConfig,
	preFormatDirOverlay *bqconfig.DirectiveOverlay,
	postDiags []Diagnostic,
) error {
	baselineDiags := preFormatDiags
	baselineInput := preFormatInput
	baselineEff := preFormatEff
	baselineStmtEffs := preFormatStmtEffs
	baselineOverlay := preFormatDirOverlay
	if !state.converged {
		var err error
		baselineInput, baselineDiags, baselineEff, baselineStmtEffs, baselineOverlay, err = l.checkFixLoopSource(
			ctx, preFormatSrc, preFormatCached, opts.CheckOptions, eff,
		)
		if err != nil {
			return err
		}
	}

	// Formatting after fix convergence must never unsuppress inline
	// -- noqa directives or introduce new diagnostics (e.g. BQL001).
	if formatIntroducedDiagnostics(baselineDiags, postDiags) {
		state.curSrc = preFormatSrc
		state.curInput = baselineInput
		state.diags = baselineDiags
		state.curEff = baselineEff
		state.curStmtEffs = baselineStmtEffs
		state.curDirOverlay = baselineOverlay
		state.formatted = false

		return nil
	}

	state.diags = postDiags

	return nil
}

func (l *Linter) checkFixLoopSource(
	ctx context.Context,
	src string,
	cached *PreparedInput,
	opts CheckOptions,
	eff effectiveConfig,
) (PreparedInput, []Diagnostic, effectiveConfig, map[int]effectiveConfig, *bqconfig.DirectiveOverlay, error) {
	if cached != nil {
		diags, curEff, stmtEffs, dirOverlay, err := l.checkPreparedWithDirectives(ctx, *cached, eff)

		return *cached, diags, curEff, stmtEffs, dirOverlay, err
	}

	prepared, err := l.prepareInput(ctx, src, opts, eff)
	if err != nil {
		return PreparedInput{}, nil, effectiveConfig{}, nil, nil, err
	}

	diags, curEff, stmtEffs, dirOverlay, err := l.checkPreparedWithDirectives(ctx, prepared, eff)

	return prepared, diags, curEff, stmtEffs, dirOverlay, err
}

func formatIntroducedDiagnostics(before, after []Diagnostic) bool {
	if len(after) > len(before) {
		return true
	}

	beforeCounts := make(map[string]int, len(before))
	for _, d := range before {
		beforeCounts[d.Code]++
	}

	afterCounts := make(map[string]int, len(after))
	for _, d := range after {
		afterCounts[d.Code]++
		if afterCounts[d.Code] > beforeCounts[d.Code] {
			return true
		}
	}

	return false
}

func (s *fixLoopState) result() *FixResult {
	skipped := collectSkippedFixesWithOverlay(
		s.curInput, s.diags, s.curEff, s.curStmtEffs, s.curDirOverlay, s.quarantinedCodes,
	)

	var (
		refs        []catalog.TableRef
		modelRefs   []catalog.TableRef
		routineRefs []catalog.TableRef
	)
	if s.curEff.resolve && s.curEff.store != nil {
		defProj, defDS := effectiveDefaultProjectDataset(s.curEff, s.curEff.store)
		refs = CollectPreparedTableRefs(s.curInput, defProj, defDS)
		modelRefs = CollectPreparedModelRefs(s.curInput, defProj, defDS)
		routineRefs = CollectPreparedRoutineRefs(s.curInput, defProj, defDS)
	}

	return &FixResult{
		Source:        s.curSrc,
		Changed:       s.curSrc != s.origSrc,
		Iterations:    s.iterations,
		AppliedByRule: s.appliedByRule,
		Remaining:     s.diags,
		Applied:       s.appliedFixes,
		Skipped:       skipped,
		Quarantined:   s.quarantinedList,
		Formatted:     s.formatted,
		Converged:     s.converged,
		TableRefs:     refs,
		ModelRefs:     modelRefs,
		RoutineRefs:   routineRefs,
	}
}

func collectSkippedFixesWithOverlay(
	input PreparedInput,
	diags []Diagnostic,
	eff effectiveConfig,
	stmtEffs map[int]effectiveConfig,
	dirOverlay *bqconfig.DirectiveOverlay,
	quarantinedCodes map[string]string,
) []SkippedFix {
	var out []SkippedFix
	seen := make(map[string]struct{})

	for _, d := range diags {
		if len(d.Fixes) == 0 {
			continue
		}

		stmtEff := effectiveAtOffset(eff, stmtEffs, dirOverlay, d.Start)
		codeUpper := strings.ToUpper(strings.TrimSpace(d.Code))
		for _, fx := range d.Fixes {
			if fx.Applicability == ApplicabilityNone {
				continue
			}

			reason := classifySkipReason(input, d.Code, codeUpper, fx, stmtEff.fixableRules, quarantinedCodes)
			if reason == "" {
				continue
			}

			key := codeUpper + "\x00" + reason + "\x00" + fx.Description
			if _, ok := seen[key]; ok {
				continue
			}

			seen[key] = struct{}{}
			out = append(out, SkippedFix{
				Code:          d.Code,
				Description:   fx.Description,
				Reason:        reason,
				Applicability: fx.Applicability,
			})
		}
	}

	return out
}

func classifySkipReason(
	input PreparedInput,
	code, codeUpper string,
	fx Fix,
	fixableRules RuleSet,
	quarantinedCodes map[string]string,
) string {
	if qReason, ok := quarantinedCodes[codeUpper]; ok {
		return qReason
	}

	if id, ok := lookupRuleID(code); ok && !fixableRules.Has(id) {
		return skipReasonUnfix
	}

	switch fx.Applicability {
	case ApplicabilityDisplayOnly:
		if fixLeaksJinjaPlaceholder(fx.Edits) || fixViolatesJinjaI2(input, code, fx.Edits) {
			return skipReasonJinjaI2
		}

		return skipReasonDisplay
	case ApplicabilityUnsafe:
		return skipReasonUnsafe
	case ApplicabilityNone, ApplicabilitySafe:
		return ""
	default:
		return ""
	}
}

func resolveFixLoopSettings(opts FixOptions, eff effectiveConfig) fixLoopSettings {
	unsafeFixes := opts.UnsafeFixes
	if !unsafeFixes {
		switch {
		case eff.precInput.CLI != nil && eff.precInput.CLI.UnsafeFixes != nil:
			unsafeFixes = *eff.precInput.CLI.UnsafeFixes
		case eff.lint != nil:
			unsafeFixes = eff.lint.UnsafeFixes
		case eff.loaded != nil && eff.loaded.Lint != nil:
			unsafeFixes = eff.loaded.Lint.UnsafeFixes
		}
	}

	maxIter := opts.MaxIterations
	if maxIter <= 0 && eff.lint != nil {
		maxIter = eff.lint.MaxFixIterations
	}

	if maxIter <= 0 && eff.loaded != nil && eff.loaded.Lint != nil {
		maxIter = eff.loaded.Lint.MaxFixIterations
	}

	if maxIter <= 0 {
		maxIter = 32
	}

	formatAfterFix := opts.FormatAfterFix
	if formatAfterFix == "" && eff.lint != nil {
		formatAfterFix = eff.lint.FormatAfterFix
	}

	if formatAfterFix == "" && eff.loaded != nil && eff.loaded.Lint != nil {
		formatAfterFix = eff.loaded.Lint.FormatAfterFix
	}

	if formatAfterFix == "" {
		formatAfterFix = bqconfig.FormatAfterFixAuto
	}

	return fixLoopSettings{
		unsafeFixes:    unsafeFixes,
		maxIterations:  maxIter,
		formatAfterFix: formatAfterFix,
	}
}

func (l *Linter) prepareForFixIteration(
	ctx context.Context,
	iter int,
	curSrc string,
	initialPrepared *PreparedInput,
	cachedPrepared *PreparedInput,
	opts CheckOptions,
	eff effectiveConfig,
) (PreparedInput, []Diagnostic, effectiveConfig, map[int]effectiveConfig, *bqconfig.DirectiveOverlay, error) {
	if iter == 0 && initialPrepared != nil {
		prepared, err := l.normalizePreparedForFix(ctx, *initialPrepared, opts, eff)
		if err != nil {
			return PreparedInput{}, nil, effectiveConfig{}, nil, nil, err
		}

		diags, curEff, stmtEffs, dirOverlay, err := l.checkPreparedWithDirectives(ctx, prepared, eff)

		return prepared, diags, curEff, stmtEffs, dirOverlay, err
	}

	if cachedPrepared != nil {
		diags, curEff, stmtEffs, dirOverlay, err := l.checkPreparedWithDirectives(ctx, *cachedPrepared, eff)

		return *cachedPrepared, diags, curEff, stmtEffs, dirOverlay, err
	}

	prepared, err := l.prepareInput(ctx, curSrc, opts, eff)
	if err != nil {
		return PreparedInput{}, nil, effectiveConfig{}, nil, nil, err
	}

	diags, curEff, stmtEffs, dirOverlay, err := l.checkPreparedWithDirectives(ctx, prepared, eff)

	return prepared, diags, curEff, stmtEffs, dirOverlay, err
}

func (l *Linter) normalizePreparedForFix(
	ctx context.Context,
	in PreparedInput,
	opts CheckOptions,
	eff effectiveConfig,
) (PreparedInput, error) {
	if in.LineIndex == nil {
		in.LineIndex = syntax.NewLineIndex(in.Source)
	}

	if in.Tokens == nil && in.Source != "" {
		in.Tokens, in.TriggerMask = syntax.ScanWithFlags(in.Source)
	} else if in.TriggerMask == 0 && len(in.Tokens) > 0 {
		in.TriggerMask = syntax.ComputeTriggerMask(in.Source, in.Tokens)
	}

	if len(in.Statements) == 0 && strings.TrimSpace(in.Source) != "" {
		parsed, err := l.prepareInput(ctx, in.Source, opts, eff)
		if err != nil {
			return PreparedInput{}, err
		}

		in.Statements = parsed.Statements
		in.BranchErrors = parsed.BranchErrors
		if in.Projected.SQL == "" && in.Projected.OffsetMap == nil {
			in.Projected = parsed.Projected
		}
	} else if in.Projected.SQL == "" && in.Projected.OffsetMap == nil && in.Source != "" && len(in.Tokens) > 0 {
		in.Projected = syntax.ProjectSQL(in.Source, in.Tokens)
	}

	return in, nil
}

func (l *Linter) fastReparseForFix(
	ctx context.Context,
	src string,
	opts CheckOptions,
	eff effectiveConfig,
) (PreparedInput, error) {
	return l.prepareInputWithMode(ctx, src, opts, eff, false)
}

type fixCandidate struct {
	code   string
	ruleID RuleID
	fix    Fix
}

func (c fixCandidate) isCosmetic() bool {
	return c.fix.Cosmetic || isCosmeticRuleCode(c.code)
}

func selectFixBatch(
	input PreparedInput,
	diags []Diagnostic,
	fixableRules RuleSet,
	quarantinedCodes map[string]string,
	unsafeFixes bool,
) ([]fixCandidate, []Edit) {
	cands := collectEligibleFixes(input, diags, fixableRules, quarantinedCodes, unsafeFixes)

	return selectBatchFromCandidates(input.Source, cands)
}

func selectFixBatchWithOverlay(
	input PreparedInput,
	diags []Diagnostic,
	opts FixOptions,
	eff effectiveConfig,
	stmtEffs map[int]effectiveConfig,
	dirOverlay *bqconfig.DirectiveOverlay,
	quarantinedSet RuleSet,
	quarantinedCodes map[string]string,
) ([]fixCandidate, []Edit) {
	cands := collectEligibleFixesWithOverlay(
		input, diags, opts, eff, stmtEffs, dirOverlay, quarantinedSet, quarantinedCodes,
	)

	return selectBatchFromCandidates(input.Source, cands)
}

func selectBatchFromCandidates(src string, cands []fixCandidate) ([]fixCandidate, []Edit) {
	if len(cands) == 0 {
		return nil, nil
	}

	sortFixCandidates(cands)
	rf02Targets := collectRF02CandidateAliases(cands)

	var (
		batchCands []fixCandidate
		accepted   []Edit
		seenGroups = make(map[IsolationLevel]bool)
	)

	for _, cand := range cands {
		if shouldDeferCandidate(cand, rf02Targets, seenGroups, accepted) {
			continue
		}

		if cand.fix.IsolationLevel != IsolationNonOverlapping {
			seenGroups[cand.fix.IsolationLevel] = true
		}

		batchCands = append(batchCands, cand)
		accepted = append(accepted, cand.fix.Edits...)
	}

	if len(accepted) == 0 {
		return nil, nil
	}

	_, batchEdits := reconcileBatchCandidatesI3(src, batchCands)

	return batchCands, batchEdits
}

type indexedBatchEdit struct {
	candIdx int
	editIdx int
	edit    Edit
}

func reconcileBatchCandidatesI3(src string, cands []fixCandidate) ([]fixCandidate, []Edit) {
	total := 0
	for _, c := range cands {
		total += len(c.fix.Edits)
	}

	if total == 0 {
		return nil, nil
	}

	items := make([]indexedBatchEdit, 0, total)
	reconciledCands := make([]fixCandidate, len(cands))
	for ci, c := range cands {
		cCopy := c
		cCopy.fix.Edits = slices.Clone(c.fix.Edits)
		reconciledCands[ci] = cCopy
		for ei, ed := range c.fix.Edits {
			items = append(items, indexedBatchEdit{candIdx: ci, editIdx: ei, edit: ed})
		}
	}

	sort.SliceStable(items, func(i, j int) bool {
		if items[i].edit.Start != items[j].edit.Start {
			return items[i].edit.Start < items[j].edit.Start
		}

		return items[i].edit.End < items[j].edit.End
	})

	rawEdits := make([]Edit, len(items))
	for i, item := range items {
		rawEdits[i] = item.edit
	}

	reconciledEdits := reconcileBatchEditsI3(src, rawEdits)
	for i, item := range items {
		reconciledCands[item.candIdx].fix.Edits[item.editIdx] = reconciledEdits[i]
	}

	return reconciledCands, reconciledEdits
}

func shouldDeferCandidate(
	cand fixCandidate,
	rf02Targets map[string]struct{},
	seenGroups map[IsolationLevel]bool,
	accepted []Edit,
) bool {
	if cand.code == "AL05" && len(rf02Targets) > 0 {
		if alias, ok := extractAL05FixAlias(cand.fix); ok {
			if _, conflict := rf02Targets[alias]; conflict {
				return true
			}
		}
	}

	if cand.fix.IsolationLevel != IsolationNonOverlapping && seenGroups[cand.fix.IsolationLevel] {
		return true
	}

	return candidateConflictsWithAccepted(cand.fix.Edits, accepted)
}

func candidateConflictsWithAccepted(edits, accepted []Edit) bool {
	for _, e := range edits {
		for _, acc := range accepted {
			if editsConflict(e, acc) {
				return true
			}
		}
	}

	return false
}

func editsConflict(a, b Edit) bool {
	aEmpty := a.Start == a.End
	bEmpty := b.Start == b.End

	if aEmpty && bEmpty {
		return a.Start == b.Start
	}

	if aEmpty {
		return a.Start >= b.Start && a.Start <= b.End
	}

	if bEmpty {
		return b.Start >= a.Start && b.Start <= a.End
	}

	return a.Start < b.End && b.Start < a.End
}

func reconcileAL05WithRF02(diags []Diagnostic, fixableRules RuleSet) {
	if len(diags) < 2 {
		return
	}

	if id, ok := lookupRuleID("RF02"); !ok || !fixableRules.Has(id) {
		return
	}

	rf02Targets := collectRF02DiagAliases(diags)
	if len(rf02Targets) == 0 {
		return
	}

	downgradeConflictingAL05(diags, rf02Targets)
}

func collectRF02DiagAliases(diags []Diagnostic) map[string]struct{} {
	var out map[string]struct{}
	for i := range diags {
		if diags[i].Code != "RF02" {
			continue
		}

		for _, fx := range diags[i].Fixes {
			if fx.Applicability != ApplicabilitySafe && fx.Applicability != ApplicabilityUnsafe {
				continue
			}

			out = appendRF02EditAliases(out, fx.Edits)
		}
	}

	return out
}

func appendRF02EditAliases(dst map[string]struct{}, edits []Edit) map[string]struct{} {
	for _, ed := range edits {
		alias, ok := extractRF02QualifierAlias(ed.NewText)
		if !ok {
			continue
		}

		if dst == nil {
			dst = make(map[string]struct{})
		}

		dst[alias] = struct{}{}
	}

	return dst
}

func downgradeConflictingAL05(diags []Diagnostic, rf02Targets map[string]struct{}) {
	for i := range diags {
		if diags[i].Code != "AL05" {
			continue
		}

		alias, ok := extractAL05DiagAlias(diags[i])
		if !ok {
			continue
		}

		if _, conflict := rf02Targets[alias]; !conflict {
			continue
		}

		for j := range diags[i].Fixes {
			if diags[i].Fixes[j].Applicability == ApplicabilitySafe {
				diags[i].Fixes[j].Applicability = ApplicabilityUnsafe
			}
		}
	}
}

func collectRF02CandidateAliases(cands []fixCandidate) map[string]struct{} {
	var out map[string]struct{}
	for _, cand := range cands {
		if cand.code != "RF02" {
			continue
		}

		for _, ed := range cand.fix.Edits {
			if alias, ok := extractRF02QualifierAlias(ed.NewText); ok {
				if out == nil {
					out = make(map[string]struct{})
				}

				out[alias] = struct{}{}
			}
		}
	}

	return out
}

func extractRF02QualifierAlias(newText string) (string, bool) {
	trimmed := strings.TrimSpace(newText)
	base, ok := strings.CutSuffix(trimmed, ".")
	if !ok || base == "" {
		return "", false
	}

	return normalizeAliasIdent(base), true
}

func normalizeAliasIdent(ident string) string {
	s := strings.TrimSpace(ident)
	if len(s) >= 2 && s[0] == '`' && s[len(s)-1] == '`' {
		s = strings.ReplaceAll(s[1:len(s)-1], "\\`", "`")
	}

	return strings.ToLower(s)
}

func extractAL05DiagAlias(d Diagnostic) (string, bool) {
	if raw, ok := strings.CutPrefix(d.Message, "unused table alias "); ok {
		if unq, err := strconv.Unquote(strings.TrimSpace(raw)); err == nil && unq != "" {
			return strings.ToLower(unq), true
		}
	}

	for _, fx := range d.Fixes {
		if alias, ok := extractAL05FixAlias(fx); ok {
			return alias, true
		}
	}

	return "", false
}

func extractAL05FixAlias(fx Fix) (string, bool) {
	if raw, ok := strings.CutPrefix(fx.Description, "Remove unused alias "); ok {
		if unq, err := strconv.Unquote(strings.TrimSpace(raw)); err == nil && unq != "" {
			return strings.ToLower(unq), true
		}
	}

	return "", false
}

func resolveUnsafeFixesForEffective(opts FixOptions, eff effectiveConfig) bool {
	if opts.UnsafeFixes {
		return true
	}

	switch {
	case eff.precInput.CLI != nil && eff.precInput.CLI.UnsafeFixes != nil:
		return *eff.precInput.CLI.UnsafeFixes
	case eff.lint != nil:
		return eff.lint.UnsafeFixes
	case eff.loaded != nil && eff.loaded.Lint != nil:
		return eff.loaded.Lint.UnsafeFixes
	default:
		return false
	}
}

func collectEligibleFixes(
	input PreparedInput,
	diags []Diagnostic,
	fixableRules RuleSet,
	quarantinedCodes map[string]string,
	unsafeFixes bool,
) []fixCandidate {
	var cands []fixCandidate
	srcLen := len(input.Source)

	for _, d := range diags {
		codeUpper := strings.ToUpper(strings.TrimSpace(d.Code))
		if codeUpper == "SYNTAX" || codeUpper == "SEMANTIC" {
			continue
		}

		if _, q := quarantinedCodes[codeUpper]; q {
			continue
		}

		ruleID := InvalidRuleID
		if id, ok := lookupRuleID(d.Code); ok {
			if !fixableRules.Has(id) {
				continue
			}

			ruleID = id
		}

		if cand, ok := firstEligibleFix(input, srcLen, d, ruleID, unsafeFixes); ok {
			cands = append(cands, cand)
		}
	}

	return cands
}

func collectEligibleFixesWithOverlay(
	input PreparedInput,
	diags []Diagnostic,
	opts FixOptions,
	eff effectiveConfig,
	stmtEffs map[int]effectiveConfig,
	dirOverlay *bqconfig.DirectiveOverlay,
	quarantinedSet RuleSet,
	quarantinedCodes map[string]string,
) []fixCandidate {
	var cands []fixCandidate
	srcLen := len(input.Source)

	for _, d := range diags {
		codeUpper := strings.ToUpper(strings.TrimSpace(d.Code))
		if codeUpper == "SYNTAX" || codeUpper == "SEMANTIC" {
			continue
		}

		if _, q := quarantinedCodes[codeUpper]; q {
			continue
		}

		stmtEff := effectiveAtOffset(eff, stmtEffs, dirOverlay, d.Start)
		fixable := stmtEff.fixableRules.AndNot(quarantinedSet)

		ruleID := InvalidRuleID
		if id, ok := lookupRuleID(d.Code); ok {
			if !fixable.Has(id) {
				continue
			}

			ruleID = id
		}

		stmtUnsafe := resolveUnsafeFixesForEffective(opts, stmtEff)
		if cand, ok := firstEligibleFix(input, srcLen, d, ruleID, stmtUnsafe); ok {
			cands = append(cands, cand)
		}
	}

	return cands
}

func firstEligibleFix(
	input PreparedInput,
	srcLen int,
	d Diagnostic,
	ruleID RuleID,
	unsafeFixes bool,
) (fixCandidate, bool) {
	for _, fx := range d.Fixes {
		if fx.Applicability == ApplicabilityNone || fx.Applicability == ApplicabilityDisplayOnly {
			continue
		}

		if fx.Applicability == ApplicabilityUnsafe && !unsafeFixes {
			continue
		}

		sorted, valid := validateAndSortFixEdits(fx.Edits, srcLen)
		if !valid || fixLeaksJinjaPlaceholder(sorted) || fixViolatesJinjaI2(input, d.Code, sorted) {
			continue
		}

		fxCopy := fx
		fxCopy.Edits = sorted
		fxCopy.Cosmetic = fx.Cosmetic || isCosmeticRuleCode(d.Code)

		return fixCandidate{code: d.Code, ruleID: ruleID, fix: fxCopy}, true
	}

	return fixCandidate{}, false
}

func validateAndSortFixEdits(edits []Edit, srcLen int) ([]Edit, bool) {
	if len(edits) == 0 {
		return nil, false
	}

	sorted := slices.Clone(edits)
	for _, e := range sorted {
		if e.Start < 0 || e.End < e.Start || e.End > srcLen {
			return nil, false
		}
	}

	sortEditsByOffset(sorted)

	for i := 1; i < len(sorted); i++ {
		if sorted[i].Start < sorted[i-1].End {
			return nil, false
		}

		if sorted[i].Start == sorted[i].End &&
			sorted[i-1].Start == sorted[i-1].End &&
			sorted[i].Start == sorted[i-1].Start {
			return nil, false
		}
	}

	return sorted, true
}

func sortFixCandidates(cands []fixCandidate) {
	sort.Slice(cands, func(i, j int) bool {
		a, b := cands[i], cands[j]
		if a.fix.Applicability != b.fix.Applicability {
			return a.fix.Applicability > b.fix.Applicability
		}

		if a.fix.Edits[0].Start != b.fix.Edits[0].Start {
			return a.fix.Edits[0].Start < b.fix.Edits[0].Start
		}

		aSpan := a.fix.Edits[len(a.fix.Edits)-1].End - a.fix.Edits[0].Start
		bSpan := b.fix.Edits[len(b.fix.Edits)-1].End - b.fix.Edits[0].Start
		if aSpan != bSpan {
			return aSpan > bSpan
		}

		return a.code < b.code
	})
}

func applyEdits(src string, edits []Edit) string {
	if len(edits) == 0 {
		return src
	}

	var b strings.Builder
	b.Grow(len(src))
	cursor := 0
	for _, e := range edits {
		b.WriteString(src[cursor:e.Start])
		b.WriteString(e.NewText)
		cursor = e.End
	}

	b.WriteString(src[cursor:])

	return b.String()
}

// --- Post-Fix Formatting (format_after_fix = "auto" | true | false) ---

func (l *Linter) applyFormatAfterFix(
	origSrc string,
	curSrc string,
	origInput PreparedInput,
	curInput PreparedInput,
	eff effectiveConfig,
	settings fixLoopSettings,
) (string, bool) {
	if settings.formatAfterFix == bqconfig.FormatAfterFixFalse ||
		curSrc == origSrc ||
		strings.TrimSpace(curSrc) == "" {
		return curSrc, false
	}

	parserOpts, err := l.ensureParserOptions()
	if err != nil {
		return curSrc, false
	}

	var printOpts *formatter.PrintOptions
	if eff.loaded != nil {
		printOpts = eff.loaded.PrintOptions
	}

	switch settings.formatAfterFix {
	case bqconfig.FormatAfterFixAuto:
		return formatAutoAfterFix(origSrc, curSrc, origInput, curInput, printOpts, parserOpts)
	case bqconfig.FormatAfterFixTrue:
		return formatUnconditionalAfterFix(origInput, curInput, origSrc, curSrc, printOpts, parserOpts)
	case bqconfig.FormatAfterFixFalse:
		return curSrc, false
	default:
		return curSrc, false
	}
}

func formatAutoAfterFix(
	origSrc, curSrc string,
	origInput, curInput PreparedInput,
	printOpts *formatter.PrintOptions,
	parserOpts *googlesql.ParserOptions,
) (string, bool) {
	origFormatted, origErr := formatSQLWithLinter(origSrc, printOpts, parserOpts)
	if origErr == nil && origFormatted == origSrc {
		nextFormatted, nextErr := formatSQLWithLinter(curSrc, printOpts, parserOpts)
		if nextErr == nil && nextFormatted != "" {
			return nextFormatted, nextFormatted != curSrc
		}
	}

	if len(origInput.Statements) > 1 && len(origInput.Statements) == len(curInput.Statements) {
		return formatModifiedCleanStatements(
			origSrc, curSrc, origInput, curInput, true, printOpts, parserOpts,
		)
	}

	return curSrc, false
}

func formatUnconditionalAfterFix(
	origInput, curInput PreparedInput,
	origSrc, curSrc string,
	printOpts *formatter.PrintOptions,
	parserOpts *googlesql.ParserOptions,
) (string, bool) {
	if len(curInput.BranchErrors) == 0 && countParseErrors(curInput) == 0 {
		formatted, err := formatSQLWithLinter(curSrc, printOpts, parserOpts)
		if err == nil && formatted != "" {
			return formatted, formatted != curSrc
		}
	}

	return formatModifiedCleanStatements(
		origSrc, curSrc, origInput, curInput, false, printOpts, parserOpts,
	)
}

func formatModifiedCleanStatements(
	origSrc, curSrc string,
	origInput, curInput PreparedInput,
	requireOrigClean bool,
	printOpts *formatter.PrintOptions,
	parserOpts *googlesql.ParserOptions,
) (string, bool) {
	sameCount := len(origInput.Statements) == len(curInput.Statements)
	if requireOrigClean && !sameCount {
		return curSrc, false
	}

	var edits []Edit
	for i := range curInput.Statements {
		var origSt *PreparedStatement
		if sameCount {
			origSt = &origInput.Statements[i]
		}

		if ed, ok := buildStatementFormatEdit(
			origSrc, curSrc, curInput, origSt, &curInput.Statements[i], requireOrigClean, printOpts, parserOpts,
		); ok {
			edits = append(edits, ed)
		}
	}

	if len(edits) == 0 {
		return curSrc, false
	}

	sortEditsByOffset(edits)
	nextSrc := applyEdits(curSrc, edits)

	return nextSrc, nextSrc != curSrc
}

func buildStatementFormatEdit(
	origSrc, curSrc string,
	curInput PreparedInput,
	origSt, curSt *PreparedStatement,
	requireOrigClean bool,
	printOpts *formatter.PrintOptions,
	parserOpts *googlesql.ParserOptions,
) (Edit, bool) {
	if curSt.ParseErr != nil || curSt.OrigSpan.End <= curSt.OrigSpan.Start || curSt.OrigSpan.End > len(curSrc) {
		return Edit{}, false
	}

	curStmtText := curSrc[curSt.OrigSpan.Start:curSt.OrigSpan.End]
	if origSt != nil {
		if origSt.OrigSpan.End <= origSt.OrigSpan.Start || origSt.OrigSpan.End > len(origSrc) {
			return Edit{}, false
		}

		origStmtText := origSrc[origSt.OrigSpan.Start:origSt.OrigSpan.End]
		if origStmtText == curStmtText {
			return Edit{}, false
		}

		if requireOrigClean && !isIsolatedStmtFormattedClean(origStmtText, printOpts, parserOpts) {
			return Edit{}, false
		}
	}

	if stmtTouchesJinja(curInput, *curSt) {
		return Edit{}, false
	}

	formattedStmt, ok := formatSingleStatementPreservingSemicolon(curStmtText, printOpts, parserOpts)
	if !ok || formattedStmt == curStmtText {
		return Edit{}, false
	}

	return Edit{
		Start:   curSt.OrigSpan.Start,
		End:     curSt.OrigSpan.End,
		NewText: formattedStmt,
	}, true
}

func isIsolatedStmtFormattedClean(
	stmtText string,
	printOpts *formatter.PrintOptions,
	parserOpts *googlesql.ParserOptions,
) bool {
	formatted, ok := formatSingleStatementPreservingSemicolon(stmtText, printOpts, parserOpts)

	return ok && formatted == stmtText
}

func formatSingleStatementPreservingSemicolon(
	stmtText string,
	printOpts *formatter.PrintOptions,
	parserOpts *googlesql.ParserOptions,
) (string, bool) {
	trimmed := strings.TrimRight(stmtText, " \t\r\n")
	if trimmed == "" {
		return "", false
	}

	hasSemi := strings.HasSuffix(trimmed, ";")
	formatted, err := formatSQLWithLinter(trimmed, printOpts, parserOpts)
	if err != nil {
		return "", false
	}

	out := strings.TrimRight(formatted, "\r\n")
	if out == "" {
		return "", false
	}

	if hasSemi && !strings.HasSuffix(out, ";") {
		out = appendSemicolonSafely(out)
	}

	return out, true
}

func appendSemicolonSafely(sql string) string {
	tokens := syntax.Scan(sql)
	for _, tok := range slices.Backward(tokens) {
		if tok.Kind == syntax.TokenWhitespace || tok.Kind == syntax.TokenNewline {
			continue
		}

		if tok.IsComment() && !strings.Contains(tok.Text(sql), "\n") && !strings.HasSuffix(tok.Text(sql), "*/") {
			return sql + "\n;"
		}

		break
	}

	return sql + ";"
}

func stmtTouchesJinja(input PreparedInput, st PreparedStatement) bool {
	if !input.TriggerMask.Has(syntax.MaskHasJinja) {
		return false
	}

	ed := Edit{Start: st.OrigSpan.Start, End: st.OrigSpan.End}

	return editOverlapsJinjaToken(input.Tokens, ed) ||
		editOverlapsExprPlaceholder(input.Projected.Exprs, ed) ||
		editOverlapsBranchBoundary(input.Projected.Branches, ed)
}

func formatSQLWithLinter(
	sql string,
	printOpts *formatter.PrintOptions,
	parserOpts *googlesql.ParserOptions,
) (string, error) {
	opts := []formatter.Option{formatter.WithParserOptions(parserOpts)}
	if printOpts != nil {
		opts = append(opts, formatter.WithPrintOptions(printOpts))
	}

	formatted, err := formatter.NewBigQueryFormatter(opts...).Format(sql)
	if err != nil {
		return "", fmt.Errorf("linter: format after fix: %w", err)
	}

	return formatted, nil
}
