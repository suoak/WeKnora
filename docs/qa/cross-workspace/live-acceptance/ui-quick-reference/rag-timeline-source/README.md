# Quick-answer RagPipelineProgress retrieval-step source check (d40)

Bounded real-browser verification of the historical Root quick-answer session
`822a8a9e-c843-4122-aea2-362351128961` / assistant
`f04b913d-4ebb-4d46-9a91-23820967d2ea` on the already-deployed d40 frontend
(`sha256:10bcdbb3ea04d38f31c16c21a00274385c6c85ac9ca93614225830dd9b3b94ac`,
revision `d40db02a5367de51728bc79e9b90b17f3cc7d46e`). Reuses the
`ui-manual-preview/refreshed-stack-manifest.json` environment; no rebuild,
stack/config/model/permission mutation, or model call was made.

## Result: PASS

- Real UI login; opened the historical session through real sidebar navigation
  (another session route first, then the target row) so the chat view remounted
  and applied the session's persisted quick-answer state.
- Target row rendered an actual `RagPipelineProgress` timeline:
  `Search complete / Referenced 3 document(s)`, `is-rag-mode`, 1 expand control.
- Expanded the timeline via `.tree-root-expand`; retrieval step
  `.action-card.has-reference-trigger` (`role="button"`, `tabindex="0"`,
  "Searching knowledge base ... Found 6 result(s)") was clicked — not an
  `AgentStreamDisplay` `.citation-kb` citation.
- References list opened (`文档来源 · 3`); C (CYGNUS) source opened through the
  real `button.reference-item__open` ("view source") action.
- Message-bound 200 responses for session/message/`0a7d9440-3cea-4c1e-96d2-4c22940fb28e`:
  metadata, chunk `a02e2ffe-d995-4558-92d1-530fd1b329a2`, and preview.
- Visible preview contains CYGNUS, `KH-C-28F66F1C5B6E262A`, 43 minutes,
  59 days, and operations-policy text.
- No legacy C `/api/v1/knowledge/0a7d...` or `/api/v1/chunks/by-id/` requests;
  no scoped suggestion requests and no visible automatic follow-ups.
- Viewer download button hidden (0); direct message-bound `/download` returned
  403. No Vue reference errors and no page errors. The only recorded console
  error is the expected browser 403 for that direct download probe.

## Functional limitation (preserved, not fixed here)

Under direct hard-refresh navigation to `/platform/chat/822a8a9e-...`, the d40
UI can hydrate the session's `last_request_state` quick-answer mode from
`GET /sessions/:id` after the history `GET /messages/:sid/load` has already
loaded the target row. In that race `isAgentStreamSession()` is still true
when `restoreQuickAnswerFlags` runs, so the target row renders only
`AgentStreamDisplay` (collapsed "思考 1 轮 · 调用 2 次工具") with no
`RagPipelineProgress`; the mode button also shows `is-agent`. Real sidebar
route navigation remounted the view and consistently applied quick-answer
before history load in this run, producing the actual RAG timeline.
No product files were edited for this task; this race is recorded separately
as a functional limitation.

## Files

- `wrapper-receipt.json`, `browser-receipt.json` — sanitized actual receipts
  (`model_call_executed: false`, `mock_routes_used: false`,
  `synthetic_auth_used: false`).
- `01-login-page.png`, `07-chat-answer.png`,
  `07b-rag-timeline-expanded.png`,
  `07d-references-list-from-rag-trigger.png`, `08-reference-source-view.png`,
  `09-references-list.png` — real browser screenshots.

Prior `ui-manual-preview` PASS and earlier FAIL evidence remain unchanged.
