# Configuration: `.bqlang/config.toml`

Every bqlang tool (`bqfmt`, `bqlint`, `bqpls`) and the bqui desktop app read one configuration format, a `config.toml` inside a `bqlang` folder. A query is governed by the nearest `.bqlang/config.toml` above it, or by your user file when no folder file exists. Each tool reads only the sections it needs. Labels add up across levels, and the strictest `max_bytes_billed` wins.

This document specifies file locations, discovery, the schema, how values combine, caching, and the migration from `.bqfmt.toml`. Package `bqconfig` implements it.

## 1. Core specification

**Files.** Two kinds of file share one schema and one layout, `bqlang/config.toml`:

| File | Location | Purpose |
| :--- | :--- | :--- |
| Folder file | `.bqlang/config.toml` in any folder (repository, bqui library, workbook) | How the SQL below that folder is formatted, linted, costed and labelled. Committed with the SQL. |
| User file | `os.UserConfigDir()/bqlang/config.toml`; on macOS `~/Library/Application Support/bqlang/config.toml`, on Linux `~/.config/bqlang/config.toml` | Your defaults, your labels and limit, and app settings under `[ui]`. |

The `.bqlang` folder has room for files that travel with the SQL besides `config.toml`; bqui plans editor snippets under `.bqlang/snippets/`. Keybindings belong to a person and live only in the user folder.

The environment variable `BQLANG_USER_CONFIG` overrides the user file path. An empty value disables the user file, which tests and CI use for isolation.

**One rule per kind of value.**

| Values | Source |
| :--- | :--- |
| `[format]`, `[lint]`, `[cost]` except `max_bytes_billed` | The nearest folder file with its `extends` chain. If no folder file exists, the user file. Unset keys take built-in defaults. |
| `[labels]`, `[billing_labels.<project>]` | All levels add up; the more specific level wins a key. |
| `[cost] max_bytes_billed` | The lowest value across the user file and the folder chain. |
| `[ui]` | The user file only. A `[ui]` table in a folder file produces a warning and is ignored. |

**Invariants.**

1. Two folders with identical `.bqlang/config.toml` chains format and lint identically on every machine for `[format]` and `[lint]`, because the user file never fills gaps in a folder file. bqui, a local `bqfmt` and CI agree.
2. No folder file can raise the byte limit set in the user file.
3. Discovery never reads a file owned by another user.
4. A cached result is reused only while every file and directory it depends on has the same `stat(2)` identity.

**Rejected names.** A plain `bqlang.toml` or `.bq.toml` next to the SQL left no room for snippets without a second name, and `.bq` suggests that Google's `bq` CLI reads the file and enforces its byte limit, which it does not.

**Rejected alternatives.** A key-by-key cascade across all ancestor files made a personal default (say `soft_max_cols = 80`) leak into a repository and break `bqfmt --check` in CI. A `root = true` marker fixed that leak but was opaque to users. Section-level merging surprised users who set one key in a child file and lost the parent's siblings. Explicit `extends` replaces all three.

## 2. Discovery

For a SQL file at path `P`, `bqconfig` checks each directory `D` from `dir(P)` upward for `D/.bqlang/config.toml`, and stops at the first directory that has one. A `.bqlang` folder without `config.toml` (holding only snippets, say) does not stop the walk.

- **Inside the home directory**, the walk covers directories strictly below `$HOME`. The home directory itself is never checked, so `~/.bqlang/` is never read and the user file is the only personal file.
- **Outside the home directory**, the walk stops at the mount boundary, where `st_dev` changes, or at `/`. This boundary avoids slow `stat` calls on network mounts.
- **Ownership.** On Unix a candidate whose `st_uid` differs from `getuid()` is skipped with a warning. The rule follows Git's response to CVE-2022-24765, where a planted file in a shared parent directory influenced other users.
- **Text without a path** (stdin, unsaved buffers, bqui job documents) is resolved as if it were a file in a directory the caller chooses: the working directory for the CLIs, the library root for bqui.
- **An explicit `-config <path>`** flag replaces discovery for every input file. The user file still supplies labels, limits and `[ui]`.

## 3. Schema

```toml
extends = ".."                        # optional: a folder, or a file
unset = ["labels.client"]             # optional, dotted paths

[format]                              # bqfmt options; see README "bqfmt"
keyword_style = "UPPER_CASE"
soft_max_cols = 100

[[format.styles]]                     # optional overlays, first match wins
name = "dbt"
include = "models/**/*.sql"           # or: regex = "..."
[format.styles.options]
indentation = 4

[lint]                                # bqlint rule selection; see docs/bqlint-roadmap.md
select = ["DEFAULT"]
[lint.severity]
BQP001 = "error"

[cost]
warn_above = "1 TB"                   # a size, or a dollar amount such as "$5"
severity = "warning"                  # severity of the over-threshold diagnostic
price_per_tib = 6.25                  # price per 2^40 bytes in currency_symbol, on-demand
currency_symbol = "$"                 # label prepended to formatted cost estimates
max_bytes_billed = "50 GB"            # bqui refuses to run above this

[labels]
team = "growth"
analysis = "{folder}"

[billing_labels.acme-prod]            # added when the job is billed to acme-prod
cost_center = "cc-1234"

[ui]                                  # user file only; validated by bqui
theme = "Solarized"
```

**Strictness.** Each tool decodes the sections it reads and rejects unknown keys with the file and the dotted key path. Package `bqconfig` reserves every top-level name above, so a `bqfmt` run accepts a file that contains `[ui]`, and a misspelled `[fromat]` is an error in every tool.

**Relative paths.** In a folder file, relative paths (`extends`, style globs, `[lint]` globs) resolve against the folder that holds `.bqlang`, the same folder the SQL paths are relative to. In the user file and in an explicit `-config` file they resolve against the file's own directory.

**Format styles.** Keys in `[format]` form the base options. Each `[[format.styles]]` entry overlays its `options` on the base for files matching `include` (a doublestar glob) or `regex`, both relative paths as above. The first matching style wins; files that match none use the base.

**Rule selectors.** The `[lint]` lists `select`, `extend_select`, `ignore`, `extend_ignore`, `fixable` and `unfixable`, and the lists in `per_file_ignores`, take rule selectors. A selector is a rule code (`BQP001`), a slug, a domain prefix (`BQP`), `ALL`, `DEFAULT`, or a rule set whose name starts with `@`. A rule set holds the rules that share a property in the rule registry, such as needing no table schemas. The [rule reference](rules/README.md#rule-sets) lists each set and its size, and each rule page lists the sets the rule belongs to. A rule set is matched rule by rule like any other selector, so it follows the usual order: `select = ["@ast-only"]` with `ignore = ["@fixable"]` enables the AST-tier rules that have no fix, and `select = ["@no-catalog"]` enables every rule that works without table schemas. The command-line flags `-select`, `-ignore` and their variants accept rule sets too. A rule set cannot be a `[lint.severity]` key, and an unknown `@` name is an error.

**`[lint]` keys.** Section `[lint]` accepts 22 keys in total:
- Rule selection and fixes: `enabled` (`true`), `resolve` (`false` | `true` | `"auto"`), `select` (`["DEFAULT"]`), `extend_select` (`[]`), `ignore` (`[]`), `extend_ignore` (`[]`), `fixable` (`["ALL"]`), `unfixable` (`[]`), `unsafe_fixes` (`false`), `format_after_fix` (`"auto"` | `true` | `false`), `max_fix_iterations` (`32`), `fail_on` (`"warning"`), and `preview` (`false`).
- File discovery and cache: `respect_gitignore` (`true`), `exclude` (`[]`), `extend_exclude` (`[]`), `cache` (`true`), `cache_dir` (`""`, OS user cache dir), and `cache_max_mb` (`256`).
- Nested tables: `[lint.severity]` (per-code, slug, alias, prefix, or `ALL` severity overrides), `[lint.per_file_ignores]` (glob-to-selector lists), and `[lint.rules.<rule>]` (rule-specific options).

**Every key in code.** The function `bqconfig.Schema()` lists each key above with a title, a one-sentence description, its kind (bool, int, float, size, size or money, string, enum, bool or enum, string list, rule selectors, globs, string map, or complex), its enum values, minimum and default, and how levels combine it (nearest file, adding up, strictest, or the file itself). The method `Setting.Validate` checks one value through the decoder's own code and returns the decoder's message without the file name. The tables `[[format.styles]]`, `[lint.severity]`, `[lint.per_file_ignores]`, `[lint.rules.<rule>]` and `[billing_labels.<project>]` are complex and have entries for search only; `[ui]` has none. The `[lint]` descriptions of `docs/schemas/bqlang-lint.schema.json` come from this list. Rule selectors are checked against the rule registry by `bqlint`, not by the decoder, so `Validate` accepts an unknown rule code.

**Sizes and money.** Sizes accept decimal and binary units (`"500 MB"`, `"1.5 TiB"`, `"1024"`). The key `warn_above` takes either a size or a dollar amount with a leading `$`.

## 4. Combining values

**`extends`.** A file may name one parent with a relative or absolute path; `~/` expands to the home directory. A path that names a folder means that folder's `.bqlang/config.toml` (or `config.toml` when it names a `.bqlang` folder), so `extends = "../shared"` reuses the settings of `../shared`. The chain is resolved parent first. A cycle, a chain deeper than 8 files, a missing target and a target owned by another user are errors. Within a chain:

- tables merge key by key, so a child that sets one `[format]` key keeps the parent's other keys;
- arrays and scalars replace;
- `[lint]` merges through `MergeLintHierarchy`, which rebases the parent's directory-relative `exclude` and `per_file_ignores` globs onto the child's directory.

**`unset`.** Each entry removes a key that less specific levels set, so the built-in default or nothing applies. A file's `unset` applies to the result of its parent chain before the file's own keys, so a file can unset a key and set it again in one place. Valid entries name a known setting (`format.soft_max_cols`), a lint map key (`lint.severity.BQP001`), a label (`labels.client`) or a billing label (`billing_labels.acme-prod.env`). An unknown setting path is an error. Unsetting a label that no level set is a no-op. An `unset` of `cost.max_bytes_billed` removes only the folder chain's value; the user file's limit still applies.

**Labels.** For a job billed to project `B`, the effective labels are built in this order, each step overriding keys of the previous one:

1. `[labels]` from the user file;
2. `[billing_labels.B]` from the user file, then from the folder chain;
3. `[labels]` from the folder chain, after the chain's `unset` entries;
4. `SET @@query_label` statements in the SQL, which BigQuery applies itself.

Label keys must start with a lowercase letter and contain only lowercase letters, digits, `_` and `-`, at most 63 characters. Values follow the same character set and may be empty, since BigQuery treats a key with an empty value as a tag. The placeholder `{folder}` expands to the base name of the query's directory and `{file}` to the query's file name without its SQL suffix. bqconfig lowercases placeholder expansions, replaces other characters with `_` and truncates the result to 63 characters. Any other `{...}` is an error. More than 64 effective labels is an error at run time.

## 5. Caching

The type `bqconfig.Loader` caches two maps in memory, guarded by one mutex:

| Map | Key → value | Valid while |
| :--- | :--- | :--- |
| Directory map | directory → its config path, or none | each directory the walk visited, and its `.bqlang` folder when one exists, keeps its stat identity; a `.bqlang` folder appearing or disappearing invalidates the entry |
| File map | config path → that file merged over its `extends` chain | each file in the chain keeps its `mtime`, `ctime`, size, inode and device |

The user file is one more file-map entry. Combining a folder chain with the user file and a billing project is not cached; it merges two small maps per call.

A directory's `mtime` changes when an entry is created, removed or renamed, which detects a new or deleted `.bqlang` folder. Creating `config.toml` inside an existing `.bqlang` changes only that folder's `mtime`, which is why the directory map records it too. File checks compare every field separately. A single "newest timestamp" summary would miss a file restored to an older copy, because `mtime` can move backwards. The `ctime` field catches `cp -p` and `rsync -t`, which set `mtime` back but cannot set `ctime`.

**Racy entries.** A file whose `mtime` falls within 2 s of the moment it was parsed is marked racy. The next lookup rereads it and compares a SHA-256 of the bytes before trusting the entry, following Git's racy-index rule for coarse timestamps (HFS+ 1 s, FAT 2 s).

Checks run only when a caller asks for a configuration. No goroutine watches the file system. bqui and its in-process `bqpls` share one `Loader` through `lsp.ServerOptions.Loader`, so both parse each file once.

**Open documents in `bqpls`.** `bqpls` resolves a document's configuration when the document opens and keeps it, so a file edited by another program needs a signal. Three signals re-resolve every open document:

1. `textDocument/didSave` of a configuration file open in the client;
2. `workspace/didChangeWatchedFiles` for a configuration file. When the client supports dynamic registration, `bqpls` registers watchers for `**/.bqlang/config.toml`, the user file and the `-config` file after `initialized`;
3. the `bqpls/reloadConfig` notification, for clients that cannot watch files. bqui sends it whenever it comes to the front.

## 6. Settings that are not in the file

Execution context and implementation knobs stay out of the configuration file:

| Former `[lsp]` key | Now |
| :--- | :--- |
| `default_project`, `default_dataset` | bqui: the billing project picker and query context. CLIs: `-project`, `-dataset`, then gcloud's configured project. |
| `schema_dirs` | Editor client settings (`bqpls.schemaDirs` / `schema_dirs`) and CLI `-schema-dir` flag. |
| `bigquery_api_enabled`, `gcloud_path` | Editor client settings and CLI flags. |
| `cache_dir`, `cache_ttl_seconds`, `project_cache_ttl_seconds`, `semantic_recheck_after_seconds`, `external_information_schema_columns_id`, `external_information_schema_columns_partition`, `external_information_schema_partitions_id`, `external_information_schema_partitions_partition` | Editor client settings. bqui exposes "refresh table schemas after". |
| `cost_estimation_enabled`, `cost_codelens_enabled`, `cost_status_bar_enabled`, `cost_hover_enabled`, `cost_dry_run_debounce_ms`, `diagnostics_enabled` | Editor client settings. |
| `require_partition_filter_severity`, `missing_partition_filter_severity`, `clustering_filter_severity` | `[lint.severity]` codes `BQP001`, `BQP002`, `BQP003`. |
| `cost_warning_threshold_bytes`, `cost_warning_threshold_usd`, `cost_diagnostic_severity`, `cost_price_per_tib_usd`, `cost_currency_symbol` | `[cost] warn_above`, `severity`, `price_per_tib`, `currency_symbol`. |

**Catalog cache lifetime.** Probed view partitioning (`catalog/view_probe.go`) lives on each view's metadata entry in `cache.db`, so it survives restarts for the project's effective TTL (`cache_ttl_seconds`, extended by `project_cache_ttl_seconds` when configured). Raising `project_cache_ttl_seconds` keeps both view schemas and discovered view partitioning longer for that project. An explicit refresh (`Store.RefreshTable` or `Store.RefreshAll`) replaces cached metadata with a fresh `tables.get` response, which drops prior probed partitioning until the view is probed again. When `external_information_schema_columns_id` is configured, `catalog.Store` ingests that external `INFORMATION_SCHEMA.COLUMNS` snapshot once per `cache_ttl_seconds` (persisted in `cache.db` under `external_metadata_state` and `external_table_metadata`, keyed by table ID and `external_information_schema_columns_partition`), applies its partition and clustering metadata to tables and views ahead of `tables.get`, earlier cache entries and view probe heuristics, and reloads it on the next lookup after `Store.RefreshAll`. With the catalog index's INFORMATION_SCHEMA setting on, regional `INFORMATION_SCHEMA.COLUMNS` results, which are current, rank above the snapshot (`docs/view-partition-discovery.md`). On-demand latest-partition lookups (`Store.LatestPartition`) use a separate 6-hour lifetime in memory and `cache.db`, independent of `cache_ttl_seconds`.

**Partitions snapshot.** `external_information_schema_partitions_id` names a table or view holding a copy of `INFORMATION_SCHEMA.PARTITIONS` across projects, and `external_information_schema_partitions_partition` its optional snapshot partition column. They follow the format and checks of the two `columns` options above. `catalog.Store` does not read them: they carry the snapshot's name to clients such as bqui, which list the partitions of base tables that an authorized view hides from the caller.

**Stale metadata recheck.** When a statement produces an unsuppressed `semantic` error and the same error remains 2 s after the last edit, `bqpls` rechecks each table the statement reads whose cached schema is at least `semantic_recheck_after_seconds` old (default `60`; `0` disables automatic rechecks). Each table is rechecked at most once per threshold window even if its schema stays unchanged, and each analysis pass rechecks at most 16 tables. Static tables from `schema_dirs` or `Store.PutTable` are never rechecked. When `bigquery_api_enabled` is `false`, a recheck drops only the in-memory entry so open documents re-read `cache.db`, as `Store.RefreshTable` does. If the asynchronous fetch queue is full, the pass skips the remaining tables and logs at debug level.

The `bqlint` cache keys `cache`, `cache_dir`, and `cache_max_mb` are supported in `[lint]` (both folder files and the user file), and CLI flags `-cache` / `-no-cache` and `-cache-dir` override them per run.

The base of SARIF paths is a flag, not a key, because it depends on where a report is read, not on the repository. A SARIF report gives each file as a path relative to `%SRCROOT%`, and by default defines `%SRCROOT%` in `run.originalUriBaseIds` as the working directory, so a local viewer can open the files. That entry records an absolute local path, such as a home directory, in every report. The flag `-sarif-base-uri <value>` of `bqlint -format sarif` changes it:

| Value | `originalUriBaseIds["%SRCROOT%"]` |
| :--- | :--- |
| (unset) | the working directory, as a `file://` URI |
| `none` | left out; the consumer must supply `%SRCROOT%`, such as the checkout it uploads the report from |
| an absolute path, such as `/src` | that directory, for a report read where the checkout sits elsewhere (a container) |
| an absolute URI, such as `https://github.com/org/repo/blob/main/` | that URI, so file links open the repository on the web |

The default stays the working directory, so a viewer on the same machine can open the files without being told where the checkout is. Relative paths, a query or a fragment are rejected; a trailing `/` is added when missing.

## 7. Migrating from `.bqfmt.toml`

Runtime discovery and loading no longer read `.bqfmt.toml`. Existing repositories can convert an old `.bqfmt.toml` in place with `bqfmt config migrate [dir]`, which calls `bqconfig.MigrateLegacy` to write `.bqlang/config.toml` and rename the original to `.bqfmt.toml.bak`. A `config.toml` that contains `[lsp]` is an error pointing to section 6.

The ancestor-wide `[lint]` cascade in the bqlint M0 work in progress is replaced by section 4: the nearest file decides, and inheritance needs `extends`.

## 8. Consumers

- **`bqfmt`** reads `[format]`.
- **`bqlint`** reads `[lint]` and `[format]` for fixes.
- **`bqpls`** reads `[format]`, `[lint]` and `[cost]` per document, and its catalog store key covers only what changes catalog contents (online or offline, credentials).
- **bqui** reads everything: `[format]` for ⇧⌘F and view SQL, `[labels]`, `[billing_labels]` and `max_bytes_billed` for runs, and `[ui]` for the editor, the grid and the theme. Its Settings window and app menu open the user file in the default editor; edits apply when bqui comes back to the front.
- **A settings form** builds its rows from `Schema()`, marks each row's source with `Loader.Explain(filename, billingProject)`, and checks a file before saving it with `CheckFile(path, data)`:
  - `Explain` resolves like `ConfigFor`, from the same cache, and returns by schema path the effective value and the file that supplied it, `""` for the built-in default. A key decided by a matching `[[format.styles]]` overlay reports the file that set the styles, and `max_bytes_billed` reports the file of the strictest limit, the user file on a tie. Labels are reported per key, as `labels.<key>`, for the given billing project, in the order of section 4.
  - `CheckFile` runs the strict decode of one file without following `extends` and returns every problem with a message, a dotted key and a 1-based line and column: syntax errors, unknown keys, invalid values, invalid `unset` entries, and, as warnings the loader also only warns about, `[ui]` in a folder file and an invalid `[cost] currency_symbol` (which falls back to `"$"`).
  - An app that writes configuration files refuses one larger than `bqconfig.MaxFileBytes` (1 MiB), as the loader does.

## 9. In-file directives (`-- bqlang:`)

A SQL file can override `.bqlang/config.toml` settings and control formatting or linting with `-- bqlang:` comments (also accepted inside `#`, `//`, `/* ... */`, and Jinja `{# ... #}` comments; the prefix is case-insensitive). Package `internal/directives` parses the comments, and `LoadedConfig.ResolveDirectives` applies the overrides onto a cloned configuration so `bqfmt`, `bqlint`, `bqpls`, and `bqui` read the same effective values.

**Scoping.** Placement relative to top-level statements decides scope:

| Placement | Scope |
| :--- | :--- |
| Leading comment block at top of file (ignoring leading blank lines) | Entire file (`ScopeFileHeader`). A directive on line 1 followed by `SELECT` on line 2 applies to the whole file. |
| Trailing comment block after the last statement | Entire file (`ScopeFileFooter`). |
| Directive block directly preceding statement 1, separated from an earlier header comment block by at least one blank line | Statement 1 only (`ScopeStatement`). `bqfmt` preserves the blank line above the directive block. |
| Directive block between two statements with no blank line before the following statement | That following statement only (`ScopeStatement`). `bqfmt` inserts a blank line before the directive block. |
| Standalone directive between statements with a blank line after it, or inside/inline on a statement | Rejected for config overrides and `format skip`; `BQL004` reports the placement error. |

When the same key appears in both the header and the footer, the later line wins. Statement-scoped directives overlay the file-level result for that statement alone.

**Configuration overrides.** Assignments reuse the dotted paths of `bqconfig.Schema()` (`key = value`, comma-separated on one line or stacked across consecutive comment lines, with optional trailing explanations after `--`, `//`, `#`, `(`, or `reason=`):

```sql
-- bqlang: format.identifier_style = AS_IS, format.soft_max_cols = 100
-- bqlang: cost.warn_above = "10 TB", cost.max_bytes_billed = "50 GB"
-- bqlang: lint.extend_ignore = [BQP004, CV04], lint.severity.BQP001 = off
-- bqlang: labels.team = growth
```

- **Allowed keys:** every scalar/enum `format.*` option, `lint.enabled`, `lint.resolve`, `lint.select`, `lint.extend_select`, `lint.ignore`, `lint.extend_ignore`, `lint.fixable`, `lint.unfixable`, `lint.unsafe_fixes`, `lint.format_after_fix`, `lint.preview`, `lint.fail_on`, `lint.severity.<rule>`, `lint.rules.<rule>.<option>`, every `cost.*` key (`cost.max_bytes_billed` overrides the resolved cap for that file or statement), and `labels.<key>` (layered after folder `[labels]` and before SQL `SET @@query_label`).
- **Disallowed keys:** `extends`, `unset`, `format.styles`, `billing_labels.*`, `[ui]`, and machine/discovery keys (`lint.cache*`, `lint.exclude*`, `lint.respect_gitignore`, `lint.per_file_ignores`, `lint.max_fix_iterations`).

**Format and lint control verbs.**

- `-- bqlang: format skip`: skips formatting the whole file (header/footer) or one statement (statement-scoped).
- `-- bqlang: format off` / `-- bqlang: format on`: preserves top-level statements verbatim between the two comments, including internal comments, whitespace, and semicolons.
- `-- bqlang: lint skip`, `lint ignore=CODES`, `lint disable=CODES`, `lint enable=CODES`, and `lint ignore-next-line [CODES]`: unified aliases for `-- bqlint:` directives. Inline `-- noqa` and `-- bqlint:` remain supported.

**Validation and editor assistance.** Invalid, unknown, disallowed, misplaced, or unmatched directives produce `BQL004` (`invalid-directive`) warnings in `bqlint` and `bqpls`. In `bqfmt`, invalid `format.*` overrides emit a warning on `stderr` and fall back to `.bqlang/config.toml` rather than aborting formatting. The `bqpls` language server provides completion, hover documentation, live config overlay (completion casing and cost thresholds), and minimal directive highlighting (`bqlang:`/`bqlint:`/`noqa` as `macro`, verbs and keys as `property`, values kept as `comment`).

## Appendix A: verification

Tests build directory trees under `t.TempDir()` with an injected home directory and user file.

| Area | Cases |
| :--- | :--- |
| Discovery | nearest file wins; walk stops below home; mount boundary; foreign owner skipped; `.bqfmt.toml` ignored; explicit `-config`; `.bqlang` without `config.toml` |
| `extends` | key merge; array replace; glob rebasing; cycle; depth 9; missing target; folder target |
| `unset` | inherited key; label; billing label; unknown path; limit stays |
| Labels | the four-step order; placeholder sanitizing; invalid key; 65 labels |
| Cache | in-place edit; save by rename; `cp -p` of an older copy; new file in a visited directory; `config.toml` added to an existing `.bqlang`; deletion; racy rewrite within 2 s |
| `bqpls` | reload on `bqpls/reloadConfig` and on a watched-file event; no reload for other files; watcher registration only with client support |
| Legacy | every `formatter/testdata/*.toml` yields identical `PrintOptions`; `[lsp]` severities map to `BQP001`–`BQP003` |
| Schema | one entry per decoder key and no other; every entry, enum value and minimum decodes; a file of every default decodes to the decoder's defaults |
| `Explain` | folder file hiding the user file's `[format]`; a key two files up an `extends` chain; an `unset` key; the strictest limit; a billing label over a user label; a style overlay |
| `CheckFile` | each problem kind at its line; every problem of a file; valid files give none and invalid ones at least one; a file at and past `MaxFileBytes` |

**Pending measurement.** A cold resolve (walk and parse), a warm resolve (checks only) and a SQLite open plus lookup, at depths 5 and 20, decide whether a persistent cache is worth building. Run on an idle host:

```bash
taskset -c <idle P-core> go test ./bqconfig -run '^$' -bench 'Resolve' -benchmem -count 10 | benchstat -
```
