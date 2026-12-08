package formatter_test

import (
	"bytes"
	"log"
	"strings"
	"testing"

	"github.com/goccy/go-googlesql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang"
	"github.com/paulourio/bqlang/formatter"
)

func TestRegressions(t *testing.T) {
	t.Parallel()

	t.Run("EOF identifier without trailing newline is preserved", func(t *testing.T) {
		t.Parallel()

		got, err := formatter.Format("SELECT foo", formatter.DefaultPrintOptions())
		require.NoError(t, err)
		assert.Equal(t, "SELECT foo\n", got)
	})

	t.Run("Zero-valued PrintOptions does not panic or erase strings", func(t *testing.T) {
		t.Parallel()

		got, err := formatter.Format("SELECT 'hello', b'world'", &formatter.PrintOptions{SoftMaxColumns: 80})
		require.NoError(t, err)
		assert.Equal(t, "SELECT 'hello',\n       b'world'\n", got)
	})

	t.Run("PreferDoubleQuote converts single-quoted strings and bytes cleanly", func(t *testing.T) {
		t.Parallel()

		opts := formatter.DefaultPrintOptions()
		opts.StringStyle = formatter.PreferDoubleQuote
		opts.BytesStyle = formatter.PreferDoubleQuote

		got, err := formatter.Format(`SELECT 'abc', R'raw', b'xyz', RB'rbytes', 'has "quote"'`, opts)
		require.NoError(t, err)
		assert.Equal(
			t,
			"SELECT \"abc\",\n       r\"raw\",\n       b\"xyz\",\n       rb\"rbytes\",\n       'has \"quote\"'\n",
			got,
		)
	})

	t.Run("Multi-line string literal internal trailing whitespace is preserved", func(t *testing.T) {
		t.Parallel()

		input := "SELECT '''line1   \nline2  ''' AS s\n"
		got, err := formatter.Format(input, formatter.DefaultPrintOptions())
		require.NoError(t, err)
		assert.Equal(t, "SELECT '''line1   \nline2  ''' AS s\n", got)
	})

	t.Run("PrintOptions Indentation, IndentCaseWhen, ColumnListTrailingComma, NumericStyle", func(t *testing.T) {
		t.Parallel()

		opts := formatter.DefaultPrintOptions()
		opts.Indentation = 4
		opts.IndentCaseWhen = false
		opts.ColumnListTrailingComma = formatter.Always
		opts.NumericStyle = formatter.UpperCase
		opts.MaxColumnsForSingleLineSelect = 1

		sql := "SELECT 1.5e10 AS a, CASE WHEN x = 1 THEN 'a' ELSE 'b' END AS b FROM (SELECT 1 AS x)"
		got, err := formatter.Format(sql, opts)
		require.NoError(t, err)
		assert.Contains(t, got, "1.5E10")
		assert.Contains(t, got, "END AS b,")
		assert.Contains(t, got, "  FROM (\n           SELECT 1 AS x\n       )")
		assert.Contains(t, got, "       CASE\n       WHEN x = 1 THEN 'a'")
	})

	t.Run("Template placeholders survive IdentifierStyle UpperCase and KeywordStyle LowerCase", func(t *testing.T) {
		t.Parallel()

		opts := formatter.DefaultPrintOptions()
		opts.IdentifierStyle = formatter.UpperCase
		opts.KeywordStyle = formatter.LowerCase

		sql := "{{ stmt }}\nselect {{ myCol }}, baz from {{ myTable }}"
		got, err := formatter.Format(sql, opts)
		require.NoError(t, err)
		assert.Contains(t, got, "{{ stmt }}")
		assert.Contains(t, got, "{{ myCol }}")
		assert.Contains(t, got, "BAZ")
		assert.Contains(t, got, "from {{ myTable }}")
	})

	t.Run("BigQuery function catalog fixes typos", func(t *testing.T) {
		t.Parallel()

		opts := formatter.DefaultPrintOptions()
		opts.FunctionCatalog = formatter.BigQueryCatalog
		opts.FunctionNameStyle = formatter.AsIs

		sql := "SELECT hll_count.init(x), to_json(x), net.ipv4_to_int64(b), net.safe_ip_from_string(s), myCustomUdf(x) FROM t"
		got, err := formatter.Format(sql, opts)
		require.NoError(t, err)
		assert.Contains(t, got, "HLL_COUNT.INIT(x)")
		assert.Contains(t, got, "TO_JSON(x)")
		assert.Contains(t, got, "NET.IPV4_TO_INT64(b)")
		assert.Contains(t, got, "NET.SAFE_IP_FROM_STRING(s)")
		assert.Contains(t, got, "myCustomUdf(x)")
	})

	t.Run("Unsupported AST node inside nested statement list propagates PrinterError", func(t *testing.T) {
		t.Parallel()

		_, err := formatter.Format(
			"BEGIN CREATE PRIVILEGE RESTRICTION ON SELECT ON TABLE t RESTRICT TO ('user:a@b.com'); END;",
			formatter.DefaultPrintOptions(),
		)
		require.Error(t, err)

		var perr *formatter.PrinterError
		require.ErrorAs(t, err, &perr)
	})

	t.Run("Extended style options PseudoColumn, TableName, QueryParameter, SystemVariable", func(t *testing.T) {
		t.Parallel()

		opts := formatter.DefaultPrintOptions()
		opts.IdentifierStyle = formatter.LowerCase
		opts.PseudoColumnStyle = formatter.UpperCase
		opts.TableNameStyle = formatter.AsIs
		opts.QueryParameterStyle = formatter.AsIs
		opts.SystemVariableStyle = formatter.AsIs

		sql := "SELECT MyCol, _partitiondate FROM MyDataset.MyTable WHERE MyCol = @MyParam AND @@project_id = 'p'"
		got, err := formatter.Format(sql, opts)
		require.NoError(t, err)
		assert.Contains(t, got, "mycol")
		assert.Contains(t, got, "_PARTITIONDATE")
		assert.Contains(t, got, "MyDataset.MyTable")
		assert.Contains(t, got, "@MyParam")
		assert.Contains(t, got, "@@project_id")
	})

	t.Run("WithLogger emits debug trace sections cleanly", func(t *testing.T) {
		t.Parallel()

		var buf bytes.Buffer
		bqf := formatter.NewBigQueryFormatter(formatter.WithLogger(log.New(&buf, "", 0)))

		got, err := bqf.Format("SELECT {{ col }} FROM t -- note")
		require.NoError(t, err)
		assert.Equal(t, "SELECT {{ col }}\n  FROM t  -- note\n", got)
		assert.Contains(t, buf.String(), "# BigQuery Format")
		assert.Contains(t, buf.String(), "## Input AST")
	})

	t.Run("Trailing comment alignment ignores URLs and comment tokens inside literals and backticks", func(t *testing.T) {
		t.Parallel()

		opts := formatter.DefaultPrintOptions()
		opts.MaxColumnsForSingleLineSelect = 1

		sql := "SELECT 'https://example.com' AS a, -- first\n" +
			"'http://short.io' AS b,\n" +
			"'foo--bar' AS c,\n" +
			"'tag#1' AS d,\n" +
			"`x--2` AS e -- fifth\nFROM t"
		got, err := formatter.Format(sql, opts)
		require.NoError(t, err)
		assert.Contains(t, got, "'http://short.io'")
		assert.Contains(t, got, "'foo--bar'")
		assert.Contains(t, got, "'tag#1'")
		assert.Contains(t, got, "`x--2`")
		assert.Contains(t, got, "-- first")
		assert.Contains(t, got, "-- fifth")
	})

	t.Run("DROP statements preserve backticked case and honor TableNameStyle", func(t *testing.T) {
		t.Parallel()

		opts := formatter.DefaultPrintOptions()
		opts.IdentifierStyle = formatter.LowerCase
		opts.TableNameStyle = formatter.AsIs

		gotBacktick, err := formatter.Format("DROP TABLE my_dataset.`MyCaseSensitiveTable`", opts)
		require.NoError(t, err)
		assert.Equal(t, "DROP TABLE my_dataset.`MyCaseSensitiveTable`\n", gotBacktick)

		gotTableStyle, err := formatter.Format("DROP TABLE MyDataset.MyTable", opts)
		require.NoError(t, err)
		assert.Equal(t, "DROP TABLE MyDataset.MyTable\n", gotTableStyle)

		gotPolicies, err := formatter.Format("DROP ALL ROW ACCESS POLICIES ON MyDataset.`MyTable`", opts)
		require.NoError(t, err)
		assert.Equal(t, "DROP ALL ROW ACCESS POLICIES ON MyDataset.`MyTable`\n", gotPolicies)
	})

	t.Run("PRIMARY KEY and MERGE keyword scans do not match identifier substrings", func(t *testing.T) {
		t.Parallel()

		pkSQL := "CREATE TABLE t (enforced_id INT64, PRIMARY KEY (enforced_id) OPTIONS (description = 'not enforced'))"
		gotPK, err := formatter.Format(pkSQL, formatter.DefaultPrintOptions())
		require.NoError(t, err)
		assert.NotContains(t, gotPK, ") ENFORCED")

		mergeSQL := "MERGE dst t USING src s ON t.id = s.id WHEN NOT MATCHED AND target_flag = 1 THEN INSERT ROW"
		gotMerge, err := formatter.Format(mergeSQL, formatter.DefaultPrintOptions())
		require.NoError(t, err)
		assert.NotContains(t, gotMerge, "BY TARGET")
		assert.Contains(t, gotMerge, "WHEN NOT MATCHED AND target_flag = 1 THEN")
	})

	t.Run("IS DISTINCT FROM aligns with single space before RHS", func(t *testing.T) {
		t.Parallel()

		sql := "SELECT id FROM t WHERE a IS DISTINCT FROM b AND long_col = 1"
		got, err := formatter.Format(sql, formatter.DefaultPrintOptions())
		require.NoError(t, err)
		assert.Equal(
			t,
			"SELECT id\n  FROM t\n WHERE a        IS DISTINCT FROM b\n   AND long_col =                1\n",
			got,
		)
	})

	t.Run("Entity DDL honors KeywordStyle AsIs and Validate rejects negative counts", func(t *testing.T) {
		t.Parallel()

		opts := formatter.DefaultPrintOptions()
		opts.KeywordStyle = formatter.AsIs

		got, err := formatter.Format("CREATE reservation my_res OPTIONS (slot_capacity = 100)", opts)
		require.NoError(t, err)
		assert.Contains(t, got, "CREATE reservation my_res")

		badOpts := formatter.DefaultPrintOptions()
		badOpts.Indentation = -1
		require.ErrorIs(t, badOpts.Validate(), formatter.ErrInvalidPrintOption)
	})

	t.Run("HAVING and QUALIFY with AlignLogicalWithClauses false stay valid and idempotent", func(t *testing.T) {
		t.Parallel()

		opts := formatter.DefaultPrintOptions()
		opts.AlignLogicalWithClauses = false

		for _, tc := range []struct {
			in   string
			want string
		}{
			{
				in:   "SELECT a FROM t GROUP BY a HAVING a > 1 AND COUNT(*) > 2",
				want: "SELECT a\n  FROM t\n GROUP BY a\nHAVING     a > 1\n       AND COUNT(*) > 2\n",
			},
			{
				in:   "SELECT a FROM t QUALIFY a > 1 OR b > 2",
				want: " SELECT a\n   FROM t\nQUALIFY    a > 1\n        OR b > 2\n",
			},
		} {
			got, err := formatter.Format(tc.in, opts)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)

			got2, err := formatter.Format(got, opts)
			require.NoError(t, err)
			assert.Equal(t, got, got2)
		}
	})

	t.Run("LOOP statements and trailing labels handle empty condition and keyword suffixes", func(t *testing.T) {
		t.Parallel()

		for _, tc := range []struct {
			in   string
			want string
		}{
			{
				in:   "LOOP SELECT 1; BREAK; END LOOP;",
				want: "LOOP\n  SELECT 1;\n\n  BREAK;\nEND LOOP\n",
			},
			{
				in:   "op: LOOP BREAK op; END LOOP;",
				want: "op: LOOP\n  BREAK op;\nEND LOOP\n",
			},
			{
				in:   "op: LOOP BREAK op; END LOOP op;",
				want: "op: LOOP\n  BREAK op;\nEND LOOP op\n",
			},
			{
				in:   "d: BEGIN SELECT 1; END;",
				want: "d: BEGIN\n  SELECT 1;\nEND\n",
			},
			{
				in:   "le: WHILE true DO BREAK le; END WHILE;",
				want: "le: WHILE TRUE DO\n  BREAK le;\nEND WHILE\n",
			},
		} {
			got, err := formatter.Format(tc.in, formatter.DefaultPrintOptions())
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)

			got2, err := formatter.Format(got, formatter.DefaultPrintOptions())
			require.NoError(t, err)
			assert.Equal(t, got, got2)
		}
	})

	t.Run("Bitwise shift and unary NOT preserve semantically required parentheses", func(t *testing.T) {
		t.Parallel()

		for _, tc := range []struct {
			in   string
			want string
		}{
			{in: "SELECT (a << 1) + 2", want: "SELECT (a << 1) + 2\n"},
			{in: "SELECT 1 + (a << 2)", want: "SELECT 1 + (a << 2)\n"},
			{in: "SELECT (a << 1) * 2", want: "SELECT (a << 1) * 2\n"},
			{in: "SELECT (NOT a) = TRUE", want: "SELECT (NOT a) = TRUE\n"},
			{in: "SELECT (NOT a) IS TRUE", want: "SELECT (NOT a) IS TRUE\n"},
			{in: "SELECT NOT (NOT a NOT LIKE b)", want: "SELECT NOT NOT a NOT LIKE b\n"},
		} {
			got, err := formatter.Format(tc.in, formatter.DefaultPrintOptions())
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)

			got2, err := formatter.Format(got, formatter.DefaultPrintOptions())
			require.NoError(t, err)
			assert.Equal(t, got, got2)
		}
	})

	t.Run("Template blocks do not falsely match SELECT identifier substrings", func(t *testing.T) {
		t.Parallel()

		got, err := formatter.Format(
			"SELECT a FROM t WHERE {% if is_selected %}x = 1{% endif %}",
			formatter.DefaultPrintOptions(),
		)
		require.NoError(t, err)
		assert.Equal(t, "SELECT a\n  FROM t\n WHERE {% if is_selected %}x = 1{% endif %}\n", got)
	})

	t.Run("KeywordStyle AsIs is not overridden by IdentifierStyle on keyword identifiers", func(t *testing.T) {
		t.Parallel()

		opts := formatter.DefaultPrintOptions()
		opts.IdentifierStyle = formatter.LowerCase
		opts.KeywordStyle = formatter.AsIs

		gotCreate, err := formatter.Format("CREATE RESERVATION my_res OPTIONS (slot_capacity = 100)", opts)
		require.NoError(t, err)
		assert.Contains(t, gotCreate, "CREATE RESERVATION my_res")

		gotAlter, err := formatter.Format("ALTER RESERVATION my_res SET OPTIONS (slot_capacity = 200)", opts)
		require.NoError(t, err)
		assert.Contains(t, gotAlter, "ALTER RESERVATION my_res")

		gotDrop, err := formatter.Format("DROP RESERVATION my_res", opts)
		require.NoError(t, err)
		assert.Equal(t, "DROP RESERVATION my_res\n", gotDrop)

		gotSample, err := formatter.Format("SELECT id FROM t TABLESAMPLE SYSTEM (10 PERCENT)", opts)
		require.NoError(t, err)
		assert.Contains(t, gotSample, "TABLESAMPLE SYSTEM")

		gotInterval, err := formatter.Format("SELECT INTERVAL 1 DAY TO SECOND", opts)
		require.NoError(t, err)
		assert.Equal(t, "SELECT INTERVAL 1 DAY TO SECOND\n", gotInterval)
	})

	t.Run("TableNameStyle applies to row access policy and index target tables only", func(t *testing.T) {
		t.Parallel()

		opts := formatter.DefaultPrintOptions()
		opts.IdentifierStyle = formatter.LowerCase
		opts.TableNameStyle = formatter.AsIs

		gotPolicy, err := formatter.Format(
			"CREATE ROW ACCESS POLICY MyPol ON MyDataset.MyTable GRANT TO ('user:a@b.com') FILTER USING (a = 1)",
			opts,
		)
		require.NoError(t, err)
		assert.Contains(t, gotPolicy, "POLICY mypol")
		assert.Contains(t, gotPolicy, "ON MyDataset.MyTable")

		gotIdx, err := formatter.Format("CREATE SEARCH INDEX MyIdx ON MyDataset.MyTable (ALL COLUMNS)", opts)
		require.NoError(t, err)
		assert.Contains(t, gotIdx, "INDEX myidx")
		assert.Contains(t, gotIdx, "ON MyDataset.MyTable")

		gotDropIdx, err := formatter.Format("DROP SEARCH INDEX MyIdx ON MyDataset.MyTable", opts)
		require.NoError(t, err)
		assert.Equal(t, "DROP SEARCH INDEX myidx ON MyDataset.MyTable\n", gotDropIdx)

		gotAlterIdx, err := formatter.Format("ALTER SEARCH INDEX MyIdx ON MyDataset.MyTable REBUILD", opts)
		require.NoError(t, err)
		assert.Contains(t, gotAlterIdx, "INDEX myidx ON MyDataset.MyTable")
	})

	t.Run("NewlineBeforeClause false does not append clauses onto trailing line comments", func(t *testing.T) {
		t.Parallel()

		opts := &formatter.PrintOptions{}

		for _, sql := range []string{
			"SELECT id, target_date -- note\nFROM DataForTargetDate;",
			"SELECT a FROM t GROUP BY a -- gcomment\nHAVING a > 1",
		} {
			got, err := formatter.Format(sql, opts)
			require.NoError(t, err)

			got2, err := formatter.Format(got, opts)
			require.NoError(t, err)
			assert.Equal(t, got, got2)
		}
	})

	t.Run("ColumnListTrailingComma Always omits illegal trailing commas outside SQL projections", func(t *testing.T) {
		t.Parallel()

		opts := formatter.DefaultPrintOptions()
		opts.ColumnListTrailingComma = formatter.Always
		opts.MaxColumnsForSingleLineSelect = 0

		for _, sql := range []string{
			"INSERT INTO t (a, b, c, d, e) VALUES (1, 2, 3, 4, 5)",
			"SELECT * FROM ticks MATCH_RECOGNIZE (ORDER BY ts MEASURES FIRST(a.x) AS x, LAST(b.x) AS y AFTER MATCH SKIP TO NEXT ROW PATTERN (a b) DEFINE a AS a.x > 0, b AS b.x > 0)",
			"GRAPH db.FinGraph MATCH (p:Person) WITH DISTINCT p, p AS q RETURN p.name AS nm, q.name AS nm2",
			"{{ statement }}\nSELECT a, b FROM {{ tbl }}",
		} {
			got, err := formatter.Format(sql, opts)
			require.NoError(t, err)

			got2, err := formatter.Format(got, opts)
			require.NoError(t, err)
			assert.Equal(t, got, got2)
		}
	})

	t.Run("Multi-component string and bytes literals format each component cleanly", func(t *testing.T) {
		t.Parallel()

		opts := formatter.DefaultPrintOptions()
		opts.StringStyle = formatter.PreferDoubleQuote
		opts.BytesStyle = formatter.PreferDoubleQuote

		got, err := formatter.Format(`SELECT 'abc' "def", 'one' 'two', b'x' b"y", NUMERIC '1' "2"`, opts)
		require.NoError(t, err)
		assert.Equal(
			t,
			"SELECT \"abc\" \"def\", \"one\" \"two\", b\"x\" b\"y\", NUMERIC \"1\" \"2\"\n",
			got,
		)
	})

	t.Run("Zero-space trailing comments at node boundaries remain idempotent", func(t *testing.T) {
		t.Parallel()

		opts := formatter.DefaultPrintOptions()
		opts.ColumnListTrailingComma = formatter.Always

		for _, tc := range []struct {
			sql  string
			opts *formatter.PrintOptions
		}{
			{sql: "SELECT 1 + 2--comment\n, 3", opts: formatter.DefaultPrintOptions()},
			{sql: "SELECT (1 + 2--comment\n)", opts: formatter.DefaultPrintOptions()},
			{sql: "SELECT a, b--comment\n", opts: formatter.DefaultPrintOptions()},
			{sql: "select--comment\n--comment\n1 -- comment\n+--\n2--comment\n", opts: opts},
		} {
			got, err := formatter.Format(tc.sql, tc.opts)
			require.NoError(t, err)

			got2, err := formatter.Format(got, tc.opts)
			require.NoError(t, err)
			assert.Equal(t, got, got2)
		}
	})

	t.Run("GoogleSQL parser corpus syntax and AST preservation regressions", func(t *testing.T) {
		t.Parallel()

		for _, tc := range []struct {
			name     string
			sql      string
			contains []string
		}{
			{
				name:     "set op full propagation and corresponding order",
				sql:      "SELECT 1 FULL UNION ALL CORRESPONDING SELECT 2",
				contains: []string{"FULL UNION ALL CORRESPONDING"},
			},
			{
				name:     "set op strict corresponding by order",
				sql:      "SELECT 1 UNION ALL STRICT CORRESPONDING BY (a) SELECT 2",
				contains: []string{"UNION ALL STRICT CORRESPONDING BY (a)"},
			},
			{
				name:     "pipe set op all before by name",
				sql:      "SELECT 1 |> UNION ALL BY NAME (SELECT 2)",
				contains: []string{"|> UNION ALL BY NAME"},
			},
			{
				name:     "parenthesized query before pipe operator",
				sql:      "(SELECT 1 UNION ALL SELECT 2 |> WHERE 2) |> WHERE 3",
				contains: []string{"(\n  SELECT 1", ")\n|> WHERE 3"},
			},
			{
				name:     "select with modifier all disambiguation",
				sql:      "SELECT WITH kind ALL OPTIONS (a = 1) FROM t",
				contains: []string{"WITH KIND ALL OPTIONS(a = 1)"},
			},
			{
				name:     "nested DML in update set keeps parens and assert_rows_modified",
				sql:      "UPDATE T SET (DELETE a WITH OFFSET WHERE TRUE ASSERT_ROWS_MODIFIED 1) WHERE TRUE ASSERT_ROWS_MODIFIED 2",
				contains: []string{"SET (", "ASSERT_ROWS_MODIFIED 1", "ASSERT_ROWS_MODIFIED 2"},
			},
			{
				name:     "insert mode and on conflict clause",
				sql:      "INSERT OR REPLACE INTO T (a, b) VALUES (1, 2) ON CONFLICT (a) DO UPDATE SET b = 3 WHERE a > 0",
				contains: []string{"INSERT OR REPLACE INTO T", "ON CONFLICT(a) DO UPDATE", "SET b = 3", "WHERE a > 0"},
			},
			{
				name:     "merge insert column list row",
				sql:      "MERGE INTO T USING S ON t1 = s1 WHEN NOT MATCHED BY SOURCE THEN INSERT (t1) ROW",
				contains: []string{"INSERT", "(t1)", "ROW"},
			},
			{
				name:     "dashed path does not duplicate prefix",
				sql:      "UPDATE a-100.b.c SET x = y",
				contains: []string{"UPDATE a-100.b.c\n"},
			},
			{
				name:     "parenthesized numeric literal before dot",
				sql:      "SELECT (1).new, (1).(x), (1.).(x)",
				contains: []string{"(1).new", "(1).(x)", "(1.).(x)"},
			},
			{
				name:     "multi-arg and named-arg unnest",
				sql:      "SELECT * FROM UNNEST([1, 2] AS a1, [2, 3] AS a2)",
				contains: []string{"UNNEST([1, 2] AS a1, [2, 3] AS a2)"},
			},
			{
				name:     "create procedure external security and single language keyword",
				sql:      "CREATE PROCEDURE p() EXTERNAL SECURITY INVOKER LANGUAGE PYTHON",
				contains: []string{"EXTERNAL SECURITY INVOKER", "\nLANGUAGE PYTHON\n"},
			},
			{
				name:     "alter table add constraint if not exists order",
				sql:      "ALTER TABLE t ADD CONSTRAINT IF NOT EXISTS c CHECK (a > 0)",
				contains: []string{"ADD CONSTRAINT IF NOT EXISTS c CHECK (a > 0)"},
			},
			{
				name:     "drop sequence and connection",
				sql:      "DROP SEQUENCE foo; DROP CONNECTION bar;",
				contains: []string{"DROP SEQUENCE foo;", "DROP CONNECTION bar;"},
			},
			{
				name:     "create external table partition columns before connection",
				sql:      "CREATE EXTERNAL TABLE t (x INT64) WITH PARTITION COLUMNS WITH CONNECTION a.b.c OPTIONS (x = 'bar')",
				contains: []string{"WITH PARTITION COLUMNS\nWITH CONNECTION a.b.c"},
			},
			{
				name:     "revoke single-column privilege keeps parens",
				sql:      "REVOKE DELETE, UPDATE(col2) ON VIEW foo FROM 'mdbgroup/bar'",
				contains: []string{"UPDATE(col2)"},
			},
			{
				name:     "drop function parameters and sql security",
				sql:      "DROP FUNCTION foo(INT64); CREATE RECURSIVE VIEW v SQL SECURITY INVOKER AS SELECT 1;",
				contains: []string{"DROP FUNCTION foo(INT64);", "CREATE RECURSIVE VIEW v\nSQL SECURITY INVOKER"},
			},
			{
				name:     "begin transaction modes",
				sql:      "BEGIN TRANSACTION ISOLATION LEVEL SERIALIZABLE, READ ONLY",
				contains: []string{"BEGIN TRANSACTION ISOLATION LEVEL SERIALIZABLE, READ ONLY"},
			},
			{
				name:     "pipe recursive union, if, fork, tee, log, and aliased query expression",
				sql:      "(FROM t) AS q1 |> RECURSIVE UNION ALL WITH DEPTH AS d MAX 3 (|> WHERE x > 0) AS r |> IF x = 1 THEN (|> WHERE a = 1) ELSE (|> WHERE a = 2) |> FORK (|> WHERE b = 1), (|> WHERE b = 2) |> TEE (|> WHERE c = 1) |> LOG (|> WHERE d = 1)",
				contains: []string{"AS q1", "|> RECURSIVE UNION ALL", "WITH DEPTH AS d MAX 3", "|> IF x = 1 THEN", "|> FORK", "|> TEE", "|> LOG"},
			},
			{
				name:     "create/alter sequence, clone data, set as json, set transaction",
				sql:      "CREATE SEQUENCE ds.s OPTIONS (description = 'x'); ALTER SEQUENCE ds.s SET OPTIONS (description = 'y'); CLONE DATA INTO ds.dst FROM ds.src1 UNION ALL ds.src2; ALTER RESERVATION p.r SET AS JSON r'{\"k\":1}'; SET TRANSACTION READ ONLY;",
				contains: []string{"CREATE SEQUENCE ds.s", "ALTER SEQUENCE ds.s", "CLONE DATA INTO ds.dst", "SET AS JSON r'{\"k\":1}'", "SET TRANSACTION READ ONLY"},
			},
			{
				name:     "replace_fields, safe.cast alias, sequence arg, and function type",
				sql:      "CREATE FUNCTION f(fn FUNCTION<(INT64, STRING) -> BOOL>) AS (1); SELECT REPLACE_FIELDS(p, 1 AS f1), SAFE.CAST(1 AS INT32), SUM(SEQUENCE s1);",
				contains: []string{"FUNCTION<(INT64, STRING) -> BOOL>", "REPLACE_FIELDS(p, 1 AS f1)", "SAFE.CAST(1 AS INT32)", "SUM(SEQUENCE s1)"},
			},
			{
				name:     "parenthesized OR inside WHERE AND stays inline without stray tab padding",
				sql:      "SELECT id FROM t WHERE _PARTITIONDATE = @RunDate AND @@project_id = 'prod' AND (region = 'US' OR region = 'EU')",
				contains: []string{"AND (region = 'US' OR region = 'EU')"},
			},
			{
				name:     "control bytes and vertical tabs inside literals are preserved verbatim",
				sql:      "SELECT '!\x1a10', '\x1e\x1f1', '\v' AS vt -- note\v",
				contains: []string{"'!\x1a10'", "'\x1e\x1f1'", "'\v' AS vt", "-- note\v"},
			},
			{
				name:     "undrop schema preserves options list",
				sql:      "UNDROP SCHEMA IF NOT EXISTS MyDs OPTIONS (description = 'restored')",
				contains: []string{"UNDROP SCHEMA IF NOT EXISTS MyDs", "OPTIONS (description='restored')"},
			},
			{
				name:     "pipe pivot and unpivot stay inline with pipe operator",
				sql:      "FROM t |> PIVOT (SUM(amt) FOR qtr IN ('Q1', 'Q2')) |> UNPIVOT (val FOR q IN (Q1, Q2))",
				contains: []string{"|> PIVOT (", "|> UNPIVOT ("},
			},
			{
				name:     "create index with unnest puts item list on separate line",
				sql:      "CREATE INDEX idx ON ds.t a UNNEST(a.tags) AS tag WITH OFFSET off (tag, id DESC)",
				contains: []string{"UNNEST(a.tags) AS tag WITH OFFSET off\n(tag, id DESC)"},
			},
			{
				name: "alter privilege restriction supports empty and populated restrictee actions",
				sql: "ALTER PRIVILEGE RESTRICTION ON SELECT ON TABLE ds.t " +
					"RESTRICT TO (), ADD IF NOT EXISTS ('user:a@b.com'), REMOVE IF EXISTS ('user:b@b.com')",
				contains: []string{
					"RESTRICT TO (),",
					"ADD IF NOT EXISTS ('user:a@b.com'),",
					"REMOVE IF EXISTS ('user:b@b.com')",
				},
			},
			{
				name:     "multiline array struct column with NOT NULL and OPTIONS does not over-indent",
				sql:      "CREATE TABLE t (a ARRAY<STRUCT<x INT64, y STRING>> NOT NULL OPTIONS (description = 'arr'))",
				contains: []string{"  a ARRAY<\n      STRUCT<\n        x INT64,\n        y STRING\n      >\n    > NOT NULL OPTIONS (description='arr')"},
			},
		} {
			got, err := formatter.Format(tc.sql, formatter.DefaultPrintOptions())
			require.NoError(t, err, tc.name)

			for _, sub := range tc.contains {
				assert.Contains(t, got, sub, tc.name)
			}

			got2, err := formatter.Format(got, formatter.DefaultPrintOptions())
			require.NoError(t, err, tc.name)
			assert.Equal(t, got, got2, tc.name)
		}
	})

	t.Run("Privilege restriction preserves TableNameStyle on TABLE and VIEW targets", func(t *testing.T) {
		t.Parallel()

		opts := formatter.DefaultPrintOptions()
		opts.KeywordStyle = formatter.LowerCase
		opts.IdentifierStyle = formatter.LowerCase
		opts.TableNameStyle = formatter.AsIs

		sql := "ALTER PRIVILEGE RESTRICTION ON SELECT ON TABLE MyDs.SensitiveTbl RESTRICT TO ('user:a@b.com');\n" +
			"DROP PRIVILEGE RESTRICTION ON SELECT ON VIEW MyDs.SensitiveView;"
		got, err := formatter.Format(sql, opts)
		require.NoError(t, err)
		assert.Contains(t, got, "on table MyDs.SensitiveTbl")
		assert.Contains(t, got, "on view MyDs.SensitiveView")
	})

	t.Run("Non-BigQuery GoogleSQL statements respect KeywordStyle and TableNameStyle", func(t *testing.T) {
		t.Parallel()

		opts := formatter.DefaultPrintOptions()
		opts.KeywordStyle = formatter.LowerCase
		opts.IdentifierStyle = formatter.LowerCase
		opts.TableNameStyle = formatter.AsIs

		sql := "SHOW MATERIALIZED VIEWS FROM MyCatalog.MyDb;\n" +
			"DESCRIBE INDEX MyIdx;\n" +
			"RENAME TABLE MyDs.OldTbl TO MyDs.NewTbl;\n" +
			"CREATE APPROX VIEW MyDs.ApproxV AS SELECT (NEW MyProto(1 AS a, 2 AS (b.c)));\n" +
			"ALTER APPROX VIEW MyDs.ApproxV SET OPTIONS (o = 1);\n" +
			"START BATCH DDL;\n" +
			"RUN BATCH;\n" +
			"ABORT BATCH;"

		got, err := formatter.Format(sql, opts)
		require.NoError(t, err)
		assert.Contains(t, got, "show materialized views from mycatalog.mydb;")
		assert.Contains(t, got, "describe index myidx;")
		assert.Contains(t, got, "rename table MyDs.OldTbl to MyDs.NewTbl;")
		assert.Contains(t, got, "create approx view MyDs.ApproxV")
		assert.Contains(t, got, "new MYPROTO(1 as a, 2 as (b.c))")
		assert.Contains(t, got, "alter approx view MyDs.ApproxV")
		assert.Contains(t, got, "start batch ddl;")
		assert.Contains(t, got, "run batch;")
		assert.Contains(t, got, "abort batch;")

		got2, err := formatter.Format(got, opts)
		require.NoError(t, err)
		assert.Equal(t, got, got2)
	})

	t.Run("WHERE AND conjuncts with function calls do not leak tabwriter columns", func(t *testing.T) {
		t.Parallel()

		opts := formatter.DefaultPrintOptions()

		t.Run("BETWEEN with function calls followed by equality", func(t *testing.T) {
			t.Parallel()

			input := "SELECT\n" +
				"  DATE(timestamp) AS day,\n" +
				"  COUNT(*) AS downloads\n" +
				"FROM `bigquery-public-data.pypi.file_downloads`\n" +
				"WHERE DATE(timestamp) BETWEEN DATE_SUB(CURRENT_DATE(), INTERVAL 7 DAY)\n" +
				"                          AND DATE_SUB(CURRENT_DATE(), INTERVAL 1 DAY)\n" +
				"  AND project = 'pandas'\n" +
				"GROUP BY day\n" +
				"ORDER BY day;\n"

			want := "SELECT DATE(timestamp) AS day,\n" +
				"       COUNT(*)        AS downloads\n" +
				"  FROM `bigquery-public-data.pypi.file_downloads`\n" +
				" WHERE DATE(timestamp) BETWEEN DATE_SUB(CURRENT_DATE(), INTERVAL 7 DAY) AND DATE_SUB(CURRENT_DATE(), INTERVAL 1 DAY)\n" +
				"   AND project = 'pandas'\n" +
				" GROUP BY day\n" +
				" ORDER BY day\n"

			got, err := formatter.Format(input, opts)
			require.NoError(t, err)
			assert.Equal(t, want, got)

			got2, err := formatter.Format(got, opts)
			require.NoError(t, err)
			assert.Equal(t, got, got2)
		})

		t.Run("Binary conjuncts with function call LHS and RHS align cleanly", func(t *testing.T) {
			t.Parallel()

			input := "SELECT id FROM t WHERE a = 1 AND bb = 2 AND DATE(x) = '2020-01-01' AND c = IFNULL(d, 'e')"
			want := "SELECT id\n" +
				"  FROM t\n" +
				" WHERE a       = 1\n" +
				"   AND bb      = 2\n" +
				"   AND DATE(x) = '2020-01-01'\n" +
				"   AND c       = IFNULL(d, 'e')\n"

			got, err := formatter.Format(input, opts)
			require.NoError(t, err)
			assert.Equal(t, want, got)

			got2, err := formatter.Format(got, opts)
			require.NoError(t, err)
			assert.Equal(t, got, got2)
		})

		t.Run("Scalar, EXISTS, and IN subqueries inside WHERE AND right-align their clauses", func(t *testing.T) {
			t.Parallel()

			input := "SELECT * FROM t " +
				"WHERE a > 0 " +
				"AND (SELECT COUNT(*) FROM u WHERE u.id = t.id AND u.val > 0) > 0 " +
				"AND EXISTS(SELECT 1 FROM v WHERE v.id = t.id) " +
				"AND t.id IN (SELECT id FROM w WHERE w.active = TRUE) " +
				"AND b > 0"
			want := "SELECT *\n" +
				"  FROM t\n" +
				" WHERE a > 0\n" +
				"   AND (\n" +
				"         SELECT COUNT(*)\n" +
				"           FROM u\n" +
				"          WHERE u.id  = t.id\n" +
				"            AND u.val > 0\n" +
				"       ) > 0\n" +
				"   AND EXISTS(\n" +
				"         SELECT 1\n" +
				"           FROM v\n" +
				"          WHERE v.id = t.id\n" +
				"       )\n" +
				"   AND t.id IN (\n" +
				"         SELECT id\n" +
				"           FROM w\n" +
				"          WHERE w.active = TRUE\n" +
				"       )\n" +
				"   AND b > 0\n"

			got, err := formatter.Format(input, opts)
			require.NoError(t, err)
			assert.Equal(t, want, got)

			got2, err := formatter.Format(got, opts)
			require.NoError(t, err)
			assert.Equal(t, got, got2)
		})

		t.Run("Trailing comments after parenthesized binary LHS before operator stay idempotent", func(t *testing.T) {
			t.Parallel()

			unaligned := formatter.DefaultPrintOptions()
			unaligned.AlignLogicalWithClauses = false

			input := "SELECT *\n" +
				"FROM t\n" +
				"WHERE a > 0 -- c1\n" +
				"  AND (\n" +
				"    b -- c2\n" +
				"    + c -- c3\n" +
				"  ) > 0\n" +
				"  AND d > 0\n"

			for _, tc := range []struct {
				name string
				opts *formatter.PrintOptions
			}{
				{name: "aligned", opts: opts},
				{name: "unaligned", opts: unaligned},
			} {
				got, err := formatter.Format(input, tc.opts)
				require.NoError(t, err, tc.name)
				assert.Contains(t, got, "+ c)", tc.name)
				assert.Contains(t, got, "-- c3\n", tc.name)

				got2, err := formatter.Format(got, tc.opts)
				require.NoError(t, err, tc.name)
				assert.Equal(t, got, got2, tc.name)
			}
		})
	})

	t.Run("Delimited subqueries isolate clause alignment from enclosing expressions", func(t *testing.T) {
		t.Parallel()

		cases := []struct {
			name string
			opts func() *formatter.PrintOptions
			in   string
			want string
		}{
			{
				name: "IN subquery inside WHERE AND",
				in: "SELECT *\n" +
					"FROM my_table\n" +
					"WHERE a = 1\n" +
					"and identifier IN (SELECT abc\n" +
					"FROM table_b\n" +
					"where abc = 'yyyy-mm-dd'\n" +
					"and bar IS NOT NULL\n" +
					")\n",
				want: "SELECT *\n" +
					"  FROM my_table\n" +
					" WHERE a = 1\n" +
					"   AND identifier IN (\n" +
					"         SELECT abc\n" +
					"           FROM table_b\n" +
					"          WHERE abc =      'yyyy-mm-dd'\n" +
					"            AND bar IS NOT NULL\n" +
					"       )\n",
			},
			{
				name: "NOT IN, EXISTS, scalar, and quantified subqueries inside WHERE AND",
				in: "SELECT *\n" +
					"FROM t1\n" +
					"WHERE x = 1\n" +
					"  AND a NOT IN (SELECT b FROM t2 WHERE c = 1 AND d IS NOT NULL)\n" +
					"  AND EXISTS (SELECT 1 FROM t3 WHERE t3.id = t1.id AND t3.active = TRUE)\n" +
					"  AND val = (SELECT MAX(v) FROM t4 WHERE p = 1 AND q = 2)\n" +
					"  AND k = ANY (SELECT m FROM t5 WHERE n = 1 AND o IS NOT NULL)\n",
				want: "SELECT *\n" +
					"  FROM t1\n" +
					" WHERE x = 1\n" +
					"   AND a NOT IN (\n" +
					"         SELECT b\n" +
					"           FROM t2\n" +
					"          WHERE c =      1\n" +
					"            AND d IS NOT NULL\n" +
					"       )\n" +
					"   AND EXISTS(\n" +
					"         SELECT 1\n" +
					"           FROM t3\n" +
					"          WHERE t3.id     = t1.id\n" +
					"            AND t3.active = TRUE\n" +
					"       )\n" +
					"   AND val = (\n" +
					"         SELECT MAX(v)\n" +
					"           FROM t4\n" +
					"          WHERE p = 1\n" +
					"            AND q = 2\n" +
					"       )\n" +
					"   AND k = ANY (\n" +
					"         SELECT m\n" +
					"           FROM t5\n" +
					"          WHERE n =      1\n" +
					"            AND o IS NOT NULL\n" +
					"       )\n",
			},
			{
				name: "IN subquery with QUALIFY, UNION ALL, and nested IN inside WHERE AND",
				in: "SELECT *\n" +
					"FROM t1\n" +
					"WHERE x = 1\n" +
					"  AND id IN (\n" +
					"    SELECT id FROM t2 WHERE a = 1 AND id2 IN (SELECT id2 FROM t3 WHERE p = 'x' AND q IS NOT NULL)\n" +
					"    UNION ALL\n" +
					"    SELECT id FROM t4 WHERE b = 2 QUALIFY ROW_NUMBER() OVER () = 1\n" +
					"  )\n",
				want: "SELECT *\n" +
					"  FROM t1\n" +
					" WHERE x = 1\n" +
					"   AND id IN (\n" +
					"          SELECT id\n" +
					"            FROM t2\n" +
					"           WHERE a = 1\n" +
					"             AND id2 IN (\n" +
					"                   SELECT id2\n" +
					"                     FROM t3\n" +
					"                    WHERE p =      'x'\n" +
					"                      AND q IS NOT NULL\n" +
					"                 )\n" +
					"           UNION ALL\n" +
					"          SELECT id\n" +
					"            FROM t4\n" +
					"           WHERE b = 2\n" +
					"         QUALIFY ROW_NUMBER() OVER () = 1\n" +
					"       )\n",
			},
			{
				name: "function call LHS with IN and scalar subquery does not shift opening line",
				in: "SELECT *\n" +
					"FROM t1\n" +
					"WHERE COALESCE(a, b) IN (SELECT abc FROM table_b WHERE abc = 'x' AND bar IS NOT NULL)\n" +
					"  AND COALESCE(c, d) = (SELECT MAX(v) FROM table_c WHERE y = 1 AND z IS NOT NULL)\n",
				want: "SELECT *\n" +
					"  FROM t1\n" +
					" WHERE COALESCE(a, b) IN (\n" +
					"         SELECT abc\n" +
					"           FROM table_b\n" +
					"          WHERE abc =      'x'\n" +
					"            AND bar IS NOT NULL\n" +
					"       )\n" +
					"   AND COALESCE(c, d) = (\n" +
					"         SELECT MAX(v)\n" +
					"           FROM table_c\n" +
					"          WHERE y =      1\n" +
					"            AND z IS NOT NULL\n" +
					"       )\n",
			},
			{
				name: "sole WHERE with function call LHS and IN subquery",
				in: "SELECT *\n" +
					"FROM t1\n" +
					"WHERE COALESCE(a, b) IN (SELECT abc FROM table_b WHERE abc = 'x' AND bar IS NOT NULL)\n",
				want: "SELECT *\n" +
					"  FROM t1\n" +
					" WHERE COALESCE(a, b) IN (\n" +
					"         SELECT abc\n" +
					"           FROM table_b\n" +
					"          WHERE abc =      'x'\n" +
					"            AND bar IS NOT NULL\n" +
					"       )\n",
			},
			{
				name: "IN subquery inside WHERE AND with AlignLogicalWithClauses false",
				opts: func() *formatter.PrintOptions {
					o := formatter.DefaultPrintOptions()
					o.AlignLogicalWithClauses = false

					return o
				},
				in: "SELECT *\n" +
					"FROM t1\n" +
					"WHERE x = 1\n" +
					"  AND identifier IN (SELECT abc FROM table_b WHERE abc = 'yyyy-mm-dd' AND bar IS NOT NULL)\n",
				want: "SELECT *\n" +
					"  FROM t1\n" +
					" WHERE     x = 1\n" +
					"       AND identifier IN (\n" +
					"         SELECT abc\n" +
					"           FROM table_b\n" +
					"          WHERE     abc =      'yyyy-mm-dd'\n" +
					"                AND bar IS NOT NULL\n" +
					"       )\n",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				opts := formatter.DefaultPrintOptions()
				if tc.opts != nil {
					opts = tc.opts()
				}

				got, err := formatter.Format(tc.in, opts)
				require.NoError(t, err)
				assert.Equal(t, tc.want, got)

				got2, err := formatter.Format(got, opts)
				require.NoError(t, err)
				assert.Equal(t, got, got2)
			})
		}
	})
}

func TestCodeReviewV113Regressions(t *testing.T) {
	t.Parallel()

	t.Run("CRIT-01 non-ASCII backtick identifiers preserve all comments", func(t *testing.T) {
		t.Parallel()

		in := "-- Header comment\nSELECT `café` FROM `proj.ds.tbl` -- inline note\n"
		out, err := formatter.Format(in, nil)
		require.NoError(t, err)
		assert.Contains(t, out, "-- Header comment")
		assert.Contains(t, out, "`café`")
		assert.Contains(t, out, "-- inline note")
	})

	t.Run("CRIT-01 extension parse failure aborts Format instead of wiping comments", func(t *testing.T) {
		t.Parallel()

		// Unterminated Jinja block fails extensions.ExtractAll.
		in := "-- keep me\n{% if cond %} SELECT 1\n"
		out, err := formatter.Format(in, nil)
		require.Error(t, err)
		assert.Equal(t, in, out)
	})

	t.Run("CRIT-02 literal tab, formfeed, and 0xff preserved across literals, identifiers, and comments", func(t *testing.T) {
		t.Parallel()

		inTab := "SELECT SPLIT(line, '\t') FROM raw_tsv"
		outTab, err := formatter.Format(inTab, nil)
		require.NoError(t, err)
		assert.Contains(t, outTab, "'\t'")

		inFF := "SELECT '\f', b'\xff', `col\t\f` FROM t -- note\t\f\n"
		opts := formatter.DefaultPrintOptions()
		opts.AlignTrailingComments = true
		outFF, err := formatter.Format(inFF, opts)
		require.NoError(t, err)
		assert.Contains(t, outFF, "'\f'")
		assert.Contains(t, outFF, "b'\xff'")
		assert.Contains(t, outFF, "`col\t\f`")
		assert.Contains(t, outFF, "-- note\t\f")
	})

	t.Run("MAJ-11 procedural END KW does not split END KW and semicolon on tail comments", func(t *testing.T) {
		t.Parallel()

		cases := []struct {
			name string
			in   string
			end  string
		}{
			{
				name: "IF same-line comment",
				in:   "IF x THEN\n  SELECT 1; -- inner comment\nEND IF;\nSELECT 2;",
				end:  "END IF;",
			},
			{
				name: "IF standalone tail comment",
				in:   "IF x THEN\n  SELECT 1;\n  -- inner comment\nEND IF;\nSELECT 2;",
				end:  "END IF;",
			},
			{
				name: "CASE tail comment",
				in:   "CASE x\n  WHEN 1 THEN\n    SELECT 1;\n    -- inner comment\nEND CASE;\nSELECT 2;",
				end:  "END CASE;",
			},
			{
				name: "WHILE tail comment",
				in:   "WHILE x DO\n  SELECT 1;\n  -- inner comment\nEND WHILE;\nSELECT 2;",
				end:  "END WHILE;",
			},
			{
				name: "LOOP tail comment",
				in:   "LOOP\n  SELECT 1;\n  -- inner comment\nEND LOOP;\nSELECT 2;",
				end:  "END LOOP;",
			},
			{
				name: "REPEAT tail comment",
				in:   "REPEAT\n  SELECT 1;\n  -- inner comment\nUNTIL x\nEND REPEAT;\nSELECT 2;",
				end:  "END REPEAT;",
			},
			{
				name: "FOR tail comment",
				in:   "FOR r IN (SELECT 1) DO\n  SELECT r;\n  -- inner comment\nEND FOR;\nSELECT 2;",
				end:  "END FOR;",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				out, err := formatter.Format(tc.in, nil)
				require.NoError(t, err)
				assert.Contains(t, out, "-- inner comment")
				assert.Contains(t, out, tc.end)
				assert.Less(t, strings.Index(out, "-- inner comment"), strings.Index(out, tc.end))

				// Idempotent on second pass.
				out2, err := formatter.Format(out, nil)
				require.NoError(t, err)
				assert.Equal(t, out, out2)
			})
		}
	})

	t.Run("MAJ-11 indented Jinja set, floor division, raw block, and block-set filter kwargs", func(t *testing.T) {
		t.Parallel()

		cases := []string{
			"BEGIN\n  {% set cutoff = '2025-01-01' %}\n  SELECT 1;\nEND;\n",
			"SELECT {{ 10 // 3 }} FROM t\n",
			"SELECT {% raw %}{% if literal_jinja %}{% endraw %} FROM t\n",
			"{% set q | replace(old='a', new='b') %}\n  SELECT 1\n{% endset %}\nSELECT 2;\n",
		}

		for _, in := range cases {
			out, err := formatter.Format(in, nil)
			require.NoError(t, err, "input: %s", in)

			out2, err := formatter.Format(out, nil)
			require.NoError(t, err, "second pass on: %s", out)
			assert.Equal(t, out, out2)
		}
	})

	t.Run("Minor 1 backspace before identifier preserves explicit parens", func(t *testing.T) {
		t.Parallel()

		out, err := formatter.Format("SELECT (\ba)", nil)
		require.NoError(t, err)
		assert.Equal(t, "SELECT (a)\n", out)
	})

	t.Run("Minor 11a ASTQuery LockMode FOR UPDATE is printed", func(t *testing.T) {
		t.Parallel()

		require.NoError(t, bqlang.Init())

		langOpts, err := googlesql.NewLanguageOptions()
		require.NoError(t, err)
		require.NoError(t, langOpts.EnableMaximumLanguageFeatures())
		require.NoError(t, langOpts.EnableLanguageFeature(googlesql.LanguageFeatureFeatureForUpdate))

		parserOpts, err := bqlang.NewArenaFreeParserOptions(langOpts)
		require.NoError(t, err)

		f := formatter.NewBigQueryFormatter(formatter.WithParserOptions(parserOpts))
		out, err := f.Format("SELECT a FROM t ORDER BY a LIMIT 10 FOR UPDATE")
		require.NoError(t, err)
		assert.Contains(t, out, "FOR UPDATE")

		out2, err := f.Format(out)
		require.NoError(t, err)
		assert.Equal(t, out, out2)
	})

	t.Run("Single-line comments with U+FFFD or raw 0xff byte format cleanly", func(t *testing.T) {
		t.Parallel()

		cases := []struct {
			name string
			in   string
		}{
			{name: "dash comment U+FFFD", in: "SELECT 1 -- comment \uFFFD\n"},
			{name: "dash comment raw 0xff", in: "SELECT 1 -- comment \xff\n"},
			{name: "hash comment U+FFFD", in: "SELECT 1 # comment \uFFFD\n"},
			{name: "hash comment raw 0xff", in: "SELECT 1 # comment \xff\n"},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				out, err := formatter.Format(tc.in, nil)
				require.NoError(t, err)
				assert.Contains(t, out, "SELECT 1")

				out2, err := formatter.Format(out, nil)
				require.NoError(t, err)
				assert.Equal(t, out, out2)
			})
		}
	})
}
