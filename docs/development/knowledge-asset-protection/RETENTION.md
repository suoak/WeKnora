# P0 retained assets and publication fences

This change is the third dependency PR, based on the journal PR. It introduces
the transactional storage adapter and guards. It does not yet expose trash or
restore to users, and is not sufficient for deployment or main merge.

## Transaction and recovery contract

`recycle.Store.Trash` accepts an internal, authorized selection containing the
observed row timestamp, lifecycle version, and verified SHA-256 resource receipts.
It locks the KB and employee risk key, evaluates configurable policy, verifies
all existing bindings, installs persistent resource holds, revokes old grants,
records Wiki contributions and stable source suppression, then soft-deletes the
row and commits the lifecycle event in one transaction. No file, chunk, folder,
tag relation or physical storage accounting is removed. The full request digest
distinguishes an exact idempotent replay from changed input.

Restoration enters `restoring` first. Publication requires a separately verified
manifest digest and current index readiness, rechecks the recovery time window,
and atomically returns the original ID to `active`. These facts are internal
service inputs; they must never be decoded from a client request. The caller
still needs current ACL, source authorization, conflict and model validation.

Migration 3069 adds recovery records, per-source suppression, employee risk
serialization, KB policy and Wiki contribution holds. Database guards reject
legacy destruction of retained rows, chunks, resource holds and stored object
identity. Rollback refuses to discard any retained asset or Wiki hold; after
first use, use a forward application rollback retaining this schema and guards.

## Read and asynchronous work guards

The installed GORM plugin filters knowledge, chunk and Wiki queries before limits.
Retrieval sends inactive IDs to existing engine exclusions before candidate TopK.
Direct reads and final response scopes recheck lifecycle versions. Resource grant
creation/resolution and file reads use the current document lifecycle. Open file
streams recheck before and after reads; inactive content cannot mint download
URLs or be copied through the catalog file adapter.

Trash also clears the derived KB profile while preserving authored description.
Profile aggregation records each input lifecycle version. Publication locks the
KB against trash and rejects changed inputs, including the error path that would
otherwise restore a previous generated description after a failed model call.
Other cached and derived content still needs the remaining acceptance audit.

For registered objects, physical cleanup locks resource rows in a deterministic
order against retention, checks all matching identities for holds, commits a
deletion tombstone, then performs storage I/O. A failed storage request can retry
through the same stable handle. It cannot leave an active catalog row after a
crash following physical deletion. Enrollment of previously unregistered paths
still needs an equivalent serialization contract in the lifecycle service.

Tasks carry lifecycle versions; Worker admission and write callbacks reject stale
versions, including trash/restore cycles. Old destructive batch/KB tasks refuse
retained assets. This does not authorize clearing historical queues. Deployment
must stop old application/Worker versions before enabling user trash.

## Required follow-up before acceptance

- Wire an authorized lifecycle service that verifies bound storage bytes and all
  necessary attachments, including safe enrollment of unregistered paths.
- Add user APIs/UI, recovery orchestration, real operator audit integration and
  high-risk destructive entry protection.
- Complete source-specific publication and revocation handling, raw SQL/direct
  MCP coverage, cache/statistics handling and targeted Wiki regeneration.
- Validate external index publication races and batch task version propagation.
- Deploy all test components at one reviewed revision; execute the real client,
  provider, permissions, migration and rollback acceptance matrix.

Local SQLite transaction tests cover retained bytes/identity, atomic rollback,
legacy destruction, stable source suppression and recovery authority expiry.
Repository/router tests cover stale Worker rejection, tenant/chunk ownership,
retention tombstones and storage retry. File adapter tests cover read withdrawal.
PostgreSQL tests also exercise concurrent employee admission across KBs.
PostgreSQL variants require the dedicated `asset_journal_test` database and run
in CI. These are integration tests, not the required real environment acceptance.
