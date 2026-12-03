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
	return s.models.getOrQueue(s, ref)
}

func (s *Store) runModelWorker() {
	s.models.runWorker(
		s,
		s.rest.FetchModel,
		func(m *ModelMeta) bool { return m != nil },
		entityFetchPolicy{trackNotFound: false, notifyAlways: false},
	)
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
	delete(s.models.neg, key)
	s.models.putLocked(s, key, ref, &cp, now, true)
	s.mu.Unlock()
}

// IsModelPending reports whether an asynchronous fetch for model ref is
// currently queued or in flight.
func (s *Store) IsModelPending(ref TableRef) bool {
	return s.models.isPending(s, ref)
}

// WaitForModel returns the model's cached metadata at once if the store has
// it, or queues a fetch and waits up to maxWait, or until ctx ends, for it to
// complete, as a CLI does before analysis. It never waits when the BigQuery
// API is disabled or no fetch is pending.
func (s *Store) WaitForModel(ctx context.Context, ref TableRef, maxWait time.Duration) (*ModelMeta, bool) {
	return s.models.wait(ctx, s, ref, maxWait)
}
