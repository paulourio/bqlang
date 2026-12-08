//go:build bigquery_verify

package e2e_test

import "testing"

// TestBigQueryVerify reruns every engine check behind bqlint's rule pages
// and the catalog's ML.PREDICT typing against a real project. The checks run
// one after another in a single scratch dataset, which is deleted at the end.
func TestBigQueryVerify(t *testing.T) {
	e := newBQVEnv(t)

	t.Run("literals", func(t *testing.T) { bqvCheckLiterals(t, e) })
	t.Run("tables", func(t *testing.T) { bqvCheckTables(t, e) })
	t.Run("partitions", func(t *testing.T) { bqvCheckPartitionFilters(t, e) })
	t.Run("unnest_partitions", func(t *testing.T) { bqvCheckUnnestPartitionPruning(t, e) })
	t.Run("ml", func(t *testing.T) { bqvCheckMLPredict(t, e) })
	t.Run("claims", func(t *testing.T) { bqvCheckClaims(t, e) })
	t.Run("list_etag", func(t *testing.T) { bqvCheckListETags(t, e) })
}
