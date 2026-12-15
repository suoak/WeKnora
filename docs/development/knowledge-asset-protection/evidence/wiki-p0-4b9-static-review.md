# Wiki P0 独立只读安全与并发评审报告

- **评审范围**: 基线 `50110af46`，目标提交 `6ce24e3c0`、`f950e6331`、`42145cfe6`，集成根提交 `4b9c18b57c9d64295ae160384eb92cbb3d61f5be`（已核实 `git diff 50110af46..42145cfe6 -- internal/` 与 `git diff 37a83c053..4b9c18b57 -- internal/` 差异行数为 `0`）。
- **审阅交接文档**:
  - `docs/development/knowledge-asset-protection/evidence/asset-wiki-targeted-repair-handback.md`
  - `docs/development/knowledge-asset-protection/evidence/asset-wiki-reduced-index-handback.md`
  - `docs/development/knowledge-asset-protection/evidence/asset-wiki-manual-delete-handback.md`
- **评审方式**: 纯静态只读代码与差量审计（未修改源码、未安装依赖、未运行构建/测试、未读取凭据、未触碰宿主机）。
- **实际模型元数据**: `Gemini 4 Hydrogen (High)`。
- **总评结论**: **不通过（不可仅凭静态评审给出完整 P0 批准）**。以下列出静态审阅确认的具体阻断性缺陷、前提条件、影响范围与有界修复方案；隔离 Linux/PostgreSQL/race 运行态验证仍待集成根测试结果。

---

## 一、必须修复的具体缺陷

### 1. [阻断 / 并发死锁] `lockAssetWikiRepair` 与现有 `data_sources` / `feishu_legacy_resources` -> `knowledge_bases` 锁序逆转（PostgreSQL 可达 AB-BA 死锁）

- **位置**:
  - `internal/application/repository/asset_wiki_repair.go:234-260`（由 `internal/application/repository/wiki_page.go:106` 在 `Create` 时调用）
  - 对照路径 1：`internal/application/repository/feishu_legacy_atomic.go:210, 645, 865, 1052`（`FeishuLegacyStore.Publish` -> `owned` -> `executionFence` -> `lockSyncDataSource`）
  - 对照路径 2：`internal/application/repository/datasource_sink.go:198-213, 250-253`（`PromoteOrdinarySink` -> `checkOrdinarySink` -> `lockSyncDataSource` + `types.CheckAssetSourceWrite` at `internal/types/asset_source_write.go:21`）
- **实测锁序对比**:
  1. `lockAssetWikiRepair` 依次获取：
     - `knowledge_bases` `FOR UPDATE`（`asset_wiki_repair.go:241`）
     - `data_sources` `FOR UPDATE`（`asset_wiki_repair.go:247`）
     - `feishu_legacy_resources` `FOR UPDATE`（`asset_wiki_repair.go:250`）
     - `document_access_epochs` `FOR UPDATE`（`asset_wiki_repair.go:259`）
     - 随后 `replacePreservedWikiPage` 获取 `wiki_pages` `FOR UPDATE`（`wiki_preserving_generation.go:258`）。
  2. 现有数据源写入/发布事务（同 KB 内可达并发）：
     - `FeishuLegacyStore.Publish` 先锁 `data_sources` `FOR UPDATE`（`lockSyncDataSource`，`feishu_legacy_atomic.go:210`）-> `feishu_legacy_resources` `FOR UPDATE`（`feishu_legacy_atomic.go:645`）-> `feishu_legacy_attempts` `FOR UPDATE`（`line 648`）-> `knowledge_bases` `FOR SHARE`（`line 865`；若新建 `Knowledge` 还会经 `BeforeCreate` -> `CheckAssetSourceWrite` 获取 `knowledge_bases` `FOR UPDATE`）。
     - `PromoteOrdinarySink` / `CheckOrdinarySink` 先锁 `data_sources` `FOR UPDATE`（`datasource_sink.go:199`）-> `knowledge_bases` `FOR UPDATE`（`datasource_sink.go:210` -> `asset_source_write.go:21`）。
  3. 与 `commitExactPersonalDocument` 及 `beforeWikiMCPMutation` 的对比：
     - `commitExactPersonalDocument`（`feishu_personal_exact_execution.go:48-105` -> `mutate` -> `HoldExactDocumentAssetParents` at `types/asset_write_parent_lock.go:61-82`）锁顺序为 `feishu_personal_resources` / `attempts` / `imports` -> `users` / `tenant_members` / `tenants` -> `knowledges` -> `resources` / `resource_bindings` -> `knowledge_bases`（`SHARE`）-> `knowledges`（`SHARE`）。该路径不锁 `data_sources` 与 `feishu_legacy_resources`，`lockAssetWikiRepair` 也不锁 `feishu_personal_*`、`tenant_members`、`tenants` 或 `knowledges`，因此两者之间不构成直接闭环；真正的直接可达死锁发生在 `lockAssetWikiRepair` 与 `FeishuLegacyStore.Publish` / `CheckOrdinarySink` / `PromoteOrdinarySink` 之间。
     - `beforeWikiMCPMutation`（`wiki_mcp_provenance.go:123-137`）仅做无锁 `SELECT`（检查 `pg_trigger` 与 `wiki_mcp_kb_epochs`），因此 `guardedWikiWrite`（`wiki_page_dependencies.go:30, 132`）和 `PublishVerifiedWikiDrafts`（`wiki_draft_publication.go:43, 51`）先锁 `wiki_pages FOR UPDATE` 再调 `beforeWikiMCPMutation`，与 `Create` / `UpdateBacklink` 先调 `beforeWikiMCPMutation` 再锁 `wiki_pages` 之间不构成行锁逆转。
- **触发前提**: PostgreSQL 环境（`FOR UPDATE` / `FOR SHARE` 生效），同一 KB 下存在任意 `data_sources` 行（Feishu legacy 或普通连接器），且存在一次 Wiki 持有修复提交与一次数据源同步提交并发执行。
- **后果**: PostgreSQL `40P01` 死锁（`knowledge_bases` 上 `FOR UPDATE` 与 `FOR SHARE`/`FOR UPDATE` 互斥，`data_sources` 与 `feishu_legacy_resources` 上 `FOR UPDATE` 互斥）。
- **有界修复**: 将 `lockAssetWikiRepair` 锁序调整为先锁 `data_sources`（`FOR UPDATE`）-> `feishu_legacy_resources`（`FOR UPDATE`）-> 再锁 `knowledge_bases`（`FOR UPDATE`）-> `document_access_epochs`（`FOR UPDATE`），与 `FeishuLegacyStore.Publish` 和 `datasource_sink.go` 对齐（已核实 `AssetLifecycleService.Trash`/`Restore` 的 `lockAssetOperation` 与 `recycle` 不锁 `data_sources` 和 `feishu_legacy_resources`，不会与 Trash/Restore 产生逆转）。同时对 `p == nil` 及 `len(ids) == 0` 增加防御保护后再执行 `WHERE knowledge_id IN ?`。

---

### 2. [阻断 / 普通删除规模阻断] `QueueAssetWikiRepairs` 在查询受影响 hold 前先执行全库 `selectWikiGenerationInputs`（>2048 文档直接阻断 Trash）

- **位置**:
  - `internal/application/repository/asset_wiki_repair.go:384-411`（由 `internal/application/service/asset_lifecycle.go:235` 在 `Trash` 事务内调用）
  - `internal/application/repository/wiki_document_selection.go:593-606`
- **缺陷分析**:
  - `QueueAssetWikiRepairs` 在第 388 行先调用 `selectWikiGenerationInputs(tx.WithContext(ctx), kb, tenant)`，之后才在第 396 行查询该 `knowledge` 是否存在受影响的 `wiki_pages` / `knowledge_asset_wiki_holds`。
  - `selectWikiInputs` 在第 599-606 行查询全库活跃文档并硬性限制 `Limit(2049)`：`if len(docs) > 2048 { return nil, nil, ErrWikiMCPUnverified }`。
  - 对比 `Restore` 路径的 `ReconcileRestoredAssetWiki`（`asset_wiki_reconcile.go:20-38`）：先查询 `knowledge_asset_wiki_holds`，无 hold 时立即返回 `nil`；即便后续 `wikiDependencies` 返回 `ErrWikiMCPUnverified`（含 >2048 文档），也降级为 `proofUnavailable = true` 而不阻断恢复。
- **触发前提**: 任意活跃文档数 `> 2048` 的知识库执行普通资产 `Trash` 操作（即使该文档没有任何 Wiki hold，甚至该 KB 未启用 Wiki）。
- **后果**: 正常资产移入回收站被 `ErrWikiMCPUnverified` 阻断；并且若该大库确实存在受影响 hold，仅把查询前移仍会在 `len(pages) > 0` 时因继续调用全库 `selectWikiGenerationInputs` 而失败。
- **有界修复**:
  1. 在 `QueueAssetWikiRepairs` 开头先查询是否存在未解决且关联该 `knowledge` 的 `knowledge_asset_wiki_holds` / `wiki_pages`，`len(pages) == 0` 时直接返回 `nil`。
  2. 当 `len(pages) > 0` 时，不调用全库 `selectWikiGenerationInputs`；仅收集受影响页面的现有贡献者集合（页面 `SourceRefs` + 已有 holds 中的 `knowledge_id`），先用 `assetWikiSourceWithdrawn` 过滤全局撤回源，再对剩余有限贡献者集合调用 `wikiDependenciesSelected(tx, kb, nil, candidates)` 逐项验证可用输入（仅针对当前候选贡献者，不施加全库 2048 文档上限）。

---

### 3. [阻断 / 功能与并发] 默认关闭的 `personalWikiProofEnabled()` / `WikiDocumentSelectionForKB(kb)` 门控导致生命周期受保护 KB 的队列清洗与租约串行化失效

- **位置**:
  - `internal/application/service/wiki_document_selection.go:22`（`selectWikiPending`）
  - `internal/application/service/wiki_generation_lease.go:17`（`withGenerationLease`）
  - `internal/application/service/wiki_ingest_batch.go:70, 727-751`
  - 对照：`internal/application/service/wiki_mcp_generation_context.go:22-29`
- **缺陷分析**:
  - `f950e6331` 让 `personalWikiProofContext` 在 `WikiAssetRetentionActive == true` 时**无视 `PersonalMCP.Enabled` 与 `WikiDocumentSelectionForKB(kb)`** 启用 `BeginWikiDocumentRefreshGeneration`（从而设置 `WikiMCPGenerationTenant(ctx) == true`）。
  - 但在 `processWikiIngest`（`wiki_ingest_batch.go:727-749`）中：
    1. 第 727 行调用 `selectWikiPending`，而 `selectWikiPending` 第 22 行仍然判定 `if !repository.WikiDocumentSelectionForKB(kb) || !s.personalWikiProofEnabled() { return ops, ids, nil }`。于是跳过 `ArchiveWikiSkippedOperations` 和旧队列文本字段清空（`DocTitle`、`DocSummary`、`PageSlugs`、`FolderIDs`）。
    2. 紧接着第 745 行检查 `if _, proved := apprepo.WikiMCPGenerationTenant(ctx); proved` 并调用 `checkWikiProvedPending(pendingOps)`。
    3. 当存在任何 `retract` 任务、或携带 `DocTitle`/`DocSummary`/`PageSlugs`/`FolderIDs` 的常规 `ingest` 任务时，`checkWikiProvedPending` 直接报 `ErrWikiMCPUnverified` **阻断整批正常上传与修复任务**；而被跳过文档（如被回收/禁用/未解析文档）的 `ingest` 任务也未被转入 `wiki_skipped_ops`，而是进入 `mapOneDocumentRecovered` 失败重试并最终进入死信队列。
  - 同时，在 Redis 多 Worker 模式下，`withGenerationLease`（`wiki_generation_lease.go:17`）与 `scheduleFollowUp`（`wiki_ingest_batch.go:70`）仍仅判断 `s.personalWikiProofEnabled()`。当 `PersonalMCP.Enabled == false` 且存在 hold 时，多个并发 `wiki:ingest` / `wiki:finalize` 批次可同时运行并推进 `wiki_mcp_kb_epochs`，导致 `beforeWikiMCPMutation` 触发 `ErrWikiMCPInputsChanged` 竞态失败。
- **触发前提**: 生产默认配置（`PersonalMCP.Enabled == false` 或未开启 `WikiDocumentSelectionForKB(kb)`）下的生命周期受保护 KB（`WikiAssetRetentionActive == true`），存在待处理 `retract`/旧字段 `ingest`/跳过文档，或 Redis 多批次并发。
- **有界修复**: 在 `selectWikiPending` 中改由 `_, selected := apprepo.WikiSelectedDocument(ctx, "")`（或 `WikiAssetRetentionActive`）控制是否执行 `ArchiveWikiSkippedOperations` 与字段清洗；在 `withGenerationLease` 与 `scheduleFollowUp` 中，当 `s.personalWikiProofEnabled() || assetRetentionActive` 时启用 `withWorkerWikiGenerationLease` 与 `maxInflight = 1`。

---

### 4. [中-高 / 功能] 空校验源（`EmptySources`）会永久阻塞 held `generatedIndex` 修复，且 `WikiAssetIndexTarget` 缺少 `resolved_at IS NULL` / `deleted_at IS NULL` 过滤

- **位置**:
  - `internal/application/repository/asset_wiki_repair.go:57, 112-116, 133`
  - `internal/application/repository/asset_wiki_repair.go:445`
- **缺陷分析**:
  1. `captureAssetWikiRepair` 第 57 行写为 `if !unresolved && !generatedIndex`，导致一旦 `index` 页历史上产生过任何 hold（即便已解决），每次生成都会进入修复分支；第 112-116 行对 `generatedIndex` 把 `for id := range proof.Sources` 全量并入 `origins`；第 133 行对 `proof.EmptySources[id]` 直接 `return true, nil`。只要 KB 内存在任意已验证空源（如空 GitLab 文档，`EmptySources[id] == true`），`generatedIndex` 修复就会在第 133 行中止并长期保持 held。
  2. `WikiAssetIndexTarget` 第 445 行兜底查询：
     `SELECT COUNT(*) FROM wiki_pages p JOIN knowledge_asset_wiki_holds h ON h.page_id=p.id AND h.tenant_id=p.tenant_id WHERE p.knowledge_base_id=? AND p.slug='index'`
     缺少 `p.deleted_at IS NULL` 与 `h.resolved_at IS NULL`（及已知租户约束）。若非 pipeline `index` 曾有过已解决的 hold（或旧 `index` 曾被软删重建），`n > 0` 会永久返回 `held = true, target = nil`。
- **触发前提**: KB 中同时存在被 hold 的生成式 `index` 与任意空验证源（`EmptySources`）；或 `index` 存在已解决 hold / 软删旧行。
- **有界修复**: 第 113 行循环 `proof.Sources` 时跳过 `proof.EmptySources[id]`；第 445 行补充 `AND p.deleted_at IS NULL AND h.resolved_at IS NULL`（并在存在租户上下文时加 `AND p.tenant_id=?`）。

---

### 5. [中 / 队列生命周期] `dispatchAssetWikiRepairs` 持续匹配已完成回执 `'repaired'`/`'reconciled'`，且缺失 `wiki:ingest` 时无法自愈已死信修复

- **位置**:
  - `internal/application/service/asset_wiki_repair.go:29-43`
  - `internal/application/repository/asset_wiki_repair.go:351-380`
- **缺陷分析**:
  - `dispatchAssetWikiRepairs` 在每次 `HousekeepingService.runSweep`（`knowledge_housekeeping.go:164`）执行，其过滤条件为 `p.op IN ('repair','reconciled','repaired')` 并要求 `EXISTS(... scope='knowledge_base' AND task_type='wiki:ingest')`。
  - 由于 `settleAssetWikiRepair` 与 `retireAssetWikiRepairReceipt` 将回执状态更新为 `'repaired'`/`'reconciled'` 而保留历史行，今后该 KB 只要有任意普通上传进入 `wiki:ingest`，housekeeping 就会被历史已完成回执持续命中，反复调用 `enqueueWikiIngestTrigger` 和 `RearmWikiFinalize`（且传入 `rc = nil`，无法从 Redis `archived` 任务恢复）。
  - 反之，若某次待修任务（`p.op = 'repair'`）对应的 `wiki:ingest` 行因提供方故障耗尽 `wikiMaxFailRetries` 进入死信或被转入 `wiki_skipped_ops`，则 `EXISTS(... scope='knowledge_base')` 为假，`dispatchAssetWikiRepairs` 不会再次投递（只能等下一次无关上传触发 `captureAssetWikiRepair` 第 159 行重新入队）。
- **有界修复**: `dispatchAssetWikiRepairs` 仅查询 `p.op = 'repair'`，并在具备 Redis 客户端时传入 `RearmWikiFinalize`；对 `op = 'repair'` 但无 live/skipped `wiki:ingest` 的孤立未完成修复，可按退避窗口或仅由现有 `captureAssetWikiRepair` 触发避免无限空转。

---

### 6. [低 / HTTP 状态码映射] `DeletePage` 处理器未映射 `ErrWikiPageConflict` 与并发软删 `gorm.ErrRecordNotFound`

- **位置**:
  - `internal/handler/wiki_page.go:764-775`
  - `internal/application/repository/asset_wiki_manual_retention.go:35-41`
- **缺陷分析**: `WithRegenerableWikiPageDelete` 在版本/ETag 冲突时返回 `ErrWikiPageConflict`，在行已被并发软删时 `Take(&current)` 返回原生 `gorm.ErrRecordNotFound`（未转为 `ErrWikiPageNotFound`）。`WikiPageHandler.DeletePage` 仅映射了 `ErrWikiAuthoredContentRetained`（409）和 `ErrWikiPageNotFound`（404），上述两种并发边界会返回 HTTP 500。不造成数据丢失。
- **有界修复**: 在 `WithRegenerableWikiPageDelete` 将 `gorm.ErrRecordNotFound` 转为 `ErrWikiPageNotFound`，在 `WikiPageHandler.DeletePage` 将 `ErrWikiPageConflict` 映射为 `http.StatusConflict`。

---

## 二、必要不变量核查总结

| 不变量 | 静态审计结论 | 关键依据 |
|---|---|---|
| Held 旧正文永不进入模型输入 | **基本成立（受缺陷 #3 调度门控影响）** | `BeginWikiDocumentRefreshGeneration` / `BeginWikiPreservingGeneration` 在调用 `verifyWikiProof` 前即执行 `captureAssetWikiRepair`，held 页面不加入 `state.readable`，`WithWikiGenerationPageReadGuard` 从 SQL 层排除；`WikiAssetIndexInputs` 仅读取 `state.readable` 经 `verifyWikiSeal` 校验的当前摘要页；`personalWikiFinalizeInputs` 在 `WikiMCPGenerationTenant` 为真时清空旧 `changeDesc` 和 `freshRefs`。 |
| 仅全局撤回源可被省略，局部/私有/临时不可达不可省略 | **成立** | `assetWikiSourceWithdrawn`（`asset_wiki_repair.go:190-210`）仅认定 `k.deleted_at IS NOT NULL`、生命周期 `trashed`/`archived`/`revoked`、`feishu_legacy_resources.state='revoked'` 或 `data_sources.legacy_access_state='revoked'`；缺失 `proof.Sources`、临时不可读或 `feishu_personal` 连接失效均在 `line 133-141` 保持 held，不省略原贡献者。 |
| 锁与重验证防止撤销/恢复竞态 | **不完整（存在缺陷 #1 锁序死锁与缺陷 #3 租约缺口）** | `settleAssetWikiRepair`（`asset_wiki_repair.go:265-315`）在同一事务锁内重算 `assetWikiRepairSnapshot`、`wikiDependencies`、所有 `OriginalSources` 的 `assetWikiSourceWithdrawn` 状态以及当前源可读权限，可阻断单事务内的撤销反转；但 `lockAssetWikiRepair` 锁序与 `Publish`/`CheckOrdinarySink` 逆转，且 `PersonalMCP.Enabled == false` 时缺少 worker 生成租约串行化。 |
| A 回收 -> B 单独替换 -> 恢复 A 保留 B 直至独立 A+B 重建 | **成立** | `settleAssetWikiRepair` 仅标记 `page_version <= previous.Version` 的 hold 为 `resolved_at` 并更新当前行 `SourceRefs` 为 `{B}`，旧正文与 `wiki_page_revisions` / `knowledge_asset_wiki_holds` 保留为审计谱系；`ReconcileRestoredAssetWiki` 不带 `resolved_at IS NULL` 过滤检索 `knowledge_asset_wiki_holds`，发现当前 `page.SourceRefs` 不含 `A` 时保留 B-only 可读并入队新修复，直到 A+B 新生成提交。 |
| 当前索引校验输入、手工/未知保留、不释放旧快照 | **存在缺陷 #4，其余成立** | `WikiAssetIndexTarget` 对非 pipeline `index` 返回 `held=true, target=nil` 并允许无关 finalize 推进（不送入模型、不解除 hold）；`settleAssetWikiRepair` 在替换为 draft 时强制发布并在同事务删除 `wikiPublishedSnapshots`；但存在空源阻断索引修复及 `resolved_at` 缺失问题（缺陷 #4）。 |
| 无关普通上传/finalize 与普通资产删除保持可用 | **存在缺陷 #2 与 #3（阻断）** | `QueueAssetWikiRepairs` 全库 2048 文档检查可阻断普通 `Trash`（缺陷 #2）；`selectWikiPending` 未跟随启用可阻断含 `retract`/旧字段或存在跳过文档的普通 `wiki:ingest`（缺陷 #3）。 |
| 修复持久化可重试且授权保持最新 | **基本成立（受缺陷 #3、#5 影响）** | 失败写入/seal/提供方失败均触发事务回滚并保留 `wiki_asset_repair` 队列与 hold；未解析时在 `BeginWikiDocumentRefreshGeneration` 遇到无关上传也可重新排入。受缺陷 #3 与 #5 影响重试与死信自愈边界。 |
| 手工/未知内容删除返回 409 且保留历史，区分不可达内部 KB 清理与公开删除缺口 | **成立（含缺陷 #6 小状态码问题）** | `WithRegenerableWikiPageDelete` 在事务内锁行、校验版本/ETag CAS 与 `wiki_page_revisions` 全部快照的 `edit_source`/`editor_id` 后才允许删除，否则返回 `ErrWikiAuthoredContentRetained`（HTTP 409 `wiki_authored_content_retained`），不依赖请求或 context 伪造标签；`PruneRevisions`（含软硬上限）、`DeleteRevisionsByPage` 与 `DeleteRevisionsByKnowledgeBaseID` 仅删除 `edit_source='pipeline' AND COALESCE(editor_id,'')=''` 快照；生产公开 `knowledgeBaseService.DeleteKnowledgeBase` 在 `s.assetsGoverned` 下已禁用（`knowledgebase.go:762-764`），`DeleteByKnowledgeBaseID` 属于内部 KB 清理路径，虽可软删 `wiki_pages` 但已无法抹除手工/未知 `wiki_page_revisions`（仅缺 P1 手工页面完整替换/恢复路由，已在 handback 明确声明）。 |

---

## 三、待 Root 在隔离环境完成的目标项

1. 修复缺陷 #1–#5（尤其锁序与 `QueueAssetWikiRepairs` 规模门控及 `selectWikiPending`/租约门控）。
2. 在隔离 PostgreSQL + `-race` 环境下执行并保留证据：
   - 并发 `lockAssetWikiRepair` 与 `FeishuLegacyStore.Publish` / `PromoteOrdinarySink` 压力测试；
   - `>2048` 文档 KB 的普通 `Trash` 回归测试；
   - `PersonalMCP.Enabled == false` 下的 `retract` + 跳过文档 + 并发 `wiki:ingest`/`wiki:finalize` 回归测试；
   - 原定 `TestAssetWiki*`、`TestWikiAssetRepair*`、`TestAssetWikiManualDelete*` 及活体 KB 上传/finalize 端到端验收。
