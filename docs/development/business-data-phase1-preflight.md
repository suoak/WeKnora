# Phase-one fixture and cross-management preflight

This prerequisite changes only the new phase-one fixture and access-management
lock order. It does not integrate policy/UI production code or change the four
other phase-one P2 findings, identity P2, authorization/error contracts or budgets.

## Fixture refusal and isolation

The shared HTTP and cross-management fixtures use pgfixtureguard. Before a
connection, it requires BUSINESSDATA_PHASE1_FIXTURE_OPT_IN=1, an explicit
postgresql URL with literal loopback address/port5432, postgres login/password,
the exact synthetic_business_data_test database and only sslmode=disable. It
refuses operator/service/passfile/alternate-target environment conflicts.
These are local disposable-CI settings, not a source-database TLS policy.

The authenticated connection must report the expected current_database,
current_user, session_user and TCP identity before any CREATE. A random private
schema is created without IF NOT EXISTS; scoped pools verify current_schema.
Only that generated schema is cleaned up, after rechecking connection identity.
The fixture no longer drops or recreates public and does not manage extensions.
Existing core legacy fixtures are outside this narrow change; they are not
claimed to have gained the new guard.

The CI-only PostgreSQL service is named synthetic_business_data_test. The
opt-in is set only on the two guarded fixture steps. Pure negative guard tests
must actually execute without skips; no missing opt-in becomes a passing gate.

## Actual lock cycle and access-only repair

Previously Access(A -> target B) could hold actor A FOR SHARE and management
advisory L, then wait for B FOR SHARE. Policy(B) could hold B FOR UPDATE and wait
for L. This is a real row/advisory wait cycle in the two existing implementations.

Access now takes actor A FOR SHARE and target B FOR SHARE before L. Policy's
existing actor FOR UPDATE -> L prefix need not change: every users-row lock
comes before L. Access/access shared owner locks are mutually compatible.
Source/grant/audit locks still follow L. Target lookup state is checked after
the operation receipt lookup, preserving idempotent historical replay. The live
actor check and its row lock still span the transaction; CAS and audit are intact.

TestAdminAccessPutLocksOwnersBeforeAdvisory invokes actual Put with ordered
SQL expectations. It fails on exact a817 and passes on the corrected code.

## Explicit policy integration stop

TestPGAdminAccessPolicyPutCrossAdminLockOrdering calls both real Put methods,
not a substitute policy mock. It queues Access and Policy behind a fixture-held
advisory lock to force the old cycle and checks both atomic audits/replays after
the corrected ordering. It uses the same guarded private schema and existing
production lock/transaction budgets.

PGAdminPolicy was absent at a817/195. The reviewed core service is now applied
without its UI/router/handler/container stack. The test retains the explicit
item7_policy_lock_integration build tag. The production service postimage is
byte-identical to reviewed6027ead; both real services compile without an overlay.
Only the old policy test fixture is adapted to the existing default-false role
column. Runtime PG verification is still required, never inferred from compilation.

The dedicated PG workflow now fails explicitly if the policy file is missing,
then requires the real tagged race test's PASS event with no skip/fail/empty
selection. The missing-service prerequisite is now satisfied by this exact
reviewed-core dependency. It does not mean the PG/race gate has run or passed.
Home must review this fixed integration and authorize exact-head CI before any
push/dispatch. Do not replace the guard with a condition, skip or synthetic
success. Original PG15m/test budgets are unchanged.

Native guard/access/policy unit tests and tagged vet passed with no overlay.
The actual two-service PG regression compiles but has not executed.
Actual PG/Linux/race/shared HTTP is NOT_RUN; prior Windows race startup failure
is retained rather than retried. No database, source, deployment or shared-host
change was performed locally.
