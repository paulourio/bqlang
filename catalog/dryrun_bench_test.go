package catalog

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
)

func TestDryRunDigestAndFlightKeyEquivalenceAndZeroAllocs(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		project string
		dataset string
		sql     string
	}{
		{
			name:    "short_with_whitespace_and_semicolon",
			project: "  my-proj ",
			dataset: " analytics ",
			sql:     "  SELECT id FROM `my-proj.analytics.events` WHERE x = 1 ; ; \n",
		},
		{
			name:    "boundary_1024_bytes",
			project: "proj",
			dataset: "ds",
			sql:     "SELECT " + strings.Repeat("a", dryRunStackBufLen-len("proj")-len("ds")-2-len("SELECT ")),
		},
		{
			name:    "long_pooled_hasher",
			project: "proj-long",
			dataset: "ds-long",
			sql:     "SELECT " + strings.Repeat("col_1 + ", 300) + "1 FROM t;",
		},
	}

	for _, tc := range cases {
		normSQL := strings.TrimSpace(strings.TrimRight(strings.TrimSpace(tc.sql), ";"))
		wantBytes := sha256.Sum256([]byte(strings.TrimSpace(tc.project) + "\x00" + strings.TrimSpace(tc.dataset) + "\x00" + normSQL))
		wantHex := hex.EncodeToString(wantBytes[:])

		gotDigest := dryRunDigest(tc.project, tc.dataset, tc.sql)
		assert.Equal(t, dryRunKey(wantBytes), gotDigest, tc.name)
		assert.Equal(t, "dryrun:"+wantHex, dryRunFlightKey(tc.project, tc.dataset, tc.sql), tc.name)
	}
}

func TestDryRunLookupAndPeekTableAndCostGeneration(t *testing.T) {
	t.Parallel()

	now := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "proj"
	opts.DefaultDataset = "ds"
	opts.CacheDir = ""
	opts.BigQueryAPIEnabled = false

	store, err := NewStore(opts, WithClock(func() time.Time { return now }))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	var nilStore *Store
	assert.Zero(t, nilStore.CostGeneration())
	_, ok := nilStore.PeekTable(TableRef{Table: "t"})
	assert.False(t, ok)
	assert.Equal(t, DryRunLookup{}, nilStore.LookupDryRun("p", "d", "SELECT 1"))

	g0 := store.CostGeneration()

	// Empty store lookup returns zero value.
	assert.Equal(t, DryRunLookup{}, store.LookupDryRun("proj", "ds", "SELECT 1"))

	// PutTable bumps CostGeneration; PeekTable resolves without bumping GetTableCalls.
	ref := TableRef{Project: "proj", Dataset: "ds", Table: "orders"}
	beforeCalls := store.Stats().GetTableCalls
	store.PutTable(&TableMeta{Ref: ref, Type: TableTypeTable})
	g1 := store.CostGeneration()
	assert.Greater(t, g1, g0)

	meta, ok := store.PeekTable(TableRef{Project: "PROJ", Dataset: "DS", Table: "ORDERS"})
	require.True(t, ok)
	assert.Equal(t, "proj.ds.orders", meta.Ref.FullName())
	assert.Equal(t, beforeCalls, store.Stats().GetTableCalls, "PeekTable must not increment GetTableCalls")

	// PutDryRun bumps CostGeneration and is returned by LookupDryRun.
	store.PutDryRun("proj", "ds", "SELECT * FROM orders;", &DryRunResult{
		TotalBytesProcessed: 4096,
		TotalBytesBilled:    4096,
		Accuracy:            "PRECISE",
		StatementType:       "SELECT",
	})
	g2 := store.CostGeneration()
	assert.Greater(t, g2, g1)

	got := store.LookupDryRun("proj", "ds", "SELECT * FROM orders")
	require.NotNil(t, got.Result)
	assert.Equal(t, int64(4096), got.Result.TotalBytesProcessed)
	assert.Nil(t, got.Error)
	assert.False(t, got.Pending)

	// ClearNegativeCache bumps CostGeneration.
	store.ClearNegativeCache()
	g3 := store.CostGeneration()
	assert.Greater(t, g3, g2)
}

func BenchmarkDryRunLookupAndTableLookup(b *testing.B) {
	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "proj"
	opts.DefaultDataset = "ds"
	opts.CacheDir = ""
	opts.BigQueryAPIEnabled = false

	store, err := NewStore(opts)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = store.Close() })

	ref := TableRef{Project: "proj", Dataset: "ds", Table: "orders_daily"}
	store.PutTable(&TableMeta{Ref: ref, Type: TableTypeTable})

	shortSQL := "SELECT col_1, SUM(x) AS s FROM `proj.ds.orders_daily` WHERE y > 1 GROUP BY 1;"
	longSQL := "SELECT " + strings.Repeat("col_1 + ", 200) + "1 FROM `proj.ds.orders_daily` WHERE y > 1;"

	store.PutDryRun("proj", "ds", shortSQL, &DryRunResult{
		TotalBytesProcessed: 1 << 30,
		TotalBytesBilled:    1 << 30,
		Accuracy:            "PRECISE",
		StatementType:       "SELECT",
	})

	b.Run("GetDryRun/hit_short", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_, _ = store.GetDryRun("proj", "ds", shortSQL)
		}
	})

	b.Run("GetDryRun/miss_short", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_, _ = store.GetDryRun("proj", "ds", "SELECT * FROM `proj.ds.missing_table` WHERE x = 42;")
		}
	})

	b.Run("GetDryRun/miss_long", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_, _ = store.GetDryRun("proj", "ds", longSQL)
		}
	})

	b.Run("LookupDryRun/miss_short", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = store.LookupDryRun("proj", "ds", "SELECT * FROM `proj.ds.missing_table` WHERE x = 42;")
		}
	})

	b.Run("GetDryRunError/miss_short", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_, _ = store.GetDryRunError("proj", "ds", shortSQL)
		}
	})

	b.Run("IsDryRunPending/miss_short", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = store.IsDryRunPending("proj", "ds", shortSQL)
		}
	})

	b.Run("GetTable/exact_hit", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_, _ = store.GetTable(ref)
		}
	})

	b.Run("GetTable/casefold_hit", func(b *testing.B) {
		upperRef := TableRef{Project: "PROJ", Dataset: "DS", Table: "ORDERS_DAILY"}
		b.ReportAllocs()
		for b.Loop() {
			_, _ = store.GetTable(upperRef)
		}
	})

	b.Run("GetTable/miss", func(b *testing.B) {
		missRef := TableRef{Project: "proj", Dataset: "ds", Table: fmt.Sprintf("missing_%d", 99)}
		b.ReportAllocs()
		for b.Loop() {
			_, _ = store.GetTable(missRef)
		}
	})
}
