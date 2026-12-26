# Business grant management HTTP contract

This adapter exposes the reviewed `PGAdminAccess.Get/Put` boundary only. It does
not list people/sources, create users or connections, enable a source, edit
roles/row policies, or implement the remaining management modules/UI.

## Authentication and deployment

Both methods use the existing authenticated `/api/v1` group, its API-key route
gate, explicit `DenyAPIKeyPrincipal` and platform `SystemAdmin` guard. A verified
Bearer JWT session with matching server-owned web principal/user ID is required.
Tenant Admin/Owner and client role headers do not qualify. All API-key principal
types are rejected, including a platform key or an administrator's personal key.
The core rereads active/deleted/SystemAdmin state inside the PG transaction;
passing middleware with an earlier role snapshot does not bypass this check.

The current framework authenticates from explicit Authorization headers, not
cookies/query strings. This preserves its CSRF boundary: ambient cookies alone
do not authenticate; PUT additionally requires application/json. No new cookie
authentication, CORS wildcard exception or alternative permission mode is added.
If the framework later adds ambient authentication, these endpoints need the
same explicit CSRF protection as other administrative writes before enabling it.
The normal framework workspace resolution still applies; the frontend should
send its verified JWT/current workspace exactly as for existing platform APIs.

The container reuses the runtime's bounded PG pool, without opening a new pool,
reading a key, or starting work. A disabled/unavailable local business runtime
injects no management port: an authenticated administrator receives 503
BUSINESS_DATA_DISABLED. Registering the endpoints does not enable the module or
change migrations/defaults. PG policy.enabled may remain false while an already
configured runtime administers grants; storing a grant never enables a source.

## GET /api/v1/system/admin/business-data/grants

Exactly one nonempty value for each query parameter is required:

| Parameter | Meaning / existing core bound |
|---|---|
| user_id | Stable existing subject user ID, at most 36 UTF-8 bytes |
| source_id | Existing logical source ID, at most 128 UTF-8 bytes |
| table_id | Existing ASCII logical identifier, at most 64 bytes |

Unknown/repeated/malformed query keys are rejected, raw query length is bounded
to 4096 bytes, and the core validates values before acquiring its transaction.
This reads one tuple; it is not a paginated/all-source grant-list operation.

Success: `{"success":true,"data":{...AccessGrantSnapshot...}}`, HTTP200 with
`Cache-Control: private, no-store`. Data contains scope, denied, table actions,
field grants, not_before/expires_at, version, subject_live_system_admin and
row_policy_id. A missing grant on an existing subject/source yields version0,
denied=true and no field allow. This is configuration, not an effective-access
promise. Subject role, source status, runtime policy/Origin, grant time windows,
row-policy support and existing action/field/query safeguards still intersect.

## PUT /api/v1/system/admin/business-data/grants

Content-Type is application/json (charset is allowed), body at most 65536 bytes,
and no query string is accepted. Strict JSON rejects duplicate/unknown keys,
trailing documents, actor/role/connection/SQL fields and snapshot-only properties.
Send a complete typed replacement, for example with synthetic identifiers:

```json
{
  "operation_id": "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa",
  "expected_version": 0,
  "purpose": "admin_review",
  "grant": {
    "scope": {
      "user_id": "66666666-6666-6666-6666-666666666666",
      "source_id": "access-http",
      "table_id": "sample"
    },
    "denied": false,
    "actions": {
      "discover": true,
      "schema": true,
      "query": true,
      "count_rows": false
    },
    "fields": [{
      "field_id": "id",
      "discover": true,
      "schema": true,
      "project": true,
      "filter": false,
      "order": false,
      "group": false,
      "join": false,
      "aggregate_ops": []
    }],
    "not_before": null,
    "expires_at": null
  }
}
```

The existing strict decoder requires every structural member; do not send a
partial PATCH. At most 128 distinct existing fields and the existing bounded
count/min/max aggregate permissions are accepted. Dates use RFC3339 instants;
null means no bound. Purpose is a bounded identifier for audit provenance, not
free text or query-time authority. No arbitrary SQL or predicates are accepted.

The actor is always the verified session user, independently of editable
grant.scope.user_id. Operation ID is a canonical nonzero UUID. Version0 is first
installation; later writes must use the exact read version. Same actor/opUUID/
payload replays the historical receipt without another audit. Changing the
actor or payload conflicts; that receipt never authorizes later execution.
All grant/field changes and the management audit commit in one transaction.

To revoke the tuple, use a new operation_id, current expected_version,
denied=true, all action flags false and fields=[]. Re-enabling requires another
explicit CAS replacement. Existing row-policy references are preserved.
Configuring an ordinary subject does not bypass the phase1 live-admin gate.

Success is HTTP200 with the same envelope/snapshot shape as GET. Integer versions
are int64 JSON numbers under the existing core contract; frontend serializers
must preserve them losslessly or refuse edits outside the safe integer range,
never silently round a CAS version. Existing inherited fields:null and denied
time-window P2 behavior is not changed here; send [] and explicit null bounds.

## Error contract

| HTTP | Body from this adapter | Frontend action |
|---|---|---|
| 400 | code=INVALID_ARGUMENTS | Correct complete JSON/query; do not auto-retry |
| 403 | code=PERMISSION_DENIED (or UNAUTHENTICATED from core) | Recheck current session/role; no blind retry |
| 409 | code=VERSION_CONFLICT, current_version | Reload; confirm a new edit with a new opUUID |
| 413 | code=INVALID_ARGUMENTS | Reduce body below 64 KiB |
| 415 | code=INVALID_ARGUMENTS | Send application/json |
| 503 | code=BUSINESS_DATA_DISABLED | Local module is off/unavailable |
| 503 | code=AUDIT_UNAVAILABLE or COORDINATOR_UNAVAILABLE/other fixed availability code | Preserve opUUID/payload if retrying an uncertain operation |

For replay/payload conflicts current_version may be0 (unknown), not an assertion
that the actual row has version0. Reload rather than replacing the expected
version in an existing operation. Successful retry may be a historical receipt.
Unknown internal/driver errors map to fixed COORDINATOR_UNAVAILABLE without raw
messages. Reader failures are400, distinct from actual MaxBytesError413.
Requests are marked private for downstream diagnostics; structured core audits
remain intact. Responses contain no SQL, credentials or business result rows.
The outer existing auth/API-key/platform middleware keeps its standard 401/403
error envelope; the frontend must respect HTTP status rather than assuming all
authentication failures carry this adapter's code property.

## Verification and required follow-up gate

Local pure handler/router tests include real JWT/UserService/temporary SQLite
authentication with a stub management port. They do not prove PG transactions.
Real PG/Gorm/JWT tests are `TestPGAdminAccessHTTP`-prefixed, guarded by
pgfixtureguard opt-in, literal loopback synthetic_business_data_test and a
generated private schema, with cleanup limited to that schema. They use the
existing frozen synthetic business schema and real app models, no migration
change or source MySQL session. Container tests include the real DryRun graph
and disabled-runtime behavior; native header prerequisites may block that build.

Before any push/CI, different-model review must approve this exact slice. The
existing dedicated Linux/PG17 gate needs a separately authorized minimal router
selection/artifact/noSKIP addition; no workflow is changed in this API slice and
no existing old-head success substitutes for running these new tests. Proposed
commands on the existing disposable CI service (not an operator DB):

```sh
BUSINESSDATA_PHASE1_FIXTURE_OPT_IN=1 go test -race -json -count=1 -timeout=5m ./internal/router -run '^TestPGAdminAccessHTTP' > access-http-pg.jsonl
go test -race -json -count=1 ./internal/handler ./internal/router ./internal/container -run '^TestBusinessDataAccess|^TestBuildContainerDependencyGraph$' > access-http-unit.jsonl
go vet ./internal/handler ./internal/router ./internal/container
```

Mandatory PG main cases: TestPGAdminAccessHTTPLifecycle,
TestPGAdminAccessHTTPDenials, TestPGAdminAccessHTTPRevokedOwner,
TestPGAdminAccessHTTPFreshTransactionRole, TestPGAdminAccessHTTPAuditRollback,
TestPGAdminAccessHTTPConcurrentCAS. The gate must require all six PASS events,
all selected unit/graph cases, no skip/fail/build-fail/empty selection, exact
source/merge attribution and preserved JSON artifacts. Default local missing-DSN
skips are NOT_RUN, not acceptance. Placement within unchanged CI budgets requires
Home coordination; this document does not trigger CI or raise a timeout.

UI, list/search selectors, source/dictionary/recovery modules, five policy
consumers, trusted metadata import and actual administrator nine-table client/UI
acceptance remain separate. No key issuance, production DB/schema3074 migration,
shared-host use, source enablement or deployment is authorized by this adapter.
