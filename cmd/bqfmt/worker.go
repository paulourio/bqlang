package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"

	"github.com/paulourio/bqlang/formatter"
	"github.com/paulourio/bqlang/internal/workerpool"
)

// formatWorkerRole names bqfmt's worker processes.
const formatWorkerRole = "bqfmt-format"

// maxAutoParsers caps the number of parsers -workers 0 picks.
const maxAutoParsers = 8

type formatRequest struct {
	Input   string                  `json:"input"`
	Options *formatter.PrintOptions `json:"options"`
}

// formatResponse is the outcome of formatChecked. Stage names the step that
// failed; it is empty on success.
type formatResponse struct {
	Result   string   `json:"result,omitempty"`
	Warnings []string `json:"warnings,omitempty"`
	Stage    string   `json:"stage,omitempty"`
	Err      string   `json:"err,omitempty"`
}

const (
	stageFormat     = "format"
	stageReformat   = "reformat"
	stageIdempotent = "idempotent"
)

// formatChecked formats input and checks that formatting the result again
// changes nothing. logger, when non-nil, receives the first pass's trace.
func formatChecked(input string, opts *formatter.PrintOptions, logger *log.Logger) formatResponse {
	var warnings []string

	fmtOpts := []formatter.Option{
		formatter.WithPrintOptions(opts),
		formatter.WithWarningFunc(func(msg string) {
			warnings = append(warnings, msg)
		}),
	}
	if logger != nil {
		fmtOpts = append(fmtOpts, formatter.WithLogger(logger))
	}

	f := formatter.NewBigQueryFormatter(fmtOpts...)

	result, err := f.Format(input)
	if err != nil {
		return formatResponse{Stage: stageFormat, Err: err.Error(), Warnings: warnings}
	}

	f.Logger = nil
	f.WarningFunc = nil

	again, err := f.Format(result)
	if err != nil {
		return formatResponse{Stage: stageReformat, Err: err.Error(), Warnings: warnings}
	}

	if result != again {
		return formatResponse{Stage: stageIdempotent, Warnings: warnings}
	}

	return formatResponse{Result: result, Warnings: warnings}
}

// err returns the error processFile reports for r, with the same text
// whether formatting ran in this process or in a worker.
func (r formatResponse) err(filename string) error {
	switch r.Stage {
	case "":
		return nil
	case stageFormat:
		return fmt.Errorf("%s: cannot format input: %w", filename, errors.New(r.Err))
	case stageReformat:
		return fmt.Errorf("%s: re-formatting failed: %w", filename, errors.New(r.Err))
	default:
		return fmt.Errorf("%s: formatting is not idempotent", filename)
	}
}

// handleFormatRequest decodes a formatRequest, formats it and encodes the
// formatResponse. Worker processes and this process's own slot both run it.
func handleFormatRequest(req []byte) []byte {
	var (
		r    formatRequest
		resp formatResponse
	)

	if err := json.Unmarshal(req, &r); err != nil {
		resp = formatResponse{Stage: stageFormat, Err: "decode worker request: " + err.Error()}
	} else {
		resp = formatChecked(r.Input, r.Options, nil)
	}

	b, err := json.Marshal(resp)
	if err != nil {
		b, _ = json.Marshal(formatResponse{Stage: stageFormat, Err: "encode worker response: " + err.Error()})
	}

	return b
}

// serveFormatWorker answers format requests from in until it closes.
func serveFormatWorker(in io.Reader, out, stderr io.Writer) int {
	if err := workerpool.Serve(in, out, handleFormatRequest); err != nil {
		fmt.Fprintf(stderr, "bqfmt worker: %v\n", err)

		return 1
	}

	return 0
}

// format formats on whichever parser frees first: this process's own,
// through the pool's local slot, or a worker's. Without a pool, or when the
// pool cannot run the request, it formats here.
func (c *cliRunner) format(input string, opts *formatter.PrintOptions) formatResponse {
	if err := c.ctxErr(); err != nil {
		return formatResponse{Stage: stageFormat, Err: err.Error()}
	}

	if c.pool == nil {
		return formatChecked(input, opts, nil)
	}

	ctx := c.ctx
	if ctx == nil {
		ctx = context.Background()
	}

	req, err := json.Marshal(formatRequest{Input: input, Options: opts})
	if err == nil {
		if b, callErr := c.pool.Call(ctx, req); callErr == nil {
			var resp formatResponse
			if json.Unmarshal(b, &resp) == nil {
				return resp
			}
		} else if ctx.Err() != nil {
			return formatResponse{Stage: stageFormat, Err: ctx.Err().Error()}
		}
	}

	return formatChecked(input, opts, nil)
}
