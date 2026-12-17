# cinc-collector

Cinc Collector is a Chef Automate-compatible data-collector backend, written in Go. It accepts chef-client converge reports and InSpec compliance scan reports, stores them queryably, serves that data to Cinc Console, and acts as a store for InSpec profiles that Cinc Auditor and chef-client pull for compliance runs.

It is designed the same way `cinc-server-ng` (its sibling project) is: a single Go binary, minimal dependencies, and the same code path for a developer's workstation and a horizontally-scaled production deployment.

## Why Cinc Collector

`cinc-server-ng` can reverse-proxy chef-client converge reports and InSpec compliance-scan reports to a downstream data-collector service, the same way Chef Infra Server's `data_collector` configuration does. It never stores this data itself, it only forwards it. Cinc Collector is that downstream service.

## Architecture

- **One datastore**: [SereneDB](https://serenedb.com), an Apache-2.0, Postgres-wire-protocol-compatible database with a native full-text/BM25 search index built in. No separate search engine to operate. See `docs/specs/` for why this was chosen over plain PostgreSQL and over ParadeDB.
- **Stateless app tier**: the collector binary holds no state of its own, so N replicas can run behind a load balancer for horizontal scaling and rolling deploys.
- **Pluggable blob storage** for InSpec profile tarballs: local filesystem for dev, S3-compatible (AWS S3 or MinIO-alike) for production.
- **One API-key model** across every API surface: ingest, query, and the profile store. Each key belongs to one org and holds explicit permissions, with uploads and deletes scoped to profile namespaces.

See `CLAUDE.md` for a deeper architecture walkthrough and `docs/specs/` for the design decisions behind the above.

## Quickstart

```sh
make dev-up       # starts a local SereneDB in Docker
make dev-migrate  # applies the schema
make run          # starts cinc-collector against it, on :8891
```

Then, in another terminal:

```sh
go run ./cmd/cinc-collector token create -db-dsn "postgres://postgres:postgres@localhost:7890/postgres?sslmode=disable" -name my-client -org acme -preset admin
```

Use the printed key as a bearer token against the API below.

## API

The full reference, with request and response shapes and a CI example, is
[`docs/API.md`](docs/API.md). In short:

- `POST /data-collector/v0`: Chef Automate-compatible ingest. Takes chef-client `run_start`/`run_converge` messages and InSpec `automate`-reporter compliance reports. Needs `reports:write`.
- `GET /api/v0/nodes`, `/api/v0/nodes/{name}`, `/api/v0/nodes/{name}/runs`, `/api/v0/nodes/{name}/compliance`, `/api/v0/runs/{run_id}`, `/api/v0/compliance/reports/{report_id}`, `/api/v0/compliance/search?q=...`: the query API Cinc Console uses. Needs `reports:read`.
- `POST /api/v0/profiles/{namespace}` (body: the profile's `.tar.gz`; name and version come from its `inspec.yml`), `GET /api/v0/profiles`, `GET /api/v0/profiles/{namespace}/{name}/tar` (the highest version), `GET /api/v0/profiles/{namespace}/{name}/{version}/tar`, `DELETE /api/v0/profiles/{namespace}/{name}/{version}`: the InSpec profile store. A version is published once; uploading it again is refused with 409.
- `GET|POST /api/v0/namespaces`, `DELETE /api/v0/namespaces/{name}`: profile owner namespaces, created by an admin before anything is published to them.
- `GET|POST /api/v0/keys`, `DELETE /api/v0/keys/{id}`, `GET /api/v0/whoami`: API key administration.
- `GET|PUT /api/v0/retention`: the org's report retention settings (`retention:admin`). By default everything is kept; each replica prunes under the saved settings every hour.
- `GET /_status`: unauthenticated health/readiness probe.
- `GET /_stats`: Prometheus-format metrics, behind HTTP Basic auth (`-stats-user` / `CINC_COLLECTOR_STATS_PASSWORD`). With no password set it's off and answers 403.

Every error response is JSON: `{"error": ["message", ...]}`.

### Auth

Every route but `/_status` and `/_stats` takes an API key as `Authorization: Bearer <key>`. The ingest endpoint also accepts `X-Data-Collector-Token: <key>`, since neither of its real callers (chef-client's `data_collector` handler, reaching it via cinc-server-ng's reverse proxy, which injects this header, and InSpec's own `automate` reporter, which sends it directly) can be reconfigured to send `Authorization: Bearer` instead.

A key belongs to one org, and everything it does is scoped to that org. It holds explicit permissions: `reports:write`, `reports:read`, `profiles:read`, `profiles:write` and `profiles:delete` (each for named namespaces, or `*`), `namespaces:admin`, `keys:admin`, and `retention:admin`, plus `reports:write-any-org`, which lets cinc-server-ng's key file runs for every org it serves and is granted only with the CLI. Presets cover the usual cases: `server`, `ingest`, `read-only`, `publisher`, and `admin`. A key may expire. Manage keys and namespaces over the API (with a `keys:admin` or `namespaces:admin` key) or with the CLI:

```sh
cinc-collector token create -org <org> -name <name> -preset <preset> [-namespaces a,b] [-expires 90d] [-description ...]
cinc-collector token create -org <org> -name <name> -permissions "reports:read; profiles:write=security"
cinc-collector token update -name <name> -preset <preset>
cinc-collector token list [-org <org>]
cinc-collector token revoke -name <name>
cinc-collector namespace create|list|delete -org <org> [-name <name>] [-description ...]
cinc-collector retention show|prune -org <org>
cinc-collector retention set -org <org> [-converge-keep N] [-converge-max-age-days N] [-raw-messages all|latest|none] [-compliance-keep N] [-compliance-max-age-days N]
```

The first `admin` key has to come from the CLI.

## Configuration

No config file: flags with `CINC_COLLECTOR_*` environment variable fallbacks, matching cinc-server-ng's own approach. Run `cinc-collector -h` for the full list. Secrets (`CINC_COLLECTOR_STATS_PASSWORD`) are read from the environment only, never from a flag, so they never show up in `--help` output or a process listing.

## Development

See `docs/DEVELOPMENT.md`.

## Deployment / HA / DR

See `docs/DEPLOYMENT.md`.

## License

Apache-2.0, matching cinc-server-ng and the rest of the Cinc project. Note that SereneDB (the datastore Cinc Collector depends on) is itself Apache-2.0 for its Community edition; see `docs/specs/` for the full licensing trail considered when choosing it.
