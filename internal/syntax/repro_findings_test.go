package syntax_test

import (
	"testing"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang"
	"github.com/paulourio/bqlang/internal/syntax"
)

func TestRepro_B7_ProjectSQLPrefixCompositeIdentifiers(t *testing.T) {
	if err := bqlang.Init(); err != nil {
		t.Fatalf("bqlang.Init: %v", err)
	}

	cases := []string{
		"SELECT * FROM {{ env }}_events AS e",
		"SELECT {{ prefix }}_col + 1 FROM tbl",
		"SELECT {{ a }}_{{ b }} + 1 FROM tbl",
	}
	for _, src := range cases {
		proj := syntax.ProjectSQL(src, syntax.Scan(src))
		if _, err := googlesql.ParseScript(proj.SQL, bqlang.DefaultParserOptions(), bqlang.DefaultErrorMessageOptions()); err != nil {
			t.Errorf("ProjectSQL(%q) produced unparseable shadow SQL %q:\n%v", src, proj.SQL, err)
		}
	}
}
