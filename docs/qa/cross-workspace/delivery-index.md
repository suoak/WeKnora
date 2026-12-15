# 跨空间网页问答交付索引

本索引区分已经执行的验证与尚未通过的发布门槛。当前不是生产发布批准，也不是最终 main 验收。

## 代码与设计

| 交付 | 审查入口 |
| --- | --- |
| 授权基础，已合入 main | [PR635](https://github.com/suoak/WeKnora/pull/635)，main `ba519e5decbd989f01fe3c92fa2de376472d42ca` |
| 范围选择、会话持久化、受保护引用与资源 | [PR636](https://github.com/suoak/WeKnora/pull/636)，本轮提交 `40f6c76223959d58bf6fc69264c4d86dc6cdb15f` |
| 检索、授权、证据、历史、SSE 与来源读取 | [PR637](https://github.com/suoak/WeKnora/pull/637)，本轮提交 `e02c9def9a465aa9ef4b145d9ad755ae47d8bac6` |
| 当前权限、未来文档 ACL、Web/MCP 差异 | [访问设计](../../design/cross-workspace-web-access.md)、[UI 设计](../../design/cross-workspace-web-ui.md) |
| 源码基线与上游事项状态 | [源码对比](upstream-and-validation.md)；初始 b8 基线统计为历史记录，当前上游 main 为 `e09481552bd15752d450ca08b167d09a75229f5f` |
| 独立安全审查 | [Antigravity 审查](antigravity-review-final.md)、[证据/来源审查](source-proof-review-20261215.md)、[SSE 审查](scoped-stream-review-20261215.md) |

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
| 小样本准确率与性能 | `live-benchmark/result.json`，20/20 问题，27/27 期望证据；属于端到端而非纯检索耗时 |
| 数据库并发证据与撤权 | `linux-postgres-final-evidence/`，真实 PostgreSQL17；SQLite 为单独边界验证 |

D 首次默认推理回答虽然召回四个空间，但耗尽 1024 token 输出预算而截断，不能计为通过；独立关闭推理重试才完成十二项事实。两份失败记录均在 `live-answers/`。不得由小语料测试推导通用泄露率为零或生产规模召回率。

## 尚未结束的门槛

真实浏览器已发现 C 引用抽屉误用旧接口导致403，以及被禁止的追问建议误报500。`74520b881` 修复调用上下文、停止不受支持的建议请求并将后端拒绝映射为403；21项前端回归与 Linux 建议策略测试通过，重建后的真实浏览器预览仍需单独验收。Wiki、XLSX、图片/附件的真实派生内容验收也尚未完成。

本轮新提交已经推送，触发新的 CI；旧提交全绿不能替代新提交检查。最终还需要集成审查、按门槛合入 main、从最终 main 统一构建并部署测试环境，再执行最终端到端验收。此前分别部署的后端 bc336 与前端 cd9 不能描述为最终 main 版本。

## 回滚约束

上线配置默认关闭新范围准入。需要回滚时，保留当前证据、历史、来源和 SSE 授权检查，关闭 `KNOWHUB_WEB_KNOWLEDGE_SCOPE_ENABLED` 并使用兼容前端；不得回退到忽略 scoped 历史的旧二进制。测试环境的旧镜像、独立清单与变更前哈希保留，恢复只针对本任务服务，不修改数据库、密钥、已有 Python MCP 或8443入口。生产发布结论待最终 main 验收后给出。
