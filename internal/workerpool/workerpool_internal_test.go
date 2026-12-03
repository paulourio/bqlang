package workerpool

import (
	"context"
	"io"
	"os"
	"os/exec"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStartWorkerCmdClosesStdinPipeOnStdoutPipeError(t *testing.T) {
	t.Parallel()

	cmd := exec.CommandContext(context.Background(), os.Args[0])
	// Pre-setting Stdout forces cmd.StdoutPipe() to fail after cmd.StdinPipe()
	// has already created the stdin pipe and assigned its read end to cmd.Stdin.
	cmd.Stdout = io.Discard

	w, err := startWorkerCmd(cmd)
	require.Error(t, err)
	assert.Nil(t, w)

	stdinFile, ok := cmd.Stdin.(*os.File)
	require.True(t, ok, "expected cmd.Stdin to be *os.File from StdinPipe")

	var buf [1]byte
	_, readErr := stdinFile.Read(buf[:])
	require.ErrorIs(t, readErr, os.ErrClosed, "child stdin pipe read end must be closed on StdoutPipe error")
}

func TestStartWorkerCmdClosesPipesOnStartError(t *testing.T) {
	t.Parallel()

	cmd := exec.CommandContext(context.Background(), "/nonexistent-bqlang-workerpool-binary-does-not-exist")

	w, err := startWorkerCmd(cmd)
	require.Error(t, err)
	assert.Nil(t, w)

	if stdinFile, ok := cmd.Stdin.(*os.File); ok {
		var buf [1]byte
		_, readErr := stdinFile.Read(buf[:])
		require.ErrorIs(t, readErr, os.ErrClosed, "child stdin pipe must be closed on Start error")
	}

	if stdoutFile, ok := cmd.Stdout.(*os.File); ok {
		_, writeErr := stdoutFile.Write([]byte("x"))
		require.ErrorIs(t, writeErr, os.ErrClosed, "child stdout pipe must be closed on Start error")
	}
}
