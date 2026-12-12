# 文档入库身份分析（2026-12-13）

开发前执行 `git fetch origin main`、`git fetch upstream main`：

- 企业 main / 本分支基线：`fab8e1129559ab2c9a9f95a03943b42b0ce69a2f`。
- 上游 main：`ff44a4e2e8ac912443ee30cb196edb16863e30a3`。
- 初次误用了本地无关 SSH 配置 `10.51.195.100:9052`，连接超时；用户随后确认生产服务器为 `10.51.134.114`，凭据位于本机 DPAPI。
- 2026-12-13 补充只读核实：生产 APP 与 Frontend 镜像 revision 均为 `0b4251f77e2efd3bcd9f0d693f4a982608871b8a`，数据库 3064、dirty=false。此为运行镜像标签和不可变镜像 ID 的核实，不代替发布时的字节/构建溯源校验。
- 同时重新 fetch：企业最新 main 已到 `0b4251f77e2efd3bcd9f0d693f4a982608871b8a`，上游 main 仍为 `ff44a4e2e8ac912443ee30cb196edb16863e30a3`。新增上游企业侧变更限于 Wiki 页恢复与时间戳处理，没有改变本任务重点检查的身份/数据源文件；已合并最新企业 main。

逐项检查了任务要求的 12 个文件及 ordinary sink。企业分支已有 response-only KnowledgeSubmitter、metadata 提交人防伪、历史人员只读投影；上游没有这些提交人文件。两侧均已有 TaskInitiator、AuditLog、调度 payload 的 schedule，以及手动 payload 的 manual；复用这些能力，不另建身份系统。企业同步链路另有签名接入、发布凭据、ordinary sink 与执行 fencing，必须保留。

发现：

1. 提交人 SQL 将无法找到人的数据源文档返回 system_sync；前端把它显示在提交人位置，混淆了方式与人。
2. datasource.type 与 channel 必须相等的旧条件会漏掉 Drive 等来源。
3. URL 入库后整体替换 metadata，可能丢失 BeforeCreate 保存的 submitter。
4. ingestItem 在保留 datasource_id 后复制 item.Metadata，允许覆盖保留键；ordinary sink 已最后写入这些键。
5. 数据源没有持久化负责人，SyncLog 没有 trigger / initiator / API key；TaskInitiator 只随队列 payload 保存。
6. FeishuPersonalImport.user_id 是 OAuth 授权归属证据，不是定时同步的人工触发人。
7. 人员解析应带租户归属验证；歧义审计不能任选一个人。

方案：新增独立服务端入库记录字段（不改原 metadata / 正文 / 发布证明），持久化源与批次快照；response-only ingestion 展示方式、触发人、负责人、批次和任务。历史数据只读解析，未知保持未知，不回填。通用更新不改入库记录。前端共用一个紧凑溯源组件。

生产只读统计已通过现有 DPAPI 连接和固定主机公钥校验完成。带租户聚合数据的原始证据保留在仓库外的私有任务目录，不把测试数据当作生产覆盖率，也不将租户业务统计上传到 PR。
