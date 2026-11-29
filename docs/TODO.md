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

- [ ] **Lint selection from the LSP client.** The server `bqpls` reads no `select` or `ignore` from `initializationOptions` or `workspace/didChangeConfiguration` (`lsp/client_config.go`). An LSP client can choose rule sets only through `.bqlang/config.toml`. Done when the client settings accept the same selectors as `[lint]`, rule sets included, and `lsp/PROTOCOL.md` documents them.
- [ ] **Hybrid rules in rule sets.** Hybrid rules belong to neither `@ast-only` nor `@semantic`. Decide where they go, or add a set for them. Done when every rule belongs to the set its docs claim.
- [ ] **Document tables request (for bqui Compose).** bqui's inline AI edit sends the model the schemas of the tables a query uses (bqui `docs/compose.md`). Add the request `bqpls/documentTables`:

  ```
  bqpls/documentTables {textDocument: {uri}, extraRefs?: [string]}
    → {tables: [{ref, role: "read" | "write", statement, meta | null}], truncated: bool}
  ```

  - `read` covers tables and views in `FROM`, `JOIN`, subqueries and table functions; CTE names, temp tables and `UNNEST` aliases are not tables.
  - `write` covers the targets of `CREATE TABLE … AS`, `INSERT`, `MERGE`, `UPDATE`, `DELETE` and `CREATE VIEW`. A target that does not exist yet comes back with `meta: null`.
  - A table that a statement both reads and writes, such as a `MERGE` target, an `UPDATE` with a `WHERE`, or `INSERT INTO t SELECT … FROM t`, gets one entry per role.
  - `statement` is the index into `bqpls/statements`.
  - `extraRefs` are names bqui found in the user's instruction; they resolve with the document's defaults.
  - `meta` holds columns with nested fields, types, modes and descriptions, partitioning, clustering, the require-partition-filter flag, table type and size. The response comes from the catalog cache only and never waits on the network; an uncached table returns `meta: null`.
  - Bounds, per `CLAUDE.md`: at most 64 `extraRefs` (more fail with `InvalidParams` naming the limit), at most 256 entries in `tables`, and at most 1,000 columns per `meta`. Past a bound the response sets `truncated: true` rather than failing.

  Done when the request is advertised as `capabilities.experimental.bqplsDocumentTables`, documented in `lsp/PROTOCOL.md`, and tested for each role, a table read and written by one statement, CTE and temp-table exclusion, uncached tables, `extraRefs`, and each bound with a control just under it, and the work ships in the next release.
- [ ] **Inline completion (for bqui ghost text).** bqui shows grey suggestions after the cursor (bqui `docs/ghost-text.md`). Implement LSP 3.18 `textDocument/inlineCompletion`. A wrong suggestion costs the user more than none, so the request returns nothing unless the parse, the catalog cache or the configuration determines the text, and it never waits on the network. Suggestions follow the selected lint rules and bqfmt's casing and layout, so accepting one never adds a finding: `AS` per `AL01`, `INNER JOIN` per `AM05`, `GROUP BY ALL` per `BQI004`, names or positions per `AM06`. Half-typed statements go through the error-tolerant scope of `internal/analysis/completion_scope.go`, not a full parse. In order of delivery:
  1. **Closers.** `END` for an open `CASE`; closing `)`, `]` and `>`; `END IF;`, `END LOOP;`, `END WHILE;`, `END FOR;`, `END REPEAT;` and `END;` for script blocks; `THEN` after `WHEN` or `IF` conditions; `{% endif %}`, `{% endfor %}` and `{% endmacro %}` for the innermost open Jinja tag.
  2. **Boilerplate the catalog determines.** After `INSERT INTO t (`, the target's column list. After `MERGE … WHEN MATCHED THEN UPDATE SET `, `col = s.col` for each column the target and source share except the `ON` keys. After `WHEN NOT MATCHED THEN INSERT `, the column list and `VALUES (s.…)` when the source has every target column. After `USING (` or `JOIN … ON `, the shared column, only when the two sides share exactly one column name. After `GROUP BY `, the non-aggregated `SELECT` expressions, with `ALL` as the alternative.
  3. **Partition filters.** After `FROM t`, where `t` is partitioned and the query has no `WHERE` on the partition column, a filter on the current UTC day: `WHERE dt = CURRENT_DATE()` for a `DATE` column, `WHERE DATE(ts) = CURRENT_DATE()` for a `TIMESTAMP` or `DATETIME` column partitioned by day, `WHERE _PARTITIONDATE = CURRENT_DATE()` for ingestion-time partitioning, and a `DATE_TRUNC(CURRENT_DATE(), MONTH)` or `YEAR` range for coarser partitions. An existing `WHERE` gets `AND …` instead; pipe syntax gets `|> WHERE …`; joined tables use their alias. Yesterday and the last 7 days are the alternatives. Always UTC: a UTC day is exactly one partition, while `DATE(ts, '<zone>')` reads two. When `BQC011` is selected the zone is written out, as `CURRENT_DATE('UTC')` and `DATE(ts, 'UTC')`, so the suggestion adds no finding. Tables with `require_partition_filter` come first. Integer-range partitions get no value suggestion.
  4. **Unique prefixes.** The one column, table, function, struct field, CTE, GQL label or pipe operator that matches a typed prefix. After `FROM` in the final query, the one CTE nothing references yet.

  Values other than the conventional current day are never guessed. Every partition-filter form above was checked against BigQuery by the bytes real jobs processed, with one row per partition: each UTC form, today, yesterday and the last 7 days included, read exactly the partitions holding matching rows, while `DATE(ts, 'America/Sao_Paulo') = CURRENT_DATE('America/Sao_Paulo')` read two partitions for one local day. Done when each kind has a test with a negative control; a benchmark shows an answer within 20 ms on the 3,000-statement editor document (`BenchmarkEditorLargeDocument`), measured as the median of interleaved rounds pinned to an idle P-core; and `lsp/PROTOCOL.md` documents the capability.
- [ ] **Error-dense Jinja templates.** Past the branch split budget, a template reports about 30 of its branch syntax errors, and one info diagnostic names the limit (`98cd983`). Decide whether the budget or the reporting should change. Done when the decision is recorded and its test is updated.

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
