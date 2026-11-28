package catalog_test

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
)

func TestStoreSchemaDirsStayBounded(t *testing.T) {
	t.Parallel()

	schema := []byte(`[{"name":"id","type":"INT64"}]`)
	root := t.TempDir()
	for _, rel := range []string{
		"proj1.ds1.kept.json",
		"node_modules/pkg/proj1.ds1.dep.json",
		".git/proj1.ds1.hidden.json",
		"a/b/c/d/e/f/g/h/i/proj1.ds1.deep.json",
	} {
		p := filepath.Join(root, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o750))
		require.NoError(t, os.WriteFile(p, schema, 0o600))
	}

	// Valid JSON over the 8 MiB limit: only the size cap keeps it out.
	big := append(slices.Clone(schema), bytes.Repeat([]byte(" "), 8<<20)...)
	require.NoError(t, os.WriteFile(filepath.Join(root, "proj1.ds1.big.json"), big, 0o600))

	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = ""
	opts.SchemaDirs = []string{root}

	store, err := catalog.NewStore(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	_, ok := store.GetTable(catalog.TableRef{Project: "proj1", Dataset: "ds1", Table: "kept"})
	require.True(t, ok, "control: a schema file at the top of the folder loads")

	var names []string
	for _, meta := range store.ListCachedTables() {
		names = append(names, meta.Ref.Table)
	}

	assert.Equal(t, []string{"kept"}, names, "dependency, hidden, too-deep and oversized files are skipped")
}
