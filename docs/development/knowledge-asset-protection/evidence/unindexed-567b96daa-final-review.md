# Independent Source Review: `DeleteUnindexedChunks` Owner Admission Before Body Hydration (`567b96daa` / `d46efd135`)

- **Task / Dispatch**: `task_39d277c0c84d` / `ctx_587b253b4d0b`
- **Reviewed Range**: `0b96ca58aadc5dc21b39493fc46accdcd8779c21..567b96daa0d768318301bacb6a18f8afa03187fe`, merged at `d46efd1356cb04c46856c824fed22114ca86de47` (plus note on `7625bc6aacb134ba2ef295577cfc9fff6106ac38` in the merge history).
- **Files Inspected**: `internal/application/repository/chunk.go` (`DeleteUnindexedChunks`), `internal/application/repository/asset_large_task_batch_test.go`, `internal/application/service/knowledge_faq_import.go:2420` (sole production caller), `internal/types/feishu_legacy_read.go` (`(*Chunk).AfterFind`), `internal/types/asset_task.go`, and `internal/application/service/wiki_ingest_batch.go:1627`.
- **Constraints honored**: Read-only; no repository edits, builds, vet/test runs, host/config/credential operations, or nested workers. Author JSON reports were not touched.
- **Runtime**: `NOT_RUN` (author reports local `go vet`/`gofumpt` PASS; PG/runtime `NOT_RUN` for `567b96daa`, unified `d46efd135` native rerun pending with root).
- **Model**: Session settings report `Gemini 4 Hydrogen (High)` (raw setting identifier `Gemini4Hydrogen`); no runtime model probe executed (`NOT_RUN`).
- **Approval**: No P0 approval granted; native PostgreSQL / `-race` / application execution remains with root.

---

## 1. Verdict

No **Critical**, **High**, **Medium**, or new **Low** defects were found in `567b96daa` (`DeleteUnindexedChunks` and `asset_large_task_batch_test.go`) or in `7625bc6aa`. The fix resolves the `d00c96357` failure where `DeleteUnindexedChunks` hydrated unapproved/foreign-KB chunk bodies prior to owner admission, while preserving transactional atomicity, PG row locking (`FOR UPDATE`), `AfterFind` / lifecycle read guards, partial chunk-proof isolation, and exact returned-chunk semantics.

---

## 2. Detailed Verification (`internal/application/repository/chunk.go:1279-1326`)

1. **Pre-admission PK discovery without body/metadata hydration (`:1285-1292`)**:
   - Inside a single outer transaction `r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error { ... })`, `DeleteUnindexedChunks` runs:
     `tx.Model(&types.Chunk{}).Where("tenant_id = ? AND knowledge_id = ? AND status = ?", tenantID, knowledgeID, types.ChunkStatusStored).Pluck("id", &ids)`
   - Scanning into `[]string` selects only `id` (no `content` or `metadata` columns) and does not invoke `(*types.Chunk).AfterFind`, avoiding hydration or guard failure on foreign-KB or unselected sibling chunks before admission.
   - If `ids` is empty, `WithAssetTaskRows` returns `nil` immediately (`asset_task.go:269-271`) and `DeleteUnindexedChunks` returns `nil, nil`.

2. **Same-transaction `WithAssetTaskRows` admission & 1,000-PK batching (`:1293-1320`)**:
   - `types.WithAssetTaskRows(ctx, tx, "chunks", "id", ids, ...)` executes inside `tx` (same SQL connection/transaction via GORM savepoint), acquiring `KB FOR UPDATE -> knowledges FOR UPDATE` (or verifying `CheckAssetWriteParentsHeld`), validating tenant/KB/move binding, `Proof.ChunkIDs` (partial-chunk proof isolation), and `checkAssetTaskResource` (`CheckAssetDocumentRead`), then dispatching disjoint `<= 1,000`-PK `allowed` batches.
   - Unselected same-KB siblings, foreign-tenant chunks, and foreign-KB chunks (e.g., `foreign-kb` sharing `tenant_id=1, knowledge_id='a'` in `assetLargeMutationFixture`) are filtered out before the callback runs.

3. **Guarded body hydration with `FOR UPDATE` only after admission (`:1295-1305`)**:
   - Within each 1,000-PK batch, `query` constrains `admitted.Where(types.AssetTaskRowPredicate(admitted, "chunks", allowed)).Where("tenant_id=? AND knowledge_id=? AND status=? AND id IN ?", ..., allowed)`, attaches `clause.Locking{Strength: "UPDATE"}` on `postgres`, and executes `query.Find(&chunks)`.
   - `Find(&chunks)` hydrates only admitted rows and runs both `assetLifecyclePlugin` (`Before("gorm:query")`) and `(*types.Chunk).AfterFind` (`CheckLegacySourceRead`). Any read-guard denial aborts and rolls back `tx`, returning `(nil, err)`.

4. **Exact loaded-PK deletion, aggregation, and rollback (`:1306-1325`)**:
   - `loaded` collects the exact `chunk.ID`s returned by `Find(&chunks)` (`<= 1,000` rows, `<= 6,003` bind params), and `Delete(&types.Chunk{})` applies `AssetTaskRowPredicate(admitted, "chunks", loaded)` plus `(tenant_id, knowledge_id, status, id IN loaded)`.
   - Thus `DeleteUnindexedChunks` can never delete a chunk whose body was excluded by query/read guards or omit a chunk whose body is returned.
   - `deleted = append(deleted, chunks...)` executes only after `Delete` succeeds, aggregates across all 1,000-PK batches without duplicates or drops, and is discarded (`return nil, err`) if any later batch or context cancellation rolls back `tx`.
   - Sole production caller (`internal/application/service/knowledge_faq_import.go:2420-2446`) consumes `chunksDeleted` to clean up vectors via `DeleteByChunkIDList`; move authority, source sensitivity, and partial-proof constraints are unweakened.

5. **Out-of-band note on `7625bc6aa`**:
   - `internal/application/service/wiki_ingest_batch.go:1627` updates `processWikiFinalize` preflight from `WikiAssetRetentionActive` to `WikiAssetGenerationProofRequired`, aligning preflight with persisted source proof requirements with no authority broadening.

---

## 3. Regression Test Review (`internal/application/repository/asset_large_task_batch_test.go`, Runtime `NOT_RUN`)

- **`TestAssetLargeDocumentMutationsBoundOwnerPredicatesAndKeepSiblings`** (`:75-79,123-163`): Asserts all 14,000 returned `chunks` have `Content == "bulk"` and exact aggregate ID match while `unselected`, `foreign-tenant`, and `foreign-kb` remain untouched.
- **`TestAssetLargeMutationLateBatchFailureRollsBackAllEarlierWrites`** (`:154-220`): Adds `"unindexed"` to the late batch-2 failure test, asserting `deleted == nil`, `calls == 2`, `firstAffected > 0`, and full rollback of all 14,000 chunks.
- **`TestAssetUnindexedCleanupPreservesHydrationGuardFailure`** (`:245-266`): Uses an `After("gorm:after_query")` hook matching `*[]*types.Chunk` to verify `Pluck` does not trigger body guards, `Find(&chunks)` runs once on admitted chunk `"a"`, `ErrLegacySourceRestricted` rolls back cleanly (`deleted == nil`), and chunk `"a"` remains undeleted.
- Unchanged separate known Low item (outside `567b96daa`): outer `WithAssetTaskRows` selector `ids` remains unchunked for `> 65,535` row-keyed inputs.
