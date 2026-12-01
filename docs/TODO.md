# Open Work

This file is the one list of open work in bqlang. Delivered work, measurements and the reasoning behind past decisions stay in [`bqlint-roadmap.md`](bqlint-roadmap.md) §7. When an item lands, delete it here and record it in `CHANGELOG.md`; a deferred item keeps its reason in the entry.

Items are grouped by area and ordered within each group, most urgent first. Each one ends with the condition that closes it.

## Performance

- [ ] **Editor CPU per keystroke.** Semantic tokens are now rebuilt only around an edit (`7ed55b8`, `ec72162`; roadmap §7.2), a keystroke on `BenchmarkEditorLargeDocument/stmts=3000/insert=x` taking 17.8% less time on a pinned idle P-core. The benchmark `BenchmarkEditorCorpusDocument` types into the bqlint corpus repeated to 3,042 statements (1.8 MB) whose tables have sizes, so 2,028 statements are priced; there a keystroke took 625 ms until the cost summary stopped walking the token list once per statement (`003d0ad`), and took 117 to 127 ms before v1.11.0. In v1.11.0, `updateOverlayDigest` updates incrementally (−17.5% on `BenchmarkEditorCorpusDocument`) and `BQG004` reuses prepared tokens instead of rescanning the full text (−7.3%). On `feat/todo-self-contained`, `splitProjectedStatements` now reuses scanned tokens for commented non-Jinja SQL (−15.4% `B/op` on `BenchmarkEditorCorpusDocument`), `ScriptRoutine.WithFingerprint` caches routine fingerprints across overlay replays (0 allocs/op on replay), `collectSemanticInputs` skips `collectJinjaMacroNames` when `MaskHasJinja` is absent, and `CV09` returns immediately with empty options; wall-clock A/B timings on a pinned idle P-core remain pending.

  Publishing only changed cost and diagnostics would be a protocol change that bqui should agree to, and the server side would gain little from it: on that document a full publish is 488 KB of diagnostics and 1.15 MB of cost, which the server encodes in 3.7 ms. Typing a character changes no cost entry and only the diagnostics after it on its line, while a newline moves the range of every later entry, so a delta keyed by position would still resend about half of both. Whether the change pays depends on what parsing and redrawing 1.6 MB per keystroke costs bqui, which bqui should measure before a protocol is designed.

  Done when each whole-document pass above has its pinned idle P-core A/B (or is kept with a measured reason), and bqui has reported its cost of a full publish.

  The snapshot now computes its cost summary once (`e9f80a5`, keyed by `catalog.DryRunVersion`), and a pass reads only each statement's own missed tables (`2d4f042`). The benchmark `BenchmarkEditorKeystrokeSequence` runs bqui's per-keystroke requests: the edit, a catalog update, diagnostics, cost, code lenses and the outline. The pinned A/B of 2026-11-29 (roadmap §7.2) measured `2d4f042` at −67.5% on that sequence at 3,000 statements, and no significant change for `e590e2a`, `349f3d9` and `e9f80a5`. The outline gain of `e590e2a` stays unmeasured, because the sequence's catalog update re-analyzes every statement that missed a table and that re-analysis dominated the sequence before `2d4f042`. `BenchmarkEditorKeystrokeSequence` now includes a `no-catalog-update` variant ready to run on `e590e2a^` and `e590e2a` once the host is quiet.

  The CPU gains of the profiling pass that removed whole-document work from per-request paths (`2c9e1d2` through `6ae5684`) are measured in roadmap §7.2.

  Done when each step has an A/B on a pinned idle P-core.
- [ ] **Cross the WASM boundary less often (to investigate).** Profiles on 2026-11-29 found two places where much of the time goes to moving a parse tree out of the WASM module rather than to parsing it:
  1. The linter builds its flat tree (`sqlir.ExtractFlatASTLocked`) from the text that `ASTNodeBase.DebugString` writes inside the module. That took 28% of `LinterEndToEnd/all` on the typical, script50 and wide500 inputs, 21% in `DebugString` alone, against 48.5% for the parse.
  2. The formatter asks the module about one node at a time: `GetLocationString` took 17.9% of `BenchmarkFormatComplexQuery` and `BenchmarkFormatLargeScript`, `Child` 16.7% and `Parent` 10.1%, against 20.4% for `ParseScript`. Each call encodes a protobuf request and returns a new Go wrapper, so repeated questions about one node are not cached, and the location tracker (`newStartLocationTracker`) walks every node once more before printing starts.

  The formatter's tree navigation is done: one walk per run records every node's range, kind, parent and children in `treeCache` (`formatter/treecache.go`, keyed by the node's WASM address, which reflection reads from go-googlesql's unexported handle field), and each node's parentheses and precedence decision is kept. On `BenchmarkFormatLargeScript`'s input that took the crossings from 63,320 to 34,590 per run and the instructions from 392 to 293 million, with the golden tests unchanged, and the time per run by 22% to 25% on a pinned idle P-core. In v1.11.0, `treeCache` MRU/layout tuning trimmed another 3.9% on complex and large formatting, and Go-side `DebugString` decoding plus zero-alloc Merkle hashing cut `sqlir` decoder allocations by 82% to 95%. Still open:
  - for the linter, a compact binary export of the tree in one call, which needs a change in go-googlesql;
  - for the formatter, about one `GetLocationString`, `NumChildren` and `Child` call per node, 1,380 `Parenthesized` calls, about 1,200 `Lhs` and `Rhs` calls that each resolve their type, and the select-list getters; a bulk child-and-location call in go-googlesql would remove most of them.

  Done when the linter's export and the formatter's remaining getters are each either kept with a pinned A/B, with the golden and corpus tests unchanged, or dropped with its measured reason.
- [ ] **Pre-filters for rules that have none.** Statement and script rules now honor `RequiredKinds`, and RF02, BQP007, BQP021, AL08, ST06, BQC005 and BQM004 have pre-filters (`3106271`, `9a08da3`, `c6ef7fa`; roadmap §7.2): with every rule on, the rule phase runs 5.7% fewer instructions on the corpus and findings are unchanged. Custom `loadNamingOptions` configurations are now cached in a bounded 512-entry cache (0 allocs/op on cache hits), and `BQI006` and `BQC011` carry zero-allocation early exits, cutting `BenchmarkLinterEndToEnd/all` allocations by 7.4% to 16.9% while `TestPrefiltersKeepFindings` passes unchanged. Done when a pinned idle P-core A/B on `BenchmarkLinterEndToEnd/all` measures the wall-clock effect.

## Test hygiene

- [ ] **Intermittent `internal/analysis` failure under `-race`.** On 2026-11-29, `go test -race -count=1 ./internal/analysis/` failed once in 14 runs on a host saturated by other sessions; the 13 others passed, and its output was not kept. A later full run failed in `TestBacktickQualifiedTableColdAsyncFetchCompletion`, from a race between a background fetch and completion's retry, fixed in `64d6119`; the first failure may have been the same one. Done when a failing run's output names the test and the cause is fixed, or 50 consecutive runs on a quiet host pass:

  ```bash
  for i in $(seq 50); do go test -race -count=1 ./internal/analysis/ > run$i.txt 2>&1 || { echo "run $i failed"; break; }; done
  ```

## Requested by bqui

- [ ] **bqui sends `omitColumns`.** v1.7.0 ships the request parameter `omitColumns` of `bqpls/documentTables` and a reply bound of 20,000 columns and 8 MiB of column names and descriptions (`lsp/PROTOCOL.md` §3.5). Done when bqui's Workbooks sidebar sends `omitColumns`.
- [ ] **bqui adopts the Settings window API.** bqui's Settings window (planned 2026-11-29 in bqui `docs/settings-window.md`) has User, Library and Workbook tabs, one per configuration file, and needs four pieces (`docs/config.md` §3 and §8):
  - `bqconfig.Schema()`, one entry per key with a title, a description, a kind, enum values, a minimum, a default and a combine rule, and `Setting.Validate`, which checks a value through the decoder. The `[lint]` JSON Schema takes its descriptions from it and is unchanged.
  - `Loader.Explain(filename, billingProject)`, the effective value of each key and the file that supplied it.
  - `CheckFile(path, data)`, every problem of one file with its key, line and column.
  - `bqconfig.MaxFileBytes`, the exported 1 MiB limit.

  v1.8.0 ships them. Done when bqui's writes use `MaxFileBytes`. A selector that names no rule, such as `select = ["NOPE"]`, passes `Validate` and `CheckFile`, because the decoder does not see the rule registry; `bqlint` reports it at run time.
- [ ] **Tables of a statement that does not parse.** `DocumentTables` (`internal/analysis/document_tables.go`) now falls back to scanning tokens after `FROM`, `JOIN`, and `TABLE` (skipping scoped CTEs, script temp tables, TVFs, `EXTRACT`/`TRIM`/`SUBSTRING` `FROM`, and DDL `TABLE` targets) to emit read tables with their statement index when a statement fails to parse (`lsp/PROTOCOL.md` §3.5). Done when bqui drops its client-side scan (`compose.QueryRefs`).

## Pending verification in bqui

These checks run in the bqui repository against a release after `v1.3.0`.

- [ ] **Completion `textEdit`.** bqui's smoke harness has not yet run the typed-prefix fix (`bc7d02b`).
- [ ] **WASM memory bound.** bqui's `make vm-profile` should confirm that parser memory levels off after `6fa11bf`.

## Deferred

- **Callers of a function whose `CREATE` fails.** Such a function, without a `RETURNS` type, is opaque to its callers: its result type cannot be inferred from a body that does not analyze. BigQuery rejects the script at that `CREATE`, which is reported, and a caller's errors outside the clauses where the placeholder type can cause them are reported too, as for `ANY TYPE` functions.
- **Per-statement lint cache.** The LSP engine could key each statement's findings on a hash of its text, so a keystroke re-lints only the edited statement. The gain is small. In `BenchmarkEditorLargeDocument`, statement rules take about 3 of 34 ms per keystroke at 3,000 statements, and all lint work takes about 10 ms. The key would also have to cover the resolved rule table, the catalog generation and the script context (temp tables, declared variables). Whole-file lexical rules, script rules, Jinja branch rules and suppression filtering would still run on every keystroke. A key built from the parsed AST is rejected for three reasons: it needs the parse it would save, it ignores the tokens and comments that lexical rules and `noqa` read, and it leaves cached offsets wrong after whitespace edits.
- **Statement-cache key that ignores indentation.** bqui deferred this key because it conflicts with lint rules that read indentation.
- **SIMD through `simd/archsimd`.** Go 1.27's vector package builds only with `GOEXPERIMENT=simd`, only on amd64, and its API may still change. bqlang is a library that bqui and `go install` users build with default settings, so the package would need a build tag and a fallback, and those default builds would never use it. Word-at-a-time code on `uint64` works in every build. Where bqlint and bqfmt spend most of their time, 57–77% in a 2026-11-29 profile, is the WASM parser and analyzer, which our code cannot vectorize; `runtime.memmove` (6–10%) already uses AVX.
- **Skipping template and comment handling for files that have neither.** The formatter's `extensions.ExtractAll` runs the gocc lexer and parser on every input, and `syntax.ProjectSQL` analyzes blocks and copies the document even when the scanner's mask has neither `MaskHasJinja` nor `MaskHasComment`. A check for the markers that open a comment or template (`--`, `#`, `//`, `/*`, `{%`, `{{`, `{#`) could skip both. In profiles on 2026-11-29 they took 1.2% of formatting and 2.5% of an editor keystroke, and all 61 `.sql` files in the repository have comments or Jinja, so the check would almost never fire on real files. The scanner's mask already lets `ASTDispatcher.PruneStatement` skip rules per statement.
- **`ML.PREDICT` on model types other than regression, classification, k-means and PCA.** Their output stays approximated, each for a reason BigQuery confirmed on 2026-11-30. ARIMA_PLUS is rejected by `ML.PREDICT`, which says to use `ML.FORECAST`. Matrix factorization needs a reservation to train. An autoencoder's CREATE MODEL asked for about 250 MiB more than every billing cap tried, up to 1 GiB, so its schema is unconfirmed; the reference page gives `latent_col_<i>` INT64. Imported models (TensorFlow, TFLite, ONNX, XGBoost) need model files in Cloud Storage and their output is the file's, and remote models need a connection and return the endpoint's fields. A possible follow-up is a lint rule for `ML.PREDICT` on an ARIMA model, or for `keep_original_columns` on a model other than PCA.
