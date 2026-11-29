# Credential-free exact-de5 protocol review

Only a test file is added to internal/mcpserver. Every production wrapper,
transport option, admission, policy, timeout, dependency pin and global config
is unchanged. No original Q01/Q04 question, Gold, credential, application graph,
DB, provider or local/external listener is used. NewRecorder/ServeHTTP calls stay
in-process. Combined synthetic request/response bytes are capped128KiB.

The24 matrix cases use actual mcp-go0.52 stateless transport, observeHTTP plus
observeTool/memory sink, and personalRPCResponse. Two concurrent first tools/call
requests follow two initialize calls. Supported versions2024-11-05,2025-03-26,
2025-06-18,2025-11-25 combine with numeric0/1, strings, numeric0 versus string"0",
and JSON versus controlled real notification-SSE. IDs must round-trip with their
types, one final response per request, two usage Begin/Record, actual maximum
concurrency2 and complete drain. Handler delays are5ms.

Stateless initialize data is not persisted to the next ephemeral POST session.
The controlled-progress fixture explicitly initializes that test session before
calling the dependency's real SendNotificationToClient. It exercises SSE writer
plumbing; it does not claim normal Personal handlers emit progress or reproduce
an actual CLI exchange. Successful in-process responses do not establish TCP,
TLS, proxy, client parsing, production volume or durable usage sink equivalence.

Two separate cancellation fixtures control Store order for same numeric0 and
numeric0/string"0" requests, then send a synthetic cancellation0. The current
source predicts the second overwritten key is cancelled while the first remains
live until explicitly released; both requests must drain. These are isolated
dependency cancellation-map observations, never an attribution of production70s
timeouts, missing final results, or a change to authorization semantics.

First Windows focused attempt hit its external60s command bound before producing
any test JSON event; original empty log/receipt are preserved privately. The
subsequent separately authorized compile180s/test60s attempt reached the180s
compile bound with an empty log and no executable; its exact owned process tree
was stopped. The test binary was never run: PASS0/FAIL0/SKIP0, execution NOT RUN.
Neither attempt produced a linker diagnostic, so DuckDB is not a proven cause.
The existing registered personal-rank-comparison workflow path is repurposed
on this local branch for review, not pushed or dispatched. It
uses no DB service/secret/model and runs only these synthetic tests with race.
The Go runtime test timeout stays60s; compilation may precede test startup.

No live trace has been paired reliably with the two failed CLI cases. A static
cancel-key collision or synthetic confirmation would not establish that a
cancel frame occurred in either original failed call. No timeout/permission/
global config or production code fix is proposed by this package.
