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
// and plain columns, aliases and variables identifier_style (pseudo-columns
// pseudo_column_style). Identifiers that require backticks (reserved keywords,
// niladic functions, or non-simple names) keep their AS_IS label and insert
// backtick-quoted text. Tables, temp tables, datasets and CTE names keep the
// case they were declared or stored with: BigQuery dataset and table names
// are case-sensitive, so re-casing one would name a different table. Inside a
// backtick-quoted identifier nothing is re-cased, because bqfmt prints quoted
// names verbatim (AS_IS).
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
			if quoted := syntax.QuoteIdentIfNeeded(it.Label); quoted != it.Label {
				it.InsertText = quoted
				continue
			}

			cased = formatter.FormatIdentifier(it.Label, opts)
		default:
			continue
		}

		relabel(it, cased)
	}

	return items
}

// filterBacktickExpressionItems keeps only identifier candidates (columns,
// variables, structs, tables, datasets, and properties), excluding SQL
// keywords, built-in functions, and unquoted date/normalization units that are
// invalid or unidiomatic inside backticks.
func filterBacktickExpressionItems(items []CompletionItem) []CompletionItem {
	out := items[:0]
	for _, it := range items {
		switch it.Kind {
		case CompletionKindKeyword, CompletionKindFunction, CompletionKindEnumMember:
			continue
		default:
			out = append(out, it)
		}
	}

	return out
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
func cursorInBacktick(src string, tokens []syntax.Token, off int) bool {
	_, ok := inspectCursorBacktick(src, tokens, off)

	return ok
}
