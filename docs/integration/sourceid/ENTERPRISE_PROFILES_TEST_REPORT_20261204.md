# 企业用户档案测试报告

PR：[#454](https://github.com/suoak/WeKnora/pull/454)。姓名映射最终代码提交 `61983348f`。全部 fixture 为合成数据，不代表真实员工资料。

## 已执行与证据

- 本地 types、database、repository 专项通过：字段白名单、XM/RJXM 独立保存、组织原值、缺失/null/空值保留历史、重复同步、失败记录与下次成功补偿、SQLite up/down、身份绑定和邮箱保持。
- 前端类型检查通过；姓名映射更新后再次运行，最终状态以 CI 为准。
- 修复后专项 Linux race CI 已通过：[05c39eef7](https://github.com/suoak/WeKnora/actions/runs/47246053716)。包含 PostgreSQL 16 路并发创建唯一性、单次字段变更审计、查询、up/down，以及服务层正常登录和档案存储故障不阻断合法登录。
- 最新姓名映射提交重新验证：[61983348f 专项 CI](https://github.com/suoak/WeKnora/actions/runs/47246471405)。报告写入时尚在执行，不能将前次通过冒充最新提交通过；链接中的最终结果为准。
- 通过 orca-cli 浏览器操作实际 EnterpriseUsers Vue 组件：独立真实姓名 XM-A、公司姓名 RJXM-B、工号 TEST-001、组织原值 raw-unit-A / 001-A 正确显示；按 TEST-001 查询命中；NO-MATCH 查询显示空表及总数 0。截图见 [browser-enterprise-users-synthetic.png](evidence/enterprise-profiles-20261204/browser-enterprise-users-synthetic.png)。浏览器 transport 为专用本地 fixture，不是生产鉴权或真实 OA 验收。

## 必测项对应情况

|要求|证据及边界|
|---|---|
|首次登录创建|服务生命周期测试 + 仓储首次同步；真实 OA 尚未执行|
|再次登录更新|仓储更新、幂等测试；真实 OA 尚未执行|
|XM/RJXM 独立|字段白名单及更新测试；XM 同步 real_name，RJXM 不回退覆盖|
|SZDW/SZDWCODE 原值|仓储与白名单测试|
|缺失组织保留|null/空字符串/未返回测试|
|并发唯一|PostgreSQL 16 路并发专项 CI|
|故障不破坏登录|服务测试移除档案表，合法登录成功且产生失败记录；不能绕过原有身份检查|
|绑定、邮箱保持|仓储断言原 user_id、email、employee_no；既有 OA 身份回归 CI|
|成员、权限、MCP Key 保持|同步写表范围仅新增三表；原有 MCP/权限回归 CI 另行检查，不冒充已做部署前后数据对账|
|迁移及回滚|SQLite 真实 SQL 往返；PostgreSQL 真实 SQL 往返与项目迁移版本检查|
|真实浏览器|实际 Vue 组件 + 合成 transport 验证；完整测试站鉴权、真实 OA 及上线验收未完成|

## 失败及修复记录

最初 Windows 工具链遇 GOSUMDB=off、MinGW 栈保护库链接问题，补充会话级 -lssp 后核心包可测；服务编译触及内存上限，后续转由 Linux CI 完成。没有修改系统工具链。首次 CI 暴露租户外键 fixture、旧迁移版本断言及格式问题，已修复，保留失败运行历史，不覆盖为成功。新增迁移统一使用 003058，未修改任何既有迁移 SQL。

## 测试环境及外部阻塞

2026-12-04 只读请求现有唯一测试入口 `http://172.30.232.42/api/v1/auth/oidc/config` 返回 `success=true, enabled=false, provider_display_name=OIDC`。尚无已登记测试 OA 回调及授权客户端配置，未开启 OA、未借用生产 Secret 或改变 SID 登记地址。需提供测试客户端配置的安全获取位置与已授权回调后完成真实 OA 验收。

SID 组织接口及只读授权范围尚未取得；无法验证组织详情、父组织、路径、树、调动和批量补齐。XM/RJXM 由用户于 2026-12-04 明确确认业务定义，未冒称已取得官方字典。

未合入 main，未部署本变更，未写生产数据库。上线前必须完成 CI、测试环境真实 OA、既有成员/权限/MCP Key 对账及组织接口确认；部署和回滚步骤见实现说明。
