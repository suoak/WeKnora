# Unified-main browser acceptance (ba233ca25acb)

Scope: NEW evidence only for task `task_2b17e8a5e362` / dispatch `ctx_e14257495c92`.
No product, source, helper, or existing receipt files were edited.

## Stack provenance (both runs)

- Manifest: `E:/AIData/orca/WeKnora/跨空间回答/docs/qa/cross-workspace/unified-main-fixture/stack-manifest.json`
- Corpus: `E:/AIData/orca/WeKnora/跨空间回答/docs/qa/cross-workspace/unified-main-fixture/corpus.json`
  (status PASS)
- Source / frontend source SHA: `ba233ca25acbd54a01e4b79d504a9245454ba63f`
- App image: `sha256:ad5a7cc56a3cee0e085a7d2e3fdd3b72a240c0d290bed0da949ea04b5639b8fa`
- Frontend image: `sha256:62ae0411d195dee379c56443348864bf9494c53748a77357b70994815a35a4ef`
- Compose project: `knowhub-cross-space-live-qa-bc3361b2`
- Wrapper provenance verified from live containers via SSH/Docker inspect; origins were loopback tunnels to the manifest frontend port; no mock routes, no synthetic auth.

## 1. Chat run: `chat/` — PASS

Command (one model-backed QA call, 360s timeout):

```sh
python scripts/ci/cross_workspace_live_browser.py \
  --manifest "E:/AIData/orca/WeKnora/跨空间回答/docs/qa/cross-workspace/unified-main-fixture/stack-manifest.json" \
  --corpus "E:/AIData/orca/WeKnora/跨空间回答/docs/qa/cross-workspace/unified-main-fixture/corpus.json" \
  --output-dir "docs/qa/cross-workspace/unified-main-browser/chat" \
  --query "What are the incident response code, response deadline in minutes, and audit cycle in days for each of these projects: AURORA, BOREAL, CYGNUS? Search the authorized knowledge, give each project separately, and cite the policy sources." \
  --timeout 360
```

Result: wrapper `PASS`, driver `PASS`; `model_call_executed: true` (the only model call in this task).
- Real UI login and composer at `/platform/creatChat`; authorized catalog popover showed workspaces A/B/C and D absent; selecting none showed empty-scope error and disabled send; selected A/B/C (`3 workspaces`).
- Query text exact (234 chars rendered); one send via UI. New session `edb71c75-56d4-481c-bddf-fd9b9b200e12`, assistant message `0d18a417-1e56-4b4b-b837-c4be003d6cda`.
- Answer facts: AURORA `KH-A-5263D2B9A9EBF8C9` / 17 minutes / 31 days; BOREAL `KH-B-43C96BE1F1A77718` / 29 minutes / 47 days; CYGNUS `KH-C-28F66F1C5B6E262A` / 43 minutes / 59 days; `abc_facts_pass: true`.
- Citations: exactly the 3 expected ABC business KBs (`c1c19088-...`, `df1b5f67-...`, `73b57e34-...`); no unexpected KBs; D absent; all ABC sources covered. No extra derived B XLSX/Markdown citations arose in this run. No legacy source requests (`legacy_source_requests: []`) and no scoped suggestion requests (`suggestion_requests: []`).
- C source path: clicked C citation KB (`reference_panel_opened_via: "c-citation-kb-click"`), opened `Document sources · 3`, then C manual preview for `CYGNUS controlled operations policy` (knowledge `0a7d9440-3cea-4c1e-96d2-4c22940fb28e`, KB `73b57e34-f325-4d01-a102-51c7b916ea99`, chunk `a02e2ffe-d995-4558-92d1-530fd1b329a2`).
- Message-bound responses all 200: metadata (manual/manual/manual, `can_download_original: false`), chunk, preview. Preview text (767 chars) contains CYGNUS code, 43 minutes, 59 days.
- Viewer download button hidden (`download_button_visible_count: 0`) and direct download denied 403; that expected 403 probe is the only console error. No page errors, no Vue reference errors.
- Screenshots: `01-login-page.png` through `09-references-list.png`; receipts: `wrapper-receipt.json`, `browser-receipt.json`.

## 2. Existing Quick Answer RAG timeline run: `quick-answer-rag-timeline/` — NOT_RUN (driver) / FAIL (wrapper)

Command (no model call, 360s timeout):

```sh
python scripts/ci/cross_workspace_live_browser.py \
  --manifest "E:/AIData/orca/WeKnora/跨空间回答/docs/qa/cross-workspace/unified-main-fixture/stack-manifest.json" \
  --corpus "E:/AIData/orca/WeKnora/跨空间回答/docs/qa/cross-workspace/unified-main-fixture/corpus.json" \
  --output-dir "docs/qa/cross-workspace/unified-main-browser/quick-answer-rag-timeline" \
  --existing-session-id 73231c6b-d7db-4c98-a97c-0a6373710041 \
  --expected-assistant-message-id 21047bb1-f2af-45d7-8dfb-db6634f53e8a \
  --rag-timeline-trigger \
  --timeout 360
```

Result: driver receipt `status: NOT_RUN`, `model_call_executed: false`; wrapper receipt `status: FAIL` only because the wrapper maps any driver status other than PASS to FAIL (`driver_exit_code: 0`, `driver_summary.status: NOT_RUN`).
- Real UI login passed and direct session route loaded `/api/v1/sessions/73231c6b-d7db-4c98-a97c-0a6373710041` and `/api/v1/messages/.../load` 200.
- Existing driver's real sidebar remount path found 30 rows, target row present (`Controlled all scope`) and clicked 20 times over ~100s; target assistant row `21047bb1-f2af-45d7-8dfb-db6634f53e8a` was present but consistently rendered `AgentStreamDisplay` (`agent_stream_display: true`, `mode_button_class: "control-btn agent-mode-btn is-agent"`), with no `.rag-pipeline-progress`, no expandable tree, and no retrieval-step C preview openable. Exact DOM reason recorded in `browser-receipt.json` (`rag_timeline.reason`, `rag_timeline_not_run`).
- No model call, no mock routes/synthetic auth, no page errors/Vue errors; no legacy source or scoped suggestion requests. Screenshots: `01-login-page.png`, `rag-timeline-not-run.png`.

## Operational notes

- Both browser runs completed within their 360s bounds (wrapper wall times ~73s and ~103s).
- Browser/tunnel state after both runs: no `cross_workspace_live_browser*` or headless browser processes and no tunnel processes remain locally; wrapper was run sequentially and exited.
- Only this NEW directory was added; no source/helper edits, no memberships/accounts/settings/deployment/corpus mutations.
