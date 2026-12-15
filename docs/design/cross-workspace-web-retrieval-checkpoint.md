# Web retrieval integration checkpoint

This branch is an incomplete integration and is not approved for deployment.

The new server-owned Web knowledge read scope narrows live workspace grants
to the intersection of agent configuration, explicit targets and KB/document
policy. Its document selection distinguishes inherited access, explicit IDs and
DENY_ALL. The optional policy collaborator is an injection seam, not an enabled
enterprise document permission implementation or a client-selectable policy.

Retrieval groups by actual KB owner. It keeps Caller and chat model ownership
separate, constrains SQL/vector inputs, verifies retrieved source closures and
checks live grants before model input and streamed output. Parent/neighbor chunk
ID reads constrain document permissions and enabled state in SQL. Wiki readers
reuse persisted source seals and current source verification; structural pages
without attributable sources are withheld. Partial knowledge search failures
invalidate the round instead of allowing an apparently complete model answer.

Personal MCP authorization selection and Portal grants are unchanged by these
Web-only context branches. Final MCP regression must run on the final integration.

Verified at this checkpoint:

- Workspace membership and document SQL prefilter tests passed on disposable
  PostgreSQL 17 and SQLite; see the dated receipts in
  `docs/qa/cross-workspace/database-document-filter/`.
- Windows types/access tests passed before the latest coverage-failure test was
  added; the final source still requires an uncached rerun.
- Integrated frontend scope/shared-agent tests passed 14/14. The worker separately
  reported 48/48 targeted frontend tests. These are not live backend acceptance.
- Windows service tests failed at DuckDB native linking. They did not run.
- Browser component verification currently fails during Vite dependency startup;
  no successful screenshot or live backend acceptance is claimed.

HTTP/catalog admission and the matching server-proof guard are now integrated.
The SQL tool independently executes each verified owner workspace with explicit
document IDs; its new A/B/D, document ACL and revocation test passed in Linux.
Graph nodes require their complete source chunk set, while unproven relation
edges are withheld because the existing relation schema has no source IDs.
The first Linux core run found fixture indexing defaults missing; the next runs
also exposed missing builtin startup configuration and the runner's omission of
the generated docs Go package. Both fixture/runner issues have been corrected;
one integrated Linux targeted run passed across types, tools, access, services,
QA handlers and router. Its receipt is in
`docs/qa/cross-workspace/linux-tool-integration/`. A subsequent graph target
selection refinement still requires rerun. The failure outputs are retained.

Blocking follow-up work includes graph relation provenance, source file
and citation image authorization, revoked historical evidence across every API,
the independent rerank-path fixes, final CI, live A/B/C/D browser acceptance and
performance/recall measurement. Do not activate scoped retrieval or merge the
complete feature until these gates pass. Foundation PR #635 is a separate,
non-activating change and has its own CI/review evidence.
