package lsp

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
)

func TestParseClientLSPOptionsExternalMetadata(t *testing.T) {
	t.Parallel()

	t.Run("camelCase", func(t *testing.T) {
		t.Parallel()

		raw := json.RawMessage(`{
			"bqpls": {
				"externalInformationSchemaColumnsId": "meta-proj.meta_ds.columns_view",
				"externalInformationSchemaColumnsPartition": "updated_at"
			}
		}`)
		opts, def, warnings, err := parseClientLSPOptions(raw, "")
		require.NoError(t, err)
		assert.Empty(t, warnings)
		assert.True(t, def.ExternalInfoSchemaColumnsID)
		assert.True(t, def.ExternalInfoSchemaColumnsPartition)
		assert.Equal(t, "meta-proj.meta_ds.columns_view", opts.ExternalInfoSchemaColumnsID)
		assert.Equal(t, "updated_at", opts.ExternalInfoSchemaColumnsPartition)
	})

	t.Run("snake_case", func(t *testing.T) {
		t.Parallel()

		raw := json.RawMessage(`{
			"external_information_schema_columns_id": "meta-proj.meta_ds.columns_view",
			"external_information_schema_columns_partition": "snapshot_date"
		}`)
		opts, def, warnings, err := parseClientLSPOptions(raw, "")
		require.NoError(t, err)
		assert.Empty(t, warnings)
		assert.True(t, def.ExternalInfoSchemaColumnsID)
		assert.True(t, def.ExternalInfoSchemaColumnsPartition)
		assert.Equal(t, "meta-proj.meta_ds.columns_view", opts.ExternalInfoSchemaColumnsID)
		assert.Equal(t, "snapshot_date", opts.ExternalInfoSchemaColumnsPartition)
	})

	t.Run("invalid value rejected", func(t *testing.T) {
		t.Parallel()

		raw := json.RawMessage(`{
			"external_information_schema_columns_partition": "updated_at; DROP TABLE x"
		}`)
		_, _, _, err := parseClientLSPOptions(raw, "")
		require.Error(t, err)
		assert.ErrorIs(t, err, bqconfig.ErrInvalidLSPOption)
	})
}

func TestStoreCacheKeyIncludesExternalMetadata(t *testing.T) {
	t.Parallel()

	base := bqconfig.DefaultLSPOptions()
	withID := base.Clone()
	withID.ExternalInfoSchemaColumnsID = "meta-proj.meta_ds.columns_view"

	withPart := withID.Clone()
	withPart.ExternalInfoSchemaColumnsPartition = "updated_at"

	assert.NotEqual(t, storeCacheKey(base), storeCacheKey(withID))
	assert.NotEqual(t, storeCacheKey(withID), storeCacheKey(withPart))
}
