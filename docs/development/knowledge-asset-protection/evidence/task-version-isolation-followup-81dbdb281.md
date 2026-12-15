# Follow-Up Architecture Review: Commit `81dbdb281` (`verify_task_fence` & Task Generation Preservation)

- **Repository / Pinned Commit**: `E:/AIData/orca/WeKnora/企业知识资产删除保护` @ `81dbdb281f6d3a90ada5824ccec9e1bafcccbaf1` (committed objects only via `git show`/`git diff`/`git grep`; no edits, no helpers, no uncommitted reads)
- **Task / Dispatch**: `task_7fe71d17f440` / `ctx_163dd0ea99fc` (Coordinator `orca_session_id:8a1bebc5-1d5c-4537-9eaf-f2e812aef174`)
- **Reviewer**: Antigravity Orca Worker (read-only). Actual model ID: **UNKNOWN** (not verified; no config inspection performed).
- **Runtime Tests**: **NOT_RUN** by this reviewer. Coordinator reported Linux runs on `8fb` and `671` each had **293 pass / 1 fail** (no build), with the unified runner pending on `81dbdb281`. Full P0 approval remains outside this bounded review.

---

## 1. Bounded Verdict

- **Prior F1–F4**: **CLOSED** in committed `81dbdb281`.
- **Production changes in scope (`asset_lifecycle_cancellation.go`, `asset_source_lifecycle.go`, `knowledge_dispatch.go`, `knowledge_ordinary_embedding.go`, `router/asset_task.go`, `router/task.go`)**: **ACCEPT (bounded)** — no new generation/publication regression introduced by these diffs; existing broader external-store, `lite_embeddings`, Postgres `Exec`, `TypeIndexDelete`, and empty-`KnowledgeID` batch gaps remain explicitly open outside this change set.
- **Test suite at `81dbdb281` (`asset_lifecycle_cancellation_test.go`)**: **FAILS STATIC CHECK (1 deterministic test bug remains)** — commit `8389b0389` fixed the off-by-one Restore version (`results[0].Version+1` → `restored[0].Version`), **but `TestAssetCancellationOldIntentCannotCancelRestoredGeneration` line 74–76 still asserts `ErrAssetTaskSuperseded` on `guard.AssetTaskContext(ctx, ..., restored[0].Version)`**, which will return `nil` and fail at runtime. No production protection was weakened.

---

## 2. Verification of Prior Findings F1–F4

1. **F1 (HIGH — SQL/Redis race across dropped SQL lock)**: **CLOSED** (`internal/application/service/asset_lifecycle_cancellation.go:60-141`). All `TaskInspector` / Redis calls are removed. `confirmAssetTaskCancellation` validates payload, `recycle.TrashRecord`, KB lock (`FOR UPDATE` on Postgres; `claimed_at` write fence on SQLite), document KB match, and monotonic `life.Version >= target.Version` in one short SQL tx, binding `repository.NewKnowledgeRepository(tx)` (`:130`) and asserting `AssetTaskContext(..., target.Version-1)` rejects (`ErrAssetNotVisible` or `ErrAssetTaskSuperseded`) with `installed == true`.
2. **F2 (MEDIUM-HIGH — unbounded Asynq IO / SQLite `MaxOpenConns(1)` deadlock)**: **CLOSED** (`asset_lifecycle_cancellation.go:63,130`, `asset_lifecycle_cancellation_test.go:19-21`). No external IO runs inside `tx`; `work` has a 5s deadline; `repository.NewKnowledgeRepository(tx)` avoids SQLite single-connection pool deadlock (exercised with `pool.SetMaxOpenConns(1)`).
3. **F3 (MEDIUM — non-snapshot queue absence probe)**: **CLOSED** (`asset_lifecycle_cancellation.go:21-23,114-135`). Queue deletion and `HasQueuedTasksForKnowledge` are removed; `task_fence_confirmed` acknowledges only persisted SQL lifecycle + fence rejection of `target.Version-1`, and restored/advanced assets acknowledge `tasks_superseded` after still verifying `target.Version-1` rejection.
4. **F4 (LOW — HTTP disconnect defeating retry backoff)**: **CLOSED** (`asset_lifecycle_cancellation.go:52-58`). `recordAssetTaskFenceFailure` uses `context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)` and filters `op IN ('trash','cancel_tasks','verify_task_fence')`, preserving completed rows and original payloads (verified in `TestAssetCancellationFailureMetadataSurvivesDisconnect`).

---

## 3. In-Scope Production Changes Review

1. **`asset_source_lifecycle.go:242-277` & `asset_lifecycle.go:247`**:
   - Both HTTP `Trash` and `retainSourceAsset` insert `Op: "verify_task_fence"` with `Version: version + 1` and exact lifecycle state (`Trashed`, `Archived`, or `Revoked`), matching `confirmAssetTaskCancellation` (`:77-79`). `retainSourceAsset` leaves draining to housekeeping rather than inline post-commit drain (covered by `asset_source_lifecycle_test.go:74-79`).
2. **`knowledge_dispatch.go:316-336` & `knowledge_ordinary_embedding.go:61-75, 98-100, 178-179, 344-352`**:
   - `checkAdmittedAssetTask` rejects mismatched `AssetTaskFence(ctx)` (`ErrAssetTaskSuperseded`) without mutating persisted payloads (`TestAssetOrdinaryEmbeddingRepublishPreservesPersistedGeneration`, `TestAssetDurablePostProcessInheritsParentGeneration`).
   - `deferOrdinaryEmbedding`, `publishOrdinaryEmbedding`, `finishOrdinaryEmbedding`, and `publishDurablePostProcess` carry `AssetTaskContext` forward from the admitted parent/plan (fixing the `version >= 2` zero-stamping regression in both outboxes). `processOrdinaryEmbedding` enforces `plan.Task.LifecycleVersion == payload.LifecycleVersion`.
   - Minor note (non-regression): `dispatchIntent` (`knowledge_dispatch.go:95-115`) still omits `StampAssetTask`, which assumes `acceptFeishuKnowledgeDispatch` only admits new version-0 documents.
3. **`router/asset_task.go:80-84` & `router/task.go:419-420, 502-540`**:
   - `withAssetTaskFence` now swallows `ErrAssetNotVisible` / `ErrAssetTaskSuperseded` returned mid-handler by `next(guarded, task)`, preventing stale mid-flight tasks from retrying or entering `newDeadLetterKnowledgeFailer` (`TestAssetWorkerMidHandlerSupersededSkipsFailureCallback`).
   - `newDeadLetterKnowledgeFailer` embeds `types.AssetTaskContext` in `deadLetterKnowledgePayload`, skips `ErrAssetNotVisible`/`ErrAssetTaskSuperseded`, calls `guard.AssetTaskContext(ctx, probe.TenantID, probe.KnowledgeID, "", probe.LifecycleVersion)`, and fails closed if `!installed` or `err != nil`, executing `GetKnowledgeByID` and `UpdateKnowledgeForTransfer` under the reconstructed `guarded` fence (`TestAssetFinalFailureRequiresPersistedTaskGeneration`, `TestAssetFinalFailureFailsClosedWithoutInstalledGuard`). No weakening in `task_dead_letter_attempt_test.go` or `task_processing_scope_test.go` (both migrated `journal.Record{}` and enabled lifecycle guards).

---

## 4. Verification of Linux Failure Fix & Concrete Remaining Test Bug

- **Why `8fb` and `671` failed (and what `8389b0389` fixed)**:
  - `Restore` (`asset_lifecycle.go:530-544`) runs `BeginRestore` (`1 -> 2`) and `FinishRestore` (`2 -> 3`), so `restored[0].Version` is `3` (`results[0].Version + 2`), not `results[0].Version + 1` (`2`).
  - `8fb0c94f6` failed on `AssetTaskContext(ctx, ..., results[0].Version+1)` expecting `NoError` (got `ErrAssetTaskSuperseded` because `2 != 3`).
  - `671eb90ac` misdiagnosed that as `ctx` carrying stale request observations: it changed line 76 to `require.ErrorIs(t, err, types.ErrAssetTaskSuperseded, "old request observations must remain invalid")` (which accidentally passed on `671` only because version was `2 != 3`) and added line 77 with `context.Background()` and `results[0].Version+1` (which failed on `671` because `2 != 3`).
  - `8389b0389` replaced `results[0].Version+1` with `restored[0].Version` (`3`) on both lines 74 and 77.
- **Concrete bug remaining in `81dbdb281` (`asset_lifecycle_cancellation_test.go:74-76`)**:
  - `ctx` from `assetBusinessFixture(t)` (`asset_lifecycle_business_test.go:42-45`) carries no `legacyReadScope` (`Trash`/`Restore` bind `WithLegacyReadScope` only to their local parameter copy), **and** `repository.AssetTaskContext` (`internal/application/repository/asset_task.go:67`) unconditionally overwrites `ctx` with a brand-new `types.WithLegacyReadScope(ctx)` and `types.WithAssetTaskFence(..., id, version)`.
  - Consequently, line 74 `guard.AssetTaskContext(ctx, op.TenantID, document.ID, "", restored[0].Version)` (`version = 3`) returns `err == nil`, and **line 76 (`require.ErrorIs(t, err, types.ErrAssetTaskSuperseded, "old request observations must remain invalid")`) will FAIL deterministically** when the unified runner executes `81dbdb281`.
- **Minimal test fix (no weakening)**:
  - Before `Trash`/`Restore`, record an actual read on `oldScope := types.WithLegacyReadScope(ctx)` via `types.CheckAssetDocumentRead(s.db.WithContext(oldScope), document.ID, "")`. After `Restore`, assert `types.CheckAssetDocumentRead(s.db.WithContext(oldScope), document.ID, "")` / `types.CheckLegacyReadScope(s.db.WithContext(oldScope))` returns `types.ErrAssetTaskSuperseded`, while `guard.AssetTaskContext(context.Background(), op.TenantID, document.ID, "", restored[0].Version)` returns `nil` and `guard.AssetTaskContext(ctx, op.TenantID, document.ID, "", results[0].Version)` (`1`) returns `ErrAssetTaskSuperseded`.
