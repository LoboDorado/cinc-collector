# Security policy

## Reporting a vulnerability

Please report a vulnerability privately, through GitHub's private
vulnerability reporting: open the repository's **Security** tab and choose
**Report a vulnerability**, or go straight to
<https://github.com/LoboDorado/cinc-collector/security/advisories/new>.
Please don't open a public issue or pull request for it.

A useful report says:

- which version or commit is affected;
- how to reproduce the problem, such as a request, a report payload, or a
  profile tarball;
- what an attacker gains, such as reading or writing another org's data,
  using a key past its permissions, or reaching files outside a profile
  archive.

The report stays private between you and the maintainers until a fix is
released, and the advisory credits you unless you ask otherwise.

## Supported versions

Security fixes go into the newest release only. Upgrade to it to get them.

## Scope

In scope: the collector itself, meaning its HTTP API, report ingest, API
keys and permissions, the profile library, retention, and its CLI, as well
as its container image and Helm chart.

Out of scope: vulnerabilities in SereneDB or in an S3 service themselves.
Report those to their own projects.
