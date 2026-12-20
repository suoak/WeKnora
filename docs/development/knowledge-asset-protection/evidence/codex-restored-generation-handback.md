# Bounded restored-generation dispatch implementation handback

Worker task: task_fa9376e9ad35; supplied dispatch: ctx_102672d9a586. Model: UNKNOWN.

Isolated Orca child: `E:/AIData/orca/WeKnora/codex-restored-generation`.
Branch: `suoak/codex-restored-generation`.
Base: `2fa96d942b739e018c59969564a19f1a17b76cff`; no parent dirty evidence copied.

## Commits

1. `0f8b97a6998ff602daf1d9efe5d498babd28655a` — preserve admitted asset generation in durable continuations.
2. `fd4712a4cc7b43fc9082bd225e288234e7597f0f` — fence stale asset handler and final-failure effects.

## Changes and ownership

- `internal/application/service/knowledge_ordinary_embedding.go`: persist the admitted parent's AssetTaskContext at plan creation; republish the exact stored generation, including legacy zero; reject a conflicting existing worker fence; require plan/delivery generation agreement; carry plan authority into ordinary postprocess.
- `internal/application/service/knowledge_dispatch.go`: durable postprocess copies parent AssetTaskContext; a worker fence can reject an old snapshot but cannot refresh it.
- `internal/router/asset_task.go`: wrapped mid-handler ErrAssetNotVisible / ErrAssetTaskSuperseded returns become successful supersession. Existing destructive-task isolation branches are preserved.
- `internal/router/task.go`: dead-letter probe decodes persisted lifecycle version and independently calls the repository AssetTaskContext guard with payload tenant/document/version before reading/updating status. The resulting fence travels through the existing status CAS. Stale task errors do not fail status/spans. Existing attempt, source-context, identity and ordinary-window exclusions remain.
- Focused tests: `internal/application/service/knowledge_asset_continuation_test.go`, `internal/application/service/knowledge_ordinary_embedding_test.go`, `internal/router/asset_task_test.go`, `internal/router/asset_task_failure_test.go`.

No lifecycle coordinator files, grant/ACL/container wiring, types payload definitions/maps, external vector stores, UI, runtime settings, provider/model configuration, credentials, production/MySQL state, SSH or containers were changed/accessed.

## Validation

PASS: gofmt applied and formatting listing produced no filenames; git diff --check produced no diagnostics. Go toolchain reports `go1.26.0 windows/amd64` with the required process-local checksum setting.

PARTIAL / assertions NOT_RUN: these three native commands were attempted with process-local `GOSUMDB=sum.golang.org` and `CGO_LDFLAGS=-lssp`, then stopped after approximately 8–12 minutes without any command output or test results. Exit code 1 reflects intentional process termination, not a reported assertion/compiler/linker failure. The precise startup/build wait cause was not established; no claim that native libraries were unavailable is made.

```
go test ./internal/application/service ./internal/router -run 'TestAsset(OrdinaryEmbeddingRepublish|DurablePostProcess|Worker)' -count=1
go test ./internal/router -run 'TestAsset(Worker|FinalFailure)|TestDeadLetterCallbackRespectsSupersededAttempt|TestProcessingFailureCallbackDoesNotFollowMovedDocuments' -count=1
go vet ./internal/application/service ./internal/router
```

New focused behavioral assertions NOT_RUN:

- TestAssetOrdinaryEmbeddingRepublishPreservesPersistedGeneration: stored versions 0 and 3 survive decoding/background repeated publish; stale worker context cannot replace either; persisted envelope is unchanged.
- TestAssetDurablePostProcessInheritsParentGeneration: versions 0 and 3 survive background/fenced postprocess publication; conflicting newer context cannot grant authority.
- TestAssetWorkerMidHandlerSupersededSkipsFailureCallback: wrapped stale errors suppress retries/dead-letter callback; genuine current failure still propagates and invokes callback.
- TestAssetFinalFailureRequiresPersistedTaskGeneration: exact SQLite lifecycle records reject legacy/pre-trash/wrong-tenant/older-attempt failures, leave newer attempt unfinalized, admit current genuine failures, and reject a deterministic lifecycle transition before the status CAS.

Existing TestAssetWorker* destructive/dequeue evidence and TestDeadLetterCallbackRespectsSupersededAttempt / TestProcessingFailureCallbackDoesNotFollowMovedDocuments were included in attempted commands; no PASS is claimed.

NOT_RUN by placement/ownership: `TestOrdinaryEmbeddingServicePostgres`, enhanced to create the durable plan through actual deferral with admitted version 3 and assert persisted, recovered and ordinary-postprocess version 3. Coordinator must run it on the isolated Linux/PG runner. Real Asynq/HTTP and actual trash/restore acceptance remain coordinator-owned and NOT_RUN here. Existing miniredis/PG checks remain in that test; no assertions were lowered or skipped.

## Remaining work

Review/cherry-pick these two small commits, complete focused compilation/tests/vet on the coordinator's runner, run the enhanced PostgreSQL case and real Asynq/HTTP acceptance. This is a bounded implementation handback, not overall P0 approval or completion.

The optional task-update command was refused with this exact diagnostic: `error: dispatch_inactive: Dispatch ctx_102672d9a586 is not active. Orchestration mutation request ID: 2a26627a-a739-4ac3-986c-b8858852fde3.` Direct status messages to coordinator orca_session_id:8a1bebc5-1d5c-4537-9eaf-f2e812aef174 succeeded. The prescribed worker_done was sent exactly once and accepted as `messageId=msg_c68ee84af0bc lifecycle=completed autoReleaseAt=2026-12-15T08:05:37Z`.

## Coordinator-requested follow-up after formal handback

Commit `e15dba8bd027640679f4435c19db7192605fb024` makes final-failure status mutation fail closed if the repository has no AssetTaskContext guard or the guard returns installed=false. It preserves the existing identity/attempt/source/window gates. No new worktree, worker, configuration change, merge or reset was performed.

Follow-up files:

- `internal/router/task.go`: require a present, installed, successful lifecycle guard.
- `internal/router/asset_task_failure_test.go`: add TestAssetFinalFailureFailsClosedWithoutInstalledGuard for absent and installed=false cases; run the existing generation matrix through asynqdl.MiddlewareWithCallback's final-attempt path, including explicit stale-final-retry-after-restore, newer-attempt preservation and current-generation genuine failure.
- `internal/router/task_dead_letter_attempt_test.go` and `internal/router/task_processing_scope_test.go`: install lifecycle guards and journal schema in existing callback fixtures. Every original assertion is retained.

PASS: follow-up gofmt listing empty; git diff --check clean. NOT_RUN: follow-up Go tests and vet, deliberately not retried per coordinator instruction against repeated long Windows linking; the coordinator separately reported Windows linking failure `missing -lrstrtmgr`, which this worker did not independently reproduce. The coordinator's earlier Linux results do not establish a PASS for this follow-up commit.

Coordinator runner follow-up command (with the runner's normal safe environment):

```
go test ./internal/router -run 'TestAsset(Worker|FinalFailure)|TestDeadLetterCallbackRespectsSupersededAttempt|TestDeadLetterOrdinaryUploadInMixedKBDoesNotRemainPending|TestProcessingFailureCallbackDoesNotFollowMovedDocuments' -count=1
go vet ./internal/router
```

No additional worker_done is sent for this direct follow-up; the settled dispatch is not reused. Results are returned through the coordinator's supplied reply message.
