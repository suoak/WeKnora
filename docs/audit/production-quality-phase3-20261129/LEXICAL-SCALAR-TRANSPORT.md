# Operator-only lexical ID scalar transport (unexecuted prototype)

Based on exact main7ec46cacf22c814eecbfd478c0b6c09fbda045ef. This changes the
transport of the coarse ID set prepared by portalLexicalSearchScope. Default
callers and non-PostgreSQL dialects use the unchanged original Pluck path.
Only trusted code calling WithPortalLexicalScalarTransport(ctx,observer) enables
it; a nil observer does not enable it. No HTTP/header/environment/request option,
production default, model call, write, reindex or new cache is introduced.

The actual C1/C2 row-volume evidence identified20 ID lookup statements returning
1,203,064 acknowledged numeric ID rows per run. Source/static hashes identify
the existing bounded lookup plus its GORM private-owner predicate. This is not
body/authorization traffic, not server-internal scanned rows, and not measured
exclusive CPU/wall time. The six Q38 results were all partial, and datasource
semantic state changed during the cohort. No causal latency/quality claim follows.

## Lookup and callback preservation

The original q builder remains byte-for-byte: full KB restriction, tenant/active
KB EXISTS, optional KnowledgeIDs. Its original LIMIT131073, old Pluck and old
empty/overflow/sort/filter branches remain as the default fallback. The inserted
operator branch only chooses the scalar implementation before that Pluck.

portalLexicalScalarQuery runs **that original q's Pluck** under a cloned GORM
DryRun/Discard logger. DryRun executes its Query callbacks, so the exact private
owner predicate and its actual identity parameter are retained. No security
predicate or Pluck projection is manually recreated in implementation. No
metadata SQL or Explain/log interpolation is executed by preparation.

The resulting built *gorm.DB is embedded as a bounded subquery in one real
aggregate SELECT: COUNT(*) and ordered bigint array text. GORM1.31.1
finisher_api.go:556 Pluck → callbacks.Query().Execute; statement.go:AddVar's
getInstance()*DB branch retains already-built SQL and rebinds Vars. Its unbuilt
branch separately invokes Query callbacks. The PrivateKB plugin has no DryRun
exception and recognizes the original embeddings AS e alias. Outer aggregate
is not a substitute permission predicate. Full outer retrieval canonical/source/
tenant/document/KB checks before ranking LIMIT remain unchanged.

Written tests compare the generated inner SQL/Vars against an independent old
Pluck in public, own-private, other-private, tenant and document contexts, and
confirm that exact inner SQL is embedded in the final aggregate. Real isolated
PG tests additionally compare old/new results with the actual PrivateKB guards;
those execution tests have not been run locally.

## Complete set and error semantics

- No ORDER is introduced before the original bounded LIMIT. The aggregate orders
  that bounded set by signed bigint numeric order. PostgreSQL may still perform
  aggregate sorting on overflow before the CASE discards its array result.
- Empty: return the original AND FALSE path, without an invented empty allow-all.
- Count1..131072: use PostgreSQL's complete sorted array::text as the exact old
  single scalar bind. No Go per-ID scan/sort/FormatInt is needed.
- Count131073: discard the sampled set and retain the full original KB/document
  fallback predicate. Do not truncate, sample or shrink the search corpus.
- Errors/malformed aggregate result: return the error with no old-query downgrade
  or cached success. Every invocation executes a new live lookup.

The observer retains only atomic numeric counters: attempts, successful/error
calls, actual bounded IDcount/max, returned scalar bytes, empty and overflow.
Overflow count131073 is not full corpus cardinality. Failed counts are unknown,
not inferred zero. A one-row driver ACK must not be advertised as a smaller corpus.
For nonoverflow the array still carries O(N) IDs; sort/format CPU moves to PG.
Actual network bytes, allocation cost and latency benefit remain to be measured.

Written tests cover signed min/max IDs, empty, cap/cap+1, old/new where/vars exact
equality, doc/tenant/private-owner isolation, committed changes visible on the
next call using the same context, callback/SQL errors without downgrade, default/
non-PG dispatch and concurrent numeric observation. Native PG tests use the
existing guarded disposable-database helper and skip without its explicit DSN.
No live DB, Go build/test, artifact, push or remote operation occurred this round.
Local formatting and offline source verification do not substitute for PG CI.

This separate tree neither modifies nor rehabilitates G. No dynamic authorization
snapshot/fact context is returned or shared, and no guard semantics are changed.
