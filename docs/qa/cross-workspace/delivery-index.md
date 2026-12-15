# 跨空间网页问答交付索引

本索引区分已经执行的验证与尚未通过的发布门槛。应用与隔离运行验收已经完成，生产未部署。

最新：应用main `b262dc10f` 已完成13组运行验收，包含修复后的真实快捷问答检索步骤与C全文预览。权威入口为[最终验收](final-acceptance.md)；旧失败和下方历史门槛均保留。PR638最后提交适用CI全过并已合入；main归档提交仅改变QA工具与文档，生产未部署。

## 代码与设计

| 交付 | 审查入口 |
| --- | --- |
| 授权基础，已合入 main | [PR635](https://github.com/suoak/WeKnora/pull/635)，main `ba519e5decbd989f01fe3c92fa2de376472d42ca` |
| 范围选择、会话持久化、受保护引用与资源 | [PR636](https://github.com/suoak/WeKnora/pull/636)，已合入 main `ba233ca25` |
| 检索、授权、证据、历史、SSE 与来源读取 | [PR637](https://github.com/suoak/WeKnora/pull/637)，已合入 main `7e4fe00e4` |
| 历史布局按消息归属恢复 | [PR639](https://github.com/suoak/WeKnora/pull/639)，46测试及独立复审通过，CI/合入/浏览器复验尚待完成 |
| 当前权限、未来文档 ACL、Web/MCP 差异 | [访问设计](../../design/cross-workspace-web-access.md)、[UI 设计](../../design/cross-workspace-web-ui.md) |
| 源码基线与上游事项状态 | [源码对比](upstream-and-validation.md)；初始 b8 基线统计为历史记录，当前上游 main 为 `e09481552bd15752d450ca08b167d09a75229f5f` |
| 独立安全审查 | [Antigravity 初次审查](antigravity-review-final.md)、[后续复审与修复闭环](review-closure-20261215.md)、[证据/来源审查](source-proof-review-20261215.md)、[SSE 审查](scoped-stream-review-20261215.md) |

主要实现位于 `internal/application/access/web_workspace.go`、`web_knowledge.go`、`web_message_files.go`、`web_message_stream.go`，服务层 `session_web_knowledge.go`、`knowledgebase_web_access.go`，会话处理器 `knowledge_scope.go`、`scoped_stream.go`，以及消息绑定来源路由。前端入口为 `WorkspaceScopeSelector.vue`、`Input-field.vue`、会话页面和引用组件。完整修改文件以各 PR 的 Files changed 为准。

Web 的范围仅由登录用户有效成员权限解析，客户端 ID 只是过滤条件。Personal MCP 继续采用公共知识、私人授权、Key 范围和能力的既有交集；共享底层文档检查不会给 Web 引入 Portal 公共授权。模型与会话归属不随知识所有者改变。未来 ACL 接口保持 all/explicit/none 区分；空集合拒绝检索。多来源 Wiki 必须证明全部来源，不能以单个命中文档证明整个页面。

## 已执行的真实验证

详细矩阵见 [验收状态](acceptance-status.md)。原始失败、修复前截图、被跳过的测试与替代执行均保留。

| 范围 | 实际证据 |
| --- | --- |
| A/B/C 联合、当前 A、指定 B/C、智能推理 | `live-answers/all.json`、`current.json`、`selected.json`、`agent.json` |
| 不同真实 Embedding 与索引 | `live-answers/database-oracle.json`；1024/1024/1536 维，C 为向量索引 |
| 真正公开的 D 不进入 Web，但进入有能力的 Personal MCP | `live-answers/explicit-public-D-exclusion.json`、`portal-mcp*.json` |
| D 成员授权与撤销 | `live-answers/D-grant-cycle.json`；四空间十二项事实及四个来源，撤销后原回答被收回 |
| B 撤权、同会话续聊、历史与 SSE | `live-answers/revocation-continuation.json` |
| 停用账号与恢复 | `live-answers/account-lifecycle.json`；账号与 ABC 成员状态恢复 |
| 文档删除与证据失效 | `live-answers/document-lifecycle.json`；新测试文档经正常异步删除后，旧回答、来源与 SSE 重放均被收回，原语料不变 |
| 空空间删除 | `live-answers/space-lifecycle.json`；独立账号真实创建/删除，目录排除、伪造范围403，零模型调用；账号已停用 |
| 原文权限、预览字节与定位 | `live-answers/source-bytes.json`；Viewer 原文下载拒绝，合法预览内容哈希相符 |
| 真实 UI 登录、范围与联合回答截图 | `live-acceptance/ui-refresh/browser-chat/`；无 mock 路由或合成登录 |
| 重建后的真实 C 手工文档预览 | `live-acceptance/ui-manual-preview/`；d40代码、95测试、类型检查/构建，消息绑定元数据/Chunk/预览200，正文可见，Viewer下载403 |
| 数据分析、Wiki、图片与附件 | `live-answers/data-analyst.json` 与 `live-derived/`，真实工具、字节哈希与拒绝边界；不把不存在的别名算作测试通过 |
| pending 撤权与重连 | `live-pending/` 与 `live-pending-answer/`；分别在准备阶段和实际B引用出现后撤权，回答正文 token 中途撤权尚未验证 |
| 小样本准确率与性能 | `live-benchmark/result.json`，20/20 问题，27/27 期望证据；属于端到端而非纯检索耗时 |
| 数据库并发证据与撤权 | `linux-postgres-final-evidence/`，真实 PostgreSQL17；SQLite 为单独边界验证 |

D 首次默认推理回答虽然召回四个空间，但耗尽 1024 token 输出预算而截断，不能计为通过；独立关闭推理重试才完成十二项事实。两份失败记录均在 `live-answers/`。不得由小语料测试推导通用泄露率为零或生产规模召回率。

## 尚未结束的门槛

实际统一main `ba233ca25` 的镜像构建、切换和语料复核已经完成，前后端均来自同一提交。八组核心、Wiki/图片/附件、五组生命周期、20问及回答正文期间撤权均实际通过；详见 `unified-main-*` 目录。真实浏览器发送与C预览通过，但快捷问答历史进度布局仍需PR639的最终重建确认。早期依赖超时、验收器固定三文档假设失败、模型预算耗尽和浏览器NOT_RUN均保留。

真实浏览器发现的 C 旧接口403、建议500和手工文档不进入预览，分别在745、babc和d40修复，早期失败均保留；实际重建d40已显示正确C原文且无旧接口或建议请求。Wiki、XLSX、图片与附件已分别通过真实工具/API检查。快捷问答进度条的实际检索步骤来源入口也已真实浏览器通过；直接刷新历史页的进度布局竞争另行记录；回答正文token期间的撤权现已实际通过，不能把两次先前失败计为通过。

当前产品PR636/637精确提交的适用CI均已完成通过，跳过项单列。验证脚本与收据由[PR638](https://github.com/suoak/WeKnora/pull/638)单独交付。最终还需要集成审查、按门槛合入 main、从最终 main 统一构建并部署测试环境，再执行最终端到端验收。此前分别部署的后端 bc336 与前端 cd9 不能描述为最终 main 版本。

## 回滚约束

上线配置默认关闭新范围准入。需要回滚时，保留当前证据、历史、来源和 SSE 授权检查，关闭 `KNOWHUB_WEB_KNOWLEDGE_SCOPE_ENABLED` 并使用兼容前端；不得回退到忽略 scoped 历史的旧二进制。测试环境的旧镜像、独立清单与变更前哈希保留，恢复只针对本任务服务，不修改数据库、密钥、已有 Python MCP 或8443入口。生产发布结论待最终 main 验收后给出。
