package bqconfig

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLSPOptionsValidateExternalPartitions(t *testing.T) {
	t.Parallel()

	valid := []struct{ name, id, part string }{
		{name: "both empty"},
		{name: "table and partition", id: "proj.ds.partitions_snapshot", part: "updated_at"},
		{name: "backticked table", id: "`example.com:proj.ds.partitions_snapshot`", part: "snapshot_date"},
		{name: "table without partition", id: "my-proj.meta_ds.partitions_view"},
	}

	for _, tc := range valid {
		t.Run("valid/"+tc.name, func(t *testing.T) {
			t.Parallel()

			opts := DefaultLSPOptions()
			opts.ExternalInfoSchemaPartitionsID = tc.id
			opts.ExternalInfoSchemaPartitionsPartition = tc.part
			require.NoError(t, opts.Validate())
		})
	}

	const idKey, partKey = "external_information_schema_partitions_id", "external_information_schema_partitions_partition"

	invalid := []struct{ name, id, part, key string }{
		{name: "semicolon in id", id: "proj.ds.tbl; DROP TABLE x", key: idKey},
		{name: "quote in id", id: "proj.ds.'tbl'", key: idKey},
		{name: "too long id", id: strings.Repeat("a", maxExternalMetadataIDRunes+1), key: idKey},
		{name: "space in partition", part: "updated_at OR 1=1", key: partKey},
		{name: "too long partition", part: strings.Repeat("c", maxExternalMetadataPartitionRunes+1), key: partKey},
	}

	for _, tc := range invalid {
		t.Run("invalid/"+tc.name, func(t *testing.T) {
			t.Parallel()

			opts := DefaultLSPOptions()
			opts.ExternalInfoSchemaPartitionsID = tc.id
			opts.ExternalInfoSchemaPartitionsPartition = tc.part
			err := opts.Validate()
			require.ErrorIs(t, err, ErrInvalidLSPOption)
			assert.Contains(t, err.Error(), tc.key+"=", "the error names the option")
		})
	}

	// The columns options keep their own names in errors.
	opts := DefaultLSPOptions()
	opts.ExternalInfoSchemaColumnsID = "proj.ds.tbl; DROP TABLE x"
	err := opts.Validate()
	require.ErrorIs(t, err, ErrInvalidLSPOption)
	assert.Contains(t, err.Error(), "external_information_schema_columns_id=")
}

func TestMergeAndMigrateExternalPartitionsOptions(t *testing.T) {
	t.Parallel()

	client := DefaultLSPOptions()
	client.ExternalInfoSchemaPartitionsID = "corp-meta.catalog.partitions_daily"
	client.ExternalInfoSchemaPartitionsPartition = "updated_at"

	def := LSPDefinedFields{ExternalInfoSchemaPartitionsID: true, ExternalInfoSchemaPartitionsPartition: true}
	assert.True(t, def.Any())

	merged := MergeLSPOptions(DefaultLSPOptions(), LSPDefinedFields{}, client, def)
	assert.Equal(t, "corp-meta.catalog.partitions_daily", merged.ExternalInfoSchemaPartitionsID)
	assert.Equal(t, "updated_at", merged.ExternalInfoSchemaPartitionsPartition)

	// Fields the overlay does not define keep the base's values.
	kept := MergeLSPOptions(merged, LSPDefinedFields{}, DefaultLSPOptions(), LSPDefinedFields{})
	assert.Equal(t, "corp-meta.catalog.partitions_daily", kept.ExternalInfoSchemaPartitionsID)

	cloned := merged.Clone()
	assert.Equal(t, merged.ExternalInfoSchemaPartitionsID, cloned.ExternalInfoSchemaPartitionsID)
	assert.Equal(t, merged.ExternalInfoSchemaPartitionsPartition, cloned.ExternalInfoSchemaPartitionsPartition)

	legacyTOML := []byte(`
[lsp]
external_information_schema_partitions_id = "corp-meta.catalog.partitions_daily"
external_information_schema_partitions_partition = "updated_at"
`)
	_, notes, err := MigrateLegacyBytes("legacy.bqfmt.toml", legacyTOML)
	require.NoError(t, err)
	assert.Contains(t, notes, "[lsp] external_information_schema_partitions_id is an editor setting now and was not copied")
	assert.Contains(t, notes, "[lsp] external_information_schema_partitions_partition is an editor setting now and was not copied")
}
