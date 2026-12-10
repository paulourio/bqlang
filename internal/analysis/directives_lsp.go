package analysis

import (
	"fmt"
	"strings"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/formatter"
	"github.com/paulourio/bqlang/internal/syntax"
	"github.com/paulourio/bqlang/linter"
)

type directiveVerbDoc struct {
	label      string
	insertText string
	detail     string
	doc        string
}

var directiveVerbs = []directiveVerbDoc{
	{
		label:      "format skip",
		insertText: "format skip",
		detail:     "Format control",
		doc:        "Skip formatting for the entire file (in header/footer) or for the immediately following statement.",
	},
	{
		label:      "format off",
		insertText: "format off",
		detail:     "Format control",
		doc:        "Disable formatting for subsequent top-level statements until a matching `bqlang: format on` directive.",
	},
	{
		label:      "format on",
		insertText: "format on",
		detail:     "Format control",
		doc:        "Re-enable formatting after a preceding `bqlang: format off` directive.",
	},
	{
		label:      "lint skip",
		insertText: "lint skip",
		detail:     "Lint suppression",
		doc:        "Skip all lint rules for the entire file (syntax and semantic compiler diagnostics still run).",
	},
	{
		label:      "lint ignore=",
		insertText: "lint ignore=",
		detail:     "Lint suppression",
		doc:        "Ignore one or more rule codes, slugs, prefixes, or `@` rule sets for the entire file.",
	},
	{
		label:      "lint disable=",
		insertText: "lint disable=",
		detail:     "Lint suppression",
		doc:        "Disable the listed lint rules from this line until a matching `bqlang: lint enable=` directive.",
	},
	{
		label:      "lint enable=",
		insertText: "lint enable=",
		detail:     "Lint suppression",
		doc:        "Re-enable lint rules previously disabled by `bqlang: lint disable=`.",
	},
	{
		label:      "lint ignore-next-line",
		insertText: "lint ignore-next-line ",
		detail:     "Lint suppression",
		doc:        "Suppress the listed lint rules (or all rules when omitted) on the next line or statement.",
	},
}

// applySnapshotDirectives computes the DirectiveOverlay for snap when the
// document contains a `bqlang:` marker and applies file-level PrintOptions and
// cost LSPOptions overrides onto snap.
func applySnapshotDirectives(snap *DocumentSnapshot) {
	if snap == nil || !snap.TriggerMask.Has(syntax.MaskHasDirective) {
		return
	}

	base := snap.LoadedConfig
	if base == nil {
		base = bqconfig.DefaultLoadedConfig()
		if snap.PrintOptions != nil {
			base.PrintOptions = snap.PrintOptions.Clone()
		}
	}

	var stmtSpans []syntax.StatementSpan
	if snap.Statements != nil {
		stmtSpans = make([]syntax.StatementSpan, 0, len(snap.Statements))
		for _, st := range snap.Statements {
			if st == nil {
				continue
			}
			stmtSpans = append(stmtSpans, syntax.StatementSpan{
				Start:        st.OrigSpan.Start,
				End:          st.OrigSpan.End,
				HasSemicolon: st.HasSemicolon,
			})
		}
	}

	ov := base.ResolveDirectivesWithTokens(snap.Text, snap.Tokens, snap.TriggerMask, snap.LineIndex, stmtSpans)
	if ov == nil {
		return
	}

	snap.DirectiveOverlay = ov
	if ov.File != nil && ov.File != base {
		if ov.File.PrintOptions != nil {
			snap.PrintOptions = ov.File.PrintOptions
		}

		snap.Options = overlayCostLSPOptions(snap.Options, ov.File.LSP, ov.File.LSPDefined)
	}
}

func hasAnyCostOverride(def bqconfig.LSPDefinedFields) bool {
	return def.CostWarningThresholdBytes || def.CostWarningThresholdUSD ||
		def.CostDiagnosticSeverity || def.CostPricePerTiBUSD || def.CostCurrencySymbol
}

func overlayCostLSPOptions(base, over *bqconfig.LSPOptions, def bqconfig.LSPDefinedFields) *bqconfig.LSPOptions {
	if over == nil || !hasAnyCostOverride(def) {
		return base
	}

	cp := bqconfig.CloneOrDefaultLSPOptions(base)
	if def.CostWarningThresholdBytes {
		cp.CostWarningThresholdBytes = over.CostWarningThresholdBytes
	}

	if def.CostWarningThresholdUSD {
		cp.CostWarningThresholdUSD = over.CostWarningThresholdUSD
	}

	if def.CostDiagnosticSeverity {
		cp.CostDiagnosticSeverity = over.CostDiagnosticSeverity
	}

	if def.CostPricePerTiBUSD {
		cp.CostPricePerTiBUSD = over.CostPricePerTiBUSD
	}

	if def.CostCurrencySymbol {
		cp.CostCurrencySymbol = over.CostCurrencySymbol
	}

	return cp
}

// statementPrintOptions returns the effective PrintOptions at byte offset off,
// applying any statement-scoped `format.*` directive when off lies in a statement.
func statementPrintOptions(snap *DocumentSnapshot, off int) *formatter.PrintOptions {
	if snap == nil {
		return nil
	}

	if snap.DirectiveOverlay != nil && len(snap.DirectiveOverlay.Statements) > 0 {
		if idx := statementIndexAtByte(snap, off); idx >= 0 {
			if cfg := snap.DirectiveOverlay.ForStatement(idx); cfg != nil && cfg.PrintOptions != nil {
				return cfg.PrintOptions
			}
		}
	}

	return snap.PrintOptions
}

func statementIndexAtByte(snap *DocumentSnapshot, off int) int {
	if snap == nil {
		return -1
	}

	if snap.origSpansOrdered {
		lo, hi := 0, len(snap.Statements)
		for lo < hi {
			mid := int(uint(lo+hi) >> 1)
			if snap.Statements[mid].OrigSpan.End < off {
				lo = mid + 1
			} else {
				hi = mid
			}
		}
		if lo < len(snap.Statements) {
			sp := snap.Statements[lo].OrigSpan
			if off >= sp.Start && off <= sp.End {
				return lo
			}
		}

		return -1
	}

	for i := range snap.Statements {
		sp := snap.Statements[i].OrigSpan
		if off >= sp.Start && off <= sp.End {
			return i
		}
	}

	return -1
}

func statementIndexOf(snap *DocumentSnapshot, st *AnalyzedStatement) int {
	if snap == nil || st == nil {
		return -1
	}

	if snap.origSpansOrdered {
		lo, hi := 0, len(snap.Statements)
		for lo < hi {
			mid := int(uint(lo+hi) >> 1)
			if snap.Statements[mid].OrigSpan.End < st.OrigSpan.Start {
				lo = mid + 1
			} else {
				hi = mid
			}
		}
		for i := lo; i < len(snap.Statements) && snap.Statements[i].OrigSpan.Start <= st.OrigSpan.End; i++ {
			if snap.Statements[i] == st || snap.Statements[i].OrigSpan == st.OrigSpan {
				return i
			}
		}

		return -1
	}

	for i := range snap.Statements {
		if snap.Statements[i] == st || snap.Statements[i].OrigSpan == st.OrigSpan {
			return i
		}
	}

	return -1
}

// statementCostOptions returns the effective LSPOptions for statement stmtIdx,
// overlaying any statement-scoped `cost.*` directives onto snap.Options.
func statementCostOptions(snap *DocumentSnapshot, stmtIdx int) *bqconfig.LSPOptions {
	if snap == nil {
		return nil
	}

	if snap.DirectiveOverlay != nil {
		if stmtCfg, ok := snap.DirectiveOverlay.Statements[stmtIdx]; ok && stmtCfg != nil {
			return overlayCostLSPOptions(snap.Options, stmtCfg.LSP, stmtCfg.LSPDefined)
		}
	}

	return snap.Options
}

// completeDirectiveComment returns LSP completions when the cursor sits inside
// a `-- bqlang:` (or `-- bqlint:` / `-- noqa:`) directive comment.
func completeDirectiveComment(snap *DocumentSnapshot, origOff int) (*CompletionList, bool) {
	tok, ok := commentTokenAtCursor(snap.Tokens, origOff)
	if !ok {
		return nil, false
	}

	raw := tok.Text(snap.Text)
	body, bodyStart := stripDirectiveCommentDelims(raw, tok)
	if origOff < bodyStart || origOff > bodyStart+len(body) {
		return nil, false
	}

	before := body[:origOff-bodyStart]
	trimmedLeft := strings.TrimLeft(before, " \t")
	leadWS := len(before) - len(trimmedLeft)
	prefixStart := bodyStart + leadWS
	lower := strings.ToLower(trimmedLeft)

	// Offer `bqlang:` when user begins typing `-- bq...`.
	bqlangPrefix := "bqlang:"
	if !strings.ContainsAny(trimmedLeft, " \t:") && len(trimmedLeft) >= 2 && strings.HasPrefix(bqlangPrefix, lower) {
		item := CompletionItem{
			Label:      "bqlang:",
			Kind:       CompletionKindKeyword,
			Detail:     "bqlang directive",
			InsertText: "bqlang: ",
			Documentation: &MarkupContent{
				Kind:  "markdown",
				Value: "Unified file or statement directive for formatting, lint rules, cost thresholds, and labels.",
			},
		}

		return attachCompletionEdits(&CompletionList{Items: []CompletionItem{item}}, snap.Text, snap.LineIndex, prefixStart, origOff), true
	}

	if strings.HasPrefix(lower, "bqlang:") {
		afterPrefix := trimmedLeft[len("bqlang:"):]
		afterOff := prefixStart + len("bqlang:")

		return completeBqlangBody(snap, afterPrefix, afterOff, origOff), true
	}

	if strings.HasPrefix(lower, "bqlint:") {
		afterPrefix := trimmedLeft[len("bqlint:"):]
		afterOff := prefixStart + len("bqlint:")

		return completeLintRuleTarget(snap, afterPrefix, afterOff, origOff), true
	}

	if strings.HasPrefix(lower, "noqa:") {
		afterPrefix := trimmedLeft[len("noqa:"):]
		afterOff := prefixStart + len("noqa:")

		return completeLintRuleTarget(snap, afterPrefix, afterOff, origOff), true
	}

	return nil, false
}

func commentTokenAtCursor(tokens []syntax.Token, origOff int) (syntax.Token, bool) {
	if tok, _, ok := syntax.TokenAt(tokens, origOff); ok && (tok.Kind == syntax.TokenComment || tok.Kind == syntax.TokenJinjaComment) {
		return tok, true
	}

	if tok, ok := tokenAtPrev(tokens, origOff); ok && (tok.Kind == syntax.TokenComment || tok.Kind == syntax.TokenJinjaComment) {
		return tok, true
	}

	return syntax.Token{}, false
}

func completeBqlangBody(snap *DocumentSnapshot, afterPrefix string, afterOff, origOff int) *CompletionList {
	trimmed := strings.TrimLeft(afterPrefix, " \t")
	bodyStart := afterOff + (len(afterPrefix) - len(trimmed))
	lower := strings.ToLower(trimmed)

	// Check lint verb arguments: `-- bqlang: lint disable=...` etc.
	if strings.HasPrefix(lower, "lint ") || strings.HasPrefix(lower, "lint\t") {
		rest := trimmed[len("lint"):]
		restOff := bodyStart + len("lint")

		return completeLintRuleTarget(snap, rest, restOff, origOff)
	}

	// Find active comma-separated segment outside brackets/quotes.
	segText, segStart := activeDirectiveSegment(trimmed, bodyStart)
	atFirstSeg := segStart == bodyStart

	if eqIdx := strings.IndexByte(segText, '='); eqIdx >= 0 {
		key := strings.ToLower(strings.TrimSpace(segText[:eqIdx]))
		valRaw := segText[eqIdx+1:]
		valStart := segStart + eqIdx + 1

		return completeDirectiveValue(snap, key, valRaw, valStart, origOff)
	}

	return completeDirectiveKeyOrVerb(snap, segText, segStart, origOff, atFirstSeg)
}

func completeDirectiveKeyOrVerb(
	snap *DocumentSnapshot,
	partial string,
	segStart int,
	origOff int,
	includeVerbs bool,
) *CompletionList {
	lowerPartial := strings.ToLower(strings.TrimSpace(partial))
	replaceStart := segStart + (len(partial) - len(strings.TrimLeft(partial, " \t")))

	// Dynamic rule code completion after `lint.severity.`.
	if strings.HasPrefix(lowerPartial, "lint.severity.") {
		ruleStart := replaceStart + len("lint.severity.")
		rulePartial := lowerPartial[len("lint.severity."):]
		items := buildRuleSelectorItems(rulePartial, false, " = ")

		return attachCompletionEdits(finalizeCompletions(items, false), snap.Text, snap.LineIndex, ruleStart, origOff)
	}

	var items []CompletionItem

	if includeVerbs {
		for _, v := range directiveVerbs {
			if lowerPartial != "" && !strings.HasPrefix(v.label, lowerPartial) {
				continue
			}

			items = append(items, CompletionItem{
				Label:      v.label,
				Kind:       CompletionKindKeyword,
				Detail:     v.detail,
				InsertText: v.insertText,
				SortText:   "0_" + v.label,
				Documentation: &MarkupContent{
					Kind:  "markdown",
					Value: v.doc,
				},
			})
		}
	}

	for _, s := range bqconfig.DirectiveKeys() {
		if lowerPartial != "" && !strings.Contains(strings.ToLower(s.Path), lowerPartial) {
			continue
		}

		items = append(items, CompletionItem{
			Label:      s.Path,
			Kind:       CompletionKindProperty,
			Detail:     s.Title,
			InsertText: s.Path + " = ",
			SortText:   "1_" + s.Path,
			Documentation: &MarkupContent{
				Kind:  "markdown",
				Value: formatSettingMarkdown(s),
			},
		})
	}

	for _, dyn := range []struct {
		label, insert, detail, doc string
	}{
		{"lint.severity.<rule>", "lint.severity.", "Rule severity override", "Override diagnostic severity (`error`, `warning`, `info`, `hint`, `off`) for a rule code, prefix, or `ALL`."},
		{"labels.<key>", "labels.", "BigQuery job label", "Attach or override a BigQuery job label for this file or statement."},
	} {
		if lowerPartial == "" || strings.Contains(dyn.label, lowerPartial) || strings.HasPrefix(dyn.insert, lowerPartial) {
			items = append(items, CompletionItem{
				Label:      dyn.label,
				Kind:       CompletionKindProperty,
				Detail:     dyn.detail,
				InsertText: dyn.insert,
				SortText:   "2_" + dyn.label,
				Documentation: &MarkupContent{
					Kind:  "markdown",
					Value: dyn.doc,
				},
			})
		}
	}

	return attachCompletionEdits(finalizeCompletions(items, false), snap.Text, snap.LineIndex, replaceStart, origOff)
}

func completeDirectiveValue(
	snap *DocumentSnapshot,
	key string,
	valRaw string,
	valStart int,
	origOff int,
) *CompletionList {
	// Inside a bracketed list (`[BQP004, CV...`), replace only the token after `[` or `,`.
	var tokenStart int
	var partial string
	if idx := strings.LastIndexAny(valRaw, "[, \t"); idx >= 0 {
		tokenStart = valStart + idx + 1
		partial = valRaw[idx+1:]
	} else {
		trimmed := strings.TrimLeft(valRaw, " \t")
		tokenStart = valStart + (len(valRaw) - len(trimmed))
		partial = trimmed
	}

	lowerPartial := strings.ToLower(strings.Trim(partial, "\"'"))

	if strings.HasPrefix(key, "lint.severity.") {
		items := enumCompletionItems([]string{"error", "warning", "info", "hint", "off"}, "", lowerPartial)

		return attachCompletionEdits(finalizeCompletions(items, false), snap.Text, snap.LineIndex, tokenStart, origOff)
	}

	s, ok := bqconfig.SettingFor(key)
	if !ok {
		return &CompletionList{Items: []CompletionItem{}}
	}

	var items []CompletionItem
	switch s.Kind {
	case bqconfig.KindBool:
		def := fmt.Sprint(s.Default)
		items = enumCompletionItems([]string{"true", "false"}, def, lowerPartial)
	case bqconfig.KindEnum:
		def, _ := s.Default.(string)
		items = enumCompletionItems(s.Enum, def, lowerPartial)
	case bqconfig.KindBoolOrEnum:
		def, _ := s.Default.(string)
		items = enumCompletionItems(s.Enum, def, lowerPartial)
	case bqconfig.KindRuleSelectors:
		items = buildRuleSelectorItems(lowerPartial, true, "")
	case bqconfig.KindSize, bqconfig.KindSizeOrMoney:
		examples := []string{`"100 GB"`, `"1 TB"`}
		if s.Kind == bqconfig.KindSizeOrMoney {
			examples = append(examples, `"$5"`)
		}

		items = enumCompletionItems(examples, "", lowerPartial)
	default:
	}

	return attachCompletionEdits(finalizeCompletions(items, false), snap.Text, snap.LineIndex, tokenStart, origOff)
}

func completeLintRuleTarget(snap *DocumentSnapshot, rest string, restOff, origOff int) *CompletionList {
	trimmed := strings.TrimLeft(rest, " \t")
	start := restOff + (len(rest) - len(trimmed))
	lower := strings.ToLower(trimmed)

	// If still typing the verb after `lint `, suggest lint verbs.
	if !strings.ContainsAny(trimmed, "= \t:") {
		var items []CompletionItem
		for _, v := range directiveVerbs {
			sub, ok := strings.CutPrefix(v.label, "lint ")
			if !ok {
				continue
			}

			if lower != "" && !strings.HasPrefix(sub, lower) {
				continue
			}

			subInsert := strings.TrimPrefix(v.insertText, "lint ")
			items = append(items, CompletionItem{
				Label:      sub,
				Kind:       CompletionKindKeyword,
				Detail:     v.detail,
				InsertText: subInsert,
				Documentation: &MarkupContent{
					Kind:  "markdown",
					Value: v.doc,
				},
			})
		}

		return attachCompletionEdits(finalizeCompletions(items, false), snap.Text, snap.LineIndex, start, origOff)
	}

	// Otherwise complete rule selectors after `=`, `,`, `:`, or whitespace.
	tokenStart := start
	partial := trimmed
	if idx := strings.LastIndexAny(trimmed, "=, \t:"); idx >= 0 {
		tokenStart = start + idx + 1
		partial = trimmed[idx+1:]
	}

	items := buildRuleSelectorItems(strings.ToLower(partial), true, "")

	return attachCompletionEdits(finalizeCompletions(items, false), snap.Text, snap.LineIndex, tokenStart, origOff)
}

func enumCompletionItems(vals []string, defaultVal, lowerPartial string) []CompletionItem {
	items := make([]CompletionItem, 0, len(vals))
	for i, v := range vals {
		if v == "" {
			continue
		}

		if lowerPartial != "" && !strings.HasPrefix(strings.ToLower(strings.Trim(v, "\"")), lowerPartial) {
			continue
		}

		detail := ""
		if v == defaultVal {
			detail = "default"
		}

		items = append(items, CompletionItem{
			Label:    v,
			Kind:     CompletionKindEnumMember,
			Detail:   detail,
			SortText: fmt.Sprintf("%02d_%s", i, v),
		})
	}

	return items
}

func buildRuleSelectorItems(lowerPartial string, includePresets bool, insertSuffix string) []CompletionItem {
	var items []CompletionItem

	if includePresets {
		for _, p := range bqconfig.RulePresets() {
			name := p.Name()
			if lowerPartial != "" && !strings.HasPrefix(strings.ToLower(name), lowerPartial) {
				continue
			}

			items = append(items, CompletionItem{
				Label:      name,
				Kind:       CompletionKindConstant,
				Detail:     "Rule set",
				InsertText: name + insertSuffix,
				SortText:   "0_" + name,
			})
		}
	}

	allWord := "all"
	if lowerPartial == "" || strings.HasPrefix(allWord, lowerPartial) {
		items = append(items, CompletionItem{
			Label:      "ALL",
			Kind:       CompletionKindConstant,
			Detail:     "All lint rules",
			InsertText: "ALL" + insertSuffix,
			SortText:   "0_ALL",
		})
	}

	for _, r := range linter.Rules() {
		if lowerPartial != "" &&
			!strings.HasPrefix(strings.ToLower(r.Code), lowerPartial) &&
			!strings.Contains(strings.ToLower(r.Slug), lowerPartial) {
			continue
		}

		items = append(items, CompletionItem{
			Label:      r.Code,
			Kind:       CompletionKindEnumMember,
			Detail:     r.Name,
			InsertText: r.Code + insertSuffix,
			SortText:   "1_" + r.Code,
			Documentation: &MarkupContent{
				Kind:  "markdown",
				Value: fmt.Sprintf("**%s** (`%s`) — %s", r.Code, r.Slug, r.Description),
			},
		})
	}

	return items
}

// hoverDirectiveComment returns Markdown hover documentation when origOff sits
// on a `-- bqlang:` prefix, verb, setting key, or lint rule code.
func hoverDirectiveComment(snap *DocumentSnapshot, tok syntax.Token, origOff int) *Hover {
	raw := tok.Text(snap.Text)
	if !syntax.ContainsDirectiveMarker(raw) {
		return nil
	}

	body, bodyStart := stripDirectiveCommentDelims(raw, tok)
	leadWS := len(body) - len(strings.TrimLeft(body, " \t\r\n"))
	trimmed := strings.TrimRight(body[leadWS:], " \t\r\n")
	startOff := bodyStart + leadWS

	const prefix = "bqlang:"
	if len(trimmed) < len(prefix) || !strings.EqualFold(trimmed[:len(prefix)], prefix) {
		return nil
	}

	if origOff >= startOff && origOff < startOff+len(prefix) {
		r := snap.LineIndex.RangeAt(startOff, startOff+len(prefix))

		return &Hover{
			Range: &r,
			Contents: MarkupContent{
				Kind: "markdown",
				Value: "**`bqlang:` directive**\n\n" +
					"Configures formatting (`format.*`, `format skip`, `format off`/`on`), lint rules (`lint.*`, `lint skip`/`disable`/`enable`/`ignore-next-line`), cost thresholds (`cost.*`), or job labels (`labels.*`).\n\n" +
					"Directives in the file header or footer apply to the entire file; directives directly preceding a top-level statement apply to that statement.",
			},
		}
	}

	rest := trimmed[len(prefix):]
	ws := len(rest) - len(strings.TrimLeft(rest, " \t"))
	bodyText := rest[ws:]
	bodyOff := startOff + len(prefix) + ws
	lowerBody := strings.ToLower(bodyText)

	for _, v := range directiveVerbs {
		verbWord := strings.TrimSuffix(v.label, "=")
		if strings.HasPrefix(lowerBody, verbWord) && origOff >= bodyOff && origOff < bodyOff+len(verbWord) {
			r := snap.LineIndex.RangeAt(bodyOff, bodyOff+len(verbWord))

			return &Hover{
				Range: &r,
				Contents: MarkupContent{
					Kind:  "markdown",
					Value: fmt.Sprintf("**`bqlang: %s`** — %s\n\n%s", verbWord, v.detail, v.doc),
				},
			}
		}
	}

	return hoverDirectiveWord(snap, raw, int(tok.Start), origOff)
}

func hoverDirectiveWord(snap *DocumentSnapshot, raw string, tokStart, origOff int) *Hover {
	rel := origOff - tokStart
	if rel < 0 || rel >= len(raw) {
		return nil
	}

	start := rel
	for start > 0 && isDirectiveIdentByte(raw[start-1]) {
		start--
	}

	end := rel
	for end < len(raw) && isDirectiveIdentByte(raw[end]) {
		end++
	}

	if end <= start {
		return nil
	}

	word := raw[start:end]
	r := snap.LineIndex.RangeAt(tokStart+start, tokStart+end)

	if s, ok := bqconfig.SettingFor(strings.ToLower(word)); ok {
		return &Hover{
			Range: &r,
			Contents: MarkupContent{
				Kind:  "markdown",
				Value: formatSettingMarkdown(s),
			},
		}
	}

	lower := strings.ToLower(word)
	if strings.HasPrefix(lower, "lint.severity.") {
		ruleCode := word[len("lint.severity."):]
		if m, ok := linter.LookupRule(ruleCode); ok {
			return &Hover{
				Range: &r,
				Contents: MarkupContent{
					Kind:  "markdown",
					Value: fmt.Sprintf("**`lint.severity.%s`** — Override severity for **%s** (`%s`)\n\n%s", m.Code, m.Name, m.Slug, m.Description),
				},
			}
		}
	}

	if strings.HasPrefix(lower, "labels.") {
		return &Hover{
			Range: &r,
			Contents: MarkupContent{
				Kind:  "markdown",
				Value: fmt.Sprintf("**`%s`** — BigQuery job label\n\nOverrides `[labels]` from `.bqlang/config.toml` for this file or statement. Supports `{folder}` and `{file}` placeholders.", word),
			},
		}
	}

	if m, ok := linter.LookupRule(word); ok {
		return &Hover{
			Range: &r,
			Contents: MarkupContent{
				Kind:  "markdown",
				Value: fmt.Sprintf("**%s** (`%s`) — %s\n\nDefault severity: `%s`", m.Code, m.Slug, m.Description, m.DefaultSeverity),
			},
		}
	}

	return nil
}

func formatSettingMarkdown(s bqconfig.Setting) string {
	var b strings.Builder
	fmt.Fprintf(&b, "**`%s`** — %s\n\n%s", s.Path, s.Title, s.Description)
	if len(s.Enum) > 0 {
		nonEmpty := make([]string, 0, len(s.Enum))
		for _, v := range s.Enum {
			if v != "" {
				nonEmpty = append(nonEmpty, "`"+v+"`")
			}
		}

		if len(nonEmpty) > 0 {
			fmt.Fprintf(&b, "\n\nAllowed values: %s", strings.Join(nonEmpty, ", "))
		}
	}

	if s.Default != nil {
		fmt.Fprintf(&b, "\n\nDefault: `%v`", s.Default)
	}

	return b.String()
}

func activeDirectiveSegment(trimmed string, bodyStart int) (string, int) {
	lastComma := -1
	depth := 0
	var quote byte
	for i := range len(trimmed) {
		ch := trimmed[i]
		if quote != 0 {
			if ch == quote {
				quote = 0
			}

			continue
		}

		switch ch {
		case '"', '\'':
			quote = ch
		case '[':
			depth++
		case ']':
			if depth > 0 {
				depth--
			}
		case ',':
			if depth == 0 {
				lastComma = i
			}
		default:
		}
	}

	if lastComma >= 0 {
		return trimmed[lastComma+1:], bodyStart + lastComma + 1
	}

	return trimmed, bodyStart
}

func stripDirectiveCommentDelims(raw string, tok syntax.Token) (string, int) {
	prefixLen := 0
	suffixLen := 0

	switch {
	case tok.Kind == syntax.TokenJinjaComment:
		switch {
		case strings.HasPrefix(raw, "{#-"), strings.HasPrefix(raw, "{#+"):
			prefixLen = 3
		case strings.HasPrefix(raw, "{#"):
			prefixLen = 2
		}

		if !tok.Unclosed {
			switch {
			case strings.HasSuffix(raw, "-#}"), strings.HasSuffix(raw, "+#}"):
				suffixLen = 3
			case strings.HasSuffix(raw, "#}"):
				suffixLen = 2
			}
		}
	case strings.HasPrefix(raw, "--"), strings.HasPrefix(raw, "//"):
		prefixLen = 2
	case strings.HasPrefix(raw, "#"):
		prefixLen = 1
	case strings.HasPrefix(raw, "/*"):
		prefixLen = 2
		if !tok.Unclosed && strings.HasSuffix(raw, "*/") {
			suffixLen = 2
		}
	}

	if prefixLen+suffixLen > len(raw) {
		return "", int(tok.Start)
	}

	return raw[prefixLen : len(raw)-suffixLen], int(tok.Start) + prefixLen
}

func isDirectiveIdentByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') ||
		(b >= '0' && b <= '9') || b == '_' || b == '.' || b == '-' || b == '@'
}
