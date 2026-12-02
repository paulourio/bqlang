package linter

import (
	"sync"

	"github.com/paulourio/bqlang/bqconfig"
)

// ruleTable is the per-rule outcome of bqconfig.ResolveRule over the whole
// registry for one precedence input.
type ruleTable struct {
	enabled        RuleSet
	modeGated      RuleSet
	fixable        RuleSet
	sevs           [MaxRules]bqconfig.Severity
	stmtRuleDigest [32]byte
}

// ruleTableKey identifies every input ResolveRule reads. Option objects are
// keyed by pointer: loader-composed configurations by their parsed source
// (bqconfig.LoadedConfig.RuleSourceKey), everything else by the exact objects
// passed in. That is sound because callers replace option objects instead of
// modifying them in place.
type ruleTableKey struct {
	source        any // RuleSourceKey, or nil to key on fileLint and fileLSP
	fileLint      *bqconfig.LintOptions
	fileLintDef   bqconfig.LintDefinedFields
	fileLSP       *bqconfig.LSPOptions
	fileLSPDef    bqconfig.LSPDefinedFields
	baseDir       string
	cli           *bqconfig.LintOverrides
	clientLint    *bqconfig.LintOptions
	clientLintDef bqconfig.LintDefinedFields
	clientLSP     *bqconfig.LSPOptions
	clientLSPDef  bqconfig.LSPDefinedFields
	perFileIgnore string // bqconfig.PerFileIgnoreKey
	resolve       bool
}

// ruleTableCacheMax bounds the cache; past it the cache starts over. A CLI
// run needs one entry per distinct configuration, and an LSP session one per
// configuration and client-settings change.
const ruleTableCacheMax = 256

// ruleTableCache memoizes rule resolution, which otherwise runs for all
// registry rules on every Check and every lint-cache lookup.
type ruleTableCache struct {
	mu sync.Mutex
	m  map[ruleTableKey]*ruleTable
}

func newRuleTableKey(cfg *bqconfig.LoadedConfig, prec bqconfig.PrecedenceInput, resolve bool) ruleTableKey {
	k := ruleTableKey{
		fileLintDef:   prec.FileLintDefined,
		fileLSPDef:    prec.FileLSPDefined,
		baseDir:       prec.BaseDir,
		cli:           prec.CLI,
		clientLint:    prec.ClientLint,
		clientLintDef: prec.ClientLintDefined,
		clientLSP:     prec.ClientLSP,
		clientLSPDef:  prec.ClientLSPDefined,
		perFileIgnore: bqconfig.PerFileIgnoreKey(prec),
		resolve:       resolve,
	}

	if k.source = cfg.RuleSourceKey(); k.source == nil {
		k.fileLint, k.fileLSP = prec.FileLint, prec.FileLSP
	}

	return k
}

func (c *ruleTableCache) get(k ruleTableKey) (*ruleTable, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	t, ok := c.m[k]

	return t, ok
}

func (c *ruleTableCache) put(k ruleTableKey, t *ruleTable) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.m == nil || len(c.m) >= ruleTableCacheMax {
		c.m = make(map[ruleTableKey]*ruleTable)
	}

	c.m[k] = t
}

func (c *ruleTableCache) clear() {
	c.mu.Lock()
	c.m = nil
	c.mu.Unlock()
}
