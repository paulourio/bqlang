# Open Work

This file tracks open work for `bqlang`. Delivered optimizations, benchmark histories, and past release notes live in [`CHANGELOG.md`](../CHANGELOG.md) and [`bqlint-roadmap.md`](bqlint-roadmap.md) §7. Each item below states only what remains unfinished and the condition that closes it.

## Table discovery and Go to Definition

Offline checks reproduced these P2 correctness bugs on `40a0508a` (v1.25.0). The first three also reproduced through bqui's editor bridge with bqlang v1.24.0.

### Table discovery

- [ ] **Keep the source table when its alias matches the dataset.** For `SELECT demo.id FROM demo.events AS demo`, `DocumentTables` returns an empty list. It should report a read of `demo.events`, as it does when the alias is `e`. See `internal/analysis/document_tables.go`.
- [ ] **Resolve a permanent table after its temporary namesake is dropped.** With `demo` as the default dataset and a permanent `demo.events`, create a temp table named `events`, drop it, then run `SELECT id FROM events`. Both `DocumentTables` and `ParsedInput.TableRefs` omit this read. The final reference should resolve to `demo.events`, as it does when qualified. A read before the drop should still resolve to the temp table.
- [ ] **Keep case-distinct table names in the same statement.** In a case-sensitive dataset, join `demo.events` and `demo.Events`. The editor and linter list only the first spelling. Both lists should contain both tables in either join order. See `TableRef.NormalizedKey` in `catalog/model.go`.
- [ ] **Exclude implicit array joins from linter metadata requests.** For `WITH seed AS (SELECT [1, 2] AS items) SELECT item FROM seed AS s CROSS JOIN s.items AS item`, `ParsedInput.TableRefs` reports `s.items` as an external table. The list should be empty, as it is for `CROSS JOIN UNNEST(s.items) AS item`. The CLI uses this list to fetch metadata.

### Go to Definition

- [ ] **Jump to the current temp-table declaration after recreation.** Create `sample_items` with column `n`, drop it, then create it again with column `m`. Go to Definition on `sample_items` in `SELECT m FROM sample_items` jumps to the first declaration. It should jump to the second. A reference before the drop should still jump to the first.
- [ ] **Resolve a temp table qualified with `_SESSION`.** After `CREATE TEMP TABLE sample_items AS SELECT 1 AS n`, Go to Definition on `sample_items` in `FROM _SESSION.sample_items` returns no location. Both the qualified and unqualified spellings should jump to the declaration.
- [ ] **Resolve a forward CTE reference in `WITH RECURSIVE`.** In `WITH RECURSIVE copy AS (SELECT n FROM seed), seed AS (SELECT 1 AS n) SELECT n FROM copy`, Go to Definition on `seed` in `FROM seed` returns no location. It should jump to the declaration of `seed`, as it does when that CTE comes first.

## Upstream (`go-googlesql` / `googlesql-wasm`)

- [ ] **Expose deterministic `ParserOutput.Close()` in `go-googlesql`.** In `go-googlesql@v0.4.0`, `*googlesql.ParserOutput` reclaims C++ parse arenas inside WASM linear memory only via `runtime.SetFinalizer`, forcing `internal/wasm` to trigger coalesced synchronous GC + finalizer drains (`DefaultGCOpsInterval = 32` ops or `DefaultReclaimBytes = 48 KiB`) to stay inside the `43.52 MiB` reserve. Expose explicit `Close()` disposal on `ParserOutput` and `AnalyzerOutput` upstream so `bqlang` can free arenas deterministically without synchronous GC cycles.

  `bqui`'s static lineage build (branch `feat/lineage-core`, 2026-12-04) adds a second caller that pays for these collections. It parses each changed statement through `ParseScriptLocked`, which keeps the `ParserOutput` inside `fn`, so the output could be freed as soon as `fn` returns. In CPU profiles pinned to an idle P-core, the forced collections in `MaybeReclaim` took 36% of a build over many small statements and 23% of a typical buffer. That build now parses small statements in batches, and the share fell to 6.0% and 5.5%; it is 4.6% of a 40-statement script.

  Done when `go-googlesql` adds `ParserOutput.Close()` (or equivalent explicit arena release) and `bqlang` adopts it while holding isolated stress tests at `0.00 MiB` `MemoryGrow`.
- [ ] **Bulk WASM AST and formatter RPCs.** Two WASM-crossing paths cannot be eliminated purely in Go:
  1. Compact binary AST export for `sqlir.ExtractFlatASTLocked` in one call (replacing text `ASTNodeBase.DebugString` decoding).
  2. Bulk child-and-location RPC for `formatter` (eliminating remaining `Child`, `GetLocationString`, and abstract getter crossings now that `ParseScript` dominates).

  `bqui`'s static lineage walk (2026-12-04) would use the second RPC as well. Each `Child` call costs two crossings (the call plus `resolveTypeName`) and about 7 allocations. A node's start and end offsets cost 2 crossings, and the full span 4. AST accessors take 9–10% of CPU when building a 40-statement script or re-parsing one edited statement, 22.5% for a typical buffer and 30.5% for many small statements. They also account for 80–95% of the build's allocations. A single call returning each child's kind and byte span would remove most of them.

  Done when each upstream RPC is either landed with a pinned idle P-core A/B improvement (with golden and corpus tests unchanged) or closed with its measured reason.

## Requested by `bqui` (View Partition Discovery)

The `bqui` app previews a view that reads a table with `require_partition_filter` by filtering the view's partition column to its most recent data. Its first version (2026-12-03, branch `worktree-preview-partitioned`, `internal/app/previewfilter.go`) finds the latest partition through `INFORMATION_SCHEMA.PARTITIONS` on the base table. Most such views are authorized views, so the caller cannot read the base table and that lookup fails. The search for recent data moves into `catalog.Store`, which already holds each view's partition column, its dry-run client and `cache.db`. The `bqui` app then only calls the Store when its Preview tab opens, shows "Finding the most recent partition…", and builds the preview's `WHERE` clause from the answer.

- [x] **Run single-identity view-partition engine checks in `e2e/bqverify_partitions_test.go`.** Verified live against `ff-homelab` (`US`, 2026-12-03) and cited in `docs/view-partition-discovery.md` (unfiltered view rejection naming base table and column, dry-run byte drop + `referencedTables`, string literals on `DATE`/`DATETIME`/hourly `TIMESTAMP`, `DATE_ADD` pruning vs `FORMAT_DATE` non-pruning, stepped dry-run widening `15 -> 31 -> 61`, and live `Store.LatestPartition` via `INFORMATION_SCHEMA.PARTITIONS`). A second restricted service account (`BQLANG_VERIFY_RESTRICTED_SA`) was rejected; `Store.LatestPartition` tries `INFORMATION_SCHEMA.PARTITIONS` directly and silently falls back through the view on failure.
- [x] **Adopt `Store.LatestPartition` in `bqui` (implemented and live-verified in `bqlang`).** Shipped `Store.WaitForViewPartition`, `Store.LatestPartition`, `Store.CachedLatestPartition`, and `RestClient.QuerySingleCell` (`catalog/latest_partition.go`, `catalog/view_probe.go`, `catalog/diskcache.go`) with unit, bound, concurrency, cache-TTL, and live `bigquery_verify` coverage. Adopted in `bqui` (`f002e4c8`, merged in `e4a4b547`, 2026-12-03): `latestpartition.go` calls `catalog.Store.LatestPartition` (15 s bound, `"Finding the most recent partition…"` status), and `previewfilter.go` delegates the first required filter to `Store.LatestPartition`, keeping `INFORMATION_SCHEMA.PARTITIONS` only as a fallback on failure or for additional filtered base tables in a multi-table view (up to 4). A separate `bqui` `ROADMAP.md` follow-up (2026-12-07 feedback #7) tracks falling back to `latestpartition.go` when previewing a view without `require_partition_filter` fails on `maximum_bytes_billed`.
- [x] **Pin the lifetime of discovered view partitioning.** Covered by `TestViewPartitionLifetimeProjectTTLAndRefresh` in `catalog/view_probe_test.go` (probed partitioning survives restart via `cache.db` past base `cache_ttl_seconds` up to `project_cache_ttl_seconds`, expires after the project TTL, and drops on `RefreshTable` / `RefreshAll`) and documented in `docs/config.md`.

## Requested by `bqui` (Stale Metadata Recheck)

A `semantic` diagnostic can be a false positive when the cached schema is stale: a column added since the last fetch gives `Unrecognized name: new_col` until the cache entry expires (`cache_ttl_seconds`) or the user refreshes by hand. Errors for tables that are pending or unresolved are already suppressed (`shouldSuppressRefs`), so stale cached schemas are the remaining case. `syntax` diagnostics never depend on metadata and stay out of scope. Requested 2026-12-04. `bqui` handles its own writes separately: after a run, it calls `RefreshTable` on the tables the job wrote.

- [x] **Recheck a failing statement's tables when their metadata is old.** When a statement's analysis ends in a `semantic` error, `bqpls` queues a refetch for each table that statement reads, but only if the table's `fetchedAt` is older than a new option `semantic_recheck_after_seconds`. The default is 60, and 0 turns the recheck off. When a fetch lands, subscribers already trigger a reanalysis, so the error clears if the schema was stale. Requirements:
  1. **Typing:** half-typed names must not cause refetches. Act only when the same error is still present about 2 s after the document's last change.
  2. **Bounds:** a table is rechecked at most once per threshold, even if its schema did not change and the error stays. The table of last-recheck times is capped like `negCache` (`maxNegCacheEntries`), and each analysis rechecks at most 16 tables. A full fetch queue (`ErrFetchQueueFull`) skips the recheck and logs at debug level.
  3. **Static tables:** tables from `schema_dirs` or `PutTable` are never rechecked.
  4. **Offline:** with the BigQuery API off, a recheck only drops the in-memory entry, as `RefreshTable` does.

  The same rule could later cover routines (`No matching signature` after a UDF changes) and models.

  Done when a test with a fake REST client shows four behaviours: a stale schema clears after one refetch; a fresh entry (younger than the threshold) is not refetched; a persistent error refetches at most once per threshold; and a burst of edits causes no refetch. The option must also be documented in `docs/config.md` and listed in `CHANGELOG.md`. `bqui` adopts it by bumping `bqlang` and forwarding the option, if it exposes one.

## Requested by `bqui` (Alignment While Typing)

The `bqui` editor should place each new line where `bqfmt` would place it, while the user types. `SELECT abc⏎` puts the cursor under `abc` (column 7), and typing `FROM` followed by a space on a line indented by 7 moves `FROM` back to column 2, right-aligned to the river that ends with `SELECT`. The rules belong in `bqlang` because the formatter options change them: `indentation`, `align_logical_with_clauses`, `indent_case_when`, `indent_with_clause`, `indent_with_entries` and `newline_before_clause`. A copy of these rules in `bqui`'s JavaScript would drift from `bqfmt`. Design agreed in `bqui` on 2026-12-06 (worktree `indent-guides`).

`bqui` will not call this through `bqpls`. The server applies each `didChange`, diagnostics included, inside its dispatch loop (`handleDidChangeParams` in `lsp/server.go`), so a request typed after an edit waits for that analysis. Monaco's built-in on-type formatting then discards the late answer once the next key changes the document. `bqui` calls the function from Go on its own copy of the text and applies the answer in the page.

- [x] **Add a lexer-only line layout function to `formatter`.** Shipped in `v1.20.0` (`formatter.LineLayout`, `formatter.Layout`, `formatter.MaxLineLayoutBytes` at 1 MiB in `formatter/linelayout.go`) on top of `internal/syntax.Cursor`, without parsing with GoogleSQL or taking the WASM lock, with godoc covering each rule and the bound.
- [x] **Check `LineLayout` against every formatted line in `formatter/testdata`.** Verified in `formatter/linelayout_test.go` with zero wrong columns across all 1,194 `formatter/testdata` cases (space and Enter paths), a recorded no-opinion floor, and the `indentation = 4` negative control.
- [x] **Benchmark `LineLayout` and test its bound.** Measured on an Intel Core i9-13900K pinned to an idle physical P-core (`cpu10`, 5800 MHz) and recorded in `CHANGELOG.md` under `v1.20.0`: 42.2 µs/op (4,144 B/op, 2 allocs/op) on a 10 KiB statement, 20.8 ms/op across the 8,675-line corpus, and 6.18 ms/op (4,144 B/op, 2 allocs/op) at the 1 MiB bound.
- [ ] **Optional: serve `textDocument/onTypeFormatting` from `bqpls`.** Editors other than `bqui` (VS Code) could use `LineLayout` through the standard request, with `\n`, space and `)` as trigger characters. The late-answer problem above applies to them too, so this item waits until a user asks for it.
- [x] **Adopt `LineLayout` in `bqui`.** Shipped in `bqlang` `v1.20.0` and adopted in `bqui` M21 (`6596d674`, merged in `b974a276`, 2026-12-06; `make vm-smoke` 582/582 passed on the Mac Mini). The files `bqui-align.js`, `layout.go`, and `editor_layout_darwin.go` wire Enter, space, `)`, `;`, leading and closing keywords, Backspace, and Tab behind `[ui.editor] align_on_type` (default `true`, in `settings.md` and `schema.go`). Remaining `bqui`-side M21 polish is tracked in `bqui`'s `ROADMAP.md` (in-file `-- bqlang: format.*` directives, visual tab-width expansion, real Backspace/Tab key-event smoke verification, and key-to-realign latency timing on the Mac Mini).

## Requested by `bqui` (Table Completion Searches Beyond the Cache)

`bqui`'s Explorer search always runs both phases of `Store.Search`: it shows cached hits at once, then adds network hits as they arrive (`internal/app/explorersearch.go`). Table completion after `FROM`, `JOIN`, `INTO`, `UPDATE` and `TABLE` goes to the network less often (`runTablePathCatalogSearch` in `internal/analysis/completion_table_path.go`, `v1.24.0`). Once a prefix is typed, it searches live only when the cache has no hit. With one or more cached hits it returns them, and it schedules a background fill only when the index coverage is incomplete and no CTE or temp table matches. A table missing from the cache therefore stays hidden while any cached table matches the prefix. Requested 2026-12-09.

The empty prefix (`FROM ` with nothing typed) keeps its current behaviour: cached items only, no search.

- [x] **Search beyond the cache from the first typed character.** For any non-empty table prefix, return the cached hits at once and always start the network phase of `Store.Search` for the same request, whether or not the cache matched. Mark the list incomplete while that search runs, so the editor re-queries and picks up the new hits; report progress through `bqpls/catalogSearch` as today. A newer keystroke cancels or supersedes the search for the older prefix, and repeated prefixes reuse a search already in flight or just finished. The live search keeps the existing bounds: `maxRootTableSearchItems` results, the per-query candidate cap and the API rate limits. With the BigQuery API off it stays cache-only.

  Implemented in `internal/analysis/completion_table_path.go`, `lsp/server.go`, and `lsp/catalog_refresh.go` (documented in `lsp/PROTOCOL.md` §3.8), and verified with fake REST client tests (`TestServerCompletionSearchesBeyondCache` in `lsp/completion_test.go` and `TestRootTableCompletionAlwaysSearchesBeyondCacheWhenAPIEnabled` in `internal/analysis/completion_table_search_test.go`) covering all four behaviours: cached `a1` discovering uncached `a2` once the live phase lands, zero API requests on the empty prefix, at most one live search per settled prefix across a keystroke burst with in-flight and just-finished reuse, and zero requests with the BigQuery API off. The `bqui` app adopts it by bumping `bqlang`; its `table-completion` smoke flow then checks that an uncached table appears after the first character.

## Requested by `bqui` (Schema of `SELECT *` Views)

Many authorized views consist of `SELECT * FROM <table>`. The `bqui` inspector shows a view's own schema from `tables.get` (`app.SchemaTree`, called from `internal/ui/inspector_darwin.go`). On these views `bqui` reports three gaps (2026-12-10): the schema has no attributes (the Attr column's `R`, `A`, `PK`, `FK`, `P`, `C1`… and `T` markers), some columns have no description, and some field lists are outdated. The view's schema has no partitioning, clustering or keys of its own, and its columns need not carry the base table's descriptions. BigQuery saves that schema when the view is created or replaced, but expands `*` each time the view runs, so a column added to the base table later appears in results and not in the saved schema. When the catalog holds the base table, `bqui` should show the base table's schema under a line that names it. Requested 2026-12-10.

**First step, no `bqlang` change (decided 2026-12-10).** The catalog already writes partitioning and clustering onto a view's own `TableMeta` (`applyExternalLayoutToView` in `catalog/partition_hint.go`, the view probe in `catalog/view_probe.go`) and records where they came from in `PartitionSource`: `external` (the snapshot), `base_table`, `required_error` or `heuristic`. `bqui` reads that entry with `Store.GetTable` or `Store.WaitForViewPartition` and marks `P` and `C1`… on the view's schema, from every source; a `heuristic` partition column is marked as inferred in the tooltip. Attributes come first, and descriptions and field lists wait. Every item below is deferred until that step ships and the snapshot's columns are known.

`bqui` cannot detect these views itself, because the SQL scanner sits under `internal/`. The nearest existing code, `extractSingleViewBaseTable` in `catalog/external_metadata.go`, is unexported and returns the one table of any single-table query, `SELECT a FROM t GROUP BY a` included. Partition hints can use that answer; a schema cannot. It also fills a missing project from the store's default project, while a view may resolve names against its own project (see the verification item below).

The catalog cannot yet supply every attribute. `DecodeTableJSON` reads the full `tables.get` reply, but `TableMeta` has no field for `tableConstraints`, so primary and foreign keys never reach memory or `cache.db`. Mode, policy tags, partitioning and clustering are already kept.

No hidden view query has been reported on these views, so the detector reads `View.Query`. If one appears, the fallback is the view probe's Stage 1 dry run: accept a view whose `referencedTables` holds exactly one base table whose columns match the view's saved schema by name and type.

Decided with `bqui` on 2026-12-10:

1. **Row-filter views count.** `SELECT * FROM t WHERE <predicate>` returns the columns of `t`, so the detector accepts it.
2. **Base tables are usually unreadable.** Most of these views are authorized views, so `tables.get` on the base table is denied. The base schema has to come from the snapshot named by `external_information_schema_columns_id`, which today keeps only partitioning and clustering columns (see `docs/config.md`, *Catalog cache lifetime*). A `tables.get` on the base table stays a second source for the cases where it succeeds. Open: which columns the snapshot carries (type, mode, ordinal position, description, nested field paths), and when the catalog queries it for a full column list. The items below change once that is decided.

- [ ] **Keep table constraints in `TableMeta`.** Add `TableConstraints` (primary key columns; foreign keys with name, referenced table and column pairs) to `TableMeta` and `tableWire`, copy it in `Clone`, and let `MarshalJSON` carry it into `cache.db`. An entry cached before this change has no constraints and reads as a table without keys until it is refetched (`cache_ttl_seconds`, `RefreshTable`); either accept that or make the disk reader treat entries without the new field as stale.

  Done when a `tables.get` reply with a composite primary key and two foreign keys survives decode, `Clone`, a `cache.db` write and a restart unchanged, and the chosen handling of older entries has a test.
- [ ] **Detect pass-through views.** Add an exported `catalog.PassthroughViewBase(query string, view TableRef) (TableRef, bool)` that returns the base table only when the view's query is a single `SELECT * FROM <table> [[AS] alias]`, with an optional `WHERE`. It rejects `* EXCEPT`, `* REPLACE`, extra select items, `SELECT AS STRUCT` and `AS VALUE`, `DISTINCT`, joins and comma joins, `UNNEST`, table-valued functions, subqueries, `WITH`, set operations, `GROUP BY`, `HAVING`, `QUALIFY`, `ORDER BY`, `LIMIT`, `FOR SYSTEM_TIME AS OF`, pipe syntax, legacy SQL views and a reference to the view itself. Like `extractSingleViewBaseTable`, it scans with `internal/syntax` and gives up past `maxViewQueryExtractBytes` (256 KiB).

  Done when a table-driven test covers each accepted and rejected shape, comments and quoted identifiers included, and the bound test passes a query just under 256 KiB and rejects one just over it.
- [ ] **Check how BigQuery resolves an unqualified project in a view.** Add a `bigquery_verify` check in `e2e/` (`AGENTS.md` › Engine claims): create a view whose query reads `dataset.table` without a project, run it from a job billed to another project, and record which project's table it reads. `PassthroughViewBase` fills the project from that answer. The run bills a project, so ask before running it.

  Done when the check passes live and its result is cited in the godoc of `PassthroughViewBase`.
- [ ] **Return a view's base table from the Store.** Add a `Store` method that takes a view's ref and returns the base table's `TableMeta`. It reads the view from the memory or disk cache, applies `PassthroughViewBase` and returns the base table when the catalog holds it. An uncached base table is queued on the existing fetch queue and the call returns at once; the arrival reaches `bqui` through `Subscribe`. Many authorized views read tables the caller cannot open, and the negative cache already backs off a failed fetch, so a `403` or `404` base table is retried only on that backoff (`recordNegativeLocked`). A full queue (`ErrFetchQueueFull`) logs at debug level and returns no answer. A chain of pass-through views is followed up to 4 levels and stops at a cycle. With the BigQuery API off, the method answers from the cache only.

  Done when a test with a fake REST client shows that a cached base table answers without a request, an uncached one is fetched once and notifies subscribers, a `403` base table is not refetched before its backoff ends, a view that is not pass-through answers no, a chain deeper than 4 levels stops with an answer of no, and the API-off store sends no request. The method is listed in `CHANGELOG.md`.
- [ ] **Adopt in `bqui`.** `bqui` bumps `bqlang` and, in the inspector, builds the schema tree from the base table: its current field list, types, modes and every Attr marker, with a line linking to the base table. A column description comes from the view when the view sets one and from the base table otherwise. When the method answers no, the view's own schema stays. Tracked in `bqui`'s `ROADMAP.md`.

## Blocked on `bqui` (Adoption & Verification)

All `bqlang`-side APIs and optimizations for these items shipped in `v1.7.0`–`v1.15.0`; remaining exit criteria execute in the `bqui` repository.

- [x] **Adopt `cost.currency_symbol` for editor cost estimates (`v1.15.0`).** `bqui` keeps `[ui.usage].currency_symbol` as the setting its users edit and forwards it as `cost_currency_symbol`, again on every change; a project's `[cost].currency_symbol` still wins. Covered by `bqui`'s `TestBridgeCostCurrencySymbol` and the smoke check `editor-cost-currency-symbol` (`bqui` `6a8c250`, branch `feat/bqlang-1.15`, 2026-12-03).

- [x] **Decide on delta `publishDiagnostics` and `bqpls/queryCost` protocol.** Decided against (`bqui`, 2026-12-03): a full republish costs the client a few milliseconds. On a Mac Mini M4, typing into the 1.4 MB corpus document republishes a 369 KB diagnostics frame per key; the `bqui` page spends about 0.5 ms parsing each (a `JSON.parse` stand-in), 0.2 ms from arrival to Monaco's marker change and 0.1 ms in its receive handler, and its thread never stalls over 29 ms (23–24 ms with 560-byte frames). `bqui`'s Go side takes 2.7 ms to route a 226 KiB frame and 4.5–7 ms to decode a 765 KiB `bqpls/queryCost`, off the main thread. Measured with `bqui`'s `editor-corpus` profile phase (`cf3064a`) and `TestPublishCostProbe` (`7f2d6a8`).
- [x] **Verify `v1.14.0` allocation, retained-heap, and WASM bounds in `bqui`.** `bqui`'s `internal/sqlorder` parses through `bqlang.ParseScriptLocked` (`6c50fad`). Measured on a Mac Mini M4 with `make vm-profile` (`bqui` `ba7a6dd`, recorded in `bqui` `docs/ROADMAP.md`, 2026-12-03):
  1. `editor` phase, 300 inserts into the 3,000-line document, two alternating runs per side on builds that differ only in the `bqlang` version: v1.13.2 6,255 MB and 36.0 M objects, v1.14.0 2,508 MB and 7.80 M objects (−60% bytes, −78% objects).
  2. `doc-switch` phase, 60 switches among four 240 KiB workbook queries: live heap 67–91 MB, no growth. Closing two of three windows drops it from 246 MB to 115 MB.
  3. `wasm-stress` phase, three windows on a 695 KiB document: `NewWithWASIReserve` reads 44,848 KiB and `base.MemoryGrow` 0 before, during and after.
- [x] **Adopt shipped `bqpls` and `bqconfig` features and run smoke check.** `omitColumns`, `bqconfig.MaxFileBytes` and the completion `textEdit` smoke check were already in `bqui`; `compose.QueryRefs` is removed (`bqui` `f26aa52`).

## Catalog Search & Indexing Follow-Ups

Catalog search matches prefixes, word boundaries, and substrings across cached projects, datasets, tables, views, snapshots, clones, external tables, `YYYYMMDD` shard groups, routines, and models.

- [x] **Rank catalog abbreviations.** `Store.SearchCached` and `Store.Search` fill unused result slots with ordered subsequence matches of 2–64 runes on the final identifier. For example, `sales.pdsord` finds `prod_ds_orders` in `sales`. The scorer rewards adjacent letters, word starts, and camelCase boundaries. Memory and SQLite use the same score and shard recency rules. Each SQLite query scans at most 1,024 candidates for scoring and sets `Truncated` when capped.
- [x] **Persist routine and model listings in `cache.db`.** Dataset explorers can seed up to 1,000 routine or model entries per dataset with `Store.PutRoutineList` or `Store.PutModelList`. Warm reads are served from memory and survive restarts via `cache.db`, using the catalog index retention policy and counting toward the parent-row and byte caps.

## Formatting Options

- [ ] **Support `lsp.FormattingOptions.InsertSpaces = false` (smart tabs).** `bqfmt` right-aligns SQL keyword rivers and column lists with spaces, so converting all leading spaces to tabs breaks alignment when tab width varies. Emit `\t` only for structural `depth` indentation while keeping spaces for river and column padding across `formatter/formatter.go`, `formatter/indent.go`, and `formatter/align.go`.

  Done when `textDocument/formatting` with `insertSpaces: false` preserves river alignment across tab widths 2, 4, and 8 and remains idempotent.
- [ ] **Resolve `keyword_style = "AS_IS"` semantics.** GoogleSQL's AST omits source spans for keywords, so printer visitors pass canonical uppercase strings to `p.keyword(...)`, making `AS_IS` match `UPPER_CASE` for most SQL keywords. Either recover source casing by matching emitted keywords against `internal/syntax` tokens within each node span, or deprecate `AS_IS` for `keyword_style` in `bqconfig.Schema()` while keeping legacy decoding compatibility.

  Done when `keyword_style = "AS_IS"` either preserves input keyword casing across the formatter test suite or is deprecated and documented as an alias for `UPPER_CASE`.
- [ ] **Resolve `max_params_for_single_line_function = 0` semantics.** `PrintOptions.Validate()` and `bqconfig.Schema()` allow `0`, while `isSimpleFunctionParameters` overrides `<= 0` to `2` for zero-value Go structs. Either honor `0` as "always wrap signatures with one or more parameters" (matching `max_cols_for_single_line_select = 0`) or raise the minimum to `1`.

  Done when `Validate()`, `bqconfig.Schema()`, and `isSimpleFunctionParameters` agree on `0`.
- [ ] **Decide clause coverage for `newline_before_clause = false`.** `FROM`, `GROUP BY`, `HAVING`, `QUALIFY`, `WINDOW`, `ON`, `USING`, and DML `SET`/`FROM`/`WHERE` check `NewlineBeforeClause`, whereas `SELECT` `WHERE`, `ORDER BY`, `LIMIT`, `FOR UPDATE`, `WITH`, `RETURNING`, and DDL/procedural clauses emit newlines unconditionally.

  Done when the intended clause set is specified, implemented, and pinned in `formatter/testdata/options_style_compact_inline.toml`.
- [ ] **Review remaining casing boundaries (`pseudo_column_style`, typed literal prefixes).** Decide whether `IsPseudoColumn` should include BigQuery change-history columns (`_CHANGE_TYPE`, `_CHANGE_TIMESTAMP`) and whether typed literal prefixes (`DATE '...'`, `DATETIME '...'`, `TIME '...'`, `TIMESTAMP '...'`, `JSON '...'`, `NUMERIC '...'`, `BIGNUMERIC '...'`) should follow `type_style` or stay on `keyword_style`.

  Done when the rules are decided, implemented if changed, and covered in `formatter/options_behavior_test.go`.

## Deferred

- **Callers of a function whose `CREATE` fails.** Without a `RETURNS` type, the function remains opaque to callers because BigQuery rejects the script at `CREATE`.
- **Statement-cache key that ignores indentation.** Deferred because indentation-sensitive lint rules require exact leading whitespace and start columns.
- **SIMD for parsing, analysis, and formatting.** Catalog subsequence scoring uses CGO-free `simd/archsimd` AVX2 (amd64) and NEON (arm64) kernels behind `GOEXPERIMENT=simd` (`v1.20.0`), but WASM parsing and analysis (57–77% of lint/format CPU) cannot be vectorized in Go, and `runtime.memmove` already uses AVX.
- **Skipping template and comment pre-scans when markers are absent.** Saves only 1.2–2.5% CPU while all 61 repository `.sql` fixtures contain comments or Jinja; `ASTDispatcher.PruneStatement` already skips inactive rules per statement.
- **`ML.PREDICT` schema inference for non-linear model types.** BigQuery rejects `ML.PREDICT` on `ARIMA_PLUS` (use `ML.FORECAST`), requires reservations for matrix factorization, exceeded billing caps up to `1 GiB` during autoencoder probe setup, and reads schemas externally for imported/remote models.
