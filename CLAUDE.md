# Notes for coding agents

## Bounded resources

The language server runs inside editors and inside bqui, so its inputs are whatever the user points it at: workspace folders, `schema_dirs`, configuration files, documents, catalog replies. Any of them can be arbitrarily large. Give every path that consumes such input an explicit bound, and decide what happens when the bound is reached.

- **Folder walks** in server and library code go through `internal/fsbound.Walk`. It skips hidden folders (`.git`, `.venv`) and dependency or build trees (`node_modules`, `vendor`, `target`), does not follow symbolic links, and caps the entries visited and the depth. The `schema_dirs` walk uses `catalog.schemaDirLimits`. A CLI that walks paths the user names on its command line may walk them in full, since the user chose them.
- **User-supplied files** are read with `fsbound.ReadFile` and a size limit chosen for that kind of file: 1 MiB for a configuration file (`bqconfig.MaxFileBytes`), 8 MiB for one schema file (`catalog.maxSchemaFileBytes`). Server replies already go through `io.LimitReader` (`defaultMaxResponseSize`).
- **Long-lived structures** each need a cap and an eviction or back-pressure rule. That covers caches, watchers, queues, goroutine pools and retry loops.
- **At the bound**, fail or degrade visibly: return an error that names the limit, or log a warning that says what was left out. Never block a request handler while reaching the bound.
- **Tests** cross each bound and keep a control just under it, built so that only the bound can make the test pass. The test in `catalog/schemadir_bounds_test.go` uses a valid JSON file padded past the limit, because a corrupt one would be skipped anyway.

## Engine claims

A rule page that states how BigQuery behaves (what a statement does, what it reads or bills) should have a check in `e2e/bqverify_*_test.go`. Those checks run real jobs, so they sit behind the `bigquery_verify` build tag and need a project to bill:

```bash
BQLANG_VERIFY_PROJECT=<project> go test -count=1 -tags bigquery_verify -timeout 40m ./e2e/...
```

The run creates one labelled scratch dataset and deletes it at the end, caps each job's billed bytes, and stops before a job whose cap would pass `BQLANG_VERIFY_MAX_BYTES` (20 GB by default). Ask before running it: it bills the named project.

