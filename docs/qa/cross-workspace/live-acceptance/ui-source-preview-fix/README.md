# Isolated UI refresh (74520b881) and scoped source-access browser verification

This directory contains evidence for the isolated QA step against the
pre-existing stack `knowhub-cross-space-live-qa-bc3361b2`. Only the frontend
service was rebuilt and replaced; backend `bc3361b2`, database, Redis,
docreader, keys, environment, memberships, models and agent bindings were
preserved.

## Result summary

| Item | Result |
| --- | --- |
| Frontend refresh from exact `74520b881174ffbdcf0266c72ff369d8c9c5e3cc` | PASS (`refresh-result.json`) |
| Frontend-only mutation / stack preservation | PASS (`refreshed-stack-manifest.json`) |
| Targeted frontend tests (includes `AgentStreamDisplay.sourceAccess.test.ts`) | 80/80 PASS (`targeted-tests.txt`) |
| Typecheck (`vue-tsc --build`) | PASS, exit 0 (`typecheck.txt`) |
| Frontend build / UI image | PASS (`frontend-build.txt`, `ui-image.txt`) |
| Existing-session real browser (`browser-existing-session/`) | FAIL at `verify_source_access` (message-bound metadata/chunk 200, no legacy routes, no scoped suggestions, download hidden/403; C preview never requests or renders) |
| One controlled new scoped chat (`browser-chat/`) | FAIL at `verify_source_access` for the same C preview reason; ABC facts, citations, exact query, no automatic suggestions and no suggestions POST/500 all PASS |

## Provenance

- Backend image: `knowhub-cross-space-app:f1cdb4db6190`
  (`sha256:f8325610bda19a3731d553699927b6652c1689d3a603a79fa347d5db22e12aa0`)
- Backend container: `2c244be649ef41227147d6c1bb2c1ec631c6acf1e1ba1efcbc0feadf8e433a5e`
- Refreshed frontend image: `knowhub-cross-space-ui:ui-source-preview-fix-0998f5f44b35`
  (`sha256:983fa2deef7ff41f337fe8708985771a41b5d7d1e243c62d9dfc4352f39018fc`)
  with revision/frontend source label
  `74520b881174ffbdcf0266c72ff369d8c9c5e3cc`
- Frontend container: `1818aa554e2e6809dc0269349b42c4a62ba02a21f521183f12c124e4fad186c5`
- Baseline `ui-refresh/refreshed-stack-manifest.json` sha256:
  `7d2536069f261b63677a5a29d485b4828ac4657c7793bd6598c9a02fc1594ad7`
- New `refreshed-stack-manifest.json` sha256:
  `c9f840f4f43d66d020a3ec44b14059952c3da1f4c883c1b20278d1e1763e0828`
- Original Root stack manifest sha256 unchanged:
  `42273906d474dc8d5a68a7906ba4f485029ae7ef132f326d093e1676e181769b`
- Compose sha256 before/after:
  `2667d4be51ff54035dcb888ae0a19e36bb4e658f1f324fb3b4be2b47a7ba729e` ->
  `589f13396e87f8665e57de0b04a503a3c8961153f488233f370f2fffdb486f18`
  (frontend image reference only).
- `refresh-result.json` records `finalization_mode:
  verified-existing-post-refresh-state`: the remote build and frontend swap had
  completed, but the first local finalization failed on a helper bug reading a
  nested compose hash key. The helper was fixed and `--finalize-existing-receipt`
  re-verified the live post-refresh state (containers, images, labels, compose
  sha, config hashes, network, health, frontend root) before writing the
  refreshed manifest and PASS receipt; no second remote build or stack mutation
  was performed.

## Existing-session real browser

Command ran against the refreshed stack with `--existing-session-id
71080bb9-01b5-4a98-9cb9-9c7dfad1c01c` and `--expected-assistant-message-id
6c131991-98ef-40b3-82cd-2f7108d0f533`, with no model call
(`model_call_executed: false`, `mock_routes_used: false`,
`synthetic_auth_used: false`).

- C citation clicked: KB `73b57e34-f325-4d01-a102-51c7b916ea99`, chunk
  `a02e2ffe-d995-4558-92d1-530fd1b329a2`, document `CYGNUS controlled operations
  policy`.
- Message-bound metadata GET
  `/api/v1/sessions/71080bb9-01b5-4a98-9cb9-9c7dfad1c01c/messages/6c131991-98ef-40b3-82cd-2f7108d0f533/knowledge/0a7d9440-3cea-4c1e-96d2-4c22940fb28e`
  returned 200 with `can_download_original: false`, `file_type: manual`,
  `source: manual`, `type: manual`, `title: CYGNUS controlled operations policy`.
- Message-bound chunk GET
  `/api/v1/sessions/71080bb9-01b5-4a98-9cb9-9c7dfad1c01c/messages/6c131991-98ef-40b3-82cd-2f7108d0f533/knowledge/0a7d9440-3cea-4c1e-96d2-4c22940fb28e/chunks/a02e2ffe-d995-4558-92d1-530fd1b329a2`
  returned 200 with 371 chars of CYGNUS content, including project, incident
  response code `KH-C-28F66F1C5B6E262A`, deadline and audit cycle.
- No legacy `/api/v1/knowledge/<C knowledge id>` or `/api/v1/chunks/by-id/`
  requests; no scoped suggestion requests; no automatic suggestion controls; no
  Vue `ReferenceError`; zero page errors.
- Download button hidden; direct authenticated viewer GET to the message-bound
  `/download` route returned 403.
- Failure: no `/preview` request was issued and no `.reference-source__preview`
  DOM mounted. The source view briefly showed title
  `CYGNUS controlled operations policy` and origin
  `scope-bc3361b2-C · scope-bc3361b2-business-C`, then emitted `unavailable`
  and the drawer fell back to the reference list (`Document sources · 3`).
  `preview_message_bound_200`, `preview_content_ok` and
  `preview_route_content_ok` are all false.

Root cause from exact `74520b881` product source (not modified here):
`frontend/src/components/ChatReferenceSourceView.vue` `resolveMode()` returns
`'none'` for `meta.knowledgeSource === 'manual' || type === 'manual' ||
type === 'faq' || props.target.chunkType === 'faq'` before reaching
`isKnownPreviewableFile()`. `load()` emits `unavailable` for `'none'`, and
`ChatReferencesDrawer.onSourceUnavailable()` calls `backToList()`. This is the
existing intended manual/FAQ fallback behavior, so a message-bound preview
route is not requested for this manual `.md` fixture knowledge; the cited chunk
is displayed in the list card instead. The assertion was not relaxed and no
product files were edited.

## Controlled new scoped chat

One new chat was executed through a real browser login with the exact query:

`What are AURORA BOREAL and CYGNUS incident response codes, deadlines in
minutes, and audit cycles in days? Give each project separately and cite
sources.`

- PASS: selector popover showed authorized workspaces A/B/C and excluded D;
  empty selection blocked send with `Select at least one workspace before
  sending.`; selected A/B/C; exact query (153 chars) rendered identically;
  scoped chat streamed and completed (`model_call_executed: true`).
- PASS: answer contained per-project AURORA, BOREAL and CYGNUS facts with
  correct associations; D/DRACO absent; three KB citations covering A, B and C;
  citation KBs all within the live authenticated catalog (including the
  additional authorized derived B KBs), with no unexpected KB.
- PASS: no scoped suggestions POST/GET, zero suggestions POST 500, no automatic
  suggestions visible; no legacy `/knowledge/C` or `/chunks/by-id` requests;
  message-bound metadata and chunk for the new session/message
  (`d13c0277-e101-45bc-af9a-a79a232f4260` /
  `e092d11a-009e-4642-8393-367e42d6f210`) returned 200; download hidden and
  direct `/download` returned 403; no page errors or Vue `ReferenceError`.
- FAIL: identical C source preview behavior (`source-no-preview`, fallback to
  list, no preview request/DOM) for the same `resolveMode()` manual reason.
- One console error recorded is the deliberate direct authenticated `/download`
  check returning 403; no other console errors.

## Evidence files

- `refresh-result.json`, `refreshed-stack-manifest.json`
- `frontend-build.txt`, `targeted-tests.txt`, `typecheck.txt`, `ui-image.txt`
- `browser-existing-session/{browser-receipt.json,wrapper-receipt.json,*.png}`
- `browser-chat/{browser-receipt.json,wrapper-receipt.json,*.png}`
