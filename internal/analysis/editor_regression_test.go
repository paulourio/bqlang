package analysis

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/internal/syntax"
)

func TestOfflineCostIdentityAndCoverage(t *testing.T) {
	eng := newStage4BEngine(t)
	eng.defaultOpts.CostWarningThresholdBytes = 500
	eng.defaultStore.PutTable(makeMemoSizedTable("item_fact", 1, 100, false))
	eng.defaultStore.PutTable(makeMemoSizedTable("Item_fact", 1, 900, false))
	unknown := makeMemoSizedTable("unknown_fact", 1, 0, false)
	unknown.NumBytes = nil
	eng.defaultStore.PutTable(unknown)

	const uri = "untitled:coverage"
	sql := "SELECT a.id FROM ds.item_fact AS a JOIN ds.Item_fact AS b USING (id);\n" +
		"SELECT a.id FROM ds.item_fact AS a JOIN ds.unknown_fact AS b USING (id);\n" +
		"SELECT a.id FROM ds.Item_fact AS a JOIN ds.unknown_fact AS b USING (id)"
	require.NoError(t, eng.OpenDocument(uri, sql, 1, nil))
	defer eng.CloseDocument(uri)
	summary, err := eng.DocumentCost(t.Context(), uri)
	require.NoError(t, err)
	require.Len(t, summary.Statements, 3)
	require.EqualValues(t, 2000, summary.TotalBytesProcessed)
	require.True(t, summary.Partial)
	require.Contains(t, summary.Summary, "partial")
	require.NotContains(t, summary.Summary, "≤")
	require.EqualValues(t, 1000, summary.Statements[0].BytesProcessed)
	require.True(t, summary.Statements[0].ExceedsThreshold)
	require.Equal(t, "UPPER_BOUND", summary.Statements[0].Accuracy)
	for _, st := range summary.Statements[1:] {
		require.Equal(t, "PARTIAL", st.Accuracy)
		require.Contains(t, st.Label, "partial")
		require.NotContains(t, st.Label, "≤")
	}
	require.False(t, summary.Statements[1].ExceedsThreshold)
	require.True(t, summary.Statements[2].ExceedsThreshold)
	diags, err := eng.Diagnostics(t.Context(), uri)
	require.NoError(t, err)
	messages := make(map[int]string)
	for _, d := range diags {
		if d.Code == DiagCodeEstimatedCost {
			messages[d.Range.Start.Line] = d.Message
		}
	}
	require.Contains(t, messages[0], "exceeds threshold")
	require.Contains(t, messages[1], "cannot check")
	require.Contains(t, messages[2], "partial")
	require.Contains(t, messages[2], "exceeds threshold")

	require.NoError(t, eng.ChangeDocument(uri, 2, []syntax.TextChange{{Text: "SELECT id FROM ds.item_fact; SELECT id FROM ds.unknown_fact"}}))
	summary, err = eng.DocumentCost(t.Context(), uri)
	require.NoError(t, err)
	require.Len(t, summary.Statements, 1)
	require.True(t, summary.Partial)
	require.NotContains(t, summary.Summary, "≤")
	diags, err = eng.Diagnostics(t.Context(), uri)
	require.NoError(t, err)
	var missing []Diagnostic
	for _, d := range diags {
		if d.Code == DiagCodeEstimatedCost {
			missing = append(missing, d)
		}
	}
	require.Len(t, missing, 1)
	require.Contains(t, missing[0].Message, "cannot check")
	require.Positive(t, missing[0].Range.Start.Character)
}

func TestRetainedAfterLazyAndLateReads(t *testing.T) {
	eng := newStage4BEngine(t)
	const uri = "untitled:retained"
	require.NoError(t, eng.OpenDocument(uri, "SELECT 1", 1, nil))
	defer eng.CloseDocument(uri)
	old, err := eng.Snapshot(uri)
	require.NoError(t, err)
	entry := old.entry
	require.NoError(t, eng.ApplyChanges(uri, 2, []syntax.TextChange{{Text: strings.Repeat("\n", 12000)}}))
	require.Equal(t, entry.estimateRetainedBytesLocked(), eng.RetainedCacheBytes())
	budget := eng.RetainedCacheBytes()
	eng.SetMaxRetainedCacheBytes(budget)
	require.NotNil(t, entry.lineIdx)
	eng.SetMaxRetainedCacheBytes(budget - 1)
	require.Nil(t, entry.lineIdx)
	text, ok := eng.TextSnapshot(uri)
	require.True(t, ok)
	idx, ok := eng.LineIndex(uri)
	require.True(t, ok)
	require.Equal(t, 12000, idx.PositionAt(len(text.Text)).Line)
	require.Nil(t, entry.lineIdx)
	first, err := old.SemanticTokensFull(t.Context())
	require.NoError(t, err)
	require.Empty(t, entry.deltaHistory)
	require.Zero(t, eng.RetainedCacheBytes())
	require.NoError(t, eng.ChangeDocument(uri, 3, []syntax.TextChange{{Text: "SELECT 2"}}))
	delta, err := old.SemanticTokensFullDelta(t.Context(), first.ResultID)
	require.NoError(t, err)
	require.True(t, delta.IsDelta)
	require.Empty(t, entry.deltaHistory)
	_, err = eng.SemanticTokensFull(t.Context(), uri)
	require.NoError(t, err)
	require.Len(t, entry.deltaHistory, 1)
	_, err = eng.DocumentCost(t.Context(), uri)
	require.NoError(t, err)
	require.Equal(t, entry.estimateRetainedBytesLocked(), eng.RetainedCacheBytes())
}

func TestBatchEditsSequentialAndAtomic(t *testing.T) {
	eng := newStage4BEngine(t)
	const uri, src = "untitled:batch", "😀abc\r\nxyz"
	require.NoError(t, eng.OpenDocument(uri, src, 1, nil))
	defer eng.CloseDocument(uri)
	original, ok := eng.TextSnapshot(uri)
	require.True(t, ok)
	edit := func(line, a, b int, text string) syntax.TextChange {
		return syntax.TextChange{Range: &syntax.Range{Start: syntax.Position{Line: line, Character: a}, End: syntax.Position{Line: line, Character: b}}, Text: text}
	}
	changes := []syntax.TextChange{
		edit(0, 2, 4, "12"), edit(0, 3, 5, "34"), edit(0, 4, 5, "\n"),
		edit(1, 0, 0, "😀"), edit(1, 2, 2, "!"), edit(2, 0, 2, "AB"), edit(2, 1, 3, "CD"),
	}
	const want = "😀13\n😀!\r\nACD"
	eng.maxDocBytes = len(want) - 1
	require.ErrorIs(t, eng.ApplyChanges(uri, 2, changes), ErrDocumentTooLarge)
	after, ok := eng.TextSnapshot(uri)
	require.True(t, ok)
	require.Equal(t, original, after)
	eng.maxDocBytes++
	require.NoError(t, eng.ApplyChanges(uri, 2, changes))
	after, ok = eng.TextSnapshot(uri)
	require.True(t, ok)
	require.Equal(t, want, after.Text)
	require.Equal(t, src, original.Text)
	for i := range want {
		require.Equal(t, syntax.NewLineIndex(want).PositionAt(i), after.LineIndex.PositionAt(i))
	}
}

// A run of fixed-width edits should allocate a buffer and an index per
// batch. An allocation per replacement would exceed even this loose cap.
func TestBatchEditsBoundedCopies(t *testing.T) {
	const src = "SELECT 1"
	text := src + strings.Repeat(" ", 65536)
	index := syntax.NewLineIndex(text)
	edits := make([]syntax.TextChange, 256)
	for i := range edits {
		edits[i] = syntax.TextChange{Range: &syntax.Range{Start: syntax.Position{Character: 7}, End: syntax.Position{Character: 8}}, Text: string(rune('0' + i%10))}
	}
	var result string
	allocs := testing.AllocsPerRun(3, func() {
		entry := docEntry{text: text, lineIdx: index}
		if err := entry.applyChangesLocked(2, edits, len(text)); err != nil {
			t.Fatal(err)
		}
		result = entry.text
	})
	require.Equal(t, "SELECT 5", result[:len(src)])
	require.Less(t, allocs, float64(len(edits)/2))
}

func TestProjectedStorageAccounting(t *testing.T) {
	entry := &docEntry{text: "SELECT 1"}
	require.Zero(t, entry.estimateRetainedBytesLocked())
	entry.projected.SQL = entry.text
	require.Zero(t, entry.estimateRetainedBytesLocked())
	entry.projected.SQL = strings.Clone(entry.text)
	require.EqualValues(t, len(entry.text), entry.estimateRetainedBytesLocked())
}

func TestPendingEditBatchBounds(t *testing.T) {
	for _, n := range []int{8, 9, maxLKGEdits, maxLKGEdits + 1} {
		entry := &docEntry{text: "a", snapshot: &DocumentSnapshot{}}
		changes := make([]syntax.TextChange, n)
		for i := range changes {
			changes[i] = syntax.TextChange{Text: "x", Range: &syntax.Range{End: syntax.Position{Character: 1}}}
		}
		changes[n-1].Text = "xx"
		require.Error(t, entry.applyChangesLocked(2, changes, 1))
		require.Equal(t, "a", entry.text)
		require.NotNil(t, entry.snapshot)
		require.Nil(t, entry.lkgSnap)
		require.Nil(t, entry.lkgEdits)
		require.NoError(t, entry.applyChangesLocked(2, changes, 2))
		require.Equal(t, "xx", entry.text)
		if n > maxLKGEdits {
			require.Nil(t, entry.lkgSnap)
			require.Nil(t, entry.lkgEdits)
			continue
		}
		require.NotNil(t, entry.lkgSnap)
		require.Len(t, entry.lkgEdits, n)
		require.Equal(t, lkgEdit{end: 1, insLen: 2}, entry.lkgEdits[n-1])
	}
}

func TestRootCompletionAndScannedTableCache(t *testing.T) {
	eng := newSymbolTestEngine(t)
	meta := makeMemoSizedTable("item_fact", 1, 123, false)
	meta.Description = "Items"
	eng.defaultStore.PutTable(meta)
	snap := &DocumentSnapshot{Store: eng.defaultStore}
	root, _ := completeRootTablePath(t.Context(), snap, "", "proj", "ds", tablePathContext{partial: "item"}, tablePathEditContext{}, 0, CompletionHooks{})
	for _, items := range [][]CompletionItem{root, storeTablePathCompletions(snap, nil)} {
		var found bool
		for _, item := range items {
			if item.Label == "item_fact" && item.Detail == meta.Ref.FullName() && item.Documentation != nil {
				require.Equal(t, "Items", item.Documentation.Value)
				item.Documentation.Value = "changed"
				found = true
			}
		}
		require.True(t, found)
	}
	cached, ok := snap.Store.PeekTable(meta.Ref)
	require.True(t, ok)
	require.Equal(t, "Items", cached.Description)
	scanned := []TableCostBreakdown{
		{Table: "proj.ds.item_fact"},
		{Table: "proj.Ds.item_fact"},
		{Table: "proj.ds.Item_fact"},
		{Table: "proj.ds.item_fact", fromOverlay: true},
	}
	got := refreshScannedTables(snap, scanned)
	require.EqualValues(t, 123, got[0].NumBytes)
	require.Equal(t, scanned[1:], got[1:])
}
