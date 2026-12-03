package catalog

import (
	"context"
	"encoding/json"
	"fmt"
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
	return s.routines.getOrQueue(s, ref)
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
	delete(s.routines.neg, key)
	s.routines.putLocked(s, key, ref, cp, now, true)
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
	now := s.now()

	s.mu.Lock()
	delete(s.routines.entries, key)
	s.routines.fullWarned = false
	markNegNotFound(s.routines.neg, key, now)
	s.mu.Unlock()
}

// IsRoutinePending reports whether an asynchronous fetch for routine ref is
// currently queued or in flight.
func (s *Store) IsRoutinePending(ref TableRef) bool {
	return s.routines.isPending(s, ref)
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
	found := isNegNotFound(s.routines.neg, key, now)
	s.mu.RUnlock()

	return found
}

// WaitForRoutine returns the routine's cached metadata immediately if the store
// has it, or queues a routines.get fetch and waits up to maxWait (or until ctx
// ends) for it to complete. It never waits when the BigQuery API is disabled or
// no fetch is pending.
func (s *Store) WaitForRoutine(ctx context.Context, ref TableRef, maxWait time.Duration) (*RoutineMeta, bool) {
	return s.routines.wait(ctx, s, ref, maxWait)
}

func (s *Store) runRoutineWorker() {
	s.routines.runWorker(
		s,
		s.rest.FetchRoutine,
		func(m *RoutineMeta) bool { return m != nil },
		entityFetchPolicy{trackNotFound: true, notifyAlways: true},
	)
}
