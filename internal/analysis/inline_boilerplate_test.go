package analysis_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/analysis"
)

func boilerplateTable(name string, cols ...string) *catalog.TableMeta {
	meta := &catalog.TableMeta{
		Ref:  catalog.TableRef{Project: "my-proj", Dataset: "analytics", Table: name},
		Type: catalog.TableTypeTable,
	}
	for _, c := range cols {
		meta.Schema = append(meta.Schema, catalog.ColumnMeta{Name: c, Type: "INT64"})
	}

	return meta
}

func newBoilerplateEngine(t *testing.T) *analysis.Engine {
	t.Helper()

	store, eng := newTestStoreAndEngine(t)
	for _, m := range []*catalog.TableMeta{
		boilerplateTable("orders", "id", "customer_id", "amount", "order", "created_at"),
		boilerplateTable("customers", "customer_id", "name"),
		boilerplateTable("staging_orders", "id", "customer_id", "amount", "order", "created_at", "extra"),
		boilerplateTable("partial_src", "id", "amount"),
		boilerplateTable("regions", "region_id", "label"),
		{
			Ref:    catalog.TableRef{Project: "my-proj", Dataset: "analytics", Table: "places"},
			Type:   catalog.TableTypeTable,
			Schema: []catalog.ColumnMeta{{Name: "region", Type: "STRING"}, {Name: "shape", Type: "GEOGRAPHY"}},
		},
	} {
		store.PutTable(m)
	}

	return eng
}

// TestInlineBoilerplateFromCatalog checks the column lists and join columns
// that the catalog determines, each kind with controls that must get
// nothing. It is not parallel, since it analyzes on the shared WASM
// runtime.
func TestInlineBoilerplateFromCatalog(t *testing.T) {
	eng := newBoilerplateEngine(t)

	const merge = "MERGE orders T USING staging_orders S ON T.id = S.id\nWHEN MATCHED THEN UPDATE SET "
	const mergeInsert = "MERGE INTO orders AS T USING staging_orders AS S ON T.id = S.id\nWHEN NOT MATCHED THEN INSERT "

	cases := []struct {
		name string
		doc  string
		want []string
	}{
		{"INSERT INTO column list", "INSERT INTO orders (|", []string{"id, customer_id, amount, `order`, created_at)"}},
		{"INSERT without INTO", "INSERT orders (|", []string{"id, customer_id, amount, `order`, created_at)"}},
		{"INSERT into a missing table", "INSERT INTO missing_t (|", nil},
		{"INSERT list already started", "INSERT INTO orders (id, |", nil},

		{"USING the one shared column", "SELECT * FROM orders JOIN customers USING (|", []string{"customer_id)"}},
		{"ON the one shared column", "SELECT * FROM orders o\nJOIN customers c ON |", []string{"o.customer_id = c.customer_id"}},
		{"ON with an earlier join", "SELECT * FROM regions r JOIN customers c ON TRUE\nLEFT JOIN orders o ON |", []string{"c.customer_id = o.customer_id"}},
		{"several shared columns", "SELECT * FROM orders JOIN staging_orders USING (|", nil},
		{"shared column on two left tables", "SELECT * FROM orders o, staging_orders s\nJOIN customers c ON |", nil},
		{"no shared column", "SELECT * FROM orders JOIN regions USING (|", nil},
		{"subquery item", "SELECT * FROM (SELECT customer_id FROM orders) o JOIN customers c ON |", nil},
		{"ON already typed", "SELECT * FROM orders o JOIN customers c ON o.id = |", nil},

		{"MERGE UPDATE SET skips the ON key", merge + "|", []string{"customer_id = S.customer_id, amount = S.amount, `order` = S.`order`, created_at = S.created_at"}},
		{"MERGE INSERT", mergeInsert + "|", []string{"(id, customer_id, amount, `order`, created_at) VALUES (S.id, S.customer_id, S.amount, S.`order`, S.created_at)"}},
		{"MERGE INSERT BY TARGET", "MERGE orders T USING staging_orders S ON T.id = S.id\nWHEN NOT MATCHED BY TARGET THEN INSERT |", []string{"(id, customer_id, amount, `order`, created_at) VALUES (S.id, S.customer_id, S.amount, S.`order`, S.created_at)"}},
		{"MERGE UPDATE from a partial source", "MERGE orders T USING partial_src S ON T.id = S.id\nWHEN MATCHED THEN UPDATE SET |", []string{"amount = S.amount"}},
		{"MERGE INSERT from a partial source", "MERGE orders T USING partial_src S ON T.id = S.id\nWHEN NOT MATCHED THEN INSERT |", nil},
		{"MERGE BY SOURCE has no source row", "MERGE orders T USING staging_orders S ON T.id = S.id\nWHEN NOT MATCHED BY SOURCE THEN UPDATE SET |", nil},
		{"MERGE INSERT after MATCHED", "MERGE orders T USING staging_orders S ON T.id = S.id\nWHEN MATCHED THEN INSERT |", nil},

		{"GROUP BY the non-aggregated items", "SELECT customer_id, UPPER(CAST(amount AS STRING)) AS amt, COUNT(*) AS n, SUM(amount) FROM orders GROUP BY |", []string{"customer_id, amt", "ALL"}},
		{"GROUP BY with qualified names", "SELECT o.customer_id, MAX(o.amount) AS top FROM orders AS o WHERE o.id > 0\nGROUP BY |", []string{"o.customer_id", "ALL"}},
		{"GROUP BY in the final query of a WITH", "WITH c AS (SELECT customer_id, COUNT(*) AS k FROM orders GROUP BY customer_id)\nSELECT k, MAX(customer_id) FROM c GROUP BY |", []string{"k", "ALL"}},
		{"an aggregate outside the aggregate category", "SELECT region, ST_UNION_AGG(shape) AS area FROM places GROUP BY |", []string{"region", "ALL"}},
		{"GROUP BY with only aggregates", "SELECT COUNT(*) FROM orders GROUP BY |", nil},
		{"GROUP BY with a star", "SELECT *, COUNT(*) OVER () FROM orders GROUP BY |", nil},
		{"GROUP BY over a missing table", "SELECT x, COUNT(*) FROM missing_t GROUP BY |", nil},
		// Triggers without a trailing space must not fire and glue keywords.
		{"ON without trailing space", "SELECT * FROM orders o\nJOIN customers c ON|", nil},
		{"MERGE UPDATE SET without trailing space", "MERGE orders T USING staging_orders S ON T.id = S.id\nWHEN MATCHED THEN UPDATE SET|", nil},
		{"MERGE INSERT without trailing space", "MERGE INTO orders AS T USING staging_orders AS S ON T.id = S.id\nWHEN NOT MATCHED THEN INSERT|", nil},
	}

	for _, tc := range cases {
		got := inlineAt(t, eng, nil, tc.doc)
		if tc.want == nil {
			assert.Empty(t, got, tc.name)

			continue
		}

		assert.Equal(t, tc.want, got, tc.name)
	}

	// GROUP BY without a trailing space must never trigger groupBySuggestions
	// (uniquePrefixSuggestion may still offer a prefix completion for "BY").
	gotNoSpaceGroupBy := inlineAt(t, eng, nil, "SELECT customer_id, COUNT(*) FROM orders GROUP BY|")
	assert.NotContains(t, gotNoSpaceGroupBy, "customer_id")
	assert.NotContains(t, gotNoSpaceGroupBy, "ALL")
}
