# KnowHub 企业知识资产保护 V2.0：设计与交付门禁

文档级 ACL 与统一资源鉴权的后续补充以 [RESOURCE_AUTHORIZATION.md](RESOURCE_AUTHORIZATION.md)
为准，包含继承优先级、操作契约、回收站元数据、查询下推及分阶段数据库演进。

日期：2026-12-13。本文区分目标设计、已经实现和未验证能力。当前分支不得作为回收站版本上线。

## 1. 真实基线

- 本次重新 fetch suoak/main：`a585286721cdc29b5a33369beb85165eb0e2271f`。
- 本次重新 fetch Tencent/main：`d167127197930233527b55cdfe77db3544a826d8`。
- 分支 `feat/knowledge-asset-lifecycle-p0` 从最新 suoak/main 创建，无无差别上游合并。
- 生产只读探测：APP/Frontend `df0d253ad5fb8c84a0dceea238c9efac5d49e122`；DocReader `0f70d32892921bede84b69eb14df189ab5a6d91b`；独立 MCP `84c99adc87447d6abdc6e004b47a6dcbb98d396b`；Schema 3067、dirty=false。组件并非同一提交。
- [生产现场证据](evidence/production-runtime.json)包含实际镜像和运行状态。仅运行容器元数据查询和只读 Schema SQL。
- [测试初始证据](evidence/test-host-inventory.json)：存在 df0d253ad、7a055a42、0b4251f7 等多个实例；最初共享 PostgreSQL unhealthy，Schema查询失败，数据盘可用空间0。后续按用户授权[清理旧镜像和冗余镜像备份](CLEANUP.md)，恢复约69GB可用空间，数据库自动healthy，确认测试Schema为3064、dirty=false。不得把历史报告或此次健康恢复当成统一环境端到端验收。
- 最新基线迁移为003067；第二批PR新增尚未部署的003068，见[JOURNAL.md](JOURNAL.md)；第三批PR新增003069资源保留和恢复记录，见[RETENTION.md](RETENTION.md)。生产旧异步任务负载及各组件物理存储路径尚未核实。

## 2. 产品规则

所有正式知识均为组织资产，私人空间仅改变可见权限。Editor 保留授权范围内整理他人文档的权利。普通删除无需审批，原因可选，立即移入回收站；不得删除原文件、附件、不可再生图片和正文。空间与企业视图查询同一资产记录。

策略只有普通和核心保护两类；核心策略优先继承知识库。核心、单次 >=20、真实员工滚动24h累计 >=50、单库比例 >=30% 且 >=5，以及清库/整库/空间操作必须原因和受控审批。阈值须以策略版本持久化。正常系统同步不计员工风险；请求体不能声明自己是系统同步。审批尚未实现时高风险操作拒绝，返回可解释原因，不先删后批。

恢复窗口以 UTC 删除时间计算：前30天，删除者仍有管理权或空间管理员可快速恢复；31至90天仅企业授权恢复管理员；90天后进入待处置，仍不销毁。治理管理员只读资产元数据，不因此获得正文权限。所有恢复仍需当前文档权限和来源授权，不把历史持有人身份当作当前权限。

P0 不提供任何用户清空回收站或永久销毁工具。P1 增加审批、核心策略UI、暂停检索和归档；P2 增加保留、受控销毁、版本管理和交接。

## 3. 生命周期及事务边界

生命周期独立于 parse_status，检索开关沿用 EnableStatus，不再新建等效开关。目标状态：active、trashed、restoring、archived、revoked、purge_pending、purged；合法过渡由统一服务校验。解析状态不表示资产生命周期。

操作原因严格区分 USER_TRASH、SOURCE_DELETED、SOURCE_REVOKED、REPARSE_CLEANUP、REVISION_REPLACED、TEMP_RESOURCE_CLEANUP、APPROVED_PURGE。这些是审计语义，不能作为内部清理授权。内部能力使用私有类型和精确持久化绑定，不能从 HTTP/Asynq payload 的 reason 或布尔值构造；正式资产不能借临时清理能力销毁。

采用旁表保存生命周期版本和日志，避免旧的整行 Save 覆盖状态。正式接入时所有读取、写入、任务提交及发布点都必须关联该表；没有记录的存量正式资产按 active/version=0 处理，不能因此允许物理清理。事务顺序：

1. 校验操作者、当前权限、精确 ID/KB/来源绑定、预期版本；对员工风险累计和相关 KB 统计加锁。幂等键绑定租户、真实人、动作和请求摘要，重复键不同请求返回409。
2. 收集原文件、正文/附件/图片、标签、目录、提交人和来源证据。先注册历史原始路径，校验真实存储实例和完整性；无法确认不可再生资源清单则失败，不能边删边补。
3. 同一数据库事务先保存回收元数据和 Resource Catalog 的保留绑定，再写来源抑制、版本CAS、历史/审计事件和待处理outbox。不得仅依赖 Redis tombstone 或 best-effort 审计。
4. 提交后刷新检索、取消旧版本任务、处理 Wiki 受影响页面、撤销资源临时授权和失效缓存。检索正确性在数据库可见性门禁成立，不依赖异步刷新完成。
5. 保留原 knowledges 行及原ID，仅设置 DeletedAt 兼容旧读取入口，业务生命周期仍独立存于旁表；不删除标签关系，不扣除物理存储计费。恢复在同一事务中以原ID清除 DeletedAt。空间列表仅统计 active；企业治理统计区分可用/回收/保留/待处置字节数。

首期优先保留原资源和有效派生索引，不复制全量文件。原始路径必须全部进入 Catalog 后才能纳入回收站。保留绑定仅阻止物理删除，不授予读取。后台GC和存储装饰器需要再次检查保留关系。数据库CAS不能阻止旧二进制直接删除对象存储文件，因此旧Worker隔离是启用前置条件。

## 4. 恢复

trash -> restoring -> active，每一步提高生命周期版本。restoring 状态始终不可检索；失败保留回收记录、错误和资源绑定，可幂等重试。

优先原 knowledge_id、KB、目录、提交人、资源和标签。恢复前重新校验员工/管理员资格、当前文档ACL、来源有效授权、资源Hash/完整性、来源唯一键、同名冲突、KB模型/索引版本、Wiki证明。原KB被删除或来源冲突时返回409并要求明确目标方案，禁止静默换库或自动覆盖。有效解析/索引可复用；模型或内容版本不符只重做必要派生资源。最后的 active 提交必须再次检查版本和来源授权。

任务 payload 携带 lifecycle_version 和内容版本；排队、启动、外部调用后、写 Chunk/Vector/Wiki/摘要/图谱前以及最终发布均重校验。过时版本任务终止且不重试，不用缺失父资源不断重试。Worker重启通过持久化outbox与恢复状态继续；取消只是省资源，不能替代写入栅栏。

## 5. 检索和所有读取

统一可见性 = 当前ACL + 有效来源 + active生命周期 + 原有EnableStatus/索引条件。治理元数据权限与正文读取独立。

| 路径 | 接入位置及约束 |
| --- | --- |
| Portal、私人授权列表/计数 | Repository 查询和统计关联生命周期；DocumentReader 当前ACL |
| BM25、Vector、Hybrid | 引擎召回前限制有效 knowledge_id/版本；分页/过量召回不能只靠最终TopK丢弃 |
| grep、Chunk/Knowledge ID直接读 | Chunk关联父资产、版本和文档ACL；拒绝孤儿、回收、撤权资产 |
| RAG、Agent、Personal Go MCP | 共同DocumentReader/检索服务，在最终返回和流输出正文前复验；会话缓存需要失效 |
| Wiki index/search/read | 源证明纳入生命周期版本；影响页面立即不可见，按页面计划重生成后再发布 |
| 图谱、摘要、派生知识 | 每条结果有父资产来源及版本；缺乏证明则不提供正文 |
| Resource Catalog、旧下载链接 | 授权创建和每次兑换均验证当前父资产，撤销历史grant；对象存储签名需网关或短TTL及撤销方案 |
| 缓存、Portal计数和存储 | 缓存key带生命周期epoch；失效后禁止旧内容回流；保留字节不从物理使用量扣除 |

Wiki 复用现有来源证明、内容时钟、单页恢复和页面计划能力。多来源页面不能只删 source_refs 而继续返回旧正文；立即屏蔽旧页面版本，重新生成仍有效来源的贡献。页面自身及其他有效来源不销毁，只对受影响页面安排定向处理。不能以全库重建代替依赖计算。suoak [#610](https://github.com/suoak/WeKnora/pull/610)（单页missing-proof恢复）和 [#613](https://github.com/suoak/WeKnora/pull/613)（UTC计划及归档交付resume）均已合入本次main：仅接受精确计划、有效当前来源、不可变调用预算，并保留页面身份。现有单页能力限单个有效来源，不能直接替代多来源失效重生成或生命周期隔离。

云内8443只读能力保持；云外Personal MCP保留新增能力。不给任何个人MCP开放purge。

## 6. 外部来源

稳定身份使用 tenant/provider/data_source/remote_object/version-domain，不能使用标题、临时URL或文档本地ID单独标识。飞书Wiki node与obj映射、Sheet/Bitable子对象，GitLab project/ref/path，Confluence space/page均需规范化。身份用服务端已验证的同步映射构造。

USER_TRASH 同事务创建抑制记录；正常增量/全量重扫/换游标均先检查抑制，不能自动复活。恢复后是否继续同步必须明确记录；默认恢复成功才解除对应抑制。源更新走 REVISION_REPLACED，保留正式资产身份及可恢复内容，不伪装员工删除。明确源删走 SOURCE_DELETED，明确撤权走 SOURCE_REVOKED 并立即撤读；403/Token失效/超时等不构成明确撤权或永久删除证明。来源授权不允许历史快照保留时记录处置要求并阻止内容暴露，由受控流程处理。

飞书OAuth、默认企业应用、显式目标选择和自动导入无新增审批。合法同步不计员工风险；不删除源端文档。

## 7. 数据和API契约（目标，尚未开放）

数据库迁移需覆盖PostgreSQL和SQLite；现有MySQL支持程度需单独核实，不宣称兼容。

| 数据 | 必需字段和约束 |
| --- | --- |
| knowledge_asset_lifecycles | (tenant_id, knowledge_id)主键；state、version>=1、policy_version、updated_at；不存正文 |
| knowledge_asset_operations | 租户内幂等键唯一；真实actor、认证凭据种类、动作、请求摘要、前后版本、时间、状态 |
| knowledge_trash_records | 操作ID、原KB/目录/提交人/标签、来源身份、资源清单及Hash、原EnableStatus、恢复状态；不重复复制文件 |
| resource_bindings | 复用现有表，新保留owner类型；tenant+resource+record唯一，不提供正文授权 |
| knowledge_sync_suppressions | 稳定来源键唯一、原因、操作ID、有效/解除时间；同步查询索引 |
| knowledge_asset_policies | 租户/KB策略、核心继承、阈值、恢复窗口、版本；默认不允许purge |
| 操作历史/outbox | 与CAS同事务，事件键唯一、重试游标；法律/治理历史保留独立于普通90天audit日志清理 |

- POST `/api/v1/knowledge/lifecycle/trash`：knowledge_ids、每份expected_version、reason?；Idempotency-Key。普通200返回operation_id和新版本；审批未支持时高风险409 `asset_approval_required`，不删资源。
- GET `/api/v1/knowledge/trash`：空间和企业共用分页查询，服务器执行元数据授权，普通员工限自己删除且仍有管理权。
- POST `/api/v1/knowledge/lifecycle/restore`：trash_record_ids、expected_version、Idempotency-Key；202返回操作和恢复状态。批次需明确原子或逐项结果，禁止隐式部分成功。
- GET `/api/v1/knowledge/lifecycle/operations/:id`：受授权的状态和失败原因，不泄漏敏感来源/正文。
- 403无当前权限，404不可见资产，409版本/来源冲突，422资源不完整，503授权/存储核验不可用。P0无purge路由。

数据库具体DDL、API handler及迁移回滚必须随后与实现一并审查，不提前自动运行于生产。

## 8. PR拆分和文件修改计划

1. 安全预修复：knowledge_delete.go、knowledge_process.go、新reparse preflight、真实服务回归测试；修补finalizing、无来源重解析和无引擎重解析。只移植所需上游语义。
2. 生命周期基础：独立策略/状态模型、原子事务、旁表迁移、资源保留，覆盖CAS、幂等、回滚、风险累计竞争。未接齐前不路由用户流量。
3. 全读取隔离和Worker栅栏：types/interfaces、repository knowledge/chunk、access DocumentReader、各检索引擎、resource grants、Portal/MCP/RAG/Wiki/graph/cache；不可只改前端。
4. 接入普通删除/恢复/同步抑制、高风险封锁：handler/router、datasource_service/sink、knowledgebase/tenant/chunk/wiki，以及前端API/列表/回收站。
5. 统一测试部署与端到端证据：同源APP/Worker/Frontend/DocReader，独立MCP兼容确认，完整验收后合main；生产需另行上线授权。

目录空壳删除已经仅允许空目录，不应错误地升级为文档批量销毁；临时session/evaluation资源也不能因全局替换而留存或阻塞。每条内部清理路径需证明该对象确属临时资源。

## 9. 容量、发布与回滚

不复制原文件，初始额外容量主要为清单、保留绑定和历史，按资产数量线性增长；原文件及必要派生资源因删除不释放。新增保留容量≈日删除原件字节×实际保留天数+保留的不可再生附件/派生内容；共享资源按resource_id去重。首期无自动销毁，90天并非容量上界，需按持续增长和待处置积压预算。现有测试盘已满，部署前必须恢复容量，不能为验收移除历史任务/实例。

上线前只读盘点 pending/scheduled/retry/active/archived 删除任务、payload版本、APP/Worker/MCP二进制和存储删除凭据。先部署能识别保留绑定的所有清理端并确认旧Worker停止接单和无在途销毁，再迁移/启用回收站；不能仅删队列消除风险。旧版本无法识别新保留关系时禁止回退到旧Worker。

回滚以关闭新入口、保留回收记录/资源绑定、停用新版本恢复任务并转只读为主；不删除生命周期旁表、不清空outbox、不降级到可绕过保护的旧文件删除服务。数据库down仅用于无生命周期数据的临时测试；一旦有真实回收资产必须拒绝破坏性down。保留数据库和对象存储快照及可审查恢复步骤，未实际演练不写“通过”。

## 10. 验收矩阵与当前进度

| 范围 | 必需实证 | 当前 |
| --- | --- | --- |
| 普通删除/单份批量恢复 | Word/PDF/XLSX/MD、附件Hash、ID/目录/标签/提交人/资源关系 | 未执行 |
| 权限/来源 | 角色矩阵、越权恢复、撤权、旧grant、旧链接 | 未执行 |
| 检索/MCP | BM25/Vector/Hybrid/grep、真实Go客户端、8443只读 | 未执行 |
| Wiki | 多来源失效无旧正文、其他有效来源保留、单页恢复 | 未执行 |
| 外部同步 | 飞书四种来源、GitLab/Confluence、临时403、删/撤权、防复活 | 未执行 |
| 并发和异步 | finalizing删除、旧任务写入、CAS、重试、重启、幂等 | 仅预修复本地测试，非全链验收 |
| 部署/迁移 | Schema往返、发布回滚、统一源版本、统计容量 | 容量/健康已恢复；SQLite基础迁移已测，完整部署/验收未执行 |

已完成：最新基线获取、生产/测试只读盘点、上游指定PR状态和补丁调查、初步调用链/差异设计、安全预修复代码；独立策略/状态模型及边界测试（尚未接入服务，不代表线上入口已受保护）。

尚未完成：回收站服务/UI、资源保护闭环、全部读取过滤、来源抑制、审批/策略配置、旧Worker封锁、真实端到端验收、CI及PR评审。此处任何未执行项都不能用单元测试或历史截图替代。未修改历史业务数据、未恢复历史资产、未发布生产。
