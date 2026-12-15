# Authorized P0 UI Write/Browser Acceptance Report — aec7b9c7c

- **Worker task**: `task_08eb0a93f496` / Dispatch `ctx_afed32305106`
- **Target**: `http://172.30.232.42` — expected source `aec7b9c7c0db612d731828ee920be731799361d1`, Schema 3072
- **Placement**: local Orca embedded browser, profile `default`
- **Model**: `deepseek-v4.1-flash` (session-reported label); independently verifiable service model: **UNKNOWN**
- **Result**: **PASS** (bounded: one synthetic Markdown document, delete → recycle → restore via real browser UI only; NOT full P0 approval)

## Live source verification (before any write)

- UI `/platform/settings?section=system` (`08-system-version-info.png`):
  - 应用版本: `asset-p0-test Standard (aec7b9c7c0db612d731828ee920be731799361d1)` — exact match
  - UI 版本: `0.8.2 (aec7b9c7c)` — short SHA match (badge `与应用版本不一致` is the pre-existing tag-vs-package label)
  - 数据库版本: `3072`; keyword postgres; vector postgres; graph Not Enabled; 服务启动时间 `2026/12/15 22:51:55`
- Live asset bytes vs local `frontend/dist` at `HEAD=aec7b9c7c...`: `index.html`, `main-D2PCq9Wy.js`, `main-DUPmlrQ8.css`, `KnowledgeRecycleBin-DMa4f9Y1.js`, `KnowledgeRecycleBin-gfVHR7rH.css`, `index-B5e3flJn.js` all SHA-256 equal.

## Browser isolation

- User tab `086fb848-bb01-455a-a037-2d0718d62de8` (`/platform/knowledge-assets?scope=mine`, generation 17) preserved untouched.
- All work in sibling tab `ba2c457a-97e2-403a-96cd-19a7fbb15aa0`, closed after verification (`tab close` result `closed: true`); only user tab remains.

## Fixture (owned, synthetic, outside repo)

- Created via existing UI: KB **Asset P0 UI aec7b9c7c 08eb0a93** (`c86d2c5a-c894-4a21-9ab1-f07a2b19cceb`), default inherits, no permission/public changes.
- Folder via UI: `ui-accept-08eb0a93`.
- Uploaded via UI file picker (`ORCA upload` on the page's upload input) synthetic file `asset-p0-ui-accept-08eb0a93.md` (345 bytes, SHA-256 `88b67a4e836b23b726a24b8596e780c179ef86c7cb7b482635334bd5375cd624`), containing only the unique marker `asset-p0-ui-aec7b9c7c-08eb0a93-unique-marker-7f3c2a91`.
- Document ID assigned: `f5f6395a-7a8d-4451-9736-c5b382f9e23d`.
- Waited until UI showed `已完成` / `可检索 1` (`00-parsed-list-before.png`).

## Observed flow and requests (no tokens/headers/bodies recorded)

| Step | UI control | Request observed | Status |
| --- | --- | --- | --- |
| Create KB | 新建知识库 → fill → 创建知识库 | `POST /api/v1/knowledge-bases` | 201 |
| Create folder | 新建文件夹 → 创建 | `POST /api/v1/knowledge-bases/{kb}/knowledge/folders` | 201 |
| Upload file | 添加文档 → file input → 确认上传并解析 | `POST /api/v1/knowledge-bases/{kb}/knowledge/file` | 200 |
| Delete | row 操作 → 移入回收站 → confirm 移入回收站 | `DELETE /api/v1/knowledge/f5f6395a-7a8d-4451-9736-c5b382f9e23d` | 200 |
| Recycle list | open `/platform/knowledge-assets?scope=space` | `GET /api/v1/knowledge-assets/recycle-bin?scope=space&search=&page=1&page_size=20` | 200 |
| Restore | row 恢复 → dialog 恢复 | `POST /api/v1/knowledge-assets/restore` | 200 |
| Recycle refresh | automatic | `GET /api/v1/knowledge-assets/recycle-bin?...` | 200 |
| Re-open document | folder `ui-accept-08eb0a93` → click title | `GET /api/v1/knowledge/f5f6395a-7a8d-4451-9736-c5b382f9e23d` | 200 |

- Delete confirmation text: `将"asset-p0-ui-accept-08eb0a93"移入回收站？原始文件会继续保留。`
- Recycle record shown: `asset-p0-ui-accept-08eb0a93.md`, 删除时间 `2026/12/15 22:58:48`, 删除原因 `未填写`, 状态 `已移入回收站`, plus pre-existing `asset-p0-original.docx` untouched.
- Restore confirmation: `将 1 份文档恢复到原知识库和原目录？`
- After restore: recycle `scope=space` dropped to 1 row (only `asset-p0-original.docx`; fixture absent), toast `文档已恢复`; in KB folder `ui-accept-08eb0a93` the fixture reappeared as `已上传 · 345 B · 已完成`; detail drawer opened with the **same document ID** `f5f6395a-7a8d-4451-9736-c5b382f9e23d` (GET) and shows original Markdown content including the unique marker; original folder retained.
- Recycle `scope=mine` and `scope=enterprise` checked: fixture not present.

## Layout / sidebar checks

- DOM measurement on `/platform/knowledge-assets?scope=space`: `.recycle-scope-tabs` at `y=106.4, h=40`; active bar `.t-tabs__bar` height `2px`, color `rgb(7, 192, 95)`; search box top `y=171.4` (separate row); sidebar nav text = `首页 空间知识库 智能体 智能推理 维基问答 数据分析师 MCP 接入 空间成员 问题反馈 使用帮助文档 管理中心` and `sidebarHasRecycleEntry: false`.
- Console: only info/log entries, no errors. Network capture (500 entries): 200/201/304 plus a single 401 from my own `eval` fetch probe without auth headers (not a UI request; excluded as UI evidence).

## Screenshots (all outside repo)

Directory: `C:\Users\admin\AppData\Local\Temp\asset-p0-ui-aec7b9c7c-08eb0a93\`

1. `00-parsed-list-before.png` — parsed document list, `已完成` / `可检索 1`, before delete.
2. `01-delete-confirmation.png` — delete confirmation dialog.
3. `02-kb-list-after-delete.png` — KB after delete (document gone from list).
4. `03-recycle-bin-record.png` — recycle bin record with fixture row.
5. `04-restore-confirmation.png` — restore confirmation dialog.
6. `05-restore-success.png` — after restore, fixture gone from recycle bin.
7. `06-restored-document-detail.png` — restored document detail with original title/content/marker.
8. `07-recycle-tabs-space-after-restore.png` — clean underlined tabs and sidebar without recycle entry.
9. `08-system-version-info.png` — live version info (exact SHA + Schema 3072).
10. `asset-p0-ui-accept-08eb0a93.md` — synthetic source fixture.
11. `network-requests-filtered.json` — filtered request metadata (method/status/url only).

## Boundaries

- No permanent delete, no reason entered (optional), no settings/OAuth/MySQL/env/queue changes, no changes to Coordinator fixtures (`asset-p0-original.docx` etc. untouched), no source edits/installs in repo, no nested workers.
- Code/config/CI note provided by Coordinator remains: native 897/0/0 PASS, lint 2 format fixture issues remain, not full P0 approval.
