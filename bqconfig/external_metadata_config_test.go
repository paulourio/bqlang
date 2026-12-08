package bqconfig

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLSPOptionsValidateExternalMetadata(t *testing.T) {
	t.Parallel()

	valid := []struct {
		name string
		id   string
		part string
	}{
		{name: "both empty", id: "", part: ""},
		{name: "standard table and partition", id: "proj.ds.columns_snapshot", part: "updated_at"},
		{name: "backticked table and dollar partition", id: "`example.com:proj.ds.columns_snapshot`", part: "snapshot_date"},
		{name: "table without partition", id: "my-proj.meta_ds.cols_view", part: ""},
	}

	for _, tc := range valid {
		t.Run("valid/"+tc.name, func(t *testing.T) {
			t.Parallel()

			opts := DefaultLSPOptions()
			opts.ExternalInfoSchemaColumnsID = tc.id
			opts.ExternalInfoSchemaColumnsPartition = tc.part
			require.NoError(t, opts.Validate())
		})
	}

	invalid := []struct {
		name string
		id   string
		part string
	}{
		{name: "whitespace id", id: "   "},
		{name: "semicolon in id", id: "proj.ds.tbl; DROP TABLE x"},
		{name: "quote in id", id: "proj.ds.'tbl'"},
		{name: "control char in id", id: "proj.ds.tbl\nSELECT 1"},
		{name: "too long id", id: strings.Repeat("a", maxExternalMetadataIDRunes+1)},
		{name: "whitespace partition", part: "   "},
		{name: "space in partition", part: "updated_at OR 1=1"},
		{name: "parens in partition", part: "DATE(updated_at)"},
		{name: "too long partition", part: strings.Repeat("c", maxExternalMetadataPartitionRunes+1)},
	}

	for _, tc := range invalid {
		t.Run("invalid/"+tc.name, func(t *testing.T) {
			t.Parallel()

			opts := DefaultLSPOptions()
			opts.ExternalInfoSchemaColumnsID = tc.id
			opts.ExternalInfoSchemaColumnsPartition = tc.part
			err := opts.Validate()
			require.Error(t, err)
			assert.ErrorIs(t, err, ErrInvalidLSPOption)
		})
	}
}

func TestMergeAndMigrateExternalMetadataOptions(t *testing.T) {
	t.Parallel()

	client := DefaultLSPOptions()
	client.ExternalInfoSchemaColumnsID = "corp-meta.catalog.columns_daily"
	client.ExternalInfoSchemaColumnsPartition = "updated_at"

	def := LSPDefinedFields{
		ExternalInfoSchemaColumnsID:        true,
		ExternalInfoSchemaColumnsPartition: true,
	}
	assert.True(t, def.Any())

	merged := MergeLSPOptions(DefaultLSPOptions(), LSPDefinedFields{}, client, def)
	assert.Equal(t, "corp-meta.catalog.columns_daily", merged.ExternalInfoSchemaColumnsID)
	assert.Equal(t, "updated_at", merged.ExternalInfoSchemaColumnsPartition)

	cloned := merged.Clone()
	assert.Equal(t, merged.ExternalInfoSchemaColumnsID, cloned.ExternalInfoSchemaColumnsID)
	assert.Equal(t, merged.ExternalInfoSchemaColumnsPartition, cloned.ExternalInfoSchemaColumnsPartition)

	legacyTOML := []byte(`
[lsp]
external_information_schema_columns_id = "corp-meta.catalog.columns_daily"
external_information_schema_columns_partition = "updated_at"
`)
	_, notes, err := MigrateLegacyBytes("legacy.bqfmt.toml", legacyTOML)
	require.NoError(t, err)
	assert.Contains(t, notes, "[lsp] external_information_schema_columns_id is an editor setting now and was not copied")
	assert.Contains(t, notes, "[lsp] external_information_schema_columns_partition is an editor setting now and was not copied")
}
