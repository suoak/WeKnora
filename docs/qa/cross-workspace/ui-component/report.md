# Cross-workspace Web scope UI component evidence

This directory records **real browser component rendering** of
`WorkspaceScopeSelector.vue` in the knowledge-scope Vite/Playwright fixture.
Auth and catalog APIs are mocked by Playwright routes.

- `live_backend_acceptance`: **false** (this is not live backend acceptance)
- `evidence_kind`: real browser component rendering with mocked auth/catalog APIs
- Worktree base source commit: `8354a7361` (merge of coordinator `364b208aa`)
- Fixture commit: `8680e7ddb` (`fix(frontend): make knowledge-scope fixture startup lean and deterministic`)
- Evidence commit follows `8680e7ddb`; `result.json.source_commit` is `8680e7ddb`.

## Startup diagnosis

The original fixture imported the full `tdesign-vue-next` package barrel and
`tdesign-vue-next/dist/tdesign.css`. Vite's dependency optimizer therefore
crawled hundreds of TDesign component/style modules (and the
`tdesign-icons-vue-next` barrel) before it could commit `deps`, while
`WorkspaceScopeSelector` only uses `Popup`, `Icon` and `Loading`.

Evidence from the coordinator checkout (`E:/AIData/orca/WeKnora/跨空间回答`):

- `frontend/node_modules/.vite/` contained only stale empty `deps_temp_*`
  directories; optimizer output was never committed.
- A `DEBUG=vite:*` server run logged the full dependency bundle finishing in
  `38369.86ms` (`Dependencies bundled in 38369.86ms`), with hundreds of
  `tdesign-vue-next/es/*/style/index.css` files in the scan graph.
- The coordinator variant with `optimizeDeps.noDiscovery: true` plus
  `include: ['vue','pinia','tdesign-vue-next','vue-i18n','axios']` waits for
  that full optimization before `server.listen()` returns, so the 30s
  readiness poll failed with empty `vite_logs`:
  `Error: Vite unavailable: ` (`root-failure-before-fix.json`).

The **CJK path was not required to reproduce the slowdown**: the full bundle
also took ~40s in the ASCII worktree, and the lean fixture now starts in about
one second in the ASCII worktree.

## Fixture fix

Only `frontend/tests/knowledge-scope/**` is changed:

- `tdesign-lean.ts` imports the TDesign `Popup`, `Loading`, and `Icon` entry
  modules and their component styles instead of the full component barrel or
  `dist/tdesign.css`.
- `tdesign-icons-lean.ts` aliases the icon package to the sprite `Icon` plus
  the five icons used by TDesign's message plugin.
- `server.mjs` aliases `tdesign-vue-next` / `tdesign-icons-vue-next` to those
  lean entries for the fixture only, uses an isolated
  `node_modules/.vite-knowledge-scope-fixture` cache, `noDiscovery` with a
  small explicit include list (`vue`, `pinia`, `vue-i18n`, `axios`,
  `lodash-es`, `@popperjs/core`), and disables parallel Less workers.
- `browser.mjs` captures popup screenshots, writes `result.json`/`failure.json`
  with `live_backend_acceptance: false`, records timing diagnostics, and
  terminates only the fixture-owned Vite/esbuild process tree on exit
  (`taskkill /pid <fixture pid> /T /F` on Windows).
- `browser.mjs` launches Edge/Chromium with `--disable-gpu`. On this Windows
  host the default headless GPU path stalled `requestAnimationFrame` for ~13s
  per frame (observed even on a blank page: rAF ticks at 830ms, 14009ms,
  14026ms), which caused Playwright actionability checks to time out and made
  the popup occasionally appear hidden. With software rendering, blank-page
  rAF ticks every ~17ms and the fixture scenarios complete in ~4s.
- `index.html` preloads the local TDesign icon sprite used by the app's
  offline icon path.

## Verification

Command (from `frontend/`, existing Node 22 and installed Edge):

```sh
rm -rf node_modules/.vite-knowledge-scope-fixture
PLAYWRIGHT_BROWSERS_PATH=0 node tests/knowledge-scope/browser.mjs
```

Results:

- Final cold cache (`rm -rf` cache first, `KNOWLEDGE_SCOPE_SOURCE_COMMIT` set):
  `KNOWLEDGE_SCOPE_BROWSER_UI_PASS`, exit 0, total 5266ms (`server_ready_ms`
  2863, `browser_launch_ms` 3201, `page_domcontentloaded_ms` 4068,
  `scenarios_ms` 5099). Earlier pre-fix-cache runs took ~54s for the full
  browser run; a prior cold run with warm OS file cache took ~3.6s total.
- Stability: 5/5 cold-cache runs and 3/3 warm-cache runs passed after the
  `--disable-gpu` change.
- Warm cache: `KNOWLEDGE_SCOPE_BROWSER_UI_PASS`, exit 0; server READY reached
  in 685–1316ms, `domcontentloaded` in ~2.5s from run start.
- All scenarios asserted:
  - all-authorized workspace catalog (Workspace A Docs A1 / Workspace B Wiki B1)
    renders in the popup
  - switching to selected mode and unchecking the last workspace shows the
    fail-closed error `请至少选择一个工作空间后再发送`
  - selecting Workspace B updates scope state without writing localStorage
  - injecting a stale member tenant ID shows the fail-closed
    `失效或无权限` alert
  - catalog 503 shows the unavailable alert and retry recovers
  - shared-agent mode locks the trigger and popup to the source workspace
    (Workspace B) with no alert
  - no page errors (`pageErrors` empty)
- No fixture-owned Node/Vite/esbuild process remained after exit; unrelated
  host processes were left untouched.

Screenshots in this directory:

- `all-authorized-popup.png`
- `empty-selected-popup.png`
- `stale-member-popup.png`
- `catalog-failure-popup.png`
- `shared-agent-locked-popup.png`

Remaining limits: this is component evidence with mocked `/auth/me` and
knowledge-scope catalog routes (`live_backend_acceptance=false`), not a live
backend/API acceptance run. The fixture was verified in the isolated ASCII
worktree; the coordinator checkout was not modified by this worker.
