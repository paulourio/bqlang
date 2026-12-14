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
