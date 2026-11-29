# Source-only error annotation and route parity audit

Scope: f71-to-main7ec annotation changes and D's read graph. This review does not
establish a historical cause. F017 succeeded after both restart and version change;
that observation cannot isolate an error-wrapper effect.

`internal/perftrace/failure.go` adds fixed stage/cause metadata and an error wrapper
with `Unwrap`. The wrapper does not decide authorization. `WithFailure` preserves
the deeper operation diagnosis and callers retain `errors.Is` / `errors.As` behavior.
An arbitrary `access.ErrForbidden` is not classified as a known real permission
change. Unknown errors stay unknown; SQLSTATE is a validated five-character code.

`portalOperationFailure` is defined in `portal_failures.go`; call sites in
`portal_mcp.go` and `portal_documents.go` annotate existing error returns,
including source-proof and final-output boundaries. Their original failure
predicates and successful returns remain intact.
The reachable callers of `document` use `errors.Is(err, errPersonalExactDocument)`
for the pre-existing allowed skip, otherwise propagate failure. Batch fatal,
cancel and retry checks use `errors.Is`. Source review found no reachable direct
sentinel equality, `err.Error()` string authorization comparison, or concrete
type assertion that turns these newly wrapped errors into an allow decision.

`internal/mcpserver/personal_failures.go` retains an error tool result;
`personalToolBoundary` still rejects non-nil Go errors, nil results and `IsError`.
`internal/mcpserver/usage.go` records diagnosis without changing the output grant.
The usage response writer returns its underlying write result once, without
retrying a rejected response. The source diff supplies no evidence that annotation
bypassed a failed permission gate. This is an audited absence, not a claim that
every production execution or infrastructure failure has been explained.

For collecting current main7ec diagnosis, match the exact random 32-hex
`X-KnowHub-Perf-ID` to one `[PersonalMCPPerf]` JSON event emitted by
`internal/router/routes_personal_mcp.go`. Retain only the fixed stage/cause/code
and numeric phase counters. Durations are inclusive and overlap. Missing diagnosis
can mean an uninstrumented admission/timeout path; it cannot imply success.
Do not collect arbitrary application error strings, SQL, response bodies, object
IDs or raw arguments as a substitute. D captures `FailureFromContext` through
the same request middleware chain and adds only the closed failing gate counters.

Normal router initialization in `internal/router/router.go` supplies fallback,
legacy read scope and normal HTTP middleware before Personal routes. Authentication,
RBAC, Langfuse and audit middleware registered later do not retroactively cover
those already registered routes. D preserves the actual Personal route registration
and persisted published-reader dependency closure. It differs at transport, omitted
general middleware, durable usage I/O, unrelated startup/background services and
the unused embedding pool configuration, as listed in README.md. These are explicit
limitations of a diagnostic process, not presumed irrelevant causes.

`NewUsageAnalyticsService` only stores its repository; the separate
`InitializeUsageAnalytics` performs startup persistence and is not called by D.
`NewLocalFileService` only stores the base path and trims the external URL; its
constructor neither probes nor writes. D opens the existing manifest directory
without mkdir/chmod/write-probe. Read-only bindings reject grant URL creation,
save, copy and delete. Normal recovery import/dispatcher startup is not run, while
the existing read-time source/publication proof implementation remains bound.

The completed local real-PG Key Touch experiment is a separate negative result:
successful maintenance UPDATE changed xmin/candidate sharing identity, while
grant snapshots and final read/search checks stayed equal; rejected RO maintenance
left those identities stable. Both branches' actual revoke controls denied.
No maintenance field was found in final equality/digest authorization comparisons.
That excludes the proposed value-comparison mechanism in those tested branches;
it does not exclude load/sharing effects or identify F017's old production cause.
