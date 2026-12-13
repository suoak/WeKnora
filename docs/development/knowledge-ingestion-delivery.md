# 文档提交人与入库溯源交付记录

## 范围与实现

基线和开发前差异见 [源码分析](knowledge-ingestion-analysis.md)。本轮不部署、不回填生产。

人员仍使用 KnowledgeSubmitter，异步调用者仍使用 TaskInitiator，操作证据仍使用 AuditLog。新增独立、服务端拥有的 `knowledges.ingestion_record`，HTTP 输出为只读 `ingestion`；字段包括方式、trigger、真实 initiator、API Key 展示身份、源 ID/名称/负责人、sync_log_id、task_id、入库时间以及 OAuth 授权人。不将它写入旧 metadata、文档正文、摘要或发布凭据。通用 Knowledge 更新不写该字段，同租户移动保留原始 KB 与归属快照。

数据源创建 hook 丢弃外来 owner，记录可信 TaskInitiator 用户；通用更新排除 owner。SyncLog 创建记录 trigger / initiator / API Key，调度器明确 schedule。租户及平台 Key 的兼容账号不得通过 TaskInitiator 成为员工；个人 MCP Key 沿用现有身份机制。

数据源入库验证执行 tenant/source，Knowledge hook 验证目标 tenant/KB；同步 worker 验证 payload、源和 SyncLog。连接器 metadata 不能覆盖服务端 datasource_id / external_id / source_resource_id。URL 合并保留服务端原 submitter。来源关联不再依赖 connector type 等于 channel。

历史解析只读：metadata 与 knowledge.created 用于确认提交人，个人 OAuth 导入记录只恢复授权归属；同类最高级证据冲突保持未知。人员必须属于目标租户或具备该租户有效成员关系。个人 MCP 审计还验证其租户 scope，兼容 NULL tenant_id 的个人 Key。历史 datasource.created 仅在同租户、同源、原始 KB、单一人工 actor 时用于负责人解析。OAuth 授权人单独展示，后台重新授权不等于人工触发。

列表/卡片共用 `KnowledgeIngestionInfo.vue`。定时任务使用“执行主体：系统调度器”、独立自动同步标签；手动同步展示真实触发人和独立手动标签。详情弹层展示来源、负责人、方式、trigger、实际触发人、OAuth 授权人（适用时）、时间、批次与任务；API Key 仅显示 ID/名称，无密钥。

已有飞书文档在原 ID 上发布新版本时，归属记录分别保留首次提交与当前已发布版本的同步快照；当前快照与正文发布在同一事务内提交。原始提交人不会被后续同步操作者覆盖，普通编辑和移动不刷新同步记录。首次升级后同步历史文档时，原始快照标为未知，并继续只读解析既有身份凭据，不把本次操作者倒填为历史提交人。每次同步仍使用现有 SyncLog，不增加第二套审计系统。

历史 OAuth 授权记录单独映射到 `ingestion.authorized_user`，不作为 `submitter` 的兜底。真实提交人仍由可信首次入库记录、既有 metadata 或唯一创建审计确认；授权人与实际创建人不同的情况也分别保留。覆盖率 SQL 同时输出人员归属证据和严格提交人覆盖率，避免把 OAuth 归属统计当作真实提交人统计。

卡片保留原最小高度，溯源标签换行时自动增高，避免挤压摘要。真实浏览器检查及 CI 同时验证摘要与归属区域不重叠；浏览器 fixture 包含 5 类来源、6 个场景，其中历史 OAuth 仅有授权人时提交人保持未知。

## 历史覆盖率

已通过用户确认的 `10.51.134.114` 和现有 DPAPI 凭据完成生产只读统计，固定主机公钥校验保持开启。APP/Frontend 镜像 revision 均为 `0b4251f77e2efd3bcd9f0d693f4a982608871b8a`；数据库为 3064、dirty=false。统计使用真实生产快照，未执行回填、迁移或部署。

包含总量、各来源唯一可恢复数量、未知数量及逐租户覆盖率的报告和原始证据位于仓库外私有目录 `C:/Users/admin/.codex/tmp/knowledge-ingestion-evidence/`；不将租户业务统计上传到 PR。各来源也要求单一人员证据后再验证租户归属，不能把冲突候选计为可恢复。

已交付 [只读统计 SQL](../../scripts/ops/knowledge_ingestion_coverage.sql)，在 REPEATABLE READ / READ ONLY 事务下执行并 ROLLBACK，限制 60 秒；无需 3065 迁移即可运行。按 tenant 输出：总文档、metadata 可恢复、FeishuPersonalImport 可恢复、knowledge.created 可恢复、最终唯一确认数、无法确认数、覆盖率，以及 datasource.created 可恢复负责人数量。各证据来源计数可重叠，不可相加当覆盖率。OAuth 用户计数是授权归属证据，不能据此反推每次同步操作者。输出只有聚合数字。

历史缺失 trigger / task_id / sync_log_id 的记录保持未知。没有批量 metadata 回填或历史数据更新脚本。

## 验证记录

已执行的本地验证：

- 前端提交人、国际化和样式约束回归：27/27 通过。
- Vue 类型检查与生产构建通过；构建有项目现有的大 chunk 提示。
- Go types 身份、防伪、scope、调度与 API Key 单元测试通过。
- SQLite repository 提交人、删除来源、移动、冲突审计、多租户和 Channel 差异测试通过；后续源码变化继续运行同组检查。
- Orca 真实浏览器使用实际 DocumentListView / DocumentCardView 与合成数据验收：5 种来源、两视图文本一致，手动/自动标签、调度主体、OAuth 授权人、来源和弹层负责人/批次/任务均可见。该验收不代表生产端到端导入已执行。

浏览器证据：[列表与定时同步详情](evidence/knowledge-ingestion/list.png)、[卡片与手动同步详情](evidence/knowledge-ingestion/card.png)。评审 PR：[#612](https://github.com/suoak/WeKnora/pull/612)，适用 CI 全部通过之前保留草稿。

Windows 本机执行 Go 时遇到 GOSUMDB 配置、sqlite3.h 与 MinGW 缺少 RstrtMgr 导入库；仅在命令环境/临时目录修正测试工具链，不改项目依赖。修正后 types、repository、database 目标测试通过，SQLite 3065 迁移 up/down/up 和治理通过；PostgreSQL 因本地未配置隔离 DSN 跳过。服务包仍被现有 DuckDB 静态库与本机 MinGW 的 C++ 异常处理 ABI 链接不兼容拦住（`__gxx_personality_seh0` / `_Unwind_Resume`），尚未在本机执行该包测试。Linux CI 必须补齐服务和 PostgreSQL 验证，不将未运行/跳过项记为成功。

新增 CI `knowledge-ingestion.yml`：Linux race 测试、隔离 PostgreSQL 投影与迁移 up/down/up、SQLite 真实迁移、前端类型/构建/多语言、Playwright 实际组件验收。PostgreSQL 使用随机隔离 schema 与合成数据，不使用生产连接。浏览器测试入口在 tests 目录，不作为生产构建入口。

验收项与证据对应：

| 验收 | 自动/浏览器证据 |
| --- | --- |
| 手动上传真实提交人 | TestKnowledgeSubmitterUsesAuthenticatedCaller；浏览器 upload |
| 手动同步真实触发人 | TestKnowledgeIngestionOrdinaryURLRetainsCallerAndReservedSource；浏览器 manual |
| 调度无人工触发人且有负责人 | TestKnowledgeIngestionSeparatesScheduleFromPeople；snapshot 测试；浏览器 scheduled |
| OAuth 授权人与操作者区分 | first-create 只保存 authorized_user_id；浏览器 oauth |
| API/MCP 不冒充员工 | TestKnowledgeSubmitterDoesNotImpersonateAPICompatibilityUser；TaskInitiator 与 ingestion API 测试 |
| 删除源与文档移动 | TestKnowledgeIngestionSnapshotSurvivesDeletedSourceMoveAndRead；原有 native submitter 测试 |
| 租户隔离与歧义 | TestKnowledgeIngestionTenantIsolationAndConflictingAudit；PostgresProjection |
| 两种视图一致 | browser.mjs 逐项比较 5 个来源的真实组件文本；Orca 人工浏览器验收 |
| URL 与 Channel 差异 | OrdinaryURLRetainsCallerAndReservedSource；drive-channel 集成用例 |
| 读取不修改正文/归属/证明 | snapshot 前后 metadata/record 比较；native 全行指纹比较；迁移保留正文/证明 |

## 数据库迁移与回滚

3065 是增量迁移：Knowledge 新增 nullable JSON，数据源新增默认空 owner ID，SyncLog 新增默认空 trigger / initiator / key 字段。旧文档无 backfill。PostgreSQL 和 SQLite 都有 up/down；迁移治理版本已更新。

预发布先在生产备份的隔离副本执行 up，核对迁移版本与 dirty=false；比较旧文档正文、metadata、发布证明指纹和数量，运行覆盖率只读统计与 12 项验收。生产迁移须另行发布批准，短事务设置锁超时并观察锁等待。

优先回滚应用和前端到保留的同 SHA 镜像对，设 `AUTO_MIGRATE=false` 并保留增量列，从而保留新产生的归属数据。若必须 schema down，先停止新写入并导出新增归属字段，再执行对应 down；down 会删除这些新增证据，不能无备份执行。不得覆盖恢复旧数据库快照而丢失新业务数据。

## 生产发布与验证方案

1. 补齐当前运行 APP/Frontend 的完整 source SHA、不可变镜像 ID、迁移版本及本报告历史覆盖率；重新 fetch 企业 main，核查 PR 与 main 最新差异。
2. 确认适用 CI 完整通过，隔离预发布执行真实用户手动上传、手动飞书同步、自动 tick、OAuth、个人/租户 MCP Key、URL 与 Drive、删除来源和移动，并执行跨租户负例。生产验证前不触发这些写操作。
3. 按现有 release provenance gate 校验同源 SHA 镜像对；独立安排增量迁移，再发布服务和前端。保留旧镜像和归属导出。本轮不执行此步骤。
4. 只读复核列表/详情中的人员、调度器、独立标签、数据源及 batch/task 关联；比较正文、metadata 与发布证明未被读取路径修改。观察投影失败日志、列表延迟与 SQL 计划。

## 剩余限制

生产 SHA 与覆盖率已完成只读核实；真实外部飞书/API 端到端验收仍需隔离预发布环境，本轮未触发生产导入。历史不完整或冲突身份保持未知；被删除/移出租户的账号不再投影姓名。当前新增记录保存文档本次入库的源/负责人/批次快照，不重建过去每次同步的历史。历史源如已硬删、无快照且审计缺失，则无法可靠恢复。上线前应对规模较大的知识库验证列表投影查询计划。
