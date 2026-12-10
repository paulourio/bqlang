package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestRepro_B9_UnifiedDiffMissingEOFNewline(t *testing.T) {
	// 1. Input differs from formatted output ONLY by missing trailing newline at EOF.
	var stdout, stderr bytes.Buffer
	code := run([]string{"-d", "-check"}, strings.NewReader("SELECT 1"), &stdout, &stderr)
	diff1 := stdout.String()
	if code != 1 {
		t.Fatalf("expected exit code 1, got %d (stderr=%q)", code, stderr.String())
	}
	if !strings.Contains(diff1, "@@") || !strings.Contains(diff1, `\ No newline at end of file`) {
		t.Errorf("bqfmt -d on missing-EOF-newline input emitted invalid hunkless diff:\n%s", diff1)
	}

	// 2. Earlier line changes AND final line also gains an EOF newline.
	stdout.Reset()
	stderr.Reset()
	code2 := run([]string{"-d"}, strings.NewReader("select 1;\n\nSELECT 2;"), &stdout, &stderr)
	diff2 := stdout.String()
	if code2 != 0 {
		t.Fatalf("expected exit code 0, got %d (stderr=%q)", code2, stderr.String())
	}
	if !strings.Contains(diff2, `\ No newline at end of file`) {
		t.Errorf("bqfmt -d silently omitted EOF newline change on final line:\n%s", diff2)
	}
}
