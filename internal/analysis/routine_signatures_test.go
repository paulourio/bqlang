package analysis_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/analysis"
)

// TestStoredProcedureSignatureDiagnostics verifies that the analysis engine
// fetches stored procedure signatures via routines.get, re-analyzes when the
// fetch completes, and reports missing procedures, wrong argument counts, and
// wrong argument types while accepting valid calls.
func TestStoredProcedureSignatureDiagnostics(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/projects/p1/datasets/d1/routines/update_score":
			_, _ = w.Write([]byte(`{
				"routineType": "PROCEDURE",
				"arguments": [
					{"name": "user_id", "argumentKind": "FIXED_TYPE", "mode": "IN", "dataType": {"typeKind": "INT64"}},
					{"name": "score", "argumentKind": "FIXED_TYPE", "mode": "IN", "dataType": {"typeKind": "FLOAT64"}}
				]
			}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	rest := catalog.NewRestClient(
		catalog.WithBaseURL(srv.URL),
		catalog.WithTokenProvider(func(_ context.Context) (string, error) { return "tok", nil }),
	)

	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "p1"
	opts.DefaultDataset = "d1"
	opts.BigQueryAPIEnabled = true
	opts.CacheDir = ""

	store, err := catalog.NewStore(opts, catalog.WithRestClient(rest))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	eng, err := analysis.NewEngine(store, opts)
	require.NoError(t, err)

	unsub := store.Subscribe(func(ref catalog.TableRef) {
		eng.InvalidateCatalog(ref)
	})
	t.Cleanup(unsub)

	cases := []struct {
		name    string
		sql     string
		waitRef catalog.TableRef
		wantMsg string
	}{
		{
			name:    "valid call produces no semantic error",
			sql:     "CALL d1.update_score(1, 0.5);\n",
			waitRef: catalog.TableRef{Project: "p1", Dataset: "d1", Table: "update_score"},
		},
		{
			name:    "missing procedure reported",
			sql:     "CALL d1.no_such_proc(1);\n",
			waitRef: catalog.TableRef{Project: "p1", Dataset: "d1", Table: "no_such_proc"},
			wantMsg: "procedure not found",
		},
		{
			name:    "wrong argument count reported",
			sql:     "CALL d1.update_score(1);\n",
			waitRef: catalog.TableRef{Project: "p1", Dataset: "d1", Table: "update_score"},
			wantMsg: "No matching signature for procedure",
		},
		{
			name:    "wrong argument type reported",
			sql:     "CALL d1.update_score('bad', 0.5);\n",
			waitRef: catalog.TableRef{Project: "p1", Dataset: "d1", Table: "update_score"},
			wantMsg: "No matching signature for procedure",
		},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			uri := "file:///proc_" + string(rune('a'+i)) + ".sql"
			require.NoError(t, eng.OpenDocument(uri, tc.sql, 1, nil))

			_, _ = store.WaitForRoutine(t.Context(), tc.waitRef, 5*time.Second)

			require.Eventually(t, func() bool {
				diags, diagErr := eng.Diagnostics(t.Context(), uri)
				if diagErr != nil {
					return false
				}

				if tc.wantMsg == "" {
					for _, d := range diags {
						if d.Code == "semantic" {
							return false
						}
					}

					return true
				}

				for _, d := range diags {
					if d.Code == "semantic" && strings.Contains(d.Message, tc.wantMsg) {
						return true
					}
				}

				return false
			}, 5*time.Second, 20*time.Millisecond, "expected semantic diagnostic %q for %s", tc.wantMsg, tc.sql)
		})
	}
}
