package catalog

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
)

func TestM5SelectOldestEvictsAcrossAllTablesByMinFetchedAt(t *testing.T) {
	t.Parallel()

	clock := &testClock{now: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)}
	opts := bqconfig.DefaultLSPOptions()
	opts.CacheTTLSeconds = 3600

	dc := newDiskCache(t.TempDir(), buildCacheTTLPolicy(opts), nil, clock.Now)
	t.Cleanup(func() { _ = dc.Close() })

	// Insert oldest row into latest_partition_cache (T0),
	// second oldest into table_list_cache (T1),
	// third oldest into dataset_list_cache (T2),
	// newest into table_cache (T3).
	lpRef := TableRef{Project: "p", Dataset: "d", Table: "old_lp"}
	dc.putLatestPartition(lpRef, &LatestPartitionResult{HasPartition: true, Column: "dt", Since: "'2030-01-01'", HasData: true}, clock.Now())

	clock.Advance(time.Minute)
	dc.putTableList("p", "old_ds", []TableSummary{{Ref: TableRef{Project: "p", Dataset: "old_ds", Table: "t1"}}}, clock.Now())

	clock.Advance(time.Minute)
	dc.putDatasetList("old_proj", []string{"d1"}, clock.Now())

	clock.Advance(time.Minute)
	tblRef := TableRef{Project: "p", Dataset: "d", Table: "fresh_tbl"}
	dc.putTable(&TableMeta{Ref: tblRef, Type: TableTypeTable, Schema: []ColumnMeta{{Name: "id", Type: "INT64"}}}, clock.Now())

	db, release, err := dc.acquireDB(false)
	require.NoError(t, err)
	defer release()

	ctx := t.Context()

	// 1st eviction must choose latest_partition_cache (T0), NOT table_cache (T3).
	tbl, ids := selectOldestDiskRowIDs(ctx, db)
	assert.Equal(t, "latest_partition_cache", tbl)
	require.Len(t, ids, 1)
	require.True(t, deleteDiskRowsBatch(ctx, db, tbl, ids))

	// 2nd eviction must choose table_list_cache (T1) and also clear table_list_entry_cache.
	tbl, ids = selectOldestDiskRowIDs(ctx, db)
	assert.Equal(t, "table_list_cache", tbl)
	require.Len(t, ids, 1)
	require.True(t, deleteDiskRowsBatch(ctx, db, tbl, ids))

	var entryCount int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT COUNT(*) FROM table_list_entry_cache WHERE project_lower = 'p' AND dataset_lower = 'old_ds'`).Scan(&entryCount))
	assert.Zero(t, entryCount, "evicting table_list_cache must also remove companion table_list_entry_cache rows")

	// 3rd eviction must choose dataset_list_cache (T2).
	tbl, ids = selectOldestDiskRowIDs(ctx, db)
	assert.Equal(t, "dataset_list_cache", tbl)
	require.Len(t, ids, 1)
	require.True(t, deleteDiskRowsBatch(ctx, db, tbl, ids))

	// 4th eviction chooses table_cache (T3) last.
	tbl, ids = selectOldestDiskRowIDs(ctx, db)
	assert.Equal(t, "table_cache", tbl)
	require.Len(t, ids, 1)
}

func TestM5EnforceByteCapEvictsLatestPartitionCache(t *testing.T) {
	t.Parallel()

	clock := &testClock{now: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)}
	opts := bqconfig.DefaultLSPOptions()
	opts.CacheTTLSeconds = 3600

	dc := newDiskCache(t.TempDir(), buildCacheTTLPolicy(opts), nil, clock.Now)
	dc.maxBytes = 96 * 1024
	dc.pruneWriteInterval = 1
	t.Cleanup(func() { _ = dc.Close() })

	// Populate enough incompressible latest_partition_cache entries to exceed
	// the 96 KiB cap (above the ~52 KiB empty-schema baseline).
	for i := range 90 {
		clock.Advance(time.Second)
		ref := TableRef{Project: "p", Dataset: "d", Table: fmt.Sprintf("lp_%03d", i)}
		var pad strings.Builder
		for k := range 80 {
			fmt.Fprintf(&pad, "%x-", (i+1)*(k+7)*2654435761)
		}
		dc.putLatestPartition(ref, &LatestPartitionResult{
			HasPartition: true,
			Column:       fmt.Sprintf("dt_%03d", i),
			Since:        fmt.Sprintf("'2030-01-%02d'", (i%28)+1),
			FilterSQL:    pad.String(),
			HasData:      true,
		}, clock.Now())
	}

	// Oldest entry must be evicted while newest stays.
	_, _, oldestOK := dc.getLatestPartition(TableRef{Project: "p", Dataset: "d", Table: "lp_000"}, clock.Now(), defaultLatestPartitionTTL)
	assert.False(t, oldestOK, "oldest latest_partition_cache row should be evicted under byte cap")

	_, _, newestOK := dc.getLatestPartition(TableRef{Project: "p", Dataset: "d", Table: "lp_089"}, clock.Now(), defaultLatestPartitionTTL)
	assert.True(t, newestOK, "newest latest_partition_cache row should remain cached")
}

func TestM5CompressPayloadPooledConcurrentRoundTrip(t *testing.T) {
	t.Parallel()

	var wg sync.WaitGroup
	for g := range 16 {
		wg.Go(func() {
			for i := range 50 {
				raw := fmt.Appendf(nil, `{"goroutine":%d,"iter":%d,"pad":"%s"}`, g, i, strings.Repeat("bq", i%32+1))
				compressed, err := compressPayload(raw)
				require.NoError(t, err)

				roundTripped, err := decompressPayload(compressed)
				require.NoError(t, err)
				assert.Equal(t, raw, roundTripped)
			}
		})
	}
	wg.Wait()
}
