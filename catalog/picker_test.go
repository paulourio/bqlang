package catalog

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
)

func TestPickerReadsColdSchemaWithoutWarmingStore(t *testing.T) {
	dir := t.TempDir()
	ref := TableRef{Project: "p", Dataset: "data", Table: "customers"}
	writer := newDiskOnlyStore(t, dir, time.Now)
	writer.disk.putTable(&TableMeta{Ref: ref, Type: "TABLE", Description: "customers", Schema: []ColumnMeta{{Name: "postcode", Type: "STRING"}}}, time.Now())
	require.NoError(t, writer.Close())

	s := newDiskOnlyStore(t, dir, time.Now)
	r, err := s.OpenPickerReader(t.Context())
	require.NoError(t, err)
	defer func() { require.NoError(t, r.Close()) }()
	require.Nil(t, s.disk.db, "a current schema only needs the picker connection")

	found := false
	partial, err := r.WalkMetadata(t.Context(), func(m *TableMeta) bool {
		found = m.Ref == ref && len(m.Schema) == 1 && m.Schema[0].Name == "postcode"
		return true
	})
	require.NoError(t, err)
	assert.False(t, partial)
	assert.True(t, found)
	assert.Empty(t, s.ListCachedTables())

	got := r.Names(t.Context(), SearchRequest{Query: "customers", Limit: 10})
	require.NoError(t, got.Err)
	require.Len(t, got.Hits, 1)

	fuzzy := r.Names(t.Context(), SearchRequest{Query: "cstmr", Limit: 10})
	require.NoError(t, fuzzy.Err)
	require.Len(t, fuzzy.Hits, 1)
	assert.Equal(t, ref.Table, fuzzy.Hits[0].Name)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = r.WalkMetadata(ctx, func(*TableMeta) bool {
		t.Fatal("called after cancellation")
		return true
	})
	require.ErrorIs(t, err, context.Canceled)
}

func TestPickerFirstReadMigratesVersion3(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	writer := newDiskOnlyStore(t, dir, func() time.Time { return now })
	seedDiskTable(t, writer, "synthetic_table", now)
	path := writer.disk.path()
	require.NoError(t, writer.Close())

	db, err := sql.Open(sqliteDriverName, path)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `DROP TABLE object_list_cache; DROP TABLE routine_list_entry_cache; DROP TABLE model_list_entry_cache; PRAGMA user_version = 3`)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	s := newDiskOnlyStore(t, dir, func() time.Time { return now })
	r, err := s.OpenPickerReader(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, r.Close()) })

	u := r.Names(t.Context(), SearchRequest{Query: "syntbl", Limit: 10})
	require.NoError(t, u.Err)
	require.Len(t, u.Hits, 1)
	assert.Equal(t, "synthetic_table", u.Hits[0].Name)
	assert.NotSame(t, s.disk.db, r.db)

	var version int
	require.NoError(t, r.db.QueryRowContext(t.Context(), `PRAGMA user_version`).Scan(&version))
	assert.Equal(t, catalogIndexSchemaVersion, version)
}

func TestPickerWalkMetadataCaseInsensitiveMemoryOverride(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)

	writer := newDiskOnlyStore(t, dir, func() time.Time { return now })
	writer.disk.putTable(&TableMeta{
		Ref:         TableRef{Project: "p", Dataset: "data", Table: "customers"},
		Type:        TableTypeTable,
		Description: "disk",
		Schema:      []ColumnMeta{{Name: "old_col", Type: "STRING"}},
	}, now)
	require.NoError(t, writer.Close())

	s := newDiskOnlyStore(t, dir, func() time.Time { return now })
	s.mu.Lock()
	s.putLocked(&TableMeta{
		Ref:         TableRef{Project: "P", Dataset: "Data", Table: "Customers"},
		Type:        TableTypeTable,
		Description: "memory",
		Schema:      []ColumnMeta{{Name: "new_col", Type: "STRING"}},
	}, now, false)
	s.mu.Unlock()

	r, err := s.OpenPickerReader(t.Context())
	require.NoError(t, err)
	defer func() { require.NoError(t, r.Close()) }()

	var visited []*TableMeta
	partial, err := r.WalkMetadata(t.Context(), func(m *TableMeta) bool {
		visited = append(visited, m)
		return true
	})
	require.NoError(t, err)
	assert.False(t, partial)
	require.Len(t, visited, 1)
	assert.Equal(t, "memory", visited[0].Description)
	require.Len(t, visited[0].Schema, 1)
	assert.Equal(t, "new_col", visited[0].Schema[0].Name)
}

func TestPickerWalkMetadataMemoryWithinRetentionBeatsOlderDisk(t *testing.T) {
	dir := t.TempDir()
	t0 := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	curNow := t0

	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "proj"
	opts.DefaultDataset = "ds"
	opts.BigQueryAPIEnabled = false
	opts.CacheDir = dir
	opts.CacheTTLSeconds = 60

	writer, err := NewStore(opts, WithClock(func() time.Time { return curNow }), WithIndexConfig(IndexConfig{RetentionTTL: 48 * time.Hour}))
	require.NoError(t, err)
	ref := TableRef{Project: "proj", Dataset: "ds", Table: "orders"}
	writer.disk.putTable(&TableMeta{
		Ref:         ref,
		Type:        TableTypeTable,
		Description: "older-disk",
		Schema:      []ColumnMeta{{Name: "disk_col", Type: "STRING"}},
	}, t0)
	require.NoError(t, writer.Close())

	s, err := NewStore(opts, WithClock(func() time.Time { return curNow }), WithIndexConfig(IndexConfig{RetentionTTL: 48 * time.Hour}))
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })

	// Memory entry fetched at t0+10m is stale against CacheTTLSeconds (60s) at t0+1h,
	// yet still within RetentionTTL (48h), so it must win over the older disk row.
	s.mu.Lock()
	s.putLocked(&TableMeta{
		Ref:         ref,
		Type:        TableTypeTable,
		Description: "newer-mem",
		Schema:      []ColumnMeta{{Name: "mem_col", Type: "STRING"}},
	}, t0.Add(10*time.Minute), false)
	s.mu.Unlock()
	curNow = t0.Add(time.Hour)

	r, err := s.OpenPickerReader(t.Context())
	require.NoError(t, err)
	defer func() { require.NoError(t, r.Close()) }()

	var visited []*TableMeta
	partial, err := r.WalkMetadata(t.Context(), func(m *TableMeta) bool {
		visited = append(visited, m)
		return true
	})
	require.NoError(t, err)
	assert.False(t, partial)
	require.Len(t, visited, 1)
	assert.Equal(t, "newer-mem", visited[0].Description)

	// Once both memory and disk entries exceed RetentionTTL, neither is admitted.
	curNow = t0.Add(49 * time.Hour)
	visited = visited[:0]
	partial, err = r.WalkMetadata(t.Context(), func(m *TableMeta) bool {
		visited = append(visited, m)
		return true
	})
	require.NoError(t, err)
	assert.False(t, partial)
	assert.Empty(t, visited)
}

func TestPickerWalkMetadataExcludedRowsDoNotStarveAllowedTable(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)

	writer := newDiskOnlyStore(t, dir, func() time.Time { return now })
	// Ensure table_cache exists before bulk seeding.
	writer.disk.putTable(&TableMeta{
		Ref:  TableRef{Project: "excluded-proj", Dataset: "ds", Table: "seed"},
		Type: TableTypeTable,
	}, now)
	db, release, err := writer.disk.acquireDB(true)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `
		WITH RECURSIVE seq(n) AS (
			VALUES (1) UNION ALL SELECT n + 1 FROM seq WHERE n < 20000
		)
		INSERT OR REPLACE INTO table_cache (
			project_lower, dataset_lower, table_lower,
			project, dataset, table_name, table_type, friendly_name,
			payload, fetched_at
		)
		SELECT
			'excluded-proj', 'ds', printf('excluded_%05d', n),
			'excluded-proj', 'ds', printf('excluded_%05d', n), 'TABLE', '',
			X'7B7D', ?
		FROM seq
	`, now.UnixNano())
	if err != nil {
		release()
		require.NoError(t, err)
	}
	allowedRef := TableRef{Project: "allowed-proj", Dataset: "ds", Table: "target"}
	_, err = db.ExecContext(t.Context(), `
		INSERT OR REPLACE INTO table_cache (
			project_lower, dataset_lower, table_lower,
			project, dataset, table_name, table_type, friendly_name,
			payload, fetched_at
		) VALUES ('allowed-proj', '_temp_ds', 'ignored', 'allowed-proj', '_temp_ds', 'ignored', 'TABLE', '', X'7B7D', ?)
	`, now.UnixNano())
	release()
	require.NoError(t, err)

	writer.disk.putTable(&TableMeta{
		Ref:         allowedRef,
		Type:        TableTypeTable,
		Description: "allowed",
		Schema:      []ColumnMeta{{Name: "id", Type: "INT64"}},
	}, now)
	require.NoError(t, writer.Close())

	s := newDiskOnlyStore(t, dir, func() time.Time { return now }, WithIndexConfig(IndexConfig{
		ExcludeProjects: []string{"excluded-proj"},
	}))
	r, err := s.OpenPickerReader(t.Context())
	require.NoError(t, err)
	defer func() { require.NoError(t, r.Close()) }()

	var visited []*TableMeta
	partial, err := r.WalkMetadata(t.Context(), func(m *TableMeta) bool {
		visited = append(visited, m)
		return true
	})
	require.NoError(t, err)
	assert.False(t, partial)
	require.Len(t, visited, 1)
	assert.Equal(t, allowedRef, visited[0].Ref)
}

func TestPickerWalkMetadataRecordBoundAndStopCallback(t *testing.T) {
	origMax := pickerMaxMetadataRecords
	pickerMaxMetadataRecords = 70
	t.Cleanup(func() { pickerMaxMetadataRecords = origMax })

	dir := t.TempDir()
	now := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	writer := newDiskOnlyStore(t, dir, func() time.Time { return now })
	for i := range 70 {
		seedDiskTable(t, writer, string(rune('a'+i/26))+string(rune('a'+i%26))+"_tbl", now)
	}
	require.NoError(t, writer.Close())

	s := newDiskOnlyStore(t, dir, func() time.Time { return now })
	r, err := s.OpenPickerReader(t.Context())
	require.NoError(t, err)
	defer func() { require.NoError(t, r.Close()) }()

	count := 0
	partial, err := r.WalkMetadata(t.Context(), func(*TableMeta) bool {
		count++
		return true
	})
	require.NoError(t, err)
	assert.False(t, partial, "exact bound must not mark partial")
	assert.Equal(t, 70, count)

	// Add 1 more eligible row (bound + 1) -> visits 70 and reports partial=true.
	require.NoError(t, r.Close())
	writer2 := newDiskOnlyStore(t, dir, func() time.Time { return now })
	seedDiskTable(t, writer2, "zz_extra_tbl", now)
	require.NoError(t, writer2.Close())

	s2 := newDiskOnlyStore(t, dir, func() time.Time { return now })
	r2, err := s2.OpenPickerReader(t.Context())
	require.NoError(t, err)
	defer func() { require.NoError(t, r2.Close()) }()

	count = 0
	partial, err = r2.WalkMetadata(t.Context(), func(*TableMeta) bool {
		count++
		return true
	})
	require.NoError(t, err)
	assert.True(t, partial, "bound+1 must mark partial")
	assert.Equal(t, 70, count)

	// Stopping early via visit returning false returns partial=true and ctx.Err().
	partial, err = r2.WalkMetadata(t.Context(), func(*TableMeta) bool {
		return false
	})
	require.NoError(t, err)
	assert.True(t, partial)

	ctx, cancel := context.WithCancel(t.Context())
	partial, err = r2.WalkMetadata(ctx, func(*TableMeta) bool {
		cancel()
		return false
	})
	assert.True(t, partial)
	require.ErrorIs(t, err, context.Canceled)
}

func TestPickerWalkMetadataPayloadSizeBound(t *testing.T) {
	origLimit := pickerMaxCachePayloadBytes
	pickerMaxCachePayloadBytes = 128
	t.Cleanup(func() { pickerMaxCachePayloadBytes = origLimit })

	dir := t.TempDir()
	now := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	writer := newDiskOnlyStore(t, dir, func() time.Time { return now })
	seedDiskTable(t, writer, "seed", now)

	makePaddedJSON := func(col string, targetLen int) []byte {
		prefix := `{"schema":{"fields":[{"name":"` + col + `","type":"STRING"}]}`
		pad := strings.Repeat(" ", max(0, targetLen-len(prefix)-1))
		return []byte(prefix + pad + "}")
	}

	atBound := makePaddedJSON("ok_col", 128)
	require.Len(t, atBound, 128)
	overBound := makePaddedJSON("big_col", 129)
	require.Len(t, overBound, 129)

	db, release, err := writer.disk.acquireDB(true)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `DELETE FROM table_cache`)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `
		INSERT INTO table_cache (
			project_lower, dataset_lower, table_lower,
			project, dataset, table_name, table_type, friendly_name,
			payload, fetched_at
		) VALUES ('proj', 'ds', 'at_bound', 'proj', 'ds', 'at_bound', 'TABLE', '', ?, ?)
	`, atBound, now.UnixNano())
	release()
	require.NoError(t, err)
	require.NoError(t, writer.Close())

	s := newDiskOnlyStore(t, dir, func() time.Time { return now })
	r, err := s.OpenPickerReader(t.Context())
	require.NoError(t, err)

	var visited []string
	partial, err := r.WalkMetadata(t.Context(), func(m *TableMeta) bool {
		visited = append(visited, m.Ref.Table)
		return true
	})
	require.NoError(t, err)
	assert.False(t, partial)
	assert.Equal(t, []string{"at_bound"}, visited)
	require.NoError(t, r.Close())

	// Add an over-bound valid JSON row: it must be skipped and mark partial=true.
	writer2 := newDiskOnlyStore(t, dir, func() time.Time { return now })
	db, release, err = writer2.disk.acquireDB(true)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `
		INSERT INTO table_cache (
			project_lower, dataset_lower, table_lower,
			project, dataset, table_name, table_type, friendly_name,
			payload, fetched_at
		) VALUES ('proj', 'ds', 'over_bound', 'proj', 'ds', 'over_bound', 'TABLE', '', ?, ?)
	`, overBound, now.UnixNano())
	release()
	require.NoError(t, err)
	require.NoError(t, writer2.Close())

	s2 := newDiskOnlyStore(t, dir, func() time.Time { return now })
	r2, err := s2.OpenPickerReader(t.Context())
	require.NoError(t, err)
	defer func() { require.NoError(t, r2.Close()) }()

	visited = visited[:0]
	partial, err = r2.WalkMetadata(t.Context(), func(m *TableMeta) bool {
		visited = append(visited, m.Ref.Table)
		return true
	})
	require.NoError(t, err)
	assert.True(t, partial)
	assert.Equal(t, []string{"at_bound"}, visited)
}
