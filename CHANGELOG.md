# Changelog

All notable changes to `bqlang` are documented in this file.

## [Unreleased]

### Added

- Linted files in parallel in `bqlint` and `bqpls check`: files linted or fixed without `--resolve` spread over worker processes, each with its own parser, plus the command's own. `--workers N` sets the count (`0`, the default, picks one per available CPU up to 8; `1` keeps a single process). A cold run over 2,440 files on eight P-cores takes 0.46 s with 8 parsers instead of 2.01 s with 1. With `--fix` or `--diff`, workers compute the fixes and the command writes files, prints diffs and fills the lint cache. `--resolve`, `--add-noqa` and standard input stay in one process, and a fully cached run starts no worker.
- Formatted files in parallel in `bqfmt`: go-googlesql serializes every parser call in a process, so `bqfmt` now spreads files over worker processes, each with its own parser, plus its own. `-workers N` sets the count (`0`, the default, picks one per available CPU up to 8; `1` keeps a single process). Over 2,440 files on eight P-cores, `bqfmt -l` takes 1.90 s with 8 parsers instead of 16.7 s with 1. Standard input, single files and `-debug` never start a worker.
- Added one configuration format for `bqfmt`, `bqlint`, `bqpls` and embedding applications: `.bqlang/config.toml` in a folder, and a user file at `os.UserConfigDir()/bqlang/config.toml` (`BQLANG_USER_CONFIG` overrides it). `docs/config.md` specifies discovery, `extends` (a file or a folder), `unset`, `[cost]`, `[labels]`, `[billing_labels]` and `[ui]`; `bqfmt config migrate` converts a `.bqfmt.toml`.
- Added `bqconfig.DirName`, `bqconfig.FolderConfigPath` and `bqconfig.IsFolderConfigPath`.
- Reported when the Jinja branch split budget hides syntax errors: past its limit of 64 extra parses, a template gets one info diagnostic on the first affected branch saying how many branches were checked only in part. `syntax.BranchResolution.Masked` and `linter.PreparedBranch.Masked` mark those branches.
- Added the `bqpls/reloadConfig` notification, and `workspace/didChangeWatchedFiles` handling with dynamic watcher registration, so open documents follow configuration edited outside the client.
- Added `(*catalog.Store).Stats`, returning cumulative `GetTable` calls and disk cache table queries as a `catalog.StoreStats`.
- Implemented the remaining 72 lint rules, completing all 108 registry rules: SQLFluff parity (`AL`, `AM`, `BQ01`, `CV`, `RF`, `ST`), GoogleSQL idioms (`BQI001`–`BQI011`), deep BigQuery performance, correctness, ML, and graph checks (`BQP008`–`BQP020`, `BQC005`–`BQC014`, `BQM003`–`BQM005`, `BQG002`, `BQG004`), the opt-in `BQL003` format-drift bridge, and the opt-in naming pack (`BQN001`–`BQN004`). The reference is generated from the registry into `docs/rules/`, with a `[lint]` JSON Schema at `docs/schemas/bqlang-lint.schema.json`.
- Linted `{% elif %}` and `{% else %}` bodies with AST and statement rules (report-only, no fixes).
- Added LSP code actions: per-diagnostic quick fixes, "Disable CODE for this line", `source.fixAll.bqpls` with `codeAction/resolve`, `ALL`/`DISTINCT` quick fixes for bare set operators, and `workspace/executeCommand` for `bqpls.applyFixAll` and `bqpls.explainRule`. Diagnostics carry `tags`, `codeDescription`, and versioned `data` when the client supports them (`lsp/PROTOCOL.md` §5).
- Added fix-all commands and fix-on-save to the bundled VS Code (`bqpls.lint.fixOnSave`) and Neovim (`:BqplsFixAll`, `fix_on_save`) clients.
- Added `bqlint --add-noqa` to baseline existing repositories, `bqlint migrate-sqlfluff` to translate `.sqlfluff` and `pyproject.toml` settings into a `[lint]` block, and `.pre-commit-hooks.yaml` with `bqfmt` and `bqlint` hooks.

### Changed

- Read each node's byte range in the formatter with one parser call instead of five, and skip location nodes by their Go type instead of asking the parser. `bqfmt -l` over 2,440 files takes 18.8 s instead of 24.1 s, and formatting a large script allocates 258,601 times instead of 452,011.
- Completed functions after `SAFE.` in `bqpls`: the scalar built-ins that accept the prefix, and after `SAFE.NET.` and similar, that namespace's functions. Aggregate, window and table functions are left out, because BigQuery rejects `SAFE.` on them.
- Recognized every documented BigQuery function as a built-in, adding 115 to the formatter catalog (`AI.*`, `ML.*`, `KLL_QUANTILES.*`, `NET.*`, `OBJ.*`, range, bucketing, compression and others). `bqfmt` now applies `builtin_function_name_style` to them instead of leaving them as written, and the BQI004 and BQI006 idioms treat every `AI.*` call as non-deterministic and `AI.AGG` as an aggregate.
- Cased `bqpls` completion items like `bqfmt` output: keywords, built-in functions, columns and variables follow the document's style options, names typed inside backticks keep their spelling, and table and dataset names keep their catalog case.
- Remembered disk cache misses in memory for 5 seconds. Local writes, successful fetches, `PutTable`, and `ClearNegativeCache` forget them at once; rows written by another process become visible within that delay.
- Read the disk cache without a cancellable context, so lookups no longer start per-query goroutines in `database/sql` and the SQLite driver.
- Kept a statement cache entry for every live statement instead of at most 256, so one edit in a large document parses and analyzes only the edited statement. Retained memory now grows with the statement count.
- Coalesced queued `textDocument/didChange` notifications for the same document: superseded versions update the text without publishing diagnostics or cost.
- Checked Jinja `{% elif %}`/`{% else %}` branches in batched projections instead of one full-document parse per branch, so a template with n branches costs linear rather than quadratic work. A 200-branch dbt model now allocates 12,737 times per lint instead of 297,981.
- Linted Jinja `{% elif %}`/`{% else %}` branches in the language server from the parse the engine already made, instead of parsing them a second time inside the linter. A keystroke in a 300-statement template with 30 branches takes 5.02 ms instead of 7.66 ms.
- Cached resolved lint rules per configuration file instead of resolving all rules for every file, so a warm `bqlint` run over 2,440 files takes 121 ms.
- Resolved per-file rule configuration and hashed lint cache keys without per-rule allocations (821 to 12 allocations per file, and 641 to 35 with `select` and `ignore` lists), so a warm `bqlint` run over 2,440 files takes 152 ms instead of 344 ms. Cache keys are unchanged.
- Memoized the formatter's function-call simplicity check, so formatting nested calls such as `f(g(h(...)))` is linear in depth. Fixing a 150-deep call chain with all rules (CV02 triggers format-after-fix) now allocates 77,490 times instead of 335,631.
- Capped `DebugString` depth at 64 and spliced deeper subtrees in chunks, so flat-IR extraction memory is linear in the node count. Linting 3,000 nested subqueries peaks at 59 MiB instead of 3,751 MiB.
- Emitted RFC 3986 `artifactLocation.uri` values with `uriBaseId: "%SRCROOT%"` in SARIF reports; `run.originalUriBaseIds` now records the absolute working directory.
- Keyed GitLab code-quality fingerprints on path, rule code, source-line text, and occurrence index, so unrelated edits above a finding no longer change it. Existing fingerprints change once.
- Advertised `codeActionProvider: true` instead of `CodeActionOptions` to clients without `codeActionLiteralSupport`.

### Fixed

- Stopped reporting "function not found" under `--resolve` and in `bqpls` for documented functions the analyzer lacked, such as `AI.CLASSIFY`, `AI.IF` and `AI.AGG`. `AI.AGG` and the `KLL_QUANTILES` `INIT` and `MERGE` functions analyze as aggregates, `AI.IF` returns `BOOL`, and `AI.SCORE` and `AI.SIMILARITY` return `FLOAT64`.
- Stopped the parser's WASM memory from growing with every parse: the shared `ParserOptions` held an arena that kept every parsed tree until the process exited, so a long `bqpls` session grew without bound and crashed at go-googlesql's 2 GiB limit. Over 4,000 lint checks of a 150-level nested query, linear memory now levels off at 40 MiB instead of reaching 298 MiB.
- Returned the cancellation error from a lint check cancelled mid-file instead of the findings gathered so far, which `bqlint` cached as the file's complete result after a Ctrl-C.
- Recomputed go-to-definition targets of `DECLARE` variables and temp tables when a cached statement moves within the document.
- Kept `lint_cache.db` within `cache_max_mb`: incremental auto-vacuum now takes effect, size excludes free pages, and eviction stops at 85% of the cap instead of emptying the cache on every flush.
- Stopped the lint cache from serving stale results: stat keys include ctime, inode, and device, entries observed within 2 seconds of a file change are re-validated by content hash, and the cache key includes a build fingerprint so rebuilt binaries with the same version string miss.
- Kept a leading UTF-8 byte order mark out of the GoogleSQL parser in `bqfmt` and `bqlint`, which previously reported the whole file as a syntax error.
- Stopped `BQL001` from reporting or removing suppressions for rules that are disabled or cannot run in the current mode (for example `noqa: BQP001` without `--resolve`).
- Downgraded or withheld autofixes that changed query meaning: `AL05` alias removal that rebinds correlated or same-named references, `BQI009` `EXTEND` on value tables reached through CTEs, `BQI004` `GROUP BY ALL` over script variables or Jinja expressions, `BQC009` `UNION ALL`, and `BQI010` timestamp literals the analyzer rejects.
- Made `BQL003` a single all-or-nothing fix that preserves comments, after per-hunk fixes duplicated moved comments.
- Ran LSP quick fixes through the same comment, Jinja, and token-glue checks as batch fixing, and refused any edit containing a Jinja placeholder.
- Kept `REMOTE` on `CREATE FUNCTION ... REMOTE` and `CREATE MODEL ... REMOTE` when no connection is given.
- Removed default-rule false positives: `RF02` on `CAST` target types, `BQP006` on query parameters such as `@run_date`, `ST11` on joins referenced only in `ORDER BY`, `BQC004` on rollbacks guarded by `IF @@in_transaction`, and `BQG003` on intermediate `RETURN ... NEXT`.
- Stopped batched Jinja branch checking from reporting syntax errors in valid branches once its split budget is exhausted.
- Bounded `schema_dirs` walks, so a directory set to a repository root no longer walks its dependency trees or every file in it. Hidden folders and dependency or build trees (`node_modules`, `vendor`, `target`, `dist`, `build`, `__pycache__`, `site-packages`, `bower_components`) are skipped, and schema files inside them no longer load. A walk stops after 100,000 entries or 8 folder levels and logs a warning. Schema files over 8 MiB are skipped with a warning.
- Refused configuration files over 1 MiB with an error instead of reading them whole.

## [1.2.0] - 2026-11-26

### Added

- Promoted `lsp`, `catalog`, and `bqconfig` to public Go library packages (`github.com/paulourio/bqlang/lsp`, `github.com/paulourio/bqlang/catalog`, `github.com/paulourio/bqlang/bqconfig`) for in-process embedding without `cgo`.
- Added `lsp.ServerOptions.Store`, `lsp.ServerOptions.TokenProvider`, and `lsp.ServerOptions.DefaultLSPOptions` so host applications can inject a shared `*catalog.Store`, custom OAuth token provider, and default preferences without writing `.bqfmt.toml`.
- Added custom LSP request `bqpls/statements` (advertised under `capabilities.experimental.bqplsStatements`), returning LSP UTF-16 statement ranges, coarse kinds (`QUERY`, `DML`, `DDL`, `SCRIPT`, `CALL`, `EXPORT`, `LOAD`, `OTHER`), and exact source slices with resilient fallback for unparseable documents and verbatim Jinja2/dbt templates.
- Documented custom LSP extensions (`bqpls/statements`, `bqpls/queryCost`, `bqpls/refreshCost`), client configuration payloads, and the semantic token legend in `lsp/PROTOCOL.md`, and added an embedding example to `README.md`.
- Added `(*catalog.Store).Subscribe` and `(*catalog.Store).SubscribeDryRun` for multi-subscriber async update notifications on shared stores, plus `catalog.WithRestOptions`.
- Added `catalog.NewDefaultTokenProvider(scopes ...string)`, `catalog.NewDefaultTokenProviderWithGcloudPath(gcloudPath, scopes...)`, and `catalog.DescribeCredentials(ctx)` exposing the cached ADC-to-`gcloud` authentication chain for arbitrary OAuth scopes.
- Added `bqconfig.MergeLSPOptionsOver` for layering file and client settings over caller-supplied default options.
- Added the `bqpls` language server (`cmd/bqpls`), semantic analyzer, BigQuery metadata catalog with SQLite WAL disk cache, dry-run query cost estimation, view partition discovery (`docs/view-partition-discovery.md`), embedded VS Code/Kiro/Neovim extension bundles, and in-process `io.Pipe` e2e tests.

### Fixed

- Removed all `internal/syntax` and `internal/analysis` field types from exported `lsp` protocol structs (`Position`, `Range`, `Diagnostic`, `DiagnosticSeverity`, `SemanticTokensLegend`, `SemanticTokensEdit`) so external callers depend only on public `lsp` types.
- Eliminated immortal Go/WASM reference cycles in `catalog.Catalog` (`CatalogCallback` adapter, `AnalyzeType` for `DECLARE` variables, and `ScriptOverlay.AddTempTable`), shared the immutable BigQuery built-ins catalog and `AnalyzerOptions` across analyses, pruned stale keystroke entries from per-document statement caches, and added periodic debounced GC nudging during fresh analysis bursts to bound WASM linear memory growth.
- Keyed injected `ServerOptions.Store` instances under `DefaultLSPOptions` so a `.bqfmt.toml` in the working directory never bypasses a shared store, and evicted unused server-owned stores when document configurations change or documents close.
- Classified pipe DML, DDL, `EXPORT DATA`, `ASSERT`, and `DESCRIBE` sinks accurately in `bqpls/statements`.
- Unblocked `(*lsp.Server).Serve` immediately on context cancellation and `Close()` even when reading from a blocking `io.Pipe`, while keeping `Close()` idempotent and leaving injected `*catalog.Store` instances open.
- Isolated nested `text/tabwriter` columns in `WHERE` `AND` conjuncts and binary/concat operands in `formatter`.

## [1.1.0] - 2026-11-21

### Added

- Migrated the parser backend from CGO `go-zetasql` to pure-Go `github.com/goccy/go-googlesql`, removing CGO, Bazel, and C++ build dependencies.
- Added formatting for modern BigQuery and GoogleSQL syntax:
  - Pipe operators (`|>`, including `WITH`, `ASSERT`, `DESCRIBE`, `CALL`, `JOIN`, `PIVOT`, `UNPIVOT`, `MATCH_RECOGNIZE`, and DML/DDL sinks).
  - Property Graphs and GQL (`GRAPH_TABLE`, `MATCH`, `OPTIONAL MATCH`, `LET`, `FILTER`, `NEXT`, path search prefixes, path modes, and edge orientations).
  - Row pattern matching (`MATCH_RECOGNIZE`), multi-level aggregate modifiers (`WHERE`, `GROUP BY`, `HAVING`, `WITH REPORT`), and quantified `LIKE`.
  - BigQuery schema, index (`SEARCH INDEX`, `VECTOR INDEX`), model, connection, and reservation DDL, plus 35 additional GoogleSQL AST visitors covering module/catalog DDL, batch/utility statements, and `NEW` constructors.
- Expanded Jinja2 and dbt template support:
  - Mid-clause `{% if %}` and `{% for %}` blocks for leading/trailing comma column lists, `AND`/`OR` predicate continuations, and conditional SQL clauses (`WHERE`, `HAVING`, `QUALIFY`, `GROUP BY`, `ORDER BY`, `LIMIT`, `JOIN`, `UNION`, `CASE WHEN`).
  - Block-style `{% set %} ... {% endset %}`, `{% macro %} ... {% endmacro %}`, `{% call %} ... {% endcall %}`, `{% do ... %}`, and `{% raw %} ... {% endraw %}` tags.
- Improved `bqfmt` CLI ergonomics:
  - Upward `.bqfmt.toml` discovery with multi-style `regex` and `include` path matching.
  - Added `-d` (unified diff), `-check` (CI exit codes `0`/`1`/`2`), `-stdin-filename`, and `-version` flags.
  - Skipped hidden subdirectories and `node_modules` via `filepath.SkipDir` during directory walks.
- Added formatter benchmarks (`formatter/benchmark_test.go`), fuzz targets (`FuzzExtractAll`, `FuzzPrintOptions`, `FuzzFormatInput`), and expanded golden and regression test suites.
- Added `LICENSE`.

### Fixed

- Preserved `ColumnListTrailingComma=AUTO` trailing commas, DDL/DML/transaction clauses, query/pipe/expression precedence, string/bytes literals, and comment alignment using collision-free sentinels.
- Fixed `bqfmt` symlink truncation, backup restoration, directory-walk error handling, config glob/section validation, and `bqdump` exit status reporting.
- Fixed `extensions` comment offset clamping, AST dump state, and stderr suppression in `FormatError`.

### Changed

- Upgraded Go dependencies and migrated `.golangci.yml` to `golangci-lint` v2.
- Removed obsolete prototype commands and updated `README.md` for the pure-Go tooling surface.

## [1.0.0] - 2025-07-05

### Added

- Initial release of `bqlang`, `bqfmt`, `bqdump`, and the `extensions` comment and Jinja2 scanner built on `go-zetasql`.
