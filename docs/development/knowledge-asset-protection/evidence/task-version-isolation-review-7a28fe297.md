# Independent P0 Architecture Review: Durable Task Version Isolation (`verify_task_fence`)

- **Repository / Commit**: `E:/AIData/orca/WeKnora/企业知识资产删除保护` @ `7a28fe297064b11c9ca3de10ab28953812afc663` (committed objects only via `git show`/`git grep`; no uncommitted state read; no edits)
- **Task / Dispatch**: `task_174f5c63db3f` / `ctx_8144354bf189` (Coordinator `orca_session_id:8a1bebc5-1d5c-4537-9eaf-f2e812aef174`)
- **Reviewer**: Antigravity Orca Worker (read-only). Actual model ID: **UNKNOWN** (not verified; no config inspection performed).
- **Runtime Tests**: **NOT_RUN** (static architecture & source inspection only). Full P0 approval remains outside this review.

---

## 1. Verdict (Accept / Reject)

- **Narrow compensation redesign (`verify_task_fence` replacing `cancel_tasks` / Redis `TaskInspector` calls)**: **CONDITIONAL ACCEPT** as the outbox/compensation mechanism—provided it uses the **active `tx`** (not `r.db`) to avoid SQLite `SetMaxOpenConns(1)` deadlock, fails closed if `AssetLifecycleGuardsEnabled(tx)` is false, and uses a bounded detached context for failure metadata. Removing `CancelTasksForKnowledge` and `HasQueuedTasksForKnowledge` from `confirmAssetTaskCancellation` **eliminates the verified F1–F4 SQL/Redis cancellation race**.
- **Relying solely on current version isolation without queue deletion (full alternative #1–#4)**: **REJECT AS-IS** for P0 sign-off until the concrete runtime regressions and uncovered stale-task/publication gaps below are closed. Dropping queue deletion leaves old queued and in-flight jobs alive, and committed `7a28fe297` currently has **2 normal-processing regressions for restored assets** and **6 uncovered stale-task / in-flight publication paths**.

---

## 2. Verification of Narrow `verify_task_fence` Compensation (Findings F1–F4)

1. **Elimination of F1–F3**: Replacing `inspector.CancelTasksForKnowledge` + `inspector.HasQueuedTasksForKnowledge` (`asset_lifecycle_cancellation.go:129-143`) with a short SQL-only transaction removes all external Redis/Asynq I/O under `knowledge_bases FOR UPDATE` (`:100-108`). Dropped SQL connections can no longer leave a live `TaskInspector` deleting restored-generation (`V+2`) tasks (`F1`), Asynq `Inspector` cannot block DB locks/SQLite single connection/housekeeping sweeps (`F2`), and non-snapshot probe false negatives (`F3`) are eliminated.
2. **F4 Fix**: `drainAssetTaskCancellations` (`:47-54`) currently passes request `ctx` to `db.WithContext(ctx)` when updating `fail_count`/`claimed_at`. Switching that update to `context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)` and matching `op IN ('trash','cancel_tasks','verify_task_fence')` closes `F4`.
3. **Critical SQLite Deadlock Trap**: `knowledgeRepository.AssetTaskContext` (`internal/application/repository/asset_task.go:45,59,68`) queries `r.db`, NOT a caller `tx`. On SQLite (`SetMaxOpenConns(1)`, `internal/container/container.go:1035`), calling `repo.AssetTaskContext` inside `db.Transaction(func(tx *gorm.DB) ...)` will deadlock waiting for the sole connection held by `tx`. The verification tx must run `repository.NewKnowledgeRepository(tx).AssetTaskContext(...)` (which inherits `assetLifecyclePlugin` from `s.db`).
4. **What `verify_task_fence` proves vs. does not prove**:
   - When `life.State == Trashed && life.Version == target.Version`, `AssetTaskContext(..., target.Version-1)` returns `ErrAssetNotVisible` (and when restored to `life.Version > target.Version`, returns `ErrAssetTaskSuperseded` if active or `ErrAssetNotVisible` if re-trashed).
   - Must explicitly check `installed == true` (`AssetLifecycleGuardsEnabled(tx)`); if `false` or `err == nil`, **fail closed** (leave intent pending).
   - Confirming `task_fence_confirmed` (or `tasks_superseded` when `life.Version > target.Version`) proves only persisted DB version isolation, **never** queue absence, middleware wiring, or Wiki hold resolution.
5. **Outbox/Hold Isolation Verified**: All non-test `task_pending_ops` consumers in `internal/` filter by `task_type`/`scope`/`op` (`task_queue.go`, `reset_pending_tasks.go:144-160`, `knowledge_housekeeping.go`); `knowledge_asset_wiki_holds` (`asset_wiki_reconcile.go`) and `knowledge_sync_suppressions` (`asset_source_write.go`) remain independent and untouched.

---

## 3. Regressions & Uncovered Stale Task / Publication Paths (Source Evidence)

### A. Normal Job Processing Regressions for Restored Assets (`version >= 2`)

1. **`OrdinaryEmbedding` outbox omits `StampAssetTask` (`internal/application/service/knowledge_ordinary_embedding.go:88-120`)**
   - `deferOrdinaryEmbedding` builds `OrdinaryEmbeddingPlan.Task` (`types.DocumentProcessPayload`) and `publishOrdinaryEmbedding` marshals `plan.Task` without calling `types.StampAssetTask(ctx, ...)`.
   - For any restored document (`version >= 2`) with `>= 1000` chunks, `LifecycleVersion` remains `0`; `withAssetTaskFence` (`router/asset_task.go:72-77`) rejects `TypeDocumentProcess` with `ErrAssetTaskSuperseded` (`return nil`), silently acking and stranding the embedding outbox.
2. **`publishDurablePostProcess` omits `StampAssetTask` (`internal/application/service/knowledge_dispatch.go:314-333`)**
   - Builds `types.KnowledgePostProcessPayload` from `parent` without copying `parent.AssetTaskContext` or calling `types.StampAssetTask`. Restored documents (`version >= 2`) on the durable dispatch path have `LifecycleVersion == 0` and are silently dropped at `withAssetTaskFence`, stranding the document in `processing`.

*(Verified OK on normal paths: HTTP requests get `WithLegacyReadScope` via `legacyReadScopeMiddleware` (`router/router.go:108`, `router/feishu_legacy_response.go:50`); `Knowledge.AfterFind` (`types/feishu_legacy_read.go:302-304`) calls `CheckLegacySourceRead` → `CheckAssetDocumentRead` (`types/asset_lifecycle_read.go:205-248`) to populate `assetVersions[id]` before `StampAssetTask` in `ReparseKnowledge`, `UpdateManualKnowledge`, and `RequestKnowledgeSummaryRefresh`. Subtasks enqueued from workers inherit `AssetTaskFence(ctx)` installed by `withAssetTaskFence` in both `RunAsynqServer` (`router/task.go:288-293`) and `RegisterSyncHandlers` (`router/sync_task.go:38-42`).)*

### B. Uncovered Stale Publication, Index Mutation & Identity Paths

1. **In-flight jobs admitted before `Trash` bypass fences on external vector stores, Neo4j, SQLite `lite_embeddings`, and Postgres raw SQL**:
   - `withAssetTaskFence` validates `AssetTaskContext` once at dequeue (`router/asset_task.go:72`). `assetLifecyclePlugin` write callback (`types/asset_lifecycle_read.go:106-123`) only intercepts GORM `Create`/`Update`/`Delete` callbacks where `table` is `knowledges`, `chunks`, `wiki_pages`, or `strings.HasPrefix(table, "embeddings")`.
   - **External vector stores (`BatchIndex`, `DeleteByChunkIDList`, `DeleteByKnowledgeIDList`, `DeleteBySourceIDList`, `MoveKnowledgeIndices`)**: `qdrant`, `milvus`, `elasticsearch/v7|v8`, `opensearch`, `doris`, `tencentvectordb`, `weaviate` perform direct SDK/HTTP writes without checking `AssetTaskFence` or `CheckAssetDocumentRead`.
   - **SQLite `lite_embeddings` (`retriever/sqlite/repository.go:180-290`)**: `assetQueryScope` lists `"lite_embeddings"` (`types/asset_query_scope.go:61`), **but** `assetLifecyclePlugin` `write` checks `!strings.HasPrefix(table, "embeddings")` (`asset_lifecycle_read.go:114`), so `lite_embeddings` is **skipped**; `vec_embeddings_*` and `lite_embeddings_fts` also use `tx.Exec`.
   - **Postgres raw SQL chunk updates**: `updateChunksPostgres` (`repository/chunk.go:794-820`) and `UpdateChunkFlagsBatch` (`chunk.go:1330-1356`) use `Exec`, bypassing GORM `Update` callbacks.
   - **Non-locking write callback TOCTOU**: `assetLifecyclePlugin` `write` (`asset_lifecycle_read.go:117`) calls `CheckAssetDocumentRead(tx.Session(&gorm.Session{NewDB: true}), id, "")` without locking `knowledge_asset_lifecycles`, leaving a race window with an in-flight `Trash`.
   - **Neo4j graph (`extract.go:373-376`)**: `ChunkExtractService.Handle` calls `s.graphEngine.AddGraph` without checking `AssetTaskFence` after the LLM extraction call (`GetChunkByID` at `:361` does not reject a newly restored `V+2` asset).
2. **`TypeIndexDelete` is completely unfenced (`router/asset_task.go:27-37`, `service/tag.go:425-490`)**:
   - Not in `withAssetTaskFence` `switch`; `IndexDeletePayload` (`types/task.go:572-584`) has only `ChunkIDs` and `KnowledgeBaseID` (no `KnowledgeID`, no `LifecycleVersion`). A pre-trash `TypeIndexDelete` delivered after Trash → Restore (which keeps the same `ChunkIDs`) deletes live vectors of the restored asset.
3. **Batch / KB-scoped tasks with empty `KnowledgeID` bypass `AssetTaskFence` (`repository/asset_task.go:54-56`)**:
   - `TypeKnowledgeListReparse` and `TypeKnowledgeMove` carry `KnowledgeIDs []string` with `KnowledgeID == ""`, so `AssetTaskContext` returns `WithLegacyReadScope(ctx), true, nil` without installing `AssetTaskFence`. A pre-trash batch reparse or move delivered after Trash → Restore still executes against the restored generation. (`TypeKnowledgeListDelete` and `TypeKBDelete` are safely blocked by `IsolateAssetDestructiveTask` at `router/asset_task.go:18-26` + `CheckAssetDestructiveTask`).
   - `TypeKBClone` is absent from `withAssetTaskFence` `switch` (safe for currently trashed docs via read filters, unfenced across Trash→Restore).
   - `TypeDataSourceSync`, `TypeWikiIngest`/`TypeWikiPageRefresh`/`TypeWikiFinalize`, `TypeKnowledgeBaseProfile` have `KnowledgeID == ""` on automatic/KB-wide runs and rely on their own durable gates (`CheckAssetSourceWrite`, `knowledge_asset_wiki_holds`/`CheckAssetWikiPageRead`, `ListKnowledgeProfileRows` → `CheckAssetDocumentRead`).
4. **Final-retry dead-letter callback can mark a restored active doc `failed` (`router/task.go:370-450`)**:
   - `withAssetTaskFence` swallows `ErrAssetTaskSuperseded`/`ErrAssetNotVisible` only at entry (`asset_task.go:74-77`), not when returned mid-run by `next(guarded, task)`. If an in-flight old task on its final retry fails after Trash → Restore while `Attempt == 0` or `LatestAttempt <= probe.Attempt`, `newDeadLetterKnowledgeFailer` (`task.go:405-445`) can flip the restored active row to `ParseStatusFailed` if it is in `pending`/`processing`/`finalizing`.
5. **Source-triggered trash scope (`service/asset_source_lifecycle.go:178-252`)**:
   - `retainSourceAsset` does not insert a `verify_task_fence` outbox row (unlike HTTP `Trash`); source-triggered trash relies only on runtime `withAssetTaskFence` + `knowledge_sync_suppressions`. Confirm if out-of-scope or add outbox insert.

---

## 4. Minimal Required Code & Test Changes

1. **Outbox & `verify_task_fence` (`asset_lifecycle.go`, `asset_lifecycle_cancellation.go`, `knowledge_housekeeping.go`)**:
   - Emit `Op: "verify_task_fence"` on Trash; consume `op IN ('trash','cancel_tasks','verify_task_fence')`; remove `inspector` dependency from `confirmAssetTaskCancellation`.
   - Inside the short tx: validate payload/record/KB/document/monotonic `life.Version >= target.Version`, instantiate tx-bound repo `repository.NewKnowledgeRepository(tx)`, call `AssetTaskContext(txCtx, op.TenantID, target.KnowledgeID, "", target.Version-1)`, require `installed == true` and `errors.Is(err, ErrAssetNotVisible) || errors.Is(err, ErrAssetTaskSuperseded)`, then record `task_fence_confirmed` (when `Trashed && Version == target.Version`) or `tasks_superseded` (when `Version > target.Version`).
   - Use bounded `context.WithoutCancel(ctx)` (5s timeout) for `fail_count`/`claimed_at` error marking.
2. **Fix restored-asset stamping regressions**:
   - Call `types.StampAssetTask(ctx, &plan.Task)` in `deferOrdinaryEmbedding` (`knowledge_ordinary_embedding.go:88`) and `publishOrdinaryEmbedding` (or preserve `LifecycleVersion`), and copy/stamp `AssetTaskContext` in `publishDurablePostProcess` (`knowledge_dispatch.go:319`).
3. **Close uncovered stale publication / mutation gaps**:
   - **Fence pre-publication & in-flight writes**: Check `AssetTaskFence` / `CheckAssetDocumentRead` (ideally under a tx lock or version check) right before external `BatchIndex`, `DeleteBy*`, `MoveKnowledgeIndices`, and `AddGraph`, and include `"lite_embeddings"` in `assetLifecyclePlugin` `write` (`asset_lifecycle_read.go:114`) plus explicit fence checks in `updateChunksPostgres` and `UpdateChunkFlagsBatch` (`chunk.go`).
   - **Dead-letter & handler return fence**: In `withAssetTaskFence`, convert `ErrAssetNotVisible`/`ErrAssetTaskSuperseded` returned by `next` to `nil` (or `asynq.SkipRetry` excluded from `newDeadLetterKnowledgeFailer` — note `task.go:381` already skips `asynq.SkipRetry`!).
   - **Stamp/fence `TypeIndexDelete` and per-ID batch tasks**: Either carry `(KnowledgeID, LifecycleVersion)` / chunk-version map on `IndexDeletePayload` and `KnowledgeListReparsePayload`/`KnowledgeMovePayload`, or reject/recheck per item before execution.

---

## 5. Required Real PostgreSQL / Redis / Worker-Restart Acceptance Cases

1. **Real Postgres + SQLite connection-loss & concurrent Restore race**: Terminate/kill Postgres session or simulate connection drop mid-`verify_task_fence` while `Restore` advances asset from `V=1` to `V=2/3` and enqueues new tasks (`V=2/3`); verify zero Redis calls, `V=2/3` tasks execute normally, `V=0` legacy task is rejected (`task_fence_confirmed` / `tasks_superseded` accurate), and SQLite `MaxOpenConns(1)` does not deadlock.
2. **Restored-asset (`version >= 2`) normal pipeline E2E**: Trash → Restore → reparse `<1000` chunks, `>=1000` chunks (`OrdinaryEmbedding`), durable dispatch (`publishDurablePostProcess`), multimodal images, summary, question, graph, and Wiki; verify all stages complete without `ErrAssetTaskSuperseded` stranding.
3. **In-flight pre-Trash task race across Redis/Postgres/External Vector Store**: Start `ProcessDocument` / `ImageMultimodal` / `ExtractChunk` / `DataTableSummary` at `V=0`, pause before `CreateChunks`/`BatchIndex`/`AddGraph`/`UpdateKnowledge`, execute `Trash` (`V=1`) and optionally `Restore` (`V=2`), resume worker; verify zero stale chunks, vectors, graph nodes, or `ParseStatusFailed` overwrite on `V=2`.
4. **Delayed `TypeIndexDelete` & `TypeKnowledgeListReparse` / `TypeKnowledgeMove` across Trash→Restore**: Enqueue before Trash, execute after Restore (`V=2`); verify live vectors are not deleted and restored doc is not reparsed/moved by stale batch task.
5. **Worker restart / Redis outage / HTTP disconnect**: Kill worker mid-`verify_task_fence`, disconnect HTTP client while `confirm` fails (e.g. simulated DB failure), verify `fail_count`/`claimed_at` backoff persists, housekeeping drains on restart, and `knowledge_asset_wiki_holds` / `knowledge_sync_suppressions` remain intact.
