package lintcli

import (
	"bytes"
	"encoding/json"
	"net/url"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSARIFArtifactURIRelativeRoundTrip(t *testing.T) {
	t.Parallel()

	for _, p := range []string{
		"q.sql",
		"sub/dir/q.sql",
		"my dir#1/a,b:c%.sql",
		"c:/not-a-scheme.sql",
		"a?b/[x] é.sql",
		"<stdin>",
	} {
		t.Run(p, func(t *testing.T) {
			t.Parallel()

			loc := sarifArtifactURI(filepath.FromSlash(p))
			assert.Equal(t, sarifSrcRoot, loc.URIBaseID)

			u, err := url.Parse(loc.URI)
			require.NoError(t, err)
			assert.Empty(t, u.Scheme, "relative reference must not parse as a scheme")
			assert.Empty(t, u.Fragment)
			assert.Empty(t, u.RawQuery)
			assert.Equal(t, p, u.Path, "uri %q must decode back to the path", loc.URI)
		})
	}
}

func TestSARIFArtifactURIAbsoluteIsFileURI(t *testing.T) {
	t.Parallel()

	abs := filepath.Join(t.TempDir(), "my dir#1", "a%b.sql")
	loc := sarifArtifactURI(abs)
	assert.Empty(t, loc.URIBaseID)

	u, err := url.Parse(loc.URI)
	require.NoError(t, err)
	assert.Equal(t, "file", u.Scheme)
	assert.Empty(t, u.Fragment)
	assert.Equal(t, filepath.ToSlash(abs), u.Path)
}

func TestEncodePathSegmentsKeepsWindowsDrive(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "/C:/My%20Dir/q.sql", encodePathSegments("/C:/My Dir/q.sql", true))
	assert.Equal(t, "C%3A/q.sql", encodePathSegments("C:/q.sql", false))
}

func TestSARIFReportUsesSrcRootBase(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	var buf bytes.Buffer
	require.NoError(t, WriteReport(&buf, FormatSARIF, ReportData{
		ToolName: "bqlint",
		BaseDir:  base,
		Findings: []Finding{{
			File: "my dir#1/q.sql", Line: 1, Column: 1, EndLine: 1, EndColumn: 2,
			Severity: "warning", Code: "CV04", Message: "m",
		}},
	}))

	var rep struct {
		Runs []struct {
			OriginalURIBaseIDs map[string]struct {
				URI string `json:"uri"`
			} `json:"originalUriBaseIds"`
			Results []struct {
				Locations []struct {
					PhysicalLocation struct {
						ArtifactLocation struct {
							URI       string `json:"uri"`
							URIBaseID string `json:"uriBaseId"`
						} `json:"artifactLocation"`
					} `json:"physicalLocation"`
				} `json:"locations"`
			} `json:"results"`
		} `json:"runs"`
	}
	require.NoError(t, json.Unmarshal(buf.Bytes(), &rep))
	require.Len(t, rep.Runs, 1)

	art := rep.Runs[0].Results[0].Locations[0].PhysicalLocation.ArtifactLocation
	assert.Equal(t, "my%20dir%231/q.sql", art.URI)
	assert.Equal(t, "%SRCROOT%", art.URIBaseID)

	root, ok := rep.Runs[0].OriginalURIBaseIDs["%SRCROOT%"]
	require.True(t, ok)
	baseURI, err := url.Parse(root.URI)
	require.NoError(t, err)
	assert.Equal(t, "file", baseURI.Scheme)
	assert.Equal(t, filepath.ToSlash(base)+"/", baseURI.Path)

	// Resolving the artifact against its base yields the file on disk.
	ref, err := url.Parse(art.URI)
	require.NoError(t, err)
	assert.Equal(t, filepath.ToSlash(filepath.Join(base, "my dir#1", "q.sql")), baseURI.ResolveReference(ref).Path)
}

func TestSARIFReportOmitsBaseWhenUnknown(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	require.NoError(t, WriteReport(&buf, FormatSARIF, ReportData{
		Findings: []Finding{{File: "q.sql", Line: 1, Column: 1, Code: "CV04", Message: "m"}},
	}))
	assert.NotContains(t, buf.String(), "originalUriBaseIds")
	assert.Contains(t, buf.String(), `"uriBaseId": "%SRCROOT%"`)
}

func TestParseSARIFBaseURI(t *testing.T) {
	t.Parallel()

	abs := filepath.Join(t.TempDir(), "src dir")
	valid := map[string]string{
		"":                                "",
		SARIFBaseURINone:                  SARIFBaseURINone,
		abs:                               "file://" + encodePathSegments(filepath.ToSlash(abs), true) + "/",
		"https://example.com/o/r/blob/v1": "https://example.com/o/r/blob/v1/",
		"file:///work/":                   "file:///work/",
	}
	for raw, want := range valid {
		got, err := ParseSARIFBaseURI(raw)
		require.NoError(t, err, raw)
		assert.Equal(t, want, got, raw)
	}

	for _, raw := range []string{"relative/dir", "C:/src", "mailto:a@example.com", "https://example.com/?q=1", "https://example.com/#f", "%zz"} {
		_, err := ParseSARIFBaseURI(raw)
		assert.Error(t, err, raw)
	}
}

func TestSARIFReportBaseURIOverride(t *testing.T) {
	t.Parallel()

	report := func(base string) string {
		var buf bytes.Buffer
		require.NoError(t, WriteReport(&buf, FormatSARIF, ReportData{
			BaseDir:      t.TempDir(),
			SARIFBaseURI: base,
			Findings:     []Finding{{File: "q.sql", Line: 1, Column: 1, Code: "CV04", Message: "m"}},
		}))

		return buf.String()
	}

	none := report(SARIFBaseURINone)
	assert.NotContains(t, none, "originalUriBaseIds")
	assert.NotContains(t, none, "file://")
	assert.Contains(t, none, `"uriBaseId": "%SRCROOT%"`, "results stay relative to %SRCROOT%")

	assert.Contains(t, report("https://example.com/o/r/blob/main/"), `"uri": "https://example.com/o/r/blob/main/"`)
}
