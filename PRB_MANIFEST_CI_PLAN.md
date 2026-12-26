# PR-B 隔离 Linux / PG17 验证接线方案（未授权执行）

## 当前接线与复审范围

原生组仅使用已批准的官方 PG17 摘要。检索组在原生容器清理后单独启动已批准的 Linux amd64 ParadeDB 子清单。两个完整引用见 `scripts/ci/prb_manifest_pull_pg.sh`，禁止浮动标签或镜像站回退。仅原生引用作为 `pg_image_digest` 输入。两组都必须通过，包括版本、halfvec、BM25、中文分词、preTopK 和完整 HTTP 证据。

checkout 深度 2，先验证父对象可读。仅 guard 容器只读挂载当前 workflow，保留 .dockerignore。测试容器经 host 网络访问本作业 loopback 端口，短期 DSN 仅注入该容器进程环境。构建失败仅发布状态，无原始构建日志。新增双连接授权变更、取消释放、混合资产读取和回环 HTTP 验证，本地没有运行 Linux 或 PG。

## Increment 4 历史草稿（以当前接线为准）

以下是932658db6之后的新审阅差异，未改写该固定独审对象，准确commit见 `PRB_MANIFEST_INCREMENT4.md`。新增 `.github/workflows/prb-manifest-isolated.yml` 只有 `workflow_dispatch`，没有push/PR触发；本地尚未执行workflow、构建Linux镜像或启动PG容器。

`scripts/ci/prb_manifest_run.sh` 使用精确受审40位SHA和另行批准的 `paradedb/paradedb@sha256:...` 输入，复用原native builder，冻结recipe hash，编译8个race测试二进制。每job唯一loopback PG17和*_test库，短期密码立即mask、仅进受限临时env文件和测试进程，非superuser fixture角色建随机schema、池最多4连接；cleanup删除本job容器及匿名volume。原始测试Output只在临时目录，发布工件前全部剔除，禁止DSN/环境dump/任意正文进入工件。

`prb_manifest_required.json` 冻结实际存在的测试名，Go静态测试验证workflow合同和源码声明，Python证据解析器要求所有必测名唯一PASS与package PASS，任意skip/fail/缺失/重复PASS均失败。构建/测试/资源失败不会产生验收PASS。

本地已写、真实执行仍NOT_RUN：0/1/256/2048/2049/9886的PG逐ID oracle与<=2048旧授权差分、2049旧snapshot预算拒绝、2049页无漏重/空页total、matches邻接差分、epoch/跨租户/wholeKB deny/private/evaluation/receipt负例、真实双连接commit barrier、300 stale candidates的keyword/vector preTopK，以及真实认证Personal路由的发现/metadata/list/search/read/page/matches/grep/mixed/off/Wiki/撤权/并发。HTTP使用PG，不需要SQLite FTS才能编译本fixture；Linux仍沿既有native标签合同编译。新的PG fixture是合成DDL和触发器，不调用迁移或AutoMigrate。

后文“NOT_IMPLEMENTED”表保留增量3历史状态；以上范围已补代码，并不表示实际SQL、HTTP或Linux race通过。Unicode/filter/rank全差分、key/source/lifecycle/ABA完整PG并发矩阵、取消释放与成本测量等仍待补齐。production继续默认off未装配；仍需后续独审与Home批准具体source SHA/镜像digest的单次执行。

本方案是本地供独审的计划，不是 workflow、push、Draft PR 或 dispatch 授权。代码增量 parent 为 `128977cdc5d4b6da180f1dafc240a2298afd1f91`；准确受审 source SHA 由本增量报告记录。实际执行前，Home 批准一次明确 SHA 的 dispatch，且完成不同模型独审。production composition 仍未装配 manifest，配置默认 off。

## Source / native build 合同

- GitHub-hosted Linux amd64，`permissions: contents: read`；checkout 输入必须是经批准的 40 位 SHA，`persist-credentials: false`，checkout 后比对 HEAD、tree、parent。禁止用分支名代替 source。
- 参照仓库 `.github/workflows/feishu-worker-source-native.yml` 的 test-only stage：从准确 SHA 的 `docker/Dockerfile.app.knowhub-release` builder 派生，不改生产 Dockerfile，不构建/导出 runtime，不执行迁移。复用既有 Go/CGO、DuckDB 下载和已校验的 AnyDoc native archive、gojieba 字典依赖合同。记录 recipe 和 native archive 的 SHA256，不替换本机工具链。
- 测试二进制须在同一受审 source/native builder 构建，`CGO_ENABLED=1`；已有 native 示例使用 `-tags anydoc`，本任务的 SQLite handler/router 还需既有 `sqlite_fts5` 合同。先明确合并 build tags，再冻结命令，禁止因 link failure 改成未测试的替代实现。
- Linux native recipe SHA256 (Git LF blob) `539762700d42e3a2bb3128aabbb3dc4a35a3e87ff9402821fe9cd13fcbd73302`. Windows CRLF checkout bytes must never supply the CI pin.
- 每 job 超时建议 45 分钟、测试进程 10 分钟，Go `-p 2`、无大规模 fixture；资源预算经 Home 确认。超时/未启动/无匹配测试/任意 skip 不构成 PASS。

## 临时数据库合同

实际 PR-B 测试变量是 `PRB_MANIFEST_TEST_POSTGRES_DSN`，定义和 guard 位于 `internal/testutil/prbmanifest/dsn.go`；本方案不复用任何旧 secret 或猜测其它 DSN 变量。

guard 只接受带显式短期用户名/密码、literal loopback IP、显式合法端口、`*_test` 库名的 postgres URL，要求 `sslmode=disable` 和 1–10 秒 `connect_timeout`，拒绝其它 query 参数（包括 host override）、多值、外网及非 test 库。错误文本不含输入。`prb_manifest_postgres` build tag 下的 `TestPRBManifestPostgresResourceContract` 在缺/非法 DSN 时硬失败，不 skip；要求 PG17、同时两个 backend、随机 schema CREATE/DROP 权限、read-only REPEATABLE READ。

每 job 只启动自己的 PG17 容器/服务，只映射 `127.0.0.1` 随机空闲端口，不借业务 DB。普通 PG17 支持 manifest/content；检索 SQL 需要 `pg_search`/halfvec，因此检索 job 必须复用仓库现有 `paradedb/paradedb:v0.22.2-pg17` 的扩展合同，并冻结经审核的 image digest。当前未验证该 image 在本 source 上的可运行性。

GitHub `services.env` 在 step 运行前初始化，不能直接引用之后生成的密码。最小可审接线可由 job step 生成随机密码并立即 `add-mask`，再启动 job-local PG17 服务容器（等价的每 job 隔离服务），通过 stdin/临时仅用户可读 env 文件传给容器，禁止 password/DSN 出现在 shell trace、命令行或 artifacts。临时 env 文件仅 RUNNER_TEMP，trap 清理；不写仓库/长期 secret/GITHUB_ENV。这项具体接线仍需独审，未经批准不创建容器。

每 run 唯一 `prb_<run>_<attempt>_test` 数据库，fixture role 只拥有该库及自建 schema 的必需权限，连接池至少 2、至多 4。bootstrap 管理权限只初始化该临时库和必需扩展，不给测试进程 superuser。DSN 仅以进程环境传给测试二进制；共享到其它宿主/业务库/源 MySQL/172.30.232.42 一律禁止。只清理 job 创建并验证名称的容器、volume、库/schema。

## 必测与工件门禁

已写的资源门禁（本地真实 PG **NOT_RUN**）：

```sh
go test -tags prb_manifest_postgres -json -count=1 -timeout=30s ./internal/application/repository -run '^TestPRBManifestPostgresResourceContract$'
```

已写的本地状态机/SQL 结构测试（不替代真实 PG）：

```sh
go test -race -json -count=1 -timeout=10m ./internal/config ./internal/types ./internal/testutil/prbmanifest ./internal/application/access ./internal/application/repository ./internal/application/repository/retriever/postgres -run 'TestPersonalMCPManifest|TestPortalManifest|TestPRBManifestDSNGuard'
go test -race -tags anydoc,sqlite_fts5 -json -count=1 -timeout=10m ./internal/application/service -run '^TestPortalManifest'
```

Linux 必须显式确认 `TestPortalManifestOrdinarySQLParses/keywords` 和 `/vector` 均 PASS。该 native parser 在本地 Windows 曾发生 `0xc0000005` 外部 C 调用异常，现位于 `!windows` 测试文件，本地解析结果为 NOT_RUN（先前尝试为 FAIL/native crash）；可移植的 `TestPortalManifestOrdinaryPolicyPrecedesOnlyTopK` 只做 SQL 结构断言，不冒充解析通过。

以下门禁尚未编写完整，不得用上述资源 probe 或结构测试代替，也不得因没有对应 Test 名而通过：

| 门禁 | 最小 fixture / 断言 | 当前状态 |
|---|---|---|
| PG 等价与独立 oracle | 0/1/256/2048 小库旧 snapshot vs manifest 逐 KB/逐 ID；2049/9886 逐 ID SQL oracle；真实触发器 epoch | NOT_IMPLEMENTED / NOT_RUN |
| PG body/list/search differential | 同事务 count/page、sanitize 后 Unicode title、literal %/_、排名/tie、原 chunk 顺序、matches 邻接去重、1000 bound | NOT_IMPLEMENTED / NOT_RUN |
| PG preTopK | keyword/vector 授权在唯一 final LIMIT 前；大量 disabled/failed/nonordinary deny、缺坏 epoch、错 tenant/KB/chunk、private/evaluation/source/lifecycle、stale canonical index、invalid dimension | NOT_IMPLEMENTED / NOT_RUN |
| PG fresh / race | 至少双连接 barrier 确认 commit 顺序：候选后撤 key/policy/portal/source/lifecycle；相同计数换 ID/删重建/ABA；取消释放连接 | NOT_IMPLEMENTED / NOT_RUN |
| HTTP / direct consumers | 已认证合成 principal/key，经完整路由 list KB/metadata/list/search_documents/read/page/matches/search_knowledge/grep；mixed small/manifest；各 consumer/final 撤权；off 回退；Wiki 拒绝 | 新服务状态机测试已写，HTTP NOT_IMPLEMENTED / NOT_RUN |
| legacy / unsupported / off | SQLite/native-owned/未知 driver/private/fixed/legacy 不误走 manifest；关开关所有入口、无 exact receipt nil/空 IDs 不放行 | 本地状态机部分覆盖，完整 Linux/HTTP NOT_RUN |

将来 workflow 必须在执行前冻结**全部具体 Test 名单**，解析 `go test -json` 确认每个必需测试都有唯一 package-qualified PASS、无 skip、无 fail，命令退出 0；缺少测试、NOT_IMPLEMENTED、空匹配都硬失败。不得现在发布一个只运行资源 probe 的绿色验收 job。

source 工件只包含：准确 commit/tree/parent、recipe/native/test binary SHA256、Go/CGO/OS/arch、非敏感 image digest、冻结命令和 Test 名单、过滤后的测试 JSON 与汇总、fixture规模/随机schema已清理结果、exit code/耗时/NOT_RUN 原因。DSN/用户名密码/环境 dump/连接错误原文/数据库内容不进 artifacts。日志绑定 source 且 stage 时间重叠不相加；没有性能/P95或100k达标主张。不同模型独审和 Home 单次批准之后才能接实际 workflow 与资源。
