package lsp

import "time"

// SetSemanticRecheckDelayForTest overrides the per-URI semantic recheck
// debounce delay on s so integration tests run deterministically without
// waiting for the production 2-second debounce.
func SetSemanticRecheckDelayForTest(s *Server, d time.Duration) {
	if s != nil {
		s.recheckDelayNs.Store(int64(d))
	}
}
