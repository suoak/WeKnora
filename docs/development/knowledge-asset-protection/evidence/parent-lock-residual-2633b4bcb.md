# Bounded residual parent-lock repairs

Task: task_05a98f7b9712 / ctx_59294070f8b7.
Actual model: UNKNOWN. Runtime: NOT_RUN. No P0 approval.

The existing child was clean-fast-forwarded to 4b9c18b57c9d64295ae160384eb92cbb3d61f5be, then non-overlapping root dependency 9a1cb97c26813a6f41267b58d2389caace940891. All prior commits were preserved; no reset/rebase/push/new branch/worktree, nested agents, installs, host/provider/credential/config/data/queue operations or Windows links.

## Exact source commits

a40fe2d77ae24ee41d40fa860e46215c5b47f3e5 fix(asset): lock ordinary failure parents before document
922b38ef34e3f9c347bd9f83a4c2b1026cea51c0 fix(asset): validate exact chunk source before parent locks
2633b4bcb5f3c29bc461b713ba4a85d126dbe7ce fix(asset): order workspace snapshot parent share locks

## Repairs

1. ordinaryFailCurrent enters ordinaryKnowledge first, so KB UPDATE precedes document UPDATE and the same current-attempt/status/source identity validation supplies the row being failed. Duplicate document-first reads/checks were removed. Missing/changed/superseded callbacks are safe no-ops that retain Release/Reject attention state, including a superseded final update guard. ordinaryKnowledge maps a move/trash between its initial routing read and parent lock to ErrOrdinaryEmbeddingChanged; unknown/dependency errors still propagate.

2. CreateChunks and UpdateChunk enter WithExactDocumentWrite before withAssetChunkInputs for exact source scope. The source Commit runs before any lifecycle-parent acquisition, with before/after revalidation in the same real SQL transaction. Existing internal savepoints remain within that transaction and use the root savepoint-safe lease. Create rejects mixed document/tenant/KB inputs before source admission; Update retains persisted-owner validation. Disabled staging and ordinary behavior remain, including the empty-create no-op. No source authority or human identity was invented in production.

3. CheckWorkspaceImportSnapshot explicitly locks active tenant SHARE, then owned/non-deleted KB SHARE, then knowledge SHARE. The joined query retains every original predicate and locks only k; it no longer leaves parent order to FOR SHARE OF k,t,b. Existing registered-resource, manifest/hash/size, exact binding and durable dispatch checks remain unchanged.

Only three owned production files and three new focused repository test files were changed. Root types/lease files and Wiki files were not edited.

## New PostgreSQL regressions authored (runtime NOT_RUN)

- TestAssetOrdinaryFailureCallbackLocksParentsBeforeDocumentAgainstTrash: actual Release/Reject with persisted ordinary plans waits behind a PostgreSQL Trash-order KB lock; a document NOWAIT probe proves the callback did not prelock the document. The concurrent soft-delete/lifecycle transition leaves attention persisted and does not fail the hidden run.
- TestAssetOrdinaryRoutingRaceIsPermanentChange: deterministic real SQL move/trash between routing read and parent lock maps to the existing permanent-change sentinel.
- TestAssetOrdinaryFailurePreservesNewAttemptAndMarksCurrentAttempt: latest attempt remains protected, current valid attempt still receives the existing failure state.
- TestAssetOrdinarySupersededFailureKeepsAttentionWithoutFailingRestoredRun: generation-zero failure after generation-two restore preserves attention and current processing state.
- TestAssetExactChunkSourceLocksPrecedeLifecycleParents: Create/Update use real transactions and an exact Commit callback taking a source-row lock then the root parent SHARE lease. A competing source holder can obtain parent SHARE NOWAIT while the writer waits for source authority; all Commit calls use the same SQL pool and physical chunks remain disabled staging.
- TestAssetExactChunkRevocationRollsBackAndRejectsOtherOwners: before-write and after-actual-write authority denial roll back Create/Update, while mixed-create and forged persisted-owner update remain denied and original rows survive. The test callback models source order with an isolated SQL source row; it does not claim full Feishu OAuth/provider integration.
- TestAssetWorkspaceSnapshotLocksTenantThenKBThenDocument: actual guarded PostgreSQL snapshot positive traverses registered file/binding/dispatch checks and records explicit tenant, KB, knowledge SHARE order.
- TestAssetWorkspaceSnapshotRetainsParentAndManifestGuards: inactive tenant, foreign KB, changed manifest, changed provider, foreign binding owner and invalid dispatch remain rejected.

All fixtures use syncdb isolated PostgreSQL test schemas/DSN, not application DATABASE_URL. Existing regression files/assertions were left intact. No runtime PASS is claimed.

## Exact local validation

- PASS, exit 0: installed Go 1.26.11 `go vet -mod=readonly -buildvcs=false ./internal/application/repository`, GOTOOLCHAIN=local and GOPROXY=off; run once after implementation and again on final source/test content. Includes compilation/vet of new repository tests and root shared dependency.
- PASS: gofumpt -l on all six changed Go files returned no paths.
- PASS: every added/changed Go line scanned with expandtabs(4), <=120 columns.
- PASS: git diff --check over the committed range; final child worktree clean.
- Runtime, native Linux/PG/race/application, full CI and independent re-review: NOT_RUN locally and coordinator-owned. No Windows linking attempted.

## Remaining work

Root must integrate these three commits with its savepoint-safe lease and run native PostgreSQL/race plus the prior/full relevant source-processing cases, then obtain independent re-review. This bounded handback does not approve P0 and proposes no extra schema, feature or broader refactor.

Changed paths:

- internal/application/repository/asset_exact_chunk_parent_lock_test.go
- internal/application/repository/asset_ordinary_failure_parent_lock_test.go
- internal/application/repository/asset_workspace_snapshot_parent_lock_test.go
- internal/application/repository/chunk.go
- internal/application/repository/feishu_workspace_snapshot.go
- internal/application/repository/ordinary_embedding.go
