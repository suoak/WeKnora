# Isolated live HTTP acceptance checkpoint

App and frontend run on the pinned test host, loopback ports 39880/39881, in project knowhub-cross-space-live-qa-bc3361b2. Both images were built from bc3361b2f; exact image and binary hashes are in ../acceptance-ui-image-resume/result.json. This uses a new Go binary plus current config/migrations/scripts on an existing test runtime dependency image; it is an acceptance build, not the final production release recipe. Existing services, Python MCP and port8443 were not changed.

The frontend initially failed at the SheetJS CDN TLS connection. The retry admitted only the already-cached original tarball whose SHA-512 exactly matches package-lock.json; npm installed with integrity checks and normal TLS validation. No lockfile changes or certificate-check bypass were used. Previous failures remain recorded.

The staging generator initially failed before remote execution because newline escapes were consumed by an outer f-string. A raw f-string and compile-before-execute check fixed it. Real startup then completed and /health returned200. A real bootstrap-email administrator was created through registration plus the existing startup hook; the ordinary subject was separately registered and explicitly verified to be neither system administrator nor all-tenant user. No synthetic caller roles or memberships were used.

A10001 is the subject's actual personal home space, B10002/C10003/D10004 belong to the administrator; only B and C were granted to the subject. This avoids an extra personal space contaminating the expected A/B/C set. The catalog returned exactly ABC and no D metadata.

Command: python scripts/ci/web_workspace_live_boundaries.py --manifest docs/qa/cross-workspace/live-runtime-coordinator/stack-manifest.json --output docs/qa/cross-workspace/live-runtime-coordinator/boundary-result.json

The nine live HTTP assertions passed: exact ABC catalog, forged D selection403, empty selected400, new D grant visible, revoked D old token401, reauthenticated D selection403, revoked B old token401, reauthenticated catalogAC plus B selection403, and restoration to exactABC. Existing membership revocation invalidates the subject's JWT globally; the first test incorrectly expected its old token to remain usable. That failure is preserved in boundary-initial-failure.json, and the test now verifies401 then logs in normally. The leftover initial test session was removed through its authenticated owner API.

Actor credentials and tokens exist only in the private remote fixture state file (0600 under the task's0700 directory); they are deliberately absent from this repository and receipts. The model-seeding task must load them into memory and only return sanitized model IDs/metadata.

This checkpoint verifies real authenticated HTTP admission and membership behavior. It does not certify Portal-public document isolation, actual knowledge answers, retrieval accuracy/performance, source downloads/images, historical evidence revocation, Wiki/SQL tools, browser conversations or Personal MCP live queries. Those remain explicit pre-merge acceptance gates. Later source formatting and test harness changes do not change the deployed app's recorded source SHA. Final acceptance must be repeated on unified main after merges.


The first real scoped RAG model conversation passed in qa-smoke/result.json: HTTP200 SSE, nonempty actual model answer, no error event, and a completed answer returned through fresh history authorization with knowledge_scope_bound. A separate real completed-stream replay with resource_urls=public returned the identical answer and no error (qa-smoke/replay.json). This is pipeline/history/replay liveness, not source recall. The reusable web_workspace_qa_smoke.py now includes both executed steps for final-main reruns; no new model call was made solely to repeat the already successful replay.
