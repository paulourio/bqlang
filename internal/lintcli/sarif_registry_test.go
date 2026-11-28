package lintcli

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/linter"
)

// TestSARIFRuleDescriptorsCoverRegistry pins SARIF rule descriptors to the
// canonical registry: the CLI leaves ReportData.Rules empty, so every
// descriptor must come from linter.Rules() at runtime, with no generated copy.
func TestSARIFRuleDescriptorsCoverRegistry(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	require.NoError(t, WriteReport(&buf, FormatSARIF, ReportData{ToolName: "bqlint"}))

	var rep sarifReport
	require.NoError(t, json.Unmarshal(buf.Bytes(), &rep))
	require.Len(t, rep.Runs, 1)

	byID := make(map[string]sarifRule, len(rep.Runs[0].Tool.Driver.Rules))
	for _, r := range rep.Runs[0].Tool.Driver.Rules {
		_, dup := byID[r.ID]
		assert.False(t, dup, "duplicate SARIF rule descriptor %s", r.ID)
		byID[r.ID] = r
	}

	wantLevel := map[bqconfig.Severity]string{
		bqconfig.SeverityError:   "error",
		bqconfig.SeverityWarning: "warning",
		bqconfig.SeverityInfo:    "note",
		bqconfig.SeverityHint:    "note",
	}

	implemented := 0
	for _, m := range linter.Rules() {
		if !m.Implemented {
			continue
		}

		implemented++
		r, ok := byID[m.Code]
		if !assert.True(t, ok, "implemented rule %s has no SARIF descriptor", m.Code) {
			continue
		}

		assert.Equal(t, m.Slug, r.Name, "%s descriptor name", m.Code)
		assert.Equal(t, m.DocURL, r.HelpURI, "%s descriptor helpUri", m.Code)
		require.NotNil(t, r.ShortDescription, m.Code)
		assert.Equal(t, m.Name, r.ShortDescription.Text, "%s descriptor shortDescription", m.Code)
		require.NotNil(t, r.FullDescription, m.Code)
		assert.Equal(t, m.Description, r.FullDescription.Text, "%s descriptor fullDescription", m.Code)
		require.NotNil(t, r.DefaultConfiguration, m.Code)
		assert.Equal(t, wantLevel[m.DefaultSeverity], r.DefaultConfiguration.Level, "%s descriptor level", m.Code)
	}

	assert.Positive(t, implemented)
	assert.Len(t, byID, len(linter.Rules()), "descriptors must map one-to-one to registry rules")
}
