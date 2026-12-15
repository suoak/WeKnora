# Message-bound source access integration

The Web source UI now uses session/message/document-bound routes for scoped
answers. Metadata, chunks, previews, original downloads and inline image bytes
all reauthorize the complete persisted server evidence closure. Client IDs and
the public `knowledge_scope_bound` presentation marker never grant access.
Original download additionally checks the user's actual role in the source
workspace; an administrator role in the conversation workspace does not grant
original download rights in another workspace.

Scoped citation hover and newly rendered inline images bypass persistent content
caches. Preview instances are destroyed when the source drawer closes, and a new
open performs a fresh authorized request. Failed source authorization clears
the content and locators instead of falling back to legacy cross-tenant routes.
Already displayed bytes cannot be retroactively removed from a user's memory;
new requests and server model-context reuse require fresh proof.

Actual backend evidence:

- `linux-document-sources/linux-result.json`: failed compilation due to an
  invalid role constant; retained as a failed attempt.
- `linux-document-sources-final/linux-result.json`: PASS after using the actual
  Contributor role. Tests cover metadata, enabled chunks, previews, original
  download role checks, forged targets, revoked membership and unchanged Caller.
- `linux-source-ui-integration/linux-result.json`: PASS for source authorization,
  message body checks and handler admission/provider/VLM integration. The receipt
  contains the manifest digest and hashes of the bytes actually archived/tested.

Frontend targeted tests passed 60/60 and `vue-tsc --build` passed. Production
build passed with 6,956 modules and process exit 0; bundle size warnings remain.
Logs, command and changed frontend hashes are in `source-ui-validation/`.
Existing browser component screenshots use mocked auth/catalog;
they are not acceptance evidence for live source routes or model-backed QA.

## Activation and rollback

Scoped HTTP QA defaults to disabled. Isolated acceptance enables
`KNOWHUB_WEB_KNOWLEDGE_SCOPE_ENABLED=true` at process startup; all other values
keep admission disabled. The flag is server configuration, never request input.
The default remains disabled until the live acceptance matrix passes.

Rollback must disable new scoped admission while keeping message/history/source
reauthorization code deployed. Reverting to an older binary that does not
recognize scoped history could replay answers without their source proof.
Personal MCP policy and legacy nil-scope QA remain separate from activation.

## Pending stream evidence

Internal optional service/repository capabilities provide a content-free stream
authorization projection and atomic pending proof updates. Proof grows only by
adding exact document/KB/workspace/version bindings. Partial message saves cannot
erase the shared closure. Interruption clears proof and seals the row completed,
so a late producer cannot reestablish replay authority. These APIs do not expose
a new client proof-writing endpoint. SSE append/reconnect integration and live
concurrent browser acceptance remain separate gates; API tests alone do not
establish that reconnection is complete.

Actual stream API evidence:

- `database-stream-proof-concurrency/postgres-result.json`: PASS on the updated
  canonicalization snapshot. PostgreSQL executes twelve concurrent producer
  updates racing terminal clearing across database connections; the final row
  remains completed with no verified evidence. SQLite runs the serial boundary
  cases. The disposable task-owned container was removed.

- `database-stream-proof/postgres-result.json`: PASS for actual PostgreSQL 17
  and SQLite pending proof extension, shrink/version conflict denial, stale
  partial saves, terminal clearing and late producer denial. The task-owned
  disposable PostgreSQL container was removed. Source hashes identify this
  tested snapshot, before the later valid zero-timestamp compatibility change.
- `linux-stream-proof-complete/linux-result.json`: PASS for the canonical binding
  test, service metadata projection/live inactive-user denial and repository
  proof boundary after the compatibility change. Its PostgreSQL subtest is
  explicitly skipped without a DSN; the actual PG run is the separate receipt.
- `linux-stream-proof-service/`, `linux-stream-proof-service-final/`, and
  `linux-stream-proof-service-validated/` retain failed attempts: missing
  `GetIMPlatform` fixture method, rejection of a valid legacy zero timestamp,
  and a missing persisted scope memo in the fixture respectively. These are
  not counted as passing. A local types-test attempt also failed native linking
  without the required Windows `-lssp`; final types validation ran on Linux.
