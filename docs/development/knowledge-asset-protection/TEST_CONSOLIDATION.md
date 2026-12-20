# 测试环境整理及生产 MySQL 隔离

用户于 2026-12-14 授权清理历史 WeKnora 镜像和备份，只保留一套测试开发环境，并明确同机 MySQL 属于其他生产业务。
本次仅连接 172.30.232.42 的既有固定 SSH 主机。检测到 MySQL 由 `mysql.service` 管理，PID 为 1518。
整个操作逐批核查其 active 状态和 PID；未停止、重启或配置该服务，未查询或修改其业务数据库、文件及备份。

原有 96 个运行容器已整理为一套 8 组件的主测试环境：应用、前端、PostgreSQL、Redis、DocReader、两个既有入口及 8443 入口。
共停止 31 个历史应用/DocReader/前端、21 个历史 PostgreSQL 和 36 个历史 Redis，历史 Worker 重启策略改为 no。
没有删除容器、数据卷、知识文件、历史任务或恢复历史业务数据。旧容器保留离线供审计；后台不会继续消费旧队列。

20 个历史 PostgreSQL 在停止前执行只读逻辑导出；另 1 个已核实 PGDATA 位于原持久化挂载，正常退出并保留原卷。
36 个 Redis 均执行保存后正常停机，保留完整 RDB，校验文件新鲜度、文件头、大小及 SHA-256。
服务器停止会终止同容器内的 redis-cli，Docker exec 可返回 137；仅在 Redis 服务退出码为 0、无 OOM、docker wait 为 0、
且新鲜 RDB 已验证时接受此结果，未把任意失败按成功处理。需认证的 Redis 使用既有测试配置，秘密仅经 stdin 传入容器内环境，
没有修改密码、降低认证或输出凭据。导出及快照位于本任务私有目录，仅供恢复性审计，未写入仓库。

删除 247 个已核实无任何运行或停止容器引用的 KnowHub 镜像标签，未使用 force、system prune、volume prune 或 builder prune。
删除 8 份七天以前、属于本用户测试目录且通过 Docker tar 文件头检查的旧镜像归档，文件合计 13,749,888,505 字节；
保留各组件最新归档。逐个复核路径、inode、设备、大小、mtime、挂载及打开文件状态，仅 unlink 普通文件，不递归删除目录。
数据库、Redis、文档备份和 MySQL 路径均不在归档删除规则中。

观察到数据盘可用空间从约 58.6GB 增至 201.8GB，整理后的 I/O full avg10 为 0.09%。应用 /health 与前端返回 200。
这些是观察值，不能把同期其他写入计为精确回收量。

源码 cbdf54e57cc538ce28e590bb3b457a7f24429ab8 的 PostgreSQL/SQLite 生命周期集成和 race 测试随后在独立内部网络、
带 CPU/内存限制的临时测试容器中通过，71 个测试/子测试通过、无失败；测试完成后只停止本次创建的容器。
这是底层事务、保留与恢复验证，仍不是统一应用、UI、源系统及 Go MCP 的端到端验收。
保留的主测试栈仍为历史版本；完成权限适配器、生命周期 API/UI、全链路隔离后再统一部署并验收，不据此合入 main。

[整理汇总](evidence/test-consolidation-summary.json)、[测试主机回执](evidence/retention-test-host.json)、
[用例列表](evidence/retention-test-cases.json) 和 [完整尝试历史](evidence/retention-test-attempts.json) 可供复核。
详细容器元数据、逐批记录与原始日志保存在忽略提交的 evidence/local 中。
