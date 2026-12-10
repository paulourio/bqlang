package formatter_test

import (
	"strings"
	"testing"

	"github.com/paulourio/bqlang/formatter"
)

func TestChallenger_FormatterRegressions(t *testing.T) {
	cases := []struct {
		name   string
		in     string
		forbid []string
	}{
		{
			name:   "P1_02_cte_templated_name_in_if",
			in:     "WITH a AS (SELECT 1),\n{% if flag %}\nb_{{ env }} AS (SELECT 2),\n{% endif %}\nc AS (SELECT 3)\nSELECT * FROM a",
			forbid: []string{"AS {% if", "__bqfmt_tmpl_"},
		},
		{
			name:   "P1_02_create_view_with_cte_in_if",
			in:     "CREATE OR REPLACE VIEW v AS\nWITH a AS (SELECT 1),\n{% if flag %}\nb AS (SELECT 2),\n{% endif %}\nc AS (SELECT 3)\nSELECT * FROM a;",
			forbid: []string{"AS {% if", "__bqfmt_tmpl_"},
		},
		{
			name:   "P1_02_line_comment_endif_semi_outside",
			in:     "{% if a %}\nSELECT 1 -- note{% endif %}\n;\nSELECT 2;",
			forbid: []string{"__bqfmt_tmpl_"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p1, err := formatter.Format(tc.in, nil)
			if err != nil {
				t.Fatalf("%s pass 1 failed: %v\ninput:\n%q", tc.name, err, tc.in)
			}

			for _, f := range tc.forbid {
				if strings.Contains(p1, f) {
					t.Errorf("%s: forbidden %q in output:\n%s", tc.name, f, p1)
				}
			}

			p2, err := formatter.Format(p1, nil)
			if err != nil {
				t.Fatalf("%s pass 2 failed: %v\npass1:\n%q", tc.name, err, p1)
			}

			if p1 != p2 {
				t.Errorf("%s not idempotent:\npass1:\n%q\npass2:\n%q", tc.name, p1, p2)
			}
		})
	}
}
