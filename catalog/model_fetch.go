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
	// modelQueueSize bounds the model fetches waiting for the worker; a
	// lookup past it is not queued and retried at the next lookup.
	modelQueueSize = 32
	// maxCachedModels caps the model cache. Expired entries leave first; a
	// full cache of fresh entries keeps them and caches no new model until
	// one expires, warning once.
	maxCachedModels = 512
)

// ModelMeta is what models.get tells about a BigQuery ML model, as much as
// ML.PREDICT's output needs.
type ModelMeta struct {
	Ref TableRef `json:"ref"`
	// ModelType is the API's model type, such as LINEAR_REGRESSION; it
	// differs from CREATE MODEL's model_type, such as LINEAR_REG.
	ModelType string `json:"modelType,omitempty"`
	// LabelColumns are the columns ML.PREDICT adds, named as it names them
	// (predicted_<label>) with their output types.
	LabelColumns []ColumnMeta `json:"labelColumns,omitempty"`
	// FeatureColumns are the input columns the model reads.
	FeatureColumns []ColumnMeta `json:"featureColumns,omitempty"`
	// Components is the number of principal components a PCA model kept,
	// from its last training run; 0 for other models.
	Components int `json:"components,omitempty"`
}

type modelCacheEntry struct {
	meta      *ModelMeta
	fetchedAt time.Time
	static    bool
}

// modelJSON is the part of a models.get response that ModelMeta reads.
type modelJSON struct {
	ModelType      string            `json:"modelType"`
	LabelColumns   []modelColumnJSON `json:"labelColumns"`
	FeatureColumns []modelColumnJSON `json:"featureColumns"`
	TrainingRuns   []struct {
		Results []struct {
			PrincipalComponentInfos []json.RawMessage `json:"principalComponentInfos"`
		} `json:"results"`
	} `json:"trainingRuns"`
}

type modelColumnJSON struct {
	Name string          `json:"name"`
	Type standardSQLType `json:"type"`
}

// standardSQLType is the API's StandardSqlDataType.
type standardSQLType struct {
	TypeKind         string           `json:"typeKind"`
	ArrayElementType *standardSQLType `json:"arrayElementType"`
	RangeElementType *standardSQLType `json:"rangeElementType"`
	StructType       *struct {
		Fields []struct {
			Name string          `json:"name"`
			Type standardSQLType `json:"type"`
		} `json:"fields"`
	} `json:"structType"`
}

func (t standardSQLType) isUnspecified() bool {
	kind := strings.ToUpper(strings.TrimSpace(t.TypeKind))

	return kind == "" || kind == "TYPE_KIND_UNSPECIFIED"
}

func (t standardSQLType) column(name string) ColumnMeta {
	kind := strings.ToUpper(strings.TrimSpace(t.TypeKind))
	switch kind {
	case "ARRAY":
		if t.ArrayElementType == nil || t.ArrayElementType.isUnspecified() {
			return ColumnMeta{Name: name, Type: "ARRAY", Mode: ModeRepeated}
		}

		col := t.ArrayElementType.column(name)
		col.Mode = ModeRepeated

		return col
	case "STRUCT":
		col := ColumnMeta{Name: name, Type: "STRUCT"}
		if t.StructType != nil {
			for _, f := range t.StructType.Fields {
				col.Fields = append(col.Fields, f.Type.column(f.Name))
			}
		}

		return col
	case "RANGE":
		col := ColumnMeta{Name: name, Type: "RANGE"}
		if t.RangeElementType != nil && !t.RangeElementType.isUnspecified() {
			col.RangeElementType = &RangeElementType{
				Type: strings.ToUpper(strings.TrimSpace(t.RangeElementType.TypeKind)),
			}
		}

		return col
	default:
		return ColumnMeta{Name: name, Type: kind}
	}
}

// DecodeModelJSON reads a models.get response for ref.
func DecodeModelJSON(data []byte, ref TableRef) (*ModelMeta, error) {
	var raw modelJSON
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("%w: decode model %s: %w", ErrAPIError, ref.FullName(), err)
	}

	meta := &ModelMeta{Ref: ref, ModelType: strings.ToUpper(raw.ModelType)}
	for _, lc := range raw.LabelColumns {
		meta.LabelColumns = append(meta.LabelColumns, lc.Type.column(lc.Name))
	}

	for _, fc := range raw.FeatureColumns {
		meta.FeatureColumns = append(meta.FeatureColumns, fc.Type.column(fc.Name))
	}

	// The model is the last run's last iteration.
	if n := len(raw.TrainingRuns); n > 0 {
		if res := raw.TrainingRuns[n-1].Results; len(res) > 0 {
			meta.Components = len(res[len(res)-1].PrincipalComponentInfos)
		}
	}

	return meta, nil
}

// FetchModel retrieves a model's type and columns via models.get.
func (c *RestClient) FetchModel(ctx context.Context, ref TableRef) (*ModelMeta, error) {
	if !ref.IsComplete() {
		return nil, fmt.Errorf("%w: %q", ErrInvalidTableRef, ref.FullName())
	}

	val, err := c.doFlight(ctx, "model:"+ref.FullName(), func(flightCtx context.Context) (any, error) {
		endpoint := fmt.Sprintf(
			"%sprojects/%s/datasets/%s/models/%s",
			c.baseURL,
			url.PathEscape(ref.Project),
			url.PathEscape(ref.Dataset),
			url.PathEscape(ref.Table),
		)

		body, err := c.doGET(flightCtx, endpoint)
		if err != nil {
			return nil, err
		}

		return DecodeModelJSON(body, ref)
	})
	if err != nil {
		return nil, err
	}

	meta, ok := val.(*ModelMeta)
	if !ok {
		return nil, fmt.Errorf("%w: unexpected result type %T", ErrAPIError, val)
	}

	cp := *meta
	cp.LabelColumns = cloneColumns(meta.LabelColumns)
	cp.FeatureColumns = cloneColumns(meta.FeatureColumns)

	return &cp, nil
}

// GetModel returns the cached metadata of the model ref names, resolved
// against the default project and dataset. On a miss it queues a fetch,
// when the BigQuery API is enabled, and returns false at once; the update
// subscribers hear of the model when the fetch completes. It never blocks.
func (s *Store) GetModel(ref TableRef) (*ModelMeta, bool) {
	ref = ref.WithDefaults(s.opts.DefaultProject, s.opts.DefaultDataset)
	if !ref.IsComplete() {
		return nil, false
	}

	key := strings.ToLower(ref.FullName())
	now := s.now()

	s.mu.RLock()
	if e, ok := s.models[key]; ok && !s.modelExpiredLocked(e, now) {
		s.mu.RUnlock()

		return e.meta, true
	}

	if !s.opts.BigQueryAPIEnabled || s.closed {
		s.mu.RUnlock()

		return nil, false
	}

	if _, pending := s.modelPending[key]; pending {
		s.mu.RUnlock()

		return nil, false
	}

	if neg, ok := s.modelNeg[key]; ok && now.Before(neg.retryAt) {
		s.mu.RUnlock()

		return nil, false
	}
	s.mu.RUnlock()

	s.mu.Lock()
	if e, ok := s.models[key]; ok && !s.modelExpiredLocked(e, now) {
		s.mu.Unlock()

		return e.meta, true
	}

	queue := s.opts.BigQueryAPIEnabled && !s.closed
	if _, pending := s.modelPending[key]; pending {
		queue = false
	}

	if neg, ok := s.modelNeg[key]; ok && now.Before(neg.retryAt) {
		queue = false
	}

	if queue {
		s.modelPending[key] = struct{}{}
	}
	s.mu.Unlock()

	if !queue {
		return nil, false
	}

	select {
	case s.modelCh <- ref:
		s.modelQueueFullWarned.Store(false)
	default:
		s.mu.Lock()
		delete(s.modelPending, key)
		s.mu.Unlock()
		s.warnModelQueueFull(ref)
	}

	return nil, false
}

func (s *Store) warnModelQueueFull(ref TableRef) {
	if s.modelQueueFullWarned.CompareAndSwap(false, true) {
		s.logger.LogAttrs(context.Background(), slog.LevelWarn,
			"bigquery model fetch queue is full; the model is fetched on a later lookup",
			slog.String("model", ref.FullName()), slog.Int("queue_size", modelQueueSize))
	}
}

func (s *Store) modelExpiredLocked(e modelCacheEntry, now time.Time) bool {
	if e.static {
		return false
	}

	if s.isStaleFetch(e.fetchedAt) {
		return true
	}

	ttl := s.ttlForProject(e.meta.Ref.Project)

	return ttl > 0 && now.Sub(e.fetchedAt) > ttl
}

func (s *Store) runModelWorker() {
	defer s.wg.Done()

	for {
		select {
		case <-s.ctx.Done():
			return
		case ref := <-s.modelCh:
			if s.ctx.Err() != nil {
				return
			}

			s.processModelFetch(ref)
		}
	}
}

func (s *Store) processModelFetch(ref TableRef) {
	fetchStarted := s.fetchStartTime()
	meta, err := s.rest.FetchModel(s.ctx, ref)
	key := strings.ToLower(ref.FullName())
	now := s.now()

	s.mu.Lock()
	delete(s.modelPending, key)

	stored := false
	deleted := false

	switch {
	case err == nil && meta != nil:
		delete(s.modelNeg, key)
		stored = s.putModelLocked(key, meta, fetchStarted, false)
	case !errors.Is(err, context.Canceled):
		if errors.Is(err, ErrTableNotFound) {
			if existing, existed := s.models[key]; existed && !existing.static {
				delete(s.models, key)
				s.modelCacheFullWarned = false
				deleted = true
			}
		}

		s.logger.Warn("bigquery model metadata fetch failed", slog.String("model", ref.FullName()), slog.Any("error", err))
		recordNegBackoff(s.modelNeg, key, now)
	}

	subs := s.snapshotUpdateSubscribersLocked()
	closed := s.closed
	s.broadcastFetchDoneLocked()
	s.mu.Unlock()

	if (stored || deleted) && !closed && s.ctx.Err() == nil {
		notifyUpdateSubscribers(subs, ref)
	}
}

// PutModel inserts or updates meta in the store's in-memory model cache.
func (s *Store) PutModel(meta *ModelMeta) {
	if meta == nil {
		return
	}

	ref := meta.Ref.WithDefaults(s.opts.DefaultProject, s.opts.DefaultDataset)
	if !ref.IsComplete() {
		return
	}

	cp := *meta
	cp.Ref = ref
	cp.LabelColumns = cloneColumns(meta.LabelColumns)
	cp.FeatureColumns = cloneColumns(meta.FeatureColumns)

	key := strings.ToLower(ref.FullName())
	now := s.now()

	s.mu.Lock()
	delete(s.modelNeg, key)
	s.putModelLocked(key, &cp, now, true)
	s.mu.Unlock()
}

// IsModelPending reports whether an asynchronous fetch for model ref is
// currently queued or in flight.
func (s *Store) IsModelPending(ref TableRef) bool {
	ref = ref.WithDefaults(s.opts.DefaultProject, s.opts.DefaultDataset)
	key := strings.ToLower(ref.FullName())

	s.mu.RLock()
	_, ok := s.modelPending[key]
	s.mu.RUnlock()

	return ok
}

// WaitForModel returns the model's cached metadata at once if the store has
// it, or queues a fetch and waits up to maxWait, or until ctx ends, for it to
// complete, as a CLI does before analysis. It never waits when the BigQuery
// API is disabled or no fetch is pending.
func (s *Store) WaitForModel(ctx context.Context, ref TableRef, maxWait time.Duration) (*ModelMeta, bool) {
	if meta, ok := s.GetModel(ref); ok || maxWait <= 0 {
		return meta, ok
	}

	ref = ref.WithDefaults(s.opts.DefaultProject, s.opts.DefaultDataset)
	key := strings.ToLower(ref.FullName())

	timer := time.NewTimer(maxWait)
	defer timer.Stop()

	for {
		now := s.now()

		s.mu.RLock()
		e, cached := s.models[key]
		fresh := cached && !s.modelExpiredLocked(e, now)
		_, pending := s.modelPending[key]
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

// putModelLocked caches meta, dropping expired entries first. A full cache
// of fresh entries keeps them, caches nothing and warns once until it has
// room again.
func (s *Store) putModelLocked(key string, meta *ModelMeta, fetchedAt time.Time, static bool) bool {
	now := s.now()
	if _, ok := s.models[key]; !ok && len(s.models) >= maxCachedModels {
		for k, e := range s.models {
			if s.modelExpiredLocked(e, now) {
				delete(s.models, k)
			}
		}
	}

	if _, ok := s.models[key]; !ok && len(s.models) >= maxCachedModels {
		if !s.modelCacheFullWarned {
			s.modelCacheFullWarned = true
			s.logger.Warn("model metadata cache is full; further models are not cached until older ones expire",
				slog.Int("limit", maxCachedModels), slog.String("model", meta.Ref.FullName()))
		}

		return false
	}

	s.modelCacheFullWarned = false
	s.models[key] = modelCacheEntry{meta: meta, fetchedAt: fetchedAt, static: static}

	return true
}
