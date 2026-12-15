# Exact d00 CI observation

Head: `d00c9635737e74f069d994828f68be71aa8939dc`. Final observation: 2026-12-15T19:43:43.223847+00:00. Model: UNKNOWN.

Read-only observer; no source/host/config/data operations and no P0 approval. Child remains clean at a900ff5352b127542e045d4feb075a37b1be2a58.

| Gate | Actual result at observation | Job evidence |
| --- | --- | --- |
| Knowledge asset protection P0 | FAIL | [safety](https://github.com/suoak/WeKnora/actions/runs/49627329744/job/152838613735): failure |
| Go Lint | PARTIAL | [detect lint modules](https://github.com/suoak/WeKnora/actions/runs/49627329173/job/152838646063): success; [golangci-lint (.)](https://github.com/suoak/WeKnora/actions/runs/49627329173/job/152847179092): in_progress |
| Frontend | PARTIAL | [Docker multi-stage image](https://github.com/suoak/WeKnora/actions/runs/49627329251/job/152838830485): success; [Test, type-check, and build](https://github.com/suoak/WeKnora/actions/runs/49627329251/job/152838831121): in_progress |
| Personal MCP content validation | PARTIAL | [linux](https://github.com/suoak/WeKnora/actions/runs/49627329730/job/152838614803): in_progress |
| Wiki recovery regressions | PARTIAL | [Wiki recovery and provenance regression](https://github.com/suoak/WeKnora/actions/runs/49627329381/job/152838761949): in_progress |
| App | PARTIAL | [Format, vet, test, and build](https://github.com/suoak/WeKnora/actions/runs/49627330000/job/152838817102): in_progress |

Safety job152838613735: fixture preparation PASS; service regressions FAIL; Lifecycle read and worker isolation FAIL; move/copy enqueue authorization PASS. All critical steps completed before observation stopped.

Actual failures:

- `TestAssetLargeDocumentMutationsBoundOwnerPredicatesAndKeepSiblings/unindexed`: asset_large_task_batch_test.go:107, unexpected `knowledge asset is not active`. The large-row parent test and repository package consequently failed.
- `TestWikiAssetRepairReducedSourceModelInputs/revoked` and `/revocation_rejoin`: asset_wiki_repair_test.go:317, unexpected `record not found`. The parent test and service package consequently failed.

Actual PG positives:

- Eight other 14k-row cases passed: chunks_delete, chunks_move, tag_fields, flags, indices_delete, indices_move, indices_enabled, indices_tag. The large-row suite as a whole FAILED.
- Late-batch rollback: chunks_delete, indices_move, chunks_delete_cancel and their parent test PASSED. Knowledge/empty callback-contract test PASSED.
- Exact source chunk lock-order/revocation, parent lease savepoint rollback/transaction-owner binding/sibling writer, ordinary callback-vs-trash/routing race/attempt identity, and workspace snapshot lock-order/guards PASSED. Complete terminal events are preserved in the JSON receipt.

Frontend Docker image job PASSED, while its test/type-check/build job remained in progress. Actual Go lint remained in progress; detect-modules success is not lint acceptance. Personal MCP, Wiki and App jobs also remained in progress; no conclusions are inferred.

Method: actual job/step JSON plus completed safety log go-test events, using PR check-suite event transitions. Initial unsupported -R listener syntax was corrected once; live logs were unavailable before completion and fetched after completion. No unrelated workflow wait after safety PG and handler settled.

Prior rejected native/lint/Wiki/nil-proofCtx results remain historical failures. Root owns fixes, subsequent CI/native execution, deployment and main.

Immutable evidence:

- C:\Users\admin\AppData\Roaming\orca\chat-scratch\11cc3c3b8f17f7479ed865851a4a920c\d00c96357-ci-observer-20261215T193437Z-8abe6e5b-receipt.json
- C:\Users\admin\AppData\Roaming\orca\chat-scratch\11cc3c3b8f17f7479ed865851a4a920c\d00c96357-ci-observer-20261215T193437Z-8abe6e5b-states006.json
- C:\Users\admin\AppData\Roaming\orca\chat-scratch\11cc3c3b8f17f7479ed865851a4a920c\d00c96357-ci-observer-20261215T193437Z-8abe6e5b-case-events.json
- C:\Users\admin\AppData\Roaming\orca\chat-scratch\11cc3c3b8f17f7479ed865851a4a920c\d00c96357-ci-observer-20261215T193437Z-8abe6e5b-diagnosis.json
- C:\Users\admin\AppData\Roaming\orca\chat-scratch\11cc3c3b8f17f7479ed865851a4a920c\d00c96357-ci-observer-20261215T193437Z-8abe6e5b-event007.log
