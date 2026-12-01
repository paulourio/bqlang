package rules

import (
	"strings"

	"github.com/paulourio/bqlang/internal/syntax"
)

func jinjaRuleBindings() []RuleBinding {
	return []RuleBinding{
		{
			Code:           "JJ01",
			RequiredTokens: syntax.MaskHasJinja,
			CheckLexical:   checkJJ01,
		},
	}
}

// --- JJ01: Single-space padding inside Jinja tags, expressions, and comments ---

func checkJJ01(ctx *LexicalContext) {
	if ctx == nil || len(ctx.Tokens) == 0 || !ctx.TriggerMask.Has(syntax.MaskHasJinja) {
		return
	}

	tokens := ctx.Tokens
	src := ctx.Source

	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		switch tok.Kind {
		case syntax.TokenJinjaComment:
			if tok.Unclosed {
				continue
			}

			openLen, closeLen := jinjaCommentDelimiterLens(tok.Text(src))
			if openLen == 0 || closeLen == 0 || tok.End-closeLen < tok.Start+openLen {
				continue
			}

			checkJJ01InnerSpan(ctx, tok.Start, tok.End, tok.Start+openLen, tok.End-closeLen)

		case syntax.TokenJinjaExprOpen, syntax.TokenJinjaBlockOpen:
			closeKind := syntax.TokenJinjaExprClose
			if tok.Kind == syntax.TokenJinjaBlockOpen {
				closeKind = syntax.TokenJinjaBlockClose
			}

			closeIdx := findMatchingJinjaClose(tokens, i, tok.Kind, closeKind)
			if closeIdx < 0 {
				continue
			}

			closeTok := tokens[closeIdx]
			checkJJ01InnerSpan(ctx, tok.Start, closeTok.End, tok.End, closeTok.Start)
			i = closeIdx
		default:
		}
	}
}

func findMatchingJinjaClose(tokens []syntax.Token, openIdx int, openKind, closeKind syntax.TokenKind) int {
	for j := openIdx + 1; j < len(tokens); j++ {
		k := tokens[j].Kind
		if k == closeKind {
			return j
		}

		if k == openKind || k == syntax.TokenJinjaExprOpen || k == syntax.TokenJinjaBlockOpen {
			return -1
		}
	}

	return -1
}

func jinjaCommentDelimiterLens(raw string) (openLen, closeLen int) {
	switch {
	case strings.HasPrefix(raw, "{#-"), strings.HasPrefix(raw, "{#+"):
		openLen = 3
	case strings.HasPrefix(raw, "{#"):
		openLen = 2
	default:
		return 0, 0
	}

	rest := raw[openLen:]
	switch {
	case strings.HasSuffix(rest, "-#}"), strings.HasSuffix(rest, "+#}"):
		closeLen = 3
	case strings.HasSuffix(rest, "#}"):
		closeLen = 2
	default:
		return 0, 0
	}

	return openLen, closeLen
}

func checkJJ01InnerSpan(ctx *LexicalContext, tagStart, tagEnd, innerStart, innerEnd int) {
	if innerEnd < innerStart || tagEnd > len(ctx.Source) {
		return
	}

	inner := ctx.Source[innerStart:innerEnd]
	if strings.ContainsAny(inner, "\n\r") {
		return
	}

	lead := 0
	for lead < len(inner) && (inner[lead] == ' ' || inner[lead] == '\t') {
		lead++
	}

	if lead == len(inner) {
		if inner == " " {
			return
		}

		ctx.Report(Finding{
			Code:       "JJ01",
			Span:       syntax.ByteSpan{Start: tagStart, End: tagEnd},
			IsOrigSpan: true,
			Message:    "Jinja tag should have a single space padding inside delimiters",
			Fixes: []FixSpec{
				{
					Description:   "Normalize Jinja tag padding to a single space",
					Applicability: ApplicabilitySafe,
					Cosmetic:      true,
					Edits: []EditSpec{
						{Start: innerStart, End: innerEnd, NewText: " "},
					},
				},
			},
		})

		return
	}

	trail := 0
	for trail < len(inner)-lead && (inner[len(inner)-1-trail] == ' ' || inner[len(inner)-1-trail] == '\t') {
		trail++
	}

	leadOK := inner[:lead] == " "
	trailOK := inner[len(inner)-trail:] == " "
	if leadOK && trailOK {
		return
	}

	var edits []EditSpec
	if !leadOK {
		edits = append(edits, EditSpec{
			Start:   innerStart,
			End:     innerStart + lead,
			NewText: " ",
		})
	}

	if !trailOK {
		edits = append(edits, EditSpec{
			Start:   innerEnd - trail,
			End:     innerEnd,
			NewText: " ",
		})
	}

	ctx.Report(Finding{
		Code:       "JJ01",
		Span:       syntax.ByteSpan{Start: tagStart, End: tagEnd},
		IsOrigSpan: true,
		Message:    "Jinja tag should have a single space padding inside delimiters",
		Fixes: []FixSpec{
			{
				Description:   "Normalize Jinja tag padding to a single space",
				Applicability: ApplicabilitySafe,
				Cosmetic:      true,
				Edits:         edits,
			},
		},
	})
}
