# Source, proof and cache review dispositions

Independent read-only review: dispatch `ctx_fcf4f4b831ff`, configured model
`deepseek-v4.1-flash` (provider internals unverified). Reviewer did not edit,
build or run tests. Coordinator fixes are a different model's implementation.

| Finding | Disposition |
| --- | --- |
| Owner storage failure can fall back to the process global backend | Strict Web originals and message source bytes now require successful owner-scoped resolver selection. Legacy fallback is unchanged outside scoped Web. Tests reject backend failure before the global file service opens. |
| Source file execution tenant changes but storage TenantInfo stays on conversation owner | Bind freshly loaded actual source-tenant storage metadata only in the file child context. Tests preserve original Caller and parent context while B storage is selected. Wrong-tenant physical paths/resources are denied. |
| Source byte route lacked the same live per-read guard as document preview | Reauthorize the full closure into a strict read context and wrap every file read/seek. A test revokes the user inside storage Read and verifies the returned source bytes are discarded before reaching the response. Existing exact/legacy source preflight guards remain. |
| Ordinary completion can set verified=true without a provider snapshot | Reject nil incoming evidence on verified completion. Non-nil empty snapshots remain valid for proven source-free turns. Atomic pending proof writes, monotonic closure and terminal sealing remain required for reconnect. |
| Display reference metadata can omit owner/version | The mandatory full evidence closure already carries exact owner/version and is live checked before historical replay; reference document/KB identity must belong to that closure. Omitted display metadata does not add authority. Both authorizers now share one checker that also rejects any declared owner/version contradicting the full closure, including nested citations. Tests preserve valid metadata-less display references only alongside a matching full closure, reject absent closure and contradicting fields. This is a defense-in-depth tightening, not evidence of a reproduced unauthorized read. |
| Caller role can be stale after demotion | Resolver now rejects a role differing from the live current membership; it never rewrites Caller. Tests cover a current workspace excluded from the selected search spaces, fresh authentication after demotion, and changed source-space role invalidating an in-flight grant. |
| Resource-card click and logout may reuse stale sourceURL-only blobs | Worker checkpoint a7436ca21 integrated as 9bb7ae8ff: exact request/credential/message keys, generation invalidation, abort/revoke on logout and fresh scoped card authorization. Combined 78 tests, typecheck and production build passed; real Edge DOM tests passed four switch/revoke/logout cases with mocked source APIs. Independent follow-up ctx_c384909f8194 found no concrete bypass in the bounded source/cache fixes; live backend acceptance remains pending. |

Actual updated targeted validation is in
`linux-source-review-fixes/linux-result.json` (PASS across access, service,
repository, router and handler). Initial source-storage attempts failed because
the recording KB fixture lacked GetKnowledgeBaseByID; those failed receipts are
retained. `linux-source-owner-role` and `linux-strict-source-backend` also passed
on their recorded preceding snapshots.

Full `--run .` regression in `linux-full-source-stream-regression/` passed all
seven packages (types, access, repository, service, session handler, router,
Personal MCP) on the pre-embedding/pre-storage-review snapshot. The service
package took 553 seconds. Later embedding and review fixes have separate targeted
receipts; this is not a claim that the full run tested the later source bytes.

Limits: full document ACL resource serving retains the pre-existing uncertified
resource HOLD. Mock policy narrowing is supported by the Web scope, but enabling
all existing document-ACL resource paths requires their separate certification.
Scoped SSE integration and targeted regression are recorded in scoped-stream-review-20261215.md. Final CI, real model/browser/database acceptance and
final deployment remain outstanding. No production release recommendation.
