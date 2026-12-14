package lintcli

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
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

func TestExternalColumnSourcesInOneSession(t *testing.T) {
	t.Parallel()

	s := &session{stores: make(map[string]*catalog.Store)}
	t.Cleanup(s.closeStores)

	const source = "synthetic-project.demo_catalog_dim.columns_dim"
	ref := catalog.TableRef{Project: "synthetic-project", Dataset: "demo_catalog_dim", Table: "example_dim"}
	for _, tc := range []struct{ id, partition, field string }{
		{source, "first_dt", "first_val"},
		{source, "second_dt", "second_val"},
		{"synthetic-project.demo_catalog_dim.other_dim", "second_dt", "third_val"},
		{"", "", "local_val"},
	} {
		cfg := bqconfig.DefaultLoadedConfig()
		cfg.LSP.CacheDir = ""
		cfg.LSP.BigQueryAPIEnabled = false
		cfg.LSP.ExternalInfoSchemaColumnsID = tc.id
		cfg.LSP.ExternalInfoSchemaColumnsPartition = tc.partition
		store, _, err := s.resolveStoreForConfig(cfg, bqconfig.ResolveModeTrue)
		require.NoError(t, err)
		_, ok := store.GetTable(ref)
		require.False(t, ok, "a different source leaked its cached schema into %s", tc.field)

		meta := &catalog.TableMeta{
			Ref: ref, Type: catalog.TableTypeTable,
			Schema: []catalog.ColumnMeta{{Name: tc.field, Type: "INT64", Mode: catalog.ModeNullable}},
		}
		meta.Normalize(ref)
		store.PutTable(meta)

		reused, _, err := s.resolveStoreForConfig(cfg, bqconfig.ResolveModeTrue)
		require.NoError(t, err)
		cached, ok := reused.GetTable(ref)
		require.True(t, ok)
		require.Len(t, cached.Schema, 1)
		require.Equal(t, tc.field, cached.Schema[0].Name)
	}
}

func TestCLIReportsSchemaRootLimit(t *testing.T) {
	s := &session{stores: make(map[string]*catalog.Store)}
	t.Cleanup(s.closeStores)
	opts := bqconfig.DefaultLSPOptions()
	opts.CacheDir = ""
	opts.BigQueryAPIEnabled = false
	base := t.TempDir()
	for i := range 64 {
		opts.SchemaDirs = append(opts.SchemaDirs, filepath.Join(base, fmt.Sprintf("schema%d", i)))
	}
	_, err := s.getOrCreateStore(opts)
	require.NoError(t, err)
	opts.SchemaDirs = append(opts.SchemaDirs, filepath.Join(base, "overflow"))
	_, err = s.getOrCreateStore(opts)
	require.ErrorContains(t, err, "overflow")
	require.ErrorContains(t, err, "schema directory limit")
}

func TestCLIReportsSchemaFileAndWalkLimits(t *testing.T) {
	const schema = `[{"name":"item_id","type":"INT64"}]`
	for _, tc := range []struct {
		depth, size int
		limit       string
	}{
		{8, 8 << 20, ""},
		{8, (8 << 20) + 1, "max_file_bytes=8388608"},
		{9, len(schema), "max_depth=8"},
	} {
		base := t.TempDir()
		root := filepath.Join(base, "schemas")
		path := filepath.Join(root, strings.Repeat("nested/", tc.depth), "proj.ds.sample_fact.json")
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
		require.NoError(t, os.WriteFile(path, []byte(schema+strings.Repeat(" ", tc.size-len(schema))), 0o600))
		query := filepath.Join(base, "query.sql")
		require.NoError(t, os.WriteFile(query, []byte("SELECT item_id FROM proj.ds.sample_fact;\n"), 0o600))
		var out, stderr bytes.Buffer
		code := Run(t.Context(), ProfileStandalone, "test", []string{"--no-cache", "--resolve", "--bigquery-api=false", "--select", "BQL004", "--schema-dir", root, query}, strings.NewReader(""), &out, &stderr)
		if tc.limit == "" {
			require.Zero(t, code, "%s %s", out.String(), stderr.String())
			continue
		}
		require.NotZero(t, code)
		require.Contains(t, stderr.String(), tc.limit)
		require.Contains(t, stderr.String(), root)
	}
}
