# Independent Source Review: Batched Exact Row Mutations (`a900ff535` / `f11b70f00`)

- **Task / Dispatch**: `task_fa8561dbf39d` / `ctx_838eef9baa5c`
- **Reviewed Diff**: `d1402812bbc5b80ef78b3c105e8e31c4d7e04e4a..a900ff5352b127542e045d4feb075a37b1be2a58`, verified against integrated commit `f11b70f00f77bb584bee2d7473bc1875162987da` (`git diff a900ff535..f11b70f00` touches none of the 4 reviewed files).
- **Changed Files (`a900ff535`)**:
  - `internal/types/asset_task.go`
  - `internal/application/repository/chunk.go`
  - `internal/application/repository/retriever/postgres/repository.go`
  - `internal/application/repository/asset_large_task_batch_test.go`
- **Constraints honored**: Read-only; no repository edits, builds, vet/test runs, host/config/credential operations, or nested workers.
- **Runtime**: `NOT_RUN` (native new tests `NOT_RUN`; coordinator reports last focused PG attempt was resource-blocked with 0 containers / 0 tests).
- **Model**: Session settings report `Gemini 4 Hydrogen (High)` (raw setting identifier `Gemini4Hydrogen`); no runtime model probe executed (`NOT_RUN`).
- **Approval**: No P0 approval granted; native PostgreSQL / `-race` / application execution remains with root.

---

## 1. Summary Verdict

No **Critical**, **High**, or **Medium** defects were found in `d1402812b..a900ff535` (or its integration at `f11b70f00`). Chunking `WithAssetTaskRows` callbacks into 1,000-PK batches within a single transaction closes the PostgreSQL `AssetTaskRowPredicate` bind-parameter explosion for large single-document and multi-row mutations while preserving single-transaction atomicity, parent/source/lifecycle lock lifetime, partial-proof isolation, multi-dimension/multi-`source_type` handling, and aggregation of returned IDs/rows across all 19 production callbacks. One **Low** operational threshold note remains for callers passing `> 65,535` selector IDs into the outer `WithAssetTaskRows` lookup.

---

## 2. Core Design Verification

1. **Same-Transaction Batching, Lock Lifetime, and Cancellation Rollback (`internal/types/asset_task.go:283-453`)**:
   - `WithAssetTaskRows` opens a single `db.WithContext(ctx).Transaction(func(tx *gorm.DB) error { ... })`, acquires `KB FOR UPDATE` -> `knowledges FOR UPDATE` (or verifies `CheckAssetWriteParentsHeld` `SHARE` + advisory marker), validates every row with `checkAssetTaskResource` / `CheckAssetDocumentRead` / `Proof.ChunkIDs`, and then runs `for start := 0; start < len(allowed); start += 1000` inside that same `tx` (`mutationBatchSize = 1000`).
   - All batches execute on the same SQL transaction/pool with parent/source/lifecycle locks continuously held until commit or rollback.
   - `table == "knowledges"` (e.g., `withAssetChunkInputs`, `saveExactDocumentVectors`) and `len(allowed) == 0` (empty selection) still invoke the callback **once** (`:438-441`).
   - `if err := ctx.Err(); err != nil { return err }` (`:443-445`) and any batch callback error abort the loop and roll back all earlier batches in `tx`.

2. **Raw `UpdateChunkFlagsBatch` & Returned-ID Aggregation (`internal/application/repository/chunk.go:1549-1620,1675-1691`)**:
   - `UpdateChunkFlagsBatch` (`:1549-1620`) now builds `setCases`, `clearCases`, `inPlaceholders`, and `args` inside the `WithAssetTaskRows` callback strictly from `allowed` (each 1,000-PK batch), returning early on `len(allowed) == 0` (`:1550-1552`, avoiding empty `IN ()` SQL) and reading `tx.Dialector.Name()` (`:1600`).
   - `UpdateChunkFieldsByTagID` (`:1678`) changed `admittedIDs = allowed` to `admittedIDs = append(admittedIDs, allowed...)`, preventing multi-batch overwrite.
   - `DeleteChunksByTagID` (`:1254`) and `DeleteUnindexedChunks` (`:1298-1306`) append per-batch `allowed` / `permitted` chunks without dropping or duplicating rows (`allowed` slices are disjoint PKs).

3. **PG Retriever Per-Batch `chunk_id` Scoping (`internal/application/repository/retriever/postgres/repository.go:1037-1151`)**:
   - `BatchUpdateChunkEnabledStatus` (`:1037-1095`) and `BatchUpdateChunkTagID` (`:1113-1151`) now pluck `chunk_id` via `Where(types.AssetTaskRowPredicate(locked, "embeddings", allowed))` inside each callback batch before building `enabledChunkIDs` / `disabledChunkIDs` / `tagGroups`.
   - This keeps `chunk_id IN ?` bounded to `<= 1,000` chunk IDs per batch while preserving updates across multiple legitimate `source_type`s and dimensions (even if rows for one `chunk_id` span multiple 1,000-PK batches, each batch updates only the exact `embeddings.id` rows in `allowed[start:end]`).

---

## 3. Audit of All 19 Production `WithAssetTaskRows` Callbacks

| # | Call Site | Table / Col | Per-Batch Behavior & Multi-Batch Safety | Max Per-Batch Bind Params (Guarded) |
| --- | --- | --- | --- | --- |
| 1 | `chunk.go:91` (`withAssetChunkInputs`) | `knowledges`/`id` | `table == "knowledges"` -> single callback; unchanged | `len(ids)` |
| 2 | `chunk.go:923` (`updateChunksPostgres`) | `chunks`/`id` | Outer `batch <= 1000` (`updateChunksBatchSize`); filters to `permitted` | `<= 11,000` |
| 3 | `chunk.go:1019` (`UpdateChunkFieldsByIDs`) | `chunks`/`id` | `len(allowed) <= 1000 < updateByIDsBatchSize (5000)`; stateless `Updates` | `<= 6,020` |
| 4 | `chunk.go:1042` (`DeleteChunk`) | `chunks`/`id` | Single ID; stateless `Delete` | `<= 7` |
| 5 | `chunk.go:1063` (`DeleteChunks`) | `chunks`/`id` | Outer batch `<= 5000`; inner `<= 1000` stateless `Delete` | `<= 6,001` |
| 6 | `chunk.go:1083` (`DeleteChunksByKnowledgeID`) | `chunks`/`knowledge_id` | Inner `<= 1000` stateless `Delete` | `<= 6,001` |
| 7 | `chunk.go:1128` (`DeleteByKnowledgeList`) | `chunks`/`knowledge_id` | Inner `<= 1000` stateless `Delete` | `<= 6,001` |
| 8 | `chunk.go:1148` (`MoveChunksByKnowledgeID`) | `chunks`/`knowledge_id` | Inner `<= 1000` stateless `Updates` | `<= 6,003` |
| 9 | `chunk.go:1249` (`DeleteChunksByTagID`) | `chunks`/`id` | Outer batch `<= 1000`; `deleted = append(deleted, allowed...)` | `<= 6,001` |
| 10 | `chunk.go:1296` (`DeleteUnindexedChunks`) | `chunks`/`id` | Appends `permitted` batch chunks to `deleted`; stateless `Delete` | `<= 6,003` |
| 11 | `chunk.go:1549` (`UpdateChunkFlagsBatch`) | `chunks`/`id` | Per-batch `CASE`/`IN` built from `allowed`; handles empty `setFlags`/`clearFlags`/`allowed` | `<= 10,002` |
| 12 | `chunk.go:1676` (`UpdateChunkFieldsByTagID`) | `chunks`/`id` | `admittedIDs = append(admittedIDs, allowed...)`; stateless `Updates` | `<= 6,006` |
| 13 | `postgres/move.go:24` (`MoveKnowledgeIndices`) | `embeddings`/`knowledge_id` | Inner `<= 1000` stateless `Updates` | `<= 7,004` |
| 14 | `postgres/repository.go:120` (`saveExactDocumentVectors`) | `knowledges`/`id` | `table == "knowledges"` -> single callback; unchanged | `len(ids)` |
| 15 | `postgres/repository.go:266` (`DeleteByChunkIDList`) | `embeddings`/`chunk_id` | Inner `<= 1000` stateless `Delete` | `<= 7,000` |
| 16 | `postgres/repository.go:283` (`DeleteBySourceIDList`) | `embeddings`/`source_id` | Inner `<= 1000` stateless `Delete` | `<= 7,000` |
| 17 | `postgres/repository.go:297` (`DeleteByKnowledgeIDList`) | `embeddings`/`knowledge_id` | Inner `<= 1000` stateless `Delete` | `<= 7,000` |
| 18 | `postgres/repository.go:1037` (`BatchUpdateChunkEnabledStatus`) | `embeddings`/`chunk_id` | Per-batch `Pluck("chunk_id")` + `Update` bounded by `AssetTaskRowPredicate` | `<= 8,000` |
| 19 | `postgres/repository.go:1113` (`BatchUpdateChunkTagID`) | `embeddings`/`chunk_id` | Per-batch `Pluck("chunk_id")` + `Update` per `tagID` bounded by `AssetTaskRowPredicate` | `<= 8,000` |

---

## 4. Input Parameter Thresholds & Remaining Low Observation

- **Low — Outer `WithAssetTaskRows` input selector `ids` (> 65,535 IDs)**:
  - `WithAssetTaskRows` bounds per-callback mutation predicates to `<= 1,000` PKs (`<= 11,000` bind params), which completely fixes expansion of one or a few `knowledge_id`s into tens of thousands of chunks/embeddings (e.g., `14,000` rows in tests).
  - However, the initial `SELECT ... WHERE r.<column> IN ?` (`asset_task.go:296`) and `parents` lookup (`:356`) still bind `len(ids)` / `len(docIDs)` in one query. For row-keyed methods without outer caller chunking (`UpdateChunkFieldsByIDs`, `UpdateChunkFlagsBatch`, `UpdateChunkFieldsByTagID`, `DeleteUnindexedChunks`, `DeleteByChunkIDList`, `DeleteBySourceIDList`, `BatchUpdateChunkEnabledStatus`, `BatchUpdateChunkTagID`) or `> 65,535` document IDs (`DeleteByKnowledgeList`, `DeleteByKnowledgeIDList`), inputs exceeding PostgreSQL's `65,535` bind-parameter limit (or SQLite's parameter limit) would still fail at the initial `SELECT` rather than batching the input slice.
  - Also, when `!AssetLifecycleGuardsEnabled(db)` (`asset_task.go:272-282`), `UpdateChunkFlagsBatch` still runs unbatched (`6*N + 2` params on PG if guards are off).

---

## 5. New Regression Tests (`internal/application/repository/asset_large_task_batch_test.go`, Runtime `NOT_RUN`)

- **`TestAssetLargeDocumentMutationsBoundOwnerPredicatesAndKeepSiblings`** (`:57-165`): Exercises 14,000 chunks + 14,001 legitimate embeddings (including `source_type=2`, `dimension=3`, `public.halfvec`) + unselected same-doc/same-KB, foreign-tenant, and foreign-KB siblings across 9 bulk operations (`chunks_delete`, `chunks_move`, `unindexed`, `tag_fields`, `flags`, `indices_delete`, `indices_move`, `indices_enabled`, `indices_tag`), verifying exact affected counts, returned ID aggregation (`ElementsMatch`), and zero protected-sibling mutations.
- **`TestAssetLargeMutationLateBatchFailureRollsBackAllEarlierWrites`** (`:167-220`): Exercises batch-2 failure on `chunks_delete` and `indices_move` plus mid-loop context cancellation (`chunks_delete_cancel`) after batch 1 commits `firstAffected > 0` rows, asserting atomic rollback of all 14,000 chunks / 14,001 embeddings.
- **`TestAssetTaskMutationBatchingPreservesKnowledgeAndEmptyCallbackContracts`** (`:222-251`): Verifies `knowledges` receives all 1,001 docs in one callback, missing-row chunk query invokes one empty no-op callback, and `nil` selectors invoke zero callbacks.
