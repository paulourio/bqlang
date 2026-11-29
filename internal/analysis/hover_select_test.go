package analysis_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/internal/syntax"
)

const shakespeare = "`bigquery-public-data.samples.shakespeare`"

// TestHoverSelectKeywordShowsResultShape hovers the nth SELECT keyword of
// each query and checks the result the card describes. It is not parallel,
// since every case analyzes on the shared WASM runtime.
func TestHoverSelectKeywordShowsResultShape(t *testing.T) {
	eng := newShakespeareEngine(t)

	cases := []struct {
		name    string
		sql     string
		nth     int // which SELECT keyword, from 0
		want    []string
		notWant []string
	}{
		{
			name: "columns, with an unnamed one",
			sql:  "SELECT word, word_count * 2 AS dbl, LENGTH(word) FROM " + shakespeare,
			want: []string{"**`SELECT`** → 3 columns per row", "| `word` | `STRING` |", "| `dbl` | `INT64` |", "| *(unnamed)* | `INT64` |"},
		},
		{
			name: "lower-case keyword",
			sql:  "select corpus from " + shakespeare,
			want: []string{"→ 1 column per row", "| `corpus` | `STRING` |"},
		},
		{
			name: "AS STRUCT",
			sql:  "SELECT AS STRUCT word, corpus FROM " + shakespeare,
			want: []string{"**`SELECT AS STRUCT`** → one `STRUCT<word STRING, corpus STRING>` per row", "| `corpus` | `STRING` |"},
		},
		{
			name:    "AS VALUE",
			sql:     "SELECT AS VALUE word FROM " + shakespeare,
			want:    []string{"**`SELECT AS VALUE`** → one `STRING` per row"},
			notWant: []string{"| Column |"},
		},
		{
			name: "ARRAY of AS STRUCT",
			sql:  "SELECT ARRAY(SELECT AS STRUCT word, word_count FROM " + shakespeare + ") AS a",
			nth:  1,
			want: []string{"**`ARRAY(SELECT AS STRUCT …)`** → `ARRAY<STRUCT<word STRING, word_count INT64>>`", "| `word_count` | `INT64` |"},
		},
		{
			name: "ARRAY with ORDER BY",
			sql:  "SELECT ARRAY(SELECT word FROM " + shakespeare + " ORDER BY word) AS a",
			nth:  1,
			want: []string{"**`ARRAY(SELECT …)`** → `ARRAY<STRING>`"},
		},
		{
			name: "outer SELECT of an ARRAY subquery",
			sql:  "SELECT ARRAY(SELECT word FROM " + shakespeare + ") AS a",
			want: []string{"**`SELECT`** → 1 column per row", "| `a` | `ARRAY<STRING>` |"},
		},
		{
			name:    "scalar subquery",
			sql:     "SELECT (SELECT MAX(word_count) FROM " + shakespeare + ") AS m",
			nth:     1,
			want:    []string{"**`(SELECT …)`** → `INT64`"},
			notWant: []string{"$agg"},
		},
		{
			name:    "EXISTS",
			sql:     "SELECT EXISTS(SELECT 1 FROM " + shakespeare + ") AS e",
			nth:     1,
			want:    []string{"**`EXISTS(SELECT …)`** → `BOOL`"},
			notWant: []string{"| Column |"},
		},
		{
			name: "IN shows the compared column",
			sql:  "SELECT 1 IN (SELECT word_count FROM " + shakespeare + ") AS e",
			nth:  1,
			want: []string{"**`IN (SELECT …)`** → `BOOL`", "| `word_count` | `INT64` |"},
		},
		{
			name:    "second branch of a set operation shows its own names",
			sql:     "SELECT word FROM " + shakespeare + " UNION ALL SELECT corpus FROM " + shakespeare,
			nth:     1,
			want:    []string{"| `corpus` | `STRING` |"},
			notWant: []string{"`word`"},
		},
		{
			name:    "parenthesized branch",
			sql:     "(SELECT word FROM " + shakespeare + ") UNION ALL (SELECT corpus FROM " + shakespeare + ")",
			nth:     1,
			want:    []string{"| `corpus` | `STRING` |"},
			notWant: []string{"`word`"},
		},
		{
			name: "CREATE TABLE AS SELECT",
			sql:  "CREATE TEMP TABLE x AS SELECT word, 1 AS n FROM " + shakespeare,
			want: []string{"→ 2 columns per row", "| `n` | `INT64` |"},
		},
		{
			name: "Jinja document",
			sql:  "SELECT word FROM " + shakespeare + " {% if x %}WHERE TRUE{% endif %}",
			want: []string{"| `word` | `STRING` |"},
		},
	}

	for i, tc := range cases {
		uri := fmt.Sprintf("file:///select_hover_%d.sql", i)
		eng.OpenDocument(uri, tc.sql, 1, nil)

		off := nthSelect(t, tc.sql, tc.nth)
		h, err := eng.Hover(context.Background(), uri, syntax.NewLineIndex(tc.sql).PositionAt(off+2))
		require.NoError(t, err, tc.name)
		require.NotNil(t, h, tc.name)

		for _, w := range tc.want {
			assert.Contains(t, h.Contents.Value, w, tc.name)
		}

		for _, w := range tc.notWant {
			assert.NotContains(t, h.Contents.Value, w, tc.name)
		}

		require.NotNil(t, h.Range, tc.name)
		assert.Equal(t, syntax.NewLineIndex(tc.sql).RangeAt(off, off+len("SELECT")), *h.Range, "%s: the card covers the keyword", tc.name)
	}
}

// TestHoverSelectKeywordBoundsWideResults checks that SELECT * over a wide
// table lists maxSelectHoverFields columns and counts the rest.
func TestHoverSelectKeywordBoundsWideResults(t *testing.T) {
	eng := newShakespeareEngine(t)

	cols := make([]string, 60)
	for i := range cols {
		cols[i] = fmt.Sprintf("1 AS c%02d", i)
	}

	sql := "WITH w AS (SELECT " + strings.Join(cols, ", ") + ") SELECT * FROM w" //nolint:unqueryvet // SQL test fixture: SELECT * is the case under test
	uri := "file:///select_hover_wide.sql"
	eng.OpenDocument(uri, sql, 1, nil)

	off := nthSelect(t, sql, 1)
	h, err := eng.Hover(context.Background(), uri, syntax.NewLineIndex(sql).PositionAt(off+1))
	require.NoError(t, err)
	require.NotNil(t, h)
	assert.Contains(t, h.Contents.Value, "→ 60 columns per row")
	assert.Contains(t, h.Contents.Value, "| `c49` | `INT64` |")
	assert.NotContains(t, h.Contents.Value, "`c50`")
	assert.Contains(t, h.Contents.Value, "… and 10 more")
}

// TestHoverSelectKeywordLeavesOtherHovers checks the controls: other
// clause keywords keep their hover, and a SELECT whose statement does not
// resolve gets no result card. FROM has a card of its own; see
// TestHoverPipeOperatorsAndFromShowRows.
func TestHoverSelectKeywordLeavesOtherHovers(t *testing.T) {
	eng := newShakespeareEngine(t)
	ctx := context.Background()

	sql := "SELECT word FROM " + shakespeare + " WHERE word_count > 1"
	eng.OpenDocument("file:///where.sql", sql, 1, nil)
	h, err := eng.Hover(ctx, "file:///where.sql", syntax.NewLineIndex(sql).PositionAt(strings.Index(sql, "WHERE")+1))
	require.NoError(t, err)
	if h != nil {
		assert.NotContains(t, h.Contents.Value, "per row")
	}

	broken := "SELECT nope FROM missing_table"
	eng.OpenDocument("file:///broken.sql", broken, 1, nil)
	h, err = eng.Hover(ctx, "file:///broken.sql", syntax.NewLineIndex(broken).PositionAt(1))
	require.NoError(t, err)
	if h != nil {
		assert.NotContains(t, h.Contents.Value, "per row")
	}
}

func nthSelect(t *testing.T, sql string, n int) int {
	t.Helper()

	upper := strings.ToUpper(sql)
	off := -1
	for range n + 1 {
		next := strings.Index(upper[off+1:], "SELECT")
		require.GreaterOrEqual(t, next, 0, "SELECT #%d in %q", n, sql)
		off += 1 + next
	}

	return off
}
