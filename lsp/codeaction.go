package lsp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/paulourio/bqlang/formatter"
	"github.com/paulourio/bqlang/internal/analysis"
	"github.com/paulourio/bqlang/internal/syntax"
	"github.com/paulourio/bqlang/linter"
)

// This file holds the pure translation between linter fixes (UTF-8 byte
// offsets) and LSP diagnostics, code actions, and workspace edits (UTF-16
// positions). It never computes a fix itself: every edit originates in linter.

// clientFeatures is the immutable outcome of initialize capability negotiation
// for the diagnostic and code action extensions.
type clientFeatures struct {
	diagTags          uint8 // bit (1 << tag) set when the client renders that DiagnosticTag
	diagCodeDesc      bool
	diagData          bool
	diagVersion       bool
	actionLiterals    bool
	actionResolveEdit bool
	documentChanges   bool
	applyEdit         bool
}

func negotiateClientFeatures(c ClientCapabilities) clientFeatures {
	var f clientFeatures

	if ws := c.Workspace; ws != nil {
		f.applyEdit = ws.ApplyEdit
		f.documentChanges = ws.WorkspaceEdit != nil && ws.WorkspaceEdit.DocumentChanges
	}

	td := c.TextDocument
	if td == nil {
		return f
	}

	if pd := td.PublishDiagnostics; pd != nil {
		f.diagCodeDesc = pd.CodeDescriptionSupport
		f.diagData = pd.DataSupport
		f.diagVersion = pd.VersionSupport
		if pd.TagSupport != nil {
			for _, tag := range pd.TagSupport.ValueSet {
				if tag == DiagnosticTagUnnecessary || tag == DiagnosticTagDeprecated {
					f.diagTags |= 1 << uint(tag)
				}
			}
		}
	}

	if ca := td.CodeAction; ca != nil {
		f.actionLiterals = ca.CodeActionLiteralSupport != nil
		f.actionResolveEdit = f.actionLiterals && ca.DataSupport &&
			ca.ResolveSupport != nil && slices.Contains(ca.ResolveSupport.Properties, "edit")
	}

	return f
}

func (f clientFeatures) supportsTag(tag linter.DiagnosticTag) bool {
	return tag < 8 && f.diagTags&(1<<uint(tag)) != 0
}

// toLSPDiagnostics converts analysis diagnostics of document version into wire
// diagnostics, emitting tags, codeDescription, and data only when negotiated.
func toLSPDiagnostics(diags []analysis.Diagnostic, version int, contentGen uint64, f clientFeatures) []Diagnostic {
	if len(diags) == 0 {
		return []Diagnostic{}
	}

	out := make([]Diagnostic, len(diags))
	for i, d := range diags {
		out[i] = Diagnostic{
			Range:    fromSyntaxRange(d.Range),
			Severity: DiagnosticSeverity(d.Severity),
			Code:     d.Code,
			Source:   d.Source,
			Message:  d.Message,
		}

		for _, tag := range d.Tags {
			if f.supportsTag(tag) {
				out[i].Tags = append(out[i].Tags, DiagnosticTag(tag))
			}
		}

		if f.diagCodeDesc && d.DocURL != "" {
			out[i].CodeDescription = &CodeDescription{Href: d.DocURL}
		}

		if f.diagData {
			out[i].Data = encodeFixData(version, contentGen, d)
		}
	}

	return out
}

// diagFixes holds the candidate fixes and noqa edit of one diagnostic in byte
// offsets of a specific document text.
type diagFixes struct {
	code  string
	fixes []FixData
	noqa  *ByteEdit
}

func fixesFromAnalysis(d analysis.Diagnostic) diagFixes {
	out := diagFixes{code: d.Code}
	for _, fx := range d.Fixes {
		if len(fx.Edits) == 0 {
			continue
		}

		fd := FixData{
			Title:         fixTitle(d.Code, fx),
			Applicability: fx.Applicability.String(),
			Edits:         make([]ByteEdit, len(fx.Edits)),
		}
		for j, ed := range fx.Edits {
			fd.Edits[j] = ByteEdit{Start: ed.Start, End: ed.End, NewText: ed.NewText}
		}

		out.fixes = append(out.fixes, fd)
	}

	if d.NoqaEdit != nil {
		out.noqa = &ByteEdit{Start: d.NoqaEdit.Start, End: d.NoqaEdit.End, NewText: d.NoqaEdit.NewText}
	}

	return out
}

func fixTitle(code string, fx linter.Fix) string {
	desc := strings.TrimSpace(fx.Description)
	if desc == "" {
		desc = "Apply fix"
	}

	title := code + ": " + desc
	if fx.Applicability == linter.ApplicabilityUnsafe {
		title += " (unsafe)"
	}

	return title
}

func encodeFixData(version int, contentGen uint64, d analysis.Diagnostic) json.RawMessage {
	df := fixesFromAnalysis(d)
	if len(df.fixes) == 0 && df.noqa == nil {
		return nil
	}

	raw, err := json.Marshal(DiagnosticFixData{
		Schema:     DiagnosticFixDataVersion,
		DocVersion: version,
		ContentGen: contentGen,
		Code:       d.Code,
		Fixes:      df.fixes,
		Noqa:       df.noqa,
	})
	if err != nil {
		return nil
	}

	return raw
}

func decodeFixData(raw json.RawMessage) (DiagnosticFixData, bool) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return DiagnosticFixData{}, false
	}

	var data DiagnosticFixData
	if err := json.Unmarshal(raw, &data); err != nil || data.Schema != DiagnosticFixDataVersion {
		return DiagnosticFixData{}, false
	}

	return data, true
}

// clientDiagnostic is the subset of a client-echoed diagnostic needed to map
// it back to server fixes. Raw keeps the original JSON for CodeAction.diagnostics.
type clientDiagnostic struct {
	Raw   json.RawMessage
	Range Range
	Code  string
	Data  json.RawMessage
}

func parseClientDiagnostic(raw json.RawMessage) (clientDiagnostic, bool) {
	var wire struct {
		Range Range           `json:"range"`
		Code  json.RawMessage `json:"code"`
		Data  json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return clientDiagnostic{}, false
	}

	code := ""
	if trimmed := bytes.TrimSpace(wire.Code); len(trimmed) > 0 {
		if trimmed[0] == '"' {
			if err := json.Unmarshal(trimmed, &code); err != nil {
				return clientDiagnostic{}, false
			}
		} else {
			code = string(trimmed)
		}
	}

	return clientDiagnostic{Raw: raw, Range: wire.Range, Code: code, Data: wire.Data}, true
}

// resolveDiagFixes returns the fixes for a client diagnostic against the
// current state. Data byte offsets are trusted only when they were computed
// for the current document version; otherwise the diagnostic is matched to a
// freshly computed one so stale offsets are never applied.
func resolveDiagFixes(cd clientDiagnostic, st analysis.LintState, reqRange Range) (diagFixes, bool) {
	if cd.Code == "" {
		return diagFixes{}, false
	}

	if data, ok := decodeFixData(cd.Data); ok && data.DocVersion == st.Version && data.ContentGen == st.ContentGen &&
		data.Code == cd.Code && fixDataInBounds(data, len(st.Text)) {
		return diagFixes{code: data.Code, fixes: data.Fixes, noqa: data.Noqa}, true
	}

	d, ok := matchCurrentDiagnostic(st.Diagnostics, cd, reqRange)
	if !ok {
		return diagFixes{}, false
	}

	return fixesFromAnalysis(d), true
}

func fixDataInBounds(data DiagnosticFixData, n int) bool {
	inBounds := func(e ByteEdit) bool { return e.Start >= 0 && e.Start <= e.End && e.End <= n }
	for _, fx := range data.Fixes {
		for _, e := range fx.Edits {
			if !inBounds(e) {
				return false
			}
		}
	}

	return data.Noqa == nil || inBounds(*data.Noqa)
}

// matchCurrentDiagnostic finds the current diagnostic with the same code,
// preferring an identical range and falling back to one that intersects the
// request range (which the client always sends in current coordinates).
func matchCurrentDiagnostic(diags []analysis.Diagnostic, cd clientDiagnostic, reqRange Range) (analysis.Diagnostic, bool) {
	fallback := -1
	for i, d := range diags {
		if d.Code != cd.Code {
			continue
		}

		r := fromSyntaxRange(d.Range)
		if r == cd.Range {
			return d, true
		}

		if fallback < 0 && rangesIntersect(r, reqRange) {
			fallback = i
		}
	}

	if fallback < 0 {
		return analysis.Diagnostic{}, false
	}

	return diags[fallback], true
}

func positionLess(a, b Position) bool {
	return a.Line < b.Line || (a.Line == b.Line && a.Character < b.Character)
}

func rangesIntersect(a, b Range) bool {
	return !positionLess(a.End, b.Start) && !positionLess(b.End, a.Start)
}

// codeActionKindRequested reports whether kind passes the request's only
// filter, using LSP hierarchical kind matching (source.fixAll matches
// source.fixAll.bqpls).
func codeActionKindRequested(only []string, kind string) bool {
	if len(only) == 0 {
		return true
	}

	for _, o := range only {
		if kind == o || strings.HasPrefix(kind, o+".") {
			return true
		}
	}

	return false
}

// buildQuickFixActions builds quickfix and "disable for this line" actions for
// the client diagnostics of a codeAction request against the current state.
// printOpts is called only when a syntax repair needs the keyword style.
func buildQuickFixActions(
	uri string,
	st analysis.LintState,
	p CodeActionParams,
	f clientFeatures,
	printOpts func() *formatter.PrintOptions,
) []CodeAction {
	var fixes, disables []CodeAction
	seen := make(map[string]struct{})
	var guard *linter.QuickFixGuard
	guardFor := func() *linter.QuickFixGuard {
		if guard == nil {
			guard = linter.NewQuickFixGuard(st.Text)
		}

		return guard
	}
	addOnce := func(dst *[]CodeAction, a CodeAction) {
		key := a.Title + "\x00" + editKey(a.Edit)
		if _, dup := seen[key]; dup {
			return
		}

		seen[key] = struct{}{}
		*dst = append(*dst, a)
	}

	for _, raw := range p.Context.Diagnostics {
		cd, ok := parseClientDiagnostic(raw)
		if !ok {
			continue
		}

		if cd.Code == analysis.DiagCodeSyntax {
			for _, a := range syntaxRepairActions(uri, st, p.Range, cd, f, printOpts) {
				addOnce(&fixes, a)
			}

			continue
		}

		df, ok := resolveDiagFixes(cd, st, p.Range)
		if !ok {
			continue
		}

		diagFixes, disable := lintFixActions(uri, st, cd, df, f, guardFor)
		for _, a := range diagFixes {
			addOnce(&fixes, a)
		}

		if disable != nil {
			addOnce(&disables, *disable)
		}
	}

	return append(fixes, disables...)
}

// lintFixActions converts the fixes and noqa edit of one lint diagnostic into
// quickfix actions; disable is nil when the diagnostic cannot be suppressed.
// Every fix passes through linter.QuickFixGuard first, the same comment (I1),
// Jinja (I2), and token-glue (I3) checks the batch fixer applies, because a
// quick fix is applied on its own, outside any batch reconciliation.
func lintFixActions(
	uri string,
	st analysis.LintState,
	cd clientDiagnostic,
	df diagFixes,
	f clientFeatures,
	guard func() *linter.QuickFixGuard,
) (fixes []CodeAction, disable *CodeAction) {
	for _, fd := range df.fixes {
		fx, ok := guard().Reconcile(df.code, fixFromData(fd))
		if !ok {
			continue
		}

		edits, ok := byteEditsToTextEdits(st.LineIndex, len(st.Text), toByteEdits(fx.Edits))
		if !ok {
			continue
		}

		fixes = append(fixes, CodeAction{
			Title:       fd.Title,
			Kind:        CodeActionKindQuickFix,
			Diagnostics: []json.RawMessage{cd.Raw},
			IsPreferred: fx.Applicability == linter.ApplicabilitySafe,
			Edit:        newWorkspaceEdit(uri, st.Version, edits, f),
		})
	}

	if df.noqa == nil {
		return fixes, nil
	}

	edits, ok := byteEditsToTextEdits(st.LineIndex, len(st.Text), []ByteEdit{*df.noqa})
	if !ok {
		return fixes, nil
	}

	return fixes, &CodeAction{
		Title:       fmt.Sprintf("Disable %s for this line", df.code),
		Kind:        CodeActionKindQuickFix,
		Diagnostics: []json.RawMessage{cd.Raw},
		Edit:        newWorkspaceEdit(uri, st.Version, edits, f),
	}
}

// fixFromData rebuilds the linter fix behind fd. An unknown applicability
// label (possible in client-echoed data) maps to display-only, so it is never
// marked preferred.
func fixFromData(fd FixData) linter.Fix {
	fx := linter.Fix{
		Description:   fd.Title,
		Applicability: linter.ApplicabilityDisplayOnly,
		Edits:         make([]linter.Edit, len(fd.Edits)),
	}

	for _, a := range []linter.Applicability{linter.ApplicabilitySafe, linter.ApplicabilityUnsafe} {
		if fd.Applicability == a.String() {
			fx.Applicability = a
		}
	}

	for i, e := range fd.Edits {
		fx.Edits[i] = linter.Edit{Start: e.Start, End: e.End, NewText: e.NewText}
	}

	return fx
}

func toByteEdits(edits []linter.Edit) []ByteEdit {
	out := make([]ByteEdit, len(edits))
	for i, e := range edits {
		out[i] = ByteEdit{Start: e.Start, End: e.End, NewText: e.NewText}
	}

	return out
}

// syntaxRepairActions returns the repair quick fixes for a client syntax
// diagnostic, matched to the current one so offsets always refer to st.Text.
func syntaxRepairActions(
	uri string,
	st analysis.LintState,
	reqRange Range,
	cd clientDiagnostic,
	f clientFeatures,
	printOpts func() *formatter.PrintOptions,
) []CodeAction {
	d, ok := matchCurrentDiagnostic(st.Diagnostics, cd, reqRange)
	if !ok || !isBareSetOpError(d) {
		return nil
	}

	var actions []CodeAction
	for _, r := range bareSetOpRepairs(st.Text, st.LineIndex, d, printOpts()) {
		edits, ok := byteEditsToTextEdits(st.LineIndex, len(st.Text), []ByteEdit{r.edit})
		if !ok {
			continue
		}

		actions = append(actions, CodeAction{
			Title:       r.title,
			Kind:        CodeActionKindQuickFix,
			Diagnostics: []json.RawMessage{cd.Raw},
			IsPreferred: r.preferred,
			Edit:        newWorkspaceEdit(uri, st.Version, edits, f),
		})
	}

	return actions
}

func editKey(we *WorkspaceEdit) string {
	if we == nil {
		return ""
	}

	raw, err := json.Marshal(we)
	if err != nil {
		return ""
	}

	return string(raw)
}

// hasSafeFix reports whether any current diagnostic carries a Safe fix, the
// precondition for the fixer to change anything.
func hasSafeFix(diags []analysis.Diagnostic) bool {
	for _, d := range diags {
		for _, fx := range d.Fixes {
			if fx.Applicability == linter.ApplicabilitySafe && len(fx.Edits) > 0 {
				return true
			}
		}
	}

	return false
}

// byteEditsToTextEdits converts sorted or unsorted non-overlapping byte edits
// against a text of length n into UTF-16 TextEdits. It rejects out-of-bounds
// or overlapping edits instead of producing a corrupting WorkspaceEdit.
func byteEditsToTextEdits(li *syntax.LineIndex, n int, edits []ByteEdit) ([]TextEdit, bool) {
	sorted := slices.Clone(edits)
	slices.SortStableFunc(sorted, func(a, b ByteEdit) int {
		if a.Start != b.Start {
			return a.Start - b.Start
		}

		return a.End - b.End
	})

	out := make([]TextEdit, 0, len(sorted))
	prevEnd := 0
	for _, e := range sorted {
		if e.Start < prevEnd || e.Start > e.End || e.End > n {
			return nil, false
		}

		prevEnd = e.End
		out = append(out, TextEdit{
			Range:   fromSyntaxRange(li.RangeAt(e.Start, e.End)),
			NewText: e.NewText,
		})
	}

	return out, len(out) > 0
}

// minimalTextEdit returns the single TextEdit that turns oldText into newText,
// trimmed to their common prefix and suffix. Boundaries never split a UTF-8
// rune or a CRLF pair, so the UTF-16 range is exact in every client.
func minimalTextEdit(li *syntax.LineIndex, oldText, newText string) (TextEdit, bool) {
	if oldText == newText {
		return TextEdit{}, false
	}

	start, oldEnd, newEnd := minimalReplacementBounds(oldText, newText)

	return TextEdit{
		Range:   fromSyntaxRange(li.RangeAt(start, oldEnd)),
		NewText: newText[start:newEnd],
	}, true
}

func minimalReplacementBounds(oldText, newText string) (start, oldEnd, newEnd int) {
	limit := min(len(oldText), len(newText))
	for start < limit && oldText[start] == newText[start] {
		start++
	}

	for start > 0 && (splitsRune(oldText, start) || splitsRune(newText, start) ||
		splitsCRLF(oldText, start) || splitsCRLF(newText, start)) {
		start--
	}

	suffix := 0
	maxSuffix := limit - start
	for suffix < maxSuffix && oldText[len(oldText)-1-suffix] == newText[len(newText)-1-suffix] {
		suffix++
	}

	for suffix > 0 && (splitsRune(oldText, len(oldText)-suffix) || splitsRune(newText, len(newText)-suffix) ||
		splitsCRLF(oldText, len(oldText)-suffix) || splitsCRLF(newText, len(newText)-suffix)) {
		suffix--
	}

	return start, len(oldText) - suffix, len(newText) - suffix
}

func splitsRune(s string, i int) bool {
	return i > 0 && i < len(s) && !utf8.RuneStart(s[i])
}

func splitsCRLF(s string, i int) bool {
	return i > 0 && i < len(s) && s[i-1] == '\r' && s[i] == '\n'
}

func newWorkspaceEdit(uri string, version int, edits []TextEdit, f clientFeatures) *WorkspaceEdit {
	if len(edits) == 0 {
		return &WorkspaceEdit{}
	}

	if f.documentChanges {
		return &WorkspaceEdit{DocumentChanges: []TextDocumentEdit{{
			TextDocument: VersionedTextDocumentIdentifier{URI: uri, Version: version},
			Edits:        edits,
		}}}
	}

	return &WorkspaceEdit{Changes: map[string][]TextEdit{uri: edits}}
}

// fixAllWorkspaceEdit converts a fix-all result into one minimal edit
// guarded by the document version it was computed for.
func fixAllWorkspaceEdit(uri string, res analysis.FixAllResult, f clientFeatures) *WorkspaceEdit {
	if !res.Changed {
		return &WorkspaceEdit{}
	}

	te, ok := minimalTextEdit(res.LineIndex, res.Original, res.Fixed)
	if !ok {
		return &WorkspaceEdit{}
	}

	return newWorkspaceEdit(uri, res.Version, []TextEdit{te}, f)
}

func isEmptyWorkspaceEdit(we *WorkspaceEdit) bool {
	return we == nil || (len(we.Changes) == 0 && len(we.DocumentChanges) == 0)
}

const fixAllTitle = "Fix all auto-fixable bqlint problems"

func encodeFixAllData(uri string, version int, contentGen uint64) json.RawMessage {
	raw, _ := json.Marshal(CodeActionData{
		Schema:     DiagnosticFixDataVersion,
		Kind:       "fixAll",
		URI:        uri,
		DocVersion: version,
		ContentGen: contentGen,
	})

	return raw
}

func decodeFixAllData(raw json.RawMessage) (CodeActionData, bool) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return CodeActionData{}, false
	}

	var data CodeActionData
	if err := json.Unmarshal(raw, &data); err != nil ||
		data.Schema != DiagnosticFixDataVersion || data.Kind != "fixAll" || data.URI == "" {
		return CodeActionData{}, false
	}

	return data, true
}

// explainRule renders registry metadata for bqpls.explainRule.
func explainRule(m linter.RuleMeta) RuleExplanation {
	tags := make([]DiagnosticTag, 0, len(m.Tags))
	for _, t := range m.Tags {
		tags = append(tags, DiagnosticTag(t))
	}

	exp := RuleExplanation{
		Code:            m.Code,
		Slug:            m.Slug,
		Aliases:         slices.Clone(m.Aliases),
		Name:            m.Name,
		Description:     m.Description,
		Category:        string(m.Category),
		DefaultSeverity: string(m.DefaultSeverity),
		DefaultEnabled:  m.DefaultEnabled,
		Resolution:      resolutionLabel(m.ResolutionMode),
		Fixability:      m.Fixability.String(),
		Tags:            tags,
		DocURL:          m.DocURL,
		Implemented:     m.Implemented,
	}

	if doc, ok := linter.LookupRuleDoc(m.Code); ok {
		exp.Rationale = doc.Rationale
		for _, ex := range doc.Examples {
			exp.Examples = append(exp.Examples, RuleExplanationExample{Title: ex.Title, Reported: ex.Bad, Accepted: ex.Good})
		}
	}

	exp.Markdown = ruleMarkdown(exp)

	return exp
}

func resolutionLabel(mode linter.ResolutionMode) string {
	switch mode {
	case linter.ResolutionUpgradable:
		return "upgradable"
	case linter.ResolutionRequired:
		return "required"
	case linter.ResolutionNone:
		return "none"
	default:
		return "none"
	}
}

func ruleMarkdown(e RuleExplanation) string {
	var b strings.Builder
	fmt.Fprintf(&b, "### %s `%s`: %s\n\n%s\n\n", e.Code, e.Slug, e.Name, e.Description)

	enabled := "off (opt-in)"
	if e.DefaultEnabled {
		enabled = "on"
	}

	fmt.Fprintf(&b, "| Property | Value |\n| :--- | :--- |\n")
	fmt.Fprintf(&b, "| Category | %s |\n", e.Category)
	fmt.Fprintf(&b, "| Default | %s |\n", enabled)
	fmt.Fprintf(&b, "| Default severity | %s |\n", e.DefaultSeverity)
	fmt.Fprintf(&b, "| Resolution | %s |\n", e.Resolution)
	fmt.Fprintf(&b, "| Fixability | %s |\n", e.Fixability)
	if len(e.Aliases) > 0 {
		fmt.Fprintf(&b, "| Aliases | %s |\n", strings.Join(e.Aliases, ", "))
	}

	if e.Rationale != "" {
		fmt.Fprintf(&b, "\n%s\n", e.Rationale)
	}

	for _, ex := range e.Examples {
		if ex.Title != "" {
			fmt.Fprintf(&b, "\n**%s**\n", ex.Title)
		}

		fmt.Fprintf(&b, "\nReported:\n\n```sql\n%s```\n\nAccepted:\n\n```sql\n%s```\n", ex.Reported, ex.Accepted)
	}

	fmt.Fprintf(&b, "\nSuppress with `-- noqa: %s`.\n", e.Code)
	if e.DocURL != "" {
		fmt.Fprintf(&b, "\n[Documentation](%s)\n", e.DocURL)
	}

	return b.String()
}
