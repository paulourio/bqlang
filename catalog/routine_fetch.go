package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"time"
)

const (
	// routineQueueSize bounds the routine fetches waiting for the worker; a
	// lookup past it is not queued and retried at the next lookup.
	routineQueueSize = 32
	// maxCachedRoutines caps the routine cache. Expired entries leave first; a
	// full cache of fresh entries keeps them and caches no new routine until
	// one expires, warning once.
	maxCachedRoutines = 512
)

// RoutineMeta is what routines.get tells about a BigQuery routine, carrying
// its kind and declared argument signature for CALL validation.
type RoutineMeta struct {
	Ref TableRef `json:"ref"`
	// RoutineType is the API's routineType, such as PROCEDURE,
	// SCALAR_FUNCTION, or TABLE_VALUED_FUNCTION.
	RoutineType string `json:"routineType,omitempty"`
	// Args lists the routine's declared parameters in positional order.
	Args []RoutineArg `json:"args,omitempty"`
}

type routineCacheEntry struct {
	meta      *RoutineMeta
	fetchedAt time.Time
	static    bool
}

// routineJSON is the subset of a routines.get response that RoutineMeta reads.
type routineJSON struct {
	RoutineType string `json:"routineType"`
	Arguments   []struct {
		Name         string           `json:"name"`
		ArgumentKind string           `json:"argumentKind"`
		Mode         string           `json:"mode"`
		DataType     *standardSQLType `json:"dataType"`
	} `json:"arguments"`
}

// DecodeRoutineJSON reads a routines.get response for ref.
func DecodeRoutineJSON(data []byte, ref TableRef) (*RoutineMeta, error) {
	var raw routineJSON
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("%w: decode routine %s: %w", ErrAPIError, ref.FullName(), err)
	}

	meta := &RoutineMeta{
		Ref:         ref,
		RoutineType: strings.ToUpper(raw.RoutineType),
		Args:        make([]RoutineArg, 0, len(raw.Arguments)),
	}

	for _, arg := range raw.Arguments {
		ra := RoutineArg{Name: arg.Name}
		if !strings.EqualFold(arg.ArgumentKind, "ANY_TYPE") && arg.DataType != nil && !arg.DataType.isUnspecified() {
			// An untyped ARRAY without arrayElementType cannot be mapped to a
			// concrete ARRAY<T> without guessing STRING; leave as ANY TYPE.
			if !strings.EqualFold(strings.TrimSpace(arg.DataType.TypeKind), "ARRAY") ||
				(arg.DataType.ArrayElementType != nil && !arg.DataType.ArrayElementType.isUnspecified()) {
				col := arg.DataType.column(arg.Name)
				ra.Type = &col
			}
		}

		meta.Args = append(meta.Args, ra)
	}

	return meta, nil
}

func cloneRoutineMeta(meta *RoutineMeta) *RoutineMeta {
	if meta == nil {
		return nil
	}

	cp := *meta
	if len(meta.Args) > 0 {
		cp.Args = make([]RoutineArg, len(meta.Args))
		for i, arg := range meta.Args {
			cp.Args[i] = arg
			if arg.Type != nil {
				col := cloneColumn(*arg.Type)
				cp.Args[i].Type = &col
			}
		}
	}

	return &cp
}

// FetchRoutine retrieves a routine's type and declared arguments via routines.get.
func (c *RestClient) FetchRoutine(ctx context.Context, ref TableRef) (*RoutineMeta, error) {
	if !ref.IsComplete() {
		return nil, fmt.Errorf("%w: %q", ErrInvalidTableRef, ref.FullName())
	}

	val, err := c.doFlight(ctx, "routine:"+ref.FullName(), func(flightCtx context.Context) (any, error) {
		endpoint := fmt.Sprintf(
			"%sprojects/%s/datasets/%s/routines/%s",
			c.baseURL,
			url.PathEscape(ref.Project),
			url.PathEscape(ref.Dataset),
			url.PathEscape(ref.Table),
		)

		body, err := c.doGET(flightCtx, endpoint)
		if err != nil {
			return nil, err
		}

		return DecodeRoutineJSON(body, ref)
	})
	if err != nil {
		return nil, err
	}

	meta, ok := val.(*RoutineMeta)
	if !ok {
		return nil, fmt.Errorf("%w: unexpected result type %T", ErrAPIError, val)
	}

	return cloneRoutineMeta(meta), nil
}

// GetRoutine returns the cached metadata of the routine ref names, resolved
// against the default project and dataset. On a miss it queues a routines.get
// fetch when the BigQuery API is enabled and returns false immediately; the
// update subscribers are notified when the fetch completes. It never blocks.
func (s *Store) GetRoutine(ref TableRef) (*RoutineMeta, bool) {
	ref = ref.WithDefaults(s.opts.DefaultProject, s.opts.DefaultDataset)
	if !ref.IsComplete() {
		return nil, false
	}

	key := strings.ToLower(ref.FullName())
	now := s.now()

	s.mu.RLock()
	if e, ok := s.routines[key]; ok && !s.routineExpiredLocked(e, now) {
		s.mu.RUnlock()

		return e.meta, true
	}

	if !s.opts.BigQueryAPIEnabled || s.closed {
		s.mu.RUnlock()

		return nil, false
	}

	if _, pending := s.routinePending[key]; pending {
		s.mu.RUnlock()

		return nil, false
	}

	if neg, ok := s.routineNeg[key]; ok && now.Before(neg.retryAt) {
		s.mu.RUnlock()

		return nil, false
	}
	s.mu.RUnlock()

	s.mu.Lock()
	if e, ok := s.routines[key]; ok && !s.routineExpiredLocked(e, now) {
		s.mu.Unlock()

		return e.meta, true
	}

	queue := s.opts.BigQueryAPIEnabled && !s.closed
	if _, pending := s.routinePending[key]; pending {
		queue = false
	}

	if neg, ok := s.routineNeg[key]; ok && now.Before(neg.retryAt) {
		queue = false
	}

	if queue {
		s.routinePending[key] = struct{}{}
	}
	s.mu.Unlock()

	if !queue {
		return nil, false
	}

	select {
	case s.routineCh <- ref:
		s.routineQueueFullWarned.Store(false)
	default:
		s.mu.Lock()
		delete(s.routinePending, key)
		s.mu.Unlock()
		s.warnRoutineQueueFull(ref)
	}

	return nil, false
}

// PutRoutine inserts or updates meta in the store's in-memory routine cache.
func (s *Store) PutRoutine(meta *RoutineMeta) {
	if meta == nil {
		return
	}

	ref := meta.Ref.WithDefaults(s.opts.DefaultProject, s.opts.DefaultDataset)
	if !ref.IsComplete() {
		return
	}

	cp := cloneRoutineMeta(meta)
	cp.Ref = ref

	key := strings.ToLower(ref.FullName())
	now := s.now()

	s.mu.Lock()
	delete(s.routineNeg, key)
	delete(s.routineNotFound, key)
	s.putRoutineLocked(key, cp, now, true)
	s.mu.Unlock()
}

// MarkRoutineNotFound records ref as confirmed absent (HTTP 404) in the
// store's in-memory routine cache so offline workers can distinguish missing
// procedures from unprefetched ones.
func (s *Store) MarkRoutineNotFound(ref TableRef) {
	ref = ref.WithDefaults(s.opts.DefaultProject, s.opts.DefaultDataset)
	if !ref.IsComplete() {
		return
	}

	key := strings.ToLower(ref.FullName())

	s.mu.Lock()
	delete(s.routines, key)
	s.routineCacheFullWarned = false
	s.routineNotFound[key] = time.Time{}
	s.mu.Unlock()
}

// IsRoutinePending reports whether an asynchronous fetch for routine ref is
// currently queued or in flight.
func (s *Store) IsRoutinePending(ref TableRef) bool {
	ref = ref.WithDefaults(s.opts.DefaultProject, s.opts.DefaultDataset)
	key := strings.ToLower(ref.FullName())

	s.mu.RLock()
	_, ok := s.routinePending[key]
	s.mu.RUnlock()

	return ok
}

// IsRoutineNotFound reports whether a recent routines.get call (or
// MarkRoutineNotFound) confirmed that ref does not exist (HTTP 404) and its
// negative backoff has not expired.
func (s *Store) IsRoutineNotFound(ref TableRef) bool {
	ref = ref.WithDefaults(s.opts.DefaultProject, s.opts.DefaultDataset)
	if !ref.IsComplete() {
		return false
	}

	key := strings.ToLower(ref.FullName())
	now := s.now()

	s.mu.RLock()
	retryAt, ok := s.routineNotFound[key]
	s.mu.RUnlock()

	return ok && (retryAt.IsZero() || now.Before(retryAt))
}

// WaitForRoutine returns the routine's cached metadata immediately if the store
// has it, or queues a routines.get fetch and waits up to maxWait (or until ctx
// ends) for it to complete. It never waits when the BigQuery API is disabled or
// no fetch is pending.
func (s *Store) WaitForRoutine(ctx context.Context, ref TableRef, maxWait time.Duration) (*RoutineMeta, bool) {
	if meta, ok := s.GetRoutine(ref); ok || maxWait <= 0 {
		return meta, ok
	}

	ref = ref.WithDefaults(s.opts.DefaultProject, s.opts.DefaultDataset)
	key := strings.ToLower(ref.FullName())

	timer := time.NewTimer(maxWait)
	defer timer.Stop()

	for {
		now := s.now()

		s.mu.RLock()
		e, cached := s.routines[key]
		fresh := cached && !s.routineExpiredLocked(e, now)
		_, pending := s.routinePending[key]
		ch := s.fetchDoneCh
		closed := s.closed
		s.mu.RUnlock()

		if fresh {
			return e.meta, true
		}

		if !pending || closed || ch == nil {
			return nil, false
		}

		select {
		case <-ctx.Done():
			return nil, false
		case <-timer.C:
			return nil, false
		case <-ch:
		}
	}
}

func (s *Store) warnRoutineQueueFull(ref TableRef) {
	if s.routineQueueFullWarned.CompareAndSwap(false, true) {
		s.logger.LogAttrs(context.Background(), slog.LevelWarn,
			"bigquery routine fetch queue is full; the routine is fetched on a later lookup",
			slog.String("routine", ref.FullName()), slog.Int("queue_size", routineQueueSize))
	}
}

func (s *Store) routineExpiredLocked(e routineCacheEntry, now time.Time) bool {
	if e.static {
		return false
	}

	if s.isStaleFetch(e.fetchedAt) {
		return true
	}

	ttl := s.ttlForProject(e.meta.Ref.Project)

	return ttl > 0 && now.Sub(e.fetchedAt) > ttl
}

func (s *Store) runRoutineWorker() {
	defer s.wg.Done()

	for {
		select {
		case <-s.ctx.Done():
			return
		case ref := <-s.routineCh:
			if s.ctx.Err() != nil {
				return
			}

			s.processRoutineFetch(ref)
		}
	}
}

func (s *Store) processRoutineFetch(ref TableRef) {
	fetchStarted := s.fetchStartTime()
	meta, err := s.rest.FetchRoutine(s.ctx, ref)
	key := strings.ToLower(ref.FullName())
	now := s.now()

	s.mu.Lock()
	delete(s.routinePending, key)

	notify := false

	switch {
	case err == nil && meta != nil:
		delete(s.routineNeg, key)
		delete(s.routineNotFound, key)
		s.putRoutineLocked(key, meta, fetchStarted, false)
		notify = true
	case !errors.Is(err, context.Canceled):
		recordNegBackoff(s.routineNeg, key, now)

		if errors.Is(err, ErrTableNotFound) {
			if existing, existed := s.routines[key]; existed && !existing.static {
				delete(s.routines, key)
				s.routineCacheFullWarned = false
			}

			if neg, ok := s.routineNeg[key]; ok {
				s.routineNotFound[key] = neg.retryAt
			}
		}

		notify = true

		s.logger.Warn("bigquery routine metadata fetch failed", slog.String("routine", ref.FullName()), slog.Any("error", err))
	}

	subs := s.snapshotUpdateSubscribersLocked()
	closed := s.closed
	s.broadcastFetchDoneLocked()
	s.mu.Unlock()

	if notify && !closed && s.ctx.Err() == nil {
		notifyUpdateSubscribers(subs, ref)
	}
}

// putRoutineLocked caches meta, dropping expired entries first. A full cache
// of fresh entries keeps them, caches nothing and warns once until it has
// room again.
func (s *Store) putRoutineLocked(key string, meta *RoutineMeta, fetchedAt time.Time, static bool) {
	now := s.now()
	if _, ok := s.routines[key]; !ok && len(s.routines) >= maxCachedRoutines {
		for k, e := range s.routines {
			if s.routineExpiredLocked(e, now) {
				delete(s.routines, k)
			}
		}
	}

	if _, ok := s.routines[key]; !ok && len(s.routines) >= maxCachedRoutines {
		if !s.routineCacheFullWarned {
			s.routineCacheFullWarned = true
			s.logger.Warn("routine metadata cache is full; further routines are not cached until older ones expire",
				slog.Int("limit", maxCachedRoutines), slog.String("routine", meta.Ref.FullName()))
		}

		return
	}

	s.routineCacheFullWarned = false
	s.routines[key] = routineCacheEntry{meta: meta, fetchedAt: fetchedAt, static: static}
}
