# Read-Only Review: `7b7be78f0..08f66ffb3` (Merged Root `0b96ca58aadc5dc21b39493fc46accdcd8779c21`)

- **Scope Reviewed**: Commits `fcd45d0b6` and `08f66ffb3` (`7b7be78f0..08f66ffb3`, 8-file delta), integrated at `0b96ca58aadc5dc21b39493fc46accdcd8779c21`.
- **Execution / Runtime Status**:
  - **Personal execution**: `runtime NOT_RUN` (read-only code inspection only; no edits, builds, host mutations, or tests run).
  - **Author-reported runtime**: `internal/application/repository` `-run TestAssetWiki` reported as `33 PASS / 2 PG skips` on Windows Go 1.26.11 `-lssp` (`E:/AIData/Codex/tmp/wiki-d54ae7c86a45-repository.jsonl`; not independently executed).
  - **Unverified runtime**: `internal/application/service` (including updated `TestWikiAssetRepairReducedSourceModelInputs`), PostgreSQL integration tests, and `-race` CI remain **`NOT_RUN`**.
  - **Approval posture**: No full P0 approval from static review + partial SQLite run.
- **Model Metadata**: `Gemini 4 Hydrogen (High)`.

---

## 1. Verdict Summary

The two production fixes (`fcd45d0b6` and `08f66ffb3`) cleanly resolve the identified **browser-verified read** and **post-deleted-hold default-off producer** gaps without introducing any raw-SQL bypass, cross-tenant leakage, API-key escalation, or stale-input reuse:

1. **Candidate isolation (`wiki_browser_verified_read.go:46-61`)**: Replaced the GORM `Table("wiki_pages AS browser_validation_inputs")` query (which triggered KB-wide `legacyReadGuardPlugin` / `assetLifecyclePlugin` filtering *before* per-page proof) with an explicit `tx.Raw(...)` candidate scan scoped strictly by `p.tenant_id=? AND p.knowledge_base_id=? AND p.deleted_at IS NULL` plus explicit unresolved `knowledge_asset_wiki_holds` exclusion when `AssetLifecycleGuardsEnabled(tx)`, followed immediately by per-page `verifyWikiProof(tx, page, proof, false, nil)`. Subsequent caller reads (`GetBySlug`, `ListAll`) remain full guarded GORM reads (`wikiBrowserPageDB` + `legacyReadGuardPlugin` + `assetLifecyclePlugin` + `WikiPage.AfterFind`).
2. **Scoped masking in `CheckLegacyReadScope` (`feishu_legacy_read_scope.go:201-215`)**: When `WikiVerifiedReadActive(db.Statement.Context)` is true during the `documents` loop, masking *only* `wikiVerifiedReadKey{}` to `wikiVerifiedRead{}` on `checkCtx` preserves `Caller`, `Principal`, `TenantAPIKeyScope`, `legacyReadScope` (observed asset ledger), `ExecutionTenant`, cancellation, and deadline. This stops `guard(db, knowledge, kb, nil)` from erroneously rejecting `browser-current-b`'s internal contributor recheck while retaining all private/source/lifecycle authority—and the unmasked original `wikiVerifiedReadKey{}` page/provenance guard still runs at `CheckLegacyReadScope` line 275-280 (`WorkspaceWebReadTenant != 0` -> `CheckLegacySourceRead(db, "", kb)`). Meanwhile, external `db.WithContext(browser)` raw reads of B's `Knowledge`, `Chunk`, or `StoredResource` continue to fail closed (`knowledge != ""`).
3. **Post-deleted-hold producer gate (`asset_wiki_repair.go:658-683`, `wiki_mcp_generation_context.go:22-29, 70`, `wiki_document_selection.go:150-152`)**: `WikiAssetGenerationProofRequired` extends `WikiAssetRetentionActive` by also checking persisted KB-bound `data_sources.legacy_access_state IN ('hold','revoked')` and `feishu_legacy_resources.state IN ('hold','revoked')` (both tenant-joined to `knowledge_bases`). Using it symmetrically in `personalWikiProofContext` and `workerWikiProofRequired` keeps default-off `worker` leases (`withGenerationLease`), `maxInflight=1`, `scheduleFollowUp`, and generation proofs (`BeginWikiDocumentRefreshGeneration`) active even after all held pages are soft-deleted, while `if page.DeletedAt.Valid { continue }` prevents deleted page identities from re-entering repair or generation state. No serving grant or new table/policy is introduced.

---

## 2. Detailed Verification Against Named Boundaries

| Boundary | Code Path Verified | Result |
| :--- | :--- | :--- |
| **Raw uncontextualized DB read retains KB restriction** | `asset_wiki_repair_test.go:318-319`, `asset_wiki_browser_repair_test.go:119-120` -> `feishu_legacy_read.go:77-83, 110-118` | Bare `db.First(&page, "id=?", ...)` still returns `gorm.ErrRecordNotFound` when `asset-revoked-source` is `'revoked'`. |
| **External `browser` ctx cannot raw-read B knowledge / chunk / resource** | `asset_wiki_browser_repair_test.go:138-153` -> `feishu_legacy_read.go:183` -> `wiki_browser_verified_read.go:85` (`knowledge != ""`) | `guard` rejects `knowledge != ""` with `ErrLegacySourceRestricted`; `ResourceRepository.CheckAssetResourceRead` is likewise asserted to fail on `browser`. |
| **Current B revoked between `BeginVerifiedWikiBrowserRead` and output** | `asset_wiki_browser_repair_test.go:197-207` -> `wiki_browser_verified_read.go:96` + `feishu_legacy_read_scope.go:180` -> `asset_lifecycle_read.go:181-198` | `GetBySlug` fails (`wikiDependenciesSelected` rejects `'revoked'` `'browser-b-source'`); `CheckLegacyReadScope` fails in `CheckAssetObservedVersions` with `ErrAssetTaskSuperseded`. |
| **Private KB owner change (`feishu_private_kbs`)** | `asset_wiki_browser_repair_test.go:208-217` -> `wiki_browser_verified_read.go:92` + `feishu_legacy_read_scope.go:201-215, 247` | Both `CheckLegacyReadScope` and `GetBySlug` return `types.ErrPrivateKnowledgeBase` (original `Principal`/`Caller` intact in `checkCtx`). |
| **API Key (`TenantAPIKeyScope`) & Cross-Tenant (`TenantID=99`)** | `asset_wiki_browser_repair_test.go:160-161, 178-196` -> `workspace_source_read.go:8-18` -> `wiki_browser_verified_read.go:24-27, 85-87` + `feishu_legacy_read_scope.go:209, 275-290` | `BeginVerifiedWikiBrowserRead(Key)` fails; mutating `browser` to Tenant 99 or adding `TenantAPIKeyScope` causes `WorkspaceWebReadTenant == 0 != 1`, so both `GetBySlug` and `CheckLegacyReadScope` return `ErrLegacySourceRestricted`. |
| **Cancellation / Deadline / Dependency Error** | `asset_wiki_browser_repair_test.go:218-244` -> `feishu_legacy_read_scope.go:209` | Cancelled/expired `db.Statement.Context` propagates verbatim into `checkCtx` and `guard`, returning `context.Canceled` / `context.DeadlineExceeded`; row-callback errors fail closed (`want`) in both `GetBySlug` and `CheckLegacyReadScope`. |
| **Ordinary C after live resolved hold OR all held pages deleted** | `asset_wiki_generation_proof_test.go:14-88` -> `asset_wiki_repair.go:658-683`, `wiki_document_selection.go:150-152` | `WikiAssetRetentionActive` is `!deleted`, `WikiAssetGenerationProofRequired` is `true` for both, `WikiDocumentSelectionForKB` stays `false`, `BeginWikiDocumentRefreshGeneration` admits `normal-upload-c` while excluding revoked `A` (`source.ID` unreadable in `work`), deleted historical pages stay closed, and HTTP `WithLocalSourceContentRead` serves `normal-c-summary` while still denying `A`. |

---

## 3. Closure of Original Named Availability Gaps & Residual Observations

### Closed Gaps
1. **Verified browser read (`BeginVerifiedWikiBrowserRead` when `KNOWHUB_WIKI_DOCUMENT_SELECTION=true`) in KBs containing a revoked source**: **Closed** (`wiki_browser_verified_read.go:52-61` + `feishu_legacy_read_scope.go:203-210`). Reconciled B-only pages and unheld B sibling pages are now readable and pass `CheckLegacyReadScope`, while revoked-A pages and raw document/chunk/resource reads remain denied.
2. **Mounted HTTP `NewRouter` serving (`WithLocalSourceContentRead` via `legacyReadScopeMiddleware`)**: **Closed / Verified** (`asset_wiki_generation_proof_test.go:71-85`). Both reconciled B and new ordinary C pages are served via `repo.GetBySlug(web, ...)` while `source.ID` remains denied.
3. **Default-off producer ingest/generation after all held pages are deleted (`PersonalMCP=false`, `WikiDocumentSelection=false`)**: **Closed** (`asset_wiki_repair.go:661-683`, `wiki_mcp_generation_context.go:22-29, 70`, `wiki_document_selection.go:150-152`).

### Residual / Minor Observations (Bounded)
1. **Minor finalize preflight inconsistency (`internal/application/service/wiki_ingest_batch.go:1627`) — Non-blocking unless `synthesisModelID == ""` and `changeDesc == ""`**:
   - `wiki_ingest_batch.go:1627` still calls `apprepo.WikiAssetRetentionActive(ctx, pages.repo, payload.KnowledgeBaseID)` rather than `apprepo.WikiAssetGenerationProofRequired`.
   - When all held pages in a KB are deleted (`WikiAssetRetentionActive == false`, `WikiAssetGenerationProofRequired == true`) under default-off `PersonalMCP=false`:
     - `line 1667` (`personalWikiFinalizeProofContext` -> `personalWikiProofContext`) **does** still use `WikiAssetGenerationProofRequired`, so actual finalization obtains `BeginWikiDocumentRefreshGeneration` safely.
     - However, before line 1667, `proofRequired` (`line 1632`) evaluates to `false`, so `line 1638` runs `s.hasFirstAddPages(ctx, payload.KnowledgeBaseID, affectedSlugs)` ([wiki_first_add.go](file:///E:/AIData/orca/WeKnora/企业知识资产删除保护/internal/application/service/wiki_first_add.go#L155)) using unproved `ctx` (which sees `ErrWikiPageNotFound` under `legacyReadGuardPlugin`) and `line 1655` skips enforcing `proofRequired` when checking missing `synthesisModelID`. Updating `wiki_ingest_batch.go:1627` to `WikiAssetGenerationProofRequired` keeps `proofRequired` symmetric with `workerWikiProofRequired`.
2. **Service / PG / `-race` CI remains `NOT_RUN`**:
   - `TestWikiAssetRepairReducedSourceModelInputs` in `internal/application/service/asset_wiki_repair_test.go:318-338` and full PostgreSQL / `-race` suite have not yet been executed in CI for `08f66ffb3` / `0b96ca58a`.
3. **`KNOWHUB_WIKI_DOCUMENT_SELECTION` default-off contract**:
   - Note explicitly (consistent with design): `BeginVerifiedWikiBrowserRead` (`wiki_browser_verified_read.go:21`) still requires `WikiDocumentSelectionForKB(kb) == true` (as exercised in `asset_wiki_repair_test.go:323-324` and `asset_wiki_browser_repair_test.go:121-122`), while HTTP `NewRouter` requests run with `LocalSourceContentRead(ctx) == true` (`router.go:112` + `feishu_legacy_response.go:50`), making `readSelected` in `handler/wiki_page.go:68` depend on `LocalSourceContentRead` being absent. Neither is broken by `08f66ffb3`, as HTTP serving relies on `LocalSourceContentRead` + `assetLifecyclePlugin` + `AssetSourceReadPredicate` while opt-in KBs use `BeginVerifiedWikiBrowserRead`.
