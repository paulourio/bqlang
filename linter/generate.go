package linter

// The rule reference docs (docs/rules) and the [lint] JSON Schema
// (docs/schemas) are rendered from Rules() and the bqconfig option schemas.
// TestGeneratedRuleArtifactsCurrent fails when they are stale.
//go:generate go run github.com/paulourio/bqlang/internal/rulegen/cmd/rulegen -root ..
