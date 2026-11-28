package lintcli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGitLabFingerprintsStableAcrossLineShifts(t *testing.T) {
	t.Parallel()

	const src = "SELECT COUNT(1) AS a FROM t;\nSELECT COUNT(1) AS a FROM t;\nSELECT x = NULL FROM t;\n"
	findings := []Finding{
		{File: "q.sql", Line: 1, Column: 14, Code: "CV04", Message: "use COUNT(*)"},
		{File: "q.sql", Line: 2, Column: 14, Code: "CV04", Message: "use COUNT(*)"},
		{File: "q.sql", Line: 3, Column: 10, Code: "CV05", Message: "use IS NULL"},
	}
	before := gitlabFingerprints(findings, map[string]string{"q.sql": src})

	// Prepending a comment shifts every finding down one line.
	shifted := make([]Finding, len(findings))
	for i, f := range findings {
		f.Line++
		shifted[i] = f
	}
	after := gitlabFingerprints(shifted, map[string]string{"q.sql": "-- header\n" + src})
	assert.Equal(t, before, after)

	// Identical (path, code, line text) tuples stay distinct by occurrence.
	assert.NotEqual(t, before[0], before[1])

	// Re-indenting the line does not change the fingerprint either.
	indented := gitlabFingerprints(findings[:1], map[string]string{"q.sql": "    SELECT COUNT(1) AS a FROM t;\n"})
	assert.Equal(t, before[0], indented[0])

	// Path and rule code are part of the identity.
	other := findings[0]
	other.File = "other.sql"
	assert.NotEqual(t, before[0], gitlabFingerprints([]Finding{other}, map[string]string{"other.sql": src})[0])
}

func TestGitLabFingerprintsWithoutSourceUseMessage(t *testing.T) {
	t.Parallel()

	a := Finding{File: "q.sql", Line: 1, Code: "CV04", Message: "use COUNT(*)"}
	b := a
	b.Line = 7
	fps := gitlabFingerprints([]Finding{a}, nil)
	assert.Equal(t, fps, gitlabFingerprints([]Finding{b}, nil), "no source: line numbers do not matter")

	c := a
	c.Message = "different"
	assert.NotEqual(t, fps, gitlabFingerprints([]Finding{c}, nil))
}

func TestRunGitLabFingerprintsSurvivePrependedLine(t *testing.T) {
	t.Parallel()

	ws := t.TempDir()
	qPath := filepath.Join(ws, "q.sql")
	const body = "SELECT COUNT(1) AS c FROM users;\nSELECT COUNT(0) AS d FROM users\n"

	run := func(src string) []string {
		t.Helper()
		require.NoError(t, os.WriteFile(qPath, []byte(src), 0o600))

		var stdout, stderr bytes.Buffer
		code := Run(t.Context(), ProfileStandalone, "1.0",
			[]string{"--no-cache", "--format", "gitlab", qPath}, strings.NewReader(""), &stdout, &stderr)
		require.Equal(t, 1, code, stderr.String())

		var issues []gitlabIssue
		require.NoError(t, json.Unmarshal(stdout.Bytes(), &issues))
		require.Len(t, issues, 2)

		out := make([]string, len(issues))
		for i, iss := range issues {
			out[i] = iss.Fingerprint
		}

		return out
	}

	before := run(body)
	after := run("-- unrelated comment\n" + body)
	assert.Equal(t, before, after)
	assert.NotEqual(t, before[0], before[1])

	// The runner passes file text to the reporter, so the fingerprint is
	// keyed by line content (the message is ignored when the line is known).
	want := gitlabFingerprints([]Finding{{File: qPath, Line: 1, Code: "CV04", Message: "ignored"}},
		map[string]string{qPath: body})
	assert.Equal(t, want[0], before[0])
}
