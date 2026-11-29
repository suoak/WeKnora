# Exact-main7ec gate replay D (review only)

This package observes retained `grep_chunks` and `read_document` failures on
`7ec46cacf22c814eecbfd478c0b6c09fbda045ef`. It does not implement a retrieval
optimization or change authorization. It has not been compiled, executed against
real data, pushed, or deployed. A/B/C worktrees and their frozen ranking protocol
are unchanged. Root must review this package before deciding on CI or execution.

## Original failure is preserved

`prepare_overlay.py` reads the pinned Git blob, rejects a changed working source,
and inserts an observation immediately before each of 52 existing error returns
in `document`, `ReadDocument`, `searchPortalTarget`, and `search`. The generator
removes its insertions and verifies byte-for-byte recovery of the original source.
Conditions, success paths, error values, error wrapping, and rejection decisions
remain the original implementation. In particular, full chunk loading and the
`len(chunks) > 1000` denial remain intact. This is necessary to identify the actual
failure rather than repair a suspected gate before measuring it.

All Go additions have `//go:build portal_gate_replay`; normal builds exclude them.
The observer requires a symbol supplied only by the exact-source Go overlay.
Its context carries fixed-size atomic counters only. It retains no candidate,
authority, chunk, ID, text, SQL, or error. Output contains closed gate names,
numeric masks, actual read length at a failing read gate, and booleans indicating
existing exact-publication/document contexts. The identity accessors used for
these booleans read context values only; they do not validate or access storage.

Masks compare already-owned scalar fields. They never repeat `Revalidate`,
`SearchContext`, `portalContains`, sanitization, hashing, database or file calls.
Membership and digest bits are inferred only when all simpler predicates in the
already failed original OR are false. When another predicate is already false,
an absent membership/content bit is unknown. Aggregated masks OR together
observations; they cannot reconstruct a specific candidate. The first observed
gate is scheduling-dependent when concurrent tasks fail; propagated error gates
may also appear. This is a diagnostic sequence, not a claim of one root cause.

## Bounded operator harness and differences from the APP

`internal/router/portal_gate_replay_test.go` uses the existing actual repositories,
Portal constructor, PostgreSQL hybrid engine, model adapter, private/legacy GORM
guards, Gin fallback, normal Personal route registration and usage HTTP envelope.
The tag-only read-only published binding supplies the persisted manifest, physical
file provider and existing publication/source validators; missing binding fails.
It starts no importer, worker, scheduler, listener, or recovery writer.

Execution requires an explicit environment guard, protected stdin, UID/GID 1000,
the full attested 71-KB scope, exact baseline, one F-number case, and either
`grep_chunks` or `read_document`. The original arguments are forwarded without
rewriting. Initialize and complete-scope preflight run before the observation
window. No public test fixture contains real arguments, scope IDs, DSNs or keys.
The operator must use the two existing `/data/files` and
`/data/feishu-personal-private` read-only mounts with the attested ownership and
private permissions. The code validates binding paths; the root runner must
attest mount flags, because a pathname alone does not prove an RO mount.

The harness uses main7ec's MaxIdle=10, connection lifetime=10 minutes, and the
explicit attested `DB_MAX_OPEN_CONNS` (empty represents unset). GORM logging is
Silent, so the diagnostic observer does not evaluate per-SQL `Explain`. Driver
counting uses the existing `none` stack mode and omits statement/outstanding
details from the receipt. Separate preflight/actual-and-drain pool counters record
observed waits; sampled open-connection maximum is not an instantaneous maximum.
RowsAffected and driver duration are not collected; no connection-wait attribution
may be inferred from a context deadline.

The usage recorder enables the real request/body/response usage wrapper but
discards reports in memory; durable spool, delivery and their I/O differ from APP.
`httptest` has no TCP, TLS, nginx, real client cancellation or server shutdown.
Normal global HTTP logging, recovery, request/language/CORS middleware and some
unneeded read-path startup services are absent. The embedding ants pool is one
instead of the APP's configured/default five (grep and read do not embed).
The default indexing/config background preload and startup write probes are
absent. Therefore a D success cannot establish production equivalence, explain
a historical failure, or supply latency/quality A/B evidence. Its purpose is to
identify which unchanged source rejection is reached by this controlled graph.

APP logging is discarded during the diagnostic call to avoid accidental private
payload output. The receipt has only safe case/tool labels, response status/count,
whole-response SHA256, existing fixed `perftrace.FailureDetail`, fixed gate numeric
counters and pool/driver counts. It never emits the response body or original
error. Missing failure detail is not success; current main7ec still has admission
and timeout paths outside complete stage instrumentation.

`serving_runtime_sha` is input attestation of the serving APP version, not the
compiled operator commit. `compiled_base_sha` identifies the pinned source blob
under observation. A future outer artifact receipt must separately attest the
operator commit, CI run and binary hash; the input cannot prove those identities.

## Local checks and proposed review commands

Executed locally: `python tools/portal_gate_replay/test_prepare_overlay.py`
(four source-only tests), Go formatting, and `git diff --check`. Tagged Go tests
for masks, request isolation and concurrent numeric counters are written but
**not compiled or run** under the current hold. No Go binary was built.

After root approval, generate a private overlay:

```text
python tools/portal_gate_replay/prepare_overlay.py --worktree <D-worktree> --outdir <private-overlay>
```

Proposed Linux CI validation (not executed):

```text
go test -overlay <private-overlay>/overlay.json -tags portal_gate_replay ./internal/application/service -run '^TestPortalGateReplay' -race
go test -overlay <private-overlay>/overlay.json -tags portal_gate_replay ./internal/router -run '^TestControlled(ReadPath|PortalGateReplay)' -race
```

The second command skips live replay without the operator guard. The normal
default-tag checks should remain separate. Review the generated manifest and
exact commit/artifact hashes before any real fixture. Do not run the live replay
while the A/B/operator production hold is active.
