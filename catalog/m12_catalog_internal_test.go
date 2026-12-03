package catalog

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
)

func TestM12NonASCIISuggestDistanceMatchesLevenshteinAndZeroAllocs(t *testing.T) {
	cases := []struct {
		target string
		cand   string
		bound  int
	}{
		{"café_orders", "Café_Order", 2},
		{"café_orders", "café_orders", 2},
		{"注文テーブル", "注文テーブ", 2},
		{"注文テーブル", "まったく別の名前", 2},
		{"orders", "ordérs", 2},
		{"abcdefg", "abcdeé", 2},
		{"abcdefg", "xxxxxé", 2},
		{"abcdefg", "abcdfé", 2},
		{"", "é", 1},
		{"", "éé", 1},
		{"άλφα", "ΆΛΦΑ", 2},
		{"short", "very_long_non_ascii_テーブル_name", 2},
	}

	var m suggestMatcher
	for _, tc := range cases {
		m.setTarget(tc.target)
		want := levenshtein(tc.target, stringLower(tc.cand))
		got := m.distance([]byte(tc.cand), tc.bound)
		if want <= tc.bound {
			assert.Equal(t, want, got, "target=%q cand=%q", tc.target, tc.cand)
		} else {
			assert.Greater(t, got, tc.bound, "target=%q cand=%q", tc.target, tc.cand)
		}
	}

	// Steady-state non-ASCII distance checks must reuse buffers with 0 allocs.
	m.setTarget("café_orders")
	candBytes := []byte("Café_Order")
	_ = m.distance(candBytes, 2) // warm reusable slices

	allocs := testing.AllocsPerRun(50, func() {
		if d := m.distance(candBytes, 2); d != 1 {
			t.Fatalf("got distance %d, want 1", d)
		}
	})
	assert.Zero(t, allocs, "non-ASCII distance must not allocate on steady state")
}

func stringLower(s string) string {
	return string(appendLowerRunes(nil, []byte(s)))
}

func TestM12PredictOutputRecordsPendingModelAndMissLogRecoversPreMarkPending(t *testing.T) {
	t.Parallel()

	gate := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-gate:
		case <-r.Context().Done():
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(func() {
		close(gate)
		srv.Close()
	})

	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "proj"
	opts.DefaultDataset = "ds"
	opts.BigQueryAPIEnabled = true
	opts.CacheDir = ""

	store, err := NewStore(
		opts,
		WithRestClient(NewRestClient(
			WithBaseURL(srv.URL),
			WithTokenProvider(func(context.Context) (string, error) { return "tok", nil }),
		)),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	cat, err := NewCatalogForAnalysis(store, nil, nil)
	require.NoError(t, err)

	modelRef := TableRef{Project: "proj", Dataset: "ds", Table: "churn_model"}
	call := TVFCall{
		Path:  []string{"ML", "PREDICT"},
		Model: []string{"proj", "ds", "churn_model"},
	}

	// Statement 1 calls PredictOutput before Mark: queues model fetch and records pending.
	_, ok := cat.PredictOutput(call)
	assert.False(t, ok)
	assert.True(t, store.IsModelPending(modelRef))

	// Calling PredictOutput repeatedly must not duplicate entries in missLog.pending.
	_, ok = cat.PredictOutput(call)
	assert.False(t, ok)

	cat.state.mu.Lock()
	pendingLogLen := len(cat.state.missLog.pending.keys)
	cat.state.mu.Unlock()
	assert.Equal(t, 1, pendingLogLen, "missLog.pending must be deduplicated")

	// Statement 2 takes a Mark AFTER Statement 1 recorded the pending-only model ref.
	// Passing modelRef in referenced must still recover it via pending's lowerLast index.
	mark := cat.Mark()
	unresolved, pending := cat.MissedRefs(mark, map[string]struct{}{
		modelRef.NormalizedKey(): {},
	})
	assert.Empty(t, unresolved, "pending-only model ref must not pollute unresolved")
	require.Len(t, pending, 1, "MissedRefs must recover pending-only ref recorded before Mark()")
	assert.Equal(t, modelRef.NormalizedKey(), pending[0].NormalizedKey())
}

func TestM12GetModelAndGetRoutineConcurrentRLockHits(t *testing.T) {
	t.Parallel()

	clock := &testClock{now: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)}
	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "proj"
	opts.DefaultDataset = "ds"
	opts.BigQueryAPIEnabled = false

	store, err := NewStore(opts, WithClock(clock.Now))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	modelRef := TableRef{Project: "proj", Dataset: "ds", Table: "m1"}
	routineRef := TableRef{Project: "proj", Dataset: "ds", Table: "r1"}
	store.PutModel(&ModelMeta{Ref: modelRef, ModelType: "KMEANS"})
	store.PutRoutine(&RoutineMeta{Ref: routineRef, RoutineType: "SCALAR_FUNCTION"})

	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			for range 100 {
				m, ok := store.GetModel(modelRef)
				assert.True(t, ok)
				assert.Equal(t, "KMEANS", m.ModelType)

				r, ok := store.GetRoutine(routineRef)
				assert.True(t, ok)
				assert.Equal(t, "SCALAR_FUNCTION", r.RoutineType)
			}
		})
	}
	wg.Wait()
}
