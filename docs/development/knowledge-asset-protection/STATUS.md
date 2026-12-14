# P0 交付状态（2026-12-14）

P0 尚未完成，尚未合入 main 或发布生产。测试环境已统一部署 `7f439aabe0da0fe1f5335299724eb1918c4ec5e5`，数据库为 3071；真实 REST 四格式批量删除恢复、浏览器单文档删除恢复、原始资源保留及新回收站入口已通过。真实 Go MCP 删除隔离及 Codex 恢复后读取已有实际调用证据。完整端到端验收仍未完成，不能由这些场景替代。

用户于 2026-12-14 明确将 GitLab、Confluence 真实数据源验证延后到生产阶段，本轮记为 NOT_RUN，不再等待测试地址，也不因这两项延期单独阻塞 P0 合入；生产验证及发布仍需对应上线授权。用户同时要求回收站不占用侧边栏：已将普通入口调整至空间知识库页面“更多”菜单，企业入口保留在“企业知识资产”内，已在 `7f439aa` 实际浏览器点击验收，见 `evidence/ui-recycle-entry.json` 及截图。

## 当前统一集成开发

唯一集成分支为 `integration/knowledge-asset-p0`，由 #632 的 22fe1826b 接续并正常合入 #624，保留原有提交。统一草稿 PR 为 [#633](https://github.com/suoak/WeKnora/pull/633)，没有替代或关闭原有 PR。新增代码仍在开发和验证中，不能据此发布或合入 main。

已加入真实数据库权限适配器、删除/恢复业务编排、回收站 API 和页面、原始资源治理绑定、旧删除任务载荷保留及隔离，以及已接受来源替换/源删除的保留编排。Wiki 恢复只有在原页面签名、全部当前来源内容证明和回收记录均验证一致时才解除 hold；来源变化仍保持隔离，定向重算路径尚待完成。实际应用依赖图及 Lite/Redis 路由装配已通过 Linux 测试。

| 当前集成验证 | 结果 | 证据与边界 |
| --- | --- | --- |
| Linux 应用/权限/仓库/生命周期扩展专项 | PASS | `7f439aa` 第 2 次运行，250 个测试及子测试事件 PASS、0 FAIL、0 SKIPPED，包括真实 PostgreSQL Wiki 选择、单页恢复、Map、生产 DI、模型指纹和治理恢复权限。第 1 次运行 239 PASS、2 SKIPPED，不算单页恢复通过；其原生 AnyDoc 构建 PASS。见 `evidence/application-test-host.json`，两次原始记录保留在测试机各自 attempt 目录 |
| Wiki 完整来源恢复及变化后继续隔离 | PASS | 本地正式 SQLite 迁移，2 个场景；保留原页面正文并核验完整来源签名，不通过恢复文档直接开放旧正文 |
| 资源完整性与生命周期包 | PASS | 新增旧物理 URL 必须绑定明确后端的用例；SQLite 历史时间戳比较保持精确 CAS；后续提交须重跑 Linux |
| 前端类型、生产构建与国际化 | PASS | vue-tsc、Vite 构建、16 项国际化检查 |
| 前端全量本地测试 | PASS | `5512ac3`：2174 PASS、0 FAIL、1 SKIPPED；类型检查及生产构建 PASS。后续菜单调整另执行导航测试和类型检查 |
| #633 CI | PARTIAL | `5512ac3` 多项业务回归已通过；lint 47 项及 Wiki 单页恢复失败正在修复。评估中心因微软软件源 403 失败，保留签名校验重跑；其余仍有运行中检查，尚无全绿结论 |
| 统一应用部署及运行身份 | PASS | `7f439aa`：APP/内置 Worker/Go MCP、Frontend、DocReader 源版本一致；DocReader healthy，API 实际 SHA 及 Schema 核验 PASS；`evidence/application-deployment-verification.json`。旧组件停止且 restart=no，旧 Redis DB 0 保留，新队列 DB 15 沿用；MySQL PID 1518 未变 |
| 真实 REST 上传/解析及原件 Hash 基线 | PASS | 新建专用测试 KB，Word/PDF/XLSX/Markdown 全部 completed；上传与下载 SHA256 全部一致；`evidence/rest-upload-baseline.json`、`evidence/rest-before-p0.json` |
| 真实 REST Word 删除/恢复 | PASS | 删除后的文档、下载、Chunk 列表及 Chunk ID 均 404；三种检索隔离且有效兄弟文档召回完整；恢复原 ID、目录、标签、元数据、创建时间及 Chunk ID，文件 SHA256 一致；`evidence/rest-delete.json`、`evidence/rest-restore.json` |
| 真实 REST PDF/XLSX/Markdown 批量删除恢复 | PASS | `5512ac3` 三份一批，逐资源下载及 Chunk ID 404，三种检索排除该批并保留正常 Word；恢复原身份、目录、标签、元数据及 Chunk ID，各文件 Hash 与上传一致；`evidence/rest-batch-formats.json` |
| 磁盘原始资源保留 | PASS | `5512ac3` 四份新建测试文件，删除前、回收期间、恢复后资源 ID、绑定、存储后端、大小及 SHA256 完全一致；期间普通下载拒绝。只读操作员探针只读本专项文件；`evidence/physical-resource-retention.json`。独立附件尚未验收，不能以此替代 |
| 真实浏览器普通删除及恢复 | PASS | `5512ac3` 实际点击文档菜单删除、回收站恢复及确认；原 ID、目录、标签、元数据和文件 Hash 一致。`evidence/ui-delete-restore.json`、`evidence/ui-recycle-bin-5512ac3.png`。先前 HTTP UUID 失败证据保留；本次仅单 Word 场景 |
| 真实 Personal Go MCP / Codex | PARTIAL | Go SDK 三种检索和 grep 在删除后排除 Word、保留三份兄弟文档，按 ID 读取拒绝；真实 Codex 检索恢复后的四份文档并读取 Word。`evidence/mcp_browser_trashed_sdk.json`、`evidence/codex-restored.json`；完整权限、并发及新增能力回归尚未完成 |
| 真实角色与撤权 | PASS | `7f439aa` 新建读者、Editor、空间管理员，经真实 API 验证 Editor 删除他人普通团队文档、读者拒绝删除、回收站角色边界、删除人撤权后旧 JWT 拒绝恢复/搜索、当前管理员恢复且不恢复旧授权，原件 Hash 一致；`evidence/rest-role-revocation.json`。私人、跨空间及 Personal Key 撤权尚未纳入这条通过结论 |
| GitLab / Confluence 真实数据源 | NOT_RUN | 按用户明确要求延至生产阶段验证；不将既有单元测试当成提供方真实验收 |
| 飞书及完整业务回归 | NOT_RUN | 尚未完成完整端到端场景 |

飞书现场核查：旧测试应用与 `7f439aa` 的相关功能开关一致，原 HTTP 回调临时授权于 2026-12-12 到期；加密应用配置仍启用个人与企业身份，但当前运行状态两种能力均不可用。未延长例外、未关闭回调校验，也未修改生产配置。用户说明只有正式环境回调可用；优先修正“创建空私人知识库”错误依赖 OAuth 回调的问题，该操作不进行任何 OAuth、源读取或令牌交换。新授权的回调安全校验保持原样，已授权连接与回调的运行依赖还需单独审查。私人知识真实验收目前 BLOCKED，不能以配置存在或旧连接存在记为通过。

索引失效后的隐藏恢复加工、后台补偿消费、Wiki 多来源定向重算、部分来源清理编排、历史下载链接的当前权限、统一读取权限完整接入仍待完成。当前工作区还在验证回收站元数据权限、治理恢复与正文权限分离、模型指纹跨 Worker 重启及 SQL 数量度量。不得将这些尚未验证的修改或原有底层测试当作 P0 完整验收通过。

## 可评审交付

| PR | 内容 |
| --- | --- |
| #617 | finalizing 任务取消、重解析预检、风险策略、源码审计与总体设计 |
| #618 | 统一生命周期事务日志与 3068 迁移 |
| #619 | 可保留回收/恢复存储原语、3069 迁移、检索/资源/任务隔离 |
| #620 | 专用合成数据库与受限测试宿主机运行器 |
| #621 | 统一资源权限接口、操作级不透明授权、文档 ACL 接入设计 |
| #622 | 精确资源清单与绑定范围、3070 绑定不可变保护 |
| #623 | 按原绑定存储验证原文件及必要资源字节、Hash 与大小 |
| #624 | 测试机历史环境整理、安全保留及实际集成测试证据 |
| #625 | 别名/Schema 查询生命周期过滤、旧 Wiki 来源格式兼容 |
| #626 | 文档恢复不自动开放尚未核验的 Wiki 旧正文 |
| #627 | Wiki 与响应分支合并保留生命周期版本证据，拒绝删除恢复竞态 |
| #628 | 私人/来源/生命周期共用查询作用域，逐来源复用现有权限 |
| #629 | 历史空来源兼容；异常来源形状不能成为证明 |
| #630 | 3071 数据库保护 Wiki 正文/历史/保留证据，串行化旧历史删除 |
| #632 | 读取与最终响应证据绑定当前空间、KB 和生命周期版本 |

这些 PR 是有依赖的草稿，不代表任一独立启用后已经具备完整 P0。#625 曾发现三处 staticcheck 问题，已在 96603525b 修复，全部 13 项 CI 已通过；#626 与 #627 各 11 项 CI 已通过。其余新增 PR 仍有完整构建检查运行中，见 evidence/ci-snapshot-20261214.json。#630 的软件源 403 失败作业已在保留签名验证的前提下单独重跑。不能将运行中检查写成通过。

最新重新获取基线：suoak/main 为 b8ce9d2f4bd36825b22fafec3bfed649a5e405e1；Tencent/main 为 a67ae905fea9e95b9068ead3334a2ddebcfd344d。已正常合并最新主仓库 main 到集成分支，保留其提交人 UI 精简和运维修复；尚未部署这次 main 合并提交。上游文档 ACL 调研与操作授权架构见 RESOURCE_AUTHORIZATION.md；#2024、#4216、#5807 是 issue，不能当成可直接移植的 PR。

原 #628→#629→#630→#632 的 Wiki 查询/恢复 CI 修复已按正常合并传播，保留原提交及依赖；验证后只移入三份相关文件，未复制整条业务开发分支，见 `evidence/wiki-ci-chain-repair-phase2.json`。集成分支已再次正常合入更新后的 #632；各草稿仍未合入 main，CI 仍须等待实际结果。

## 真实测试证据与限制

测试宿主机在 a1fea5eea789533622befba15f2a46109b1cb061 上通过 89 个测试/子测试事件，失败为 0，覆盖专用 PostgreSQL/SQLite 生命周期与保留事务，包括 3071 触发器、历史正文保留、down/up 及真实 pg_blocking_pids 并发锁等待。测试只使用新建 asset_journal_test 合成数据库及独立 Schema，两个临时测试容器已正常停止。

证据见 evidence/retention-test-host.json、retention-test-cases.json、retention-test-attempts.json。日志 SHA256 为 a3e1589204f812dfdc8fce2dfc23ab330ce17ac1d05d38aad3a47c4b0c09faaa。此运行器只执行 internal/assetlifecycle，不运行应用、前端、真实 MCP 客户端或外部提供方验收。

本地类型、生命周期、统一权限包、资源完整性及适用仓库专项测试、vet 通过。SQLite 新建/旧库升级收敛至 3071 的专项测试通过。Windows 全仓库测试仍有既有文件占用清理及 DuckDB 链接环境限制，不能记为全仓通过；Linux CI 执行适用完整检查，没有关闭安全校验或扩大运行权限。

## 测试环境及 MySQL 隔离

172.30.232.42 已按授权停止并保留 88 个历史 WeKnora 实例，当前保留 8 个运行容器组成一套历史开发测试环境。移除 247 个没有容器引用的历史 KnowHub 镜像标签及 8 个经核验的旧 Docker 镜像包；不执行全局 prune、不删除卷、任务队列、数据库或源文档备份。历史 PostgreSQL 和 Redis 的保留方式、离线导出及校验详见 TEST_CONSOLIDATION.md 和其证据。

宿主机上的 mysql.service 属于其他生产业务：持续 active、PID 1518 未变化，没有修改服务、容器、数据、配置或备份。最新只读观察磁盘可用约 198.7 GB，主应用 28480/health 与前端 28481 均返回 200，运行容器仍为 8 个；见 evidence/host-post-test-health.json。仍使用已建立的固定 SSH/DPAPI 运维连接。

旧应用基线实际为 `7a055a42c9e418280865f2dd10e582e1e2114797`、Schema 3064；已在保留备份、停止旧 Worker 后切换至上述 P0 集成版本和 Schema 3071。只新建本专项验收 KB/文档，不恢复或修改历史业务知识。测试前后原件与检索基线见 `evidence/rest-before-p0.json`；SQL 请求数量尚未测量，不能宣称性能验收完成。不得将其他业务 MySQL 作为测试库。

## 部署与合入前必须完成

1. 实现统一 ResourceAuthorizer 的生产事实适配器：重新计算实际 SID/主体、有效身份/凭证、空间/KB、当前来源权限及策略版本，接入后续文档 ACL 扩展。不得用审核过期快照恢复授权，不得强迫正常文档进入既有企业公开审批流程。
2. 将普通删除和逐资源批量删除接入统一可恢复编排；完成回收站列表、恢复 API/UI、敏感元数据隔离、当前权限及来源核验。整合附件清单、目录/标签、提交人、幂等、模型/索引恢复及持久化任务，恢复过程中保持不可检索。
3. 补全高风险 KB/空间/清空/目录等入口保护和正式资产清理边界；临时清理必须具有持久化来源证明。核心/高风险审批完成前关闭未受恢复保护的破坏性入口，普通删除不增加审批。
4. 补全 Raw SQL 检索与最终输出、全部 Go MCP/8443、RAG/Agent/图谱、缓存和统计；完成 Wiki 定向重算、受控 hold 解决及逐版本来源证明，不能直接通过恢复原文档开放旧正文。
5. 补全各提供方稳定来源身份、同步抑制、临时故障与明确撤权区分、来源授权缓存失效、历史下载链接、跨资源共享权限及外部索引发布版本。不得删除源系统原文档或清空旧队列来绕过并发。
6. 在一个隔离且统一版本的应用/前端/DocReader/Worker/MCP 测试目标部署完整实现，保留旧任务并隔离旧 Worker；执行全部格式、附件 Hash、权限、恢复、提供方、真实 MCP、8443、重启并发、迁移和安全回滚端到端测试，记录截图和 CI。
7. 完成源码评审与适用 CI、完整安全闭环及端到端验收后才合入 main。生产发布单独依据验收结果和上线授权执行；旧 Worker 与旧异步删除任务必须在发布前核查，数据库触发器不能代替存储层保护。
