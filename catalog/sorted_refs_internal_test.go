package catalog

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
)

func refsByFullName(refs ...TableRef) map[string]TableRef {
	m := make(map[string]TableRef, len(refs))
	for _, ref := range refs {
		m[ref.FullName()] = ref
	}

	return m
}

func TestSortedRefsFromMapOrdersByFullName(t *testing.T) {
	t.Parallel()

	refs := []TableRef{
		{Project: "p", Dataset: "d", Table: "b"},
		{Project: "p", Dataset: "d", Table: "B"},
		{Project: "p", Dataset: "d", Table: "a"},
		{Project: "p", Dataset: "c", Table: "z"},
		{Dataset: "d", Table: "x"},
		{Project: "p-2", Dataset: "d", Table: "a"},
	}

	got := sortedRefsFromMap(refsByFullName(refs...))
	names := make([]string, 0, len(got))
	for _, ref := range got {
		names = append(names, ref.FullName())
	}

	assert.Equal(t, []string{"d.x", "p-2.d.a", "p.c.z", "p.d.B", "p.d.a", "p.d.b"}, names)
	assert.Empty(t, sortedRefsFromMap(nil))
}

// TestSortedRefsFromMapAllocations runs serially: AllocsPerRun forbids
// parallel tests.
func TestSortedRefsFromMapAllocations(t *testing.T) {
	refs := make([]TableRef, 50)
	for i := range refs {
		refs[i] = TableRef{Project: "proj", Dataset: "ds", Table: fmt.Sprintf("table_%02d", (i*37)%50)}
	}
	m := refsByFullName(refs...)

	allocs := testing.AllocsPerRun(20, func() { _ = sortedRefsFromMap(m) })
	assert.LessOrEqual(t, allocs, 2.0)
}
