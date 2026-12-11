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

	// Tiered byte-cap eviction: Tier 1 heavy blobs (latest_partition_cache T0,
	// then table_cache T3) are evicted by min fetched_at before Tier 2 search
	// index tables (table_list_cache T1, then dataset_list_cache T2).
	tbl, ids := selectOldestDiskRowIDs(ctx, db)
	assert.Equal(t, "latest_partition_cache", tbl)
	require.Len(t, ids, 1)
	require.True(t, deleteDiskRowsBatch(ctx, db, tbl, ids))

	tbl, ids = selectOldestDiskRowIDs(ctx, db)
	assert.Equal(t, "table_cache", tbl)
	require.Len(t, ids, 1)
	require.True(t, deleteDiskRowsBatch(ctx, db, tbl, ids))

	// Once Tier 1 is empty, Tier 2 chooses table_list_cache (T1) and cascades
	// to table_list_entry_cache.
	tbl, ids = selectOldestDiskRowIDs(ctx, db)
	assert.Equal(t, "table_list_cache", tbl)
	require.Len(t, ids, 1)
	require.True(t, deleteDiskRowsBatch(ctx, db, tbl, ids))

	var entryCount int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT COUNT(*) FROM table_list_entry_cache WHERE project_lower = 'p' AND dataset_lower = 'old_ds'`).Scan(&entryCount))
	assert.Zero(t, entryCount, "evicting table_list_cache must also remove companion table_list_entry_cache rows")

	// Finally Tier 2 chooses dataset_list_cache (T2) and cascades to
	// dataset_list_entry_cache.
	tbl, ids = selectOldestDiskRowIDs(ctx, db)
	assert.Equal(t, "dataset_list_cache", tbl)
	require.Len(t, ids, 1)
	require.True(t, deleteDiskRowsBatch(ctx, db, tbl, ids))

	var dsEntryCount int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT COUNT(*) FROM dataset_list_entry_cache WHERE project_lower = 'old_proj'`).Scan(&dsEntryCount))
	assert.Zero(t, dsEntryCount, "evicting dataset_list_cache must also remove companion dataset_list_entry_cache rows")
}

func TestM5EnforceByteCapEvictsLatestPartitionCache(t *testing.T) {
	t.Parallel()

	clock := &testClock{now: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)}
	opts := bqconfig.DefaultLSPOptions()
	opts.CacheTTLSeconds = 3600

	dc := newDiskCache(t.TempDir(), buildCacheTTLPolicy(opts), nil, clock.Now)
	dc.maxBytes = 252 * 1024 // schemas v8 and v9 add eight empty tables and indexes (32 KiB) to the baseline
	dc.pruneWriteInterval = 1
	t.Cleanup(func() { _ = dc.Close() })

	// Populate enough incompressible latest_partition_cache entries to exceed
	// the 220 KiB cap (above the ~144 KiB v2 empty-schema baseline).
	const totalRows = 160
	for i := range totalRows {
		clock.Advance(time.Second)
		ref := TableRef{Project: "p", Dataset: "d", Table: fmt.Sprintf("lp_%03d", i)}
		var pad strings.Builder
		for k := range 80 {
			fmt.Fprintf(&pad, "%x-", uint64(i+1)*uint64(k+7)*uint64(2654435761))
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
	_, _, oldestOK := dc.getLatestPartition(TableRef{Project: "p", Dataset: "d", Table: "lp_000"}, clock.Now())
	assert.False(t, oldestOK, "oldest latest_partition_cache row should be evicted under byte cap")

	_, _, newestOK := dc.getLatestPartition(TableRef{Project: "p", Dataset: "d", Table: fmt.Sprintf("lp_%03d", totalRows-1)}, clock.Now())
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
