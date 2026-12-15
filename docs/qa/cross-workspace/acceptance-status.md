# Acceptance status on the isolated integration stack

Deployed source: `bc3361b2f9837d680dcad997f8d31486efc7490b`. Source, image and binary identities are in `acceptance-ui-image-resume/result.json`; the stack manifest and real HTTP receipts are in `live-runtime-coordinator/`. Later formatting and harness commits are tracked separately. This is not the final unified-main acceptance.

| Required case | Actual evidence | Remaining gate |
| --- | --- | --- |
| Default authorized A/B/C only | Real catalog returns exactly A10001/B10002/C10003 for the ordinary subject; no D metadata | Real model answers and evidence across ABC |
| Portal-public D excluded from Web | Web admission for non-member D returns403 | Publish controlled D knowledge and verify actual Portal listing, then repeat Web retrieval |
| D included after actual grant | Real grant API adds D to the catalog without relogin; revoke removes it | Controlled D model retrieval after grant |
| Current workspace mode | Backend/frontend scope tests pass | Real browser answer using current-space selection |
| Selected spaces/KBs | Explicit document fanout and empty-scope unit tests pass; real empty selected request returns400 | Real selected multi-space/KB answer |
| Forged target IDs | Real forged D workspace QA request returns403 | Existing forbidden D KB/document IDs after corpus ingestion |
| Document restrictions | ACL filters, empty-deny and derived-source tests; PG/SQLite document tests in recorded earlier receipts | Live mock-policy/corpus restriction proof; existing full document-ACL resource HOLD is retained |
| Permission revocation | Real B/D revocation invalidates the old token401; fresh login sees only remaining spaces and forbidden QA403 | Previously generated answer/history/source/reconnect checks after revocation |
| Different embedding models | Two actual provider routes/dimensions previously probed; cache/fanout tests pass | Ingest and retrieve ABC with compatible A/B and incompatible C |
| Wiki, XLSX, references, images, originals | Shared read scope and tools/source/stream automated checks pass | Real controlled documents, files and browser tool runs |
| Personal MCP unchanged | Full package regression and applicable existing CI checks pass on their recorded sources | Live new-stack Portal/public/private/key-scope queries |
| Web/MCP isolation | Separate entry policies and strict Web admission tests pass | Real paired Web/MCP queries against published D |

Independent Antigravity review at `1b965e31b` found no new blocker in the bounded security delta. Subsequent non-blocking observations were tightened and validated: final fanout scope recheck, completed evidence preservation, explicit PG17 pending/concurrent/late-clear tests. The Windows-native PG attempt timed out and remains FAIL; the Linux PostgreSQL replacement explicitly required all three `/postgres` subtest PASS markers and removed its disposable PG container.

The full service package passed in529.151s with a20m package limit. The preceding nine-package run passed the other eight packages but was overall FAIL because service reached the default600s cumulative limit. Latest targeted integration tests pass across access, repository, service, handler, router, storageurl and agent tools. Their receipts record exact archived source bytes; no earlier run certifies later code.

PR636 at `a33c51296818e3b7e22c667583b04600f39ba281` had24 successful and3 skipped checks. PR637 at `50e8f84955bd204a671b9babf27e142ee83acd35` had58 successful checks,4 running checks and one lint failure; all five reported width findings were fixed in `8a9fcf7ce`. Final CI and remote branch synchronization remain to be confirmed after the network interruption.

Recall95%, authorized-target coverage100%, reference accuracy100%, leakage0 and performance comparisons are acceptance targets, not measured achievements yet. Model answers, live browser screenshots and final main deployment remain required before a production release conclusion.
