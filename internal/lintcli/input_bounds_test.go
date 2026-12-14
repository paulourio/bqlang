package lintcli

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/internal/fsbound"
)

func TestBoundedStdin(t *testing.T) {
	t.Parallel()
	const sql = "SELECT 1"
	raw, err := readBoundedStdin(strings.NewReader(sql), int64(len(sql)))
	require.NoError(t, err)
	require.Equal(t, sql, string(raw))

	r := strings.NewReader(sql + ";more")
	raw, err = readBoundedStdin(r, int64(len(sql)))
	require.ErrorIs(t, err, fsbound.ErrTooLarge)
	require.ErrorContains(t, err, "8-byte limit")
	require.Empty(t, raw)
	require.Equal(t, len("more"), r.Len())
}
