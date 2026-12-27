# Minimal grant-backed access-list management boundary

`PGAdminAccess.Get/Put` is a bounded control-plane service, not an HTTP route or
authentication mechanism. Its actor is server-owned JWT-session attribution;
the service rejects all other credential kinds and reads the live PostgreSQL
owner active/deleted/SystemAdmin flags inside the transaction. A future HTTP
adapter must derive that actor from the existing verified session, apply
DenyAPIKeyPrincipal and never decode actor identity/kind from the request body.
No API-Key can write through this boundary merely because its owner is admin.
The standalone HTTP/router/container/UI integration is not yet delivered.

## Reuse and scope

The subject is an existing stable KnowHub user ID. Group/role expansion is not
implemented: no second membership or authorization store is created. Scope is
exactly one existing source/table, with a full typed action/field replacement.
Existing business_data_grants and business_data_field_grants hold the result;
not_before/expires_at/revoked_at/version and the existing runtime loaders remain
authoritative. No table, field, source, user, role, key or connection is created.

An explicit deny maps to revoked_at on the unique (source,user,table) grant row
and removes all field permissions. The existing UNIQUE constraint prevents an
additional allow row bypassing that deny. Clearing it requires an explicit new
CAS replacement; ordinary users remain blocked by the phase-one live admin
gate even when a future allow is configured. This is user/table deny precedence,
not a claim of unimplemented group/global deny semantics.

`operation_id` must be a canonical nonzero UUID; `expected_version` is zero for
first installation and otherwise the exact prior grant version. The existing
admin operation/audit ledger records actor/action/target, redacted configuration
before/after, a request digest and a bounded purpose identifier. Purpose is
audit provenance, not a query-time authorization mechanism. A shared management
advisory transaction lock serializes missing-row creation and operation UUIDs.
Same actor/operation/payload replays the original historical receipt; changed
actor/payload conflicts. Audit failure rolls back grant and field changes.
The receipt and subject role-at-read flag never authorize later execution.

Input is strict bounded JSON: no duplicate/unknown/aliased fields, no SQL,
endpoint or role properties; at most 128 distinct existing fields, safe logical
identifiers, bounded count/min/max aggregate action lists and valid time ranges.
Snapshot-only version, row-policy and subject-role fields are not accepted as
grant inputs. Existing row-policy references are preserved, never cleared or
implemented as arbitrary predicates; runtime continues to fail closed for
unsupported row policies. Metadata references must exist; an absent field
causes transaction rollback rather than a falsely successful partial grant.
Revocation can contract an unverified/deleted target's configuration without
making it eligible again. No new migration is required.

Get reads one tuple only; there is no unbounded user/PII listing. All write values
are bound parameters. The transaction uses the existing bounded PG business
pool/lock/statement/acquisition budgets. Changes do not enable a disabled source,
weaken TLS/readonly safeguards or update the source MySQL database. Existing
admission and Finalize reload grants and fence in-flight permission shrink.

## Tests and staged delivery

Pure tests cover strict configuration/forged role/unknown SQL, API-Key refusal,
fresh actor demotion and a missing-field zero-row write refusing silent success.
PG fixtures cover CAS/replay/payload conflicts, deny precedence, future ordinary
configuration remaining ineligible, one concurrent CAS winner, audit-fault
rollback, fresh management demotion and in-flight query revocation. These PG
cases and normal/race no-skip checks are prepared, not locally executed.

Full management API/list pagination, purpose policy enforcement, group subjects,
UI, container integration and actual administrator browser acceptance are
separate follow-ups requiring exact-object review and real execution evidence.
This service does not claim those modules or the overall item are complete.
