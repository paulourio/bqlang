package lsp

import (
	"errors"
	"log/slog"
	"slices"
	"time"

	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/analysis"
	"github.com/paulourio/bqlang/internal/syntax"
)

const (
	defaultSemanticRecheckDelay    = 2 * time.Second
	maxSemanticRechecksPerAnalysis = 16
)

type semanticRecheckEntry struct {
	timer        *time.Timer
	contentGen   uint64
	thresholdSec int
	store        *catalog.Store
	armed        []armedSemanticFailure
}

type armedSemanticFailure struct {
	origSpan syntax.ByteSpan
	messages []string
}

type docRecheckState struct {
	version         int
	contentGen      uint64
	diagEnabled     bool
	thresholdSec    int
	recheckedGen    uint64
	recheckedSpans  []syntax.ByteSpan
	recheckedCount  int
	recheckedCapped bool
	store           *catalog.Store
}

func hasSemanticAnalysisDiag(diags []analysis.Diagnostic) bool {
	for i := range diags {
		if diags[i].Code == analysis.DiagCodeSemantic {
			return true
		}
	}

	return false
}

func (s *Server) semanticRecheckDelay() time.Duration {
	if d := time.Duration(s.recheckDelayNs.Load()); d > 0 {
		return d
	}

	return defaultSemanticRecheckDelay
}

func (s *Server) readDocRecheckState(uri string) (docRecheckState, bool) {
	s.docsMu.RLock()
	doc, ok := s.docs[uri]
	var st docRecheckState
	if ok {
		st = docRecheckState{
			version:         doc.version,
			contentGen:      doc.contentGen,
			diagEnabled:     doc.diagnosticsEnabled,
			thresholdSec:    doc.semanticRecheckAfterSeconds,
			recheckedGen:    doc.recheckedGen,
			recheckedSpans:  slices.Clone(doc.recheckedSpans),
			recheckedCount:  doc.recheckedCount,
			recheckedCapped: doc.recheckedCapped,
			store:           doc.store,
		}
	}
	s.docsMu.RUnlock()

	return st, ok
}

func (s *Server) resolveRecheckStore(snap *analysis.Snapshot, docStore *catalog.Store) *catalog.Store {
	if snap != nil && snap.Store() != nil {
		return snap.Store()
	}

	if docStore != nil {
		return docStore
	}

	return s.defaultStore
}

func buildArmedSemanticFailures(failures []analysis.StatementSemanticFailure) []armedSemanticFailure {
	armed := make([]armedSemanticFailure, 0, len(failures))
	for _, f := range failures {
		if len(f.ReadTables) == 0 || len(f.Messages) == 0 {
			continue
		}

		armed = append(armed, armedSemanticFailure{
			origSpan: f.OrigSpan,
			messages: slices.Clone(f.Messages),
		})
	}

	return armed
}

func armedFailuresEqual(a, b []armedSemanticFailure) bool {
	if len(a) != len(b) {
		return false
	}

	for i := range a {
		if a[i].origSpan != b[i].origSpan || !slices.Equal(a[i].messages, b[i].messages) {
			return false
		}
	}

	return true
}

func filterUncheckedFailures(
	failures []analysis.StatementSemanticFailure,
	checkedSpans []syntax.ByteSpan,
) []analysis.StatementSemanticFailure {
	if len(checkedSpans) == 0 {
		return failures
	}

	out := make([]analysis.StatementSemanticFailure, 0, len(failures))
	for _, f := range failures {
		if !slices.Contains(checkedSpans, f.OrigSpan) {
			out = append(out, f)
		}
	}

	return out
}

func (s *Server) scheduleSemanticRecheck(uri string, fromCatalogUpdate bool) {
	st, ok := s.readDocRecheckState(uri)
	if !ok || !st.diagEnabled || st.thresholdSec <= 0 {
		s.cancelSemanticRecheckTimer(uri)

		return
	}

	snap, err := s.engine.Snapshot(uri)
	if err != nil || snap.Version() != st.version || (st.contentGen != 0 && snap.ContentGen() != st.contentGen) {
		return
	}
	contentGen := snap.ContentGen()
	store := s.resolveRecheckStore(snap, st.store)
	failures := snap.SemanticFailures()

	if fromCatalogUpdate {
		failures = s.filterCatalogUpdateFailures(st, contentGen, store, failures)
		if len(failures) == 0 {
			return
		}
	}

	armed := buildArmedSemanticFailures(failures)
	if len(armed) == 0 {
		if !fromCatalogUpdate {
			s.cancelSemanticRecheckTimer(uri)
		}

		return
	}

	s.armSemanticRecheckTimer(uri, st.version, contentGen, st.thresholdSec, store, armed)
}

func (s *Server) filterCatalogUpdateFailures(
	st docRecheckState,
	contentGen uint64,
	store *catalog.Store,
	failures []analysis.StatementSemanticFailure,
) []analysis.StatementSemanticFailure {
	if store == nil {
		return nil
	}

	if contentGen != 0 && st.recheckedGen == contentGen {
		if st.recheckedCapped || st.recheckedCount >= maxSemanticRechecksPerAnalysis {
			return nil
		}

		failures = filterUncheckedFailures(failures, st.recheckedSpans)
	}

	if len(failures) == 0 || !hasEligibleRecheckCandidate(store, failures, time.Duration(st.thresholdSec)*time.Second) {
		return nil
	}

	return failures
}

func hasEligibleRecheckCandidate(
	store *catalog.Store,
	failures []analysis.StatementSemanticFailure,
	minAge time.Duration,
) bool {
	for _, f := range failures {
		for _, ref := range f.ReadTables {
			if store.CanRecheckTable(ref, minAge) {
				return true
			}
		}
	}

	return false
}

func (s *Server) armSemanticRecheckTimer(
	uri string,
	version int,
	contentGen uint64,
	thresholdSec int,
	store *catalog.Store,
	armed []armedSemanticFailure,
) {
	delay := s.semanticRecheckDelay()

	s.recheckTimersMu.Lock()
	if s.recheckTimersClosed {
		s.recheckTimersMu.Unlock()

		return
	}

	if prev, exists := s.recheckTimers[uri]; exists {
		if prev.contentGen == contentGen &&
			prev.thresholdSec == thresholdSec &&
			prev.store == store &&
			armedFailuresEqual(prev.armed, armed) {
			s.recheckTimersMu.Unlock()

			return
		}

		delete(s.recheckTimers, uri)
		if prev.timer.Stop() {
			s.recheckTimersWG.Done()
		}
	}

	s.recheckTimersWG.Add(1)
	entry := &semanticRecheckEntry{
		contentGen:   contentGen,
		thresholdSec: thresholdSec,
		store:        store,
		armed:        armed,
	}
	entry.timer = time.AfterFunc(delay, func() {
		defer s.recheckTimersWG.Done()

		s.recheckTimersMu.Lock()
		if s.recheckTimers[uri] == entry {
			delete(s.recheckTimers, uri)
		}
		closed := s.recheckTimersClosed
		s.recheckTimersMu.Unlock()

		if closed || s.isClosed() {
			return
		}

		s.runSemanticRecheck(uri, version, contentGen, thresholdSec, armed)
	})
	s.recheckTimers[uri] = entry
	s.recheckTimersMu.Unlock()
}

func (s *Server) cancelSemanticRecheckTimer(uri string) {
	s.recheckTimersMu.Lock()
	if entry, exists := s.recheckTimers[uri]; exists {
		delete(s.recheckTimers, uri)
		if entry.timer.Stop() {
			s.recheckTimersWG.Done()
		}
	}
	s.recheckTimersMu.Unlock()
}

func (s *Server) cancelAllSemanticRecheckTimers() {
	s.recheckTimersMu.Lock()
	s.recheckTimersClosed = true
	for uri, entry := range s.recheckTimers {
		delete(s.recheckTimers, uri)
		if entry.timer.Stop() {
			s.recheckTimersWG.Done()
		}
	}
	s.recheckTimersMu.Unlock()
}

func (s *Server) runSemanticRecheck(
	uri string,
	version int,
	contentGen uint64,
	thresholdSec int,
	armed []armedSemanticFailure,
) {
	if s.isClosed() || s.currentState() != stateInitialized || thresholdSec <= 0 {
		return
	}

	st, ok := s.readDocRecheckState(uri)
	genMatch := st.contentGen == 0 || contentGen == 0 || st.contentGen == contentGen
	if !ok || st.version != version || !genMatch || !st.diagEnabled || st.thresholdSec != thresholdSec {
		return
	}

	priorCount := 0
	if contentGen != 0 && st.recheckedGen == contentGen {
		if st.recheckedCapped || st.recheckedCount >= maxSemanticRechecksPerAnalysis {
			return
		}
		priorCount = st.recheckedCount
	}

	snap, err := s.engine.Snapshot(uri)
	if err != nil || snap.Version() != version || snap.ContentGen() != contentGen || !s.isDocAtVersion(uri, version, contentGen) {
		return
	}

	store := s.resolveRecheckStore(snap, st.store)
	if store == nil {
		return
	}

	refs, matchedSpans := collectPersistentFailureReadTables(store, armed, snap.SemanticFailures())
	if len(refs) == 0 {
		return
	}

	budget := maxSemanticRechecksPerAnalysis - priorCount
	s.executeSemanticRecheckPass(
		uri, version, contentGen, store, refs, matchedSpans, budget,
		time.Duration(thresholdSec)*time.Second,
	)
}

func (s *Server) executeSemanticRecheckPass(
	uri string,
	version int,
	contentGen uint64,
	store *catalog.Store,
	refs []catalog.TableRef,
	matchedSpans []syntax.ByteSpan,
	budget int,
	minAge time.Duration,
) {
	rechecked := 0
	skippedByCap := 0
	hitQueueFull := false
	var evictedRefs []catalog.TableRef

	for _, ref := range refs {
		if s.isClosed() || !s.isDocAtVersion(uri, version, contentGen) {
			return
		}

		if rechecked >= budget {
			if store.CanRecheckTable(ref, minAge) {
				skippedByCap++
			}

			continue
		}

		stats, err := store.RecheckTable(ref, minAge)
		if err != nil {
			if s.handleSemanticRecheckError(uri, ref, err) {
				hitQueueFull = errors.Is(err, catalog.ErrFetchQueueFull)

				break
			}

			continue
		}

		if stats.Queued > 0 || stats.Evicted > 0 {
			rechecked++
		}
		if stats.Evicted > 0 {
			evictedRefs = append(evictedRefs, ref)
		}
	}

	s.finishSemanticRecheckPass(uri, contentGen, matchedSpans, rechecked, skippedByCap, hitQueueFull, evictedRefs)
}

func (s *Server) finishSemanticRecheckPass(
	uri string,
	contentGen uint64,
	matchedSpans []syntax.ByteSpan,
	rechecked, skippedByCap int,
	hitQueueFull bool,
	evictedRefs []catalog.TableRef,
) {
	if !hitQueueFull {
		s.recordDocRecheckProgress(uri, contentGen, matchedSpans, rechecked, skippedByCap > 0)
	}

	if skippedByCap > 0 {
		s.logger.Warn("semantic metadata recheck reached per-analysis limit; remaining stale tables were skipped",
			slog.String("uri", uri),
			slog.Int("limit", maxSemanticRechecksPerAnalysis),
			slog.Int("skipped", skippedByCap))
	}

	for _, ref := range evictedRefs {
		s.onCatalogUpdate(ref)
	}
}

// handleSemanticRecheckError logs a non-fatal RecheckTable error and reports
// whether the current recheck pass should stop immediately.
func (s *Server) handleSemanticRecheckError(uri string, ref catalog.TableRef, err error) bool {
	if errors.Is(err, catalog.ErrFetchQueueFull) {
		s.logger.Debug("semantic metadata recheck skipped: fetch queue full",
			slog.String("uri", uri),
			slog.String("table", ref.FullName()),
			slog.Any("error", err))

		return true
	}

	if errors.Is(err, catalog.ErrStoreClosed) {
		return true
	}

	s.logger.Debug("semantic metadata recheck failed",
		slog.String("uri", uri),
		slog.String("table", ref.FullName()),
		slog.Any("error", err))

	return false
}

func (s *Server) recordDocRecheckProgress(
	uri string,
	contentGen uint64,
	spans []syntax.ByteSpan,
	rechecked int,
	capped bool,
) {
	s.docsMu.Lock()
	if doc, exists := s.docs[uri]; exists && (doc.contentGen == 0 || doc.contentGen == contentGen) {
		if doc.recheckedGen != contentGen {
			doc.resetRecheckState()
			doc.recheckedGen = contentGen
		}
		for _, sp := range spans {
			if !slices.Contains(doc.recheckedSpans, sp) {
				doc.recheckedSpans = append(doc.recheckedSpans, sp)
			}
		}
		doc.recheckedCount += rechecked
		if capped {
			doc.recheckedCapped = true
		}
	}
	s.docsMu.Unlock()
}

func collectPersistentFailureReadTables(
	store *catalog.Store,
	armed []armedSemanticFailure,
	curFailures []analysis.StatementSemanticFailure,
) ([]catalog.TableRef, []syntax.ByteSpan) {
	if len(curFailures) == 0 {
		return nil, nil
	}

	armedBySpan := make(map[syntax.ByteSpan][]string, len(armed))
	for _, af := range armed {
		armedBySpan[af.origSpan] = af.messages
	}

	defProj := store.DefaultProject()
	defDS := store.DefaultDataset()
	seen := make(map[string]struct{})
	var (
		out   []catalog.TableRef
		spans []syntax.ByteSpan
	)

	for _, cf := range curFailures {
		prevMsgs := armedBySpan[cf.OrigSpan]
		if !hasCommonMessage(cf.Messages, prevMsgs) {
			continue
		}

		spans = append(spans, cf.OrigSpan)
		for _, ref := range cf.ReadTables {
			resolved := ref.WithDefaults(defProj, defDS)
			key := resolved.NormalizedKey()
			if key == "" {
				continue
			}

			if _, dup := seen[key]; dup {
				continue
			}

			seen[key] = struct{}{}
			out = append(out, resolved)
		}
	}

	return out, spans
}

func hasCommonMessage(a, b []string) bool {
	for _, m := range a {
		if slices.Contains(b, m) {
			return true
		}
	}

	return false
}
