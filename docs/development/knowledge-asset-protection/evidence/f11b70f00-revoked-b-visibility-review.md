# Read-Only Diagnosis: `TestWikiAssetRepairReducedSourceModelInputs` (`/revoked`, `/revocation_rejoin`) & Revoked-A / Valid-B Wiki Visibility

- **Repository Root / Commit Scope**: `E:\AIData\orca\WeKnora\企业知识资产删除保护` (read-only analysis based on `f11b70f00` / current workspace `0e772fad8`; production source unchanged from `f11b70f00`).
- **CI Failure Target**: `CI 49624937420 / job 152830022100` — `TestWikiAssetRepairReducedSourceModelInputs/revoked` and `/revocation_rejoin` failing with `record not found` at `internal/application/service/asset_wiki_repair_test.go:317` (`db.First(&page, "id=?", old.ID)`).
- **Runtime Verification Status**: `runtime NOT_RUN` (read-only code & SQL/guard trace; no edits, builds, or tests executed).
- **Model Metadata**: `Gemini 4 Hydrogen (High)`.

---

## 1. Executive Conclusion

1. **Why line 317 failed (`asset_wiki_repair_test.go:317`)**:
   It is **an uncontextualized raw `*gorm.DB` read** (`db.First` with `context.Background()`) running under `EnableLegacyReadGuards(f.DB)` + `EnableAssetLifecycleGuards(db)` while `KNOWHUB_WIKI_DOCUMENT_SELECTION="false"`. Because raw `context.Background()` carries neither `LocalSourceContentRead`, nor `WorkspaceWebReadTenant`, nor a `wikiVerifiedReadKey{}` guard (`BeginVerifiedWikiBrowserRead`), **both `legacyReadGuardPlugin` (`internal/types/feishu_legacy_read.go:77-83, 110-118`) and `assetLifecyclePlugin` / `CheckAssetWikiPageRead` via `assetSourceProjectionRequired` (`feishu_legacy_read.go:95-108`, `asset_lifecycle_read.go:278-282, 348-351`) inject the KB-wide `legacySourceKBReadExpression`**. Because `'asset-revoked-source'` in `data_sources` still has `legacy_access_state='revoked'` for `knowledge_base_id='public-two'`, SQL `SELECT` filters out every `wiki_pages` row in `'public-two'`—including the newly refreshed B-only `old.ID`—yielding `gorm.ErrRecordNotFound`.

2. **Real Production Index / Search / Read Availability Assessment (when A is explicitly `revoked` in `data_sources` and B is valid)**:
   - **Mounted HTTP routes (`NewRouter`)**: **No whole-KB blackout for B-only pages.** `NewRouter` (`internal/router/router.go:112`) installs `legacyReadScopeMiddleware` (`internal/router/feishu_legacy_response.go:48-61`), setting `LocalSourceContentRead(ctx) == true`. That bypasses KB-wide `legacySourceKBReadExpression` (`feishu_legacy_read.go:77, 103, 189`) while retaining per-page holds and per-document explicit source revocation via `assetLifecyclePlugin` (`assetWikiVisibleSQL` + `AssetSourceReadPredicate` in `internal/types/asset_source_visibility.go:13-37`). B-only refreshed pages (`GetPage`, `ListPages`, `GetIndex`, `SearchPages`, `SearchPagesAcross`) remain visible, while pages still citing revoked A remain denied.
   - **Non-`LocalSourceContentRead` callers with `WikiDocumentSelectionForKB(kb) == false` (default)**: **Concrete whole-KB denial remains reachable** on non-HTTP/direct readers:
     - `BeginVerifiedWikiBrowserRead` (`internal/application/repository/wiki_browser_verified_read.go:21-23`) rejects `!WikiDocumentSelectionForKB(kb)` (`ErrWikiMCPUnverified`).
     - Even with `WorkspaceWebReadTenant(ctx) != 0` (e.g. `fixture.Web("A", 1)`) without `LocalSourceContentRead`, `legacySourceKBReadExpression` (`feishu_legacy_read.go:114-116`) has **no `tenant_id` exception for `d.legacy_access_state='revoked'`** (unlike `'hold'`), so `legacyReadGuardPlugin` returns 0 rows.
     - Standalone `PersonalWikiStore` calls (`wiki_mcp_provenance.go:893, 955`, `wiki_selected_page_reads.go:80-82`, `wiki_read_proof_batch.go:22-24`) without `LocalSourceContentRead` and without `WikiDocumentSelectionForKB(kb)` fall back to KB-wide `wikiReadDependencies(db, kb)` (`selected == nil` -> `ErrLegacySourceRestricted` at `wiki_mcp_provenance.go:244-256`).
   - **Dead-branch interaction in `WikiPageHandler.validateWikiKBReadMode` (`internal/handler/wiki_page.go:68-69`)**: Because `legacyReadScopeMiddleware` sets `LocalSourceContentRead(ctx)` on every `NewRouter` HTTP request, `!types.LocalSourceContentRead(ctx)` makes `readSelected` evaluate to `false` on HTTP routes even when `KNOWHUB_WIKI_DOCUMENT_SELECTION=true`; verified browser reads under `NewRouter` rely on `LocalSourceContentRead` + `assetLifecyclePlugin` rather than `BeginVerifiedWikiBrowserRead`.

3. **Default-Off Producer Boundary (`WikiAssetRetentionActive` in `internal/application/repository/asset_wiki_repair.go:640-656`)**:
   - While at least one non-deleted wiki page (`p.deleted_at IS NULL`) has any `knowledge_asset_wiki_holds` row—**including resolved holds** (`WikiAssetRetentionActive` intentionally does **not** filter `h.resolved_at IS NULL`, unlike `WikiAssetIndexTarget` at line 696)—`WikiAssetRetentionActive` continues to return `true`. Therefore `personalWikiProofContext` (`internal/application/service/wiki_mcp_generation_context.go:22-29`) and `personalWikiFinalizeProofContext` (`line 76`) remain on `BeginWikiDocumentRefreshGeneration`, deriving exact current B/C proofs and excluding revoked A even after all holds are resolved.
   - **Reachable fallback gap if all held pages are deleted or no live held page exists** (`asset_wiki_retry_test.go:172-192` proves `WikiAssetRetentionActive` returns `false` once held pages have `deleted_at IS NOT NULL`): when `PersonalMCP.Enabled == false` and `WikiDocumentSelectionForKB == false`, `personalWikiProofContext` (`lines 30-32`) returns the original unproved `ctx`. Then `workerWikiProofRequired` is `false`, `wiki_pages` lookups hit KB-wide `legacyReadGuardPlugin`, post-write `guardedWikiWrite` (`internal/application/repository/wiki_page_dependencies.go:147`, `tx.Where("id=?", page.ID).First(&saved)`) fails under KB-wide `legacySourceKBReadExpression`, and `Knowledge.AfterFind` -> `CheckLegacySourceRead` (`feishu_legacy_read.go:286-297`) blocks healthy B/new C uploads with `ErrLegacySourceRestricted`.

---

## 2. Exact Trace of `TestWikiAssetRepairReducedSourceModelInputs` Failure

1. **Fixture & State Setup**:
   - `wikiPublishedSourceRefreshFixture(t, true)` (`internal/application/service/wiki_published_source_refresh_test.go:19-34`):
     - `t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION", "false")` (`line 19`), `t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION_KBS", "")` (`line 20`); verifies `require.False(t, repository.WikiDocumentSelectionForKB("public-two"))` (`line 29`).
     - Adds valid `web` source `"other-current"` (`line 31`).
     - Installs `db := types.EnableLegacyReadGuards(f.DB)` (`line 34`).
   - `TestWikiAssetRepairReducedSourceModelInputs` (`internal/application/service/asset_wiki_repair_test.go:155-244`):
     - Installs `db, err := types.EnableAssetLifecycleGuards(db)` (`line 155`).
     - In `revoked`, `revocation_restored`, and `revocation_rejoin` (`lines 161-186`): inserts `data_sources` row `'asset-revoked-source'` (`type='feishu_drive'`, `legacy_access_state='unmanaged'`) and links `"public-two-doc"` via `metadata["datasource_id"] = "asset-revoked-source"`.
     - Trashes `"public-two-doc"`, updates `asset-revoked-source` to `legacy_access_state='revoked'` (`line 212`), finishes restore (`lines 225-229`), and runs `QueueAssetWikiRepairs` (`line 235`), creating a hold on `old` (`published-history`).

2. **Model Exclusion & B-Only Refresh Succeed**:
   - `svc.personalWikiProofContext(ctx, "public-two", "other-current")` (`line 245`) succeeds because `WikiAssetRetentionActive` is `true` (active hold on non-deleted `old`), entering `BeginWikiDocumentRefreshGeneration` (`wiki_mcp_generation_context.go:26-28`).
   - `svc.refreshDerivedWikiPage` (`lines 266-311`) succeeds with `changed == true`, updating `old` to `SourceRefs: ["other-current"]`, `Content` containing `"CURRENT_B_ONLY_BODY"`, resolving the hold, and writing a 1-source seal `{"other-current": ...}`. Prompt check (`lines 312-315`) confirms neither `old.Content` nor `"PRIVATE_INVALID_SOURCE_A_MARKER"` entered `model.messages`.

3. **Failure at `asset_wiki_repair_test.go:317`**:
   - Line 317 executes:
     ```go
     var page types.WikiPage
     require.NoError(t, db.First(&page, "id=?", old.ID).Error)
     ```
   - `db` uses `context.Background()`. Tracing GORM plugins on `wiki_pages`:
     - **`legacyReadGuardPlugin`** (`internal/types/feishu_legacy_read.go:22-85`): `SyncExecutionFromContext` is false (`line 26`), `LegacyWikiCleanupKB` is `""` (`line 32`), `wikiVerifiedReadKey{}` is absent (`line 38`), `LocalSourceContentRead(ctx)` is `false` (`line 77`). Line 81 adds **`legacySourceKBReadExpression`** (`lines 110-118`):
       - `NOT EXISTS (SELECT 1 FROM feishu_legacy_resources ... WHERE knowledge_base_id=? AND state IN ('hold','revoked'))`
       - `AND NOT EXISTS (SELECT 1 FROM data_sources d WHERE d.knowledge_base_id=? AND (d.legacy_access_state='revoked' OR ...))`
       Because `asset-revoked-source` has `knowledge_base_id='public-two'` and `legacy_access_state='revoked'`, this predicate is **FALSE** for the entire KB.
     - **`assetLifecyclePlugin`** (`internal/types/asset_lifecycle_read.go:74-84, 254-294`): calls `assetSourceProjectionRequired(db)` (`feishu_legacy_read.go:95-108`), which is ALSO `true`, adding the same KB-wide `legacySourceKBReadExpression` against `b.id` even for `"other-current"`.
     - **`WikiPage.AfterFind`** (`internal/types/wiki_page.go:317-326`): if a row reached `AfterFind`, `CheckAssetWikiPageRead` (`asset_lifecycle_read.go:348-351`) and `CheckLegacySourceRead` (`feishu_legacy_read.go:208-298`, with `WorkspaceWebReadTenant == 0`) would both likewise deny KB-wide `'revoked'`.
   - In `/revocation_rejoin`, line 317 executes *before* line 337 clears `'revoked'` back to `'unmanaged'`, so both `/revoked` and `/revocation_rejoin` fail at line 317 with `record not found`.

---

## 3. Matrix of Production Read & Producer Paths (A Explicitly Revoked, B Valid)

| Path / Context | Source `A` Denied? | Reconciled B-Only Page Visible / Uploadable? | Controlling Guards & Exact Mechanism |
| :--- | :--- | :--- | :--- |
| Raw `db.First` (`context.Background()`), `asset_wiki_repair_test.go:317` | Yes | **No (`record not found`)** | `legacyReadGuardPlugin` (`feishu_legacy_read.go:77-83`) & `assetSourceProjectionRequired` (`lines 95-108`) enforce KB-wide `legacySourceKBReadExpression` (`lines 110-118`). |
| Mounted HTTP Web/API routes (`NewRouter`, `router.go:112` -> `legacyReadScopeMiddleware`, `feishu_legacy_response.go:50`) | **Yes** (`AssetSourceReadPredicate` + holds) | **Yes** (after B-only repair) | `LocalSourceContentRead(ctx)==true` bypasses KB-wide `legacySourceKBReadExpression` (`feishu_legacy_read.go:77,103,189`, `feishu_legacy_read_scope.go:261`); `assetLifecyclePlugin` (`asset_lifecycle_read.go:74-84,283-294`) & `AssetSourceReadPredicate` (`asset_source_visibility.go:13-37`) deny A per-document while permitting B-only `old`. |
| Verified Browser Read (`BeginVerifiedWikiBrowserRead`, `wiki_browser_verified_read.go:15-143`) when `WikiDocumentSelectionForKB == false` | Yes | **No (`ErrWikiMCPUnverified`)** | Fails closed at `wiki_browser_verified_read.go:21-23`; even `fixture.Web("A", 1)` without `LocalSourceContentRead` hits KB-wide `d.legacy_access_state='revoked'` in `legacySourceKBReadExpression` (`lines 114-116`). |
| Verified Browser Read (`BeginVerifiedWikiBrowserRead`) when `WikiDocumentSelectionForKB == true` + `WorkspaceWebReadTenant != 0` | **Yes** | **Yes** | `selectWikiDocumentInputs` (`wiki_document_selection.go:577-713`) skips revoked A, admits valid B, sets `WithWikiVerifiedPageReadGuard` (`wiki_browser_verified_read.go:137`), bypasses `legacySourceKBReadExpression`, retains `ids` check for B-only pages and `AfterFind` rechecks (`lines 99-135`). |
| `PersonalWikiStore` / `agentSharedWikiReader` without `LocalSourceContentRead` and `WikiDocumentSelectionForKB == false` | Yes | **No (`ErrLegacySourceRestricted` / 0 rows)** | `wiki_mcp_provenance.go:893,955`, `wiki_selected_page_reads.go:80-82`, `wiki_read_proof_batch.go:22-24` call KB-wide `wikiReadDependencies` (`selected == nil`, `wiki_mcp_provenance.go:244-256`). |
| `PersonalWikiStore` with `LocalSourceContentRead == true` or `WikiDocumentSelectionForKB == true` | **Yes** | **Yes** | Per-page seal `selected = {"other-current": true}` passes `wikiReadSelectedDependencies` (`selected != nil`, `wiki_mcp_provenance.go:254-368`). |
| Default-off Producer (`personalWikiProofContext`, `wiki_mcp_generation_context.go:22-32`) **while live page has any hold (incl. resolved)** | **Yes** (omitted from selection) | **Yes** | `WikiAssetRetentionActive` (`asset_wiki_repair.go:640-656`) filters `p.deleted_at IS NULL` (not `resolved_at`), returning `true` -> `BeginWikiDocumentRefreshGeneration` derives exact B/C proof. |
| Default-off Producer **when no non-deleted held page exists** (e.g., held pages deleted or never created) + `PersonalMCP=false` + `Selection=false` | Yes | **No (ordinary B/C ingest & finalize blocked)** | `WikiAssetRetentionActive` returns `false` -> `personalWikiProofContext` returns unproved `ctx` (`line 31`) -> `guardedWikiWrite` post-write `tx.Where("id=?", page.ID).First(&saved)` (`wiki_page_dependencies.go:147`) and `Knowledge.AfterFind` (`feishu_legacy_read.go:286-297`) fail on KB-wide `legacySourceKBReadExpression` / `CheckLegacySourceRead`. |

---

## 4. Minimal Bounded Corrections

1. **Test Fix (`internal/application/service/asset_wiki_repair_test.go:317, 345`) — Replace raw `db.First` with real authorized reader verification (no Raw SQL, no `SkipHooks`, no `LocalSourceContentRead` bypass on raw DB)**:
   - Keep `KNOWHUB_WIKI_DOCUMENT_SELECTION="false"` during the repair and `personalWikiProofContext` steps so default-off repair behavior stays exercised.
   - To assert current authorized reader visibility of the refreshed B-only `old.ID` (`published-history`) **and** ongoing denial of revoked `A` (`public-two-doc`), turn on document selection for `"public-two"` for the browser-read assertion (`t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION", "true")`, `t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION_KBS", "public-two")` — or construct the HTTP/browser reader explicitly):
     - Call `web := types.WithLegacyReadScope(fixture.Web("A", 1))` and `read, err := repository.BeginVerifiedWikiBrowserRead(web, repo, "public-two")` (matching `wiki_document_selection_test.go:622-643` and `wiki_ordinary_replacement_test.go:126-133`), assert `repo.GetByID(read, old.ID)` returns `CURRENT_B_ONLY_BODY` with `SourceRefs == ["other-current"]` and `types.CheckLegacyReadScope(db.WithContext(read)) == nil`, **while** `db.WithContext(read).First(&types.Knowledge{}, "id=?", source.ID)` still fails (source A remains denied) and unauthenticated/API-key `BeginVerifiedWikiBrowserRead(fixture.Key(...))` still fails.
     - Additionally, keep `revocation_restored` (`line 280`) and `provider_retry` (`line 286`) asserting fail-closed rejection (even via `repo.GetByID(read, old.ID)` -> `ErrWikiPageNotFound` or `BeginVerifiedWikiBrowserRead` omitting `old.ID`) while the hold is unresolved; and in `revocation_rejoin` after line 337 restores `'unmanaged'`, verify `repo.GetByID` before and after `A+B` regeneration.
   - Optionally add a sibling case verifying `repository.NewWikiPageRepository(db).GetBySlug(types.WithLocalSourceContentRead(types.WithLegacyReadScope(fixture.Web("A", 1))), "public-two", old.Slug)` (matching `NewRouter`'s `legacyReadScopeMiddleware` contract) returns B-only `old` while any page citing `A` or direct `db.WithContext(...).First(&source)` with explicit `revoked` fails via `AssetSourceReadPredicate`.

2. **Production Path Assessment (bounded only where real gap exists)**:
   - **HTTP browser/search/index via `NewRouter`**: Already works via `legacyReadScopeMiddleware` + `assetLifecyclePlugin` + `AssetSourceReadPredicate`; do **not** bypass `legacyReadGuardPlugin` on raw uncontextualized `db` (`context.Background()` must remain fail-closed).
   - **Verified Browser Reader vs `NewRouter` (`handler/wiki_page.go:68-69` & `wiki_browser_verified_read.go:21`)**: Decide intentionally if `KNOWHUB_WIKI_DOCUMENT_SELECTION` should activate `BeginVerifiedWikiBrowserRead` even behind `legacyReadScopeMiddleware` (note `LocalSourceContentRead` suppresses `readSelected` at `handler/wiki_page.go:68`) or whether `LocalSourceContentRead` + `assetLifecyclePlugin` is the intended HTTP path. If `BeginVerifiedWikiBrowserRead` is desired on default-off KBs with revoked sources, gate `BeginVerifiedWikiBrowserRead` on `WikiDocumentSelectionForKB(kb) || WikiAssetRetentionActive(ctx, repo, kb)` rather than dropping KB isolation on raw `db`.
   - **Default-off Producer after held pages are deleted or before any hold exists (`internal/application/repository/asset_wiki_repair.go:640-656`)**: If an asset-governed KB in default-off mode (`PersonalMCP=false`, `WikiDocumentSelection=false`) can retain a `data_sources.legacy_access_state='revoked'` row while having zero non-deleted held `wiki_pages` rows, extend `WikiAssetRetentionActive` (or a dedicated check in `personalWikiProofContext` when `types.AssetLifecycleGuardsEnabled(db)`) to also return `true` when that KB has an active `data_sources` row with `legacy_access_state='revoked'` (or `feishu_legacy_resources` with `state IN ('hold','revoked')`) so subsequent normal B/C uploads keep entering `BeginWikiDocumentRefreshGeneration` rather than hitting KB-wide `legacySourceKBReadExpression` inside `guardedWikiWrite` and `CheckLegacySourceRead`.
