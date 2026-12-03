package lsp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/analysis"
)

const queryCostNotificationMethod = "bqpls/queryCost"

func (s *Server) onDryRunUpdate() {
	if s.engine != nil {
		s.engine.InvalidateCost()
	}

	s.triggerCostRefresh()
}

func (s *Server) triggerCostRefresh() {
	select {
	case s.costRefreshCh <- struct{}{}:
	default:
	}
}

func (s *Server) refreshOpenDocCosts(ctx context.Context, tr *Transport, cmdQueue *commandQueue) {
	done := make(chan struct{})
	if res := cmdQueue.Push(queuedMessage{
		itemKind: queueItemCostRefresh,
		done:     done,
	}); res != queuePushed {
		if res == queueFull {
			s.logger.WarnContext(ctx, "dropping cost refresh: command queue full", slog.Int("limit", cmdQueue.maxLen))
		}

		return
	}

	select {
	case <-done:
	case <-ctx.Done():
		return
	}

	s.sendCodeLensRefresh(ctx, tr)
}

func (s *Server) sendCodeLensRefresh(ctx context.Context, tr *Transport) {
	if ctx.Err() != nil || s.currentState() != stateInitialized || !s.codeLensRefreshSupport.Load() {
		return
	}

	refreshCtx, cancel := context.WithTimeout(ctx, semanticRefreshPeriod)
	defer cancel()

	if _, err := tr.SendRequest(refreshCtx, "workspace/codeLens/refresh", nil); err != nil && ctx.Err() == nil {
		s.logger.DebugContext(ctx, "codeLens/refresh request finished", slog.Any("error", err))
	}
}

func (s *Server) refreshAllOpenDocCostState(ctx context.Context, tr *Transport) {
	uris := s.snapshotOpenURIs()
	for _, uri := range uris {
		if ctx.Err() != nil || s.currentState() != stateInitialized {
			return
		}

		s.publishDocDiagnostics(ctx, tr, uri)
		s.publishDocCost(ctx, tr, uri)
	}
}

func (s *Server) publishDocCost(ctx context.Context, tr *Transport, uri string) {
	s.costMu.Lock()
	defer s.costMu.Unlock()

	version, contentGen, costKey, statusEnabled, wasPublished, ok := s.readDocCostState(uri)
	if !ok {
		return
	}

	payload, version, contentGen, ok := s.buildDocCostPayload(ctx, uri, version, contentGen, statusEnabled)
	if !ok {
		return
	}

	if !s.isDocCostStateCurrent(uri, version, contentGen, costKey, statusEnabled) {
		return
	}

	hasData := payload.Enabled && (len(payload.Statements) > 0 || payload.Status != analysis.CostStatusEmpty)
	if !hasData && !wasPublished {
		return
	}

	if err := tr.SendNotification(queryCostNotificationMethod, payload); err != nil {
		s.logger.DebugContext(ctx, "failed to publish query cost", slog.String("uri", uri), slog.Any("error", err))

		return
	}

	s.setDocCostPublished(uri, hasData)
}

func (s *Server) buildDocCostPayload(
	ctx context.Context,
	uri string,
	version int,
	contentGen uint64,
	statusEnabled bool,
) (*analysis.DocumentCostSummary, int, uint64, bool) {
	if !statusEnabled {
		return &analysis.DocumentCostSummary{
			URI:        uri,
			Version:    version,
			Enabled:    false,
			Statements: []analysis.StatementCostEstimate{},
		}, version, contentGen, true
	}

	snap, err := s.engine.Snapshot(uri)
	if err != nil {
		if !errors.Is(err, analysis.ErrDocumentNotOpen) && !errors.Is(err, context.Canceled) {
			s.logger.WarnContext(ctx, "cost snapshot failed", slog.String("uri", uri), slog.Any("error", err))
		}

		return nil, 0, 0, false
	}

	payload, err := snap.DocumentCost(ctx)
	if err != nil {
		if !errors.Is(err, analysis.ErrDocumentNotOpen) && !errors.Is(err, context.Canceled) {
			s.logger.WarnContext(ctx, "cost computation failed", slog.String("uri", uri), slog.Any("error", err))
		}

		return nil, 0, 0, false
	}

	snapVer := snap.Version()
	payload.Version = snapVer

	return payload, snapVer, snap.ContentGen(), true
}

func (s *Server) publishEmptyDocCost(ctx context.Context, tr *Transport, uri string) {
	s.costMu.Lock()
	defer s.costMu.Unlock()

	if err := tr.SendNotification(queryCostNotificationMethod, &analysis.DocumentCostSummary{
		URI:        uri,
		Enabled:    false,
		Statements: []analysis.StatementCostEstimate{},
	}); err != nil {
		s.logger.DebugContext(ctx, "failed to clear query cost on close", slog.String("uri", uri), slog.Any("error", err))
	}
}

func (s *Server) readDocCostState(uri string) (version int, contentGen uint64, costKey string, statusEnabled, wasPublished, ok bool) {
	s.docsMu.RLock()
	doc, exists := s.docs[uri]
	if exists {
		version = doc.version
		contentGen = doc.contentGen
		costKey = doc.costKey
		statusEnabled = doc.costStatusBarEnabled
		wasPublished = doc.hasPublishedCost
	}
	s.docsMu.RUnlock()

	return version, contentGen, costKey, statusEnabled, wasPublished, exists
}

func (s *Server) setDocCostPublished(uri string, published bool) {
	s.docsMu.Lock()
	if cur, exists := s.docs[uri]; exists {
		cur.hasPublishedCost = published
	}
	s.docsMu.Unlock()
}

func (s *Server) isDocCostStateCurrent(uri string, version int, contentGen uint64, costKey string, statusEnabled bool) bool {
	s.docsMu.RLock()
	cur, ok := s.docs[uri]
	genMatch := cur != nil && (cur.contentGen == 0 || contentGen == 0 || cur.contentGen == contentGen)
	current := ok && cur.version == version && genMatch && cur.costKey == costKey && cur.costStatusBarEnabled == statusEnabled
	s.docsMu.RUnlock()

	return current
}

func (s *Server) prepareCodeLens(
	raw json.RawMessage,
) (func(context.Context, *Transport) (any, *ResponseError), *ResponseError) {
	params, rpcErr := decodeParams[CodeLensParams](raw)
	if rpcErr != nil {
		return nil, rpcErr
	}

	snap, err := s.engine.Snapshot(params.TextDocument.URI)
	if err != nil {
		return nil, mapAnalysisError(err)
	}

	return func(ctx context.Context, _ *Transport) (any, *ResponseError) {
		lenses, err := snap.CodeLenses(ctx)
		if err != nil {
			return nil, mapAnalysisError(err)
		}

		if lenses == nil {
			return []analysis.CodeLens{}, nil
		}

		return lenses, nil
	}, nil
}

func (s *Server) prepareRefreshCost(
	raw json.RawMessage,
) (func(context.Context, *Transport) (any, *ResponseError), *ResponseError) {
	params, rpcErr := decodeParams[RefreshCostParams](raw)
	if rpcErr != nil {
		return nil, rpcErr
	}

	uri := params.TextDocument.URI
	snap, err := s.engine.Snapshot(uri)
	if err != nil {
		return nil, mapAnalysisError(err)
	}

	// Cancel any pending debounce timer and enqueue dry runs synchronously on
	// the dispatcher before any later didChange can schedule a newer timer.
	s.cancelDryRunTimer(uri)
	enqueued := s.triggerDryRunForSnapshot(snap, true)

	return func(ctx context.Context, _ *Transport) (any, *ResponseError) {
		summary, err := snap.DocumentCost(ctx)
		if err != nil {
			return nil, mapAnalysisError(err)
		}

		if !enqueued {
			s.triggerCostRefresh()
		}

		return summary, nil
	}, nil
}

func (s *Server) scheduleDryRun(uri string, immediate bool) {
	s.docsMu.RLock()
	doc, ok := s.docs[uri]
	debounceMs := 0
	if ok {
		debounceMs = doc.costDryRunDebounceMs
	}
	s.docsMu.RUnlock()

	if !ok {
		return
	}

	if immediate || debounceMs <= 0 {
		s.cancelDryRunTimer(uri)
		s.triggerDryRunForURI(uri)

		return
	}

	delay := time.Duration(debounceMs) * time.Millisecond

	s.dryRunTimersMu.Lock()
	if s.dryRunTimersClosed {
		s.dryRunTimersMu.Unlock()

		return
	}

	if prev, exists := s.dryRunTimers[uri]; exists {
		delete(s.dryRunTimers, uri)
		if prev.Stop() {
			s.dryRunTimersWG.Done()
		}
	}

	s.dryRunTimersWG.Add(1)
	var timer *time.Timer
	timer = time.AfterFunc(delay, func() {
		defer s.dryRunTimersWG.Done()

		s.dryRunTimersMu.Lock()
		if s.dryRunTimers[uri] == timer {
			delete(s.dryRunTimers, uri)
		}
		closed := s.dryRunTimersClosed
		s.dryRunTimersMu.Unlock()

		if closed || s.isClosed() {
			return
		}

		s.triggerDryRunForURI(uri)
	})
	s.dryRunTimers[uri] = timer
	s.dryRunTimersMu.Unlock()
}

func (s *Server) cancelDryRunTimer(uri string) {
	s.dryRunTimersMu.Lock()
	if timer, exists := s.dryRunTimers[uri]; exists {
		delete(s.dryRunTimers, uri)
		if timer.Stop() {
			s.dryRunTimersWG.Done()
		}
	}
	s.dryRunTimersMu.Unlock()
}

func (s *Server) cancelAllDryRunTimers() {
	s.dryRunTimersMu.Lock()
	s.dryRunTimersClosed = true
	for uri, timer := range s.dryRunTimers {
		delete(s.dryRunTimers, uri)
		if timer.Stop() {
			s.dryRunTimersWG.Done()
		}
	}
	s.dryRunTimersMu.Unlock()
}

func (s *Server) triggerDryRunForSnapshot(snap *analysis.Snapshot, force bool) bool {
	if snap == nil || s.currentState() != stateInitialized {
		return false
	}

	store := snap.Store()
	if store == nil {
		store = s.defaultStore
	}
	if store == nil {
		return false
	}

	project, dataset, targets, ok := snap.DryRunTargetSpecs()
	if !ok || len(targets) == 0 {
		return false
	}

	enqueued := false
	for _, target := range targets {
		if store.RequestDryRun(project, dataset, target.SQL, force, target.ReferencedTables...) {
			enqueued = true
		}
	}

	return enqueued
}

func (s *Server) triggerDryRunForURI(uri string) {
	if s.currentState() != stateInitialized {
		return
	}

	store := s.storeForURI(uri)
	if store == nil {
		return
	}

	project, dataset, targets, ok := s.engine.DryRunTargetSpecs(uri)
	if !ok || len(targets) == 0 {
		return
	}

	for _, target := range targets {
		store.RequestDryRun(project, dataset, target.SQL, false, target.ReferencedTables...)
	}
}

func (s *Server) storeForURI(uri string) *catalog.Store {
	s.docsMu.RLock()
	doc, ok := s.docs[uri]
	var store *catalog.Store
	if ok {
		store = doc.store
	}
	s.docsMu.RUnlock()

	if store != nil {
		return store
	}

	return s.defaultStore
}

func docCostStatusEnabled(opts *bqconfig.LSPOptions) bool {
	return opts == nil || (opts.CostEstimationEnabled && opts.CostStatusBarEnabled)
}

func costConfigKey(opts *bqconfig.LSPOptions) string {
	if opts == nil {
		return ""
	}

	return fmt.Sprintf(
		"%t\x00%t\x00%t\x00%t\x00%s\x00%d\x00%.6f\x00%.6f\x00%s\x00%d",
		opts.CostEstimationEnabled,
		opts.CostCodeLensEnabled,
		opts.CostStatusBarEnabled,
		opts.CostHoverEnabled,
		opts.CostDiagnosticSeverity,
		opts.CostWarningThresholdBytes,
		opts.CostWarningThresholdUSD,
		opts.CostPricePerTiBUSD,
		opts.CostCurrencySymbol,
		opts.CostDryRunDebounceMs,
	)
}
