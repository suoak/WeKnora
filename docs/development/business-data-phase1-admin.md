# Phase-one live platform administrator gate

Owner decisions item36/e1991 and item7/e2024 restrict the initial business
family to existing live, active platform SystemAdmins and the original nine
readonly tables. An identity-only personal key is not a business grant.

This local implementation adds a necessary condition to existing business
authorization. It does not replace source/table/field/action/row-policy grants,
Origin, expiry, revocation, quotas, SQL protections or terminal audit.

## Enforcement and authority

`PGPersonalAuthority.LoadAuthority` and `PGSourceConfigs.LoadGrant` read the
authoritative users row before source/catalog/grant reads. Admission locks the
same owner row before key/source/grant/policy checks. Finalize reads the same
live role under the normative owner-first lock order before releasing bytes.
User active/deleted/SystemAdmin flags come from PostgreSQL, never a JWT claim,
an API-Key capability, source organization, name, frontend flag or role cache.
No cross-request role cache is introduced.

A role denial has the neutral PERMISSION_DENIED category, without source/table
existence details. If a successfully encoded in-flight result loses its owner
role before Finalize, its candidate bytes are discarded and the attempt is
finalized revoked_before_return. Existing disabled/deleted/key-revoked checks,
BEGIN-before-business-authority, final audit/outbox, budgets and error strings
remain in place.

The knowledge family and Personal identity primitive are unchanged. An ordinary
knowledge user continues through the existing knowledge authorization chain.
The shared Personal MCP endpoint still accepts an opaque personal key, not a
JWT query shortcut. JWT is the separate management-session boundary; its actor
must also be live-checked, and management writes reject every API-Key principal.

## Local synthetic verification

The new PG cases cover three-tool denials and audits, positive administrator
with grants, administrator without grants, pre-admission and pre-finalization
demotion, metadata output fencing, concurrent in-flight demotion, disabled and
soft-deleted owners, revoked/expired/rotated keys and another administrator's
ungranted identity/key ownership. Positive fixture users explicitly opt into
SystemAdmin; the synthetic users column defaults false. Production migrations
and role defaults are unchanged.

`TestPersonalPhase1SystemAdminPostgresSharedHTTP` exercises the real shared
Personal dispatcher against a disposable PG fixture: business discovery/call
denials despite forged admin/tenant headers; ordinary knowledge-family
compatibility; positive administrator metadata and business Origin isolation;
fresh demotion; rejection of a JWT supplied as a personal bearer. The knowledge
callback and identity resolver are synthetic ports, not a claim of actual
personnel authentication or full knowledge retrieval acceptance. Successful
MySQL query execution is covered separately by the core synthetic SQL port,
not by this HTTP metadata fixture. No source MySQL connection is opened.

The existing isolated PG workflow adds exact normal/race required names and a
shared-HTTP race JSON no-skip/no-failure assertion. It retains existing budgets,
test protections, PG17 service and migrations. The assembly job remains DB-free;
the new PG HTTP fixture runs only in the separate disposable-PG job.

Local native core unit tests/vet have evidence in the external author report.
PG, shared HTTP and Linux runs have not executed for this candidate. Native
Windows race exits before the first test (0xc0000139); that is not a passing
race run. No skipped database fixture is counted as PG verification.

## Separate remaining delivery

The access-list control-plane service is a subsequent local commit. Existing
policy/UI slices remain separate reviewed objects. HTTP management routes,
container wiring and browser operations must be integrated and reviewed before
an operator can use them; this gate commit does not pretend they exist.
Five policy consumers, four management modules, trusted metadata import,
profile enrichment and actual approved administrator/Key/client/nine-table
acceptance remain incomplete. The original source scope is OWNER_CONFIRMED;
no new connection, person list, source write, production schema3074 migration,
shared test-machine use, deployment or permission expansion is authorized.
