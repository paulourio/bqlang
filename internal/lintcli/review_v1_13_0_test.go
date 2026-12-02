package lintcli

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/fsbound"
)

func TestReviewMAJ10ReadBoundedFileLimitAndFIFO(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	fdSem := make(chan struct{}, 2)

	// Size cap check.
	bigPath := filepath.Join(dir, "big.sql")
	require.NoError(t, os.WriteFile(bigPath, []byte("SELECT 1234567890;"), 0o600))
	info, err := os.Stat(bigPath)
	require.NoError(t, err)

	_, err = readBoundedFileLimit(WalkEntry{Path: bigPath, Info: info}, fdSem, 8)
	require.ErrorIs(t, err, fsbound.ErrTooLarge)

	// FIFO non-blocking rejection (Unix).
	if runtime.GOOS != "windows" {
		fifoPath := filepath.Join(dir, "pipe.sql")
		require.NoError(t, syscall.Mkfifo(fifoPath, 0o600))
		fifoInfo, statErr := os.Stat(fifoPath)
		require.NoError(t, statErr)

		_, fifoErr := readBoundedFileLimit(WalkEntry{Path: fifoPath, Info: fifoInfo}, fdSem, 1024)
		require.Error(t, fifoErr)
		assert.Contains(t, fifoErr.Error(), "not a regular file")
	}
}

func TestReviewCRIT04CollectPrefetchedRoutines(t *testing.T) {
	t.Parallel()

	store, err := catalog.NewStore(&bqconfig.LSPOptions{
		DefaultProject: "p",
		DefaultDataset: "d",
	})
	require.NoError(t, err)
	defer store.Close()

	procRef := catalog.TableRef{Project: "p", Dataset: "d", Table: "my_proc"}
	store.PutRoutine(&catalog.RoutineMeta{
		Ref:         procRef,
		RoutineType: "PROCEDURE",
	})

	_, _, routines, _ := collectPrefetchedMeta(store, nil, nil, []catalog.TableRef{procRef})
	require.Len(t, routines, 1)
	assert.Equal(t, procRef, routines[0].Ref)
	assert.False(t, hasPendingCatalogRefs(store, nil, nil, []catalog.TableRef{procRef}))
}

func TestReviewMinor12AL05AndShowFixesUnchanged(t *testing.T) {
	t.Parallel()

	al05Opt := sqlfluffRuleOptions["AL05"]["alias_case_check"]
	assert.Contains(t, al05Opt.allowed, "quoted_cs_sensitive")

	var buf bytes.Buffer
	s := &session{opts: Options{ShowFixes: true}}
	outcomes := []fileOutcome{
		{
			changed: false,
			fixSummary: FileFixSummary{
				File:          "unchanged.sql",
				AppliedByRule: map[string]int{"CV02": 1},
			},
		},
		{
			changed: true,
			fixSummary: FileFixSummary{
				File:          "changed.sql",
				AppliedByRule: map[string]int{"CV02": 1},
			},
		},
	}

	require.NoError(t, s.writeAuxSummaries(&buf, outcomes, nil))
	assert.Contains(t, buf.String(), "Fixed 1 issue(s) across 1 file(s)")
}
