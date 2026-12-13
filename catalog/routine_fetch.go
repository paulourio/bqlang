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
// its kind, declared argument signature, and return schema.
type RoutineMeta struct {
	Ref TableRef `json:"ref"`
	// RoutineType is the API's routineType, such as PROCEDURE,
	// SCALAR_FUNCTION, AGGREGATE_FUNCTION, or TABLE_VALUED_FUNCTION.
	RoutineType string `json:"routineType,omitempty"`
	// Args lists the routine's declared parameters in positional order.
	Args []RoutineArg `json:"args,omitempty"`
	// ReturnType is the declared return type of a SCALAR_FUNCTION or
	// AGGREGATE_FUNCTION, when present.
	ReturnType *ColumnMeta `json:"returnType,omitempty"`
	// ReturnColumns lists the declared output columns of a
	// TABLE_VALUED_FUNCTION, when present.
	ReturnColumns []ColumnMeta `json:"returnColumns,omitempty"`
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
	ReturnType      *standardSQLType `json:"returnType"`
	ReturnTableType *struct {
		Columns []struct {
			Name string           `json:"name"`
			Type *standardSQLType `json:"type"`
		} `json:"columns"`
	} `json:"returnTableType"`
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
		meta.Args = append(meta.Args, decodeRoutineArg(arg.Name, arg.ArgumentKind, arg.DataType))
	}

	if col, ok := decodeConcreteSQLType("", raw.ReturnType); ok {
		meta.ReturnType = &col
	}

	if raw.ReturnTableType != nil && len(raw.ReturnTableType.Columns) > 0 {
		meta.ReturnColumns = make([]ColumnMeta, 0, len(raw.ReturnTableType.Columns))
		for _, c := range raw.ReturnTableType.Columns {
			if c.Name == "" {
				continue
			}
			if col, ok := decodeConcreteSQLType(c.Name, c.Type); ok {
				meta.ReturnColumns = append(meta.ReturnColumns, col)
			}
		}
	}

	return meta, nil
}

func decodeRoutineArg(name, kind string, dt *standardSQLType) RoutineArg {
	ra := RoutineArg{Name: name}
	if strings.EqualFold(kind, "ANY_TABLE") || strings.EqualFold(kind, "FIXED_TABLE") {
		ra.IsTable = true

		return ra
	}

	if strings.EqualFold(kind, "ANY_TYPE") {
		return ra
	}

	if col, ok := decodeConcreteSQLType(name, dt); ok {
		ra.Type = &col
	}

	return ra
}

func decodeConcreteSQLType(name string, dt *standardSQLType) (ColumnMeta, bool) {
	if dt == nil || dt.isUnspecified() {
		return ColumnMeta{}, false
	}

	// An untyped ARRAY without arrayElementType cannot be mapped to a concrete
	// ARRAY<T> without guessing STRING.
	if strings.EqualFold(strings.TrimSpace(dt.TypeKind), "ARRAY") &&
		(dt.ArrayElementType == nil || dt.ArrayElementType.isUnspecified()) {
		return ColumnMeta{}, false
	}

	return dt.column(name), true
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

	if meta.ReturnType != nil {
		col := cloneColumn(*meta.ReturnType)
		cp.ReturnType = &col
	}

	if len(meta.ReturnColumns) > 0 {
		cp.ReturnColumns = make([]ColumnMeta, len(meta.ReturnColumns))
		for i, col := range meta.ReturnColumns {
			cp.ReturnColumns[i] = cloneColumn(col)
		}
	}

	return &cp
}

// FetchRoutine retrieves a routine's type and declared arguments via routines.get.
func (c *RestClient) FetchRoutine(ctx context.Context, ref TableRef) (*RoutineMeta, error) {
	if !ref.IsComplete() {
		return nil, fmt.Errorf("%w: %q", ErrInvalidTableRef, ref.FullName())
	}

	meta, err := restDoFlight(ctx, c, "routine:"+ref.FullName(), func(flightCtx context.Context) (*RoutineMeta, error) {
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
