//go:build bigquery_verify

package e2e_test

import (
	"context"
	"testing"

	"github.com/paulourio/bqlang/catalog"
)

// bqvCheckListETags verifies against live BigQuery REST v2 that conditional
// If-None-Match requests return HTTP 304 Not Modified for single-page
// datasets.list and tables.list calls using sparse ?fields=... projections.
func bqvCheckListETags(t *testing.T, e *bqvEnv) {
	t.Helper()

	e.mustQuery(t, "CREATE TABLE IF NOT EXISTS "+e.table("etag_probe")+" (id INT64)", bqvRun{})

	rest := catalog.NewRestClient(
		catalog.WithHTTPClient(e.c.http),
		catalog.WithTokenProvider(func(context.Context) (string, error) { return "", nil }),
	)

	t.Run("datasets.list returns 304 Not Modified on matching ETag with fields", func(t *testing.T) {
		page, notModified, err := rest.ListDatasetSummariesWithETag(t.Context(), e.c.project, "")
		if err != nil {
			t.Fatalf("initial datasets.list failed: %v", err)
		}
		if notModified {
			t.Fatalf("initial unconditional datasets.list unexpectedly returned notModified=true")
		}
		if page.ETag == "" {
			t.Skip("datasets.list returned empty ETag (likely multi-page or unreachable region in verify project)")
		}

		_, notModified, err = rest.ListDatasetSummariesWithETag(t.Context(), e.c.project, page.ETag)
		if err != nil {
			t.Fatalf("conditional datasets.list failed: %v", err)
		}
		if !notModified {
			t.Fatalf("expected HTTP 304 Not Modified for unchanged datasets.list with If-None-Match=%q", page.ETag)
		}
	})

	t.Run("tables.list returns 304 Not Modified on matching ETag with fields", func(t *testing.T) {
		page, notModified, err := rest.ListTablesWithETag(t.Context(), e.c.project, e.ds.ID, "")
		if err != nil {
			t.Fatalf("initial tables.list failed: %v", err)
		}
		if notModified {
			t.Fatalf("initial unconditional tables.list unexpectedly returned notModified=true")
		}
		if page.ETag == "" {
			t.Fatalf("expected non-empty ETag on single-page tables.list for %s.%s", e.c.project, e.ds.ID)
		}
		if len(page.Tables) == 0 {
			t.Fatalf("expected at least one table in scratch dataset %s.%s", e.c.project, e.ds.ID)
		}

		_, notModified, err = rest.ListTablesWithETag(t.Context(), e.c.project, e.ds.ID, page.ETag)
		if err != nil {
			t.Fatalf("conditional tables.list failed: %v", err)
		}
		if !notModified {
			t.Fatalf("expected HTTP 304 Not Modified for unchanged tables.list with If-None-Match=%q", page.ETag)
		}
	})
}
