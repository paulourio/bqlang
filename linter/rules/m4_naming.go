package rules

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/paulourio/bqlang/internal/syntax"
)

// m4NamingRuleBindings returns the BQN001-BQN004 opt-in naming governance rules.
//
// All four rules inspect only persistent DDL targets (CREATE TABLE / VIEW /
// MATERIALIZED VIEW / EXTERNAL TABLE / SNAPSHOT TABLE / SCHEMA and ALTER TABLE
// ADD COLUMN); TEMP tables, _SESSION paths, CTEs, and plain queries are never
// checked. Options come from [lint.rules.bqn] merged with [lint.rules.<code>]
// (see loadNamingOptions).
func m4NamingRuleBindings() []RuleBinding {
	return []RuleBinding{
		{
			Code:           "BQN001",
			RequiredTokens: syntax.MaskHasDDL,
			ASTKinds:       namingDDLKinds,
			CheckASTNode:   checkBQN001,
		},
		{
			Code:           "BQN002",
			RequiredTokens: syntax.MaskHasDDL,
			ASTKinds:       namingDDLKinds,
			CheckASTNode:   checkBQN002,
		},
		{
			Code:           "BQN003",
			RequiredTokens: syntax.MaskHasDDL,
			ASTKinds:       namingDDLKinds,
			CheckASTNode:   checkBQN003,
		},
		{
			Code:           "BQN004",
			RequiredTokens: syntax.MaskHasDDL,
			ASTKinds:       namingDDLKinds,
			CheckASTNode:   checkBQN004,
		},
	}
}

// checkBQN001 flags datasets (CREATE SCHEMA names and dataset qualifiers of
// persistent DDL targets) that do not match the layer naming pattern.
func checkBQN001(ctx *ASTContext, nodeIdx uint32) {
	t, ok := persistentDDLTarget(ctx.FlatAST, nodeIdx)
	if !ok || t.dataset.name == "" || t.dataset.templated() {
		return
	}

	opts := loadNamingOptions(ctx.RuleOptions, "BQN001")
	if matchesNameList(t.dataset.name, opts.ignoreDatasets) || opts.datasetPattern.MatchString(t.dataset.name) {
		return
	}

	var msg string
	if opts.customPattern {
		msg = fmt.Sprintf("Dataset %q does not match dataset_pattern %q.", t.dataset.name, opts.datasetPattern.String())
	} else {
		msg = fmt.Sprintf(
			"Dataset %q does not follow <domain>_<subdomain>_<layer> naming; layer must be one of %s.",
			t.dataset.name, strings.Join(opts.layers, ", "),
		)
	}

	ctx.Report(Finding{Span: t.dataset.span, Message: msg})
}

// shardSuffix matches the _YYYYMMDD suffix of date-sharded tables, which is
// stripped before the BQN002 suffix check.
var shardSuffix = regexp.MustCompile(`_[0-9]{8}$`)

// checkBQN002 flags persistent tables and views whose name lacks an approved
// modeling suffix.
func checkBQN002(ctx *ASTContext, nodeIdx uint32) {
	t, ok := persistentDDLTarget(ctx.FlatAST, nodeIdx)
	if !ok || !t.isNamedTable() || t.object.templated() {
		return
	}

	opts := loadNamingOptions(ctx.RuleOptions, "BQN002")
	name := shardSuffix.ReplaceAllString(t.object.name, "")
	if longestSuffix(name, opts.tableSuffixes) != "" {
		return
	}

	ctx.Report(Finding{
		Span: t.object.span,
		Message: fmt.Sprintf(
			"Table %q does not end with an approved suffix (%s).",
			t.object.name, strings.Join(opts.tableSuffixes, ", "),
		),
	})
}

// checkBQN003 flags persistent DDL / CTAS columns that do not end with an ISO
// 11179 class word. STRUCT and ARRAY columns are containers named after the
// entity they hold and are exempt.
func checkBQN003(ctx *ASTContext, nodeIdx uint32) {
	if _, ok := persistentDDLTarget(ctx.FlatAST, nodeIdx); !ok {
		return
	}

	opts := loadNamingOptions(ctx.RuleOptions, "BQN003")
	for _, col := range persistentDDLColumns(ctx.FlatAST, nodeIdx) {
		if skipNamingColumn(col, opts) || col.typ == "STRUCT" || col.typ == "ARRAY" {
			continue
		}

		if longestSuffix(col.name, opts.classWords) != "" {
			continue
		}

		ctx.Report(Finding{
			Span: col.span,
			Message: fmt.Sprintf(
				"Column %q does not end with an ISO 11179 class word (%s).",
				col.name, strings.Join(opts.classWords, ", "),
			),
		})
	}
}

// checkBQN004 flags columns whose class word contradicts their type. The AST
// pass uses declared DDL types and statically evident CTAS expression types;
// with FlatResolved available, a candidate is kept only when the resolved
// output type also contradicts the class word, so resolved findings are a
// subset of AST findings.
func checkBQN004(ctx *ASTContext, nodeIdx uint32) {
	if _, ok := persistentDDLTarget(ctx.FlatAST, nodeIdx); !ok {
		return
	}

	opts := loadNamingOptions(ctx.RuleOptions, "BQN004")
	resolved := resolvedOutputTypes(ctx)

	for _, col := range persistentDDLColumns(ctx.FlatAST, nodeIdx) {
		if skipNamingColumn(col, opts) || col.typ == "" {
			continue
		}

		word, types, ok := classWordTypes(col.name)
		if !ok || slices.Contains(types, col.typ) {
			continue
		}

		typ := col.typ
		if rt, found := resolved[strings.ToLower(col.name)]; found && !col.declared {
			if slices.Contains(types, rt) {
				continue
			}

			typ = rt
		}

		ctx.Report(Finding{
			Span: col.span,
			Message: fmt.Sprintf(
				"Column %q has class word %q, which expects %s, but its type is %s.",
				col.name, word, strings.Join(types, " or "), typ,
			),
		})
	}
}

func skipNamingColumn(col ddlColumn, opts namingOptions) bool {
	return col.name == "" ||
		strings.Contains(col.name, jinjaExprMarker) ||
		matchesNameList(col.name, opts.exemptColumns)
}

// resolvedOutputTypes maps lower-cased statement output column names to their
// resolved type family. Names produced more than once are dropped as
// ambiguous.
func resolvedOutputTypes(ctx *ASTContext) map[string]string {
	fr := ctx.FlatResolved
	if fr == nil || len(fr.OutputColumns) == 0 {
		return nil
	}

	out := make(map[string]string, len(fr.OutputColumns))
	dup := make(map[string]bool)
	for _, oc := range fr.OutputColumns {
		name := strings.ToLower(oc.Name)
		if name == "" || oc.TypeName == "" {
			continue
		}

		if _, seen := out[name]; seen {
			dup[name] = true
		}

		out[name] = normalizeTypeFamily(oc.TypeName)
	}

	for name := range dup {
		delete(out, name)
	}

	return out
}
