package formatter

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang"
	"github.com/paulourio/bqlang/extensions"
	"github.com/paulourio/bqlang/internal/syntax"
	"github.com/paulourio/bqlang/internal/wasm"
)

var defaultParserOptions = sync.OnceValue(bqlang.DefaultParserOptions)

// SQLFormatter formats GoogleSQL and BigQuery scripts using configurable parser and print options.
type SQLFormatter struct {
	Logger        *log.Logger
	PrintOptions  *PrintOptions
	ParserOptions *googlesql.ParserOptions
	WarningFunc   func(string)
}

// Option configures a SQLFormatter instance.
type Option func(*SQLFormatter)

// NewBigQueryFormatter creates a SQLFormatter configured with the given functional options.
func NewBigQueryFormatter(options ...Option) *SQLFormatter {
	f := &SQLFormatter{}

	for _, apply := range options {
		apply(f)
	}

	return f
}

// WithParserOptions overrides the GoogleSQL ParserOptions used by SQLFormatter.
func WithParserOptions(p *googlesql.ParserOptions) Option {
	return func(f *SQLFormatter) {
		f.ParserOptions = p
	}
}

// WithPrintOptions overrides the PrintOptions used by SQLFormatter.
func WithPrintOptions(p *PrintOptions) Option {
	return func(f *SQLFormatter) {
		f.PrintOptions = p
	}
}

// WithLogger attaches a debug trace logger to SQLFormatter.
func WithLogger(logger *log.Logger) Option {
	return func(f *SQLFormatter) {
		f.Logger = logger
	}
}

// WithWarningFunc registers a callback invoked for non-fatal formatting
// warnings such as invalid `-- bqlang: format.*` directives that fall back to
// the base configuration.
func WithWarningFunc(fn func(string)) Option {
	return func(f *SQLFormatter) {
		f.WarningFunc = fn
	}
}

// utf8BOM is the UTF-8 byte order mark some Windows editors write at the
// start of a file; GoogleSQL rejects it as an illegal input character.
const utf8BOM = "\uFEFF"

// Format parses and formats input according to f's configured options.
// A leading UTF-8 byte order mark is kept out of the parser and restored on
// the output, so formatting never changes a file's encoding marker.
func (f *SQLFormatter) Format(input string) (string, error) {
	return f.format(input, 0)
}

const maxOutputBytes = 64 << 20

// Abort the recursive printer at the point where padding would exceed the
// budget. Only format catches this sentinel, so no partial SQL escapes.
type outputLimitExceeded struct{}

func checkOutputSize(used, extra int) {
	if extra < 0 || extra > maxOutputBytes-used {
		panic(outputLimitExceeded{})
	}
}

// format is Format with indent markers for runs of at least indentMinRun
// spaces (see indent.go); 0 selects the default. Tests lower it to run
// every case through the markers.
func (f *SQLFormatter) format(input string, indentMinRun int) (output string, err error) {
	defer func() {
		if r := recover(); r != nil {
			if _, ok := r.(outputLimitExceeded); !ok {
				panic(r)
			}

			output, err = "", fmt.Errorf("Format: output exceeds %d bytes", maxOutputBytes)
		}
	}()

	if opts := f.PrintOptions; opts != nil && (opts.Indentation < 0 || opts.Indentation > MaxIndentation) {
		return "", opts.validateCounts()
	}
	if err = syntax.CheckSourceSize(len(input)); err != nil {
		return input, err
	}
	body := input
	for strings.HasPrefix(body, utf8BOM) {
		body = body[len(utf8BOM):]
	}

	output, err = f.formatBody(body, indentMinRun)
	if len(body) == len(input) {
		return output, err
	}
	if err != nil {
		return input, err
	}

	prefix := input[:len(input)-len(body)]
	checkOutputSize(len(output), len(prefix))

	return prefix + output, nil
}

func (f *SQLFormatter) formatBody(input string, indentMinRun int) (string, error) {
	if strings.TrimSpace(input) == "" {
		return "", nil
	}

	if err := bqlang.Init(); err != nil {
		return input, fmt.Errorf("Format: %w", err)
	}

	opts := f.PrintOptions
	if opts == nil {
		opts = DefaultPrintOptions()
	}

	comms, elems, extErr := extensions.ExtractAll(input)
	if extErr != nil {
		f.warn("Failed to parse extensions: ", extErr)

		return input, fmt.Errorf("Format: %w", extErr)
	}

	var placeholders *templatePlaceholders

	inputOriginal := input
	if len(elems) > 0 {
		placeholders = newTemplatePlaceholders(input)
		input, comms = placeholders.ApplyAllWithComments(input, elems, comms)
	}

	dirPlan, opts, skipped := f.prepareDirectivePlan(input, opts)
	if skipped {
		return inputOriginal, nil
	}

	if f.Logger != nil {
		f.log(strings.Repeat("\n", 4))
		f.log("# BigQuery Format\n\n")
		f.log("## Options")

		if dopts, merr := json.MarshalIndent(opts, "", "  "); merr == nil {
			f.log(string(dopts) + "\n\n")
		}
	}

	sentinels := newFormatSentinels(input, indentMinRun)

	rawPrinted, printErr, err := f.parseAndPrint(inputOriginal, input, comms, elems, placeholders, opts, sentinels, dirPlan)
	if err != nil {
		return "", err
	}

	if strings.TrimSpace(rawPrinted) == "" && printErr == nil {
		return "", errors.New("Format: no printable SQL in non-whitespace input")
	}

	result := sentinels.indent.expand(rawPrinted)
	result = alignTrailingComments(result, sentinels.trailingComment)

	result = strings.ReplaceAll(result, sentinels.trailingComment, "")
	result = strings.ReplaceAll(result, sentinels.unalignedLineComment, "")
	result = strings.ReplaceAll(result, "\v", "") + "\n"
	result = strings.ReplaceAll(result, sentinels.lineBreak, "\n")
	result = rowsTrimRight(result)
	// Restore multi-line literal newlines and escaped control bytes AFTER
	// rowsTrimRight and tabwriter cleanup so literal bytes are preserved verbatim.
	result = strings.ReplaceAll(result, sentinels.literalLineBreak, "\n")
	result = strings.ReplaceAll(result, sentinels.verticalTab, "\v")
	result = strings.ReplaceAll(result, sentinels.horizontalTab, "\t")
	result = strings.ReplaceAll(result, sentinels.formFeed, "\f")
	result = strings.ReplaceAll(result, sentinels.tabwriterEscape, "\xff")

	f.log("## Formatted print\n\n")
	f.logf("```\n%s\n```\n\n", result)

	reverted := placeholders.RevertAll(result)

	if reverted != result {
		f.log("## Result with template elements re-inserted\n\n")
		f.logf("```\n%s\n```\n\n", reverted)
	}

	checkOutputSize(len(reverted), 0)

	return reverted, printErr
}

// parseAndPrint holds the process-wide WASM lock across ParseScript and AST
// traversal so external Format callers stay synchronized with embedded bqpls.
func (f *SQLFormatter) parseAndPrint(
	inputOriginal, input string,
	comms []*extensions.Comment,
	elems []*extensions.TemplateElement,
	placeholders *templatePlaceholders,
	opts *PrintOptions,
	sentinels *formatSentinels,
	dirPlan *formatDirectives,
) (printed string, printErr, fatalErr error) {
	defer wasm.MaybeReclaim(len(input))

	var out string
	var pErr error

	_, err := wasm.WithLockErr(func() (struct{}, error) {
		parserOpts := f.ParserOptions
		if parserOpts == nil {
			parserOpts = defaultParserOptions()
		}

		parsed, parseErr := googlesql.ParseScript(
			input,
			parserOpts,
			bqlang.DefaultErrorMessageOptions(),
		)
		if parseErr != nil {
			f.errorf("Failed to ParseScript: %v", parseErr)

			return struct{}{}, fmt.Errorf("Format: ParseScript: %w", parseErr)
		}

		root, scriptErr := parsed.Script()
		if scriptErr != nil {
			return struct{}{}, fmt.Errorf("Format: Script: %w", scriptErr)
		}

		erasedInput := extensions.EraseComments(input, comms)
		f.logDebugInputs(root, inputOriginal, input, erasedInput, elems)

		tree := newTreeCache()
		tree.erasedInput = erasedInput
		// A comment can survive printing even when the parser silently
		// dropped all other input, such as an isolated backspace.
		if list := tree.child(root, 0); (!nodeDefined(list) || tree.numChildren(list) == 0) && strings.TrimSpace(erasedInput) != "" {
			return struct{}{}, errors.New("Format: no printable SQL in non-whitespace input")
		}
		tracker := newStartLocationTracker(input, root, tree)
		errs := &errorQueue{}

		p := &printer{
			fmt: &formatterState{
				opts:      opts,
				comments:  &commentsQueue{comms},
				sentinels: sentinels,
				maxLength: opts.SoftMaxColumns,
			},
			input:         input,
			inputOriginal: inputOriginal,
			placeholders:  placeholders,
			erasedInput:   erasedInput,
			tracker:       tracker,
			logger:        f.Logger,
			errs:          errs,
			tree:          tree,
			directives:    dirPlan,
		}

		p.accept(root, printerData{})
		p.fmt.FlushLine()

		if len(p.fmt.comments.comments) > 0 {
			p.println("")
			p.fmt.flushCommentsUpTo(len(input))
		}

		out = p.unnest()
		pErr = errs.err

		return struct{}{}, nil
	})
	if err != nil {
		return "", nil, err
	}

	return out, pErr, nil
}

func (f *SQLFormatter) logDebugInputs(
	root *googlesql.ASTScript,
	inputOriginal string,
	input string,
	erasedInput string,
	elems []*extensions.TemplateElement,
) {
	if f.Logger == nil {
		return
	}

	if ds, derr := root.DebugString(100); derr == nil {
		f.log("## Input AST\n\n")
		f.logf("```\n%s\n```\n", ds)
	}

	f.log("## Input\n\n")
	f.logf("```\n%s\n```\n", inputOriginal)

	f.log("## Preprocessed\n\n")
	f.logf("```\n%s\n```\n\n", input)

	f.log("## Template Elements")

	for i, e := range elems {
		f.logf("Element %d: %#v", i+1, e)
	}

	f.log("## Pre-processed input without comments\n\n")
	f.logf("```\n%s\n```\n\n", erasedInput)
}

func (f *SQLFormatter) log(msg string, keyvals ...any) {
	if f.Logger == nil {
		return
	}

	args := append([]any{msg}, keyvals...)
	f.Logger.Print(args...)
}

func (f *SQLFormatter) logf(format string, args ...any) {
	if f.Logger == nil {
		return
	}

	f.Logger.Printf(format, args...)
}

func (f *SQLFormatter) errorf(format string, args ...any) {
	f.logf("[ERROR] "+format, args...)
}

func (f *SQLFormatter) warn(msg string, keyvals ...any) {
	f.log("[WARN] "+msg, keyvals...)
}

// Format formats script using opts (or DefaultPrintOptions when opts is nil).
func Format(script string, opts *PrintOptions) (string, error) {
	bqf := NewBigQueryFormatter(WithPrintOptions(opts))

	return bqf.Format(script)
}

func (f *SQLFormatter) prepareDirectivePlan(input string, opts *PrintOptions) (*formatDirectives, *PrintOptions, bool) {
	dirPlan := resolveFormatDirectives(input, input, opts)
	if dirPlan == nil {
		return nil, opts, false
	}

	for _, w := range dirPlan.warnings {
		f.warn(w)
		if f.WarningFunc != nil {
			f.WarningFunc(w)
		}
	}

	if dirPlan.skipFile {
		return dirPlan, opts, true
	}

	if dirPlan.fileOpts != nil {
		opts = dirPlan.fileOpts
	}

	return dirPlan, opts, false
}

func rowsTrimRight(s string) string {
	rows := strings.Split(s, "\n")

	for i, row := range rows {
		rows[i] = strings.TrimRight(row, " ")
	}

	return strings.Join(rows, "\n")
}
