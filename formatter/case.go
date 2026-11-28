package formatter

import "strings"

var defaultPrintOptions = DefaultPrintOptions()

func effectivePrintOptions(opts *PrintOptions) *PrintOptions {
	if opts == nil {
		return defaultPrintOptions
	}

	return opts
}

// ApplyCase converts text according to style. AsIs, Unspecified, and any
// unrecognized PrintCase value return text unchanged.
func ApplyCase(text string, style PrintCase) string {
	switch style {
	case AsIs, Unspecified:
		return text
	case UpperCase:
		return strings.ToUpper(text)
	case LowerCase:
		return strings.ToLower(text)
	default:
		return text
	}
}

// FormatKeyword applies KeywordStyle from opts (or DefaultPrintOptions when nil)
// to text. Callers synthesizing SQL keywords should pass canonical uppercase text
// so AsIs and Unspecified match bqfmt output.
func FormatKeyword(text string, opts *PrintOptions) string {
	return ApplyCase(text, effectivePrintOptions(opts).KeywordStyle)
}

// FormatFunction formats a SQL function name according to FunctionCatalog,
// BuiltinFunctionNameStyle, and FunctionNameStyle in opts. Backtick-quoted
// segments in qualified names are preserved verbatim.
func FormatFunction(name string, opts *PrintOptions) string {
	if len(name) == 0 {
		return name
	}

	opts = effectivePrintOptions(opts)
	if opts.FunctionCatalog == BigQueryCatalog {
		if canon := lookupBuiltinFunction(name); canon != "" {
			switch opts.BuiltinFunctionNameStyle {
			case AsIs:
				return name
			case LowerCase:
				return strings.ToLower(canon)
			case UpperCase, Unspecified:
				return canon
			default:
			}
		}
	}

	return applyCaseToPath(name, opts.FunctionNameStyle)
}

// IsBuiltinFunction reports whether name (including an optional SAFE. prefix)
// is a recognized BigQuery built-in function in the formatter catalog.
func IsBuiltinFunction(name string) bool {
	if len(name) == 0 || strings.ContainsRune(name, '`') {
		return false
	}

	return lookupBuiltinFunction(name) != ""
}

func lookupBuiltinFunction(name string) string {
	if canon := bigQueryFunctionCatalog.GetWithFallback(name, ""); canon != "" {
		return canon
	}

	if len(name) > 5 && strings.EqualFold(name[:5], "SAFE.") {
		if canon := bigQueryFunctionCatalog.GetWithFallback(name[5:], ""); canon != "" {
			return "SAFE." + canon
		}
	}

	return ""
}

// FormatType formats a SQL type name according to TypeStyle in opts, preserving
// backtick-quoted segments verbatim.
func FormatType(name string, opts *PrintOptions) string {
	if len(name) == 0 {
		return name
	}

	return applyCaseToPath(name, effectivePrintOptions(opts).TypeStyle)
}

// FormatIdentifier formats an unquoted SQL identifier (or dotted identifier
// path) using PseudoColumnStyle when a segment is a BigQuery pseudo-column
// (and PseudoColumnStyle is specified) or IdentifierStyle otherwise.
// Backtick-quoted segments are preserved verbatim.
func FormatIdentifier(name string, opts *PrintOptions) string {
	if len(name) == 0 {
		return name
	}

	opts = effectivePrintOptions(opts)
	if !strings.ContainsRune(name, '.') {
		return formatIdentifierSegment(name, opts)
	}

	var b strings.Builder
	b.Grow(len(name))

	segStart := 0
	for i := 0; i < len(name); i++ {
		switch name[i] {
		case '`':
			i = scanBacktickEnd(name, i) - 1
		case '.':
			b.WriteString(formatIdentifierSegment(name[segStart:i], opts))
			b.WriteByte('.')
			segStart = i + 1
		}
	}

	b.WriteString(formatIdentifierSegment(name[segStart:], opts))

	return b.String()
}

func formatIdentifierSegment(seg string, opts *PrintOptions) string {
	if len(seg) == 0 || seg[0] == '`' {
		return seg
	}

	if opts.PseudoColumnStyle != Unspecified && IsPseudoColumn(seg) {
		return ApplyCase(seg, opts.PseudoColumnStyle)
	}

	return ApplyCase(seg, opts.IdentifierStyle)
}

func applyCaseToPath(name string, style PrintCase) string {
	if style != UpperCase && style != LowerCase {
		return name
	}

	if !strings.ContainsRune(name, '`') {
		return ApplyCase(name, style)
	}

	var b strings.Builder
	b.Grow(len(name))

	segStart := 0
	for i := 0; i < len(name); i++ {
		if name[i] != '`' {
			continue
		}

		if i > segStart {
			b.WriteString(ApplyCase(name[segStart:i], style))
		}

		end := scanBacktickEnd(name, i)
		b.WriteString(name[i:end])
		segStart = end
		i = end - 1
	}

	if segStart < len(name) {
		b.WriteString(ApplyCase(name[segStart:], style))
	}

	return b.String()
}

func scanBacktickEnd(s string, openIdx int) int {
	for i := openIdx + 1; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++

			continue
		}

		if s[i] == '`' {
			return i + 1
		}
	}

	return len(s)
}

// IsPseudoColumn reports whether name matches a BigQuery pseudo-column
// (_PARTITIONDATE, _PARTITIONTIME, _TABLE_SUFFIX, _DBT_MAX_PARTITION,
// _FILE_NAME, or _ROW_TIMESTAMP) case-insensitively.
func IsPseudoColumn(name string) bool {
	switch strings.ToUpper(name) {
	case "_PARTITIONDATE", "_PARTITIONTIME", "_TABLE_SUFFIX", "_DBT_MAX_PARTITION", "_FILE_NAME", "_ROW_TIMESTAMP":
		return true
	default:
		return false
	}
}

// FormatBool formats a boolean literal according to BoolStyle in opts.
func FormatBool(text string, opts *PrintOptions) string {
	return ApplyCase(text, effectivePrintOptions(opts).BoolStyle)
}

// FormatNull formats a NULL literal according to NullStyle in opts.
func FormatNull(text string, opts *PrintOptions) string {
	return ApplyCase(text, effectivePrintOptions(opts).NullStyle)
}

// FormatNumeric formats a numeric or float exponent literal according to
// NumericStyle in opts, defaulting Unspecified to LowerCase.
func FormatNumeric(text string, opts *PrintOptions) string {
	switch effectivePrintOptions(opts).NumericStyle {
	case UpperCase:
		return strings.ToUpper(text)
	case AsIs:
		return text
	case LowerCase, Unspecified:
		return strings.ToLower(text)
	default:
		return text
	}
}

// FormatHex formats a hexadecimal integer literal using a lowercase "0x" prefix
// and HexStyle from opts for the hex digits. Non-hex strings are returned unchanged.
func FormatHex(text string, opts *PrintOptions) string {
	opts = effectivePrintOptions(opts)
	if !maybeHexValue(text) {
		return text
	}

	return "0x" + ApplyCase(text[2:], opts.HexStyle)
}
