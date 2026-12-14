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
