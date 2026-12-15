# Authorized query-vector reuse

Strict multi-KB search first verifies the primary KB and every target's actual
owner against the admitted Web read scope. Only then does it resolve model
identities. Compatible identities share a query vector within that call;
unresolved identities, different credentials, gateway URLs, routing headers or
vector spaces remain separate. Each retrieval branch receives a copied vector.
The authenticated Caller and session/model ownership context are preserved.

The identity key reuses the existing opaque embedding configuration identity.
The cache is local to the query and is never shared with another caller or
Personal MCP request. A supplied vector can seed only the resolved primary
vector space. Non-vector KBs and disabled-vector searches do not call embedding.
One deadline covers authorization, identity lookup, embedding and bounded
four-branch retrieval. Any branch failure invalidates complete coverage.

Implementation originated in worker checkpoint `5c6de7329`, integrated as
`c7968ca0f`. The coordinator independently reviewed it and moved the deadline
ahead of identity resolution, with an assertion that metadata lookups carry it.

Actual validation:

- `linux-web-embedding/`: PASS for the worker's nine `TestWebEmbeddingScope*`
  tests. No Windows service build/test succeeded; those attempts are not
  counted as validation.
- `linux-web-embedding-final/`: PASS after the deadline review change, including
  scope/target integration. Cases verify one embedding call for three compatible
  KBs, separate credentials/URL/header identities, forged target rejection before
  model calls, supplied-vector boundaries, unresolved identities, fail-closed
  embedding failures, no-vector behavior and branch vector copying.

These tests use recording model/retrieval adapters. Call counts are measured in
those tests; they are not real gateway latency, corpus recall or live multi-index
acceptance measurements. Two distinct real gateway embedding routes have been
probed separately by the environment worker, but actual ingestion/search and
accuracy/performance acceptance remain required.
