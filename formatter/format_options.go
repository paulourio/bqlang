package formatter

import (
	"errors"
	"fmt"
)

// MaxIndentation bounds the indentation width at each nesting level.
const MaxIndentation = 64

// ErrInvalidPrintOption is returned when a PrintOptions field is invalid.
var ErrInvalidPrintOption = errors.New("invalid print option")

// PrintOptions configures SQL formatting layout, alignment, and casing rules.
type PrintOptions struct {
	// SoftMaxColumns is a soft limit on the maximum number of characters per line.
	SoftMaxColumns int `toml:"soft_max_cols" json:"soft_max_cols"`
	// NewlineBeforeClause sets whether newlines are emitted before clauses like FROM, WHERE, etc.
	NewlineBeforeClause bool `toml:"newline_before_clause" json:"newline_before_clause"`
	// AlignLogicalWithClauses specifies whether AND and OR expressions align with WHERE/ON/HAVING/QUALIFY.
	AlignLogicalWithClauses bool `toml:"align_logical_with_clauses" json:"align_logical_with_clauses"`
	AlignTrailingComments   bool `toml:"align_trailing_comments" json:"align_trailing_comments"`
	// ColumnListTrailingComma controls trailing commas in multiline SQL projection lists:
	// ALWAYS emits one, NEVER omits it, and AUTO preserves a trailing comma only when present in input.
	ColumnListTrailingComma When `toml:"column_list_trailing_comma" json:"column_list_trailing_comma"`
	// CreateAsParentheses controls parentheses around AS <query> bodies in CREATE and EXPORT DATA statements:
	// ALWAYS wraps them in AS (...), NEVER omits outer parentheses, and AUTO preserves the input.
	CreateAsParentheses            When            `toml:"create_as_parentheses" json:"create_as_parentheses"`
	Indentation                    int             `toml:"indentation" json:"indentation"`
	IndentCaseWhen                 bool            `toml:"indent_case_when" json:"indent_case_when"`
	IndentWithClause               bool            `toml:"indent_with_clause" json:"indent_with_clause"`
	IndentWithEntries              bool            `toml:"indent_with_entries" json:"indent_with_entries"`
	MinJoinsToSeparateInBlocks     int             `toml:"min_joins_to_separate_in_blocks" json:"min_joins_to_separate_in_blocks"`
	MaxColumnsForSingleLineSelect  int             `toml:"max_cols_for_single_line_select" json:"max_cols_for_single_line_select"`
	MaxParamsForSingleLineFunction int             `toml:"max_params_for_single_line_function" json:"max_params_for_single_line_function"`
	FunctionCatalog                FunctionCatalog `toml:"function_catalog" json:"function_catalog"`
	BuiltinFunctionNameStyle       PrintCase       `toml:"builtin_function_name_style" json:"builtin_function_name_style"`
	FunctionNameStyle              PrintCase       `toml:"function_name_style" json:"function_name_style"`
	IdentifierStyle                PrintCase       `toml:"identifier_style" json:"identifier_style"`
	KeywordStyle                   PrintCase       `toml:"keyword_style" json:"keyword_style"`
	TypeStyle                      PrintCase       `toml:"type_style" json:"type_style"`
	BoolStyle                      PrintCase       `toml:"bool_style" json:"bool_style"`
	HexStyle                       PrintCase       `toml:"hex_style" json:"hex_style"`
	NumericStyle                   PrintCase       `toml:"numeric_style" json:"numeric_style"`
	NullStyle                      PrintCase       `toml:"null_style" json:"null_style"`
	PseudoColumnStyle              PrintCase       `toml:"pseudo_column_style" json:"pseudo_column_style"`
	TableNameStyle                 PrintCase       `toml:"table_name_style" json:"table_name_style"`
	QueryParameterStyle            PrintCase       `toml:"query_parameter_style" json:"query_parameter_style"`
	SystemVariableStyle            PrintCase       `toml:"system_variable_style" json:"system_variable_style"`
	BytesStyle                     StringStyle     `toml:"bytes_style" json:"bytes_style"`
	StringStyle                    StringStyle     `toml:"string_style" json:"string_style"`
}

// DefaultPrintOptions returns the canonical BigQuery formatting configuration.
func DefaultPrintOptions() *PrintOptions {
	return &PrintOptions{
		SoftMaxColumns:                 80,
		NewlineBeforeClause:            true,
		AlignLogicalWithClauses:        true,
		AlignTrailingComments:          true,
		ColumnListTrailingComma:        Auto,
		CreateAsParentheses:            Always,
		Indentation:                    2,
		IndentCaseWhen:                 true,
		IndentWithClause:               true,
		IndentWithEntries:              true,
		MinJoinsToSeparateInBlocks:     2,
		MaxColumnsForSingleLineSelect:  4,
		MaxParamsForSingleLineFunction: 2,
		FunctionCatalog:                BigQueryCatalog,
		BuiltinFunctionNameStyle:       UpperCase,
		FunctionNameStyle:              AsIs,
		IdentifierStyle:                AsIs,
		KeywordStyle:                   UpperCase,
		TypeStyle:                      UpperCase,
		BoolStyle:                      UpperCase,
		HexStyle:                       UpperCase,
		NumericStyle:                   LowerCase,
		NullStyle:                      UpperCase,
		BytesStyle:                     PreferSingleQuote,
		StringStyle:                    PreferSingleQuote,
	}
}

// Clone returns a copy of p, or nil when p is nil.
func (p *PrintOptions) Clone() *PrintOptions {
	if p == nil {
		return nil
	}

	cp := *p

	return &cp
}

// FunctionCatalog selects a dialect catalog of built-in functions and argument casing rules.
type FunctionCatalog string

// Supported built-in function catalogs.
const (
	EmptyCatalog    FunctionCatalog = ""
	BigQueryCatalog FunctionCatalog = "BIGQUERY"
)

// When controls conditional formatting behavior such as trailing commas.
type When string

// Supported When policies.
const (
	UnspecifiedWhen When = ""
	Never           When = "NEVER"
	Always          When = "ALWAYS"
	Auto            When = "AUTO"
)

// PrintCase specifies identifier, keyword, literal, or function name casing.
type PrintCase string

// Supported PrintCase modes.
const (
	Unspecified PrintCase = ""
	AsIs        PrintCase = "AS_IS"
	LowerCase   PrintCase = "LOWER_CASE"
	UpperCase   PrintCase = "UPPER_CASE"
)

// StringStyle specifies quote normalization for string and bytes literals.
type StringStyle string

// Supported StringStyle modes.
const (
	UnspecifiedStringStyle StringStyle = ""
	// AsIsStringStyle prints the string as is from the input source.
	AsIsStringStyle StringStyle = "AS_IS"
	// PreferSingleQuote prefers single quotes unless the string contains a single quote.
	PreferSingleQuote StringStyle = "PREFER_SINGLE_QUOTE"
	// PreferDoubleQuote prefers double quotes unless the string contains a double quote.
	PreferDoubleQuote StringStyle = "PREFER_DOUBLE_QUOTE"
)

// Validate checks that all enum-typed PrintOptions fields hold recognized
// values and that numeric size/count fields are non-negative.
func (p *PrintOptions) Validate() error {
	if p == nil {
		return nil
	}

	printCases := []struct {
		name string
		val  PrintCase
	}{
		{"builtin_function_name_style", p.BuiltinFunctionNameStyle},
		{"function_name_style", p.FunctionNameStyle},
		{"identifier_style", p.IdentifierStyle},
		{"keyword_style", p.KeywordStyle},
		{"type_style", p.TypeStyle},
		{"bool_style", p.BoolStyle},
		{"hex_style", p.HexStyle},
		{"numeric_style", p.NumericStyle},
		{"null_style", p.NullStyle},
		{"pseudo_column_style", p.PseudoColumnStyle},
		{"table_name_style", p.TableNameStyle},
		{"query_parameter_style", p.QueryParameterStyle},
		{"system_variable_style", p.SystemVariableStyle},
	}

	for _, f := range printCases {
		if !isValidPrintCase(f.val) {
			return fmt.Errorf("Validate %s=%q: %w", f.name, f.val, ErrInvalidPrintOption)
		}
	}

	if !isValidStringStyle(p.BytesStyle) {
		return fmt.Errorf("Validate bytes_style=%q: %w", p.BytesStyle, ErrInvalidPrintOption)
	}

	if !isValidStringStyle(p.StringStyle) {
		return fmt.Errorf("Validate string_style=%q: %w", p.StringStyle, ErrInvalidPrintOption)
	}

	if !isValidWhen(p.ColumnListTrailingComma) {
		return fmt.Errorf("Validate column_list_trailing_comma=%q: %w",
			p.ColumnListTrailingComma, ErrInvalidPrintOption)
	}

	if !isValidWhen(p.CreateAsParentheses) {
		return fmt.Errorf("Validate create_as_parentheses=%q: %w",
			p.CreateAsParentheses, ErrInvalidPrintOption)
	}

	if !isValidCatalog(p.FunctionCatalog) {
		return fmt.Errorf("Validate function_catalog=%q: %w",
			p.FunctionCatalog, ErrInvalidPrintOption)
	}

	return p.validateCounts()
}

func (p *PrintOptions) validateCounts() error {
	if p.Indentation < 1 || p.Indentation > MaxIndentation {
		return fmt.Errorf("Validate indentation=%d: must be between 1 and %d: %w", p.Indentation, MaxIndentation, ErrInvalidPrintOption)
	}

	intFields := []struct {
		name string
		val  int
	}{
		{"soft_max_cols", p.SoftMaxColumns},
		{"min_joins_to_separate_in_blocks", p.MinJoinsToSeparateInBlocks},
		{"max_cols_for_single_line_select", p.MaxColumnsForSingleLineSelect},
		{"max_params_for_single_line_function", p.MaxParamsForSingleLineFunction},
	}

	for _, f := range intFields {
		if f.val < 0 {
			return fmt.Errorf("Validate %s=%d: %w", f.name, f.val, ErrInvalidPrintOption)
		}
	}

	return nil
}

func isValidPrintCase(c PrintCase) bool {
	switch c {
	case Unspecified, AsIs, LowerCase, UpperCase:
		return true
	default:
		return false
	}
}

func isValidStringStyle(s StringStyle) bool {
	switch s {
	case UnspecifiedStringStyle, AsIsStringStyle, PreferDoubleQuote, PreferSingleQuote:
		return true
	default:
		return false
	}
}

func isValidWhen(w When) bool {
	switch w {
	case UnspecifiedWhen, Never, Always, Auto:
		return true
	default:
		return false
	}
}

func isValidCatalog(c FunctionCatalog) bool {
	switch c {
	case EmptyCatalog, BigQueryCatalog:
		return true
	default:
		return false
	}
}

// SetOption applies one named formatting option (key without the "format."
// prefix, such as "identifier_style" or "soft_max_cols") to p. Invalid keys or
// values leave p unchanged and return a descriptive error.
func (p *PrintOptions) SetOption(key string, val any) error {
	if p == nil {
		return fmt.Errorf("cannot set %q on nil PrintOptions: %w", key, ErrInvalidPrintOption)
	}

	cand := *p
	if err := setPrintOptionField(&cand, key, val); err != nil {
		return err
	}

	if err := cand.Validate(); err != nil {
		return err
	}

	*p = cand

	return nil
}

func setPrintOptionField(p *PrintOptions, key string, val any) error {
	if ptr := intOptionField(p, key); ptr != nil {
		iv, err := asOptionInt(key, val)
		if err != nil {
			return err
		}

		*ptr = iv

		return nil
	}

	if ptr := boolOptionField(p, key); ptr != nil {
		bv, err := asOptionBool(key, val)
		if err != nil {
			return err
		}

		*ptr = bv

		return nil
	}

	return setStringOptionField(p, key, val)
}

func intOptionField(p *PrintOptions, key string) *int {
	switch key {
	case "soft_max_cols":
		return &p.SoftMaxColumns
	case "indentation":
		return &p.Indentation
	case "min_joins_to_separate_in_blocks":
		return &p.MinJoinsToSeparateInBlocks
	case "max_cols_for_single_line_select":
		return &p.MaxColumnsForSingleLineSelect
	case "max_params_for_single_line_function":
		return &p.MaxParamsForSingleLineFunction
	default:
		return nil
	}
}

func boolOptionField(p *PrintOptions, key string) *bool {
	switch key {
	case "newline_before_clause":
		return &p.NewlineBeforeClause
	case "align_logical_with_clauses":
		return &p.AlignLogicalWithClauses
	case "align_trailing_comments":
		return &p.AlignTrailingComments
	case "indent_case_when":
		return &p.IndentCaseWhen
	case "indent_with_clause":
		return &p.IndentWithClause
	case "indent_with_entries":
		return &p.IndentWithEntries
	default:
		return nil
	}
}

func setStringOptionField(p *PrintOptions, key string, val any) error {
	sv, ok := val.(string)
	if !ok {
		return fmt.Errorf("format.%s expects a string, got %T: %w", key, val, ErrInvalidPrintOption)
	}

	if ptr, allowEmpty := printCaseOptionField(p, key); ptr != nil {
		if sv == "" && !allowEmpty {
			return fmt.Errorf("format.%s must be AS_IS, LOWER_CASE, or UPPER_CASE: %w", key, ErrInvalidPrintOption)
		}

		*ptr = PrintCase(sv)

		return nil
	}

	switch key {
	case "column_list_trailing_comma":
		if sv == "" {
			return fmt.Errorf("format.%s must be ALWAYS, NEVER, or AUTO: %w", key, ErrInvalidPrintOption)
		}

		p.ColumnListTrailingComma = When(sv)
	case "create_as_parentheses":
		if sv == "" {
			return fmt.Errorf("format.%s must be ALWAYS, NEVER, or AUTO: %w", key, ErrInvalidPrintOption)
		}

		p.CreateAsParentheses = When(sv)
	case "function_catalog":
		p.FunctionCatalog = FunctionCatalog(sv)
	case "bytes_style":
		if sv == "" {
			return fmt.Errorf("format.%s must be AS_IS, PREFER_SINGLE_QUOTE, or PREFER_DOUBLE_QUOTE: %w", key, ErrInvalidPrintOption)
		}

		p.BytesStyle = StringStyle(sv)
	case "string_style":
		if sv == "" {
			return fmt.Errorf("format.%s must be AS_IS, PREFER_SINGLE_QUOTE, or PREFER_DOUBLE_QUOTE: %w", key, ErrInvalidPrintOption)
		}

		p.StringStyle = StringStyle(sv)
	default:
		return fmt.Errorf("unknown format option %q: %w", key, ErrInvalidPrintOption)
	}

	return nil
}

func printCaseOptionField(p *PrintOptions, key string) (*PrintCase, bool) {
	switch key {
	case "builtin_function_name_style":
		return &p.BuiltinFunctionNameStyle, false
	case "function_name_style":
		return &p.FunctionNameStyle, false
	case "identifier_style":
		return &p.IdentifierStyle, false
	case "keyword_style":
		return &p.KeywordStyle, false
	case "type_style":
		return &p.TypeStyle, false
	case "bool_style":
		return &p.BoolStyle, false
	case "hex_style":
		return &p.HexStyle, false
	case "numeric_style":
		return &p.NumericStyle, false
	case "null_style":
		return &p.NullStyle, false
	case "pseudo_column_style":
		return &p.PseudoColumnStyle, true
	case "table_name_style":
		return &p.TableNameStyle, true
	case "query_parameter_style":
		return &p.QueryParameterStyle, true
	case "system_variable_style":
		return &p.SystemVariableStyle, true
	default:
		return nil, false
	}
}

func asOptionInt(key string, val any) (int, error) {
	switch v := val.(type) {
	case int:
		return v, nil
	case int64:
		return int(v), nil
	default:
		return 0, fmt.Errorf("format.%s expects an integer, got %T: %w", key, val, ErrInvalidPrintOption)
	}
}

func asOptionBool(key string, val any) (bool, error) {
	bv, ok := val.(bool)
	if !ok {
		return false, fmt.Errorf("format.%s expects a boolean, got %T: %w", key, val, ErrInvalidPrintOption)
	}

	return bv, nil
}
