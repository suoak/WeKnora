# Isolated UI refresh (d40db02a5) and manual-preview existing-session verification

This directory contains evidence for the isolated QA step against the
pre-existing stack `knowhub-cross-space-live-qa-bc3361b2`, using the baseline
`docs/qa/cross-workspace/live-acceptance/ui-source-preview-fix/refreshed-stack-manifest.json`
(sha256 `c9f840f4f43d66d020a3ec44b14059952c3da1f4c883c1b20278d1e1763e0828`).
Only the frontend service was rebuilt and replaced; backend `bc3361b2`,
database, Redis, docreader, keys, environment, memberships, models and agent
bindings were preserved. No product files were edited here.

## Result summary

| Item | Result |
| --- | --- |
| Frontend refresh from exact `d40db02a5367de51728bc79e9b90b17f3cc7d46e` | PASS (`refresh-result.json`) |
| Frontend-only mutation / stack preservation | PASS (`refreshed-stack-manifest.json`) |
| Targeted frontend tests (including `AgentStreamDisplay.sourceAccess.test.ts`, `ChatReferenceSourceView.manualPreview.test.ts`, `answerToolbarCompletion.test.mjs`) | 95/95 PASS (`targeted-tests.txt`) |
| Typecheck (`vue-tsc --build`) | PASS, exit 0 (`typecheck.txt`) |
| Frontend build / UI image | PASS (`frontend-build.txt`, `ui-image.txt`) |
| Existing-session real browser (`browser-existing-session/`) | PASS (`browser-receipt.json`, `wrapper-receipt.json`) |

## Provenance

- Refreshed frontend source commit: `d40db02a5367de51728bc79e9b90b17f3cc7d46e`
  (includes manual-preview fix `babc82cc4`; `ChatReferenceSourceView.vue`
  sha256 `bdfa274aa4acb61656a02e349bf19ba406f8f118e48e7206ecc7147c80c4aa0e`,
  `ChatReferenceSourceView.manualPreview.test.ts` sha256
  `37d18615ee2d45efea49aa551dd789ffa4c82a475c8d56f1f777f1e3b97ac4db`).
- Backend image: `knowhub-cross-space-app:f1cdb4db6190`
  (`sha256:f8325610bda19a3731d553699927b6652c1689d3a603a79fa347d5db22e12aa0`)
- Backend container: `2c244be649ef41227147d6c1bb2c1ec631c6acf1e1ba1efcbc0feadf8e433a5e`
- Refreshed frontend image: `knowhub-cross-space-ui:ui-manual-preview-40383a687421`
  (`sha256:10bcdbb3ea04d38f31c16c21a00274385c6c85ac9ca93614225830dd9b3b94ac`)
  with revision/frontend source label
  `d40db02a5367de51728bc79e9b90b17f3cc7d46e`
- Frontend container: `142e6b8ac99580bdc0f8a861224d3da97cd844bc5b37219b4367386f56b77468`
- Previous frontend image `knowhub-cross-space-ui:ui-source-preview-fix-0998f5f44b35`
  (`sha256:983fa2deef7ff41f337fe8708985771a41b5d7d1e243c62d9dfc4352f39018fc`,
  revision `74520b881174ffbdcf0266c72ff369d8c9c5e3cc`) was replaced only.
- New `refreshed-stack-manifest.json` sha256:
  `eafa06a69e196e3c0e0b253df502b75bd81f6f7ce8420fe8676d93cc0828f017`
- Original Root stack manifest sha256 unchanged:
  `42273906d474dc8d5a68a7906ba4f485029ae7ef132f326d093e1676e181769b`
- Compose sha256 before/after:
  `589f13396e87f8665e57de0b04a503a3c8961153f488233f370f2fffdb486f18` ->
  `97840f2bb47ae14773c262015a015a8ba3574abc28dc4393971716f143443036`
  (only `services.frontend.image` changed).
- Preserved containers: app `2c244be649...`, postgres
  `73fe77f7402d7e4f03a49b1dd35ed47840ccee96420eba6651228a3022df804a`, redis
  `35be08e9413fe806e77a5968c6f17e9a30cb22fff8bb5c49c1f8a3f84cf80793`, docreader
  `9bf477848e48734c60164265678a602b27a9d5e29934b930fbb7dc5a1e23229f`.
- Prior evidence directories `ui-refresh/` and `ui-source-preview-fix/` were not
  modified.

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
  `source: manual`, `type: manual`, `file_name: CYGNUS controlled operations
  policy.md`, `title: CYGNUS controlled operations policy`.
- Message-bound chunk GET returned 200.
- Message-bound preview GET
  `/api/v1/sessions/71080bb9-01b5-4a98-9cb9-9c7dfad1c01c/messages/6c131991-98ef-40b3-82cd-2f7108d0f533/knowledge/0a7d9440-3cea-4c1e-96d2-4c22940fb28e/preview`
  returned 200 (`text/markdown; charset=utf-8`, `cache-control: private,
  no-store`, 372 bytes).
- Preview DOM mounted (`.reference-source__preview`, 767 chars) and visibly
  rendered `CYGNUS operations policy`, `Project CYGNUS is managed in workspace C`,
  incident code `KH-C-28F66F1C5B6E262A`, deadline `43 minutes` and audit cycle
  `59 days`; `probe_stop_reason: preview_rendered_project`, screenshot
  `08-reference-source-view.png`.
- No legacy `/api/v1/knowledge/0a7d9440-3cea-4c1e-96d2-4c22940fb28e` or
  `/api/v1/chunks/by-id/` requests; no scoped suggestion requests; no automatic
  suggestion controls; no Vue `ReferenceError`; zero page errors. The single
  console error is the deliberate direct authenticated `/download` check
  returning 403.
- Download button hidden (`download_button_visible_count: 0`); direct
  authenticated viewer GET to the message-bound `/download` route returned 403.

## Evidence files

- `refresh-result.json`, `refreshed-stack-manifest.json`
- `frontend-build.txt`, `targeted-tests.txt`, `typecheck.txt`, `ui-image.txt`
- `browser-existing-session/{browser-receipt.json,wrapper-receipt.json,*.png}`
