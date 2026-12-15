# Independent review: asset task batch generation proof and index-delete fencing

- Task: `task_c9a3cea8af0c` / dispatch `ctx_a2fba9d3943d`
- Implementer: Codex/root; this report is the separate-model static review.
- Range: `2dfd17fb42384b63abae228f4383f38f966f89e3..2a58b624575f0941978bc8c4955bc78b7f03bb91` (15 files, +1610/-160), inspected via `git show` at the exact SHA.
- Constraints honored: no repository edits, builds, installs, runtime execution, credentials, host operations, or nested workers. Dirty working files were not used.
- Runtime: `NOT_RUN`. All statements below are static source evidence unless marked as test code inspection.
- Model: harness-reported `deepseek-v4.1-flash`; independently observable actual model `UNKNOWN`.
- Approval: not a full P0 approval. Root owns native Linux/PostgreSQL/race/application execution.

## Findings

### A. High — `WithAssetTaskRows` returns selected column values, not row identities; embedding callbacks over-delete/over-update shared identifiers

`internal/types/asset_task.go:274-285` selects `r.<column> AS id` for embeddings, `:377` appends that value to `allowed`, and `:385` passes it to the callback despite the contract at `:259` that callbacks constrain writes to the exact returned row identities. Callers then batch-delete or update on the non-unique value:

- `internal/application/repository/retriever/postgres/repository.go:265-268` `DeleteByChunkIDList`: `chunk_id IN ?`
- `:282-285` `DeleteBySourceIDList`: `source_id IN ?`
- `:296-299` `DeleteByKnowledgeIDList`: `knowledge_id IN ?`
- `:1036-1088` `BatchUpdateChunkEnabledStatus`: `chunk_id IN enabled/disabledChunkIDs`
- `:1106-1135` `BatchUpdateChunkTagID`: `chunk_id IN chunkIDs`
- `internal/application/repository/retriever/postgres/move.go:24-27`: `knowledge_base_id=? AND knowledge_id IN ?`

Multiple embeddings rows legitimately share one identifier: the unique key is `(source_id,source_type)` (`postgres/repository.go:91-97`, `postgres/structs.go:18-22`), with `Chunk=0, Passage=1, Summary=2` (`internal/types/embedding.go:6-10`); generated questions share `chunk_id` (`internal/application/service/knowledge_process.go:2623-2625`) and FAQ similar questions share `chunk_id` (`knowledge_faq.go:1995-2000`), and the embeddings table has no `tenant_id` (`postgres/structs.go:14-30`). Once one admitted row passes proof/chunk filtering, the callback touches every row carrying that value — including rows skipped as stale/wrong-generation, rows of a different knowledge/KB or source type, and for `DeleteBySourceIDList`/`DeleteByKnowledgeIDList` (no tenant predicate) rows of another tenant sharing the identifier.

Minimal fix: select and return exact primary keys (`r.id` for embeddings, or `(source_id,source_type)`), constrain each callback with those keys, and derive tenant/KB predicates from the joined parent. Add a PostgreSQL test with two embedding rows sharing `source_id`/`chunk_id`/`knowledge_id` across source types and tenants.

### B. High — chunk `knowledge_id` helper returns the document ID, so partial chunk proof deletes/moves all chunks of a document

- `internal/application/repository/chunk.go:1050-1062` `DeleteChunksByKnowledgeID`: calls `WithAssetTaskRows(..., "chunks", "knowledge_id", ...)`, callback deletes `WHERE tenant_id=? AND knowledge_id IN ?` using `allowed`.
- `:1094-1106` `DeleteByKnowledgeList`: same pattern.
- `:1109-1126` `MoveChunksByKnowledgeID`: strict proof check then callback updates `knowledge_base_id=targetKB, tag_id="" WHERE tenant_id=? AND knowledge_id IN ?` on `allowed`.

For the `knowledge_id` column the helper selects `r.knowledge_id AS id` and applies the proof `ChunkIDs` filter at `internal/types/asset_task.go:367-370`; if one chunk of the document is admitted, `allowed` holds the knowledge ID and the callback affects all chunks of that document, including unapproved ones. This breaks the exact-chunk ownership contract whenever a proof carries a chunk subset (e.g. tag snapshot proof later reused, or any admitted partial proof).

Minimal fix: have the helper return the selected row primary key (for chunks `r.id`) so callbacks use `WHERE tenant_id=? AND id IN ?`; alternatively resolve exact chunk IDs first and pass those IDs. Add a test with a proof containing one of two chunks proving only that chunk is deleted or moved.

### C. Medium — `ProcessKnowledgeListReparse` removed whole-batch preflight; later invalid item leaves earlier item destructively cleaned

- `internal/application/service/knowledge_process.go:5330-5381`: the old single `reparseTaskScope(ctx, payload)` for the whole batch was replaced by per-item `reparseTaskScope` inside `runKnowledgeListReparseSubmissions` (`:5361-5377`), immediately before `ReparseKnowledge(itemCtx, id, ...)`.
- `internal/application/service/knowledge_reparse_scope.go:31-32` still states the whole batch must be validated before any destructive submission; `reparseTaskScope` (`:33-88`) now validates only the current item.
- `ReparseKnowledge` -> `reparseKnowledge` performs `cleanupKnowledgeResources` at `knowledge_process.go:3112`, destroying existing vectors/chunks/graph/storage for the first item before the second item's validation can fail (e.g. item moving, KB binding changed, forbidden source protocol). `runKnowledgeListReparseSubmissions` (`:5388-5412`) then returns the partial failure wrapped with `asynq.SkipRetry`, so the batch is non-retryable with item 1 already cleaned and item 2 untouched.

Minimal fix: keep per-item `AssetTaskResourceContext` narrowing for execution, but validate all admitted items up front in one batch preflight loop before any `ReparseKnowledge` call. Add a mixed-batch test (second item invalid) asserting the first item is untouched.

### D. Medium — index-delete outbox recovery has no pagination and permanently pending poison rows starve later rows

- `internal/application/repository/asset_task.go:21-25` `PendingAssetIndexDispatches` uses `.Order("id").Limit(100)` only, no cursor/offset.
- `internal/application/service/knowledge_dispatch.go:486-519` `recoverAssetIndexDispatches` loads one page; on unmarshal error, tenant/key mismatch, or empty `Resources` it appends an error and `continue`s without completing, quarantining, or advancing past the row. Those rows stay `op="pending"` forever and reoccupy the first 100 positions.
- `internal/application/service/tag.go:526-529` `ProcessIndexDelete` returns `asynq.SkipRetry` for forbidden/not-found vector stores; the completion defer (`tag.go:480-489`) only completes when `result==nil`, so that path also leaves rows pending.

Minimal fix: paginate with a cursor (`id > after`) or a bounded scan that explicitly skips previously diagnosed permanent-invalid rows without letting them occupy the window forever, record a failure state for operator visibility, and preserve retryability of valid rows. Add a test with >100 pending rows plus a poison row.

### E. High — lock-order inversion: caller outer transactions hold document locks before the new KB-first helper (also answer to coordinator question b)

The new helper locks KBs first then documents (`internal/types/asset_task.go:316-324`: `knowledge_bases ... ORDER BY id FOR UPDATE`, then `knowledges ... FOR UPDATE`), matching Trash (`internal/assetlifecycle/recycle/store.go:161-163` KB `FOR UPDATE`, then `:349-362` `loadKnowledge` knowledges `FOR UPDATE`). However some callers' outer transactions already hold document locks first:

- Ordinary embedding path: `internal/application/service/knowledge_ordinary_embedding.go:235-240` installs `WithOrdinaryEmbeddingWrite` -> `internal/application/repository/ordinary_embedding.go:491-514` `WithWrite` opens a transaction; `ordinaryKnowledge` locks `knowledges FOR UPDATE` (`:158-160`) then `knowledge_bases FOR SHARE` (`:170-173`); then `write(tx)` -> `retriever/postgres/repository.go:229-231` `BatchSave` -> `saveExactDocumentVectors` -> `WithAssetTaskRows`. A concurrent Trash on the same document holds KB `FOR UPDATE` and waits for the knowledge row while the ordinary transaction holds the knowledge row and waits for KB `FOR UPDATE` — a genuine deadlock. The `FOR SHARE` -> `FOR UPDATE` upgrade in the same transaction also risks upgrade deadlock between concurrent holders.
- Exact-document path: `internal/types/exact_document_scope.go:83-92` calls `Commit` before the write; Feishu personal commit (`feishu_personal_exact_execution.go:48-100` -> `feishu_personal_recovery.go:626-651,738-778,964-1111`) locks resource/attempt `FOR UPDATE`, user/member/tenant `FOR SHARE`, KB `FOR SHARE`, and knows `FOR SHARE` before the helper requests KB `FOR UPDATE`.
- `UpdateChunks` exact path (`internal/application/repository/chunk.go:840-888`) calls `CheckExactDocumentCommit` and locks chunks `FOR UPDATE` before `updateChunksPostgres` -> helper.

Service move/delete paths inspected (`knowledge_clone_move.go:1058-1095,1155-1200,1317-1409`; `knowledge_delete.go:449-605`) do not hold one document-lock outer transaction across the repository helpers: `UpdateKnowledgeForTransfer` commits its own CAS transaction before subsequent helper calls, and cleanup lives in its own repository transactions. So the inversion is in the repository exact-document and ordinary-embedding wrappers, not those service flows.

Minimal fix: establish one documented global order (KB before knowledge) in all outer wrappers — lock `knowledge_bases` before `knowledges` in `ordinaryKnowledge`/`WithWrite` and in exact-document `Commit` where feasible, or make the helper's lock acquisition aware of already-held locks under that order. Add a native PostgreSQL concurrency test covering ordinary embedding + Trash on the same document and concurrent exact-document writers.

## Verified positives (static)

- Proof token isolation: private context keys prevent HTTP JSON forging; capture refuses to restamp an already-admitted batch (`internal/types/asset_task.go:135,168-173`; tested at `asset_task_generation_test.go:108-109`).
- Admission fail-closed: empty ids/chunks, proof-less chunk-only, empty KB, tenant/KB/ids mismatch, stale/not-visible rows are rejected or skipped (`types/asset_task.go:188-242`).
- Legacy generation-zero behavior: proof-less legacy ids get version from snapshot lifecycle (normally 0) and stale version-zero tasks fail closed; native PG first-trash test inserts lifecycle version 1/2 and verifies stale version-zero callback is never invoked (`types/asset_task_generation_test.go:166-221`).
- Actor vs execution tenant separated; `BindAssetMoveTask` preserves original operation, task, source/target KB, source ID, mode and proof version; move continuation checks original metadata via `assetTaskMoveMatches` (`types/asset_task.go:40-62,86-109`).
- Parent lock order of helper matches Trash KB-first, and absent lifecycle row is handled as version 0.
- Index-delete outbox: atomic insert of `task_pending_ops` row in the same transaction as tag chunk deletion (`chunk.go:1158-1174`), serialized proof carried in payload, deterministic `asynq.TaskID(DedupKey)`, re-admission at worker time without renewing proof (`tag.go:474-566`), refusal for legacy chunk-only.
- PostgreSQL upsert conflict `Where` predicate fences exact-document/batch updates (`postgres/repository.go:102-113`), `RowsAffected` mismatch rejects stale writes (`:170-178`).
- Tests exercise production repository paths on native PostgreSQL requiring `weknora_evaluation_dataset_test` and `public.halfvec` (`repository/asset_task_generation_test.go:15-62`), consistent with root's runner fixture update; application assertions unchanged in the reviewed range.
- Old destructive tasks remain isolated (`asset_composition.go`/router); no broad unrelated external-store/P1 scope introduced; existing external source authorization preserved.

## Test coverage gaps

- No test with multiple embedding rows sharing `source_id`/`chunk_id`/`knowledge_id` (would expose Finding A).
- No partial-chunk proof test for `DeleteChunksByKnowledgeID` / `DeleteByKnowledgeList` / `MoveChunksByKnowledgeID` (Finding B).
- No mixed reparse batch test where a later item fails validation (Finding C).
- No outbox recovery test for >100 pending rows, poison rows, or `SkipRetry` rows (Finding D).
- No ordinary/exact-document vs Trash concurrency test (Finding E); only the version-zero first-trash race test exists.
- `asset_index_task_test.go` is SQLite-only and stops at vector-store policy; it does not exercise outbox completion or recovery.

## Limits

Only the 15 changed files and directly necessary callers/guards were inspected. No build/test/runtime evidence was produced by this reviewer (`NOT_RUN`); PostgreSQL behavior above is derived from SQL lock/statement semantics in source. Not a full P0 approval.
