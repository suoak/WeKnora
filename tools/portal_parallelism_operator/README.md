# J: trusted operator batch-cap4 versus8 (local preparation only)

Exact compiled baseline and intended serving runtime are de5c031724e0b8679d28dd0af5993a30e8b2e900.
This independent tree contains no scalar transport, C set-proof or G fresh-facts
implementation. Default production service sources, callbacks, SQL builders,
ranking/TopK, budgets, source/canonical checks and original regressions are byte
identical to de5. There is no default/public/header/env cap selector.

## Why this is a valid isolated question, not a promised improvement

Normal batching currently uses4 admitted workers; nonbatch fallback remains8.
Each worker consumes a batch of at most8KBs and performs keyword then vector in
sequence plus all original per-KB checks/hydration. A worker is not one SQL.
portal_candidate_work.go reserves one w.live entry per computation, not one per
KB:4 eight-KB batches are4 reservations, not32. Its32 reservations,800-result/
1MiB reply bounds, join/cancel behavior and existing full-capacity direct-retrieve
fallback are unchanged. Operator pool stays32 and no budget or threshold grows.

I's sampled pool Open5 does not establish5 active SQLs. PoolWait0 does not prove
spare DB CPU. cap8 may increase contention or partial failures; this preparation
does not promise latency, coverage or quality improvement.

## Two-file test-only overlay

prepare_overlay.py requires the exact reviewed LF hashes for de5 portal_mcp.go
and portal_search_batch.go. It writes copies to a separate directory and a Go
overlay manifest; it never modifies the original files or builds anything.

Only additions are:

1. Inside the already selected nonempty normal batch branch, consult the trusted
   typed context marker before the existing return4. No marker returns the
   unchanged original value; nonbatch return8 is untouched.
2. At the original errgroup.Go callback entry, start the atomic whole-worker
   observer and defer its stop. Existing loop, errors, cancellation tests and
   original return order are unchanged.

Each overlay also appends its own immutable baseline constant; the tagged helper
references both, so omitting either overlay fails compilation rather than
silently building a misleading operator. Removing the inserted bytes and these
constants recovers each original file exactly. Production
builds never apply this overlay and exclude all new helper/binder/harness files
with portal_parallelism_operator build tags. Source drift rejects preparation.
WithPortalBatchParallelism is trusted Go only, validates4|8 and a nonnil observer;
it grants no authority and loads/shares no access facts. No capability is derived
from HTTP headers/arguments or environment.

Observer is identical for4 and8: effective selected cap, started/finished/active
whole batch workers, atomic max active and limit violations. Max active is not a
DB SQL concurrency counter. Worker exit observer is idempotent. Pure tests cover
default4/unbatched8, hostile public-like inputs, invalid limits, actual errgroup
cap saturation, cancellation/drain and upper bound for both selections. They are
written but have not been compiled/executed in this preparation round.

## Independent read-only harness

The tagged TestControlledPortalBatchParallelismOperator is derived from I's
normal public H/D1 DI graph and memory-only real HTTP usage wrapper. Two existing
source mounts must be RO, verified with Statfs; UID/GID1000, published source
reader, exact environment/config flags, RO DB, full71 preflight and normal
pool32/Idle10/Lifetime10m remain enforced. The binder is identical to H/I except
its independent build tag. Measurement-v2 pgx driver is byte-identical to I/C;
none stacks and no GORM Explain. No listeners/importers/schedulers or durable
usage delivery run. TCP/TLS/nginx and production background graph remain absent.

Deliberate future invocation requires tag portal_parallelism_operator plus the
reviewed overlay, and CONTROLLED_PORTAL_BATCH_PARALLELISM_OPERATOR=1. This env
only opens the harness; selected cap comes solely from protected stdin Parallelism
integer4|8. Inputs include DSN/Key/YAML/Env/ExpectedKBs, Isolated=false,
RuntimeSHA=de5, CompiledBaselineSHA=de5 and Case={ID:Q38,Question:originalF036}.
It forwards original search_knowledge Hybrid/limit10 without scope selectors.

Same ELF/DI/ENV/observer for both variants, only Parallelism differs. Output is
fixed numeric coverage/driver/pool/worker observations, status, response and
ordered identity hashes, effective worker limit and max active batch workers.
Per-result domain-separated document, chunk and pair fingerprints also permit
offline comparison against the frozen source IDs and ranks. Gold is never
provided to the operator, used for query construction or hard-coded in source;
source identity hits alone are not answer quality or factual completeness.
No body/ID/query/SQL/raw error/statement shape/Gold data leaves the row. Baseline
also uses the observer. A row with wrong effective limit, active/leaked workers,
limit violation or incomplete driver drain is explicitly invalidated.

## Current validation boundary

The initial5255 preparation ran only Python overlay/source-boundary checks and
source formatting. Root subsequently prepared one explicit registered CI
workflow override, whose exact LF hash is checked by verify_source.py. It tests
default exclusion and synthetic cap/cancellation/driver behavior, then builds
the tagged ELF. The native live harness remains deliberately skipped, with no
credentials, DB, model or EXPLAIN access. CI results must be verified separately;
workflow preparation is not evidence that Go tests have passed. This workflow
override is branch-only and must be restored before any production merge.
Metadata fences may remain unchanged while physical index/cache/workload state
differs. Four partial single-question samples cannot certify P95 or Gold quality.
