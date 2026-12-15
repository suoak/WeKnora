# Targeted held Wiki page repair

Base: clean fast-forward from 2dfd17fb4 to 50110af46, preserving b21a8d145.
Actual model: UNKNOWN.

Implemented:

- Existing source-driven derived reducer captures held, sealed page identities without admitting their old bodies as generation inputs. Both ordinary preserving generation and document selection use the same helper.
- Restoring an asset with changed contributor proof records an exact page/version/etag repair in existing task_pending_ops and supplements the existing ingest lane without replacing original business work or taking a parse slot. Restore and housekeeping dispatch existing ingest triggers.
- A healthy upload can also schedule a ready held page whose restore occurred before complete proof was available.
- Replacement locks the KB, connector authority rows, source epochs, and retained page; rechecks complete source proof, all contributor lifecycle versions, exact hold snapshot, and retained page CAS; preserves contributor refs; runs existing strict table review and revision retention.
- Fresh replacement publication, provenance sealing, relevant hold settlement, repair receipt, and obsolete browser snapshot retirement commit or roll back together. Held replacements bypass the ordinary retained browser snapshot, which would otherwise expose stale prose after hold release. No guard, source binding, schema, workflow engine, model/provider setting, or historical business data was changed operationally.

Validation:

- PASS: gofumpt listing empty and git diff --check.
- PASS: process-local GOSUMDB=sum.golang.org go vet ./internal/application/repository ./internal/application/service (includes focused test compilation).
- RUNTIME NOT RUN successfully: one focused repository go test invocation stayed in the Windows linker without output; its own link/go processes were stopped. No Windows service/router linking was attempted. No SQLite, PostgreSQL, race, application, or live-case runtime PASS is claimed.

Executable regressions added:

- TestAssetWikiTargetedRepair: real migrated SQLite fixture; A trash hides shared page while B sibling remains readable; B normal publication succeeds while A is absent; B changed then A restored cannot reveal old shared body; fresh replacement; source change/disable, re-trash, write failure, provenance failure, contributor dropping, and external context retain the hold; write/seal rollback followed by retry; settled-page restart.
- TestWikiAssetRepairUsesCurrentSourcesAndAtomicPublication: existing Wiki service fixture (SQLite or its WIKI_SELECTION_NATIVE_TEST PostgreSQL variant); real derived model call sees current B and excludes old page body; current replacement publishes with matching settlement; provider failure and contributor disable retain hold.
- Existing unchanged-source regression remains TestAssetWikiRestoreRequiresCompleteCurrentProvenance.

Coordinator runtime commands:

```text
go test ./internal/application/repository -run '^TestAssetWiki' -count=1
go test ./internal/application/service -run '^TestWikiAssetRepair|^TestWikiPublishedSourceRefresh|^TestWikiDerivedRefresh' -count=1
```

Remaining gaps (no full P0 approval):

- Automatic repair requires an intact existing nonmanual seal and complete current authorization for every original contributor. Unsigned/manual/index held pages remain hidden and have no automatic repair target here. In particular, a held index may still block the normal index/finalize path even after contributor-page repair; this implementation does not establish end-to-end normal-upload completion for that case.
- Pages with an invalid contributor remain held; this does not remove original contributors or regenerate a reduced-source page while that contributor is trashed/revoked.
- Native PostgreSQL lock ordering/concurrency, real connector revocation races, durable claim/restart exhaustion, governance-admin private-body isolation, and application acceptance of the supplied live case require coordinator validation. Model tests use a contributor disable as their revocation surrogate.
- An already queued repair receipt can remain pending if unchanged-proof reconciliation releases the hold instead of regeneration; dispatch requires live ingest work, but receipt retirement for that path is not added.

No host services, historical queues, settings, credentials, old workers, production data, or deployment were operated on.
