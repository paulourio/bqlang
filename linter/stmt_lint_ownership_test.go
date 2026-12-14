package linter

import (
	"strings"
	"testing"
	"unsafe"

	"github.com/paulourio/bqlang/linter/rules"
)

func TestStmtLintCacheOwnsEditText(t *testing.T) {
	t.Parallel()

	src := "SELECT n" + strings.Repeat(" ", 1<<20)
	edits := []rules.EditSpec{{NewText: src[7:8]}}
	findings := []rules.Finding{{Fixes: []rules.FixSpec{{Edits: edits}}}}
	var cache stmtLintCache
	var key stmtLintCacheKey
	cache.put(key, nil, findings)
	got, ok := cache.get(key, nil)
	if !ok {
		t.Fatal("small edit missing from cache")
	}
	text := got[0].Fixes[0].Edits[0].NewText
	if text != "n" || unsafe.StringData(text) == unsafe.StringData(src[7:]) {
		t.Fatal("cached edit must own a copy of the replacement")
	}
}
