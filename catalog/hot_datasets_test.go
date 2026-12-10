package catalog

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
)

func newHotStore(t *testing.T, dir string, now func() time.Time) *Store {
	t.Helper()

	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = dir
	opts.BigQueryAPIEnabled = false

	st, err := NewStore(opts, WithClock(now))
	require.NoError(t, err)

	return st
}

// Starred datasets come first in their configured order, then used ones by
// score; temporary datasets and datasets last used a month ago are left out.
func TestHotDatasetsOrder(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	old := newHotStore(t, dir, func() time.Time { return time.Now().Add(-30 * 24 * time.Hour) })
	old.RecordDatasetHit("p", "stale")
	require.NoError(t, old.Close())

	st := newHotStore(t, dir, time.Now)
	t.Cleanup(func() { _ = st.Close() })

	st.SetIndexConfig(IndexConfig{PriorityDatasets: []DatasetRef{{Project: "p", Dataset: "zeta"}, {Project: "p", Dataset: "alpha"}, {Project: "p", Dataset: "_tmp"}}})
	st.RecordDatasetHit("p", "once")
	st.RecordDatasetHit("p", "twice")
	st.RecordDatasetHit("p", "twice")
	st.RecordDatasetHit("p", "alpha") // starred and used: listed once

	assert.Equal(t, []DatasetRef{
		{Project: "p", Dataset: "zeta"},
		{Project: "p", Dataset: "alpha"},
		{Project: "p", Dataset: "twice"},
		{Project: "p", Dataset: "once"},
	}, st.HotDatasets(10))

	assert.Equal(t, []DatasetRef{{Project: "p", Dataset: "zeta"}}, st.HotDatasets(1))
	assert.Empty(t, st.HotDatasets(0))
}

// HotDatasets answers at most maxHotDatasets datasets however many are
// used or asked for; a count just under the bound comes back whole.
func TestHotDatasetsBound(t *testing.T) {
	t.Parallel()

	for _, n := range []int{maxHotDatasets - 1, maxHotDatasets + 8} {
		st := newHotStore(t, t.TempDir(), time.Now)

		for i := range n {
			st.RecordDatasetHit("p", fmt.Sprintf("ds_%02d", i))
		}

		assert.Len(t, st.HotDatasets(maxHotDatasets+100), min(n, maxHotDatasets), "%d used datasets", n)
		require.NoError(t, st.Close())
	}
}
