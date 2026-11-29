# F002 bounded document query: source findings and design constraints

The actual main7ec receipt currently establishes `document_read/unknown` for
the retained nonempty-query call. The 1,000-chunk guard is a strong candidate,
not a measured per-call gate yet. Database aggregates are not a substitute for
the actual repository result length: exact-publication GORM callbacks can further
restrict rows by manifest/generation. Gate replay D preserves the original failure
and records actual `len(chunks)` and exact-context flags if that guard is reached.

`internal/mcpserver/personal.go` selects `ReadDocumentPage` only when `query` is
empty. With a nonempty query, `PortalMCPKnowledge.ReadDocument` in
`internal/application/service/portal_mcp.go` resolves the live document grant,
checks metadata/source, loads `ListChunksByKnowledgeID`, rejects more than 1,000
rows, validates and sanitizes chunks, and revalidates target/publication. Only then
does the handler run Go `strings.ToLower` / `strings.Contains`, add the immediately
preceding/following returned text rows, and apply output offset/limit. Therefore
the existing output limit does not bound the body read for this original call.

The reusable bounded primitive is `ListReadableTextPage` in
`internal/application/repository/chunk_readable_page.go`. It binds tenant/document/KB,
selects undeleted enabled text of any index status, orders by `(chunk_index,id)`,
caps limit at 100 and brackets exact published/worker reads with existing proof.
`PortalMCPKnowledge.ReadDocumentPage` already validates canonical row identity,
sanitizes, and performs fresh target and publication validation before returning.
UI-oriented `ListPagedChunksByKnowledgeID` has different status/default search
semantics. Existing index-neighbor helpers do not establish adjacency in this
canonical enabled-text sequence, especially for duplicate indices or gaps.

Raw SQL `ILIKE`, `lower` or `strpos` is not equivalent to the original predicate.
Sanitization can introduce markers or join text, and PostgreSQL case folding is
not Go Unicode `ToLower`. Neither a raw DB match nor absence proves a sanitized
literal match or absence. An exact prefilter must be proven a superset through
all projection and Unicode cases, then use the original Go post-filter. No such
useful prefilter has been established here.

Root's parameterized aggregates found 99,739 undeleted text rows and about 71.4 MB
of content. A raw, unsanitized query matched one row at stable-order position
76,676. These are feasibility measurements only, without exported bodies or IDs.
A 1,000-row continuation could require 77 calls before that raw candidate; it
cannot be presented as a practical improvement for the retained question. A
conservative identity-partition trial treating any `[ ! % & : / \\` marker or
oversized content as fallback placed all 99,739 rows in fallback. That proposed
superset has no pruning benefit and will not be implemented.

An exact streaming design could scan bounded canonical pages, sanitize and apply
the original Go literal predicate, retain the previous row plus one pending next
row for adjacency, and return an explicit continuation with `partial=true`,
`total_known=false` and a lower bound until end-of-document. Every page and selected
output would require fresh live source/target/canonical checks. A continuation
must bind authority and document version and fail on change; an old cursor cannot
carry authorization. Small completed documents could preserve current outputs.
This requires an explicit response/API semantic change and does not solve F002's
77-call feasibility constraint. It is not being implemented.

The useful next experiment after D is a separate operator-only explicit-document
indexed-query candidate path: use the existing index with a strict granted-document
filter, read each candidate canonically, apply original sanitized Go literal
matching, obtain adjacent enabled-text rows in stable `(chunk_index,id)` order,
and run fresh source/publication and target checks before any output. Candidate
misses, indexing state and tokenization make coverage unknown. Such a response
must say `candidate_coverage=unknown`, `partial=true`, and `total_known=false`;
it cannot claim full literal-match equivalence or a zero-match answer. Original
arguments must remain in the retained comparison. A complete protocol/quality A/B
would be needed before adopting this as product behavior. No index rebuild,
XLSX reparse, scope/TopK reduction, enlarged cap or timeout-only fix is proposed.

The current D package does none of these product changes. It first establishes
the actual unchanged failing gate, because the existing `document_read/unknown`
receipt alone cannot prove that the 1,000 guard was the only failure.
