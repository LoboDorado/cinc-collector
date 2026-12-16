# Deployment

## Topology

Cinc Collector's app tier is stateless: run N replicas behind a load balancer. This is the opposite of cinc-server-ng's own deployment guidance ("put one active instance behind a load balancer, never several") — that's safe here specifically because all durable state lives in SereneDB and blob storage, not in-process.

```
                     ┌──────────────┐
  chef-client / ──►  │ load balancer│ ──► cinc-collector (N replicas, stateless)
  InSpec / Console   └──────────────┘            │
                                                   ▼
                                     SereneDB (single-node)   blob storage (S3/MinIO-alike or local disk)
```

## Database: SereneDB

**Run single-node for now.** SereneDB's own README claims "horizontal scalability, high availability... for production deployments," but as of this writing there is no published HA/clustering/failover/read-replica documentation, and a separate line in the README ("the complete single-node version is and always will be Apache 2.0") suggests a future multi-node capability may be a paid tier rather than something available for free. Re-evaluate this before depending on SereneDB for a deployment that needs automatic database failover; until then, treat a SereneDB outage as something that needs a backup/restore response, not automatic failover.

### Backup/restore

SereneDB's backup story is more limited than plain PostgreSQL's:

- **Online file-copy backup**: `pg_backup_start()` / `pg_backup_stop()`, which lets you copy the data directory while the server keeps serving reads and writes.
- **Volume snapshots** of the underlying disk work.
- **pgBackRest** works, but for **full backups only** — no incremental backups, no point-in-time recovery.
- **No WAL archiving**, and `pg_dump` is not a supported backup path.

Plan your RPO/RTO around full-backup-or-snapshot recovery, not point-in-time recovery.

### Tuning

SereneDB's full-text search is IResearch-backed. On startup it warns if `vm.max_map_count` is below 262144 ("large segment counts may fail to mmap"); set it on the host:

```sh
sudo sysctl -w vm.max_map_count=262144
```

### Sizing and report retention

The collector deletes nothing unless an org's retention settings say to (cinc-dashboard's Admin page, `PUT /api/v0/retention`, or `cinc-collector retention set`; see `docs/API.md`). Without them, storage grows with every report: a fleet of 100,000 nodes converging every 30 minutes adds 2 to 5 TB a day, mostly each run's `raw_message`.

With retention set, storage is bounded by nodes × `keep_per_node` × row size, for each table (plus whatever `max_age_days` lets through when `keep_per_node` is 0). A converge run's row is a small summary, its `resources`, and its `raw_message`: the whole `run_converge` message, node object and every resource included. Measured on one real node's 289 stored runs: `resources` averaged 323 KB a run (1.09 MB at most), and `raw_message` 478 KB (1.34 MB at most). `raw_messages` is the setting for the raw message:

- `all`: nodes × `keep_per_node` × (summary + resources + raw message).
- `latest`: nodes × `keep_per_node` × (summary + resources), plus nodes × one raw message (48 GB for 100,000 nodes at the measured average, 134 GB at the largest).
- `none`: nodes × `keep_per_node` × (summary + resources).

`resources` stays on every run kept, so it dominates once raw messages are dropped: with `none` and `keep_per_node: 1`, 100,000 nodes still hold 32 GB of resource lists at the measured average, and 110 GB if every node's were as large as the largest. Most of a converged node's resources are `up-to-date` or `skipped`, so `converge_runs.resources: changed` keeps only the ones that were `updated` or `failed`, usually a small fraction of the list; in the formulas above, resources is then only the changed ones. Ingest stores only those, and the pruner trims runs stored earlier (25 a statement), marking each `ResourcesKept: changed`. The raw message keeps every resource, so `changed` saves real space only with `raw_messages` `latest` or `none`. Trimming can't be undone: switching back to `all` restores nothing.

Each run's resources are also written once before any pruning: 100,000 nodes converging every 30 minutes write 1.5 TB of resource lists a day at the measured average (100,000 × 48 × 323 KB), up to 5 TB at the largest. With `changed`, ingest writes only the changed ones; the raw message is still written whole under `raw_messages` `all` or `latest` (`latest` clears it at the next pass), and not at all under `none`.

Compliance reports are smaller, and compliance usually needs only each node's current report: `compliance_reports.keep_per_node: 1`. Measure an org's average sizes before choosing, and again after trimming:

```sql
SELECT resources_kept, count(*), avg(length(raw_message::text)), avg(length(resources::text)),
       max(length(resources::text))
  FROM converge_runs WHERE org = 'acme' GROUP BY resources_kept;
```

Each replica runs the pruner every `-retention-interval` (`CINC_COLLECTOR_RETENTION_INTERVAL`, Helm `retentionInterval`; default `1h`, `0` turns it off), the first pass about a minute after it starts. Deletes go 1,000 rows a statement, and trimming resources 25 runs a statement (a local test took about 200 ms for 25 runs of 1.2 MB), so a first pass over a large table runs as many short statements rather than one long one; replicas pruning at once share the work. A first trimming pass over 1,000,000 runs of about 1 MB is about 40,000 statements, a couple of hours. How soon SereneDB gives a deleted or trimmed row's disk space back hasn't been measured, so watch the volume after a first large pass. Each pass logs one INFO line per org with its counts (`retention: pruned`), or an ERROR line, and records itself as the org's `last_prune`.

### Search consistency

The inverted index backing `GET /api/v0/compliance/search` is near-real-time, not immediately consistent (a default `refresh_interval` of about 1 second). A compliance report ingested and immediately searched for may not appear in search results for up to roughly a second. Design any "just happened" UI around this (e.g. polling briefly, or reading the node/report detail endpoints directly rather than search, right after ingest).

## Blob storage

- **Local filesystem** (`-profile-storage=local`, the default): fine for a single-node/dev deployment; durability is whatever the underlying disk/volume provides.
- **S3-compatible** (`-profile-storage=s3`): point `-s3-bucket`/`-s3-endpoint`/`-s3-region` at AWS S3 or any S3-compatible service you self-host. Credentials come from the AWS SDK's default credential chain (environment variables, shared config, IAM role) — there are no custom credential flags. The Helm chart sets `AWS_ACCESS_KEY_ID`/`AWS_SECRET_ACCESS_KEY` from `s3.accessKeyId`/`s3.secretAccessKey` for a service that needs a static key pair. If an S3-compatible service rejects uploads after an AWS SDK upgrade, set `AWS_REQUEST_CHECKSUM_CALCULATION=when_required` and `AWS_RESPONSE_CHECKSUM_VALIDATION=when_required` (the chart's `s3.requestChecksumCalculation`/`s3.responseChecksumValidation`).

Note: MinIO's Community Edition stopped publishing usable public Docker images at some point in 2026 (Community Edition became source-distribution-only); it is not bundled in `dev/docker-compose.yml` for this reason. If you want to exercise the S3 backend locally, point `-s3-endpoint` at whatever S3-compatible service you have available.

## TLS

`-tls-cert`/`-tls-key` enable TLS termination directly in the binary. Otherwise, terminate TLS at a reverse proxy/load balancer in front of it, same as you would for cinc-server-ng.

## Health checks and graceful shutdown

- `GET /_status` is the readiness/liveness probe: 200 normally, 503 while draining or if SereneDB is unreachable.
- On `SIGTERM`/`SIGINT`, the process calls `Drain()` (flips `/_status` to 503 and disables keep-alives) then, after `-shutdown-delay`, `Stop()` (graceful HTTP shutdown bounded by `-shutdown-timeout`). Set your orchestrator's termination grace period above `shutdown-delay + shutdown-timeout` so in-flight requests always finish before the process is killed.
- `cinc-collector healthcheck` self-probes `/_status` and exits non-zero on failure — used as the Docker `HEALTHCHECK` and usable as a Kubernetes exec probe too, since the distroless runtime image has no shell/curl.

## Migrations

Migrations are **not** applied automatically on boot (unlike cinc-server-ng's SQLite backend, which is safe to auto-migrate because it's single-process). Run `cinc-collector migrate -db-dsn "$DSN"` as an explicit step before rolling out a new version — a CI job, a Kubernetes `Job`/init container, or by hand — never let replicas race to migrate concurrently.
