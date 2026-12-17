# CLAUDE.md

Architecture and conventions reference for agents (and humans) working on Cinc Collector. Read `docs/specs/` for the full reasoning behind the decisions summarized here.

## What this is

A Chef Automate-compatible data-collector backend: it accepts chef-client converge reports and InSpec compliance reports over HTTP, stores them in SereneDB, serves them to Cinc Console's query API, and stores/serves InSpec profile tarballs. It is modeled on the sibling project `cinc-server-ng`'s engineering conventions (Go idioms, stdlib-first, minimal dependencies, JSON error shape, graceful drain) but diverges where `cinc-server-ng` is explicitly single-node/non-HA and this project is not: see "Divergences from cinc-server-ng" below.

## Request flow

```text
cmd/cinc-collector (flag parsing, signals)
  └─ server.New(Options)        server/        - connects to SereneDB, wires blob storage, builds the API
       limitBody                  internal/api - caps request body size
         └─ api.Instrument-equivalent (not yet built, see internal/metrics)
              └─ auth.Middleware.Require        internal/auth - API key + the route's permission, stashes the key (auth.Principal) in context
                   └─ mux                       internal/api/api.go - http.ServeMux, one handler set per surface
```

## Package responsibilities

- `cmd/cinc-collector` - CLI entrypoint: `serve` (default), `migrate`, `token create|update|list|revoke`, `namespace create|list|delete`, `retention show|set|prune`, `version`, `healthcheck`. No cobra; hand-dispatch on `os.Args[0]`, same as cinc-server-ng.
- `server` - the public, embeddable library package: `server.New(ctx, Options)` / `Start` / `Drain` / `Stop`. Wires the database, blob storage, and `internal/api` together, and runs the retention pruner (started by `Start`, ended by `Drain`/`Stop`).
- `internal/api` - HTTP handlers, one file per surface: `ingest.go` (data-collector), `query.go` (Cinc Console reads), `profiles.go` (InSpec profile store), `namespaces.go` (profile owner namespaces), `keys.go` (API key admin, `whoami`), `retention.go` (per-org retention settings), `system.go` (`/_status`, `/_stats`). `api.go` assembles the mux and middleware chain.
- `internal/automate` - Chef Automate's data-collector wire format: `RunStartMessage`, `RunConvergeMessage`, `ComplianceReport`, and `Detect()` to tell them apart. These shapes were taken directly from `chef/chef`'s `lib/chef/data_collector/*.rb` and `inspec/inspec`'s `lib/inspec/reporters/{automate,json,json_automate}.rb` source, not reconstructed from memory or docs - if a field is missing or wrong, go back to that source, don't guess.
- `internal/store` - the SereneDB access layer: `pgx`/`pgxpool` over the Postgres wire protocol, hand-written SQL (no ORM), goose migrations in `migrations/`. **The SQL dialect here is SereneDB's, not plain PostgreSQL** - see the next section before writing a query or migration.
- `internal/storage` - the blob storage abstraction (`Backend` interface) for InSpec profile tarballs, with `local/` (filesystem, dev default) and `s3/` (AWS S3 or any S3-compatible service, production) implementations.
- `internal/auth` - API keys: hashing/generation/verification, and permissions (`permissions.go`). A key belongs to one org, which scopes everything it does (notably compliance reports, which carry no org of their own), and holds explicit grants. Ingest files a run under the org it names only if that's the key's org or the key holds `reports:write-any-org` (`api.runOrg`); that permission is `CLIOnly()`, so `POST /api/v0/keys` refuses it and no preset includes it (the admin preset skips it). `RunStore.Upsert`'s `DO UPDATE ... WHERE converge_runs.org = EXCLUDED.org` keeps a key from overwriting another org's run by its id (`store.ErrOtherOrg`, a 409); `profiles:write`/`profiles:delete` name the namespaces they cover. Every route declares its permission with `a.require(perm, h)`; a handler checks a namespace with `a.allows(r, perm, ns)`. `docs/API.md` is the reference.
- `internal/profile` - reads an uploaded profile tarball's `inspec.yml` (name, version, metadata), and refuses unsafe archives and ones InSpec couldn't run: no `inspec.yml` in the deepest folder holding every file (inspec-core's `RelativeFileProvider` rule), or macOS `._` AppleDouble files.
- `internal/retention` - report retention: `Validate` (the settings' ranges), `Cache` (each org's settings in memory for ingest, re-read at most every 60 s), and `Pruner` (the background pass). The settings type and the pruning SQL are `internal/store`'s `RetentionStore`. See "Report retention" below.
- `internal/metrics` - a small hand-rolled Prometheus-text-exposition registry, not the official client library, matching cinc-server-ng's own restraint.

## Working against SereneDB, not plain PostgreSQL

SereneDB speaks the Postgres wire protocol (so `pgx` and `goose` work unmodified), but its SQL dialect has real gaps, confirmed by spiking against a real `serenedb/serenedb` container (not just inferred from docs):

- **No `jsonb`.** Use `json`. `jsonb_*` functions and operators (`@>`, `?`, `?|`, `?&`) don't exist; `->`/`->>`/`#>`/`#>>` do.
- **No GIN/BRIN indexes, no `pg_trgm`, no `CREATE EXTENSION` at all.** Full-text search is a native **inverted index** instead:
  1. `CREATE TEXT SEARCH DICTIONARY <name> AS split_text(...) | normalize_tokens(...) WITH (frequency, position);` (there's no built-in "english"/"simple" dictionary - see `internal/store/migrations/00004_create_compliance_reports.sql` for the one this project defines).
  2. `CREATE INDEX <name> ON <table> USING inverted (col1 <dict>, col2 <dict>, ...);`
  3. **Query by selecting `FROM` the index name, not the base table**: `SELECT ... FROM <index_name> WHERE col @@ 'query' ORDER BY BM25(<index_name>.tableoid) DESC;`. The index-as-relation exposes every column of the underlying table, so ordinary filters combine with `@@` in the same query (see `internal/store/reports.go`'s `Search` method).
  4. **The index is near-real-time, not immediately consistent** (a default `refresh_interval` of ~1000ms): a row inserted and immediately searched for may not appear yet. Don't assume ingest-then-search is synchronous; `internal/store/store_test.go`'s `TestReportStoreSearch` polls for exactly this reason.
- **No `ALTER TABLE ... ADD FOREIGN KEY`.** Foreign keys must be declared inline in the original `CREATE TABLE`, which fixes migration ordering (a referenced table's migration must come first) and means a FK can't be retrofitted without recreating the table.
- **`gen_random_uuid()` works as a built-in**, no extension needed.
- **goose's own bootstrap is incompatible**: its default version-table DDL uses `GENERATED BY DEFAULT AS IDENTITY`, which SereneDB rejects. `internal/store/migrate.go`'s `ensureGooseVersionTable` pre-creates that table with `SERIAL` instead, which goose then treats as already-bootstrapped. Don't remove this; `goose.Up` will fail cold without it.
- `TIMESTAMPTZ`, `now()`, `BEGIN`/`COMMIT`/`RETURNING`, and `INSERT ... ON CONFLICT ... DO UPDATE` all work normally.
- `ALTER TABLE ... ADD COLUMN` (a `JSON NOT NULL DEFAULT '[]'` column included) and `DROP COLUMN`, `INSERT ... SELECT [DISTINCT]`, `DROP TABLE`, and `DELETE ... WHERE NOT EXISTS (subquery)` work (spiked 2026-12-11). A unique violation is SQLSTATE `23505` and a malformed UUID `22P02`, as in PostgreSQL. A constraint can't be changed in place: recreate the table and copy the rows, as `00008_create_profile_versions.sql` does.
- Spiked 2026-12-16 on SereneDB 26.11.2, for retention:
  - `ALTER TABLE ... ALTER COLUMN ... DROP NOT NULL` works, and so does `SET NOT NULL`, which refuses while a NULL is present. So NOT NULL, unlike UNIQUE, can change in place.
  - Window functions work inside a subquery, and `LIMIT` works inside an `IN (subquery)`, with a bind parameter too: `DELETE FROM t WHERE id IN (SELECT id FROM (SELECT id, row_number() OVER (PARTITION BY node_name ORDER BY start_time DESC, id DESC) AS rn FROM t WHERE org = $1) r WHERE rn > $2 LIMIT $3)`. So does `UPDATE ... WHERE id IN (...)`, a CTE before `DELETE`, and `DELETE ... USING`.
  - It's a column store: those statements plan as a hash semi-join over a sequential scan of the table's id column, not primary-key lookups (a literal `IN ('uuid', ...)` list too). It's still fast: 1,000 rows out of 1M took about 30 ms, and the whole-org window about 14 ms.
  - Two statements writing the same row at once: one fails with SQLSTATE `40001` ("Conflict on tuple deletion!", "Conflict on update!"). Retry it (`store.IsWriteConflict`). Writes to different rows, such as an ingest insert beside a prune delete, don't conflict.
  - `json_array_elements(x) e`: read an element as `e.value`. The bare alias `e` is a record there, and `e ->> 'k'` is silently NULL rather than an error, unlike PostgreSQL. `json_agg`, `left()`/`rtrim()` on `json::text`, and a cast back to `json` work.
  - Deleting rows also takes them out of the inverted index (within its refresh interval).
  - `generate_series`, `make_interval`, `pg_sleep`, and `(n || ' minutes')::interval` work.
- Spiked 2026-12-16 on SereneDB 26.11.2, for trimming resources (migration 00010):
  - `ADD COLUMN ... TEXT NOT NULL DEFAULT 'all'` fills existing rows with the default, and `DROP COLUMN` undoes it.
  - `json_array_elements(x) WITH ORDINALITY AS e(value, n)`, `json_agg(e.value ORDER BY e.n)`, `json_typeof`, `json_array_length`, and `count(*) FILTER (WHERE ...)` work. `json_agg` keeps each element's text as stored and joins them with `, `. `->>` on a string or number element is NULL, not an error.
  - A correlated subquery works in `UPDATE ... SET col = (SELECT ... FROM json_array_elements(t.col) ...)`, but **SereneDB evaluates it even for rows a surrounding `CASE` skips**, and `json_array_elements` fails on a scalar or object ("cannot call json_array_elements on a scalar"). So guard its argument, not just the result: `json_array_elements(CASE WHEN json_typeof(c) = 'array' THEN c ELSE '[]'::json END)`.
  - Filtering ~1.2 MB JSON arrays in SQL costs about 2 to 7 ms a row: one `UPDATE` trimming 25 such rows took about 200 ms, 100 rows about 600 ms. Identical values are much cheaper (the column store seems to dedupe them), so time with distinct rows.

## Divergences from cinc-server-ng

cinc-server-ng is explicitly single-process and non-HA (SQLite backend, auto-migrate-on-every-boot, "run one instance, never several" deployment guidance). Cinc Collector needs real HA/DR, so:

- **Migrations are a separate, explicit step** (`cinc-collector migrate`), not run automatically on every boot: N replicas starting concurrently against a shared database would race if migrations auto-ran.
- **The app tier is stateless and horizontally scalable** - run N replicas behind a load balancer, which cinc-server-ng's own docs explicitly say never to do with *it*.
- Structured logging uses stdlib `log/slog` rather than cinc-server-ng's plain `fmt.Fprintf` banners, since this is meant to run as an unattended production service from day one, not just a dev convenience binary.

## Known risks, tracked deliberately

- **SereneDB's HA/clustering story is unproven.** Its README claims "high availability" but no HA/failover/clustering docs exist, and a line in it ("the complete single-node version is and always will be Apache 2.0") hints a multi-node capability may eventually be a paid tier. Run single-node for now; this needs to be re-resolved before any real production rollout. See `docs/specs/`.
- **Backup/DR is more limited than plain Postgres**: no `pg_dump`, no WAL archiving, no point-in-time recovery. Only online file-copy backup and volume snapshots.
- **Retention is opt-in, per org.** With no saved settings an org keeps every `converge_runs`/`compliance_reports` row forever, as before retention existed, and SereneDB grows without bound (2 to 5 TB a day for 100,000 nodes, mostly `converge_runs.raw_message`). Size storage for the settings each org actually saves: see "Report retention" below and `docs/DEPLOYMENT.md`'s sizing note.

## Report retention

- **Settings** live in `retention_settings` (migration 00009; 00010 added `converge_resources` and `last_prune_resources_trimmed`), one row per org that has saved any, made over `GET`/`PUT /api/v0/retention` (permission `retention:admin`) or `cinc-collector retention set`. No row means the defaults: keep everything. For runs: `keep_per_node`, `max_age_days`, `raw_messages` (`all`, `latest`, `none`), and `resources` (`all`, `changed`); for compliance reports: `keep_per_node` and `max_age_days`. 0 is no limit. `docs/API.md` has the contract, which cinc-dashboard's Admin page uses; don't change its JSON without changing the dashboard. In a PUT, `converge_runs.resources` alone is optional (left out or null, the saved value stays), so cinc-dashboard 0.1.6, which predates it, keeps working; the handler reads the saved value first. `store.RetentionStore.Put` saves an empty `Resources` as `all`.
- **The ranges are checked in Go** (`retention.Validate`), not by CHECK constraints, since SereneDB can't change a constraint in place.
- **`retention:admin`** is org-wide, in the `admin` preset. Migration 00009 gave it to every key that held `keys:admin`, by appending to `tokens.grants` in SQL, so dev's dashboard key needed no manual step.
- **The pruner** (`retention.Pruner`) runs in every replica, started by `server.Start`: the first pass about a minute after start, then every `-retention-interval` (`CINC_COLLECTOR_RETENTION_INTERVAL`, default `1h`, `0` turns it off), each wait plus up to 10% at random. Drain and shutdown cancel it between statements. For each org with saved settings it deletes runs by age, then by count, clears raw messages, trims resources, then deletes reports by age and by count. Each statement picks at most 1,000 rows afresh (the `store.RetentionStore` methods; 25 for trimming, `TrimBatchSize`), and is repeated until it changes fewer; a `40001` write conflict with another replica is retried with backoff. No locks, so replicas pruning at once just share the work. Each org's pass is logged at INFO (ERROR if it failed, which doesn't stop other orgs) and recorded as its `last_prune`; a pass cut short by shutdown is logged but not recorded. `cinc-collector retention prune -org` runs one pass now.
- **Trimming resources** (`resources: changed`, `RetentionStore.TrimRunResources`): one SQL `UPDATE` per batch filters each picked run's `resources` with `json_array_elements`/`json_agg`, keeping elements whose `status` is `updated` or `failed` in their order, and sets `converge_runs.resources_kept` (migration 00010, default `'all'`) to `'changed'`. It picks only runs still `'all'` with non-NULL resources, so it's idempotent and never touches a run that has only started; a non-array value is only marked. Doing it in one statement means no read-modify-write race with ingest or another replica: a collision is a `40001`, retried. Counts and the raw message are untouched, and nothing restores a trimmed run, so switching back to `all` only affects new runs. Each pass records the count as `last_prune.resources_trimmed`. `store.ResourceChanged` and the SQL both spell out the two statuses; change both together.
- **It never touches `nodes`.** A node whose runs are all deleted keeps its row and a `latest_run_id` that 404s.
- **Ingest** stores `raw_message` as NULL for an org with `raw_messages: none` (`converge_runs.raw_message` is nullable since 00009), and for an org with `resources: changed` stores only the changed resources and `resources_kept = 'changed'` on the run_converge; the raw message stays as sent, every resource included. A run_start always stores `'all'` (it has no resources yet), so a run whose run_converge reached a replica with a stale cache, or one of the previous release, is still trimmed later. It reads the settings from `retention.Cache` (`Converge`), which re-reads the whole table at most every 60 s, so ingest adds no database read per report. A PUT updates the local replica's cache at once; other replicas take up to 60 s.
- **The run list** (`GET /api/v0/nodes/{name}/runs`, `RunStore.ListByNode`) doesn't select `resources` or `raw_message`, which are 0.5 to 1 MB a run for a real node, and answers them as `null`; its `limit` is capped at 200. The run itself (`GET /api/v0/runs/{id}`) still has both. Both have `ResourcesKept`.
- **Measured sizes** (one real node, 289 runs, 2026-12-16): `resources` 323 KB a run on average, 1.09 MB at most; `raw_message` 478 KB, 1.34 MB at most. `docs/DEPLOYMENT.md`'s sizing note works from these.
- **Cost** (from the spike): the whole-org window is about 14 ms over 1M rows, and one 1,000-row delete about 30 ms. A first pass over 1M runs with `keep_per_node` set is about 1,000 statements, half a minute. Trimming is far costlier, since it reads and rewrites each run's resources: about 200 ms per 25 runs of 1.2 MB, so a first trim of 1M such runs is about 40,000 statements, a couple of hours.

## Testing

- `go test ./...` needs no external services by default (matches cinc-server-ng's convention) - DB-touching tests in `internal/store` skip themselves unless `CINC_COLLECTOR_TEST_DB_DSN` is set.
- `internal/automate`'s tests use real example payloads in `testdata/` as golden fixtures, built from the actual Chef/InSpec source field lists, not synthetic data.
- Local dev DB: `make dev-up && make dev-migrate`, then `CINC_COLLECTOR_TEST_DB_DSN=postgres://postgres:postgres@localhost:7890/postgres?sslmode=disable go test ./internal/store/...`. The same variable turns on the DB-backed tests in `internal/api`, `internal/retention`, and `cmd/cinc-collector`. Every test makes its own org, so they can share one database.
- CI (`.github/workflows/ci.yml`) runs the whole suite twice: without a database, then with that variable set against a `serenedb/serenedb` service container, migrated once first (go test runs packages in parallel, and several migrating a fresh database at once collide: `ensureGooseVersionTable` checks, then creates). The image isn't pinned, so it tracks SereneDB's latest. Lint uses golangci-lint pinned in that file; it must be built with a Go at least as new as `go.mod`'s, so raise it when `go.mod`'s Go goes up. Every action is pinned by commit SHA, as in cinc-server-ng. The `xgrep` code-scanning check fails on new error or high-severity alerts; triage a false positive with a short reason in a comment on the line directly above, ending `nogrep: <rule-id>` (xgrep ignores `// nosemgrep:`, which older code in all three repos still uses).
