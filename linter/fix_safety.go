package linter

import (
	"context"
	"sort"
	"strings"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/internal/sqlir"
	"github.com/paulourio/bqlang/internal/syntax"
	"github.com/paulourio/bqlang/linter/rules"
)

const (
	skipReasonJinjaI2  = "I2: overlaps Jinja template or branch boundary"
	skipReasonDisplay  = "display_only: requires manual IDE quick-fix"
	skipReasonUnsafe   = "unsafe: requires --unsafe-fixes"
	skipReasonUnfix    = "unfixable: rule excluded from fixable set"
	quarantineReasonI4 = "I4: parse regression after autofix splice"
	// quarantineReasonI4Analysis is I4 for a statement that analyzed cleanly
	// against the catalog before the splice and fails analysis after it.
	quarantineReasonI4Analysis = "I4: analysis regression after autofix splice"
	quarantineReasonI5         = "I5: cosmetic fix altered normalized AST ExprHashes"
)

func isCosmeticRuleCode(code string) bool {
	switch strings.ToUpper(strings.TrimSpace(code)) {
	case "BQL001", "BQL003", "JJ01", "ST12":
		return true
	default:
		return false
	}
}

func mapFindingFixes(
	input PreparedInput,
	st *PreparedStatement,
	code string,
	f rules.Finding,
) []Fix {
	if len(f.Fixes) == 0 {
		return nil
	}

	checkComments := code != "BQL001" && code != "JJ01"
	out := make([]Fix, 0, len(f.Fixes))
	for _, fx := range f.Fixes {
		if mapped, ok := mapSingleFindingFix(input, st, code, fx, f.IsOrigSpan, checkComments); ok {
			out = append(out, mapped)
		}
	}

	return out
}

func mapSingleFindingFix(
	input PreparedInput,
	st *PreparedStatement,
	code string,
	fx rules.FixSpec,
	isOrigSpan, checkComments bool,
) (Fix, bool) {
	if len(fx.Edits) == 0 {
		return Fix{}, false
	}

	mapped := Fix{
		Description:    fx.Description,
		Applicability:  Applicability(fx.Applicability),
		IsolationLevel: IsolationLevel(fx.IsolationLevel),
		Cosmetic:       fx.Cosmetic || isCosmeticRuleCode(code),
		Edits:          make([]Edit, 0, len(fx.Edits)),
	}

	allContiguous := true
	for _, ed := range fx.Edits {
		mappedEdit, ok, edValid := mapFixEdit(input, st, ed, isOrigSpan)
		if !edValid {
			return Fix{}, false
		}

		if !ok || editViolatesJinjaI2(input, code, mappedEdit) {
			allContiguous = false
		}

		// Invariant I1: any Safe edit whose original byte span overlaps a SQL or
		// Jinja comment, or whose replacement text introduces one (moving or
		// duplicating a comment), automatically downgrades to Unsafe (except
		// BQL001/JJ01).
		if checkComments && mapped.Applicability == ApplicabilitySafe &&
			(editOverlapsComment(input.Tokens, mappedEdit.Start, mappedEdit.End) ||
				textIntroducesComment(mappedEdit.NewText)) {
			mapped.Applicability = ApplicabilityUnsafe
		}

		mapped.Edits = append(mapped.Edits, mappedEdit)
	}

	// A replacement built from projected SQL can carry a Jinja expression
	// placeholder even when its span avoids the expression; it is never
	// batch-applied (and QuickFixGuard never offers it).
	if fixLeaksJinjaPlaceholder(mapped.Edits) {
		allContiguous = false
	}

	// Guard rules that splice a.Text(otherNode) from Projected.SQL: hidden
	// {# ... #} or {% ... %} tokens were projected to spaces and would be
	// silently corrupted if copied from outside the edit spans.
	srcContiguous, keep := checkFixSourceSpansI2(input, st, code, fx.SourceSpans, mapped.Edits, isOrigSpan)
	if !keep {
		return Fix{}, false
	}

	if !srcContiguous {
		allContiguous = false
	}

	if !allContiguous && (mapped.Applicability == ApplicabilitySafe || mapped.Applicability == ApplicabilityUnsafe) {
		mapped.Applicability = ApplicabilityDisplayOnly
	}

	return mapped, true
}

func checkFixSourceSpansI2(
	input PreparedInput,
	st *PreparedStatement,
	code string,
	sourceSpans []syntax.ByteSpan,
	mappedEdits []Edit,
	isOrigSpan bool,
) (contiguous, keep bool) {
	contiguous = true
	for _, srcSpan := range sourceSpans {
		mappedSrc, ok, valid := mapFixEdit(input, st, rules.EditSpec{
			Start: srcSpan.Start,
			End:   srcSpan.End,
		}, isOrigSpan)
		if !valid {
			return false, false
		}

		if !ok || editViolatesJinjaI2(input, code, mappedSrc) {
			if !fixViolatesJinjaI2(input, code, mappedEdits) && !fixLeaksJinjaPlaceholder(mappedEdits) {
				return false, false
			}

			contiguous = false
		}
	}

	return contiguous, true
}

// textIntroducesComment reports whether text scans to at least one SQL or Jinja
// comment token. Scanning a fragment out of context can only over-report
// (for example a quote opened earlier in the document), which downgrades a
// Safe edit and never lets a comment-moving edit through.
func textIntroducesComment(text string) bool {
	if !strings.ContainsAny(text, "-#/{") {
		return false
	}

	for _, tok := range syntax.Scan(text) {
		if tok.IsComment() {
			return true
		}
	}

	return false
}

func editOverlapsComment(tokens []syntax.Token, origStart, origEnd int) bool {
	if len(tokens) == 0 || origEnd < origStart {
		return false
	}

	idx := sort.Search(len(tokens), func(i int) bool {
		return int(tokens[i].End) > origStart
	})
	for i := idx; i < len(tokens); i++ {
		tok := tokens[i]
		if origStart == origEnd {
			if int(tok.Start) >= origStart {
				break
			}
		} else if int(tok.Start) >= origEnd {
			break
		}

		if tok.IsComment() && int(tok.Start) < origEnd && origStart < int(tok.End) {
			return true
		}
	}

	return false
}

func mapFixEdit(
	input PreparedInput,
	st *PreparedStatement,
	ed rules.EditSpec,
	isOrig bool,
) (edit Edit, contiguous, valid bool) {
	srcLen := len(input.Source)
	if ed.Start < 0 || ed.End < ed.Start {
		return Edit{}, false, false
	}

	if isOrig || st == nil {
		if ed.End > srcLen {
			return Edit{}, false, false
		}

		return Edit{Start: ed.Start, End: ed.End, NewText: ed.NewText}, true, true
	}

	if st.SQL != "" && ed.End > len(st.SQL) {
		return Edit{}, false, false
	}

	sStart := st.ShadowSpan.Start + ed.Start
	sEnd := st.ShadowSpan.Start + ed.End
	if sStart < 0 || (st.ShadowSpan.End > st.ShadowSpan.Start && sEnd > st.ShadowSpan.End) {
		return Edit{}, false, false
	}

	if input.Projected.OffsetMap != nil {
		if input.Projected.SQL != "" && sEnd > len(input.Projected.SQL) {
			return Edit{}, false, false
		}

		os, oe, ok := input.Projected.OffsetMap.ShadowRangeToOrig(sStart, sEnd)
		if os < 0 || oe < os || oe > srcLen {
			return Edit{}, false, false
		}

		return Edit{Start: os, End: oe, NewText: ed.NewText}, ok, true
	}

	if sEnd > srcLen {
		return Edit{}, false, false
	}

	return Edit{Start: sStart, End: sEnd, NewText: ed.NewText}, true, true
}

// --- Invariant I2: Jinja / OffsetMap / BranchSpan Boundary Guard ---

func fixViolatesJinjaI2(input PreparedInput, code string, edits []Edit) bool {
	for _, ed := range edits {
		if editViolatesJinjaI2(input, code, ed) {
			return true
		}
	}

	return false
}

func editViolatesJinjaI2(input PreparedInput, code string, ed Edit) bool {
	if !input.TriggerMask.Has(syntax.MaskHasJinja) &&
		len(input.Projected.Branches) == 0 &&
		len(input.Projected.Exprs) == 0 {
		return false
	}

	upper := strings.ToUpper(strings.TrimSpace(code))
	if upper == "JJ01" && isInsideSingleJinjaDelimiters(input.Tokens, input.Source, ed) {
		return false
	}

	if upper == "BQL001" && isBQL001JinjaCommentEdit(input, ed) {
		return false
	}

	if editOverlapsJinjaToken(input.Tokens, ed) {
		return true
	}

	if editOverlapsExprPlaceholder(input.Projected.Exprs, ed) {
		return true
	}

	if editOverlapsBranchBoundary(input.Projected.Branches, ed) {
		return true
	}

	if om := input.Projected.OffsetMap; om != nil && ed.Start < ed.End {
		sStart := om.OrigByteToShadow(ed.Start)
		sEnd := om.OrigByteToShadow(ed.End)
		if _, _, ok := om.ShadowRangeToOrig(sStart, sEnd); !ok {
			return true
		}
	}

	return false
}

func isInsideSingleJinjaDelimiters(tokens []syntax.Token, src string, ed Edit) bool {
	if len(tokens) == 0 {
		return false
	}

	idx := sort.Search(len(tokens), func(i int) bool {
		return int(tokens[i].End) > ed.Start
	})
	if idx < len(tokens) && tokens[idx].Kind == syntax.TokenJinjaComment {
		return isInsideJinjaCommentDelims(tokens[idx], src, ed)
	}

	for i := jinjaDelimBackscanStart(tokens, idx, ed.Start); i >= 0; i-- {
		tok := tokens[i]
		switch tok.Kind {
		case syntax.TokenJinjaExprOpen, syntax.TokenJinjaBlockOpen:
			return matchesEnclosingJinjaClose(tokens, i, tok, ed)
		case syntax.TokenJinjaExprClose, syntax.TokenJinjaBlockClose, syntax.TokenJinjaComment:
			return false
		default:
			if tok.Mode != syntax.ModeJinjaExpr && tok.Mode != syntax.ModeJinjaTag {
				return false
			}
		}
	}

	return false
}

func isInsideJinjaCommentDelims(tok syntax.Token, src string, ed Edit) bool {
	openLen, closeLen := jinjaCommentDelimLens(tok.Text(src))

	return openLen > 0 && closeLen > 0 &&
		ed.Start >= int(tok.Start)+openLen && ed.End <= int(tok.End)-closeLen
}

func jinjaDelimBackscanStart(tokens []syntax.Token, idx, edStart int) int {
	if idx == len(tokens) || int(tokens[idx].Start) > edStart {
		return idx - 1
	}

	if int(tokens[idx].Start) == edStart &&
		(tokens[idx].Kind == syntax.TokenJinjaExprClose || tokens[idx].Kind == syntax.TokenJinjaBlockClose) {
		return idx - 1
	}

	return idx
}

func matchesEnclosingJinjaClose(tokens []syntax.Token, openIdx int, openTok syntax.Token, ed Edit) bool {
	closeKind := syntax.TokenJinjaExprClose
	if openTok.Kind == syntax.TokenJinjaBlockOpen {
		closeKind = syntax.TokenJinjaBlockClose
	}

	closeTok, ok := findMatchingJinjaCloseToken(tokens, openIdx, openTok.Kind, closeKind)

	return ok && ed.Start >= int(openTok.End) && ed.End <= int(closeTok.Start)
}

func findMatchingJinjaCloseToken(
	tokens []syntax.Token,
	openIdx int,
	openKind, closeKind syntax.TokenKind,
) (syntax.Token, bool) {
	for j := openIdx + 1; j < len(tokens); j++ {
		k := tokens[j].Kind
		if k == closeKind {
			return tokens[j], true
		}

		if k == openKind || k == syntax.TokenJinjaExprOpen || k == syntax.TokenJinjaBlockOpen {
			return syntax.Token{}, false
		}
	}

	return syntax.Token{}, false
}

func jinjaCommentDelimLens(raw string) (openLen, closeLen int) {
	switch {
	case strings.HasPrefix(raw, "{#-"), strings.HasPrefix(raw, "{#+"):
		openLen = 3
	case strings.HasPrefix(raw, "{#"):
		openLen = 2
	default:
		return 0, 0
	}

	switch {
	case strings.HasSuffix(raw, "-#}"), strings.HasSuffix(raw, "+#}"):
		closeLen = 3
	case strings.HasSuffix(raw, "#}"):
		closeLen = 2
	default:
		return 0, 0
	}

	return openLen, closeLen
}

func isBQL001JinjaCommentEdit(input PreparedInput, ed Edit) bool {
	if ed.End <= ed.Start {
		return false
	}

	for _, br := range input.Projected.Branches {
		if spansOverlap(ed.Start, ed.End, br.TagStart, br.TagEnd) ||
			crossesOffset(ed.Start, ed.End, br.BlockStart) ||
			crossesOffset(ed.Start, ed.End, br.BlockEnd) {
			return false
		}
	}

	sawComment := false
	idx := sort.Search(len(input.Tokens), func(i int) bool {
		return int(input.Tokens[i].End) > ed.Start
	})
	for i := idx; i < len(input.Tokens); i++ {
		tok := input.Tokens[i]
		if int(tok.Start) >= ed.End {
			break
		}

		switch tok.Kind {
		case syntax.TokenJinjaComment:
			sawComment = true
		case syntax.TokenWhitespace, syntax.TokenNewline, syntax.TokenComment:
		default:
			return false
		}
	}

	return sawComment
}

func editOverlapsJinjaToken(tokens []syntax.Token, ed Edit) bool {
	if len(tokens) == 0 {
		return false
	}

	idx := sort.Search(len(tokens), func(i int) bool {
		return int(tokens[i].End) > ed.Start
	})
	for i := idx; i < len(tokens); i++ {
		tok := tokens[i]
		if ed.Start == ed.End {
			if int(tok.Start) >= ed.Start {
				break
			}

			if tok.IsJinja() && int(tok.Start) < ed.Start && ed.Start < int(tok.End) {
				return true
			}

			continue
		}

		if int(tok.Start) >= ed.End {
			break
		}

		if tok.IsJinja() && int(tok.Start) < ed.End && ed.Start < int(tok.End) {
			return true
		}
	}

	return false
}

func editOverlapsExprPlaceholder(exprs []syntax.ExprPlaceholder, ed Edit) bool {
	for _, ex := range exprs {
		if ed.Start == ed.End {
			if ex.OrigStart < ed.Start && ed.Start < ex.OrigEnd {
				return true
			}

			continue
		}

		if spansOverlap(ed.Start, ed.End, ex.OrigStart, ex.OrigEnd) {
			return true
		}
	}

	return false
}

func editOverlapsBranchBoundary(branches []syntax.BranchSpan, ed Edit) bool {
	for _, br := range branches {
		if ed.Start == ed.End {
			if (br.TagStart < ed.Start && ed.Start < br.BodyEnd) ||
				ed.Start == br.BlockStart || ed.Start == br.BlockEnd {
				return true
			}

			continue
		}

		if spansOverlap(ed.Start, ed.End, br.TagStart, br.BodyEnd) ||
			crossesOffset(ed.Start, ed.End, br.BlockStart) ||
			crossesOffset(ed.Start, ed.End, br.BlockEnd) {
			return true
		}
	}

	return false
}

func spansOverlap(aStart, aEnd, bStart, bEnd int) bool {
	return aStart < bEnd && bStart < aEnd
}

func crossesOffset(start, end, off int) bool {
	return off > 0 && start < off && off < end
}

// --- Invariant I3: Boundary Token Gluing Guard ---

type leftBoundary struct {
	hasLeft         bool
	leftByte        byte
	inIdent         bool
	inNumericDigits bool
	isNumericDot    bool
}

func leftBoundaryAt(src string, start int) leftBoundary {
	var lb leftBoundary
	if start <= 0 || start > len(src) {
		return lb
	}

	b := src[start-1]
	lb.hasLeft = true
	lb.leftByte = b

	switch {
	case isASCIIIdentStart(b) || b >= 0x80:
		lb.inIdent = true
	case isASCIIDigit(b):
		i := start - 1
		for i > 0 && isASCIIDigit(src[i-1]) {
			i--
		}

		if i > 0 && (isASCIIIdentStart(src[i-1]) || src[i-1] >= 0x80) {
			lb.inIdent = true
		} else {
			lb.inNumericDigits = true
		}
	case b == '.' && start >= 2 && isASCIIDigit(src[start-2]):
		i := start - 2
		for i > 0 && isASCIIDigit(src[i-1]) {
			i--
		}

		if i == 0 || (!isASCIIIdentStart(src[i-1]) && src[i-1] < 0x80) {
			lb.isNumericDot = true
		}
	}

	return lb
}

func advanceLeftBoundary(lb leftBoundary, text string) leftBoundary {
	for i := range len(text) {
		b := text[i]
		next := leftBoundary{
			hasLeft:  true,
			leftByte: b,
		}

		switch {
		case isASCIIIdentStart(b) || b >= 0x80:
			next.inIdent = true
		case isASCIIDigit(b):
			if lb.inIdent {
				next.inIdent = true
			} else {
				next.inNumericDigits = true
			}
		case b == '.' && lb.inNumericDigits:
			next.isNumericDot = true
		}

		lb = next
	}

	return lb
}

func wouldGlueBoundary(lb leftBoundary, rightByte byte) bool {
	if !lb.hasLeft {
		return false
	}

	if wouldGlueBytes(lb.leftByte, rightByte) {
		return true
	}

	// Numeric literal ending with '.' followed by an identifier/exponent such
	// as `1.` + `e2` (`1.e2` = 100.0) or `1.` + `AS`, while preserving
	// identifier qualifiers like `u.` + `col` and `s1.` + `country`.
	if lb.isNumericDot && isSQLWordByte(rightByte) {
		return true
	}

	return false
}

func wouldGlueBytes(a, b byte) bool {
	if isSQLWordByte(a) && isSQLWordByte(b) {
		return true
	}

	if isQuoteOrBacktickGlue(a, b) {
		return true
	}

	if (isASCIIDigit(a) && b == '.') || (a == '.' && isASCIIDigit(b)) {
		return true
	}

	return isSigilOrJinjaGlue(a, b) || isTwoCharOperatorGlue(a, b)
}

func isQuoteOrBacktickGlue(a, b byte) bool {
	if (a == 'b' || a == 'B' || a == 'r' || a == 'R') && (b == '\'' || b == '"') {
		return true
	}

	if (a == '\'' || a == '"') && (isSQLWordByte(b) || b == '\'' || b == '"') {
		return true
	}

	return (a == '`' && b == '`') || (a == '`' && isSQLWordByte(b)) || (isSQLWordByte(a) && b == '`')
}

func isSigilOrJinjaGlue(a, b byte) bool {
	if a == '@' && (b == '@' || isASCIIIdentStart(b) || b >= 0x80) {
		return true
	}

	if (isSQLWordByte(a) || a == '`') && (b == '@' || b == '{') {
		return true
	}

	return a == '}' && (isSQLWordByte(b) || b == '`' || b == '\'' || b == '"' || b == '{')
}

func isTwoCharOperatorGlue(a, b byte) bool {
	switch [2]byte{a, b} {
	case [2]byte{'-', '-'},
		[2]byte{'/', '*'},
		[2]byte{'/', '/'},
		[2]byte{'*', '/'},
		[2]byte{'|', '>'},
		[2]byte{'-', '>'},
		[2]byte{'=', '>'},
		[2]byte{'|', '|'},
		[2]byte{'<', '<'},
		[2]byte{'>', '>'},
		[2]byte{'<', '>'},
		[2]byte{'!', '='},
		[2]byte{'<', '='},
		[2]byte{'>', '='},
		[2]byte{'+', '='},
		[2]byte{'-', '='},
		[2]byte{'{', '{'},
		[2]byte{'{', '%'},
		[2]byte{'{', '#'}:
		return true
	default:
		return false
	}
}

func isSQLWordByte(c byte) bool {
	return isASCIIIdentStart(c) || isASCIIDigit(c) || c >= 0x80
}

func isASCIIIdentStart(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
}

func isASCIIDigit(c byte) bool {
	return c >= '0' && c <= '9'
}

func reconcileBatchEditsI3(src string, edits []Edit) []Edit {
	if len(edits) == 0 {
		return nil
	}

	out := make([]Edit, len(edits))
	var lb leftBoundary

	for i, ed := range edits {
		if i == 0 || ed.Start > edits[i-1].End {
			lb = leftBoundaryAt(src, ed.Start)
		}

		touchesNext := i+1 < len(edits) && ed.End == edits[i+1].Start
		out[i], lb = reconcileSingleEditI3(src, ed, lb, touchesNext)
	}

	return out
}

func reconcileSingleEditI3(
	src string,
	ed Edit,
	lb leftBoundary,
	touchesNext bool,
) (Edit, leftBoundary) {
	if ed.Start < 0 || ed.End < ed.Start || ed.End > len(src) {
		return ed, leftBoundary{}
	}

	if ed.NewText == "" {
		if !touchesNext && lb.hasLeft && ed.End < len(src) && wouldGlueBoundary(lb, src[ed.End]) {
			ed.NewText = " "

			return ed, advanceLeftBoundary(lb, " ")
		}

		return ed, lb
	}

	text := ed.NewText
	if lb.hasLeft && wouldGlueBoundary(lb, text[0]) {
		text = " " + text
	}

	nextLB := advanceLeftBoundary(lb, text)
	if !touchesNext && ed.End < len(src) && wouldGlueBoundary(nextLB, src[ed.End]) {
		text += " "
		nextLB = advanceLeftBoundary(nextLB, " ")
	}

	ed.NewText = text

	return ed, nextLB
}

// --- Invariant I4 & I5: Parse-Regression Quarantine & Cosmetic Merkle Verification ---

func hasParseRegression(before, after PreparedInput, edits []Edit) bool {
	if len(after.BranchErrors) > len(before.BranchErrors) {
		return true
	}

	if countParseErrors(after) > countParseErrors(before) {
		return true
	}

	for i := range before.Statements {
		st := &before.Statements[i]
		if st.ParseErr != nil || strings.TrimSpace(st.SQL) == "" {
			continue
		}

		shStart, shEnd := shiftSpanByEdits(st.OrigSpan.Start, st.OrigSpan.End, edits)
		if shEnd <= shStart && strings.TrimSpace(sliceClamped(after.Source, shStart, shEnd)) == "" {
			continue
		}

		for j := range after.Statements {
			aSt := &after.Statements[j]
			if spansOverlap(shStart, shEnd, aSt.OrigSpan.Start, aSt.OrigSpan.End) && aSt.ParseErr != nil {
				return true
			}
		}
	}

	return false
}

// hasAnalysisRegression reports whether a statement that analyzed cleanly
// before the edits overlaps a statement that fails analysis after them, such
// as a fix producing an invalid TIMESTAMP literal. Only statements resolved
// before the edits count, so a document that was never analyzed (resolution
// off, or a table missing from the catalog) cannot regress.
func hasAnalysisRegression(before, after PreparedInput, edits []Edit) bool {
	for i := range before.Statements {
		st := &before.Statements[i]
		if st.ParseErr != nil || st.AnalyzeErr != nil || len(st.Resolved) == 0 {
			continue
		}

		shStart, shEnd := shiftSpanByEdits(st.OrigSpan.Start, st.OrigSpan.End, edits)
		for j := range after.Statements {
			aSt := &after.Statements[j]
			if aSt.ParseErr == nil && aSt.AnalyzeErr != nil &&
				spansOverlap(shStart, shEnd, aSt.OrigSpan.Start, aSt.OrigSpan.End) {
				return true
			}
		}
	}

	return false
}

func countParseErrors(in PreparedInput) int {
	n := 0
	for i := range in.Statements {
		if in.Statements[i].ParseErr != nil {
			n++
		}
	}

	return n
}

func shiftSpanByEdits(start, end int, sortedEdits []Edit) (int, int) {
	return shiftOffsetByEdits(start, sortedEdits, false), shiftOffsetByEdits(end, sortedEdits, true)
}

func shiftOffsetByEdits(off int, sortedEdits []Edit, isEnd bool) int {
	delta := 0
	for _, e := range sortedEdits {
		if e.End <= off {
			delta += len(e.NewText) - (e.End - e.Start)

			continue
		}

		if e.Start >= off {
			break
		}

		// Edit straddles off.
		if isEnd {
			return e.Start + delta + len(e.NewText)
		}

		return e.Start + delta
	}

	return off + delta
}

func sliceClamped(s string, start, end int) string {
	start = clampOffset(start, len(s))
	end = clampOffset(max(end, start), len(s))

	return s[start:end]
}

func cosmeticASTsPreserved(before, after PreparedInput) bool {
	beforeASTs := nonEmptyCleanASTs(before)
	afterASTs := nonEmptyCleanASTs(after)
	if len(beforeASTs) != len(afterASTs) {
		return false
	}

	for i := range beforeASTs {
		if !sqlir.EqualSubtreeAcross(beforeASTs[i], 0, afterASTs[i], 0) ||
			!ownedKeywordsPreserved(beforeASTs[i], afterASTs[i]) {
			return false
		}
	}

	return true
}

// cosmeticKeywordNoise lists keywords bqfmt may insert, drop, or respell
// without changing the parsed statement (AS before aliases, MERGE INTO,
// SELECT ALL, ROW ACCESS POLICY ... FILTER USING, FOR SYSTEM TIME AS OF,
// LEFT OUTER JOIN, ASC, GENERATED ALWAYS AS). The FlatAST flags already
// cover the structural ones; this list only keeps ownedKeywordsPreserved
// from flagging the formatter's canonical spellings.
var cosmeticKeywordNoise = map[string]struct{}{
	"ACCESS": {}, "ALL": {}, "ALWAYS": {}, "AS": {}, "ASC": {}, "FILTER": {},
	"GENERATED": {}, "INNER": {}, "INTO": {}, "OUTER": {}, "SYSTEM": {},
	"SYSTEM_TIME": {}, "TIME": {},
}

// ownedKeywordsPreserved reports whether every node of before and after (which
// EqualSubtreeAcross has already shown to have identical shapes) owns the same
// multiset of bare words, ignoring cosmeticKeywordNoise and TEMP/TEMPORARY. A
// node "owns" the identifier-like tokens inside its span that no child covers:
// for most nodes these are its keywords. FlatAST hashes do not encode every
// parser flag (for example CREATE FUNCTION ... REMOTE or SQL SECURITY), so this
// catches a cosmetic edit, such as a formatter printing bug, that silently
// drops or changes a flag keyword.
func ownedKeywordsPreserved(before, after *sqlir.FlatAST) bool {
	b := ownedKeywordCounts(before)
	a := ownedKeywordCounts(after)
	if len(b) != len(a) {
		return false
	}

	for i := range b {
		if len(b[i]) != len(a[i]) {
			return false
		}

		for w, n := range b[i] {
			if a[i][w] != n {
				return false
			}
		}
	}

	return true
}

func ownedKeywordCounts(ast *sqlir.FlatAST) []map[string]int {
	if ast == nil || len(ast.Nodes) == 0 {
		return nil
	}

	// owner[t] is the deepest node whose span contains token t: preorder
	// visits parents before children, so children overwrite their parent.
	owner := make([]uint32, len(ast.Tokens))
	for i := range owner {
		owner[i] = sqlir.InvalidNode
	}

	for id := range ast.Nodes {
		n := ast.Nodes[id]
		lo := sort.Search(len(ast.Tokens), func(t int) bool { return int(ast.Tokens[t].Start) >= int(n.Start) })
		for t := lo; t < len(ast.Tokens) && int(ast.Tokens[t].End) <= int(n.End); t++ {
			owner[t] = uint32(id)
		}
	}

	out := make([]map[string]int, len(ast.Nodes))
	for t, tok := range ast.Tokens {
		if owner[t] == sqlir.InvalidNode || tok.Kind != syntax.TokenIdent || ownerIsName(ast, owner[t]) {
			continue
		}

		w := strings.ToUpper(tok.Text(ast.SQL))
		if w == "" || isASCIIDigit(w[0]) || gluedToPrecedingNumber(ast.Tokens, t) {
			// Digit-leading path components (a.b.2daysago) scan as a number
			// glued to a word; they are names, not keywords.
			continue
		}

		if _, noise := cosmeticKeywordNoise[w]; noise {
			continue
		}

		if w == "TEMP" {
			w = "TEMPORARY"
		}

		if out[owner[t]] == nil {
			out[owner[t]] = make(map[string]int)
		}

		out[owner[t]][w]++
	}

	return out
}

func nonEmptyCleanASTs(in PreparedInput) []*sqlir.FlatAST {
	out := make([]*sqlir.FlatAST, 0, len(in.Statements))
	for i := range in.Statements {
		st := &in.Statements[i]
		if st.ParseErr == nil && st.FlatAST != nil && len(st.FlatAST.ExprHashes) > 0 {
			out = append(out, st.FlatAST)
		}
	}

	return out
}

// ownerIsName reports whether id is an identifier or path node, whose words
// are names (compared case-insensitively by the Merkle payload, and freely
// re-quoted by RF06) rather than keywords.
func ownerIsName(ast *sqlir.FlatAST, id uint32) bool {
	switch ast.Kind(id) {
	case googlesql.ASTNodeKindAstIdentifier, googlesql.ASTNodeKindAstPathExpression:
		return true
	default:
		return false
	}
}

func gluedToPrecedingNumber(tokens []syntax.Token, i int) bool {
	return i > 0 && tokens[i-1].Kind == syntax.TokenNumber && int(tokens[i-1].End) == int(tokens[i].Start)
}

func splitCosmeticCandidates(cands []fixCandidate) (cosmetic []fixCandidate, allCosmetic bool) {
	allCosmetic = true
	for _, c := range cands {
		if c.isCosmetic() {
			cosmetic = append(cosmetic, c)
		} else {
			allCosmetic = false
		}
	}

	return cosmetic, allCosmetic
}

func (l *Linter) verifyBatchSafetyI4I5(
	ctx context.Context,
	curInput PreparedInput,
	opts FixOptions,
	eff effectiveConfig,
	batchCands []fixCandidate,
	batchEdits []Edit,
	nextSrc string,
) (nextInput PreparedInput, culprit *fixCandidate, reason string, err error) {
	// With resolution on, the next iteration re-prepares with analysis anyway,
	// so verifying against the analyzed input costs no extra pass (the caller
	// caches it) and lets I4 catch analysis regressions too.
	nextInput, err = l.reparseForFixCheck(ctx, nextSrc, opts, eff, eff.resolve)
	if err != nil {
		return PreparedInput{}, nil, "", err
	}

	if hasParseRegression(curInput, nextInput, batchEdits) {
		bad, bisectErr := l.bisectRegressingCandidate(
			ctx, curInput, opts, eff, batchCands, hasParseRegression, false,
		)
		if bisectErr != nil {
			return PreparedInput{}, nil, "", bisectErr
		}

		return PreparedInput{}, &bad, quarantineReasonI4, nil
	}

	if eff.resolve && hasAnalysisRegression(curInput, nextInput, batchEdits) {
		bad, bisectErr := l.bisectRegressingCandidate(
			ctx, curInput, opts, eff, batchCands, hasAnalysisRegression, true,
		)
		if bisectErr != nil {
			return PreparedInput{}, nil, "", bisectErr
		}

		return PreparedInput{}, &bad, quarantineReasonI4Analysis, nil
	}

	cosmeticCands, allCosmetic := splitCosmeticCandidates(batchCands)
	if len(cosmeticCands) == 0 {
		return nextInput, nil, "", nil
	}

	if allCosmetic {
		if !cosmeticASTsPreserved(curInput, nextInput) {
			bad, bisectErr := l.bisectCosmeticCandidate(ctx, curInput, opts, eff, cosmeticCands)
			if bisectErr != nil {
				return PreparedInput{}, nil, "", bisectErr
			}

			return PreparedInput{}, &bad, quarantineReasonI5, nil
		}

		return nextInput, nil, "", nil
	}

	// Mixed batch (cosmetic + structural): verify cosmetic fixes independently so
	// structural AST edits cannot mask an I5-violating cosmetic fix.
	cosmeticEdits := reconcileBatchEditsI3(curInput.Source, collectSortedEditsFromCandidates(cosmeticCands))
	cosmeticSrc := applyEdits(curInput.Source, cosmeticEdits)
	cosmeticInput, cErr := l.fastReparseForFix(ctx, cosmeticSrc, opts.CheckOptions, eff)
	if cErr != nil {
		return PreparedInput{}, nil, "", cErr
	}

	if !cosmeticASTsPreserved(curInput, cosmeticInput) {
		bad, bisectErr := l.bisectCosmeticCandidate(ctx, curInput, opts, eff, cosmeticCands)
		if bisectErr != nil {
			return PreparedInput{}, nil, "", bisectErr
		}

		return PreparedInput{}, &bad, quarantineReasonI5, nil
	}

	return nextInput, nil, "", nil
}

func (l *Linter) bisectCosmeticCandidate(
	ctx context.Context,
	curInput PreparedInput,
	opts FixOptions,
	eff effectiveConfig,
	cosmeticCands []fixCandidate,
) (fixCandidate, error) {
	return l.bisectRegressingCandidate(
		ctx,
		curInput,
		opts,
		eff,
		cosmeticCands,
		func(before, after PreparedInput, _ []Edit) bool {
			return !cosmeticASTsPreserved(before, after)
		},
		false,
	)
}

func (l *Linter) bisectRegressingCandidate(
	ctx context.Context,
	curInput PreparedInput,
	opts FixOptions,
	eff effectiveConfig,
	cands []fixCandidate,
	failPred func(before, after PreparedInput, edits []Edit) bool,
	analyze bool,
) (fixCandidate, error) {
	if len(cands) <= 1 {
		return cands[0], nil
	}

	cur := cands
	for len(cur) > 1 {
		mid := len(cur) / 2
		leftFailed, err := l.testCandidateSubset(ctx, curInput, opts, eff, cur[:mid], failPred, analyze)
		if err != nil {
			return fixCandidate{}, err
		}

		if leftFailed {
			cur = cur[:mid]

			continue
		}

		rightFailed, err := l.testCandidateSubset(ctx, curInput, opts, eff, cur[mid:], failPred, analyze)
		if err != nil {
			return fixCandidate{}, err
		}

		if rightFailed {
			cur = cur[mid:]

			continue
		}

		// Neither half failed alone (pairwise interaction): quarantine the
		// lowest-priority candidate in the second half so higher-priority fixes survive.
		return cur[len(cur)-1], nil
	}

	return cur[0], nil
}

func (l *Linter) testCandidateSubset(
	ctx context.Context,
	curInput PreparedInput,
	opts FixOptions,
	eff effectiveConfig,
	subset []fixCandidate,
	failPred func(before, after PreparedInput, edits []Edit) bool,
	analyze bool,
) (bool, error) {
	edits := reconcileBatchEditsI3(curInput.Source, collectSortedEditsFromCandidates(subset))
	if len(edits) == 0 {
		return false, nil
	}

	subSrc := applyEdits(curInput.Source, edits)
	subInput, err := l.reparseForFixCheck(ctx, subSrc, opts, eff, analyze)
	if err != nil {
		return false, err
	}

	return failPred(curInput, subInput, edits), nil
}

// reparseForFixCheck re-prepares src for an invariant check: parse-only by
// default, or with catalog analysis when analyze is set and resolution is on.
func (l *Linter) reparseForFixCheck(
	ctx context.Context,
	src string,
	opts FixOptions,
	eff effectiveConfig,
	analyze bool,
) (PreparedInput, error) {
	if analyze && eff.resolve {
		return l.prepareInput(ctx, src, opts.CheckOptions, eff)
	}

	return l.fastReparseForFix(ctx, src, opts.CheckOptions, eff)
}

func collectSortedEditsFromCandidates(cands []fixCandidate) []Edit {
	var edits []Edit
	for _, c := range cands {
		edits = append(edits, c.fix.Edits...)
	}

	sortEditsByOffset(edits)

	return edits
}

func sortEditsByOffset(edits []Edit) {
	sort.SliceStable(edits, func(i, j int) bool {
		if edits[i].Start != edits[j].Start {
			return edits[i].Start < edits[j].Start
		}

		return edits[i].End < edits[j].End
	})
}

// jinjaExprPlaceholderPrefix prefixes the identifiers that stand in for Jinja
// expressions in projected SQL. Rules see them as ordinary identifiers, so a
// fix built from projected text can copy one into its replacement.
const jinjaExprPlaceholderPrefix = "__bqpls_expr_"

// fixLeaksJinjaPlaceholder reports whether any edit would write a Jinja
// expression placeholder into user text, which no fix may ever do.
func fixLeaksJinjaPlaceholder(edits []Edit) bool {
	for _, ed := range edits {
		if strings.Contains(ed.NewText, jinjaExprPlaceholderPrefix) {
			return true
		}
	}

	return false
}

// QuickFixGuard applies the per-fix safety invariants of the batch fixer to
// fixes an editor applies one at a time (LSP quick fixes), so that every
// consumer of a Diagnostic's fixes shares one definition of a safe edit.
// Build it once per document text; it is immutable and safe for concurrent
// use.
type QuickFixGuard struct {
	input PreparedInput
}

// NewQuickFixGuard scans src once for the comment, Jinja, and projection
// facts that Reconcile checks. For an oversized source, the returned nil guard
// rejects all fixes.
func NewQuickFixGuard(src string) *QuickFixGuard {
	if syntax.CheckSourceSize(len(src)) != nil {
		return nil
	}
	tokens, mask := syntax.ScanWithFlags(src)

	return &QuickFixGuard{input: PreparedInput{
		Source:      src,
		Tokens:      tokens,
		TriggerMask: mask,
		Projected:   syntax.ProjectSQL(src, tokens),
	}}
}

// Reconcile returns fx as it should be applied on its own to the guard's
// source, or false when it must not be offered at all. It rejects fixes with
// out-of-bounds or overlapping edits, fixes that write a Jinja expression
// placeholder (__bqpls_expr_N__) into user text, and fixes crossing Jinja
// boundaries (I2). It downgrades a Safe fix touching or introducing a comment
// to Unsafe (I1), and pads edits whose boundaries would glue tokens together,
// such as "2" followed by "END" (I3).
func (g *QuickFixGuard) Reconcile(code string, fx Fix) (Fix, bool) {
	if g == nil {
		return Fix{}, false
	}

	sorted, valid := validateAndSortFixEdits(fx.Edits, len(g.input.Source))
	if !valid || fixLeaksJinjaPlaceholder(sorted) || fixViolatesJinjaI2(g.input, code, sorted) {
		return Fix{}, false
	}

	upper := strings.ToUpper(strings.TrimSpace(code))
	if fx.Applicability == ApplicabilitySafe && upper != "BQL001" && upper != "JJ01" {
		for _, ed := range sorted {
			if editOverlapsComment(g.input.Tokens, ed.Start, ed.End) || textIntroducesComment(ed.NewText) {
				fx.Applicability = ApplicabilityUnsafe

				break
			}
		}
	}

	fx.Edits = reconcileBatchEditsI3(g.input.Source, sorted)

	return fx, true
}
