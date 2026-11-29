//go:build bigquery_verify

package e2e_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/sqlir"
	"github.com/paulourio/bqlang/internal/wasm"
	"github.com/paulourio/bqlang/linter"
)

// The ML.PREDICT checks train tiny models on literal rows, so no table is
// read, and compare the columns BigQuery's dry run gives for
// SELECT * FROM ML.PREDICT(...) with the columns bqlang's analyzer gives
// for the same query once its store has fetched the model with models.get
// (catalog/model_fetch.go and catalog/predict.go).
const bqvTrainingRows = `SELECT x, y, x * 2.0 + y AS num_label,
       IF(x > 5, 'yes', 'no') AS str_label,
       CASE WHEN x < 4 THEN 'a' WHEN x < 7 THEN 'b' ELSE 'c' END AS class_label,
       IF(x > 5, 1, 0) AS int_label
  FROM UNNEST(GENERATE_ARRAY(1, 10)) AS x, UNNEST([1.0, 2.0, 3.0]) AS y`

var bqvModels = []struct{ name, options, columns string }{
	{"linreg", "model_type = 'LINEAR_REG', input_label_cols = ['num_label']", "x, y, num_label"},
	{"logreg_binary", "model_type = 'LOGISTIC_REG', input_label_cols = ['str_label']", "x, y, str_label"},
	{"logreg_multi", "model_type = 'LOGISTIC_REG', input_label_cols = ['class_label']", "x, y, class_label"},
	{"logreg_int", "model_type = 'LOGISTIC_REG', input_label_cols = ['int_label']", "x, y, int_label"},
	{"kmeans", "model_type = 'KMEANS', num_clusters = 2", "x, y"},
}

// bqvTypeName maps legacy schema type names to GoogleSQL ones.
var bqvTypeName = map[string]string{
	"INTEGER": "INT64", "FLOAT": "FLOAT64", "BOOLEAN": "BOOL", "RECORD": "STRUCT",
}

// bqvCanonType spells a schema field's type as GoogleSQL does.
func bqvCanonType(typ, mode string, fields []string) string {
	t := strings.ToUpper(typ)
	if n, ok := bqvTypeName[t]; ok {
		t = n
	}

	if t == "STRUCT" && !strings.Contains(t, "<") {
		t = "STRUCT<" + strings.Join(fields, ", ") + ">"
	}

	if strings.EqualFold(mode, "REPEATED") && !strings.HasPrefix(t, "ARRAY<") {
		t = "ARRAY<" + t + ">"
	}

	return t
}

func bqvCanonField(f bqvField) string {
	var sub []string
	for _, c := range f.Fields {
		sub = append(sub, bqvCanonField(c))
	}

	return f.Name + " " + bqvCanonType(f.Type, f.Mode, sub)
}

func bqvCanonColumn(c catalog.ColumnMeta) string {
	var sub []string
	for _, f := range c.Fields {
		sub = append(sub, bqvCanonColumn(f))
	}

	return c.Name + " " + bqvCanonType(c.Type, string(c.Mode), sub)
}

func bqvCheckMLPredict(t *testing.T, e *bqvEnv) {
	t.Helper()

	for _, m := range bqvModels {
		e.mustQuery(t, fmt.Sprintf("CREATE MODEL %s OPTIONS (%s) AS SELECT %s FROM (%s)", e.table(m.name), m.options, m.columns, bqvTrainingRows),
			bqvRun{Cap: 100 * mib})
	}

	lsp := bqconfig.DefaultLSPOptions()
	lsp.CacheDir = ""
	lsp.BigQueryAPIEnabled = true
	lsp.DefaultProject = e.c.project

	store, err := catalog.NewStore(lsp)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	lang := catalog.DefaultLSPLanguageOptions()

	opts, err := googlesql.NewAnalyzerOptions(lang)
	if err != nil {
		t.Fatal(err)
	}

	for _, m := range bqvModels {
		t.Run("ML.PREDICT columns: "+m.name, func(t *testing.T) {
			sql := fmt.Sprintf("SELECT * FROM ML.PREDICT(MODEL %s, (SELECT 3 AS x, 2.0 AS y, 'extra' AS passthrough))", e.table(m.name)) //nolint:unqueryvet // the check compares ML.PREDICT's whole output

			dry := e.run(t, sql, bqvRun{Dry: true})
			if dry.Err != "" {
				t.Fatalf("dry run: %s", dry.Err)
			}

			var want []string
			for _, f := range dry.Schema {
				want = append(want, bqvCanonField(f))
			}

			ref := catalog.TableRef{Project: e.c.project, Dataset: e.ds.ID, Table: m.name}
			if _, ok := store.WaitForModel(t.Context(), ref, time.Minute); !ok {
				t.Fatalf("the store did not fetch model %s", ref.FullName())
			}

			cols := bqvAnalyzedColumns(t, store, lang, opts, sql)

			var got []string
			for _, c := range cols {
				got = append(got, bqvCanonColumn(c))
			}

			if strings.Join(got, "\n") != strings.Join(want, "\n") {
				t.Errorf("bqlang's columns differ from BigQuery's\n got: %s\nwant: %s", strings.Join(got, "; "), strings.Join(want, "; "))
			}
		})
	}
}

// bqvAnalyzedColumns returns the output columns bqlang's analyzer gives sql,
// typing its table-valued function calls the way the engine and the linter
// do before they analyze a statement (internal/analysis/engine.go,
// analyzeSQLStatementWASM).
func bqvAnalyzedColumns(t *testing.T, store *catalog.Store, lang *googlesql.LanguageOptions, opts *googlesql.AnalyzerOptions, sql string) []catalog.ColumnMeta {
	t.Helper()

	l, err := linter.New(linter.WithResolve(bqconfig.ResolveModeTrue), linter.WithStore(store))
	if err != nil {
		t.Fatal(err)
	}

	in, err := l.ParseInput(t.Context(), sql, linter.CheckOptions{Filename: "predict.sql"})
	if err != nil {
		t.Fatal(err)
	}

	if len(in.Prepared.Statements) != 1 || in.Prepared.Statements[0].FlatAST == nil {
		t.Fatalf("want one parsed statement, got %d", len(in.Prepared.Statements))
	}

	flat := in.Prepared.Statements[0].FlatAST

	cat, err := catalog.NewCatalogForAnalysis(store, lang, nil)
	if err != nil {
		t.Fatal(err)
	}

	var cols []catalog.ColumnMeta

	wasm.WithLock(func() {
		queryArgs := sqlir.AnalyzeTVFQueryArgs(flat, func(q string) ([]catalog.ColumnMeta, bool) {
			return cat.QueryColumns(q, opts, cat.TypeFactory())
		})
		cat.SetTVFOutputs(sqlir.TVFOutputs(flat, cat.TableColumns, queryArgs, func(call sqlir.TVFCall) ([]catalog.ColumnMeta, bool) {
			return cat.TVFCallOutput(call.Path, call.Model, call.Input, opts)
		}))

		var ok bool
		if cols, ok = cat.QueryColumns(sql, opts, cat.TypeFactory()); !ok {
			cols = nil
		}

		cat.SetTVFOutputs(nil)
	})

	if cols == nil {
		t.Fatalf("bqlang does not analyze %s", sql)
	}

	return cols
}
