# Task assembly boundary and remaining process roles

Base: `de5c031724e0b8679d28dd0af5993a30e8b2e900`. This local prototype separates
the actual task-client/consumer composition unit and connects the default
application to it. It does **not** complete API/Worker/Scheduler process roles.
No complete APP, database, Redis, provider or model was started in validation.
There is no new environment role switch and no production deployment.

## Implemented boundary and default compatibility

`BuildContainer` selects `taskruntime.Combined` from the same existing Redis
availability test. `registerTaskRuntimeProviders` retains the exact seven named
Asynq constructors, enqueue client, two inspectors and distributed limiter in
their original order. With no Redis it retains one SyncTaskExecutor, both
interface/concrete bindings, the noop inspector and local limiter. Consumer
activation remains at the original position after personal/source/read binding
and before Wiki/knowledge startup recovery. Existing queue topology, handler
registration, pool sizes, authorization, retry budgets and cleanup are unchanged.

The task-only `EnqueueOnly` scope registers an enqueue client, inspectors and
limiter, but cannot register the seven consumer servers, start Asynq or install
inline handlers. Its registration and activation paths never evaluate those
callbacks. `ConsumerWorker` retains enqueue capability for follow-up work and
registers/starts the consumers. Split scopes reject Redis-disabled Lite mode
before work, because an inline executor is a consumer, not an enqueue client.
The task unit contains no HTTP/router, scheduler or maintenance startup hooks.

These scopes are not complete application roles. `BuildContainerForRole` calls
the role preflight before the shared builder. Empty/all retains the existing
builder; API and Worker refuse because shared constructor/recovery/maintenance
dependencies remain. Scheduler refuses because no verified cluster singleton
lease and dispatch fencing protects the entire scheduler graph. A boolean
"leader" flag or a per-source execution claim is not accepted as that proof.
The real `cmd/server/main.go` still follows its existing all path.

## Actual startup and dependency inventory

The following are source observations, not claims that any production startup
was run or that every constructor has now been audited completely.

| Boundary / actual source symbol | Activation, dependency and remaining owner decision |
|---|---|
| `container/task_runtime.go` → `router.RunAsynqServer` | Seven dedicated/shared pools; actual consumer start and cleaner shutdown stay together. The new unit separates provider registration from activation. |
| Same → `router.RegisterSyncHandlers` | Lite registers inline goroutine handlers. Kept only for Combined; split scopes explicitly reject this fallback. |
| `container/feishu_sync_control.go:startFeishuSyncControl` | Requires DB/Redis/settings and actual worker topology; installs controller/default safety, storage monitor, worker/control loops and optional diagnostics. Invalid configuration may pause a queue/fence executions. Split API admission/read guard from actual consumer registry before any API-only graph is possible. |
| `container.go:startDataSourceScheduler` → `datasource.Scheduler.Start` | Loads active sources, adds cron and one-minute catch-up, starts process-local cron. No verified global leader lease surrounds these operations. |
| `datasource_reconcile.go:startDataSourceSyncReconciliation` | Immediate recovery/reconciliation then every minute, DB + task inspector + enqueue client; can finalize orphan runs and recover general-sync capacity. Needs one fenced recovery owner. |
| `container.go:startHousekeepingService` | Starts business recovery/maintenance cron. Service is also required by personal recovery configuration; construction/binding cannot simply be skipped. |
| `feishu_personal_recovery.go:configurePersonalRecovery` | Binds source identity and derived-write policy, registers source-document reparse recovery with housekeeping, optionally enables personal protocol. Separate pure authorization/binding from maintenance execution, preserving initiator/version/budget facts. |
| `container.go:startAuditLogRetention` | Starts configured retention runner and bounded stop. Maintenance owner needs a singleton; existing retention values must remain unchanged. |
| `container.go:startTemporaryDocumentCleanup` | Ten-minute ticker deletes expired attachments/images. API needs the service, not an independent copy of the cleanup timer. |
| `container.go:startTenantSkillReaper` | Starts reaper through TenantSkillService; constructing it resolves SessionService and chat pipeline. Move activation after explicit scheduler ownership without removing API skill dependencies. |
| `container.go:startForkSnapshotReaper` | Six-hour goroutine; cleanup closes a stop channel but does not join an already-running reap. Requires singleton and explicit in-flight cancellation/join semantics. |
| `container.go:registerIMService` | Registers adapters and `LoadAndStartChannels`; creates enabled long-lived channel connections. Needs a defined connection owner/per-channel authority, not one socket set per API replica. |
| `recover_pending_wiki_tasks.go:recoverPendingWikiTasksWithRedis` | Startup recovery runs after handlers; deletes pending rows for removed scopes and re-arms valid ingest/finalize triggers. It is a writer/recovery producer, not innocent DI construction. Needs one authorized recovery owner. |
| `recover_knowledge_dispatches.go:recoverKnowledgeDispatches` | Immediate recovery plus minute ticker; cleaner cancels and joins. Worker readiness/idempotency must be kept while assigning one recovery coordinator. |
| `service.InitializeUsageAnalytics` | Startup collection-epoch initialization is invoked while handlers are wired. Decide bootstrap ownership separately from request-facing reporting. |
| `service.NewMCPUsageRecorder` | Constructor starts a delivery goroutine and opens a process-specific durable spool; flush loop ticks30s and has Close. It is per-process usage responsibility, not a global scheduler to move blindly. Define API/worker recorder ownership and isolated spool writers. |
| `registerPortalCandidateCleanup` / `PortalMCPKnowledge` | Portal composition itself does not start HTTP or grant membership. Request-created candidate work is closed/joined through its existing cleanup. Preserve request ownership and cancellation rather than treating every constructor as a timer. |
| `browserskill.NewManager` + validation/cleanup | Constructor configures state; daemon/stream lease goroutines are created by later requests, not unconditionally by NewManager. Preserve API/request resource ownership and prioritized Close. |
| `cmd/server/main.go:runStartupBootstrap` | One-shot administrative bootstrap runs before HTTP in every current APP. Must become explicit bootstrap ownership, not repeated role startup. |
| `ModelCatalogService` constructor / `Start` | Initial overlay Sync then five-second stored-overlay polling started in main; process-local configuration propagation, not evidence of a scheduler leader. Decide role-local cache/subscription lifecycle explicitly. |
| `SystemSettingService.SubscribeRedis` in main | Per-process config subscriber exits with main context; API and worker likely need local updates. It is not a business queue consumer but remains a lifecycle dependency. |
| `container.go:initDatabase` | Shared startup can run migration/compatibility initialization when enabled. Role startup must validate schema without duplicating administrative initialization; production AUTO_MIGRATE policy is not changed here. |
| Langfuse, MCP manager, ants pool, image resolver | Shared process-local clients/pools/resolvers and cleanup; some create later request work. Their ownership cannot be inferred solely from Invoke names. |

`Scheduler.Start` has no cluster leader guard; `CreateIfNoRunning` protects one
source execution, not duplicate cron scans, catch-up, orphan recovery, temporary
cleanup, retention, or IM connection ownership. Existing Feishu consumer-control
leases likewise are not a singleton lease for all these responsibilities. The
prototype therefore refuses a Scheduler process rather than advertising a false
singleton. A future lease must fence every dispatch/recovery write, stop new work
on loss, and define whether in-flight work can finish under its own valid claim.

## Lifecycle and shutdown limits

Registration does not activate consumers; activation occurs only after handler
dependencies exist. The default still uses the original ResourceCleaner entries
installed by RunAsynqServer/RegisterSyncHandlers and the shared graph. This change
does not add a second signal handler or claim improved shutdown convergence.

Current main drains HTTP with ShutdownBudgets (normally25s HTTP/5s cleanup), then
runs ResourceCleaner. Second signal/HTTP drain timeout can close active streams.
BrowserSkill and Feishu safety are promoted ahead of consumers/cron cleanup.
The safety cleanup can itself wait7s; reconciliation/dispatch loops cancel/join;
some periodic cleanup hooks only close a stop channel and do not join their
active operation. ResourceCleaner deliberately runs remaining callbacks even
after its context expires. Its budget is therefore not a hard convergence bound.
Long-lived SSE and in-memory stream state remain separate unresolved concerns.

## Next independently implementable units

1. Separate Feishu policy/identity binding from actual worker registration and
   controller activation; verify enqueue-only DI resolution never advertises a
   healthy worker or mutates source/queue control state. Preserve live revocation.
2. Extract maintenance/recovery activation from shared constructors and bind
   housekeeping callbacks without starting their runners. Give every writer in
   the inventory an explicit owner, including Wiki startup recovery and IM.
3. Implement and actually test scheduler singleton lease/fence/loss behavior
   across two isolated instances, covering every producer/maintenance path;
   per-source claims alone are insufficient. No budget/lease-table shortcut is
   introduced by this local prototype.
4. Only then build real API and worker roots with independent lifecycle (worker
   no business HTTP/scheduler, API no consumers/business timers), plus bootstrap
   and role-local clients/spool/config cleanup. Full entries stay refused until
   that graph is covered. Test actual roles against isolated DB/Redis before any
   production implementation; this local package did not do so.

The earlier PR316 nginx/SSE synthetic proof remains a separate transport test.
Neither that proof nor the pure tests here proves complete process separation,
handoff of real tasks, singleton ownership or production zero interruption.

## Local validation

The dependency-free taskruntime package runs pure callback tests, including
legacy Redis/Lite order, enqueue-only non-evaluation of consumer callbacks,
worker follow-up enqueue/activation, Redis-required split scopes, missing/error
wiring and rejected full roles. AST source checks confirm the actual default
builder uses the new task boundary and role refusal precedes the shared builder.
No mocks are labeled a full APP run. Full container/backend compilation and
isolated real service/lifecycle tests remain separate checks; no global Windows
toolchain changes or live tests are performed here.

The branch-only `personal-rank-comparison.yml` override supplies one manual
Linux job using the already registered workflow path; main's original workflow
remains unchanged. It pins Go1.26.8/CGO1 and standard build-essential/sqlite3
headers, runs the eight pure task tests with race, and compiles/links the default
container with `go test -run '^$'`. No test functions, BuildContainer, listener,
DB/Redis service or provider are started. The current container TestMain only
sets/resets its process-local SSRF test whitelist around m.Run. Default `go list`
and an exact-base main/config source guard verify the unchanged entry selection.
Original test logs, command exits, source SHA, toolchain and default package list
are retained with a manifest/artifact even on failure; zero/skipped/unrun tests
cannot count as a pass. This prepared CI was not dispatched locally and is not
evidence of full role separation. Restore the original main ranking workflow or
review a permanent CI arrangement before any eventual main merge; this override
exists solely to run the isolated branch without changing workflow registration.
