# Final-main browser checks (b262dc10fa80)

Scope: NEW evidence only for task `task_e859fc255674`. No product/helper edits, no existing receipts overwritten, zero model calls, no settings/membership/stack mutations.

## Stack provenance (both runs)

- Manifest: `E:/AIData/orca/WeKnora/跨空间回答/docs/qa/cross-workspace/final-main-fixture/stack-manifest.json`
- Corpus: `E:/AIData/orca/WeKnora/跨空间回答/docs/qa/cross-workspace/final-main-fixture/corpus.json` (status PASS)
- Source / frontend source SHA: `b262dc10fa80f4288d8e9d7c1eb5ae425c7fb6ec`
- App image: `sha256:9f50adc8f0891ebd2c4d5d048b7e378c4e6a29444707520878b8ae6b5b9a1b15`
- Frontend image: `sha256:f0248f7d31ed68eefee7e137615b815e3fb57ca51dbe6682d45394191e255f41` (`knowhub-cross-space-ui:6d2d8384ef2a`)
- App container: `c47f38e366eaeabf059042b040547bb130c305942ebf663809bb6668ba94d495`
- Frontend container: `7fd530ef7ec15c4fb29618979121a4591ec56b91ac071191d0d6042d4af8e58f`
- Compose project: `knowhub-cross-space-live-qa-bc3361b2`; wrapper provenance verified live via SSH/Docker inspect; loopback-verified frontend origin; no mock routes or synthetic auth.

Each run was bounded to 180s via `--timeout 180` and performed no model call (`model_call_expected: false`, `model_call_executed: false`).

## 1. Original session `822a8a9e-c843-4122-aea2-362351128961`: `original-session-rag-timeline/` — NOT_RUN (wrapper FAIL mapping)

Command:

```sh
python scripts/ci/cross_workspace_live_browser.py \
  --manifest "E:/AIData/orca/WeKnora/跨空间回答/docs/qa/cross-workspace/final-main-fixture/stack-manifest.json" \
  --corpus "E:/AIData/orca/WeKnora/跨空间回答/docs/qa/cross-workspace/final-main-fixture/corpus.json" \
  --output-dir "docs/qa/cross-workspace/final-main-browser/original-session-rag-timeline" \
  --existing-session-id 822a8a9e-c843-4122-aea2-362351128961 \
  --expected-assistant-message-id f04b913d-4ebb-4d46-9a91-23820967d2ea \
  --rag-timeline-trigger \
  --timeout 180
```

Result: driver receipt `status: NOT_RUN`, wrapper `status: FAIL` (wrapper maps any non-PASS driver status to FAIL; `driver_exit_code: 0`). Real UI login passed (`landed_path: /portal`). Direct route loaded `/api/v1/sessions/822a8a9e-...` and `/api/v1/messages/822a8a9e-.../load` 200 and `steer` 200. The existing driver's sidebar path made 4 bounded attempts (~104s): 30 sidebar rows present on every attempt, but the hard-coded title locator `hasText: 'Controlled all scope'` resolved to a different session row; every attempt ended on `/platform/chat/31193f4e-e3fe-4fd6-bc2a-0050327cff84`, and the target assistant row `f04b913d-4ebb-4d46-9a91-23820967d2ea` was absent (`row_present: false`). No actual RAG DOM or retrieval-step click/ C preview could be reached, so per instruction it is recorded honestly as NOT_RUN. No Vue/page errors, no legacy or suggestion routes observed. Screenshots: `01-login-page.png`, `rag-timeline-not-run.png`.

## 2. BA233 Quick session `73231c6b-d7db-4c98-a97c-0a6373710041`: `quick-answer-session-rag-timeline/` — NOT_RUN (wrapper FAIL mapping)

Command:

```sh
python scripts/ci/cross_workspace_live_browser.py \
  --manifest "E:/AIData/orca/WeKnora/跨空间回答/docs/qa/cross-workspace/final-main-fixture/stack-manifest.json" \
  --corpus "E:/AIData/orca/WeKnora/跨空间回答/docs/qa/cross-workspace/final-main-fixture/corpus.json" \
  --output-dir "docs/qa/cross-workspace/final-main-browser/quick-answer-session-rag-timeline" \
  --existing-session-id 73231c6b-d7db-4c98-a97c-0a6373710041 \
  --expected-assistant-message-id 21047bb1-f2af-45d7-8dfb-db6634f53e8a \
  --rag-timeline-trigger \
  --timeout 180
```

Result: driver receipt `status: NOT_RUN`, wrapper `status: FAIL` (same mapping; `driver_exit_code: 0`). Real UI login passed. Direct route loaded `/api/v1/sessions/73231c6b-...` and `/api/v1/messages/73231c6b-.../load` 200 and `steer` 200. In 4 bounded sidebar attempts (~101s), 30 rows were present, but within the bound the target row was not rendered on the final session route (final `chat_path: /platform/chat/31193f4e-e3fe-4fd6-bc2a-0050327cff84`; `final_target_state.row_present: false`), so the target assistant row `21047bb1-f2af-45d7-8dfb-db6634f53e8a` and its `.rag-pipeline-progress` were not reached. No actual RAG DOM/retrieval-step click/C preview occurred; recorded honestly as NOT_RUN. No model calls, no mock/synthetic auth, no Vue/page errors. Screenshots: `01-login-page.png`, `rag-timeline-not-run.png`.

## Operational notes

- Both runs were bounded well under 180s (wrapper wall ~107s and ~104s); no exploratory loop beyond the driver's 4 bounded sidebar attempts per run.
- Browser and tunnel processes were closed when each wrapper returned; no `cross_workspace_live_browser*` or headless browser/tunnel processes remain locally.
- Only this NEW directory was added; no product/helper files or existing receipts were modified; no stack/settings/membership/corpus mutations and zero model calls.
