package analysis

import (
	"github.com/paulourio/bqlang/formatter"
	"github.com/paulourio/bqlang/internal/syntax"
)

// applyCompletionCase rewrites each item's label to what bqfmt would print
// under opts, so formatting after accepting a completion leaves the inserted
// text unchanged.
//
// Keywords take keyword_style, built-in functions builtin_function_name_style,
// and columns, aliases and variables identifier_style (pseudo-columns
// pseudo_column_style). Tables, temp tables, datasets and CTE names keep the
// case they were declared or stored with: BigQuery dataset and table names
// are case-sensitive, so re-casing one would name a different table. Inside a
// backtick-quoted identifier nothing is re-cased, because bqfmt prints quoted
// names verbatim.
func applyCompletionCase(items []CompletionItem, opts *formatter.PrintOptions, inBacktick bool) []CompletionItem {
	if inBacktick {
		return items
	}

	for i := range items {
		it := &items[i]

		var cased string
		switch it.Kind {
		case CompletionKindKeyword:
			cased = formatter.FormatKeyword(it.Label, opts)
		case CompletionKindFunction:
			cased = caseFunctionLabel(it, opts)
		case CompletionKindField, CompletionKindVariable:
			cased = formatter.FormatIdentifier(it.Label, opts)
		default:
			continue
		}

		relabel(it, cased)
	}

	return items
}

// caseFunctionLabel cases a function label. A namespace member such as
// PREDICT after "ML." is cased as the qualified name, because the formatter's
// built-in catalog only knows ML.PREDICT; the label keeps just the suffix.
func caseFunctionLabel(it *CompletionItem, opts *formatter.PrintOptions) string {
	if it.qualifier == "" {
		return formatter.FormatFunction(it.Label, opts)
	}

	full := formatter.FormatFunction(it.qualifier+"."+it.Label, opts)
	if len(full) < len(it.Label) {
		return it.Label
	}

	return full[len(full)-len(it.Label):]
}

// relabel replaces the label, and the insert text when it only repeats the
// label. A case change keeps byte length for these ASCII names, but a
// differently spelled result is still taken as given.
func relabel(it *CompletionItem, cased string) {
	if cased == "" || cased == it.Label {
		return
	}

	if it.InsertText == it.Label {
		it.InsertText = cased
	}

	it.Label = cased
}

// cursorInBacktick reports whether off lies inside a backtick-quoted
// identifier: after its opening backtick and before its closing one, or
// anywhere after the opening backtick of one not closed yet.
func cursorInBacktick(tokens []syntax.Token, off int) bool {
	for _, t := range tokens {
		if t.Start >= off {
			return false
		}

		if t.Kind != syntax.TokenBacktickIdent {
			continue
		}

		if off < t.End || (t.Unclosed && off <= t.End) {
			return true
		}
	}

	return false
}
