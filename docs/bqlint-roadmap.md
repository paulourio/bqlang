# `bqlint` and `bqpls` Lint Engineering Roadmap

Package `github.com/paulourio/bqlang/linter` unifies static analysis, SQL linting, and automated code repair across the standalone `bqlint` CLI, `bqpls check` (alias `lint`), and the `bqpls serve` LSP 3.17 language server. Every lexical, syntactic, and catalog-resolved rule executes outside the global `go-googlesql` WebAssembly lock over contiguous, pointer-free Go arenas. This document tracks architectural deliverables, milestone exit gates, and implementation status across all 108 lint rules.

---

## 1. Milestone Progress Dashboard

| Milestone | Focus Area | Infrastructure & Tooling | Active Rule Target | Status |
| :--- | :--- | :--- | :--- | :--- |
| **Baseline (`v1.2.0`)** | Initial LSP & CLI scan diagnostics | `internal/syntax`, `catalog.Store` (`cache.db` WAL), `bqpls check\|lint` | `3` (`require_partition_filter`, `missing_partition_filter`, `clustering_filter`) | Completed |
| **M0: Foundation** | Lock-free Flat IR, shared `linter` core, `[lint]` config | `internal/wasm`, `internal/sqlir`, `linter`, `bqconfig`, `internal/lintcli`, `cmd/bqlint` | `3` migrated (`BQP001`–`BQP003`, zero WASM-held rule walks) | Completed |
| **M1: 20/80 Core Pack** | Highest-ROI BigQuery cost, safety, ML, GQL, and SQL hygiene rules | Rule test harness, Jinja/Pipe/GQL/BQML fixture suites, LSP diagnostic parity | `+33` new (`36` cumulative: `19` BQ-native + `2` Meta + `15` SQLFluff) | Completed |
| **M2: Fix, Cache & LSP** | Multi-pass `--fix`, `lint_cache.db`, `--resolve` batch prewarm, CodeActions | `linter/fixer.go`, `fix_safety.go`, `lint_cache.db`, SARIF/GH, VS Code/Kiro/Neovim clients | `36` cumulative (autofix + 1-click IDE actions wired end to end) | In Progress (M2.1 complete; M2.2 implemented & verified; M2.3 pending) |
| **M3: Full Parity & Idioms** | Complete SQLFluff BigQuery parity, GoogleSQL idioms (`BQI*`), deep BQ checks | Monotone hybrid ladder tests, chained-call parenthesizer, generated rule docs | `+68` new (`104` cumulative: `31` SQLFluff + `37` BQ-native/idiom/meta) | Pending |
| **M4: Naming & Scale-Out** | Opt-in ISO 11179/Kimball naming (`BQN*`), WASM isolate pool, migration CLI | `--add-noqa`, `migrate-sqlfluff`, `.pre-commit-hooks.yaml`, `go-googlesql` isolate pool | `+4` new (`108` total: `46` SQLFluff + `62` BQ-native/meta) | Pending |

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
2. **Bounded WASM Critical Section (`1-RPC Fast Path`):** `internal/sqlir` invokes `ASTNodeBase.DebugString(1<<30)` once per unique statement under `wasm.WithLock`, then decodes a pointer-free 32-byte `[]FlatASTNode` (`noscan`) slice outside the lock with literal/identifier span verification against `stmtSQL[start:end]` and a 2-RPC `GetLocationString()` + concrete Go type-switch fallback.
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
  - [x] Implement regex-free $O(\text{bytes})$ `ASTNodeBase.DebugString(1<<30)` 1-RPC fast-path decoder with `stmtSQL[start:end]` payload validation and token-backed disambiguation (`OrderingExpression` explicit `ASC`, `LEFT OUTER` vs `LEFT`, parenthesized expressions).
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
- [x] Differential fuzz test `FuzzFlatASTDecoderEquivalence` verifies `FlatAST(DebugString) == FlatAST(DirectWalk)` with `0` mismatches across all 71 `formatter/testdata/*.toml` files and $10^5$ fuzz inputs.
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
- [ ] **`bqpls` LSP 3.17 Server Extensions (`lsp/`):**
  - [ ] Extend `lsp.Diagnostic` in `lsp/protocol.go` with `Tags` (`Unnecessary = 1`, `Deprecated = 2`), `CodeDescription`, and `Data` (`DiagnosticFixData` carrying versioned quick-fix and `noqa` edits).
  - [ ] Advertise `CodeActionProvider` (`quickfix`, `source.fixAll`, `source.fixAll.bqpls`, `resolveProvider: true`) and negotiate client `tagSupport`, `codeDescriptionSupport`, `dataSupport`, and `resolveSupport`.
  - [ ] Implement `textDocument/codeAction` (per-diagnostic `quickfix` with `isPreferred: true` on `Safe` fixes, `Disable <code> for this line` quick-fix, bare-`UNION` syntax quick-fixes, and deferred `source.fixAll.bqpls`), `codeAction/resolve` (minimal common-prefix/suffix `TextEdit`), and `workspace/executeCommand` (`bqpls.applyFixAll`, `bqpls.explainRule`).
  - [ ] Document wire extensions in `lsp/PROTOCOL.md`.
- [ ] **Embedded Editor Bundles (`internal/editors/assets/`):**
  - [ ] **VS Code & Kiro (`vscode/extension.js`, `vscode/package.json`):** Advertise `codeAction` and `publishDiagnostics` capabilities; map `d.tags` -> `vscode.DiagnosticTag.Unnecessary` / `Deprecated` and `d.codeDescription.href`; store raw LSP diagnostics in a `WeakMap` so `provideCodeActions` forwards `d.data`; register `vscode.languages.registerCodeActionsProvider` (with `resolveCodeAction`), `bqpls.fixAll` command, and `bqpls.lint.*` settings.
  - [ ] **Neovim (`nvim/lua/bqpls/init.lua`):** Add `:BqplsFixAll` command, `M.fix_all(bufnr)`, and optional `fix_on_save` (`BufWritePre` sequencing `source.fixAll.bqpls` synchronously before `vim.lsp.buf.format`).

#### M2 Exit Gate
- [ ] Fuzz/property gate `FuzzLintFixPreservesSyntaxAndFormat` confirms `Check(Format(Fix(s)))` never oscillates or introduces syntax errors across all fixable rules and Jinja templates.
- [ ] E2E LSP tests (`e2e/` and `lsp/`) verify `quickfix`, `-- noqa` insertion, stale-version fallback recomputation, `DiagnosticTag.Unnecessary`, and `source.fixAll.bqpls` + `formatOnSave` convergence.
- [ ] Quiescence-gated A/B benchmarks record verified kernel (`WrapperWalk` vs `DebugStringArena`) and end-to-end (`cold` vs `warm` `lint_cache.db`) speedups.

---

### Milestone M3: Complete SQLFluff Parity, Modern GoogleSQL Idioms & Deep BQ Rules (`68` New Rules -> `104` Active)
**Goal:** Complete all remaining BigQuery-applicable SQLFluff rules, ship the full modern GoogleSQL readability idiom suite (`BQI001`–`BQI011`), and add deep BigQuery performance, transaction, ML, and GQL checks.

#### Remaining SQLFluff BigQuery-Applicable Rules (`31` New Rules)
- [ ] **Aliasing (`4`):** `AL01` (`aliasing.table`, opt-in `explicit`, `Safe`), `AL02` (`aliasing.column`, opt-in `explicit`, `Safe`), `AL03` (`aliasing.expression`, `On`), `AL06` (`aliasing.length`, opt-in).
- [ ] **Ambiguous (`5`):** `AM01` (`ambiguous.distinct`, `On`, `Unsafe`), `AM03` (`ambiguous.order_by`, opt-in, `Safe`), `AM04` (`ambiguous.column_count`, opt-in, `DisplayOnly` catalog `*` expansion), `AM05` (`ambiguous.join`, opt-in `inner`, `Safe`), `AM07` (`ambiguous.set_columns`, `On`, exempting `BY NAME` / `CORRESPONDING`).
- [ ] **BigQuery SQLFluff (`1`):** `BQ01` (`bigquery.forbid_with_expressions`, opt-in).
- [ ] **Convention (`7`):** `CV01` (`convention.not_equal`, opt-in, `Safe`), `CV02` (`convention.coalesce`, opt-in skipping `.IFNULL()`, `Safe`), `CV07` (`convention.statement_brackets`, `On`, `Safe`), `CV08` (`convention.left_join`, opt-in), `CV09` (`convention.blocked_words`, opt-in), `CV12` (`convention.join_condition`, `On`, `Unsafe`), `CV13` (`convention.last_select_star`, opt-in).
- [ ] **References (`5`):** `RF01` (`references.from`, `On` Resolved-only, `STRUCT`-safe), `RF03` (`references.consistent`, opt-in, `Unsafe` -> `Safe` when resolved), `RF04` (`references.keywords`, opt-in), `RF06` (`references.quoting`, opt-in, `Safe` preserving table-path backticks), `RF07` (`references.window_alias`, `On` `error`).
- [ ] **Structure (`9`):** `ST02` (`structure.simple_case`, `On`, `Safe` `COALESCE`), `ST04` (`structure.nested_case`, `On`, `Safe`), `ST05` (`structure.subquery`, opt-in, `Unsafe` CTE hoist), `ST06` (`structure.column_order`, opt-in, `Unsafe`), `ST07` (`structure.using`, opt-in, `Unsafe`), `ST08` (`structure.distinct`, `On`, `Safe` exempting `(a).TRIM()`), `ST09` (`structure.join_condition_order`, opt-in, `Safe`), `ST10` (`structure.constant_expression`, `On`, exempting DML `WHERE TRUE`), `ST11` (`structure.unused_join`, `On` when resolved, `TagUnnecessary`).

#### Modern GoogleSQL Idioms (`11` New Rules: `BQI001`–`BQI011`)
- [ ] `BQI001` (`prefer-qualify`): outer `WHERE rn <= k` over window subquery -> `QUALIFY` (`DisplayOnly`).
- [ ] `BQI002` (`prefer-countif`): `COUNT(CASE WHEN p THEN 1 END)` -> `COUNTIF(p)` (`Safe`); `SUM(CASE WHEN p THEN 1 ELSE 0 END)` -> `COUNTIF(p)` (`Safe` with `GROUP BY` or `IFNULL(...,0)`, `Unsafe` ungrouped).
- [ ] `BQI003` (`prefer-logical-agg`): `MAX/MIN(CASE WHEN p THEN 1 ELSE 0 END) = 1` -> `LOGICAL_OR` / `LOGICAL_AND` (`Unsafe`).
- [ ] `BQI004` (`prefer-group-by-all`): exhaustive `GROUP BY` ordinals/keys -> `GROUP BY ALL` (opt-in, `Safe` on ordinals).
- [ ] `BQI005` (`prefer-chained-calls`): inside-out function pyramids (depth $\ge 3$) -> `.FN()` chains enforcing GoogleSQL root parens `(col).TRIM()`, `(a - b).ABS()`, `(SUM(x) OVER (...)).IFNULL(0)` and mid-chain `(SAFE.FN)()` (opt-in, `Safe`).
- [ ] `BQI006` (`prefer-with-expression`): duplicated composite subtrees ($\ge 6$ nodes via `ExprHashes`) -> `WITH(v AS expr, ...)` (opt-in, `DisplayOnly`).
- [ ] `BQI007` (`prefer-named-window`): repeated identical `OVER (...)` specs -> `WINDOW w AS (...)` placed after `QUALIFY` (opt-in, `Unsafe`).
- [ ] `BQI008` (`prefer-if-over-case`): binary `CASE WHEN c THEN a ELSE b END` -> `IF(c, a, b)` (opt-in, `Safe`).
- [ ] `BQI009` (`pipe-prefer-extend`): Pipe `|> SELECT *, expr AS alias` -> `|> EXTEND expr AS alias` (`On`, `Safe`).
- [ ] `BQI010` (`prefer-typed-literal`): `CAST('lit' AS DATE|TIMESTAMP|NUMERIC|JSON)` -> `DATE 'lit'` (opt-in, `Safe`).
- [ ] `BQI011` (`legacy-sql-syntax`): `#legacySQL`, `[project:dataset.table]`, `TABLE_DATE_RANGE` (`On`, `error`).

#### Deep BigQuery Storage, Safety, ML, GQL & Bridge Rules (`26` New Rules)
- [ ] **Performance (`11`):** `BQP008` (`multi-consumer-heavy-cte`), `BQP009` (`self-join-dedup`), `BQP010` (`unfiltered-cross-join`), `BQP011` (`numeric-before-shuffle`), `BQP012` (`bignumeric-overuse`), `BQP013` (`count-distinct-approx`), `BQP016` (`ddl-missing-require-partition-filter`), `BQP017` (`cluster-low-cardinality-lead`), `BQP018` (`unused-unnest`), `BQP019` (`function-wrapped-join-key`), `BQP020` (`delete-all-use-truncate`).
- [ ] **Correctness (`9`):** `BQC005` (`prohibited-stmt-in-transaction`), `BQC006` (`division-without-safe-divide`), `BQC007` (`window-default-range-frame`), `BQC008` (`float64-equality`), `BQC009` (`recursive-cte-union-distinct`, `Safe`), `BQC011` (`implicit-timezone-temporal`), `BQC012` (`concat-nullable-arg`), `BQC013` (`insert-without-column-list`, `Safe` when resolved), `BQC014` (`unrounded-float64-output`).
- [ ] **ML, Graph & Bridge (`6`):** `BQM003` (`cte-inlined-ai-inference`), `BQM004` (`ml-external-feature-transform`), `BQM005` (`materialized-view-unsupported`), `BQG002` (`gql-missing-acyclic-guard`), `BQG004` (`gql-unused-declare-or-let`), `BQL003` (`format-drift`, opt-in CLI bridge).

#### M3 Exit Gate
- [ ] Monotonicity suite verifies `locations(resolved) <= locations(ast)` across every `TierHybrid` rule.
- [ ] `go generate ./linter/...` emits Markdown documentation, JSON Schema for `.bqfmt.toml`, VS Code `package.json` rule enums, and SARIF rule descriptors from one canonical registry, gated by a staleness unit test.

---

### Milestone M4: Enterprise Naming Governance, WASM Isolate Pool & Migration Tooling (`108` Total Active Rules)
**Goal:** Ship configurable ISO 11179 / Kimball / Data Vault 2.0 naming governance, legacy codebase onboarding helpers, and linear multi-core cold-parse scaling.

#### Work Items
- [ ] **Opt-In Architectural Naming Pack (`4` Rules, Off by Default):**
  - [ ] `BQN001` (`dataset-naming-layer`): `<domain>_<subdomain>_(01_lnd|02_str|03_int|03_uni|04_anl|05_fea|05_feat|06_trn|07_inf|08_met)`.
  - [ ] `BQN002` (`table-naming-suffix`): approved Kimball/DV2/ML suffixes (`_fact`, `_dim`, `_jnl`, `_feat`, `_pred`, `_met`, `_vw`, `_mvw`, etc.) on persistent DDL targets.
  - [ ] `BQN003` (`column-iso11179-class-word`): ISO 11179 class-word suffixes (`_id`, `_bk`, `_nm`, `_cd`, `_ind`, `_dt`, `_ts`, `_amt`, `_qty`, `_val`, `_p`, `_rt`, etc.) with configurable `exempt_columns`.
  - [ ] `BQN004` (`class-word-type-mismatch`): column suffix vs BigQuery type consistency (`created_dt TIMESTAMP`, `item_qty FLOAT64`).
- [ ] **Onboarding & Ecosystem Tooling:**
  - [ ] `bqlint --add-noqa [path ...]` to baseline existing repositories cleanly.
  - [ ] `bqlint migrate-sqlfluff <path-to-.sqlfluff>` emitting a translated `[lint]` block for `.bqfmt.toml`.
  - [ ] `.pre-commit-hooks.yaml` defining `bqfmt` and `bqlint` hooks.
- [ ] **Multi-Instance `go-googlesql` WASM Pool:**
  - [ ] Co-develop `Isolate` / `Pool` ($K = \min(\text{GOMAXPROCS}, 4)$ per-instance `wasm2go` linear-memory modules) in `go-googlesql` so cold-cache CLI runs parse across multiple cores without global lock serialization.

#### M4 Exit Gate
- [ ] All 108 rules (`46` SQLFluff + `62` BigQuery-native/meta) implemented, documented, and passing `go test -race ./...` and `golangci-lint`.
- [ ] Quiescence-gated multi-core cold-parse A/B benchmarks verify throughput scaling and confirm `< 24 MiB` RSS overhead per WASM isolate.

---

## 4. Unified `.bqfmt.toml` Reference Schema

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

### 5.1 SQLFluff Included Rules (`46` Rules)

| Done | Phase | Code | Slug | Default | Tier | Fixability | BigQuery & `bqfmt` Contract |
| :---: | :---: | :--- | :--- | :---: | :---: | :---: | :--- |
| [ ] | M3 | `AL01` | `explicit-table-alias` | Opt-In | Syn | `Safe` | Inserts `AS `; warns if configured `implicit` (conflicts with `bqfmt`). |
| [ ] | M3 | `AL02` | `explicit-column-alias` | Opt-In | Syn | `Safe` | Inserts `AS ` on `ASTSelectColumn`; warns if configured `implicit`. |
| [ ] | M3 | `AL03` | `unaliased-expression` | **On** | Syn | `None` | Flags anonymous non-column `SELECT` expressions (`f0_`); exempts `EXISTS`/`IN`. |
| [x] | M1 | `AL04` | `duplicate-table-alias` | **On** | Syn | `None` | Unique exposed table names/aliases per `FROM` clause. |
| [x] | M1 | `AL05` | `unused-table-alias` | **On** | Hyb | `Unsafe`->`Safe` | Honors BQ row-`STRUCT` refs (`SELECT a`, `TO_JSON(a)`, `a.*`). `TagUnnecessary`. |
| [ ] | M3 | `AL06` | `table-alias-length` | Opt-In | Syn | `None` | Enforces `min_alias_length` / `max_alias_length`. |
| [x] | M1 | `AL08` | `duplicate-column-alias` | **On** | Hyb | `None` | Case-insensitive duplicate column names in `SELECT`. |
| [x] | M1 | `AL09` | `self-alias-column` | **On** | Syn | `Safe` | Strips exact-case `col AS col`. `TagUnnecessary`. |
| [ ] | M3 | `AM01` | `distinct-with-group-by` | **On** | Syn | `Unsafe` | Redundant `SELECT DISTINCT` paired with `GROUP BY`. |
| [ ] | M3 | `AM03` | `ambiguous-order-by` | Opt-In | Syn | `Safe` | Inserts explicit `ASC` when mixed sort directions appear. |
| [ ] | M3 | `AM04` | `unknown-column-count` | Opt-In | Hyb | `DisplayOnly` | Wildcard column count check; offers catalog `*` expansion in LSP. |
| [ ] | M3 | `AM05` | `unqualified-join` | Opt-In | Syn | `Safe` | Rewrites bare `JOIN` -> `INNER JOIN` (never inserts `OUTER`). |
| [x] | M1 | `AM06` | `inconsistent-group-order-refs` | **On** | Syn | `None` | Mixing ordinal (`1`) and named refs in `GROUP BY`/`ORDER BY`; allows `GROUP BY ALL`. |
| [ ] | M3 | `AM07` | `mismatched-set-columns` | **On** | Hyb | `None` | Set-op column count mismatch; exempts `BY NAME` and `CORRESPONDING`. |
| [x] | M1 | `AM08` | `implicit-cross-join` | **On** | Syn | `Unsafe` | Non-`UNNEST` comma cross joins and conditionless `JOIN`s. |
| [x] | M1 | `AM09` | `limit-offset-without-order-by` | **On** | Syn | `None` | `LIMIT ... OFFSET ...` without `ORDER BY`. |
| [ ] | M3 | `BQ01` | `forbid-with-expression` | Opt-In | Syn | `None` | Optional ban on inline `WITH()` expressions for SQLFluff parity. |
| [ ] | M3 | `CV01` | `not-equal-style` | Opt-In | Syn | `Safe` | Normalizes `<>` <-> `!=` (`preferred_not_equal_style = "c_style"`). |
| [ ] | M3 | `CV02` | `prefer-coalesce` | Opt-In | Syn | `Safe` | Standalone `IFNULL(a, b)` -> `COALESCE(a, b)`; skips chained `.IFNULL()`. |
| [x] | M1 | `CV04` | `count-rows-style` | **On** | Syn | `Safe` | Normalizes `COUNT(1)` / `COUNT(0)` -> `COUNT(*)`. |
| [x] | M1 | `CV05` | `null-comparison` | **On** | Syn | `Unsafe` | `= NULL` / `!= NULL` / `<> NULL` -> `IS [NOT] NULL` (SQL + GQL). |
| [ ] | M3 | `CV07` | `top-level-statement-brackets` | **On** | Syn | `Safe` | Strips outer parens around standalone `(SELECT ...)`. `TagUnnecessary`. |
| [ ] | M3 | `CV08` | `prefer-left-join` | Opt-In | Syn | `None` | Flags `RIGHT [OUTER] JOIN`. |
| [ ] | M3 | `CV09` | `blocked-words` | Opt-In | Lex | `None` | Configurable `blocked_words` and `blocked_regex`. |
| [ ] | M3 | `CV12` | `where-join-condition` | **On** | Syn | `Unsafe` | Equijoin predicates placed in `WHERE` over comma/`CROSS` joins. |
| [ ] | M3 | `CV13` | `final-cte-select-star` | Opt-In | Syn | `None` | Enforces dbt final-CTE `SELECT * FROM final` pattern. |
| [x] | M1 | `JJ01` | `jinja-tag-padding` | **On** | Lex | `Safe` | Enforces single space inside `{{ x }}`, `{% tag %}`, `{# comment #}`. |
| [ ] | M3 | `RF01` | `undefined-table-qualifier` | **On** (Res) | Sem | `None` | `ResolvedGetStructField`-aware table qualifier validation (zero `STRUCT` false positives). |
| [x] | M1 | `RF02` | `unqualified-column-multi-table` | **On** | Hyb | `None`->`Safe` | Unqualified column in multi-table `SELECT`; `Safe` `alias.col` fix when resolved. |
| [ ] | M3 | `RF03` | `inconsistent-single-table-qual` | Opt-In | Hyb | `Unsafe`->`Safe` | Single-table qualifier consistency (`Safe` under `--resolve`, avoiding `DECLARE` ambiguity). |
| [ ] | M3 | `RF04` | `keyword-as-identifier` | Opt-In | Syn | `None` | Unquoted non-reserved keywords used as identifiers. |
| [x] | M1 | `RF05` | `special-chars-in-identifier` | **On** | Syn | `None` | Special chars in backticked identifiers; exempts GCP project `-`/`:` and `*`. |
| [ ] | M3 | `RF06` | `unnecessary-backticks` | Opt-In | Syn | `Safe` | Strips redundant backticks on simple columns; keeps backticks on table paths. |
| [ ] | M3 | `RF07` | `window-references-own-alias` | **On** | Hyb | `None` | Referencing a `SELECT` alias inside sibling `OVER (...)`. |
| [x] | M1 | `ST01` | `redundant-else-null` | **On** | Syn | `Safe` | Removes `ELSE NULL` in scalar `CASE` expressions. `TagUnnecessary`. |
| [ ] | M3 | `ST02` | `unnecessary-case` | **On** | Syn | `Safe` | Simplifies boolean/null-check `CASE` into `COALESCE`. |
| [x] | M1 | `ST03` | `unused-cte` | **On** | Syn | `Unsafe` | Unreferenced `WITH` and Pipe `\|> WITH` CTEs. `TagUnnecessary`. |
| [ ] | M3 | `ST04` | `nested-case-in-else` | **On** | Syn | `Safe` | Flattens `ELSE CASE ... END` into parent `CASE`. |
| [ ] | M3 | `ST05` | `derived-table-subquery` | Opt-In | Syn | `Unsafe` | `FROM`/`JOIN (SELECT ...)` -> CTE; exempts `ML.*`/`AI.*` TVFs and `FOR ... IN`. |
| [ ] | M3 | `ST06` | `select-column-order` | Opt-In | Syn | `Unsafe` | Wildcards -> simple cols -> calculations/aggregates (`Unsafe` positional change). |
| [ ] | M3 | `ST07` | `forbid-using-join` | Opt-In | Syn | `Unsafe` | Rewrites `JOIN ... USING` -> `ON` (`Unsafe` `SELECT *` arity change). |
| [ ] | M3 | `ST08` | `distinct-parentheses` | **On** | Syn | `Safe` | `SELECT DISTINCT(a), b` -> `SELECT DISTINCT a, b`; exempts `(a).TRIM()`. |
| [ ] | M3 | `ST09` | `join-condition-table-order` | Opt-In | Syn | `Safe` | Orders `ON` operands by join appearance, mirroring `<`/`>`. |
| [ ] | M3 | `ST10` | `constant-predicate` | **On** | Syn | `None` | Flags `1 = 1` / `col = col`; exempts mandatory BQ DML `WHERE TRUE`. |
| [ ] | M3 | `ST11` | `unused-join` | **On** (Res) | Hyb | `None` | Unreferenced `LEFT`/`RIGHT`/`FULL` outer joins. `TagUnnecessary`. |
| [x] | M1 | `ST12` | `consecutive-semicolons` | **On** | Lex | `Safe` | Collapses `;;` empty statements in pure-Go token stream. `TagUnnecessary`. |

### 5.2 SQLFluff Delegated (`23`) and Excluded (`12`) Reference Ledger

| Upstream Codes | Disposition | Technical Rationale |
| :--- | :--- | :--- |
| `CP01`–`CP05` (`5` rules) | **Delegate-to-`bqfmt`** | Enforced deterministically by `bqfmt` (`keyword_style`, `identifier_style`, `table_name_style`, `builtin_function_name_style`, `bool_style`, `null_style`, `type_style`). |
| `LT01`–`LT15` (`15` rules) | **Delegate-to-`bqfmt`** | Enforced deterministically by `bqfmt` (8-column clause gutter, `indentation`, `soft_max_cols`, CTE/JOIN/Pipe/GQL wrapping, single trailing `\n`). |
| `CV03`, `CV06`, `CV10` (`3` rules) | **Delegate-to-`bqfmt`** | Owned by `bqfmt` (`column_list_trailing_comma`, `visitStatementList` semicolon placement, `string_style` / `bytes_style`). |
| `AL07`, `AL10` (`2` rules) | **Exclude-Non-BQ** | `AL07` (forbidding table aliases) breaks readability on 3-part `` `proj.ds.tbl` `` paths; `AL10` is non-applicable because BigQuery permits unaliased derived tables. |
| `AM02`, `CV11` (`2` rules) | **Exclude-Non-BQ** | Bare `UNION` (`AM02`) is already a GoogleSQL syntax error; `::` and `CONVERT()` (`CV11`) do not exist in GoogleSQL. |
| `OR01`, `PG01`–`PG02`, `TQ01`–`TQ05` (`8` rules) | **Exclude-Non-BQ** | Dialect-specific Oracle `/`, PostgreSQL DDL lock/`NOT VALID` FK, and T-SQL `sp_`/`GO`/`alias = expr` rules do not apply to BigQuery. |

### 5.3 BigQuery-Native and Meta Rules (`62` Rules)

| Done | Phase | Code | Slug (Legacy Alias) | Default | Tier | Fixability | Mechanical Contract |
| :---: | :---: | :--- | :--- | :---: | :---: | :---: | :--- |
| [x] | M0 | `BQP001` | `require-partition-filter` (`require_partition_filter`) | **On** | Sem | `None` | Scanned table/view has `requirePartitionFilter=true` without sargable filter (migrate off `wasmMu`). |
| [x] | M0 | `BQP002` | `missing-partition-filter` (`missing_partition_filter`) | **On** | Sem | `None` | Partitioned table scanned without sargable partition predicate (migrate off `wasmMu`). |
| [x] | M0 | `BQP003` | `clustering-filter` (`clustering_filter`) | **On** | Sem | `None` | Clustered table scanned without sargable predicate on leading cluster key $C_1$ (migrate off `wasmMu`). |
| [x] | M1 | `BQP004` | `select-star-persistent` | **On** | Hyb | `DisplayOnly` | `SELECT *` on persistent base table; exempts CTEs, `TEMP` tables, `EXISTS`, `COUNT(*)`, `* EXCEPT`. |
| [x] | M1 | `BQP005` | `select-star-external` | **On** | Sem | `DisplayOnly` | `SELECT *` on `EXTERNAL` / BigLake / Sheets table (`error`: schema drift risk). |
| [x] | M1 | `BQP006` | `non-sargable-partition-predicate` | **On** | Hyb | `None` | AST fallback on `_PARTITIONTIME`, `_PARTITIONDATE`, `*_dt`/`*_ts` (exempts BQ-prunable `DATE(ts)`). |
| [x] | M1 | `BQP007` | `unbounded-information-schema` | **On** | Syn | `None` | `INFORMATION_SCHEMA.JOBS*` / `JOBS_TIMELINE*` without `creation_time` / `period_start` filter. |
| [ ] | M3 | `BQP008` | `multi-consumer-heavy-cte` | **On** | Hyb | `None` | Heavy CTE (`JOIN`/`GROUP BY`/window/`UNION`) referenced $\ge 2$ times outside `CREATE VIEW`. |
| [ ] | M3 | `BQP009` | `self-join-dedup` | **On** | Syn | `DisplayOnly` | Self-join against `MAX`/`MIN` aggregate subquery over same table (`QUALIFY ROW_NUMBER() = 1`). |
| [ ] | M3 | `BQP010` | `unfiltered-cross-join` | **On** | Syn | `None` | `CROSS JOIN` between two persistent tables (excluding `UNNEST` and 1-row scalar CTEs). |
| [ ] | M3 | `BQP011` | `numeric-before-shuffle` | Opt-In | Hyb | `Unsafe` | `CAST(SUM/AVG(numeric_col) AS FLOAT64)` shuffling 16B/32B `NUMERIC` before narrowing. |
| [ ] | M3 | `BQP012` | `bignumeric-overuse` | Opt-In | Syn | `None` | `BIGNUMERIC` (32B) used in DDL/casts without 38+ digit requirement. |
| [ ] | M3 | `BQP013` | `count-distinct-approx` | Opt-In | Syn | `Unsafe` | Advisory suggesting `APPROX_COUNT_DISTINCT(col)` for high-cardinality telemetry. |
| [x] | M1 | `BQP014` | `order-by-without-limit-in-write` | **On** | Syn | `Unsafe` | `ORDER BY` without `LIMIT` in CTE, subquery, `CREATE VIEW`, CTAS, or `INSERT ... SELECT`. |
| [x] | M1 | `BQP015` | `dml-in-procedural-loop` | **On** | Syn | `None` | Single-row/iterative DML inside `FOR`/`WHILE`/`LOOP`/`REPEAT` (`error`). |
| [ ] | M3 | `BQP016` | `ddl-missing-require-partition-filter` | Opt-In | Syn | `Unsafe` | `CREATE TABLE ... PARTITION BY` lacking `OPTIONS(require_partition_filter = TRUE)`. |
| [ ] | M3 | `BQP017` | `cluster-low-cardinality-lead` | Opt-In | Hyb | `None` | Leading `CLUSTER BY` key is `BOOL`/`*_ind`, or $> 4$ cluster columns declared. |
| [ ] | M3 | `BQP018` | `unused-unnest` | **On** | Hyb | `Unsafe` | `UNNEST(arr) AS el` with zero references to `el` or `OFFSET`. `TagUnnecessary`. |
| [ ] | M3 | `BQP019` | `function-wrapped-join-key` | **On** | Syn | `None` | Scalar function/cast wrapping join column in `ON` predicate. |
| [ ] | M3 | `BQP020` | `delete-all-use-truncate` | **On** | Syn | `DisplayOnly` | `DELETE FROM tbl WHERE TRUE` vs zero-cost metadata `TRUNCATE TABLE`. |
| [x] | M1 | `BQP021` | `wildcard-table-unbounded` | **On** | Syn | `None` | Wildcard table `` `proj.ds.tbl_*` `` without `_TABLE_SUFFIX` filter in `WHERE`. |
| [x] | M1 | `BQC001` | `not-in-nullable-subquery` | **On** | Hyb | `Unsafe` | `x NOT IN (SELECT c ...)` 3VL silent 0-row trap; suppressed when `c` is `NOT NULL` / `ModeRequired`. |
| [x] | M1 | `BQC002` | `comma-unnest-drops-rows` | **On** | Syn | `Unsafe` | `FROM t, UNNEST(t.arr)` silent parent-row drop on `[]` or `NULL` arrays. |
| [x] | M1 | `BQC003` | `merge-partition-purge-trap` | **On** | Hyb | `DisplayOnly` | `MERGE` target filter in `ON` + unguarded `WHEN NOT MATCHED BY SOURCE THEN DELETE` (`error`). |
| [x] | M1 | `BQC004` | `unshielded-rollback-in-exception` | **On** | Syn | `Unsafe` | Bare `ROLLBACK TRANSACTION;` inside `EXCEPTION WHEN ERROR THEN` (HTTP 400 on OCC auto-abort). |
| [ ] | M3 | `BQC005` | `prohibited-stmt-in-transaction` | **On** | Syn | `None` | Persistent DDL or `EXPORT DATA` inside `BEGIN TRANSACTION ... COMMIT` (`error`). |
| [ ] | M3 | `BQC006` | `division-without-safe-divide` | Opt-In | Hyb | `Unsafe` | Non-constant divisor `a / b` without `NULLIF` guard -> `SAFE_DIVIDE(a, b)`. |
| [ ] | M3 | `BQC007` | `window-default-range-frame` | **On** | Syn | `DisplayOnly` | Aggregate/`LAST_VALUE` window with `ORDER BY` and no explicit `ROWS`/`RANGE` frame. |
| [ ] | M3 | `BQC008` | `float64-equality` | **On** | Hyb | `None` | `FLOAT64` compared via `=`/`!=`/`<>` or used as `GROUP BY` key. |
| [ ] | M3 | `BQC009` | `recursive-cte-union-distinct` | **On** | Syn | `Safe` | `WITH RECURSIVE` using invalid `UNION DISTINCT` instead of `UNION ALL` (`error`). |
| [x] | M1 | `BQC010` | `not-in-list-with-null` | **On** | Syn | `None` | `x NOT IN ('a', NULL)` constant `UNKNOWN` predicate (`error`). |
| [ ] | M3 | `BQC011` | `implicit-timezone-temporal` | Opt-In | Syn | `Unsafe` | `CURRENT_DATE()`, `DATE(ts)`, `EXTRACT(... FROM ts)` without explicit timezone. |
| [ ] | M3 | `BQC012` | `concat-nullable-arg` | Opt-In | Sem | `Unsafe` | `CONCAT` / `\|\|` over `ModeNullable` column without `IFNULL`. |
| [ ] | M3 | `BQC013` | `insert-without-column-list` | **On** | Hyb | `None`->`Safe` | `INSERT INTO tbl SELECT ...` without explicit target column list (`Safe` fix when resolved). |
| [ ] | M3 | `BQC014` | `unrounded-float64-output` | Opt-In | Hyb | `DisplayOnly` | Transformed `FLOAT64` projected into terminal CTAS/`CREATE VIEW` without `.ROUND(n)`. |
| [x] | M1 | `BQM001` | `ml-scaler-missing-over` | **On** | Syn | `Safe` | BQML `TRANSFORM` scalers/encoders missing mandatory `OVER ()` (`error`, `Safe` fix). |
| [x] | M1 | `BQM002` | `unbounded-ai-inference` | **On** | Hyb | `None` | `AI.GENERATE*`, `AI.EMBED`, `ML.GENERATE_*` over table without `WHERE`/`LIMIT`/partition bound (`error`). |
| [ ] | M3 | `BQM003` | `cte-inlined-ai-inference` | **On** | Syn | `None` | CTE invoking `AI.*` or `ML.PREDICT`/`ML.GENERATE_*` referenced $\ge 2$ times (`error`). |
| [ ] | M3 | `BQM004` | `ml-external-feature-transform` | Opt-In | Syn | `None` | Manual feature scaling in `CREATE MODEL` `AS` query without `TRANSFORM (...)`. |
| [ ] | M3 | `BQM005` | `materialized-view-unsupported` | **On** | Syn | `None` | Non-deterministic functions, `OVER (...)`, or `ORDER BY` in `CREATE MATERIALIZED VIEW` (`error`). |
| [x] | M1 | `BQG001` | `gql-unbounded-path-quantifier` | **On** | Syn | `DisplayOnly` | Unbounded `->*`, `->+`, `->{m,}` (or upper bound $> 10$) in `GRAPH_TABLE` (`error`). |
| [ ] | M3 | `BQG002` | `gql-missing-acyclic-guard` | **On** | Syn | `None` | Multi-hop quantified GQL path `{m, n}` ($n > 1$) lacking `ACYCLIC`/`TRAIL` or `IS_ACYCLIC(p)`. |
| [x] | M1 | `BQG003` | `gql-raw-element-return` | **On** | Syn | `DisplayOnly` | Returning bare graph node/edge variable `RETURN n` inside `GRAPH_TABLE` (`error`). |
| [ ] | M3 | `BQG004` | `gql-unused-declare-or-let` | **On** | Syn | `Unsafe` | Unreferenced script `DECLARE` variable or GQL `LET` variable. `TagUnnecessary`. |
| [ ] | M3 | `BQI001` | `prefer-qualify` | **On** | Syn | `DisplayOnly` | Outer `WHERE rn <= k` over window subquery -> `QUALIFY`. |
| [ ] | M3 | `BQI002` | `prefer-countif` | **On** | Hyb | `Safe`/`Unsafe` | `COUNT(CASE...)` -> `COUNTIF` (`Safe`); `SUM(CASE...)` -> `COUNTIF` (`Safe` grouped, `Unsafe` ungrouped). |
| [ ] | M3 | `BQI003` | `prefer-logical-agg` | **On** | Syn | `Unsafe` | `MAX/MIN(CASE WHEN p THEN 1 ELSE 0 END) = 1` -> `LOGICAL_OR` / `LOGICAL_AND`. |
| [ ] | M3 | `BQI004` | `prefer-group-by-all` | Opt-In | Hyb | `Safe`/`Unsafe` | Exhaustive `GROUP BY` ordinals/keys -> `GROUP BY ALL`. |
| [ ] | M3 | `BQI005` | `prefer-chained-calls` | Opt-In | Syn | `Safe` | Nested function pyramids (depth $\ge 3$) -> `.FN()` chains with GoogleSQL root/mid-chain parens. |
| [ ] | M3 | `BQI006` | `prefer-with-expression` | Opt-In | Syn | `DisplayOnly` | Duplicated composite subtrees ($\ge 6$ nodes via `ExprHashes`) -> inline `WITH(v AS expr, ...)`. |
| [ ] | M3 | `BQI007` | `prefer-named-window` | Opt-In | Syn | `Unsafe` | Repeated identical `OVER (...)` specs -> `WINDOW w AS (...)` after `QUALIFY`. |
| [ ] | M3 | `BQI008` | `prefer-if-over-case` | Opt-In | Syn | `Safe` | Single-branch `CASE WHEN c THEN a ELSE b END` -> `IF(c, a, b)`. |
| [ ] | M3 | `BQI009` | `pipe-prefer-extend` | **On** | Syn | `Safe` | Pipe `\|> SELECT *, expr AS alias` -> `\|> EXTEND expr AS alias`. |
| [ ] | M3 | `BQI010` | `prefer-typed-literal` | Opt-In | Syn | `Safe` | `CAST('lit' AS DATE\|TIMESTAMP\|NUMERIC\|JSON)` -> `DATE 'lit'`. |
| [ ] | M3 | `BQI011` | `legacy-sql-syntax` | **On** | Lex | `None` | Detects `#legacySQL`, `[project:dataset.table]`, or `TABLE_DATE_RANGE` (`error`). |
| [ ] | M4 | `BQN001` | `dataset-naming-layer` | Opt-In | Syn | `None` | Dataset matches `<domain>_<subdomain>_(01_lnd\|...\|08_met)`. |
| [ ] | M4 | `BQN002` | `table-naming-suffix` | Opt-In | Syn | `None` | Persistent DDL table/view ends in approved Kimball/DV2/ML suffix. |
| [ ] | M4 | `BQN003` | `column-iso11179-class-word` | Opt-In | Syn | `None` | Persistent DDL/CTAS columns end in ISO 11179 class words. |
| [ ] | M4 | `BQN004` | `class-word-type-mismatch` | Opt-In | Hyb | `None` | Column suffix contradicts declared/resolved BigQuery type (`created_dt TIMESTAMP`). |
| [x] | M1 | `BQL001` | `unused-noqa` | **On** | Lex | `Safe` | Stale suppression comment matched zero diagnostics (`Safe` removal; `TagUnnecessary`). |
| [x] | M1 | `BQL002` | `unknown-noqa-code` | **On** | Lex | `None` | Unrecognized rule code or slug in `-- noqa:`. |
| [ ] | M3 | `BQL003` | `format-drift` | Opt-In | Lex | `Safe` | Optional CLI-only bridge emitting `bqfmt` diff hunks as `Safe` edits (off in `bqpls serve`). |

---

## 6. Verification and Benchmark Gate Protocol

Every milestone pull request must pass all four deterministic checks before merge, plus quiescence-gated A/B benchmarks whenever hot-path extraction, dispatch, or caching changes:

```bash
# 1. Full race-enabled unit and integration test suite
go test -race ./...

# 2. Differential decoder equivalence & autofix/bqfmt commutation fuzzers
go test -fuzz=FuzzFlatASTDecoderEquivalence -fuzztime=30s ./internal/sqlir/
go test -fuzz=FuzzLintFixPreservesSyntaxAndFormat -fuzztime=30s ./linter/

# 3. Zero-debt Go linter gate
golangci-lint run ./...

# 4. Quiescence-gated single-core & end-to-end A/B benchmarks (verify idle CPU first!)
top -bn1 | head -n 15 && cat /proc/pressure/cpu && ps -eo pid,pcpu,comm --sort=-pcpu | head -n 10
taskset -c 2 go test -run='^$' -bench='BenchmarkASTExtract/(WrapperWalk|DebugStringArena)' -benchmem -count=10 ./internal/sqlir/
taskset -c 2 go test -run='^$' -bench='BenchmarkLinterEndToEnd' -benchmem -count=10 ./linter/
```

---

## 7. Resume Checkpoint and Next-Session Handoff

Implementation paused cleanly at **2026-11-28** between **M2.2** and **M2.3** to preserve model quota. Every completed deliverable remains uncommitted on the working tree and passes race-enabled unit tests and `golangci-lint`.

### 7.1 Verified Workspace State at Pause

| Layer / Phase | Key Packages & Files | Verification Status |
| :--- | :--- | :--- |
| **Parallel E2E Harness** | `e2e/bqlint_harness_test.go`, `e2e/bqlint_tier1..4_test.go`, `e2e/testdata/bqlint_corpus/` | Complete (`424` leaf E2E cases) |
| **M0: Foundation** | `internal/wasm/`, `internal/syntax/`, `formatter/case.go`, `internal/sqlir/`, `bqconfig/lint_config.go`, `linter/`, `internal/lintcli/`, `cmd/bqlint/` | Exit Gate passed |
| **M1: 20/80 Core (`36` Rules)** | `linter/rules/{bq_perf,bq_correctness,bq_ml,bq_graph,aliasing,references,structure,convention}.go`, `linter/testdata/rules/`, `lsp/lint_parity_test.go` | Exit Gate passed (`0` corpus warnings; CLI/LSP parity) |
| **M2.1: Multi-Pass Autofix** | `linter/fixer.go`, `linter/fix_safety.go`, `linter/fixer_test.go`, `linter/fuzz_test.go` | Exit Gate passed (`FuzzLintFixPreservesSyntaxAndFormat`) |
| **M2.2: Cache, Prewarm & CLI** | `linter/cache.go`, `linter/prepare.go`, `internal/lintcli/{runner,prewarm,reporters,diff,subcommands}.go` | Implemented & passing `-race` + `golangci-lint`; paused before dedicated multi-reviewer wave |

### 7.2 Ordered Resume Plan

Execute these steps sequentially when resuming this roadmap:

1. **Orient and verify baseline:** Run the health commands in Section 7.3 (`git status -s`, `go test -race -count=1 ./...`, and `golangci-lint run ./...`) to confirm the uncommitted checkpoint builds cleanly.
2. **Hardening & optional commit of M0–M2.2:** Review `linter/cache.go`, `linter/prepare.go`, and `internal/lintcli/{runner,prewarm,reporters,diff,subcommands}.go` for edge cases; optionally create an atomic checkpoint commit covering M0–M2.2 using the `conventional-commits` skill.
3. **Complete M2.3 (LSP 3.17, Editors & M2 Exit Gate):**
   - Extend `lsp/protocol.go` and `lsp/server.go` with `Tags`, `CodeDescription`, `Data` (`DiagnosticFixData`), `textDocument/codeAction`, `codeAction/resolve`, and `workspace/executeCommand` (`lsp/PROTOCOL.md`).
   - Update `internal/editors/assets/vscode/{extension.js,package.json}` and `internal/editors/assets/nvim/lua/bqpls/init.lua` for IDE Quick Fixes and Fix-All-on-Save.
   - Run `e2e/` LSP suites, `FuzzLintFixPreservesSyntaxAndFormat`, and quiescence-gated M2 A/B benchmarks to close Milestone M2.
4. **Execute M3 (+68 Rules -> `104` Active):** Implement remaining `31` SQLFluff rules, `11` GoogleSQL idioms (`BQI001`–`BQI011`), and `26` deep BigQuery rules, then verify `TierHybrid` monotonicity and `go generate ./linter/...`.
5. **Execute M4 (+4 Rules -> `108` Total & Scale-Out):** Implement `BQN001`–`BQN004`, `--add-noqa`, `migrate-sqlfluff`, `.pre-commit-hooks.yaml`, and the multi-instance `Isolate` / `Pool` in `/home/ff/dev/go-googlesql` with quiescence-gated multi-core benchmarks.

### 7.3 Fast Orientation Commands

Execute these checks at the start of the next session before writing new code:

```bash
git status -s
go test -race -count=1 ./...
golangci-lint run ./...
```
