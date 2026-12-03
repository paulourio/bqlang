package catalog

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
)

func TestInferRefFromSchemaRelPathUsesCanonicalParseTableRef(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		rel  string
		want TableRef
	}{
		{"proj1/ds2/orders.json", TableRef{Project: "proj1", Dataset: "ds2", Table: "orders"}},
		{"proj1.ds1.users.json", TableRef{Project: "proj1", Dataset: "ds1", Table: "users"}},
		{"example.com:proj.ds1.users.json", TableRef{Project: "example.com:proj", Dataset: "ds1", Table: "users"}},
		{"orders.json", TableRef{Table: "orders"}},
		{"ds1.users.json", TableRef{Table: "ds1.users"}},
		// Malformed dot filenames must not fabricate a broken project like "a." or ".p".
		{"a..b.c.json", TableRef{Table: "a..b.c"}},
		{".p.d.t.json", TableRef{Table: ".p.d.t"}},
	} {
		assert.Equal(t, tc.want, inferRefFromSchemaRelPath(tc.rel), "rel=%q", tc.rel)
	}
}

func TestDiskCacheReadBlobDeletesCorruptRows(t *testing.T) {
	t.Parallel()

	clock := &testClock{now: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)}
	opts := bqconfig.DefaultLSPOptions()
	opts.CacheTTLSeconds = 3600

	dc := newDiskCache(t.TempDir(), buildCacheTTLPolicy(opts), nil, clock.Now)
	t.Cleanup(func() { _ = dc.Close() })

	ref := TableRef{Project: "p", Dataset: "d", Table: "corrupt_lp"}
	dc.putLatestPartition(ref, &LatestPartitionResult{HasPartition: true, Column: "dt"}, clock.Now())

	db, release, err := dc.acquireDB(false)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `UPDATE latest_partition_cache SET payload = ? WHERE table_lower = 'corrupt_lp'`, []byte("not-valid-json"))
	release()
	require.NoError(t, err)

	_, _, ok := dc.getLatestPartition(ref, clock.Now())
	assert.False(t, ok, "corrupt latest_partition_cache payload must return miss")

	db, release, err = dc.acquireDB(false)
	require.NoError(t, err)
	var remaining int
	err = db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM latest_partition_cache WHERE table_lower = 'corrupt_lp'`).Scan(&remaining)
	release()
	require.NoError(t, err)
	assert.Zero(t, remaining, "corrupt latest_partition_cache row must be evicted on read")
}
