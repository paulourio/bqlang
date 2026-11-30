# Open Work

This file is the one list of open work in bqlang. Delivered work, measurements and the reasoning behind past decisions stay in [`bqlint-roadmap.md`](bqlint-roadmap.md) §7. When an item lands, delete it here and record it in `CHANGELOG.md`; a deferred item keeps its reason in the entry.

Items are grouped by area and ordered within each group, most urgent first. Each one ends with the condition that closes it.

## Correctness

- [ ] **`ML.PREDICT` output columns of other model types.** The `ML.PREDICT` function types its `predicted_*` columns for regression, classification and k-means models, whether the script trains them (`catalog/script_models.go`) or `models.get` describes them (`catalog/model_fetch.go`). Other model types keep the approximation, which hides a misspelled name placed after a predicted column: PCA, autoencoder, matrix factorization, ARIMA, imported (TensorFlow, ONNX, XGBoost) and remote models. Their outputs differ by type (`docs/bigqueryml/bigqueryml-syntax-predict.md`) and each needs a model trained in BigQuery to confirm its schema, as `catalog/predict.go` records for the three families done. Done when each such type either returns typed columns or is listed as out of scope.

## Performance

- [ ] **Editor CPU per keystroke.** Two steps remain:
  1. Incremental semantic tokens, about 18% of keystroke CPU in bqui's profile.
  2. Publishing only changed cost and diagnostics. This is a protocol change that bqui should agree to.

  The snapshot now computes its cost summary once (`e9f80a5`, keyed by `catalog.DryRunVersion`), and a pass reads only each statement's own missed tables (`2d4f042`). The benchmark `BenchmarkEditorKeystrokeSequence` runs bqui's per-keystroke requests: the edit, a catalog update, diagnostics, cost, code lenses and the outline. The pinned A/B of 2026-11-29 (roadmap §7.2) measured `2d4f042` at −67.5% on that sequence at 3,000 statements, and no significant change for `e590e2a`, `349f3d9` and `e9f80a5`. The outline gain of `e590e2a` stays unmeasured, because the sequence's catalog update re-analyzes every statement that missed a table and that re-analysis dominated the sequence before `2d4f042`. Measuring it needs a sequence variant without the catalog update, run on `e590e2a^` and `e590e2a`.

  The CPU gains of the profiling pass that removed whole-document work from per-request paths (`2c9e1d2` through `6ae5684`) are measured in roadmap §7.2.

  Done when each step has an A/B on a pinned idle P-core.
- [ ] **Timings pending a quiet host.** Three changes of 2026-11-29 have instruction counts, from `perf stat -e cpu_core/instructions/u` on a pinned P-core, but no timing yet. Done when each has a pinned A/B against the commit before it that shows the gain or no change.
  - The incremental rescan (`syntax.RescanEdit`): a keystroke on `BenchmarkEditorLargeDocument/stmts=3000` runs 368.9 instead of 398.2 million instructions (−7.4%), and `BenchmarkEditorKeystrokeSequence/stmts=3000` 671.1 instead of 712.9 million. Still whole-document per keystroke on a 280 KB file: the trigger mask (about 6.6 million instructions), the statement split (8.8 million) and the line index (5.1 million).
  - Case-folded keyword checks without allocation (`foldkey.Upper` in the statement splitter and semantic tokens, `syntax.ContainsFoldASCII` in `BQG004`): a keystroke on `BenchmarkEditorLargeDocument/stmts=3000` runs 357.8 instead of 368.4 million instructions (−2.9%) and 127,425 instead of 151,426 allocations.
  - The formatter's cache of node ranges (`formatter/nodespans.go`): `BenchmarkFormatLargeScript` runs 391.6 instead of 441.7 million instructions (−11.4%) and `BenchmarkFormatComplexQuery` 19.6 instead of 21.8 million.

  ```bash
  go test -run '^$' -bench 'BenchmarkEditor(LargeDocument|KeystrokeSequence)/(stmts=3000|jinja)' -count=10 ./internal/analysis/
  go test -run '^$' -bench 'BenchmarkFormat' -count=10 ./formatter/
  ```
- [ ] **Cross the WASM boundary less often (to investigate).** Profiles on 2026-11-29 found two places where much of the time goes to moving a parse tree out of the WASM module rather than to parsing it:
  1. The linter builds its flat tree (`sqlir.ExtractFlatASTLocked`) from the text that `ASTNodeBase.DebugString` writes inside the module. That took 28% of `LinterEndToEnd/all` on the typical, script50 and wide500 inputs, 21% in `DebugString` alone, against 48.5% for the parse.
  2. The formatter asks the module about one node at a time: `GetLocationString` took 17.9% of `BenchmarkFormatComplexQuery` and `BenchmarkFormatLargeScript`, `Child` 16.7% and `Parent` 10.1%, against 20.4% for `ParseScript`. Each call encodes a protobuf request and returns a new Go wrapper, so repeated questions about one node are not cached, and the location tracker (`newStartLocationTracker`) walks every node once more before printing starts.

  The formatter asked for each node's range about three times; it now caches ranges for the run, keyed by the node's WASM address, which reflection reads from go-googlesql's unexported handle field (`formatter/nodespans.go`), and formats with about 11% fewer instructions. Still open: a compact binary export of the tree in one call for the linter, which needs a change in go-googlesql, and the formatter's `Child` and `Parent` calls, about 1.6 and 1.2 per node on `BenchmarkFormatLargeScript`'s input. Done when each option is either kept with a pinned A/B, with the golden and corpus tests unchanged, or dropped with its measured reason.
- [ ] **Pre-filters for rules that have none (to investigate).** The scanner's trigger mask and the node kinds present let `ASTDispatcher.PruneStatement` skip a rule whose required tokens or kinds a statement lacks, but many rules declare neither. Of 68 AST rules, 33 require tokens, 8 require node kinds and 32 require neither; of 31 statement rules, 13 require tokens. Linting the 61 corpus files with every rule on, a statement ran 36 AST rules after pruning and 14 statement rules, and got 1.4 findings, so more than 97% of rule runs found nothing. Rule execution is about 11% of `bqlint` on ordinary files and 18% of an editor keystroke, which bounds the gain; the trigger mask has 21 unused bits for new triggers. Start with the costliest unfiltered rules, from `BenchmarkPerRule` against its `_noop` case. A wrong pre-filter drops findings without a trace, so each one needs a test in which the rule fires, and a corpus run with every rule on must give the same findings before and after. Done when the costliest unfiltered rules have a pre-filter with those checks and a pinned A/B on `BenchmarkLinterEndToEnd/all` shows the gain, or a measured reason to stop is recorded here.
- [ ] **Word-at-a-time byte loops (to investigate).** A few byte loops could test 8 bytes at a time in a `uint64`. Each took 1–4% of an editor profile on 2026-11-29:
  - the scanner's token loops (`extractScannerTokens`, `scanner.emit`), about 4% of a keystroke;

  Done when each loop is kept with a pinned A/B that shows its gain, or is dropped.
- [ ] **Formatter bytes on deep nesting.** Every nesting level renders its subtree to a string, realigns it with `alignNested`, and prefixes each line with `\v` (`printer.unnestWithDepth`), so each level copies its subtree's indentation as real spaces. The output itself grows with the square of the depth, because each level indents the lines below it; bytes allocated grow with its cube. Doubling the depth from 80 to 160 multiplies output by 3.85 and allocations by 6.8, and bytes allocated per output byte rise from 591 to 1,038 for a searched `CASE`. Scalar subqueries (663 to 1,221) and array literals (698 to 1,272) behave the same, so the fix belongs in the printer, not in `case.go`. Lazy indentation would keep leading padding as a count in `formatterState` and expand it once at the end. Every width computation and string inspection of nested text (57 sites outside `print_literal.go`) would have to read that count. Done when bytes allocated per output byte stay flat as depth doubles, tested in `formatter/scaling_test.go`, with the golden tests unchanged.
- [ ] **Parser pool follow-ups.**
  - `bqlint --resolve` still lints in one process. Analysis needs the instance that parsed a statement, and it needs the script's temp tables and variables.
  - Past 6 parsers, a cold `bqlint` run gains little, because the parent's walk, cache and output are serial.
  - In the formatter, most of the time spent inside the parser lock goes to go-googlesql resolving each child node's Go type (`resolveTypeName`). Only an upstream change can remove it.

  Done when `--resolve` runs in workers, or a measured reason to keep it serial is recorded in the roadmap.

## Test hygiene

- [ ] **Intermittent `internal/analysis` failure under `-race`.** On 2026-11-29, `go test -race -count=1 ./internal/analysis/` failed once in 14 runs on a host saturated by other sessions; the 13 others passed, and its output was not kept. A later full run failed in `TestBacktickQualifiedTableColdAsyncFetchCompletion`, from a race between a background fetch and completion's retry, fixed in `64d6119`; the first failure may have been the same one. Done when a failing run's output names the test and the cause is fixed, or 50 consecutive runs on a quiet host pass:

  ```bash
  for i in $(seq 50); do go test -race -count=1 ./internal/analysis/ > run$i.txt 2>&1 || { echo "run $i failed"; break; }; done
  ```

## Verification against BigQuery

- [ ] **Per-call billing of AI inference (`BQM002`).** The test `TestBigQueryVerify` (`go test -tags bigquery_verify ./e2e/...`) checks every other engine claim of the rule pages. `BQM002` says that `AI.GENERATE`, `AI.EMBED` and the `ML.GENERATE_*` functions call the model once per input row and bill per call, and its page cites no source. Checking it needs a Vertex AI remote model and a Cloud resource connection, and runs paid model calls. Done when the verification runs it on a few rows, or the page cites Google's pricing documentation for the claim.

## Pending in the bigquery-googlesql skill

These changes go in the `agydocs` repository, whose examples bqlang's corpus test mirrors.

- [ ] **Concurrent-transaction behavior.** The skill page `references/dml_and_transactions.md` §5.3 says the first transaction to run `COMMIT TRANSACTION` wins. In a run on 2026-11-28, the second of two scripts updating one row was aborted at its `UPDATE`, not at `COMMIT`, with "Transaction is aborted due to concurrent update … Blocking job: …". The test `TestBigQueryVerify` checks this on every run ("BQC004: the losing transaction of two is aborted at its UPDATE"), and confirmed it again on 2026-11-29. Done when §5.3 describes what BigQuery does, checked against a run.

## Requested by bqui

- [ ] **bqui sends `omitColumns`.** v1.7.0 ships the request parameter `omitColumns` of `bqpls/documentTables` and a reply bound of 20,000 columns and 8 MiB of column names and descriptions (`lsp/PROTOCOL.md` §3.5). Done when bqui's Workbooks sidebar sends `omitColumns`.
- [ ] **bqui adopts the Settings window API.** bqui's Settings window (planned 2026-11-29 in bqui `docs/settings-window.md`) has User, Library and Workbook tabs, one per configuration file, and needs four pieces (`docs/config.md` §3 and §8):
  - `bqconfig.Schema()`, one entry per key with a title, a description, a kind, enum values, a minimum, a default and a combine rule, and `Setting.Validate`, which checks a value through the decoder. The `[lint]` JSON Schema takes its descriptions from it and is unchanged.
  - `Loader.Explain(filename, billingProject)`, the effective value of each key and the file that supplied it.
  - `CheckFile(path, data)`, every problem of one file with its key, line and column.
  - `bqconfig.MaxFileBytes`, the exported 1 MiB limit.

  v1.8.0 ships them. Done when bqui's writes use `MaxFileBytes`. A selector that names no rule, such as `select = ["NOPE"]`, passes `Validate` and `CheckFile`, because the decoder does not see the rule registry; `bqlint` reports it at run time.

## Pending verification in bqui

These checks run in the bqui repository against a release after `v1.3.0`.

- [ ] **Completion `textEdit`.** bqui's smoke harness has not yet run the typed-prefix fix (`bc7d02b`).
- [ ] **WASM memory bound.** bqui's `make vm-profile` should confirm that parser memory levels off after `6fa11bf`.

## Lower priority

- [ ] **Stored procedure signatures.** The catalog fetches tables and models but not routines, so a stored procedure the script does not create gets a stub that takes the call's arguments: the arguments are checked, but a misspelled procedure name, or a wrong argument count or type, is not reported. Done when routines are fetched (`routines.get`, through a bounded fetch queue like the one for models in `catalog/model_fetch.go`) and a `CALL` is checked against the procedure's declared arguments, with a test for each of a missing procedure, a wrong count and a wrong type.

## Deferred

- **Callers of a function whose `CREATE` fails.** Such a function, without a `RETURNS` type, is opaque to its callers: its result type cannot be inferred from a body that does not analyze. BigQuery rejects the script at that `CREATE`, which is reported, and a caller's errors outside the clauses where the placeholder type can cause them are reported too, as for `ANY TYPE` functions.
- **Per-statement lint cache.** The LSP engine could key each statement's findings on a hash of its text, so a keystroke re-lints only the edited statement. The gain is small. In `BenchmarkEditorLargeDocument`, statement rules take about 3 of 34 ms per keystroke at 3,000 statements, and all lint work takes about 10 ms. The key would also have to cover the resolved rule table, the catalog generation and the script context (temp tables, declared variables). Whole-file lexical rules, script rules, Jinja branch rules and suppression filtering would still run on every keystroke. A key built from the parsed AST is rejected for three reasons: it needs the parse it would save, it ignores the tokens and comments that lexical rules and `noqa` read, and it leaves cached offsets wrong after whitespace edits.
- **Statement-cache key that ignores indentation.** bqui deferred this key because it conflicts with lint rules that read indentation.
- **SIMD through `simd/archsimd`.** Go 1.27's vector package builds only with `GOEXPERIMENT=simd`, only on amd64, and its API may still change. bqlang is a library that bqui and `go install` users build with default settings, so the package would need a build tag and a fallback, and those default builds would never use it. Word-at-a-time code on `uint64` works in every build. Where bqlint and bqfmt spend most of their time, 57–77% in a 2026-11-29 profile, is the WASM parser and analyzer, which our code cannot vectorize; `runtime.memmove` (6–10%) already uses AVX.
- **Skipping template and comment handling for files that have neither.** The formatter's `extensions.ExtractAll` runs the gocc lexer and parser on every input, and `syntax.ProjectSQL` analyzes blocks and copies the document even when the scanner's mask has neither `MaskHasJinja` nor `MaskHasComment`. A check for the markers that open a comment or template (`--`, `#`, `//`, `/*`, `{%`, `{{`, `{#`) could skip both. In profiles on 2026-11-29 they took 1.2% of formatting and 2.5% of an editor keystroke, and all 61 `.sql` files in the repository have comments or Jinja, so the check would almost never fire on real files. The scanner's mask already lets `ASTDispatcher.PruneStatement` skip rules per statement.
