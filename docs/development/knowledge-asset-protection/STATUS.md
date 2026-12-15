# P0 交付状态（2026-12-16）

P0 状态：PARTIAL，尚未合入 main，尚未发布生产。当前统一测试部署为 8c4b1c036212582e6075f1f2f88b0f1474ecdb75 / Schema3072；APP/Worker/Go MCP、Frontend、DocReader 的源提交、镜像及应用二进制已核验一致。原生回归、应用构建及六项实际CI门禁PASS，真实业务E2E正在执行，不能先合入main。旧资产Worker停止且restart=no，其他业务 MySQL PID1518未变。以下最新状态为权威；下文历史版本结果仅覆盖各自提交。

## 最新权威快照（2026-12-16）

- Wiki500有界修复0080f3ed0及真实PG/挂载HTTP回归62ffaf782已分别合入本地2c64cc555/cecef0128；分页脚本892994137保留作者提交为8fe1004d3。派生投影只对服务器固定别名显式复用既有private/evaluation/source/lifecycle/hold谓词，通用参数化子查询仍不受信任；opaque404/403仅处理纯拒绝链，SQL/依赖/取消及混合错误不吞掉。原作者no-link vet/格式PASS，实际运行尚NOT_RUN；Antigravity task_8e9abac95031/ctx_a3d13dbced74独立复核中。根已把真实PG handler及既有重捕获边界纳入专项CI和原生测试选择，等待新冻结候选的真实验证及重新部署，同页A仍保留待恢复。

- 8c真实验收新增结果：四格式正常解析、下载Hash/Chunk、三种检索基线PASS；Word单删9项/恢复14项，PDF/XLSX/MD批量23项及原件HashPASS；真实Go MCP删除/恢复各6项、实际Codex客户端两阶段各5个工具PASS；真实PNG DOCX物理资源/关系/Hash保留及旧匿名链接删除后撤销、恢复不复活旧链接、新链接返回原PNG均PASS。图片URL新增验收脚本先后误用了数据库ID、误拒合法相对URL，两次脚本FAIL均在生命周期写入前发生并单独留档；修正为正常Chunk API引用及固定源地址解析后重验PASS，未改变应用guard。
- 读者/Editor/空间管理员及旧JWT撤权16项、私人隔离17项、外部Personal MCP正常新增/幂等/解析/检索、真实TLS8443只读五项均PASS。新增分页验收30文档均正常完成，24条回收记录mine/space REST分页及真实浏览器page1=20/page2=4/稳定返回/640px均PASS，随后原actor恢复24份，所有30份身份/目录/下载Hash保持、6兄弟保留、匹配回收记录0。分页期间物理落盘Hash未采集，明确NOT_RUN，不混同之前Word/PNG物理证据。证据pagination-8c4b1c036/及ui-8c4b1c036/；原UI瞬时目录在Orca重启后消失，三个原PNG从会话媒体完整保全，另有四张本轮真实现状截图，未伪造缺失历史截图。
- **当前阻塞**：真实Wiki A+B合成页在A普通删除后返回HTTP500。精确日志确认wrapped types.ErrAssetNotVisible被read错误映射当作500；随后自动定向修复正常产出仅B的v2，原A hold结算，不能说修复失败。另查明published-row参数化Table子查询被通用SQL过滤器按设计跳过，可能令held页污染正常列表。原作者task_afb03d6d4f6c/ctx_662cbbe49937现仅修改明确的handler mapper、Wiki派生投影及复用visibility谓词，保留泛用子查询拒绝、所有来源/私有/AfterFind保护，补真实PG/浏览器上下文回归；待独立审查、Linux/CI/新部署及同页重验后才能关闭。原A仍保留未恢复，未强制repair或改队列。main仍未合入；飞书真实验收隔离方案仍未选择。

- 05:40：8c统一部署及独立verify PASS，实际APP二进制与原生构建90d80f026ac25161445dc42e6a3208cfe3ab1dfbb10fb7b7b8cb1a313b0de9f7一致，旧2df三组件停止且restart=no，RedisDB15键数89→89（不声称动态值逐字不变），MySQL PID1518不变。四格式和真实内嵌PNG DOCX经正常API上传成功；当前均finalizing、summary completed、pending_subtasks_count=1，解析完成及删除恢复还未PASS。原Wiki作者task_efda055e190d/ctx_72fd50f7be82只读诊断精确新KB/文档的剩余Wiki工作，不修改队列、强制完成或关闭Wiki。Antigravity task_ec9dadad9a85/ctx_78f7d5ca217b使用独立浏览器标签页及自建资产进行真实UI验收，不触碰用户原标签页。

- 05:25：8c全部六项实际CI门禁及额外Feishu依赖失败重试均PASS，App Docker迁移/启动/健康检查也已通过；证据ci-8c4b1c036-observer.md及同名前缀JSON。测试部署两次因主机I/O门禁在任何服务停止前被拒绝，旧2df仍运行。随后15分钟13次只读采样全部BLOCKED，最终I/O full avg10=73.72、内存压力0、可用内存约19.95GiB、磁盘约20.73GiB、本专项活动测试容器0。未归因到未验证的进程，未更改MySQL PID1518或无关QA。
- task_f85cb522deec/ctx_a3943111a454现负责等待原门禁允许后，仅使用现有精确SHA部署脚本替换唯一测试应用并verify；最多45分钟，每次资源采样至少60秒。只允许对明确准入拒绝且0变更的已结束尝试重试；出现任何部分变更或其他错误立即停止重试报告。没有降低压力阈值，没有清理或恢复历史队列，飞书隔离选择仍待用户答复。业务E2E及main合并继续待实际部署后完成。

- 04:55：冻结候选8c4b1c036212582e6075f1f2f88b0f1474ecdb75原生attempt2 PASS：1085个PASS事件（含子测试）、15个包、0 FAIL/0 SKIP，完整race/隔离PG回归及anydoc构建exit0。二进制SHA256为90d80f026ac25161445dc42e6a3208cfe3ab1dfbb10fb7b7b8cb1a313b0de9f7，原始测试日志af54af8a2371726fb8b1c27c0fa692f8afe7fbc3b1c84c8525716661ec6f3903；正常停止专项容器，无stop_errors。attempt1启动预算检查BLOCKED且0容器/0测试，回执保留；attempt2复用同SHA归档，按原7GiB峰值门禁准入，未放宽阈值。
- 同SHA三组件镜像暂存PASS，尚未部署：APP 939be0a259d2、Frontend c7fe5e1991da、DocReader 7927716f942a，均为8c源码。实际golangci-lint job152876244322 PASS；App格式/vet/test/build job152874948848 PASS，其Docker启动冒烟仍进行中。另一个Feishu content integrity run49637416433在apt更新Microsoft源HTTP403时失败、测试NOT_RUN，已保留失败并只重试该失败job；不得把整体workflow success或镜像暂存当作完整验收。
- 分页验收脚本892994137已交回并经根语法/接口静态审查；仅新增ops脚本，尚未合入冻结应用候选。实际24条记录分页、浏览器第二页和同actor恢复在统一部署后执行，当前NOT_RUN。飞书真实验收隔离策略仍待用户选择，历史队列和控制状态未恢复。

- 04:15：652实际P0安全run49633865815/job152862066115 PASS，服务400/PG隔离604/处理器7个终结事件，覆盖所有九种14000行操作、unindexed读取guard/回滚、父锁/savepoint、此前Wiki撤权失败。事件含父子及包级汇总，不是独立场景数。实际lint job152862348472 FAIL3（QF1003/QF1008/QF1001），尽管工作流整体success；根已按语义等价方式修正，nil Statement用例及types/repository vet PASS。其余四项CI在观察时PARTIAL，未冒充通过。证据ci-gates-652b2c1e1-observation-1.json、ci-safety-cases-652b2c1e1.json、ci-lint-652b2c1e1-failure.json。

- 04:10：统一远端候选652b2c1e1e8c8d2673927711f5866ec5ab976a51包含全部当前修复及隔离测试PG2GiB/峰值7GiB预算；代码冻结等待统一验收。该SHA前端构建及版本标记校验PASS。原生attempt1暂存前因I/O PSI42.89被门禁拒绝，0容器/0测试；04:11复测35.65仍BLOCKED，未降低阈值。六项实际CI由task_04dcff6d7e4e/ctx_b1dab73ed607只读观察，未完成不算PASS。
- 为补齐>20条真实回收记录的分页验收，既有Wiki子工作树task_bf075b0a8d04/ctx_73e9a6b321e6只编写隔离的REST验收脚本，不执行API或读取凭证，不改变冻结应用源码或风险阈值。实际造数、浏览器第二页和恢复均等待统一部署，当前NOT_RUN。

- 04:00：未索引清理修复567b96daa已合入d46efd135并推送，独立Gemini4Hydrogen复核未发现新的阻断缺陷。实际逻辑为候选ID发现→同事务精确owner/版本准入→带原读取guard加载→只删除实际加载的获准行→聚合返回，保留外部归属和回滚断言；真实PG复验尚NOT_RUN。
- 0b原生因本专项隔离PG的512MiB上限触发OOM，后端PID182于19:52:19被signal9杀死，随后恢复状态导致连锁失败；cgroup oom_kill=1及536883200B峰值已取证。该轮最终869 PASS/72 FAIL事件，构建NOT_RUN；在保留日志及容器后终止已知失败旧候选，未结束的用例NOT_RUN。下一轮仅把隔离应用测试PG设置为2GiB，并将Go+PG峰值预算明确申报7GiB，主机压力/保留阈值不变；不操作生产MySQL或历史队列。证据application-test-postgres-oom-0b96ca58a.json、application-test-superseded-0b96ca58a.json及该SHA原生回执。

- 03:50：资源只读复测恢复后，0b96ca58a完整原生attempt1按原门禁正常准入并运行，源码含fcd45d0b6/08f66ffb3修复。当前已有与d00同源的unindexed单例FAIL，不算通过，仍运行其余完整用例；应用构建/新部署NOT_RUN。0b前端重新构建并校验源码标记PASS。根7625bc6aa另按审查建议统一Finalize预检proof门控，尚待后续统一版本回归；未部署测试或生产。
- d00实际PG证据已完成：父锁/当前来源/事务savepoint/回滚/处理器鉴权PASS；大文档8种操作PASS、unindexed清理FAIL（入口在精确行准入前加载跨归属Chunk导致拒绝）。原开发者task_7ce977477f88/ctx_ae7c0eec677b只修复该入口的候选发现/准入顺序，原跨租户/跨KB/局部Chunk及大批次断言保留。证据ci-d00c96357-observer.md。GitHub曾出现临时SSL推送失败，readback确认远端d00；待该有界修复集成后统一推送，避免取消未收集完的独立PG证据。
- Wiki关联生产修复fcd45d0b6/08f66ffb3已合入0b，独立Gemini4Hydrogen复核确认浏览器候选检查、最终原caller文档校验及删除hold后的普通生产者证明边界在源码关闭；作者本地仓库33 PASS/2个PG用例NOT_RUN，不冒充完整服务/PG/应用验收。Wiki读取不赋予原文档、Chunk或资源权限。证据wiki-08f66ffb3-final-review.md。

- 03:30：已合入fixture-only 7b7be78f0，经真实回收/恢复/贡献核验及受控删除构建索引历史状态。更正此前定位：原始失败在held页面deleted_at更新，不能声称resolved_at元数据本身被触发器禁止。d00c96357原样本地仓库Wiki重跑21 PASS、0 FAIL、2个PG用例NOT_RUN，整体PARTIAL，证据wiki-repository-windows-d00c96357.json。
- f11实际P0安全CI49624937420仍FAIL：/revoked及/revocation_rejoin在成功B-only生成后读取页面record not found（service测试317行）。原开发者task_d54ae7c86a45/ctx_ad01b2cbb835与独立Antigravity task_60965a7e749e/ctx_9485ac750fcb分别追踪当前正常Wiki读取权限/来源证明，禁止用Raw私有读取替换可见性证明。证据ci-gates-f11b70f00-observation-1.json、ci-safety-f11b70f00-failure.json。
- 最新远端候选d00c9635737e74f069d994828f68be71aa8939dc仅加fixture修正及CI执行条件：在PG夹具准备成功后，即使服务测试失败也继续独立PG隔离与处理器用例，整轮仍保留FAIL。该条件不忽略失败、不绕过校验。f11未完成job可能被新候选取消，不能算PASS。03:28主机I/O PSI=56.73，资源门禁继续BLOCKED，测试应用仍2df。

- 03:25：Wiki四项后续提交c29a4808e/05c09c97a/aa7fac3ce/9e5467bf4及大文档同事务分批修复a900ff535已合入并推送统一候选f11b70f00f77bb584bee2d7473bc1875162987da。不同模型复核确认Wiki六项原问题、Finalize nil context、原夹具问题及19处批量回调的新增精确PK绑定上限问题在源码关闭；新PG/CI/应用验收尚未通过，不批准部署或main合并。
- f11本地原样Windows/SQLite仓库Wiki回归：20 PASS、1 FAIL、2个PG用例NOT_RUN事件。唯一失败TestAssetWikiIndexTargetIgnoresResolvedAndDeletedHolds直接结算仍受保护的hold，被现有保护正确拒绝；原开发者修正代表性历史状态夹具，不关闭guard或删除原断言。证据wiki-repository-windows-f11b70f00.json，日志Hash7c7ce34c7420bd1893fbace25c983a876a2047ac256d579561947937e7855d86。
- f11实际P0安全49624937420、lint49624939072、前端49624939058、Personal MCP49624937738等CI重新运行；只读观察task_44f783590bfe/ctx_cf87b0f729ce核对实际job和失败日志。测试宿主机只读探测数据盘sdb忙碌约98%、持续读约50–58MB/s，I/O PSI仍超过门禁；未放宽限制，未改生产MySQL、无历史任务恢复或清理。

- 03:00：普通失败回调、exact Chunk源优先写入、workspace快照锁顺序三项修复a40fe2d77/922b38ef3/2633b4bcb已合入4ecc523c7，不同模型复核确认原High及路由竞态在源码关闭；事务savepoint修复9a1亦获独立源码复核。原生专项d1402812b attempt1被主机I/O门禁拒绝（BLOCKED，0容器/0测试），复测I/O avg10=34.54仍BLOCKED，保留原始回执。没有降低阈值或清理任务。尚待实际PG/race通过，不能算P0批准。
- 4b9完整原生最终FAIL：993 PASS、14 FAIL、0 SKIP父子事件，日志Hash a419fc58dfe4674782a43421997b9e948e3a91585a8f70d7f93d275778ad22c7；应用构建NOT_RUN。实际远端P0安全49616865439、Personal MCP相关包49616865570、Wiki恢复49616865752均FAIL；后者另外捕获失败预检返回nil context导致Finalize panic。GoLint49616865183实际golangci-lint(.) job FAIL（50处lll及1处QF1001），尽管工作流整体success。上述问题均已交原Wiki开发者修复，原安全断言保留。
- 大文档精确PK谓词超过PG绑定参数上限的兼容性问题，由既有原开发者task_7365e0943d6d/ctx_04672504c100有界修复；同一事务内分批精确行写入、保留全批失败回滚及外部owner隔离，不引入文档数量限制或新Schema。

- 02:45 最新进展：统一候选4b9c18b57已合入Wiki 6ce24e3c0/f950e6331/42145cfe6并推送PR633，Linux/真实PG/race与远端CI运行中，未部署。ba78585b1实际golangci-lint job、P0安全及Personal MCP相关完整包CI均PASS。Antigravity独立审查确认原四项任务栅栏问题在源码关闭，但确认ordinary失败回调、exact Chunk入口、workspace快照仍有锁顺序遗漏，以及savepoint回滚可能保留失效锁证明；新候选不获批准。原开发者task_05a98f7b9712/ctx_59294070f8b7修复三条遗漏路径，协调者9a1cb97c2通过SQL事务标记核验锁证明真实存续并补嵌套回滚回归，后者PG运行尚NOT_RUN，本地nil Statement用例PASS。Wiki独立审查task_7177672e7e29/ctx_3614e51b3b04和限定格式修复task_721c47b84784/ctx_18ac89f33081分别进行中。
- 1d1原生attempt2最终FAIL：820个PASS事件、1个FAIL事件，另有服务整包10分钟超时（最后PG测试启动仅1秒即到全包预算）。监听回调问题已由ba修正；37a83c053保留全部失败证据并为扩充的完整race回归设置20分钟整包及30分钟编译运行预算，所有用例、断言和主机资源上限保留。不将旧结果当新候选通过。
- Wiki新实现覆盖全局撤销后的B-only定向重建、恢复A后的重新合成、真实finalize索引修复、旧回执退役及手工/未知正文不可恢复删除保护（HTTP409）；手工页面完整恢复UI/API未实现，不声称已完成。原生产KB破坏性删除与旧KB删除任务已受治理服务隔离，另行核查内部bulk路径的实际可达性。
- 02:50 Wiki独立审查完成，确认锁顺序、>2048文档普通删除误阻断、默认关闭PersonalMCP时队列/租约未联动、空源及已结算索引hold、历史回执重复调度和HTTP冲突映射六项问题。原开发者在既有task_721c47b84784/ctx_18ac89f33081处理中；没有新建堆叠分支。4b9原生尚运行，已记录841 PASS/14 FAIL父子事件，失败涉及目标修复/重试、手工历史检查及缺稳定来源身份的撤权夹具；不算通过，保留所有原断言和失败证据。根锁证明9a1独立审查为task_5853ede2b076/ctx_e3d5127645c7；PG回滚/重新证明仍NOT_RUN。

### 先前快照（已被上面的最新结果覆盖）

- 1d1b6cf37整合了精确PK/当前owner SQL谓词、整批重解析前检、保留诊断的outbox分页恢复、真实移动处理器快照夹具和根事务锁修复。四项原GoLint问题已处理；该轮实际lint仍FAIL（新增谓词需tagged switch），P0安全FAIL（新增锁竞争测试监听了Raw而非Scan真实使用的Row回调）。ba78585b1只修正该测试监听与lint形态，真实锁竞争/源权限/事务绑定断言保留，未放宽生产校验；最新CI仍在验证，不沿用旧PASS。前一轮真实PG两个事务/owner及共享锁用例单独PASS，不等于全部P0批准。
- 1d1原生attempt1在暂存前被I/O门禁拒绝，0容器/0测试，保留application-test-host-admission-1d1b6cf37-attempt-1.json。只读复测负载恢复后，attempt2按相同门禁正常准入并运行，结果尚未完成。没有降低阈值、清理任务或操作MySQL。
- Wiki 6ce24e3c0只完成完整有效贡献者的sealed页面修复，尚未合入/运行；其剩余索引、缩减贡献者、手工/无证明页面及旧修复回执问题由同一Codex继续task_c2f5b5ccedb5 / ctx_3373fcdcc089。必须区分明确全局撤销与触发者私有/Key范围/临时403拒绝；后者不得导致全局贡献移除。恢复A还要覆盖A删除→B独立新页→原hold已结算→恢复A→新验证合成的实际顺序。
- 飞书隔离路径已经形成可审查方案FEISHU_ACCEPTANCE_ISOLATION.md，并向用户异步确认验收环境选择。当前不放开22条历史重试及22个历史来源，不把未回复当授权；代码和其他验收继续。配置/身份/模型/回调未改变，无历史业务恢复。
- 26eca正常合入2a58b6245和最新origin/main 62b81cd18。原样Linux/真实PG/race951 PASS、0 FAIL、0 SKIP及AnyDoc构建 PASS，但独立Claude审查确认非唯一列导致越界写入、外层事务锁顺序冲突、重解析缺完整前置校验及outbox毒记录饥饿，源码批准 FAIL，禁止部署/合入main。证据 task-generation-2a58b6245-review.md、application-test-host-26eca60bd-attempt-1.json、application-test-cases-26eca60bd.json。原开发者 Codex task_afb8ebd5fa50 / ctx_61476b869831 修复精确PK、整批前检和outbox公平恢复；协调者直接修复锁顺序及事务绑定共享锁证明，654c63709/50110af46/4eb74d74d 已提交，尚未运行整合后的Linux用例。Windows vet尝试出现测试import诊断后停止，仅保全结果，不作为通过；测试改用既有SQLState接口，无新依赖。
- 26eca远端实际P0安全、前端、运维job PASS；GoLint实际golangci-lint(.) job FAIL，尽管工作流整体success，剩3个dimension未用参数和1个字符串context键。Personal MCP完整相关包CI FAIL：move handler新增GetRepository调用暴露原测试stub嵌入nil接口的panic，原开发者正在补完整适配器和生产快照断言，不删原鉴权/去重断言。见 ci-gates-26eca60bd.json，整体 FAIL。
- 原样PG新测试确实使用自己新建容器内的专用weknora_evaluation_dataset_test及vector扩展，开启必需PG标志；没有改测试拒绝业务库的断言，没有连接现有业务数据库。
- Claude Wiki任务因额度不足停止且工作树零修改，guarded stop已确认；同一task_e19c75847495现由Codex ctx_c2d798ac1dde在原子工作树继续实际开发。Antigravity已探测到现有默认Gemini4Hydrogen，但独立审查task_46274a096bf4 / ctx_27b9057e96a2也被额度上限拒绝，已确认停止，审查 NOT_RUN；未改账户/模型/供应商配置或购买额度，额度恢复前不声称完成不同模型复核。
- 飞书只读运维诊断 task_16a5e5bbf2ed已完成：SQL活动epoch在旧RedisDB0有存续控制记录，但当前DB15缺控制状态；现有自动服务正确拒绝把它当新安装，旧签名恢复接口410。不得拷一个键、跳过回执审计或清队列。后续Codex task_6a4e32b3ab76 / ctx_c00926b7ad0a仅只读核查消费者身份和可验证控制平面交接方案；同步E2E保持 BLOCKED。
- 2df 原样 Linux/race/真实 PostgreSQL：926 PASS、0 FAIL、0 SKIP事件，AnyDoc应用构建 PASS；事件含父子测试，不等于独立场景数。日志及二进制Hash见 application-test-host-2dfd17fb4-attempt-1.json。
- 2df CI：GoLint49577428702、P0安全49577427657、前端49577428249均 PASS；核验实际lint、Docker及类型检查构建job，未依赖工作流容错状态。证据 ci-gates-2dfd17fb4.json。
- 2df 四格式新上传、Hash/Chunk及三种召回 PASS；Word普通删除9项、原位置恢复14项、物理资源前后Hash/ID/关系保持 PASS；PDF/XLSX/Markdown批量23项及三份Hash PASS。真实Go SDK删除和恢复各6项 PASS；实际Codex CLI删除和恢复各5项 PASS。删除时返回明确资源拒绝，Codex以failed事件表达该预期拒绝，初始脚本仅收completed造成误判；原始误判receipt及加密执行轨迹保留，重验仅接受精确拒绝文本、不接受传输错误。
- 2df 真实REST读者/Editor/空间管理员和旧JWT撤权16项 PASS，包含Editor删除他人团队文档、撤权后拒绝恢复和元数据泄露、现任管理员原ID恢复、原件Hash不变。私人权限17项 PASS；真实8443 Go SDK只读5项 PASS，含写入Key也不能新增。外部Personal MCP新增、幂等重试、精确单KB可写范围、解析完成及正文/检索均 PASS。各项见对应 *2dfd17fb4*.json。
- 新增实际内嵌PNG的DOCX上传 PASS，原文件和ZIP中PNG各自Hash已记录；生命周期验收 PARTIAL。文件处于finalizing、摘要completed、仅一个Wiki子任务待处理；只读核查知识库Wiki状态 verified_regeneration_required，保留原任务并交定向修复任务处理，不强制完成、不关闭Wiki、不清队列。首次状态脚本把尚未完成判为FAIL的receipt另存status-attempt-1，当前状态明确PARTIAL，尚未执行恢复检查。
- 该DOCX实际解析产生独立extracted_image资源，物理PNG Hash与ZIP原图Hash一致；原文件47465B、独立PNG10410B，均绑定原文档和固定后端。只读资源清单 rich-image-2dfd17fb4-resources.json；删除期间及恢复后图片Hash检查仍 NOT_RUN。
- 2df正常检索同一旧基线四份文档、每模式1次预热加20次采样：召回均100%；P95实测BM25 289.49ms（1.358倍）、Vector 5400.58ms（0.957倍）、Hybrid 4525.40ms（1.016倍）。该小型语料受外部模型和主机负载影响，无已约定SLA；旧版SQL次数未采集，整体性能对照 PARTIAL，不能伪造SQL前后值。证据 retrieval-before-after-2dfd17fb4.json。
- aec 历史版本真实浏览器单份及两份批量上传、删除、回收站和恢复 PASS；原ID/目录/标题/内容不变，侧边栏无固定回收站，截图见 ui-aec7b9c7c/、ui-batch-aec7b9c7c/。aec 四格式REST、真实Go SDK删除/恢复、私人隔离及8443只读 PASS；实际Codex恢复后检索 PASS，删除阶段因模型容量超时 BLOCKED。不将这些结果冒充2df完整验收。
- b90新回归在旧代码上的尝试因双重指针编译错误 FAIL：服务断言 NOT_RUN，其他548 PASS事件，不作为动态复现越权的证据。35ca修正指针后原样Linux925 PASS；2df新增错误保留回归后926 PASS。旧失败证据保留。
- 2df机器资源授权边界已获不同模型独立源码复核，runtime由上述Linux执行；不代表全部资源入口或整体P0批准。最新任务归属以本节前述实际task/dispatch为准；禁止把已交回、失败、额度停止的旧任务继续写为运行中。
- 最新fetch：origin/main 62b81cd181bf1e4a37c91c49e0b4aae5b0b5d7de，上游 main e09481552bd15752d450ca08b167d09a75229f5f。origin新增独立QA验收提交已合入26eca及后续本地修复，不包含P0生产合并；独立跨空间QA及生产MySQL保持不变。
- 本轮最终统一版本的附件/图片、Wiki定向修复、数据源同步、并发重启、迁移安全回滚及完整真实客户端验收尚未全部完成，不批准合入main或生产发布。GitLab/Confluence真实验证按用户要求留待生产，明确 NOT_RUN。

## 历史过程记录（以下结果以各自提交为准）

## 当前候选代码与本轮验证（2026-12-15 22:35）

23:08 后续：498de8df2 已合入 faec128f9，来源限制只允许继续尝试独立知识来源，不能转到消息或临时资源，并保留原来源错误、依赖和取消错误；Wiki 新增真实严格Web/完整来源/别名回归 b21a8d145 同步合入。faec 原样 Linux/race/PG、应用构建正在运行；前端本地构建 PASS（source-stamped footer），远端安全49570623813、lint49570623646、前端49570624914 均尚待最终结果。独立复核 ctx_65d8d6138dd6 额外检查“受限A和独立B均不在当前端点范围时的历史消息资源”边界，不能因已完成有范围A的回归就认定该额外边界通过。

aec 新版真实验收：四格式均completed，原件Hash/Chunk和BM25/Vector/Hybrid四份完整召回 PASS；Word普通删除、直接文档/Chunk/下载拒绝、兄弟文档召回和删除期间物理字节保留 PASS；原ID/目录/标签/提交人元数据/Chunk/Hash恢复14项 PASS。真实Go SDK删除阶段6项 PASS；Codex CLI删除阶段240秒超时，BLOCKED，不算通过，原始输出保留在加密状态。私人治理/当前授权17项与8443真实Go SDK只读5项 PASS。真实浏览器UI单Markdown上传、普通删除确认、回收站记录、行恢复、相同ID/标题/目录/正文与无侧边栏入口 PASS，见 ui-aec7b9c7c-report.md 和9张截图；该报告不是全部角色/批量/完整P0批准。

Antigravity浏览器任务 ctx_b4d00ff468ec 在执行前因modelUnavailable（gemini-4-neon-high）失败，按回执释放失败会话；同一Task task_08eb0a93f496 换现有Claude ctx_afed32305106，已真实执行上述UI写入验收。未更改账户、API、供应商或模型配置，未用模拟预览替代真实界面。

当前候选 aec7b9c7c0db612d731828ee920be731799361d1，包含 R5 lint 修正 ab9d97bb9 和 R4 残余策略修正39d2c9416。R4 新增 MCP 只接受直接 KB 共享、按实际能力判断当前 ask Agent、IM/embed 自有 Agent 旧空模式按配置列表解释；不吞掉来源撤权错误。独立复核 task_b77d8083c32d / ctx_66f00d809061 已静态关闭 B/C/D，runtime NOT_RUN；剩余非撤销来源限制的多知识来源兼容问题交原 Codex task_5a2a85beb931 / ctx_152c20e624fd，禁止向消息/临时资源降级开放。Wiki 合并回归 b21a8d145 已交回，尚未集成；其临时 overlay SQLite 结果不代替原样 Linux 验证。

aec 原生第二次尝试：897 PASS、0 FAIL、0 SKIP，AnyDoc 应用构建与前端6961模块构建 PASS，实际日志 SHA256 已核对；第一次启动因瞬时I/O压力被门禁拒绝，0容器/0测试，独立保留 application-test-host-aec7b9c7c-attempt-1.json。第二次复用同SHA已校验源码，按相同门禁正常准入，未调整阈值、清理任务或变更MySQL。证据 application-test-host-aec7b9c7c-attempt-2.json、application-test-cases-aec7b9c7c.json。安全 CI49564118962 PASS；lint工作流49564118940总体success但实际 golangci-lint(.) job152619287463 FAIL，剩2项（ownerID无效初始赋值、测试行宽122），按实际job记FAIL，正在修复。镜像暂存 PASS，统一测试部署进行中，不把镜像暂存或HTTP200当作业务验收。以下历史结果只覆盖其自身源码，不覆盖后续候选。

R4 bd92aba696/12250ec926 与 R5 7d1384808/3a220da32 已正常合入集成分支181992d1f。重新读取远端发现 main 更新到 b262dc10fa80f4288d8e9d7c1eb5ae425c7fb6ec，上游 main 仍为 e09481552bd15752d450ca08b167d09a75229f5f；从最新 main 正常合入集成分支 f9819a51d，未把 P0 合入 main。唯一文本冲突是 Wiki 查询：保留生命周期候选上下文，在选择 page_validation_inputs 别名之后再应用完整来源 Web 授权约束，避免任一保护被覆盖。e88128965 增加了相关 Web/access/会话回归及专用 PostgreSQL Schema 测试参数；058585f73 仅格式化两个新增别名测试夹具。

| 当前候选验证 | 结果 | 证据与边界 |
| --- | --- | --- |
| 181992d1f 原生测试启动 | BLOCKED | application-test-host-181992d1f-attempt-1.json；资源准入因 I/O/内存压力拒绝，0 容器、0 测试，原始 FAIL receipt 保留 |
| e88128965 前端生产构建与类型检查 | PASS | 源码标记构建 PASS，6961 模块，vue-tsc --build --pretty false exit0；不代表新候选应用部署或完整前端 CI |
| e88128965 扩充的 Linux/race/PG 测试 | FAIL | 最终795 PASS、56 FAIL、0 SKIP（含父子事件，不是56个独立根因）；应用构建 NOT_RUN；application-test-host-e88128965-attempt-1.json 和 application-test-cases-e88128965.json，日志SHA256已核对，不沿用旧572 PASS |
| e88128965 远端 P0 安全与 lint | FAIL | safety run49552111334、lint run49552120667 均已实际失败；安全失败集中于后来3b71修正的机器主体持久ID夹具，新8de原生测试已通过，但不是远端CI通过 |
| R5 最终独立源码复核 | PASS | final-verification-registered-alias-3a220da32.md；删除多余持久任务读取分支、空适配器拒绝及 Viewer 差异已复核，runtime NOT_RUN，不代表全部P0 |
| 实际应用及 MySQL 隔离复查 | PASS | 仍58ae/Schema3072，三组件一致、旧Worker停止、RedisDB15任务保留，MySQL PID1518未变；未部署失败候选 |

当前失败已按根因处理：R4 新增有效 embed、机器消息/临时所有者初始签发被拒绝，已交原 Codex 在当前主线基础上修复（ctx_2d09e6699a01），不得关闭校验或伪造人类身份。/r 测试的未绑定后端裸 stub 已改为明确验证的 legacy-alias 后端夹具；MCP 已登记裸路径不再应返回提供方原生签名 URL，测试正在改为核验受控/r能力、原所属租户及不调用原生签名。原有撤权和错误拒绝断言保留，修改后尚未运行 Linux，不标PASS。

该轮实际根因已进一步确认：Session.BeforeCreate 与 Message.BeforeCreate 会替换传入 ID，R4 新夹具原先继续用旧常量构造 Principal、所有者和变更条件，导致有效签发找不到对应行。3b71f7825 统一使用钩子返回的持久 ID，每次会话变更要求 RowsAffected=1，并修正生产查询 DB 在机器身份重建后重新绑定当前上下文。0eba7561c 改正 /r/MCP 的后端夹具和原生 URL 旧预期，原调用者、撤权、来源及物理绑定检查未放宽。两项已合入统一候选8de9de39281f2d5ab9225a8248ab65a8273be952，并重新发起完整 Linux/race/PG 验证；结果仍未完成。旧e881的FAIL证据和795/56事件清单保留，不覆盖、不改名为PASS。新候选尚未部署，实际应用继续58ae。

8de9de392 的该次运行现已结束：852 PASS、0 FAIL、0 SKIP，原生 AnyDoc 应用构建 PASS，二进制 SHA256 为9a56f4842ff3c145392ac72da363d15d24121003e068882f9c915b0f11c98fce。原生日志 SHA256 已核对，证据为 application-test-host-8de9de392-attempt-1.json、application-test-cases-8de9de392.json。测试容器正常停止并保留；这不是实际部署/E2E通过，也不覆盖后续审查发现。

独立 Claude 最终源码报告 r4-final-3b71f7825-review.md 确认原凭证轮换、多所有者、重建上下文及持久ID修正，但发现 MCP 的共享 Agent 回退超过实际 MCP 请求策略、仅ask能力的默认Agent有效性未检查、旧空KB模式兼容问题，已交原 Codex ctx_7f96839059a2 修正并补回归。对于报告A的来源限制错误，不采用泛化吞掉后转消息/临时资源的做法；要求真实 catalog 的撤权拒绝及独立有效来源回归，保持“撤权后不能从历史消息/资源继续读”的产品约束。IM 临时Token正常刷新不等同于来源撤权，不额外引入全凭证JSON固定规则。

e881 的远端 lint run49552120667 实际19项FAIL（返回值、格式、行宽、上下文参数、switch），当前正在修正，不套用旧640的PASS。部分格式已在058585f73完成；R5分支剩余行宽与Close返回值由协调者修正，机器测试文件交其当前文件所有者修正。行宽按仓库 tab-width=4 计算，不能用原始字符长度代替。

Antigravity 在恢复后接续 R4 审查，但 ctx_e1af92cf83f1 出现10分钟无模型输出；协调者核实 live/waiting 后 guarded stop 确认关闭，没有重复启动或改账户配置。同一任务已转 Claude ctx_cdc340ea1080，最终目标12250ec926仍在复核。另 Claude ctx_7bd4615ec0ef 在既有子工作树补 Wiki 生命周期与完整 Web 来源约束的真实回归，限定新测试文件，不改生产策略。源码修复、运行验证、未完成审查均分开记录。

## 最新统一版本验收（2026-12-15 20:37 起）

| 验收范围 | 结果 | 证据与边界 |
| --- | --- | --- |
| 58ae9a2d7 原生 Linux 专项及应用构建 | PASS | application-test-host-58ae9a2d7-attempt-1.json；572 PASS 事件、0 FAIL、0 SKIP，包含新真实 PostgreSQL CAS/并发/锁等待到期测试；非完整 E2E |
| 58ae9a2d7 前端生产构建及三镜像暂存 | PASS | application-image-stage.json；前端版本标记和完整源码 SHA 核验，未跳过 CSS/类型等既有安全规则 |
| 58ae9a2d7 统一测试部署 | PASS | application-deployment-verification.json；Schema3072，旧组件停止且 restart=no，RedisDB15 原任务保留，MySQL PID1518 未变 |
| 私人权限 REST 专项 | PASS | rest-private-isolation.json，17 项：治理权限不授予私人正文、附件、Chunk，混合权限批量拒绝、元数据脱敏、原身份/Hash 恢复；私人 MCP 与历史链接不在该次范围 |
| 真实 Go SDK 8443 只读验收 | PASS | mcp-8443-readonly.json，5 项，真实 TLS 校验、四份正常文档召回/读取及写入拒绝；不代表删除期间的 MCP 隔离验收 |
| 新四格式上传和解析、原件 Hash、三种召回 | PASS | fresh-upload-58ae9a2d7.json、fresh-upload-58ae9a2d7-baseline.json；四份最终均 completed，原件 Hash 与上传相同 |
| 新 Word 单文件删除恢复与物理保留 | PASS | fresh-upload-58ae9a2d7-trash/restore/physical.json；正文、下载、Chunk ID 隔离，三种检索保留兄弟文档；原 ID/目录/标签/Chunk 恢复，原件 Hash、大小及资源关系不变；独立附件 NOT_RUN |
| 新 PDF/XLSX/Markdown 批量删除恢复 | PASS | fresh-upload-58ae9a2d7-batch-formats.json；批量幂等、逐文档拒绝读取、正常 Word 召回、原身份/元数据/Chunk/Hash 恢复 |
| 新资产真实 Go SDK 删除和恢复检索 | PASS | fresh-upload-58ae9a2d7-mcp-trashed/restored.json；keyword/semantic/hybrid/grep 均返回 complete，删除文档 ID 拒绝，恢复后四份全部重新召回和正文读取；真实 Codex 客户端仍另行验收 |
| 真实 Codex CLI 恢复后检索和正文 | PASS | codex-fresh-58ae9a2d7.json；实际5项 MCP 调用完成且经 Coordinator 核查载荷，三模式与 grep 返回完整四份，Word 正文含合成标记；Codex 删除阶段 NOT_RUN，不等于整个客户端生命周期验收 |
| 三种检索前后 P95 与召回 | PARTIAL | retrieval-before-after.json；每种预热1次、计20次，最小召回率均100%；P95比值 BM25 1.178、Vector 0.949、Hybrid 1.266；无 SLA 阈值，旧版 SQL 次数未采集，不能制造前后对比 |
| 实际页面入口、页签、范围及响应式 | PASS | ui-58ae9a2d7-report.md 和7张实际截图；侧边栏无永久回收站入口，KB更多可进入；三范围、未选禁用恢复、搜索、640px无溢出与无控制台错误；超过20条翻页 PARTIAL，UI写操作 NOT_RUN |
| API 授权缺陷与覆盖独立源码复核 | PASS | fix-verification-58ae9a2d.md；机器主体用户身份污染、私人 KB、混合 owner、流中撤权及 H2 hash 期间绑定变化已在源码关闭；审查者 runtime NOT_RUN，模型 UNKNOWN；不授予整体 P0 通过 |
| 远端 Go Lint CI | PASS | 640124442 的 run49543597981，实际 golangci-lint(.) job success，未依赖 continue-on-error；58ae 的21项与 f0 的1项失败记录保留在 GitHub |
| 远端 P0 保护 CI | PASS | 640124442 的 run49544650325 / safety job152542603017 success，真实 Linux/PostgreSQL/race 工作流；不代替外部来源与完整业务验收 |
| 远端前端完整 CI | PASS | 640124442 的 run49544805059，Docker multi-stage image 和 Test/type-check/build 两个实际 job 均 success；见 ci-gates-640124442.json，不覆盖尚未集成的新修复 |
| 远端运维脚本与证据 CI | PASS | e913a46b2 的 run49545025563 success，新客户端脚本与 JSON 证据语法、空白检查通过 |
| CI 修复后的原生 Linux 业务专项和构建 | PASS | f0f505380 的 application-test-host-f0f505380-attempt-1.json；572 PASS、0 FAIL、0 SKIP，原生应用构建 PASS；测试应用仍58ae，不冒充已部署新提交 |
| 最新浏览器、四格式删除恢复、Wiki/同步/并发/回滚 | PARTIAL | 浏览器已派 Antigravity 实际验收，其余继续执行；既有 ec72 证据仅属于旧版本 |

源代码候选已正常推送原草稿 #633，保留原堆叠 PR 与 #624 的有效提交。a96802446 修复租户 API 兼容用户身份和多 owner 能力判断；c0e0e610d 修复 H2 读取期间新增知识绑定后的错误授权回退；d57a68630 补真实 HTTP 流中撤权和 API 边界测试；58ae9a2d7 正常合入 ea22eca82 真实 PostgreSQL 测试。此前 d57 原生 554 PASS/0 FAIL/0 SKIP 与失败的 54bf 运行均单独保留，不能混用。

当前剩余实际开发范围：其他机器主体 IM/embed/MCP endpoint 的完整当前策略、已登记物理别名与未登记旧原生链接 R5、Wiki 来源变化后的定向修复、部分外部索引/批量任务发布栅栏，以及完整客户端/附件/同步/并发/回滚验收。未因局部测试通过合入 main，也不发布生产。

当前集成 HEAD 为640124442，测试应用仍是58ae9a2d7；f0f505380 的原生 Linux 专项及构建运行中。Codex Task task_74f0d40b4507 / ctx_d9bc7e164534 在现有 codex-restored-generation 子工作树实现 R5 已登记物理别名保护；Antigravity Task task_154c8b2a0839 / ctx_d9989b8eeff7 在现有 recycle-tabs-polish 子工作树完成其余 R4 机器策略。文件边界隔离，未增加新堆叠分支。已结束的 UI Task task_0aa97d5c1b99 / ctx_38a11689fc26 仅按只读范围验收，不代替删除恢复执行。新 MCP 专项第一次误用原固定范围 Key，真实403拒绝访问新KB，保留该 FAIL 尝试；后续仅创建独立限该合成KB、retrieve能力、1小时有效期的测试Key，没有扩大原Key范围。

R5 实现已交付7d1384808，文件服务及仓库专项、build/vet由 Codex Worker 报告 PASS，完整文件包受测试端点 DNS 环境限制，服务包 Linux 仍 NOT_RUN；尚未集成或部署。独立 Antigravity 复核为 task_6803f129ff85 / ctx_3cbd21e19872，固定审查该提交，等待回报。未登记历史原生 URL 的剩余缺口明确保留。

后续编排校正：上述两个 Antigravity Dispatch 均因 Individual quota reached 停止产出，协调者按原任务核实 idle/live 并 guarded stop，已确认关闭。没有更改模型、供应商或账户配置，也没有清理任务或源码。R4 task_154c8b2a0839 复用相同干净工作树640124442，改由 Codex / ctx_8f54eade14b7 承接；已回复匿名访客资源链接拒绝、合法 IM Agent 夹具和当前 MCP Scope 重建三项具体设计及最小文件所有权扩展。R5 独立审查 task_6803f129ff85 改由 Claude / ctx_31752693b7b1 复用同一任务只读审查。两项仍未回报完成，不把额度错误或重新启动算作开发完成。

R4 后续交付 bd92aba696（六个限定文件，尚未集成），Worker 编译/vet/格式 PASS，运行测试因 Windows DuckDB 链接限制 NOT_RUN。Codex 协调者复核发现按首个来源提前拒绝的多 owner 回归，并要求补凭证轮换失效证明及 MCP 真实夹具；已交原 Worker task_daa34909df2d / ctx_5572fbb76e91 修复，保留原提交。

R5 独立 Claude 审查完成：未确认七文件差异中存在生产绕过；四项条件性源码/兼容顾虑见 review-registered-alias-7d1384808.md，runtime NOT_RUN，实际模型 UNKNOWN。协调者要求删除当前生产无调用点却放宽持久 SystemTask 读取的新增分支、证明生产适配器装配和补正常 Viewer/派生资源差异用例；原 Codex 在既有子工作树 task_2618369a63d4 / ctx_cdbbcee1ca45 继续小范围修正，尚未完成。未把“未发现已确认绕过”当成整体 P0 通过。

集成提交351797dd7已扩充原生 Linux 与 GitHub P0 安全门禁的测试选择及路径触发：实际运行新增 TestMachineGrant、TestRegistered、H2 和 MCP 资源回归，避免只编译不执行新增用例。新候选集成后需运行这些扩充后的门禁，旧640 CI不代替新测试。

用户于 2026-12-14 明确将 GitLab、Confluence 真实数据源验证延后到生产阶段，本轮记为 NOT_RUN，不再等待测试地址，也不因这两项延期单独阻塞 P0 合入；生产验证及发布仍需对应上线授权。回收站入口第一次调整不完整：普通入口移入“更多”，但侧边栏“企业知识资产”仍指向同一回收站。现两个入口均从侧边栏移除，普通与企业入口均放入空间知识库“更多”，企业项仅系统管理员可见；实际入口验证见 `evidence/ui-recycle-entry-complete.json`。后续页签视觉反馈由 Antigravity 实现、Codex 审查并修正设计令牌 CI 问题，已统一部署并真实验收，见 `evidence/ui-scope-tabs.json` 与截图。未修改样式检查基线，也未关闭 CSS 处理或类型检查。

## 前一版本 ec72 的部署和真实验收（历史结果）

| 验收范围 | 结果 | 证据与边界 |
| --- | --- | --- |
| ec72d4ec4 隔离 Linux 专项、原生应用构建 | PASS | 415 个通过事件，0 FAIL、0 SKIP；application-test-host-ec72d4ec4-attempt-1.json，不代表完整业务验收 |
| 统一测试部署及实际 Schema 3072 | PASS | application-deployment-verification.json；旧组件停止、restart=no；MySQL PID 1518 未变，Redis DB15 历史任务保留 |
| 当前版本私人权限 REST 专项 | PASS | rest-private-isolation.json，17 项；历史资源链接及私人 MCP Key 不在该次范围 |
| 8443 真实 Go SDK、TLS 验证及只读写入拒绝 | PASS | mcp-8443-readonly.json，5 项；SDK 非零退出来自预期写入拒绝 |
| 新上传 Word/PDF/XLSX/Markdown 解析、Hash、三种召回 | PASS | fresh-upload-ec72d4ec4.json、fresh-upload-ec72d4ec4-baseline.json；四份全召回，未测 P95 和 SQL 次数 |
| 新 Word 普通删除、原 ID/目录/标签/Chunk/Hash 恢复 | PASS | fresh-upload-ec72d4ec4-trash.json、fresh-upload-ec72d4ec4-restore.json；删除时直接文档/Chunk/下载拒绝，三种检索保留正常兄弟文档 |
| 新 PDF/XLSX/Markdown 批量删除和恢复 | PASS | fresh-upload-ec72d4ec4-batch-formats.json；幂等、直接读取拒绝、正常 Word 召回及恢复 Hash |
| 新资产物理字节保留 | PASS | fresh-upload-ec72d4ec4-physical.json；删除期间四份原文件仍在，恢复前后资源关系及 Hash 相同；独立附件 NOT_RUN |
| 停用空间资源链接审查 finding 1 | PASS | a1dd9bb88 源码复审关闭，后续 ec72 Linux 运行包含修正后的正负例；不代表全 P0 审查通过 |
| 历史空 Hash 兼容、机器主体 R4、旧 HMAC/未登记链接 R5 | PARTIAL | 仍有未完成项；CopyFile Hash/大小修复已在 5b04770c6，本次新修复尚未部署，不宣称历史兼容已关闭 |
| 完整浏览器/MCP/Codex/Wiki/来源同步/并发/回滚验收 | PARTIAL | 各旧版本证据保留；不可用本轮 REST 场景替代所有真实客户端和故障场景 |
| 621ec78a4 远端 CI | PARTIAL | GitHub 连接恢复，正常推送原 #633；采样 13 SUCCESS、9 IN_PROGRESS、57 QUEUED、3 SKIPPED、0 FAILURE，未将排队或运行中记为通过；后续 58f71ca2c 尚未推送 |

一次旧版 Worker 身份纠正工具在已使用自动身份的新部署上被前置断言拒绝，未创建、停止或替换组件，失败证据 worker-identity-refresh.json 保留为 FAIL。正式版本校验独立核验实际镜像、源 SHA、二进制、自动身份和旧 Worker 隔离，PASS 不覆盖该失败操作。

2026-12-15 后续实际开发：新候选代码为58f71ca2c；已增加旧 HMAC 对已登记/知识原文件的拒绝、当前空间状态/租户路径检查、流读取前后重验及禁止缓存。CopyFile 注册/绑定失败保护已修复独立审查 CF-1，文件服务专项 PASS（2.366s），流读取助手单元测试 PASS（0.778s），不等于完整路由包或 HTTP 验收。621ec78a4 原生 Linux 为419PASS事件、0FAIL、0SKIP，应用构建PASS；6bfb37dfa 原生尝试在启动测试前遇到另一个存活任务持有执行锁，创建0容器，测试NOT_RUN，汇总状态BLOCKED，原始FAIL/BlockingIOError记录保留。MySQL PID1518不变。独立 Antigravity H2/CopyFile 报告见 evidence/resource-authority-copyfile-h2-review-621ec78a4.md；H2实现、R4、R5其余入口及完整业务验收仍未完成，不合入main或发布生产。

后续权威状态：当前业务候选为e7d289b2d24f562bac200de9f424440375a55e70，已正常推送原草稿#633，未合入main。H2三项提交dd6458e64/11f852fc0/5aec4187b已正常合入465f4a448；复审发现的原后端证明和到期时间CAS已修复，新增锁等待后重新检查TTL。H2 Windows文件服务/资源仓库/storageurl测试由Antigravity报告PASS；服务/路由及真实PG仍需Coordinator验证，不算完整验收。Claude的R4任务只读调查、0修改、0测试、0提交，已正式交回；Codex在174c1848a实现租户API凭证当前能力/KB/身份模式/会话隔离及DocumentReadPolicy接入，54bf1f8bd增加/r流读取的签发者重验，4a86b83dc隔离新增测试Key102/103，保留原Personal Key夹具。新增用例结果尚未确认，不标PASS。其余IM/embed/MCP机器策略仍待处理。

远端621ec78a4曾报13项golangci-lint错误；9e4b05a5d及174c1848a完成返回值、参数、上下文顺序、无用代码和gofumpt修正，未改配置。新e7 CI已触发，结果PARTIAL。a3247f2e5原生为437PASS、1FAIL、0SKIP，唯一失败是新仓库测试夹具缺少custom_metadata，2474f8e53修复；原始失败证据保留。54bf1f8bd原生测试进行中，包含后来修正的测试Key冲突旧版本，不能代表e7通过。实际统一应用仍为ec72d4ec4/Schema3072，未把新代码或旧HTTP200误记为部署完成。

## 集成演进记录（历史结果，非当前部署状态）

当前集成开发代码为 `cc81bf848a2f3e9552b6304c0e9749acbd716714`，唯一分支仍为 `integration/knowledge-asset-p0`。2026-12-15 已重新 fetch 并正常合入最新 KnowHub main `ba519e5decbd989f01fe3c92fa2de376472d42ca`（合并 `a5839d4fa`）；上游 main 核对为 `e09481552bd15752d450ca08b167d09a75229f5f`，未整包移植新上游修改。实际测试部署仍是 `301a0aa1b` / Schema 3071；新代码迁移上限为 3072，尚未部署。

已完成的隔离 Linux 统一验证 `3179172d5`：407 PASS 事件、0 FAIL、0 SKIP，原生 AnyDoc 应用构建 PASS，二进制 SHA256 为 `92cd2436dc818cbec3679b4e976240c5daaea257d2de763f3fa1a7d0a6c37a5c`，三个合成容器停止并保留，见 `evidence/application-test-host-3179172d5-attempt-1.json`。这是应用服务专项及构建证据，不是完整部署或业务 E2E 通过。

后续修复 `a1dd9bb88` 要求签发及兑换时，issuer/resource 两个空间都 active 且未软删除，并在 /r 增加空间状态防线；独立复审 `task_fb7500d8a838` / `ctx_f72e86fd2a6f` 已确认此前 finding 1 在源码层关闭，测试 NOT_RUN personally，报告 `evidence/active-tenant-fix-verification-a1dd9bb88.md`。其 Linux 结果为 411 PASS 事件、1 FAIL、0 SKIP，构建 NOT_RUN；唯一失败是旧 `TestResourceGrantServesShortPublicURL` 假租户没有声明 active。`a2d324097` 修正正向夹具并增加空状态/disabled 均不得触碰物理存储的断言，尚待新统一运行。`f9eae4b4b`、`cc81bf848` 仅按既有 120 字符行宽整理本轮新增代码，未修改 lint 配置或基线；新增 Go 行静态扫描无超限，配置化 CI 尚待本次推送。

测试部署工具 `60d566557` 改为从固定源提交的版本化迁移计算期望 Schema；本地只读验证对新源返回 3072、对旧部署源返回 3071，保留精确版本一致性校验，没有扩大为任意 Schema 允许集合。新空间状态修复及 main 集成后仍需重新构建、统一部署并验收。历史空 Hash 的消息/临时资源兼容 finding 2 仍 OPEN，CopyFile 未宣称已修复；R4、历史 HMAC/未登记路径以及先前外部索引/批量任务缺口仍 OPEN。新提交未获得完整 P0 批准，尚未合入 main 或发布生产。

三笔 Codex 提交 `0f8b97a69`、`fd4712a4c`、`e15dba8bd` 已正常合入（合并提交 `1a51c6745`），保留原提交；最终失败回调拒绝缺少 AssetTaskContext 或 installed=false。Linux runner 已增加真实持久嵌入、原有 attempt 和 moved-document 回归选择（`f331b409a`），以及文件服务专项（`0efb17d3e`）。

最新已完成运行 `e64623808`：406 PASS 事件、1 FAIL、0 SKIP，原生应用构建 NOT_RUN，原始记录为 `evidence/application-test-host-e64623808-attempt-1.json`。唯一失败为 MCP 旧用例期待在无 APP_EXTERNAL_URL 时仍生成 provider-native URL，与已登记资源必须使用应用授权链接的规则不符。`3179172d5` 更新此用例：缺少外部地址时保留原引用且不调用原生签名；配置外部地址后验证 /r 授权链接仍对应资源租户 2 的 MinIO 对象；原始路径兼容用例继续断言执行租户及 TenantInfo 都为 2。该新提交的统一 Linux 专项及原生构建已发起，最终结果尚未返回。

资源授权独立复审 `task_8d3e744f57c5` / `ctx_dc2cea5ad896` 被 Antigravity 明确报告个人额度限制中断，没有交付审查结果，记 BLOCKED；原 Dispatch 保留，无订阅、账号、供应商或模型配置修改。已实际复用现有授权 Claude 服务进行替代只读复审，Task `task_6bb8a4d5c622` / Dispatch `ctx_1ea0670b51e5`，回执 ready，固定生产源提交 e64623808，尚无报告。实际路由模型 UNKNOWN，不把启动回执或额度错误算作审查完成。

最新已完成统一运行 `81dbdb281`：354 PASS 事件、26 FAIL 事件、0 SKIP，原生构建 NOT_RUN；原始记录为 `evidence/application-test-host-81dbdb281-attempt-1.json`。已核实四类失败：原件路由夹具使用 Viewer 却期待下载、临时会话 BeforeCreate 替换了夹具固定 ID、匿名传输身份误用于私有文档最终存储读取，以及观察上下文断言不成立。修复为真实 Editor 原件夹具、引用实际 Session.ID、贯穿已核验主体的 ResolveAccessGrantContext（`226d9f1bc`）、以及删除前真实读取范围的最终重验（`118199d20`）；仍保留所有撤权和越权拒绝要求。`e64623808` 另为 SaveFile 在上传前计算并登记 Hash，补充上传内容与损坏输入测试。该统一提交的 Linux 专项/原生构建已发起，结果尚未确认；不得把前轮运行中或失败写为通过。

独立复审 `task_7fe71d17f440` / `ctx_163dd0ea99fc` 已交付，报告为 `evidence/task-version-isolation-followup-81dbdb281.md`：F1–F4 CLOSED，本轮 SQL 栅栏、任务版本和失败回调生产差异有界接受；运行测试 NOT_RUN，外部索引及批量任务缺口仍未关闭。该审查还指出观察范围测试错误，已按真实读取范围修复而未改动生产防护。资源授权后续独立复审实际 Task `task_8d3e744f57c5` / Dispatch `ctx_dc2cea5ad896` 已接收，但 turn_start_unobserved，尚未确认开始审查；CLI 超时通过原 request `12e1756a-3fbb-4d6f-84e9-1496f36b3f89` 查询并重放回执，没有重复派发。文件服务专项本地 PASS：URL 旁路变更 7.476s；`e64623808` 对应上传 Hash、不可读上传、授权失败不降级及普通文件服务用例 5.766s，均为 Go 单元测试，非完整应用验收。统一 Linux 运行已通过资源准入，尚无最终结果。R4 机器权限、历史应用 HMAC 及未登记原始路径等 R5 工作仍未完成。

### 前序实施记录（历史快照，当前状态以上文为准）

前轮 `671eb90ac` Linux 仍为 293 PASS 事件、1 FAIL、0 SKIP，构建 NOT_RUN；失败记录为 `evidence/application-test-host-671eb90ac-attempt-1.json`。恢复包含 restoring/active 两次转换，测试不应手算目标版本；修正提交 `8389b0389` 改用 Restore 实际返回版本，继续保留旧请求和旧任务拒绝断言。统一提交的完整专项及原生构建正在发起，未产生 PASS 结论。Web 消息/临时资源所有者适配 `81dbdb281` 已接入既有 loadSessionForRead，补充成员、会话、有效期、DeletedAt、当前引用和内容 Hash 验证及五组临时资源回归；专项未完成，不能据此开放新部署。R4/R5 等仍未完成。

前序验证：`8fb0c94f6` 的隔离 Linux 专项完成 293 PASS 事件、1 FAIL、0 SKIP，原生构建因专项失败未执行；失败记录完整保留在 `evidence/application-test-host-8fb0c94f6-attempt-1.json`。Windows 专项在链接阶段缺少 `-lrstrtmgr`，测试 NOT_RUN；同期 vet 命令 exit 0，但不能代替 Linux 及运行验收。后续 `671eb90ac` 的二次失败及最终测试修正见上一段，旧失败结果不覆盖最新测试状态。

资源授权分支已通过正常合并 `2799d29a9` 收敛，保留 `a2fa0925c`、`1193ddd6c`、`0c219d784`、`591ab245e`、`56fac2c9b`、`1d4c2da88` 原提交，未部署数据库 3072。后续本地提交 `feccc2a8d` 将原件/附件能力绑定当前 download 权限，校验当前关系且混合关系取更严格操作，补充 Viewer/Editor/降权及旧 read 链接拒绝用例；测试待执行，不称已验收。机器主体下载适配仍待 R4 完成，禁止据此部分部署。

Codex 正式交回任务分发修复的实际独立工作树为 `codex-restored-generation`，并非启动回执指向的原工作树；三笔提交已合入 `1a51c6745`。Worker 的 Windows 校验中止且断言 NOT_RUN，报告为 `evidence/codex-restored-generation-handback.md`。独立只读复审已实际派给 Antigravity，Task `task_7fe71d17f440` / Dispatch `ctx_163dd0ea99fc`，固定提交 `81dbdb281`，仅审 SQL 栅栏与本轮任务版本修复，尚未回报。P0 整体验收仍 PARTIAL。

唯一集成分支为 `integration/knowledge-asset-p0`，由 #632 的 22fe1826b 接续并正常合入 #624，保留原有提交。统一草稿 PR 为 [#633](https://github.com/suoak/WeKnora/pull/633)，没有替代或关闭原有 PR。新增代码仍在开发和验证中，不能据此发布或合入 main。

2026-12-15 并行推进：Claude Code 原 Worker 继续 R2–R7，确认当前 HTTP 429 不阻塞工具执行；R1 本地提交 `591ab245e` 的完整授权编码/精确比较/复用重验已完成 Codex 静态复核，真实权限和匿名兑换验收仍 NOT_RUN。主控另完成后台取消补偿本地提交 `b7284bd19`：持久意图、生命周期版本校验、恢复串行化、断开请求期间保持取消栅栏、后台重试、幂等及原始意图保留；Linux 专项 265 PASS、0 FAIL、0 SKIP，原生应用构建 PASS，见 `evidence/application-test-host-b7284bd19.json`。新增五项取消回归使用 SQLite 业务夹具，不能宣称这些场景已在 PostgreSQL 或真实 Worker 验收。

后续提交 `7a28fe297` 修正队列探针把后端故障当作无任务的问题，并扩展 Linux 专项覆盖 Router/MCP 资源链接用例。四项探针父测试及三个子事件本地 PASS；完整 Linux 尝试 1、2 在创建容器前被既有资源准入保护拒绝（I/O 或内存停顿压力升高），两次测试 NOT_RUN，原始记录分别保留在 `evidence/application-test-host-7a28fe297-attempt-1.json`、`evidence/application-test-host-7a28fe297-attempt-2.json`。尝试 3 校验同 SHA 暂存源码并只读复用，避免重复上传，仍执行原始运行准入和互斥租约；294 PASS、0 FAIL、0 SKIP，原生应用构建 PASS，创建的三个容器已停止并保留，见 `evidence/application-test-host-7a28fe297-attempt-3.json`。未更改阈值或操作 MySQL。

Claude Code 的独立补偿审查已交付（Task `task_346a9ff16bef` / Dispatch `ctx_4eb6830e2be8`），结论 FAIL，报告为 `evidence/lifecycle-cancellation-review-7a28fe297.md`：SQL 连接失效后外部按文档 ID 取消可能影响恢复后的新版本，超时不能硬中止底层 Asynq IO，非原子队列扫描不能证明完全没有任务，失败回退记录还需脱离已取消的请求上下文。不得用 294 项通过覆盖这些源码发现。两个补偿提交仅推送原草稿 #633，未部署或合入 main。

Antigravity 已完成独立只读架构审查（Task `task_174f5c63db3f` / Dispatch `ctx_8144354bf189`，实际模型 UNKNOWN）：短 SQL `verify_task_fence` 补偿机制有条件接受，但现有完整任务版本隔离仍 FAIL，存在恢复后任务漏带版本、批量任务、发布和最终失败回调等缺口。Codex 已在集成工作区实际改写补偿，不再调用 Redis 取消或队列扫描；使用当前事务绑定的 Repository、严格检查已安装防护、旧版本拒绝及有界失败记录，并为来源删除/撤权增加原子持久意图。当前修改未提交，专项测试和 vet 尚在运行，不算 PASS；它不证明队列为空或 Wiki 已修复。

Claude Code 已正式交回资源授权修复：`591ab245e`（R1）、`56fac2c9b`（R3 请求值隔离及持久主体重建）、`1d4c2da88`（R7 构造顺序）。这些本地提交尚未集成、部署；R3 Windows 测试最终因 `cannot find -lrstrtmgr` 构建失败，测试 NOT_RUN、环境 BLOCKED，R7 依赖图测试 NOT_RUN。R2/R4/R5/R6 交由 Codex 继续实现。新 Codex Task `task_fa9376e9ad35` 首次 Dispatch `ctx_27bd936489c1` 在工作树创建阶段超过 180 秒，未开始开发，保留失败记录；不将启动失败算作任务研发进展。

主控补偿修复已形成本地提交 `8fb0c94f6`，仅修改五个业务与测试文件；五项专项测试以及来源版本替换断言覆盖无队列 IO、单数据库连接、旧意图不影响恢复版本、损坏意图拒绝、断开请求和失败元数据保留。测试尚未完成，不能标为 PASS。已启动同提交的隔离 Linux 应用测试及原生构建，尚无结果。上述 Codex Task 重试 Dispatch `ctx_102672d9a586` 复用已正式交回且干净的 `recycle-tabs-polish` 工作树，其四个允许修改的生产文件与原规格基线无差异；已明确不得改动授权/容器文件。启动回执仅证明 live、agent_starting，尚未确认接题或产生开发结果，等待自动回报，不重复启动。

用户于 2026-12-15 再次明确授权清理测试环境历史镜像和备份。本轮删除 8 个未被任何运行/停止容器引用的 KnowHub 历史镜像标签，可用磁盘采样增加 1,856,987,136 字节；未使用 force/prune、未删除容器或历史任务/队列。备份归档计划 3 个候选、0 个符合既有清理规则，均保留；MySQL 保持 active、PID 未变，未触碰数据/配置/备份。具体计划、逐项执行结果和已修正的执行前语法错误记录见 `evidence/cleanup-summary-20261215.json`、`evidence/cleanup-image-plan-20261215.json`、`evidence/cleanup-image-20261215-batch-0.json`、`evidence/cleanup-archive-plan-20261215.json`。

已加入真实数据库权限适配器、删除/恢复业务编排、回收站 API 和页面、原始资源治理绑定、旧删除任务载荷保留及隔离，以及已接受来源替换/源删除的保留编排。Wiki 恢复只有在原页面签名、全部当前来源内容证明和回收记录均验证一致时才解除 hold；来源变化仍保持隔离，定向重算路径尚待完成。实际应用依赖图及 Lite/Redis 路由装配已通过 Linux 测试。

| 当前集成验证 | 结果 | 证据与边界 |
| --- | --- | --- |
| 已部署版本 Linux 应用/权限/仓库/生命周期扩展专项 | PASS | `301a0aa1b` 257 个测试及子测试事件 PASS、0 FAIL、0 SKIPPED，原生 AnyDoc 构建 PASS；包括五个未完成解析恢复隔离场景及父事件。前序 `195509845` 首次网络创建失败且未执行测试的记录仍保留，后续复用经核验的既有内部合成测试网络，未清理历史实例或网络。见 `evidence/application-test-host-301a0aa1b.json` |
| 本轮来源查询优化及回归 | PARTIAL | `a605894d0` Linux 扩展测试 260 PASS、0 FAIL、0 SKIPPED，新增来源权限测试在 SQLite/PostgreSQL 均通过，原生 AnyDoc 应用构建 PASS，三个合成测试容器已停止并保留。本地 types 全量 967 PASS、0 FAIL、23 个 PostgreSQL 事件跳过，跳过项不算通过；`evidence/source-authority-query-regression.json`、`evidence/application-test-host.json`。该提交 CI 曾出现 3 项 FAIL，失败证据保留，不能引用其底层测试作为全 CI 通过。已推送修复 `3c37a227e` 至原 #633：补齐精确发布测试夹具的真实空来源策略表，并修正测试行长；相关 Chunk 回归 PASS、飞书撤权控制用例本地连续 20 次 PASS，CI 中的一次控制器失败尚未稳定复现。新 CI 80 SUCCESS、3 SKIPPED、0 FAILURE，结果 PASS，见 `evidence/ci-3c37a227e.json`；尚未部署 |
| Wiki 完整来源恢复及变化后继续隔离 | PASS | 本地正式 SQLite 迁移，2 个场景；保留原页面正文并核验完整来源签名，不通过恢复文档直接开放旧正文 |
| 资源完整性与生命周期包 | PASS | 新增旧物理 URL 必须绑定明确后端的用例；SQLite 历史时间戳比较保持精确 CAS；后续提交须重跑 Linux |
| 前端类型、生产构建与国际化 | PASS | vue-tsc、Vite 构建、16 项国际化检查 |
| 前端全量本地测试 | PASS | `5512ac3`：2174 PASS、0 FAIL、1 SKIPPED；类型检查及生产构建 PASS。后续菜单调整另执行导航测试和类型检查 |
| #633 CI | PASS | `301a0aa1b` 最新查询 80 SUCCESS、3 SKIPPED，0 FAILURE、0 运行中；前端完整检查、全栈浏览器与 Docker 构建均 SUCCESS。3 个工作流跳过项仍明确保留。`201c99790` 曾因过渡时长回退字面值超过样式基线失败，已只移除回退值，保持既有设计令牌和检查基线；本地 10 项样式检查 PASS。见 `evidence/ci-301a0aa1b.json`；此结论仅覆盖当前提交适用 CI，不代表完整 P0 验收通过 |
| 统一应用部署及运行身份 | PASS | `301a0aa1b`：APP/内置 Worker/Go MCP、Frontend、DocReader 源版本一致，API 与二进制 Hash 核验 PASS。旧组件 restart=no，DB 0 与 DB 15 任务保留，MySQL PID 1518 未变；`evidence/application-deployment-verification.json`。此为运行身份验证，不代表飞书等业务验收通过 |
| 真实 REST 上传/解析及原件 Hash 基线 | PASS | 新建专用测试 KB，Word/PDF/XLSX/Markdown 全部 completed；上传与下载 SHA256 全部一致；`evidence/rest-upload-baseline.json`、`evidence/rest-before-p0.json` |
| 真实 REST Word 删除/恢复 | PASS | 删除后的文档、下载、Chunk 列表及 Chunk ID 均 404；三种检索隔离且有效兄弟文档召回完整；恢复原 ID、目录、标签、元数据、创建时间及 Chunk ID，文件 SHA256 一致；`evidence/rest-delete.json`、`evidence/rest-restore.json` |
| 真实 REST PDF/XLSX/Markdown 批量删除恢复 | PASS | `5512ac3` 三份一批，逐资源下载及 Chunk ID 404，三种检索排除该批并保留正常 Word；恢复原身份、目录、标签、元数据及 Chunk ID，各文件 Hash 与上传一致；`evidence/rest-batch-formats.json` |
| 磁盘原始资源保留 | PASS | `5512ac3` 四份新建测试文件，删除前、回收期间、恢复后资源 ID、绑定、存储后端、大小及 SHA256 完全一致；期间普通下载拒绝。只读操作员探针只读本专项文件；`evidence/physical-resource-retention.json`。独立附件尚未验收，不能以此替代 |
| 真实浏览器普通删除及恢复 | PASS | `5512ac3` 实际点击文档菜单删除、回收站恢复及确认；原 ID、目录、标签、元数据和文件 Hash 一致。`evidence/ui-delete-restore.json`、`evidence/ui-recycle-bin-5512ac3.png`。先前 HTTP UUID 失败证据保留；本次仅单 Word 场景 |
| 真实浏览器批量恢复 | PASS | `fecf42d` 实际勾选 PDF/Markdown 两份记录、点击批量恢复并确认；REST 核验原文档 ID、KB、目录、Chunk ID、文件 Hash 全部一致。`evidence/ui-batch-restore.json`、`evidence/ui-batch-restore-fecf42d.png`；截图仍显示当时尚未移除的企业侧边栏入口，不当作新菜单验收证据 |
| 回收站二级页签真实 UI | PASS | `301a0aa1b` 实际管理员浏览器切换 mine/space/enterprise、搜索自有测试文件、勾选两份文档批量恢复并确认；原 ID/KB/目录/Chunk/Hash 均一致。下划线实测 2px，搜索与操作另排一行，640px 页面 scrollWidth=640，侧边栏无回收入口。`evidence/ui-scope-tabs.json`、`evidence/ui-scope-tabs-301a0aa1b.png`。其他角色及长时间恢复锁定的实际浏览器场景仍 NOT_RUN；Worker 合成预览不能替代这些实测 |
| 真实 Personal Go MCP / Codex | PARTIAL | Go SDK 三种检索和 grep 在删除后排除 Word、保留三份兄弟文档，按 ID 读取拒绝；真实 Codex 检索恢复后的四份文档并读取 Word。`evidence/mcp_browser_trashed_sdk.json`、`evidence/codex-restored.json`；完整权限、并发及新增能力回归尚未完成 |
| 真实角色与撤权 | PASS | `7f439aa` 新建读者、Editor、空间管理员，经真实 API 验证 Editor 删除他人普通团队文档、读者拒绝删除、回收站角色边界、删除人撤权后旧 JWT 拒绝恢复/搜索、当前管理员恢复且不恢复旧授权，原件 Hash 一致；`evidence/rest-role-revocation.json`。私人、跨空间及 Personal Key 撤权尚未纳入这条通过结论 |
| 私人知识及治理权限隔离 | PASS | `301a0aa1b` 部署后重新完成 17 项真实 REST 检查：系统管理员/同空间读者不能读私人正文、附件、Chunk；混合批量删除整体拒绝且公共兄弟文档保持有效；企业回收记录敏感元数据脱敏，当前私人所有者原位置恢复。`evidence/rest-private-isolation.json` |
| MCP 新增与幂等 | PASS | 实际 Go SDK 新增同一请求两次返回同一知识 ID，完成解析后读取及三种检索成功。`evidence/mcp-add-content.json`。本次未捕获 finalizing 删除，不据此宣称并发场景通过 |
| Personal Key 当前权限与撤销 | PASS | `fecf42d` 新建受限 Key，实际 Go SDK 拒绝私人文档、允许授权 Word；撤销后同一已初始化客户端及新客户端均拒绝，独立 HTTP 探针 401。仅撤销本专项新 Key，不修改原验收 Key；`evidence/mcp-key-revocation.json`。初次脚本误判 SDK 对 401 的错误映射，FAIL 证据另保留 |
| 8443 真实 TLS / Go MCP 只读 | PASS | `301a0aa1b` 部署后重新通过实际 SDK 的 5 项检查：发现 10 个只读工具、检索四份文件、读取 Word；写请求 HTTP 400 拒绝。测试专用 CA 仅此客户端信任、校验原有 Host/SNI，未跳过证书校验，Nginx 路由配置字节不变。SDK 在预期写拒绝时 exit=1 已在证据单独标明；`evidence/mcp-8443-readonly.json`、`evidence/test-tls-renewal.json` |
| Word 内嵌图片保留 | PASS | 删除前及恢复后 ZIP 中 image1.png 的 70 字节及 SHA256 相同；`evidence/word-embedded-media.json`。不代表独立附件全部通过 |
| 普通检索召回与耗时对照 | PARTIAL | `fecf42d` 与旧基线同四份文档、同查询参数，各模式预热 1 次及采样 20 次，最低文档召回均 100%。P95：BM25 213→222ms、Vector 5645→9018ms、Hybrid 4456→5629ms；后两项升高，需定位，不能宣称性能通过。旧基线没有 SQL 计数，SQL 前后对比 NOT_RUN；`evidence/retrieval-before-after.json` |
| GitLab / Confluence 真实数据源 | NOT_RUN | 按用户明确要求延至生产阶段验证；不将既有单元测试当成提供方真实验收 |
| 飞书完整同步 | BLOCKED | 企业应用连接及明确 Sheet/Wiki 节点 resolve 成功，实际任务已创建但未执行；修正 Worker 物理身份后发现旧数据库自动服务凭据绑定旧 Redis 状态，隔离队列缺少对应证明，安全控制器拒绝授权。保留任务及历史凭据，未复制证明或清队列。`evidence/feishu-sync-admission.json`；其余 Docx/Bitable/撤权场景 NOT_RUN |

飞书现场核查：HTTP 回调临时授权于 2026-12-12 到期；用户确认暂无其他回调。`fecf42d` 已将本地私人 KB 创建与 OAuth 回调分离，真实私人权限验收 PASS；企业应用数据源连接也真实成功，不依赖新个人 OAuth。个人 OAuth 新授权仍 NOT_RUN，不延长例外或修改生产配置。当前同步 BLOCKED 原因是隔离队列与既存控制器凭据不匹配，不能再归因为回调。不存在清空队列、删凭据或关闭校验的修复授权。

同镜像 Worker 重建后再次执行私人文档完整删除/恢复和 8443 Go SDK，分别 17 项及 5 项 PASS。私人脚本最初复用了已恢复记录，导致“回收站应有 1 条”的检查失败；失败证据保存在 `evidence/rest-private-isolation-resume-failure.json`。现新增显式 `--new-run`，旧运行状态加密归档，新运行重新真实删除恢复；FAIL 返回非零退出码，不隐去失败或以旧结果代替复验。

恢复编排复查发现：finalizing 文档已有 Chunk 时，旧条件可能把未完成的派生数据重新发布。已改为旧快照与当前解析都必须 completed、待处理子任务均为 0 才能复用；五个处理中/失败/未完成子任务场景及安全重试已在上述 257 个 Linux 测试事件中通过，并随 `ce87704d` 部署。隐藏恢复加工路径仍是未完成事项，不能把安全拒绝恢复算作完整恢复功能通过。

当前 MCP 分段抽样：keyword/semantic/hybrid 分别执行 547/696/716 次 SQL，存在重复权限查询的优化需求；混合样本嵌入服务占 5363ms，总计 5732ms。详见 `evidence/mcp-current-query-profile.json`，仅三次单样本，不是 SQL 前后回归通过结论。REST 耗时对照期间 KB 已增加 MCP 合成文档及暂停的来源夹具，不能将耗时变化仅归因于代码版本。

来源分类 SQL 合并优化已提交为 `a605894d0c9c7b5de91c5c359719906478d837b2` 并推送原 #633，尚未部署。来源分类 SQL 从 3 条合并为 1 条；合成公共文档夹具的来源权限检查实际执行 2 次 SQL（父提交静态调用链为 4 次，不含私人 KB 等其他权限查询，尚非真实应用前后性能对照）。同一上下文新增待授权凭据、个人来源缺少当前证明、来源撤权及策略存储缺失均拒绝读取，恢复有效来源后重新判断。现有来源撤权及私人投影隔离回归、`go vet ./internal/types` PASS。隔离 PostgreSQL/Linux 扩展 260 项 PASS，原生应用构建 PASS；独立审查因提供方连接故障 BLOCKED，不能算入已部署 `301a0aa1b` 的验收。见 `evidence/source-authority-query-regression.json`。部署提交 257 项 PASS 的原始凭据另存 `evidence/application-test-host-301a0aa1b.json`，与新运行分开。

UI 任务由 Codex 主控、Antigravity 在独立 Orca 子工作树 `recycle-tabs-polish` 实现，仅修改 `KnowledgeRecycleBin.vue`。Run `run_d4f14ad3dba7`，Task `task_e956df05d8e0`，Dispatch `ctx_d5de5da8add4`，已 succeeded，Worker 提交 `6bce8e6b0`，正常 cherry-pick 为 `201c99790`；Codex 修正样式令牌后为运行提交 `301a0aa1b`，现已部署验收。实际模型外部标识未知，in-session 显示 Gemini 4 Neon (High)，不把该显示名当作独立验证的服务端模型 ID。scope 角色可见性、恢复期间禁用、搜索/分页/幂等与接口保留，无权限、共享样式或后端改动；详见 `evidence/orca-recycle-tabs-dispatch.json`。

Resource Catalog 独立静态审查已完成：Task `task_4fbdf2046c6f` / Claude Code Dispatch `ctx_5ee7b7afeaa5` succeeded；报告见 `evidence/resource-grant-review-301a0aa1b.md`。报告交付 PASS，安全闭环仍 FAIL：令牌缺少发放人/凭证/具体来源文档/权限及内容版本绑定，匿名兑换没有实时复核这些授权，旧无绑定令牌需要拒绝，关联资源的整资源撤销还可能影响其他有效文档。真实攻击及业务回归 NOT_RUN，不能将静态调用链当作线上复现。模型只有 session label deepseek-v4.1-flash，实际路由仍 UNKNOWN。此前两个 Antigravity 尝试与失败记录保留。

Claude Code 实现 Task `task_bca313fe81b1` / Dispatch `ctx_dbf17311a22e` 已交付本地提交 `a2fa0925c`、`1193ddd6c`、`0c219d784`，见 `evidence/resource-grant-implementation-0c219d784.md`。三个授权实现提交尚未集成、推送或部署；测试环境仍为 `301a0aa1b` / Schema 3071。集成分支已推进后台补偿至 `7a28fe297`，对应 CI 待完成；此前 `3c37a227e` 的 80 SUCCESS、3 SKIPPED 仅是历史结果，不代表新提交。Worker 的 Windows 局部测试和调整过测试文件的试验不能替代原生 Linux/PG 与真实验收。

Codex 独立源码复核第 1 轮结果 FAIL：令牌复用未绑定 Key/具体来源/内容及生命周期；消息/临时资源仅核验记录存在，缺少真实会话访问权及撤权；匿名兑换未重建私人权限所需的已记录用户/Principal；机器 Key、IM/embed 范围和文档策略未完整复核；应用 presigned 与原生 URL 回退路径未修改；原始文件与嵌入资源操作未分离；容器提前 Invoke 可能在依赖注册前构造 Loader。均为具体源码发现，尚未作为线上攻击复现，详见 `evidence/resource-grant-review-round1-0c219d784.md`。已交回原实现 Worker 修复：Task `task_67d2aa14e041` / Dispatch `ctx_dded480242f6`，在同一工作树追加修复提交，不丢弃原提交。迁移 3072 尚未应用。

实现不得采用“观察模式允许授权失败”，不得回滚到旧鉴权后恢复无绑定令牌。应用自身 `/api/v1/files/presigned` 可以补服务端授权检查，不能与已下发的存储提供方原生签名 URL 一并宣称不可撤销；不擅自轮换凭证或修改存储策略。修复复审和统一 Linux/PG 验证通过后再推进测试部署与真实验收，不作为 P0 已通过依据。

索引失效后的隐藏恢复加工、后台补偿消费、Wiki 多来源定向重算、部分来源清理编排、历史下载链接的当前权限、统一读取权限完整接入仍待完成。当前工作区还在验证回收站元数据权限、治理恢复与正文权限分离、模型指纹跨 Worker 重启及 SQL 数量度量。不得将这些尚未验证的修改或原有底层测试当作 P0 完整验收通过。

## 可评审交付

| PR | 内容 |
| --- | --- |
| #617 | finalizing 任务取消、重解析预检、风险策略、源码审计与总体设计 |
| #618 | 统一生命周期事务日志与 3068 迁移 |
| #619 | 可保留回收/恢复存储原语、3069 迁移、检索/资源/任务隔离 |
| #620 | 专用合成数据库与受限测试宿主机运行器 |
| #621 | 统一资源权限接口、操作级不透明授权、文档 ACL 接入设计 |
| #622 | 精确资源清单与绑定范围、3070 绑定不可变保护 |
| #623 | 按原绑定存储验证原文件及必要资源字节、Hash 与大小 |
| #624 | 测试机历史环境整理、安全保留及实际集成测试证据 |
| #625 | 别名/Schema 查询生命周期过滤、旧 Wiki 来源格式兼容 |
| #626 | 文档恢复不自动开放尚未核验的 Wiki 旧正文 |
| #627 | Wiki 与响应分支合并保留生命周期版本证据，拒绝删除恢复竞态 |
| #628 | 私人/来源/生命周期共用查询作用域，逐来源复用现有权限 |
| #629 | 历史空来源兼容；异常来源形状不能成为证明 |
| #630 | 3071 数据库保护 Wiki 正文/历史/保留证据，串行化旧历史删除 |
| #632 | 读取与最终响应证据绑定当前空间、KB 和生命周期版本 |

这些 PR 是有依赖的草稿，不代表任一独立启用后已经具备完整 P0。#625 曾发现三处 staticcheck 问题，已在 96603525b 修复，全部 13 项 CI 已通过；#626 与 #627 各 11 项 CI 已通过。其余新增 PR 仍有完整构建检查运行中，见 evidence/ci-snapshot-20261214.json。#630 的软件源 403 失败作业已在保留签名验证的前提下单独重跑。不能将运行中检查写成通过。

最新重新获取基线：suoak/main 为 b8ce9d2f4bd36825b22fafec3bfed649a5e405e1；Tencent/main 为 f8b6bb11412f0ee43e7c04da90e25b4f06a16685。上游本次新增提交为企业微信 Drive 空间选择修复，非本轮资产保护必要修复，未整包移植。已正常合并当前主仓库 main 到集成分支，保留其提交人 UI 精简和运维修复。上游文档 ACL 调研与操作授权架构见 RESOURCE_AUTHORIZATION.md；#2024、#4216、#5807 是 issue，不能当成可直接移植的 PR。

原 #628→#629→#630→#632 的 Wiki 查询/恢复 CI 修复已按正常合并传播，保留原提交及依赖；验证后只移入三份相关文件，未复制整条业务开发分支，见 `evidence/wiki-ci-chain-repair-phase2.json`。集成分支已再次正常合入更新后的 #632；各草稿仍未合入 main，CI 仍须等待实际结果。

## 真实测试证据与限制

测试宿主机在 a1fea5eea789533622befba15f2a46109b1cb061 上通过 89 个测试/子测试事件，失败为 0，覆盖专用 PostgreSQL/SQLite 生命周期与保留事务，包括 3071 触发器、历史正文保留、down/up 及真实 pg_blocking_pids 并发锁等待。测试只使用新建 asset_journal_test 合成数据库及独立 Schema，两个临时测试容器已正常停止。

证据见 evidence/retention-test-host.json、retention-test-cases.json、retention-test-attempts.json。日志 SHA256 为 a3e1589204f812dfdc8fce2dfc23ab330ce17ac1d05d38aad3a47c4b0c09faaa。此运行器只执行 internal/assetlifecycle，不运行应用、前端、真实 MCP 客户端或外部提供方验收。

本地类型、生命周期、统一权限包、资源完整性及适用仓库专项测试、vet 通过。SQLite 新建/旧库升级收敛至 3071 的专项测试通过。Windows 全仓库测试仍有既有文件占用清理及 DuckDB 链接环境限制，不能记为全仓通过；Linux CI 执行适用完整检查，没有关闭安全校验或扩大运行权限。

## 测试环境及 MySQL 隔离

172.30.232.42 已按授权停止并保留 88 个历史 WeKnora 实例，当前保留 8 个运行容器组成一套历史开发测试环境。移除 247 个没有容器引用的历史 KnowHub 镜像标签及 8 个经核验的旧 Docker 镜像包；不执行全局 prune、不删除卷、任务队列、数据库或源文档备份。历史 PostgreSQL 和 Redis 的保留方式、离线导出及校验详见 TEST_CONSOLIDATION.md 和其证据。

宿主机上的 mysql.service 属于其他生产业务：持续 active、PID 1518 未变化，没有修改服务、容器、数据、配置或备份。最新只读观察磁盘可用约 198.7 GB，主应用 28480/health 与前端 28481 均返回 200，运行容器仍为 8 个；见 evidence/host-post-test-health.json。仍使用已建立的固定 SSH/DPAPI 运维连接。

旧应用基线实际为 `7a055a42c9e418280865f2dd10e582e1e2114797`、Schema 3064；已在保留备份、停止旧 Worker 后切换至上述 P0 集成版本和 Schema 3071。只新建本专项验收 KB/文档，不恢复或修改历史业务知识。测试前后原件与检索基线见 `evidence/rest-before-p0.json`；SQL 请求数量尚未测量，不能宣称性能验收完成。不得将其他业务 MySQL 作为测试库。

## 部署与合入前必须完成

1. 实现统一 ResourceAuthorizer 的生产事实适配器：重新计算实际 SID/主体、有效身份/凭证、空间/KB、当前来源权限及策略版本，接入后续文档 ACL 扩展。不得用审核过期快照恢复授权，不得强迫正常文档进入既有企业公开审批流程。
2. 将普通删除和逐资源批量删除接入统一可恢复编排；完成回收站列表、恢复 API/UI、敏感元数据隔离、当前权限及来源核验。整合附件清单、目录/标签、提交人、幂等、模型/索引恢复及持久化任务，恢复过程中保持不可检索。
3. 补全高风险 KB/空间/清空/目录等入口保护和正式资产清理边界；临时清理必须具有持久化来源证明。核心/高风险审批完成前关闭未受恢复保护的破坏性入口，普通删除不增加审批。
4. 补全 Raw SQL 检索与最终输出、全部 Go MCP/8443、RAG/Agent/图谱、缓存和统计；完成 Wiki 定向重算、受控 hold 解决及逐版本来源证明，不能直接通过恢复原文档开放旧正文。
5. 补全各提供方稳定来源身份、同步抑制、临时故障与明确撤权区分、来源授权缓存失效、历史下载链接、跨资源共享权限及外部索引发布版本。不得删除源系统原文档或清空旧队列来绕过并发。
6. 在一个隔离且统一版本的应用/前端/DocReader/Worker/MCP 测试目标部署完整实现，保留旧任务并隔离旧 Worker；执行全部格式、附件 Hash、权限、恢复、提供方、真实 MCP、8443、重启并发、迁移和安全回滚端到端测试，记录截图和 CI。
7. 完成源码评审与适用 CI、完整安全闭环及端到端验收后才合入 main。生产发布单独依据验收结果和上线授权执行；旧 Worker 与旧异步删除任务必须在发布前核查，数据库触发器不能代替存储层保护。
