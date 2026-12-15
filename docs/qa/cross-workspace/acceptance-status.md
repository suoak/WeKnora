# Acceptance status on the isolated integration stack

Deployed source: `bc3361b2f9837d680dcad997f8d31486efc7490b`. Source, image and binary identities are in `acceptance-ui-image-resume/result.json`; the stack manifest and real HTTP receipts are in `live-runtime-coordinator/`. Later formatting and harness commits are tracked separately. This is not the final unified-main acceptance.

| Required case | Actual evidence | Remaining gate |
| --- | --- | --- |
| Default authorized A/B/C only | Real catalog and real RAG/Agent answers use ABC; 20 controlled questions recall27/27 expected sources | Final-main rerun and larger corpus |
| Portal-public D excluded from Web | D actually published, ready public document verified; all20 subsequent Web answers have no D source/canary | Final-main rerun |
| D included after actual grant | Real grant API adds D to the catalog without relogin; revoke removes it | Controlled D model retrieval after grant |
| Current workspace mode | Real API current-A answer returns exact A facts/source; real browser selector renders | Browser answer after refreshed UI |
| Selected spaces/KBs | Real selected-BC answer returns exact BC facts/sources; real empty selection blocks browser send | Explicit KB/mention and final-main browser rerun |
| Forged target IDs | Real D workspace/KB403; D document rejected with explicit SSE error and no answer/source; uncited D metadata403 | Final-main rerun |
| Document restrictions | ACL filters, empty-deny and derived-source tests; PG/SQLite document tests in recorded earlier receipts | Live mock-policy/corpus restriction proof; existing full document-ACL resource HOLD is retained |
| Permission revocation | Real oldJWT401; freshJWT hides existing full answer/references, source metadata/chunk denied, completed SSE reconnect denied before replay; ABC restored | Account/space/document lifecycle and live pending-stream cases |
| Different embedding models | Actual PG vector dimensions1024/1024/1536 verified; C vector-only index retrieved in real RAG and Agent | Larger scale/index-engine diversity |
| Wiki, XLSX, references, images, originals | Real ABC manual previews byte-hash match; A owner original download correct, B/C Viewer downloads403; references and chunk locations valid | Live Wiki/XLSX/image/attachment fixtures and UI previews |
| Personal MCP unchanged | Real Go MCP public D present only with enterprise_retrieve; same Key without capability returns only private ABC; temporary test keys revoked | Broader live read/search/write-capability regressions and final-main |
| Web/MCP isolation | Same actual published D visible in authorized Personal MCP, excluded from Web directory and20 answers | Final-main rerun |

Independent Antigravity review at `1b965e31b` found no new blocker in the bounded security delta. Subsequent non-blocking observations were tightened and validated: final fanout scope recheck, completed evidence preservation, explicit PG17 pending/concurrent/late-clear tests. The Windows-native PG attempt timed out and remains FAIL; the Linux PostgreSQL replacement explicitly required all three `/postgres` subtest PASS markers and removed its disposable PG container.

The full service package passed in529.151s with a20m package limit. The preceding nine-package run passed the other eight packages but was overall FAIL because service reached the default600s cumulative limit. Latest targeted integration tests pass across access, repository, service, handler, router, storageurl and agent tools. Their receipts record exact archived source bytes; no earlier run certifies later code.

PR636 at `a33c51296818e3b7e22c667583b04600f39ba281` had24 successful and3 skipped checks. PR637 at `50e8f84955bd204a671b9babf27e142ee83acd35` had58 successful checks,4 running checks and one lint failure; all five reported width findings were fixed in `8a9fcf7ce`. Final CI and remote branch synchronization remain to be confirmed after the network interruption.

The controlled20-question run passed20/20 with27/27 expected evidence sources recalled; source owner/KB citation validation passed20/20 and D canary was absent20/20. These are small-corpus observations, not a general zero-leakage or production-scale certification. Three paired A questions had median end-to-end latency9016ms in current mode and9140ms across all authorized spaces, with concurrency bounded at2. TTFB109ms measures the first SSE event, not first answer token. Complete inputs, answers, timings and per-question checks are in `live-benchmark/result.json`.

`live-answers/` records actual all/current/selected/Agent answers, PostgreSQL read-only vector/proof oracle, Portal/MCP separation, source bytes, and revocation. Failed initial harness assumptions and missing test rerank configuration remain explicitly retained. Agent citations live in verified step results, so the evaluator reauthorized the recorded history after correcting its RAG-only reference assumption; it did not make another model call. The rejected document request may return HTTP200 with an explicit SSE error; the test requires no answer or source, not an invented HTTP403 contract.

Real browser selector login/catalog/empty-selection screenshots are in `live-acceptance/browser-selector/`; they honestly retain the discovered Input-field immediate-watcher initialization error. The watcher was fixed in `cd9b87816`; rebuilt browser acceptance is pending. Live derived tools, final CI synchronization, merge and unified-main deployment remain required before a production release conclusion.
