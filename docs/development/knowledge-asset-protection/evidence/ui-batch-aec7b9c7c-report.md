# P0 bounded browser acceptance (batch UI) — two synthetic Markdown docs: batch move to recycle bin + batch restore

- Task: `task_964904f98988` / dispatch `ctx_b0942eab0948` / worker `orca_session_id:88401b7a-ce49-4636-8ac9-f1dcd2cbe272`
- Target: `http://172.30.232.42`
- **Result: PASS (bounded)** — two NEW synthetic Markdown documents uploaded/parsed via real UI, batch moved to recycle bin via toolbar `移入回收站` + confirmation, verified in recycle bin, batch restored via `恢复所选（2）` + confirmation, both original IDs/folder/title/content verified; bounded two-doc batch UI scope only, NOT full P0 approval.
- Model label environment says `deepseek-v4.1-flash`; actual model served **UNKNOWN** (not independently verified).
- Main/prod NOT merged, NOT redeployed; this run was on deployed `aec7b9c7c0db612d731828ee920be731799361d1`, Schema `3072`.

## 1. Live source verification (before writes)
- UI system settings: `asset-p0-test Standard (aec7b9c7c0db612d731828ee920be731799361d1)`, UI `0.8.2 (aec7b9c7c)`, DB `3072`, service start `2026/12/15 22:51:55`, keyword/vector postgres, graph Not Enabled.
- Live asset SHA-256 vs recorded aec7b9c7c hashes — all equal (re-checked after flow too):
  - `index.html` `62b60d33d7e86fdb9383d768e836384ff30389380740d7a28e2ff54f1b8ec286`
  - `main-D2PCq9Wy.js` `41006bd2ad110e3f84609698f085d1afe86d134c26337ed566e0bf8c0d93eb4f`
  - `main-DUPmlrQ8.css` `fab63ad8c93221dc4a6cd46bd6bb6e1f2c5b27a1804c671ab8d0b5c79c688278`
  - `KnowledgeRecycleBin-DMa4f9Y1.js` `a50c762347d978560a76b59bd3099a9711970c8e629002313a1d1031ce1e3ffb`
  - `KnowledgeRecycleBin-gfVHR7rH.css` `e5a16d61243c62ddf20168a44d8dc17c344c004cd6f859933dfbfa447e46a23d`
  - `index-B5e3flJn.js` `dbda03f96fbb73e381232e6f4e5772342b874752b53136ea04b73a5602a53810`
- No source change during flow.

## 2. Scope / isolation
- Own test KB: `c86d2c5a-c894-4a21-9ab1-f07a2b19cceb` ("Asset P0 UI aec7b9c7c 08eb0a93"), folder `ui-accept-08eb0a93`.
- User tab `086fb848-bb01-455a-a037-2d0718d62de8` (`/platform/knowledge-assets?scope=mine`, generation 17) preserved untouched; verification after flow shows it still open (generation 17, active).
- Worker sibling tab `95689485-c605-4ef6-a7a9-695e8f1a9c0e` created for this run and closed at end (only this tab closed).
- Existing prior own fixture `asset-p0-ui-accept-08eb0a93.md` (`f5f6395a-7a8d-4451-9736-c5b382f9e23d`, 345 B) preserved and never selected — still present in own folder after flow.
- Coordinator fixtures (e.g. `asset-p0-original.docx` previously in recycle bin) not selected/touched. Note: at recycle step for this worker's `scope=space`, the recycle bin showed only the two new synthetic records (the earlier coordinator fixture was not visible in this view at that time); no other record was selected or acted on.
- No code/config changes; no nested agents; no DPAPI/encrypted state access; no tokens/headers/sensitive bodies recorded.

## 3. New synthetic fixtures (created outside repo, uploaded only via real UI)
- `asset-p0-ui-batch-964904f98988-alpha.md` — 341 B, sha256 `2fba0428e15abc48707bb71ee2193ab8c8f24dd404ee2d5c4d91ab779012c1d7`; marker `asset-p0-ui-batch-964904f98988-alpha-unique-1a2b3c4d`
- `asset-p0-ui-batch-964904f98988-beta.md` — 338 B, sha256 `b427249cc1ac81907c765fc60a926a5768d7fc60522cc7c534c53cba14c5833f`; marker `asset-p0-ui-batch-964904f98988-beta-unique-5e6f7a8b`
- IDs (mapped from actual detail GETs):
  - alpha = `ab64aeb3-754c-4e14-a6ec-bb0e408905a2`
  - beta = `fcf7ec19-056c-43ba-b776-49a443d4b2fe`

## 4. Steps and actual requests (method/status)
| Step | Real UI action | Request (method, status) | Selected synthetic IDs only |
|---|---|---|---|
| Upload (2 files) | 添加文档 → 上传文档 → ORCA upload on hidden `input[type=file]` → 确认上传并解析 | `POST /api/v1/knowledge-bases/c86d2c5a-.../knowledge/file` 200 | two new synthetic files only |
| Wait parsed | polled UI: `共 3 个文件 ... 3 已完成 0 处理中 0 失败`, `可检索 2` | `GET .../knowledge?folder_path=ui-accept-08eb0a93` 200 | — |
| Select exactly two (normal list) | checked checkboxes for alpha and beta only; toolbar region `已选 2 项` | — | alpha, beta |
| Batch move to recycle bin | toolbar `移入回收站` → dialog "将选中的 2 份文档移入回收站？原始文件会继续保留。" → confirm `移入回收站` | `POST /api/v1/knowledge/batch-delete` 200; body `{kb_id: c86d2c5a..., ids: [fcf7ec19-056c-43ba-b776-49a443d4b2fe, ab64aeb3-754c-4e14-a6ec-bb0e408905a2]}` (exactly the two) | alpha, beta |
| Verify list exclusion | normal folder list re-fetched; only old `asset-p0-ui-accept-08eb0a93` remains; folder count 1 | `GET .../knowledge?folder_path=ui-accept-08eb0a93` 200 | — |
| Open recycle bin | goto `/platform/knowledge-assets?scope=space` | `GET /api/v1/knowledge-assets/recycle-bin?scope=space&search=&page=1&page_size=20` 200 | — |
| Recycle records present | two rows: `asset-p0-ui-batch-964904f98988-alpha.md`, `...-beta.md`, deleted 2026/12/15 23:52:53, reason 未填写, status 已移入回收站, `共 2 条数据` | — | — |
| Select exactly two (recycle) | checked both recycle checkboxes; button `恢复所选（2）` enabled | — | alpha, beta |
| Batch restore | click `恢复所选（2）` → dialog "将 2 份文档恢复到原知识库和原目录？文件、来源授权和索引通过校验后才重新开放检索，不恢复已经撤销的历史授权。" → confirm `恢复` | `POST /api/v1/knowledge-assets/restore` 200; body `{record_ids:[0f115c6c-420d-5568-8a9d-e47978474da2, 7a7b1424-3231-5d60-82f3-c9c234cdfcaa], expected_versions:{...:1,...:1}}`; response `success:true`, records map to `knowledge_id` ab64aeb3... (alpha, version 3) and fcf7ec19... (beta, version 3) | both |
| Recycle after restore | recycle list refreshed: `暂无当前有权查看的回收记录`, `恢复所选（0）` disabled | `GET /api/v1/knowledge-assets/recycle-bin?scope=space...` 200 (list empty) | — |
| Restored in KB | folder `ui-accept-08eb0a93 3`, all three docs `已完成` (old doc preserved) | `GET .../knowledge?...` 200 | — |
| Restored alpha content | detail drawer opened; `GET /api/v1/knowledge/ab64aeb3...` 200 (preview/chunks/spans 200); same ID, title, `folder_path=ui-accept-08eb0a93`, `parse_status=completed`, 341 B, marker `alpha-unique-1a2b3c4d` present in UI + response | 200 | alpha |
| Restored beta content | detail drawer opened; `GET /api/v1/knowledge/fcf7ec19...` 200 (preview/spans 200); same ID, title, folder `ui-accept-08eb0a93`, `parse_status=completed`, 338 B, `deleted_at=None`, marker `beta-unique-5e6f7a8b` present, alpha marker absent | 200 | beta |
| Clean final recycle UI | `/platform/knowledge-assets?scope=space`: `.t-tabs__bar` h=2px color `rgb(7,192,95)`, `.recycle-scope-tabs` h=40, active tab 空间回收站; sidebar nav text has no 回收站 entry (`sidebarHasRecycleEntry:false`); no records | — | — |
| Console | 21 entries, all `log` (Mermaid/upload refresh), no error/warning | — | — |
| Mine scope check | `/platform/knowledge-assets?scope=mine`: no record, no `964904f98988` text | — | — |

No reason or approval field was requested for the 2 ordinary docs; no permanent delete was used or offered.

## 5. Evidence files (all outside repo)
Directory: `C:\Users\admin\AppData\Local\Temp\asset-p0-ui-batch-964904f98988\`
- Fixtures: `asset-p0-ui-batch-964904f98988-alpha.md`, `asset-p0-ui-batch-964904f98988-beta.md`
- `00-before-upload-existing-doc.png` — own folder with prior doc only
- `01-both-new-parsed.png` — both new docs uploaded and `已完成`
- `02-selected-two-toolbar.png` — both new rows checked, `已选 2 项` toolbar
- `03-batch-delete-confirmation.png` — batch move confirmation dialog over the two selected rows
- `04-kb-list-after-batch-delete.png` — normal folder list after batch delete (only old doc left)
- `05-recycle-bin-two-records.png` — recycle bin showing the two new records
- `06-recycle-selected-two.png` — both recycle rows checked, `恢复所选（2）`
- `07-restore-confirmation.png` — batch restore confirmation dialog
- `08-recycle-after-batch-restore.png` — recycle bin empty after restore
- `09-restored-folder-list.png` — own folder with both restored docs + preserved old doc
- `10-restored-alpha-detail.png` — restored alpha detail, same ID/folder/title/content marker
- `11-restored-beta-detail.png` — restored beta detail, same ID/folder/title/content marker
- `12-recycle-tabs-space-clean-final.png` — final recycle tabs underline / sidebar without recycle entry

HAR captures (raw, for local verification only; not copied): `har-1797349978372.har` (batch-delete capture), `har-1797350035754.har` (recycle list + restore capture), `har-1797350075672.har` (alpha restore verify), `har-1797350109953.har` (beta restore verify).

## 6. Limitations
- Bounded batch UI acceptance on deployed aec7b9c7c only; not full P0 approval, not source/native/four-format KB/DPAPI acceptance.
- Actual model served is UNKNOWN; only environment label `deepseek-v4.1-flash` observed.
- Root may redeploy 2df after this handback; no 2df verification was performed here.
