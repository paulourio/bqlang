package lintcli_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/internal/lintcli"
)

func TestReviewCB15_ParseSARIFBaseURIRejectsQueryFragmentAndEmptyHost(t *testing.T) {
	t.Parallel()

	bad := []string{
		"https://example.com/repo?foo=bar",
		"https://example.com/repo?",
		"https://example.com/repo#frag",
		"https:///only-path",
		"http:///only-path",
		"https://example.com/has space/",
		"mailto:user@example.com",
	}
	for _, raw := range bad {
		_, err := lintcli.ParseSARIFBaseURI(raw)
		require.Error(t, err, "expected ParseSARIFBaseURI(%q) to fail", raw)
	}

	got, err := lintcli.ParseSARIFBaseURI("https://example.com/org/repo")
	require.NoError(t, err)
	assert.Equal(t, "https://example.com/org/repo/", got)
}
