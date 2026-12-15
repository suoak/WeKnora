# Wiki P0 独立只读复核报告（42145cfe6..9e5467bf4 / 集成 2e6034e83 / HEAD f11b70f00）

- **复核范围**:
  - 增量提交：`42145cfe6..9e5467bf4`（`c29a4808e`、`05c09c97a`、`aa7fac3ce`、`9e5467bf4`）
  - 集成合入：`2e6034e83`（已核实 `git diff 42145cfe6..9e5467bf4` 与 `git diff 489b6604e..2e6034e83` 差异行数为 `0`）
  - 当前 `HEAD`：`f11b70f00f77bb584bee2d7473bc1875162987da`（`2e6034e83..f11b70f00` 仅合入 `a900ff535`，未改动任何 Wiki 文件）
- **历史基线证据声明**:
  - 旧 `4b9c18b57` 原生运行结果为 **993 PASS / 14 FAIL / 0 SKIP**（`docs/development/knowledge-asset-protection/evidence/application-test-host-4b9c18b57-attempt-1.json`、`application-test-cases-4b9c18b57.json`）且存在 3 项远端 CI FAIL（P0 安全、Personal MCP 相关包、Wiki 恢复）及 GoLint FAIL，**继续予以拒绝**。
  - 当前新提交（`9e5467bf4` / `2e6034e83` / `f11b70f00`）的运行态测试、完整 `golangci-lint` 与应用构建均处于 **NOT_RUN**；本次仅为纯静态只读复核，**不授予全局 P0 批准**。
- **评审约束遵守**: 未编辑任何源码、未安装依赖、未运行构建/测试、未读取凭据、未触碰宿主机、未拉起子代理。
- **实际模型元数据**: `Gemini 4 Hydrogen (High)`。

---

## 一、前次 6 项缺陷及已知失败根因的逐项核验结论

### 1. [已静态关闭] `lockAssetWikiRepair` 规范锁序（`aa7fac3ce`）
- **核验位置**: `internal/application/repository/asset_wiki_repair.go:293-341`、回归测试 `internal/application/repository/asset_wiki_lock_order_test.go:13-80`。
- **实际实现**: `lockAssetWikiRepair` 现依次锁定：
  1. `data_sources` `FOR UPDATE`（`WHERE tenant_id=? AND knowledge_base_id=? ORDER BY id`，line 306-314）
  2. `feishu_legacy_resources` `FOR UPDATE`（`WHERE tenant_id=? AND knowledge_base_id=? ORDER BY id`，line 315-323）
  3. `knowledge_bases` `FOR UPDATE`（`WHERE id=? AND tenant_id=?`，line 325-328）
  4. `document_access_epochs` `FOR UPDATE`（`WHERE knowledge_id IN ? ORDER BY knowledge_id`，line 335-340）
  5. 随后由 `replacePreservedWikiPage` 锁定 `wiki_pages` `FOR UPDATE`（`wiki_preserving_generation.go:258`）。
  - 同时在第 299-301 行增加 `if p == nil || p.Tenant == 0 || p.KB == "" || len(p.Sources) == 0 { return ErrWikiMCPUnverified }` 防御。
- **并发与可达逆转核验**:
  - 与 `FeishuLegacyStore.Publish`（`feishu_legacy_atomic.go:210, 645, 865, 1052`：`data_sources` UPDATE -> `feishu_legacy_resources` UPDATE -> `feishu_legacy_attempts` UPDATE -> `knowledge_bases` SHARE/UPDATE -> `knowledges` UPDATE -> `document_access_epochs` 触发器）及 `CheckOrdinarySink`/`PromoteOrdinarySink`（`datasource_sink.go:199, 210`：`data_sources` UPDATE -> `knowledge_bases` UPDATE）完全同序。
  - `AssetLifecycleService.Trash`/`Restore`（`lockAssetOperation`，`asset_lifecycle.go:271`）与 `recycle` 不锁定 `data_sources`、`feishu_legacy_resources` 或 `document_access_epochs`，且 `knowledge_bases` 锁先于 `wiki_pages`（`ReconcileRestoredAssetWiki`），不构成逆转。
  - `PrepareWikiRegeneration`（`wiki_regeneration.go:51-178`）先锁 `knowledge_bases` `FOR UPDATE`，与 `lockAssetWikiRepair` 在 `knowledge_bases` 串行化。
  - `commitExactPersonalDocument`（`feishu_personal_exact_execution.go:48-105` -> `HoldExactDocumentAssetParents`）不锁定 `data_sources`、`feishu_legacy_resources`、`document_access_epochs` 或 `wiki_pages`。
  - `beforeWikiMCPMutation`（`wiki_mcp_provenance.go:123-137`）仍为无锁 `SELECT`。
- **结论**: **已关闭**；PG 实际阻塞行为由新增 `TestAssetWikiRepairConnectorLockOrderPostgres` 覆盖（待隔离 PG 运行）。

### 2. [已静态关闭] `QueueAssetWikiRepairs` 去除全库 2048 文档门控（`aa7fac3ce` + `9e5467bf4`）
- **核验位置**: `internal/application/repository/asset_wiki_repair.go:556-636`、`internal/application/repository/wiki_document_selection.go:593-618`、回归测试 `internal/application/repository/asset_wiki_repair_test.go:257-307`。
- **实际实现**:
  - `QueueAssetWikiRepairs` 先在 `ctx.Err()` 后直接查询 `knowledge_asset_wiki_holds` 关联的未软删受影响页面（`LIMIT wikiMCPMaxPages+1`），`len(pages) == 0 || len(pages) > wikiMCPMaxPages` 时直接 `return ctx.Err()`（无 hold 时零全库检查，普通 `Trash` 不受 2048 文档上限影响）。
  - 存在受影响页面时，由 `queueAssetWikiRepairPages` 仅从受影响页面的 `SourceRefs`、现有 `holds` 与非手工 `seal.SourceVersions` 收集有限 `candidates`（`0 < len <= 2048`，超出则保留 hold 而不阻断普通 `Trash`），并调用 `selectWikiInputsWithin(tx, kb, tenant, true, candidates)`（对 `knowledges` 加 `WHERE id IN ?`），不再触发全库 `>2048` 拒绝。
- **结论**: **已关闭**。

### 3. [已静态关闭] 默认关闭 `PersonalMCP` / `WikiDocumentSelectionForKB` 下的队列清洗、租约与 `maxInflight=1`（`9e5467bf4`）
- **核验位置**:
  - `internal/application/service/wiki_document_selection.go:22`（`selectWikiPending`）
  - `internal/application/service/wiki_mcp_generation_context.go:59-71`（`workerWikiProofRequired`）
  - `internal/application/service/wiki_generation_lease.go:21-27`（`withGenerationLease`）
  - `internal/application/service/wiki_ingest_batch.go:70-76, 543-549`（`scheduleFollowUp`、`processWikiIngest`）
  - 回归测试 `internal/application/service/asset_wiki_default_off_test.go:19-90`。
- **实际实现**:
  - `selectWikiPending` 改用 `_, selected := repository.WikiSelectedDocument(ctx, ""); !selected` 判定，因此凡由 `personalWikiProofContext` 经 `WikiAssetRetentionActive` 激活 `BeginWikiDocumentRefreshGeneration` 的批次，均会执行 `ArchiveWikiSkippedOperations` 并清空 `DocTitle`/`DocSummary`/`PageSlugs`/`FolderIDs`（不会再触发 `checkWikiProvedPending` 误杀正常/retract 批次或把跳过源直接送入死信）。
  - `workerWikiProofRequired` 在 `personalWikiProofEnabled()`、`WikiMCPGenerationTenant(ctx)` 或 `WikiAssetRetentionActive(ctx, pages.repo, kb)` 为真时返回 `true`，使 `withGenerationLease` 启用 `withWorkerWikiGenerationLease`，并将 `processWikiIngest` 与 `scheduleFollowUp` 的 `maxInflight` 均钳制为 `1`，避免多批次并发踩踏 `wiki_mcp_kb_epochs`。
- **结论**: **已关闭**。

### 4. [已静态关闭] 空验证源（`EmptySources`）、`index` 目标派发及 `WikiAssetIndexTarget` 过滤（`9e5467bf4`）
- **核验位置**: `internal/application/repository/asset_wiki_repair.go:143-164, 384-387, 652, 693-702`、`internal/application/repository/wiki_derived_refresh.go:92-94`、`internal/application/repository/asset_wiki_retry_test.go:115-154`、`internal/application/service/asset_wiki_repair_test.go:476-646`。
- **实际实现**:
  - `captureAssetWikiRepair` 对 `generatedIndex` 跳过 `proof.EmptySources[id]`（不并入 `origins` 也不因 `EmptySources` 在 line 172 中止 hold），`settleAssetWikiRepair` line 385 对 `WikiPageTypeIndex` 中当前有效空源跳过 `assetWikiSourceWithdrawn`（同时 line 367 仍校验其 `DependencySHA256` 与 `Epochs`）。
  - `WikiDerivedRefreshTargets`（`wiki_derived_refresh.go:92`）跳过 `t.PageType == types.WikiPageTypeIndex`，确保 `index` 仅通过 `processWikiFinalize` -> `rebuildAssetWikiIndex` 使用已校验摘要页重建，不被 `processWikiIngest` 误以 `wikiDerivedRefreshPrompt` 重写。
  - `WikiAssetIndexTarget` 兜底查询（`asset_wiki_repair.go:693-702`）增加 `p.deleted_at IS NULL AND h.resolved_at IS NULL`（及 `TenantIDFromContext` 存在时的 `p.tenant_id=?`）；`WikiAssetRetentionActive`（line 652）增加 `p.deleted_at IS NULL`。
- **结论**: **已关闭**（注：`WikiAssetRetentionActive` 在 `withGenerationLease` 阶段尚无 `TenantIDContextKey` 注入，依赖 UUID `kb` 与 `p.tenant_id=h.tenant_id` 内连接保持租户边界，行为合理）。

### 5. [已静态关闭] 孤立修复回执持久化重试、10 分钟冷却与有界 TaskID 调度（`9e5467bf4`）
- **核验位置**: `internal/application/repository/asset_wiki_retry.go:14-132`、`internal/application/service/asset_wiki_repair.go:25-88`、`internal/application/repository/asset_wiki_repair.go:488-511`、`internal/application/repository/asset_wiki_retry_test.go:17-113`。
- **实际实现**:
  - `ClaimWikiAssetRepairWakes` 仅查询 `p.op='repair'`（`repaired`/`reconciled`/`superseded` 不再唤醒正常上传），联表检查 `knowledge_bases` 未删除与 `tenants.status='active'`。
  - 在 `FOR UPDATE` 行锁事务内统计 `live`（`scope='knowledge_base' AND task_type='wiki:ingest'`）：
    - 当 `live == 0` 时，检查 `enqueued_at <= now - 10m` 与 `fail_count < 3`，核验 `wiki_pages` 仍存在且 `(version, BodyDependencyETag)` 未变（否则标记 `op='superseded'`），仅使用元数据调用 `queueAssetWikiRepairPages` 重新入队当前合法源（`enqueueAssetWikiRepair` 同时按 `dedup_key='asset_index:'+key` 补齐缺失的 `wiki:finalize` `change` 意图，仅含 `{"change":{"action":"added"}}`，不含任何历史正文），递增 `fail_count`；**完全不修改或删除 `wiki_skipped_ops` 与 `task_dead_letters`**。
    - 超过 3 次孤立重试后停止继续唤醒，保留 `'repair'` 回执与未解决 hold 证据。
    - 更新 `claimed_at = now` 保证 10 分钟持久冷却，消除重启自旋。
  - `dispatchAssetWikiRepairs` 在 `wake.Retry > 0 && client == nil`（Housekeeping/Lifecycle 无 Redis 客户端场景）使用有界新 TaskID `wiki-asset-finalize-<ReceiptID>-<Retry>` 入队 `wiki:finalize`，绕开可能已 `archived` 的旧规范 `wiki-finalize-<kbID>` 任务，且不删除历史任务；无 `Retry > 0` 时沿用 `RearmWikiFinalize`。
- **边界观察（非阻断）**: 若某 KB 同时存在已耗尽 `Retry == 3` 的孤立回执与新的 `live > 0` `wiki:ingest` 行，且 `grouped` 选中 `Retry == 3` 的回执，则 `client == nil` 时 `wiki-asset-finalize-<ReceiptID>-3` 仅能成功入队一次；但在此场景下 `live > 0` 的 `wiki:ingest` 自身完成后会经持有 `s.redisClient` 的 `enqueueFinalize` -> `rearmFinalize` 恢复或触发 `wiki:finalize`。

### 6. [已静态关闭] 删除接口类型化错误与状态码映射、`nil proofCtx` Panic 修复、测试夹具修复（`05c09c97a` + `9e5467bf4`）
- **核验位置**:
  - `internal/application/repository/asset_wiki_manual_retention.go:43-45`：并发软删返回的 `gorm.ErrRecordNotFound` 转为 `ErrWikiPageNotFound`。
  - `internal/handler/wiki_page.go:765-775` & `internal/handler/wiki_asset_delete_test.go:28-51`：`ErrWikiPageConflict` 与 `ErrWikiAuthoredContentRetained` 映射 HTTP 409，`ErrWikiPageNotFound` 映射 HTTP 404。
  - `internal/application/service/wiki_ingest_batch.go:1669-1671`：`processWikiFinalize` 在 `proofErr != nil` 时先检查 `if proofCtx == nil { return proofErr }`，关闭预检失败返回 `nil` context 引起的 panic（对应 CI 49616865752 发现）。
  - `05c09c97a` 测试夹具修复：`TestAssetWikiTargetedRepair`（`readableSibling`）与 `TestAssetWikiManualDeleteRetainsBodiesRevisionsAndBacklinks`（`retainedNeighbor`）修复 GORM 结构体主键复用；`seal_failure` 改为 `BEFORE INSERT ON wiki_mcp_provenance`（匹配 `wiki_mcp_mutation` 删除旧 provenance 行后重插的真实 SQL）；`TestWikiAssetRepairReducedSourceModelInputs` 补充 `metadata["external_id"] = "asset-revoked-resource"` 稳定来源标识。

---

## 二、安全与并发不变量静态复核结果

| 检查维度 | 结论 | 依据 |
|---|---|---|
| 未授权源省略校验 | **保持关闭（无越权省略）** | `assetWikiSourceWithdrawn` 仅识别持久全局撤回；局部/私有/临时不可用（含 `feishu_personal`、`disabled`、`running`）在 `captureAssetWikiRepair` 与 `settleAssetWikiRepair` 保持 held，仅 `WikiPageTypeIndex` 跳过无正文的 `EmptySources` 且仍校验其版本/Epoch 摘要。 |
| 历史文本隔离 | **保持关闭** | `ClaimWikiAssetRepairWakes` / `queueAssetWikiRepairPages` / `enqueueAssetWikiRepair` 全程仅传递 PageID/Version/BodyETag/KnowledgeID；`selectWikiPending` 在保留原 `task_pending_ops` 行的同时清空内存中 `DocTitle`/`DocSummary`/`PageSlugs`/`FolderIDs`；`WikiDerivedRefreshTargets` 排除 `index`；`processWikiFinalize` 在 `WikiMCPGenerationTenant` 下替换为常量提示。 |
| 锁序 / 竞态 / 幂等 / 重启 | **静态成立** | 规范锁序 `data_sources -> feishu_legacy_resources -> knowledge_bases -> document_access_epochs -> wiki_pages`；Housekeeping 10 分钟冷却 + 3 次有限重试 + `op='superseded'` 过期淘汰；默认关闭配置下强制 `withWorkerWikiGenerationLease` 与 `maxInflight=1`。 |

---

## 三、结论与后续运行门槛

本次增量修复已静态关闭前次评审指出的 6 项缺陷及已知失败根因，未在 `42145cfe6..9e5467bf4` 及 `2e6034e83`/`f11b70f00` 发现新的阻断性源码缺陷。鉴于新提交的运行时测试、完整 `golangci-lint` 与应用构建均为 **NOT_RUN**，**不授予全局 P0 批准**；仍须在隔离 Linux/PostgreSQL/`-race` 及 CI 环境通过全部回归、锁序测试与活体 KB 验收后方可进入下一阶段决策。
