# P0 delivery status

This is an incomplete implementation. No P0 release, unified test deployment,
real environment acceptance or main merge has been performed. Production and
historical business records remain unchanged.

## Reviewable changes

| PR | Scope | State |
| --- | --- | --- |
| #617 | Finalizing cancellation, reparse preflight, policy model, source audit/design | Draft dependency |
| #618 | Transactional lifecycle journal, migration 3068 and migration governance fixes | Draft dependency |
| #619 | Retention/recovery adapter, migration 3069, read/task/resource/profile fences | Draft dependency |

Branches depend on one another. Green dependency checks do not establish full P0
acceptance and do not authorize a production release.

Re-fetched baselines remain suoak/main `a585286721cdc29b5a33369beb85165eb0e2271f`
and Tencent/main `d167127197930233527b55cdfe77db3544a826d8`.

Local lifecycle, SQLite transaction/migration, types, repository, router and file
adapter tests pass. Service/repository/router/types vet passes. The Windows
service test binary cannot link the existing DuckDB dependency with this MinGW
toolchain (`-lrstrtmgr` missing); Linux CI executes the real service regressions.
No checks were disabled to bypass that local limitation.

On commit `7d0868b93`, the dedicated PostgreSQL/Linux race job passed all steps,
including the cross-KB concurrent employee risk, recovery rollback guard and
resource/Worker isolation tests. Static-check findings were corrected on
`2ecd15c79`; full CI then found an unsupported ingest adapter panic. On
`699cce800`, suppression queries use the data source repository directly; its
local repository regression and service vet pass, and CI is rerunning.
Earlier runner package installation failed on a
Microsoft Ubuntu repository HTTP 403; later native dependency installation and
the dedicated test job succeeded without weakening signature checks.

The test host independently passed the retention PostgreSQL/SQLite/Linux race
suite on `699cce800`, using an internal Docker network and a new synthetic DB.
See [runner and evidence](TEST_HOST_RUNNER.md). This is a foundation integration
test, not unified application deployment or the requested real-client E2E.

## Test environment

[Read-only target receipt](evidence/test-target.json): shared PostgreSQL healthy;
about 63 GiB available, host preparation resource checks passed at observation.
Existing app/frontend pairs listen on host loopback 28480/28481 and 28593/28592.
They still run different, historical revisions and are not P0 acceptance targets.
Use the established pinned SSH/DPAPI operator connection. No old instances,
volumes or tasks were removed. Authorized old image/archive cleanup is recorded
separately in [CLEANUP.md](CLEANUP.md).

[Application-bound readiness](evidence/test-readiness.json) resolves the app's
actual DB_NAME and checks its DB_HOST against the PostgreSQL container aliases
on their shared network before querying. That database is Schema 3064/clean;
the PostgreSQL default database is a different historical database. The target
has 26 Feishu sources, two unexpired OAuth refresh credentials, and local storage
resources. It has no GitLab/Confluence sources configured. This verifies neither
live provider authorization nor the required provider acceptance cases.

## Work required before deployment and merge

1. Wire the lifecycle service with current permissions, real employee identity,
   complete attachments/images manifest and strict bound-storage hash checks.
   Serialize enrollment of unregistered historical paths against cleanup.
2. Route ordinary user deletes to trash; provide recycle list/restore APIs and
   UI. Restore must validate current ACL/source, conflicts, models/indexes and
   persisted recovery work before publication. Do not decode trusted recovery
   facts from HTTP.
3. Protect high-risk KB/space/clear entry points and every formal-asset cleanup
   bypass. Temporary cleanup needs persisted origin proof. Neither a request
   cause nor an `is_temporary` boolean is sufficient authorization.
4. Complete source-specific stable identities and revocation handling,
   multi-document task versions, external index publication, raw/aliased reads,
   real Go MCP/8443 coverage and targeted multi-source Wiki regeneration.
   Audit other caches/derived text, shared-resource origin permissions and
   historical provider-signed download URLs.
5. Deploy one reviewed revision for all test components in an isolated owned
   target, with retained queues and old Worker isolation. Run the entire
   requested file/provider/permission/client/restart/migration/rollback E2E
   matrix and record hashes, screenshots and CI results.
6. Merge the independent PRs only after complete review and acceptance. A
   production release still needs its own authorization and old-worker/task
   audit. Never use historical task deletion as the migration strategy.

The detailed contract and remaining implementation limits are in
[RETENTION.md](RETENTION.md); baseline call chains and upstream reuse findings
are in [AUDIT.md](AUDIT.md), and product/release design is in [DESIGN.md](DESIGN.md).
