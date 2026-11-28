package catalog

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
)

// newDiskOnlyStore returns a Store backed by a disk cache in a temporary
// directory, with the BigQuery API disabled and a fixed clock.
func newDiskOnlyStore(t *testing.T, cacheDir string, now func() time.Time, extra ...StoreOption) *Store {
	t.Helper()

	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "proj"
	opts.DefaultDataset = "ds"
	opts.BigQueryAPIEnabled = false
	opts.CacheDir = cacheDir

	s, err := NewStore(opts, append([]StoreOption{WithClock(now)}, extra...)...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })

	return s
}

func seedDiskTable(t *testing.T, s *Store, table string, now time.Time) {
	t.Helper()

	s.disk.putTable(&TableMeta{
		Ref:    TableRef{Project: "proj", Dataset: "ds", Table: table},
		Type:   TableTypeTable,
		Schema: []ColumnMeta{{Name: "id", Type: "INT64"}},
	}, now)
}

func TestStoreStatsCountsLookupsAndDiskQueries(t *testing.T) {
	t.Parallel()

	now := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	s := newDiskOnlyStore(t, t.TempDir(), func() time.Time { return now })
	seedDiskTable(t, s, "present", now)

	present := TableRef{Project: "proj", Dataset: "ds", Table: "present"}
	missing := TableRef{Project: "proj", Dataset: "ds", Table: "missing"}

	_, ok := s.GetTable(present)
	require.True(t, ok)
	_, ok = s.GetTable(present)
	require.True(t, ok)
	_, ok = s.GetTable(missing)
	require.False(t, ok)

	st := s.Stats()
	assert.Equal(t, uint64(3), st.GetTableCalls)
	// The first lookup of present loads it from disk; the second hits memory.
	assert.Equal(t, uint64(2), st.DiskTableQueries)
}
