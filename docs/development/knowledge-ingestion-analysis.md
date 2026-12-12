# 文档入库身份分析（2026-12-13）

开发前执行 `git fetch origin main`、`git fetch upstream main`：

- 企业 main / 本分支基线：`fab8e1129559ab2c9a9f95a03943b42b0ce69a2f`。
- 上游 main：`ff44a4e2e8ac912443ee30cb196edb16863e30a3`。
- 生产：已知 SSH 入口 `10.51.195.100:9052` 连接超时；旧部署清单不能证明当前运行 SHA，暂未核实。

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

生产 SHA 和历史统计不能用测试数据替代；若访问仍不可达，交付可执行的只读统计与未验证项。
