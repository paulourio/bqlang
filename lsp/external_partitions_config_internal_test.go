package lsp

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
)

func TestParseClientLSPOptionsExternalPartitions(t *testing.T) {
	t.Parallel()

	for name, raw := range map[string]string{
		"camelCase": `{"bqpls": {"externalInformationSchemaPartitionsId": "meta-proj.meta_ds.partitions_view",
			"externalInformationSchemaPartitionsPartition": "updated_at"}}`,
		"snake_case": `{"external_information_schema_partitions_id": "meta-proj.meta_ds.partitions_view",
			"external_information_schema_partitions_partition": "updated_at"}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			opts, def, warnings, err := parseClientLSPOptions(json.RawMessage(raw), "")
			require.NoError(t, err)
			assert.Empty(t, warnings)
			assert.True(t, def.ExternalInfoSchemaPartitionsID)
			assert.True(t, def.ExternalInfoSchemaPartitionsPartition)
			assert.Equal(t, "meta-proj.meta_ds.partitions_view", opts.ExternalInfoSchemaPartitionsID)
			assert.Equal(t, "updated_at", opts.ExternalInfoSchemaPartitionsPartition)
		})
	}

	t.Run("invalid value rejected", func(t *testing.T) {
		t.Parallel()

		raw := json.RawMessage(`{"external_information_schema_partitions_partition": "updated_at; DROP TABLE x"}`)
		_, _, _, err := parseClientLSPOptions(raw, "")
		require.ErrorIs(t, err, bqconfig.ErrInvalidLSPOption)
	})
}

// The catalog does not read the partitions snapshot, so changing it must
// not replace the shared store.
func TestStoreCacheKeyIgnoresExternalPartitions(t *testing.T) {
	t.Parallel()

	base := bqconfig.DefaultLSPOptions()
	with := base.Clone()
	with.ExternalInfoSchemaPartitionsID = "meta-proj.meta_ds.partitions_view"
	with.ExternalInfoSchemaPartitionsPartition = "updated_at"

	assert.Equal(t, storeCacheKey(base), storeCacheKey(with))
}
