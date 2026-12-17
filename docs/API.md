# Cinc Collector HTTP API

Every route below lives under the collector's base URL, for example
`https://collector.example.com`. Requests and responses are JSON unless a
route says otherwise. Errors are always `{"error": ["message", ...]}` with a
4xx or 5xx status.

## Authentication and permissions

Every route except `/_status` takes an API key:

```http
Authorization: Bearer cinc_<64 hex characters>
```

`POST /data-collector/v0` also accepts `X-Data-Collector-Token: <key>`,
which is what chef-client (through cinc-server-ng) and InSpec's `automate`
reporter send.

A key belongs to one **org**, and every request it makes is scoped to that
org: it sees and changes only that org's reports, namespaces, profiles, and
keys. A route that takes `?org=<org>` refuses it with 403 unless it names the
key's org.

A key holds a set of **permissions**:

| Permission | Allows | Scoped to namespaces |
|---|---|---|
| `reports:write` | sending reports to `POST /data-collector/v0` | no |
| `reports:write-any-org` | with `reports:write`, filing runs under any org they name (CLI only, below) | no |
| `reports:read` | the node, run, and compliance report routes | no |
| `profiles:read` | listing namespaces and profiles, downloading tarballs | no |
| `profiles:write` | publishing a profile version | yes |
| `profiles:delete` | deleting a profile version | yes |
| `namespaces:admin` | creating and deleting namespaces | no |
| `keys:admin` | creating, listing, and revoking keys | no |
| `retention:admin` | reading and changing the org's report retention | no |

A namespace-scoped permission names the namespaces it covers, or `*` for
all of the org's namespaces. In JSON, a key's permissions are a list of
grants:

```json
[
  {"permission": "profiles:read"},
  {"permission": "profiles:write", "namespaces": ["security"]},
  {"permission": "profiles:delete", "namespaces": ["security"]}
]
```

Most keys use a **preset**:

| Preset | Permissions | For |
|---|---|---|
| `server` | `reports:write`, `profiles:read` | cinc-server-ng's forwarding key |
| `ingest` | `reports:write` | a standalone `inspec exec --reporter automate` |
| `read-only` | `reports:read`, `profiles:read` | dashboards, auditors |
| `publisher` | `profiles:read`, plus `profiles:write` and `profiles:delete` on given namespaces | people and CI pipelines that publish profiles |
| `admin` | everything, on every namespace: `reports:write`, `reports:read`, `profiles:read`, `profiles:write=*`, `profiles:delete=*`, `namespaces:admin`, `keys:admin`, `retention:admin` | cinc-dashboard; administrators |

`reports:write-any-org` is the one permission that reaches past the key's
org. Only cinc-server-ng's forwarding key needs it, and only when the server
serves more than one org: the server forwards every org's reports with that
one key. No preset includes it (not even `admin`), and `POST /api/v0/keys`
refuses it with 403, so a `keys:admin` key can't hand it out. Grant it with
the CLI:

```sh
cinc-collector token update -name cinc-server-ng-proxy \
  -permissions 'reports:write; reports:write-any-org; profiles:read'
```

`retention:admin` came in with migration 00009, which gave it to every key
that already held `keys:admin`, so keys made from the `admin` preset before
it existed have it too.

A key may have an expiry, after which it gets 401 `key expired at ...`. A
revoked key gets 401 `invalid or revoked token`. A key lacking a route's
permission gets 403 `this key lacks the <permission> permission`; one
lacking it in a namespace gets 403 naming the namespace.

The first key has to come from the CLI, since minting one over HTTP takes a
key with `keys:admin`:

```sh
cinc-collector token create -org acme -name admin-bootstrap -preset admin
```

### Acting for a person

A trusted caller acting for a signed-in person (cinc-dashboard) sends
`X-Cinc-Acting-User: <username>`. It grants nothing: the collector records
it with the key's name, as a key's `CreatedBy` or a profile version's
`UploadedByUser`.

## Profiles

A profile is `<namespace>/<name>`, with any number of versions. An admin
creates a namespace before anything can be published to it. A profile's
name and version come from its `inspec.yml`; each version is published
once.

Nodes run a profile from here through cinc-server-ng: with
`node['audit']['fetcher'] = 'chef-server'`, a profile listed as
`{ 'compliance' => '<namespace>/<name>' }` is downloaded through the server,
which holds the key.

### `POST /api/v0/profiles/{namespace}`

Publishes a profile version. Needs `profiles:write` on the namespace.

The body is the profile as a gzipped tar (`Content-Type:
application/gzip`), as `inspec archive` writes it. The collector refuses a
tarball that InSpec on a node couldn't run, so it fails here rather than
in every node's scan:

- InSpec takes the deepest folder holding every file as the profile, and
  needs an `inspec.yml` directly in it. So `inspec.yml` is at the root, or
  in a folder that holds everything else, as `tar czf p.tar.gz p/` writes
  it. A file beside that folder, even a `.DS_Store`, is refused.
- macOS `tar` adds an AppleDouble file, `._<name>`, for each file with
  extended attributes (a browser's quarantine flag is one). Any `._` file
  is refused. `inspec archive` doesn't write them; with `tar`, set
  `COPYFILE_DISABLE=1`.

The tarball must also not contain absolute paths, `..` segments, or links
pointing outside it.

```sh
inspec archive ./cis-rhel9                       # writes cis-rhel9-1.2.0.tar.gz
curl -sS -H "Authorization: Bearer $KEY" -H 'Content-Type: application/gzip' \
  --data-binary @cis-rhel9-1.2.0.tar.gz https://collector.example.com/api/v0/profiles/security
```

201, with the stored version:

```json
{
  "ID": "…", "Org": "acme", "Namespace": "security", "Name": "cis-rhel9", "Version": "1.2.0",
  "Title": "CIS RHEL 9", "Summary": "…", "Maintainer": "Security team",
  "SHA256": "…", "SizeBytes": 48213, "Metadata": { "…": "the inspec.yml, as JSON" },
  "UploadedBy": "<key id>", "UploadedByUser": "", "UploadedAt": "2026-12-11T15:00:00Z"
}
```

| Status | When |
|---|---|
| 400 | Not a gzipped tar, no `inspec.yml` where InSpec looks for it, a `._` file, no or a malformed name or version, an unsafe path. The message says which |
| 403 | The key may not publish to the namespace |
| 404 | The namespace doesn't exist |
| 409 | That version is already published. The stored tarball is left alone: publish the change as a new version, or delete the old one first |

### `GET /api/v0/profiles`

Lists the org's profile versions, newest upload first. `?namespace=` and
`?name=` narrow it. Needs `profiles:read`.

### `GET /api/v0/profiles/{namespace}/{name}/tar`

Downloads the highest version (by version number: 1.10.0 is after 1.9.0).
Needs `profiles:read`. `X-Profile-Version` names the version served.

### `GET /api/v0/profiles/{namespace}/{name}/{version}/tar`

Downloads one version. Needs `profiles:read`. 404 `profile not found`, or
404 `profile tarball missing from blob storage` if its file was removed from
the bucket behind the collector's back.

### `DELETE /api/v0/profiles/{namespace}/{name}/{version}`

Deletes one version and its tarball. Needs `profiles:delete` on the
namespace.

## Namespaces

### `GET /api/v0/namespaces`

Lists the org's namespaces. Needs `profiles:read`.

### `POST /api/v0/namespaces`

Needs `namespaces:admin`.

```json
{"name": "security", "description": "Security team's baselines"}
```

A name is 1 to 63 lowercase letters, digits, `_`, `.` or `-`, starting with
a letter or digit. 201 with the namespace; 400 for a bad name; 409 if it
exists.

### `DELETE /api/v0/namespaces/{name}`

Needs `namespaces:admin`. 409 while any profile version is in it.

## Keys

### `GET /api/v0/whoami`

Any valid key. Its `ID`, `Name`, `Org`, `Permissions`, and `ExpiresAt`.

### `GET /api/v0/keys`

Lists the org's keys, revoked and expired ones included, never their
values. Needs `keys:admin`.

### `POST /api/v0/keys`

Creates a key in the caller's org. Needs `keys:admin`.

```json
{
  "name": "ci-security-publisher",
  "description": "GitHub Actions: publishes the security baselines",
  "preset": "publisher",
  "namespaces": ["security"],
  "expires_at": "2027-03-11T00:00:00Z"
}
```

Give a `preset` (with `namespaces` for `publisher`) or an explicit
`permissions` list, not both. `expires_at` is optional and must be in the
future. Every namespace named must exist.

201 with the key's record and, this once, its value in `Key`. The collector
keeps only a hash:

```json
{"ID": "…", "Name": "ci-security-publisher", "Org": "acme", "Permissions": [ … ],
 "ExpiresAt": "2027-03-11T00:00:00Z", "CreatedBy": "key admin-bootstrap", "Key": "cinc_…"}
```

400 for a bad name, preset, permission, namespace, or expiry; 409 if a key
has that name.

### `DELETE /api/v0/keys/{id}`

Revokes a key. Needs `keys:admin`. 404 if the org has no such key.

## Reports

| Route | Permission |
|---|---|
| `POST /data-collector/v0` | `reports:write`. chef-client `run_start`/`run_converge` messages and InSpec `automate` reporter reports. A run goes under the org it names (`organization_name`), or the key's own org if it names none |
| `GET /api/v0/nodes`, `/api/v0/nodes/{name}`, `/api/v0/nodes/{name}/runs`, `/api/v0/nodes/{name}/compliance` | `reports:read`. The run list leaves out each run's `Resources` and `RawMessage` (below) |
| `GET /api/v0/runs/{run_id}`, `/api/v0/compliance/reports/{report_id}` | `reports:read`. Another org's run or report is a 404 |
| `GET /api/v0/compliance/search?q=...` | `reports:read` |

Which org a report is filed under:

- A run naming another org than its key's is refused with 403 (`this key
  files runs only under org "a", not "b"`), unless the key holds
  `reports:write-any-org`.
- A run whose `run_id` another org already holds is refused with 409, and
  that org's run is left alone.
- A compliance report names no org, so it always goes under the key's org.
  So a cinc-server-ng serving several orgs files every org's compliance
  reports under its key's org.

Both refusals are logged at WARN with the key's name and the two orgs.

A compliance report's `Status` is one of:

| Status | When |
|---|---|
| `failed` | A control failed, or the scan couldn't run: chef-client marks its report failed (it then has no profiles), or InSpec marks a profile failed because it couldn't load it |
| `skipped` | No control passed, and a control or a profile was skipped, such as a profile for another platform |
| `passed` | Otherwise |

When the scan couldn't run, the reason is in the stored report's
`RawReport.status_message`, or a profile's `status_message`. Search covers
both.

### `GET /api/v0/nodes/{name}/runs`

The node's converge runs, newest `StartTime` first. `?limit=` sets how many:
50 by default, at most 200. Needs `reports:read`.

Each item has the run's summary: `RunID`, `Org`, `NodeName`, `Status`,
`StartTime`, `EndTime`, `TotalResourceCount`, `UpdatedResourceCount`,
`RunList`, `ResourcesKept`, `Error`. `Resources` and `RawMessage` are
always `null` here, since a real node's are 0.5 to 1 MB a run; get them
from the run itself.

### `GET /api/v0/runs/{run_id}`

One run, with `Resources` and `RawMessage`. `RawMessage` is the last
data-collector message received for the run (`run_converge`, or `run_start`
while it's running), or `null` when the org's retention settings dropped it
(`raw_messages`, below). Needs `reports:read`; another org's run is a 404.

`ResourcesKept` says what the stored `Resources` hold, here and in the
list:

| `ResourcesKept` | `Resources` holds |
|---|---|
| `all` | Every resource the run reported. Runs stored before 0.2.0, and a run that has only started (its `Resources` are still `null`), read `all` |
| `changed` | Only the resources whose `status` is `updated` or `failed`: the org kept only those (`resources`, below), at ingest or by trimming the run later |

`TotalResourceCount` and `UpdatedResourceCount` are always as the run sent
them, and `RawMessage`, when kept, still holds every resource.

## Retention

By default the collector keeps every run and report. Each org can limit
that. The settings apply to the calling key's org, and both routes need
`retention:admin`.

### `GET /api/v0/retention`

```json
{
  "org": "acme",
  "converge_runs":      {"keep_per_node": 0, "max_age_days": 0, "raw_messages": "all", "resources": "all"},
  "compliance_reports": {"keep_per_node": 0, "max_age_days": 0},
  "updated_at": null,
  "updated_by": "",
  "last_prune": null
}
```

An org that has saved nothing gets exactly this: keep everything.
`updated_at` (RFC 3339) and `updated_by` (the saving key's name) are set
once settings are saved. `last_prune` is the latest pass over the org, from
any replica or `cinc-collector retention prune`:

```json
{"at": "2026-12-16T20:11:08Z", "converge_runs_deleted": 12, "compliance_reports_deleted": 3,
 "raw_messages_cleared": 40, "resources_trimmed": 250, "error": ""}
```

`resources_trimmed` is how many runs had their `Resources` cut to the
changed ones (`resources`, below). `error` is the reason a pass stopped
early, or empty.

| Setting | Meaning | Range |
|---|---|---|
| `keep_per_node` | Keep at most this many of each node's newest rows: runs by `StartTime`, reports by `EndTime` (`StartTime` when a report has none). 0 is no limit | 0 to 10000 |
| `max_age_days` | Delete rows older than this many days, judged by the same times. 0 is no limit. With `keep_per_node` too, both apply | 0 to 3650 |
| `raw_messages` (runs only) | Which runs keep their `RawMessage`: `all`; `latest`, only each node's newest run; `none`, no run (ingest stops storing it for the org, and the pruner clears the ones already stored) | `all`, `latest`, `none` |
| `resources` (runs only) | Which of a run's `Resources` it keeps: `all`; `changed`, only those whose `status` is `updated` or `failed`, dropping `up-to-date`, `skipped` and `unprocessed` (ingest stores only those for the org, and the pruner trims the runs already stored). Each run's `ResourcesKept` says which it holds | `all`, `changed` |

A run's summary stays as long as the run does, and its `Resources`, all or
changed, too. For compliance, each node's current report is
`"compliance_reports": {"keep_per_node": 1, "max_age_days": 0}`.

`resources: changed` keeps the run's counts as sent, and leaves
`RawMessage` exactly as sent, every resource included. So it saves real
space only together with `raw_messages` `latest` or `none`; with `all`,
each run still stores every resource once, in its raw message. Trimming
can't be undone: switching back to `all` stores every resource of runs
ingested from then on, but restores nothing to runs already trimmed, which
keep `ResourcesKept: changed`.

### `PUT /api/v0/retention`

```json
{
  "converge_runs":      {"keep_per_node": 5, "max_age_days": 30, "raw_messages": "latest", "resources": "changed"},
  "compliance_reports": {"keep_per_node": 1, "max_age_days": 0}
}
```

Every field is required but `converge_runs.resources`: left out, or
`null`, the org's saved value stays as it is (`all` if it has saved none),
so a client written before the setting existed, such as cinc-dashboard
0.1.6, keeps working and can't reset it. 200 with the saved settings, in
`GET`'s shape. 400 for a value out of range, an unknown `raw_messages` or
`resources`, a missing or `null` required field, or an unknown field, with
a message naming it, such as `converge_runs.keep_per_node must be between
0 and 10000 (0 is no limit), not 20000` or `converge_runs.resources must
be "all" or "changed", not "some"`.

A save applies at once on the replica that took it. Other replicas'
ingest sees a new `raw_messages` or `resources` within 60 seconds, so a
few raw messages or full resource lists may still be stored after
switching to `none` or `changed`; the next pass clears or trims them.

Each replica prunes every org with saved settings once an hour (the first
pass about a minute after it starts; `-retention-interval`). Deletes and
clears go 1,000 rows a statement, trimming 25 runs a statement, since it
rewrites each run's resources. The `nodes` table is never pruned, so a
node whose runs are all gone still lists, with `LatestRunID` naming a run
that answers 404.

The CLI reads and changes the same settings, connecting to the database
directly; `set` changes only the flags given:

```sh
cinc-collector retention show  -org acme
cinc-collector retention set   -org acme -converge-keep 5 -converge-max-age-days 30 -raw-messages latest -compliance-keep 1
cinc-collector retention set   -org acme -converge-resources changed
cinc-collector retention prune -org acme   # one pass now; prints the counts
```

## CI example

A GitHub Actions job that publishes a profile when its version changes:

```yaml
- run: inspec archive profiles/cis-rhel9 --output cis-rhel9.tar.gz
- run: |
    status=$(curl -sS -o resp.json -w '%{http_code}' \
      -H "Authorization: Bearer ${{ secrets.CINC_COLLECTOR_KEY }}" \
      -H 'Content-Type: application/gzip' --data-binary @cis-rhel9.tar.gz \
      https://collector.example.com/api/v0/profiles/security)
    cat resp.json
    # 409 means this version is already published.
    [ "$status" = 201 ] || [ "$status" = 409 ]
```
