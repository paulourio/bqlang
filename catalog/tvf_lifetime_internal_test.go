package catalog

import (
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang"
	"github.com/paulourio/bqlang/bqconfig"
)

// TestStubTVFOutlivesGarbageCollection checks that a stub table-valued
// function stays valid in WASM memory for the life of the catalog. The
// go-googlesql finalizer that frees it is attached to the FixedOutputSchemaTVF
// wrapper, so keeping only the embedded TableValuedFunction let a collection
// free the function while the analyzer still referred to it.
func TestStubTVFOutlivesGarbageCollection(t *testing.T) {
	require.NoError(t, bqlang.Init())

	lspOpts := bqconfig.DefaultLSPOptions()
	lspOpts.CacheDir = ""

	store, err := NewStore(lspOpts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	cat, err := NewCatalogForAnalysis(store, nil, nil)
	require.NoError(t, err)

	names := []string{"ML.PREDICT", "ML.EVALUATE", "AI.GENERATE_TEXT", "VECTOR_SEARCH"}
	for range 4 {
		for _, name := range names {
			tvf, findErr := cat.state.findTVF([]string{name})
			require.NoError(t, findErr)

			for range 3 {
				runtime.GC()
				time.Sleep(time.Millisecond)
			}

			// Allocate WASM objects that reuse any memory freed above.
			for range 8 {
				_, _ = cat.state.findTVF([]string{"AI.SEARCH"})
			}

			got, nameErr := tvf.FullName(false)
			require.NoError(t, nameErr)
			require.Equal(t, name, got)
		}
	}
}
