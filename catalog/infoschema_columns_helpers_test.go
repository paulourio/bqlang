package catalog

import (
	"bytes"
	"io"
	"net/http"
	"strings"
)

// isInfoSchemaColumnsRequest reports whether r is a jobs.query POST for a
// regional INFORMATION_SCHEMA.COLUMNS query, leaving r.Body readable.
func isInfoSchemaColumnsRequest(r *http.Request) bool {
	if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/queries") || r.Body == nil {
		return false
	}

	body, err := io.ReadAll(r.Body)
	r.Body = io.NopCloser(bytes.NewReader(body))

	return err == nil && bytes.Contains(body, []byte("INFORMATION_SCHEMA.COLUMNS"))
}

// writeEmptyColumnsResponse answers a COLUMNS query with no rows.
func writeEmptyColumnsResponse(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"jobComplete": true, "rows": []}`))
}
