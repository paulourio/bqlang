package analysis_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/internal/analysis"
	"github.com/paulourio/bqlang/internal/syntax"
)

func completeAtCursor(t *testing.T, eng *analysis.Engine, uri, doc string) *analysis.CompletionList {
	t.Helper()

	cursor := strings.IndexByte(doc, '^')
	require.GreaterOrEqual(t, cursor, 0, "doc %q must contain cursor marker '^'", doc)

	src := doc[:cursor] + doc[cursor+1:]
	eng.OpenDocument(uri, src, 1, nil)
	t.Cleanup(func() { eng.CloseDocument(uri) })

	list, err := eng.Complete(t.Context(), uri, syntax.NewLineIndex(src).PositionAt(cursor))
	require.NoError(t, err)
	require.NotNil(t, list)

	return list
}

func TestCompletionSuppressedImmediatelyAfterClosedBacktick(t *testing.T) {
	t.Parallel()

	_, eng := newTestStoreAndEngine(t)

	// Cursor sits right after a closing backtick (the "`" LSP trigger character).
	// No functions, columns, tables, or keywords can follow without "." or whitespace.
	cases := []struct {
		name string
		doc  string
	}{
		{"standalone FROM backtick table", "FROM `events`^"},
		{"SELECT FROM backtick table", "SELECT * FROM `events`^"},
		{"SELECT FROM 3-part backtick table", "SELECT * FROM `my-proj.analytics.events`^"},
		{"SELECT FROM separately quoted segments", "SELECT * FROM `my-proj`.`analytics`.`events`^"},
		{"SELECT FROM backtick table before WHERE", "SELECT * FROM `events`^\nWHERE event_date = '2026-01-01'"},
		{"JOIN backtick table", "SELECT * FROM users JOIN `events`^"},
		{"INSERT INTO backtick table", "INSERT INTO `events`^"},
		{"UPDATE backtick table", "UPDATE `events`^"},
		{"DELETE FROM backtick table", "DELETE FROM `events`^"},
		{"SELECT backtick column", "SELECT `event_date`^ FROM events"},
		{"SELECT qualified backtick column", "SELECT e.`event_date`^ FROM events e"},
		{"WHERE backtick column", "SELECT * FROM events WHERE `event_date`^"},
		{"escaped backslash before closing backtick", "SELECT `col\\\\`^ FROM events"},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			uri := fmt.Sprintf("file:///closed_bt_%d.sql", i)
			list := completeAtCursor(t, eng, uri, tc.doc)
			assert.Empty(t, list.Items, "doc %q", tc.doc)
			assert.False(t, list.IsIncomplete, "doc %q", tc.doc)
		})
	}

	// Positive controls: cursor inside an open or auto-closed backtick still completes.
	t.Run("inside backtick still completes table path", func(t *testing.T) {
		t.Parallel()

		list := completeAtCursor(t, eng, "file:///open_bt_from.sql", "SELECT * FROM `my-proj.analytics.^`")
		assert.Contains(t, completionLabels(list), "events")
	})

	t.Run("inside empty auto-closed backtick still completes table path", func(t *testing.T) {
		t.Parallel()

		list := completeAtCursor(t, eng, "file:///open_bt_empty.sql", "SELECT * FROM `^`")
		assert.Contains(t, completionLabels(list), "events")
	})

	t.Run("inside expression backtick still completes columns", func(t *testing.T) {
		t.Parallel()

		list := completeAtCursor(t, eng, "file:///open_bt_col.sql", "SELECT e.`^` FROM events e")
		assert.Contains(t, completionLabels(list), "event_date")
	})
}

func TestCompletionAfterTableReferenceNeverLeaksFunctionsOrColumns(t *testing.T) {
	t.Parallel()

	_, eng := newTestStoreAndEngine(t)

	cases := []struct {
		name       string
		doc        string
		wantLabels []string
		denyLabels []string
		wantEmpty  bool
	}{
		{
			name:       "standalone FROM after space",
			doc:        "FROM `events` ^",
			wantLabels: []string{"AS", "JOIN", "LEFT JOIN", "INNER JOIN", "RIGHT JOIN", "FULL JOIN", "CROSS JOIN"},
			denyLabels: []string{"WHERE", "SELECT", "ORDER BY", "ABS", "COUNT", "event_date"},
		},
		{
			name:       "standalone FROM after alias and space",
			doc:        "FROM `events` AS e ^",
			wantLabels: []string{"JOIN", "LEFT JOIN", "INNER JOIN", "RIGHT JOIN", "FULL JOIN", "CROSS JOIN"},
			denyLabels: []string{"AS", "WHERE", "SELECT", "ABS", "event_date"},
		},
		{
			name:      "standalone FROM explicit AS",
			doc:       "FROM `events` AS ^",
			wantEmpty: true,
		},
		{
			name:       "standalone FROM before pipe stage",
			doc:        "FROM `events` ^|> WHERE event_date = '2026-01-01'",
			wantLabels: []string{"AS", "JOIN", "LEFT JOIN"},
			denyLabels: []string{"WHERE", "ABS", "event_date"},
		},
		{
			name:       "pipe JOIN after space",
			doc:        "FROM `events` |> JOIN `users` ^",
			wantLabels: []string{"AS", "ON", "USING", "JOIN", "LEFT JOIN"},
			denyLabels: []string{"WHERE", "ABS", "event_date", "country"},
		},
		{
			name:       "WITH CTE followed by standalone FROM",
			doc:        "WITH c AS (SELECT 1 AS x) FROM `events` ^",
			wantLabels: []string{"AS", "JOIN", "LEFT JOIN"},
			denyLabels: []string{"WHERE", "ABS", "x", "event_date"},
		},
		{
			name:       "SELECT FROM backtick table after space",
			doc:        "SELECT * FROM `events` ^",
			wantLabels: []string{"AS", "WHERE", "GROUP BY", "HAVING", "QUALIFY", "ORDER BY", "LIMIT", "OFFSET", "JOIN", "LEFT JOIN", "UNION ALL"},
			denyLabels: []string{"ON", "USING", "SELECT", "AND", "CASE", "ABS", "ARRAY_AGG", "event_date", "tenant_id"},
		},
		{
			name:       "SELECT FROM unquoted table after space",
			doc:        "SELECT * FROM events ^",
			wantLabels: []string{"AS", "WHERE", "ORDER BY", "GROUP BY", "JOIN"},
			denyLabels: []string{"ON", "USING", "ABS", "DATE_TRUNC", "event_date"},
		},
		{
			name:       "SELECT FROM table typing clause prefix",
			doc:        "SELECT * FROM `events` WH^",
			wantLabels: []string{"WHERE", "AS", "JOIN"},
			denyLabels: []string{"ABS", "event_date", "CASE"},
		},
		{
			name:      "SELECT FROM explicit AS empty",
			doc:       "SELECT * FROM `events` AS ^",
			wantEmpty: true,
		},
		{
			name:      "SELECT FROM explicit AS typing alias",
			doc:       "SELECT * FROM `events` AS ev^",
			wantEmpty: true,
		},
		{
			name:      "SELECT FROM explicit AS opening backtick",
			doc:       "SELECT * FROM `events` AS `^",
			wantEmpty: true,
		},
		{
			name:      "SELECT FROM implicit alias opening backtick",
			doc:       "SELECT * FROM `events` `^",
			wantEmpty: true,
		},
		{
			name:       "SELECT FROM after explicit alias",
			doc:        "SELECT * FROM `events` AS e ^",
			wantLabels: []string{"WHERE", "GROUP BY", "ORDER BY", "LIMIT", "JOIN"},
			denyLabels: []string{"AS", "ON", "USING", "ABS", "ARRAY_AGG", "event_date"},
		},
		{
			name:       "SELECT FROM after implicit alias",
			doc:        "SELECT * FROM `events` e ^",
			wantLabels: []string{"WHERE", "GROUP BY", "ORDER BY", "LIMIT", "JOIN"},
			denyLabels: []string{"AS", "ON", "USING", "ABS", "ARRAY_AGG", "event_date"},
		},
		{
			name:       "SELECT FROM before existing WHERE",
			doc:        "SELECT * FROM `events` ^\nWHERE event_date = '2026-01-01'",
			wantLabels: []string{"AS", "JOIN", "WHERE"},
			denyLabels: []string{"ABS", "event_date"},
		},
		{
			name:       "SELECT FROM subquery after space",
			doc:        "SELECT * FROM (SELECT 1) ^",
			wantLabels: []string{"AS", "WHERE", "JOIN"},
			denyLabels: []string{"ABS", "event_date"},
		},
		{
			name:      "SELECT FROM subquery explicit AS",
			doc:       "SELECT * FROM (SELECT 1) AS ^",
			wantEmpty: true,
		},
		{
			name:       "SELECT FROM UNNEST after space",
			doc:        "SELECT * FROM UNNEST([1, 2]) ^",
			wantLabels: []string{"AS", "WHERE", "JOIN"},
			denyLabels: []string{"ABS", "COUNT"},
		},
		{
			name:      "SELECT FROM UNNEST explicit AS",
			doc:       "SELECT * FROM UNNEST([1, 2]) AS ^",
			wantEmpty: true,
		},
		{
			name:       "SELECT FROM UNNEST WITH OFFSET after space",
			doc:        "SELECT * FROM UNNEST([1, 2]) WITH OFFSET ^",
			wantLabels: []string{"AS", "WHERE", "JOIN"},
			denyLabels: []string{"ABS", "COUNT"},
		},
		{
			name:       "SELECT FROM comma join offers no ON or USING",
			doc:        "SELECT * FROM users, `events` ^",
			wantLabels: []string{"AS", "WHERE", "JOIN"},
			denyLabels: []string{"ON", "USING", "ABS", "event_date"},
		},
		{
			name:       "SELECT FROM CROSS JOIN offers no ON or USING",
			doc:        "SELECT * FROM users CROSS JOIN `events` ^",
			wantLabels: []string{"AS", "WHERE", "JOIN"},
			denyLabels: []string{"ON", "USING", "ABS", "event_date"},
		},
		{
			name:       "SELECT FROM LEFT JOIN offers ON and USING",
			doc:        "SELECT * FROM users LEFT JOIN `events` ^",
			wantLabels: []string{"AS", "ON", "USING", "WHERE", "JOIN"},
			denyLabels: []string{"ABS", "event_date", "country"},
		},
		{
			name:       "SELECT FROM LEFT JOIN after alias offers ON and USING without AS",
			doc:        "SELECT * FROM users LEFT JOIN `events` AS e ^",
			wantLabels: []string{"ON", "USING", "WHERE", "JOIN"},
			denyLabels: []string{"AS", "ABS", "event_date", "country"},
		},
		{
			name:       "SELECT FROM broken select list still suppresses functions after FROM",
			doc:        "SELECT , FROM `events` AS e ^",
			wantLabels: []string{"WHERE", "GROUP BY", "ORDER BY", "JOIN"},
			denyLabels: []string{"AS", "ABS", "event_date"},
		},
		{
			name:       "DELETE FROM target after space",
			doc:        "DELETE FROM `events` ^",
			wantLabels: []string{"AS", "WHERE"},
			denyLabels: []string{"JOIN", "ABS", "event_date"},
		},
		{
			name:      "DELETE FROM target explicit AS",
			doc:       "DELETE FROM `events` AS ^",
			wantEmpty: true,
		},
		{
			name:       "UPDATE target after space",
			doc:        "UPDATE `events` ^",
			wantLabels: []string{"AS", "SET"},
			denyLabels: []string{"WHERE", "ABS", "event_date"},
		},
		{
			name:       "INSERT INTO target after space",
			doc:        "INSERT INTO `events` ^",
			wantLabels: []string{"VALUES", "SELECT", "WITH"},
			denyLabels: []string{"AS", "WHERE", "ABS", "event_date"},
		},
		{
			name:       "MERGE INTO target after space",
			doc:        "MERGE INTO `events` ^",
			wantLabels: []string{"AS", "USING"},
			denyLabels: []string{"WHERE", "ABS", "event_date"},
		},
		{
			name:      "SELECT column explicit AS",
			doc:       "SELECT event_date AS ^ FROM events",
			wantEmpty: true,
		},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			uri := fmt.Sprintf("file:///post_table_%d.sql", i)
			list := completeAtCursor(t, eng, uri, tc.doc)

			if tc.wantEmpty {
				assert.Empty(t, list.Items, "doc %q", tc.doc)

				return
			}

			for _, it := range list.Items {
				assert.Equal(t, analysis.CompletionKindKeyword, it.Kind, "unexpected non-keyword %q (%v) for %q", it.Label, it.Kind, tc.doc)
			}

			labels := completionLabels(list)
			for _, want := range tc.wantLabels {
				assert.Contains(t, labels, want, "doc %q", tc.doc)
			}
			for _, deny := range tc.denyLabels {
				assert.NotContains(t, labels, deny, "doc %q", tc.doc)
			}
		})
	}

	// Negative controls: expression positions after FROM/JOIN/etc. MUST still offer columns and functions.
	exprControls := []struct {
		name     string
		doc      string
		wantCols []string
		wantFn   string
	}{
		{
			name:     "WHERE expression",
			doc:      "SELECT * FROM `events` WHERE ^",
			wantCols: []string{"event_date", "tenant_id"},
			wantFn:   "COALESCE",
		},
		{
			name:     "WHERE after backtick column and space",
			doc:      "SELECT * FROM `events` WHERE `event_date` ^",
			wantCols: []string{"event_date"},
			wantFn:   "COALESCE",
		},
		{
			name:     "JOIN ON expression",
			doc:      "SELECT * FROM users u JOIN `events` e ON ^",
			wantCols: []string{"event_date", "country"},
			wantFn:   "COALESCE",
		},
		{
			name:     "JOIN USING parens",
			doc:      "SELECT * FROM users JOIN `events` USING (^",
			wantCols: []string{"event_date", "country"},
			wantFn:   "COALESCE",
		},
		{
			name:     "GROUP BY expression",
			doc:      "SELECT * FROM `events` GROUP BY ^",
			wantCols: []string{"event_date", "tenant_id"},
			wantFn:   "DATE_TRUNC",
		},
		{
			name:     "ORDER BY expression",
			doc:      "SELECT * FROM `events` ORDER BY ^",
			wantCols: []string{"event_date", "tenant_id"},
			wantFn:   "COALESCE",
		},
		{
			name:   "FOR SYSTEM_TIME AS OF expression",
			doc:    "SELECT * FROM `events` FOR SYSTEM_TIME AS OF ^",
			wantFn: "CURRENT_TIMESTAMP",
		},
		{
			name:     "pipe stage after standalone FROM",
			doc:      "FROM `events` |> WHERE ^",
			wantCols: []string{"event_date", "tenant_id"},
			wantFn:   "COALESCE",
		},
		{
			name:     "EXTRACT FROM expression",
			doc:      "SELECT EXTRACT(DAY FROM ^) FROM events",
			wantCols: []string{"event_date"},
			wantFn:   "CURRENT_DATE",
		},
	}

	for i, tc := range exprControls {
		t.Run("control "+tc.name, func(t *testing.T) {
			t.Parallel()

			uri := fmt.Sprintf("file:///post_table_ctrl_%d.sql", i)
			list := completeAtCursor(t, eng, uri, tc.doc)
			labels := completionLabels(list)
			for _, col := range tc.wantCols {
				assert.Contains(t, labels, col, "doc %q", tc.doc)
			}
			if tc.wantFn != "" {
				assert.Contains(t, labels, tc.wantFn, "doc %q", tc.doc)
			}
		})
	}
}
