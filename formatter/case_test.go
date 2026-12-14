package formatter_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/formatter"
)

func TestApplyCase(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		text  string
		style formatter.PrintCase
		want  string
	}{
		{"upper", "Select", formatter.UpperCase, "SELECT"},
		{"lower", "SeLeCt", formatter.LowerCase, "select"},
		{"as_is", "SeLeCt", formatter.AsIs, "SeLeCt"},
		{"unspecified", "SeLeCt", formatter.Unspecified, "SeLeCt"},
		{"unknown", "SeLeCt", formatter.PrintCase("UNKNOWN"), "SeLeCt"},
		{"empty", "", formatter.UpperCase, ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, formatter.ApplyCase(tc.text, tc.style))
		})
	}
}

func TestFormatKeyword(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "SELECT", formatter.FormatKeyword("select", nil))
	assert.Equal(t, "IS NOT NULL", formatter.FormatKeyword("IS NOT NULL", &formatter.PrintOptions{}))
	assert.Equal(t, "is not null", formatter.FormatKeyword("IS NOT NULL", &formatter.PrintOptions{KeywordStyle: formatter.LowerCase}))
	assert.Equal(t, "Select", formatter.FormatKeyword("Select", &formatter.PrintOptions{KeywordStyle: formatter.AsIs}))
}

func TestFormatFunctionAndIsBuiltinFunction(t *testing.T) {
	t.Parallel()

	assert.True(t, formatter.IsBuiltinFunction("count"))
	assert.True(t, formatter.IsBuiltinFunction("SAFE.SUBSTR"))
	assert.True(t, formatter.IsBuiltinFunction("safe.net.host"))
	assert.True(t, formatter.IsBuiltinFunction("hll_count.init"))
	assert.False(t, formatter.IsBuiltinFunction("`COUNT`"))
	assert.False(t, formatter.IsBuiltinFunction("my_custom_udf"))
	assert.False(t, formatter.IsBuiltinFunction(""))

	// Default / nil opts: BigQueryCatalog + UpperCase builtin.
	assert.Equal(t, "COUNT", formatter.FormatFunction("count", nil))
	assert.Equal(t, "SAFE.SUBSTR", formatter.FormatFunction("safe.substr", nil))
	assert.Equal(t, "HLL_COUNT.INIT", formatter.FormatFunction("hll_count.init", nil))
	assert.Equal(t, "NET.HOST", formatter.FormatFunction("net.host", nil))
	assert.Equal(t, "MyUDF", formatter.FormatFunction("MyUDF", nil))
	assert.Equal(t, "`count`", formatter.FormatFunction("`count`", nil))
	assert.Empty(t, formatter.FormatFunction("", nil))

	// Unspecified BuiltinFunctionNameStyle with BigQueryCatalog still uses canonical case.
	optsUnspecified := &formatter.PrintOptions{
		FunctionCatalog: formatter.BigQueryCatalog,
	}
	assert.Equal(t, "COUNT", formatter.FormatFunction("count", optsUnspecified))
	assert.Equal(t, "MyUDF", formatter.FormatFunction("MyUDF", optsUnspecified))

	// LowerCase builtin & UpperCase non-builtin.
	optsLowerBuiltin := &formatter.PrintOptions{
		FunctionCatalog:          formatter.BigQueryCatalog,
		BuiltinFunctionNameStyle: formatter.LowerCase,
		FunctionNameStyle:        formatter.UpperCase,
	}
	assert.Equal(t, "safe.substr", formatter.FormatFunction("SAFE.SUBSTR", optsLowerBuiltin))
	assert.Equal(t, "MYUDF", formatter.FormatFunction("MyUDF", optsLowerBuiltin))

	// AsIs builtin preserves original text.
	optsAsIsBuiltin := &formatter.PrintOptions{
		FunctionCatalog:          formatter.BigQueryCatalog,
		BuiltinFunctionNameStyle: formatter.AsIs,
	}
	assert.Equal(t, "CoUnT", formatter.FormatFunction("CoUnT", optsAsIsBuiltin))

	// EmptyCatalog treats built-ins via FunctionNameStyle.
	optsEmptyCatalog := &formatter.PrintOptions{
		FunctionCatalog:   formatter.EmptyCatalog,
		FunctionNameStyle: formatter.LowerCase,
	}
	assert.Equal(t, "count", formatter.FormatFunction("COUNT", optsEmptyCatalog))
}

func TestFormatTypeAndIdentifierAndPseudoColumn(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "INT64", formatter.FormatType("int64", nil))
	assert.Equal(t, "int64", formatter.FormatType("INT64", &formatter.PrintOptions{TypeStyle: formatter.LowerCase}))
	assert.Equal(t, "Int64", formatter.FormatType("Int64", &formatter.PrintOptions{}))
	assert.Equal(t, "`Int64`", formatter.FormatType("`Int64`", nil))
	assert.Empty(t, formatter.FormatType("", nil))

	for _, col := range []string{
		"_PARTITIONDATE",
		"_partitiontime",
		"_Table_Suffix",
		"_dbt_max_partition",
		"_FILE_NAME",
		"_row_timestamp",
	} {
		assert.True(t, formatter.IsPseudoColumn(col), col)
	}
	assert.False(t, formatter.IsPseudoColumn("_other"))
	assert.False(t, formatter.IsPseudoColumn("`_PARTITIONDATE`"))

	assert.Equal(t, "MyCol", formatter.FormatIdentifier("MyCol", nil))
	assert.Equal(t, "`MyCol`", formatter.FormatIdentifier("`MyCol`", &formatter.PrintOptions{IdentifierStyle: formatter.LowerCase}))
	assert.Empty(t, formatter.FormatIdentifier("", nil))

	// PseudoColumnStyle Unspecified falls back to IdentifierStyle.
	optsFallback := &formatter.PrintOptions{
		IdentifierStyle:   formatter.LowerCase,
		PseudoColumnStyle: formatter.Unspecified,
	}
	assert.Equal(t, "_partitiondate", formatter.FormatIdentifier("_PARTITIONDATE", optsFallback))

	// Explicit PseudoColumnStyle overrides IdentifierStyle only for pseudo-columns.
	optsPseudoUpper := &formatter.PrintOptions{
		IdentifierStyle:   formatter.LowerCase,
		PseudoColumnStyle: formatter.UpperCase,
	}
	assert.Equal(t, "_PARTITIONDATE", formatter.FormatIdentifier("_partitiondate", optsPseudoUpper))
	assert.Equal(t, "col_a", formatter.FormatIdentifier("COL_A", optsPseudoUpper))
}

func TestFormatLiterals(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "TRUE", formatter.FormatBool("true", nil))
	assert.Equal(t, "false", formatter.FormatBool("FALSE", &formatter.PrintOptions{BoolStyle: formatter.LowerCase}))
	assert.Equal(t, "True", formatter.FormatBool("True", &formatter.PrintOptions{}))

	assert.Equal(t, "NULL", formatter.FormatNull("null", nil))
	assert.Equal(t, "null", formatter.FormatNull("NULL", &formatter.PrintOptions{NullStyle: formatter.LowerCase}))
	assert.Equal(t, "Null", formatter.FormatNull("Null", &formatter.PrintOptions{}))

	// NumericStyle defaults Unspecified to LowerCase.
	assert.Equal(t, "1.5e-2", formatter.FormatNumeric("1.5E-2", nil))
	assert.Equal(t, "1.5e-2", formatter.FormatNumeric("1.5E-2", &formatter.PrintOptions{}))
	assert.Equal(t, "1.5E-2", formatter.FormatNumeric("1.5e-2", &formatter.PrintOptions{NumericStyle: formatter.UpperCase}))
	assert.Equal(t, "1.5E-2", formatter.FormatNumeric("1.5E-2", &formatter.PrintOptions{NumericStyle: formatter.AsIs}))
	assert.Equal(t, `'\U00000031'`, formatter.FormatNumeric(`'\U00000031'`, nil))
	assert.Equal(t, `'\U0000003E'`, formatter.FormatNumeric(`'\U0000003E'`, nil))
	assert.Equal(t, `'\x31'`, formatter.FormatNumeric(`'\x31'`, &formatter.PrintOptions{NumericStyle: formatter.UpperCase}))
	assert.Equal(t, `'\x3e'`, formatter.FormatNumeric(`'\x3e'`, &formatter.PrintOptions{NumericStyle: formatter.UpperCase}))
	assert.Equal(t, `'\x31E2'`, formatter.FormatNumeric(`'\x31e2'`, &formatter.PrintOptions{NumericStyle: formatter.UpperCase}))
	assert.Equal(t, `r'1.5e2'`, formatter.FormatNumeric(`r'1.5E2'`, nil))
	assert.Equal(t, `r'1.5E2'`, formatter.FormatNumeric(`r'1.5e2'`, &formatter.PrintOptions{NumericStyle: formatter.UpperCase}))

	assert.Equal(t, "0x1A2B", formatter.FormatHex("0X1a2b", nil))
	assert.Equal(t, "0x1a2b", formatter.FormatHex("0X1A2B", &formatter.PrintOptions{HexStyle: formatter.LowerCase}))
	assert.Equal(t, "0x1A2b", formatter.FormatHex("0X1A2b", &formatter.PrintOptions{}))
	assert.Equal(t, "123", formatter.FormatHex("123", nil))
	assert.Equal(t, "0x", formatter.FormatHex("0x", nil))
}

func TestFormatFunctionMixedBackticksAndQualified(t *testing.T) {
	t.Parallel()

	assert.False(t, formatter.IsBuiltinFunction("`SAFE`.COUNTIF"))
	assert.False(t, formatter.IsBuiltinFunction("SAFE.`COUNTIF`"))
	assert.False(t, formatter.IsBuiltinFunction("my_ds.COUNT"))

	optsDefault := formatter.DefaultPrintOptions()
	optsDefault.IdentifierStyle = formatter.LowerCase
	assert.Equal(t, "`SAFE`.COUNTIF", formatter.FormatFunction("`SAFE`.COUNTIF", optsDefault))
	assert.Equal(t, "MyCustomUDF", formatter.FormatFunction("MyCustomUDF", optsDefault))

	optsUpperFn := formatter.DefaultPrintOptions()
	optsUpperFn.FunctionNameStyle = formatter.UpperCase
	assert.Equal(t, "`SAFE`.countif", formatter.FormatFunction("`SAFE`.countif", optsUpperFn))
	assert.Equal(t, "my_ds.`MyUDF`", formatter.FormatFunction("my_ds.`MyUDF`", optsUpperFn))

	optsLowerFn := formatter.DefaultPrintOptions()
	optsLowerFn.FunctionNameStyle = formatter.LowerCase
	assert.Equal(t, "`SAFE`.COUNTIF", formatter.FormatFunction("`SAFE`.COUNTIF", optsLowerFn))
	assert.Equal(t, "MY_DS.`MyUDF`", formatter.FormatFunction("MY_DS.`MyUDF`", optsLowerFn))

	optsLowerFn.FunctionCatalog = formatter.EmptyCatalog
	assert.Equal(t, "net.host", formatter.FormatFunction("NET.HOST", optsLowerFn))
	assert.Equal(t, "Demo.COUNT", formatter.FormatFunction("Demo.COUNT", optsLowerFn))

	optsUpperType := &formatter.PrintOptions{TypeStyle: formatter.UpperCase}
	assert.Equal(t, "MY_DS.`MyType`", formatter.FormatType("my_ds.`MyType`", optsUpperType))
	assert.Equal(t, "`my_ds`.MYTYPE", formatter.FormatType("`my_ds`.MyType", optsUpperType))

	optsLowerType := &formatter.PrintOptions{TypeStyle: formatter.LowerCase}
	assert.Equal(t, "my_ds.`MyType`", formatter.FormatType("MY_DS.`MyType`", optsLowerType))
	assert.Equal(t, "`my_ds`.mytype", formatter.FormatType("`my_ds`.MyType", optsLowerType))

	optsIdent := &formatter.PrintOptions{
		IdentifierStyle:   formatter.LowerCase,
		PseudoColumnStyle: formatter.UpperCase,
	}
	assert.Equal(t, "t._partitiondate", formatter.FormatIdentifier("T._partitiondate", optsIdent))
	assert.Equal(t, "mytbl.`MyCol`", formatter.FormatIdentifier("MyTbl.`MyCol`", optsIdent))
	assert.Equal(t, "`MyTbl`.MyCol", formatter.FormatIdentifier("`MyTbl`.MyCol", optsIdent))
	assert.Equal(t, "`a.b`", formatter.FormatIdentifier("`a.b`", optsIdent))
}

func TestFormatFunctionParityWithFormatterFormat(t *testing.T) {
	t.Parallel()

	cases := []formatter.PrintCase{
		formatter.Unspecified,
		formatter.AsIs,
		formatter.LowerCase,
		formatter.UpperCase,
	}
	catalogs := []formatter.FunctionCatalog{
		formatter.EmptyCatalog,
		formatter.BigQueryCatalog,
	}
	fnNames := []string{
		"MyCustomUDF",
		"my_ds.MyCustomUDF",
		"SAFE.COUNTIF",
		"Safe.CountIf",
		"`SAFE`.COUNTIF",
		"`SAFE`.countif",
		"SAFE.`COUNTIF`",
		"my_ds.`MyUDF`",
		"`my_ds`.MyUDF",
		"HLL_COUNT.INIT",
		"hll_count.init",
	}

	for _, cat := range catalogs {
		for _, identStyle := range cases {
			for _, builtinStyle := range cases {
				for _, fnStyle := range cases {
					opts := formatter.DefaultPrintOptions()
					opts.FunctionCatalog = cat
					opts.IdentifierStyle = identStyle
					opts.BuiltinFunctionNameStyle = builtinStyle
					opts.FunctionNameStyle = fnStyle
					opts.KeywordStyle = formatter.UpperCase

					for _, fnName := range fnNames {
						formatted, err := formatter.Format(fmt.Sprintf("SELECT %s(1)", fnName), opts)
						require.NoError(t, err, "cat=%q ident=%q builtin=%q fn=%q name=%q", cat, identStyle, builtinStyle, fnStyle, fnName)

						want := fmt.Sprintf("SELECT %s(1)\n", formatter.FormatFunction(fnName, opts))
						assert.Equal(t, want, formatted, "cat=%q ident=%q builtin=%q fn=%q name=%q", cat, identStyle, builtinStyle, fnStyle, fnName)
					}

					// Also verify TVF calls match FormatFunction.
					tvfFormatted, err := formatter.Format("SELECT 1 FROM MyCustomUDF(1)", opts)
					require.NoError(t, err)
					assert.Equal(t, fmt.Sprintf("SELECT 1\n  FROM %s(1)\n", formatter.FormatFunction("MyCustomUDF", opts)), tvfFormatted)
				}
			}
		}
	}
}

func TestFormatTypeParityWithFormatterFormat(t *testing.T) {
	t.Parallel()

	cases := []formatter.PrintCase{
		formatter.Unspecified,
		formatter.AsIs,
		formatter.LowerCase,
		formatter.UpperCase,
	}
	typeNames := []string{
		"Int64",
		"my_ds.MyType",
		"`my_ds`.MyType",
		"my_ds.`MyType`",
	}
	extractParts := []string{
		"DaY",
		"IsoYear",
	}

	for _, identStyle := range cases {
		for _, typeStyle := range cases {
			opts := formatter.DefaultPrintOptions()
			opts.IdentifierStyle = identStyle
			opts.TypeStyle = typeStyle
			opts.KeywordStyle = formatter.UpperCase

			for _, typeName := range typeNames {
				formatted, err := formatter.Format(fmt.Sprintf("SELECT CAST(1 AS %s)", typeName), opts)
				require.NoError(t, err, "ident=%q type=%q name=%q", identStyle, typeStyle, typeName)

				want := fmt.Sprintf("SELECT CAST(1 AS %s)\n", formatter.FormatType(typeName, opts))
				assert.Equal(t, want, formatted, "ident=%q type=%q name=%q", identStyle, typeStyle, typeName)
			}

			for _, part := range extractParts {
				formatted, err := formatter.Format(fmt.Sprintf("SELECT EXTRACT(%s FROM DATE '2026-01-01')", part), opts)
				require.NoError(t, err, "ident=%q type=%q part=%q", identStyle, typeStyle, part)

				want := fmt.Sprintf("SELECT EXTRACT(%s FROM DATE '2026-01-01')\n", formatter.FormatType(part, opts))
				assert.Equal(t, want, formatted, "ident=%q type=%q part=%q", identStyle, typeStyle, part)
			}
		}
	}
}

func TestFormatIdentifierParityWithFormatterFormat(t *testing.T) {
	t.Parallel()

	cases := []formatter.PrintCase{
		formatter.Unspecified,
		formatter.AsIs,
		formatter.LowerCase,
		formatter.UpperCase,
	}
	identifiers := []string{
		"MyCol",
		"`MyCol`",
		"_partitiondate",
		"t._partitiondate",
		"MyTbl.`MyCol`",
		"`MyTbl`.MyCol",
	}

	for _, identStyle := range cases {
		for _, pseudoStyle := range cases {
			opts := formatter.DefaultPrintOptions()
			opts.IdentifierStyle = identStyle
			opts.PseudoColumnStyle = pseudoStyle
			opts.KeywordStyle = formatter.UpperCase

			for _, ident := range identifiers {
				formatted, err := formatter.Format("SELECT "+ident, opts)
				require.NoError(t, err, "identStyle=%q pseudoStyle=%q ident=%q", identStyle, pseudoStyle, ident)

				want := fmt.Sprintf("SELECT %s\n", formatter.FormatIdentifier(ident, opts))
				assert.Equal(t, want, formatted, "identStyle=%q pseudoStyle=%q ident=%q", identStyle, pseudoStyle, ident)
			}
		}
	}
}

// TestIsBuiltinFunctionDoesNotAllocate guards the catalog lookup that lint
// rules run per function call: folding the name must not allocate.
func TestIsBuiltinFunctionDoesNotAllocate(t *testing.T) {
	allocs := testing.AllocsPerRun(100, func() {
		_ = formatter.IsBuiltinFunction("IFNULL")
		_ = formatter.IsBuiltinFunction("Coalesce")
		_ = formatter.IsBuiltinFunction("NOT_A_FUNCTION")
	})
	assert.Zero(t, allocs)
}

// TestNumericStringLiteralEscapesPreserved guards against regression of C3:
// formatting NUMERIC/BIGNUMERIC string literals must never corrupt backslash
// escape sequences (\U, \u, \x) under LowerCase or UpperCase NumericStyle.
func TestNumericStringLiteralEscapesPreserved(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		in    string
		style formatter.PrintCase
		want  string
	}{
		{
			name:  "default lowercase preserves \\U escape",
			in:    `SELECT NUMERIC '\U00000031'`,
			style: formatter.LowerCase,
			want:  "SELECT NUMERIC '\\U00000031'\n",
		},
		{
			name:  "uppercase preserves \\x escape",
			in:    `SELECT NUMERIC '\x31'`,
			style: formatter.UpperCase,
			want:  "SELECT NUMERIC '\\x31'\n",
		},
		{
			name:  "uppercase preserves \\x hex digit e while folding exponent",
			in:    `SELECT NUMERIC '\x31e2'`,
			style: formatter.UpperCase,
			want:  "SELECT NUMERIC '\\x31E2'\n",
		},
		{
			name:  "lowercase preserves \\u hex digit E while folding exponent",
			in:    `SELECT BIGNUMERIC '\u0031E+5'`,
			style: formatter.LowerCase,
			want:  "SELECT BIGNUMERIC '\\u0031e+5'\n",
		},
		{
			name:  "uppercase preserves raw string prefix while folding exponent",
			in:    `SELECT NUMERIC r'1.5e2'`,
			style: formatter.UpperCase,
			want:  "SELECT NUMERIC r'1.5E2'\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			opts := formatter.DefaultPrintOptions()
			opts.NumericStyle = tc.style

			got, err := formatter.Format(tc.in, opts)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)

			got2, err := formatter.Format(got, opts)
			require.NoError(t, err)
			assert.Equal(t, got, got2, "must be idempotent")
		})
	}
}
