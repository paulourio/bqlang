package formatter_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/formatter"
)

func TestControlSuffixBranches(t *testing.T) {
	t.Parallel()
	for _, suffix := range []string{"+ 1", "AS value_qty"} {
		block := "{% if enabled %} " + suffix + " {% endif %}"
		got, err := formatter.Format("SELECT 1 "+block, nil)
		require.NoError(t, err)
		require.Contains(t, got, block)
		for _, body := range []string{"", suffix} {
			rendered := strings.Replace(got, block, body, 1)
			formatted, err := formatter.Format(rendered, nil)
			require.NoError(t, err)
			assert.Equal(t, strings.TrimSpace("SELECT 1 "+body), strings.TrimSpace(formatted))
		}
	}

	const explicit = "SELECT 1 AS {% if enabled %} x {% else %} y {% endif %}"
	got, err := formatter.Format(explicit, nil)
	require.NoError(t, err)
	assert.Equal(t, explicit+"\n", got)
}

func TestSensitivePathCase(t *testing.T) {
	t.Parallel()
	opts := formatter.DefaultPrintOptions()
	opts.IdentifierStyle = formatter.LowerCase
	opts.TableNameStyle = formatter.AsIs
	for _, sql := range []string{
		"DROP SCHEMA Demo", "CREATE SCHEMA Demo", "DROP TABLE Demo.Sample",
		"UNDROP SCHEMA IF NOT EXISTS Demo", "RENAME SCHEMA Demo TO NewDemo",
		"DESCRIBE SCHEMA Demo", "DESCRIBE TABLE Demo.Sample", "DESCRIBE Sample FROM Demo",
		"DESCRIBE TABLE Sample FROM Demo -- comment", "RENAME VIEW Demo.OldView TO Demo.NewView",
		"SELECT j.Foo", "SELECT JSON_VALUE(j.Foo)", "SELECT j.Foo.Bar", "SELECT (j).Foo", "SELECT j.Foo -- comment",
	} {
		got, err := formatter.Format(sql, opts)
		require.NoError(t, err)
		assert.Equal(t, strings.Fields(sql), strings.Fields(got))
	}
}

func TestDescribePathStyles(t *testing.T) {
	t.Parallel()
	opts := formatter.DefaultPrintOptions()
	opts.IdentifierStyle = formatter.LowerCase
	opts.TableNameStyle = formatter.UpperCase
	for _, tc := range []struct{ sql, want string }{
		{"DESCRIBE TABLE Sample FROM Demo", "DESCRIBE TABLE SAMPLE FROM Demo"},
		{"DESCRIBE VIEW Demo.Sample", "DESCRIBE VIEW DEMO.SAMPLE"},
		{"DESCRIBE COLUMN ValueName FROM Demo.Sample", "DESCRIBE COLUMN valuename FROM DEMO.SAMPLE"},
		{"RENAME SCHEMA Demo TO NewDemo", "RENAME SCHEMA Demo TO NewDemo"},
		{"RENAME TABLE Demo.OldName TO Demo.NewName", "RENAME TABLE DEMO.OLDNAME TO DEMO.NEWNAME"},
	} {
		got, err := formatter.Format(tc.sql, opts)
		require.NoError(t, err)
		assert.Equal(t, tc.want, strings.TrimSpace(got))
	}

	opts.IdentifierStyle = formatter.AsIs
	opts.PseudoColumnStyle = formatter.UpperCase
	got, err := formatter.Format("UNDROP SCHEMA _partitiondate", opts)
	require.NoError(t, err)
	assert.Equal(t, "UNDROP SCHEMA _partitiondate", strings.TrimSpace(got))
}

func TestWrappedTrailingCommaComment(t *testing.T) {
	t.Parallel()
	opts := formatter.DefaultPrintOptions()
	opts.SoftMaxColumns = 2
	opts.ColumnListTrailingComma = formatter.Always
	opts.MaxColumnsForSingleLineSelect = 0
	opts.AlignTrailingComments = false
	const sql = "SELECT * -- key,\nFROM `Samples`/*tablesample system (1 percent)*/\nWHERE ID = 1 -- 2\n"
	got, err := formatter.Format(sql, opts)
	require.NoError(t, err)
	require.Contains(t, got, "-- key,")
	again, err := formatter.Format(got, opts)
	require.NoError(t, err)
	assert.Equal(t, got, again)
}

func TestIndentationBound(t *testing.T) {
	t.Parallel()
	opts := formatter.DefaultPrintOptions()
	opts.Indentation = formatter.MaxIndentation
	const sql = "BEGIN SELECT 1; END;"
	require.NoError(t, opts.Validate())
	got, err := formatter.Format(sql, opts)
	require.NoError(t, err)
	require.Contains(t, got, strings.Repeat(" ", opts.Indentation)+"SELECT")

	for _, width := range []int{-1, formatter.MaxIndentation + 1} {
		opts.Indentation = width
		require.ErrorIs(t, opts.Validate(), formatter.ErrInvalidPrintOption)
		_, err = formatter.Format(sql, opts)
		require.ErrorIs(t, err, formatter.ErrInvalidPrintOption)
	}
	opts.Indentation = 0
	got, err = formatter.Format(sql, opts)
	require.NoError(t, err)
	require.Contains(t, got, "\n  SELECT")
}

func TestCatalogPaths(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ sql, name string }{
		{"GRANT SELECT ON EXTERNAL SCHEMA Demo TO 'user:x'", "Demo"},
		{"REVOKE SELECT ON EXTERNAL SCHEMA Demo FROM 'user:x'", "Demo"},
		{"ALTER PRIVILEGE RESTRICTION ON SELECT ON SCHEMA Demo RESTRICT TO ()", "Demo"},
		{"DROP PRIVILEGE RESTRICTION ON SELECT ON SCHEMA Demo", "Demo"},
		{"GRANT EXECUTE ON FUNCTION Demo.CalcTax TO 'user:x'", "Demo.CalcTax"},
		{"REVOKE EXECUTE ON PROCEDURE Demo.RunJob FROM 'user:x'", "Demo.RunJob"},
		{"GRAPH Demo.FinGraph MATCH (n) RETURN n", "Demo.FinGraph"},
		{"SELECT * FROM GRAPH_TABLE(Demo.FinGraph MATCH (n) COLUMNS (n.id))", "Demo.FinGraph"},
		{"CREATE PROPERTY GRAPH Demo.FinGraph NODE TABLES (Demo.InputTbl KEY (id))", "Demo.FinGraph"},
		{"CREATE MODEL Demo.ChurnModel AS SELECT 1 AS x", "Demo.ChurnModel"},
		{"ALTER MODEL Demo.ChurnModel SET OPTIONS(description='x')", "Demo.ChurnModel"},
		{"DROP MODEL Demo.ChurnModel", "Demo.ChurnModel"},
		{"EXPORT MODEL Demo.ChurnModel OPTIONS(uri='x')", "Demo.ChurnModel"},
		{"SELECT * FROM ml.predict(MODEL Demo.ChurnModel, TABLE Demo.InputTbl)", "ML.PREDICT( MODEL Demo.ChurnModel"},
		{"CREATE FUNCTION Demo.CalcTax(X INT64) AS (X)", "Demo.CalcTax"},
		{"CREATE FUNCTION Net.Host(X STRING) AS (X)", "Net.Host(x STRING)"},
		{"DROP FUNCTION Net.Host", "Net.Host"},
		{"SELECT Net.Host(X)", "NET.HOST(x)"},
		{"CREATE TABLE FUNCTION Ml.Predict() AS (SELECT 1 AS x)", "Ml.Predict"},
		{"CREATE FUNCTION Safe.Abs(X INT64) AS (X)", "Safe.Abs"},
		{"CREATE TEMP FUNCTION MyCalc(X INT64) AS (X)", "MYCALC"},
		{"CREATE DATA_POLICY Demo.MyPolicy OPTIONS(description='x')", "Demo.MyPolicy"},
		{"ALTER DATA_POLICY Demo.MyPolicy SET OPTIONS(description='x')", "Demo.MyPolicy"},
		{"DROP DATA_POLICY Demo.MyPolicy", "Demo.MyPolicy"},
		{"CREATE RESERVATION Demo.MyReservation OPTIONS(slot_capacity=10)", "Demo.MyReservation"},
		{"ALTER RESERVATION Demo.MyReservation SET OPTIONS(slot_capacity=10)", "Demo.MyReservation"},
		{"DROP RESERVATION Demo.MyReservation", "Demo.MyReservation"},
		{"DROP FUNCTION Demo.CalcTax", "Demo.CalcTax"},
		{"CREATE TABLE FUNCTION Demo.ActiveUsers() AS (SELECT 1 AS x)", "Demo.ActiveUsers"},
		{"DROP TABLE FUNCTION Demo.ActiveUsers", "Demo.ActiveUsers"},
		{"CREATE PROCEDURE Demo.RunJob() BEGIN SELECT 1; END", "Demo.RunJob"},
		{"CALL Demo.RunJob(Amount)", "Demo.RunJob(amount)"},
		{"DROP PROCEDURE Demo.RunJob", "Demo.RunJob"},
		{"DESCRIBE FUNCTION Demo.CalcTax", "Demo.CalcTax"},
		{"DESCRIBE MODEL Demo.ChurnModel", "Demo.ChurnModel"},
		{"CREATE CONNECTION Demo.Conn OPTIONS(location='x')", "Demo.Conn"},
		{"CREATE ROW ACCESS POLICY MyPolicy ON Demo.InputTbl FILTER USING (x > 0)", "MyPolicy"},
		{"ALTER ROW ACCESS POLICY MyPolicy ON Demo.InputTbl RENAME TO NewPolicy", "MyPolicy ON"},
		{"ALTER ROW ACCESS POLICY MyPolicy ON Demo.InputTbl RENAME TO NewPolicy", "RENAME TO NewPolicy"},
		{"DROP ROW ACCESS POLICY MyPolicy ON Demo.InputTbl", "MyPolicy"},
		{"CREATE SEARCH INDEX MyIndex ON Demo.InputTbl (Val)", "MyIndex"},
		{"DROP SEARCH INDEX MyIndex ON Demo.InputTbl", "MyIndex"},
		{"SELECT Demo.CalcTax(J.Foo)", "Demo.CalcTax(j.Foo)"},
		{"SELECT Demo.count(1)", "Demo.count"},
		{"SELECT Demo.`CalcTax`(1)", "Demo.`CalcTax`"},
		{"SELECT * FROM Demo.ActiveUsers(1)", "Demo.ActiveUsers"},
		{"SELECT safe.substr('x', 1)", "SAFE.SUBSTR"},
		{"CALL _partitiondate.RunJob()", "_partitiondate.RunJob"},
	} {
		t.Run(tc.sql, func(t *testing.T) {
			t.Parallel()
			opts := formatter.DefaultPrintOptions()
			opts.IdentifierStyle = formatter.LowerCase
			opts.FunctionNameStyle = formatter.UpperCase
			opts.PseudoColumnStyle = formatter.UpperCase
			for _, style := range []formatter.PrintCase{formatter.AsIs, formatter.UpperCase} {
				opts.TableNameStyle = style
				for _, comment := range []string{"", " -- note"} {
					got, err := formatter.Format(tc.sql+comment, opts)
					require.NoError(t, err)
					require.Contains(t, strings.Join(strings.Fields(got), " "), tc.name)
					if strings.Contains(tc.sql, "Demo.InputTbl") {
						want := "Demo.InputTbl"
						if style == formatter.UpperCase {
							want = "DEMO.INPUTTBL"
						}
						require.Contains(t, got, want)
					}
					again, err := formatter.Format(got, opts)
					require.NoError(t, err)
					require.Equal(t, got, again)
				}
			}
		})
	}
}

func TestTrailingCommaControlSuffix(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ prefix, yes, no, tail string }{
		{"SELECT 1 ", "+ 1,", "", " FROM t"},
		{"SELECT 1 ", "AS value_qty,", "", " FROM t"},
		{"SELECT 1 ", "+ 1,", ",", " 2"},
		{"SELECT 1 AS ", "x,", "y,", " 2"},
		{"SELECT ", "1,", "", " 2"},
		{"SELECT DISTINCT ", "1,", "", " 2"},
		{"SELECT ALL ", "1,", "", " 2"},
		{"SELECT 0, ", "1,", "", " 2"},
	} {
		block := "{% if enabled %} " + tc.yes + " "
		if tc.no != "" {
			block += "{% else %} " + tc.no + " "
		}
		block += "{% endif %}"
		sql := tc.prefix + block + tc.tail
		t.Run(sql, func(t *testing.T) {
			t.Parallel()
			got, err := formatter.Format(sql, nil)
			require.NoError(t, err)
			require.Contains(t, got, block)
			again, err := formatter.Format(got, nil)
			require.NoError(t, err)
			assert.Equal(t, got, again)
			for _, body := range []string{tc.yes, tc.no} {
				rendered := strings.Replace(got, block, body, 1)
				formatted, err := formatter.Format(rendered, nil)
				require.NoError(t, err, rendered)
				want, err := formatter.Format(tc.prefix+body+tc.tail, nil)
				require.NoError(t, err)
				assert.Equal(t, want, formatted)
			}
		})
	}
}

func TestCommentOnlyInput(t *testing.T) {
	t.Parallel()
	for _, sql := range []string{"{# comment #}\b", "/* comment */\b", "\b"} {
		got, err := formatter.Format(sql, nil)
		require.ErrorContains(t, err, "no printable SQL")
		assert.Empty(t, got)
	}
	for _, sql := range []string{"{# comment #}", "/* comment */", "-- comment", "SELECT '\b'", " \t\n"} {
		got, err := formatter.Format(sql, nil)
		require.NoError(t, err)
		assert.Equal(t, strings.TrimSpace(sql), strings.TrimSpace(got))
	}
}
