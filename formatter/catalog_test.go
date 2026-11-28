package formatter_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/paulourio/bqlang/formatter"
	"github.com/paulourio/bqlang/internal/funcdocs"
)

// notFunctionCalls are documented entries that are syntax rather than
// function calls, so the formatter never cases them as function names.
var notFunctionCalls = map[string]bool{"CASE": true}

// TestCatalogCoversDocumentedFunctions keeps the formatter's built-in
// function catalog in step with the function reference. A documented
// function missing from the catalog is treated as a user function: bqfmt
// leaves its case alone and completion cannot case it either.
func TestCatalogCoversDocumentedFunctions(t *testing.T) {
	t.Parallel()

	for _, doc := range funcdocs.All() {
		if notFunctionCalls[doc.Name] {
			continue
		}

		assert.True(t, formatter.IsBuiltinFunction(doc.Name), "%s is documented but not in the formatter catalog", doc.Name)
	}
}

func TestFormatFunctionCasesSafePrefix(t *testing.T) {
	t.Parallel()

	lower := formatter.DefaultPrintOptions()
	lower.BuiltinFunctionNameStyle = formatter.LowerCase
	upper := formatter.DefaultPrintOptions()

	cases := []struct {
		in, lower, upper string
	}{
		{"SAFE.ABS", "safe.abs", "SAFE.ABS"},
		{"safe.net.format_ip", "safe.net.format_ip", "SAFE.NET.FORMAT_IP"},
		{"Safe.Date_Bucket", "safe.date_bucket", "SAFE.DATE_BUCKET"},
		{"AI.Score", "ai.score", "AI.SCORE"},
	}

	for _, c := range cases {
		assert.Equal(t, c.lower, formatter.FormatFunction(c.in, lower), c.in)
		assert.Equal(t, c.upper, formatter.FormatFunction(c.in, upper), c.in)
	}
}
