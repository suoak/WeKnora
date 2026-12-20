# Independent Source Review: Savepoint-Lived Advisory Marker Lease (`9a1cb97c2`)

- **Task / Dispatch**: `task_5853ede2b076` / `ctx_e3d5127645c7`
- **Pinned Commit**: `9a1cb97c26813a6f41267b58d2389caace940891` (`internal/types/asset_task.go`, `internal/types/asset_write_parent_lock.go`, `internal/types/asset_write_parent_lock_test.go`), inspected read-only via `git show` (plus `pgx/v5@v5.9.2` and `gorm.io/gorm@v1.31.1` module source for driver/ORM behavior).
- **Constraints honored**: Read-only; no repository edits, builds, vet/test runs, host/config/credential/browser operations, or nested workers.
- **Runtime**: `NOT_RUN` by this reviewer (coordinator reports local nil-statement test and `types` vet passed under installed Go 1.26.11; new real PostgreSQL tests `NOT_RUN`).
- **Model**: Session settings report `Gemini 4 Hydrogen (High)` (raw setting identifier `Gemini4Hydrogen`); no runtime model probe executed (`NOT_RUN`).

---

## 1. Review Findings on `9a1cb97c2`

No **Critical**, **High**, or **Medium** defects were found in `9a1cb97c2`. All targeted invariants (savepoint rollback lifetime, marker identification/ownership, SQL/cancellation error propagation, `WithAssetTaskRows` per-invocation memoization, nil `Statement` safety, and zero request-context authority leakage) hold statically, with two minor **Low** hardening observations:

1. **Low — `WithAssetTaskRows` empty `kb` leaves `parentsHeld` untouched (`internal/types/asset_task.go:324-326`)**:
   - In `checkParent(tenant, kb, knowledge)`, `if kb == "" { return nil }` returns without setting `parentsHeld = false`.
   - If every scanned row had `KnowledgeBaseID == ""` and `ParentKBID == ""` (e.g., malformed row/fixture) and `proofs` were empty, `parentsHeld` (initialized to `len(rows) != 0`) would remain `true` and omit `FOR UPDATE` on `knowledges` (`:359-361`).
   - Downstream `checkAssetTaskResource` (`:416`) still rejects `proof.KBID == ""` with `ErrAssetTaskSuperseded`, so no write can proceed; still, setting `parentsHeld = false` before `return nil` when `kb == ""` ensures an empty `kb` can never skip parent locking.

2. **Low — `pg_advisory_xact_lock` vs non-blocking `pg_try_advisory_xact_lock` (`internal/types/asset_write_parent_lock.go:96`)**:
   - `marker` uses 64 random bits from `crypto/rand` (`:91-95`) in the `(int4, int4)` advisory namespace (`objsubid = 2`, disjoint from the repo's 1-arg `int8` / `hashtextextended` locks at `objsubid = 1`), making collision probability negligible (`~N^2 / 2^65`).
   - Using `pg_try_advisory_xact_lock(?,?)` with a small retry loop on collision would guarantee non-blocking acquisition even if an external session ever held the same random pair.

---

## 2. Verification of Invariants (Static)

- **Savepoint & transaction lifetime (`internal/types/asset_write_parent_lock.go:75-103,114-129`)**:
  - `HoldExactDocumentAssetParents` checks `tx == nil || tx.Statement == nil`, `AssetLifecycleGuardsEnabled(tx) && tx.Name() == "postgres"`, `ConnPool` transaction (`Commit()`/`Rollback()`), and `ExactDocumentIdentity(tx.Statement.Context)`.
  - `lockAssetWriteParents(..., "SHARE")` acquires `knowledge_bases FOR SHARE` then `knowledges FOR SHARE` **before** `SELECT pg_advisory_xact_lock(?,?)`. Because both row locks and `pg_advisory_xact_lock` are bound to the same PostgreSQL subtransaction, rolling back a savepoint created *before* `HoldExactDocumentAssetParents` releases the `SHARE` locks and the marker together; `CheckAssetWriteParentsHeld` then queries `pg_locks` and returns `(false, nil)` even though `outer.Statement.Settings` still retains the struct, and a subsequent `HoldExactDocumentAssetParents` in the same outer transaction re-acquires `SHARE` locks and a fresh marker (`:81-84`). Conversely, rolling back to a savepoint created *after* `HoldExactDocumentAssetParents` retains both the `SHARE` locks and the marker.
- **Marker identification & `pgx` type mapping (`:95-96,125-128`)**:
  - `int32(marker[0]), int32(marker[1])` passed to `pg_advisory_xact_lock(int4, int4)` correspond in PostgreSQL `SET_LOCKTAG_INT32` to `classid = (uint32) marker[0]` and `objid = (uint32) marker[1]` with `objsubid = 2`, matching `classid=?::oid AND objid=?::oid AND objsubid=2` with `lease.marker[0], lease.marker[1]` (`uint32` via `pgx/v5` `Uint32Codec` binary/text encoding).
  - Filtering `locktype='advisory' AND pid=pg_backend_pid() AND granted AND mode='ExclusiveLock'` restricts matching to an actually granted exclusive marker held by the current backend.
- **Error & cancellation propagation (`internal/types/asset_write_parent_lock.go:108-129`, `internal/types/asset_task.go:319-350`)**:
  - `CheckAssetWriteParentsHeld` propagates SQL, canceled-context (`tx.Statement.Context`), and closed-transaction (`sql.ErrTxDone`) errors directly; `WithAssetTaskRows` aborts immediately on `err != nil` without omitting locks, and `AssetWriteParentsHeld` preserves fail-closed `bool` (`err == nil && held`).
- **Memoization & no request-context authority (`internal/types/asset_task.go:318-350`, `internal/types/asset_write_parent_lock.go:75-124`)**:
  - `WithAssetTaskRows` memoizes `(tenant, kb, knowledge)` in `checkedParents` once per invocation (no per-chunk `pg_locks` round-trip) while still reading `parents` (`:367-370`) and running `checkAssetTaskResource` (`:416`) and `AssetTaskRowPredicate`.
  - Context-only copying (`db.WithContext(tx.Statement.Context)`) remains rejected by `Settings` + `ConnPool` checks (`lease.pool == tx.Statement.ConnPool`).
- **New tests (`internal/types/asset_write_parent_lock_test.go:14-56`)**:
  - `TestAssetExactParentLeaseRejectsAbsentStatement` covers `nil` and `{}` `*gorm.DB`.
  - `TestAssetExactParentLeaseTracksSavepointRollback` covers nested rollback releasing both marker and `knowledge_bases` lock (`FOR UPDATE NOWAIT`), re-proving on the same outer tx, later-savepoint preservation, and closed-transaction error propagation via `CheckAssetWriteParentsHeld` (runtime `NOT_RUN`).
