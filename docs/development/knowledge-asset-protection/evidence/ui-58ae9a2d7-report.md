# KnowHub Recycle Bin Bounded Real Browser Acceptance Report

- **Timestamp (local)**: 2026-12-15 20:38–20:46 +08:00
- **Target Runtime**: `http://172.30.232.42`
- **Expected Source / Schema**: `58ae9a2d7495a864e8942c13aa7da716c7564b3d` / `Schema3072`
- **Placement**: This machine (local), Orca embedded browser (`profileId: default`)
- **Browser Isolation**: Existing logged-in page `086fb848-bb01-455a-a037-2d0718d62de8` (`http://172.30.232.42/platform/knowledge-assets?scope=mine`, `generation: 17`) was preserved untouched; all checks executed in temporary sibling tab `ba2d40b8-053b-4c2c-bac8-9ba3ffc0bebc`, which was closed after verification.
- **Worker Model**: Gemini 4 Neon (High) (from Antigravity session model setting; not independently verifiable via OS/CLI env — treat as `UNKNOWN` if strict external verification is required).
- **Overall Scope Boundary**: Bounded read-only browser UI/layout/version acceptance only. **No blanket P0 approval** is issued; destructive/write flows (delete, restore, fixture mutation, settings mutation) are owned by Coordinator and were not executed (`NOT_RUN`).

---

## 1. Evidence of Actual Deployed Source & Schema

| Evidence Source | Observed Value | Match |
| --- | --- | --- |
| Live UI `版本信息` (`/platform/settings?section=system`) — `应用版本` | `asset-p0-test Standard (58ae9a2d7495a864e8942c13aa7da716c7564b3d)` | Exact 40-char SHA match |
| Live UI `版本信息` — `UI 版本` | `0.8.2 (58ae9a2d7)` (displays non-blocking badge `与应用版本不一致` because app version tag is `asset-p0-test` vs UI package `0.8.2`; short commit SHA matches `58ae9a2d7`) | Short SHA match |
| Live UI `版本信息` — `数据库版本` | `3072` | Exact `Schema3072` match |
| Live UI `版本信息` — `服务启动时间` / 引擎 | `2026/12/15 20:36:44`, keyword=`postgres`, vector=`postgres`, graph=`Not Enabled` | Verified live |
| Live vs local (`HEAD=58ae9a2d7495a864e8942c13aa7da716c7564b3d`) `assets/main-C5kP7WOK.js` | SHA-256 `0A8E335C9C776AFCF72C88CE339C5607196EAAB2227C8E4D44222E23B7284900` | Byte-for-byte match (`True`) |
| Live vs local `assets/main-DUPmlrQ8.css` | SHA-256 `FAB63AD8C93221DC4A6CD46BD6BB6E1F2C5B27A1804C671AB8D0B5C79C688278` | Byte-for-byte match (`True`) |
| Live vs local `assets/KnowledgeRecycleBin-BbW6UCIT.js` | SHA-256 `2D6D2B82D62844A7A6AE02771B3D10C757D9340E70695C901BFB91769FAFAD13` | Byte-for-byte match (`True`) |
| Live vs local `assets/KnowledgeRecycleBin-gfVHR7rH.css` | SHA-256 `E5A16D61243C62DDF20168A44D8DC17C344C004CD6F859933DFBFA447E46A23D` | Byte-for-byte match (`True`) |

---

## 2. Verification Matrix

| Check Item | Status | Evidence & Notes |
| --- | --- | --- |
| Deployed source `58ae9a2d7495a864e8942c13aa7da716c7564b3d` & `Schema3072` | **PASS** | Verified in live UI `/platform/settings?section=system` (`01-system-version-info.png`) and byte-for-byte SHA-256 match of 4 frontend bundles against local commit `58ae9a2d7495a864e8942c13aa7da716c7564b3d`. |
| Recycle bin is NOT a permanent sidebar entry | **PASS** | Inspected `nav[aria-label="主导航"]` on both `/platform/knowledge-bases` and `/platform/knowledge-assets`: entries are `首页`, `空间知识库`, `智能体` (`智能推理`, `维基问答`, `数据分析师`), `MCP 接入`, `空间成员`, `问题反馈`, `使用帮助文档`, `管理中心`; `sidebarHasRecycleBin = false`. |
| Entrance in KB more menu (`...`) | **PASS** | On `/platform/knowledge-bases`, header more button (`t-icon-more`) opens dropdown with `知识回收站` and `企业知识资产` (`02-kb-list-and-more-menu.png`). Clicking `知识回收站` navigates directly to `/platform/knowledge-assets`. |
| Quiet underlined scope tabs on separate row from search/restore | **PASS** | `.recycle-scope-tabs` renders transparent underlined tabs with `1px` hairline rule (`rgb(231, 231, 231)`) and `2px` active green bar (`.t-tabs__bar`, `rgb(7, 192, 95)`). Desktop (`1162x935`): tabs `y=106..146`, search `y=166..198`, batch restore `y=166..198` (20px separation). Width 640 (`640x900`): tabs `y=130..170`, search `y=190..222`, batch restore `y=234..266`. |
| Current UI with `mine` / `space` / `enterprise` scopes | **PASS** | Navigated all 3 scopes: `我删除的` (`?scope=mine`, heading `知识回收站`, 0 rows, `03-recycle-bin-desktop-mine.png`), `空间回收站` (`?scope=space`, heading `知识回收站`, 1 row `asset-p0-original.docx`, `04-recycle-bin-desktop-space.png`), `企业回收站` (`?scope=enterprise`, heading `企业知识资产`, 1 row `asset-p0-original.docx`, `05-recycle-bin-desktop-enterprise.png`). All GET requests returned HTTP 200. |
| Restore buttons disabled absent selection | **PASS** | Toolbar batch button `恢复所选（0）` verified `disabled=true` (`t-is-disabled`) across all 3 scopes and both desktop (`1162x935`) and responsive (`640x900`) viewports when zero rows are selected. Header select-all checkbox is disabled on empty lists and unchecked on populated lists. Per-row `恢复` action buttons exist on restorable rows and were NOT invoked. |
| Search filtering (read-only) | **PASS** | In `enterprise` scope, search `asset-p0` returned `共 1 条数据` (`asset-p0-original.docx`); search `zz-no-match-probe-999` returned `共 0 条数据` / `暂无当前有权查看的回收记录` (`06-recycle-bin-search-nomatch.png`); clearing search restored `共 1 条数据`. All API calls returned HTTP 200. |
| Pagination controls (read-only) | **PARTIAL** | Page-size dropdown (`20 条/页`, `50 条/页`, `100 条/页`) verified interactive: switching `20 -> 50 -> 20` issued `GET /api/v1/knowledge-assets/recycle-bin?...&page=1&page_size=50` and `page_size=20` (both HTTP 200). Multi-page (`page >= 2`) switching could not be exercised because the live fixture currently has only 1 record (`共 1 条数据`, single page). |
| Responsive width 640 and desktop layout | **PASS** | Desktop (`1162x935`, `1280x900`) and responsive `640x900` (`07-recycle-bin-responsive-640.png`) both reported `docOverflowX = 0` (`scrollWidth === innerWidth`). At `640px`, sidebar collapses off-canvas (`x=-249`), main fills `640px`, tabs/search/restore stack cleanly, and table renders within `608px` with zero horizontal clipping. |
| No unhandled console errors | **PASS** | `orca console` across the full captured session reported `0` entries (`entries: []`). `orca network` recorded `200` requests with `0` `4xx`/`5xx`/failed responses. |
| Write/destructive flows (delete, restore execution, settings mutation, multi-page >20 items) | **NOT_RUN** | Out of bounds for this read-only browser worker; no business data modified, no restore/delete invoked, no settings changed, no storage/cookies/secrets inspected. |

---

## 3. Exact Screenshot Paths (Saved Outside Repo)

1. `C:\Users\admin\AppData\Local\Temp\knowhub-rb-accept\01-system-version-info.png` — Live UI `版本信息` showing `58ae9a2d7495a864e8942c13aa7da716c7564b3d` and DB schema `3072`.
2. `C:\Users\admin\AppData\Local\Temp\knowhub-rb-accept\02-kb-list-and-more-menu.png` — `/platform/knowledge-bases` showing sidebar without permanent recycle bin entry and opened KB more (`...`) dropdown containing `知识回收站` and `企业知识资产`.
3. `C:\Users\admin\AppData\Local\Temp\knowhub-rb-accept\03-recycle-bin-desktop-mine.png` — Desktop (`1162x935`) `scope=mine` (`我删除的`), quiet underlined tabs on separate row, empty table, disabled `恢复所选（0）`.
4. `C:\Users\admin\AppData\Local\Temp\knowhub-rb-accept\04-recycle-bin-desktop-space.png` — Desktop (`1162x935`) `scope=space` (`空间回收站`), 1 record (`asset-p0-original.docx`), disabled `恢复所选（0）`.
5. `C:\Users\admin\AppData\Local\Temp\knowhub-rb-accept\05-recycle-bin-desktop-enterprise.png` — Desktop (`1162x935`) `scope=enterprise` (`企业回收站`), heading `企业知识资产`, 1 record (`asset-p0-original.docx`), disabled `恢复所选（0）`.
6. `C:\Users\admin\AppData\Local\Temp\knowhub-rb-accept\06-recycle-bin-search-nomatch.png` — Desktop search no-match state (`zz-no-match-probe-999` -> `共 0 条数据`).
7. `C:\Users\admin\AppData\Local\Temp\knowhub-rb-accept\07-recycle-bin-responsive-640.png` — Responsive width `640x900` `scope=space` layout with zero horizontal overflow.

---

## 4. Non-Blocking Observations

- In `/platform/settings?section=system`, `UI 版本` displays a yellow tag `与应用版本不一致` because the backend build version string is `asset-p0-test` while `weknora-ui` package version is `0.8.2`; both report commit `58ae9a2d7` / `58ae9a2d7495a864e8942c13aa7da716c7564b3d`.
- This worker made zero repository edits; all screenshots and reports were saved outside the repository under `C:\Users\admin\AppData\Local\Temp\knowhub-rb-accept`, and original browser tab `086fb848-bb01-455a-a037-2d0718d62de8` was preserved intact.
