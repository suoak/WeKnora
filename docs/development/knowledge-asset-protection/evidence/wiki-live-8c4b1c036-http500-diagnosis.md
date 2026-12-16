# Real REST lifecycle acceptance: FAIL at held composite read

Model: UNKNOWN. Deployed application:8c4b1c036212582e6075f1f2f88b0f1474ecdb75 / Schema3072, verified through shared asset_runtime before every write. Source child was read-only; no fixes, commits, builds, flags, source/config/model/provider/OAuth changes, queue/hold mutations, restores or cleanup were performed. Existing acceptance credentials were read into memory using the shared DPAPI helper; shared DPAPI state was NEVER written and no plaintext token/password was persisted.

Own isolated fixtures:
- KB e6b48f74-d3a9-4600-82de-0326f4f7c070 (tenant10031), created normally with Wiki enabled at21:54:30 UTC.
- Markdown A1c01eaae-1f83-499c-80c1-04ba8de2f74b; original825 bytes; server file hash df8b5fdadb006fa8c3ac3ab5afc5167d; downloaded SHA256837beebc82cd7a7ab0259518c3c34b1b41f407d7d8ecff9f0f651aeec7c414e5.
- Markdown Beff68045-e7ce-45da-ab4a-8c5425bae5e0; original812 bytes; server file hash2b54ad5bca24ca36dbeba9180043e96e; downloaded SHA2563311be9168c598e37597a110d57cd91a167fef4d8a4d7c4eefcaffa622b3982b.
- Both completed normal parsing/Wiki enrichment within125.33 seconds (bounded25-second sleeps); summary completed, pending0. Baseline original file bytes were verified through ordinary downloads.

A genuine generated composite was obtained through ListPages and guarded GetPage before any trash:
- Page dde8b73b-2063-4ef4-8ba6-e7a951cee10d, entity, published, version1, last_edit_source=pipeline.
- Slug entity/ji-di-lu-wei-xin-biao-026b76c345c7.
- Actual current source_refs and matching server provenance source_versions both contained A+B; no fixture publication or server proof was forged.
- Guarded REST body SHA2568f3ce994bd5c66c09af19fe35df524fb9eb18fb653c369f2b4d22369ac1c383b.

Ordinary one-item A trash succeeded at21:56:38 UTC using operation97bc16ded4e146829dd8797f3432926b. Returned record48662e80-f5b4-5faf-9941-66a3be12bbbd, state trashed, version1. The knowledge-ID, original download, chunk-list and direct-chunk-ID reads all satisfied their expected403/404/410 denial allowlist before the composite request. Their individual exact HTTP codes were not retained by the interrupted runner, so this report does not invent those codes; control flow proves all four checks completed before the recorded failed route.

Concrete FAIL / immutable stop:
GET /api/v1/knowledgebase/e6b48f74-d3a9-4600-82de-0326f4f7c070/wiki/pages/entity/ji-di-lu-wei-xin-biao-026b76c345c7 returned HTTP500 at client21:56:38.025275 UTC immediately after trash. Safe route hash676fec6136c2573231731b08718dc84cc3ec99e3afc7f7446b40b3f1d6a17a4f matches that exact GetPage route. The original FAIL JSON was preserved, never overwritten. No retries or further business mutations followed. The failed response body was not persisted or output, and no stale-body exposure is claimed or accepted.

Read-only diagnosis authorized by coordinator after the failure:
The exact own-KB application log at21:56:38.494626384Z contains the known hold-reconciliation and asset-not-active messages, together with500 (line hash ed10508988f661c7f04373c267fe20d494e681c89e7944ccce09dab32457045c). This confirms the wrapped types.ErrAssetNotVisible hold sentinel, rather than an inferred SQL/provider exception. Logs were restricted to21:56:34-43 UTC and reduced to own identifiers, timestamps, static known error classes and line hashes; no raw log/body text is in the report. The earlier tail500 diagnostic returned no old-window rows because recent container output exhausted the tail; the fixed9-second time window without that tail recovered the actual error classification.

Publication is distinct from this HTTP mapping failure. Current own-KB metadata at22:01:41 UTC shows automatic targeted repair already published the SAME composite ID at version2 at21:57:20.236569 UTC, with ONLY B in source_versions. Its original A hold resolved21:57:20.242061 UTC and its exact repair receipt is op=repaired. Three independent A-only pages still have unresolved holds, while the three composite holds settled. Thus the500 does not demonstrate a failed repair publisher. This metadata-only observation is NOT a replacement for a new guarded REST visibility check or a claim that model prompts were inspected.

Exact8c source callchain (git show, no child edits):
1. internal/router/feishu_legacy_response.go48/50 mounts the normal LocalSourceContentRead + shared read ledger on HTTP requests.
2. internal/application/repository/wiki_published_snapshot.go68/74 selects the PostgreSQL browser snapshot through a parameterized subquery Table(...,tenant) for this unverified browser context.
3. internal/types/asset_query_scope.go28/35 resourceQueryIdentity explicitly declines a TableExpr with Vars, so the ordinary SQL projection callbacks cannot identify that subquery as a protected Wiki table. This invalidates the snapshot function's comment that a canonical alias alone preserves all SQL guards.
4. The held row reaches WikiPage.AfterFind at internal/types/wiki_page.go317; CheckAssetWikiPageRead at internal/types/asset_lifecycle_read.go299/312 correctly rejects its unresolved hold with an error wrapping ErrAssetNotVisible. Body exposure is blocked.
5. internal/application/repository/wiki_page.go405 GetBySlug maps only gorm.ErrRecordNotFound; the wrapped hold sentinel propagates.
6. internal/handler/wiki_page.go467/488 GetPage maps only ErrWikiPageNotFound to404, then calls writeWikiReadError with fallback500. internal/handler/wiki_browser_read_retry.go61/74 maps snapshot-changed409 and typed AppError only, then serializes the fallback500.

Minimal correction proposal, NOT implemented:
- Explicit errors.Is classification of known lifecycle/source/private denials into opaque404/403 for held/inaccessible page reads. Do not map arbitrary errors, SQL/dependency faults or cancellation/deadline errors to hidden/empty success, and do not weaken source/hold authority.
- Also review the trusted PostgreSQL snapshot projection's SQL visibility boundary before calling the mapper fix complete. List uses the same projection (wiki_page.go423), so an unresolved A-only row may poison an otherwise healthy B list in AfterFind; returning one opaque error for that whole list would not establish healthy-sibling availability. Preserve current per-contributor and private/source predicates on the actual projected page plus existing AfterFind/final-output checks, without broadly trusting arbitrary SQL aliases.
- Meaningful regression: real PG with actual mounted HTTP LocalSourceContentRead owner context, A+B generated page plus A-only page and healthy B summary; trash only A, require held GetPage404/403 and no old/private body, healthy B Get/list/count stay readable, then fresh targeted B publication is visible. Include wrapped known sentinel mapping, dependency/SQL failure and cancellation propagation so the correction cannot hide real failures. Existing SQLite/worker/verified-browser tests skip this PG snapshot branch and are insufficient by themselves.

No ownership extension or code change has occurred; coordinator must assign exact files before implementation. C upload/progress, restore/rejoin, revision/hold retention acceptance after restore, direct model-prompt inspection and optional manual-page retention remain NOT_RUN. A remains retained under its returned own recycle record; do not treat the FAIL as overall P0 acceptance or silently resume business actions.

Immutable evidence:
E:\AIData\Codex\tmp\wiki-live-afb03d6d4f6c-026b76c345c7444db7c1faf1115f76e0\report-39d22c5824ac487d8545ffca2b796a3e.json
E:\AIData\Codex\tmp\wiki-http500-afb03d6d4f6c-20261215T220141Z-cc8650ab.json

All other root/browser fixtures and historical assets were untouched. Worktree remains clean.
