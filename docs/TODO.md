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
- [ ] **`BQC008` misses `FLOAT64` column-to-column equality.** In `a.score = b.score` neither operand is a float literal or a `CAST`, so the hybrid rule `BQC008` sees nothing on the AST. Engine invariant 5 (roadmap §2.3) forbids a hybrid rule from adding findings under resolution, so the fix is a new `ResolutionRequired` rule, `BQC015` (`float64-column-equality`), off by default, severity `warning`, `ApplicabilityNone`:
  - Walk `FlatResolved.FunctionCalls` for `$equal` and `$not_equal` whose operands both have a `FLOAT64` or `FLOAT32` base type after coercion, so `qty = score` counts. Skip calls with a literal operand: `score = 0` is usually a deliberate sentinel check.
  - Skip comparisons where `bqc008KnownFloat` holds for either AST operand, so `BQC008` and `BQC015` never report the same comparison. Deduplicate across Jinja arenas by start offset, as `BQC012` does.
  - Offer no autofix. A fixed absolute tolerance is equality for large values and too loose for small ones, `+inf = +inf` turns false, and in `JOIN ON` the rewrite turns an equi-join into a non-equi join and trips `BQP019`. Instead the message suggests a fix built from the user's operands, such as `ABS(a.score - b.score) < 1e-8` with a tolerance that fits the data's scale. Inside `JOIN ON` it suggests rounded or `NUMERIC` keys, with the tolerance as a later filter. Align `BQC008`'s message, which suggests `1e-9`, with the same wording.
  - Leave `IN` lists, `IS DISTINCT FROM` and `GROUP BY` on a plain `FLOAT64` column for later.
  - Test with a self-join on `bqc_metrics.score`, plus negatives for literals, `CAST`, `NUMERIC` against `INT64`, and a control without resolution. Also check that `BQC008` and `BQC015` together report each comparison exactly once.

  Done when `BQC015` ships with `linter/ruledocs/BQC015.toml`, whose examples `go generate ./linter/...` verifies, and the rule count moves from 108 to 109 in the registry tests, `e2e/bqlint_tier1_test.go` and the roadmap.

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

- [ ] **Lint selection from the LSP client.** The server `bqpls` reads no `select` or `ignore` from `initializationOptions` or `workspace/didChangeConfiguration` (`lsp/client_config.go`). An LSP client can choose rule sets only through `.bqlang/config.toml`. Done when the client settings accept the same selectors as `[lint]`, rule sets included, and `lsp/PROTOCOL.md` documents them.
- [ ] **Hybrid rules in rule sets.** Hybrid rules belong to neither `@ast-only` nor `@semantic`. Decide where they go, or add a set for them. Done when every rule belongs to the set its docs claim.
- [ ] **Error-dense Jinja templates.** Past the branch split budget, a template reports about 30 of its branch syntax errors, and one info diagnostic names the limit (`98cd983`). Decide whether the budget or the reporting should change. Done when the decision is recorded and its test is updated.

## Cache and test hygiene

- [ ] **`TestNeovimFixAllAndFixOnSave` flake.** The test failed once under load and passed in 920 stress runs. Its `fix_all` request has a 3 s timeout that `setup()` could raise (`e2e/nvim_fixall_test.go`). Done when the timeout is raised and a stress run under load passes.
- [ ] **`TestRestClientFetchListAndSingleflight` flake.** Under `go test -race ./...` it fails with `context deadline exceeded` at `catalog/catalog_test.go:343`; run alone, at HEAD or with later changes, it passes. Done when its deadline no longer depends on machine load and the full race suite passes repeatedly.
- [ ] **Disk read racing a 404.** A disk read that starts just before a 404 removes a table could put that table's row back in memory. Done when a test that interleaves the two keeps the row removed.
- [ ] **Prune clock.** The function `openAndInitSQLite` stamps the prune time with `time.Now()` instead of the store's clock (`catalog/diskcache.go`). Done when it uses the store's clock and a fake-clock test covers pruning.
- [ ] **Disk miss invalidation is coarse.** A local disk write clears every remembered disk miss, as `TestDiskCacheMissClearedByInvalidation` requires. Done when a write clears only the misses it could answer, or the roadmap records why it must clear them all.
- [ ] **SARIF base URI.** SARIF reports embed the absolute working directory in `run.originalUriBaseIds`, because consumers need it to resolve `%SRCROOT%`. Decide whether users need a way to leave it out, for reports published outside the machine. Done when the decision is recorded in `docs/config.md`.

## Pending verification in bqui

These checks run in the bqui repository after it bumps to `v1.3.0`.

- [ ] **Completion `textEdit`.** bqui's smoke harness has not yet run the typed-prefix fix (`bc7d02b`).
- [ ] **WASM memory bound.** bqui's `make vm-profile` should confirm that parser memory levels off after `6fa11bf`.

## Deferred

- **Per-statement lint cache.** The LSP engine could key each statement's findings on a hash of its text, so a keystroke re-lints only the edited statement. The gain is small. In `BenchmarkEditorLargeDocument`, statement rules take about 3 of 34 ms per keystroke at 3,000 statements, and all lint work takes about 10 ms. The key would also have to cover the resolved rule table, the catalog generation and the script context (temp tables, declared variables). Whole-file lexical rules, script rules, Jinja branch rules and suppression filtering would still run on every keystroke. A key built from the parsed AST is rejected for three reasons: it needs the parse it would save, it ignores the tokens and comments that lexical rules and `noqa` read, and it leaves cached offsets wrong after whitespace edits.
- **Statement-cache key that ignores indentation.** bqui deferred this key because it conflicts with lint rules that read indentation.
