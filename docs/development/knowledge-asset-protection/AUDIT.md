# 源码差异和删除风险矩阵

基线和现场信息见 [DESIGN.md](DESIGN.md)。本报告是静态调用点盘点和重点路径审计；不能声称所有分支已经逐项动态验证。

## 上游复用对照

2026-12-13通过GitHub连接读取PR元数据及文件补丁，原始摘要见 [upstream-prs.json](evidence/upstream-prs.json)。合并状态以merged_at判定，不使用merge_commit_sha非空推断合并。

| 上游PR | 已合并 | suoak/main等效能力 | 可移植/依赖冲突/企业适配 |
| --- | --- | --- | --- |
| [6867](https://github.com/Tencent/WeKnora/pull/6867) | 否 | 部分：有认领、取消和异步删除；finalizing遗漏 | 74文件大改，不能整包移植。需适配文档ACL、个人飞书精确协议、事务计费、CAS和生命周期任务版本；孤儿终止及异步队列扫描待逐项验证 |
| [6756](https://github.com/Tencent/WeKnora/pull/6756) | 否 | 无：删除只判断pending/processing | 可复用语义，改用现有isInFlightParseStatus，覆盖finalizing；本分支已改并增加实际DeleteKnowledge回归 |
| [5583](https://github.com/Tencent/WeKnora/pull/5583) | 否 | 部分：有Catalog和绑定计数，整库原件仍用全局fileSvc | 必须适配，复用绑定后端和删除核验用于经授权purge；普通trash不得走物理删除。依赖原件清理repository、存储定位元数据和重试 |
| [5567](https://github.com/Tencent/WeKnora/pull/5567) | 否 | 无：无来源仍先cleanup | 可移植前置来源判定；保持现有Personal/Legacy来源拒绝，FAQ无源保留索引；本分支已改 |
| [5377](https://github.com/Tencent/WeKnora/pull/5377) | 是 | 无：本地普通reparse无引擎preflight | 已合上游不代表fork已有，实际缺口与历史135源码报告一致；本分支适配构造Reader检查及nil依赖；不宣称构造成功代表远端在线 |
| [1643](https://github.com/Tencent/WeKnora/pull/1643) | 否 | 未见相同游标失效实现；有企业来源协议 | 不能直接用于用户删除：游标失效可能导致重新导入，必须先有稳定来源抑制。系统合法更新/源删除单独适配 |
| [3172](https://github.com/Tencent/WeKnora/pull/3172) | 否 | 部分：现有/folders/empty仅空目录删除 | 可借范围计算/路径校验，不能接其破坏性异步删除。目录批量必须按本专项风险和可恢复事务执行 |
| [4532](https://github.com/Tencent/WeKnora/pull/4532) | 是 | 无：CleanupOldLogs仍旧INTERVAL SQL，未见每日调度 | 这是同步日志保留，并非知识资产保留；可独立适配，不可用来宣称回收站已实现；避免清理审批/恢复证据 |
| [1347](https://github.com/Tencent/WeKnora/pull/1347) | 是 | 有AuditLogRetentionRunner及容器接线 | 不重复移植；资产历史另设不可被普通90天审计清理误删的存储/保留策略 |
| [5287](https://github.com/Tencent/WeKnora/pull/5287) | 否 | 部分：真实actor存储和任务Initiator恢复已有，activity actors映射未见 | 展示映射可适配，不能把端点合成ID当真实员工；风险按已验证人跨凭据累计，系统治理权限不授正文读取 |

额外检索：最新删除/资源PR和trash标题搜索已执行，未发现标题直接含trash的PR；这不能证明上游完全没有回收站。还发现 #6968 原子解析发布/异步交接、#6941 KB ACL、#6644 会话附件回收、#6946 临时文档后端、#6908 GitLab ref同步。其详细依赖和等效性尚未审核，不自动移植。archive/retention泛词搜索结果噪声高，不把所有命中计为资产生命周期实现。

## 调用链与风险

| 入口及文件 | 当前链路 | 分类/风险/接入要求 |
| --- | --- | --- |
| handler/knowledge.go DeleteKnowledge、BatchDeleteKnowledge、ClearKnowledgeBaseContents；router/routes_knowledge.go | 权限校验 -> 删除payload -> ProcessKnowledgeListDelete -> 私有cleanup scope -> DeleteKnowledgeList -> plan -> execute | 用户组织资产；P0改trash。异步payload私有scope仍不等于可销毁授权；旧payload必须受保留栅栏 |
| service/knowledge_delete.go execute | 标记deleting -> 取消任务 -> 向量/Wiki/Chunk/图谱清理 -> 删标签 -> 软删知识 -> 物理原件/图片 -> 配额减少 | 极高风险；现有soft delete并不可恢复，资源已删。必须保留为受控底层清理 |
| handler/knowledgebase.go -> service/knowledgebase.go DeleteKnowledgeBase/ProcessKBDelete | 软删KB -> 异步取消 -> embeddings/chunks/files/images/graph/rows | 整库极高风险，尚无可恢复整库能力前关闭用户入口；临时KB仅精确证明后清理 |
| knowledge_folder_explicit.go | 空目录校验 -> repository删除目录记录；有文档返回冲突 | 无文档销毁，不应误改为全局禁止；非空目录未来需要范围计划 |
| tenant.go DeleteTenant -> repo.DeleteTenant | 空间软删；实际DB级联及各后台GC需进一步核查 | 用户空间极高风险；空间删除门禁不能只禁前端 |
| user.go DeleteUser -> userRepo.DeleteUser | 用户行删除；未见服务直接DeleteKnowledge | 资产不得跟随用户销毁；迁移FK/触发器及历史链接待逐项核查 |
| chunk.go DeleteChunk/DeleteChunks/DeleteChunksByKnowledgeID -> chunkRepository | 授权后直接删除Chunk；其他路径处理索引 | 正文可为不可再生资产；用户需可恢复修订，内部reparse需受控原因和原件完整性 |
| handler/wiki_page.go / agent/tools/wiki_delete_page.go -> wikiService.DeletePage | 删除页面/修正链接 | 手工Wiki正文是正式资产，不能当纯派生缓存；生成页面需来源证明及定向恢复 |
| datasource_service.go 1646/1664、2581/2584 | DeleteKnowledge(List) -> HardDeleteKnowledge(List) | 替换/删除复用链，正式资产硬删绕过点；需分SOURCE_DELETED、REVISION_REPLACED、USER_TRASH |
| datasource_sink.go 229/236、327/334 | 收据/映射绑定 -> DeleteKnowledge -> HardDelete | 同步底层绕过点；要保留组织资产及历史映射，不能只改普通handler |
| datasource服务删除配置入口 | 删除来源及后台同步相关状态 | 删除配置不等同于资产销毁，防止丢失稳定身份/撤权证据 |
| mcpserver/tools_ingest.go 167 | 重导入覆盖旧文档时DeleteKnowledge | REVISION_REPLACED，不能全局替换成USER_TRASH导致错误抑制，也不能继续先销毁再导入 |
| knowledge_delete_plan.go deleteReferencedKnowledge | 持久化session/temp/clone关系 -> 私有上下文 -> DeleteKnowledgeList | TEMP_RESOURCE_CLEANUP或版本清理，必须额外证明非正式资产，不能由外部reason伪造 |
| evaluation.go/evaluation_runs.go/web_search_state.go | 临时KB创建/记录 -> DeleteKnowledgeBase | 合法临时清理，不应增加员工审批；需临时归属和正式资产分界 |
| knowledge_process.go、knowledge_replace.go、knowledge_clone_move.go | cleanupKnowledgeResources / cleanupManualKnowledgeResources / 版本替换 | REPARSE_CLEANUP/REVISION_REPLACED，保留不可再生源和已保护资源 |
| repository/knowledge.go HardDeleteKnowledge(List) | Unscoped物理删知识行 | 当前无生命周期保留限制，所有调用必须精确核查；不可只收口service |
| knowledge_housekeeping.go | 失联pending/processing/finalizing/deleting转failed，Wiki恢复调度 | 当前主要修复任务状态而非原件GC；未来必须排除非active并验证版本，不能重新发布回收资产 |
| file/resource_catalog.go、resourceReleaser | Release绑定计数 -> DeleteFile；nil Catalog按旧逻辑直接删 | 缺Catalog/旧原始路径不能保证保留，回收前注册和保留关系不可省略；物理驱动也要防护 |

检索与直接读取重点文件组：application/access文档读取；repository knowledge/chunk/wiki和各索引引擎；service portal_mcp/portal/retriever/wiki；mcpserver personal、tools_search/tools_read/tools_ask及知识读取工具；resource grants与文件handler。当前尚无统一生命周期判断，现有来源/私人ACL不能替代生命周期隔离。

完整静态匹配列表由同目录扫描脚本生成；调用点存在不代表该分支可从外部到达，移植前必须继续核查权限和事务。

## 本批源码评审

- 6756改用已有状态判断函数，减少取消/reparse/delete判据漂移；保留原有删除授权。
- 5567在任何资源cleanup前拒绝无来源；不改变上传/飞书OAuth/导入审批。
- 5377使用Worker相同的引擎、规则、override合并路径，仅构造Reader；nil tenantService不再panic。不以引擎preflight代替来源授权或文件存在/Hash核验。
- 这些修复不构成回收站或资产保护完成；现有正常删除仍会销毁资源，禁止将本批单独宣传或发布为V2.0安全闭环。
