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

部署门禁通过后，先对两个 manifest 的固定 72/134 个 ID 分别执行本节单 source 只读 preview，保存逐 ID 初筛结果；不得替换为全库查询。关联页与固定 index 候选总计超过 2,000、来源/hold 未验证、共同来源未完成的文档单列阻塞，不能删页、扩大 ID 范围或抬高上限。初筛 snapshot 不作为后续批量 apply 工件：每篇实际启动前仍需重新 preview 与审批。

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

审计同时精确检查必写的 `index` 候选，并把候选的当前有效完整共同来源版本/epoch 绑定到 `candidate_source_versions` / `candidate_source_epochs`。共同来源必须已经 completed，只有目标原操作会被领取；运行时读取共享页使用这份完整闭包。计划外已签发页面不会被当作 stale 后单源覆盖，遇到未审来源碰撞必须停止重新评估。index 的变化不计入 source 模型预算的阶段标识，不能借其他文档更新目录重开预算。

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

finalize 的专属结算同时核验计划、原 ingest claim、tenant/scope/任务类型/精确行 ID 与删除行数；不会删除其他队列行，也不移除通用 ingest claim 围栏。Redis/lite finalize 锁冲突保留原操作和计数，返回可重试失败；审计完成也必须确认专属 lane 为零。

持久 source-v1 计划同时为原 block 保留全库隔离围栏，完成记录也保留该围栏。冷却结束或其他来源真实变化不会将这份 source 审查升级为全库权限；普通 worker、housekeeping 与通用自动 clear 不得恢复其他 pending。206 篇之外的工作仍需单独受审，不能通过完成 source 计划或改 block 解除隔离。

对完全相同的工件和参数重复 apply 可返回原 receipt；若已自然完成，返回 `already_completed=true`。snapshot/CAS 不符、来源撤销、hold、claim 竞争、安全 block 或预算未决均停止，不能换参数绕过、换 source 扩范围、删除 claim、加大预算或直接改状态。Redis acknowledgement 不确定时，先按 `apply.json` 的稳定 task ID 查明现状，不生成替代任务 ID。

## 同计划归档重投

仅瞬时失败且原 task 确为 archived、原 op 未被 claim、来源/共同来源/epoch/block/manifest 未变、所有物理调用结果已确定时，使用原 source 参数、原预算与稳定 task ID 重新受审；不能用此入口解决安全失败或抬预算。下面继续使用公司级样本原变量：

```sh
RECOVERY_TASK=$(jq -er '.task_id' "$RECOVERY_ROOT/$RECOVERY_SOURCE/apply.json")
"$RECOVERY_BIN" -scope source -tenant 10019 \
  -kb c3dadce9-29ed-4dfa-b119-536b75f8bcbb \
  -source "$RECOVERY_SOURCE" -attempt 1 \
  -source-manifest /opt/knowhub-recovery/manifests/c3-72-inventory.json \
  -max-model-calls 16 -rearm-archived-task "$RECOVERY_TASK" \
  > "$RECOVERY_ROOT/$RECOVERY_SOURCE/rearm-preview.json"
```

审阅新的 snapshot、原 PlanID、原 cap、全部原物理调用证据与尚存 finalize 行；确认没有新 PlanID/预算池，再执行：

```sh
RECOVERY_REARM_SNAPSHOT=$(jq -er '.snapshot' "$RECOVERY_ROOT/$RECOVERY_SOURCE/rearm-preview.json")
"$RECOVERY_BIN" -scope source -tenant 10019 \
  -kb c3dadce9-29ed-4dfa-b119-536b75f8bcbb \
  -source "$RECOVERY_SOURCE" -attempt 1 \
  -source-manifest /opt/knowhub-recovery/manifests/c3-72-inventory.json \
  -max-model-calls 16 -rearm-archived-task "$RECOVERY_TASK" \
  -snapshot "$RECOVERY_REARM_SNAPSHOT" -apply \
  -output-dir "$RECOVERY_ROOT/$RECOVERY_SOURCE/rearm-private" \
  > "$RECOVERY_ROOT/$RECOVERY_SOURCE/rearm-apply.json"
```

重投只把同一归档 Redis task 交回 pending，不修改原计划、原预算或 claim，不创建新触发 ID。并发审批只有一个能成功；状态变化、未知结果或不确定 acknowledgement 均停止并检查同一 ID，不盲重试。EWEB 重投使用其同一 tenant/KB/manifest/source 和原 task ID，参数同上替换为该库的准确值。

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

finalize 占锁发生在已付费的 Map/Reduce 之后时，重投复用受保护的 Map、taxonomy 与页面结果 checkpoint。taxonomy 绑定同一 PlanID、来源版本、实际输入 receipt、当前模型和完整请求。HTTP 已成功但缺少合法结果 checkpoint，或响应截断/连接中断导致结果未知时，保留原任务、ledger、预算和计数，归档 rearm 必须拒绝。停止该文档并交 Coordinator 核对供应商与持久证据，禁止删除 ledger、伪造 receipt、换计划或增加预算后重放；未取得可校验结果时保持未完成。

一次 delivery 观察到未知物理结果后，taxonomy、后续 Reduce slug、模型准入和页面写入均停止；不同请求也不能继续消耗同一计划。观察未知前已准入并发出的在途请求仍按真实结果记录，不能伪装为未发送。服务器把原 op claim 摘要写入物理 ledger 的受保护 JSON 元数据：同 claim 当前在途调用与旧 claim 遗留未完成调用分别核验，不依赖主机时钟比较。新上下文或重新 claim 也不能绕过计划内持久未决结果。source 恢复的既有串行 Reduce 配置保持不变。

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
