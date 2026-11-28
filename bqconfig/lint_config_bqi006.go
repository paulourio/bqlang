package bqconfig

import (
	"fmt"

	"github.com/BurntSushi/toml"
)

// schemaBQI006 validates [lint.rules.bqi006] (prefer-with-expression):
// min_nodes is the minimum flat AST node count of a duplicated subexpression
// worth binding once in WITH(); single-node leaves never qualify.
func schemaBQI006() ruleSchema {
	type opts struct {
		MinNodes *int `toml:"min_nodes"`
	}

	validate := func(m RuleOptions) error {
		if v, ok := m.Int("min_nodes"); ok && v < 2 {
			return fmt.Errorf("min_nodes=%d: %w", v, ErrInvalidLintOption)
		}

		return nil
	}

	return ruleSchema{
		decode: func(md toml.MetaData, _ string, prim toml.Primitive) (RuleOptions, error) {
			var t opts
			if err := md.PrimitiveDecode(prim, &t); err != nil {
				return nil, err
			}

			out := make(RuleOptions)
			setPtrInt(out, "min_nodes", t.MinNodes)

			return out, validate(out)
		},
		validateMap: validate,
	}
}
