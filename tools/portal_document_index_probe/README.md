# E: explicit-document indexed-query experiment (review only)

Base: exact `7ec46cacf22c814eecbfd478c0b6c09fbda045ef`. Every new Go file is
excluded unless built with `portal_document_index_probe`; default application
source is unchanged. D's unchanged-error observation package and A/B/C are not
modified. This E package has not been compiled, run against data, pushed or
deployed. Root review precedes any CI/artifact or live fixture.

The retained D read_document call actually reached `read_full_chunk_cap` with
99,739 rows and no exact-published context, taking 27.497s and 199,641 acknowledged
other driver calls (plus the expected RO maintenance failure), with no pool wait.
This proves that gate for that D execution. It does not classify historical
failures or establish full production network/background equivalence.

## Intended experiment and honest response

Forward the original `knowledge_id`, nonempty `query`, `offset` and `limit` from
protected stdin through the actual MCP route. No document ID, Gold answer, query
word or source text is embedded in implementation or harness. First establish the
normal complete authenticated 71-KB scope. The request itself names the document;
the experiment does not replace the global corpus with a subset or rebuild BM25.

Use current keyword index candidates within that one granted document, then the
original `SanitizePortalText` + Go `ToLower`/`Contains` literal predicate. This
does not prove full literal coverage: tokenization, index state, TopK and the
payload ceiling can omit candidates. Every successful result says:

```json
{"status":"partial","partial":true,"candidate_coverage":"unknown",
 "total_known":false,"total":null,"total_lower_bound":0,
 "offset_basis":"verified_candidate_context_rows"}
```

The lower bound is the size of the verified union of candidate literal matches
and their adjacent enabled-text rows before output paging. It is not an exact
match count. A zero-row response remains partial/unknown, not proof of absence.
Pagination addresses that verified candidate context only. This is an explicit
operator response semantic change, not a product-compatible full-scan replacement.
Whether the retained raw match near position 76,676 is found is still untested.

## Files and authority flow

- `service/portal_document_index_probe.go`: `ReadDocumentIndexedQuery` validates
  arguments, calls normal `ResolveDocument`, checks metadata and live target,
  requires keyword capability and the actual PostgreSQL engine, then binds the
  document's published/source context before retrieval. No Embed, LLM or consumer
  invocation is introduced. Fresh source checks and final target/publication
  checks occur even for an empty candidate/output set.
- `repository/portal_document_index_probe.go`: tag-only concrete chunk-reader
  capability `ReadDocumentIndexProbeRows(ctx,tenant,doc,kb,anchor,neighbors,bytes)`.
  Both canonical reads and adjacency are scoped by tenant+document+KB. Neighbor
  mode selects enabled undeleted text rows immediately before/after the current
  anchor by `(chunk_index,id)`; duplicate indices and gaps are handled by this
  stable order. It never filters index_status. Failed/processing neighbors are
  readable if their canonical text is otherwise valid. No existing indexed-only
  Neighbors helper is reused.
- `mcpserver/personal_document_index_probe.go`: the private process context marker
  routes only the existing nonempty-query branch to E. A header or input argument
  cannot create the marker or a grant. Normal `personalJSON`, output redaction,
  error boundary, HTTP usage envelope and outer realtime scope guards remain.
- `router/portal_document_index_probe_test.go` and the tag-only persisted-source
  binder: independent E harness copied from reviewed D, without D gate observer.
  UID/GID1000, exact source guard, original arguments, protected input, same
  RO DSN/two existing RO mount bindings and complete scope preflight remain.

`GuardPortalRetrieval` in access/portal_mcp.go preserves explicit KnowledgeIDs in
its public/private-snapshot branches. Its legacy private branch uses the allow-set
intersection. E additionally asserts exactly one expected document and KB after
the guard, failing closed otherwise; the real driver invokes the guard again.
`retrievePublishedPortalDocuments` is deliberately not called: its ordinary/personal
partition can rebuild KnowledgeIDs from the entire target, widening this explicit
document request. E instead binds this document's published context, uses the same
guarded actual engine directly, and checks exact source proof afterwards.

Every candidate must be a ChunkSourceType for the exact document/KB with source_id
equal to chunk_id. Every canonical reread must retain tenant/document/KB identity,
enabled undeleted text type, and exact raw content equality to the candidate.
Literal matching occurs only after sanitization, never raw ILIKE. Neighbors are
read only for matches, validated and deduplicated, then selected canonical rows
are reread with fresh source contexts before output. Position/content changes,
missing rows, source failures or revocation withhold the entire result. Final
fresh target/publication/source checks remain; no source/context grants are reused
as authorization across those boundaries. The unchanged outer MCP guard runs too.

## Fixed payload budgets and overlay changes

`prepare_overlay.py` verifies the working files equal the pinned Git blobs. It
generates exactly two private Go overlays with an explicit manifest:

1. `personal.go`: add an operator-marker branch immediately before the original
   nonempty-query full-read call. The empty-query page path and original fallback
   remain byte-for-byte. An overlay-only compiled-base symbol prevents a tagged
   binary silently omitting the branch/projection overlay.
2. PostgreSQL `portal_scope.go`: change only canonical content projection to a
   CASE expression returning NULL above 83,886 bytes per candidate. With the
   unchanged 100 candidate TopK this caps candidate body projection at 8,388,600
   bytes. Overflow cannot produce truncated successful text: canonical identity/
   exact raw-content equality or driver NULL scan failure rejects it. It does not
   filter out and backfill a different candidate. Authority WHERE, index canonical
   predicate, scoring, ordering and TopK remain byte-for-byte unchanged. These
   overlays exist only in E's process; ordinary APP/D binaries are unaffected.

An additional 8MiB application budget accounts for received candidate bodies,
canonical rereads, neighbor reads and sanitized copies cumulatively. Each repo
read first loads at most three content lengths/IDs/positions. If their aggregate
cannot fit, it denies without content transfer; each body WHERE restricts content
length to the budgeted header length, so concurrent growth cannot overrun it.
Only required canonical fields are selected, excluding SourceContent, metadata,
locators and other potentially huge payloads. Oversized/missing/changed rows deny
instead of skipping a neighbor or silently truncating text. Sanitizer's 2MiB raw
chunk cap remains. The service rejects serialized result over 1MiB; the MCP bridge
also checks the actual sanitized ToolResult including duplicated structured content,
reserving 4KiB for the controlled fixed-ID RPC envelope. These caps are disclosed
experiment bounds, not a claim of preserving every full-scan match.

The candidate projection ceiling limits transferred body bytes, not the database's
internal ParadeDB scan, global IDF work or canonical predicate evaluation. Runtime
CPU, SQL timing, memory and candidate coverage still need the controlled real
pilot. Fresh document versions can still scan chunk revision metadata; this
prototype targets the all-body/per-row callback materialization observed in D,
not every cost of the existing proof chain.

## Local checks and proposed later validation

Executed: three Python static overlay checks, golines/gofumpt, and diff checks.
No Go compilation/tests or network operations occurred. Tagged Go tests are
written for exact doc/KB filtering, wrong principal/key, foreign/non-chunk source,
stale index versus canonical, disabled/nontext anchors, tied-order neighbors with
failed/processing index states, source-proof loss, mid-boundary revocation/content
mutation, raw/repo/output byte limits and truthful partial/unknown empty results.
They are not yet executed and may need normal CI fixes after root review.

Proposed Linux validation after review, not run here:

```text
python tools/portal_document_index_probe/prepare_overlay.py --worktree <E> --outdir <private-overlay>
python tools/portal_document_index_probe/test_prepare_overlay.py
go test -overlay <private-overlay>/overlay.json -tags portal_document_index_probe ./internal/application/repository ./internal/application/service -run '^TestDocumentIndexProbe' -race
go test -overlay <private-overlay>/overlay.json -tags portal_document_index_probe ./internal/router -run '^TestControlled(ReadPath|PortalDocumentIndexProbe)' -race
```

The live harness skips unless deliberately enabled and needs private stdin.
It prints only safe status/count/coverage flags, fixed diagnostics, response SHA256,
and count/pool metrics, never text, query, IDs, SQL or errors. Successful output
must stay partial with unknown coverage/total. Runtime/compiled operator identity
still needs the separate exact CI artifact receipt.

The D harness limitations remain: httptest has no TCP/TLS/nginx, durable usage
delivery/background workers are absent, the real HTTP usage wrapper uses a memory
sink, and embedding pool size differs (unused by this probe). This can establish
evidence availability in an explicitly incomplete operator query path. It cannot
prove full literal-search equivalence, repair historical failures, or satisfy the
unchanged three-arm full quality/ranking gate by itself. Nothing is merged,
default-enabled, deployed, parsed, reindexed or written to the database.
