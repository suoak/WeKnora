# KnowHub 编辑角色知识贡献权限修复

状态：源码修复与验收进行中。未通过全部验收前不应作为生产发布证明。

追加真实验收结果：f51342500 已成对部署测试 APP/Frontend，schema 3064、环境、入口策略、受保护服务均未变且队列暂停全部释放。真实编辑上传根目录四格式、目录两文件和拖拽文件成功，实际提交人正确；多级目录四格式、自己库、共享编辑、manual、HTTP URL、重解析、标签赋值通过。普通文档 Chunk、向量检索和带来源引用的 Wiki 正常。HTTPS example.com 示例被 DocReader TLS 握手错误拒绝，保留失败证据，不计为解析成功；HTTP 示例独立完成解析。真实撤权后旧页面四个队列任务全部终止，86 秒观察中文提示及入口隐藏，文件内容请求为 0；原令牌直接上传/创建均 403，未持久化撤权文件。

只读页面验收又发现列表“添加标签”和卡片/列表菜单标签入口复用了删除权限。追加补修将其限定为实际内容编辑权限，并使已打开标签面板在能力撤销后隐藏、禁止提交；现有组织资产删除策略保留。需以包含这项补修的新候选重新部署和验收，f51342500 的结果不能单独作为最终发布凭证。

2026-12-13 最新进展：按用户追加授权，已删除测试机一份约 46 天前的恢复备份和五个旧 APP 归档，回收 25,504,157,480 字节。容器、运行服务、数据卷和所有现有镜像核对保留；无标签镜像因有子镜像依赖而跳过，未强删。磁盘恢复至约 26.8 GiB 可用。测试 APP/Frontend 已统一切到 329664274 做真实验收，schema 3064 未变，队列暂停全部释放。

**329664274 也不能作为生产候选。** 真实 HTTP 权限矩阵 19 项通过后，multipart 上传暴露 Service 层的第二道所有权限制：`RequireKBContentCreate` 对普通 Web 用户仍调用创建者/管理员规则，返回 `access.ErrForbidden`，HTTP handler 将其包装为 500。受控请求 `515183ac-dc47-4f03-b49f-4b98b88c9413` 的 APP 日志为 `knowledge.go:489[CreateKnowledgeFromFile] error=kb_access: forbidden`。这不是最初生产 403 的原始 Request ID，而是路由修复后捕获的 Service 拒绝证据。

本轮修复让普通人类请求在 Service 层同时满足 Contributor 和精确 KB Editor 写 grant；继续检查新加载目标的私人绑定、删除状态和文档类型。Personal MCP 的 `CheckKBContentCreate` 所有权规则、`add_content` 能力和 KB 范围保持不变，租户 Key 与已授权后台任务也保留原边界。原始 access 拒绝映射为 403/401/404，避免被当作普通 500 重试。新增真实 Service 文件创建测试，核对非创建者编辑进入存储/持久化/排队，而只读、无 grant、read grant、私人绑定变化和 Personal MCP 非所有者均在副作用前拒绝；HTTP 回归也消耗真实的最终创建授权检查。

期间 main/生产已更新至 `0b4251f77e2efd3bcd9f0d693f4a982608871b8a`（Wiki 页计划时区修复），本分支已合入，最终镜像将重建并重新验收。原 329664274 的 37 项 CI 通过、3 项条件跳过仅是历史记录，不能替代新增 Service 修复的验证。测试库模型配置现已通过所属空间 Owner 的正式初始化 API 核验，未放宽 Contributor 的模型管理权限。

## 生产只读诊断

2026-12-13 北京时间观察：APP/Frontend 为 `a02392fb7a6f946d13bc28d20f0b0fa23c3b1638`；DocReader 为 `0f70d32892921bede84b69eb14df189ab5a6d91b`；MCP 为 `84c99adc87447d6abdc6e004b47a6dcbb98d396b`。本次开始时 origin/main 为 `b872c0d3968d0bdb724143d9a22b64b2d9af56c3`。生产与 main 并非同一版本；两版文件上传、URL、manual 路由都组合了 `OwnedKBOrAdmin` 和 `KBAccessWrite`。

在只读事务中查询实际生产 `audit_logs`、`users`、`tenant_members`、`knowledge_bases`、`kb_shares`：

- sunxiaohua 的用户 ID 为 `0492e181-16aa-42d3-b563-a192c14e88cb`，有效账号。
- 目标库 `c0996d8e-d6b9-4589-ae39-bba2f34985ac` 属于空间 10009（开发-嵌软），创建者为 `0d66f686-9336-45c9-8452-fbe9d5758470`，非该上传用户，类型 document。
- 北京时间 **2026-12-11 16:12:50.861874**、**16:15:00.717097**：`rbac.access_denied`，actor_role=`contributor`，tenant_id=`10009`，method=`POST`，request_path=`/api/v1/knowledge-bases/:id/knowledge/file`，details.raw_path 为实际目标 KB 路径，details.required_role=`admin`。
- 当前成员关系已是 admin，更新时间为当天 16:54:37.794702。用户确认这是临时解决上传的人工升权。本次不更改其角色。
- 当天 17:08:05.845741 记录 admin 身份 `knowledge.created`、outcome=`accepted`，标题为所报 PDF。这证明升权后的接受，不证明 contributor 问题已修复。
- 目标库仅查到一条已于 11 月 30 日删除的 viewer 共享记录。

首次查询时 APP 容器始于 12 月 12 日，保留容器列表只有当前 APP；当前 Docker 日志在故障时间范围内没有匹配记录。未取得截图 Request ID，不能虚构原始 APP `have/need/creator` 日志。审计已独立记录原请求空间、角色、路径、拒绝要求；源码对应错误文字由 `RequireOwnershipOrRole` 唯一发出，路由中对应 `OwnedKBOrAdmin`。只读查询确认目标库没有 `feishu_private_kbs` 绑定。这里的 CreatorID 为当前库记录，历史 APP 原始 creator 字段未取得。

2026-12-13 02:10 北京时间再次只读查询：生产 APP/Frontend 已由其他发布更新至 `fab8e1129559ab2c9a9f95a03943b42b0ce69a2f`（main #610）。本分支已合入该 main，保留其 Wiki 单页恢复修复。本专项没有切换生产服务，也没有撤回 sunxiaohua 的临时管理员角色。

独立账号已在现有测试环境通过正常注册/成员 API 成为同空间 contributor，非库创建者。真实 multipart 上传复现 HTTP 403，Request ID 为 `adaf789b-9e2f-49ac-9b07-30a7808c738f`。测试 APP 日志为：`[rbac] ownership/role insufficient user=36b3962f-9133-420b-af93-275d0d14b1b8 have=contributor need=admin creator="eedabb8c-801f-4b7a-a8a9-80042b813bd9"`，路径为该受控测试库的 `/knowledge/file`。这是受控复现证据，不是原生产请求的日志。

## 修改前后矩阵

| 访问身份 | 原普通贡献权限 | 修复后普通贡献权限 | 管理/删除策略 |
|---|---|---|---|
| 同空间 contributor，非创建者 | 所有权守卫拒绝 | 目标库 Editor 写授权通过即可贡献 | 保留现有策略 |
| 同空间 contributor，创建者 | 允许 | 允许 | 保留现有策略 |
| viewer，含降权后的创建者 | 拒绝 | 拒绝 | 保留现有组织资产删除策略；不将“所有删除均拒绝”作为新规则 |
| 未共享的跨空间用户 | 拒绝 | 拒绝 | 不变 |
| 跨空间共享 editor，且角色满足 contributor | 可能被创建者守卫误拒 | 按实际共享范围允许 | 不授予 KB 管理权限 |
| 共享 viewer / 仅智能体可见 | 拒绝 | 拒绝 | 不变 |
| 他人私人库，即使本空间 admin | 拒绝 | 拒绝 | 不变 |
| Scoped API Key | capability + KB 范围 | 保留 ingest 和 KB 范围约束 | 不变 |
| 8443 / Go Personal MCP | 独立入口约束 | 保留入口约束 | 不变 |

普通贡献范围：文件/URL/manual 创建、目录创建/重命名、文档更新、摘要重生成、manual 更新、重新解析/取消、图片信息、文档标签修改、目录内移动、已有同空间跨库移动。跨空间文档移动仍被原规则拒绝。FAQ、Chunk 删除、Wiki 管理、KB 模型配置、成员管理不在本次放宽范围内。

## 上游

拉取 Tencent/WeKnora main 为 `ff44a4e2e8ac912443ee30cb196edb16863e30a3`，仍保留上传 `OwnedKBOrAdmin`，没有直接解决本次企业协作要求的已集成补丁。本次复用现有 Contributor、KBAccessWrite、操作授权 grant、共享 cap 和 API-key gate，定制调整普通贡献路由及 body 型操作的重复所有权检查；不全局更改所有权策略。

- [#5295](https://github.com/Tencent/WeKnora/issues/5295)：同空间细粒度 KB ACL 提案，仍 open；不是可直接应用的上传修复，也不在本次增加数据库 ACL 的范围。
- [#3098](https://github.com/Tencent/WeKnora/issues/3098)：共享只读 UI 与实际权限问题；保留共享授权优先原则。
- [#2991](https://github.com/Tencent/WeKnora/issues/2991)：编辑角色加载管理员配置依赖失败；不借此放开核心模型/基础设施配置。
- [#4741](https://github.com/Tencent/WeKnora/issues/4741)：共享上传使用错误空间模型；保持目标库执行空间和原始调用者身份分离。
- [PR #6309](https://github.com/Tencent/WeKnora/pull/6309)，审阅 head `6ad98a8764deed44f04eab712baa55f76baeabe5`，仍 open：确有同空间编辑协作补丁，但使用新增 `Owned*OrContributor` 同时放宽 Chunk 删除、Wiki CRUD/维护、FAQ 等路由，范围超过本次授权边界；且不包含 KnowHub body 型 handler 中的重复创建者检查、全局上传队列实时能力探测。复用其 Contributor 语义，不整包 cherry-pick；本次限制在普通文档贡献路由并保留管理/删除守卫。
- [PR #6941](https://github.com/Tencent/WeKnora/pull/6941)，仍 open：新增 `kb_members`、visibility 与迁移；普通 tenant 库仍沿用 creator/admin 策略，不能直接解决本次场景，也不符合本次优先无迁移要求。
- 已合并的 [PR #3408](https://github.com/Tencent/WeKnora/pull/3408)、[PR #3416](https://github.com/Tencent/WeKnora/pull/3416) 修复跨空间授权问题；本次保留 `KBAccessWrite`、实际 grant、API-key 范围以及原始 caller 与执行空间分离的安全链路。[PR #2250](https://github.com/Tencent/WeKnora/pull/2250) 的原文件下载 Editor 边界不放宽。

## 验证和发布

PR：[suoak/WeKnora #611](https://github.com/suoak/WeKnora/pull/611)。初版运行时 `131ba29ec6c242f33fe2a17c9a6589df8f033470` 已作废：新增浏览器回归发现确认组件立即关闭与异步权限探测冲突，导致合法确认未进入队列。修复为探测期间保持确认对象和弹窗有效，显示等待状态，保留显式取消与身份切换拒绝。最终候选需以包含该修复的后续 SHA 和新镜像为准。

本地最新一轮状态机/权限/上传队列测试 42/42 通过，其他目录/确认测试 26/26、全局拖拽测试 9/9 在前轮通过；前端类型检查和 Vite 构建通过。包含新增的 403 停止同库排队、无自动重试、其他库独立处理测试。新增浏览器用例使用真实浏览器与模拟 API，不能替代真实后端角色验收。

最终本地专项浏览器 5/5 通过：未加载权限默认关闭、只读隐藏入口、确认前撤权零文件请求、上传 403 停止同库排队并隐藏重试/重新解析、11 文件批量中 10 成功和 1 失败完整呈现。确认组件按需挂载时立即初始化文件状态；异步权限校验期间保持弹窗、显示等待状态，拒绝后销毁确认组件。任务行及批量重试仅在当前目标库能力已加载且允许时显示，并继续在执行时重新向后端校验。

Windows 原生 Go 初次链接失败：pg_query_go 的 `__stack_chk_fail`。追加 MinGW 外部链接 `-lssp` 后，middleware/handler/router 的选定回归通过，另行执行的完整 access 测试通过。service 原生 Windows 链接仍缺 `-lrstrtmgr`，没有记作通过；Linux 专项 CI 的 service 提交人/文件创建测试通过。新增 HTTP 路由矩阵使用真实路由、中间件与 handler，持久化/解析为 stub，因此文件扩展名矩阵不是实际 PDF/DOCX/XLSX 解析验收。

专用 CI 为 `.github/workflows/kb-content-write.yml`，初版 131ba 的专项权限任务通过。初版镜像构建 [49005130606](https://github.com/suoak/WeKnora/actions/runs/49005130606) 通过；下载后已校验归档 SHA256、Docker image config/revision 和全部 layer diffID，但因上述浏览器问题已明确作废，没有部署到测试或生产。最终版本必须重新构建 APP/Frontend 同 SHA 镜像，不能沿用初版的镜像通过记录。

基线真实 Personal MCP 验证：普通入口 14 个工具，8443 只读入口 10 个工具，两者读取库列表均成功且只包含专用 Key 选定的受控库。尚需在新版本部署后重复验证。8443 的原有默认 REST 拦截及 Go Personal MCP 路由不改动；权限探测使用 POST，避免绕过入口写限制。

此前发布曾被测试机 I/O 22–38% 和磁盘不足拦截；未降低资源守卫阈值。用户追加清理授权后已恢复容量并统一测试部署，详见顶部最新进展。完整 CI 的旧上传浏览器夹具也已补齐能力探测响应并通过。当前仍需验证新增 Service 修复后的真实角色上传、撤权排队、解析/Chunk/向量/Wiki；尚未合入 main 或发布本专项到生产。不能将基线、管理员成功上传或只通过路由探测作为本专项验收。

测试数据均为独立受控账号/新库。私有隔离夹具因当前测试模式没有启用私人库创建 API，只为新建空测试库插入私有绑定标记；没有更改历史数据或创建者，这不构成生产修复。普通解析和有界 Wiki 夹具已准备，尚无成功贡献记录，不能记为解析通过。未执行数据库迁移、全库重建索引、全量 Wiki 重跑或与本专项无关的数据库备份。

## 修改文件

- 后端运行时：`internal/router/routes_knowledge.go`、`internal/router/rbac.go`（注释）、`internal/handler/knowledge.go`、`internal/application/access/content_create.go`。
- 前端运行时：`frontend/src/api/knowledge-base/index.ts`、`frontend/src/components/UploadConfirmHost.vue`、`frontend/src/components/upload-tasks/UploadTaskRow.vue`、`frontend/src/components/upload-tasks/UploadTasksPanel.vue`、`frontend/src/stores/ui.ts`、`frontend/src/stores/uploadQueue.ts`、`frontend/src/stores/uploadTasks.ts`、`frontend/src/stores/uploadTasksState.ts`、`frontend/src/views/knowledge/KnowledgeBase.vue`、`frontend/src/views/knowledge/components/KbFolderTree.vue`、`frontend/src/views/knowledge/components/UploadConfirmDialog.vue`、`frontend/src/views/platform/index.vue`。
- 测试：`internal/router/knowledge_content_write_test.go`、`internal/application/access/content_create_test.go`、`internal/application/service/knowledge_create_test.go`、`internal/handler/knowledge_mutation_admission_test.go`、`internal/handler/knowledge_move_gate_test.go`、`frontend/src/stores/uploadQueue.test.ts`、`frontend/src/views/platform/fileDrop.test.mjs`、`frontend/tests/knowledge-folders/main.ts`、`frontend/tests/upload-reliability/batch.spec.ts`。
- CI 与报告：`.github/workflows/kb-content-write.yml`、本文。

`internal/middleware/rbac.go`、`internal/middleware/kb_access.go`、`internal/application/access/ownership.go`、`internal/application/access/knowledgebase.go`、`internal/handler/rbac_lookups.go` 经核查复用既有实现，没有全局放宽 OwnedKBOrAdmin。Office DRM、文件大小、上传幂等和提交人写入链路均未改动。
