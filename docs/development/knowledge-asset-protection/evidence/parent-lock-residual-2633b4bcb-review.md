# Independent Re-Review: Residual Parent-Lock Repairs (`2633b4bcb` / `4ecc523c7`)

- **Task / Dispatch**: `task_36c2c40f9f37` / `ctx_5f48a6db944f`
- **Pinned Range**: `9a1cb97c26813a6f41267b58d2389caace940891..4ecc523c76816c96a0f97c764624d10d8fff8160` (`a40fe2d77ae24ee41d40fa860e46215c5b47f3e5`, `922b38ef34e3f9c347bd9f83a4c2b1026cea51c0`, `2633b4bcb5f3c29bc461b713ba4a85d126dbe7ce`, merged at `4ecc523c76816c96a0f97c764624d10d8fff8160`), inspected read-only via `git show` along with author report `docs/development/knowledge-asset-protection/evidence/parent-lock-residual-2633b4bcb.md`.
- **Constraints honored**: Read-only; no repository edits, builds, vet/test runs, host/config/credential operations, or nested workers.
- **Runtime**: `NOT_RUN` (author report records local `go vet`, `gofumpt`, and `git diff --check` PASS, with PG/race/runtime `NOT_RUN`).
- **Model**: Session settings report `Gemini 4 Hydrogen (High)` (raw setting identifier `Gemini4Hydrogen`); no runtime model probe executed (`NOT_RUN`).
- **Approval**: Not a global P0 approval. Root owns native Linux / PostgreSQL / `-race` / E2E execution.

---

## 1. Static Disposition of Residual Findings

| Residual Finding | Commit | Static Status | Verification Notes |
| --- | --- | --- | --- |
| **1. High — `ordinaryFailCurrent` `knowledges -> KB` lock inversion** | `a40fe2d77` | **Statically closed** | `ordinaryFailCurrent` (`internal/application/repository/ordinary_embedding.go:794-820`) removed its pre-`ordinaryKnowledge` `knowledges FOR UPDATE` query and enters `ordinaryKnowledge(tx, op.TenantID, op.ScopeID, p.Task.Attempt)` first (`KB FOR UPDATE` -> `knowledges FOR UPDATE`). `ErrOrdinaryEmbeddingChanged`, `gorm.ErrRecordNotFound`, and `types.ErrAssetTaskSuperseded` are treated as safe no-ops in `ordinaryFailCurrent` (including on the final `Updates` at `:811-819`) so `Release`/`Reject` retain `"attention"` without failing newer or restored attempts, while real DB errors still propagate. |
| **2. Medium — `ordinaryKnowledge` routing race returns `ErrAssetTaskSuperseded`** | `a40fe2d77` | **Statically closed** | `ordinaryKnowledge` (`ordinary_embedding.go:167-172`) maps `types.ErrAssetTaskSuperseded` from `LockAssetWriteParents` to `ErrOrdinaryEmbeddingChanged` while propagating other errors, allowing `Claim`/`WithWrite`/`Advance`/`Finish` to settle moved or concurrently trashed documents permanently (`Reject` / `asynq.SkipRetry`) instead of retrying transiently. |
| **3. High — `CreateChunks` / `UpdateChunk` lock `KB`/`knowledges` before `feishu_personal_resources`** | `922b38ef3` | **Statically closed** | Under `ExactDocumentIdentity`, `CreateChunks` (`internal/application/repository/chunk.go:57-76`) rejects nil/mixed `(TenantID, KnowledgeID, KnowledgeBaseID)` inputs up front (`ErrExactDocumentScope`) and enters `types.WithExactDocumentWrite` before `withAssetChunkInputs` -> `WithAssetTaskRows`; `UpdateChunk` (`:714-734`) rejects `nil` chunk and enters `types.WithExactDocumentWrite` before `withAssetChunkInputs` -> `WithAssetTaskRows` -> `checkExactChunkRows`. Canonical source `Commit` -> `HoldExactDocumentAssetParents` (`feishu_personal_resources -> feishu_personal_attempts -> ... -> KB SHARE -> doc SHARE` + advisory marker) executes first in the outer SQL transaction, so `WithAssetTaskRows` observes `CheckAssetWriteParentsHeld == true` and omits `KB`/`knowledges` `FOR UPDATE`. Disabled staging (`is_enabled=false`), persisted owner validation (`:101-125,738-763`), before/after `CheckExactDocumentCommit` checks, and ordinary non-exact paths are preserved. |
| **4. High — `CheckWorkspaceImportSnapshot` planner-ordered `FOR SHARE OF k,t,b`** | `2633b4bcb` | **Statically closed** | `CheckWorkspaceImportSnapshot` (`internal/application/repository/feishu_workspace_snapshot.go:35-73`) now explicitly locks `tenants` (`FOR SHARE`), then `knowledge_bases` (`FOR SHARE`), and then executes the joined lookup with `FOR SHARE OF k` only, matching `PersonalRecovery.mutate` and `Trash` (`KB -> knowledges`) order while keeping all tenant/KB/manifest/file/binding/dispatch checks intact. |

---

## 2. New Regression Tests & Minor Notes (Runtime `NOT_RUN`)

- **`internal/application/repository/asset_ordinary_failure_parent_lock_test.go`**:
  - `TestAssetOrdinaryFailureCallbackLocksParentsBeforeDocumentAgainstTrash`: Meaningful PG concurrency test for `Release` and `Reject` blocking behind `Trash`-order `knowledge_bases FOR UPDATE` while proving via `knowledges ... FOR UPDATE NOWAIT` that the document is not pre-locked, then confirming safe `"attention"` preservation after trash commit.
  - `TestAssetOrdinaryRoutingRaceIsPermanentChange`: Deterministically exercises concurrent `move` and `trash` between `ordinaryKnowledge`'s non-locking routing read and `LockAssetWriteParents`, asserting `ErrOrdinaryEmbeddingChanged` and not `ErrAssetTaskSuperseded`.
  - `TestAssetOrdinaryFailurePreservesNewAttemptAndMarksCurrentAttempt` and `TestAssetOrdinarySupersededFailureKeepsAttentionWithoutFailingRestoredRun`: Verify attempt isolation (`latest=1` vs `2`) and generation-0 vs generation-2 restored document protection.
- **`internal/application/repository/asset_exact_chunk_parent_lock_test.go`**:
  - `TestAssetExactChunkSourceLocksPrecedeLifecycleParents`: Tests `CreateChunks` and `UpdateChunk` on PG against a competing `asset_exact_source_rows FOR UPDATE` holder, proving the competing holder can still acquire `knowledge_bases FOR SHARE NOWAIT` and `knowledges FOR SHARE NOWAIT`, verifying same-`ConnPool` execution, `>=2` commit checks, and `is_enabled=false` staging.
  - `TestAssetExactChunkRevocationRollsBackAndRejectsOtherOwners`: Covers before-write denial, after-SQL-write denial (`gorm:create`/`gorm:update` callback hooks) rolling back the whole transaction, mixed-owner `CreateChunks` rejection, and forged-ID `UpdateChunk` denial.
  - Note: Test `Commit` models canonical source ordering with an isolated `asset_exact_source_rows` table (as the author report explicitly discloses), so full `PersonalRecovery.mutate` + `CreateChunks`/`UpdateChunk` integration remains for native application/E2E runs.
- **`internal/application/repository/asset_workspace_snapshot_parent_lock_test.go`**:
  - `TestAssetWorkspaceSnapshotLocksTenantThenKBThenDocument`: Hooks `Callback().Row().Before("gorm:row")` on PG and asserts `["tenant", "kb", "knowledge"]`, `FOR SHARE OF k`, and absence of `FOR SHARE OF k,t,b`.
  - `TestAssetWorkspaceSnapshotRetainsParentAndManifestGuards`: Verifies negative paths for disabled tenant, foreign KB, cleared manifest, non-local provider, foreign resource binding, and invalid dispatch payload.
- **Minor defensive notes (Low, non-blocking)**:
  - In `CheckWorkspaceImportSnapshot` (`feishu_workspace_snapshot.go:44,53`), checking `a.CallerTenantID == 0 || tenant.ID != a.CallerTenantID` and `m.KBID == "" || kb.ID != m.KBID` would guard zero/empty inputs earlier before the join query.
  - Unchanged separate known Low item (not modified in `9a1cb97c2..2633b4bcb`): unchunked `AssetTaskRowPredicate` bind-parameter count for very large single-document bulk delete/move calls (`>~9.3k` embeddings or `>~13k` chunks).
