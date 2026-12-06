# `bqlint` and `bqpls` Lint Engineering Roadmap

Package `github.com/paulourio/bqlang/linter` unifies static analysis, SQL linting, and automated code repair across the standalone `bqlint` CLI, `bqpls check` (alias `lint`), and the `bqpls serve` LSP 3.17 language server. Every lexical, syntactic, and catalog-resolved rule executes outside the global `go-googlesql` WebAssembly lock over contiguous, pointer-free Go arenas. This document tracks architectural deliverables, milestone exit gates, and implementation status across all 109 lint rules.

---

## 1. Milestone Progress Dashboard

| Milestone | Focus Area | Infrastructure & Tooling | Active Rule Target | Status |
| :--- | :--- | :--- | :--- | :--- |
| **Baseline (`v1.2.0`)** | Initial LSP & CLI scan diagnostics | `internal/syntax`, `catalog.Store` (`cache.db` WAL), `bqpls check\|lint` | `3` (`require_partition_filter`, `missing_partition_filter`, `clustering_filter`) | Completed |
| **M0: Foundation** | Lock-free Flat IR, shared `linter` core, `[lint]` config | `internal/wasm`, `internal/sqlir`, `linter`, `bqconfig`, `internal/lintcli`, `cmd/bqlint` | `3` migrated (`BQP001`–`BQP003`, zero WASM-held rule walks) | Completed |
| **M1: 20/80 Core Pack** | Highest-ROI BigQuery cost, safety, ML, GQL, and SQL hygiene rules | Rule test harness, Jinja/Pipe/GQL/BQML fixture suites, LSP diagnostic parity | `+33` new (`36` cumulative: `19` BQ-native + `2` Meta + `15` SQLFluff) | Completed |
| **M2: Fix, Cache & LSP** | Multi-pass `--fix`, `lint_cache.db`, `--resolve` batch prewarm, CodeActions | `linter/fixer.go`, `fix_safety.go`, `lint_cache.db`, SARIF/GH, VS Code/Kiro/Neovim clients | `36` cumulative (autofix + 1-click IDE actions wired end to end) | Completed (M2.1–M2.3; A/B in §7.2) |
| **M3: Full Parity & Idioms** | Complete SQLFluff BigQuery parity, GoogleSQL idioms (`BQI*`), deep BQ checks | Monotone hybrid ladder tests, chained-call parenthesizer, generated rule docs | `+68` new (`104` cumulative: `31` SQLFluff + `37` BQ-native/idiom/meta) | Completed (all 68 rules; exit gate passed) |
| **M4: Naming & Scale-Out** | Opt-in ISO 11179/Kimball naming (`BQN*`), parser pool, migration CLI | `--add-noqa`, `migrate-sqlfluff`, `.pre-commit-hooks.yaml`, `internal/workerpool` | `+4` new (`108` at M4; `109` total with post-M4 `BQC015`: `46` SQLFluff + `63` BQ-native/meta) | Completed (parser pool as worker processes, §3 M4) |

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
        CFG["bqconfig (.bqlang/config.toml: [format], [lint], [cost], [labels])"]
        CAT["catalog (Store, TableMeta, ScriptOverlay, cache.db WAL)"]
        IR["internal/sqlir (FlatAST, FlatResolved, ExprHashes, ScanOrigins)"]
    end

    subgraph L2["Layer 2: Public Linter Engine"]
        LINT["linter (Registry, RuleSet [4]uint64, 109 Rules, Fixer, lint_cache.db)"]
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
6. **Backward Compatibility & Canonical Cutover:** `bqpls check|lint` retains `--resolve=true` by default, emits canonical diagnostic codes (`BQP001`–`BQP003`), and accepts legacy slugs (`require_partition_filter`, `missing_partition_filter`, `clustering_filter`) in `.bqlang/config.toml`, CLI selectors, and `noqa` directives. Legacy `.bqfmt.toml` files are migrated via `bqfmt config migrate`.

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
- [x] `BQC004` (`unshielded-rollback-in-exception`): `ROLLBACK TRANSACTION` inside `EXCEPTION WHEN ERROR THEN` that no script variable guards. Diagnostic only since `v1.4.0`, when the rule was checked against BigQuery.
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
- [x] `go generate ./linter/...` emits Markdown documentation (`docs/rules/`) and the `[lint]` JSON Schema for `.bqlang/config.toml` (`docs/schemas/bqlang-lint.schema.json`) from one canonical registry, gated by `TestGeneratedRuleArtifactsCurrent`.

---

### Milestone M4: Enterprise Naming Governance, WASM Isolate Pool & Migration Tooling (`108` at M4; `109` Total with `BQC015`)
**Goal:** Ship configurable ISO 11179 / Kimball / Data Vault 2.0 naming governance, legacy codebase onboarding helpers, and linear multi-core cold-parse scaling.

#### Work Items
- [x] **Opt-In Architectural Naming Pack (`4` Rules, Off by Default):**
  - [x] `BQN001` (`dataset-naming-layer`): `<domain>_<subdomain>_(01_lnd|02_str|03_int|03_uni|04_anl|05_fea|05_feat|06_trn|07_inf|08_met)`.
  - [x] `BQN002` (`table-naming-suffix`): approved Kimball/DV2/ML suffixes (`_fact`, `_dim`, `_jnl`, `_feat`, `_pred`, `_met`, `_vw`, `_mvw`, etc.) on persistent DDL targets.
  - [x] `BQN003` (`column-iso11179-class-word`): ISO 11179 class-word suffixes (`_id`, `_bk`, `_nm`, `_cd`, `_ind`, `_dt`, `_ts`, `_amt`, `_qty`, `_val`, `_p`, `_rt`, etc.) with configurable `exempt_columns`.
  - [x] `BQN004` (`class-word-type-mismatch`): column suffix vs BigQuery type consistency (`created_dt TIMESTAMP`, `item_qty FLOAT64`).
- [x] **Onboarding & Ecosystem Tooling:**
  - [x] `bqlint --add-noqa [path ...]` to baseline existing repositories cleanly.
  - [x] `bqlint migrate-sqlfluff <path-to-.sqlfluff>` emitting a translated `[lint]` block for `.bqlang/config.toml`.
  - [x] `.pre-commit-hooks.yaml` defining `bqfmt` and `bqlint` hooks.
- [x] **Parser pool (worker processes, not in-process isolates):**
  - [x] `internal/workerpool` re-executes the running binary as worker processes, each with its own `go-googlesql` parser, and counts the command's own parser as a slot it prefers while idle. Workers start only when a request finds no slot idle, so a single file, standard input and a fully cached run start none.
  - [x] `bqfmt -workers N` and `bqlint --workers N` (also `bqpls check`) set the parser count; `0`, the default, picks one per available CPU up to 8. The linter keeps `--resolve` and `--add-noqa` in one process, and `--fix` runs `linter.Fix` in workers while the parent writes files; its workers rebuild the session from the parent's arguments and resolve configuration from disk.
  - [x] Decision: the planned `Isolate` / `Pool` inside `go-googlesql` would have needed instance-aware bindings, and those are generated upstream (`goccy/googlesql-wasm`) around one process-global module. Worker processes needed no upstream change. In-process isolates stay an option if the editor ever needs parallel parsing.

#### M4 Exit Gate
- [x] All 108 M4 rules (`46` SQLFluff + `62` BigQuery-native/meta; `109` total with post-M4 `BQC015`, `63` BigQuery-native/meta) implemented, documented, and passing `go test -race ./...` and `golangci-lint`.
- [x] Quiescence-gated multi-core cold-parse benchmarks verify throughput scaling. Over 2,440 unique files on one logical CPU per physical P-core, with 8 parsers instead of 1, a cold `bqlint` run takes 0.463 s instead of 2.014 s and `bqfmt -l` 1.90 s instead of 16.72 s (medians of 3 rounds). The planned `< 24 MiB` per isolate does not apply to processes: a parser instance alone reserves 43.5 MiB. A measured worker holds 34 MiB PSS for `bqlint` and 62 MiB for `bqfmt`.

---

## 4. `.bqlang/config.toml` `[lint]` Reference Schema

The configuration file is `.bqlang/config.toml` (migrated from legacy `.bqfmt.toml` via `bqfmt config migrate`). The generated JSON Schema for the `[lint]` section is [`docs/schemas/bqlang-lint.schema.json`](schemas/bqlang-lint.schema.json).

```toml
[format]
soft_max_cols = 120
keyword_style = "UPPER_CASE"
builtin_function_name_style = "UPPER_CASE"
type_style = "UPPER_CASE"
string_style = "PREFER_SINGLE_QUOTE"

[[format.styles]]
name = "dbt"
include = "models/**/*.sql"
[format.styles.options]
indentation = 4

[cost]
warn_above = "1 TB"
severity = "warning"
price_per_tib = 6.25

[lint]
enabled = true
resolve = false                      # CLI bqlint default: false | true | "auto"
select = ["DEFAULT"]                 # "DEFAULT", "ALL", "@rule-set", domain ("BQP", "BQC", "CV"), code, or slug
extend_select = ["BQI"]
ignore = []
extend_ignore = []
fixable = ["ALL"]
unfixable = ["ST03"]
unsafe_fixes = false
format_after_fix = "auto"            # "auto" | true | false
max_fix_iterations = 32
respect_gitignore = true
exclude = ["target/**", "dbt_packages/**"]
extend_exclude = []
cache = true
cache_dir = ""                       # empty uses <userCacheDir>/bqlint
cache_max_mb = 256
fail_on = "warning"                  # "error" | "warning" | "info" | "hint"
preview = false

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

All 109 registry rules are implemented; 68 are in the default selection. `BQC015`, added after M4, is the 109th.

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

Allocation counts and bytes per operation do not depend on host load, so `-benchmem` comparisons run on any host. A wall-clock claim needs one idle physical performance core, not an idle host. Measure each logical CPU's load first (a `/proc/stat` delta over at least 2 s, plus `/proc/pressure/cpu`), find the CPUs that share a physical core with `lscpu -e`, and pick a performance core whose logical CPUs are all under about 10% busy. Load elsewhere on the host does not block the run. Run baseline and head on that same CPU, check during the run that the process's `Cpus_allowed_list` in `/proc/<pid>/status` still names it, and record the CPU and the busy cores with the results. When no idle performance core is left, report the top consumers instead of measuring:

```bash
CPU="${CPU:?set CPU to an idle performance core}"
taskset -c "$CPU" go test -run='^$' -bench='BenchmarkASTExtract' -benchmem -count=10 ./internal/sqlir/
taskset -c "$CPU" go test -run='^$' -bench='BenchmarkLinterEndToEnd|BenchmarkLinterFix|BenchmarkLinterJinjaScaling' -benchmem -count=10 ./linter/
bin="$(mktemp -d)/bqlint"
go build -o "$bin" ./cmd/bqlint
go run ./internal/benchdata/clibench -bin "$bin" -gen 300 -trials 10 -cpus "$CPU"
go run ./internal/benchdata/clibench -bin "$bin" -seed e2e/testdata/bqlint_corpus -copies 40 -trials 10 -cpus "$CPU"
```

The package `internal/benchdata` generates the shared input matrix: a one-line query, a typical dbt model, a 50-statement script, a 150-deep call pyramid, a 500-column select, and a 200-branch Jinja template. The `clibench` driver backdates files and waits past the lint cache's 2-second racy-clean window; without that wait, every warm run correctly re-hashes freshly written files.

---

## 7. Status at 2026-11-28 and Next Steps

### 7.1 Delivered

Milestones M2, M3 and M4 are complete; M4's parser pool shipped as worker processes rather than in-process isolates. The work shipped in `v1.3.0`.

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

**Editor keystroke timings, 2026-11-29.** Each commit was compared with its parent on `BenchmarkEditorLargeDocument` and on the 3,000-statement case of `BenchmarkEditorKeystrokeSequence`, run 5 times per round. The six builds took turns within each round, pinned to CPU 2; CPU 3, its SMT sibling, stayed idle. Seven rounds completed between 06:17 and 06:33. In rounds 1, 3, 4 and 5 every P-core stayed under 20% busy. In rounds 2, 6 and 7 another session's `go vet` and `goblin.test` kept the P-cores 10–46% busy, with `/proc/pressure/cpu` `some avg10` at most 0.9. Round 8 was stopped when Lean proofs and C++ compiles from other sessions saturated every P-core (`some avg10` 22). The table reports the four quiet rounds; the seven-round medians agree with them within about 1%.

| Commit | `KeystrokeSequence/stmts=3000` | `LargeDocument/stmts=3000/insert=x` |
| :--- | ---: | ---: |
| `e590e2a`, outline kept per statement | 2.563 s → 2.513 s, no significant change (p=0.34) | no change (p=0.69) |
| `349f3d9`, re-analysis limited to affected statements | 2.513 s → 2.374 s, −5.5% (p=0.11; −5.1% at p=0.038 over 7 rounds) | no change (p=0.69) |
| `2d4f042`, missed tables read from a log | 2.371 s → 0.771 s, −67.5% (p=0.029) | 29.69 ms → 30.75 ms, +3.6% (p=0.029); +3.1% with a space inserted |
| `e9f80a5`, cost summary computed once | no change (p=0.34) | no change (p=1.0) |

Two results need context. The sequence's catalog update re-analyzes every statement that missed a table, which `perfDocument` arranges on purpose. Before `2d4f042`, that re-analysis took 2.4 s of the 2.5 s sequence, which hides the outline work that `e590e2a` removed. The same miss dependency limits what `349f3d9` can save on this fixture. The `2d4f042` slowdown on the plain keystroke is not explained: its allocations and bytes per op are unchanged, and with `GOGC=off` it retires the same instructions per keystroke as its parent (380.9–381.0 million against 379.2–381.1 million, counted over all threads). The only difference found is 0.29 MB more live heap out of 89.4 MB. An index that removes 3,000 of the log's small objects cut that by 0.07 MB with no measurable change in instructions, so it was not committed. The afternoon rerun below confirms the slowdown and traces it to those objects.

**Rule allocation cuts, the profiling pass and the `2d4f042` rerun, 2026-11-29 15:14–15:45.** Ten rounds pinned to CPU 2 ran every build in turn, in alternating order; CPU 3, its SMT sibling, stayed under 10% busy. Other sessions loaded the P-cores in bursts. A round counts as quiet when at most 2 of its 5-second samples had another P-core above 30% busy and `/proc/pressure/cpu` `some avg10` stayed under 2: rounds 1, 7, 8 and 9. The others reached 97% on another P-core and a `some avg10` of 10.4. The figures below cover all ten rounds; the quiet rounds agree in direction. The editor benchmarks ran from the test files of `6ae5684` on every build, so both sides of a pair ran the same benchmark code.

The rule cuts `9223dab`, `25eb277` and `20f743a` were measured together against `4d591c7`. In `BenchmarkPerRule` they cut allocations of 20 cases by 1% or more, up to 29% for `BQI005/deep150` (3,601 to 2,552). The timed set held the 14 rules with such a case and the unchanged controls `_noop` and `AL01`, each on the small, typical and deep150 inputs. None of those 48 cases changed significantly, and the controls stayed within 1%. With all rules on, the cuts change `LinterEndToEnd/all` as follows; no case got slower.

| Input | Allocations per call | Time |
| :--- | ---: | ---: |
| small | 199 → 187 | no significant change |
| typical | 1,044 → 804 | no significant change |
| script50 | 48,500 → 36,500 | no significant change |
| deep150 | 6,157 → 3,975 | 1.883 → 1.801 ms, −4.4% (p=0.011) |
| wide500 | 32,400 → 21,900 | no significant change |
| jinja200 | 179,600 → 97,400 | 16.86 → 15.53 ms, −7.9% (p<0.001) |

The profiling-pass commits were each measured against their parent, and every row below has p≤0.002 over 10 samples. `161800e`, a `bqlint` change, moved none of these benchmarks.

| Commit | Benchmark | Before | After | Change |
| :--- | :--- | ---: | ---: | ---: |
| `2c9e1d2`, disk misses | `EditorKeystrokeSequence/stmts=3000` | 940 ms | 858 ms | −8.8% |
| `d9edb0e`, table suggestions | `EditorKeystrokeSequence/stmts=3000` | 876 ms | 484 ms | −44.8% |
| `d9edb0e` | `EditorRequests/complete/stmts=3000` | 6.26 ms | 5.94 ms | −5.2% |
| `a31e7da`, nearby re-analysis | `EditorKeystrokeSequence/stmts=3000` | 484 ms | 85.2 ms | −82.4% |
| `dbb834e`, statements split once | `InlineCompleteLargeDocument/stmts=3000/cursor=partition_filter` | 1,272 µs | 101 µs | −92.1% |
| `54de009`, statement kinds | `EditorRequests/statements/stmts=3000` | 13.08 ms | 555 µs | −95.8% |
| `6ae5684`, completion spans | `EditorRequests/complete/stmts=3000` | 5.69 ms | 798 µs | −86.0% |
| `6ae5684` | `EditorRequests/signature_help/stmts=3000` | 4.37 ms | 875 ns | −99.98% |

From `df5308a` to `6ae5684`, the 3,000-statement keystroke sequence fell from 876 ms to 84.1 ms (−90.4%) and the 100-statement one from 9.09 ms to 5.91 ms (−35%). Hover, semantic tokens and document symbols did not change. One row moved with no code change behind it: `semantic_tokens/stmts=3000` ran 17% slower at `6ae5684` than at its parent, with equal bytes and allocations. Run alone, 6 rounds of 2, the two builds took 234.2 µs and 237.6 µs (p=0.59). In the full run it follows the completion benchmarks in the same process, and `6ae5684` changes what those leave on the heap.

The rerun of `1bb31a9` against `2d4f042` confirms the plain-keystroke slowdown: `LargeDocument/stmts=3000` is 3.2% slower with `x` inserted (31.62 → 32.64 ms) and 4.1% with a space (31.79 → 33.09 ms), p<0.001 over 30 samples; the quiet rounds give 3.6% and 4.9%. Three findings point at garbage collection. With `GOGC=off` the head is not slower (−9.7% ± 11%, 12 samples). The final forced collection marks the same 89 MB heap in 2.9 ms instead of 2.5 ms, in 3 of 3 runs. A heap profile shows why: `catalogState.recordMiss` keeps about 3,170 more live objects, one `[]string` per missed name in the log's lower-case index, and `TableRef.FullName` about 430 more. That is about 35% more live objects for 0.3% more bytes. Most of the heap is WASM memory, which holds no pointers, so marking cost follows the object count, and a keystroke allocates enough for about one collection. The earlier instruction counts ran with `GOGC=off`, which hides this cost. The index now stores positions (`missLog` in `catalog/googlesql_bridge.go`), which removes about 2,830 of the sampled live objects at `4027a8d`, 11.7% of the total. At `4027a8d` a keystroke allocates 34 MiB instead of 90 MB, so a collection now comes about every third keystroke, which lowers what the fix can save. Two A/Bs against `4027a8d` ran while other sessions kept a P-core at 100% in every round and did not separate the builds; the evening run below measures it.

**Suggestion checks after catalog updates, 2026-11-29 evening.** A profile of `BenchmarkEditorKeystrokeSequence/stmts=3000` put 28.7% of its CPU in the edit distance of "did you mean" suggestions, nearly all of it under `catalog.SuggestionMayChange`. A counter showed the cause: each pass tested every catalog change since a cached statement's analysis against its suggestion targets again, so the tests per operation grew with the number of operations, 476 at 5 operations and 7,601 at 80 on the 100-statement document. The cached result now records the newest generation at which it was found valid (`cachedResolved.validGen`), and the sequence reports `suggestchecks/op`: 2,900 at 3,000 statements, whatever the number of operations (`TestSuggestionChecksStayFlatAcrossUpdates`). After that fix the distance took about 2% of the sequence. It still serves `SuggestTableName`, which compares a missed name with every cached table. The distance now uses Myers' bit-vector algorithm for targets of up to 64 bytes and stops copying candidates to the heap; `TestSuggestDistanceMatchesReference` compares it with `levenshtein` on 20,000 random pairs, and four mutations of the new code each fail a test. These figures do not depend on load:

| Benchmark | Before | After |
| :--- | ---: | ---: |
| `SuggestTableName/tables=10000`, allocations | 20,004 (963 KB) | 2 (96 B) |
| `SuggestionMayChange`, allocations | 6 (2.8 KB) | 0 |
| `EditorKeystrokeSequence/stmts=3000`, 20 operations, bytes per operation | 205 MB | 56.7 MB |
| `EditorKeystrokeSequence/stmts=3000`, 20 operations, allocations per operation | 417,466 | 301,454 |

**Timings of the three fixes, 2026-11-29 17:33–17:55.** A gated runner started each round only when CPU 2 and its SMT sibling CPU 3 were under 10% busy, `/proc/pressure/cpu` `some avg10` was under 2 and at most 2 other P-cores were over 30% busy, and pinned every benchmark to CPU 2. Of 30 rounds, 26 stayed quiet throughout: CPU 3 at most 7% busy, `some avg10` at most 0.39, and at most one other P-core over 30%. Rounds 1, 2, 8 and 15 caught bursts from other sessions, up to 12 busy P-cores and a `some avg10` of 28.8. The figures are medians over the quiet rounds; all 30 rounds give changes within 0.5 points of them, though the −0.6% of the miss-log index on an inserted space is not significant over all 30 (p=0.085). The builds took turns in alternating order, and `KeystrokeSequence` ran a fixed 20 operations per sample, because before the recheck fix its cost per operation grows with the number of operations.

| Change | Benchmark | Before | After | Change |
| :--- | :--- | ---: | ---: | ---: |
| Miss-log index (`b3bb28a`) | `EditorLargeDocument/stmts=3000/insert=x` | 30.43 ms | 30.41 ms | no change (p=0.23) |
| Miss-log index | `EditorLargeDocument/stmts=3000/insert=space` | 31.20 ms | 31.01 ms | −0.6% (p=0.025) |
| Recheck fix (`ee84eb3`) | `EditorKeystrokeSequence/stmts=3000` | 104.7 ms | 56.4 ms | −46.2% |
| Bit-vector distance (`6f40537`) | `EditorKeystrokeSequence/stmts=3000` | 56.4 ms | 53.9 ms | −4.4% (p<0.001) |
| Bit-vector distance | `SuggestDistance/near` | 2,314 ns | 101 ns | −95.6% |
| Bit-vector distance | `SuggestDistance/prefix` | 2,286 ns | 95 ns | −95.8% |
| Bit-vector distance | `SuggestDistance/unrelated` | 327 ns | 19.5 ns | −94.0% |
| Bit-vector distance | `SuggestTableName/tables=1000` | 567 µs | 127 µs | −77.7% |
| Bit-vector distance | `SuggestTableName/tables=10000` | 4.11 ms | 1.43 ms | −65.1% |
| Bit-vector distance | `SuggestionMayChange` | 3,081 ns | 295 ns | −90.4% |

The recheck fix's samples do not overlap: the slowest of its 52 is 58.9 ms and the fastest before it 101.7 ms. Its gain grows with the length of a session, since the work it removes grew with each update. The miss-log index removes live objects that made `2d4f042` 3.2–4.1% slower, but at `4027a8d` a keystroke allocates 34 MiB instead of 90 MB, so a collection comes about every third keystroke, and the index no longer changes the keystroke's time measurably. The function `SuggestTableName` falls less than the distance alone because it still walks every cached table and builds three candidate names for each.

**Branch rules once per shared statement, 2026-11-29 19:04–19:07.** The function `syntax.ResolveBranches` checks compatible secondary branches together in one projection, so they share one parsed statement, but `runBranchRules` linted that statement once per branch and kept only the findings inside each branch body: 200 runs of every rule for `benchdata.JinjaHeavy(200)`, which was 69.5% of its CPU. A statement is now linted once per projection (`branchRuns` in `linter/branches.go`), and each branch, in order, gets the findings inside its body. The test `TestBranchRunSharingMatchesPerBranchRuns` compares the output with per-branch runs on fixed and 150 random templates, which hold more than 50 findings in branches that share a projection; it fails when a branch gets no findings from the shared run, or when statements of one projection collapse into one. The A/B ran 15 rounds pinned to CPU 2, with the gate loosened to the limits of the benchmarking rules: SMT sibling under 25% busy, `some avg10` under 5 and at most 3 other P-cores over 30% busy. All 15 rounds stayed quiet, with CPU 3 at most 1% busy and `some avg10` at most 0.01.

| Benchmark | Before | After | Change |
| :--- | ---: | ---: | ---: |
| `LinterEndToEnd/all/jinja200` | 14.41 ms | 3.89 ms | −73.0% |
| `LinterEndToEnd/all/jinja200`, allocations | 97,385 | 7,436 | −92.4% |
| `LinterJinjaScaling/n25` | 775 µs | 651 µs | −16.0% |
| `LinterJinjaScaling/n100` | 3.10 ms | 1.92 ms | −37.9% |
| `LinterJinjaScaling/n400` | 23.20 ms | 7.29 ms | −68.6% |
| `LinterEndToEnd/all/typical`, no branches | 567.4 µs | 567.1 µs | no change (p=0.44) |
| `EditorLargeDocument/jinja/stmts=300/insert=x` | 4.312 ms | 4.315 ms | no change (p=0.43) |

From 25 to 400 blocks, lint time grew 30 times for 16 times the blocks and now grows 11 times. The editor fixture gains nothing because none of its statements is shared by several secondary branches.

**Engine claims checked against BigQuery, 2026-11-29 evening.** The throwaway scripts behind earlier rule corrections are now `TestBigQueryVerify` (`e2e/bqverify_*_test.go`, build tag `bigquery_verify`), which talks to the REST API with the module's own `golang.org/x/oauth2` dependency. One run in `ff-homelab` passed every check, billed 996 MB of its 20 GB budget and deleted its scratch dataset. It covers 56 literal checks; the table checks of `BQP001`, `BQP002`, `BQP006`, `BQC003`, `BQC005`, `BQP020`, `BQP017`, `BQM005`, `BQP007` and `BQC004`, with pruning judged by the bytes real jobs read; the partitions that inline-completion filters read; `ML.PREDICT` output against bqlang's analyzer for five trained models; and the claims below. The new claims ran on four clustered tables of 2,000,000 generated rows each, about 1 GB, reading two narrow columns per query.

| Claim | Measured | Outcome |
| :--- | :--- | :--- |
| `BQP003`: a filter on the leading cluster column skips blocks | 5.7% of the bytes read | confirmed |
| `BQP003`: a filter on a later cluster column alone reads every block | 100% behind a leading column with 100,000 values; 94.6% behind one with 10 | page corrected: "few blocks or none" |
| `BQP017`: a leading `BOOL` prunes at most half the table | 52.6% read | confirmed |
| `BQP017`: a leading `BOOL` weakens pruning on the next column | 12.8% read behind the `BOOL`, 5.7% with the column leading | confirmed |
| `BQP013`: `APPROX_COUNT_DISTINCT` is within about 1% | 0.35%, 0.51% and 1.09% off at 100,000, 1,000,000 and 5,000,000 distinct values | confirmed |
| `BQP008`, `BQM003`: a CTE referenced twice may run twice | `RAND()` in a CTE differs between two references | confirmed |
| `BQP008`: running twice doubles on-demand bytes | 16 MB billed with one reference and with two | page corrected: bytes billed once per query |

The `ML.PREDICT` check found a bug: a model named in backticks with its dataset, as in ``MODEL `proj.ds.churn` ``, reached the catalog as one dotted identifier, so the store looked up the wrong model and the output stayed approximated. The function `TableRefFromPath` now splits such names, as its comment already said, which also fixes the CLI's model prewarm. `BQM002`'s per-call billing stays unchecked; it needs a Vertex AI connection (`docs/TODO.md`).

**Rescan work per keystroke, 2026-11-29 evening.** Counted with `perf stat -e cpu_core/instructions/u` on a pinned P-core, as the slope between 20 and 120 iterations, the projection of a 280 KB file of the repository's SQL took 15.4 million instructions, more than half the scan's 24.9 million, though a file without Jinja only needs its comments blanked. The function `projectWithoutJinja` now returns that result when no token is Jinja, with the single one-to-one segment the projector builds for such text, and the source string itself when there is no comment either; `TestProjectWithoutJinjaMatchesProjector` and `FuzzProjectWithoutJinja` compare it with the projector, offset map included. It runs 2.24 million instructions on that file and 1.39 million on the benchmark document. The scan reserved one token per four bytes, which fits real SQL at 0.19 tokens per byte but not the benchmark document at 0.41, whose token slice grew four times to 11.2 MB; a rescan now reserves the last scan's count and allocates 3.3 MB once. The A/B ran 22 rounds pinned to CPU 2 under the loosened gate, 15 of them quiet; all 22 give the same changes within 1.9 points.

| Benchmark | Before | After | Change |
| :--- | ---: | ---: | ---: |
| `EditorLargeDocument/stmts=3000/insert=x` | 30.26 ms | 27.76 ms | −8.3% |
| `EditorLargeDocument/stmts=3000/insert=space` | 31.10 ms | 28.74 ms | −7.6% |
| `EditorLargeDocument/jinja/stmts=300/insert=x` | 4.56 ms | 4.30 ms | −5.8% (p=0.004) |
| `EditorKeystrokeSequence/stmts=3000`, 20 operations | 55.8 ms | 53.9 ms | −3.4% (p=0.002) |

Bytes per keystroke fell 22.8% on the plain document, 15.2% on the Jinja one, which gains only the sized token slice, and 14.5% on the sequence; the other rows have p<0.001.

**Incremental rescan, 2026-11-29 21:37–22:31.** The function `syntax.RescanEdit` (`04e75a3`) rescans tokens only near an edit; `perf` counted 368.9 instead of 398.2 million instructions per keystroke on `EditorLargeDocument/stmts=3000`. The A/B against `cf01e07`, its parent, ran 30 rounds pinned to CPU 2 under the loosened gate, while other sessions' builds and this session's own work loaded the host; 13 rounds stayed quiet, and the runner waited 2,670 s for them. Over the quiet rounds a keystroke took 26.84 instead of 28.16 ms (−4.7%) with `x` inserted and 27.68 instead of 29.25 ms (−5.4%) with a space, p<0.001 over 26 samples; all 30 rounds give −6.1% and −4.7%. The Jinja keystroke (−3.0%, p=0.06) and the keystroke sequence (−1.4%, p=0.07) show no significant change; in the sequence, the catalog update and the requests after the edit outweigh the scan.

**Formatter range cache and keyword folding, 2026-11-29 22:50–22:58.** The formatter caches each node's byte range for a run (`5f062be`), and the statement splitter, semantic tokens and `BQG004` fold keywords without allocating (`5abf5b3`). One A/B of `8e28ea4` against `5abf5b3` measured both, since the editor benchmarks do not format and the formatter does not split: 19 rounds pinned to CPU 2 under the loosened gate, 15 of them quiet. Over the quiet rounds:

| Benchmark | Before | After | Change |
| :--- | ---: | ---: | ---: |
| `FormatSmallQuery` | 247.3 µs | 229.3 µs | −7.3% (p=0.003) |
| `FormatComplexQuery` | 1.597 ms | 1.478 ms | −7.5% (p=0.015) |
| `FormatLargeScript` | 29.92 ms | 27.56 ms | −7.9% (p=0.010) |
| `EditorLargeDocument/stmts=3000/insert=x` | 26.21 ms | 25.67 ms | −2.1% (p=0.005) |
| `EditorLargeDocument/stmts=3000/insert=space` | 27.27 ms | 26.89 ms | −1.4% (p=0.025) |
| `EditorKeystrokeSequence/stmts=3000` | 52.25 ms | 50.65 ms | −3.1% (p=0.019) |

Allocations fell 10% to 11% for formatting and 16% per keystroke. All 19 rounds give the same direction; the space keystroke (p=0.067) and the sequence (p=0.056) fall just short of significance there. The formatter's time fell less than its instruction count, which fell 10% to 11%.

**Semantic-token sort and line walk, 2026-11-29 23:22 to 2026-11-30 00:01.** Semantic tokens sort their candidates with `slices.SortFunc` instead of `sort.Slice` (`1258cd9`) and split at line breaks with `LineIndex.PositionFrom` (`25b6dfa`); `perf` counted 322.1 instead of 359.9 million instructions per keystroke on `EditorLargeDocument/stmts=3000`. The A/B against `3e23968` ran 23 rounds pinned to CPU 2 under the loosened gate while seven agents built and tested in other worktrees; 15 rounds stayed quiet. Over them a keystroke took 24.62 instead of 25.56 ms (−3.7%, p=0.005) with `x` inserted and 25.81 instead of 27.31 ms (−5.5%, p=0.001) with a space, and the keystroke sequence 46.85 instead of 51.33 ms (−8.7%, p<0.001); all 23 rounds give −5.2%, −5.8% and −11.9%. Allocations did not change.

**`bqlint --resolve` in workers, 2026-11-30.** A worker now takes a whole `--resolve` file, since analysis needs the parser instance that parsed each statement and the script's temp tables and variables (`22af9df`). It opens its own catalog store from the same `schema_dirs` and disk cache, and runs the serial path's steps in order, while the parent keeps the walk, the lint cache, file writes and output. Files whose store has the BigQuery API enabled stay in the parent. Tests compare `--workers 1` with `--workers 4` on the corpus in seven formats, on `--fix` and `--diff`, and on a 76-file workspace with two configurations; all require identical output, and six deliberate mutations each fail them. Counted with `perf record` grouped by process on P-cores 0–15, with the API off and `--no-cache`, a run over 880 corpus files with `--workers 8` moved from 18.4 billion user instructions, all in the parent, to about 3.0 billion in the busiest process and 20.4–20.9 billion in all (+11–13%, from worker start-up and statement caches that no longer share duplicate statements). On 800 distinct scripts the busiest process ran 2.3–2.6 billion of 17.3–18.0 billion, against 17.3 billion before. On a workspace of the corpus copied 15 times (915 files) with its schemas, `--workers 8 --resolve=true --no-cache` pinned to one logical CPU on each of the 8 P-cores took 0.364 instead of 1.441 seconds (−74.8%), medians of 30 runs per side in interleaved rounds kept only when the SMT siblings outside the set stayed under 25% busy; both versions print identical JSON.

**Formatter tree cache, 2026-11-30.** A profile showed that every `Parent` and `Child` call made a second call into the module to resolve the returned node's C++ type, together about 38% of format CPU. One walk per `Format`, during the location tracker's existing walk, now records each node's range, kind, parent and children in `treeCache` (`ae9732f`, replacing `nodeSpans`), with blocks sized by the tree so far (`db4898b`); each node's parentheses and precedence decision is kept (`a9609ee`), and a function call's nine modifiers are read once per use (`72ef67f`). Reusing a stored wrapper is safe in go-googlesql v0.4.0: its node factories build wrappers without finalizers, and each wrapper's keep-alive chain reaches the `ParserOutput`, so the cache keeps the tree alive for its own lifetime. On `BenchmarkFormatLargeScript`'s input, with 4,762 nodes, the crossings fell from 63,320 to 34,590 per run, the type resolutions among them from 15,905 to 6,881, and `Parent` calls to none. Counted with `perf` on a pinned P-core, instructions per run fell from 2.97 to 2.25 million on `FormatSmallQuery` (−24%), 19.7 to 14.6 million on `FormatComplexQuery` (−26%) and 392 to 293 million on `FormatLargeScript` (−25%), and allocations by 36% to 40%. A corpus test checks the cached parent, children, kind, range, precedence and parentheses of 61,016 nodes from 1,186 fixtures against the uncached answers, and twelve deliberate mutations each fail a test. Timed on a pinned idle P-core against `1e35f9a`, a run takes 21.6% less time on `FormatSmallQuery`, 24.5% less on `FormatComplexQuery` and 24.6% less on `FormatLargeScript` (26.7 to 20.1 ms).

**`ML.PREDICT` on PCA models, 2026-11-30.** The verification test trained PCA models on literal rows and compared bqlang's columns with BigQuery's dry-run schema (`938a067`), billing 0 bytes. BigQuery returns `principal_component_<i>` as FLOAT64, where the reference page says INT64, and drops the input columns the model reads unless `keep_original_columns` is TRUE; `models.get` gives no label columns, lists the read columns as `featureColumns`, and the component count is the number of `principalComponentInfos` of the last training result. The catalog now types those outputs (`4ca5e75`), from `models.get` or from a script's `num_principal_components`; a script model with a TRANSFORM clause or `pca_explained_variance_ratio` keeps the approximation, since its statement does not fix the component count or the read columns. The live subtest passes for 9 PCA cases and pins BigQuery's rejection of `keep_original_columns` on other models and of ARIMA in `ML.PREDICT`; 17 deliberate mutations each fail a test.

**Semantic tokens spliced around an edit, 2026-11-30.** Every analysis pass rebuilt the whole document's semantic tokens. The build now splits its result where no candidate crosses an offset, picks a window around the edit that no candidate of the old or new text crosses and outside which both texts have the same candidates, resolves only that window, and copies the rest of the last result, shifted (`ec72162`, `internal/analysis/semantic_tokens_splice.go`). It still collects every statement's and branch's candidates and compares them, one chunk per statement, with the last build's, so a change of declared variables, offset map, Jinja branches, parse errors or last-known-good tokens widens the window by itself; a change of Jinja macro names falls back to a full build. A splice cannot reproduce a tie order that depends on the whole sorted array, and the unstable sort had colored one range differently at different places of a large document, so ties now keep their collection order (`7ed55b8`), and candidates are sorted only per priority group when out of order. A test compares the spliced snapshot with a full build on 6,000 passes of random edits through documents with comments, strings, Jinja blocks, declared variables, syntax errors, CR and CRLF line breaks and characters outside the BMP; 25 of 27 deliberate mutations fail a test, and the two that pass do not change behavior. Counted with `perf` against `60fc834`, a keystroke runs 246.8 instead of 319.5 million instructions on `EditorLargeDocument/stmts=3000/insert=x` (−22.8%), the keystroke sequence 447.8 instead of 587.1 million (−23.7%), and the Jinja keystroke 47.6 instead of 55.6 million (−14.5%), with 12% to 24% fewer bytes per keystroke. Timed on a pinned idle P-core against `d28c7d8`, a keystroke takes 21.8 instead of 26.5 ms (−17.8%), the sequence 42.9 instead of 51.9 ms (−17.5%) and the Jinja keystroke 3.95 instead of 4.46 ms (−11.4%).

**Scanner per-token work, 2026-11-30.** Most of the scanner's cost per token was not byte loops: every SQL token tested three comment prefixes, three Jinja prefixes and the string prefix before reaching its own case, every symbol made up to three map lookups (string hashing was about 16% of a scan), and the whitespace loop called its predicate through a function value. The scanner now switches on the first byte and reads one 256-entry class table (`2c83b87`); the trigger mask skips whitespace and matches identifiers of up to eight bytes as one packed integer, and the `noqa`/`bqlint:` marker search finds candidates eight bytes at a time in a `uint64`, as does `ContainsFoldASCII`, which `BQG004` runs over the whole text (`287456f`); scanner semantic tokens take their type from a table indexed by kind (`c287b9c`); and keywords and the statement splitter's words are looked up in `foldkey.UpperSet`, which narrows by length and first letter and compares packed words without hashing (`914c6b3`). Word-at-a-time search was kept only where it beat a byte loop with the same filter: 4.84 against 5.18 million instructions for the marker search on a 280 KB file, and 1.58 against 3.38 million for `ContainsFoldASCII`. It was dropped for identifiers and whitespace runs, which average 6.6 and 2.8 bytes, and for line comments, which `strings.IndexByte` already searches. Counted with `perf` on a 280 KB file of the repository's SQL, a full scan runs 13.9 instead of 25.4 million instructions (−45%), `ComputeTriggerMask` 4.84 instead of 6.60 million, `SplitStatements` 5.54 instead of 7.49 million and `extractScannerTokens` 7.46 instead of 12.3 million. On top of the semantic-token splice, which already classifies only the tokens of its window, a keystroke on `EditorLargeDocument/stmts=3000/insert=x` runs 243.2 instead of 248.0 million instructions (−1.9%) and the Jinja keystroke 43.3 instead of 46.2 million (−6.3%). One input regresses: `ContainsFoldASCII` runs 9% more instructions on text in which every other offset starts with the needle's first two letters. The old scanner is kept as a test reference (`internal/syntax/scanner_ref_test.go`) that the corpus, 30,000 random texts and a fuzz target compare against, with the trigger mask, and 35 deliberate mutations each fail a test. Timed on a pinned idle P-core against `e6a0682`, the Jinja keystroke takes 3.66 instead of 3.89 ms (−5.9%); the 3,000-statement keystroke and sequence show no significant change, their 1.9% fewer instructions being under the run-to-run spread of 2% to 4%. The full-scan gain has no permanent benchmark to time it.

**Formatter padding kept as a count, 2026-11-30.** Every nesting level rendered its subtree to a string, realigned it and prefixed each line, so each level copied its subtree's indentation as real spaces and bytes allocated grew with the cube of the depth. Nested text now stores the padding that opens a line as a marker holding a count (`c2ffaad`, `formatter/indent.go`): the formatter's sentinel prefix, which never occurs in the input, a tag, a four-digit hexadecimal count and a closing byte. The aligner merges the padding that opens each line into one marker and counts it as its spaces when it measures cells, line widths read markers as spaces, and `printer.String()` expands them, so the code that inspects a printer's text reads spaces as before; `Format` expands the rest once at the end. From depth 80 to 160, bytes allocated per output byte went from 588 to 1,036 on master and now from 146 to 144 for a searched `CASE`, from 661 to 1,220 and now 68 to 64 for a scalar subquery, and from 698 to 1,272 and now 236 to 239 for an array literal; `TestFormatBytesScaleWithOutput` holds the ratio under 1.25. The test `TestIndentMarkersDoNotChangeOutput` reformats every corpus case with a marker for every run of padding, at four line widths, and compares with plain formatting, and 20 deliberate mutations each fail a test. On ordinary inputs, bytes per run fell 2.2% to 2.7% and `perf` counted 0.5% to 0.9% more instructions with the garbage collector off, from the aligner's handling of each line's start. The golden tests are unchanged. Timed on a pinned idle P-core against `a883fb8`, the three formatter benchmarks show no significant time change (p of 0.23 or more), so the extra instructions do not show as time, while bytes per run fall 1.4% to 2.7%.

**Rule pre-filters, 2026-11-30.** Statement rules ignored a binding's `RequiredKinds`, so BQC013's declared requirement of an `InsertStatement` never took effect, and script rules had no pre-filter; both now test their required tokens and kinds, script rules against the union of the script's statements (`3106271`). Rules were ranked by the instructions the rule phase saves when only that rule is removed, over the 61 corpus files and every rule fixture and documentation input, 1,025 inputs in all. Seven of the costliest gained a filter (`c6ef7fa`): RF02 requires a `Join` node, since only a join gives a scope two sources and comma and pipe joins parse as one; AL08 and ST06 require a comma, since both need two columns in one select list; BQC005 requires a `BEGIN` and BQM004 a `CREATE MODEL` in the script; BQP007 requires the `INFORMATION_SCHEMA` bit and BQP021 a new wildcard-table bit, both now set inside backtick-quoted paths, and by any escape or non-ASCII byte there, because the parser unescapes quoted names (`9a08da3`). AL04 keeps no filter on purpose: `UNNEST(x) AS offset WITH OFFSET` duplicates an alias over a single source. The test `TestPrefiltersKeepFindings` lints every fixture and documentation input with every rule on, with and without schema resolution, once with the filters and once without, and requires the same diagnostics, and `TestPrefilterBoundaries` pairs each filter's least input that reports with a control it skips. Six deliberate mutations each fail a test, three of them without changing any corpus finding. With every rule on, findings stayed byte-identical on the 1,025 inputs (3,111 without resolution and 3,568 with it), and a statement runs 31.9 instead of 34.3 AST rules and 11.6 instead of 12.9 statement rules. Counted with `perf` against `60fc834`, the rule phase runs 21.85 instead of 23.16 million instructions on the corpus (−5.7%) and 145.8 instead of 158.0 million on all 1,025 inputs (−7.7%). End to end, `BenchmarkLinterEndToEnd/all` drops 0.3% to 0.7% of its instructions, within the run-to-run spread on `small` and `typical`, and allocations fall from 179 to 163 on `small` and 756 to 722 on `typical`. Timed on a pinned idle P-core against `07cd7a0`, none of the six cases changes significantly.

The single-core timings above ran on 2026-11-30 on CPU 10, a P-core whose SMT sibling is offline, with each change against its own parent and all five pairs interleaved in alternating order. A round counted only when no more than a third of its 2-second samples saw the other P-cores' load or CPU pressure above the gate, and 10 such rounds of 2 runs per benchmark gave 20 runs per side for `benchstat`; 7 earlier rounds, during another session's builds, were dropped.

**Quadratic cost summary, 2026-11-30.** The editor benchmarks read tables without sizes, so none of their statements was priced. On the bqlint corpus repeated to 3,042 statements (1.8 MB), with a size added to every schema so that 2,028 statements are priced, `DocumentCost` took 577 ms per keystroke: `statementOrigRange` and `statementHeaderRange` each walked the token list from the document's first token for every priced statement. Scanner tokens are sorted and do not overlap, so a binary search now finds a statement's first token (`003d0ad`, `tokensFrom`), and the summary takes 5.4 ms. A test compares both ranges with the linear walk on 39,568 spans of the corpus files and a Jinja document, including spans that start inside a token, in trivia and past the text, and three wrong searches each fail it. The new `BenchmarkEditorCorpusDocument` (`8465492`) types into that document: on a pinned idle P-core a keystroke takes 126.9 instead of 625.1 ms for a character (−79.7%) and 131.1 instead of 621.5 ms for a newline (−78.9%), medians of 5 interleaved runs, with the same allocations.

**`BQM002` pricing citation and skill transaction update, 2026-12-01.** `BQM002`'s rationale (`linter/ruledocs/BQM002.toml`, `docs/rules/bqm002.md`) now cites Google Cloud's BigQuery ML remote model pricing, token-quota, and Generative AI overview documentation, and states that remote-endpoint queries incur both BigQuery compute charges and direct model-host charges billed by processed tokens rather than a flat per-call fee. The test `TestBigQueryVerify/tables/BQC004` re-confirmed against `ff-homelab` (20 MiB billed) that a second concurrent transaction updating a locked table aborts immediately at its `UPDATE` statement with `Transaction is aborted due to concurrent update against table ... Blocking job: ...`; `agydocs` `bigquery-googlesql/references/dml_and_transactions.md` §5.3 now documents table-level write locks, immediate abort at the mutating statement, concurrent reads/appends, and retry/wrapper guidance.

**Self-contained TODO batch (`feat/todo-self-contained`), 2026-12-01.** Landed five changes across `catalog`, `internal/analysis`, `internal/lintcli`, `linter/rules`, and `lsp`:
- Unparsed `DocumentTables` fallback (`5fdef4f`): statements with syntax errors now report read tables with their statement index from tokens after `FROM`, `JOIN`, and `TABLE` while skipping scoped CTEs, script temp tables, TVFs, `EXTRACT`/`TRIM`/`SUBSTRING` `FROM`, and DDL `TABLE` targets (`lsp/PROTOCOL.md` §3.5).
- Rule pre-filters and custom naming cache (`a313850`): custom `BQN001`–`BQN004` configurations are cached in a bounded 512-entry cache keyed by a zero-alloc SHA-256 digest (`0` allocs/op on cached hits), and `BQI006` and `BQC011` carry zero-allocation early exits. A 10-round interleaved A/B pinned to idle P-core CPU 10 (SMT sibling offline, P-cores 1.4% busy) measured `BenchmarkLinterEndToEnd/all` at −11.41% `allocs/op` geomean (`p=0.000` on all 6 inputs: −4.05% on `small` to −16.88% on `jinja200`), −0.52% `B/op` geomean, and −1.63% `sec/op` geomean (`2.059` to `2.025 ms`, `p ≥ 0.123`), with `TestPrefiltersKeepFindings` unchanged.
- Incremental `ChangeDocument` passes (`584f852`): `splitProjectedStatements` reuses scanned tokens on commented non-Jinja SQL, `ScriptRoutine.WithFingerprint` caches routine fingerprints across overlay replays (`0` allocs/op), `collectSemanticInputs` skips `collectJinjaMacroNames` without `MaskHasJinja`, `CV09` returns immediately with empty options, and `BenchmarkEditorKeystrokeSequence` adds a `no-catalog-update` variant. A 10-round interleaved A/B on idle P-core CPU 10 measured `BenchmarkEditorCorpusDocument/stmts=3000/insert=newline` at −28.96% (`128.01` to `90.94 ms`, `p=0.002`), `insert=x` at `83.73` to `81.44 ms` (`p=0.105`), and `B/op` at −15.41% geomean (`67.75` to `57.31 MiB`, `p=0.000`). On the new `no-catalog-update` variant, a 10-round CPU-10 A/B of `e590e2a^` vs `e590e2a` measured the outline cache at −57.27% `sec/op` (`228.30` to `97.56 ms`, `p=0.000`), −17.79% `B/op`, and −63.81% `allocs/op`.
- API-enabled `--resolve` in worker pool (`a85d715`, `7395a61`): workers extract external table and model refs in parallel, the parent runs `prewarmBatch` once per chunk to share and deduplicate BigQuery API fetches, and workers analyze/check/fix with the prefetched `TableMeta` and `ModelMeta` seeded into offline stores (capped at 8 MiB per request). `TestLintWorkersResolveBigQueryAPIPrefetch` confirms single-fetch deduplication and byte-identical check/fix output vs `--workers 1`.
- Stored procedure signatures via `routines.get` (`15806c9`): `catalog/routine_fetch.go` fetches BigQuery routines asynchronously through a bounded 32-item queue and 512-entry cache, and `findProcedure` validates `CALL` statements against declared parameter counts and types (and reports missing or non-procedure routines after 404 responses).
- `internal/analysis` `-race` hygiene: 50 consecutive isolated `-race` invocations of `./internal/analysis/` (precompiled `go test -race -c` binary pinned one-per-core across 8 idle physical P-cores `0, 2, 4, 6, 8, 10, 12, 14`) passed 50/50 in 719.3 s with zero failures, confirming `64d6119` closed the intermittent race.

### 7.3 Open Work

Open work is tracked in [`TODO.md`](TODO.md).

Closed in this round, each with a regression test that failed before it:

- **Slow rules:** the timing leads did not reproduce in instruction counts, which are load-independent: `BQP019` and `BQP009` cost 64,000 instructions of a 22.5 million instruction check on the 150-deep query. The new scaling tests (`380a2e8`) found `RF03` and `ST06` quadratic on nested derived tables (fixed in `ee16b8e`) and `ST03` and `BQP008` on CTE chains (`4d591c7`).
- **Editor memory growth per edit:** statement caches copy their text (`ea9a32e`); 200 edits to distinct statements of a 78 KB document grow the heap by 1.2 MB. A script with 1,000 `DECLARE`s built 1,001 catalogs per keystroke and now builds 1 (`aaded7d`).
- **Analyzer gaps:** `UPDATE ... FROM`, `BY NAME` and `CORRESPONDING`, script-defined functions and procedures, `FOR ... IN` records, and `ML.FORECAST` / `ML.GENERATE_TEXT` (`8b6b8a0` to `8022374`); stub functions take their documented result types (`4067b8e`), including the `STRUCT` of `AI.GENERATE_BOOL`, `_INT` and `_DOUBLE`; a garbage collection could free a stub table function during analysis (`afc2919`).
- **Rule limitations:** `BQN004` flags CTAS renames (`f7e7c68`); `AM04` stays under resolution and states the resolved column count (`0a7ad09`).
- **`--fix` in workers:** workers compute the fixes and the parent writes files (`2bd0daa`). Fixing 2,440 files with all rules and unsafe fixes takes 6.85 s with 8 parsers instead of 38.41 s (medians of 9 interleaved rounds on one logical CPU of each of the 8 idle P-cores); `--workers 1` takes 38.19 s, so the single-parser path did not regress. Both runs leave identical files and reports. A `bqlint` run with `resolve = "auto"` and no project no longer fails in workers (`aa2fe31`).
- **Nested `CASE` and `AND`/`OR` formatting:** a 500-deep `CASE` formats in 2.83 s instead of 5.72 s, and a 300-deep `AND`/`OR` in 0.74 s instead of 1.62 s (`a247e6a`, `ba6b6c6`); `bqdump` builds debug strings without parser calls, 0.235 s instead of 0.340 s on a 400-statement file (`f467569`). The typical 400-statement `bqfmt` run did not regress (0.987 of base).
- **Flaky tests:** `cache.db` lost writes when two processes opened a new file at once, because SQLite skips its busy handler during the switch to WAL (`989c8c8`); the shared REST client test had three scheduling races (`c07854c`); the view probe test depended on the date (`3a89803`).
- **Decoder mismatch from fuzzing:** the scanner now treats backspace as whitespace, as GoogleSQL does (`37a10c3`).
- **Error-dense Jinja templates (decided, no change):** past `syntax.BranchSplitBudget`, 64 extra parses per document, a template whose branches all fail reports about 30 of its branch syntax errors and one info diagnostic naming the limit (`98cd983`). The budget stays a constant. A budget that grows with the number of branches brings back the quadratic cost that batching removed. Accepting a member of a failed batch whenever the text before the error is its own is unsound, because the parser can read past the error offset into another member's body. Raising the constant, or testing members one by one, changes only a constant factor (`internal/syntax/branchbatch.go`).

### 7.4 Requested by bqui

bqui embeds `bqpls` and the catalog in-process, and its roadmap (`docs/ROADMAP.md` in the bqui repository, 2026-11-28) lists the work below on the bqlang side.

1. **Release for bqui (done):** `v1.3.0` carries this branch. bqui still pins `bqlang v1.2.0` and bumps together with its `f8f8ae9`, which follows the rename of the custom methods from `bqls/` to `bqpls/`. The merge condition bqui recorded, that `rescanIfDirtyLocked` compute `triggerMask` with `syntax.ScanWithFlags`, already holds (`internal/analysis/engine_lazy.go`).
2. **Editor memory growth per edit (done):** `ea9a32e` and `aaded7d`; see §7.3.
3. **Completion duplicates the typed prefix (done):** every completion item carries a `textEdit` over the typed word, multi-word keywords included (`bc7d02b`). bqui's smoke harness has not run it yet.
4. **Stale schema after a table changes (done):** `bqpls.refreshTable` and `bqpls.refreshCatalog` (`28da5ad`, `97127e2`; `lsp/PROTOCOL.md` §5.5 and §5.6). Neither waits for the network; open documents are re-analyzed, and semantic tokens and code lenses refreshed, at once.
5. **Lint severity levels (done):** rule sets `@default`, `@all`, `@ast-only`, `@semantic`, `@no-catalog`, `@fixable` and `@safe-fix` work in every selector (`f457366`; `@no-catalog` in `v1.5.0`), so bqui maps its levels onto `[lint] select` in `.bqlang/config.toml`, or onto the `"lint"` client setting since `v1.5.0`.
6. **Editor CPU per keystroke (partly done):** each statement keeps its outline in its AST cache entry (`e590e2a`: `DocumentSymbols` allocations per keystroke 762,002 to 255 on 3,000 statements), a catalog update re-analyzes only the statements that could read the table (`349f3d9`: 3,002 to 3 analyses), or whose "did you mean" hint it could change (statements that missed a table: 2,901 to 1 analyses per keystroke of bqui's sequence), and documents without Jinja or comments are scanned once per change (`ecc5398`). [`TODO.md`](TODO.md) lists the rest under *Performance*.
7. **Catalog miss handling (done):** with a real clock, a missing table is queried once per 5 s window per store, and a local disk write, fetch, `PutTable` or `RefreshTable` forgets only the miss of its own table; `RefreshAll` and `ClearNegativeCache` (run on save) forget them all. Past 4,096 distinct missing tables the memo no longer clears mid-pass; new misses go unremembered until older ones expire, with one warning naming the limit (`b4c88e3`).
8. **Date-dependent catalog test (done):** both stores share the test's fixed clock (`3a89803`).
9. **Settled by this branch:** bqui deferred a bound on the parser's WASM memory as needing an upstream go-googlesql change. The growth came from bqlang's own parser options and `6fa11bf` removed it; bqui's `make vm-profile` after the bump would confirm it there. bqui also deferred a statement-cache key that ignores indentation, because it conflicts with lint rules that read indentation; it stays deferred.

### 7.5 Orientation Commands

```bash
git log --oneline v1.3.0..master
go test -race -count=1 ./... && go test -count=1 -tags bqlint_e2e ./e2e/...
# Billed: runs real jobs against <project>; ask its owner before running.
BQLANG_VERIFY_PROJECT=<project> go test -count=1 -tags bigquery_verify -timeout 40m ./e2e/...
GOLANGCI_LINT_CACHE="$(mktemp -d)" golangci-lint run --allow-parallel-runners ./...
```
