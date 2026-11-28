# `bqlint` and `bqpls` Lint Engineering Roadmap

Package `github.com/paulourio/bqlang/linter` unifies static analysis, SQL linting, and automated code repair across the standalone `bqlint` CLI, `bqpls check` (alias `lint`), and the `bqpls serve` LSP 3.17 language server. Every lexical, syntactic, and catalog-resolved rule executes outside the global `go-googlesql` WebAssembly lock over contiguous, pointer-free Go arenas. This document tracks architectural deliverables, milestone exit gates, and implementation status across all 108 lint rules.

---

## 1. Milestone Progress Dashboard

| Milestone | Focus Area | Infrastructure & Tooling | Active Rule Target | Status |
| :--- | :--- | :--- | :--- | :--- |
| **Baseline (`v1.2.0`)** | Initial LSP & CLI scan diagnostics | `internal/syntax`, `catalog.Store` (`cache.db` WAL), `bqpls check\|lint` | `3` (`require_partition_filter`, `missing_partition_filter`, `clustering_filter`) | Completed |
| **M0: Foundation** | Lock-free Flat IR, shared `linter` core, `[lint]` config | `internal/wasm`, `internal/sqlir`, `linter`, `bqconfig`, `internal/lintcli`, `cmd/bqlint` | `3` migrated (`BQP001`–`BQP003`, zero WASM-held rule walks) | Completed |
| **M1: 20/80 Core Pack** | Highest-ROI BigQuery cost, safety, ML, GQL, and SQL hygiene rules | Rule test harness, Jinja/Pipe/GQL/BQML fixture suites, LSP diagnostic parity | `+33` new (`36` cumulative: `19` BQ-native + `2` Meta + `15` SQLFluff) | Completed |
| **M2: Fix, Cache & LSP** | Multi-pass `--fix`, `lint_cache.db`, `--resolve` batch prewarm, CodeActions | `linter/fixer.go`, `fix_safety.go`, `lint_cache.db`, SARIF/GH, VS Code/Kiro/Neovim clients | `36` cumulative (autofix + 1-click IDE actions wired end to end) | Completed (M2.1–M2.3; A/B in §7.2) |
| **M3: Full Parity & Idioms** | Complete SQLFluff BigQuery parity, GoogleSQL idioms (`BQI*`), deep BQ checks | Monotone hybrid ladder tests, chained-call parenthesizer, generated rule docs | `+68` new (`104` cumulative: `31` SQLFluff + `37` BQ-native/idiom/meta) | Completed (all 68 rules; exit gate passed) |
| **M4: Naming & Scale-Out** | Opt-in ISO 11179/Kimball naming (`BQN*`), parser pool, migration CLI | `--add-noqa`, `migrate-sqlfluff`, `.pre-commit-hooks.yaml`, `internal/workerpool` | `+4` new (`108` total: `46` SQLFluff + `62` BQ-native/meta) | Completed (parser pool as worker processes, §3 M4) |

---

## 2. Core Architecture and Safety Invariants

### 2.1 Acyclic Package Dependency Graph

```mermaid
flowchart TD
    subgraph L0["Layer 0: Shared Primitives"]
        SYN["internal/syntax (ScanWithFlags, LineIndex, ProjectSQL, OffsetMap)"]
        FD["internal/funcdocs (bq_functions.json.gz)"]
        WASM["internal/wasm (WithLock, Shared Parser/Analyzer Opts, GC Nudge)"]
    end

    subgraph L1["Layer 1: Config, Catalog & Pure-Go Flat IR"]
        FMT["formatter (SQLFormatter, PrintOptions, ApplyCase)"]
        CFG["bqconfig (.bqfmt.toml: styles, [lsp], [lint])"]
        CAT["catalog (Store, TableMeta, ScriptOverlay, cache.db WAL)"]
        IR["internal/sqlir (FlatAST, FlatResolved, ExprHashes, ScanOrigins)"]
    end

    subgraph L2["Layer 2: Public Linter Engine"]
        LINT["linter (Registry, RuleSet [4]uint64, 108 Rules, Fixer, lint_cache.db)"]
    end

    subgraph L3["Layer 3: Incremental LSP, Server & Unified CLIs"]
        ANA["internal/analysis (Engine, DocumentSnapshot -> linter.CheckPrepared)"]
        LSP["lsp (Server, publishDiagnostics, codeAction, codeAction/resolve)"]
        CLI["internal/lintcli (Worker Pool, Ignore Walker, Diff, SARIF/JSON/GH)"]
        BQLINT["cmd/bqlint (--resolve=false default)"]
        BQPLS["cmd/bqpls (serve | check | lint: --resolve=true default)"]
    end

    FMT --> CFG
    CFG --> CAT
    WASM --> IR
    SYN --> IR
    CAT --> IR
    WASM --> LINT
    SYN --> LINT
    FD --> LINT
    FMT --> LINT
    CFG --> LINT
    CAT --> LINT
    IR --> LINT
    IR --> ANA
    LINT --> ANA
    ANA --> LSP
    LINT --> LSP
    LINT --> CLI
    CFG --> CLI
    CAT --> CLI
    CLI --> BQLINT
    CLI --> BQPLS
    LSP --> BQPLS
```

### 2.2 Five-Stage Lock-Free Execution Pipeline

```mermaid
flowchart LR
    S0["Stage 0: Walk + lint_cache.db Stat/SHA256 Check"] -->|"Hit"| OUT["Emit Cached Diagnostics (0 Lex, 0 WASM)"]
    S0 -->|"Miss"| S1["Stage 1 (Parallel Go): ScanWithFlags + ProjectSQL + Split + Noqa"]
    S1 -->|"Lexical-only active"| S3L["Run TierLexical Rules (0 WASM Init)"]
    S1 -->|"Needs AST / Resolved"| S2["Stage 2 (Stmt SHA256 Dedup + internal/wasm): Parse + 1-RPC DebugString + Optional Analyze"]
    S2 --> S3["Stage 3 (Parallel Go, Outside WASM Lock): Decode 32B FlatAST + Merkle Hashes + Bitmask Dispatch"]
    S3L --> S4["Stage 4: Noqa Filter + Fix Safety Gate (I1-I6) + Multi-Pass Fix Loop + Batched WAL Commit"]
    S3 --> S4
```

### 2.3 Six Non-Negotiable Engine Invariants

1. **Single Rule Implementation (`Zero Duplication`):** Every rule, suppression directive, and autofix builder lives once in `linter/`. Standalone `bqlint`, `bqpls check|lint`, and `bqpls serve` invoke the exact same rule table and produce identical ranges, severities, and edits.
2. **Bounded WASM Critical Section (`1-RPC Fast Path`):** `internal/sqlir` invokes `ASTNodeBase.DebugString(64)` once per unique statement under `wasm.WithLock` (a statement deeper than 64 levels adds one depth-capped chunk per cut node, keeping the dump O(nodes) instead of O(nodes x depth)), then decodes a pointer-free 32-byte `[]FlatASTNode` (`noscan`) slice outside the lock with literal/identifier span verification against `stmtSQL[start:end]` and a 2-RPC `GetLocationString()` + concrete Go type-switch fallback.
3. **Formatter Commutation (`No Oscillation with bqfmt`):** Layout (`LT01`–`LT15`), casing (`CP01`–`CP05`), quote style (`CV10`), trailing commas (`CV03`), and statement semicolons (`CV06`) belong exclusively to `bqfmt`. Inserted keywords and built-in functions render through `formatter.ApplyCase(tok, printOpts)`, and every fixable rule satisfies `Check(Format(Fix(src))) == ∅` for all fixed rules.
4. **Template and Comment Safety (`I1`–`I6`):**
   - `I1`: Any `Safe` edit whose original byte span overlaps a `TokenComment` or `TokenJinjaComment` automatically downgrades to `Unsafe`.
   - `I2`: Edits overlapping `substituted` `OffsetMap` segments (`{{ expr }}`), `TokenJinja*` tokens (except `JJ01` inside Jinja delimiters), or secondary `{% elif %}` / `{% else %}` boundaries are blocked from batch application.
   - `I3`: Boundary characters `src[origStart-1]` and `src[origEnd]` are guarded against token gluing (`DISTINCT(a)` -> `DISTINCT a`).
   - `I4`: Statements that parsed before a fix pass must parse after splicing; any syntax regression bisects and quarantines the offending rule for that file without corrupting disk state.
   - `I5`: Cosmetic fixes must preserve normalized statement Merkle hashes (`ExprHashes`).
   - `I6`: Suppression comments (`-- noqa`, `{# noqa #}`, `-- bqlint: ignore-next-line`) are respected during both reporting and autofix passes.
5. **Opt-In Resolution Monotonicity (`--resolve`):** CLI `bqlint` defaults to `--resolve=false` (zero `catalog.Store` or `cache.db` I/O). Enabling `--resolve` (or running inside `bqpls serve` / `bqpls check`) activates `catalog.Store` (`schema_dirs` + `cache.db` WAL + optional `--bigquery-api`) and obeys $\text{locations}(\text{resolved}) \subseteq \text{locations}(\text{ast})$ on all `TierHybrid` rules while unlocking `TierSemantic` rules and `Safe` schema-backed autofixes.
6. **Backward Compatibility & Canonical Cutover:** `bqpls check|lint` retains `--resolve=true` by default and preserves `[lsp]` severity keys whenever `[lint]` is absent from `.bqfmt.toml`, while emitting canonical diagnostic codes (`BQP001`–`BQP003`) and accepting legacy slugs (`require_partition_filter`, `missing_partition_filter`, `clustering_filter`) in config, CLI selectors, and `noqa` directives.

---

## 3. Phased Execution Checklists

### Baseline (`v1.2.0` — Completed)
- [x] Gapless single-pass SQL + Jinja2/dbt scanner (`internal/syntax/scanner.go`) and UTF-16 `LineIndex` (`position.go`).
- [x] Comment and Jinja2 template projector with bidirectional `OffsetMap` (`internal/syntax/projection.go`).
- [x] Multi-process-safe pure-Go SQLite WAL metadata cache (`catalog/diskcache.go`), offline `schema_dirs`, async BigQuery REST v2 fetcher, and 3-stage view partition discovery (`catalog/view_probe.go`).
- [x] Incremental per-document LSP `analysis.Engine` (`internal/analysis/engine.go`) and initial `bqpls check|lint` subcommand (`cmd/bqpls/check.go`).
- [x] Initial resolved scan lints (`require_partition_filter`, `missing_partition_filter`, `clustering_filter`) in `internal/analysis/diagnostics.go`.

---

### Milestone M0: Lock-Free Flat IR, Shared `linter` Core & `[lint]` Config
**Goal:** Establish the zero-duplication engine, move AST/Resolved traversal off `wasmMu`, wire `.bqfmt.toml` `[lint]`, and stand up `cmd/bqlint` with zero regressions on existing `bqpls` suites.

#### Work Items
- [x] **`internal/wasm` Gatekeeper:** Extract process-wide `wasm.WithLock(fn func())`, shared `ParserOptions` / `AnalyzerOptions` constructors, and `wasmGCOpsInterval = 64` non-blocking `runtime.GC()` finalizer nudges; replace private `wasmMu` in `internal/analysis` and guard `lsp` formatting calls.
- [x] **`internal/syntax` Extensions:** Add `ScanWithFlags(src string) ([]Token, TokenTriggerMask)` and `(*OffsetMap).ShadowRangeToOrig(start, end int) (origStart, origEnd int, contiguous bool)`.
- [x] **`formatter` Case Helper Export:** Export `formatter.ApplyCase(text string, style PrintCase) string` (and keyword/function/literal helpers) so `linter` fix builders match `.bqfmt.toml` casing options without duplicating logic.
- [x] **`internal/sqlir` Flat AST Arena:**
  - [x] Define 32-byte pointer-free `FlatASTNode` (`Kind`, `Flags`, `Start`, `End`, `Parent`, `FirstChild`, `NextSibling`, `SubtreeEnd`) and `FlatAST` (`Nodes`, `ExprHashes []uint64`, `KindPresent [8]uint64`, `AuxPayloads`, `Strings`).
  - [x] Implement regex-free $O(\text{bytes})$ `ASTNodeBase.DebugString` 1-RPC fast-path decoder (depth-capped at 64 since the M3 memory fix) with `stmtSQL[start:end]` payload validation and token-backed disambiguation (`OrderingExpression` explicit `ASC`, `LEFT OUTER` vs `LEFT`, parenthesized expressions).
  - [x] Implement 2-RPC `ASTNodeBase.GetLocationString()` + concrete Go wrapper type-switch fallback extractor on decoder validation mismatch.
  - [x] Implement reverse-preorder bottom-up 64-bit structural Merkle hasher (`ExprHashes`) and lazy `ScopeIndex` (CTEs, `FROM` aliases, column refs, `DECLARE` variables, `TEMP` tables).
- [x] **`internal/sqlir` Flat Resolved Arena & Sargability Migration:**
  - [x] Migrate scan indexing, CTE/set-op column-origin fixed-point propagation, lossless temporal cast unwrapping, and De Morgan sargability evaluation from `internal/analysis/diagnostics.go` into `internal/sqlir/scan_origins.go` + `resolved_arena.go`.
- [x] **`bqconfig` `[lint]` Schema & Bridging:**
  - [x] Add `LintOptions` (`[lint]`, `[lint.severity]`, `[lint.per_file_ignores]`, `[lint.rules.<code|slug>]`) in `bqconfig/lint_config.go`.
  - [x] Exempt `"lint"` alongside `"lsp"` in `buildFlatConfig`, `buildSectionConfig`, and `buildMultiStyleConfig` while keeping unknown-key rejection strict.
  - [x] Bridge legacy `[lsp]` `require_partition_filter_severity`, `missing_partition_filter_severity`, and `clustering_filter_severity` onto `BQP001`–`BQP003` (`CLI > [lint.severity] > legacy [lsp] > client settings > rule default`).
- [x] **Public `linter` Package Core:**
  - [x] Implement `RuleID`, `[4]uint64` `RuleSet`, `RuleMeta` registry, `[MaxFlatKind]RuleSet` single-pass dispatcher (`bits.TrailingZeros64`), `Diagnostic` / `Fix` / `Edit` / `Applicability` / `IsolationLevel` types, and public API (`New`, `Close`, `Check`, `Fix`, `CheckPrepared`, `FixPrepared`, `Rules`, `LookupRule`).
  - [x] Implement `-- noqa`, `{# noqa #}`, `-- noqa: disable=.../enable=...`, `-- bqlint: skip`, `-- bqlint: ignore=...`, and `-- bqlint: ignore-next-line` parser in `linter/noqa.go`.
  - [x] Migrate `BQP001` (`require-partition-filter`), `BQP002` (`missing-partition-filter`), and `BQP003` (`clustering-filter`) into `linter/rules/bq_perf.go` and wire `internal/analysis` `computeDiagnostics` to `linter.CheckPrepared`.
- [x] **Unified CLI Runner (`internal/lintcli` + `cmd/bqlint` + `cmd/bqpls`):**
  - [x] Build `internal/lintcli` supporting parallel directory walking (`.gitignore` + `exclude` globs), `fdSem`-bounded file I/O, deterministic output sequencing, and `ProfileStandalone` (`--resolve=false`) vs `ProfileBQPLS` (`--resolve=true`, canonical `BQP001`–`BQP003` emission with legacy slug/config compatibility).
  - [x] Create `cmd/bqlint/main.go` and rewire `cmd/bqpls/check.go` onto `internal/lintcli`.

#### M0 Exit Gate
- [x] Differential fuzz test `FuzzFlatASTDecoderEquivalence` verifies `FlatAST(DebugString) == FlatAST(DirectWalk)` with `0` mismatches across all 71 `formatter/testdata/*.toml` files and $10^5$ fuzz inputs. A later 60-second run found one mismatch (§7.3, decoder mismatch).
- [x] Existing `internal/analysis/lint_test.go`, `cmd/bqpls/check_test.go`, `lsp/lint_lsp_test.go`, and `e2e/lint_e2e_test.go` (updated to canonical `BQP001`–`BQP003` codes) pass 100% under `go test -race ./...`.
- [x] `bqlint` executes with zero `catalog.Store` or `cache.db` file opens when `--resolve=false`.
- [x] `golangci-lint run ./...` reports zero issues.

---

### Milestone M1: The 20/80 High-Impact Rule Pack (`33` New Rules -> `36` Active)
**Goal:** Ship the ~20% of rules that catch >80% of BigQuery production incidents: silent 0-row/row-drop/partition-purge bugs, procedural HTTP 400 crashes, BQML/GQL compile errors, runaway Capacitor/Vertex AI spend, and universal SQL hygiene.

#### BigQuery Cost, Safety, ML & GQL Core (`16` New Rules)
- [x] `BQP004` (`select-star-persistent`): `SELECT *` on persistent base tables; exempts CTEs, `TEMP` tables, `EXISTS`, `COUNT(*)`, and configurable `* EXCEPT`.
- [x] `BQP005` (`select-star-external`): `SELECT *` on `EXTERNAL` / BigLake / Drive / Sheets tables (`error`).
- [x] `BQP006` (`non-sargable-partition-predicate`): AST fallback flagging non-prunable wrappers on `_PARTITIONTIME`, `_PARTITIONDATE`, or `*_dt`/`*_ts` when `--resolve=false` (exempting BQ-prunable `DATE(ts)`, `TIMESTAMP_TRUNC`, `DATE_TRUNC`).
- [x] `BQP007` (`unbounded-information-schema`): `INFORMATION_SCHEMA.JOBS*` / `JOBS_TIMELINE*` without `creation_time` / `period_start` filter.
- [x] `BQP014` (`order-by-without-limit-in-write`): `ORDER BY` without `LIMIT` in CTEs, derived subqueries, views, CTAS, or `INSERT ... SELECT`.
- [x] `BQP015` (`dml-in-procedural-loop`): `INSERT`/`UPDATE`/`DELETE`/`MERGE` inside `FOR`/`WHILE`/`LOOP`/`REPEAT`.
- [x] `BQP021` (`wildcard-table-unbounded`): `` `proj.ds.tbl_*` `` without `_TABLE_SUFFIX` predicate in `WHERE`.
- [x] `BQC001` (`not-in-nullable-subquery`): `x NOT IN (SELECT c ...)` 3VL silent 0-row trap (suppressed on `IS NOT NULL` or resolved `ModeRequired`; `Unsafe` `NOT EXISTS` fix).
- [x] `BQC002` (`comma-unnest-drops-rows`): `FROM t, UNNEST(t.arr)` silent parent-row drop (`LEFT JOIN UNNEST` vs `CROSS JOIN UNNEST` fixes).
- [x] `BQC003` (`merge-partition-purge-trap`): `MERGE` with target-only filter in `ON` + unguarded `WHEN NOT MATCHED BY SOURCE THEN DELETE`.
- [x] `BQC004` (`unshielded-rollback-in-exception`): bare `ROLLBACK TRANSACTION;` inside `EXCEPTION WHEN ERROR THEN` (`Unsafe` nested `BEGIN ... EXCEPTION` wrapper fix).
- [x] `BQC010` (`not-in-list-with-null`): `x NOT IN ('a', NULL)` constant `UNKNOWN`/0-row trap (`error`).
- [x] `BQM001` (`ml-scaler-missing-over`): BQML `TRANSFORM` scalers/encoders missing `OVER ()` (`Safe` ` OVER ()` insertion fix).
- [x] `BQM002` (`unbounded-ai-inference`): `AI.GENERATE*`, `AI.EMBED`, `ML.GENERATE_*` over unfiltered tables.
- [x] `BQG001` (`gql-unbounded-path-quantifier`): unbounded `->*`, `->+`, `->{m,}` (or bound $> 10$) inside `GRAPH_TABLE`.
- [x] `BQG003` (`gql-raw-element-return`): returning bare graph node/edge variable `RETURN n` inside `GRAPH_TABLE`.

#### Universal SQLFluff & Linter Meta Core (`17` New Rules)
- [x] `AL04` (`duplicate-table-alias`): unique table aliases per `FROM` scope.
- [x] `AL05` (`unused-table-alias`): unreferenced table alias (`TagUnnecessary`; honors BQ row-`STRUCT` `SELECT a`, `TO_JSON(a)`, `a.*`).
- [x] `AL08` (`duplicate-column-alias`): case-insensitive duplicate `SELECT` column aliases.
- [x] `AL09` (`self-alias-column`): exact-case `col AS col` (`Safe` removal; `TagUnnecessary`).
- [x] `AM06` (`inconsistent-group-order-refs`): mixing ordinal (`1, 2`) and named column refs in `GROUP BY` / `ORDER BY` (allows `GROUP BY ALL`).
- [x] `AM08` (`implicit-cross-join`): non-`UNNEST` comma cross joins and `JOIN` without `ON` (`Unsafe` `CROSS JOIN` fix).
- [x] `AM09` (`limit-offset-without-order-by`): `LIMIT ... OFFSET ...` without `ORDER BY`.
- [x] `CV04` (`count-rows-style`): `COUNT(1)` / `COUNT(0)` -> `COUNT(*)` (`Safe` fix).
- [x] `CV05` (`null-comparison`): `= NULL` / `!= NULL` / `<> NULL` across SQL and `GRAPH_TABLE` (`Unsafe` `IS [NOT] NULL` fix).
- [x] `JJ01` (`jinja-tag-padding`): single space inside `{{ x }}` / `{% if x %}` (`Safe` lexical fix).
- [x] `RF02` (`unqualified-column-multi-table`): unqualified columns in multi-table `SELECT` (`Safe` `alias.col` fix when resolved).
- [x] `RF05` (`special-chars-in-identifier`): special chars in backticked column names (exempting GCP project `-`/`:` and wildcard `*`).
- [x] `ST01` (`redundant-else-null`): `ELSE NULL` in scalar `CASE` expressions (`Safe` removal; `TagUnnecessary`).
- [x] `ST03` (`unused-cte`): unreferenced `WITH` and Pipe `|> WITH` CTEs (`Unsafe` removal; `TagUnnecessary`).
- [x] `ST12` (`consecutive-semicolons`): `;;` empty statements (`Safe` lexical fix; `TagUnnecessary`).
- [x] `BQL001` (`unused-noqa`): stale suppression directives (`Safe` removal; `TagUnnecessary`).
- [x] `BQL002` (`unknown-noqa-code`): unrecognized rule codes in `-- noqa:`.

#### M1 Exit Gate
- [x] Every M1 rule has positive, negative, Jinja-template (`.sql.j2`), Pipe (`|>`), and idempotence fixtures in `linter/testdata/`.
- [x] Running `bqlint` over all compliant `"Corrected Form"` queries in `bigquery-googlesql` (`anti_patterns_catalog.md` and `examples/*.sql`) emits **zero** default-on warnings or errors.
- [x] Integration test confirms byte-identical JSON findings between `bqlint --resolve` and `bqpls serve` `publishDiagnostics`.

#### M1.1 Follow-Ups (Deferred 20/80 Scoping Edge Cases)
- Defer low-impact AST scoping corner cases in `linter/rules/helpers.go` (`TEE`/`FORK`, `ASTPipeIf`, `ASTPipeRecursiveUnion`, postfix `PIVOT`/`UNPIVOT`/`MATCH_RECOGNIZE` `p.*` aliases, raw/triple-quoted/empty-string `PIVOT` literals, pipe `|> SELECT AS VALUE`, `UNNEST(CAST/ARRAY/IF)` struct classification and `FlatResolved` unqualified `ARRAY<STRUCT>` disambiguation, and obscure pipe/analytic/`STRUCT` shadowing combinations) to post-M1.1 follow-up work while preserving conservative safety and `TierHybrid` monotonicity.

#### M1.2 Follow-Ups (Deferred 20/80 Scoping & Edge Cases)
- `BQL001` inline `/* noqa: ... */ident` zero-trailing-space token gluing (handled by M2 `I3` token-gluing guard in `linter/fix_safety.go`).
- `AM06` inside `ASTRollup`, `ASTCube`, and `ASTGroupingSet` (for example, `GROUP BY ROLLUP(1, country)`).
- `AM08` implicit array-path unnest without the `UNNEST(...)` keyword (`FROM arr_tbl AS a, a.tags AS t`).
- `CV04` `ASTNullHandlingModifier` (`COUNT(1 IGNORE NULLS)`).
- `AL05` `al05PipeAsSafeToRemove` when `UNNEST ... WITH OFFSET` passes across `|> AS ... |> JOIN`.
- `RF02` `fromSourceSubquery` with trailing `|> EXTEND ... |> AS s1` (`sourceExposesPassThroughCol`) and derived `(SELECT * FROM t1 |> RENAME ...) AS a` feeding `FULL JOIN ... USING`.
- `RF02` `EXISTS (SELECT ... JOIN ... USING ...)` inside `JOIN ... ON` strictly between `FROM` sources (`slices.Backward(fr.JoinScans)` conservatively withholds the `Safe` fix rather than corrupting SQL).
- `RF02` unaliased `(SELECT * FROM <CTE|UNNEST>)` on the preserved side of `LEFT JOIN ... USING` (`subquerySourceExposesCol`, `resolveSingleColIDPassThroughAlias`, and `resolveOwningSourceAlias`).

---

### Milestone M2: Multi-Pass Autofix Engine, `lint_cache.db` & Full LSP 3.17 Integration
**Goal:** Deliver `--fix` / `--unsafe-fixes` / `--diff`, sub-60ms warm-repo caching, batched CLI `--resolve` prewarming, and 1-click Quick Fixes + Fix-All-on-Save across VS Code, Kiro, and Neovim.

#### Work Items
- [x] **Multi-Pass Autofix Engine (`linter/fixer.go` & `linter/fix_safety.go`):**
  - [x] Implement deterministic non-overlapping edit planner with `IsolationLevel` (`NonOverlapping` vs `Group(id)`), `max_fix_iterations = 32`, and `seenHashes` SHA-256 cycle detection.
  - [x] Enforce all 6 safety invariants (`I1` comment-loss downgrade, `I2` Jinja/`OffsetMap` guard, `I3` token-gluing guard, `I4` parse-regression rule quarantine, `I5` Merkle fingerprint check, `I6` suppression respect).
  - [x] Implement `format_after_fix = "auto"` (`bqfmt` reformat of modified statements when input was already formatted, or unconditionally on `--format-after-fix`).
  - [x] Add CLI flags `--fix`, `--fix-only`, `--unsafe-fixes`, `--diff`, `--show-fixes`, `--statistics`, `bqlint rules [CODE]`, and `bqlint clean`.
- [x] **Persistent SQLite WAL Lint Cache (`linter/cache.go`):**
  - [x] Create `<cache_dir>/lint_cache.db` (isolated from `catalog`'s `cache.db`) with `(mtime_ns, size_bytes)` stat fast-path, `content_sha256` fallback, `table_schema_digest` invalidation in `--resolve` mode, and single-transaction batch WAL flush on CLI exit.
  - [x] Add in-run `[64]stmtArenaShard` SHA-256 statement deduplication across files.
- [x] **CLI `--resolve` Batched Prewarm (`internal/lintcli`):**
  - [x] Collect `ASTTablePathExpression` refs across all parsed `FlatAST` arenas in pure Go, warm `catalog.Store` (`schema_dirs` -> `cache.db` -> optional `--bigquery-api` async fetches) in one concurrent batch, and call `googlesql.AnalyzeStatementFromParserAST` without double-parsing.
- [x] **Structured CI Reporters (`internal/lintcli/reporters.go`):**
  - [x] Implement `text`, `concise`, `full` (caret code snippets), `json`, `sarif` (SARIF 2.1.0), `github`, and `gitlab` output formats.
- [x] **`bqpls` LSP 3.17 Server Extensions (`lsp/`):**
  - [x] Extend `lsp.Diagnostic` in `lsp/protocol.go` with `Tags` (`Unnecessary = 1`, `Deprecated = 2`), `CodeDescription`, and `Data` (`DiagnosticFixData` carrying versioned quick-fix and `noqa` edits).
  - [x] Advertise `CodeActionProvider` (`quickfix`, `source.fixAll`, `source.fixAll.bqpls`, `resolveProvider: true`) and negotiate client `tagSupport`, `codeDescriptionSupport`, `dataSupport`, and `resolveSupport`.
  - [x] Implement `textDocument/codeAction` (per-diagnostic `quickfix` with `isPreferred: true` on `Safe` fixes, `Disable <code> for this line` quick-fix, bare-`UNION` syntax quick-fixes, and deferred `source.fixAll.bqpls`), `codeAction/resolve` (minimal common-prefix/suffix `TextEdit`), and `workspace/executeCommand` (`bqpls.applyFixAll`, `bqpls.explainRule`).
  - [x] Document wire extensions in `lsp/PROTOCOL.md`.
- [x] **Embedded Editor Bundles (`internal/editors/assets/`):**
  - [x] **VS Code & Kiro (`vscode/extension.js`, `vscode/package.json`):** Advertise `codeAction` and `publishDiagnostics` capabilities; map `d.tags` -> `vscode.DiagnosticTag.Unnecessary` / `Deprecated` and `d.codeDescription.href`; store raw LSP diagnostics in a `WeakMap` so `provideCodeActions` forwards `d.data`; register `vscode.languages.registerCodeActionsProvider` (with `resolveCodeAction`), `bqpls.fixAll` command, and `bqpls.lint.*` settings.
  - [x] **Neovim (`nvim/lua/bqpls/init.lua`):** Add `:BqplsFixAll` command, `M.fix_all(bufnr)`, and optional `fix_on_save` (`BufWritePre` sequencing `source.fixAll.bqpls` synchronously before `vim.lsp.buf.format`).

#### M2 Exit Gate
- [x] Fuzz/property gate `FuzzLintFixPreservesSyntaxAndFormat` confirms `Check(Format(Fix(s)))` never oscillates or introduces syntax errors across all fixable rules and Jinja templates.
- [x] E2E LSP tests (`e2e/` and `lsp/`) verify `quickfix`, `-- noqa` insertion, stale-version fallback recomputation, `DiagnosticTag.Unnecessary`, and `source.fixAll.bqpls` + `formatOnSave` convergence.
- [x] Pinned, interleaved A/B benchmarks record kernel (`WrapperWalk` vs `DebugStringArena`) and end-to-end (`cold` vs `warm` `lint_cache.db`) timings against `e591569` (§7.2).

---

### Milestone M3: Complete SQLFluff Parity, Modern GoogleSQL Idioms & Deep BQ Rules (`68` New Rules -> `104` Active)
**Goal:** Complete all remaining BigQuery-applicable SQLFluff rules, ship the full modern GoogleSQL readability idiom suite (`BQI001`–`BQI011`), and add deep BigQuery performance, transaction, ML, and GQL checks.

#### Remaining SQLFluff BigQuery-Applicable Rules (`31` New Rules)
- [x] **Aliasing (`4`):** `AL01` (`aliasing.table`, opt-in `explicit`, `Safe`), `AL02` (`aliasing.column`, opt-in `explicit`, `Safe`), `AL03` (`aliasing.expression`, `On`), `AL06` (`aliasing.length`, opt-in).
- [x] **Ambiguous (`5`):** `AM01` (`ambiguous.distinct`, `On`, `Unsafe`), `AM03` (`ambiguous.order_by`, opt-in, `Safe`), `AM04` (`ambiguous.column_count`, opt-in, `DisplayOnly` catalog `*` expansion), `AM05` (`ambiguous.join`, opt-in `inner`, `Safe`), `AM07` (`ambiguous.set_columns`, `On`, exempting `BY NAME` / `CORRESPONDING`).
- [x] **BigQuery SQLFluff (`1`):** `BQ01` (`bigquery.forbid_with_expressions`, opt-in).
- [x] **Convention (`7`):** `CV01` (`convention.not_equal`, opt-in, `Safe`), `CV02` (`convention.coalesce`, opt-in skipping `.IFNULL()`, `Safe`), `CV07` (`convention.statement_brackets`, `On`, `Safe`), `CV08` (`convention.left_join`, opt-in), `CV09` (`convention.blocked_words`, opt-in), `CV12` (`convention.join_condition`, `On`, `Unsafe`), `CV13` (`convention.last_select_star`, opt-in).
- [x] **References (`5`):** `RF01` (`references.from`, `On` Resolved-only, `STRUCT`-safe), `RF03` (`references.consistent`, opt-in, `Unsafe` -> `Safe` when resolved), `RF04` (`references.keywords`, opt-in), `RF06` (`references.quoting`, opt-in, `Safe` preserving table-path backticks), `RF07` (`references.window_alias`, `On` `error`).
- [x] **Structure (`9`):** `ST02` (`structure.simple_case`, `On`, `Safe` `COALESCE`), `ST04` (`structure.nested_case`, `On`, `Safe`), `ST05` (`structure.subquery`, opt-in, `Unsafe` CTE hoist), `ST06` (`structure.column_order`, opt-in, `Unsafe`), `ST07` (`structure.using`, opt-in, `Unsafe`), `ST08` (`structure.distinct`, `On`, `Safe` exempting `(a).TRIM()`), `ST09` (`structure.join_condition_order`, opt-in, `Safe`), `ST10` (`structure.constant_expression`, `On`, exempting DML `WHERE TRUE`), `ST11` (`structure.unused_join`, `On` when resolved, `TagUnnecessary`).

#### Modern GoogleSQL Idioms (`11` New Rules: `BQI001`–`BQI011`)
- [x] `BQI001` (`prefer-qualify`): outer `WHERE rn <= k` over window subquery -> `QUALIFY` (`DisplayOnly`).
- [x] `BQI002` (`prefer-countif`): `COUNT(CASE WHEN p THEN 1 END)` -> `COUNTIF(p)` (`Safe`); `SUM(CASE WHEN p THEN 1 ELSE 0 END)` -> `COUNTIF(p)` (`Safe` with `GROUP BY` or `IFNULL(...,0)`, `Unsafe` ungrouped).
- [x] `BQI003` (`prefer-logical-agg`): `MAX/MIN(CASE WHEN p THEN 1 ELSE 0 END) = 1` -> `LOGICAL_OR` / `LOGICAL_AND` (`Unsafe`).
- [x] `BQI004` (`prefer-group-by-all`): exhaustive `GROUP BY` ordinals/keys -> `GROUP BY ALL` (opt-in, `Safe` on ordinals).
- [x] `BQI005` (`prefer-chained-calls`): inside-out function pyramids (depth $\ge 3$) -> `.FN()` chains enforcing GoogleSQL root parens `(col).TRIM()`, `(a - b).ABS()`, `(SUM(x) OVER (...)).IFNULL(0)` and mid-chain `(SAFE.FN)()` (opt-in, `Safe`).
- [x] `BQI006` (`prefer-with-expression`): duplicated composite subtrees ($\ge 6$ nodes via `ExprHashes`) -> `WITH(v AS expr, ...)` (opt-in, `DisplayOnly`).
- [x] `BQI007` (`prefer-named-window`): repeated identical `OVER (...)` specs -> `WINDOW w AS (...)` placed after `QUALIFY` (opt-in, `Unsafe`).
- [x] `BQI008` (`prefer-if-over-case`): binary `CASE WHEN c THEN a ELSE b END` -> `IF(c, a, b)` (opt-in, `Safe`).
- [x] `BQI009` (`pipe-prefer-extend`): Pipe `|> SELECT *, expr AS alias` -> `|> EXTEND expr AS alias` (`On`, `Safe`).
- [x] `BQI010` (`prefer-typed-literal`): `CAST('lit' AS DATE|TIMESTAMP|NUMERIC|JSON)` -> `DATE 'lit'` (opt-in, `Safe`).
- [x] `BQI011` (`legacy-sql-syntax`): `#legacySQL`, `[project:dataset.table]`, `TABLE_DATE_RANGE` (`On`, `error`).

#### Deep BigQuery Storage, Safety, ML, GQL & Bridge Rules (`26` New Rules)
- [x] **Performance (`11`):** `BQP008` (`multi-consumer-heavy-cte`), `BQP009` (`self-join-dedup`), `BQP010` (`unfiltered-cross-join`), `BQP011` (`numeric-before-shuffle`), `BQP012` (`bignumeric-overuse`), `BQP013` (`count-distinct-approx`), `BQP016` (`ddl-missing-require-partition-filter`), `BQP017` (`cluster-low-cardinality-lead`), `BQP018` (`unused-unnest`), `BQP019` (`function-wrapped-join-key`), `BQP020` (`delete-all-use-truncate`).
- [x] **Correctness (`9`):** `BQC005` (`prohibited-stmt-in-transaction`), `BQC006` (`division-without-safe-divide`), `BQC007` (`window-default-range-frame`), `BQC008` (`float64-equality`), `BQC009` (`recursive-cte-union-distinct`, `Safe`), `BQC011` (`implicit-timezone-temporal`), `BQC012` (`concat-nullable-arg`), `BQC013` (`insert-without-column-list`, `Safe` when resolved), `BQC014` (`unrounded-float64-output`).
- [x] **ML, Graph & Bridge (`6`):** `BQM003` (`cte-inlined-ai-inference`), `BQM004` (`ml-external-feature-transform`), `BQM005` (`materialized-view-unsupported`), `BQG002` (`gql-missing-acyclic-guard`), `BQG004` (`gql-unused-declare-or-let`), `BQL003` (`format-drift`, opt-in CLI bridge).

#### M3 Exit Gate
- [x] Monotonicity suite verifies `locations(resolved) <= locations(ast)` across every `TierHybrid` rule.
- [x] `go generate ./linter/...` emits Markdown documentation, JSON Schema for `.bqfmt.toml`, VS Code `package.json` rule enums, and SARIF rule descriptors from one canonical registry, gated by a staleness unit test.

---

### Milestone M4: Enterprise Naming Governance, WASM Isolate Pool & Migration Tooling (`108` Total Active Rules)
**Goal:** Ship configurable ISO 11179 / Kimball / Data Vault 2.0 naming governance, legacy codebase onboarding helpers, and linear multi-core cold-parse scaling.

#### Work Items
- [x] **Opt-In Architectural Naming Pack (`4` Rules, Off by Default):**
  - [x] `BQN001` (`dataset-naming-layer`): `<domain>_<subdomain>_(01_lnd|02_str|03_int|03_uni|04_anl|05_fea|05_feat|06_trn|07_inf|08_met)`.
  - [x] `BQN002` (`table-naming-suffix`): approved Kimball/DV2/ML suffixes (`_fact`, `_dim`, `_jnl`, `_feat`, `_pred`, `_met`, `_vw`, `_mvw`, etc.) on persistent DDL targets.
  - [x] `BQN003` (`column-iso11179-class-word`): ISO 11179 class-word suffixes (`_id`, `_bk`, `_nm`, `_cd`, `_ind`, `_dt`, `_ts`, `_amt`, `_qty`, `_val`, `_p`, `_rt`, etc.) with configurable `exempt_columns`.
  - [x] `BQN004` (`class-word-type-mismatch`): column suffix vs BigQuery type consistency (`created_dt TIMESTAMP`, `item_qty FLOAT64`).
- [x] **Onboarding & Ecosystem Tooling:**
  - [x] `bqlint --add-noqa [path ...]` to baseline existing repositories cleanly.
  - [x] `bqlint migrate-sqlfluff <path-to-.sqlfluff>` emitting a translated `[lint]` block for `.bqfmt.toml`.
  - [x] `.pre-commit-hooks.yaml` defining `bqfmt` and `bqlint` hooks.
- [x] **Parser pool (worker processes, not in-process isolates):**
  - [x] `internal/workerpool` re-executes the running binary as worker processes, each with its own `go-googlesql` parser, and counts the command's own parser as a slot it prefers while idle. Workers start only when a request finds no slot idle, so a single file, standard input and a fully cached run start none.
  - [x] `bqfmt -workers N` and `bqlint --workers N` (also `bqpls check`) set the parser count; `0`, the default, picks one per available CPU up to 8. The linter keeps `--resolve` and `--add-noqa` in one process, and `--fix` runs `linter.Fix` in workers while the parent writes files; its workers rebuild the session from the parent's arguments and resolve configuration from disk.
  - [x] Decision: the planned `Isolate` / `Pool` inside `go-googlesql` would have needed instance-aware bindings, and those are generated upstream (`goccy/googlesql-wasm`) around one process-global module. Worker processes needed no upstream change. In-process isolates stay an option if the editor ever needs parallel parsing.

#### M4 Exit Gate
- [x] All 108 rules (`46` SQLFluff + `62` BigQuery-native/meta) implemented, documented, and passing `go test -race ./...` and `golangci-lint`.
- [x] Quiescence-gated multi-core cold-parse benchmarks verify throughput scaling. Over 2,440 unique files on one logical CPU per physical P-core, with 8 parsers instead of 1, a cold `bqlint` run takes 0.463 s instead of 2.014 s and `bqfmt -l` 1.90 s instead of 16.72 s (medians of 3 rounds). The planned `< 24 MiB` per isolate does not apply to processes: a parser instance alone reserves 43.5 MiB. A measured worker holds 34 MiB PSS for `bqlint` and 62 MiB for `bqfmt`.

---

## 4. `.bqlang/config.toml` `[lint]` Reference Schema

The configuration file is `.bqlang/config.toml` (legacy name `.bqfmt.toml`). The generated JSON Schema for the `[lint]` section is [`docs/schemas/bqlang-lint.schema.json`](schemas/bqlang-lint.schema.json).

```toml
default_style = "default"

[[styles]]
name = "default"

[styles.options]
soft_max_cols = 120
keyword_style = "UPPER_CASE"
builtin_function_name_style = "UPPER_CASE"
type_style = "UPPER_CASE"
string_style = "PREFER_SINGLE_QUOTE"

[lsp]
default_project = "my-gcp-project"
default_dataset = "analytics"
schema_dirs = ["./schemas"]
bigquery_api_enabled = false

[lint]
enabled = true
resolve = false                      # CLI bqlint default: false | true | "auto"
select = ["DEFAULT"]                 # "DEFAULT", "ALL", domain ("BQP", "BQC", "CV"), code, or slug
extend_select = ["BQI"]
ignore = []
fixable = ["ALL"]
unfixable = ["ST03"]
unsafe_fixes = false
format_after_fix = "auto"            # "auto" | true | false
max_fix_iterations = 32
respect_gitignore = true
exclude = ["target/**", "dbt_packages/**"]

[lint.severity]
BQP001 = "error"
BQC = "error"

[lint.per_file_ignores]
"models/staging/**/*.sql" = ["BQP004", "BQN"]
"tests/**/*.sql" = ["BQP001", "BQP002", "BQP004", "BQM002"]

[lint.rules.bqn]
exempt_columns = ["record_source"]
```

---

## 5. Master Rule Registry

The registry in `linter/registry.go` (`canonicalRuleCatalog()`) is the single source for every rule's code, slug, default selection, severity, resolution tier, and fixability. Running `go generate ./linter/...` renders it, together with the `bqconfig` option schemas, into [`docs/rules/README.md`](rules/README.md), one page per rule under `docs/rules/`, and the `[lint]` JSON Schema at [`docs/schemas/bqlang-lint.schema.json`](schemas/bqlang-lint.schema.json). The test `TestGeneratedRuleArtifactsCurrent` fails when those artifacts drift from the registry. This roadmap no longer copies per-rule metadata: earlier per-rule tables diverged from the shipped registry within one milestone.

All 108 registry rules are implemented; 68 are in the default selection.

### 5.1 Contract Deviations

Shipped behavior differs from the original M3/M4 plan in the following places. Each entry records why.

| Rule | Planned | Shipped | Rationale |
| :--- | :--- | :--- | :--- |
| `RF01` | Resolution-required qualifier check | Runs on the failed analysis of a complete catalog (`RuleBinding.RunOnAnalyzeError`) and maps the analyzer's `Unrecognized name: X` to the qualifier path; silent without `--resolve`; at most one finding per statement | Analysis never succeeds on an undefined qualifier, so a resolved-only rule could not fire, and an AST-only check cannot separate a typo from `STRUCT` field access |
| `ST10` | Flag `1 = 1` | Flags it except inside statements with `{% ... %}` control flow, a whole-predicate DML `WHERE TRUE` / `WHERE 1 = 1`, and `MERGE ... ON FALSE` | `WHERE 1 = 1 {% if %} AND ...` is the dbt scaffolding idiom; elsewhere the constant is dead code |
| `ST11` | Hybrid, on when resolved | `ResolutionRequired` | Attributing unqualified columns to the joined table needs the schema; an AST pass would either be noisy or let resolution add locations |
| `BQG002` | Flag bound > 1 | Default `max_unguarded_hops = 1`, configurable | Matches the contract and e2e Tier 4; `cf_24` keeps one expected `BQG002` |
| `BQC009` | `Safe` | `Unsafe` | `UNION ALL` keeps duplicate rows the original `UNION DISTINCT` removed, which can change recursion termination |
| `BQP008`, `BQP017`, `BQP018` | Hybrid | AST only | Their AST checks are exact or deliberately conservative; resolution could only add locations |
| `BQP019` | AST only | Hybrid: AST mode flags wrapped keys of persistent tables; resolution keeps only partition and clustering columns | The rationale (lost pruning) does not hold for CTE or derived sides |
| `BQP018` | `TagUnnecessary` | No tag; silent when the consumer aggregates or uses `DISTINCT` | Removing a cardinality-changing `UNNEST` join is never dead-code removal |
| `BQP017` | Configurable column cap | Fixed at BigQuery's limit of 4 | No option schema existed; the hard limit is not a preference |
| `BQL003` | Per-hunk `Safe` edits | One atomic fix per document, offered only when `bqfmt` keeps every comment verbatim and in order, and display-only when the file holds a suppression directive | Independent hunks duplicated moved comments up to 32 times and could move a `noqa` off its line |
| `BQL001` | Unused when never matched | Also requires the rule to be enabled and runnable in the current mode | `bqlint --fix` without `--resolve` deleted `noqa: BQP001` directives that `bqpls` needs |
| `CV01` | Default `c_style` | `c_style`; `migrate-sqlfluff` pins SQLFluff's `consistent` | Migrated configs keep their behavior |
| `ST05` | `FROM` and `JOIN` subqueries | Default `forbid_subquery_in = "both"`; `migrate-sqlfluff` pins SQLFluff's `join` | Same as `CV01` |
| Default severities | Per §5 draft | Follow the e2e Tier 1 contract (for example `AL03`, `BQI001`–`BQI003`, `BQI009` at `info`; `AM07`, `RF07` at `error`) | Tests written before implementation fixed these values; `docs/rules/` lists every one |
| `{% elif %}` / `{% else %}` bodies | Syntax errors only | AST and statement rules also run on each secondary branch; findings are report-only (fixes dropped, per I2) | Rules never saw code that renders under non-default variables |

### 5.2 SQLFluff Delegated (`23`) and Excluded (`12`) Reference Ledger

| Upstream Codes | Disposition | Technical Rationale |
| :--- | :--- | :--- |
| `CP01`–`CP05` (`5` rules) | **Delegate-to-`bqfmt`** | Enforced deterministically by `bqfmt` (`keyword_style`, `identifier_style`, `table_name_style`, `builtin_function_name_style`, `bool_style`, `null_style`, `type_style`). |
| `LT01`–`LT15` (`15` rules) | **Delegate-to-`bqfmt`** | Enforced deterministically by `bqfmt` (8-column clause gutter, `indentation`, `soft_max_cols`, CTE/JOIN/Pipe/GQL wrapping, single trailing `\n`). |
| `CV03`, `CV06`, `CV10` (`3` rules) | **Delegate-to-`bqfmt`** | Owned by `bqfmt` (`column_list_trailing_comma`, `visitStatementList` semicolon placement, `string_style` / `bytes_style`). |
| `AL07`, `AL10` (`2` rules) | **Exclude-Non-BQ** | `AL07` (forbidding table aliases) breaks readability on 3-part `` `proj.ds.tbl` `` paths; `AL10` is non-applicable because BigQuery permits unaliased derived tables. |
| `AM02`, `CV11` (`2` rules) | **Exclude-Non-BQ** | Bare `UNION` (`AM02`) is already a GoogleSQL syntax error; `::` and `CONVERT()` (`CV11`) do not exist in GoogleSQL. |
| `OR01`, `PG01`–`PG02`, `TQ01`–`TQ05` (`8` rules) | **Exclude-Non-BQ** | Dialect-specific Oracle `/`, PostgreSQL DDL lock/`NOT VALID` FK, and T-SQL `sp_`/`GO`/`alias = expr` rules do not apply to BigQuery. |

---

## 6. Verification and Benchmark Gate Protocol

Every milestone change must pass these deterministic checks before merge:

```bash
# 1. Race-enabled unit and integration suites, plus the e2e contract suite
go test -race -count=1 ./...
go test -count=1 -tags bqlint_e2e ./e2e/...

# 2. Decoder equivalence and autofix/bqfmt commutation fuzzers
go test -run='^$' -fuzz=FuzzFlatASTDecoderEquivalence -fuzztime=60s -parallel=4 ./internal/sqlir/
go test -run='^$' -fuzz=FuzzLintFixPreservesSyntaxAndFormat -fuzztime=60s -parallel=4 ./linter/

# 3. Generated rule reference is current, and zero-debt lint.
#    Use a private cache: the default one is shared across worktrees, and
#    gosec's interprocedural taint results then reflect another tree's code.
go generate ./linter/... && git diff --exit-code docs/
GOLANGCI_LINT_CACHE="$(mktemp -d)" golangci-lint run --allow-parallel-runners ./...
```

Allocation counts and bytes per operation do not depend on host load, so `-benchmem` comparisons run on any host. Wall-clock claims additionally require a quiescent host (`top -bn1`, `/proc/pressure/cpu`, `ps -eo pid,pcpu,comm --sort=-pcpu`) and a pinned core:

```bash
taskset -c 2 go test -run='^$' -bench='BenchmarkASTExtract' -benchmem -count=10 ./internal/sqlir/
taskset -c 2 go test -run='^$' -bench='BenchmarkLinterEndToEnd|BenchmarkLinterFix|BenchmarkLinterJinjaScaling' -benchmem -count=10 ./linter/
go build -o /tmp/bqlint ./cmd/bqlint
go run ./internal/benchdata/clibench -bin /tmp/bqlint -gen 300 -trials 10 -cpus 2
go run ./internal/benchdata/clibench -bin /tmp/bqlint -seed e2e/testdata/bqlint_corpus -copies 40 -trials 10 -cpus 2
```

The package `internal/benchdata` generates the shared input matrix: a one-line query, a typical dbt model, a 50-statement script, a 150-deep call pyramid, a 500-column select, and a 200-branch Jinja template. The `clibench` driver backdates files and waits past the lint cache's 2-second racy-clean window; without that wait, every warm run correctly re-hashes freshly written files.

---

## 7. Status at 2026-11-28 and Next Steps

### 7.1 Delivered

Milestones M2, M3 and M4 are complete; M4's parser pool shipped as worker processes rather than in-process isolates. The work sits on branch `worktree-feat+linter`, not yet on `master`.

- **M2.3:** LSP quick fixes, `source.fixAll.bqpls` with `codeAction/resolve`, `workspace/executeCommand` (`bqpls.applyFixAll`, `bqpls.explainRule`), diagnostic `tags`, `codeDescription`, and versioned `data`, bare `UNION`/`INTERSECT`/`EXCEPT` quick fixes, and VS Code and Neovim fix-all wiring (`lsp/PROTOCOL.md` §5).
- **M3:** all 68 rules, the generated rule reference and `[lint]` JSON Schema, and `TestTierHybridMonotonicityRegistryWide`, which found 0 violations across 20 hybrid rules and 736 inputs.
- **M4:** `BQN001`–`BQN004`, `bqlint --add-noqa`, `bqlint migrate-sqlfluff`, and `.pre-commit-hooks.yaml`.
- **Contract suite:** the `bqlint_e2e` suite went from 211 failing tests and subtests to 0.

Three independent adversarial reviews preceded the final fixes. They found Safe autofixes that changed semantics (`AL05`, `BQI004`, `BQI009`), a corrupting `BQL003` fix, `BQL001` deleting needed suppressions, quick fixes that bypassed invariants I2 and I3, default-on false positives (`RF02` on `CAST` types, `BQP006` on `@run_date`, `BQP019`, `ST11`), a lint cache that emptied itself under `cache_max_mb` and trusted forgeable stat keys, and Jinja branch batching that could add syntax errors past its split budget. Each fix landed with a regression test that failed before it.

### 7.2 Measured Results

"Before" is commit `e591569`, 30 commits after `v1.2.0` and before this work; "after" is `4b6807b` unless a row says otherwise. The runs on 2026-11-28 confined the host's `qemu-system-x86` guest to the E-cores (`taskset -a -cp 16-31`) and pinned each benchmark to a P-core whose SMT sibling stayed idle; the remaining load was desktop use. Go benchmark figures are medians of 10 rounds that alternate baseline and head (CPU 4, 10:32–10:48). CLI figures come from `clibench` on CPU 2, 10 trials per binary in base, head, head, base order.

**Allocations and peak memory** do not depend on host load.

| Workload | Before | After |
| :--- | ---: | ---: |
| `linter.Check`, 200-branch Jinja template, allocations per call | 297,980 | 12,305 |
| Jinja scaling, n=25 to n=400 `{% if %}` blocks, allocations | 6,467 to 1,216,138 (quadratic) | 1,735 to 25,083 (linear) |
| `bqlint`, 3,000 nested subqueries, peak RSS | 3,751 MiB | 59 MiB |
| `bqlint`, 6,000 nested subqueries | WASM `bad_alloc` | 81 MiB |
| `BQI006` only, 300-deep call pyramid, allocations | 184,224 | 5,428 |
| `linter.Fix`, all rules, 150-deep call pyramid, allocations per call | 1,034 | 76,847 (335,631 at `9085779`) |
| `formatter.Format`, 150-deep call pyramid, allocations per call | 326,088 (memo disabled) | 67,965 |
| `CacheConfigDigest`, no config file, allocations per file | 821 (at `da407be`) | 2 (at `c2aa3dc`) |
| `CacheConfigDigest`, `select` and `ignore` lists, allocations per file | 641 (at `4b6807b`) | 34 (at `c2aa3dc`) |
| Typical model, default rules, allocations per call | 730 | 648 |
| Typical model, all rules, allocations per call | 823 | 1,046 |

**Go benchmark timings.** Each ratio's 95% bootstrap interval excludes 1.0 with a Mann-Whitney p below 0.003. `ASTExtract/WrapperWalk`, whose code is identical in both builds, differs by up to 2%, so ratios within 3% of 1.0 mean no change.

| Benchmark | Before | After | Ratio |
| :--- | ---: | ---: | ---: |
| `LinterEndToEnd/default/jinja200` | 278 ms | 9.64 ms | 0.035 |
| `LinterJinjaScaling/n400` | 937 ms | 27.6 ms | 0.029 |
| `LinterFix/jinja200` | 238 ms | 18.4 ms | 0.078 |
| `LinterEndToEnd/default/small` | 70.1 µs | 75.8 µs | 1.08 |
| `LinterEndToEnd/default/typical` | 638 µs | 658 µs | 1.03 |
| `LinterEndToEnd/default/deep150` | 1.62 ms | 1.85 ms | 1.14 |
| `LinterEndToEnd/all/typical` | 635 µs | 814 µs | 1.28 |
| `LinterEndToEnd/all/deep150` | 1.60 ms | 1.99 ms | 1.25 |
| `LinterEndToEnd/default_resolved/typical` | 1.22 ms | 1.26 ms | 1.04 |
| `LinterFix/typical` | 632 µs | 721 µs | 1.14 |
| `LinterFix/deep150` | 1.59 ms | 14.6 ms | 9.17 |
| `ASTExtract/DebugStringArena/deep150` | 572 µs | 681 µs | 1.19 |

Within the head build, the flat-IR kernel `DebugStringArena` beats `WrapperWalk` by 2.6 times on the typical model (192 µs against 491 µs) and on the 50-statement script (9.65 ms against 24.8 ms).

**CLI timings** (`bqlint --format concise --fail-on error`), at `c2aa3dc` from a run at 11:58 under the same conditions. Each median lies within 6% of its block's fastest trial; single trials ran up to 35% slower.

| Repository | Mode | Before | After | Peak RSS after |
| :--- | :--- | ---: | ---: | ---: |
| 300 generated files | no cache | 375 ms | 355 ms | 156 MiB |
| 300 generated files | cold cache | 449 ms | 410 ms | 242 MiB |
| 300 generated files | warm cache | 27 ms | 18 ms | 29 MiB |
| `e2e/testdata/bqlint_corpus` × 40 (2,440 files) | no cache | 212 ms | 184 ms | 101 MiB |
| `e2e/testdata/bqlint_corpus` × 40 (2,440 files) | cold cache | 522 ms | 424 ms | 152 MiB |
| `e2e/testdata/bqlint_corpus` × 40 (2,440 files) | warm cache | 194 ms | 121 ms | 55 MiB |

The A/B runs exposed two regressions, both now fixed. First, every file resolved all 108 rules and hashed the result into its cache key, which cost 821 allocations per file. At `da407be`, warm runs over the corpus took 344 ms and cold runs 836 ms. Commit `0b1ff30` builds rule identifiers only for non-empty selector lists, and `4b6807b` hashes the key input in one pass with byte-identical digests (`TestCacheDigestsAreStable`). With those two, warm corpus runs took 146 ms. Commits `dac843f` and `9d5e505` then precompute rule identifiers, and `c2aa3dc` caches the resolved rule table per parsed configuration (`TestRuleTableCacheMatchesUncachedResolution`), which brings them to 121 ms. Second, `Fix` on the call pyramid now applies `CV02`'s `IFNULL` to `COALESCE` fix, which triggers format-after-fix. The formatter's `isSimpleFunctionCall` then re-walked the chain below every nesting level; `e10a802` memoizes it per call node (`TestFormatScalesWithCallNesting`). The remaining `LinterFix/deep150` cost is the formatting that baseline never ran on this input.

The other slowdowns of 8% to 28% are the work of the rules added since M1, of secondary-branch linting, and, for `DebugStringArena/deep150`, of depth-capped chunk splicing. Before the Jinja fix, the baseline benchmark binary also crashed in repeated `default_resolved/jinja200` runs with `slice bounds out of range` inside go-googlesql, once WASM memory passed 2 GiB. The cause was the parser options: `googlesql.NewParserOptions` creates an arena that every parse allocates into and that lives as long as the options, which each component keeps for the whole process. A 150-deep parse leaked 66.6 KiB. Since `6fa11bf` the options carry no arena, so each parse output owns and frees its tree; over 4,000 checks of that query, linear memory levels off at 40 MiB instead of reaching 298 MiB, with no measurable slowdown (`TestParserOptionsCarryNoArenas`).

### 7.3 Open Work

1. **Remaining per-file cost (M2 follow-up):** under all rules, small and typical inputs run 1.08 to 1.28 times slower than at `e591569` (§7.2). After `9d5e505`, a selection that runs no rule costs the same as at `e591569` on the typical model and 4% to 6% more on the one-line and 150-deep inputs, so the remainder is rule work. Rule resolution now runs once per configuration (`c2aa3dc`); what remains per file is the cache-key hash plus, with a config file, the loader's stat validation and merge: 5 to 10 µs (`BenchmarkCacheConfigDigest`). The rule allocation cuts below (`9223dab`, `25eb277`, `20f743a`) have no wall-clock figure yet; measure with `go test -run '^$' -bench BenchmarkPerRule -benchmem -count=10 ./linter/` before and after on an idle host.
2. **`ST05` stays quadratic on nested derived tables:** its CTE fix copies each nested subquery's body, so the fix text alone grows with the square of the depth. It is the one entry in `superlinearRules` of `linter/rule_scaling_internal_test.go`. Removing it needs fixes built lazily or a different finding shape.
3. **Per-statement lint cache (deferred):** the LSP engine could keep each statement's findings keyed by a hash of its text, so a keystroke re-lints only the edited statement. The key must also cover the resolved rule table, the catalog generation and the script context (temp tables, declared variables) passed between statements. Whole-file lexical rules, script rules and Jinja branch rules would still run on every keystroke, and suppression filtering, including `BQL001`, over the merged findings. The gain is small: in `BenchmarkEditorLargeDocument`, statement rules take about 3 of 34 ms per keystroke at 3,000 statements and 0.2 of 1.4 ms at 100, and all lint work about 10 and 0.4 ms. Keying on a hash of the parsed AST is rejected: it needs the parse it would save, ignores the tokens and comments that lexical rules and `noqa` read, and leaves cached offsets wrong after whitespace edits.
4. **Parser pool follow-ups:** `bqlint --resolve` still lints in one process, because analysis needs the instance that parsed a statement and a script's temp tables and variables. Past 6 parsers a cold `bqlint` run gains little, since the parent's walk, cache and output are serial. In the formatter, most remaining time inside the parser lock is go-googlesql resolving each child node's Go type (`resolveTypeName`), which only an upstream change removes.
5. **Editor CPU per keystroke, remaining items:** incremental semantic tokens (about 18% of keystroke CPU in bqui's profile), cost computed once per snapshot, which first needs a dry-run generation in `catalog.Store` because pending dry runs do not bump `costGen`, and publishing only changed cost and diagnostics, a protocol change bqui should agree to. The function `SuggestTableName` now runs only for statements that miss a table (`349f3d9`). In `BenchmarkEditorLargeDocument` (change, diagnostics and cost per keystroke), the editor work from `98cd983` to `ecc5398` takes a 3,000-statement keystroke from 33.8 to 30.6 ms and a 100-statement one from 1.26 to 1.18 ms, with the 300-statement Jinja template unchanged at 4.4 ms (medians of 8 interleaved rounds pinned to an idle P-core). That benchmark requests no outline and makes no catalog update, so the wall-clock gain of `e590e2a` and `349f3d9` is still pending; it needs a benchmark that adds `DocumentSymbols` and a table update per keystroke.
6. **Analyzer gaps still open:** named arguments to stub functions (`AI.GENERATE(x, connection_id => ...)`), `ML.ENTITY_FEATURES_AT_TIME`, `ML.EVALUATE(MODEL m)` with no input (a model-only signature next to the relation signatures crashes the GoogleSQL WASM build), procedures the script does not define such as `BQ.*`, and routines whose `CREATE` fails to analyze. The `AI.GENERATE_BOOL`, `_INT` and `_DOUBLE` stubs return scalars although the documentation gives a `STRUCT`, because existing rule tests use them as `BOOL`.
7. **Suppressions that can hide real errors:** a misspelled column goes unreported in a statement that uses a stub table function, an error other than an unknown name goes unreported in a statement that calls an `ANY TYPE` function without `RETURNS`, and an `ANY TABLE` function without a declared output forwards its input schema.
8. **Known rule limitations:** `BQC008` misses `FLOAT64` column-to-column equality; a resolution-only rule (proposed `BQC015`) would cover it. Past the branch split budget, error-dense templates report about 30 of their branch syntax errors, and one info diagnostic names the limit (`98cd983`).
9. **Rule-set gaps:** hybrid rules belong to neither `@ast-only` nor `@semantic`, and `bqpls` reads no lint selection from `initializationOptions` or `workspace/didChangeConfiguration`, so an LSP client chooses rule sets only through `.bqlang/config.toml`.
10. **Formatter bytes for nested `CASE`:** allocations now grow linearly with depth, but bytes allocated still grow faster than the output because each level copies its subtree's text (a searched `CASE` 320 deep allocates 2.0 GB for 1 MB of output). Lazy indentation would remove it.
11. **Smaller items:** `TestNeovimFixAllAndFixOnSave` failed once under load and did not fail in 920 stress runs; its `fix_all` request has a 3 s timeout that `setup()` could raise. A disk read that starts just before a 404 removes a table could put its row back in memory. A local disk write still clears every remembered disk miss, by the design `TestDiskCacheMissClearedByInvalidation` encodes. The function `openAndInitSQLite` stamps the prune time with the real clock instead of the store's. SARIF reports embed the absolute working directory in `run.originalUriBaseIds`, which consumers need to resolve `%SRCROOT%`.

Closed in this round, each with a regression test that failed before it:

- **Slow rules:** the timing leads did not reproduce in instruction counts, which are load-independent: `BQP019` and `BQP009` cost 64,000 instructions of a 22.5 million instruction check on the 150-deep query. The new scaling tests (`380a2e8`) found `RF03` and `ST06` quadratic on nested derived tables (fixed in `ee16b8e`) and `ST03` and `BQP008` on CTE chains (`4d591c7`).
- **Editor memory growth per edit:** statement caches copy their text (`ea9a32e`); 200 edits to distinct statements of a 78 KB document grow the heap by 1.2 MB. A script with 1,000 `DECLARE`s built 1,001 catalogs per keystroke and now builds 1 (`aaded7d`).
- **Analyzer gaps:** `UPDATE ... FROM`, `BY NAME` and `CORRESPONDING`, script-defined functions and procedures, `FOR ... IN` records, and `ML.FORECAST` / `ML.GENERATE_TEXT` (`8b6b8a0` to `8022374`); stub functions take their documented result types (`4067b8e`); a garbage collection could free a stub table function during analysis (`afc2919`).
- **Rule limitations:** `BQN004` flags CTAS renames (`f7e7c68`); `AM04` stays under resolution and states the resolved column count (`0a7ad09`).
- **`--fix` in workers:** workers compute the fixes and the parent writes files (`2bd0daa`). Fixing 2,440 files with all rules and unsafe fixes takes 6.85 s with 8 parsers instead of 38.41 s (medians of 9 interleaved rounds on one logical CPU of each of the 8 idle P-cores); `--workers 1` takes 38.19 s, so the single-parser path did not regress. Both runs leave identical files and reports. A `bqlint` run with `resolve = "auto"` and no project no longer fails in workers (`aa2fe31`).
- **Nested `CASE` and `AND`/`OR` formatting:** a 500-deep `CASE` formats in 2.83 s instead of 5.72 s, and a 300-deep `AND`/`OR` in 0.74 s instead of 1.62 s (`a247e6a`, `ba6b6c6`); `bqdump` builds debug strings without parser calls, 0.235 s instead of 0.340 s on a 400-statement file (`f467569`). The typical 400-statement `bqfmt` run did not regress (0.987 of base).
- **Flaky tests:** `cache.db` lost writes when two processes opened a new file at once, because SQLite skips its busy handler during the switch to WAL (`989c8c8`); the shared REST client test had three scheduling races (`c07854c`); the view probe test depended on the date (`3a89803`).
- **Decoder mismatch from fuzzing:** the scanner now treats backspace as whitespace, as GoogleSQL does (`37a10c3`).

### 7.4 Requested by bqui

bqui embeds `bqpls` and the catalog in-process, and its roadmap (`docs/ROADMAP.md` in the bqui repository, 2026-11-28) lists the work below on the bqlang side.

1. **Release for bqui (open):** bqui pins `bqlang v1.2.0`, so none of this branch reaches it. Merge `worktree-feat+linter`, tag a release, and bqui bumps together with its `f8f8ae9`, which follows the rename of the custom methods from `bqls/` to `bqpls/`. The merge condition bqui recorded, that `rescanIfDirtyLocked` compute `triggerMask` with `syntax.ScanWithFlags`, already holds (`internal/analysis/engine_lazy.go`).
2. **Editor memory growth per edit (done):** `ea9a32e` and `aaded7d`; see §7.3.
3. **Completion duplicates the typed prefix (done):** every completion item carries a `textEdit` over the typed word, multi-word keywords included (`bc7d02b`). bqui's smoke harness has not run it yet.
4. **Stale schema after a table changes (done):** `bqpls.refreshTable` and `bqpls.refreshCatalog` (`28da5ad`, `97127e2`; `lsp/PROTOCOL.md` §5.5 and §5.6). Neither waits for the network; open documents are re-analyzed, and semantic tokens and code lenses refreshed, at once.
5. **Lint severity levels (done):** rule sets `@default`, `@all`, `@ast-only`, `@semantic`, `@fixable` and `@safe-fix` work in every selector (`f457366`), so bqui maps its levels onto `[lint] select` in `.bqlang/config.toml`. §7.3 item 9 lists the gaps.
6. **Editor CPU per keystroke (partly done):** each statement keeps its outline in its AST cache entry (`e590e2a`: `DocumentSymbols` allocations per keystroke 762,002 to 255 on 3,000 statements), a catalog update re-analyzes only the statements that could read the table (`349f3d9`: 3,002 to 3 analyses), and documents without Jinja or comments are scanned once per change (`ecc5398`). §7.3 item 5 lists the rest.
7. **Catalog miss handling (done):** with a real clock, a missing table is queried once per 5 s window per store, and any local disk write clears every remembered miss. Past 4,096 distinct missing tables the memo no longer clears mid-pass; new misses go unremembered until older ones expire, with one warning naming the limit (`b4c88e3`).
8. **Date-dependent catalog test (done):** both stores share the test's fixed clock (`3a89803`).
9. **Settled by this branch:** bqui deferred a bound on the parser's WASM memory as needing an upstream go-googlesql change. The growth came from bqlang's own parser options and `6fa11bf` removed it; bqui's `make vm-profile` after the bump would confirm it there. bqui also deferred a statement-cache key that ignores indentation, because it conflicts with lint rules that read indentation; it stays deferred.

### 7.5 Orientation Commands

```bash
git log --oneline master..worktree-feat+linter
go test -race -count=1 ./... && go test -count=1 -tags bqlint_e2e ./e2e/...
GOLANGCI_LINT_CACHE="$(mktemp -d)" golangci-lint run --allow-parallel-runners ./...
```
