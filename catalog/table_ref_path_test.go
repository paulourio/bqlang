package catalog_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/paulourio/bqlang/catalog"
)

// TestTableRefFromPathSplitsBacktickedNames checks that a backticked name,
// which the parser keeps as one identifier with dots in it, resolves like
// the same name written in parts.
func TestTableRefFromPathSplitsBacktickedNames(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		path []string
		want catalog.TableRef
	}{
		{[]string{"p.d.m"}, catalog.TableRef{Project: "p", Dataset: "d", Table: "m"}},
		{[]string{"d.m"}, catalog.TableRef{Project: "def", Dataset: "d", Table: "m"}},
		{[]string{"example.com:proj.d.t"}, catalog.TableRef{Project: "example.com:proj", Dataset: "d", Table: "t"}},
		{[]string{"m"}, catalog.TableRef{Project: "def", Dataset: "ds", Table: "m"}},
		// Control: a path already in parts.
		{[]string{"p", "d", "m"}, catalog.TableRef{Project: "p", Dataset: "d", Table: "m"}},
	} {
		assert.Equal(t, tc.want, catalog.TableRefFromPath(tc.path, "def", "ds"), "%q", tc.path)
	}
}
