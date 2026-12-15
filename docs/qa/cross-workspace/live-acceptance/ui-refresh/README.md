# Isolated cross-workspace UI refresh and real-browser chat

This directory contains evidence for two isolated QA steps against the
pre-existing stack `knowhub-cross-space-live-qa-bc3361b2`:

1. Refresh only the existing task frontend service from commit
   `cd9b8781620a32d0edbaec40c2698c3c2a2c2329` (Input-field watcher ordering fix),
   preserving backend `bc3361b2f9837d680dcad997f8d31486efc7490b`, database,
   memberships, keys, models, and all global/provider configuration.
2. Run a real-browser cross-workspace selector and chat query through the
   refreshed UI (`http://127.0.0.1:39881`) with no synthetic auth or mocks.

## Result

| Item | Result |
| --- | --- |
| Frontend refresh | PASS (`refresh-result.json`) |
| Targeted frontend tests | 13 files / 77 tests PASS (`targeted-tests.txt`) |
| Typecheck (`vue-tsc`) | PASS (`typecheck.txt`) |
| Backend / DB / config preservation | PASS (`refresh-result.json`) |
| Real-browser selector + chat | PASS (`browser-chat/browser-receipt.json`) |
| Read-only verified console evidence | No Vue `ReferenceError`, zero page errors |

### Provenance

- Backend image: `knowhub-cross-space-app:f1cdb4db6190`
  (`sha256:f8325610bda19a3731d553699927b6652c1689d3a603a79fa347d5db22e12aa0`)
- Backend container: `2c244be649ef41227147d6c1bb2c1ec631c6acf1e1ba1efcbc0feadf8e433a5e`
- Refreshed frontend image: `knowhub-cross-space-ui:cd9-refresh-318f567d93b6`
  (`sha256:cb76224255b229bbfa0c0c923016c8dc0c196169b7c70c957c7d8ee236f8da8f`)
- Frontend container: `2a938f196d006fd5c1de245e03aea62f515393ec47c9ced325eab5e1b92b577c`
- `refreshed-stack-manifest.json` is a new manifest and does not overwrite the
  original Root stack manifest.

### Authorized missing fixture configuration

The first real-browser send attempt was blocked by the frontend's genuine
readiness check toast (`Agent "Smart Reasoning" is not ready. Please configure:
Chat model and Rerank model`). That initial failure is preserved in
`browser-chat-readiness-blocker/`.

Root explicitly authorized binding only two model ID fields on isolated tenant
A's `builtin-smart-reasoning` builtin agent via the real Owner API. The exact
copy GET -> PUT was performed once:

- `config.model_id = 8ed4f860-c38e-43e9-b106-06bf81d31d18`
- `config.rerank_model_id = 566ffbfd-b888-4d59-a868-2e691002c45d`

All other 47 config keys, agent ID, tenant, name, scope, tools, memberships,
models, keys and global/provider configuration were preserved. See
`agent-model-binding-mutation-step.json`, `agent-model-binding.json` (read-only
verification) and `agent-model-binding-summary.json`.

### Real browser chat

- Query: `What are AURORA BOREAL and CYGNUS incident response codes, deadlines
  in minutes, and audit cycles in days? Give each project separately and cite
  sources.`
- Result: PASS; all ABC facts verified with correct per-project association and
  per-workspace source coverage; DRACO/D absent.
- Answer citations: 3 KB citations, covering Spaces A, B, and C KB IDs.
- Reference panel: `Document sources · 3`.
- Screenshots: `browser-chat/01-login-page.png` through
  `browser-chat/07-chat-answer.png` and
  `browser-chat/09-references-list.png`.

Source-preview acceptance blockers observed during the run (recorded in the
receipt): one HTTP 500 from the post-answer suggested-questions endpoint, and
two HTTP 403s when the reference source preview tried to fetch Spaces C
knowledge/chunk detail as the fixture subject. No Vue `ReferenceError` and no
page errors occurred.
