package bqconfig_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
)

func TestLintSeverityDefaultsValidationAndMerge(t *testing.T) {
	t.Parallel()

	def := bqconfig.DefaultLSPOptions()
	assert.Equal(t, bqconfig.SeverityWarning, def.RequirePartitionFilterSeverity)
	assert.Equal(t, bqconfig.SeverityWarning, def.MissingPartitionFilterSeverity)
	assert.Equal(t, bqconfig.SeverityWarning, def.ClusteringFilterSeverity)
	require.NoError(t, def.Validate())

	badMissing := bqconfig.DefaultLSPOptions()
	badMissing.MissingPartitionFilterSeverity = "fatal"
	require.ErrorIs(t, badMissing.Validate(), bqconfig.ErrInvalidLSPOption)

	badCluster := bqconfig.DefaultLSPOptions()
	badCluster.ClusteringFilterSeverity = "loud"
	require.ErrorIs(t, badCluster.Validate(), bqconfig.ErrInvalidLSPOption)

	dir := t.TempDir()
	cfgPath := bqconfig.FolderConfigPath(dir)
	require.NoError(t, os.MkdirAll(filepath.Dir(cfgPath), 0o755))
	tomlText := `
[lint.severity]
BQP002 = "error"
BQP003 = "info"
`
	require.NoError(t, os.WriteFile(cfgPath, []byte(tomlText), 0o600))

	loader, err := bqconfig.NewLoader("", bqconfig.WithUserConfig(""))
	require.NoError(t, err)

	loaded, err := loader.ConfigFor(filepath.Join(dir, "query.sql"), false)
	require.NoError(t, err)
	assert.Equal(t, bqconfig.SeverityError, loaded.Lint.Severity["BQP002"])
	assert.Equal(t, bqconfig.SeverityInfo, loaded.Lint.Severity["BQP003"])
	assert.True(t, loaded.LintDefined.Severity)

	// MergeLSPOptions: file-side LSP overrides beat client-side LSP values where defined.
	fileOpts := bqconfig.DefaultLSPOptions()
	fileOpts.MissingPartitionFilterSeverity = bqconfig.SeverityError
	fileOpts.ClusteringFilterSeverity = bqconfig.SeverityInfo
	fileDef := bqconfig.LSPDefinedFields{
		MissingPartitionFilterSeverity: true,
		ClusteringFilterSeverity:       true,
	}

	clientOpts := bqconfig.DefaultLSPOptions()
	clientOpts.RequirePartitionFilterSeverity = bqconfig.SeverityHint
	clientOpts.MissingPartitionFilterSeverity = bqconfig.SeverityOff
	clientOpts.ClusteringFilterSeverity = bqconfig.SeverityOff
	clientDef := bqconfig.LSPDefinedFields{
		RequirePartitionFilterSeverity: true,
		MissingPartitionFilterSeverity: true,
		ClusteringFilterSeverity:       true,
	}

	merged := bqconfig.MergeLSPOptions(fileOpts, fileDef, clientOpts, clientDef)
	assert.Equal(t, bqconfig.SeverityHint, merged.RequirePartitionFilterSeverity)
	assert.Equal(t, bqconfig.SeverityError, merged.MissingPartitionFilterSeverity)
	assert.Equal(t, bqconfig.SeverityInfo, merged.ClusteringFilterSeverity)
}
