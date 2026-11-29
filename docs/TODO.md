# Open Work

This file is the one list of open work in bqlang. Delivered work, measurements and the reasoning behind past decisions stay in [`bqlint-roadmap.md`](bqlint-roadmap.md) §7. When an item lands, delete it here and record it in `CHANGELOG.md`; a deferred item keeps its reason in the entry.

Items are grouped by area and ordered within each group, most urgent first. Each one ends with the condition that closes it.

## Correctness

- [ ] **Suppressions that hide real errors.** Three analyzer suppressions also swallow genuine mistakes:
  - a misspelled column goes unreported in a statement that uses a stub table function;
  - an error other than an unknown name goes unreported in a statement that calls an `ANY TYPE` function without `RETURNS`;
  - an `ANY TABLE` function without a declared output forwards its input schema, so later column errors are judged against the wrong columns.

  Done when each case reports the real error and a control without the mistake stays clean (`e2e/semantic_false_errors_test.go`).
- [ ] **Analyzer gaps.** These constructs still produce false errors or no types:
  - named arguments to stub functions, such as `AI.GENERATE(x, connection_id => ...)`;
  - `ML.ENTITY_FEATURES_AT_TIME`;
  - `ML.EVALUATE(MODEL m)` with no input, where a model-only signature beside the relation signatures crashes the GoogleSQL WASM build;
  - procedures the script does not define, such as `BQ.*`;
  - routines whose `CREATE` fails to analyze.

  Done when each one analyzes without a false error, with a test per construct.

## Performance

- [ ] **Remaining per-file cost under all rules.** Small and typical inputs run 1.08 to 1.28 times slower than at `e591569` (roadmap §7.2). What is left per file is rule work, the cache-key hash, and, with a config file, the loader's stat validation and merge (5 to 10 µs in `BenchmarkCacheConfigDigest`). First measure the rule allocation cuts `9223dab`, `25eb277` and `20f743a`, which have no wall-clock figure yet. Measure on an idle host, before and after:

  ```bash
  go test -run '^$' -bench BenchmarkPerRule -benchmem -count=10 ./linter/
  ```

  Done when the measured result is recorded in roadmap §7.2 and any rule that regressed has its own item here.
- [ ] **Editor CPU per keystroke.** Three steps remain:
  1. Incremental semantic tokens, about 18% of keystroke CPU in bqui's profile.
  2. Cost computed once per snapshot. This first needs a dry-run generation in `catalog.Store`, because pending dry runs do not bump `costGen`.
  3. Publishing only changed cost and diagnostics. This is a protocol change that bqui should agree to.

  Also pending: the wall-clock gain of `e590e2a` and `349f3d9`. The benchmark `BenchmarkEditorLargeDocument` requests no outline and makes no catalog update, so the benchmark needs a variant that adds `DocumentSymbols` and a table update per keystroke. Done when each step has an A/B on a pinned idle P-core.
- [ ] **`ST05` is quadratic on nested derived tables.** Its CTE fix copies each nested subquery's body, so the fix text alone grows with the square of the depth. It is the only entry in `superlinearRules` (`linter/rule_scaling_internal_test.go`). Done when the fix is built lazily, or the finding takes another shape, and that entry is removed.
- [ ] **Formatter bytes for nested `CASE`.** Allocations grow linearly with depth, but each level copies its subtree's text, so a searched `CASE` 320 deep allocates 2.0 GB for 1 MB of output. Lazy indentation would remove that copying. Done when bytes allocated grow linearly in `formatter/scaling_test.go`.
- [ ] **Parser pool follow-ups.**
  - `bqlint --resolve` still lints in one process. Analysis needs the instance that parsed a statement, and it needs the script's temp tables and variables.
  - Past 6 parsers, a cold `bqlint` run gains little, because the parent's walk, cache and output are serial.
  - In the formatter, most of the time spent inside the parser lock goes to go-googlesql resolving each child node's Go type (`resolveTypeName`). Only an upstream change can remove it.

  Done when `--resolve` runs in workers, or a measured reason to keep it serial is recorded in the roadmap.

## LSP and rule sets

- [ ] **Inline completion, second slice (for bqui ghost text).** `textDocument/inlineCompletion` ships partition filters after `FROM <table>`, closers for open script blocks, `CASE … ELSE` and Jinja blocks, and closing brackets (`lsp/PROTOCOL.md` §3.6). It answers in a median of 1.24 ms on the 3,000-statement editor document (`BenchmarkInlineCompleteLargeDocument`, 10 rounds pinned to an idle P-core). The same ground rules apply to the rest: return nothing unless the parse, the catalog cache or the configuration determines the text, and never add a lint finding. Remaining, in order:
  1. **Boilerplate the catalog determines.** After `INSERT INTO t (`, the target's column list. After `MERGE … WHEN MATCHED THEN UPDATE SET `, `col = s.col` for each column the target and source share except the `ON` keys. After `WHEN NOT MATCHED THEN INSERT `, the column list and `VALUES (s.…)` when the source has every target column. After `USING (` or `JOIN … ON `, the shared column, only when the two sides share exactly one column name. After `GROUP BY `, the non-aggregated `SELECT` expressions, with `ALL` as the alternative.
  2. **More partition filters.** An existing `WHERE` without a partition predicate gets `AND …`; joined partitioned tables get one with their alias; tables with `require_partition_filter` come first.
  3. **`THEN`**, once a condition can be shown complete, so `WHEN x` is not cut short of `WHEN x = 1`.
  4. **Unique prefixes.** The one column, table, function, struct field, CTE, GQL label or pipe operator that matches a typed prefix. After `FROM` in the final query, the one CTE nothing references yet.

  Done when each kind has a test with a negative control and the benchmark stays within 20 ms.

## Cache and test hygiene

- [ ] **`TestNeovimFixAllAndFixOnSave` flake.** The test failed once under load and passed in 920 stress runs. Its `fix_all` request has a 3 s timeout that `setup()` could raise (`e2e/nvim_fixall_test.go`). Done when the timeout is raised and a stress run under load passes.
- [ ] **`TestRestClientFetchListAndSingleflight` flake.** Under `go test -race ./...` it fails with `context deadline exceeded` at `catalog/catalog_test.go:343`; run alone, at HEAD or with later changes, it passes. Done when its deadline no longer depends on machine load and the full race suite passes repeatedly.
- [ ] **Disk read racing a 404.** A disk read that starts just before a 404 removes a table could put that table's row back in memory. Done when a test that interleaves the two keeps the row removed.
- [ ] **Prune clock.** The function `openAndInitSQLite` stamps the prune time with `time.Now()` instead of the store's clock (`catalog/diskcache.go`). Done when it uses the store's clock and a fake-clock test covers pruning.
- [ ] **Disk miss invalidation is coarse.** A local disk write clears every remembered disk miss, as `TestDiskCacheMissClearedByInvalidation` requires. Done when a write clears only the misses it could answer, or the roadmap records why it must clear them all.
- [ ] **SARIF base URI.** SARIF reports embed the absolute working directory in `run.originalUriBaseIds`, because consumers need it to resolve `%SRCROOT%`. Decide whether users need a way to leave it out, for reports published outside the machine. Done when the decision is recorded in `docs/config.md`.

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

## Pending verification in bqui

These checks run in the bqui repository after it bumps to `v1.3.0`.

- [ ] **Completion `textEdit`.** bqui's smoke harness has not yet run the typed-prefix fix (`bc7d02b`).
- [ ] **WASM memory bound.** bqui's `make vm-profile` should confirm that parser memory levels off after `6fa11bf`.

## Deferred

- **Per-statement lint cache.** The LSP engine could key each statement's findings on a hash of its text, so a keystroke re-lints only the edited statement. The gain is small. In `BenchmarkEditorLargeDocument`, statement rules take about 3 of 34 ms per keystroke at 3,000 statements, and all lint work takes about 10 ms. The key would also have to cover the resolved rule table, the catalog generation and the script context (temp tables, declared variables). Whole-file lexical rules, script rules, Jinja branch rules and suppression filtering would still run on every keystroke. A key built from the parsed AST is rejected for three reasons: it needs the parse it would save, it ignores the tokens and comments that lexical rules and `noqa` read, and it leaves cached offsets wrong after whitespace edits.
- **Statement-cache key that ignores indentation.** bqui deferred this key because it conflicts with lint rules that read indentation.
