# Scoped stream review and validation

Root implemented scoped stream producer and replay gates in 26dadee7e. Independent read-only reviews were performed by the existing Claude/DeepSeek worker (configured identifier deepseek-v4.1-flash; provider routing not independently verified), dispatches ctx_0dc245e085c3 and ctx_46ce753ab6b8. The reviewer ran no builds or tests.

| Boundary | Implementation and evidence |
| --- | --- |
| Redis producer output | Persist the canonical full source closure before protected append; recheck shared proof and current permissions for every protected frame, including unchanged closure. Missing pre-admission provider withholds progress instead of inventing an empty grant. |
| Continue-stream | Fetch metadata and authorize before replay or SSE headers. Unproven pending requests receive opaque retry/409; each replay/live protected frame rereads proof and live access. Revoked/failed evidence withholds old buffered output. |
| Interrupted run | Local proof seal cancels the producer; shared terminal clear prevents late pending-proof writers. Store clear failure is returned, never treated as successful sealing. It can delay shared cleanup; new protected events are withheld. |
| Completed run | Final provider snapshot is persisted before completion. Local completion guard blocks subsequent protected producer frames without clearing valid final evidence; source-free asynchronous titles remain allowed. Metadata read errors withhold output without modifying final proof. |
| Public resource URLs | Scoped assistant frames/history retain authenticated resource handles. Scoped user input carries a separate authenticated-resources presentation memo, including injected steer messages, preserving user history semantics and preventing public URL minting. No user knowledge grant or assistant source routing is synthesized. |
| Database/Redis race | The stores do not share a transaction. Consumer proof checks remain mandatory even after producer checks; a terminal database seal makes any buffered tail unavailable. |

Actual PASS receipt linux-scoped-stream-resource-final covers session handler, storage URL and service targeted tests, including five document fanout tests and nine embedding identity tests. The subsequent title/steer/read-error fixes passed their targeted run, linux-scoped-stream-review-final (handler and storage URL packages). The full integrated nine-package run linux-integrated-stream-document-full is still pending and captures the preceding source snapshot. Each runner receipt includes exact archived source hashes; later changes are not certified by an earlier run.

CI failures downloaded into ci-followup include stale-role test fixtures (corrected in 26dadee7e), backend lint issues being corrected separately, and three frontend steer interaction tests that asserted before asynchronous scope admission. The latter tests now wait for the admission microtasks before simulating delivery; ci-steer-async-final passes 15 tests. The initial failed run is retained in ci-steer-async-fix.

Real backend/browser/model A/B/C/D acceptance, final CI, merge and deployment remain required. Component browser screenshots and unit tests are not live acceptance. No production recommendation has been issued.
