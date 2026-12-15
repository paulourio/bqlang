package analysis_test

import (
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/formatter"
	"github.com/paulourio/bqlang/internal/analysis"
)

var inlineDocSeq atomic.Int64

// inlineAt returns the suggestions for the cursor at the "|" in doc.
func inlineAt(t *testing.T, eng *analysis.Engine, cfg *analysis.DocumentConfig, doc string) []string {
	t.Helper()

	idx := strings.Index(doc, "|")
	require.GreaterOrEqual(t, idx, 0, "doc needs a | cursor")

	text := doc[:idx] + doc[idx+1:]
	uri := fmt.Sprintf("file:///inline_%d.sql", inlineDocSeq.Add(1))
	if strings.Contains(doc, "{%") {
		uri += ".j2"
	}

	eng.OpenDocument(uri, text, 1, cfg)
	t.Cleanup(func() { eng.CloseDocument(uri) })

	got, err := eng.InlineComplete(t.Context(), uri, utf16PosAfter(t, text, doc[:idx]))
	require.NoError(t, err)

	out := make([]string, len(got))
	for i, s := range got {
		out[i] = s.Text
	}

	return out
}

func partitionedTable(name, partType, field, fieldType string) *catalog.TableMeta {
	meta := &catalog.TableMeta{
		Ref:    catalog.TableRef{Project: "my-proj", Dataset: "analytics", Table: name},
		Type:   catalog.TableTypeTable,
		Schema: []catalog.ColumnMeta{{Name: "id", Type: "INT64"}},
	}
	if field != "" {
		meta.Schema = append(meta.Schema, catalog.ColumnMeta{Name: field, Type: fieldType})
	}

	if partType != "" {
		meta.TimePartitioning = &catalog.TimePartitioning{Type: partType, Field: field}
	}

	return meta
}

func requiredPartitionTable() *catalog.TableMeta {
	meta := partitionedTable("required", "DAY", "rdt", "DATE")
	meta.RequirePartitionFilter = true

	return meta
}

func newInlineEngine(t *testing.T) (*analysis.Engine, *catalog.Store) {
	t.Helper()

	store, eng := newTestStoreAndEngine(t)
	for _, m := range []*catalog.TableMeta{
		partitionedTable("events", "DAY", "event_dt", "DATE"),
		partitionedTable("logs", "DAY", "ts", "TIMESTAMP"),
		partitionedTable("visits", "DAY", "dtm", "DATETIME"),
		partitionedTable("ingested", "DAY", "", ""),
		partitionedTable("monthly", "MONTH", "dt", "DATE"),
		partitionedTable("hourly", "HOUR", "ts", "TIMESTAMP"),
		partitionedTable("plain", "", "", ""),
		requiredPartitionTable(),
	} {
		store.PutTable(m)
	}

	return eng, store
}

func TestInlinePartitionFilters(t *testing.T) {
	t.Parallel()

	eng, store := newInlineEngine(t)
	cfg := &analysis.DocumentConfig{Store: store}

	cases := map[string][]string{
		"SELECT id\n  FROM events |": {
			"WHERE event_dt = CURRENT_DATE()",
			"WHERE event_dt = DATE_SUB(CURRENT_DATE(), INTERVAL 1 DAY)",
			"WHERE event_dt >= DATE_SUB(CURRENT_DATE(), INTERVAL 7 DAY)",
		},
		"SELECT e.id\n  FROM analytics.events AS e\n|": {
			"WHERE e.event_dt = CURRENT_DATE()",
			"WHERE e.event_dt = DATE_SUB(CURRENT_DATE(), INTERVAL 1 DAY)",
			"WHERE e.event_dt >= DATE_SUB(CURRENT_DATE(), INTERVAL 7 DAY)",
		},
		"SELECT l.id FROM logs l |": {
			"WHERE DATE(l.ts) = CURRENT_DATE()",
			"WHERE DATE(l.ts) = DATE_SUB(CURRENT_DATE(), INTERVAL 1 DAY)",
			"WHERE DATE(l.ts) >= DATE_SUB(CURRENT_DATE(), INTERVAL 7 DAY)",
		},
		"SELECT id FROM visits |":   {"WHERE DATE(dtm) = CURRENT_DATE()", "WHERE DATE(dtm) = DATE_SUB(CURRENT_DATE(), INTERVAL 1 DAY)", "WHERE DATE(dtm) >= DATE_SUB(CURRENT_DATE(), INTERVAL 7 DAY)"},
		"SELECT id FROM ingested |": {"WHERE _PARTITIONDATE = CURRENT_DATE()", "WHERE _PARTITIONDATE = DATE_SUB(CURRENT_DATE(), INTERVAL 1 DAY)", "WHERE _PARTITIONDATE >= DATE_SUB(CURRENT_DATE(), INTERVAL 7 DAY)"},
		"SELECT id FROM monthly |":  {"WHERE dt >= DATE_TRUNC(CURRENT_DATE(), MONTH)"},
		"FROM events\n|":            {"|> WHERE event_dt = CURRENT_DATE()", "|> WHERE event_dt = DATE_SUB(CURRENT_DATE(), INTERVAL 1 DAY)", "|> WHERE event_dt >= DATE_SUB(CURRENT_DATE(), INTERVAL 7 DAY)"},

		// An existing WHERE without a partition predicate.
		"SELECT id FROM events WHERE id = 1 |": {
			"AND event_dt = CURRENT_DATE()",
			"AND event_dt = DATE_SUB(CURRENT_DATE(), INTERVAL 1 DAY)",
			"AND event_dt >= DATE_SUB(CURRENT_DATE(), INTERVAL 7 DAY)",
		},
		// A join: the partitioned table, by its alias.
		"SELECT e.id FROM events e\nJOIN plain p ON e.id = p.id\n|": {
			"WHERE e.event_dt = CURRENT_DATE()",
			"WHERE e.event_dt = DATE_SUB(CURRENT_DATE(), INTERVAL 1 DAY)",
			"WHERE e.event_dt >= DATE_SUB(CURRENT_DATE(), INTERVAL 7 DAY)",
		},
		// Two partitioned tables, each filtered; unaliased ones by name.
		"SELECT 1 FROM events JOIN logs USING (id) |": {
			"WHERE events.event_dt = CURRENT_DATE() AND DATE(logs.ts) = CURRENT_DATE()",
			"WHERE events.event_dt = DATE_SUB(CURRENT_DATE(), INTERVAL 1 DAY) AND DATE(logs.ts) = DATE_SUB(CURRENT_DATE(), INTERVAL 1 DAY)",
			"WHERE events.event_dt >= DATE_SUB(CURRENT_DATE(), INTERVAL 7 DAY) AND DATE(logs.ts) >= DATE_SUB(CURRENT_DATE(), INTERVAL 7 DAY)",
		},
		"SELECT 1 FROM events e CROSS JOIN plain p |": {
			"WHERE e.event_dt = CURRENT_DATE()",
			"WHERE e.event_dt = DATE_SUB(CURRENT_DATE(), INTERVAL 1 DAY)",
			"WHERE e.event_dt >= DATE_SUB(CURRENT_DATE(), INTERVAL 7 DAY)",
		},
		// A table that requires a partition filter comes first.
		"SELECT 1 FROM events e, required r |": {
			"WHERE r.rdt = CURRENT_DATE() AND e.event_dt = CURRENT_DATE()",
			"WHERE r.rdt = DATE_SUB(CURRENT_DATE(), INTERVAL 1 DAY) AND e.event_dt = DATE_SUB(CURRENT_DATE(), INTERVAL 1 DAY)",
			"WHERE r.rdt >= DATE_SUB(CURRENT_DATE(), INTERVAL 7 DAY) AND e.event_dt >= DATE_SUB(CURRENT_DATE(), INTERVAL 7 DAY)",
		},
		// Only the table the WHERE does not filter yet.
		"SELECT 1 FROM events e JOIN logs l ON e.id = l.id\nWHERE e.event_dt = CURRENT_DATE() |": {
			"AND DATE(l.ts) = CURRENT_DATE()",
			"AND DATE(l.ts) = DATE_SUB(CURRENT_DATE(), INTERVAL 1 DAY)",
			"AND DATE(l.ts) >= DATE_SUB(CURRENT_DATE(), INTERVAL 7 DAY)",
		},
		// A monthly table keeps its one filter in every alternative.
		"SELECT 1 FROM monthly m JOIN events e ON m.id = e.id |": {
			"WHERE m.dt >= DATE_TRUNC(CURRENT_DATE(), MONTH) AND e.event_dt = CURRENT_DATE()",
			"WHERE m.dt >= DATE_TRUNC(CURRENT_DATE(), MONTH) AND e.event_dt = DATE_SUB(CURRENT_DATE(), INTERVAL 1 DAY)",
			"WHERE m.dt >= DATE_TRUNC(CURRENT_DATE(), MONTH) AND e.event_dt >= DATE_SUB(CURRENT_DATE(), INTERVAL 7 DAY)",
		},
	}

	for doc, want := range cases {
		assert.Equal(t, want, inlineAt(t, eng, cfg, doc), doc)
	}
}

// TestInlinePartitionFiltersNegative lists the shapes that get no filter:
// each differs from a case above in the one property that rules it out.
func TestInlinePartitionFiltersNegative(t *testing.T) {
	t.Parallel()

	eng, store := newInlineEngine(t)
	cfg := &analysis.DocumentConfig{Store: store}

	for _, doc := range []string{
		"SELECT id FROM hourly |",                                  // hourly partitions: no checked form
		"SELECT id FROM plain |",                                   // not partitioned
		"SELECT id FROM uncached_table |",                          // not in the catalog cache
		"SELECT id FROM events|",                                   // still typing the name
		"SELECT id FROM events | -- note",                          // text after the cursor
		"SELECT id FROM events |\n WHERE id = 1",                   // the statement continues
		"SELECT * FROM (SELECT id FROM events |",                   // inside a subquery
		"WITH events AS (SELECT 1 AS id)\nSELECT id FROM events |", // a CTE shadows the table
		"SELECT id FROM events WHERE |",                            // not right after FROM
		"SELECT id FROM events WHERE id = |",                       // the condition is not finished
		"SELECT id FROM events WHERE event_dt > '2020-01-01' |",    // already filtered on the partition
		"SELECT id FROM ingested WHERE _PARTITIONTIME IS NULL |",   // already filtered on ingestion time
		"SELECT 1 FROM events e JOIN plain p |",                    // a JOIN without ON or USING
		"SELECT 1 FROM events e JOIN plain p ON e.id = |",          // an unfinished ON condition
		"SELECT id FROM events WHERE id = 1 GROUP BY id |",         // a later clause
		"SELECT 1 FROM plain JOIN hourly USING (id) |",             // no table with a checked form
	} {
		assert.Empty(t, inlineAt(t, eng, cfg, doc), doc)
	}
}

// TestInlinePartitionFiltersFollowConfiguration names UTC when BQC011 is
// selected and follows the configured keyword and function case.
func TestInlinePartitionFiltersFollowConfiguration(t *testing.T) {
	t.Parallel()

	eng, store := newInlineEngine(t)

	bqc011 := &analysis.DocumentConfig{
		Store:             store,
		ClientLint:        &bqconfig.LintOptions{ExtendSelect: []string{"BQC011"}},
		ClientLintDefined: bqconfig.LintDefinedFields{Section: true, ExtendSelect: true},
	}
	got := inlineAt(t, eng, bqc011, "SELECT id FROM logs |")
	require.NotEmpty(t, got)
	assert.Equal(t, "WHERE DATE(ts, 'UTC') = CURRENT_DATE('UTC')", got[0])
	assert.Equal(t, "WHERE event_dt = CURRENT_DATE('UTC')", inlineAt(t, eng, bqc011, "SELECT id FROM events |")[0])
	// DATETIME takes 1 argument in DATE(datetime_expr); never pass 'UTC'.
	dtGot := inlineAt(t, eng, bqc011, "SELECT id FROM visits |")
	require.NotEmpty(t, dtGot)
	assert.Equal(t, "WHERE DATE(dtm) = CURRENT_DATE('UTC')", dtGot[0])

	// Verify the emitted DATETIME suggestion analyzes with zero errors.
	const dtURI = "file:///inline_datetime_bqc011.sql"
	require.NoError(t, eng.OpenDocument(dtURI, "SELECT id FROM visits "+dtGot[0], 1, bqc011))
	t.Cleanup(func() { eng.CloseDocument(dtURI) })
	dtDiags, err := eng.Diagnostics(t.Context(), dtURI)
	require.NoError(t, err)
	for _, d := range dtDiags {
		assert.NotEqual(t, analysis.DiagCodeSemantic, d.Code, "DATETIME suggestion must analyze cleanly: %s", d.Message)
		assert.NotEqual(t, analysis.DiagCodeSyntax, d.Code, "DATETIME suggestion must parse cleanly: %s", d.Message)
	}

	lower := formatter.DefaultPrintOptions()
	lower.KeywordStyle = formatter.LowerCase
	lower.BuiltinFunctionNameStyle = formatter.LowerCase
	got = inlineAt(t, eng, &analysis.DocumentConfig{Store: store, PrintOptions: lower}, "select id from events |")
	require.NotEmpty(t, got)
	assert.Equal(t, "where event_dt = current_date()", got[0])
}

func TestInlineClosers(t *testing.T) {
	t.Parallel()

	eng, store := newInlineEngine(t)
	cfg := &analysis.DocumentConfig{Store: store}

	cases := map[string]string{
		"SELECT CASE WHEN id > 1 THEN 'x' ELSE 'y' |": "END",
		"SELECT COUNT(1|":                              ")",
		"SELECT id FROM plain WHERE id IN (1, 2|":      ")",
		"SELECT [1, 2|":                                "]",
		"BEGIN\n  SELECT 1;\n  |":                      "END;",
		"IF TRUE THEN\n  SELECT 1;\n|":                 "END IF;",
		"BEGIN\n  IF TRUE THEN\n    SELECT 1;\n    |":  "END IF;",
		"WHILE TRUE DO\n  SELECT 1;\n|":                "END WHILE;",
		"{% if flag %}\nSELECT 1\n|":                   "{% endif %}",
		"{% for r in rows %}\n  SELECT {{ r }}\n|":     "{% endfor %}",
		"{% for r in rows %}\n{% if r %}\nSELECT 1\n|": "{% endif %}",
	}

	for doc, want := range cases {
		assert.Equal(t, []string{want}, inlineAt(t, eng, cfg, doc), doc)
	}

	for _, doc := range []string{
		"SELECT CASE WHEN id > 1 THEN 'x' |",      // more WHEN branches may follow
		"SELECT CASE WHEN id > 1 THEN 'x' ELSE |", // ELSE needs a value
		"SELECT COUNT(|",                          // no argument yet
		"SELECT COUNT(1 +|",                       // the operand is incomplete
		"SELECT * FROM (SELECT id FROM plain|",    // a subquery may go on
		"BEGIN\n  |",                              // empty block
		"BEGIN\n  SELECT 1;\n  SELECT 2|",         // the statement is unfinished
		"IF(TRUE, 1, 2|",                          // IF() is a function, so ) is right, END IF is not
		"{% if flag %}\n|",                        // empty Jinja body
		"BEGIN TRANSACTION;\n|",                   // not a block
	} {
		got := inlineAt(t, eng, cfg, doc)
		if doc == "IF(TRUE, 1, 2|" {
			assert.Equal(t, []string{")"}, got, doc)

			continue
		}

		assert.Empty(t, got, doc)
	}
}

// TestInlineThenAfterCompleteCondition checks that THEN, or DO after
// WHILE, follows a condition only once it can be shown complete, so a bare
// WHEN x is not cut short of WHEN x = 1.
func TestInlineThenAfterCompleteCondition(t *testing.T) {
	t.Parallel()

	eng, store := newInlineEngine(t)
	cfg := &analysis.DocumentConfig{Store: store}

	for doc, want := range map[string]string{
		"SELECT CASE WHEN id = 1 |":                       "THEN",
		"SELECT CASE WHEN id IS NULL |":                   "THEN",
		"SELECT CASE WHEN id BETWEEN 1 AND 5 |":           "THEN",
		"SELECT CASE WHEN id IN (1, 2) |":                 "THEN",
		"SELECT CASE WHEN TRUE |":                         "THEN",
		"SELECT CASE WHEN id = 1 THEN 'a' WHEN id >= 2 |": "THEN",
		"SELECT CASE id WHEN 1 |":                         "THEN",
		"IF x > 1 |":                                      "THEN",
		"IF x > 1 THEN\n  SELECT 1;\nELSEIF x = 0 |":      "THEN",
		"WHILE i < 10 |":                                  "DO",
	} {
		assert.Equal(t, []string{want}, inlineAt(t, eng, cfg, doc), doc)
	}

	lower := formatter.DefaultPrintOptions()
	lower.KeywordStyle = formatter.LowerCase
	assert.Equal(t, []string{"then"}, inlineAt(t, eng, &analysis.DocumentConfig{Store: store, PrintOptions: lower}, "select case when id = 1 |"))

	for _, doc := range []string{
		"SELECT CASE WHEN id |",                     // a bare name usually goes on
		"SELECT CASE WHEN id = |",                   // the comparison is not finished
		"SELECT CASE WHEN id BETWEEN 1 |",           // BETWEEN without its AND
		"SELECT CASE WHEN id = 1 THEN |",            // THEN is there
		"SELECT CASE WHEN STARTS_WITH(name, 'a') |", // a call is not shown complete
		"SELECT CASE WHEN id = 1|",                  // no space before the cursor
		"SELECT CASE id |",                          // before the first WHEN
		"SELECT IF(id = 1 |",                        // the IF function
	} {
		assert.NotContains(t, inlineAt(t, eng, cfg, doc), "THEN", doc)
	}
}

func TestInlineSuppressesStringsAndUnclosedTokens(t *testing.T) {
	t.Parallel()

	eng, store := newInlineEngine(t)
	cfg := &analysis.DocumentConfig{Store: store}

	for _, doc := range []string{
		"SELECT ('unclosed string|",    // inside unclosed single-quoted string
		"SELECT (\"unclosed double|",   // inside unclosed double-quoted string
		"SELECT (b'unclosed bytes|",    // inside unclosed bytes literal
		"SELECT ('''unclosed triple|",  // inside unclosed triple-quoted string
		"SELECT ('''line1|\nline2''')", // inside closed multiline triple-quoted string
		"SELECT ('unclosed\n|",         // after unclosed string on prior line
		"SELECT (`unclosed_ident|",     // inside unclosed backtick identifier
	} {
		assert.Empty(t, inlineAt(t, eng, cfg, doc), doc)
	}

	// Control: after a closed string literal, closing paren still fires.
	assert.Equal(t, []string{")"}, inlineAt(t, eng, cfg, "SELECT ('closed'|"))
}

func TestInlineIdentifiersFollowConfiguredCase(t *testing.T) {
	t.Parallel()

	store, eng := newTestStoreAndEngine(t)
	store.PutTable(&catalog.TableMeta{
		Ref:              catalog.TableRef{Project: "my-proj", Dataset: "analytics", Table: "UPPER_ORDERS"},
		Type:             catalog.TableTypeTable,
		TimePartitioning: &catalog.TimePartitioning{Type: "DAY", Field: "CREATED_DATE"},
		Schema: []catalog.ColumnMeta{
			{Name: "ORDER_ID", Type: "INT64"},
			{Name: "CUSTOMER_NAME", Type: "STRING"},
			{Name: "CREATED_DATE", Type: "DATE"},
		},
	})
	store.PutTable(&catalog.TableMeta{
		Ref:  catalog.TableRef{Project: "my-proj", Dataset: "analytics", Table: "UPPER_CUSTOMERS"},
		Type: catalog.TableTypeTable,
		Schema: []catalog.ColumnMeta{
			{Name: "ORDER_ID", Type: "INT64"},
			{Name: "TIER_CODE", Type: "STRING"},
		},
	})
	store.PutTable(&catalog.TableMeta{
		Ref:              catalog.TableRef{Project: "my-proj", Dataset: "analytics", Table: "UPPER_INGESTED"},
		Type:             catalog.TableTypeTable,
		TimePartitioning: &catalog.TimePartitioning{Type: "DAY"},
		Schema:           []catalog.ColumnMeta{{Name: "EVENT_ID", Type: "INT64"}},
	})

	opts := formatter.DefaultPrintOptions()
	opts.IdentifierStyle = formatter.LowerCase
	cfg := &analysis.DocumentConfig{Store: store, PrintOptions: opts}

	assert.Equal(t, []string{
		"WHERE created_date = CURRENT_DATE()",
		"WHERE created_date = DATE_SUB(CURRENT_DATE(), INTERVAL 1 DAY)",
		"WHERE created_date >= DATE_SUB(CURRENT_DATE(), INTERVAL 7 DAY)",
	}, inlineAt(t, eng, cfg, "SELECT *\n  FROM analytics.upper_orders |"))

	assert.Equal(t, []string{
		"WHERE _partitiondate = CURRENT_DATE()",
		"WHERE _partitiondate = DATE_SUB(CURRENT_DATE(), INTERVAL 1 DAY)",
		"WHERE _partitiondate >= DATE_SUB(CURRENT_DATE(), INTERVAL 7 DAY)",
	}, inlineAt(t, eng, cfg, "SELECT *\n  FROM analytics.UPPER_INGESTED |"))

	assert.Equal(t, []string{"order_id, customer_name, created_date)"},
		inlineAt(t, eng, cfg, "INSERT INTO analytics.UPPER_ORDERS (|"))

	assert.Equal(t, []string{"o.order_id = c.order_id"},
		inlineAt(t, eng, cfg, "SELECT * FROM analytics.UPPER_ORDERS AS O JOIN analytics.UPPER_CUSTOMERS AS C ON |"))

	assert.Equal(t, []string{"customer_name = s.customer_name, created_date = s.created_date"},
		inlineAt(t, eng, cfg, "MERGE analytics.UPPER_ORDERS AS T USING analytics.UPPER_ORDERS AS S ON T.ORDER_ID = S.ORDER_ID WHEN MATCHED THEN UPDATE SET |"))
}
