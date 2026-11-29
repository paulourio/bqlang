# Open Work

This file is the one list of open work in bqlang. Delivered work, measurements and the reasoning behind past decisions stay in [`bqlint-roadmap.md`](bqlint-roadmap.md) §7. When an item lands, delete it here and record it in `CHANGELOG.md`; a deferred item keeps its reason in the entry.

Items are grouped by area and ordered within each group, most urgent first. Each one ends with the condition that closes it.

## Correctness

- [ ] **`ML.PREDICT` output columns.** Analysis drops an error only when an approximated object can explain it (`catalog.Catalog.IsApproximationError`). Built-in stubs that pass their input through return the columns of their `TABLE` or query argument, and an `ANY TABLE` script function returns the schema its body selects from each call's input. What remains is `ML.PREDICT`'s own `predicted_*` columns: GoogleSQL stops at the first error, so a misspelled name placed after `predicted_label` stays hidden. Typing those columns needs the model: the catalog stubs models (`catalogState.findModel`) and does not fetch them, and `predicted_<label>`'s type depends on the model type (`docs/bigqueryml/bigqueryml-syntax-predict.md`). Done when `ML.PREDICT` types its `predicted_*` columns from fetched model metadata, so the analyzer needs no `predicted_` exemption.
- [ ] **Stored procedure signatures.** The catalog fetches neither routines nor models, so a stored procedure the script does not create gets a stub that takes the call's arguments: the arguments are checked, but a misspelled procedure name, or a wrong argument count or type, is not reported. Done when routines are fetched (`routines.get`, through the store's bounded fetch queue like tables) and a `CALL` is checked against the procedure's declared arguments, with a test for each of a missing procedure, a wrong count and a wrong type.

## Performance

- [ ] **Remaining per-file cost under all rules.** Small and typical inputs run 1.08 to 1.28 times slower than at `e591569` (roadmap §7.2). What is left per file is rule work, the cache-key hash, and, with a config file, the loader's stat validation and merge (5 to 10 µs in `BenchmarkCacheConfigDigest`). First measure the rule allocation cuts `9223dab`, `25eb277` and `20f743a`, which have no wall-clock figure yet. Measure on an idle host, before and after:

  ```bash
  go test -run '^$' -bench BenchmarkPerRule -benchmem -count=10 ./linter/
  ```

  Done when the measured result is recorded in roadmap §7.2 and any rule that regressed has its own item here.

  A pinned run on 2026-11-29 (CPU 2; 10 interleaved rounds per side, `-benchtime 0.3s`, `9223dab^` against `20f743a`) gave allocation counts but no usable timings. Allocations per op fell 0.53% (geomean) and bytes did not change. The largest cut was `CV02` on `deep150`, from 2,924 to 2,398 allocations (−18%). Timings spread ±20% per benchmark, because another session's tests loaded P-cores 4, 5 and 7, and PSI `some avg10` exceeded 5 at 13 of the 20 rounds. The timing A/B needs a quieter host. A second attempt later that day was stopped before the per-rule rounds, when other sessions saturated every P-core.
- [ ] **Editor CPU per keystroke.** Two steps remain:
  1. Incremental semantic tokens, about 18% of keystroke CPU in bqui's profile.
  2. Publishing only changed cost and diagnostics. This is a protocol change that bqui should agree to.

  The snapshot now computes its cost summary once (`e9f80a5`, keyed by `catalog.DryRunVersion`), and a pass reads only each statement's own missed tables (`2d4f042`). The benchmark `BenchmarkEditorKeystrokeSequence` runs bqui's per-keystroke requests: the edit, a catalog update, diagnostics, cost, code lenses and the outline. The pinned A/B of 2026-11-29 (roadmap §7.2) measured `2d4f042` at −67.5% on that sequence at 3,000 statements, and no significant change for `e590e2a`, `349f3d9` and `e9f80a5`. The outline gain of `e590e2a` stays unmeasured, because the sequence's catalog update re-analyzes every statement that missed a table and that re-analysis dominated the sequence before `2d4f042`. Measuring it needs a sequence variant without the catalog update, run on `e590e2a^` and `e590e2a`.

  A profiling pass on 2026-11-29 removed whole-document work from per-request paths. The changes and their load-independent figures are recorded in their commits: table suggestions (`d9edb0e`), missed statements re-analyzed only for nearby updates (`a31e7da`, 2,901 to 1 analyses per keystroke of the sequence), disk misses (`2c9e1d2`), inline completion (`dbb834e`), `bqpls/statements` (`54de009`), and completion and signature help (`6ae5684`). Their CPU gains are pending, on an idle P-core, with `BenchmarkEditorRequests` for the request paths:

  ```bash
  go test -run '^$' -bench 'BenchmarkEditor(KeystrokeSequence|Requests)|BenchmarkInlineCompleteLargeDocument' -count=10 ./internal/analysis/
  ```

  Done when each step has an A/B on a pinned idle P-core.
- [ ] **Plain keystroke slower after `2d4f042`.** In the same A/B, `BenchmarkEditorLargeDocument/stmts=3000` ran 3.1–3.6% slower than at `1bb31a9` (p=0.029 over 4 quiet rounds). Allocations and bytes per op are unchanged, and with `GOGC=off` both builds retire the same instructions per keystroke, so the extra time does not come from more work in the code. The commit adds 0.29 MB of live heap (89.4 MB to 89.7 MB). Done when a rerun with 10 quiet rounds either shows no difference or traces the cost:

  ```bash
  go test -run '^$' -bench 'BenchmarkEditorLargeDocument/stmts=3000' -count=10 ./internal/analysis/
  ```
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

- [ ] **Keep the BigQuery checks in the repository.** The checks that corrected `BQC004`, `CV05`, `AL08`, `BQP020`, `BQC005` and `BQP017` ran from throwaway scripts outside the repository. Port them to a Go test behind a build tag, as the `bqlint_e2e` suite is. It should create a labelled scratch dataset in a project the caller names, cap each query's billed bytes, judge cost by the bytes real jobs process, since a dry run reported 0 bytes for a `DELETE` that processed 2.0 MB and billing has a 10 MB floor, and delete the dataset only when its label matches. Done when `go test -tags bigquery_verify ./e2e/...` reruns every check, so a rule page that states engine behavior can be checked before it ships.
- [ ] **Rule claims not yet checked against BigQuery.** These claims need data at scale or are statistical:
  - clustering pruning (`BQP003`, and `BQP017`'s "prunes at most half the table");
  - `APPROX_COUNT_DISTINCT`'s error of about 1% (`BQP013`);
  - re-evaluation of a CTE referenced twice (`BQP008`, `BQM003`);
  - per-row billing of AI and ML inference calls (`BQM002`).

  Done when each claim is confirmed on BigQuery, or its rationale stops making it.

## Pending in the bigquery-googlesql skill

These changes go in the `agydocs` repository, whose examples bqlang's corpus test mirrors.

- [ ] **Concurrent-transaction behavior.** The skill page `references/dml_and_transactions.md` §5.3 says the first transaction to run `COMMIT TRANSACTION` wins. In a run on 2026-11-28, the second of two scripts updating one row was aborted at its `UPDATE`, not at `COMMIT`, with "Transaction is aborted due to concurrent update … Blocking job: …". Done when §5.3 describes what BigQuery does, checked against a run.

## Requested by bqui

- [ ] **`bqpls/documentTables` without columns, and a bound on the whole reply.** bqui will call this request after each pause in typing, to list the tables the open query reads and writes in its Workbooks sidebar. That list needs each entry's `ref`, `role`, `statement` and `meta.type`, never its columns. Today every entry carries its table's full column list (up to `maxTableMetaColumns`, 1,000, with descriptions), once per statement that names the table (`lsp/document_tables.go`). The reply is capped per table and at 256 entries (`analysis.MaxDocumentTableEntries`), but nothing caps the total. At 256 entries of 1,000 documented columns it reaches about 280 MB, above the 64 MiB frame limit of bqui's bridge, and a script of 50 statements over 300-column tables already sends about 5 MB per request. Two changes:
  1. A request parameter `omitColumns` in `DocumentTablesParams`. When it is true, entries keep `meta` without `columns` (type, partitioning, clustering, row and byte counts stay). Compose keeps the current default.
  2. A total column budget per reply, for example 20,000 columns across all entries. Past it, later entries carry no columns, and `Truncated` and `ColumnsTruncated` say so.

  Done when both ship in a tagged release, with tests for `omitColumns`, for a reply that crosses the total budget, and for a control just under it.

## Pending verification in bqui

These checks run in the bqui repository after it bumps to `v1.3.0`.

- [ ] **Completion `textEdit`.** bqui's smoke harness has not yet run the typed-prefix fix (`bc7d02b`).
- [ ] **WASM memory bound.** bqui's `make vm-profile` should confirm that parser memory levels off after `6fa11bf`.

## Deferred

- **Callers of a function whose `CREATE` fails.** Such a function, without a `RETURNS` type, is opaque to its callers: its result type cannot be inferred from a body that does not analyze. BigQuery rejects the script at that `CREATE`, which is reported, and a caller's errors outside the clauses where the placeholder type can cause them are reported too, as for `ANY TYPE` functions.
- **Per-statement lint cache.** The LSP engine could key each statement's findings on a hash of its text, so a keystroke re-lints only the edited statement. The gain is small. In `BenchmarkEditorLargeDocument`, statement rules take about 3 of 34 ms per keystroke at 3,000 statements, and all lint work takes about 10 ms. The key would also have to cover the resolved rule table, the catalog generation and the script context (temp tables, declared variables). Whole-file lexical rules, script rules, Jinja branch rules and suppression filtering would still run on every keystroke. A key built from the parsed AST is rejected for three reasons: it needs the parse it would save, it ignores the tokens and comments that lexical rules and `noqa` read, and it leaves cached offsets wrong after whitespace edits.
- **Statement-cache key that ignores indentation.** bqui deferred this key because it conflicts with lint rules that read indentation.
