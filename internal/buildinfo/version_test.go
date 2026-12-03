package buildinfo

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestFormatVersion(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "bqfmt v1.2.3", FormatVersion("bqfmt", "v1.2.3"))
	assert.Equal(t, "v1.2.3", FormatVersion("", "v1.2.3"))
	assert.Contains(t, FormatVersion("bqlint", "dev"), "bqlint ")
}

func TestRunVersion(t *testing.T) {
	t.Parallel()

	t.Run("prints formatted version", func(t *testing.T) {
		t.Parallel()

		var stdout, stderr bytes.Buffer
		code := RunVersion("bqpls", "v1.15.1", nil, &stdout, &stderr)
		assert.Equal(t, 0, code)
		assert.Equal(t, "bqpls v1.15.1\n", stdout.String())
		assert.Empty(t, stderr.String())
	})

	t.Run("help returns 0", func(t *testing.T) {
		t.Parallel()

		var stdout, stderr bytes.Buffer
		code := RunVersion("bqlint", "v1.15.1", []string{"-h"}, &stdout, &stderr)
		assert.Equal(t, 0, code)
		assert.Empty(t, stdout.String())
		assert.Contains(t, stderr.String(), "usage: bqlint version")
	})

	t.Run("extra arguments return 2", func(t *testing.T) {
		t.Parallel()

		var stdout, stderr bytes.Buffer
		code := RunVersion("bqpls", "v1.15.1", []string{"extra"}, &stdout, &stderr)
		assert.Equal(t, 2, code)
		assert.Empty(t, stdout.String())
		assert.Contains(t, stderr.String(), "bqpls version: unexpected arguments: extra")
	})
}
