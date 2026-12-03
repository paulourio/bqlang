# Open Work

This file tracks open work for `bqlang`. Delivered optimizations, benchmark histories, and past release notes live in [`CHANGELOG.md`](../CHANGELOG.md) and [`bqlint-roadmap.md`](bqlint-roadmap.md) §7. Each item below states only what remains unfinished and the condition that closes it.

## Upstream (`go-googlesql` / `googlesql-wasm`)

- [ ] **Expose deterministic `ParserOutput.Close()` in `go-googlesql`.** In `go-googlesql@v0.4.0`, `*googlesql.ParserOutput` reclaims C++ parse arenas inside WASM linear memory only via `runtime.SetFinalizer`, forcing `internal/wasm` to trigger coalesced synchronous GC + finalizer drains (`DefaultGCOpsInterval = 32` ops or `DefaultReclaimBytes = 48 KiB`) to stay inside the `43.52 MiB` reserve. Expose explicit `Close()` disposal on `ParserOutput` and `AnalyzerOutput` upstream so `bqlang` can free arenas deterministically without synchronous GC cycles.

  Done when `go-googlesql` adds `ParserOutput.Close()` (or equivalent explicit arena release) and `bqlang` adopts it while holding isolated stress tests at `0.00 MiB` `MemoryGrow`.
- [ ] **Bulk WASM AST and formatter RPCs.** Two WASM-crossing paths cannot be eliminated purely in Go:
  1. Compact binary AST export for `sqlir.ExtractFlatASTLocked` in one call (replacing text `ASTNodeBase.DebugString` decoding).
  2. Bulk child-and-location RPC for `formatter` (eliminating remaining `Child`, `GetLocationString`, and abstract getter crossings now that `ParseScript` dominates).

  Done when each upstream RPC is either landed with a pinned idle P-core A/B improvement (with golden and corpus tests unchanged) or closed with its measured reason.

## Requested by `bqui` (View Partition Discovery)

The `bqui` app previews a view that reads a table with `require_partition_filter` by filtering the view's partition column to its most recent data. Its first version (2026-12-03, branch `worktree-preview-partitioned`, `internal/app/previewfilter.go`) finds the latest partition through `INFORMATION_SCHEMA.PARTITIONS` on the base table. Most such views are authorized views, so the caller cannot read the base table and that lookup fails. The search for recent data moves into `catalog.Store`, which already holds each view's partition column, its dry-run client and `cache.db`. The `bqui` app then only calls the Store when its Preview tab opens, shows "Finding the most recent partition…", and builds the preview's `WHERE` clause from the answer.

- [x] **Run single-identity view-partition engine checks in `e2e/bqverify_partitions_test.go`.** Verified live against `ff-homelab` (`US`, 2026-12-03) and cited in `docs/view-partition-discovery.md` (unfiltered view rejection naming base table and column, dry-run byte drop + `referencedTables`, string literals on `DATE`/`DATETIME`/hourly `TIMESTAMP`, `DATE_ADD` pruning vs `FORMAT_DATE` non-pruning, stepped dry-run widening `15 -> 31 -> 61`, and live `Store.LatestPartition` via `INFORMATION_SCHEMA.PARTITIONS`). A second restricted service account (`BQLANG_VERIFY_RESTRICTED_SA`) was rejected; `Store.LatestPartition` tries `INFORMATION_SCHEMA.PARTITIONS` directly and silently falls back through the view on failure.
- [ ] **Adopt `Store.LatestPartition` in `bqui` (implemented and live-verified in `bqlang`).** Shipped `Store.WaitForViewPartition`, `Store.LatestPartition`, `Store.CachedLatestPartition`, and `RestClient.QuerySingleCell` (`catalog/latest_partition.go`, `catalog/view_probe.go`, `catalog/diskcache.go`) with unit, bound, concurrency, cache-TTL, and live `bigquery_verify` coverage.

  Done when `bqui` bumps `bqlang` and replaces `internal/app/previewfilter.go` with `Store.LatestPartition`.
- [x] **Pin the lifetime of discovered view partitioning.** Covered by `TestViewPartitionLifetimeProjectTTLAndRefresh` in `catalog/view_probe_test.go` (probed partitioning survives restart via `cache.db` past base `cache_ttl_seconds` up to `project_cache_ttl_seconds`, expires after the project TTL, and drops on `RefreshTable` / `RefreshAll`) and documented in `docs/config.md`.

## Blocked on `bqui` (Adoption & Verification)

All `bqlang`-side APIs and optimizations for these items shipped in `v1.7.0`–`v1.15.0`; remaining exit criteria execute in the `bqui` repository.

- [ ] **Adopt `cost.currency_symbol` for editor cost estimates (`v1.15.0`).** Release `v1.15.0` shipped `[cost].currency_symbol` and LSP `costCurrencySymbol` / `cost_currency_symbol` with live `bqpls/queryCost`, CodeLens, hover, and diagnostic updates.

  Done when `bqui` wires its currency symbol setting through (and decides whether `[cost].currency_symbol` replaces `[ui.usage].currency_symbol` as the single setting or `bqui` keeps its own and forwards it).

- [ ] **Decide on delta `publishDiagnostics` and `bqpls/queryCost` protocol.** Currently, `bqpls` republishes full notifications (`~488 KB` diagnostics + `1.15 MB` query cost on a 3,042-statement corpus, serialized in `3.7 ms`). Measure JSON parse and UI redraw cost in `bqui` to determine whether a position-keyed delta protocol pays despite newline edits shifting later line ranges (~50% resend).

  Done when `bqui` reports client-side full-publish cost and decides for or against a delta protocol.
- [ ] **Verify `v1.14.0` allocation, retained-heap, and WASM bounds in `bqui`.** Bump `bqlang` to `>= v1.14.0`, migrate `bqui`'s `internal/sqlorder` to `bqlang.ParseScriptLocked` / `WithWASMLock*`, and re-run `vm-profile` plus multi-window stress audits to confirm:
  1. Keystroke allocations in the `editor` phase drop by at least 50%.
  2. Steady-state retained Go heap stays bounded across 60 workbook document switches and multi-window closes.
  3. WASM linear memory stays within the initial `43.52 MiB` reserve (or `87.03 MiB`) under 3-window `695 KB` stress.

  Done when `bqui` switches `internal/sqlorder` and records passing `vm-profile` and stress measurements.
- [ ] **Adopt shipped `bqpls` and `bqconfig` features and run smoke check:**
  - Send `omitColumns` on `bqpls/documentTables` from the Workbooks sidebar (`v1.7.0`, [`lsp/PROTOCOL.md`](../lsp/PROTOCOL.md) §3.5).
  - Enforce `bqconfig.MaxFileBytes` (`1 MiB`) when writing configuration files (`v1.8.0`, [`docs/config.md`](config.md) §3, §8).
  - Remove client-side `compose.QueryRefs` fallback scan now that `DocumentTables` extracts tables from unparseable statements (`v1.13.0`).
  - Run `bqui`'s smoke harness against the completion `textEdit` typed-prefix fix (`bc7d02b`).

  Done when `bqui` finishes those client updates and smoke verification.

## Deferred

- **Callers of a function whose `CREATE` fails.** Without a `RETURNS` type, the function remains opaque to callers because BigQuery rejects the script at `CREATE`.
- **Statement-cache key that ignores indentation.** Deferred because indentation-sensitive lint rules require exact leading whitespace and start columns.
- **SIMD through `simd/archsimd`.** Requires experimental `GOEXPERIMENT=simd` (amd64 only), cannot vectorize WASM parsing/analysis (57–77% of lint/format CPU), and `runtime.memmove` already uses AVX.
- **Skipping template and comment pre-scans when markers are absent.** Saves only 1.2–2.5% CPU while all 61 repository `.sql` fixtures contain comments or Jinja; `ASTDispatcher.PruneStatement` already skips inactive rules per statement.
- **`ML.PREDICT` schema inference for non-linear model types.** BigQuery rejects `ML.PREDICT` on `ARIMA_PLUS` (use `ML.FORECAST`), requires reservations for matrix factorization, exceeded billing caps up to `1 GiB` during autoencoder probe setup, and reads schemas externally for imported/remote models.
