# Reduced contributors and held index follow-up

Base: preserved 6ce24e3c0 in the existing child; no root integration merge, branch, worktree, worker, schema, configuration or host operation.
Actual model: UNKNOWN.

Implemented behavior:

- A fresh derived replacement can consume/seal B alone when original contributor A is globally withdrawn. Omission requires metadata-only persisted lifecycle/deletion or explicit connector/resource revocation, independent of caller/key/private eligibility. Missing active/scoped/temporary authority keeps the composite inaccessible; it cannot authorize global contributor removal. The old active-contributor-dropping rejection remains.
- Original holds, source identities and previous revisions remain audit lineage. The previous row's SourceRefs are never changed to authorize its old body; only the independently generated replacement gets its actual current input closure.
- Publication rechecks current source/epoch/lifecycle/page state and every omitted original contributor's global withdrawal under current authority locks. A concurrent restoration/revocation reversal rejects the replacement.
- Trash creates exact repair receipts and supplemental work in the existing ingest lane; generated indexes use the existing finalize change lane. Reconciled/repaired receipts can still wake an already-existing ingest operation if its trigger was lost; successful unchanged-proof release retires its exact obsolete receipt.
- Restore searches resolved original holds as well. After a successful B-only repair, restoring A queues a fresh reconstruction against the CURRENT B page identity while leaving B readable and the original resolved hold untouched. A source's later current publication can also discover and rejoin its omitted original lineage. Fresh A+B body and provenance replace B atomically; original A+B prose is never reopened.
- Generated held indexes use current verified readable summary pages, bounded to the existing 200-page introduction cap in SQL. The model receives those current titles/summaries, never retained index prose, held page titles/bodies, or queued historical descriptions. The output's source closure is derived from verified input page seals. Fresh index publication retires its old presentation snapshot and settles relevant holds in the replacement transaction.
- Lifecycle-affected KBs use the existing per-document proof engine regardless of the optional personal-MCP feature flag. No configuration is changed. The same proof-backed queue sanitation and finalize input rules apply; unrelated normal work can proceed when an individual composite cannot be repaired.
- Human/agent/revert/unknown held pages are excluded from automatic rewriting. An individually protected index does not block unrelated finalize completion, and its old introduction is never model input.

Regressions added/extended:

- TestAssetWikiReducedContributorsAndRestoredSource: A trash -> B-only publication/seal -> original hold/version and old revision retained -> restore A -> B remains readable -> fresh A+B reconstruction/version 3.
- TestAssetWikiUnchangedReleaseRetiresRepairReceipt: pre-existing repair receipt becomes reconciled with unchanged-source release.
- TestWikiAssetRepairReducedSourceModelInputs: trashed and explicitly revoked sources, provider failure/retry with a fresh worker proof, concurrent revocation reversal, and source-publication rejoin; only current B enters the reduced model input/seal.
- TestWikiAssetRepairNonglobalProofGapRetainsComposite: disabled/unparsed active contributors cannot be omitted; unrelated B publication succeeds while the composite stays held.
- TestWikiAssetRepairHeldIndexRealFinalizeAndRetry: real processWikiFinalize execution and durable lane drain, failed provider delivery/retry, unsigned but known generated index, optional personal-MCP disabled, and human/unknown indexes protected with zero model calls.
- Existing complete-contributor and active-dropping rejection cases remain in TestAssetWikiTargetedRepair; its A-absent expectation now recognizes the new B-only repair target.

Validation:

- PASS: gofumpt and git diff --check.
- PASS: no-link go vet ./internal/application/repository ./internal/application/service during implementation; final rerun recorded in worker completion.
- No Windows runtime linking attempted in this follow-up. No native SQLite/PG/race/application PASS is claimed. Root owns those executions and the supplied live KB/upload acceptance.

Root runtime targets:

```text
go test ./internal/application/repository -run '^TestAssetWiki' -count=1
go test ./internal/application/service -run '^TestWikiAssetRepair|^TestWikiPublishedSourceRefresh|^TestWikiDerivedRefresh|^TestMVPWikiIndex' -count=1
```

The service tests use the existing migrated Wiki fixture; WIKI_SELECTION_NATIVE_TEST selects its existing isolated PostgreSQL variant.

Exact remaining unsupported manual case and safe backend resolution:

- A retained user/agent/revert/unknown page cannot currently receive a fresh edit through handler/wiki_page.go UpdatePage: it first calls GetPageBySlug to merge partial fields, and the retained body correctly returns not found. Its individual hold remains; it does not become a global upload/finalize blocker.
- A safe extension belongs in that existing update backend: an explicit COMPLETE fresh-body replacement with expected page version, live KB write authorization and current per-source read rights, with no historical-body response or partial-field merge. Under the same parent/page/source locks, retain the protected old revision, independently validate the new source closure, apply strict table review, and commit the fresh human/source proof and applicable hold/receipt settlement together.
- This manual replacement route is NOT implemented here. The existing pure manual seal forbids SourceRefs and generated-origin relabeling; reusing it for source-attested legacy human pages would silently weaken provenance. A source-aware fresh human lineage or a separately authorized full replacement transaction is needed. Unknown/human text is never recertified or fed to a model in this implementation.

Root still needs actual actor/private scoped denial, connector concurrency/lock ordering, durable claim/restart, race, REST/client, and supplied live KB normal-upload completion validation. No independent review or full P0 approval is claimed.
