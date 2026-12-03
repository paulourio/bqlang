package catalog

import (
	"runtime/debug"
	"runtime/metrics"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func goroutinesCreated(t *testing.T) uint64 {
	t.Helper()

	sample := []metrics.Sample{{Name: "/sched/goroutines-created:goroutines"}}
	metrics.Read(sample)
	if sample[0].Value.Kind() != metrics.KindUint64 {
		t.Skip("runtime does not report /sched/goroutines-created")
	}

	return sample[0].Value.Uint64()
}

// TestDiskCacheReadsSpawnNoGoroutines runs serially: it counts goroutines
// created process-wide, so parallel tests would add noise.
func TestDiskCacheReadsSpawnNoGoroutines(t *testing.T) {
	now := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	s := newDiskOnlyStore(t, t.TempDir(), func() time.Time { return now })
	seedDiskTable(t, s, "present", now)

	missing := TableRef{Project: "proj", Dataset: "ds", Table: "missing"}
	_, _, ok := s.disk.getTable(missing, now)
	require.False(t, ok)

	prevGC := debug.SetGCPercent(-1)
	defer debug.SetGCPercent(prevGC)

	before := goroutinesCreated(t)
	for range 100 {
		_, _, ok = s.disk.getTable(missing, now)
		require.False(t, ok)
	}
	created := goroutinesCreated(t) - before

	assert.Less(t, created, uint64(10), "a cancellable context makes database/sql and the SQLite driver start goroutines per query")
}
