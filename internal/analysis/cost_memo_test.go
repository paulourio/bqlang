package analysis

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/syntax"
)

func makeMemoSizedTable(tbl string, numRows, numBytes int64, partitioned bool) *catalog.TableMeta {
	rows := catalog.FlexInt64(numRows)
	bytes := catalog.FlexInt64(numBytes)
	meta := &catalog.TableMeta{
		Ref:      catalog.TableRef{Project: "proj", Dataset: "ds", Table: tbl},
		Type:     catalog.TableTypeTable,
		NumRows:  &rows,
		NumBytes: &bytes,
		Schema: []catalog.ColumnMeta{
			{Name: "id", Type: "INT64", Mode: catalog.ModeRequired},
			{Name: "dt", Type: "DATE", Mode: catalog.ModeNullable},
			{Name: "x", Type: "INT64", Mode: catalog.ModeNullable},
			{Name: "y", Type: "INT64", Mode: catalog.ModeNullable},
		},
	}
	if partitioned {
		meta.TimePartitioning = &catalog.TimePartitioning{
			Type:  "DAY",
			Field: "dt",
		}
	}
	meta.Normalize(meta.Ref)

	return meta
}

// TestDocumentCostMemo checks that a snapshot's cost summary is computed
// once and recomputed when the store's dry-run caches change or an entry
// expires, without the engine being told.
func TestDocumentCostMemo(t *testing.T) {
	t.Parallel()

	var (
		mu  sync.Mutex
		now = time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	)
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()

		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "proj"
	opts.DefaultDataset = "ds"

	store, err := catalog.NewStore(opts, catalog.WithClock(clock))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	store.PutTable(makeMemoSizedTable("small_users", 1000, 1<<30, false))

	eng, err := NewEngine(store, opts)
	require.NoError(t, err)

	uri := "file:///queries/memo.sql"
	query := "SELECT id FROM proj.ds.small_users"
	eng.OpenDocument(uri, query+";\n", 1, &DocumentConfig{Store: store, Options: opts})

	snap, err := eng.Snapshot(uri)
	require.NoError(t, err)
	memo1 := snap.snap.documentCost()
	memo2 := snap.snap.documentCost()
	assert.Same(t, memo1, memo2, "an unchanged snapshot reuses its memoized summary")

	first, err := eng.DocumentCost(t.Context(), uri)
	require.NoError(t, err)
	again, err := eng.DocumentCost(t.Context(), uri)
	require.NoError(t, err)
	assert.Equal(t, first, again, "cloned summaries match")
	assert.NotSame(t, first, again, "DocumentCost returns an isolated clone")
	require.Len(t, first.Statements, 1)
	assert.Equal(t, CostSourceOffline, first.Statements[0].Source)

	// Mutating the returned clone must not corrupt the memoized summary.
	first.Statements[0].Label = "mutated"
	first.Statements[0].ReferencedTables = nil
	checkAfterMut, err := eng.DocumentCost(t.Context(), uri)
	require.NoError(t, err)
	assert.Equal(t, again, checkAfterMut)

	// A dry-run result arrives; nothing calls InvalidateCost.
	store.PutDryRun("proj", "ds", query, &catalog.DryRunResult{
		TotalBytesProcessed: 50 << 20,
		TotalBytesBilled:    50 << 20,
		Accuracy:            "PRECISE",
		StatementType:       "SELECT",
	})

	fresh, err := eng.DocumentCost(t.Context(), uri)
	require.NoError(t, err)
	require.Len(t, fresh.Statements, 1)
	assert.Equal(t, CostSourceDryRun, fresh.Statements[0].Source, "a new dry-run result replaces the memo")

	// Just before the result expires the memo holds; past it, the offline
	// estimate is back although no cache entry changed.
	advance(5*time.Minute - time.Second)
	heldMemo := snap.snap.documentCost()
	held, err := eng.DocumentCost(t.Context(), uri)
	require.NoError(t, err)
	assert.Equal(t, fresh, held)
	assert.Same(t, heldMemo, snap.snap.documentCost())

	advance(2 * time.Second)
	expired, err := eng.DocumentCost(t.Context(), uri)
	require.NoError(t, err)
	require.Len(t, expired.Statements, 1)
	assert.Equal(t, CostSourceOffline, expired.Statements[0].Source, "an expired dry-run result replaces the memo")
}

// TestCostMemoPositionShifting verifies that inserting text and newlines above
// unchanged priced statements reuses per-statement cached costs while shifting
// Range and HeaderRange accurately to match a fresh uncached computation.
func TestCostMemoPositionShifting(t *testing.T) {
	t.Parallel()

	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "proj"
	opts.DefaultDataset = "ds"

	store, err := catalog.NewStore(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	store.PutTable(makeMemoSizedTable("t1", 1000, 2<<30, false))
	store.PutTable(makeMemoSizedTable("t2", 2000, 4<<30, true))

	eng, err := NewEngine(store, opts)
	require.NoError(t, err)

	uri := "file:///queries/shift.sql"
	v1Text := "SELECT id FROM proj.ds.t1;\nSELECT id FROM proj.ds.t2 WHERE dt = DATE '2026-01-01';\n"
	eng.OpenDocument(uri, v1Text, 1, &DocumentConfig{Store: store, Options: opts})

	s1, err := eng.Snapshot(uri)
	require.NoError(t, err)
	memo1 := newCostMemo(nil)
	cp1 := *s1.snap
	cp1.cost = memo1

	sum1 := cp1.documentCost()
	require.Len(t, sum1.Statements, 2)
	assert.Equal(t, 0, sum1.Statements[0].Range.Start.Line)
	assert.Equal(t, 1, sum1.Statements[1].Range.Start.Line)
	assert.Equal(t, 1, sum1.Statements[1].HeaderRange.Start.Line)
	assert.Len(t, memo1.stmts.entries, 2)

	// Insert 3 lines and leading spaces above the unchanged statements.
	require.NoError(t, eng.ChangeDocument(uri, 2, []syntax.TextChange{{
		Range: &syntax.Range{Start: syntax.Position{Line: 0, Character: 0}, End: syntax.Position{Line: 0, Character: 0}},
		Text:  "-- header line 1\n-- header line 2\n\n    ",
	}}))

	s2, err := eng.Snapshot(uri)
	require.NoError(t, err)
	cp2 := *s2.snap
	cp2.cost = newCostMemo(memo1)

	sum2 := cp2.documentCost()

	// Compare against a fresh uncached calculation on the exact same snapshot.
	cpFresh := *s2.snap
	cpFresh.cost = nil
	expected := cpFresh.documentCost()

	assert.Equal(t, expected, sum2)
	require.Len(t, sum2.Statements, 2)
	assert.Equal(t, 3, sum2.Statements[0].Range.Start.Line)
	assert.Equal(t, 4, sum2.Statements[0].Range.Start.Character)
	assert.Equal(t, 3, sum2.Statements[0].HeaderRange.Start.Line)
	assert.Equal(t, 4, sum2.Statements[0].HeaderRange.Start.Character)
	assert.Equal(t, 4, sum2.Statements[1].Range.Start.Line)
	assert.Equal(t, 4, sum2.Statements[1].HeaderRange.Start.Line)
	// Both statements hit the existing cache entries without growing the cache.
	assert.Len(t, memo1.stmts.entries, 2)
}

// TestCostMemoInvalidatesOnStoreTableAndDryRunUpdates checks immediate
// invalidation when Store receives new table metadata, updated table sizes,
// dry-run estimates, or dry-run TTL expiries across carried-forward memos.
func TestCostMemoInvalidatesOnStoreTableAndDryRunUpdates(t *testing.T) {
	t.Parallel()

	var (
		mu  sync.Mutex
		now = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	)
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()

		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "proj"
	opts.DefaultDataset = "ds"

	store, err := catalog.NewStore(opts, catalog.WithClock(clock))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	store.PutTable(makeMemoSizedTable("orders", 1000, 1<<30, false))

	eng, err := NewEngine(store, opts)
	require.NoError(t, err)

	uri := "file:///queries/store_inv.sql"
	sqlText := "SELECT id FROM proj.ds.orders;\nSELECT id FROM proj.ds.later_table;\n"
	eng.OpenDocument(uri, sqlText, 1, &DocumentConfig{Store: store, Options: opts})

	s1, err := eng.Snapshot(uri)
	require.NoError(t, err)
	memo1 := newCostMemo(nil)
	cp1 := *s1.snap
	cp1.cost = memo1

	sum1 := cp1.documentCost()
	require.Len(t, sum1.Statements, 1, "only orders has metadata initially")
	assert.Equal(t, int64(1<<30), sum1.Statements[0].BytesProcessed)

	// 1. Store receives metadata for later_table and updated size for orders.
	store.PutTable(makeMemoSizedTable("orders", 5000, 8<<30, false))
	store.PutTable(makeMemoSizedTable("later_table", 2000, 3<<30, false))

	// Even on the same snapshot (no ChangeDocument/NotifyCatalogChange), cost updates immediately.
	sum2 := cp1.documentCost()
	require.Len(t, sum2.Statements, 2)
	assert.Equal(t, int64(8<<30), sum2.Statements[0].BytesProcessed)
	assert.Equal(t, int64(3<<30), sum2.Statements[1].BytesProcessed)

	// 2. Dry-run result arrives and carries across a newCostMemo edit.
	store.PutDryRun("proj", "ds", "SELECT id FROM proj.ds.orders", &catalog.DryRunResult{
		TotalBytesProcessed: 25 << 20,
		TotalBytesBilled:    25 << 20,
		Accuracy:            "PRECISE",
		StatementType:       "SELECT",
	})

	cp2 := *s1.snap
	cp2.cost = newCostMemo(memo1)
	sum3 := cp2.documentCost()
	require.Len(t, sum3.Statements, 2)
	assert.Equal(t, CostSourceDryRun, sum3.Statements[0].Source)
	assert.Equal(t, int64(25<<20), sum3.Statements[0].BytesProcessed)
	assert.Equal(t, CostSourceOffline, sum3.Statements[1].Source)

	// 3. Dry-run TTL expires without Store mutation: carried memo must invalidate.
	advance(6 * time.Minute)
	cp3 := *s1.snap
	cp3.cost = newCostMemo(cp2.cost)
	sum4 := cp3.documentCost()
	require.Len(t, sum4.Statements, 2)
	assert.Equal(t, CostSourceOffline, sum4.Statements[0].Source)
	assert.Equal(t, int64(8<<30), sum4.Statements[0].BytesProcessed)
}

// TestCostMemoInvalidatesOnScriptOverlayChanges checks that editing a
// CREATE TEMP TABLE, CREATE OR REPLACE TABLE, or ALTER TABLE statement above
// an unchanged SELECT invalidates the cached statement cost immediately.
func TestCostMemoInvalidatesOnScriptOverlayChanges(t *testing.T) {
	t.Parallel()

	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "proj"
	opts.DefaultDataset = "ds"

	store, err := catalog.NewStore(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	store.PutTable(makeMemoSizedTable("base_tbl", 1000, 2<<30, false))
	store.PutTable(makeMemoSizedTable("other_tbl", 5000, 9<<30, false))

	eng, err := NewEngine(store, opts)
	require.NoError(t, err)

	uri := "file:///queries/overlay_inv.sql"

	// Case 1: CREATE TEMP TABLE added/changed above unchanged SELECT.
	v1 := "SELECT id FROM proj.ds.base_tbl;\n"
	eng.OpenDocument(uri, v1, 1, &DocumentConfig{Store: store, Options: opts})
	s1, err := eng.Snapshot(uri)
	require.NoError(t, err)
	memo := newCostMemo(nil)
	cp1 := *s1.snap
	cp1.cost = memo
	sum1 := cp1.documentCost()
	require.Len(t, sum1.Statements, 1)
	assert.Equal(t, int64(2<<30), sum1.Statements[0].BytesProcessed)

	// Case 2: CREATE OR REPLACE TABLE shadows proj.ds.base_tbl with an empty overlay table.
	v2 := "CREATE OR REPLACE TABLE proj.ds.base_tbl (id INT64);\nSELECT id FROM proj.ds.base_tbl;\n"
	eng.OpenDocument(uri, v2, 2, &DocumentConfig{Store: store, Options: opts})
	s2, err := eng.Snapshot(uri)
	require.NoError(t, err)
	cp2 := *s2.snap
	cp2.cost = newCostMemo(memo)
	sum2 := cp2.documentCost()

	cp2Fresh := *s2.snap
	cp2Fresh.cost = nil
	assert.Equal(t, cp2Fresh.documentCost(), sum2)
	assert.Empty(t, sum2.Statements, "shadowed CREATE OR REPLACE TABLE has no offline byte size")

	// Case 3: CREATE TEMP TABLE + ALTER TABLE changes overlay digest across edits.
	v3 := "CREATE TEMP TABLE tmp_stage AS SELECT id FROM proj.ds.base_tbl;\nSELECT id FROM tmp_stage;\n"
	eng.OpenDocument(uri, v3, 3, &DocumentConfig{Store: store, Options: opts})
	s3, err := eng.Snapshot(uri)
	require.NoError(t, err)
	cp3 := *s3.snap
	cp3.cost = newCostMemo(cp2.cost)
	sum3 := cp3.documentCost()

	cp3Fresh := *s3.snap
	cp3Fresh.cost = nil
	assert.Equal(t, cp3Fresh.documentCost(), sum3)
	require.Len(t, sum3.Statements, 1)
	assert.Equal(t, int64(2<<30), sum3.Statements[0].BytesProcessed)

	// Alter the temp table and switch CTAS source to other_tbl.
	v4 := "CREATE TEMP TABLE tmp_stage AS SELECT id FROM proj.ds.other_tbl;\nALTER TABLE tmp_stage ADD COLUMN extra STRING;\nSELECT id FROM tmp_stage;\n"
	eng.OpenDocument(uri, v4, 4, &DocumentConfig{Store: store, Options: opts})
	s4, err := eng.Snapshot(uri)
	require.NoError(t, err)
	cp4 := *s4.snap
	cp4.cost = newCostMemo(cp3.cost)
	sum4 := cp4.documentCost()

	cp4Fresh := *s4.snap
	cp4Fresh.cost = nil
	assert.Equal(t, cp4Fresh.documentCost(), sum4)
	require.Len(t, sum4.Statements, 1)
	assert.Equal(t, int64(9<<30), sum4.Statements[0].BytesProcessed)
}

// TestCostMemoInvalidatesOnConfigChanges checks that changing DefaultProject,
// DefaultDataset, CostPricePerTiBUSD, or warning thresholds invalidates cached
// statement costs immediately.
func TestCostMemoInvalidatesOnConfigChanges(t *testing.T) {
	t.Parallel()

	opts1 := bqconfig.DefaultLSPOptions()
	opts1.DefaultProject = "proj"
	opts1.DefaultDataset = "ds1"

	store1, err := catalog.NewStore(opts1)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store1.Close() })

	t1 := makeMemoSizedTable("events", 1000, BytesPerTiB, false)
	t1.Ref.Dataset = "ds1"
	store1.PutTable(t1)

	t2 := makeMemoSizedTable("events", 1000, 4*BytesPerTiB, false)
	t2.Ref.Dataset = "ds2"
	store1.PutTable(t2)

	eng, err := NewEngine(store1, opts1)
	require.NoError(t, err)

	uri := "file:///queries/cfg_inv.sql"
	eng.OpenDocument(uri, "SELECT id FROM events;\n", 1, &DocumentConfig{Store: store1, Options: opts1})

	s1, err := eng.Snapshot(uri)
	require.NoError(t, err)
	memo1 := newCostMemo(nil)
	cp1 := *s1.snap
	cp1.cost = memo1

	sum1 := cp1.documentCost()
	require.Len(t, sum1.Statements, 1)
	assert.Equal(t, BytesPerTiB, sum1.Statements[0].BytesProcessed)
	assert.InDelta(t, 6.25, sum1.Statements[0].EstimatedCostUSD, 1e-6)
	assert.False(t, sum1.Statements[0].ExceedsThreshold)

	// Switch default dataset to ds2 and price/threshold options.
	opts2 := opts1.Clone()
	opts2.DefaultDataset = "ds2"
	opts2.CostPricePerTiBUSD = 10.0
	opts2.CostWarningThresholdUSD = 20.0

	store2, err := catalog.NewStore(opts2)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store2.Close() })
	store2.PutTable(t2)

	eng.UpdateDocumentConfig(uri, &DocumentConfig{Store: store2, Options: opts2})
	s2, err := eng.Snapshot(uri)
	require.NoError(t, err)
	cp2 := *s2.snap
	cp2.cost = newCostMemo(memo1)

	sum2 := cp2.documentCost()
	require.Len(t, sum2.Statements, 1)
	assert.Equal(t, 4*BytesPerTiB, sum2.Statements[0].BytesProcessed)
	assert.InDelta(t, 40.0, sum2.Statements[0].EstimatedCostUSD, 1e-6)
	assert.True(t, sum2.Statements[0].ExceedsThreshold)
	assert.Equal(t, "$40.00", sum2.FormattedCost)
	assert.Equal(t, "$20.00", sum2.Statements[0].ThresholdReason)

	// Changing ONLY CostCurrencySymbol must invalidate stmtCostCache entries
	// even when the same store and stmtCostCache are carried forward.
	opts3 := opts2.Clone()
	opts3.CostCurrencySymbol = "€"
	require.NoError(t, eng.UpdateDocumentConfig(uri, &DocumentConfig{Store: store2, Options: opts3}))
	s3, err := eng.Snapshot(uri)
	require.NoError(t, err)
	cp3 := *s3.snap
	cp3.cost = newCostMemo(cp2.cost)

	sum3 := cp3.documentCost()
	require.Len(t, sum3.Statements, 1)
	assert.Equal(t, "€40.00", sum3.FormattedCost)
	assert.Equal(t, "€40.00", sum3.Statements[0].FormattedCost)
	assert.Contains(t, sum3.Statements[0].Label, "€40.00")
	assert.Contains(t, sum3.Summary, "€40.00")
	assert.Equal(t, "€20.00", sum3.Statements[0].ThresholdReason)
}

// TestCostMemoBoundsAndClear verifies strict max-entry and max-byte eviction
// bounds on stmtCostCache and zero heap retention after (*costMemo).clear().
func TestCostMemoBoundsAndClear(t *testing.T) {
	t.Parallel()

	// Nil receiver clear must not panic.
	var nilMemo *costMemo
	nilMemo.clear()

	cache := &stmtCostCache{
		maxEntries: 4,
		maxBytes:   2048,
	}

	for i := range 10 {
		var h [32]byte
		h[0] = byte(i + 1)
		key := stmtCostKey{stmtHash: h}
		val := cachedStmtCost{approxBytes: 300}
		cache.put(key, val)
		assert.LessOrEqual(t, len(cache.entries), 4)
		assert.LessOrEqual(t, cache.approxBytes, 2048)
	}
	assert.Len(t, cache.entries, 4)

	// Byte bound tighter than entry bound evicts until under maxBytes.
	byteCache := &stmtCostCache{
		maxEntries: 100,
		maxBytes:   1000,
	}
	for i := range 10 {
		var h [32]byte
		h[0] = byte(i + 1)
		byteCache.put(stmtCostKey{stmtHash: h}, cachedStmtCost{approxBytes: 400})
		assert.LessOrEqual(t, byteCache.approxBytes, 1000)
	}
	assert.LessOrEqual(t, len(byteCache.entries), 2)

	// clear() releases both summary and shared stmtCostCache maps/slices.
	m := &costMemo{
		summary: &DocumentCostSummary{URI: "file:///a.sql"},
		stmts:   cache,
	}
	m.clear()
	assert.Nil(t, m.summary)
	assert.Nil(t, m.snap)
	assert.Nil(t, m.stmts)
	assert.Nil(t, cache.entries)
	assert.Nil(t, cache.order)
	assert.Zero(t, cache.approxBytes)
}

// TestCostMemoConcurrentV1V2Snapshots exercises concurrent DocumentCost calls
// on v1 and v2 snapshots sharing a carried-forward stmtCostCache under -race,
// interleaved with Store mutations and clear().
func TestCostMemoConcurrentV1V2Snapshots(t *testing.T) {
	t.Parallel()

	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "proj"
	opts.DefaultDataset = "ds"

	store, err := catalog.NewStore(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	for i := range 10 {
		store.PutTable(makeMemoSizedTable(fmt.Sprintf("tbl_%d", i), 1000, int64(i+1)<<30, false))
	}

	eng, err := NewEngine(store, opts)
	require.NoError(t, err)

	var b strings.Builder
	for i := range 10 {
		fmt.Fprintf(&b, "SELECT id FROM proj.ds.tbl_%d;\n", i)
	}

	uri := "file:///queries/race.sql"
	eng.OpenDocument(uri, b.String(), 1, &DocumentConfig{Store: store, Options: opts})
	s1, err := eng.Snapshot(uri)
	require.NoError(t, err)

	require.NoError(t, eng.ChangeDocument(uri, 2, []syntax.TextChange{{
		Range: &syntax.Range{Start: syntax.Position{Line: 0, Character: 0}, End: syntax.Position{Line: 0, Character: 0}},
		Text:  "-- shift\n\n",
	}}))
	s2, err := eng.Snapshot(uri)
	require.NoError(t, err)

	v1 := *s1.snap
	v1.cost = newCostMemo(nil)
	v2 := *s2.snap
	v2.cost = newCostMemo(v1.cost)

	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 50 {
				sum := v1.documentCost()
				if assert.Len(t, sum.Statements, 10) {
					assert.Equal(t, 0, sum.Statements[0].Range.Start.Line)
				}
			}
		})
		wg.Go(func() {
			for range 50 {
				sum := v2.documentCost()
				if assert.Len(t, sum.Statements, 10) {
					assert.Equal(t, 2, sum.Statements[0].Range.Start.Line)
				}
			}
		})
	}

	wg.Go(func() {
		for i := range 20 {
			store.PutTable(makeMemoSizedTable("tbl_0", 1000, int64(i+2)<<30, false))
			store.PutDryRun("proj", "ds", "SELECT id FROM proj.ds.tbl_1", &catalog.DryRunResult{
				TotalBytesProcessed: int64(i+1) << 20,
				TotalBytesBilled:    int64(i+1) << 20,
				Accuracy:            "PRECISE",
				StatementType:       "SELECT",
			})
		}
	})

	wg.Wait()

	// Clearing v2 must not break a subsequent v1 call.
	v2.cost.clear()
	sumAfterClear := v1.documentCost()
	require.Len(t, sumAfterClear.Statements, 10)
	assert.Equal(t, 0, sumAfterClear.Statements[0].Range.Start.Line)
}

func TestStatementRangesMatchesOrigAndHeader(t *testing.T) {
	t.Parallel()

	text := "-- lead comment\n  SELECT 1;\n/* block */ SELECT 2;\n   \n{% if x %}\nSELECT 3;\n{% endif %}\n"
	tokens := syntax.Scan(text)
	snap := &DocumentSnapshot{Text: text, Tokens: tokens, LineIndex: syntax.NewLineIndex(text)}

	for _, sp := range syntax.SplitStatements(text, tokens) {
		st := &AnalyzedStatement{
			OrigSpan:      syntax.ByteSpan{Start: sp.Start, End: sp.End},
			statementData: &statementData{},
		}
		gotOrig, gotHeader := statementRanges(snap, st)
		assert.Equal(t, statementOrigRange(snap, st), gotOrig)
		assert.Equal(t, statementHeaderRange(snap, st), gotHeader)
	}
}

func buildCostBench120Doc() string {
	var b strings.Builder
	for i := range 120 {
		if i > 0 {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, "-- Statement %d\n", i)
		for line := range 20 {
			fmt.Fprintf(&b, "-- comment padding line %d for statement %d\n", line, i)
		}
		fmt.Fprintf(&b, "SELECT id, SUM(x) AS total_x\nFROM `proj.ds.tbl_%d`\nWHERE y > %d\nGROUP BY 1;\n", i%20, i)
	}

	return b.String()
}

// BenchmarkDocumentCost120Stmts300Edits measures 300 single-character edits
// (including newlines) into a 120-statement (~3,000-line) buffer with sized
// tables and BigQueryAPIEnabled=true, comparing a fresh uncached memo per edit
// against carrying the per-statement cost cache forward via newCostMemo.
func BenchmarkDocumentCost120Stmts300Edits(b *testing.B) {
	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "proj"
	opts.DefaultDataset = "ds"
	opts.BigQueryAPIEnabled = true
	opts.CacheDir = ""

	store, err := catalog.NewStore(opts)
	require.NoError(b, err)
	b.Cleanup(func() { _ = store.Close() })

	for i := range 20 {
		store.PutTable(makeMemoSizedTable(fmt.Sprintf("tbl_%d", i), 10000, int64(i+1)<<30, false))
	}

	eng, err := NewEngine(store, opts)
	require.NoError(b, err)

	uri := "file:///bench/120_stmts.sql"
	text := buildCostBench120Doc()
	eng.OpenDocument(uri, text, 1, &DocumentConfig{Store: store, Options: opts})

	marker := "WHERE y > 60"
	off := strings.Index(text, marker) + len(marker)
	pos := syntax.NewLineIndex(text).PositionAt(off)

	const numEdits = 300
	snaps := make([]*DocumentSnapshot, 0, numEdits)
	version := 1
	for i := range numEdits {
		version++
		ins := " "
		if i%10 == 0 {
			ins = "\n"
		}
		require.NoError(b, eng.ChangeDocument(uri, version, []syntax.TextChange{{
			Range: &syntax.Range{Start: pos, End: pos},
			Text:  ins,
		}}))
		s, snapErr := eng.Snapshot(uri)
		require.NoError(b, snapErr)
		snaps = append(snaps, s.snap)
	}

	b.Run("uncached_fresh_memo", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			for _, snap := range snaps {
				cp := *snap
				cp.cost = &costMemo{}
				_ = cp.documentCost()
			}
		}
	})

	b.Run("cached_carried_memo", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			var prev *costMemo
			for _, snap := range snaps {
				cp := *snap
				cp.cost = newCostMemo(prev)
				_ = cp.documentCost()
				prev = cp.cost
			}
		}
	})
}

// BenchmarkDocumentCost3000Corpus measures DocumentCost on a ~3,000-statement
// bqlint corpus buffer after a newline insert near the middle, comparing a
// fresh uncached memo against a carried-forward newCostMemo.
func BenchmarkDocumentCost3000Corpus(b *testing.B) {
	eng, text := corpusEditorEngine(b, 3000)

	mid := len(text) / 2
	off := mid + strings.Index(text[mid:], "customer_id") + len("customer_id")
	pos := syntax.NewLineIndex(text).PositionAt(off)

	uri := "untitled:cost_corpus_bench.sql"
	eng.OpenDocument(uri, text, 1, nil)
	s1, err := eng.Snapshot(uri)
	require.NoError(b, err)

	seedSnap := *s1.snap
	seedSnap.cost = newCostMemo(nil)
	seedSum := seedSnap.documentCost()
	require.Greater(b, len(seedSum.Statements), 1500)

	require.NoError(b, eng.ChangeDocument(uri, 2, []syntax.TextChange{{
		Range: &syntax.Range{Start: pos, End: pos},
		Text:  "\n",
	}}))
	s2, err := eng.Snapshot(uri)
	require.NoError(b, err)

	b.Run("uncached_fresh_memo", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			cp := *s2.snap
			cp.cost = &costMemo{}
			_ = cp.documentCost()
		}
	})

	b.Run("cached_carried_memo", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			cp := *s2.snap
			cp.cost = newCostMemo(seedSnap.cost)
			_ = cp.documentCost()
		}
	})
}

// TestCostMemoTrailingOverlayDoesNotSuppressRefreshOrPoisonCache verifies
// MAJOR-01 and MAJOR-01b: trailing CREATE OR REPLACE TABLE / ALTER TABLE
// statements and self-referencing CTAS must not suppress Store.PutTable
// byte-count refreshes or poison stmtCostCache, while a prior CREATE overlay
// continues to shadow the catalog table.
func TestCostMemoTrailingOverlayDoesNotSuppressRefreshOrPoisonCache(t *testing.T) {
	t.Parallel()

	const (
		twoGiB   = int64(2) << 30
		eightGiB = int64(8) << 30
	)

	newTestSetup := func(t *testing.T) (*catalog.Store, *bqconfig.LSPOptions, *Engine) {
		t.Helper()
		opts := bqconfig.DefaultLSPOptions()
		opts.CacheDir = ""
		opts.BigQueryAPIEnabled = false
		opts.DefaultProject = "proj"
		opts.DefaultDataset = "ds"

		store, err := catalog.NewStore(opts)
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close() })
		store.PutTable(makeMemoSizedTable("base_tbl", 1000, twoGiB, false))

		eng, err := NewEngine(store, opts)
		require.NoError(t, err)

		return store, opts, eng
	}

	assertWarmColdParity := func(
		t *testing.T,
		store *catalog.Store,
		opts *bqconfig.LSPOptions,
		uri string,
		version int,
		doc string,
		warmBytes int64,
		wantBytes int64,
		msg string,
	) {
		t.Helper()
		assert.Equal(t, wantBytes, warmBytes, msg)

		coldEng, err := NewEngine(store, opts)
		require.NoError(t, err)
		require.NoError(t, coldEng.OpenDocument(uri, doc, version, &DocumentConfig{Store: store, Options: opts}))
		coldCost, err := coldEng.DocumentCost(t.Context(), uri)
		require.NoError(t, err)
		assert.Equal(t, coldCost.TotalBytesProcessed, warmBytes, "warm vs cold parity: "+msg)
	}

	t.Run("trailing_create_or_replace_and_delete", func(t *testing.T) {
		t.Parallel()
		store, opts, warmEng := newTestSetup(t)
		ctx := t.Context()

		const uri = "file:///cost/trailing_create.sql"
		docV1 := "SELECT id FROM proj.ds.base_tbl;\nCREATE OR REPLACE TABLE proj.ds.base_tbl (id INT64);\n"
		require.NoError(t, warmEng.OpenDocument(uri, docV1, 1, &DocumentConfig{Store: store, Options: opts}))

		costBefore, err := warmEng.DocumentCost(ctx, uri)
		require.NoError(t, err)
		require.Len(t, costBefore.Statements, 1)
		assert.Equal(t, twoGiB, costBefore.TotalBytesProcessed)

		// Background catalog refresh updates table size without InvalidateCatalog.
		store.PutTable(makeMemoSizedTable("base_tbl", 4000, eightGiB, false))

		costAfterPut, err := warmEng.DocumentCost(ctx, uri)
		require.NoError(t, err)
		require.Len(t, costAfterPut.Statements, 1)
		assertWarmColdParity(t, store, opts, uri, 1, docV1, costAfterPut.TotalBytesProcessed, eightGiB,
			"trailing CREATE OR REPLACE TABLE must not suppress catalog byte refresh")

		docV2 := "SELECT id FROM proj.ds.base_tbl;\n"
		require.NoError(t, warmEng.ChangeDocument(uri, 2, []syntax.TextChange{{Text: docV2}}))
		costAfterDelete, err := warmEng.DocumentCost(ctx, uri)
		require.NoError(t, err)
		require.Len(t, costAfterDelete.Statements, 1)
		assertWarmColdParity(t, store, opts, uri, 2, docV2, costAfterDelete.TotalBytesProcessed, eightGiB,
			"deleting trailing CREATE OR REPLACE TABLE must not read poisoned cache entry")
	})

	t.Run("trailing_alter_table_and_delete", func(t *testing.T) {
		t.Parallel()
		store, opts, warmEng := newTestSetup(t)
		ctx := t.Context()

		const uri = "file:///cost/trailing_alter.sql"
		docV1 := "SELECT id FROM proj.ds.base_tbl;\nALTER TABLE proj.ds.base_tbl ADD COLUMN extra STRING;\n"
		require.NoError(t, warmEng.OpenDocument(uri, docV1, 1, &DocumentConfig{Store: store, Options: opts}))

		costBefore, err := warmEng.DocumentCost(ctx, uri)
		require.NoError(t, err)
		require.Len(t, costBefore.Statements, 1)
		assert.Equal(t, twoGiB, costBefore.TotalBytesProcessed)

		store.PutTable(makeMemoSizedTable("base_tbl", 4000, eightGiB, false))

		costAfterPut, err := warmEng.DocumentCost(ctx, uri)
		require.NoError(t, err)
		require.Len(t, costAfterPut.Statements, 1)
		assertWarmColdParity(t, store, opts, uri, 1, docV1, costAfterPut.TotalBytesProcessed, eightGiB,
			"trailing ALTER TABLE must not suppress catalog byte refresh")

		docV2 := "SELECT id FROM proj.ds.base_tbl;\n"
		require.NoError(t, warmEng.ChangeDocument(uri, 2, []syntax.TextChange{{Text: docV2}}))
		costAfterDelete, err := warmEng.DocumentCost(ctx, uri)
		require.NoError(t, err)
		require.Len(t, costAfterDelete.Statements, 1)
		assertWarmColdParity(t, store, opts, uri, 2, docV2, costAfterDelete.TotalBytesProcessed, eightGiB,
			"deleting trailing ALTER TABLE must not read poisoned cache entry")
	})

	t.Run("self_referencing_ctas_refreshes_catalog_bytes", func(t *testing.T) {
		t.Parallel()
		store, opts, warmEng := newTestSetup(t)
		ctx := t.Context()

		const uri = "file:///cost/self_ctas.sql"
		doc := "CREATE OR REPLACE TABLE proj.ds.base_tbl AS SELECT id FROM proj.ds.base_tbl;\n"
		require.NoError(t, warmEng.OpenDocument(uri, doc, 1, &DocumentConfig{Store: store, Options: opts}))

		costBefore, err := warmEng.DocumentCost(ctx, uri)
		require.NoError(t, err)
		require.Len(t, costBefore.Statements, 1)
		assert.Equal(t, twoGiB, costBefore.TotalBytesProcessed)

		store.PutTable(makeMemoSizedTable("base_tbl", 4000, eightGiB, false))

		costAfterPut, err := warmEng.DocumentCost(ctx, uri)
		require.NoError(t, err)
		require.Len(t, costAfterPut.Statements, 1)
		assertWarmColdParity(t, store, opts, uri, 1, doc, costAfterPut.TotalBytesProcessed, eightGiB,
			"self-referencing CTAS must refresh catalog table bytes")
	})

	t.Run("prior_create_overlay_shadows_catalog_refresh", func(t *testing.T) {
		t.Parallel()
		store, opts, warmEng := newTestSetup(t)
		ctx := t.Context()

		const uri = "file:///cost/prior_overlay.sql"
		doc := "CREATE OR REPLACE TABLE proj.ds.base_tbl (id INT64);\nSELECT id FROM proj.ds.base_tbl;\n"
		require.NoError(t, warmEng.OpenDocument(uri, doc, 1, &DocumentConfig{Store: store, Options: opts}))

		store.PutTable(makeMemoSizedTable("base_tbl", 4000, eightGiB, false))

		costAfterPut, err := warmEng.DocumentCost(ctx, uri)
		require.NoError(t, err)
		assertWarmColdParity(t, store, opts, uri, 1, doc, costAfterPut.TotalBytesProcessed, 0,
			"prior CREATE OR REPLACE TABLE overlay must shadow catalog bytes")
	})
}

func TestStatementCostDirectiveRevisions(t *testing.T) {
	t.Parallel()
	const query = "SELECT id FROM proj.ds.items"
	const uri = "untitled:rates.sql"
	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "proj"
	opts.DefaultDataset = "ds"
	store, err := catalog.NewStore(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	store.PutTable(makeMemoSizedTable("items", 100, BytesPerTiB, false))
	cfg := &DocumentConfig{Store: store, Options: opts}
	for _, source := range []CostSource{CostSourceOffline, CostSourceDryRun} {
		if source == CostSourceDryRun {
			store.PutDryRun("proj", "ds", query, &catalog.DryRunResult{TotalBytesProcessed: BytesPerTiB, TotalBytesBilled: BytesPerTiB, Accuracy: "PRECISE", StatementType: "SELECT"})
		}
		warm, err := NewEngine(store, opts)
		require.NoError(t, err)
		for i, tc := range []struct {
			directive string
			price     float64
			warn      bool
		}{
			{"", 6.25, false},
			{`-- bqlang: cost.price_per_tib = 12.5, cost.warn_above = "1 GB"`, 12.5, true},
			{`-- bqlang: cost.price_per_tib = 12.5, cost.warn_above = "2 TB"`, 12.5, false},
			{`-- bqlang: cost.price_per_tib = 12.5, cost.warn_above = "$10"`, 12.5, true},
			{"", 6.25, false},
		} {
			text := query + ";\n" + tc.directive + "\n" + query + ";\n"
			if i == 0 {
				require.NoError(t, warm.OpenDocument(uri, text, i+1, cfg))
			} else {
				require.NoError(t, warm.ChangeDocument(uri, i+1, []syntax.TextChange{{Text: text}}))
			}
			got, err := warm.DocumentCost(t.Context(), uri)
			require.NoError(t, err)
			cold, err := NewEngine(store, opts)
			require.NoError(t, err)
			require.NoError(t, cold.OpenDocument(uri, text, i+1, cfg))
			want, err := cold.DocumentCost(t.Context(), uri)
			require.NoError(t, err)
			assert.Equal(t, want, got)
			require.Len(t, got.Statements, 2)
			for _, st := range got.Statements {
				assert.Equal(t, source, st.Source)
			}
			assert.False(t, got.Statements[0].ExceedsThreshold)
			assert.InDelta(t, 6.25, got.Statements[0].EstimatedCostUSD, 1e-10)
			assert.Equal(t, tc.warn, got.Statements[1].ExceedsThreshold)
			assert.InDelta(t, tc.price, got.Statements[1].EstimatedCostUSD, 1e-10)
			assert.Equal(t, tc.warn, got.ExceedsThreshold)
			assert.InDelta(t, 6.25+tc.price, got.TotalEstimatedCostUSD, 1e-10)
			cold.CloseDocument(uri)
		}
		warm.CloseDocument(uri)
	}
}

// costTestEngine returns an engine whose store prices proj.ds.items at
// one TiB.
func costTestEngine(t *testing.T) (*Engine, *catalog.Store, *DocumentConfig) {
	t.Helper()

	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "proj"
	opts.DefaultDataset = "ds"
	store, err := catalog.NewStore(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	store.PutTable(makeMemoSizedTable("items", 100, BytesPerTiB, false))
	eng, err := NewEngine(store, opts)
	require.NoError(t, err)

	return eng, store, &DocumentConfig{Store: store, Options: opts}
}

func TestDocumentCostCurrency(t *testing.T) {
	t.Parallel()

	const (
		query = "SELECT id FROM proj.ds.items;\n"
		euro  = "-- bqlang: cost.currency_symbol = \"€\"\n"
	)
	for _, tc := range []struct {
		name, text, cost string
	}{
		{"mixed", query + euro + query, "mixed currencies"},
		{"all_statements_euro", "-- header\n\n" + euro + query + euro + query, "€12.50"},
		{"no_directives", query + query, "$12.50"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			eng, _, cfg := costTestEngine(t)
			const uri = "untitled:currency.sql"
			require.NoError(t, eng.OpenDocument(uri, tc.text, 1, cfg))
			got, err := eng.DocumentCost(t.Context(), uri)
			require.NoError(t, err)
			require.Len(t, got.Statements, 2)
			assert.Equal(t, tc.cost, got.FormattedCost)
			assert.Contains(t, got.Summary, tc.cost)
			assert.InDelta(t, got.Statements[0].EstimatedCostUSD+got.Statements[1].EstimatedCostUSD, got.TotalEstimatedCostUSD, 1e-10)
		})
	}
}

func TestScriptDryRunUsesFirstStatementCost(t *testing.T) {
	t.Parallel()

	eng, store, cfg := costTestEngine(t)
	const uri = "untitled:script.sql"
	const text = "-- header\n\n-- bqlang: cost.price_per_tib = 12.5, cost.warn_above = \"1 GB\"\n" +
		"DECLARE x INT64 DEFAULT 1;\nSELECT x FROM proj.ds.items;\n"
	require.NoError(t, eng.OpenDocument(uri, text, 1, cfg))
	_, snap, err := eng.ensureSnapshot(uri)
	require.NoError(t, err)
	require.True(t, isScriptDocument(snap))
	scriptSQL, ok := wholeScriptDryRunSQL(snap)
	require.True(t, ok)
	store.PutDryRun("proj", "ds", scriptSQL, &catalog.DryRunResult{
		TotalBytesProcessed: BytesPerTiB, TotalBytesBilled: BytesPerTiB, Accuracy: "PRECISE", StatementType: "SCRIPT",
	})

	got, err := eng.DocumentCost(t.Context(), uri)
	require.NoError(t, err)
	require.Len(t, got.Statements, 1)
	est := got.Statements[0]
	assert.Equal(t, CostSourceDryRun, est.Source)
	assert.InDelta(t, 12.5, est.EstimatedCostUSD, 1e-10)
	assert.True(t, est.ExceedsThreshold)
	assert.True(t, got.ExceedsThreshold)
	assert.InDelta(t, 12.5, got.TotalEstimatedCostUSD, 1e-10)
}
