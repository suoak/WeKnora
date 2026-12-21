# 206 篇 Wiki 文档的 source 范围恢复执行计划

本文件是待独立审查的执行工件，不是生产执行授权。PR645 的准确提交必须先通过专属 PostgreSQL/Redis 回归和不同模型复核，再由 Coordinator 安排发布、恢复和逐篇验收。当前不执行生产查询、部署、入队或写入。

## 固定范围与工件

| 库 | tenant | KB | 固定清单 | 数量 |
| --- | --- | --- | --- | --- |
| 公司级 | 10019 | c3dadce9-29ed-4dfa-b119-536b75f8bcbb | c3-72-inventory.json | 72 |
| EWEB | 10011 | 9ab5fab6-c21b-4cb1-bbd0-f622afdfeb89 | eweb-finalizing-inventory.json | 134 |

原档案只读保留于 `E:/AIData/Codex/tmp/`；原对账表保留于 `E:/AIData/Codex/knowhub-combined-release-20261221/`。206 条档案的原 `wiki_ingest_attempt` 均为 1。每次命令只选择一条 ID，原档案的其余 ID 不会被隐式纳入。

原始文件 SHA256：

```text
b2a4044b12378b38f7547fd76c3e1df7b1f09a504529fe2630250ec159afec39  c3-72-inventory.json
30020a175ca791387ea04eea4653bab5cf10c56f9375245a09c29fb71612f484  eweb-finalizing-inventory.json
```

审批后将这两个原文件复制到执行主机的 `/opt/knowhub-recovery/manifests/`，核对以上哈希，不编辑清单。目录和输出工件采用 `0700/0600` 权限。`WIKI_REGEN_POSTGRES_DSN`、`REDIS_ADDR`、`REDIS_PASSWORD`、`REDIS_DB` 由既有安全运行环境注入，不写入工件或日志，不改变账号/模型/供应商配置。

## 上线前门槛

1. 记录合入镜像的 PR644/PR645 精确 SHA、镜像 revision/ID、CLI 二进制 SHA256 和专属 CI run；不能借用旧 HEAD 的结果。
2. schema 应为现有 3073 clean；本实现不新增迁移。校验应用已有个人 MCP 证明、物理调用记录、Wiki page recovery 与资产生命周期保护均启用。缺少保护时，source 路径默认拒绝。
3. 记录上一可回滚镜像、现有数据库备份位置与当前服务健康；不恢复旧数据库覆盖新数据。
4. 运行镜像内 `wiki-source-recover -h`，应包含 `-scope` 和 `-source-manifest`。确认 CLI 与 APP 为同一受审源码版本。
5. 默认保留原 KB block；本计划不运行全库 preview/audit、regenerate、preserving recovery 或普通 StartWiki，不清 KB block，不修改全库 pending、slug、历史 revision 或完成计数。

## 精确 preview 与 apply

执行主机使用 Linux shell；以下为公司级第一篇样本的完整参数。`RECOVERY_BIN` 指向已校验的同版本 CLI，预算 16 是该 source 原操作当前阶段的累计物理调用上限，必须连同 preview 由 Coordinator 审阅后才 apply。

```sh
umask 077
RECOVERY_BIN=/opt/knowhub-recovery/bin/wiki-source-recover
RECOVERY_ROOT=/opt/knowhub-recovery/results
RECOVERY_SOURCE=0bdaf73a-2de9-4521-bd95-517ee6660c9c
mkdir -p "$RECOVERY_ROOT/$RECOVERY_SOURCE"
"$RECOVERY_BIN" -scope source -tenant 10019 \
  -kb c3dadce9-29ed-4dfa-b119-536b75f8bcbb \
  -source "$RECOVERY_SOURCE" -attempt 1 \
  -source-manifest /opt/knowhub-recovery/manifests/c3-72-inventory.json \
  -max-model-calls 16 > "$RECOVERY_ROOT/$RECOVERY_SOURCE/preview.json"
```

审阅 `scope=source`、`source_audit.scope=source-v1`、tenant/KB/source、原 operation ID/digest/attempt、source version/epoch、manifest digest、原 block 行 ID/摘要/非空指纹、逐页证明结果、原调用与累计预算。`generation_proof_valid=false` 的历史页没有取得安全签发；该 source 审计不声称其他页面已验证。CLI 为所选 source 重新证明依赖，最多检查 2,000 个关联页；全库 20,000 常量不变。

审批具体 preview 后，原样取其 snapshot 执行：

```sh
RECOVERY_SNAPSHOT=$(jq -er '.snapshot' "$RECOVERY_ROOT/$RECOVERY_SOURCE/preview.json")
"$RECOVERY_BIN" -scope source -tenant 10019 \
  -kb c3dadce9-29ed-4dfa-b119-536b75f8bcbb \
  -source "$RECOVERY_SOURCE" -attempt 1 \
  -source-manifest /opt/knowhub-recovery/manifests/c3-72-inventory.json \
  -max-model-calls 16 -snapshot "$RECOVERY_SNAPSHOT" -apply \
  -output-dir "$RECOVERY_ROOT/$RECOVERY_SOURCE/private" \
  > "$RECOVERY_ROOT/$RECOVERY_SOURCE/apply.json"
```

apply 会在事务内重新检查原未 claim 操作与当前 source/block/epoch，保留私有原文/页面/证明备份、持久计划、稳定 Redis task ID 和 receipt。队列只携带计划 ID；不能自行携带绕过权限。原 block、其他 pending、原操作 attempt/fail count 和已有模型预算保留。受控 worker 在原 ingest claim 内完成自己的持久 finalize 队列，再由正常子任务完成逻辑释放计数。

对完全相同的工件和参数重复 apply 可返回原 receipt；若已自然完成，返回 `already_completed=true`。snapshot/CAS 不符、来源撤销、hold、claim 竞争、安全 block 或预算未决均停止，不能换参数绕过、换 source 扩范围、删除 claim、加大预算或直接改状态。Redis acknowledgement 不确定时，先按 `apply.json` 的稳定 task ID 查明现状，不生成替代任务 ID。

EWEB 的完整样本 preview 参数如下；apply 使用相同参数并追加上例的 `-snapshot`、`-apply`、`-output-dir`：

```sh
RECOVERY_SOURCE=01d87fea-6b43-580c-b4f9-72c594de81f3
mkdir -p "$RECOVERY_ROOT/$RECOVERY_SOURCE"
"$RECOVERY_BIN" -scope source -tenant 10011 \
  -kb 9ab5fab6-c21b-4cb1-bbd0-f622afdfeb89 \
  -source "$RECOVERY_SOURCE" -attempt 1 \
  -source-manifest /opt/knowhub-recovery/manifests/eweb-finalizing-inventory.json \
  -max-model-calls 16 > "$RECOVERY_ROOT/$RECOVERY_SOURCE/preview.json"
```

## 样本、节流和逐篇验收

先串行执行公司级 `0bdaf73a-2de9-4521-bd95-517ee6660c9c`（原 fail 0）、`295c5e68-fd9e-4680-8cc6-64182522db1d`（原 fail 2）；再串行执行 EWEB `01d87fea-6b43-580c-b4f9-72c594de81f3`（原 fail 0）、`31f35639-db23-555b-a6ff-6092c46b7e41`（原 fail 1）。每篇单独 preview、审阅、apply、验收，上一篇未验收不启动下一篇。

样本全部通过后，仍按单 source 命令执行，每 5 篇形成一个对账批次，两个 KB 不并行。同一时刻最多一个受审 source 在途；批间人工检查模型/DB/Redis时延、服务健康、Wiki 队列 pending/active/retry/archived 水位。不要调整全局并发、超时或模型配置。任何异常即停止下一条入队，不自动增量重试。

每条档案必须补齐以下实测证据，按原 ID 写回单独对账结果，不改原 inventory：

- 原 attempt/op 身份未替换；所选 source 的原操作自然消费，其他 pending 未 claim、未修改。
- `parse_status=completed`、`pending_subtasks_count=0`、summary 完成，原 chunks/text vectors/ready 数与档案对应；不能以 receipt、入队或任务退出代替完成。
- 当前 published Wiki 页面具有完整 source seal，无未解决 hold；历史正文和 revision 保留，未软删其他页、未改其他 slug。
- 受审 source finalize 队列为零，索引和 links/backlinks 可读；通过已有授权会话访问 `GET /api/v1/knowledgebase/{kb}/wiki/pages/{slug}`、`GET /api/v1/knowledgebase/{kb}/wiki/search?query={query}`，逐篇验证能读、能检索。记录页面/文档 ID 和命中数量，不导出企业正文。
- 核对物理调用 ledger 的计划 ID、复用/发送/未知结果与累计预算；未决收费结果和预算耗尽单列，不能重开预算池。
- 对原始两个 manifest 做 72/134 唯一 ID 全量对账，必须逐行列明成功或未完成原因，总计 206。未完成项保持原状态/队列证据，不能删除后算成功。

## 停止与回滚

任何非目标操作变化、原 block 被清理/旋转、source/epoch/hold/CAS 变化、模型结果未知、预算耗尽、生成/索引/links 失败、服务异常或丢失 acknowledgement，立即停止后续 preview/apply。保留私有 backup、receipt、稳定 task ID、准确代码 SHA 和失败日志，提交 Coordinator；不删除队列/claim/计划，不修改 completed 或 pending 计数，不用全库恢复接管。

若需要应用回滚，Coordinator 按已批准发布流程切回记录的上一镜像，保持数据库与 schema，不回灌旧库。原 KB block 始终存在，旧 worker 无 source 范围权限时仍被拦截；专属 source finalize 队列也不会成为普通 finalize 工作。保留新增页面与 revision，不进行破坏性数据回滚；恢复被停止的原计划必须重新审阅实际 SQL/Redis/物理调用证据，禁止通过更换计划 ID、manifest 或预算逃逸。
