# Bounded task-generation worker handoff

Task: task_eaf61af403b6 / ctx_e06eea9594d6.
Actual model: UNKNOWN.
Base: `2dfd17fb42384b63abae228f4383f38f966f89e3` (clean fast-forward, prior commits preserved).
Commit: `2a58b624575f0941978bc8c4955bc78b7f03bb91`.
Worktree clean after commit; no reset/rebase/push/new branch/worktree, runtime configuration or data operations.

## Implementation

- Trusted reparse/move enqueue sites snapshot per-document tenant, original KB and lifecycle generation before serialization or destructive side effects. Move proof additionally binds the original task ID, destination and operation mode. Worker retries reuse that persisted snapshot; existing move metadata permits only their own destination phase, and source/processing/CAS guards remain in place.
- Batch admission installs a private context only after live validation, filters superseded resources independently, rejects cross-tenant proof and ownerless legacy chunk-only tasks, and propagates dependency/cancellation errors. Legacy explicit document identities retain generation-zero compatibility without reading a renewed generation. Scalar-free empty deliveries fail closed.
- Actual PostgreSQL chunk/index publication, update, delete and move paths lock sorted KB parents then sorted documents and recheck persisted generation under the same write transaction. This serializes with first trash even when the original lifecycle row is absent. Current valid resources continue in mixed batches; stale restored rows do not mutate. Insert/upsert also validates persisted document/chunk ownership.
- Tag chunk deletion records its immutable index-cleanup intent atomically in existing task_pending_ops before ownership rows disappear. Initial queue delivery and recovery use the original bytes and deterministic task ID; stale completion does not invoke an engine. Recovery preserves other dispatch scans when one cleanup intent fails and does not renew task proof. Existing Asynq MaxRetry/archived-ID behavior is retained; this patch does not clear or replace exhausted tasks.
- Batch proof propagation narrows document children and leaves ownerless whole-KB tasks on their existing path. Caller attribution, cancellation, current-attempt CAS and source restrictions are preserved; no client metadata creates cleanup authority.

## New regressions (authored, runtime NOT executed locally)

- TestAssetPersistedBatchGenerationAndExactOwners (SQLite and isolated PostgreSQL): persisted JSON round-trip, trash/restore, mixed batch, same-ID current-generation positive, cross-tenant rejection, private context isolation, actor preservation and task-child propagation.
- TestAssetMoveProofRequiresOriginalOperationAndGeneration: own durable move-phase continuation, wrong-operation rejection and restored-generation rejection.
- TestAssetBatchAdmissionPropagatesDependencyAndCancellation: cancellation and missing dependency table remain errors.
- TestAssetFirstTrashCannotRaceVersionZeroMutationPostgres: deterministic FOR UPDATE NOWAIT exclusion of first trash, followed by stale restored retry rejection.
- TestAssetPostgresMutationsKeepRestoredRowsAndCurrentBatchWork: ten real repository cases for chunk UPDATE/fields/DELETE/create and index publish/enable/tag/DELETE by chunk, source and document.
- TestAssetPostgresSameIdentityCurrentGenerationStillPublishes: fresh generation can update same chunk/index IDs; cross-tenant proof cannot mutate.
- TestAssetIndexDeleteOutboxRetainsOriginalProofAfterChunkRemoval: durable serialized ownership survives deletion and restart admission; only current batch indices are removed.
- TestAssetIndexDeleteAdmitsOnlyPersistedCurrentOwnersBeforeEngine: real consumer/repository denies ownerless legacy, restored stale and cross-tenant delivery before store/engine policy; current generation zero and two reach the existing store policy.

The PostgreSQL repository fixture requires the existing isolated SYNC_EXECUTION_POSTGRES_DSN setup, public halfvec support and database weknora_evaluation_dataset_test. It does not read application DATABASE_URL.

## Exact local evidence

- PASS (exit 0): Go 1.26.11 `go vet -mod=readonly -buildvcs=false ./internal/types ./internal/application/repository ./internal/application/repository/retriever/postgres ./internal/application/service ./internal/router ./internal/handler`, GOTOOLCHAIN=local and GOPROXY=off.
- PASS (exit 0): subsequent service-only vet including the new consumer test; final repository/service vet after the outbox/recovery adjustments.
- PASS: gofumpt -l on all 15 changed Go files returned no files.
- PASS: git diff --check before commit; every added/changed Go line checked with expandtabs(4) is <=120 columns, including new test files.
- Runtime NOT RUN successfully: an earlier focused internal/types test compiled but failed Windows external linking with pg_query_go/v6 and undefined __stack_chk_fail. No compiler/provider/config changes were attempted. No Windows service/router links were run.
- No Linux/PG/race/application or CI PASS is claimed for this commit. Coordinator owns native execution and independent review.

## Scope and remaining work

Root must execute the new tests and normal current-generation/reparse/move integration paths on Linux/PG, then review the source. Unused external vector stores, Neo4j, Wiki repair, root machine grant policy, deployment and P1 work are outside this patch. No overall P0 approval is given.

Changed paths:

- internal/application/repository/asset_task.go
- internal/application/repository/asset_task_generation_test.go
- internal/application/repository/chunk.go
- internal/application/repository/retriever/postgres/move.go
- internal/application/repository/retriever/postgres/repository.go
- internal/application/service/asset_index_task_test.go
- internal/application/service/knowledge_clone_move.go
- internal/application/service/knowledge_dispatch.go
- internal/application/service/knowledge_process.go
- internal/application/service/knowledge_reparse_scope.go
- internal/application/service/tag.go
- internal/handler/knowledge.go
- internal/router/asset_task.go
- internal/types/asset_task.go
- internal/types/asset_task_generation_test.go
