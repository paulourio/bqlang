package formatter

import (
	"path/filepath"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/goccy/go-googlesql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang"
	"github.com/paulourio/bqlang/internal/benchdata"
)

// TestNodeByteRangeFromStringMatchesFields checks, for every node of every
// formatter fixture and benchmark input, that the single-call location
// string gives the same byte range as the five per-field parser calls, and
// that the Go type test for ASTLocation agrees with the parser's node kind.
func TestNodeByteRangeFromStringMatchesFields(t *testing.T) {
	t.Parallel()

	inputs := fixtureInputs(t)

	opts := bqlang.DefaultParserOptions()
	parsed, nodes, fallbacks, locations := 0, 0, 0, 0

	for _, in := range inputs {
		out, err := googlesql.ParseScript(in, opts, bqlang.DefaultErrorMessageOptions())
		if err != nil {
			continue // Jinja templates parse only after the formatter's preprocessing.
		}

		root, err := out.Script()
		if err != nil || !nodeDefined(root) {
			continue
		}

		parsed++

		_ = (*treeCache)(nil).walk(root, func(n googlesql.ASTNode) error {
			nodes++
			if isLocationNode(n) {
				locations++
			}

			ws, we := nodeByteRangeByFields(n)

			gs, ge, ok := nodeByteRangeFromString(n)
			if !ok {
				fallbacks++

				return nil
			}

			assert.Equal(t, [2]int{ws, we}, [2]int{gs, ge}, "node kind %v", wasmKind(n))
			assert.Equal(t, wasmKind(n) == googlesql.ASTNodeKindAstLocation, isLocationNode(n), "node kind %v", wasmKind(n))

			return nil
		})
	}

	t.Logf("inputs=%d parsed=%d nodes=%d locations=%d fallbacks=%d", len(inputs), parsed, nodes, locations, fallbacks)
	require.Greater(t, parsed, 500)
	require.Greater(t, nodes, 50000)
	require.Positive(t, locations, "no ASTLocation node exercised the type test")
	assert.Zero(t, fallbacks, "every node should have a parsable location string")
}

// fixtureInputs returns the input of every formatter fixture and benchmark
// case.
func fixtureInputs(t *testing.T) []string {
	t.Helper()
	require.NoError(t, bqlang.Init())

	var inputs []string

	files, err := filepath.Glob(filepath.Join("testdata", "*.toml"))
	require.NoError(t, err)

	for _, p := range files {
		var td struct {
			Cases []struct {
				Input string `toml:"input"`
			} `toml:"cases"`
		}

		_, err := toml.DecodeFile(p, &td)
		require.NoError(t, err, p)

		for _, c := range td.Cases {
			inputs = append(inputs, c.Input)
		}
	}

	for _, c := range benchdata.Cases() {
		inputs = append(inputs, c.SQL)
	}

	return inputs
}
