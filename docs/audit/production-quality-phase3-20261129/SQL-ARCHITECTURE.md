# 第三阶段批量授权与来源证明原型

基线源码 `f71b228cc88a62c47bc13da189523b1007a97848`。本文件记录源码因果链、已有真实计数和默认关闭的集合证明原型；没有生产切换，也没有完成 f71／409／原型的同语料同身份同模型同负载质量对照，不能据此宣布检索优化验收通过。

## 计数到底说明什么

第二阶段 `sql-driver-45-counts.redacted.json` 的45个真实受控Hybrid请求来自诊断源码3684446、服务基线7d4695，并非当前f71的45次无探针生产请求。其1,451,160次pgx驱动调用与1,404,309次GORM完成回调是不同观察层，不能相加。服务端确认1,450,791次；词法707次（564确认／143取消），向量552次（540确认／12取消），其他1,449,901次。没有被确认的取消不能算已经执行完的SQL。

`internal/router/personal_rank_controlled_sql_driver_test.go:TraceQueryStart` 只计算SQL哈希、捕获调用栈、修改内存计数，不发出伴随SQL。`TraceQueryEnd` 与事务归还核对同样没有额外查询。授权快照的BEGIN／COMMIT来自 `EnterpriseAccessRepository.readSnapshotMode` 的原子只读事务，属于正常应用路径。明确的测窗差异是45次正常Key last-used维护UPDATE因诊断连接只读而被拒绝（25006）；不是45次生产数据库事故。前置SHOW、连接验证与语料检查在计数reset前执行，不能混入测窗。探针的CPU、栈采样、锁和调度成本会影响实际完成分支与延迟；现有证据无法给出无探针生产的精确SQL数或因果P95。

探针存在一个具体且尚未量化的CPU放大：`TraceQueryStart` 对**每次SQL**都执行 `runtime.Callers` 和 `CallersFrames`，遍历最多48帧；但 `statement.Callers` 只保存该SQL指纹首次出现的调用栈。因此1,451,160次驱动调用仍可能触发同量级的重复采栈。它没有额外SQL，却可能明显占用受控2核进程、增加锁竞争并使原预算内较少检索分支完成。需要将纯计数臂／每指纹首次采栈臂与原全量采栈臂分开量化；不能把这组1.45m视为无探针普通生产请求的确定数量。

前五个无参数指纹的服务端ACK合计899,768：

| SQL指纹 | ACK | 来源函数／语义 |
|---|---:|---|
| `0e6a9a8db02737eba711fb271299ed22c131d6c1ba5d490b4d26192c64a3e899` | 366,116 | `types.PrivateKBOwner`，持久化私有KB owner读取，供快照、KB hooks和来源门禁使用 |
| `e57e5881635442c6ccff676ef19a1b71516bed68e5bb7b0ab459d03cde6de006` | 202,367 | `KnowHubPersonalUserVerifier.IsEnterpriseEmployee`，账户状态；不是可由名称推断的企业身份 |
| `2588b668ca3bfb4ca63a554ed5a66cdf578c87328bb6cd0ba7f38509ce1048f3` | 114,251 | `KnowledgeBase.AfterFind → CheckLegacySourceRead`，来源／空间存活门禁 |
| `d6990d3b33d71e4fbf60b2a6c4740bb60d058e64a5280e2f2b7e814bc7da35a9` | 113,112 | `knowledgeBaseRepository.GetKnowledgeBaseByID`，KB行读取 |
| `70b0d4bb982f1fd815e84d7cb4ce23aa7ab4e515389f1efa0d317f267485f9aa` | 103,922 | `tenantMemberRepository.Get → tenantMemberService.GetMembership`，当前空间成员 |

原制品仅保留每个指纹首次调用栈的合并示例，不能把该调用栈当作该指纹所有调用的精确归属。逐语句参数重复度、行数、数据库执行时间、网络往返、连接等待、CPU归因没有被该制品测到，保留为未知，不用GORM耗时或哈希次数冒充。

已有普通Hybrid ABBA原题16次中，前一原型的候选臂8次合计182,780驱动调用（每次平均22,847.5），控制臂251,733；独立12次中候选臂6次114,093，控制臂151,486。两组都仍全部partial。账户和负向私有owner的请求阶段复用已经存在，本次不重做该能力。

## 完整调用链及剩余放大

`PersonalServer.Handler` 建立请求阶段及目录授权；`enforceGuard` 为输出重新建立边界；`PortalMCPKnowledge.search → Resolve → PortalMCPResolver.Resolve` 枚举目录并加载每库snapshot。目录SQL只筛选活跃空间、非临时document库，不直接授权；随后公共Published分支或独立私人分支逐项判定，不能把目录行视为授权行。

私人分支 `authorizePrivateSnapshot` 分别对read／search调用 `LiveDocumentBaseVerifier.CheckDocumentReadBase`；每次重新读取membership、当前Key scope、KB。KB查询后的`AfterFind`仍执行来源及私有owner门禁。公有分支的`Revalidate`也独立运行Public授权与两个document-base检查。候选阶段的 `SearchContext → Revalidate`、每mode前后、`GuardPortalRetrieval` 以及兼容组 `PortalGroupSearchContext → guardPortalGroup` 都会重复进入这些检查。最终排序后的内容回读和每个模型／输出边界另有实时检查。

`EnterpriseAccessRepository.readSnapshotMode` 在每KB快照内已经批量加载全部document策略、版本与epoch，但KB／空间／账户／Key仍逐库读取。请求phase能合并同KB同模式snapshot；新的输出boundary必须新读，不能跨边界继承候选授权。

新确认的嵌套N+1：`GetUserMCPTenantScope` 对fixed／selected Key的每个shared KB pin逐条执行 `kb_shares JOIN organization_tenant_members JOIN organizations JOIN knowledge_bases` COUNT。该方法又位于前述每个read／search base检查内。若有S个shared pins、P次base校验，该部分往返随P×S增长；dynamic_all Key不进入此分支，不能宣称同样收益。

2026-11-29T15:07:41Z轻量只读元数据确认：目录95库，按Key34 owner的私有guard可见81库，正常最终范围71库；不是每请求扫描千库。Key34为 `dynamic_all`，固定tenant scopes18但selected为0，KB pins／shared pins均0。fixed-selected修复对这把实际Key**没有收益**。dynamic_all分支每次读取mode，再执行Key／active-user／membership／tenant JOIN COUNT，直接返回虚拟all scope，不Preload18条固定scope。

当前剩余主放大是每次 `Revalidate` 的read／search重复进入base：每库SearchContext一次，每mode前后、各层Guard及批次证书又多次进入。已有phase合并snapshot／账户／负向owner，却未合并membership、Key-scope与KB行及其AfterFind。每题约2,513条KB查询（历史113,112／45）与71库约35次lookup／库的源码嵌套方向一致，但不能由这个平均数反推各阶段的精确比例。

候选chunk数并不直接解释Hybrid的这批高频调用：非grep路径已先对授权索引候选排名，只对最终命中的chunk回读正文／标题。grep仍逐候选回读；同文档多个chunk会重复取document。Wiki还有页面版本、来源document闭包及内容哈希的独立成本。本原型没有去掉任何这些来源证明，更没有把整页输入闭包当作逐事实来源。

## 实现与安全边界

1. `currentSharedKeyScopes` 将shared pin去重，每200个ID做集合JOIN；在内存按 `(精确shareID, KBID)` 对照原scope顺序，保留重复、非shared项与显式空集合。每次方法调用实时查询，不缓存授权。撤销后重建另一个share不会恢复旧pin。
2. `LoadPublishedDocumentReadSnapshots` 在一个新的repeatable-read只读事务内批量读取账户／Key、KB与空间策略、文档元数据和live epoch。沿用原Published版本wire；KB／空间hash由原格式重建。私有owner仍运行持久化guard；隔离不一致、缺epoch／触发器覆盖和数据库故障均失败关闭。最多128库、16,384文档，超过集合预算转回原逐库完整证明，不丢库或缩小TopK。
3. `access.RevalidatePortalTargets` 无条件丢弃candidate phase，再为这个输出boundary加载新集合。集合仅是metadata facts；随后仍逐项运行原 `PortalKBTarget.Revalidate`，Public授权、当前base、Key scope、membership、来源版本与安全发布语义保持。函数不返回可延用的ctx或facts。
4. 只有可信代码显式调用 `WithPortalSetProof(ctx)` 才启用集合原型；没有HTTP参数、header或生产默认开关。默认臂保持原逐库路径。原文／来源exact receipt最终验证与所有模型消费者门禁未移除。
5. 同一operator实验还建立base事实索引：最小membership、Key-scope、KB身份投影，以完整caller／Key／private-user／store／fresh-phase隔离，有界256项、singleflight、返回独占副本；Key-scope大于64KiB或2048项不缓存，保持完整原查询。错误、停用和**正向私有owner仍不缓存**。每个新consumer／输出boundary清空索引，重新读取当前事实；候选phase的读取不能代替最终授权。

文件读取的base核验明确走原lookup路径，不使用新增base事实索引，原file containment仍独立必需；8443与Personal写能力策略没有改动。

集合主路径目前只接线service的 `validatePortalTargets`；mcpserver最终guard仍是原逐库实时核验。原driver只有每指纹首次调用栈，不能离线分出service-final、MCP-final、候选Resolve或来源版本的真实SQL比例。三臂测试需要统一无逐SQL采栈counter，并用无对象信息的phase枚举聚合；未覆盖的外层guard、各source／Wiki证明和adapter配置读取继续单列，不能由12条快照推算全请求减幅。

## 当前验证及限制

真实SQLite合成计数（同一账户Key、同空间、1个非空库，其余空库，未启用私有guard）为：1／10／30／71库，旧快照13／103／303／713条，新集合均12条。这是快照子路径约59倍减法的合成证明，不是生产请求总SQL或端到端收益。真实private guard仍有逐KB读取，原base及来源门禁也仍有其他成本。

Linux上真实coordinator／GORM合成回归另记录1库Hybrid的KB行读取18→2，完整Search候选、融合分数、内容与完整性对象相等。检索driver／embedding为同一固定合成适配器，因此只证明重复base元数据的减法，不代表真实BM25／vector、71库总SQL、延迟或Gold质量。该事件在ed8a7d9的CI确实通过；同一workflow的其他新增fixture曾失败，整体状态仍失败，原日志保留。

本地已执行的等价用例覆盖非空／空库parent hash、原快照对象完整相等、chunk epoch变化、document停用、账号停用、Key撤销、Published撤回、空间／KB污染、来源策略变化、私有owner隔离、candidate缓存失效、base实时拒绝和集合容量回退。selected pin的独立原COUNT JOIN oracle覆盖205个唯一share只用2条集合JOIN、重复pin、错误KB、另一空间、撤销后重建及组织撤销。

新增Linux CI对同源码运行race、原业务回归和独立PostgreSQL JSONB／epoch／只读事务等价测试。CI及真实f71／409／新原型受控对照结果尚未完成；不能把本地SQLite通过替代PostgreSQL、完整权限回归、固定题／独立题Recall或真实Codex回答验收。部署前仍须比较全部授权范围、各类SQL、连接／CPU、候选及证明耗时、完整率和P50／P95／P99，并保留全部失败。
