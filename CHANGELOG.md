# Changelog

All notable changes to this project are documented in this file. Versions
follow [semantic versioning](https://semver.org/): new features raise the
minor version, fixes the patch version. Releases up to 0.1.6 raised only the
patch version, features included.

## Unreleased

- Release images on GHCR now carry an SPDX SBOM and a signed SLSA
  provenance attestation, as cinc-server-ng's and cinc-dashboard's do.
  Verify one with
  `gh attestation verify oci://ghcr.io/<owner>/cinc-collector:<tag> --owner <owner>`.
  Release builds use no Actions cache.
- CI: the lint job runs again. `golangci-lint-action@v6` had installed a
  golangci-lint built with Go 1.24, which refuses this module's Go 1.27.
  The linter is now pinned at 2.16.0. The SereneDB step runs every
  database-backed test, not only `internal/store`'s. A security scan
  (xgrep) runs on pull requests and `main`, and every action is pinned by
  commit SHA.

## 0.2.0 - 2026-12-16

- The Helm chart is versioned with the app from here on: chart 0.2.0,
  `appVersion` 0.2.0. It had stayed at 0.1.0 through 0.1.6, though 0.1.4
  added the `/tmp` volume and 0.1.6 the `retentionInterval` value.
- A new retention setting, `converge_runs.resources`: `all` (the default,
  as before) or `changed`, which keeps only the resources whose `status`
  is `updated` or `failed`. Under `changed`, ingest stores only those, and
  the pruner trims runs stored earlier, 25 a statement, counting them in
  `last_prune` as `resources_trimmed`. Each run's counts stay as sent, and
  its raw message keeps every resource, so `changed` saves real space only
  with `raw_messages` `latest` or `none`. Switching back to `all` restores
  nothing. `PUT /api/v0/retention` takes it as optional: left out, the
  saved value stays, so cinc-dashboard 0.1.6, which doesn't send it, keeps
  working. CLI: `retention set -converge-resources all|changed`.
- Each run has `ResourcesKept` (`all` or `changed`), in the run list and
  the run itself, saying what its `Resources` hold. Runs stored earlier
  read `all`.
- Migration 00010 adds the setting, the run marker and the counter. Run
  `cinc-collector migrate` before upgrading; replicas of the previous
  release keep working against the migrated database.

## 0.1.6 - 2026-12-16

- Report retention, set per org. `GET`/`PUT /api/v0/retention` (new
  permission `retention:admin`) and `cinc-collector retention
  show|set|prune` set how many runs and compliance reports to keep per
  node, a maximum age for each, and which runs keep their raw message
  (`all`, `latest` or `none`). With no settings saved, an org keeps
  everything, as before.
- Every replica prunes in the background: about a minute after it starts,
  then every `-retention-interval` (`CINC_COLLECTOR_RETENTION_INTERVAL`,
  Helm `retentionInterval`; default `1h`, `0` turns it off). It deletes
  1,000 rows a statement, retries a write conflict with another replica,
  logs one line per org, and records each pass as the org's `last_prune`.
  It never touches the `nodes` table.
- With `raw_messages: none`, ingest stores runs without their raw message.
- `GET /api/v0/nodes/{name}/runs` no longer returns each run's `Resources`
  and `RawMessage` (both `null`), which were up to a megabyte a run, and
  caps `limit` at 200. `GET /api/v0/runs/{run_id}` still has both;
  `RawMessage` is `null` there when retention dropped it.
- The `admin` preset includes `retention:admin`. Migration 00009 adds it to
  every key that already held `keys:admin`. Run `cinc-collector migrate`
  before upgrading.

## 0.1.5 - 2026-12-15

- A profile upload is refused (400) unless InSpec could run it: the deepest
  folder holding every file must hold `inspec.yml` (InSpec's own rule), and
  macOS `._` AppleDouble files are refused, naming one.
- A compliance report for a scan that couldn't run (top-level `status`
  `failed`, with `status_message` and no profiles) is stored as failed, as
  is one where InSpec marked a profile `failed`. Earlier versions stored
  both as passed.

## 0.1.4 - 2026-12-14

- A converge report is stored when a resource has `ignore_failure :quiet`.
  The value is kept as sent (a boolean or `"quiet"`); decoding it as a
  boolean failed the whole report.
- Helm chart: an `emptyDir` at `/tmp`, which every profile upload needs to
  buffer its body under a read-only root filesystem.

## 0.1.3 - 2026-12-11

- The profile library: profiles live in per-org namespaces
  (`<namespace>/<name>`), made by an admin before anything is published to
  them, with versions, and the highest version served by default.
  Re-uploading a version answers 409.
- Keys hold explicit permissions (`reports:write`, `reports:read`,
  `profiles:read`, `profiles:write`/`profiles:delete` per namespace,
  `namespaces:admin`, `keys:admin`), with presets `server`, `ingest`,
  `read-only`, `publisher` and `admin`, an optional expiry, and HTTP admin
  routes (`/api/v0/keys`, `/api/v0/whoami`, `/api/v0/namespaces`).
- Needs migrations 00006–00008. 00007 gives each existing key what it could
  do before, minus the two admin permissions. 00008 moves existing profiles
  into a `default` namespace per org.

## 0.1.2 - 2026-12-10

- A failed chef-client run's report is stored: Chef's `error.description`
  is an object, not a string.
- Empty lists are returned as `[]`, not `null`.
- An ingest failure is logged with its cause.
