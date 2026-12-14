# bqpls Custom LSP Protocol Reference

This specification defines the custom JSON-RPC 2.0 methods, client configuration payloads, and semantic token legend exposed by `github.com/paulourio/bqlang/lsp` on top of LSP 3.17. All positions and ranges use 0-based UTF-16 line and character offsets as defined by LSP 3.17.

Request IDs can occupy up to 128 KiB in the incoming JSON, including string quotes. For larger IDs the server returns an invalid request error with a null ID. If the synchronization queue fills and the server cannot retain a document change, it ends the session. The client must reconnect and reopen its documents with the current text.

## 1. Capability Advertisement

In the `initialize` response, `bqpls` advertises custom request support under `capabilities.experimental` and its semantic token legend under `capabilities.semanticTokensProvider.legend`:

```json
{
  "capabilities": {
    "hoverProvider": true,
    "inlineCompletionProvider": true,
    "codeActionProvider": {
      "codeActionKinds": ["quickfix", "source.fixAll", "source.fixAll.bqpls"],
      "resolveProvider": true
    },
    "executeCommandProvider": {
      "commands": [
        "bqpls.applyFixAll",
        "bqpls.explainRule",
        "bqpls.refreshTable",
        "bqpls.refreshCatalog"
      ]
    },
    "semanticTokensProvider": {
      "legend": {
        "tokenTypes": [
          "namespace", "class", "function", "variable", "property",
          "parameter", "keyword", "type", "string", "number",
          "comment", "operator", "macro", "enumMember"
        ],
        "tokenModifiers": [
          "declaration", "readonly", "defaultLibrary",
          "partitioned", "clustered", "pseudo", "modification"
        ]
      },
      "range": true,
      "full": { "delta": true }
    },
    "experimental": {
      "bqplsStatements": true,
      "bqplsDocumentTables": true,
      "bqplsCatalogSearch": true
    }
  }
}
```

## 2. Client Settings (`initializationOptions` and `workspace/didChangeConfiguration`)

Both `initialize.initializationOptions` and `workspace/didChangeConfiguration.settings` accept a JSON object containing editor and catalog settings. Keys are accepted in either `snake_case` or `camelCase`, and may optionally be wrapped inside a top-level `"bqpls"` or `"lsp"` object. Unrecognized keys are ignored. For `[cost]` and `[lint]` settings, explicit `.bqlang/config.toml` values take precedence over client settings, which in turn take precedence over `ServerOptions.DefaultLSPOptions` and built-in defaults.

```json
{
  "bqpls": {
    "default_project": "my-gcp-project",
    "default_dataset": "analytics",
    "schema_dirs": ["./schemas"],
    "bigquery_api_enabled": true,
    "gcloud_path": "",
    "cache_dir": "/path/to/cache",
    "cache_ttl_seconds": 86400,
    "project_cache_ttl_seconds": {
      "bigquery-public-data": 2592000
    },
    "semantic_recheck_after_seconds": 60,
    "external_information_schema_columns_id": "",
    "external_information_schema_columns_partition": "",
    "external_information_schema_partitions_id": "",
    "external_information_schema_partitions_partition": "",
    "diagnostics_enabled": true,
    "require_partition_filter_severity": "warning",
    "missing_partition_filter_severity": "warning",
    "clustering_filter_severity": "warning",
    "cost_estimation_enabled": true,
    "cost_codelens_enabled": true,
    "cost_status_bar_enabled": true,
    "cost_hover_enabled": true,
    "cost_diagnostic_severity": "warning",
    "cost_warning_threshold_bytes": 0,
    "cost_warning_threshold_usd": 0.0,
    "cost_price_per_tib_usd": 6.25,
    "cost_currency_symbol": "$",
    "cost_dry_run_debounce_ms": 800
  }
}
```

Equivalent `camelCase` keys are `defaultProject`, `defaultDataset`, `schemaDirs`, `bigqueryApiEnabled`, `gcloudPath`, `cacheDir`, `cacheTtlSeconds`, `projectCacheTtlSeconds`, `semanticRecheckAfterSeconds`, `externalInformationSchemaColumnsId`, `externalInformationSchemaColumnsPartition`, `externalInformationSchemaPartitionsId`, `externalInformationSchemaPartitionsPartition`, `diagnosticsEnabled`, `requirePartitionFilterSeverity`, `missingPartitionFilterSeverity`, `clusteringFilterSeverity`, `costEstimationEnabled`, `costCodeLensEnabled`, `costStatusBarEnabled`, `costHoverEnabled`, `costDiagnosticSeverity`, `costWarningThresholdBytes`, `costWarningThresholdUsd`, `costPricePerTibUsd`, `costCurrencySymbol`, and `costDryRunDebounceMs`.

### 2.1 Lint Selection

A `"lint"` object in the same settings selects lint rules the way the `[lint]` table does, so a client can offer lint levels without writing a configuration file. It accepts `enabled`, `select`, `extend_select`, `ignore`, `extend_ignore`, `fixable`, `unfixable` and `severity`, with `extendSelect` and `extendIgnore` as the `camelCase` spellings. Selectors take rule codes, slugs, prefixes, `ALL`, `DEFAULT` and rule sets such as `@no-catalog`; `severity` keys take rule codes, prefixes and `ALL`, but not rule sets.

```json
{
  "bqpls": {
    "lint": {
      "select": ["@no-catalog"],
      "extendIgnore": ["@fixable"],
      "severity": {"BQP001": "error"}
    }
  }
}
```

- **Validation.** Unlike the `[lsp]` keys, an unknown key inside `"lint"` is an error, so a misspelled key does not silently select nothing. Values are validated as in `[lint]`: an unknown rule set, an empty selector, a rule set used as a `severity` key or an invalid severity rejects the whole `"lint"` object.
- **Invalid settings.** `initialize` logs a warning and starts without client lint settings. `workspace/didChangeConfiguration` logs a warning and keeps the previous client settings, both `[lsp]` keys and `"lint"`.
- **Replacement.** Each `didChangeConfiguration` replaces the client lint settings, and settings without a `"lint"` object clear them.
- **Bounds.** Each selector list holds at most 1,024 entries, `severity` at most 1,024 keys, and the `"bqpls"` or `"lsp"` wrappers nest at most 4 deep; past a bound the settings are rejected with an error that names the limit.
- **Precedence.** Command-line flags, `[lint.per_file_ignores]`, and the folder's `[lint]` table override the client's lint settings, which override rule defaults (`bqconfig.ResolveRule`). A team's `.bqlang/config.toml` therefore wins over a user's lint level.

## 3. Custom Requests and Notifications

### 3.1 `bqpls/statements` (Client -> Server Request)

Returns top-level SQL statement boundaries, coarse statement classes, and exact source slices for an open document. Used by editors and GUI clients to implement "Run statement at cursor" and script splitting.

- **Capability**: `capabilities.experimental.bqplsStatements == true`
- **Failure mode**: Returns JSON-RPC `-32602` (`InvalidParams`) when `textDocument.uri` is not open. On open documents, parsing failures never return an RPC error; the server falls back to resilient top-level `;` splitting and leading-keyword classification.
- **Empty document**: Returns `{"statements": []}` (never `null`).

**Request parameters:**

```json
{
  "textDocument": {
    "uri": "file:///workspace/query.sql"
  }
}
```

**Response payload:**

```json
{
  "statements": [
    {
      "range": {
        "start": { "line": 1, "character": 0 },
        "end": { "line": 1, "character": 52 }
      },
      "kind": "QUERY",
      "text": "SELECT id FROM {{ ref('orders') }} WHERE active = 1"
    },
    {
      "range": {
        "start": { "line": 2, "character": 0 },
        "end": { "line": 2, "character": 33 }
      },
      "kind": "DDL",
      "text": "CREATE TEMP TABLE tmp AS SELECT 1"
    }
  ]
}
```

| Field | Type | Contract |
| :--- | :--- | :--- |
| `range` | `Range` | Half-open LSP UTF-16 range covering the statement, excluding the trailing `;` and surrounding whitespace or comments. |
| `kind` | `string` | One of `QUERY`, `DML`, `DDL`, `SCRIPT`, `CALL`, `EXPORT`, `LOAD`, or `OTHER`. |
| `text` | `string` | Exact slice of the document source covered by `range`; Jinja2/dbt templates stay verbatim. |

### 3.2 `bqpls/queryCost` (Server -> Client Notification)

Published asynchronously when a document opens, changes, saves, closes, or finishes a background BigQuery dry-run. Controlled by `cost_estimation_enabled` and `cost_status_bar_enabled`.

**Notification parameters (`DocumentCostSummary`):**

```json
{
  "uri": "file:///workspace/query.sql",
  "version": 3,
  "enabled": true,
  "status": "ok",
  "totalBytesProcessed": 1073741824,
  "totalBytesBilled": 1073741824,
  "totalEstimatedCostUsd": 0.006103515625,
  "formattedBytes": "1.00 GiB",
  "formattedCost": "$0.01",
  "summary": "Est. 1.00 GiB ($0.01)",
  "source": "dry_run",
  "exceedsThreshold": false,
  "statements": [
    {
      "index": 0,
      "range": {
        "start": { "line": 0, "character": 0 },
        "end": { "line": 0, "character": 26 }
      },
      "bytesProcessed": 1073741824,
      "bytesBilled": 1073741824,
      "estimatedCostUsd": 0.006103515625,
      "formattedBytes": "1.00 GiB",
      "formattedCost": "$0.01",
      "label": "Est. 1.00 GiB ($0.01)",
      "source": "dry_run",
      "accuracy": "EXACT",
      "statementType": "SELECT",
      "exceedsThreshold": false
    }
  ]
}
```

| Field | Values / Notes |
| :--- | :--- |
| `status` | `"ok"`, `"error"`, `"pending"`, or `"unavailable"`; omitted when empty (for example, on clearing notifications). |
| `source` | `"dry_run"` for a BigQuery dry run or `"offline"` for a sum of cached table sizes. Omitted when empty. |
| `partial` | True when the document total lacks at least one referenced table size. A statement without any known sizes contributes no numeric estimate. Omitted when false. |
| `errors` | Optional array of `{ "line"?: int, "column"?: int, "source": string, "message": string }` when `status == "error"`. |
| `errorCount`, `errorMessage` | Summary count and primary message when `status == "error"`. |
| `statements[].accuracy` | BigQuery accuracy for a dry run. Offline estimates use `"UPPER_BOUND"` when all table sizes are known and `"PARTIAL"` for a subtotal. |
| `statements[].cacheHit` | Present and `true` only when a dry-run reports a query cache hit (omitted when `false`). |
| `statements[].partitionFiltered`, `statements[].referencedTables` | Populated on `"offline"` estimates from cached table metadata (`referencedTables` holds `{ "table", "numBytes", "hasNumBytes", "partitioned"?, "partitionFiltered"? }` entries); omitted when empty or false. |
| `statements[].thresholdReason` | Optional explanation present when `exceedsThreshold == true`. |

When a document closes or status-bar reporting is disabled, `bqpls` emits a clearing notification with `"enabled": false` and `"statements": []`.

### 3.3 `bqpls/refreshCost` (Client -> Server Request)

Cancels any pending debounce timer for `textDocument.uri`, forces an immediate background BigQuery dry-run refresh when `bigquery_api_enabled` is enabled, and returns the current `DocumentCostSummary` object (same schema as `bqpls/queryCost`). When the asynchronous dry-run finishes, `bqpls` publishes an updated `bqpls/queryCost` notification and requests `workspace/codeLens/refresh` if the client advertises support.

**Request parameters:**

```json
{
  "textDocument": {
    "uri": "file:///workspace/query.sql"
  }
}
```

### 3.4 `bqpls/reloadConfig` (Client -> Server Notification)

Re-resolves the configuration (`.bqlang/config.toml`, the user file, and the explicit `-config` file when set) of every open document, then republishes its diagnostics and cost. Send it after a configuration file may have changed outside the client, for example when an embedding application regains focus. It takes no parameters (`{}` or omitted).

### 3.5 `bqpls/documentTables` (Client -> Server Request)

Returns the tables each statement of an open document reads and writes, with their cached metadata. bqui's Compose sends them to the model, so an AI edit sees the schemas a query uses.

- **Capability**: `capabilities.experimental.bqplsDocumentTables == true`
- **Reads** are table paths in `FROM`, `JOIN`, subqueries and `TABLE` arguments of table functions. CTE names, temp tables, `UNNEST` and paths that start with a table alias, such as `u.tags`, are not tables. A model in `MODEL m` is not a table either.
- **Writes** are the targets of `INSERT`, `UPDATE`, `DELETE`, `MERGE`, `TRUNCATE TABLE` and the persistent `CREATE TABLE`, `CREATE VIEW` and `CREATE MATERIALIZED VIEW` statements. `UPDATE`, `DELETE` and `MERGE` also read their target, so the target gets one entry per role.
- **`statement`** indexes the result of `bqpls/statements`. Statements nested in a `BEGIN … END` block belong to the block's statement. When a statement does not parse, a token-based fallback lists its read tables after `FROM`, `JOIN` and `TABLE`, skipping temp tables and CTE names declared earlier in the same statement.
- **`meta`** comes from the catalog cache only, so the request never waits on the network. A table that is not cached, including a write target that does not exist yet, has `"meta": null`; the server fetches it in the background, so a later request can return it.
- **`extraRefs`** are table names found outside the document, such as in a user's instruction. Valid references resolve with the document's default project and dataset and come back in `extra`, in request order; malformed entries that cannot be parsed as a table reference are skipped.
- **`omitColumns`**: when `true`, every `meta` comes back with `"columns": null` and keeps its type, partitioning, clustering and counts. A client that only lists tables, such as bqui's Workbooks sidebar after each pause in typing, should set it. A server older than v1.7.0 ignores the field and sends the columns.
- **Request limits.** More than 64 `extraRefs` fail with `-32602` (`InvalidParams`). The server returns up to 256 entries in `tables`.
- **Response limits.** Each table occurrence can include 1,000 columns counting nested fields. The reply can contain 20,000 columns and 8 MiB of column names, types, modes and descriptions. It allows another 1 MiB for references and roles, and 1 MiB for other metadata including clustering fields. The server spends these budgets in order across `tables` and then `extra`. Repeated tables count each time.
- **Truncation.** A cut sets `truncated` to true. A cut column list sets `columnsTruncated` on that table. A metadata block that exceeds the remaining budget becomes null. A reference that cannot fit keeps its position with an empty name and null metadata. Choosing `omitColumns` alone does not count as truncation.
- **Failure mode**: `-32602` when `textDocument.uri` is not open.

**Request parameters:**

```json
{
  "textDocument": { "uri": "file:///workspace/query.sql" },
  "extraRefs": ["analytics.customers"],
  "omitColumns": false
}
```

**Response payload:**

```json
{
  "tables": [
    {
      "ref": "my-proj.analytics.orders",
      "role": "read",
      "statement": 0,
      "meta": {
        "type": "TABLE",
        "columns": [
          { "name": "order_id", "type": "INT64", "mode": "REQUIRED", "description": "Order key" },
          { "name": "items", "type": "RECORD", "mode": "REPEATED", "fields": [{ "name": "sku", "type": "STRING", "mode": "NULLABLE" }] }
        ],
        "partitioning": { "kind": "time", "type": "DAY", "field": "order_dt" },
        "clustering": ["customer_id"],
        "requirePartitionFilter": true,
        "numRows": 120000,
        "numBytes": 52428800
      }
    },
    { "ref": "my-proj.analytics.order_summary", "role": "write", "statement": 1, "meta": null }
  ],
  "extra": [
    { "ref": "my-proj.analytics.customers", "meta": null }
  ],
  "truncated": false
}
```

`partitioning.kind` is `"time"` for a column partitioned by `DAY`, `HOUR`, `MONTH` or `YEAR`, `"ingestion"` for `_PARTITIONTIME`, with no `field`, and `"range"` for integer-range partitioning.

### 3.6 `textDocument/inlineCompletion` (LSP 3.18 Request)

Returns ghost text to insert at the cursor. A wrong suggestion costs the user more than none, so the server returns an empty `items` list unless the token stream, the catalog cache or the lint configuration determines the text, and it never waits on the network.

- **Capability**: `capabilities.inlineCompletionProvider == true`.
- **Where**: only at the end of a line, outside comments and strings, and only at the end of a statement: a statement that continues after the cursor gets nothing.
- **Order**: the first item is the suggestion to show; the others are alternatives the user can cycle through. Items carry `insertText` only and insert at the request position.
- **Case**: keywords and function names follow the document's bqfmt case options.

| After | Suggestion |
| :--- | :--- |
| `FROM t ` where `t` is partitioned by day on a `DATE` column | `WHERE dt = CURRENT_DATE()`, then yesterday and the last 7 days as alternatives |
| … on a `TIMESTAMP` or `DATETIME` column | `WHERE DATE(ts) = CURRENT_DATE()`, then the same alternatives |
| … by ingestion time | `WHERE _PARTITIONDATE = CURRENT_DATE()`, then the same alternatives |
| … by month or year on a `DATE` column | `WHERE dt >= DATE_TRUNC(CURRENT_DATE(), MONTH)` |
| `FROM t` that starts a pipe query | the same filters as `\|> WHERE …` |
| a finished `WHERE` condition after `FROM t` that names no partition column of `t` | the same filters as `AND …` |
| a `FROM` clause with joins or commas, after its last item or its last finished `ON` or `USING` | `WHERE` with a filter for each partitioned table, qualified by its alias or name and joined by `AND`; tables that require a partition filter come first |
| `INSERT [INTO] t (` | `t`'s columns, then `)` |
| `JOIN u USING (` or `JOIN u ON `, when the tables before the join and `u` share exactly one column name and one table before the join holds it | `col)`, or `t.col = u.col` |
| `MERGE t USING s ON … WHEN MATCHED … THEN UPDATE SET ` | `col = s.col` for each column both tables have, except the columns the `ON` condition names |
| `… WHEN NOT MATCHED [BY TARGET] … THEN INSERT `, when `s` has every column of `t` | `(cols) VALUES (s.cols)` |
| `GROUP BY ` after a `SELECT` with aggregates | the select items that are not aggregated, by alias where an item has one, then `ALL` as the alternative |
| `CASE WHEN <condition> `, script `IF` or `ELSEIF <condition> `, once the condition ends with an operand and holds a comparison or a predicate (`IS`, `IN`, `LIKE`, `EXISTS`, `BETWEEN … AND`), or is `TRUE` or `FALSE`; `CASE x WHEN <value> ` | `THEN` |
| `WHILE <condition> `, under the same rule | `DO` |
| `CASE … ELSE <value> ` | `END` |
| `WITH a AS (…), b AS (… a …) SELECT … FROM `, when one CTE is still unread | that CTE's name |
| a word of two or more characters that only one completion item starts with: a column, function, CTE, struct field, keyword or pipe operator, or a table once the cache lists every table its path could name | the rest of the word, in the case it was typed in when that differs from the item's |
| a blank line after the last statement of an open `BEGIN`, `IF`, `LOOP`, `WHILE`, `FOR` or `REPEAT` block | `END;`, `END IF;`, `END LOOP;`, `END WHILE;`, `END FOR;` or `END REPEAT;` |
| a blank line in the body of an open `{% if %}`, `{% for %}` or `{% macro %}` | `{% endif %}`, `{% endfor %}` or `{% endmacro %}` |
| a complete operand inside an open `(` or `[` that holds no subquery | `)` or `]` |

Column lists and join columns need every table the statement names in the catalog cache, as tables, not subqueries or `UNNEST`. Column names that a keyword would take, or that are not plain identifiers, are backticked. `GROUP BY` analyzes the statement with `GROUP BY ALL`, so the analyzer decides which items are aggregates, and a statement that does not analyze, or a select list with `*`, gets nothing.

Partition filters use the UTC day, because a UTC day is exactly one partition, while a local day reads two. Every form above was checked against BigQuery to read exactly the partitions holding matching rows. When `BQC011` is selected, the zone is written out, as in `DATE(ts, 'UTC') = CURRENT_DATE('UTC')`, so the suggestion adds no finding. An alias after the table qualifies the column. Hourly and integer-range partitions, tables missing from the catalog cache, and names a CTE shadows get no filter.

### 3.7 Configuration file watching

After `initialized`, when the client sets `workspace.didChangeWatchedFiles.dynamicRegistration`, `bqpls` sends `client/registerCapability` for `workspace/didChangeWatchedFiles` with these watchers:

| Watcher | Covers |
| :--- | :--- |
| `**/.bqlang/config.toml` | folder files |
| the user file, and the `-config` file when set | a `RelativePattern` when the client sets `relativePatternSupport`, otherwise the absolute path |

A `workspace/didChangeWatchedFiles` event that names any configuration file has the same effect as `bqpls/reloadConfig`; events for other files are ignored.

### 3.8 `bqpls/catalogSearch` (Server -> Client Notification)

Published when `textDocument/completion` searches the catalog index for a table path (after `FROM`, `JOIN`, `INTO`, `UPDATE`, or `TABLE`). A client can feed the payload into its status bar to report search progress and index coverage while live fills run.

- **Capability**: `capabilities.experimental.bqplsCatalogSearch == true`.
- **Phases**: For any non-empty table prefix when the BigQuery API is enabled, completion returns cached hits at once (marking `isIncomplete: true`) and starts the network phase of `catalog.Store.Search` in the background, emitting `"phase": "local"` followed by `"phase": "done"` once fills complete. Cold trailing-dot misses (such as `unlisted-proj.`) still run synchronously and emit `"phase": "local"` then `"phase": "done"`. The empty prefix (`FROM ` with nothing typed) stays cache-only and sends no API requests; besides the default dataset's tables, it offers the cached tables of up to 8 starred or recently used datasets (`catalog.Store.HotDatasets`), at most 25 from each. An unqualified table path sorts CTEs and temp tables first, then tables and date-shard groups, then datasets, then projects. When the BigQuery API is disabled or a just-finished live search is reused, the server emits a single `"phase": "done"` notification.
- **Bounds**: At most one background live fill runs per server at a time. A newer prefix cancels any superseded fill after a short settle delay (150 ms) so a burst of keystrokes leaves at most one live search per settled prefix and stale `"done"` notifications are never sent; repeated requests for the same prefix reuse an in-flight fill or one that finished within the last 5 seconds (cleared by `bqpls.refreshTable` and `bqpls.refreshCatalog`). Each live fill is bounded by a 3 s timeout and `catalog.Store.Search`'s per-search request budget (at most 6 BigQuery `.list` calls).

**Notification parameters (`CatalogSearchProgress`):**

```json
{
  "uri": "file:///workspace/query.sql",
  "query": "sales.a",
  "phase": "done",
  "matches": 3,
  "coverage": {
    "knownProjects": 2,
    "indexedProjects": 2,
    "blockedProjects": 0,
    "knownDatasets": 12,
    "indexedDatasets": 8,
    "indexedTables": 410
  }
}
```

| Field | Type | Contract |
| :--- | :--- | :--- |
| `uri` | `string` | Document URI of the completion request. |
| `query` | `string` | Table-path query searched against the catalog index. |
| `phase` | `string` | `"local"` while live `.list` fills are in flight, or `"done"` once complete. |
| `matches` | `int` | Number of matching catalog hits returned for the phase. |
| `coverage` | `IndexCoverage` | Snapshot of `knownProjects`, `indexedProjects`, `blockedProjects`, `knownDatasets`, `indexedDatasets`, and `indexedTables`. |
| `error` | `string` | Present only when a non-cancellation error stopped live fills; omitted otherwise. |

## 4. Semantic Token Legend

The server encodes `textDocument/semanticTokens/full`, `textDocument/semanticTokens/full/delta`, and `textDocument/semanticTokens/range` using a fixed 14-type, 7-modifier legend.

### Token Types (Index 0..13)

| Index | Name | SQL / Template Usage |
| :--- | :--- | :--- |
| 0 | `namespace` | Project and dataset qualifiers in table paths |
| 1 | `class` | Tables, views, CTEs, and table aliases |
| 2 | `function` | Built-in, scalar, aggregate, window, and user-defined functions |
| 3 | `variable` | Script `DECLARE` variables, system variables (`@@...`), and Jinja variables |
| 4 | `property` | Columns and nested `STRUCT` fields |
| 5 | `parameter` | Named query parameters (`@param`) and function/procedure parameters |
| 6 | `keyword` | SQL keywords and Jinja tag keywords |
| 7 | `type` | SQL data types (`INT64`, `STRING`, `STRUCT`, `ARRAY`, `JSON`, etc.) |
| 8 | `string` | String and bytes literals |
| 9 | `number` | Numeric and hexadecimal literals |
| 10 | `comment` | SQL (`--`, `#`, `//`, `/* ... */`) and Jinja (`{# ... #}`) comments |
| 11 | `operator` | SQL (`|>`, `->`, `=>`, `||`, arithmetic/comparison) and Jinja operators |
| 12 | `macro` | Jinja delimiters (`{{`, `}}`, `{%`, `%}`) and dbt macros |
| 13 | `enumMember` | Date/time part keywords (`DAY`, `MONTH`, `YEAR`, etc.) |

### Token Modifiers (Bitmask `1 << bit`)

| Bit | Mask | Name | Meaning |
| :--- | :--- | :--- | :--- |
| 0 | `1` (`0x01`) | `declaration` | Symbol definition site (CTE name, column alias, `DECLARE` variable, Jinja `macro`/`set`) |
| 1 | `2` (`0x02`) | `readonly` | Read-only system variables or constants |
| 2 | `4` (`0x04`) | `defaultLibrary` | Built-in BigQuery functions and system symbols |
| 3 | `8` (`0x08`) | `partitioned` | Table partition column (resolved from catalog metadata or view partition probing) |
| 4 | `16` (`0x10`) | `clustered` | Table clustering column |
| 5 | `32` (`0x20`) | `pseudo` | BigQuery pseudo-columns (`_PARTITIONTIME`, `_PARTITIONDATE`, `_TABLE_SUFFIX`, `_FILE_NAME`) |
| 6 | `64` (`0x40`) | `modification` | Target table or column modified by DML (`INSERT`, `UPDATE`, `DELETE`, `MERGE`) |

## 5. Lint Diagnostics, Code Actions, and Commands

The `bqpls` server publishes `bqlint` findings as standard diagnostics and turns their autofixes into LSP 3.17 code actions. Every edit comes from the `linter` package; the server only converts UTF-8 byte offsets into UTF-16 positions.

### 5.1 Capability Negotiation

The `initialize` response always advertises the command provider. For clients that declare `textDocument.codeAction.codeActionLiteralSupport` it advertises the code action provider with its options:

```json
{
  "capabilities": {
    "codeActionProvider": {
      "codeActionKinds": ["quickfix", "source.fixAll", "source.fixAll.bqpls"],
      "resolveProvider": true
    },
    "executeCommandProvider": {
      "commands": [
        "bqpls.applyFixAll", "bqpls.explainRule",
        "bqpls.refreshTable", "bqpls.refreshCatalog"
      ]
    }
  }
}
```

LSP 3.17 allows `CodeActionOptions` only for clients with literal support, so other clients receive `"codeActionProvider": true`.

Optional diagnostic fields are sent only when the client declares support for them. A client that declares none of the capabilities below receives the same `publishDiagnostics` payload as earlier releases (`range`, `severity`, `code`, `source`, `message`).

| Client capability | Server behavior when present |
| :--- | :--- |
| `textDocument.publishDiagnostics.tagSupport.valueSet` | Emits `tags` restricted to the listed values: `1` (`Unnecessary`, such as `AL05` and `AL09`) and `2` (`Deprecated`). |
| `textDocument.publishDiagnostics.codeDescriptionSupport` | Emits `codeDescription.href` with the rule documentation URL. |
| `textDocument.publishDiagnostics.dataSupport` | Emits `data` with a `DiagnosticFixData` payload (Section 5.2). |
| `textDocument.codeAction.codeActionLiteralSupport` | Advertises `CodeActionOptions` and returns `CodeAction` literals. Without it, `codeActionProvider` is `true` and `textDocument/codeAction` returns only a `bqpls.applyFixAll` `Command`, and only when the client also supports `workspace.applyEdit` (otherwise `[]`). |
| `textDocument.codeAction.resolveSupport.properties` containing `"edit"`, plus `textDocument.codeAction.dataSupport` | Defers the `source.fixAll.bqpls` edit to `codeAction/resolve`. Otherwise the edit is computed eagerly for requests that set `context.only`, and unfiltered requests receive a `bqpls.applyFixAll` command when the client supports `workspace.applyEdit` and no fix-all action when it does not, so cursor moves never run the fixer. |
| `workspace.workspaceEdit.documentChanges` | Wraps edits in version-guarded `documentChanges`; otherwise uses `changes`. |
| `workspace.applyEdit` | Required by `bqpls.applyFixAll`. |

### 5.2 `DiagnosticFixData` (`Diagnostic.data`)

The payload carries the candidate fixes of one diagnostic in byte offsets of document version `docVersion`. Short keys keep large documents cheap to publish.

```json
{
  "v": 1,
  "docVersion": 3,
  "code": "CV04",
  "fixes": [
    {
      "title": "CV04: Replace COUNT(1) with COUNT(*)",
      "applicability": "safe",
      "edits": [{ "s": 13, "e": 14, "t": "*" }]
    }
  ],
  "noqa": { "s": 26, "e": 26, "t": " -- noqa: CV04" }
}
```

| Field | Contract |
| :--- | :--- |
| `v` | Schema version, currently `1`. The server ignores payloads with any other value. |
| `docVersion` | Document version the byte offsets refer to. |
| `fixes[].applicability` | `safe`, `unsafe`, or `display_only`. |
| `fixes[].edits[]` | Non-overlapping UTF-8 byte replacements `[s, e)` with replacement text `t`. |
| `noqa` | Edit inserting or extending the `-- noqa` directive for the diagnostic line. Absent when suppression is impossible. |

The payload is opaque to clients: editors must echo it back unchanged in `CodeActionContext.diagnostics`. When `docVersion` differs from the current version, the server discards the offsets, matches the diagnostic to a freshly computed one with the same `code` (exact range first, then any range intersecting the request range), and builds edits from that match. Clients without `dataSupport` always take this recomputation path.

### 5.3 `textDocument/codeAction`

For each diagnostic in `context.diagnostics`, the server returns:

- One `quickfix` action per fix, titled `<CODE>: <description>`. Safe fixes set `isPreferred: true`. Unsafe fixes carry a ` (unsafe)` title suffix, and neither unsafe nor display-only fixes are preferred.
- One `quickfix` action titled `Disable <CODE> for this line` that applies the `noqa` edit.

Compiler diagnostics (`code` `syntax` or `semantic`) carry no `codeDescription` or `data` and never get a `Disable` action, because they cannot be suppressed. One syntax error has repair quick fixes. GoogleSQL requires `ALL` or `DISTINCT` after a set operator, so a bare `UNION`, `INTERSECT`, or `EXCEPT` (including the pipe forms such as `|> UNION`) is a syntax error. For that diagnostic the server returns:

| Operator | Actions | `isPreferred` |
| :--- | :--- | :--- |
| `UNION` | `Use UNION ALL` and `Use UNION DISTINCT` | Neither, since only the author knows whether duplicate rows matter. |
| `INTERSECT`, `EXCEPT` | `Use INTERSECT DISTINCT` or `Use EXCEPT DISTINCT` | Yes, since BigQuery accepts only `DISTINCT` there. |

Each action inserts the keyword right after the operator, so comments and a following `BY NAME` modifier stay in place. The keyword follows the document's `keyword_style`; when that style keeps case as written, it follows the case of the operator. The server matches the client diagnostic to the current syntax diagnostic (exact range first, then any range intersecting the request range), so it never applies stale offsets. Operators inside Jinja tags get no repair.

The server also returns one `source.fixAll.bqpls` action titled `Fix all auto-fixable bqlint problems` when the current diagnostics contain at least one safe fix. The action runs the multi-pass fixer (`linter.FixPrepared`) with safe fixes only, whatever `lint.unsafe_fixes` says, because editors run it unattended on save. The `context.only` filter uses hierarchical kind matching, so `"source"`, `"source.fixAll"`, and `"source.fixAll.bqpls"` all select the fix-all action, and `"quickfix"` excludes it.

Every quick-fix edit targets the current document version. With `documentChanges` support, the edit names that version so the client rejects it if the buffer changed in the meantime.

### 5.4 `codeAction/resolve`

A deferred fix-all action carries this `data` payload and no `edit`:

```json
{ "v": 1, "kind": "fixAll", "uri": "file:///workspace/query.sql", "docVersion": 3 }
```

Resolution always runs the fixer against the current text, so an action created for an older version never applies stale offsets. The server returns a single `TextEdit` trimmed to the common prefix and suffix of the original and fixed text. Its boundaries never split a UTF-8 rune, a UTF-16 surrogate pair, or a CRLF pair. When the fixer changes nothing, the resolved `edit` is `{}`. Actions that already contain an `edit` are returned unchanged.

### 5.5 `workspace/executeCommand`

| Command | Arguments | Result |
| :--- | :--- | :--- |
| `bqpls.applyFixAll` | `[uri]`, `[{"uri": uri}]`, or `[{"textDocument": {"uri": uri}}]` | Sends `workspace/applyEdit` (label `bqlint: fix all`) with the fix-all edit and returns the client's `ApplyWorkspaceEditResult`. Returns `null` without contacting the client when nothing is fixable. Fails with `-32602` when the URI argument is missing or names a document that is not open, and otherwise with `-32600` when the client lacks `workspace.applyEdit`. |
| `bqpls.explainRule` | `[codeOrSlug]` or `[{"code": codeOrSlug}]` | Returns rule metadata from the registry, with the rule's rationale and examples. Unknown rules and unknown commands fail with `-32602`. |
| `bqpls.refreshTable` | `[ref]`, `[{"table": ref, "uri": uri}]`, or `[{"projectId": p, "datasetId": d, "tableId": t, "uri": uri}]` | Refreshes the cached metadata of one table (Section 5.6) and returns a `RefreshStats` object. `uri` is optional. |
| `bqpls.refreshCatalog` | `[]`, `[uri]`, or `[{"uri": uri}]` | Refreshes the cached metadata of every table (Section 5.6) and returns a `RefreshStats` object. |

The `bqpls.explainRule` command accepts canonical codes (`CV04`), slugs (`count-rows-style`), and legacy aliases case-insensitively:

```json
{
  "code": "CV04",
  "slug": "count-rows-style",
  "name": "COUNT rows style",
  "description": "Normalizes COUNT(1) and COUNT(0) to COUNT(*).",
  "category": "convention",
  "defaultSeverity": "warning",
  "defaultEnabled": true,
  "resolution": "none",
  "fixability": "safe",
  "docUrl": "https://bqlang.dev/rules/cv04",
  "implemented": true,
  "rationale": "`COUNT(1)` and `COUNT(0)` count rows exactly like `COUNT(*)`; ...",
  "examples": [
    {
      "reported": "SELECT country, COUNT(1) AS n_users\n  FROM users\n GROUP BY country;\n",
      "accepted": "SELECT country, COUNT(*) AS n_users\n  FROM users\n GROUP BY country;\n"
    }
  ],
  "markdown": "### CV04 `count-rows-style`: COUNT rows style\n\n..."
}
```

### 5.6 Catalog Refresh Commands

The server caches table metadata in memory and in the disk cache under `cache_dir` until `cache_ttl_seconds` passes. After a schema changes in BigQuery, `bqpls.refreshTable` and `bqpls.refreshCatalog` make hover, completion, and diagnostics use the new schema before the cache expires.

The argument `ref` is a table reference as written in SQL, with or without backticks: `table`, `dataset.table`, or `project.dataset.table`. Missing parts come from `default_project` and `default_dataset`. With `uri`, the command acts on the catalog of that open document only; without it, the command acts on every catalog the server holds, since documents with different configurations use different catalogs.

| Mode | `bqpls.refreshTable` | `bqpls.refreshCatalog` |
| :--- | :--- | :--- |
| `bigquery_api_enabled = true` | Queues a fetch of the table at once. The cached metadata stays in use until the fetch completes. A `404` reply removes the table from memory and from the disk cache. | Marks every cached table and disk cache row as stale and drops cached dataset and table listings. A stale table stays in use and is fetched again the next time a document looks it up. |
| `bigquery_api_enabled = false` | Drops the table from memory, so the next lookup reads the disk cache, which another process may have updated. | Drops every cached table and listing from memory, so the next lookups read the disk cache. |

Both commands clear negative lookup backoffs, so a table created after a failed lookup is fetched again. Tables loaded from `schema_dirs` are never refreshed; edit their files instead. Neither command waits for BigQuery. Each re-analyzes the open documents at once, republishes their diagnostics, and sends `workspace/semanticTokens/refresh` and `workspace/codeLens/refresh` when the client supports them. Every fetch that completes later does the same.

The `bqpls.refreshCatalog` command starts no fetch by itself. Only tables that open documents still use are fetched, through the catalog's fetch queue of 128 tables and its two workers. When the queue is full, the server logs a warning and fetches the table on a later lookup, so a catalog of any size never starts more than two concurrent fetches.

The `RefreshStats` result counts the tables each mode handled, summed over the catalogs the command acted on:

```json
{ "queued": 1, "stale": 0, "evicted": 0, "static": 0 }
```

| Field | Meaning |
| :--- | :--- |
| `queued` | Tables whose fetch the command queued. |
| `stale` | Cached tables marked for a fetch on their next lookup. |
| `evicted` | Cached tables dropped from memory to be read from the disk cache again. |
| `static` | Tables from `schema_dirs`, left unchanged. |

The `bqpls.refreshTable` command fails with `-32602` when the arguments name no table, the reference has an empty part, the `uri` names no open document, or no catalog can complete the reference with a project and dataset. It fails with `-32603` when the fetch queue is full; the message names the queue size, and the client can retry.

**Automatic stale-metadata recheck.** Between manual refreshes, `bqpls` automatically rechecks tables read by a statement whose unsuppressed `semantic` error persists 2 s after the last edit when their cached metadata is at least `semantic_recheck_after_seconds` old (default `60`; `0` disables automatic rechecks). Each table is rechecked at most once per threshold window, and each analysis pass rechecks at most 16 tables. Static tables from `schema_dirs` or `PutTable` stay untouched. In offline mode (`bigquery_api_enabled = false`), a recheck drops only the in-memory entry so open documents re-read the disk cache. A full fetch queue skips remaining tables for that pass and logs at debug level.

## 6. Completion Text Edits

Every item in a `textDocument/completion` result carries a `textEdit`. Its range covers the word typed before the cursor in the current document version, on the cursor's line, and ends at the cursor. Its `newText` is the item's `insertText` when present and its label otherwise, both already cased by the document's style options, so the client never has to guess which characters to replace. The server sends no `insertReplaceEdit`, so text after the cursor is never replaced.

| Context | Typed word |
| :--- | :--- |
| Unquoted name | The identifier characters before the cursor. After `t.` or `ML.` this is the last path segment only. Columns or variables that require backticks insert backtick-quoted `AS_IS` text. |
| Table path segment | The segment after the last dot, including characters such as the dash in `my-proj` (and inside backticked table paths such as `` `my-proj.ds.tbl` ``). |
| Expression backticks | Single-segment backticks (`s.` + `` ` ``) replace the text after the opening backtick and close an unmatched backtick. Dotted expression backticks (`` `s.col ``) replace from the opening backtick with separately quoted segments (`` `s`.`col` ``) and set `filterText` to match the typed prefix, preserving `AS_IS` casing. |
| Jinja expression or tag | The identifier characters before the cursor, as for an unquoted name. |
| After a blank, dot, or opening backtick | Empty, so the edit inserts at the cursor. |

A label of several words, such as `GROUP BY` or `IS NOT NULL`, extends the range back over its leading words when they appear right before the typed word, separated by spaces or tabs and in any case. Accepting `ORDER BY` after `ORDER B` therefore yields `ORDER BY`, not `ORDER ORDER BY`.

Most items omit `filterText` so clients match the text inside the edit range against `label`. Root-scope cached table suggestions set `filterText` to `"<table> <project>.<dataset>.<table>"` so editors match both the bare table name at index 0 and the qualified table path.
