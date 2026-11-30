> **OPS ONLY / DO NOT MERGE. No production activation.**

# N: first-observed grep candidate diagnostic (local review packet)

Base: `de5c031724e0b8679d28dd0af5993a30e8b2e900`.
The historical worktree path contains `candidate-M`; the packet is **N**, independent of transaction foundation M.

This is source-only service-fixture preparation, not a production change or a reproduced production cause. No remote, MCP, external/live DB, DPAPI, model, hold, push or CI action was performed. The service fixture uses an actual isolated temporary FILE-backed SQLite database if executed; it must not be described as zero-DB execution.

`overlay.py` maps exactly two unmodified de5 files: service `portal_mcp.go` and `portal_search_batch.go`. It inserts observation calls inside existing failure branches, and once after a split backend call only when its already returned error is nonnil. Its inverse restores each original source exactly (normalized line endings); fixed occurrence counts fail closed. All original callees, if predicates, return expressions, error identities, scopes, retries, timeouts, partial reducers, TopK and fanout remain present. The default build excludes all three tagged Go files; no public activation path exists.

`portal_grep_candidate_diag.go` is compiled only with `portal_grep_candidate_diag`. A sink is attached only by trusted Go code. No sink means an immediate return, before error inspection. The sink owns a mutex, a fixed-size counter array and one first event. Events contain private numeric enums only: branch, context status, error kind, and a closed SQLSTATE enum. It never calls `Error()` or stores an error, SQL, input, identity, text, message or arbitrary label. Only direct `*pgconn.PgError.Code` and directly equal known-comparable standard sentinels are classified. Wrapped/custom errors are OPAQUE. No Error/Is/As/Unwrap/SQLState method is invoked, and no recovery or inspection goroutine is used. Typed SQLSTATE 57014 is cancellation-class evidence only, not proof of timeout. `firstObserved` is scheduling dependent and is **not** the selected errgroup error or the causal root of a production failure.

## Observed branches

| Fixed branch | Original point / behavior retained |
| --- | --- |
| search_context | Initial target SearchContext hard return |
| target_revalidate | Both pre-mode and post-retrieval target hard returns |
| retrieval_guard | GuardPortalRetrieval hard return |
| retrieval_error | Existing retrieve error, before authorization hard / backend soft decision |
| candidate_gate | Membership / KB / SourceType hard rejection |
| document / published_context / chunk_read | Existing metadata, source-context and canonical read errors |
| canonical_gate | Current canonical chunk identity/enabled/type/content gate |
| sanitize | Existing sanitize hard return |
| group_context | Group lease failure, before original ctx-error substitution |
| batch_backend | Existing grouped execution or returned-row error, before split policy |
| split_context | Actual split SearchContext error, before original ctx-error substitution |
| split_backend | Actual narrow backend returned error |
| batch_candidate_gate | Existing grouped membership rejection |

These are observations of original local error values, not new error wrappers. Earlier successful operations and nil errors emit nothing. Resolver and later output fences outside these two candidate functions are not fully instrumented: a nil first event is **UNKNOWN**, never proof of absence of failure. No repository SQL statement boundary is observed, so backend events cannot distinguish coarse scope, transaction configuration, query execution or a driver callback by themselves.

## Actual-service fixtures and remaining validation

The tagged `TestGrepDiagnosticActualSearchPattern` calls the real `SearchPattern`, real Resolver/authority implementation, real batch/split code, canonical repository reads and output fences. Existing `globalPortalSearchFixture` creates a published document plus an authorized empty KB. Only the retrieval backend is synthetic.

Six source-prepared cases: stable valid candidate; typed PG 57014 and deadline sentinel soft failures with the other authorized KB completing (partial result); wrong candidate membership hard failure; stale candidate content canonical hard failure; grouped backend failure followed by actual `GuardPortalRetrieval` document-filter rejection inside the split backend. The last is **not** a split `SearchContext` revocation test. Actual repository PG execution, a real timer expiration, source-publication mutation during split, and actual production cause remain untested. Existing Go assertions are retained, not replaced by a classifier-only fixture.

The second Go root tests no-sink behavior, concurrent bounded counting and owned snapshots. Two further helper roots cover poison/stateful methods (zero invocation), slice-backed noncomparable errors, wrapped/concrete/typed-nil PG errors and direct standard sentinel/context handling. The two direct-helper roots can run independently without compiling the service/SQLite graph. Go **service** tests/race have **NOT RUN**. Prior native service link OOM/lrstrtmgr failure is retained elsewhere; this packet deliberately does not retry heavy native linking. A future separately approved disposable Linux run is required. Suggested command after review:

```
python tools/grep-candidate-diagnostic/overlay.py
go test -overlay=tools/grep-candidate-diagnostic/generated/overlay.json -tags=portal_grep_candidate_diag -race ./internal/application/service -run '^TestGrepDiagnostic' -count=1 -timeout=60s -json
```

This command is documentation only and was not run. It must report all four roots and all six actual-service subcases (19 subcases overall); no SKIP should be accepted. Failure must remain visible rather than weakening the assertions.

## Existing-log wrapper (not executed)

`existing_logs_review_only.py` is a reviewable on-host executable wrapper. It has no SSH or DB client. Only an explicit execution flag plus two root-verified full immutable CIDs permits one `docker logs` read per source. Root must independently attest APP exact de5 and PG source before execution. The wrapper itself cannot establish image identity. Fixed window is 2026-11-30 00:42:22Z–00:42:48Z; trace aliases are I13/I14. It caps each source at 2MiB/20k lines/15s and combined redacted output at 16KiB; it only kills its own docker client. No retries, raw persistence, config changes or log-verbosity changes occur.

App parsing uses only SHA256 hash-pinned perftrace request aliases (request must be a string of 1?128 characters) and fixed stage/cause/state fields. PG accepts only structured `sql_state_code`; plain-text/header formats are UNKNOWN, not parsed from STATEMENT/DETAIL/body. PG counts are explicitly unattributed window counts. 57014 alone is SERVER_CANCEL_UNSPECIFIED; only exact recognized structured server messages distinguish statement timeout/user cancel. Unknown/truncated/rotation coverage stays UNKNOWN/lower-bound. Existing privacy discard behavior remains enabled. No records cannot establish absence of errors.

The Python tests invoke only pure reduction functions and overlay generation, never the wrapper's collection entry point. Their PASS does not establish actual log availability, actual SearchPattern execution or production cause.

## N-v2 local result and CI proposal

Old N packet/failures are retained unchanged. N-v2 removes custom-error method dispatch and recovery. Its independent direct-helper native race attempt failed in dependency compile/vet because Windows paging allocation was unavailable. **Zero helper test roots executed; poison zero-method behavior is not runtime-proven.** No retry or service compile occurred. Native JSON/stderr/child-env receipt remain private. Pure packet and strict event-verifier tests do not substitute for actual Go tests.

The original private `ci-proposal/` and its N-v2 packet remain preserved evidence from before the nil correction and local commits. The failed native run used byte-identical copies of that earlier helper, not the final corrected helper. Current CI files below are installed in the independent OPS tree; no CI has been dispatched. Actual runtime inventory remains pending: 4 roots/19 subcases, including 6 actual SearchPattern cases. Repeated context subcases are named canceled#01/deadline#01 by Go.

## Local reviewed nil-error correction

After the original N-v2 packet, root required nil-error behavior to match the only-errors contract. A nil sink still returns first; a nil error now returns immediately, before context inspection. The direct nil subcase asserts a completely empty first event and counter array. A typed-nil PgError interface is distinct from nil: it remains OPAQUE and counted. Standard-context subcases observe a nonnil known sentinel. No native retry was attempted, so final corrected helper runtime tests remain NOT_RUN. The earlier failed native log refers to the preceding helper source, not to this corrected source.

The installed workflow is OPS ONLY / DO NOT MERGE and explicitly replaces the registered ranking workflow. It requires protected operator workflow-dispatch expected_sha and exact input/event/checkout identity, canonical Git LF source hashing and inverse-overlay verification, synthetic isolated temporary FILE-backed SQLite race tests, and strict actual test inventory. No public runtime activation exists. Artifact checksums and source hashes are emitted; a passing pure verifier is not actual Go evidence.

SQLite provenance: `internal/testutil/documentaccess/fixture.go` constructs `t.TempDir()/business.sqlite`, applies actual migrations and uses a single connection. It is a local file-backed database, not in-memory; external/live DB calls remain zero. Final Go fixtures have not executed locally. No fixture or FTS tag behavior was changed.

Release privacy: repository TRACES keys contain only SHA256 digests. Matching hashes the bounded request in memory; tests monkeypatch a wholly synthetic request/hash mapping. Raw on-site trace identifiers remain exclusively in the original private evidence/wrapper, preserved unchanged. The clean release branch starts at de5 and does not descend from the earlier diagnostic commits containing raw identifiers.
