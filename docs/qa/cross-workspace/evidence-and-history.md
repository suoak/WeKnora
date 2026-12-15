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
Pure legacy sessions retain their previous behavior. Scoped answer bodies use
fresh Web membership and complete source checks on history HTTP reads; a
failure removes derived content while preserving row identity and pagination.
Legacy conversation search excludes scoped answer rows before keyword matching and
cannot reintroduce scoped answers through partner expansion. Scoped follow-up
suggestion generation/cache reads remain disabled until they carry the same
proof. Source routes still require integrated verification.

User-authored queries retain their existing session ownership semantics; they
do not become knowledge evidence. Unverified assistant answers, tool results
and stored retrieval prompts cannot be replayed into a strict model context.
MySQL metadata predicates are implemented but have not been exercised on an
actual MySQL instance; SQLite and PostgreSQL are the tested database backends.

Strict Web tool registration and execution both admit only reviewed knowledge
read tools, SQL/CSV/XLSX analysis, Wiki reading and the existing public Web
search/fetch tools. Persistent sandbox file/shell tools, memory/todo history,
unverified external MCP output and mutation tools are unavailable in this mode
until they carry enforceable source provenance. This prevents old workspace
files from reintroducing revoked document content. The legacy API and Personal
MCP tool policies are unchanged. `linux-tool-read-boundary/linux-result.json`
records passing denial-before-execution, registration and legacy compatibility
tests; it does not certify a provenance-aware persistent sandbox implementation.

Actual evidence, each limited to its recorded source hashes:

| Receipt | Result and limits |
| --- | --- |
| `linux-full-evidence/linux-result.json` | PASS: source snapshots, revocation and targeted strict retrieval/tool tests. |
| `database-history-proof/postgres-result.json` | PASS: SQLite and actual disposable PostgreSQL history markers, memberships and document prefilters. No skipped database subtest. |
| `linux-full-services/linux-result.json` | FAIL overall: service packages, handler and router passed; tool ensurepip failed due to missing image dependency. |
| `linux-tool-image/image-result.json` | Task image adds venv and uv without changing the shared base image. |
| `linux-tools-full/linux-result.json` | PASS: full tools package, including actual ensurepip and uv executions in the prepared task image. |
| `ui-component-root/result.json` | PASS: five real browser component screenshots using mocked auth/catalog APIs; live backend acceptance is false. |
| `database-history-search/postgres-result.json` | PASS: SQLite and PostgreSQL exclude scoped bodies from legacy keyword retrieval. |
| `linux-message-body/linux-result.json` | FAIL: the test supplied a detached QA-admission context instead of a fresh history HTTP context; the fail-closed result was correct. |
| `linux-message-body-final/linux-result.json` | PASS: corrected HTTP context plus an explicit detached-context denial assertion. |
| `linux-history-search-final/linux-result.json` | PASS: targeted history/message search and body regression on Linux. PostgreSQL-only tests skipped without a DSN here are covered by the separate actual database receipt. |
| `linux-scoped-suggestions/linux-result.json` | PASS: scoped follow-up requests stop before cache/model access; message-body and legacy search regression also passed. |

These receipts do not prove live A/B/C/D application acceptance, final CI,
accuracy or performance targets. Scoped HTTP QA remains disabled until the
remaining integration gates are met. No production release is recommended.
