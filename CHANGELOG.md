# Changelog

All notable changes to `bqlang` are documented in this file.

## [1.32.0] - 2026-12-20

### Added

- Package `sqlspan` reports where comments, string and bytes literals, quoted identifiers, Jinja raw blocks and top-level statements lie in a SQL document. The function `sqlspan.Scan` runs the language server's scanner and statement splitter and returns byte offsets; its statements equal the `bqpls/statements` reply for the same text. An editor can find the statement under the cursor or the statement a selection belongs to, and can trim trailing white space outside literals, without a round trip to the language server. Text over 16 MiB returns an error that wraps `sqlspan.ErrTooLarge` and names the limit. A scan of 16 MiB needs about 40 MB for a hand-written script, 85 to 175 MB for a generated `INSERT` dump and at most 384 MB for any text, a bound reached only by text of one-byte tokens.

### Fixed

- Rule `ST02` no longer replaces a `CASE` in `ORDER BY` or `GROUP BY` with a bare literal, which BigQuery reads as a column position. Before, `ORDER BY CASE WHEN 1 IS NOT NULL THEN 1 END, x DESC` became `ORDER BY 1, x DESC` and returned a different row.
- Rules `ST02` and `ST04` mark a fix safe only when every call it evaluates a different number of times is a built-in function outside a list of non-deterministic ones. The list holds `RAND`, `GENERATE_UUID`, `ANY_VALUE`, `APPROX_QUANTILES`, `APPROX_TOP_COUNT`, `APPROX_TOP_SUM`, `ARRAY_AGG`, `STRING_AGG` and `ARRAY_CONCAT_AGG` without `ORDER BY`, `AEAD.ENCRYPT`, the `KEYS.*` functions that create, add, rotate or rewrap keys, `EXTERNAL_QUERY`, `EXTERNAL_OBJECT_TRANSFORM` and every `AI.*`, `ML.*` and `OBJ.*` function. A temporary function counts as non-deterministic, also when it reuses a built-in name such as `ABS`. Before, a temporary function, for example one that calls `RAND()`, counted as deterministic, and Fix All rewrote its `CASE` into a `COALESCE` that calls it once. `CURRENT_DATE`, `CURRENT_TIMESTAMP` and the other `CURRENT_*` functions stay deterministic, because BigQuery gives each one value per statement, and so do `APPROX_COUNT_DISTINCT` and `HLL_COUNT.*`, whose results do not depend on row order.
- The formatter keeps a chained call such as `( x).LOWER()` when a non-ASCII space (U+00A0, U+2003 or U+3000) follows the opening parenthesis. Before, it printed `x.LOWER()`, a call to a different function.
- A statement's own `cost.*` directives now set its price, its cost warning and its cache entry for offline and dry-run estimates, and a whole-script dry run uses the first statement's settings. The document total is the sum of the statement costs. Before, a statement could show another statement's price or warning, and the total priced every byte at the file rate. When statements use different `cost.currency_symbol` values, the total reads "mixed currencies".
- After the language server rejects an edit, for example one that makes the document larger than 16 MiB, it clears the document's diagnostics and cost, shows one warning that the file is over the 16 MiB limit and that analysis resumes when it is reopened at or under the limit, and answers requests about it with an error until the client reopens it or sends its full text. Before, it applied later edits to its outdated copy, and formatting could return edits computed on text the user no longer had, at the current document version. The limit applies to the text at the end of each change notification, so a notification whose final text fits is applied even when an edit inside it, up to twice the limit, or an earlier edit before a full-text replacement, did not fit. The same rule applies to the full-text change that restores a rejected document.
- Diagnostics computed while a document closes no longer reach the client after the empty list that clears them.
- The table hover prices a full scan with the cost directives of the statement it sits in, as the statement's code lens does.
- With `trimFinalNewlines` off, formatting keeps every trailing blank line of a file with CRLF or CR line endings. Before, only LF endings were counted.

## [1.31.1] - 2026-12-15

### Fixed

- Completion, hover, document tables and inline suggestions find a cached table again when the query spells its dataset or table in another case, provided the cache holds only one spelling. Column completion after `FROM proj.sales.dailyorders` lists the columns of `proj.Sales.DailyOrders` again. A refresh of a stale entry keeps the table's cached spelling.
- Inline suggestions (column lists, join conditions and `MERGE` assignments) format column names and aliases in the configured identifier style, as the formatter does.
- On macOS and Windows, folder configuration paths and globs match a document whose `file://` URI the client sent in lower case.
- A document without a file path, such as one an embedding editor keeps in memory, uses the user configuration file without reading a folder configuration from the working directory.

## [1.31.0] - 2026-12-14

### Added

- With `bigquery_api` and `cost_estimation_enabled` on, the language server checks local semantic diagnostics against BigQuery's free dry run. A dry run that BigQuery accepts, or rejects only for a missing partition filter (reported by `BQP001`), removes the local semantic errors; a rejection replaces them with BigQuery's error at its reported line and column. Statements that are not cost-estimated, such as `BEGIN ... END` scripts and DDL, get a dry run only when they have local semantic errors. Authentication, network and pending states leave local diagnostics unchanged.

### Fixed

- The GoogleSQL language options enable `NULLS FIRST` and `NULLS LAST` in `ORDER BY` and 26 other features that BigQuery accepts, among them `GROUP BY` on `STRUCT` and `ARRAY`, `DECIMAL` and `BIGDECIMAL` aliases, mixed-type `CONCAT` and `||`, adjacent string literals, CTAS column lists, `AGGREGATION_THRESHOLD`, `CLONE DATA` and `ARRAY_FIRST_N`. Valid queries that use them no longer get semantic errors.
- The catalog bridge resolves stored scalar and aggregate UDFs and table functions from their `returnType`, `returnTableType` and table arguments, and adds BigQuery's built-in table functions (`EXTERNAL_QUERY`, `APPENDS`, `CHANGES`, `GAP_FILL`, `RANGE_SESSIONIZE`, `AI.*` and the `ML.*` inspection and prediction functions). External tables expose `_FILE_NAME`.
- `DECLARE` without a type takes the type of its `DEFAULT` expression, and statements with positional `?` parameters are analyzed in positional mode. Mixing `?` and `@name` parameters is still an error.
- Rule `BQC004` accepts BigQuery's standard transaction block: `BEGIN TRANSACTION` first in the `BEGIN` block (after literal `DECLARE` statements only) and nothing that can fail after `COMMIT TRANSACTION` or `ROLLBACK TRANSACTION`.
- Rules `ST02` and `ST04` offer their rewrite only when the compared `CASE` operands are token-for-token equal. Before, operands that differed in window modifiers, JSON keys or positional parameters could be merged, changing the query's result.
- The formatter keeps the case of dataset paths, schema targets, possible JSON keys, catalog objects (models, connections, property graphs, policies, indexes) and qualified user routines when it applies identifier and function styles. Recognized built-ins and table references are styled as before. Before, a style could change the target of statements such as `DROP SCHEMA`.
- The formatter keeps Jinja conditional suffixes in a `SELECT` list intact, trailing commas included, so neither rendered branch gains a spurious `AS`. A comment after a wrapped trailing comma stays in place on the next pass.
- The formatter rejects negative or excessive indentation, checks output size before it grows the output, and reports input it cannot print instead of dropping it silently. Comment-only input is kept.
- Catalog lookups fold only project IDs. Datasets and tables that differ only in case stay distinct in SQL analysis, listings, refresh watermarks, access tombstones and wildcard rechecks; the folded public lookup returns a match only when one spelling exists.
- Static schemas (`schema_dirs` and direct inserts) share one memory budget. A file over 8 MiB, a walk cut at its entry or depth limit, or a table over the budget is reported as an error by `bqlint` and as a warning by the language server, naming the skipped path or table. A replacement over the budget keeps the previous table.
- Metadata refreshes that hit a row or page cap resume from a tie-breaking cursor across restarts, so rows with equal timestamps are not skipped. A capped `__TABLES__` batch keeps its cursor until every dataset in it is read, and refreshes rotate through remaining locations and fallback datasets. A dataset found in both caches is counted once.
- A table lookup that sees a stale entry while another request refreshes it no longer starts a second fetch. The method `RefreshTable` still forces a fetch.
- The CLI and the language server include the external column source and partition in their shared store key, so stores are not reused across those settings.
- Offline cost estimates count case-distinct tables separately and label totals with unknown table sizes as partial in diagnostics and tooltips, instead of reporting them as a complete upper bound.
- The language server ends the session with a resynchronization error when it can no longer hold queued incremental edits, instead of applying later edits to stale text, and names the document in the warning. On end of input or `shutdown` it releases pending client calls and drains in-flight requests, so it cannot deadlock waiting for a client.
- Language server replies stay within bounds: document table replies budget nested fields, references and metadata across the whole reply and mark omissions, and oversized JSON-RPC request IDs get a reply with a null ID.
- Folder walks enforce their entry limit while reading each directory, and `bqlint` applies the file size limit to SQL read from standard input.
- Cached lint fixes copy their replacement text, so a cached fix no longer keeps its whole source document in memory. The editor cache counts lazily built outlines, scope indexes and shared token pages once, and an evicted document's state is not restored by a late read.
- Editor ranges that end at a file's last line work when the file's length falls exactly on a line-index chunk boundary.

### Changed

- Catalog search copies labels only for returned hits and sorts compact records, cutting allocations for a search over 1,000 labeled tables from 3,069 to 1,069. Long-key table lookups no longer allocate, and repeated lookups with a non-matching case read SQLite once.
- Fuzzy catalog search adds a 48-lane AVX2 kernel and unrolls the NEON kernel for long terms. Measured end-to-end search time fell 12.5% for 48-character queries on an i9-13900K, and 15% to 26% for 24- to 64-character queries on an Apple M4. Short queries are unchanged.
- Runs of equal-width ASCII edits reuse text storage and line offsets, so 256 one-byte edits to a 256 KiB document allocate 0.5 MB instead of 67 MB.

## [1.30.0] - 2026-12-11

### Added

- Package `catalog` adds `SearchPredicate.Window` (`TimeWindow{Since, Until}`, either bound optional). Catalog search keeps a dataset, table, shard group, routine or model when its creation or last modification time falls in the window, drops objects with neither time, and drops projects. The window is applied in memory and pushed into `cache.db` queries before `LIMIT`. The method `TimeWindow.Matches` exposes the same test, and every hit a windowed search returns passes it.
- `SearchHit` gains `CreationTime` and `ModifiedTime` (`creationTime`, `modifiedTime` in JSON, omitted when unknown), filled from `cache.db` for windowed searches. The type `DatasetSummary` gains both times, `TableSummary` gains `ModifiedTime`, and `ObjectSummary` gains both times, which `PutRoutineList` and `PutModelList` callers fill from `routines.list` and `models.list`.
- Package `catalog` adds `Store.RefreshObjectTimes`, which reads dataset times from regional `INFORMATION_SCHEMA.SCHEMATA` and table modification times from regional `INFORMATION_SCHEMA.TABLE_STORAGE` for the index's projects and locations.
  - It runs only when called, never from the background index, and at most once a day per project and location.
  - It reads only rows newer than the last time it received, minus one hour. After a run cut by a row or page cap, the next run starts at that time, so it keeps making progress.
  - When `TABLE_STORAGE` is refused or over its limits, it reads `dataset.__TABLES__`, 20 datasets per query, and does not try `TABLE_STORAGE` again for 30 days or until `RefreshInformationSchema`. A refused `__TABLES__` batch is split until the failing dataset is alone, and that dataset is skipped for 24 hours.
  - It keeps every time it receives, up to 200,000 tables and 50,000 datasets, so a table or dataset listed after the refresh still gets its time.
  - A call returns at once when every pair is fresh, joins a call already running, stops when its last caller cancels, covers at most 64 pairs, and reports progress in `CatalogIndexStatus.ObjectTimes`.
  - Each query is billed, at least 10 MB for the regional views, under `InfoSchemaMaxBytesBilled`.
- `ObjectTimesRequest.PartitionsCopy` makes `RefreshObjectTimes` also read table modification times from a user's copy of `INFORMATION_SCHEMA.PARTITIONS`.
  - It sends one aggregated query a day that reads only rows newer than the last time received, minus one day, under the caller's byte limit, and runs even with `UseInformationSchema` off.
  - It also covers tables the user cannot read, such as those behind authorized views.
  - Errors, refusals included, are reported in `CatalogIndexStatus.ObjectTimes.CopyError` until a query succeeds or the caller stops passing a copy.
- A view's modification time is the latest of its own and its base tables' times, through views of views up to depth 4. Search with or without a window, `SearchCachedTables`, `DiscoverTables` and `PickerReader.Names` all report that time.
  - Base tables come from the view SQL of cached `tables.get` entries and, during `RefreshObjectTimes`, from `INFORMATION_SCHEMA.VIEWS` for views that changed, have no lineage yet, or were read more than seven days ago.
  - Tables passed to a table function as `TABLE x` count as base tables, and a wildcard table counts with the newest of the tables it covers.
  - Base tables with no known time are skipped. A view with legacy SQL or more than 16 base tables keeps its own time.
- `RefreshInformationSchema` makes the next `RefreshObjectTimes` run a full one, refused regional views included.

### Changed

- `cache.db` schema v9 adds creation and modification times to the table, dataset, routine and model listings and to cached `tables.get` entries, filling the latter from their stored payloads. It also adds the stored object times, view lineage, and the base tables' time of views. Listings cached by older versions gain times when next re-listed; their stored ETags are cleared so that re-listing reads them. Older bqlang versions keep working on a v9 cache.
- Older bqlang versions drop the times of the listings they rewrite on a v9 cache, until the next full refresh: `RefreshInformationSchema` followed by `RefreshObjectTimes`.

## [1.29.1] - 2026-12-11

### Fixed

- Package `catalog` treats an HTTP 400 with reason `invalid` on a metadata request as a refusal of that one object, such as a linked dataset whose link was removed (`Linked dataset p:ds is unlinked`). Background indexing logs it at `INFO`, skips the dataset for 24 hours, and keeps `CatalogIndexStatus.LastError` clear; an HTTP 400 for any other reason still sets it. The error still wraps `ErrAPIError`.

## [1.29.0] - 2026-12-10

### Added

- Package `catalog` adds `CatalogIndexStatus.LastErrorScope` (`lastErrorScope` in JSON), naming the failing index request (such as `tables of p.ds`, `datasets of p`, `the project list`, or `INFORMATION_SCHEMA.TABLES`/`COLUMNS` for a project and location), and raises server error snippet truncation in `bqrest.go` and `dryrun.go` from 256 bytes to 1 KiB on UTF-8 rune boundaries.

### Fixed

- Package `catalog` skips expected per-scope refusals during background indexing (HTTP 403 / `accessDenied`, VPC Service Controls, 404 deleted datasets or tables, queries over their byte cap, and rejected references) by logging them at `INFO` without degrading `CatalogIndexStatus.LastError`.
- Any real catalog indexing error clears on the next successful request or via `Store.ResetIndexState`, and rate limits stay in `CatalogIndexStatus.RateLimited` without setting `LastError`.
- Failed credentials (HTTP 401 or missing OAuth tokens) no longer tombstone projects or datasets as forbidden for 24 hours, so indexing resumes as soon as authentication succeeds.

## [1.28.2] - 2026-12-10

### Fixed

- Packages `internal/sqlir`, `linter`, and `internal/analysis` classify `TableScanInfo` entries by `TableScanUsage` (`TableScanInfo.IsDataReadScan`) so non-read `ResolvedTableScan` nodes no longer trigger false `BQP001`–`BQP003` diagnostics, inflate offline `DocumentCost` estimates, or interfere with `BQP004` scalar-CTE and `BQM002` bounded-scan checks: `CREATE TABLE ... CLONE`, `CREATE SNAPSHOT TABLE ... CLONE`, `CREATE TABLE ... COPY`, `CLONE DATA`, `CREATE`/`ALTER` `SEARCH` and `VECTOR` indexes, `CREATE`/`ALTER` row access policies, `CREATE PROPERTY GRAPH`, `CREATE VIEW`, `CREATE MATERIALIZED VIEW`, `CREATE TABLE FUNCTION`, `INSERT INTO` / `|> INSERT INTO` targets, and unconditional `TRUNCATE TABLE` are excluded from read-scan checks while preserving `Hover`, navigation, and `DocumentTables`.
- `EvaluateScanPredicateStates` in `internal/sqlir` evaluates `MERGE` target partition and clustering pruning jointly across `ON` and target-reading `WHEN` clauses, pruning `WHEN MATCHED AND` and `ON FALSE ... WHEN NOT MATCHED BY SOURCE AND` patterns while blocking `ON`-only target pruning whenever an unguarded `WHEN NOT MATCHED BY SOURCE` clause is present.
- `ScriptOverlay` in `internal/sqlir` preserves schemas, `PARTITION BY`, `CLUSTER BY`, and `OPTIONS(require_partition_filter = ...)` across `CREATE TABLE` (`CLONE`, `COPY`, `LIKE`, explicit DDL), `CREATE`/`DROP SNAPSHOT TABLE`, and `ALTER TABLE ... SET OPTIONS`, fixing zero-column overlay errors on script clones and copies; rule `BQP016` also flags explicit `require_partition_filter = FALSE` on `CLONE` and `LIKE` statements.
- `ScopeIndex` and `DocumentTables` index `CREATE [EXTERNAL] TABLE ... LIKE`, `CREATE`/`ALTER` indexes, `CREATE`/`ALTER`/`DROP` row access policies, `LOAD DATA`, `FOREIGN KEY ... REFERENCES`, and `CLONE DATA` table paths so `bqlint --bigquery-api` prewarms them on a cold store and table roles stay accurate.

## [1.28.1] - 2026-12-10

### Fixed

- Packages `formatter`, `extensions`, and `internal/syntax` resolve template projection, comment preservation, diff hunk anchoring, and scaling defects: composite Jinja identifiers preserve variables, inline control/raw blocks, and inline `{# ... #}` comments without injecting stray `AS` clauses; expression, GQL pattern, delimited subquery, and DDL `DEFAULT` printers keep closing delimiters off `--` and `//` line comments for second-pass idempotence; `-- bqlang: format off` regions keep leading and trailing comment indentation without duplicating semicolons; context-sensitive keyword separation in `ProjectSQL` preserves `NOT IN` polarity, composite identifiers, and 1:1 `OffsetMap` spans; Myers diff anchoring and `OPTIONS(...)` comment retention preserve surrounding SQL layout; nested template block unwrapping enforces explicit depth and step caps (`32` and `64`) alongside a shared single-pass `O(N)` line-comment scanner (`WalkLineCommentJinjaTags`) and `ApplyAll` slot tracker (`-87.9%` wall time and `-97.0%` allocations at `300` tags); and `RevertAll` plus comment-free parenthesis checks skip redundant allocations and linear comment scans.
- Package `catalog` fixes schema v6 search, TTL lifecycle, usage tracking, and script overlay bugs: SQLite disk search adds chunked (`500`-row keyset) `friendly_lower` backfills and partial `WHERE friendly_lower != ''` indexes that keep covering-index prefix and substring speed (`+0.33%` geomean across `100k` tables) while falling back safely when partial indexes are absent; `cache_ttl_seconds = 0` alongside per-project `project_cache_ttl_seconds` overrides records bounded in-memory session freshness, `403` tombstones (`memIndexMeta`), and usage counts across `flush()` without re-crawling unconfigured projects on every cycle; temporary `_SESSION`/`_script` datasets stay excluded across cold loads and `PruneExpired`; permanent qualified `DROP TABLE` statements preserve `_SESSION` shadows in `ScriptOverlay.RemoveTable`; and stack-buffer normalization removes heap allocations from `ScriptOverlay.lookup`.
- Packages `bqconfig`, `linter`, and `internal/lintcli` harden autofixes, config inheritance, caching, and memory scaling: rule `ST02` removes false parenthesized exemptions and checks `STRUCT(...)` constructor fields before dropping `CASE` wrappers under `Safe` autofix; rule `RF03` qualifies fields across same-named nested `STRUCT` scopes; multi-level `extends` chains anchor `lint` globs to their declaring directories so intermediate overrides preserve `../` sibling and `/**/` patterns; legacy `[lsp]` migration ignores blank severity/currency values; directory walks apply shared skip and ignore bounds; statement-level `-- bqlang: lint.resolve = true` directives preserve `lint_cache.db` hits while invalidating on schema edits; `buildAnalysisStoreForDefaults` seeds only referenced objects (`O(|referenced|)`) instead of cloning the full catalog; script temp-table tracking handles single-backtick, 3-part `_SESSION`, `BEGIN...END`, and derived-table alias scopes; and `PreparedStatement` packs its boolean flags to stay at `256` bytes.
- Packages `internal/sqlir`, `internal/analysis`, and `lsp` fix concurrency, scoping, completion, navigation, and memory layout defects: `Server.Serve` and `Server.Close` synchronize lifecycle shutdown races cleanly; `ScopeIndex` enables forward CTE visibility within the same `WITH RECURSIVE` clause while blocking pipe `|> WITH` backward leakage; `DocumentTables` uses AST-scoped alias matching across `SELECT`, `UPDATE`, `MERGE`, derived tables, implicit pipe array joins, and `_SESSION` temp paths; pipe completion preserves prior stage columns inside unclosed expression and function parentheses (`TRIM`, `COALESCE`) while bounding nested `FOR...IN` frames (`8`) and candidate repairs (`2`) outside `wasm.WithLock`; script analysis supports `@@error.*` exception variables, nested `WITH(...)` expressions, and local `CREATE TEMP FUNCTION` plus `|> CALL` navigation; Go-to-Definition handles temp-table DDL and unparsed `_SESSION` tokens; binary search replaces linear statement scans; and moving unused per-statement slices to `DocumentSnapshot` shrinks `AnalyzedStatement` to `144` bytes.

## [1.28.0] - 2026-12-10

### Added

- Package `bqconfig` adds the LSP options `external_information_schema_partitions_id` and `external_information_schema_partitions_partition` (`externalInformationSchemaPartitionsId`, `externalInformationSchemaPartitionsPartition` in client settings). They name a copy of `INFORMATION_SCHEMA.PARTITIONS` and its snapshot partition column, are validated like the `columns` options, merge across config layers, and migrate from legacy `[lsp]` tables. The catalog does not read them; clients use them to list partitions that an authorized view hides (`docs/config.md`).

## [1.27.0] - 2026-12-10

### Added

- Package `catalog` adds `Store.HotDatasets`, which returns the starred datasets (`IndexConfig.PriorityDatasets`) in their configured order, then the datasets with the highest decayed usage score down to the indexer's warm threshold. It reads only local state and returns at most 32 datasets, leaving out temporary ones.
- Table-path completion with an empty prefix (`FROM ` with nothing typed) offers, after the default dataset's tables, the cached tables of up to 8 hot datasets, at most 25 from each. It stays cache-only and sends no API requests (`lsp/PROTOCOL.md` §3.8).

### Fixed

- An unqualified table path (`FROM`, `JOIN`, `INTO`, `UPDATE`, `TABLE`) sorts CTEs and temp tables first, then tables and date-shard groups, then datasets, then projects. Before, every matching dataset sorted ahead of every matching table, so `FROM cov` listed the `covid19_*` datasets before any table.
- Table-path completion accepts a partial segment that starts with a digit (`FROM 3040|`, which lexes as a number) and matches it against table names as a substring or subsequence, inserting the full path. Before, it offered nothing.

## [1.26.0] - 2026-12-10

### Added

- With `IndexConfig.UseInformationSchema` on, package `catalog` reads the partitioning and clustering columns of every table per project and location from `INFORMATION_SCHEMA.COLUMNS` and ranks them above the external snapshot, `tables.get`, and `cache.db` (`docs/view-partition-discovery.md`). The pairs are the indexed projects crossed with the new `IndexConfig.InfoSchemaLocations`, or each project's dataset locations when that list is empty. The background index loads each pair once per cache TTL and after `Store.RefreshAll`, and `Store.RefreshInformationSchema` reloads them at once, counting the queries in `InfoSchemaRefresh.ColumnQueries`. When BigQuery denies the regional view, the store reads the dataset-qualified views, 20 datasets per `UNION ALL` query, splits a denied batch until the unreadable dataset is alone, and skips that dataset for 24 hours. Results persist in `cache.db` (at most 1,024 pairs), and memory holds at most 200,000 tables.

### Fixed

- Partitioning and clustering from the external `INFORMATION_SCHEMA.COLUMNS` snapshot now outrank `tables.get` and the `cache.db` entry for tables as well as views. The store applies the snapshot to every non-static entry as it enters memory and to every entry in memory after each load, and a view whose base table is in the snapshot takes its layout even when the Stage 1 dry run fails.
- `Store.ClearNegativeCache` during a failing snapshot load retries the load when it ends instead of waiting out the failure backoff.

## [1.25.0] - 2026-12-09

### Added

- Package `catalog` adds `Store.RefreshInformationSchema` to reload table lists across known datasets via `INFORMATION_SCHEMA.TABLES` queries (filtered by optional locations), falling back to `tables.list` for datasets not answered or only partially answered. Concurrent calls serialize on `Store.infoRefreshMu`, run even when the background indexer is disabled, and do not record backoff against background indexing on failure.
- Table-path completion runs the live network phase of `catalog.Store.Search` for any non-empty prefix when the BigQuery API is enabled, returning cached hits immediately with `isIncomplete` set so editors re-query once live hits land while keeping empty-prefix completion strictly cache-only. Background fills debounce by 150 ms, cancel superseded prefixes on newer keystrokes, reuse in-flight or recently completed searches (5 s window, capped at 64 entries), and reset reuse on explicit catalog or table refresh commands (`lsp/PROTOCOL.md` §3.8).

### Fixed

- Rule `RF02` (`unqualified-column-multi-table`) eliminates false positives on correlated `UNNEST` and multi-table joins while preserving `TierHybrid` monotonicity: implicit path-expression unnests (`FROM t AS u, u.events AS e`, `CROSS`/`LEFT JOIN u.events`, and correlated subqueries over outer array paths) reclassify as `UNNEST` sources; resolved `OVER`, `WINDOW`, `QUALIFY`, and `ORDER BY` clauses recognize unaliased `UNNEST` struct fields and ignore nested scans inside `UNNEST(ARRAY(SELECT ...))`; opaque unaliased `UNNEST` scopes defer cleanly; pipe `|> AS` collapses joined sources to one alias until a subsequent `|> JOIN`; `EXTRACT` parts, `DATE_DIFF`/`DATE_TRUNC`/`LAST_DAY`/`NORMALIZE`/`PROPERTY_EXISTS`/`FILTER_FIELDS`/`REPLACE_FIELDS` special arguments, BigQuery pseudo-columns, Jinja expression placeholders, routine parameters, outer `UNNEST` aliases, and script `DECLARE` variables (via `StmtContext.ScriptVars`) are exempt.
- `internal/sqlir` recovers `FlagParenthesized` when GoogleSQL's two-argument `ExtendNodeRight` leaves a trailing child's closing `)` immediately after `parent.End` (such as `PARTITION BY a, (0)` and `OVER (PARTITION BY a, (b))`), extends `parentOwnsChildParens` to cover that token, and registers `ASTTypeParameterList` in `ownsParensDirectly`.

## [1.24.0] - 2026-12-08

### Added

- Package `catalog` adds `TextFilter`, `LabelFilter`, `SearchPredicate`, `SearchKindsLeaf`, and `SearchRequest.Predicate` for structured multi-term, negated, hierarchy-scoped, and label-based catalog search. `Store.SearchCached`, `Store.Search`, and `PickerReader.Names` push positive and negated predicates into SQLite before `LIMIT`, keep SIMD subsequence fallback active for single-term leaf or bare predicates while enforcing all remaining constraints, narrow live `datasets.list` and `tables.list` fills by project and dataset filters (keeping label-only and negation-only queries local-only), and cap normalized inputs at 32 terms per `TextFilter` and 16 `LabelFilter` entries (`SearchUpdate.Truncated = true` on overflow).
- `TableSummary`, `DatasetSummary`, and `SearchHit` now carry `Labels map[string]string`, populated from BigQuery `datasets.list` and `tables.list` sparse field projections, `TableMeta`, `PutDatasetList`, and `PutTableList`. The SQLite disk cache migrates to schema v5 (`object_label_cache` `WITHOUT ROWID` and `idx_object_label_kv`), preserves existing table labels across `INFORMATION_SCHEMA` refreshes, removes orphan label rows during expiry and eviction, and hydrates labels onto returned disk hits.
- `PickerReader.WalkMetadataFiltered` pushes `Project`, `Dataset`, `Leaf`, and `Labels` filters into `table_cache` SQLite queries before reading or decoding payloads while ignoring `Predicate.Any` so callers can match bare terms against column names and descriptions. The existing `PickerReader.WalkMetadata` method delegates to `WalkMetadataFiltered` with an empty predicate.

## [1.23.0] - 2026-12-08

### Added

- Optional settings `external_information_schema_columns_id` and `external_information_schema_columns_partition` (with camelCase aliases in LSP client configuration and the bundled VS Code extension, documented in `docs/config.md`, `docs/view-partition-discovery.md`, and `lsp/PROTOCOL.md`) let `catalog.Store` ingest a bounded daily snapshot of partitioning and clustering metadata on cold load. The store persists snapshot rows in SQLite `cache.db`, detects standard or custom column names, partition predicate types, boolean flags, and job location (with one fallback from a 1-day slice to a 2-day slice when empty), records `PartitionSource` provenance on `TableMeta` so external metadata supersedes prior heuristic or legacy view cache entries, and copies the contiguous leading prefix of matching clustering columns onto single-table views while preserving `RequirePartitionFilter`.

### Fixed

- Delimited subqueries in the formatter (`IN`, `NOT IN`, `EXISTS`, `ARRAY`, scalar, and quantified `ANY`/`ALL`/`SOME`) align inside a dedicated nested printer and indent each non-empty line via `indentCodec.indentLines`. That isolation stops raw query clause cells from leaking into left-aligned `WHERE ... AND ...` contexts, keeps indentation intact on clauses wider than `SELECT` (such as `QUALIFY`), prevents function-call left-hand operands (`COALESCE(...) IN (...)`) from shifting on the opening line, and preserves linear allocation scaling on deeply nested subqueries.
- Binary expression comment flushing (`flushCommentsBeforeOperator`) skips closing parentheses alongside whitespace when locating the operator token. Trailing comments after parenthesized left-hand operands stay idempotent across repeated formatting passes.
- `formatter.LineLayout` keeps `operandCol` and `onOperandCol` fixed across consecutive `AND`/`OR` lines rather than ratcheting four columns right on each Enter+paste edit. It also guards `onQueryClause` from widening the clause river past `riverEnd`, records `clauseFirstExprCol` on group, `CASE`, and template openers, and aligns operator continuations inside `JOIN ... ON` to `onOperandCol`.
- Rule `BQC001` (`not-in-nullable-subquery`) analyzes three-valued logic predicates across `WHERE`, `HAVING`, `QUALIFY`, inner-join `ON`/`USING`, and pipe `WHERE` clauses, and propagates bounded non-nullability through CTEs, derived tables, set operations, and safe pipe stages. Unsafe shapes (`ROLLUP`/`CUBE`/`GROUPING SETS`, outer-join nullable sides, `NOT(AND)`, empty-set `NOT IN`, and correlated outer qualifiers) still emit warnings.
- Completion returns an empty list after closed backtick identifiers and explicit `AS` alias keywords. After completed table references in `FROM`, `JOIN`, or DML target clauses, it suggests only valid following SQL clause keywords without waiting on cold table schemas.

## [1.22.0] - 2026-12-08

### Added

- Table-path completion (`FROM`, `JOIN`, `INTO`, `UPDATE`, `TABLE`) now queries `catalog.Store.SearchCached` and `Store.Search` over the 30-day SWR catalog index instead of legacy TTL-bound lookups. It supports subsequence abbreviations, cross-project one-segment paths with full-path `TextEdit` replacement, `YYYYMMDD` shard-group collapsing into backtick-quoted wildcards (expanding individual shards once digits are typed), and priority ranking via `Store.IndexConfig`. The method `Snapshot.CompleteWithHooks` lets callers receive progress updates and schedule bounded background live fills while returning cached hits immediately.
- The `bqpls` server advertises `capabilities.experimental.bqplsCatalogSearch` and publishes `bqpls/catalogSearch` progress notifications during table-path completion (`lsp/PROTOCOL.md`). When local cached hits exist and unindexed catalog scope remains, the server returns cached items immediately and runs at most one cancelable background `Store.Search` live fill (3 s timeout, drained on shutdown); cold misses run live fills synchronously within that timeout.
- Package `bqconfig` exposes `ContainsDirectiveMarker`, `DirectiveOverlay.StatementAtOffset`, `DirectiveOverlay.ForOffset`, and `DirectiveOverlay.IsFormatSkippedAt` so editor layout passes can resolve statement-scoped `-- bqlang:` directives and `format skip` / `format off`..`format on` regions at a cursor byte offset.
- The `DocumentCostSummary` payload exposes a `Pending` boolean field (`"pending,omitempty"`) populated from `anyPending` in `applyDocumentCostStatusWithDryRun`, letting clients distinguish settled offline estimates from estimates still waiting on in-flight dry-runs.

### Changed

- Rule `BQP004` (`select-star-persistent`) now flags `SELECT *` only when columns are discarded downstream (in CTEs, derived tables, pipe chains, `MERGE`/`UPDATE` sources, or `CREATE TEMP TABLE` definitions across scripts) or written to persistent outputs (`CREATE TABLE AS`, `CREATE VIEW`, `CREATE MATERIALIZED VIEW`, `INSERT`, `EXPORT DATA`, `CREATE MODEL`, `CREATE TABLE FUNCTION`, and unreferenced temp tables). Top-level `SELECT *` queries, whole-row reads (`TO_JSON`, `SELECT alias`), `SELECT DISTINCT *`, and set operations pass without warning; under catalog resolution, `BQP004` suppresses when every schema column is consumed and narrows its `DisplayOnly` expansion to referenced columns.

### Fixed

- Interactive `SELECT` and `WHERE` completion prewarms missing `FROM`/`JOIN` tables (skipping temp tables), awaits pending fetches instead of gating on an empty item list, sets `IsIncomplete` while fetches remain pending, and shares table-column extraction across both token-fallback paths when phantom AST parsing fails.
- Partition-pruning and reference rules (`BQP001`–`BQP006`, `RF02`) now match verified BigQuery behavior for `UNNEST()` queries: `ResolvedArrayScan.JoinExpr` predicates in `JOIN UNNEST(...) ON` are recorded as non-pruning (with `BQP001`/`BQP002` suggesting `WHERE` or `IN UNNEST(...)`), `UNNEST` element and `WITH OFFSET` scan dependencies no longer pass partition pruning on same-table or standalone array joins, pure `FROM UNNEST(...)` scopes are exempt from `BQP006`, and `RF02` counts only non-`UNNEST` `FROM` sources (verified across 21 shapes in `e2e/bqverify_partitions_test.go`).
- The `catalog.Store.OpenPickerReader` helper passes `_busy_timeout=5000` on its read-only SQLite URI so concurrent cache writes do not immediately fail picker reads with `SQLITE_BUSY`.

## [1.21.0] - 2026-12-06

### Added

- `catalog.Store.OpenPickerReader` returns a `catalog.PickerReader` backed by an isolated read-only SQLite connection (when a disk cache exists) and the store's in-memory catalog without filling editor caches. `PickerReader.Names` matches Explorer filtering, shard grouping, and ranking; `PickerReader.WalkMetadata` snapshots in-memory tables under the SWR retention TTL, deduplicates case-insensitively against `table_cache`, filters temporary datasets in SQL, pages retained disk records in 64-row batches with a bounded eligible-row cap, and reports partial scans on oversized or corrupt payloads.
- `format.create_as_parentheses` (`ALWAYS`, `NEVER`, or `AUTO`, defaulting to `ALWAYS`) controls parentheses around `AS <query>` bodies in `CREATE TABLE`, `CREATE VIEW`, `CREATE APPROX VIEW`, `CREATE MATERIALIZED VIEW`, `CREATE TABLE FUNCTION`, `CREATE MODEL`, and `EXPORT DATA`. Parenthesized bodies render `AS (` on one line while preserving inner child-query parentheses and surrounding comments; `AS GRAPH` bodies stay unwrapped.
- `bqpls` honors LSP `FormattingOptions` in `textDocument/formatting`. `bqconfig.LoadedConfig.FormatIndentationDefined` tracks whether `format.indentation` was set in configuration so `TabSize` applies only as a fallback (with in-file directives keeping precedence), and explicit `InsertFinalNewline` and `TrimFinalNewlines` flags override `bqfmt` defaults when present.

### Changed

- `lsp.FormattingOptions.TrimTrailingWhitespace`, `InsertFinalNewline`, and `TrimFinalNewlines` changed from `bool` to `*bool` so omitted JSON fields remain distinct from explicit `false`.

### Fixed

- Formatter `PrintOptions` and directives now take effect across edge cases: statement-scoped `-- bqlang: format.align_trailing_comments` directives use separate aligned and unaligned line-comment sentinels; parameterized container types (`ARRAY`, `STRUCT`, `RANGE`, `MAP`, `TABLE`, `FUNCTION`) and templated `ANY` types follow `type_style`; pipe `|> WHERE` and `|> JOIN ... ON` honor `align_logical_with_clauses` in both formatting and `LineLayout`; `min_joins_to_separate_in_blocks` ignores zero-join and comma-only `FROM` clauses and separates following clauses; narrow `soft_max_cols` settings below 40 lower the nested printer floor; and `PrintOptions.Validate` and `bqconfig.Schema` require `format.indentation >= 1`.
- Opening a legacy catalog disk cache initializes picker metadata cleanly without errors.

## [1.20.0] - 2026-12-06

### Added

- `formatter.LineLayout`, `formatter.Layout`, and `formatter.MaxLineLayoutBytes` (1 MiB) compute typing-time indentation and Tab/Backspace alignment stops using a lexer-only pass without parsing or taking the WASM lock. It covers query clause rivers, `AlignLogicalWithClauses`, `CASE`/`WHEN`/`ELSE`, `WITH`/CTE options, procedural blocks, pipe operators, and `OVER` windows, verified with zero wrong columns across all 1,194 `formatter/testdata` cases. On a 13th Gen Intel Core i9-13900K pinned to an idle physical P-core (`cpu10`, 5800 MHz), `BenchmarkLineLayout` runs in 42.2 µs/op (4,144 B/op, 2 allocs/op) on a 10 KiB statement, 20.8 ms/op across the 8,675-line corpus, and 6.18 ms/op (4,144 B/op, 2 allocs/op) at the 1 MiB bound.
- `internal/syntax.Cursor` streams SQL and Jinja tokens in a single pass without allocating a token slice while preserving path-dot lookbehind parity with `Scan`.
- Catalog search fills remaining slots with ordered subsequence matches (2–64 runes) on the final identifier across warm memory, SQLite cache, and live fallback, ranking adjacent letters, word starts, and camelCase boundaries behind exact, prefix, and substring tiers. Scoring uses CGO-free `simd/archsimd` AVX2 (amd64) and NEON (arm64) kernels behind `goexperiment.simd` with a scalar SWAR fallback on default builds.
- Catalog routine and model listings (`Store.PutRoutineList`, `Store.PutModelList`) persist in `cache.db` across restarts, replace atomically, and evict with their parent under existing cache caps, with bounded memory caching, internal-dataset filtering, and shard recency tie-breaking via `table_cache.shard_base_lower`.

### Changed

- Removed repository-tracked `CLAUDE.md`; agent notes live outside the repository and are linked in as ignored `AGENTS.md`.

## [1.19.0] - 2026-12-05

### Added

- Catalog search spans projects, datasets, tables, and date-sharded table groups. Consumers can use `Store.SearchCached` for immediate local results and `Store.Search` to refresh them.
- A background catalog indexer coordinates work across processes through a SQLite lease. It prioritizes recently used datasets and uses ETags to revalidate cached project, dataset, and table lists. Regional indexing through `INFORMATION_SCHEMA.TABLES` is opt-in and supports a billing limit.

### Changed

- The catalog cache migrates to schema v3. New indexes support shard searches, and the indexer batches SQLite writes.
- Editor snapshots share analysis results for unchanged statements. On 64-bit systems, lexical tokens use 12 bytes each, down from 24. Semantic highlighting reuses the scanner's unchanged token ranges after an edit.
- Standalone SQL tokenization accepts inputs up to 2,147,483,647 bytes. The language server retains its 16 MiB document limit.

### Fixed

- Completion handles unfinished backtick-quoted identifiers before a trailing `FROM` clause and preserves the casing of quoted names.
- Catalog refresh handles cached rows evicted before an HTTP 304 response and updates stored ETags when revalidation returns a new one.

## [1.18.0] - 2026-12-04

### Added

- Unified in-file `-- bqlang:` directives across SQL (`--`, `#`, `//`, `/* ... */`) and Jinja (`{# ... #}`) comments (`docs/config.md` §9):
  - Added `syntax.MaskHasDirective` / `syntax.ContainsDirectiveMarker` inside the existing `'q'`-keyed SWAR comment scan and shared parser `internal/directives` classifying file-header, file-footer, and statement-scoped directives.
  - Added `bqconfig.LoadedConfig.ResolveDirectives` / `ApplyDirectives`, `bqconfig.DirectiveKeys`, and `bqconfig.IsDirectiveKeyAllowed` overlaying file-wide and statement-scoped `format.*`, `lint.*` (including `lint.severity.<rule>` and `lint.rules.<rule>.<option>`), `cost.*` (including `cost.max_bytes_billed` override), and `labels.<key>` directives onto `.bqlang/config.toml`.
  - Added `formatter.PrintOptions.SetOption` and wired `-- bqlang:` directives into `formatter.SQLFormatter` and `bqfmt`: file-wide and statement-scoped `format.*` overrides, whole-file or per-statement `format skip`, verbatim statement-level `format off` / `format on` regions, blank-line preservation for idempotent statement directives, and non-fatal `stderr` fallback warnings on invalid `format.*` overrides.
  - Wired `-- bqlang: lint` suppression verbs (`skip`, `ignore`, `disable`, `enable`, `ignore-next-line`, `disable-next-line`) alongside `-- noqa` and `-- bqlint:`, applied file-wide and per-statement config overrides in `linter`, and added default-on rule `BQL004` (`invalid-directive`).
  - Added `bqpls` directive authoring assistance: autocomplete for verbs, allowed keys, enum/boolean values, and lint rule selectors; hover cards for prefixes, verbs, settings, labels, and rule codes; live overlay for completion casing and per-statement cost thresholds; and minimal directive highlighting (`bqlang:`/`bqlint:`/`noqa` as `macro`, verbs and keys as `property`, values kept muted as `comment`) in LSP semantic tokens, VS Code/Kiro TextMate grammar, and Neovim syntax rules.
- Automatic stale-metadata recheck (`semantic_recheck_after_seconds`, default `60`, `0` disables):
  - Added `bqconfig.LSPOptions.SemanticRecheckAfterSeconds` (rejected when negative in `Validate()`, noted in `bqfmt config migrate`, and excluded from `storeCacheKey` so shared `ServerOptions.Store` instances persist across configuration updates).
  - Exported `catalog.Store.RecheckTable` and `catalog.Store.CanRecheckTable` with `semanticRecheckAt` per-threshold rate limiting (capped at `maxNegCacheEntries`, preserved across `ClearNegativeCache`), static-table exemption (`schema_dirs` / `PutTable`), offline in-memory eviction for `cache.db` reloads, and non-blocking `ErrFetchQueueFull` rollback.
  - Added `bqpls` debounced stale-metadata recheck (2 s after the last edit while the same unsuppressed `semantic` error persists, capped at 16 tables per analysis, with `ErrFetchQueueFull` logged at debug level), `semanticRecheckAfterSeconds` / `semantic_recheck_after_seconds` client settings, and the bundled VS Code `bqpls.semanticRecheckAfterSeconds` setting.

## [1.17.0] - 2026-12-04

### Added

- Extended `BQI002` (`prefer-countif`) to suggest and autofix non-`NULL` count patterns directly to `COUNT(expr)`: `SUM(IF(expr IS NOT NULL, 1, 0))`, `SUM(CASE WHEN expr IS NOT NULL THEN 1 [ELSE 0|NULL] END)`, `COUNT(IF|CASE ... expr IS NOT NULL ...)`, flipped two-valued `IS NULL` forms (`SUM(IF(expr IS NULL, 0, 1))`, `COUNT(IF(expr IS NULL, NULL, 1))`), unary `NOT` wrappers, and `COUNTIF(expr IS NOT NULL)`. `SUM` rewrites keep the existing empty-input safety guard (`Safe` when coalesced to 0 or under plain non-empty `GROUP BY` with a 0 branch; `Unsafe` otherwise), and edits overlapping comments downgrade to `Unsafe`.

## [1.16.0] - 2026-12-03

### Added

- Exported `bqconfig.CloneOrDefaultLSPOptions` and `bqconfig.RuleOptionCatalog` (`RuleOptionSpec`), replacing duplicate `cloneLSPOptions` helpers across `catalog`, `internal/analysis`, `internal/lintcli`, and `lsp`, and replacing `go/ast` validator scraping in `internal/rulegen` with declarative rule-option specs.
- Added shared `internal/sqlir.ScriptAnalyzer` (with lazy `catStale`, precomputed `OverlayDigest`, and `ForLint` mode) unifying procedural script resolution across `linter` and `internal/analysis`, and added stack-oriented `internal/tokscan` (`Cursor`, `ParenScopeBuf`, `ScanFromItemsFlat`, `ScanCTEs`) consolidating token scanning across `internal/analysis`.

### Changed

- **Extensions & Formatter**:
  - Retired the dead generated `gocc` DFA/LR parser, lexer, token, and error subpackages under `extensions/` (`-81,092` LOC) while preserving the exported `extensions` and `extensions/ast.Kind` APIs backed by `internal/syntax`.
  - Merged `formatter/nodekind.go` and `printer.go`'s visitor dispatch into a single `nodeRegistry` + `[maxASTNodeKind+1]nodeVisitorFunc` table, extracted zero-escape `childSliceOf` loaders, unified repeated container/type and comma-list printers, and skipped `templatePlaceholders` allocation on non-templated queries.
- **Analysis, SQLIR, & LSP**:
  - Migrated `internal/analysis` AST walks (`DocumentSymbols`, semantic tokens, dry-run eligibility, statement classification, table refs, pipe/completion scope) and resolved column-lineage/hover/signature-help/definition consumers onto `FlatAST` and `FlatResolved` (with shadowed CTE and `ResolvedRecursiveScan` lineage, shared `repairSQLForAST`, and lock-free `Hover`/`SignatureHelp`/`DocumentSymbols` past the 64-statement / 64 KiB pinned WASM handle cap).
  - Eliminated `v1.15.1` incremental-edit re-parse thrashing (`wantHandles`), unconditional `stmtNeedsEphemeralWASM` re-analysis in `Hover`, and `wazero` 90 MiB `memory.grow` regressions (restoring the 512-byte reclaim floor in `engine_cachepass.go`).
  - Optimized hot LSP request paths: batched `entry.mu` locking and `MaskHasJinja` guards in `DocumentSymbols`, deferred `pendingStatementTableRefs` and lazy `flatResolvedLineage` in `Hover`, $O(\log N)$ binary search in `StatementAtByte`, zero-alloc $O(N)$ `Statements` cursor, stack-allocated `Snapshot` receivers, and zero-alloc `tokscan` inline-completion buffers.
  - Controlled 6-round interleaved A/B benchmarks on SMT-free P-core `cpu8` (`v1.15.1 -> v1.16.0` / `v1.15.0 -> v1.16.0`): `internal/analysis` **`-74.22%`** `sec/op` geomean (`-71.44%` vs `v1.15.0`; `hover/stmts=3000` `1,321.6µs -> 600.6ns` at `0 B/op`, `document_symbols/stmts=3000` `1.226s -> 6.96µs` at `0 B/op`, `EditorLargeDocument` `parsed/op` `1.000` and `heapMB` `89.68 -> 47.03 MB`); `lsp` `ServerHandleDidChange300x120` **`-62.47%`** `sec/op` and **`-79.12%`** `allocs/op` (`-20.74%` `sec/op` and `-63.85%` `allocs/op` vs `v1.15.0`); `catalog` **`-4.93%`** `sec/op` (`-2.90%` vs `v1.15.0`).
- **Linter, Syntax, Catalog, `bqconfig`, & CLI**:
  - Promoted canonical GoogleSQL keyword sets (`noscan` ASCII lookup tables), `IsSimpleIdent`, and Jinja token helpers into `internal/syntax`; unified `linter/rules` pipe/query scope evaluators onto `colBindingQuery` with an inline `[16]uint32` `nodeVisitedSet`, split `helpers.go` into 6 domain files, and decoded per-statement AST rule options once per statement.
  - Made `bqconfig`'s rule-option registry lazy (`sync.Once`) without `reflect.StructOf` and skipped editor-only `FlatResolved`/`funcdocs` extraction in `linter` lint mode, eliminating forced-GC root-scan overhead across `internal/sqlir` and `linter`.
  - Consolidated `catalog` entity caches (`boundedEntityCache[V]` with `RLock`), folded `routineNotFound` into 32-byte `negCacheEntry`, shared ref-counted `flightGroup`, `subRegistry[F]`, `waitForCond`, unified `diskCache` blob helpers and `table_ref.go`, and added an ASCII fast path to `suggestMatcher`.
  - Collapsed `internal/lintcli` check/fix flows into a single `fileJob` state machine and shared `internal/buildinfo.FormatVersion`/`RunVersion` across `bqfmt`, `bqlint`, and `bqpls`.

### Fixed

- Checked only the first non-`ASTHint` child for DML target highlighting in `flatASTTokenWalker.handleTypeOrDMLNode` so nested array DML predicates are not highlighted as `TokenClass | ModModification`.
- Scoped `scriptOverlayBefore` temp-table replay by statement span in `internal/analysis/hover.go` so later `ALTER TABLE` overlays do not leak onto earlier statements during async hover retry.
- Kept `tokscan.ParenScopeIndex` `scopeStack` synchronized on mismatched bracket closes (`[(a])`) and included `BIGNUMERIC`/`JSON` literals in `sqlir.expressionKinds`.

## [1.15.1] - 2026-12-03

### Fixed

- **Formatter, Extensions, & CLI**:
  - Eliminated sentinel tag collision between `indentMarkerTag` (`"5"` -> `"8"`) and `horizontalTab` (`prefix + "5"`) so literal `\t<4-hex>\x1f` sequences round-trip losslessly.
  - Preserved escape sequences (`\U`, `\u`, `\x`) inside `NUMERIC`/`BIGNUMERIC` string literals across both `LowerCase` and `UpperCase` numeric styles.
  - Backed `extensions` comment and Jinja extraction with `internal/syntax.ScanWithFlags` (supporting `+` trim markers, all standard Jinja block tags, and `\x00` in comments) and made `formatter/template.go` placeholder naming collision-free and lossless across comment-adjacent Jinja blocks, col-0 multi-line expressions, `//` comments, and quoted tags.
  - Bounded `bqlang.NewASTNode` recursion depth and cumulative `DebugString` bytes (`ErrASTDepthExceeded`, `ErrASTDebugStringLimitExceeded`), converted `countJoins` to an iterative loop, guarded formatter walker depth, routed all 8 uncached `Parenthesized()` calls through `treeCache.isParenthesized`, and asserted idempotency in `FuzzFormatArbitraryInput`.
  - Hardened `bqfmt` and `bqdump` CLI I/O: honor `SIGINT`/`SIGTERM` cancellation in single-process and pool modes, skip non-regular `.sql` files (FIFOs), use synced atomic temp-file writes with symlink parent resolution, and enforce explicit read bounds.
- **Linter, SQLIR, Syntax, & `lintcli`**:
  - Enforced Fix Safety Invariant I2 on `TokenJinjaComment` (`{# ... #}`) and guarded out-of-span `a.Text` splices so autofixes and Quick Fixes never wipe Jinja comments into spaces.
  - Carried `Store` and `ResolveMode` on `linter.PreparedInput` across `ParseInput`, `AnalyzeParsed`, `CheckPrepared`, `FixPrepared`, and `internal/analysis` (`preparedInputFor`, `Snapshot.FixAll`), restoring I4 semantic rollback on save and `BQL001` unused-`noqa` checks in resolved mode.
  - Added canonical `syntax.QuoteBacktick` / `syntax.QuoteIdentIfNeeded` (escaping `\`, `` ` ``, `\n`, `\r`, control bytes, and reserved keywords) and domain-scoped project preservation in `normalizeTablePathParts`.
  - Tracked `FlatAST.Truncated` when `DebugString(512)` skips deep subtrees (gating absence-based rules/fixes), added `lastChild` for $O(1)$ `FlatResolved` sibling appends, made `noqa` `isExplanationStart` and `andConjuncts` linear, added lazy `catStale` and `IsOverlay = true` on `ALTER TABLE` overlays in `linter`, and replaced `linter`'s WASM `collectStatementTableRefKeysLocked` walk with `flatAST.Scope().TableRefs()`.
  - Fixed `lintcli` worker-pool `E2BIG` cliff (serializing flag options only into `BQLANG_LINT_WORKER_ARGS`), bypassed duplicate JSON/store work on the parent `local` slot, isolated per-request worker prefetch stores, skipped FIFOs during discovery, and added `SchemaDirs` + `SuggestTableName` targets to `lint_cache.db` digests.
- **WASM, Workerpool, `bqconfig`, & Catalog**:
  - Removed the `reclaimGen` check in `internal/wasm` that could skip C++ arena reclamation for concurrent callers crossing the reclaim budget during `drainFinalizers()`.
  - Fixed `RestClient.doGET` to check `errHTTPUnauthorized` (HTTP 401 only) instead of hijacking global ADC on HTTP 403 IAM denials, and scoped `gcloudToken` fallback per OAuth scope.
  - Fixed `Store.RefreshAll` resurrecting stale SQLite `latest_partition_cache` rows (and cleared `latestParts` on 404, `dryRuns` on `RefreshAll`, and `models`/`routines` on `RefreshTable`), lowercased `s.pending` lookup in `anyRefPendingLocked`, allowed stale disk reads into memory while offline/in backoff, unified `ParseTableRef` empty-segment rejection and domain-scoped project parsing, recorded pending ML models in `PredictOutput`/`missLog`, and upgraded `GetModel`/`GetRoutine` hits to `RLock`.
  - Batched `diskCache.enforceByteCap` deletions into 64-row transactions across all tables by oldest `fetched_at` and pooled `*gzip.Writer` via `sync.Pool`.
  - Deep-cloned `LoadedConfig.UI`, hardened symlink ownership checks in `bqconfig`, bounded `max_fix_iterations`, memoized `rebaseGlobSegments`, fixed TOML key unescaping in `keypos`, eliminated non-ASCII `levenshtein` churn in `SuggestTableName`, and closed child `Stdin` pipes on `workerpool` spawn errors.
- **LSP, Analysis, & Editor Clients**:
  - Preserved client-authoritative `doc.version` across `didSave` (using internal `contentGen` for fix staleness), guarded async `codeAction`/`codeAction/resolve` edits against version drift, fixed CRLF splits in `minimalReplacementBounds`, fixed mid-rune UTF-8 slicing in `formatExprSnippet`, decoupled workspace pull-refresh notifications from `didSave`/reload republishing, and bounded sync command queues and hover column tables.
  - Added `runtime.KeepAlive` and `wasm.MaybeReclaim` in ephemeral WASM completion/hover/navigation/GROUP BY helpers, restored Hover/SignatureHelp/Definition on valid statements past the 64-statement / 64 KiB pinned WASM handle cap, stripped WASM handles from `lkgSnap` (with bounded `lkgEdits` and config-reload clearing), dropped read-only `entry.mu.Lock()` across `wasm.WithLock`, set `IsOverlay = true` on `ALTER TABLE`, replaced `collectStatementTableRefKeys` with `flatAST.Scope().TableRefs()`, and made inline-completion scanning linear.
  - Hardened VS Code (`docVersions` deduplicating startup `didChange` replays, $O(N)$ bounded stdout framing, post-`didClose` diagnostic/cost filtering, preserving `item.command`, folder empty overrides, and currency-symbol hover formatting), Neovim (`handle_query_cost` checking existing loaded buffers without `bufadd()`), rollback-safe `atomicInstallDir`, bounded `fsbound.ReadFile` on `extensions.json`, `0o644` permissions in `editors.Export`/`rulegen.Write`, and `regexp.QuoteMeta` in `rulegen`.

## [1.15.0] - 2026-12-03

### Added

- Configurable currency symbol for query cost estimates (`cost.currency_symbol`, default `"$"`):
  - Added `[cost].currency_symbol` in `.bqlang/config.toml` (`LSPOptions.CostCurrencySymbol`), `bqconfig.DefaultCostCurrencySymbol`, and `bqconfig.NormalizeCurrencySymbol`, with `unset`, `Explain`, `Schema`, `CheckFile`, and `MergeLSPOptions` support. Invalid string values fall back to `"$"` with a configuration warning rather than rejecting the file.
  - Added `analysis.FormatCost` and `analysis.DefaultCurrencySymbol` (with `FormatUSD` delegating to `FormatCost`), applying the effective currency symbol across dry-run and offline statement `FormattedCost` values, CodeLens `Label`s, `DocumentCostSummary` (`FormattedCost` and `Summary`), table hover full-scan stats, and monetary threshold diagnostics, while keying `stmtCostCache` on the currency symbol so updates invalidate cached estimates immediately.
  - Accepted `costCurrencySymbol` and `cost_currency_symbol` in LSP client settings (`initialize` and `workspace/didChangeConfiguration`), logging a warning and falling back to `"$"` on invalid symbols without discarding sibling settings, and triggering live `bqpls/queryCost`, diagnostic, and `workspace/codeLens/refresh` updates without reopening documents.
  - Exposed `bqpls.costCurrencySymbol` in the bundled VS Code extension (`package.json` and `extension.js`).
- On-demand view partition waiting and latest-partition discovery in `catalog`:
  - Exported `Store.WaitForViewPartition` with broadcast probe completion notifications (`viewProbeDoneCh`) so callers can bound-wait for background view partition probing while deduplicating concurrent callers on `viewProbePending`.
  - Exported `Store.LatestPartition`, `Store.CachedLatestPartition`, and `RestClient.QuerySingleCell` (`jobs.query`) to resolve a table or view's newest populated partition on demand: resolves the partition column via `WaitForViewPartition` (or unfiltered dry-run fallback), runs a `+2`-year baseline dry-run to capture `referencedTables` and unpartitioned join baselines, queries `INFORMATION_SCHEMA.PARTITIONS` on the single underlying table with silent fallback to stepped dry-run search through the view (`15` → `1`/`7` or `31`/`61`/`91`/`180`/`365`/`1080` → type-safe `< CURRENT_*()` fallback), deduplicates concurrent callers with independent `MaxWait` bounds, and persists results in bounded LRU memory (`512` entries) and SQLite `cache.db` (`latest_partition_cache`, `4,096`-row cap) for `6h` independent of `cache_ttl_seconds`.
  - Added single-identity live BigQuery verification checks (`bqvCheckViewPartitions` in `e2e/bqverify_partitions_test.go`) covering unfiltered view rejections, dry-run byte monotonicity, `referencedTables`, string-literal coercions, `DATE_ADD` vs `FORMAT_DATE` pruning, stepped dry-run widening, and end-to-end `Store.LatestPartition`.

### Changed

- Cleared `viewProbeNeg` and cached latest-partition entries in `Store.RefreshTable` (matching `Store.RefreshAll`), pinned probed view-partition survival across restarts under `project_cache_ttl_seconds` and drop-on-refresh in `TestViewPartitionLifetimeProjectTTLAndRefresh`, and documented the rules in `docs/config.md` and `docs/view-partition-discovery.md`.
- Updated `cost.price_per_tib`'s schema description, VS Code cost descriptions, `docs/config.md`, `lsp/PROTOCOL.md`, and `README.md` so `price_per_tib` is read in `cost.currency_symbol` rather than hard-coded US dollars.
- Upgraded Go module dependencies (`modernc.org/sqlite` `v1.64.0`, `golang.org/x/sys` `v0.50.0`, `cloud.google.com/go/compute/metadata` `v0.10.0`, `github.com/ncruces/go-strftime` `v1.2.0`, `modernc.org/libc` `v1.82.14`, and `modernc.org/memory` `v1.13.1`).

## [1.14.0] - 2026-12-02

### Added

- Exported process-wide WASM locking, synchronous C++ arena reclamation, and locked parse helpers in root package `bqlang` (`WithWASMLock`, `WithWASMLockResult`, `WithWASMLockErr`, `MaybeNudgeWASMGC`, `MaybeReclaimWASM`, `ReclaimWASM`, `ParseScriptLocked`, `ParseStatementLocked`, `ParseNextStatementLocked`, `ParseNextScriptStatementLocked`, `ErrTooManyLanguageOptions`, `ErrNilParseResumeLocation`) so external embedders share `bqlang`'s mutex and finalizer-drain cadence.
- `bqconfig.MigrateLegacyBytes` migrates legacy TOML configuration payloads in memory, and `internal/fsbound` adds symlink-safe `ReadFileWithInfo`, `ReadFileNoFollow`, and `ReadOpenFile` helpers used across `bqconfig` and `bqfmt config migrate`.
- `catalog.Store` exports `CostGeneration` and `LookupDryRun` (`DryRunLookup`) for lock-minimal generation-tagged cost invalidation and single-digest dry-run lookups.
- `linter.Linter` exports `ClearStatementCache` and `ResetCaches` for explicit cache eviction on idle workspaces or teardown.

### Changed

- Reclaimed unreachable `go-googlesql` C++ arenas synchronously inside `internal/wasm` via `MaybeReclaim` (`DefaultGCOpsInterval = 32` ops or `DefaultReclaimBytes = 48 KiB`), wired it into `formatter/format.go`, `linter/prepare.go`, `linter/branches.go`, and `internal/analysis/engine.go`, and lowered `maxPinnedWASMHandlesPerDoc` from `1,024` to `64` with a `64 KiB` pinned SQL byte cap per document (`grow=0.00 MiB` past the initial `43.52 MiB` reserve across `200× ParseScriptLocked`, `3,000` parses + analyses, `60` document switches, and formatter loops in isolated subprocess profiles).
- Eliminated per-keystroke allocation churn across `linter`, `catalog`, `internal/analysis`, and `internal/syntax`:
  - Added a `2 MiB` / `8,192`-entry bounded per-statement cache inside `linter.Linter` (`linter/stmt_lint_cache.go`) with statement-relative byte/fix spans, `weak.Pointer[sqlir.FlatResolved]` handles, and reduced allocations in `BQI011`, `BQC005`, and `BQP008`.
  - Replaced string `dryRunCacheKey` map keys in `catalog/dryrun.go` with stack-hashed `[32]byte` `dryRunKey` values (`0 B/op` on cache misses) and carried a bounded `4,096`-entry / `4 MiB` `stmtCostCache` across document edits (`internal/analysis/cost.go`).
  - Converted `syntax.LineIndex`, `semanticTokenCache`, and `deltaHistory` to immutable 256-entry pages, extended `syntax.RescanEdit` for byte-0 edits, compacted `internal/sqlir` slices with lazy `ScopeIndex` maps, and enforced `DefaultMaxRetainedCacheBytes = 16 MiB` via LRU hibernation of inactive documents and full eviction on `CloseDocument`.
  - Measured on an idle 5.8 GHz P-core (`cpu10`, `-cpu=1`, 10 interleaved rounds via `benchstat`): `-49.08%` `sec/op`, `-62.60%` `B/op`, `-84.74%` `allocs/op`, and `-73.78%` `heapMB` geomean across `BenchmarkEditorCorpusDocument` and `BenchmarkEditorLargeDocument`; `-41.17%` `sec/op`, `-68.33%` `B/op` (`1.15 MiB/keystroke`), and `-63.27%` `allocs/op` on `BenchmarkServerHandleDidChange300x120`.

### Fixed

- Preserved multi-byte UTF-8 backtick identifiers in `extensions/grammar.bnf`, propagated template-extraction errors in `formatter.Format`, handled raw `0xff` and `U+FFFD` in single-line comments, replaced format control-byte sentinels with out-of-band spans/flags, and fixed procedural `END <KW>`, indented Jinja tags, `//` floor division, `{% raw %}`, and `-- noqa` post-fix formatting guards.
- Hardened LSP and SQL analysis correctness: never drop `didOpen`/`didChange`/`didClose`/`didSave` in `commandQueue.PushSync`, parse numbered GCP project IDs in completion/`DocumentTables`, handle `IS DISTINCT FROM`, CTE column lists, and `ON TABLE` in `DocumentTables`, enforce `BEGIN ... END` and `EXCEPTION` `DECLARE` lexical scopes across linter/diagnostics/definition/hover/completion, replay `CREATE OR REPLACE TABLE` and `ALTER TABLE` overlays in `analysis.Engine` and `stmtCostCache` (via per-scan `TableMeta.IsOverlay` provenance), and anchor `RuleTable` identity on canonical rule pointers.
- Fixed `catalog` and `bqconfig` bugs: distinguished unknown `IsRoutineNotFound` from pending/HTTP-403 `routines.get` across worker pools and `lint_cache.db`, hashed TVF `RoutineArg.Name` in fingerprints, decoded `RANGE<T>` and `TYPE_KIND_UNSPECIFIED`, made `pruneExpired` transactional, avoided ADC hijacking on HTTP 403 `DryRunQuery`, and aligned `MigrateLegacy`, `CheckFile`, `unset`, and symlink/FD bounds.
- Fixed Neovim `lua/bqpls/init.lua` option wiping in `M.setup(opts)`, VS Code `extension.js` lifecycle races, `package.json` `DEFAULT`/`ALL` schema selectors, `internal/editors/installer.go` upgrades, and documentation drift across `README.md`, `lsp/PROTOCOL.md`, `docs/bqlint-roadmap.md`, `docs/config.md`, `docs/schemas/bqlang-lint.schema.json`, `docs/view-partition-discovery.md`, `docs/TODO.md`, `linter/ruledocs/CV09.toml`, and `docs/rules/cv09.md`.

## [1.13.2] - 2026-12-02

### Fixed

- Root table-path completion (`FROM`, `JOIN`, `INTO`, `UPDATE`, `TABLE`) no longer emits bare `table` or `dataset.table` items that outrank qualified suggestions for cached tables outside `(default_project, default_dataset)`. Foreign-scope cached tables now display the concise table name as `label` with the full `project.dataset.table` in `detail` and `labelDetails.description`, insert the full qualified table ID (backtick-quoted when needed) via `insertText`/`textEdit`, and deduplicate by `(label, insertText)` so identically named tables across different projects or datasets remain distinct.

## [1.13.1] - 2026-12-02

### Fixed

- `bqpls` now answers document-scoped requests against the text present when each request arrives rather than concurrent state modified by later `textDocument/didChange` or `textDocument/didClose` notifications. `runDispatcher` runs `prepareFeatureRequest` synchronously to capture an immutable `*analysis.Snapshot` (`Engine.Snapshot`) or `analysis.TextSnapshot` (`Engine.TextSnapshot`) before spawning worker goroutines for semantic tokens, hover, completion, signature help, inline completion, definition, document symbols, code lens, code actions, formatting, `bqpls/statements`, `bqpls/documentTables`, `bqpls/refreshCost`, and `bqpls.applyFixAll`. Post-fetch `Hover` retries re-analyze in place against the captured snapshot if the document changes or closes mid-wait, `bqpls/refreshCost` cancels debounce timers and enqueues dry runs synchronously on dispatch so workers cannot cancel a later edit's timer, and unversioned `bqpls.applyFixAll` checks the current document version before sending `workspace/applyEdit`.

## [1.13.0] - 2026-12-01

### Added

- `bqpls/documentTables` (`Engine.DocumentTables`) now falls back to token-based extraction after `FROM`, `JOIN`, and `TABLE` for statements that fail to parse, emitting read tables with their statement index while skipping scoped CTEs, script temp tables, TVFs, `EXTRACT`/`TRIM`/`SUBSTRING` `FROM`, and DDL `TABLE` targets.
- `catalog.Store` now fetches BigQuery stored procedure signatures asynchronously via `routines.get` (`GetRoutine`, `PutRoutine`, `WaitForRoutine`, `IsRoutinePending`, `IsRoutineNotFound`, bounded to a 32-entry queue and 512-entry cache) and validates `CALL` statements against declared parameter counts and types, reporting missing procedures after 404 responses.
- `catalog.Store.PutModel` allows seeding prefetched ML model metadata into a store's in-memory cache.

### Changed

- Reduced `formatter` WASM boundary crossings without changing upstream dependencies: replaced `ASTNodeBase.NodeKind` with a Go concrete-type map (`formatter/nodekind.go`), made `locationTracker.Pos` lazy via a single-call `DebugString(64)` scanner with statement-level comment short-circuits, cached repeated operands/clauses/modifiers (`ASTFunctionCall.HasModifiers(false)`, `ASTBinaryExpression` `Lhs`/`Rhs`/`Op`, `ASTSelectList`/`ASTSelectColumn`, expression `Parenthesized`), and moved hot child lists off `Child`/`WasmifyGetTypeName` (−42.13% user instructions, −37.90% time, and −49.87% allocs/op on `BenchmarkFormatLargeScript`; −33.37% `sec/op` and −44.35% `allocs/op` geomean across all 6 formatter benchmarks on pinned P-core `cpu10`).
- `bqlint --resolve` with `bigquery_api_enabled` now runs analysis, linting, and autofixing in worker processes via two-phase parent prefetching: workers extract table and model refs in parallel, the parent deduplicates and awaits API fetches once per chunk, and workers resolve against offline stores seeded with the prefetched metadata (capped at 8 MiB per request).
- Cached custom `BQN001`–`BQN004` naming options in a bounded 512-entry cache (`0` allocs/op on cached hits), added zero-allocation early exits in `BQI006` and `BQC011` (−11.41% `allocs/op` geomean across `BenchmarkLinterEndToEnd/all` on a pinned P-core), and added a fast return in `CV09` when unconfigured.
- `ChangeDocument` reuses scanned tokens in `splitProjectedStatements` for commented non-Jinja SQL (−28.96% on `BenchmarkEditorCorpusDocument/stmts=3000/insert=newline`, −15.41% `B/op` geomean on a pinned P-core), caches `ScriptRoutine.Fingerprint()` across overlay replays, and skips `collectJinjaMacroNames` when `MaskHasJinja` is absent.
- Updated `BQM002` rule documentation (`docs/rules/bqm002.md`) to cite Google Cloud's BigQuery ML remote model pricing, token-quota, and Generative AI overview pages and clarify dual BigQuery compute plus token-based remote-endpoint billing.

## [1.12.0] - 2026-12-01

### Added

- Table-path completion after `FROM`, `JOIN`, `INTO`, `UPDATE`, and `TABLE` now suggests fully-qualified `project.dataset.table` matches across all cached projects and datasets when a bare table name prefix is typed, with `FilterText` prioritized for table-name matching and automatic backtick quoting when required.
- `catalog.Store.SearchCachedTables` searches non-expired in-memory schemas, cached dataset table listings, and SQLite disk cache entries (backed by an indexed `table_list_entry_cache` table with automatic one-time backfill from existing `table_list_cache` rows and explicit resource bounds).
- `catalog.Store.PutTableList` allows embedders to seed cached dataset table listings directly into the store and its disk cache.

## [1.11.0] - 2026-12-01

### Removed

- Runtime discovery, parsing, and file watching for legacy `.bqfmt.toml` files across `bqconfig`, `bqfmt`, `bqlint`, `bqpls`, and the bundled VS Code and Neovim integrations. Projects now configure formatting, linting, and LSP settings through `.bqlang/config.toml` (and user config). `bqfmt config migrate`, `bqconfig.MigrateLegacy`, and existing exported Go v1 symbols remain available for migration and SemVer compatibility.

### Changed

- The language server updates script overlay digests incrementally (`-17.5%` on `BenchmarkEditorCorpusDocument`) and `BQG004` reuses prepared tokens instead of rescanning the full document (`-7.3%`).
- `BQN001`–`BQN004` precompute default naming options and scan `_YYYYMMDD` and suffix checks directly instead of compiling regular expressions (`-70.4%` time and `-85.2%` allocations on persistent DDL rules).
- `catalog.SuggestTableName` prunes candidates by length before running Levenshtein distance (`-28%` to `-35%` time), and `diskMissMemo` uses power-of-2 bitmask probing with `foldkey.Lower` (`-8.0%` on `DiskMissMemoChurn`).
- `formatter`'s `treeCache` adds a single-entry MRU slot and compact child slicing (`-3.9%` on `FormatComplexQuery` and `FormatLargeScript`), `syntax.Token` shrinks from 32 to 24 bytes (`-11.2%` `B/op` geomean), and `internal/sqlir` uses exact PascalCase debug-name lookup with zero-alloc Merkle hashing (`-82%` to `-95%` decoder allocations; `-25.2%` `allocs/op` geomean).
- Bundled VS Code and Neovim integrations now detect and reload `.bqlang/config.toml`, support `textEdit` completions, align lint settings, and are verified against a Node VM harness.

### Fixed

- Enforced explicit resource bounds across `internal/fsbound` (symlink-safe `O_NOFOLLOW` and size-capped file reads), `catalog` (bounded in-memory/SQLite caches, `diskMissMemo` compaction, periodic pruning, and `dryRunOrder` leak fix), `internal/analysis` (16 MiB document cap, 1,024 pinned WASM handles, 4,096 statement cap), and `lsp` (settings nesting depth 4, `commandQueue` cap 2,048 with O(1) `didChanges` coalescing, 64 concurrent requests, 1,024 warnings, WaitGroup-tracked watchers/timers, and narrowed locks).
- Hardened runtime safety and portability: fixed `linux/386` integer conversions, worker-pool lifecycle and signal teardown, unified `DefaultLanguageOptions` with BigQuery system variables, and guarded `formatter` WASM GC nudges under the parser lock.
- Fixed `bqconfig` validation, deep `Clone()` preserving `RuleSourceKey()`, and `lintcli` SARIF URIs and bounded file reads.
- Fixed `internal/syntax` and `internal/sqlir` edge cases across backtick unescaping, GoogleSQL error parsing, scanner and Jinja branch batching, Merkle hashing sensitivity, graph edge orientation and row-pattern enum decoding, routine signatures, and scan origins.
- Fixed `linter` and `linter/rules` correctness: exempted partially unresolved procedural blocks and secondary Jinja branches from `BQL001`, extracted per-inner-statement `FlatAST`s inside procedural blocks, populated `scriptTempTables`/`scriptVars` on secondary branches, guarded autofix gluing on numeric dots (`1.` + `e2`) without breaking dotted identifiers (`s1.country`), keyed `lint_cache.db` on `BigQueryAPIEnabled` and `ML.PREDICT` model metadata (skipping cache writes while models are pending), fixed `RF03` quadratic scaling on nested subqueries, bounded compiled rule regex caches at 512, and added positive E2E assertions for all 46 SQLFluff rules and `BQC014` monotonicity.
- Fixed `catalog` model expiry/404 backoff/refresh pruning, marked ungrounded PCA/k-means `ML.PREDICT` columns approximated, guarded `MatchWildcardTable`, and fixed mixed backticked paths and case-insensitive script loop variables.

## [1.10.0] - 2026-11-30

### Changed

- `bqfmt` indents the query inside each common table expression by default. `indent_with_entries` now defaults to `true`; set it to `false` to restore the previous layout. The rule reference examples were rewritten to match.

## [1.9.0] - 2026-11-30

### Changed

- `bqlint` skips seven more rules on statements where they cannot report: RF02 without a join, BQP007 without `INFORMATION_SCHEMA`, BQP021 without a wildcard table, AL08 and ST06 without a comma, and BQC005 and BQM004 in scripts without `BEGIN` or `CREATE MODEL`. Statement and script rules now also honor the node kinds a rule requires, so BQC013's requirement of an `INSERT` takes effect. The scanner flags `INFORMATION_SCHEMA` and wildcards inside backtick-quoted paths. Findings are unchanged, and with every rule on the rule phase runs 5.7% fewer instructions on the corpus.
- `bqfmt` no longer copies each nesting level's indentation into every level above it. Nested text keeps the padding that opens a line as a count, expanded once at the end, so the bytes allocated grow with the output instead of with its square: from depth 80 to 160 they stay at about 146, 64 and 239 bytes per output byte for a searched `CASE`, a scalar subquery and an array literal, where they rose 1.76 to 1.85 times. Ordinary inputs allocate 2% to 3% fewer bytes and run 0.5% to 0.9% more instructions.
- The scanner, its trigger mask, statement splitting and the scanner's semantic tokens do less work per token. The scanner dispatches on a table of byte classes instead of map lookups and prefix tests, searches comments for `noqa` and `bqlint:` markers eight bytes at a time, and looks up keywords in a set of packed, case-folded words instead of a map. On a 280 KB file of real SQL a full scan runs 45% fewer instructions, the trigger mask 27% fewer and statement splitting 26% fewer.
- The language server rebuilds semantic tokens only around an edit and reuses those of unchanged statements, shifted past it. A keystroke in a 3,000-statement document takes 18% less time, and one in a 300-statement Jinja document 11% less.
- `bqfmt` calls into the WASM parser 45% less often on a 20-query script. One walk per run records each node's parent, children and kind, each node's precedence and parentheses decision is kept, and a function call's modifiers are read once. Formatting takes 22% to 25% less time with 36% to 40% fewer allocations, and its output is unchanged.
- The command `bqlint --resolve` lints and fixes files in worker processes, as the default mode does, when tables come from `schema_dirs` or the disk cache. Each worker opens its own catalog store from the same configuration, and the findings match a single-process run byte for byte. Files whose configuration enables the BigQuery API still lint in the main process, which shares and awaits the fetches. `--workers 1` keeps the whole run in one process. With 8 workers, `--resolve` over 915 files takes 0.36 instead of 1.44 seconds.

### Fixed

- The language server priced a document in time quadratic in its length: for each priced statement, the cost summary walked the token list from the start of the document. A keystroke in a 3,000-statement document whose tables have sizes took 625 ms and now takes 127 ms; the summary alone went from 577 ms to 5.4 ms.
- Semantic tokens no longer depend on where a statement sits in the document. When two tokens of one priority cover the same range with different types, the first one collected now wins; the sort before was unstable on larger documents, so in 400 copies of one `CREATE TEMP TABLE` statement the table name was colored as a class in 394 and as a property in 6.
- The `ML.PREDICT` function on a PCA model returns `principal_component_<i>` FLOAT64 columns, one per kept component, from `models.get` or from the script's `num_principal_components`. The input columns the model reads are dropped unless the call passes `STRUCT(TRUE AS keep_original_columns)`, as BigQuery does, so a misspelled name after a component, or a feature column the output lacks, is now reported. The `keep_original_columns` setting on any other model type, which BigQuery rejects, keeps the approximation.

## [1.8.2] - 2026-11-29

### Changed

- Splitting semantic tokens at line breaks steps through the lines in order instead of searching all of them for every token, through the new `LineIndex.PositionFrom`. A keystroke on a 3,000-statement document runs 2.5% fewer instructions.
- Building semantic tokens sorts their candidates with `slices.SortFunc` instead of `sort.Slice`, whose reflection-based swaps took most of that work on a large document; the tokens are the same. A keystroke on a 3,000-statement document runs 8.2% fewer instructions.
- Splitting a document into statements, classifying keywords for semantic tokens, and `BQG004`'s check for `DECLARE` no longer copy names or the whole text to upper case; they compare without allocating. Splitting 2,000 statements allocates 13 times instead of 22,013, and a keystroke on a 3,000-statement document allocates 16% fewer times.
- `bqfmt` asks the parser for each node's byte range once per run instead of about three times; each ask was a call into the WASM parser. Formatting runs 10% to 11% fewer instructions with 11% fewer allocations.
- An edit rescans the document's tokens only near the edit. The scan restarts at a SQL token a few bytes before it and rejoins the old tokens once it is back in SQL mode in the unchanged text with the same two tokens before it, which is all the scanner reads, so the tokens equal a full scan's; the trigger mask is still computed over every token. On a 3,000-statement document a keystroke runs 7.4% fewer instructions.
- The language server rescans an edited document with less work. Projecting a file without Jinja, the common case for a plain `.sql` file, now copies the text with its comments blanked instead of walking every token through the template projector, and a rescan sizes its token slice from the last scan so the slice is allocated once. On a 3,000-statement document a keystroke takes 27.8 ms instead of 30.3 ms and allocates 23% less.
- The `BQP003` and `BQP008` pages describe what BigQuery did in a test. A filter on a later cluster column alone skips few blocks or none: none behind a leading column with 100,000 values, about 5% behind one with 10. A CTE referenced twice may run twice, which costs slot time, but on-demand pricing bills its table's bytes once per query.

### Fixed

- `ML.PREDICT` on a model named in backticks with its dataset or project, as in ``MODEL `proj.ds.churn` ``, returns the model's typed columns, and `bqlint` fetches that model before it analyzes. The parser keeps such a name as one identifier with dots in it, so the catalog looked up a model called `proj.ds.churn` in the default dataset.

## [1.8.1] - 2026-11-29

### Changed

- Linting a Jinja template runs the rules once on a statement that several `{% else %}` or `{% elif %}` branches share, instead of once per branch. Compatible branches are checked together in one projection, so a model with many `{% if %}` blocks parsed its statement once but linted it once per block; each branch now gets the findings inside its own body from that one run. With every rule on, a 200-block template lints in 3.9 ms instead of 14.4 ms with 92% fewer allocations, and lint time grows nearly linearly with the number of blocks.
- After a catalog update, the language server tests each logged change once against the "did you mean" targets of a cached statement that missed a table. It used to test every change since the statement's analysis again on each pass, so the work of a pass grew with the number of updates, up to 1,024 changes per such statement. In the 3,000-statement keystroke benchmark, a pass now makes 2,900 such tests instead of about 2,900 per update made so far; over 20 operations, each takes 56.4 ms instead of 104.7 ms and allocates 61 MiB instead of 196 MiB, and the gap widens as a session goes on.
- "Did you mean" suggestions compute edit distances with Myers' bit-vector algorithm for names of up to 64 bytes, a few word operations per candidate byte instead of a row of the distance table, and no longer copy each candidate name longer than 32 bytes to the heap. One distance takes about 100 ns instead of 2.3 µs; a suggestion over 10,000 cached tables takes 1.4 ms instead of 4.1 ms and makes 2 allocations instead of 20,004, and the check a catalog update runs per cached statement takes 0.3 µs instead of 3.1 µs and makes no allocation.
- The catalog's log of missed tables finds earlier misses by lower-case name through an index of positions, instead of keeping a list of names for each name. The lists made one small live object per missed table, which the garbage collector marks on every cycle. On a 3,000-statement document whose tables all miss, the change removes about 2,800 of those objects, whose marking work made a keystroke 3.6% to 4.9% slower in 1.5.1. Later changes cut what a keystroke allocates, so collections now come less often, and against 1.8.0 the change shows no measurable gain on that keystroke (−0.3%).

## [1.8.0] - 2026-11-29

### Added

- Package `bqconfig` describes its configuration keys for a settings form. The function `Schema()` lists every key of `[format]`, `[lint]` and `[cost]`, plus `extends`, `unset`, `[labels]` and `[billing_labels]`, with a title, a description, a kind, enum values, a minimum, a default and how levels combine it; `Setting.Validate` checks one value through the decoder and returns its message. The method `Loader.Explain(filename, billingProject)` returns the effective value of each key for a query and the file that supplied it, labels included. The function `CheckFile(path, data)` returns every problem of one file with its key, line and column, and `MaxFileBytes` exports the 1 MiB size limit (`docs/config.md` §3 and §8).

## [1.7.0] - 2026-11-29

### Added

- Inline completion finishes a word of two or more characters when only one completion item starts with it, such as a column, function, CTE, struct field or pipe operator, and suggests the one CTE the final query's `FROM` has not read yet. The completion it consults never waits on the catalog: a table name is completed only when the cache holds a fresh listing of every table its path could name, so a name unique among cached tables is unique among all of them.
- Inline completion suggests `THEN` after a `CASE WHEN`, `IF` or `ELSEIF` condition, and `DO` after a `WHILE` condition, once the condition can be shown complete: it ends with an operand and holds a comparison or a predicate such as `IS NULL`, `IN (…)` or `BETWEEN … AND …`. A bare `WHEN x` gets nothing, since it usually goes on as `WHEN x = 1`.
- Inline partition filters also follow a finished `WHERE` condition that filters no partition column (`AND event_dt = CURRENT_DATE()`) and a `FROM` clause with joins, where each partitioned table gets its filter, qualified by its alias, and tables that require a partition filter come first. A `JOIN` without `ON` or `USING` gets none.
- Inline completion (ghost text) writes out boilerplate the catalog determines: the target's columns after `INSERT INTO t (`; the one shared column after `JOIN u USING (` or `JOIN u ON `; `col = S.col` for the shared columns after a `MERGE`'s `WHEN MATCHED THEN UPDATE SET`, leaving out the `ON` keys; the column list and `VALUES (S.…)` after `WHEN NOT MATCHED THEN INSERT` when the source has every target column; and the non-aggregated select items after `GROUP BY`, with `ALL` as the alternative. Which items are aggregated is the analyzer's answer for `GROUP BY ALL`, so aggregates outside the aggregate function list, such as `ST_UNION_AGG`, are left out (`lsp/PROTOCOL.md` §3.6).
- Completion offers statement keywords. At a statement start (the start of the document, after `;`, or at the start of a script block body, but not after the `THEN` of a `CASE` expression) it lists the statements, such as `CREATE OR REPLACE`, `CREATE TEMP TABLE`, `INSERT INTO`, `MERGE INTO` and `DECLARE`, instead of function names. Inside a `CREATE`, `DROP` or `ALTER` head it offers the next keywords BigQuery accepts there: `OR REPLACE`, `TEMP` or `TEMPORARY` only before `TABLE`, `FUNCTION` and `AGGREGATE FUNCTION`, the object kinds each modifier allows, and `IF NOT EXISTS` or `IF EXISTS`, never `IF NOT EXISTS` after `OR REPLACE`.

- `bqpls/documentTables` takes `omitColumns`, which leaves every table's columns out of the reply and keeps its type, partitioning, clustering and counts, for a client that only lists the tables a query reads and writes (`lsp/PROTOCOL.md` §3.5).

### Fixed

- Bounded the whole `bqpls/documentTables` reply. Entries were capped at 256 and columns at 1,000 per table, but a table repeats once per statement that names it, so 256 entries of documented 1,000-column tables reached about 280 MB, above bqui's 64 MiB frame limit. The reply now carries at most 20,000 columns and 8 MiB of column names and descriptions; later entries carry no columns, with `truncated` and `columnsTruncated` set.
- `ML.PREDICT` on a model the script trains with `CREATE MODEL` returns the model's columns with their types, then the input's: `predicted_<label>` (`FLOAT64` for a regression, the label's type for a classifier) and, for a classifier, `predicted_<label>_probs`; `CENTROID_ID` and `NEAREST_CENTROIDS_DISTANCE` for k-means. A misspelling after a predicted column, a `predicted_*` name of another label and a type error on a prediction are reported, and k-means columns no longer fail as unknown. The types follow what BigQuery returned for trained models; the reference page differs for regressions and multiclass probabilities.
- `ML.PREDICT` on a model that already exists in BigQuery returns the same typed columns when `bigquery_api` is on. The store fetches the model with `models.get`, which names the predicted columns and gives their types, keeps at most 512 models in memory for the cache TTL, and backs off on a model it cannot read. The language server re-analyzes the statement when the model arrives; `bqlint` fetches the models a file's `ML.PREDICT` calls read before it analyzes, along with the tables passed as `TABLE` arguments. Until a model arrives, and for model types other than regression, classification and k-means, the output stays approximated.
- Stopped reporting a `CALL` of a stored procedure that the script does not create as "procedure not found". The catalog does not fetch routines, so a dataset-qualified procedure, or a bare one when a default dataset is set, now gets a stub that takes the call's arguments, which are still checked; `BQ.` names stay reserved for system procedures.
- Reported errors elsewhere in a statement that passes named arguments to a stub function, such as `AI.GENERATE(x, connection_id => …)`. A stub cannot declare argument names, so the call stops GoogleSQL; the statement is now analyzed again with those names blanked, and an error it then finds, such as an unknown column or a type error around the call, is reported at its place.
- Reported calls of `BQ.ABORT_SESSION` and `BQ.REFRESH_EXTERNAL_METADATA_CACHE` with more arguments than they take. Their optional argument cannot be declared, so a call that uses it is still accepted, but a call with a further argument is now an error.
- Reported columns that an `ANY TABLE` script table function does not return. A call that passes a table, or a query that analyzes on its own, gets the schema the function's body selects from it, with types, so `SELECT user_id FROM ds.pick(TABLE users)` is reported when the body selects only `country`, and `scaled || 'x'` on an `INT64` column is a type error. Before, the function returned its whole input schema plus the names its body selects. A function whose calls yield different schemas, or whose body reads other script objects, keeps the old behavior.
- Reported misspelled columns read from a query passed to a stub table function, as in `ML.PREDICT(MODEL m, (SELECT …))`. The query analyzes on its own first, with the statement's CTEs, and the stub passes its columns through typed; before, any unknown name in such a statement was taken for a column of the query.

## [1.6.0] - 2026-11-29

### Added

- Hovering a `SELECT` keyword shows what that `SELECT` produces: its columns and their types, the `STRUCT` of `SELECT AS STRUCT`, or the value type of `SELECT AS VALUE`. When the `SELECT` is the query of a subquery expression, the card leads with the expression's type: `ARRAY<…>` for `ARRAY(SELECT …)`, the scalar type of `(SELECT …)`, and `BOOL` for `EXISTS` and `IN`. A branch of a set operation shows its own columns. Tables list at most 50 columns and count the rest.
- Hovering a pipe operator (`|>` or its keyword) shows the columns at that point of the pipe, after `EXTEND`, `DROP`, `RENAME`, `JOIN`, `AGGREGATE` and the rest. Hovering a `FROM` keyword shows the columns its clause produces, in pipe queries and in ordinary `SELECT`s. Each card comes from analyzing the query up to that point with the CTEs it can reference, so a clause that only analyzes inside its enclosing query, such as a correlated `UNNEST`, keeps its previous hover.
- Added `bqlint -sarif-base-uri`, which sets the base that SARIF report paths resolve against: an absolute path, an absolute URI such as the repository's web address, or `none` to leave the working directory out of reports read on another machine (`docs/config.md` §6).

### Changed

- `bqfmt` keeps a `CAST` or `SAFE_CAST` to a scalar type on one line inside a call, so `SUM(CAST(x AS FLOAT64))` no longer breaks around its argument. A cast to `ARRAY`, `STRUCT`, `RANGE` or `MAP`, or one with a `FORMAT` clause, still breaks the call. A select column that compares or combines such a call now puts each column on its own line, as the call alone already did.
- Completion and signature help no longer scan and split the whole document on every request; they reuse the statement spans of the last analysis pass. On a 3,000-statement document, a signature help request allocates 128 bytes instead of 11.5 MB, and a completion request 1.0 MB instead of 12.6 MB.
- `bqpls/statements` no longer compares every statement span with every analyzed statement to find its kind, work that grew with the square of the statement count: on a 3,000-statement document, about 9 million comparisons per request. Each span now looks only at the analyzed statements that can overlap it.
- `bqlint` splits a file without Jinja or comments into statements with the tokens it already scanned, instead of scanning the file a second time, as the language server does since 1.3.0. A check of the typical benchmark model allocates 136 KB instead of 160 KB.
- Inline completion no longer splits the whole document into statements on every request. A snapshot computes its statement bounds once, and the request finds the cursor's statement by binary search. A partition filter request on a 3,000-statement document allocates 20 times instead of 12,037.
- "Did you mean" suggestions for a missing table no longer sort and copy the whole cached catalog, nor compute a full edit distance to every cached table. A comparison stops once it cannot beat the best match so far, and ASCII names allocate nothing. Analysis asks for a suggestion at every missed table on every pass, so on a 3,000-statement document over a mostly missing catalog a keystroke allocates 1.33 million times instead of 7.92 million, and 82 MB instead of 417 MB. Suggestions are unchanged; ties still go to the smallest full name.
- A catalog update no longer re-analyzes every statement that missed a table. Such a statement is analyzed again only when the update names a table it reads, or a table within the "did you mean" distance of a name it missed, which could change its hint. On a 3,000-statement document over a mostly missing catalog, with one catalog update per keystroke, a keystroke analyzes 1 statement instead of 2,901 and allocates 0.52 million times instead of 1.33 million.
- A table fetch, disk cache write, `PutTable` or `bqpls.refreshTable` now forgets only that table's remembered disk cache miss instead of every miss. Before, each completed fetch made the next analysis pass query SQLite again for every missing table: on a 3,000-statement document with one catalog update per keystroke, 2,900 queries per keystroke, now none. Saving a document and `bqpls.refreshCatalog` still forget every miss.

### Fixed

- Completion and hover no longer return nothing for a table whose metadata fetch completes while the request is being answered. Each request now notes the pending tables before its first attempt and retries once any of them arrives; before, a fetch that finished during that attempt was no longer pending, so no retry ran.

## [1.5.1] - 2026-11-29

### Changed

- `ST05` offers its CTE extraction fix only on a derived table whose own `FROM` clause holds no further derived table. `--fix` extracts nested derived tables innermost first, one per pass, and the fix text no longer grows with the square of the nesting depth.
- Analysis no longer copies and sorts the script's whole list of missed tables for every statement, work that grew with the square of the script's length when many tables are missing. On 3,000 statements over a mostly missing catalog, a keystroke allocates 418 MB instead of 1,273 MB, and bqui's per-keystroke requests take 0.77 s instead of 2.37 s. A plain keystroke on the same document runs about 3% slower, from a cause not yet found.
- The language server computes a document's cost summary once per snapshot instead of once per diagnostics, cost notification and code lens request.

### Fixed

- Reported real errors that analysis dropped as artefacts of approximated catalog objects. An unknown name in a statement that uses a stub table function such as `ML.PREDICT` or `ML.GENERATE_TEXT`, or an `ANY TABLE` script table function, is dropped only when that function could produce it; built-in stubs that pass their input through now return the `TABLE` argument's columns, so a misspelled input column is reported. A type error in a statement that calls an `ANY TYPE` function without `RETURNS` is dropped only when it lies in the same clause as the call.
- Removed false semantic errors on named arguments to stub functions and table-valued functions, such as `AI.GENERATE(x, connection_id => 'us.conn')`; on `ML.ENTITY_FEATURES_AT_TIME` and `ML.FEATURES_AT_TIME`; on `ML.EVALUATE(MODEL m)` without input data; and on calls of BigQuery's `BQ.*` system procedures.
- Stopped reporting a routine whose `CREATE` statement fails to analyze as missing at every call. Later statements check their calls against the signature the statement declares.

## [1.5.0] - 2026-11-29

### Added

- Added LSP 3.18 inline completion (`textDocument/inlineCompletion`) for ghost text: after `FROM` on a partitioned table, a filter on the current UTC day with yesterday and the last 7 days as alternatives; the closer of an open script block, `CASE … ELSE` or Jinja block; and the closing bracket after a complete operand. Each form was checked against BigQuery to read exactly the partitions it names. A request answers in a median of 1.24 ms on a 3,000-statement document (`lsp/PROTOCOL.md` §3.6).
- Added the `bqpls/documentTables` request, advertised as `capabilities.experimental.bqplsDocumentTables`: for each statement of an open document, the tables it reads and writes, with columns, partitioning, clustering, the require-partition-filter flag, table type and size from the catalog cache. CTE names, temp tables and `UNNEST` are not tables; `extraRefs` resolves names found outside the document. Results are bounded (`lsp/PROTOCOL.md` §3.5).
- Added lint selection to `bqpls` client settings: a `"lint"` object in `initializationOptions` or `workspace/didChangeConfiguration` accepts the selector keys of `[lint]`, rule sets included, plus `severity`, so an editor can offer lint levels without a configuration file. The folder's `[lint]` table still takes precedence (`lsp/PROTOCOL.md` §2.1).
- Added the `@no-catalog` rule set: every rule that runs without table schemas, the AST and Hybrid tiers together, so a client can select rules that work without a catalog in one selector. `@ast-only` and `@semantic` keep their meaning.
- Added `BQC015` (`float64-column-equality`), an opt-in semantic rule that reports exact `=` and `!=` between two `FLOAT64` values whose type only the catalog reveals, such as `a.score = b.score` or `qty = score`. `BQC008` keeps the comparisons whose float type shows in the SQL, so with both selected each comparison is reported once. Literal and parameter operands are exempt. There is no autofix; the message suggests a tolerance built from the operands, or rounded or `NUMERIC` keys inside `JOIN ON`.

### Changed

- Reworded `BQC008`'s message to say the tolerance should fit the data's scale, matching `BQC015`.
- Stopped reporting `BQC008` when a column or field, or a cast of one to `FLOAT64`, is compared with zero (`0`, `0.0`, `-0.0`, `0e0`). Zero is exact in IEEE 754 and a stored zero compares equal to it, so division guards such as `IF(d = 0.0, NULL, n / d)` and sentinel checks were false positives. A computed value compared with zero, such as `a - b = 0.0`, is still reported: BigQuery returns `-5.55e-17` for `0.3 - (0.1 + 0.2)`.

### Fixed

- Kept a table BigQuery reports as missing out of the catalog's memory when a disk cache read of it was already running: the read's row is cached only if no table was removed or written meanwhile.
- Stamped a newly created `cache.db` with the catalog store's clock instead of the system clock, so the prune interval of a new disk cache is measured on the same clock as every later prune.
- Removed `BQP020`'s claim that a transaction can block `TRUNCATE TABLE`: BigQuery runs `TRUNCATE TABLE` inside a multi-statement transaction. Corrected the `BQC005` and `BQP017` rule pages to match BigQuery's errors.

## [1.4.0] - 2026-11-28

### Added

- Documented every lint rule with a rationale and examples. Each page in `docs/rules/` now explains why the rule exists and shows SQL the rule reports beside SQL it accepts. For rules with an autofix, the page also shows the actual `bqlint --fix` output and whether it needs `--unsafe-fixes`. Semantic examples list the tables they resolve against. The text lives in `linter/ruledocs/<CODE>.toml`. `go generate ./linter/...` lints every example and fails unless the rule reports the bad SQL and accepts the good SQL, so the docs cannot drift from the rules. `bqpls.explainRule` returns the same rationale and examples (`rationale`, `examples`), and `linter.RuleDocs` and `linter.LookupRuleDoc` expose them to embedders.

### Fixed

- Fixed `BQC004` against BigQuery's actual behavior. A handler `ROLLBACK TRANSACTION` with no open transaction, as after an error before `BEGIN TRANSACTION` or after `COMMIT TRANSACTION`, fails with "There is no active transaction to rollback", and that error replaces the original one. The rule accepted two guards that do not prevent this: an inner `BEGIN ... EXCEPTION` block, which cannot catch that error, and `IF @@in_transaction`, which BigQuery rejects as an unrecognized name. Its unsafe autofix wrote the first of them. The rule now accepts a rollback guarded by a script variable (`IF in_tx THEN ROLLBACK TRANSACTION`), reports the other two, and has no autofix, since the working rewrite declares and sets a variable far from the finding. The rule's message names the guard that works.

## [1.3.0] - 2026-11-28

### Added

- Linted files in parallel in `bqlint` and `bqpls check`: files linted or fixed without `--resolve` spread over worker processes, each with its own parser, plus the command's own. `bqlint --fix` over 2,440 files with every rule takes 6.85 s with 8 parsers instead of 38.41 s with 1. `--workers N` sets the count (`0`, the default, picks one per available CPU up to 8; `1` keeps a single process). A cold run over 2,440 files on eight P-cores takes 0.46 s with 8 parsers instead of 2.01 s with 1. With `--fix` or `--diff`, workers compute the fixes and the command writes files, prints diffs and fills the lint cache. `--resolve`, `--add-noqa` and standard input stay in one process, and a fully cached run starts no worker.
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
- Added rule sets for lint selectors: `@default`, `@all`, `@ast-only`, `@semantic`, `@fixable` and `@safe-fix`, derived from rule metadata. They work wherever a rule code does (`select`, `extend_select`, `ignore`, `extend_ignore`, `fixable`, `unfixable`, `per_file_ignores`, the client layer and `noqa` comments), so a client can offer lint levels without listing rule codes.
- Added the `bqpls.refreshTable` and `bqpls.refreshCatalog` commands, which refetch cached table metadata after a schema changes in BigQuery, so hover, completion and diagnostics use the new schema before the cache expires. Neither command waits for the network; `bqpls.refreshTable` fails with an error naming the fetch queue size when the queue is full.
- Added `catalog.Store.RefreshTable`, `Store.RefreshAll`, `catalog.ParseTableRef`, `catalog.RefreshStats`, and `StoreStats.DiskMissesNotMemoized`.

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
- Rejected unknown `@` rule-set names in `[lint]` selectors and in the `bqlint` selector flags, which exit with code 2 and list the known names; a misspelled set used to match no rule. Rule sets are not accepted as `[lint.severity]` keys, and in `noqa` comments `BQL002` reports an unknown name.
- Stated the resolved column count in `AM04` messages under catalog resolution; the finding stays, since a wildcard's output still changes with the upstream schema.
- Removed a BigQuery 404 table from the in-memory and disk caches when a fetch returns it.
- Reduced `bqfmt` allocations for deep nesting: doubling the depth of nested `CASE` expressions, scalar subqueries, array literals or parenthesized `AND`/`OR` now about doubles them (searched `CASE` at depth 150: 281,289 to 103,363). Bytes allocated for nested `CASE` still grow faster than the output.
- Built each node's `debug_string` in `bqdump` without a parser call per node; output is unchanged.
- Computed the `bqpls` document outline only for statements that changed since the last request (762,002 to 255 allocations per keystroke on 3,000 statements).
- Re-analyzed only the statements that could read a table when its metadata arrives or is refreshed, instead of every statement of every open document (3,002 to 3 analyses for one update on 3,000 statements). Statements that miss a table or read a wildcard table still re-run on every update.
- Split statements with the document's own tokens when a document has no Jinja and no comments, instead of scanning it twice per change.
- Cut allocations per lint in rules that inspect function calls (`BQI005` on a 150-deep query: 3,602 to 2,553 per check), resolve column references (`RF02` to `RF07`, `ST03`, `BQP006`, `BQP008`) or look up keywords (`RF04`: 632 to 478 on the typical model). Findings are unchanged.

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
- Stopped `bqpls` statement caches from pinning a full copy of the document for each edited statement, so memory stays flat over long editing sessions.
- Stopped rebuilding the script analysis catalog after every cached `DECLARE` on each keystroke; a script with 1,000 `DECLARE`s built 1,001 catalogs per edit and now builds 1, and its live heap stays near 55 MB instead of reaching 490 MB.
- Gave `bqpls` completion items a `textEdit` covering the typed word, so accepting `SELECT` after `SEL` no longer gives `SELSELECT`, including for multi-word keywords such as `ORDER BY`.
- Flagged `BQN004` class-word mismatches in renames such as `CREATE TABLE t AS SELECT order_ts AS created_dt`.
- Scanned backspace (0x08) as whitespace in SQL, as GoogleSQL does, so the fast flat-AST decoder keeps the parentheses flag of a query next to one.
- Kept the first table metadata writes of a `bqpls` or `bqlint` process that opens a new `cache.db` while another converts it to WAL; opening now retries SQLite's busy error within the existing 5 s deadline.
- Stopped clearing the disk-cache miss memo in the middle of a pass past 4,096 distinct missing tables. Past the limit, new misses are not remembered until older ones expire after 5 s, with one warning naming the limit.
- Stopped reporting false `error[semantic]` under `--resolve` and in `bqpls` for `UPDATE ... FROM`, set operations with `BY NAME` or `CORRESPONDING`, and `PI`, `TYPEOF` and `KLL_QUANTILES.*_FLOAT64`.
- Resolved functions, table functions and procedures that a script defines earlier, and checked their calls against the declared signatures.
- In a statement that calls a script function with `ANY TYPE` arguments and no `RETURNS`, semantic analysis now reports unknown columns, tables and functions; it still drops other errors there, since the placeholder result type may cause them.
- Typed the record of `FOR rec IN (query)` loops from the loop query, so `rec.col` no longer reports an unrecognized name.
- Resolved `ML.FORECAST` and `ML.GENERATE_TEXT`, stopped reporting `ML.PREDICT(MODEL m, (SELECT ...))` as an ambiguous signature, and stopped reporting columns that model table functions pass through from their input.
- Gave stubbed BigQuery functions their documented result types, so `CONTAINS_SUBSTR` in `WHERE`, arithmetic on `ML.DISTANCE` and `ML.STANDARD_SCALER(...) OVER ()` analyze.
- `AI.GENERATE_BOOL`, `AI.GENERATE_INT` and `AI.GENERATE_DOUBLE` return the documented `STRUCT` of `result`, `full_response` and `status`, so `AI.GENERATE_BOOL(x).result` analyzes and a bare `WHERE AI.GENERATE_BOOL(x)` is reported.
- Kept stub table-valued functions alive for the catalog's lifetime; a garbage collection during analysis could free one the analyzer was still using.
- Stopped `RF03` and `ST06` from slowing down quadratically on nested derived tables, and `ST03` and `BQP008` on long CTE chains (`RF03` on subqueries 80 to 160 deep went from 3.2 to 10.2 million instructions; all four now grow linearly). `ST05` is still quadratic, since its CTE fix copies each nested subquery's body.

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
