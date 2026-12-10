package analysis_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/analysis"
)

func newDocTablesEngine(t *testing.T, tables ...string) *analysis.Engine {
	t.Helper()

	opts := bqconfig.DefaultLSPOptions()
	opts.BigQueryAPIEnabled = false
	opts.DefaultProject = "my-proj"
	opts.DefaultDataset = "analytics"
	opts.CacheDir = ""

	store, err := catalog.NewStore(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	for _, name := range tables {
		ref, parseErr := catalog.ParseTableRef(name)
		require.NoError(t, parseErr)
		ref = ref.WithDefaults(opts.DefaultProject, opts.DefaultDataset)
		store.PutTable(&catalog.TableMeta{
			Ref:    ref,
			Type:   catalog.TableTypeTable,
			Schema: []catalog.ColumnMeta{{Name: "id", Type: "INT64"}},
		})
	}

	eng, err := analysis.NewEngine(store, opts)
	require.NoError(t, err)

	return eng
}

func formatDocTables(res analysis.DocumentTablesResult) []string {
	out := make([]string, 0, len(res.Tables))
	for _, entry := range res.Tables {
		out = append(out, fmt.Sprintf("%d %s %s meta=%t", entry.Statement, entry.Role, entry.Ref.FullName(), entry.Meta != nil))
	}

	return out
}

func TestDocumentTablesUnparsedTokenFallback(t *testing.T) {
	t.Parallel()

	eng := newDocTablesEngine(t, "orders", "customers", "products", "other_ds.events", "ext-proj.raw.logs")

	doc := strings.Join([]string{
		// Statement 0: parsed temp table declaration + read.
		"CREATE TEMP TABLE tmp_users AS SELECT id FROM customers;",
		// Statement 1: unparsed mid-document statement (dangling operator), with CTEs, temp table, FROM, JOIN, TABLE, EXTRACT, UNNEST.
		"WITH recent AS (SELECT EXTRACT(YEAR FROM created_at) AS yr, id FROM orders),",
		"     joined AS (SELECT r.id FROM recent AS r INNER JOIN products AS p ON r.id = p.id)",
		"SELECT j.id +",
		"  FROM joined AS j",
		"  LEFT JOIN tmp_users AS u ON j.id = u.id",
		"  CROSS JOIN UNNEST(j.tags) AS tag",
		"  JOIN other_ds.events AS e ON j.id = e.id",
		"  JOIN `ext-proj`.`raw`.`logs` AS l ON j.id = l.id",
		"  JOIN ML.PREDICT(MODEL m, TABLE customers);",
		// Statement 2: open CASE (missing END) at the end of the document.
		"SELECT CASE WHEN id > 0 FROM orders",
	}, "\n") + "\n"

	uri := "file:///unparsed_fallback.sql"
	require.NoError(t, eng.OpenDocument(uri, doc, 1, nil))

	res, err := eng.DocumentTables(t.Context(), uri, nil)
	require.NoError(t, err)
	assert.False(t, res.Truncated)

	assert.ElementsMatch(t, []string{
		"0 read my-proj.analytics.customers meta=true",
		"1 read my-proj.analytics.orders meta=true",
		"1 read my-proj.analytics.products meta=true",
		"1 read my-proj.other_ds.events meta=true",
		"1 read ext-proj.raw.logs meta=true",
		"1 read my-proj.analytics.customers meta=true",
		"2 read my-proj.analytics.orders meta=true",
	}, formatDocTables(res))
}

func TestDocumentTablesUnparsedEdgeCases(t *testing.T) {
	t.Parallel()

	eng := newDocTablesEngine(t, "orders", "nodes", "edges", "sub", "my-hyphen-proj.ds.tbl")

	tests := []struct {
		name string
		sql  string
		want []string
	}{
		{
			name: "recursive CTE skipped and real tables kept",
			sql:  "WITH RECURSIVE tree AS (SELECT id FROM nodes UNION ALL SELECT t.id FROM tree AS t JOIN edges AS e ON t.id = e.id) SELECT CASE WHEN id > 0 FROM tree",
			want: []string{
				"0 read my-proj.analytics.nodes meta=true",
				"0 read my-proj.analytics.edges meta=true",
			},
		},
		{
			name: "subquery CTE does not shadow outer table of same name",
			sql:  "SELECT CASE WHEN x > 0 FROM (WITH sub AS (SELECT id FROM orders) SELECT id FROM sub) JOIN sub",
			want: []string{
				"0 read my-proj.analytics.orders meta=true",
				"0 read my-proj.analytics.sub meta=true",
			},
		},
		{
			name: "keyword after FROM and unclosed backtick are ignored",
			sql:  "SELECT * FROM\nWHERE id = 1 UNION ALL SELECT * FROM `my-proj.analytics.unclosed",
			want: nil,
		},
		{
			name: "DDL TABLE keyword does not emit read",
			sql:  "CREATE TABLE broken_target (id INT64; DROP TABLE IF EXISTS broken_drop (",
			want: nil,
		},
		{
			name: "unquoted hyphenated project ID and backticked full path",
			sql:  "SELECT CASE WHEN 1=1 FROM my-hyphen-proj.ds.tbl JOIN `my-proj.analytics.orders`",
			want: []string{
				"0 read my-hyphen-proj.ds.tbl meta=true",
				"0 read my-proj.analytics.orders meta=true",
			},
		},
		{
			name: "TRIM and SUBSTRING FROM do not emit fake tables",
			sql:  "SELECT TRIM(a FROM b), SUBSTRING(c FROM 1 FOR 2), CASE WHEN x FROM orders",
			want: []string{
				"0 read my-proj.analytics.orders meta=true",
			},
		},
		{
			name: "inline WITH expression does not suppress subsequent table",
			sql:  "SELECT WITH(x AS 1, x + 1), CASE WHEN 1=1 FROM orders",
			want: []string{
				"0 read my-proj.analytics.orders meta=true",
			},
		},
	}

	for i, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			uri := fmt.Sprintf("file:///edge_%d.sql", i)
			require.NoError(t, eng.OpenDocument(uri, tc.sql, 1, nil))

			res, err := eng.DocumentTables(t.Context(), uri, nil)
			require.NoError(t, err)
			assert.ElementsMatch(t, tc.want, formatDocTables(res))
		})
	}
}

func TestDocumentTablesUnparsedRespectsEntryBound(t *testing.T) {
	t.Parallel()

	eng := newDocTablesEngine(t)

	var b strings.Builder
	b.WriteString("SELECT CASE WHEN x > 0 FROM t0")
	for i := 1; i <= analysis.MaxDocumentTableEntries+10; i++ {
		fmt.Fprintf(&b, " JOIN t%d", i)
	}

	uri := "file:///bound_unparsed.sql"
	require.NoError(t, eng.OpenDocument(uri, b.String(), 1, nil))

	res, err := eng.DocumentTables(t.Context(), uri, nil)
	require.NoError(t, err)
	assert.True(t, res.Truncated)
	assert.Len(t, res.Tables, analysis.MaxDocumentTableEntries)
}

func TestDocumentTablesMAJ01AndMAJ02Regressions(t *testing.T) {
	t.Parallel()

	eng := newDocTablesEngine(t, "orders")

	tests := []struct {
		name string
		sql  string
		want []string
	}{
		{
			name: "MAJ-01 numbered hyphenated GCP project ID",
			sql:  "SELECT * FROM acme-analytics-419203.raw.events WHERE",
			want: []string{
				"0 read acme-analytics-419203.raw.events meta=false",
			},
		},
		{
			name: "MAJ-01 digit-leading hyphenated project segment",
			sql:  "SELECT * FROM corp-2a.raw.events WHERE",
			want: []string{
				"0 read corp-2a.raw.events meta=false",
			},
		},
		{
			name: "MAJ-02 trailing dot before EOF",
			sql:  "SELECT * FROM my_ds.",
			want: nil,
		},
		{
			name: "MAJ-02 trailing dot before WHERE",
			sql:  "SELECT * FROM my_ds. WHERE x = 1",
			want: nil,
		},
		{
			name: "MAJ-02 trailing dot after numbered project ID",
			sql:  "SELECT * FROM acme-analytics-419203.",
			want: nil,
		},
		{
			name: "MAJ-02 IS NOT DISTINCT FROM does not emit bogus table",
			sql:  "SELECT * FROM orders o WHERE o.id IS NOT DISTINCT FROM expected.status AND",
			want: []string{
				"0 read my-proj.analytics.orders meta=true",
			},
		},
		{
			name: "MAJ-02 IS DISTINCT FROM does not emit bogus table",
			sql:  "SELECT * FROM orders o WHERE o.id IS DISTINCT FROM expected.status AND",
			want: []string{
				"0 read my-proj.analytics.orders meta=true",
			},
		},
		{
			name: "MAJ-02 CTE with column list",
			sql:  "WITH cte(a, b) AS (SELECT 1, 2), cte2 AS (SELECT * FROM cte) SELECT * FROM cte2 WHERE",
			want: nil,
		},
		{
			name: "MAJ-02 CTE with unclosed column list paren",
			sql:  "WITH cte(a, b",
			want: nil,
		},
		{
			name: "MAJ-02 ON TABLE DDL excluded",
			sql:  "GRANT `roles/bigquery.dataViewer` ON TABLE ds.t TO 'user:a@example.com' WHERE",
			want: nil,
		},
		{
			name: "MAJ-02 CREATE SEARCH INDEX ON TABLE excluded",
			sql:  "CREATE SEARCH INDEX idx ON TABLE ds.t(ALL COLUMNS) WHERE",
			want: nil,
		},
		{
			name: "MAJ-02 CREATE TEMP TABLE self-source read",
			sql:  "CREATE TEMP TABLE orders AS SELECT * FROM orders;",
			want: []string{
				"0 read my-proj.analytics.orders meta=true",
			},
		},
		{
			name: "MAJ-02 statement before CREATE TEMP TABLE still reads catalog table",
			sql:  "SELECT * FROM orders; CREATE TEMP TABLE orders AS SELECT 1; SELECT * FROM orders;",
			want: []string{
				"0 read my-proj.analytics.orders meta=true",
			},
		},
		{
			name: "MAJ-02 unparsed CREATE TEMP TABLE suppresses subsequent read",
			sql:  "CREATE TEMP TABLE tmp_stage AS SELECT * FROM orders WHERE; SELECT * FROM tmp_stage;",
			want: []string{
				"0 read my-proj.analytics.orders meta=true",
			},
		},
		{
			name: "MAJ-02 BEGIN END CREATE TEMP TABLE self-read then temp read",
			sql:  "BEGIN CREATE TEMP TABLE orders AS SELECT * FROM orders; SELECT * FROM orders; END;",
			want: []string{
				"0 read my-proj.analytics.orders meta=true",
			},
		},
	}

	for i, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			uri := fmt.Sprintf("file:///maj01_02_%d.sql", i)
			require.NoError(t, eng.OpenDocument(uri, tc.sql, 1, nil))

			res, err := eng.DocumentTables(t.Context(), uri, nil)
			require.NoError(t, err)
			assert.ElementsMatch(t, tc.want, formatDocTables(res))
		})
	}
}

func TestDocumentTablesTODO01To04AndExternalTable(t *testing.T) {
	t.Parallel()

	eng := newDocTablesEngine(t, "demo.events", "demo.Events", "seed")

	tests := []struct {
		name string
		sql  string
		want []string
	}{
		{
			name: "TODO-01 alias matches dataset",
			sql:  "SELECT demo.id FROM demo.events AS demo;",
			want: []string{
				"0 read my-proj.demo.events meta=true",
			},
		},
		{
			name: "TODO-01 alias differs from dataset control",
			sql:  "SELECT e.id FROM demo.events AS e;",
			want: []string{
				"0 read my-proj.demo.events meta=true",
			},
		},
		{
			name: "TODO-02 permanent table read after DROP TEMP TABLE",
			sql: strings.Join([]string{
				"CREATE TEMP TABLE events AS SELECT 1 AS id;",
				"SELECT id FROM events;",
				"DROP TABLE events;",
				"SELECT id FROM `demo.events`;",
				"CREATE TEMP TABLE _SESSION.events AS SELECT 2 AS id;",
				"SELECT id FROM events;",
				"DROP TABLE IF EXISTS _SESSION.events;",
				"SELECT id FROM `demo.events`;",
			}, "\n"),
			want: []string{
				"3 read my-proj.demo.events meta=true",
				"7 read my-proj.demo.events meta=true",
			},
		},
		{
			name: "TODO-02 default dataset permanent table read after DROP TEMP TABLE",
			sql: strings.Join([]string{
				"CREATE TEMP TABLE seed AS SELECT 1 AS id;",
				"SELECT id FROM seed;",
				"DROP TABLE seed;",
				"SELECT id FROM seed;",
			}, "\n"),
			want: []string{
				"3 read my-proj.analytics.seed meta=true",
			},
		},
		{
			name: "TODO-02 BEGIN END intra-statement DROP TEMP TABLE",
			sql: strings.Join([]string{
				"BEGIN",
				"  CREATE TEMP TABLE seed AS SELECT 1 AS id;",
				"  SELECT id FROM seed;",
				"  DROP TABLE seed;",
				"  SELECT id FROM seed;",
				"END;",
			}, "\n"),
			want: []string{
				"0 read my-proj.analytics.seed meta=true",
			},
		},
		{
			name: "TODO-02 unparsed DROP TEMP TABLE",
			sql: strings.Join([]string{
				"CREATE TEMP TABLE seed AS SELECT 1 AS id;",
				"DROP TABLE seed;",
				"SELECT id FROM seed WHERE;",
			}, "\n"),
			want: []string{
				"2 read my-proj.analytics.seed meta=true",
			},
		},
		{
			name: "TODO-03 case-distinct tables lower first",
			sql:  "SELECT a.id, b.id FROM demo.events AS a JOIN demo.Events AS b ON a.id = b.id;",
			want: []string{
				"0 read my-proj.demo.events meta=true",
				"0 read my-proj.demo.Events meta=true",
			},
		},
		{
			name: "TODO-03 case-distinct tables upper first",
			sql:  "SELECT a.id, b.id FROM demo.Events AS a JOIN demo.events AS b ON a.id = b.id;",
			want: []string{
				"0 read my-proj.demo.Events meta=true",
				"0 read my-proj.demo.events meta=true",
			},
		},
		{
			name: "LIKE, INDEX, ROW ACCESS POLICY, and CLONE DATA roles",
			sql: strings.Join([]string{
				"CREATE TABLE dst_like LIKE demo.events;",
				"CREATE SEARCH INDEX idx_e ON demo.events (ALL COLUMNS);",
				"ALTER SEARCH INDEX idx_e ON demo.events REBUILD;",
				"CREATE ROW ACCESS POLICY rap ON demo.events GRANT TO ('user:a@example.com') FILTER USING (TRUE);",
				"DROP ALL ROW ACCESS POLICIES ON demo.events;",
				"CLONE DATA INTO dst_clone FROM demo.events;",
			}, "\n"),
			want: []string{
				"0 write my-proj.analytics.dst_like meta=false",
				"0 read my-proj.demo.events meta=true",
				"1 write my-proj.demo.events meta=true",
				"2 write my-proj.demo.events meta=true",
				"3 write my-proj.demo.events meta=true",
				"4 write my-proj.demo.events meta=true",
				"5 write my-proj.analytics.dst_clone meta=false",
				"5 read my-proj.demo.events meta=true",
			},
		},
		{
			name: "TODO-04 implicit array join excluded",
			sql:  "WITH seed AS (SELECT [1, 2] AS items) SELECT item FROM seed AS s CROSS JOIN s.items AS item;",
			want: nil,
		},
		{
			name: "TODO-04 correlated subquery array join excluded",
			sql:  "WITH seed AS (SELECT [1, 2] AS items) SELECT (SELECT COUNT(*) FROM s.items AS x) FROM seed AS s;",
			want: nil,
		},
		{
			name: "P2-05 CREATE EXTERNAL TABLE write target",
			sql:  "CREATE EXTERNAL TABLE ext_tbl (id INT64) OPTIONS (format = 'CSV', uris = ['gs://b/f.csv']);",
			want: []string{
				"0 write my-proj.analytics.ext_tbl meta=false",
			},
		},
	}

	for i, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			uri := fmt.Sprintf("file:///todo_doc_tables_%d.sql", i)
			require.NoError(t, eng.OpenDocument(uri, tc.sql, 1, nil))

			res, err := eng.DocumentTables(t.Context(), uri, nil)
			require.NoError(t, err)
			assert.ElementsMatch(t, tc.want, formatDocTables(res))
		})
	}
}
