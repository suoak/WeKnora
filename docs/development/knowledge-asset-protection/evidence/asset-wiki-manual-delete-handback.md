# Manual Wiki destructive-entry audit

Follow-up to f950e6331 under the same task/child; actual model UNKNOWN.

Found: service DeletePage removed backlinks, soft-deleted the page, hard-deleted all revisions, and removed its synced chunk. No asset hold was necessary for human organizational text to be lost. Ordinary pruning's hard cap and page/KB history cleanup could also destroy authored or unknown revisions.

Existing recovery is insufficient: RevertPageToVersion first requires a live GetBySlug result, and singlePageRefreshIdentity requires deleted_at IS NULL and an unchanged generated single-source publication. Neither safely restores a soft-deleted manual page under current rights. No new restore capability or historical read bypass was added.

Closed entry:

- DeletePage now obtains the persisted page lock and checks exact version/body CAS plus current/history authorship before backlink, page, history, or chunk mutation.
- Human, agent, reverted, unknown, or pipeline pages with authored/unknown history return ErrWikiAuthoredContentRetained; the existing HTTP delete route maps it to 409 with code wiki_authored_content_retained.
- Supplied edit-source/context labels cannot grant internal cleanup authority. Only an explicitly generated persisted current page with generated-only history follows existing cleanup. Backlink/page/history changes share the guard transaction, and chunk removal occurs after commit.
- Both revision caps and generic page/KB revision cleanup now remove only explicitly generated snapshots without a human editor ID. Authored/unknown full bodies remain retained. Ordinary file trash is unchanged.

Regression: TestAssetWikiManualDeleteRetainsBodiesRevisionsAndBacklinks uses the existing real repository revision-service fixture, checks user/agent/revert/unknown/current-pipeline-with-human-history cases, refuses a supplied pipeline label, preserves current and original revision bodies/backlinks, proves zero chunk deletion, and exercises both caps and page/KB cleanup. Existing generated deletion regression remains; previous pruning/cleanup assertions were updated to require authored history retention.

Validation: no-link go vet ./internal/application/repository ./internal/application/service ./internal/handler passed; gofumpt and git diff --check passed. No Windows runtime links or native/runtime PASS are claimed.

Root runtime targets:

```text
go test ./internal/application/service -run '^TestAssetWikiManualDelete|^TestDeletePageDropsRevisionHistory|^TestUpdateWikiPage|^TestWikiPage' -count=1
go test ./internal/application/repository -run '^TestPruneRevisions|^TestDeleteRevisionsByPage|^TestDeleteByKnowledgeBaseID' -count=1
```

Remaining API/UI scope: there is no manual-page trash/restore UI or full fresh replacement route for an already held manual page. Ordinary unsafe manual deletion is rejected rather than simulated as recoverable. The prior report specifies the required full-body CAS replacement and source-aware human proof; this follow-up does not implement it. Bulk page/KB teardown can still soft-delete current rows through its separate internal repository path, while authored history is now retained; recovering such already soft-deleted manual content remains unsupported by ordinary APIs and needs root's broader entry audit. No new ACL, approval, workflow, schema, host operation or production mutation was introduced.
