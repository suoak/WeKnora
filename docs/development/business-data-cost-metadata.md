# Business data verified cost metadata

Migration 003076 is additive and PostgreSQL-only. It neither enables the business
module nor imports metadata, creates grants, changes source accounts or touches
MySQL. SQLite retains its existing schema. Existing 003075 is unchanged.

The catalog loader consumes a snapshot only when its catalog version and source
configuration version both match the current source. Missing or stale verification
leaves compiler estimates/indexes unknown; invalid verified metadata fails with
SCHEMA_CHANGED. Stable sorting never implies an index or primary key. Grouping
verification and unverified relations remain disabled.

A future trusted management importer must read only the configured database and
explicitly authorized tables from MySQL information_schema, map physical keys to
logical catalog fields, and save the complete snapshot with an operation audit and
optimistic version check. No client-supplied assertion can certify an index.
Primary keys must be NOT NULL and match the configured stable key. Index names,
columns, uniqueness, field membership and bounded JSON are validated on loading.

`estimated_rows` is nullable: NULL means unknown and is never replaced with an
invented zero count. A non-null value must carry `estimated_rows_kind=approximate`.
Its provenance is `cost_metadata_source=mysql_information_schema`, and
`cost_metadata_verified_at` records the snapshot observation time. These are
optimizer metadata estimates, never COUNT(*) or a business metric. The compiler's
existing zero/unknown representation remains conservative, including a genuine
zero metadata estimate; all EXPLAIN, authorization and execution budgets still apply.

Source rotation/reconfiguration or catalog generation changes invalidate the
snapshot automatically. An importer must reverify after such changes. This code
does not yet implement the management importer or claim current metadata has
been installed into an application control plane.

Rollback requires disabled policy and sources and no unterminated lease. The down
script holds relation locks around guard checks and column removal in one atomic
DO block. It preserves query/admin audit, usage outbox, credentials and grants.
Re-upgrade leaves cost metadata unknown and requires a new verified import.
Disable the application business switch before rolling back; no production
migration or production source integration is authorized by this change.

The isolated PG fixture applies the actual additive migration after its 003075
schema. Required ordinary/race regressions exercise version invalidation, unknown
metadata, malformed trusted metadata rejection, rollback refusal while enabled or
with an active lease, successful drained rollback/re-upgrade and audit/outbox
preservation. Local unit tests execute without a DSN; real PG cases are not
considered passed until the authorized isolated Linux job executes them without skips.
