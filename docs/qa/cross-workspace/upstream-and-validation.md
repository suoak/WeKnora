# 跨空间 Web 问答：基线与验证记录

核验日期：2026-12-15。本文记录执行结果；不是完整 P0/P1 验收证明。

## 源码基线

- `git fetch origin main`：`b8ce9d2f4bd36825b22fafec3bfed649a5e405e1`。
- `git fetch upstream main`：`e09481552bd15752d450ca08b167d09a75229f5f`。
- 共同祖先：`bccb4b151bae403508da77fbb174efc79dc47c1a`。
- `git rev-list --left-right --count origin/main...upstream/main`：2837 / 1303。
- 本地基础层原提交：`36b6329a3`；当前集成分支对应提交：`0b788de6d`。

上游与 KnowHub 已有较大分叉。KnowHub 独有的 `PortalMCPResolver`、`DocumentReader`、`DocumentReadScope`、`DocumentFilter` 等不能被上游文件整体替换。新增 Web 策略必须保留 Personal MCP 的独立授权入口。

## 上游事项实际状态

以下状态通过 GitHub REST issues/pulls API 实查；`merge_commit_sha` 可能是 GitHub 的临时测试合并提交，**不能**据此判定合并，采用 `merged_at` 判断。

| 事项 | 实际类型及状态 | 本次处理 |
| --- | --- | --- |
| [4084](https://github.com/Tencent/WeKnora/issues/4084) | Issue，closed | 作为结构化查询跨空间上下文的回归场景；关闭不等于本项目已验证 |
| [5069](https://github.com/Tencent/WeKnora/issues/5069) | Issue，closed | 保留消息图片检索证据与实时资源访问验证 |
| [6467](https://github.com/Tencent/WeKnora/pull/6467) | PR，closed，未合并 | 参考共享 Agent 的范围说明；不整体合入 |
| [6187](https://github.com/Tencent/WeKnora/pull/6187) | PR，open，未合并 | 参考指定范围启动；保留 KnowHub 现有入口和会话机制 |
| [6813](https://github.com/Tencent/WeKnora/pull/6813) | PR，open，未合并 | 分析 ACL 与检索前过滤；复用本项目已有文档授权引擎 |
| [6645](https://github.com/Tencent/WeKnora/pull/6645) | PR，open，未合并 | 分析知识库读取权限；不能直接套入不同的本地 RBAC |
| [6940](https://github.com/Tencent/WeKnora/issues/6940) | Issue，open | 未来同空间 KB 成员权限需求 |
| [6941](https://github.com/Tencent/WeKnora/pull/6941) | PR，open，未合并 | 只分析兼容接口，不引入尚未稳定的全量后端改动 |
| [6942](https://github.com/Tencent/WeKnora/pull/6942) | PR，open，未合并 | 只分析 UI 与权限语义，不整体合入 |

## 初始化故障与修复

Orca 两个新工作树的 setup 回执为失败，终端实际错误是 `ERR_PNPM_NO_PKG_MANIFEST`。项目本地 hook 为根目录 `pnpm install`，但唯一应用前端包及锁文件位于 `frontend/`，锁文件是 `package-lock.json`。

经用户授权，使用 `orca-computer-use` 修改本项目本机设置为：

```text
npm.cmd ci --prefix frontend --no-audit --no-fund
```

界面显示“已保存”，`orca repo show` 回读一致。没有修改模型、账号、API 或认证配置。仓库同时提供 `scripts/dev/setup-worktree.ps1`，通过 `$PSScriptRoot` 定位前端并传播安装失败。

- `web-access-foundation`：实际安装成功，394 packages，exit 0。
- 当前集成工作树：实际运行新增 setup 脚本，394 packages，exit 0。
- 不将旧 setup 失败记录抹去，也不将后续手动修复写成旧回执成功。

## 已执行的验证

Windows 默认 Go 为 1.24.5，项目要求 1.26.0。使用已缓存的 Go 1.26.0 二进制，进程级 `CGO_LDFLAGS=-lssp` 解决本机 MinGW 链接依赖；未改全局 Go 或 CGO 配置。

| 验证 | 实际结果 | 限制 |
| --- | --- | --- |
| 基础层 Worker：gofmt、go vet、types/access 全包 uncached tests | PASS | Worker 提交的运行记录；不等于不同模型独立审查 |
| Coordinator：`go test -count=1 ./internal/types/... ./internal/application/access/...` | PASS | types 15.511s，access 6.748s；当前集成提交独立运行 |
| Coordinator：`TestWebWorkspaceAccessPersistedMemberships/sqlite` | PASS | 实际 repository + SQLite，覆盖 A/B/C、伪造 D、增加 D、撤销 B、暂停成员、停用空间、停用账号 |
| 同一测试 PostgreSQL 分支首次本地运行 | SKIP | 未配置测试 DSN；不得计为通过 |
| 独立临时 PG17/ParadeDB：同一实际 repository 测试 | PASS | 独立容器、临时 schema、SSH loopback 转发，未访问现有数据库；[结果](database/postgres-result.json)、[日志](database/postgres-test.txt)；容器已清理 |
| 修正 Caller 与新增成员兼容后：`go test -race -count=1 ./internal/types/... ./internal/application/access/...` | PASS | types 9.179s，access 5.347s |
| 修正后的 `go vet ./internal/types/... ./internal/application/access/...` | PASS | exit 0 |
| 测试主机只读预检 | PASS | [preflight.json](preflight.json)，只证明身份、资源和工具，不是业务验收 |

## 独立审查与修正

[独立审查原文](independent-foundation-review.md) 来自 Claude Code / DeepSeek，未将其静态分析写成执行测试。Coordinator 独立核对并处理：

- 严格入口现在要求明确的 `CallerContextKey`，禁止用执行 TenantID/UserID 合成调用者；增加负例测试。
- 在途授权按原有资源验证，不依赖查询顺序。新增成员权限不会扩大原 grant，也不会中断原有有效请求；下一轮重新解析后才纳入新增空间。撤权、角色变更、停用仍拒绝。
- 修正文档中的 Wiki 来源类型路径，并明确旧 API 不携带新字段时应完全绕过新解析器，保留原有共享行为。
- 新路径坚持有效用户、有效成员和有效空间，不以旧认证路径缺少空间状态检查为由放宽。知识库/文档 ID 所属范围验证、后台 QA 的 CloneContext 处理与 ACL 接线交后续集成实现验证，基础层本身不授予 KB/文档权限。

## 尚未完成的发布门槛

QA/Agent/RAG 接线、各工具及来源复核、历史上下文撤权、引用/图片/下载、前端三范围选择、完整真实 PostgreSQL/浏览器 A/B/C/D 测试、不同索引/模型联合检索、95% 证据召回率、Personal MCP 全量适用回归、PR CI、最终 main 测试部署均须分别取得证据。

当前没有生产发布结论；不能将基础层或 SQLite 测试描述为跨空间问答交付完成。
