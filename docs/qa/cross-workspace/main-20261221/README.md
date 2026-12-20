# Incremental main validation, 2026-12-21

Target: `7bd5cbb1afc6e9c3d4c8e31518f14f5bb14f68db`.
Previously accepted application: `b262dc10fa80f4288d8e9d7c1eb5ae425c7fb6ec`.

Independent read-only review completed on the exact target, with no concrete
regression found in workspace admission, evidence closure, graph closure, or
rollout-disabled catalog handling. Reviewer task `task_8e1ebd6aefb5`, dispatch
`ctx_61a30d7336f8`, configured model `deepseek-v4.1-flash`; upstream routing was
not independently observable. Static review does not establish runtime acceptance.

The Linux access/session regression uses an immutable Git archive of the target
via `cross_workspace_linux_test.py --source-ref`, preserving the local working
branch. The corrected exact-blob regression belongs in `access-session-exact-blobs/`;
inspect its actual status before drawing a test conclusion.

The initial attempt could not reuse its old Go cache and stopped during remote
cache preflight, before archive upload or tests. This environment failure is
retained in `cache-preflight-failure.json`; the next attempt uses its own cache.

Independent helper review subsequently detected `core.autocrlf=true` converting
808 checked text files in the first Git archive, despite the sampled Go files
remaining LF. The `access-session-fresh-cache/` run is diagnostic only and does
not certify exact commit bytes. The helper was corrected to invoke
`git -c core.autocrlf=false archive`. Corrected byte parity is independently
checked before accepting the repeat run; this finding and the first run remain
preserved, rather than being relabeled as exact-source acceptance.

The new main includes schema migrations 003068–003073. This continuation does
not activate these migrations, replace the existing acceptance stack, or make
model calls. The earlier final acceptance remains specific to its recorded
application version. Latest-main full live QA/browser/migration acceptance is
not certified by this incremental review and package regression.

## Completed regression

Exact-source Linux regression PASS: 62 top-level tests passed, including all 8 A1 tests. Both access and session packages passed. Required catalog, evidence, graph, membership-refresh, resource-revocation and SSE proof/reconnect markers were independently checked in the actual test output. See `result.json` and `access-session-exact-blobs/`. No app/database mutation or model call occurred.
