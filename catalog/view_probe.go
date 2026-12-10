package catalog

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
)

const (
	// defaultViewPartitionProbeThresholdBytes is the minimum Stage 1 baseline
	// scan size (100 GiB) required before Stage 3 binary-search probing runs.
	defaultViewPartitionProbeThresholdBytes int64 = 100 << 30
	maxViewProbeColumns                           = 32
	viewProbeQueueSize                            = 64
)

type viewProbeOutcomeKind uint8

const (
	viewProbeOutcomeNoop viewProbeOutcomeKind = iota
	viewProbeOutcomeDone
	viewProbeOutcomeRetry
	viewProbeOutcomeApply
)

type viewProbeOutcome struct {
	kind                viewProbeOutcomeKind
	mutate              func(*TableMeta) bool
	markExternalChecked bool
}

// WithViewProbeThresholdBytes overrides the minimum Stage 1 baseline scan size
// (default 100 GiB) required before Stage 3 binary-search view probing runs.
func WithViewProbeThresholdBytes(bytes int64) StoreOption {
	return func(s *Store) {
		if bytes >= 0 {
			s.viewProbeThresholdBytes = bytes
		}
	}
}

func (s *Store) enqueueViewProbeIfNeeded(meta *TableMeta) {
	if s == nil || meta == nil || !s.opts.BigQueryAPIEnabled {
		return
	}

	if meta.Type != TableTypeView {
		return
	}

	ref := meta.Ref.WithDefaults(s.opts.DefaultProject, s.opts.DefaultDataset)
	if !ref.IsComplete() {
		return
	}

	s.maybeRetryExternalMetadataLoad()

	key := ref.NormalizedKey()
	now := s.now()

	if s.EffectiveBillingProject() == "" {
		return
	}

	s.mu.Lock()
	if s.closed || s.isViewProbeBlockedLocked(key, now) || !s.needsViewProbeLocked(meta) {
		s.mu.Unlock()

		return
	}

	s.viewProbePending[key] = struct{}{}
	s.mu.Unlock()

	select {
	case s.viewProbeCh <- ref:
	default:
		s.mu.Lock()
		delete(s.viewProbePending, key)
		s.broadcastViewProbeDoneLocked()
		s.mu.Unlock()
	}
}

func (s *Store) needsViewProbeLocked(meta *TableMeta) bool {
	if meta == nil || meta.Type != TableTypeView {
		return false
	}

	// A view never probed needs Stage 1, even when the external layout gave it
	// a partition column: only Stage 1 learns RequirePartitionFilter.
	if !meta.PartitionProbed && (meta.EffectivePartitioning() == nil || meta.PartitionSource == PartitionSourceExternal) {
		return true
	}

	return s.needsExternalMetadataUpgradeLocked(meta)
}

// WaitForViewPartition returns metadata for ref once its partition state is
// resolved: immediately for non-views or views whose partitioning or
// PartitionProbed flag is already known, or after fetching ref and waiting up
// to maxWait (or until ctx is canceled) for the background view partition probe
// to finish.
//
// It returns (meta, true) when partition discovery reached a definite answer —
// either a partition column was found (meta.EffectivePartitioning() != nil) or
// the view was confirmed to have none (meta.PartitionProbed). It returns
// (meta, false) when maxWait elapses, ctx is canceled, or the probe fails
// transiently or cannot run (for example when BigQueryAPIEnabled is false, no
// billing project is configured, or the entry is static), and (nil, false) when
// ref itself cannot be loaded. Concurrent callers for the same view share the
// single deduplicated probe.
func (s *Store) WaitForViewPartition(ctx context.Context, ref TableRef, maxWait time.Duration) (*TableMeta, bool) {
	if s == nil {
		return nil, false
	}

	var deadline time.Time
	if maxWait > 0 {
		deadline = time.Now().Add(maxWait)
	}

	meta, ok := s.WaitForTable(ctx, ref, maxWait)
	if !ok || meta == nil {
		return nil, false
	}

	if s.isViewPartitionResolved(meta) {
		return meta, true
	}

	if maxWait <= 0 {
		return meta, false
	}

	resolved := meta.Ref.WithDefaults(s.opts.DefaultProject, s.opts.DefaultDataset)
	if !resolved.IsComplete() {
		return meta, false
	}

	// Ensure the view probe is queued even if WaitForTable woke on fetchDoneCh
	// before processFetch reached enqueueViewProbeIfNeeded.
	if entry, found := s.getEntryFromMemory(resolved); found && entry.meta != nil {
		meta = entry.meta
		if s.isViewPartitionResolved(meta) {
			return meta, true
		}
		if entry.static {
			return meta, false
		}

		s.enqueueViewProbeIfNeeded(entry.meta)
	}

	remaining := time.Until(deadline)
	if remaining <= 0 {
		return meta, false
	}

	return s.waitForViewProbeLoop(ctx, resolved, meta, remaining)
}

func (s *Store) waitForViewProbeLoop(
	ctx context.Context,
	resolved TableRef,
	meta *TableMeta,
	remaining time.Duration,
) (*TableMeta, bool) {
	key := resolved.NormalizedKey()
	latest := meta

	return waitForCond(ctx, remaining, func() (*TableMeta, bool, bool, <-chan struct{}) {
		s.mu.RLock()
		entry, _, found := s.getEntryFromMemoryLocked(resolved, s.now())
		_, pending := s.viewProbePending[key]
		ch := s.viewProbeDoneCh
		closed := s.closed
		resolvedNow := found && entry.meta != nil && s.isViewPartitionResolvedLocked(entry.meta)
		s.mu.RUnlock()

		if found && entry.meta != nil {
			latest = entry.meta
			if resolvedNow {
				return latest, true, true, nil
			}
		}

		if !pending || closed || ch == nil {
			return latest, false, true, nil
		}

		return latest, false, false, ch
	})
}

func (s *Store) isViewPartitionResolved(meta *TableMeta) bool {
	if s == nil {
		return isViewPartitionResolved(meta)
	}

	s.mu.RLock()
	resolved := s.isViewPartitionResolvedLocked(meta)
	s.mu.RUnlock()

	return resolved
}

func (s *Store) isViewPartitionResolvedLocked(meta *TableMeta) bool {
	if !isViewPartitionResolved(meta) {
		return false
	}

	return !s.needsExternalMetadataUpgradeLocked(meta)
}

func isViewPartitionResolved(meta *TableMeta) bool {
	return meta != nil && (meta.Type != TableTypeView || meta.PartitionProbed || meta.EffectivePartitioning() != nil)
}

func (s *Store) isViewProbeBlockedLocked(key string, now time.Time) bool {
	if _, pending := s.viewProbePending[key]; pending {
		return true
	}

	if neg, hasNeg := s.viewProbeNeg[key]; hasNeg && now.Before(neg.retryAt) {
		return true
	}

	return false
}

func (s *Store) runViewProbeWorker() {
	defer s.wg.Done()

	for {
		select {
		case <-s.ctx.Done():
			return
		case ref := <-s.viewProbeCh:
			if s.ctx.Err() != nil {
				return
			}

			s.processViewProbe(ref)
		}
	}
}

func (s *Store) processViewProbe(ref TableRef) {
	outcome := s.executeViewProbe(ref)
	s.finishViewProbe(ref, outcome)
}

func (s *Store) executeViewProbe(ref TableRef) viewProbeOutcome {
	billingProject := s.EffectiveBillingProject()
	if billingProject == "" || s.ctx.Err() != nil {
		return viewProbeOutcome{kind: viewProbeOutcomeNoop}
	}

	entry, ok := s.getEntryFromMemory(ref)
	if !ok || entry.meta == nil || entry.static {
		return viewProbeOutcome{kind: viewProbeOutcomeNoop}
	}

	viewMeta := entry.meta.Clone()
	if viewMeta.Type != TableTypeView {
		return viewProbeOutcome{kind: viewProbeOutcomeNoop}
	}

	viewRef := viewMeta.Ref.WithDefaults(s.opts.DefaultProject, s.opts.DefaultDataset)
	if !viewRef.IsComplete() {
		return viewProbeOutcome{kind: viewProbeOutcomeNoop}
	}

	// If external metadata cold-load is in flight, wait boundedly so Stage 2a
	// can apply authoritative metadata without running Stage 3 heuristics first.
	if s.extMeta.configured {
		s.waitForExternalMetadata(s.ctx, externalMetaWaitTimeout)
		if s.ctx.Err() != nil {
			return viewProbeOutcome{kind: viewProbeOutcomeNoop}
		}
	}

	// Already-probed views enter executeViewProbe only for external-metadata
	// upgrades (overriding prior heuristic or legacy cache entries). A view
	// that took its partition from the external layout before any probe still
	// runs Stage 1 below.
	if viewMeta.PartitionProbed ||
		(viewMeta.EffectivePartitioning() != nil && viewMeta.PartitionSource != PartitionSourceExternal) {
		return s.runViewExternalUpgradeProbe(billingProject, viewMeta, viewRef)
	}

	// Stage 1: Unfiltered SELECT * baseline dry-run (detects require_partition_filter = true).
	stage1Res, stage1Outcome, advance := s.runViewProbeStage1(billingProject, viewMeta, viewRef)
	if !advance {
		return stage1Outcome
	}

	// Stage 2a: Authoritative external INFORMATION_SCHEMA.COLUMNS metadata lookup.
	if extOutcome, handled := s.runViewProbeStage2External(viewMeta, viewRef, stage1Res.ReferencedTables); handled {
		return extOutcome
	}

	// The external layout already shaped this view; the heuristics below
	// rank under it.
	if viewMeta.PartitionSource == PartitionSourceExternal {
		return viewProbeOutcome{kind: viewProbeOutcomeDone, markExternalChecked: true}
	}

	// Stage 2b: Single underlying base table inspection via tables.get.
	if stage2Outcome, handled := s.runViewProbeStage2(viewMeta, viewRef, stage1Res.ReferencedTables); handled {
		stage2Outcome.markExternalChecked = true

		return stage2Outcome
	}

	// Stage 3: Size-threshold gate and Capacitor-safe SELECT * binary search.
	stage3Outcome := s.runViewProbeStage3(billingProject, viewMeta, viewRef, stage1Res.TotalBytesProcessed)
	if stage3Outcome.kind == viewProbeOutcomeDone || stage3Outcome.kind == viewProbeOutcomeApply {
		stage3Outcome.markExternalChecked = true
	}

	return stage3Outcome
}

func (s *Store) runViewExternalUpgradeProbe(
	billingProject string,
	viewMeta *TableMeta,
	viewRef TableRef,
) viewProbeOutcome {
	if !s.shouldRunExternalUpgradeProbe(viewMeta) {
		return viewProbeOutcome{kind: viewProbeOutcomeNoop}
	}

	// Fast path: direct view ref or single base table in viewMeta.View.Query.
	if outcome, ok := s.tryExternalLayoutOutcome(viewMeta, viewRef, nil, nil); ok {
		return outcome
	}

	// Fallback: run Stage 1 dry-run to learn BigQuery's resolved base table(s).
	res, err := s.rest.DryRunQuery(s.ctx, billingProject, "", buildViewProbeBaselineSQL(viewRef))
	if s.ctx.Err() != nil {
		return viewProbeOutcome{kind: viewProbeOutcomeNoop}
	}

	if err != nil {
		return s.handleExternalUpgradeDryRunError(err, viewMeta, viewRef)
	}

	if res == nil {
		return viewProbeOutcome{kind: viewProbeOutcomeRetry}
	}

	if outcome, ok := s.tryExternalLayoutOutcome(viewMeta, viewRef, res.ReferencedTables, new(false)); ok {
		return outcome
	}

	return viewProbeOutcome{kind: viewProbeOutcomeNoop, markExternalChecked: true}
}

func (s *Store) shouldRunExternalUpgradeProbe(viewMeta *TableMeta) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()

	return s.needsExternalMetadataUpgradeLocked(viewMeta) && s.hasExternalMetadataEntriesLocked()
}

func (s *Store) handleExternalUpgradeDryRunError(
	err error,
	viewMeta *TableMeta,
	viewRef TableRef,
) viewProbeOutcome {
	if !errors.Is(err, ErrDryRunRejected) {
		return viewProbeOutcome{kind: viewProbeOutcomeRetry}
	}

	if partErr, matched := ParseRequiredPartitionFilterError(cleanDryRunErrorText(err)); matched {
		if outcome, ok := s.tryRequiredPartitionExternalOutcome(viewMeta, viewRef, partErr); ok {
			return outcome
		}
	}

	return viewProbeOutcome{kind: viewProbeOutcomeNoop, markExternalChecked: true}
}

func (s *Store) tryExternalLayoutOutcome(
	viewMeta *TableMeta,
	viewRef TableRef,
	refTables []TableRef,
	requirePartitionFilter *bool,
) (viewProbeOutcome, bool) {
	layout, includeClustering, ok := s.resolveExternalLayoutForView(viewMeta, viewRef, refTables)
	if !ok {
		return viewProbeOutcome{}, false
	}

	probeClone := viewMeta.Clone()
	if applied, _ := applyExternalLayoutToView(probeClone, layout, requirePartitionFilter, includeClustering); !applied {
		return viewProbeOutcome{}, false
	}

	return viewProbeOutcome{
		kind: viewProbeOutcomeApply,
		mutate: func(meta *TableMeta) bool {
			_, changed := applyExternalLayoutToView(meta, layout, requirePartitionFilter, includeClustering)

			return changed
		},
	}, true
}

func (s *Store) tryRequiredPartitionExternalOutcome(
	viewMeta *TableMeta,
	viewRef TableRef,
	partErr RequiredPartitionFilterError,
) (viewProbeOutcome, bool) {
	if !s.layoutSourcesConfigured() {
		return viewProbeOutcome{}, false
	}

	layout, includeClustering, ok := s.resolveExternalLayoutForView(viewMeta, viewRef, []TableRef{partErr.Table})
	if !ok {
		return viewProbeOutcome{}, false
	}

	probeClone := viewMeta.Clone()
	if applied, _ := applyExternalLayoutToView(probeClone, layout, new(true), includeClustering); !applied {
		return viewProbeOutcome{}, false
	}

	cols := partErr.Columns

	return viewProbeOutcome{
		kind: viewProbeOutcomeApply,
		mutate: func(meta *TableMeta) bool {
			_, changed := applyExternalLayoutToView(meta, layout, new(true), includeClustering)
			if meta.EffectivePartitioning() == nil && applyInferredPartition(meta, cols, false) {
				changed = true
			}

			return changed
		},
	}, true
}

func (s *Store) runViewProbeStage2External(
	viewMeta *TableMeta,
	viewRef TableRef,
	refTables []TableRef,
) (viewProbeOutcome, bool) {
	if !s.layoutSourcesConfigured() {
		return viewProbeOutcome{}, false
	}

	return s.tryExternalLayoutOutcome(viewMeta, viewRef, refTables, new(false))
}

func (s *Store) runViewProbeStage1(billingProject string, viewMeta *TableMeta, viewRef TableRef) (*DryRunResult, viewProbeOutcome, bool) {
	baselineSQL := buildViewProbeBaselineSQL(viewRef)
	res, err := s.rest.DryRunQuery(s.ctx, billingProject, "", baselineSQL)
	if s.ctx.Err() != nil {
		return nil, viewProbeOutcome{kind: viewProbeOutcomeNoop}, false
	}

	if err != nil {
		return nil, s.classifyStage1DryRunError(err, viewMeta, viewRef), false
	}

	if res == nil {
		return nil, viewProbeOutcome{kind: viewProbeOutcomeRetry}, false
	}

	return res, viewProbeOutcome{}, true
}

func (s *Store) classifyStage1DryRunError(
	err error,
	viewMeta *TableMeta,
	viewRef TableRef,
) viewProbeOutcome {
	if !errors.Is(err, ErrDryRunRejected) {
		s.logger.Debug("view partition probe stage 1 transient failure", slog.String("view", viewRef.FullName()), slog.Any("error", err))

		return viewProbeOutcome{kind: viewProbeOutcomeRetry}
	}

	if partErr, matched := ParseRequiredPartitionFilterError(cleanDryRunErrorText(err)); matched {
		if outcome, ok := s.tryRequiredPartitionExternalOutcome(viewMeta, viewRef, partErr); ok {
			return outcome
		}

		cols := partErr.Columns

		return viewProbeOutcome{
			kind:                viewProbeOutcomeApply,
			markExternalChecked: true,
			mutate: func(meta *TableMeta) bool {
				return applyInferredPartition(meta, cols, false)
			},
		}
	}

	s.logger.Debug("view partition probe stage 1 rejected", slog.String("view", viewRef.FullName()), slog.Any("error", err))

	return viewProbeOutcome{kind: viewProbeOutcomeDone, markExternalChecked: true}
}

func (s *Store) runViewProbeStage2(
	viewMeta *TableMeta,
	viewRef TableRef,
	refTables []TableRef,
) (viewProbeOutcome, bool) {
	if len(refTables) != 1 {
		return viewProbeOutcome{}, false
	}

	baseRef := refTables[0].WithDefaults(s.opts.DefaultProject, s.opts.DefaultDataset)
	if !baseRef.IsComplete() || baseRef.NormalizedKey() == viewRef.NormalizedKey() {
		return viewProbeOutcome{}, false
	}

	baseMeta, ok := s.resolveStage2BaseTable(baseRef)
	if s.ctx.Err() != nil {
		return viewProbeOutcome{kind: viewProbeOutcomeNoop}, true
	}

	if !ok || baseMeta == nil {
		return viewProbeOutcome{}, false
	}

	basePart := baseMeta.EffectivePartitioning()
	if basePart == nil {
		if baseMeta.Type != TableTypeView || baseMeta.PartitionProbed {
			return viewProbeOutcome{kind: viewProbeOutcomeDone}, true
		}

		return viewProbeOutcome{}, false
	}

	if basePart.Field == "" {
		return viewProbeOutcome{}, false
	}

	if _, hasCol := viewMeta.FindColumn(basePart.Field); !hasCol {
		return viewProbeOutcome{}, false
	}

	return viewProbeOutcome{
		kind: viewProbeOutcomeApply,
		mutate: func(meta *TableMeta) bool {
			return applyBaseTablePartitionToView(meta, baseMeta)
		},
	}, true
}

func (s *Store) resolveStage2BaseTable(baseRef TableRef) (*TableMeta, bool) {
	if entry, ok := s.getEntryFromMemory(baseRef); ok && entry.meta != nil && (entry.static || !s.isStaleFetch(entry.fetchedAt)) {
		return entry.meta, true
	}

	if s.disk != nil && !isTempDataset(baseRef.Dataset) && s.ttlForProject(baseRef.Project) > 0 {
		gen := s.diskGeneration()
		if meta, fetchedAt, ok := s.disk.getTable(baseRef, s.now()); ok && !s.isStaleFetch(fetchedAt) {
			meta = s.externalOverlay(meta)
			s.cacheDiskRead(meta, fetchedAt, gen)

			return meta, true
		}
	}

	fetchStarted := s.fetchStartTime()
	meta, err := s.rest.FetchTable(s.ctx, baseRef)
	if err != nil || meta == nil {
		return nil, false
	}

	meta = meta.Clone()
	meta.Normalize(baseRef)
	s.writeDiskCache(meta, fetchStarted)

	s.mu.Lock()
	delete(s.negCache, strings.ToLower(baseRef.FullName()))
	meta, _ = s.externalOverlayLocked(meta)
	s.putLocked(meta, fetchStarted, false)
	s.broadcastFetchDoneLocked()
	s.mu.Unlock()

	return meta, true
}

func (s *Store) runViewProbeStage3(
	billingProject string,
	viewMeta *TableMeta,
	viewRef TableRef,
	baselineBytes int64,
) viewProbeOutcome {
	if s.ctx.Err() != nil {
		return viewProbeOutcome{kind: viewProbeOutcomeNoop}
	}

	if baselineBytes <= 0 || baselineBytes < s.viewProbeThresholdBytes {
		return viewProbeOutcome{kind: viewProbeOutcomeDone}
	}

	candidates := viewProbeCandidateColumns(viewMeta.Schema)
	if len(candidates) == 0 {
		return viewProbeOutcome{kind: viewProbeOutcomeDone}
	}

	probeYear := s.now().UTC().Year() + 2
	initSQL := buildViewProbeFilterSQL(viewRef, candidates, probeYear)
	initRes, err := s.rest.DryRunQuery(s.ctx, billingProject, "", initSQL)
	if s.ctx.Err() != nil {
		return viewProbeOutcome{kind: viewProbeOutcomeNoop}
	}

	if err != nil || initRes == nil || initRes.TotalBytesProcessed > baselineBytes {
		return viewProbeOutcome{kind: viewProbeOutcomeRetry}
	}

	if initRes.TotalBytesProcessed == baselineBytes {
		return viewProbeOutcome{kind: viewProbeOutcomeDone}
	}

	if len(candidates) == 1 {
		colName := candidates[0].Name

		return viewProbeOutcome{
			kind: viewProbeOutcomeApply,
			mutate: func(meta *TableMeta) bool {
				return applyOptionalTimePartition(meta, colName)
			},
		}
	}

	return s.binarySearchViewPartitionColumn(billingProject, viewRef, candidates, baselineBytes, probeYear)
}

func (s *Store) binarySearchViewPartitionColumn(
	billingProject string,
	viewRef TableRef,
	candidates []ColumnMeta,
	baselineBytes int64,
	probeYear int,
) viewProbeOutcome {
	for len(candidates) > 1 {
		if s.ctx.Err() != nil {
			return viewProbeOutcome{kind: viewProbeOutcomeNoop}
		}

		mid := len(candidates) / 2
		left := candidates[:mid]
		right := candidates[mid:]

		leftSQL := buildViewProbeFilterSQL(viewRef, left, probeYear)
		leftRes, err := s.rest.DryRunQuery(s.ctx, billingProject, "", leftSQL)
		if s.ctx.Err() != nil {
			return viewProbeOutcome{kind: viewProbeOutcomeNoop}
		}

		if err != nil || leftRes == nil || leftRes.TotalBytesProcessed > baselineBytes {
			return viewProbeOutcome{kind: viewProbeOutcomeRetry}
		}

		if leftRes.TotalBytesProcessed < baselineBytes {
			candidates = left
		} else {
			candidates = right
		}
	}

	colName := candidates[0].Name

	return viewProbeOutcome{
		kind: viewProbeOutcomeApply,
		mutate: func(meta *TableMeta) bool {
			return applyOptionalTimePartition(meta, colName)
		},
	}
}

func (s *Store) finishViewProbe(ref TableRef, outcome viewProbeOutcome) {
	key := ref.NormalizedKey()
	now := s.now()

	switch outcome.kind {
	case viewProbeOutcomeNoop:
		s.mu.Lock()
		delete(s.viewProbePending, key)
		if outcome.markExternalChecked {
			s.markExternalMetaCheckedLocked(key)
		}
		s.broadcastViewProbeDoneLocked()
		s.mu.Unlock()
	case viewProbeOutcomeRetry:
		s.mu.Lock()
		delete(s.viewProbePending, key)
		s.recordViewProbeNegativeLocked(key, now)
		s.broadcastViewProbeDoneLocked()
		s.mu.Unlock()
	case viewProbeOutcomeDone:
		s.commitViewProbePartition(ref, key, now, nil, outcome.markExternalChecked)
	case viewProbeOutcomeApply:
		s.commitViewProbePartition(ref, key, now, outcome.mutate, outcome.markExternalChecked)
	}
}

func (s *Store) commitViewProbePartition(
	ref TableRef,
	key string,
	now time.Time,
	mutate func(*TableMeta) bool,
	markExternalChecked bool,
) {
	var (
		diskMeta      *TableMeta
		diskFetchedAt time.Time
		changed       bool
		subs          []func(TableRef)
		closed        bool
	)

	s.mu.Lock()
	delete(s.viewProbePending, key)
	delete(s.viewProbeNeg, key)
	if markExternalChecked {
		s.markExternalMetaCheckedLocked(key)
	}

	entry, exactKey, ok := s.getEntryFromMemoryLocked(ref, now)
	if ok && entry.meta != nil && !entry.static {
		cloned := entry.meta.Clone()
		if mutate != nil {
			changed = mutate(cloned)
		}

		if !cloned.PartitionProbed {
			cloned.PartitionProbed = true
		}

		if changed || !entry.meta.PartitionProbed {
			entry.meta = cloned
			s.mem[exactKey] = entry
			s.memLower[strings.ToLower(exactKey)] = exactKey
			s.costGen.Add(1)
			diskMeta = cloned
			diskFetchedAt = entry.fetchedAt
		}
	}

	subs = s.snapshotUpdateSubscribersLocked()
	closed = s.closed
	s.broadcastViewProbeDoneLocked()
	s.mu.Unlock()

	if diskMeta != nil {
		s.writeDiskCache(diskMeta, diskFetchedAt)
	}

	if changed && diskMeta != nil && !closed && s.ctx.Err() == nil && len(subs) > 0 {
		notifyUpdateSubscribers(subs, diskMeta.Ref)
	}
}

func (s *Store) recordViewProbeNegativeLocked(key string, now time.Time) {
	recordNegBackoff(s.viewProbeNeg, key, now)
}

func viewProbeCandidateColumns(schema []ColumnMeta) []ColumnMeta {
	if len(schema) == 0 {
		return nil
	}

	candidates := make([]ColumnMeta, 0, min(len(schema), maxViewProbeColumns))
	for _, col := range schema {
		if col.Name == "" || col.EffectiveMode() == ModeRepeated {
			continue
		}

		switch normalizeTypeName(col.Type) {
		case "DATE", "DATETIME", "TIMESTAMP":
			candidates = append(candidates, col)
			if len(candidates) == maxViewProbeColumns {
				return candidates
			}
		}
	}

	return candidates
}

func buildViewProbeBaselineSQL(ref TableRef) string {
	//nolint:unqueryvet // BigQuery Capacitor column-invariance requires SELECT * for baseline and partition-pruning dry-run probes
	return "SELECT * FROM " + quoteBQTableRef(ref)
}

func buildViewProbeFilterSQL(ref TableRef, candidates []ColumnMeta, probeYear int) string {
	preds := make([]string, 0, len(candidates))
	for _, col := range candidates {
		if pred := buildViewProbePredicate(col, probeYear); pred != "" {
			preds = append(preds, pred)
		}
	}

	//nolint:unqueryvet // BigQuery Capacitor column-invariance requires SELECT * for baseline and partition-pruning dry-run probes
	return "SELECT * FROM " + quoteBQTableRef(ref) + " WHERE " + strings.Join(preds, " AND ")
}

func buildViewProbePredicate(col ColumnMeta, probeYear int) string {
	quoted := quoteBQIdent(col.Name)
	switch normalizeTypeName(col.Type) {
	case "DATE":
		return fmt.Sprintf("%s = DATE '%04d-06-15'", quoted, probeYear)
	case "DATETIME":
		return fmt.Sprintf("%s = DATETIME '%04d-06-15 00:00:00'", quoted, probeYear)
	case "TIMESTAMP":
		return fmt.Sprintf("%s = TIMESTAMP '%04d-06-15 00:00:00 UTC'", quoted, probeYear)
	default:
		return ""
	}
}

func quoteBQTableRef(ref TableRef) string {
	return quoteBQIdent(ref.Project) + "." + quoteBQIdent(ref.Dataset) + "." + quoteBQIdent(ref.Table)
}

func quoteBQIdent(ident string) string {
	escaped := strings.ReplaceAll(ident, `\`, `\\`)
	escaped = strings.ReplaceAll(escaped, "`", "\\`")

	return "`" + escaped + "`"
}
