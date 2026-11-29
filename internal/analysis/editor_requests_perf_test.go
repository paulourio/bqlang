package analysis

import (
	"fmt"
	"testing"
)

// BenchmarkEditorRequests measures, one at a time, the read-only requests an
// editor sends on an unchanged document, at two document sizes, so a request
// whose cost grows faster than the document shows in the ratio between them.
// The cursor sits after col_<n/2> in perfDocument(n).
func BenchmarkEditorRequests(b *testing.B) {
	for _, n := range []int{100, 3000} {
		eng, uri, pos := newInlinePerfEngine(b, n, false)
		ctx := b.Context()

		requests := []struct {
			name string
			run  func() error
		}{
			{"complete", func() error { _, err := eng.Complete(ctx, uri, pos); return err }},
			{"hover", func() error { _, err := eng.Hover(ctx, uri, pos); return err }},
			{"signature_help", func() error { _, err := eng.SignatureHelp(ctx, uri, pos, true); return err }},
			{"semantic_tokens", func() error { _, err := eng.SemanticTokensFull(ctx, uri); return err }},
			{"document_symbols", func() error { _, err := eng.DocumentSymbols(ctx, uri); return err }},
			{"code_lenses", func() error { _, err := eng.CodeLenses(ctx, uri); return err }},
			{"statements", func() error { _, err := eng.Statements(ctx, uri); return err }},
		}

		for _, req := range requests {
			b.Run(fmt.Sprintf("%s/stmts=%d", req.name, n), func(b *testing.B) {
				b.ReportAllocs()

				for b.Loop() {
					if err := req.run(); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}
