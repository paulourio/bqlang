package rules

import "strings"

type astOptBit uint32

const (
	optBitAL01 astOptBit = 1 << iota
	optBitAL02
	optBitAL03
	optBitAL06
	optBitAM05
	optBitAM06
	optBitAM09
	optBitBQ01
	optBitBQG001
	optBitBQG002
	optBitBQI005
	optBitBQI006
	optBitCV02
	optBitCV04
	optBitRF03
	optBitRF05
	optBitST05
)

type al06DecodedOpts struct {
	minLen int
	maxLen int
}

type rf05DecodedOpts struct {
	ignore     rf02IgnoreFilter
	extraChars string
	allowSpace bool
}

// astDecodedOpts stores non-default decoded per-rule options for an ASTContext
// during one statement. It is lazily allocated only when a statement has
// configured non-empty rule options and is reused across ASTContext.Reset.
type astDecodedOpts struct {
	customMask astOptBit

	al01Style        string
	al02Style        string
	al03AllowScalar  bool
	al06             al06DecodedOpts
	am05Mode         string
	am06Style        string
	am09ReqNoOffset  bool
	bq01Forbid       bool
	bqg001MaxBound   int
	bqg002MaxHops    int
	bqi005MinNesting int
	bqi005MinChain   int
	bqi006MinNodes   int
	cv02IgnoreChain  bool
	cv04Preferred    string
	rf03Policy       string
	rf05             rf05DecodedOpts
	st05Forbid       string
}

func (c *ASTContext) ensureDecodedCustom() *astDecodedOpts {
	if c.decodedCustom == nil {
		c.decodedCustom = &astDecodedOpts{}
	}

	return c.decodedCustom
}

func (c *ASTContext) hasCustomOpt(bit astOptBit) bool {
	return c.decodedCustom != nil && c.decodedCustom.customMask&bit != 0
}

func (c *ASTContext) aliasStyleOption(code string) string {
	var bit astOptBit
	switch code {
	case "AL01":
		bit = optBitAL01
	case "AL02":
		bit = optBitAL02
	default:
		return sfaAliasingStyle(c.RuleOptions(code))
	}

	if c.decodedMask&bit == 0 {
		c.decodedMask |= bit
		if opts := c.RuleOptions(code); len(opts) > 0 {
			d := c.ensureDecodedCustom()
			style := sfaAliasingStyle(opts)
			if bit == optBitAL01 {
				d.al01Style = style
			} else {
				d.al02Style = style
			}

			d.customMask |= bit
		}
	}

	if c.hasCustomOpt(bit) {
		if bit == optBitAL01 {
			return c.decodedCustom.al01Style
		}

		return c.decodedCustom.al02Style
	}

	return "explicit"
}

func (c *ASTContext) al03AllowScalar() bool {
	if c.decodedMask&optBitAL03 == 0 {
		c.decodedMask |= optBitAL03
		if opts := c.RuleOptions("AL03"); len(opts) > 0 {
			if v, ok := opts.Bool("allow_scalar"); ok {
				d := c.ensureDecodedCustom()
				d.al03AllowScalar = v
				d.customMask |= optBitAL03
			}
		}
	}

	if c.hasCustomOpt(optBitAL03) {
		return c.decodedCustom.al03AllowScalar
	}

	return true
}

func (c *ASTContext) al06Options() al06DecodedOpts {
	if c.decodedMask&optBitAL06 == 0 {
		c.decodedMask |= optBitAL06
		if opts := c.RuleOptions("AL06"); len(opts) > 0 {
			var decoded al06DecodedOpts
			if v, ok := opts.Int("min_alias_length"); ok && v > 0 {
				decoded.minLen = v
			}

			if v, ok := opts.Int("max_alias_length"); ok && v > 0 {
				decoded.maxLen = v
			}

			if decoded.minLen > 0 || decoded.maxLen > 0 {
				d := c.ensureDecodedCustom()
				d.al06 = decoded
				d.customMask |= optBitAL06
			}
		}
	}

	if c.hasCustomOpt(optBitAL06) {
		return c.decodedCustom.al06
	}

	return al06DecodedOpts{}
}

func (c *ASTContext) am05Mode() string {
	if c.decodedMask&optBitAM05 == 0 {
		c.decodedMask |= optBitAM05
		if opts := c.RuleOptions("AM05"); len(opts) > 0 {
			if v, ok := opts.String("fully_qualify_join_types"); ok {
				d := c.ensureDecodedCustom()
				d.am05Mode = strings.ToLower(strings.TrimSpace(v))
				d.customMask |= optBitAM05
			}
		}
	}

	if c.hasCustomOpt(optBitAM05) {
		return c.decodedCustom.am05Mode
	}

	return "inner"
}

func (c *ASTContext) am06Style() string {
	if c.decodedMask&optBitAM06 == 0 {
		c.decodedMask |= optBitAM06
		if opts := c.RuleOptions("AM06"); len(opts) > 0 {
			if style, ok := opts.String("group_by_and_order_by_style"); ok && style != "" {
				d := c.ensureDecodedCustom()
				d.am06Style = style
				d.customMask |= optBitAM06
			}
		}
	}

	if c.hasCustomOpt(optBitAM06) {
		return c.decodedCustom.am06Style
	}

	return "consistent"
}

func (c *ASTContext) am09RequireOrderByWithoutOffset() bool {
	if c.decodedMask&optBitAM09 == 0 {
		c.decodedMask |= optBitAM09
		if opts := c.RuleOptions("AM09"); len(opts) > 0 {
			if v, ok := opts.Bool("require_order_by_without_offset"); ok && v {
				d := c.ensureDecodedCustom()
				d.am09ReqNoOffset = true
				d.customMask |= optBitAM09
			}
		}
	}

	if c.hasCustomOpt(optBitAM09) {
		return c.decodedCustom.am09ReqNoOffset
	}

	return false
}

func (c *ASTContext) bq01ForbidWithExpressions() bool {
	if c.decodedMask&optBitBQ01 == 0 {
		c.decodedMask |= optBitBQ01
		if opts := c.RuleOptions("BQ01"); len(opts) > 0 {
			if v, ok := opts.Bool("forbid_with_expressions"); ok {
				d := c.ensureDecodedCustom()
				d.bq01Forbid = v
				d.customMask |= optBitBQ01
			}
		}
	}

	if c.hasCustomOpt(optBitBQ01) {
		return c.decodedCustom.bq01Forbid
	}

	return true
}

func (c *ASTContext) bqg001MaxBound() int {
	if c.decodedMask&optBitBQG001 == 0 {
		c.decodedMask |= optBitBQG001
		if opts := c.RuleOptions("BQG001"); len(opts) > 0 {
			d := c.ensureDecodedCustom()
			d.bqg001MaxBound = loadBQG001MaxBound(opts)
			d.customMask |= optBitBQG001
		}
	}

	if c.hasCustomOpt(optBitBQG001) {
		return c.decodedCustom.bqg001MaxBound
	}

	return defaultMaxQuantifierBound
}

func (c *ASTContext) bqg002MaxUnguardedHops() int {
	if c.decodedMask&optBitBQG002 == 0 {
		c.decodedMask |= optBitBQG002
		if opts := c.RuleOptions("BQG002"); len(opts) > 0 {
			d := c.ensureDecodedCustom()
			d.bqg002MaxHops = loadBQG002MaxUnguardedHops(opts)
			d.customMask |= optBitBQG002
		}
	}

	if c.hasCustomOpt(optBitBQG002) {
		return c.decodedCustom.bqg002MaxHops
	}

	return defaultBQG002MaxUnguardedHops
}

func (c *ASTContext) bqi005Thresholds() (int, int) {
	if c.decodedMask&optBitBQI005 == 0 {
		c.decodedMask |= optBitBQI005
		if opts := c.RuleOptions("BQI005"); len(opts) > 0 {
			minNesting, minChain := bqi005DefaultMinNestingDepth, bqi005DefaultMinChainDepth
			if v, ok := opts.Int("min_nesting_depth"); ok && v >= 1 {
				minNesting = v
			}

			if v, ok := opts.Int("min_chain_depth"); ok && v >= 1 {
				minChain = v
			}

			d := c.ensureDecodedCustom()
			d.bqi005MinNesting = minNesting
			d.bqi005MinChain = minChain
			d.customMask |= optBitBQI005
		}
	}

	if c.hasCustomOpt(optBitBQI005) {
		return c.decodedCustom.bqi005MinNesting, c.decodedCustom.bqi005MinChain
	}

	return bqi005DefaultMinNestingDepth, bqi005DefaultMinChainDepth
}

func (c *ASTContext) bqi006MinNodes() int {
	if c.decodedMask&optBitBQI006 == 0 {
		c.decodedMask |= optBitBQI006
		if opts := c.RuleOptions("BQI006"); len(opts) > 0 {
			if v, ok := opts.Int("min_nodes"); ok && v >= 2 {
				d := c.ensureDecodedCustom()
				d.bqi006MinNodes = v
				d.customMask |= optBitBQI006
			}
		}
	}

	if c.hasCustomOpt(optBitBQI006) {
		return c.decodedCustom.bqi006MinNodes
	}

	return bqi006DefaultMinNodes
}

func (c *ASTContext) cv02IgnoreChained() bool {
	if c.decodedMask&optBitCV02 == 0 {
		c.decodedMask |= optBitCV02
		if opts := c.RuleOptions("CV02"); len(opts) > 0 {
			if v, ok := opts.Bool("ignore_chained_ifnull"); ok {
				d := c.ensureDecodedCustom()
				d.cv02IgnoreChain = v
				d.customMask |= optBitCV02
			}
		}
	}

	if c.hasCustomOpt(optBitCV02) {
		return c.decodedCustom.cv02IgnoreChain
	}

	return true
}

func (c *ASTContext) cv04PreferredStyle() string {
	if c.decodedMask&optBitCV04 == 0 {
		c.decodedMask |= optBitCV04
		if opts := c.RuleOptions("CV04"); len(opts) > 0 {
			d := c.ensureDecodedCustom()
			d.cv04Preferred = resolveCV04PreferredStyle(opts)
			d.customMask |= optBitCV04
		}
	}

	if c.hasCustomOpt(optBitCV04) {
		return c.decodedCustom.cv04Preferred
	}

	return "star"
}

func (c *ASTContext) rf03Policy() string {
	if c.decodedMask&optBitRF03 == 0 {
		c.decodedMask |= optBitRF03
		if opts := c.RuleOptions("RF03"); len(opts) > 0 {
			if v, ok := opts.String("single_table_references"); ok && v != "" {
				d := c.ensureDecodedCustom()
				d.rf03Policy = strings.ToLower(v)
				d.customMask |= optBitRF03
			}
		}
	}

	if c.hasCustomOpt(optBitRF03) {
		return c.decodedCustom.rf03Policy
	}

	return "consistent"
}

func (c *ASTContext) rf05Options() rf05DecodedOpts {
	if c.decodedMask&optBitRF05 == 0 {
		c.decodedMask |= optBitRF05
		if opts := c.RuleOptions("RF05"); len(opts) > 0 {
			ignoreFilter, _ := loadRF02IgnoreFilter(opts)
			allowSpace, _ := opts.Bool("allow_space_in_identifier")
			extraChars, _ := opts.String("additional_allowed_characters")
			d := c.ensureDecodedCustom()
			d.rf05 = rf05DecodedOpts{
				ignore:     ignoreFilter,
				extraChars: extraChars,
				allowSpace: allowSpace,
			}
			d.customMask |= optBitRF05
		}
	}

	if c.hasCustomOpt(optBitRF05) {
		return c.decodedCustom.rf05
	}

	return rf05DecodedOpts{}
}

func (c *ASTContext) st05Forbid() string {
	if c.decodedMask&optBitST05 == 0 {
		c.decodedMask |= optBitST05
		if opts := c.RuleOptions("ST05"); len(opts) > 0 {
			if v, ok := opts.String("forbid_subquery_in"); ok && v != "" {
				d := c.ensureDecodedCustom()
				d.st05Forbid = strings.ToLower(v)
				d.customMask |= optBitST05
			}
		}
	}

	if c.hasCustomOpt(optBitST05) {
		return c.decodedCustom.st05Forbid
	}

	return "both"
}
