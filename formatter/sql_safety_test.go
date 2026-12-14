package formatter_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/formatter"
)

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
