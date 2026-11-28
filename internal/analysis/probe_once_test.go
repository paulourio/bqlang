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

func newMemoryOnlyEngine(t *testing.T) (*catalog.Store, *Engine) {
	t.Helper()

	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "proj"
	opts.DefaultDataset = "ds"
	opts.CacheDir = ""
	opts.BigQueryAPIEnabled = false

	store, err := catalog.NewStore(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	eng, err := NewEngine(store, opts)
	require.NoError(t, err)

	return store, eng
}

func TestCachedStatementsProbeEachMissingTableOncePerPass(t *testing.T) {
	t.Parallel()

	store, eng := newMemoryOnlyEngine(t)

	lines := make([]string, 100)
	for i := range lines {
		lines[i] = fmt.Sprintf("SELECT %d AS v FROM `proj.ds.missing_%d`;", i, i%5)
	}

	const uri = "untitled:probe_once.sql"
	eng.OpenDocument(uri, strings.Join(lines, "\n"), 1, nil)

	before := store.Stats().GetTableCalls
	pos := syntax.Position{Line: 50, Character: len("SELECT 50")}
	require.NoError(t, eng.ChangeDocument(uri, 2, []syntax.TextChange{{
		Range: &syntax.Range{Start: pos, End: pos},
		Text:  "0",
	}}))
	_, err := eng.Diagnostics(t.Context(), uri)
	require.NoError(t, err)
	calls := store.Stats().GetTableCalls - before

	// One probe per distinct missing table on the cached statements, plus the
	// lookups of the re-analyzed statement itself.
	assert.LessOrEqual(t, calls, uint64(5+5), "GetTable calls for one edit")
}

// isUnresolved reports whether the latest analysis of uri failed to find
// proj.ds.table_0 in the catalog.
func isUnresolved(t *testing.T, eng *Engine, uri string) bool {
	t.Helper()

	refs, err := eng.UnresolvedTableRefs(uri)
	require.NoError(t, err)

	for _, ref := range refs {
		if ref.Table == "table_0" {
			return true
		}
	}

	return false
}

// editSecondLine changes only the second statement, so the first one is
// served from the statement cache.
func editSecondLine(t *testing.T, eng *Engine, uri string, version int) {
	t.Helper()

	pos := syntax.Position{Line: 1, Character: len("SELECT 2")}
	require.NoError(t, eng.ChangeDocument(uri, version, []syntax.TextChange{{
		Range: &syntax.Range{Start: pos, End: pos},
		Text:  "0",
	}}))
}

func TestCachedStatementSeesTableAddedByPutTable(t *testing.T) {
	t.Parallel()

	store, eng := newMemoryOnlyEngine(t)

	const uri = "untitled:late_put.sql"
	eng.OpenDocument(uri, "SELECT x FROM `proj.ds.table_0`;\nSELECT 2;", 1, nil)
	require.True(t, isUnresolved(t, eng, uri))

	store.PutTable(&catalog.TableMeta{
		Ref:    catalog.TableRef{Project: "proj", Dataset: "ds", Table: "table_0"},
		Schema: []catalog.ColumnMeta{{Name: "x", Type: "INT64"}},
	})
	editSecondLine(t, eng, uri, 2)
	assert.False(t, isUnresolved(t, eng, uri))
}

func TestCachedStatementSeesOtherProcessDiskWriteAfterTTL(t *testing.T) {
	t.Parallel()

	clock := &perfClock{now: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)}
	dir := t.TempDir()
	seedPerfTables(t, dir, clock.Now, 1)

	opts := perfOptions(dir, false)
	store, err := catalog.NewStore(opts, catalog.WithClock(clock.Now))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	eng, err := NewEngine(store, opts)
	require.NoError(t, err)

	const uri = "untitled:late_disk.sql"
	eng.OpenDocument(uri, "SELECT x FROM `proj.ds.table_0`;\nSELECT 2;", 1, nil)
	require.True(t, isUnresolved(t, eng, uri))

	seedPerfTables(t, dir, clock.Now, 0)
	editSecondLine(t, eng, uri, 2)
	assert.True(t, isUnresolved(t, eng, uri), "another process's row stays hidden within the miss TTL")

	clock.Advance(10 * time.Second)
	editSecondLine(t, eng, uri, 3)
	assert.False(t, isUnresolved(t, eng, uri), "the row appears after the miss TTL")
}

type perfClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *perfClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.now
}

func (c *perfClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}
