package catalog

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
)

func TestPartitionStart(t *testing.T) {
	t.Parallel()

	cases := []struct {
		isRange bool
		id      string
		want    string
	}{
		{false, "2026", "'2026-01-01'"},
		{false, "202612", "'2026-12-01'"},
		{false, "20261203", "'2026-12-03'"},
		{false, "2026120315", "'2026-12-03 15:00:00'"},
		{true, "-100", "-100"},
		{true, "20261203", "20261203"},
		{false, "2026-12", ""},
		{false, "123", ""},
		{true, "1e3", ""},
	}

	for _, tc := range cases {
		got, err := partitionStart(tc.isRange, tc.id)
		if tc.want == "" {
			require.Error(t, err, "partitionStart(%v, %q)", tc.isRange, tc.id)
			assert.Empty(t, got)
		} else {
			require.NoError(t, err, "partitionStart(%v, %q)", tc.isRange, tc.id)
			assert.Equal(t, tc.want, got)
		}
	}
}

func TestLatestPartitionSQLQuotes(t *testing.T) {
	t.Parallel()

	got := latestPartitionSQL(TableRef{Project: "p", Dataset: "d", Table: `it's\x`})
	assert.Contains(t, got, "FROM `p.d.INFORMATION_SCHEMA.PARTITIONS` WHERE table_name = 'it\\'s\\\\x' AND")
}

func TestLatestPartitionMemoryLRUEviction(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = ""
	opts.BigQueryAPIEnabled = false

	store, err := NewStore(opts, WithClock(func() time.Time { return now }))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	store.latestPartMaxEntries = 2

	r1 := TableRef{Project: "p", Dataset: "d", Table: "t1"}
	r2 := TableRef{Project: "p", Dataset: "d", Table: "t2"}
	r3 := TableRef{Project: "p", Dataset: "d", Table: "t3"}

	store.putLatestPartitionMemory(r1.NormalizedKey(), &LatestPartitionResult{HasPartition: true, Column: "dt", Since: "'2026-12-01'", HasData: true}, now, now)
	store.putLatestPartitionMemory(r2.NormalizedKey(), &LatestPartitionResult{HasPartition: true, Column: "dt", Since: "'2026-12-02'", HasData: true}, now, now)

	// Touch r1 via CachedLatestPartition so r2 becomes least recently used.
	got1, ok := store.CachedLatestPartition(r1)
	require.True(t, ok)
	assert.Equal(t, "'2026-12-01'", got1.Since)

	// Inserting r3 must evict r2 (LRU) and keep r1 and r3.
	store.putLatestPartitionMemory(r3.NormalizedKey(), &LatestPartitionResult{HasPartition: true, Column: "dt", Since: "'2026-12-03'", HasData: true}, now, now)

	_, ok = store.CachedLatestPartition(r2)
	assert.False(t, ok, "least recently used entry r2 must be evicted when cap is exceeded")

	got1Again, ok := store.CachedLatestPartition(r1)
	require.True(t, ok, "recently accessed r1 must remain cached")
	assert.Equal(t, "'2026-12-01'", got1Again.Since)

	got3, ok := store.CachedLatestPartition(r3)
	require.True(t, ok, "newly inserted r3 must remain cached")
	assert.Equal(t, "'2026-12-03'", got3.Since)
}
