# Full source evidence and history boundaries

An answer can depend on a document it does not cite. The strict Web read scope
therefore snapshots every observed source, including Wiki source closure and
reauthorized history, before final persistence. The snapshot contains document,
KB and workspace IDs plus the observed document update time; it contains no
document body, storage URL or credential. Missing proof and a server-verified
empty closure have different meanings. Replay must check the full closure,
not the model's displayed citation subset.

Session metadata detects any scoped turn before loading or writing legacy
compaction checkpoints. Scoped rounds skip the legacy transcript-search tool
because that index cannot yet prefilter by the complete source closure.
Pure legacy sessions retain their previous behavior. Handler persistence,
message-body reads and source routes still require integrated verification.

Actual evidence, each limited to its recorded source hashes:

| Receipt | Result and limits |
| --- | --- |
| `linux-full-evidence/linux-result.json` | PASS: source snapshots, revocation and targeted strict retrieval/tool tests. |
| `database-history-proof/postgres-result.json` | PASS: SQLite and actual disposable PostgreSQL history markers, memberships and document prefilters. No skipped database subtest. |
| `linux-full-services/linux-result.json` | FAIL overall: service packages, handler and router passed; tool ensurepip failed due to missing image dependency. |
| `linux-tool-image/image-result.json` | Task image adds venv and uv without changing the shared base image. |
| `linux-tools-full/linux-result.json` | PASS: full tools package, including actual ensurepip and uv executions in the prepared task image. |
| `ui-component-root/result.json` | PASS: five real browser component screenshots using mocked auth/catalog APIs; live backend acceptance is false. |

These receipts do not prove live A/B/C/D application acceptance, final CI,
accuracy or performance targets. Scoped HTTP QA remains disabled until the
remaining integration gates are met. No production release is recommended.
