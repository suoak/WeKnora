# Read-only operator dependency parity

This is a source and runtime-metadata investigation, not a completed quality A/B.
The old direct-handler success for F017 returned ten documents. Production HTTP
and TLS returned a tool error. That difference remains unexplained; success in
the smaller graph is not evidence that the production failure was fixed.
Root's later single-variable old-graph probe completed with Gin fallback both
false (3.530s) and true (4.016s), same retained F017 parameters and 71-KB scope.
Gin fallback alone therefore did not reproduce the production tool error.

| Boundary | Existing controlled ranking harness | Serving application | Required independent read-path pilot |
| --- | --- | --- | --- |
| Gin context | `gin.New()`, fallback false | `ContextWithFallback=true` | Explicit true; root preserves a separate true/false single-variable probe on the old graph |
| SQL guards | Legacy and private GORM callbacks | Same two callbacks | Same callbacks; default read-only PostgreSQL connections |
| Portal base | Real repositories, member/key services; nil share/agent/ownership adapters | Real share, agent and vector ownership services | Real read adapters, even where current public scope does not invoke them |
| Publication source | `personalRecovery=nil` | Recovery linked into Portal, knowledge/chunks/models/KB services | Bind existing exact/indexed publication reader; fail initialization if unavailable |
| Files | No recovery files | Physical provider wrapped by ResourceCatalog | Same physical provider and catalog resolution; reject writes and URL-grant creation |
| Manifest | No store | Existing personal staging store, writable startup probe | Open existing directory only, no creation/chmod/write probe |
| Local source mode | Same local-source middleware | Same local-source middleware | Preserve ordinary-local branch; do not force a stricter mode and call it parity |
| Process | Entry point overridden, UID 0 | PID 1 UID/GID 1000/1000 despite image User unset | Explicit `--user 1000:1000`; private readable artifacts/dictionary/CA owned by 1000 |
| Tool contract | Configured 0.1 read-only registry | Also constructs full 0.2/14-tool content graph | Target actual isolated read-only path with strict read tool allowlist; do not claim full writable graph parity |

The production runtime metadata receipt is retained privately as
`proof/read-binding-runtime-20261129T155218Z.private.json`. Local storage is
`/data/files` and personal staging is `/data/feishu-personal-private`; these are
two existing mounts. The pilot must mount only these existing paths read-only,
without copying business content. The environment has first-create, exact
recovery and application-grant modes enabled. Ingestion/application OAuth
initialization is unnecessary for persisted publication reads and is not run.

## Minimum source binding

`BindReadOnlyPublishedSnapshotReads` constructs no listener, dispatcher, worker,
scheduler or importer. It checks the existing recovery schema, both GORM guards,
read-only database default, model type and existing manifest directory. It uses
the existing personal recovery repository and service implementations. A narrow
private knowledge-service graph supplies the existing knowledge/chunk
repositories, model/share services, ResourceCatalog and physical file reader.
It links recovery into that reader, the dedicated model service and Portal.
The file adapter rejects save, copy, delete and URL generation (the ordinary
catalog may persist bearer grants in URL generation).

This is deliberately not whole-container startup. The caller still must create
the same read-only share/agent/ownership/model/engine dependencies and actual
route configuration. Existing model defaults/usage and unrelated content tools
are not asserted equivalent merely because this binder succeeds. It must run
with a dedicated operator graph, never mutate the serving graph.

`publishedDocumentContext` and `exactPublicReadContext` first preserve an
existing exact capability and then check `ordinaryLocalSourceRead`. Both the
serving router and existing harness install the same local-source middleware.
Ordinary local title/Hybrid requests can therefore return before recovery is
consulted in both graphs. Missing recovery is a real equivalence gap but does
not establish F017's cause. For exact/indexed publication paths, the bound
reader uses the existing live viewer checks, receipt/registry binding,
manifest/file hashes and database publication proof, including existing final
live callbacks. A missing or failed personal receipt is not silently accepted.

## Execution gate and metrics

Keep the old frozen ranking protocol unchanged. A new independent comparison
must select one source variant per process and use real Gin fallback and the
read dependencies above. A=f71, B=409, C=the bounded prototype receive the same
operator/metrics overlay. No production model/retrieval requests or dumps were
issued by this investigation. Root schedules any real pilot; initial
concurrency is one and maximum initially two.

Record pool statistics separately for preflight and the actual request/drain
window: baseline/after WaitCount and WaitDuration, MaxOpenConnections, InUse,
and sampled maximum OpenConnections. Aggregate driver duration by fixed
category without per-statement stack sampling. Record actual RowsAffected if
available and otherwise unknown. A context deadline does not prove pool wait.
Any global database CPU delta includes background production traffic. The
fixed phase labels resolve/candidate/service_final/mcp_final/source_versions
must be common to all three variants if added; they must not alter authorization
or ranking. Do not delay a valid pilot indefinitely to complete optional metrics.

The official upstream `c3786353b79b0541ebd5c37b40b6fbd905053ef6` already groups
by model identity, embeds once per group, merges full KB IDs for HybridSearch
and skips repeated enrichment on the relevant path. This prototype addresses
additional KnowHub fact/proof loops; upstream's different security graph is
not permission to omit the local proof boundaries.

## Independent pilot harness

`TestControlledPortalReadPathAB` is separate from the frozen ranking test. It
accepts one original Hybrid case and one source variant, preserves the approved
ranking configuration and limit 10, verifies the complete 71-KB scope, and
requires UID/GID 1000. It creates actual share/agent/vector-ownership adapters,
the real Ollama provider object without starting/heartbeat probing it, model
usage analytics, and the persisted publication reader. It uses the isolated
read-only MCP route and real Gin fallback. Its PostgreSQL engine is only allowed
when all expected KBs have no concrete vector-store binding; otherwise it fails
instead of substituting a different store. Explicit-ID embedding is covered;
the unused model-list/default-resolution graph is not claimed equivalent.
Its Viper initializer registers both ranking and technical-route defaults,
matching normal config decoding even when old mounted YAML omits these keys.
Both decoded booleans must exactly match the attested current input environment
and are retained in the receipt. The local-file and usage-analytics constructors
only assign dependencies; neither creates files, starts a spool/background
process or runs analytics initialization. `InitializeUsageAnalytics` is not called.

The common driver observer is copied byte-for-byte from root diagnostic source
`d1b629a3ecd8c653a0113acbfb8fdd4b91ce376e` and selected with `stackMode=none`.
The C-only `portal_readpath_set_proof_adapter_test.go` assigns the existing
operator option; exclude this file from baseline overlays. The common harness
must not receive C authorization implementations merely to compile. Historical
409 initialization compatibility is still unverified and its execution gate
remains false. First prepare f71/C on the actual corpus while retaining the
three-arm objective.

Preflight and actual-request-plus-drain pool windows are separate. GORM
completion counts, category durations and actual returned row counts are
reported separately from pgx calls/server confirmations. Negative GORM row
counts remain unknown, never zero. Driver duration and fixed phase breakdown
are explicitly pending; GORM duration is not relabeled wire/server time.
The observer records no query arguments or SQL text. Normal CI skips the actual
operator invocation and tests pool-wait accounting and unknown-row semantics
with synthetic dependencies.
