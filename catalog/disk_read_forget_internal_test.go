package catalog

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
)

func newDiskRaceStore(t *testing.T, dir string) *Store {
	t.Helper()

	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = dir
	opts.CacheTTLSeconds = 3600
	opts.BigQueryAPIEnabled = false
	fixed := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)

	s, err := NewStore(opts, WithClock(func() time.Time { return fixed }))
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })

	return s
}

// TestDiskReadRacingNotFoundKeepsTableRemoved interleaves a disk read with a
// 404 removal at the one point that matters: after the read returned the row
// and before it went into memory. The control runs the same read with no
// removal, so only the generation check can keep the row out.
func TestDiskReadRacingNotFoundKeepsTableRemoved(t *testing.T) {
	t.Parallel()

	ref := TableRef{Project: "proj", Dataset: "ds", Table: "gone"}
	meta := &TableMeta{Ref: ref, Type: TableTypeTable, Schema: []ColumnMeta{{Name: "id", Type: "INT64"}}}

	run := func(t *testing.T, remove bool) (*Store, *TableMeta) {
		t.Helper()

		dir := t.TempDir()
		writer := newDiskRaceStore(t, dir)
		writer.disk.putTable(meta, writer.now())

		s := newDiskRaceStore(t, dir)
		if remove {
			s.afterDiskRead = func(TableRef) { s.forgetMissingTable(ref) }
		}

		got, ok := s.GetTable(ref)
		require.True(t, ok, "the lookup began before the removal, so it returns the row it read")

		return s, got
	}

	t.Run("control", func(t *testing.T) {
		t.Parallel()

		s, _ := run(t, false)
		_, inMem := s.getEntryFromMemory(ref)
		assert.True(t, inMem, "without a removal the read fills memory")
	})

	t.Run("removed during the read", func(t *testing.T) {
		t.Parallel()

		s, _ := run(t, true)
		_, inMem := s.getEntryFromMemory(ref)
		assert.False(t, inMem, "the removed table must not come back into memory")

		_, ok := s.GetTable(ref)
		assert.False(t, ok, "later lookups miss: the row is gone from disk and memory")
	})
}
