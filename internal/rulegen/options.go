package rulegen

import "github.com/paulourio/bqlang/bqconfig"

// OptionType is the TOML value type of one [lint.rules.<rule>] option.
type OptionType = bqconfig.RuleOptionType

// Option value types accepted by bqconfig rule option decoders.
const (
	OptionBool        OptionType = bqconfig.RuleOptionBool
	OptionInt         OptionType = bqconfig.RuleOptionInt
	OptionString      OptionType = bqconfig.RuleOptionString
	OptionStringArray OptionType = bqconfig.RuleOptionStringArray
)

// Option describes one key of a [lint.rules.<rule>] table as bqconfig decodes
// and validates it.
type Option = bqconfig.RuleOptionSpec

// OptionCatalog maps an upper-case rule code (or the "BQN" family key) to the
// options its [lint.rules.<key>] table accepts, in declaration order. A code
// mapped to an empty slice accepts an empty table only.
type OptionCatalog map[string][]Option

// LoadOptionCatalog returns the declarative per-rule option schemas directly
// from bqconfig without parsing Go source files.
func LoadOptionCatalog() OptionCatalog {
	return OptionCatalog(bqconfig.RuleOptionCatalog())
}
