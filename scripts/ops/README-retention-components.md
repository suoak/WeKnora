# Component release retention

## Opt-in latest verified backup

This section applies only to `retention_policy = "latest-verified-backup-v1"`
with integer `rollback_groups = 1`, 30 backup days, a component release pin
and no derived pin on the **new** side. Unmarked configurations keep their
existing rules. A count change alone fails. The running pair is independently
protected. The only historical backup is the immediately preceding verified
pair. If either acceptance is missing, stop. Do not skip a release to find a
more convenient backup. A pending deployment blocks cleanup until acceptance
and a successful policy update. No old business approvals are needed for the
rest of the event history.

Use the existing private content-addressed evidence directory and permissions.
The single bundle has the following exact fields.

* `format` equals the policy, `host` is the local host, and `releases` lists
  exactly two existing component-acceptance-v1 digests, newest first. Verify
  both components in each pair, including reused receipts. Keep original
  receipt bytes and their scanned release directories. Approval times must
  cover the respective component verification times.
* `ledger_sha256` identifies an independent publisher document with `host`,
  `events` and `inventory`. Events are newest-first objects mapping app and
  frontend to their original receipt digests, ending at the anchor itself.
  Include every intermediate switch. Inventory maps every canonical scanned
  receipt path to its original SHA256. Preserve earlier ledger documents for
  CAS. The ledger is an external input. Never generate it from a proposed
  selection. Each subsequent rotation prepends one verified event and carries
  the previous live approval forward unchanged.
* `schema` is the clean current APP database version. Only 3074 and 3077
  are supported. Preserve each component's original deployment schema. A
  clean 3077 APP can reuse a 3074 frontend. A schema decrease fails.
  `db_identity_sha256` binds the database identity. `current_sha256` points
  to the actual post-deployment verification with matching schema,
  schema_dirty false, db_identity_sha256, verified_utc, app and frontend
  id/image objects, app_receipt_sha256, frontend_receipt_sha256,
  frontend_revision and true auth, health, old_app_stopped, opening_authorized,
  queue_verified, route_released, direct_app_restored,
  direct_app_scope_unchanged and protected_unchanged. Both direct APP fields
  must be the boolean true: the original authorized 8080 ingress is restored
  without expanding its scope. This is the final post-release proof, not the
  closed maintenance phase. Its exact field set is the fields listed here;
  legacy direct_app_closed (even false), synthetic markers, mixed contradictory
  fields, missing fields and non-boolean flags are refused.
  Verify between the switch and acceptance. A health check alone cannot
  establish database identity. Synthetic markers are refused. A historical
  backup never authorizes attaching an older binary to the live database.
  Require a separate compatible recovery plan and restore verification.
* `reviewer`, `reviewed_utc` and `report_sha256` identify the named review,
  its actual time and substantive .report attachment. Review the complete
  inventory, retained dependencies, protection changes and explicit retirement
  scope. `protection_sha256` uses the existing ordered protection hash.
* `delta` contains the exact previous configuration byte digest `base_sha256`,
  previous `derived_pin` and `component_pin` (null if absent), sorted
  `removed_dirs` and `removed_images` leaving effective group protection and
  sorted `extra_protected_paths` and `extra_protected_images` **removed**
  from explicit lists. Keep independent files, unrelated roots and dependencies.
  Only retired release directories and dedicated unreferenced group images
  may leave explicit history lists. Preserve all unrelated configuration.
* Start with `archive_files = {}` and `retire_images = []`. These lists
  independently bound cleanup. Removing a pin grants no deletion by itself.
  Only reviewed release zip/tar/tgz files under older event receipt directories
  are eligible. Map canonical paths to exact archive_candidate identity rows.
  Database dumps, data trees, directories and unknown artifacts stay outside
  this list. Image IDs must come from older events and cannot be shared with
  either retained pair. Existing mounts, references, stopped containers,
  process checks, tag guards, staging grace and batch bounds still apply.
  Single mode also requires 30 days of image age. It never retires other
  component history. Aging alone cannot add an object to the reviewed scope.

Before migration preserve the existing site validator for the old side of
the transaction. Confirm the old config bytes, old pin, anchor, all effective
protections and independent evidence under a coordinated writer freeze.
Install both reviewed modules together. Use the existing locked
`--update-config PROPOSAL --expected-config-sha256 OLD_DIGEST` path.
Keep the prior configuration and modules available for authorized recovery.
Recheck the inventory, runtime and protections before replacement. Any
unrecognized evidence, conflict, pending acceptance or drift stops the update.
Preview without `--apply` under separate authorization. The preview writes
history and last-run. Check one selected live pair, one historical_backups
entry, same_database_rollback_authorized false, no rollback_sources and every
candidate against the approved delta. No container removal is part of this
policy. Run synthetic regression with
`python3 -B -m unittest discover -s scripts/ops -p 'test_knowhub_retention*.py'`.


## Existing policies


The ordinary path still requires a complete successful current APP/frontend
pair and two complete available rollback pairs. It keeps the 30 day backup
window, staging grace, mounts/process/config protections, all container image
references (including stopped containers), other component history, and batch
bounds. The optional component path supports independently released APP and
frontend versions. It adds protections; it does not rewrite deployment receipts
or turn deployment health into business acceptance.

No site receipt, source revision, image identity, acceptance report, host name,
production configuration or fixed acceptance contract is distributed here.

Business acceptance reports and retention inventory evidence attachments are
UTF-8 text with an optional initial BOM. Admission checks the digest of the
unmodified bytes, then decodes strictly and requires substantive text.
Whitespace-only reports and invisible formatting characters are rejected.

## Approval and immutable inputs

`component_release_sha256` enables a `component-chain-v2` or `component-chain-v3` bundle. The optional
`component_release_directory` defaults to `/etc/knowhub/component-releases`.
The directory must be canonical, root owned and not writable by group/others.
Each `<sha256>.json` or `<sha256>.report` is a root0600, regular, single-link
file; symlinks, duplicate JSON fields and digest mismatches are refused.

Private inputs including the config and proposed config are capped at 256 KiB.
The deployment authority must independently maintain a root0600 single-link
`deployment-history.json` in the same evidence directory. Its only fields are
`host`, `legacy_current` (the original image pair), and `receipts` (newest first,
one object per deployed combination with `app` and `frontend` original receipt
digests). Include every intermediate deployment since the anchor. Reuse the
unchanged receipt for single-component transitions. Adjacent combinations must
change exactly one component. The approved chain must equal the entire journal.
During update only, the old chain may match an exact suffix. Every complete
legacy pair at or after the anchor also needs explicit legacy protection.

Keep the journal outside proposal generation. Verify completeness against the
independent deployment records before bootstrap and serialize journal changes
with maintenance. Admission also compares the ordered event timestamps, exact
original receipt hashes and parent directories discovered independently under
the configured managed roots. Legacy cleanup without a component pin reads
only deploy-status.json, even when a derived adapter is installed. Bootstrap
scans both the current and proposed views for deploy-status.json and names
ending in replacement-result.json. Component updates and cleanup use the same
expanded scan and exclude the same container mounts at every recheck. Each post-anchor event needs one original
and a single-component transition, including the first transition from the
anchor. No transition may be omitted merely because it lacks acceptance.
Do not invent approval for an intermediate deployment. Keep cleanup blocked
until original evidence and the authorized protection inventory support the full chain. An event missing from
all three sources cannot be inferred. Verify scan scope against the release
authority's complete inventory before enabling this mode. A missing journal
blocks component admission. Existing unpinned
legacy installations continue to use the original selector.

Bundle fields:

| Field | Contract |
| --- | --- |
| format, host, schema | `component-chain-v2` or `component-chain-v3`, exact local hostname, supported schema 3074 |
| releases | Newest to oldest release document hashes, with at least the current accepted pair and two accepted component rollback pairs; subsequent updates only prepend |
| legacy_pin | Existing `derived_pair_bundle.sha256`, or null if the installation has no derived adapter |
| legacy_current | The original historical anchor's APP/frontend image map |
| legacy_groups | Complete original selector records (`source_sha`, `images`, `finished`, `metadata`), including original anchor and both rollback groups; all remain protected and must still validate |
| legacy_dirs | Additional original rollback directories, including those returned by the site's derived adapter |
| protection_sha256 | SHA256 of `json.dumps({extra_protected_paths, extra_protected_images}, sort_keys=True).encode()` using actual ordered configuration lists |

Each accepted release references `component-acceptance-v1`: exact host, UTC acceptance
time, `pair_verified=true`, and exactly APP/frontend component objects. Each
object binds receipt digest, full source SHA and tree, full container ID/image,
`verified=true`, release directory and a verification document digest. The
verification binds host, component, receipt, verification time, `result=accepted`
and the original report digest. It must postdate deployment and predate pair
acceptance. Reusing an unchanged frontend's original receipt is supported.

Each component needs a single root-owned 0600 original named with the
replacement-result.json suffix in its approved release directory. This also
applies to a reused frontend carried over from the historical anchor. The
content-addressed copy must match every byte. Do not strip fields, reserialize
JSON, reconstruct missing files from stdout or treat a second copy as another
event. A successful frontend payload includes its journal digest and excludes
write diagnostics. The publisher adds receipt_written and shared_receipt_written
to its console result after persisting the file. Those flags cannot attest to
the contents or replace independent component and pair approval.

The original component replacement receipts remain
`online_validation=ROOT_PENDING` and `global_pass=false`. Supported scopes are
`APP_ONLY_REPLACEMENT_NO_ONLINE_PASS` and `FRONTEND_ONLY_NO_BROWSER_PASS` with
their original success/receipt/stage/schema checks. APP's observed frontend
revision must match the combination at replacement time. Other protocols need
their own review, rather than fabricated compatible receipts.

The independent approver must verify report contents, the original authorized
scope, the actual previous two deployable combinations and all historical
protections before fixing hashes. A digest binds bytes; it does not establish
business acceptance. Existing business reports should be reused within their
scope. Open unrelated performance or user-client validation is not implicitly
promoted to a new retention requirement.

### Historical protection without acceptance

A `component-chain-v3` may reference `component-protection-v1` for historical
transitions whose independent business acceptance is unavailable. The newest
pair must be accepted and live; two older accepted component pairs with
available images and directories are still required. Protection-only entries
never count toward rollback depth or appear in the reported rollback sources.
The preview reports them in `historical_protection_groups`. All their component
images, source revisions and release directories join the protected set before
either deletion plan is built. Existing v2 bundles and unpinned configs keep
their behavior. The deployment event order in the journal and scanned originals
determines chronology in v3; every accepted document still validates its
own deployment and verification times.

A protection-only document has exactly `format`, `host`, `components`, and
`retention_inventory_sha256`. Use the same two component identities and
release directories as accepted records, without `verified` and
`verification_sha256`. The inventory is a root-private content-addressed
`component-retention-inventory-v1` JSON with exactly `format`, `host`,
`components` (identical to the protection record), `inventory_complete`
(true), `extra_protected_paths`, `extra_protected_images`, and
`report_sha256`. The digest identifies a root-private UTF-8 JSON `.report`
with exactly `format: component-retention-review-v1`, `scope`, `reviewer`,
`reviewed_utc`, and `evidence_sha256`. The scope must reproduce the inventory's
host, component identities, and two explicit protection lists. The reviewer must
be identified and the UTC review time may not predate either deployment. Supply
at least one unique digest of a root-private UTF-8 `.report` with substantive
evidence text. An empty report, blank or punctuation-only attachment, missing
artifact, or mismatched scope fails admission. The review and attachments
attest to preservation only. The authorized reviewer verifies their substance.
The two explicit lists must be subsets of the pinned config's corresponding
lists. List any related archives, release and rollback directories, and
images outside the original receipt directories and pair images. Existing
validation requires these objects in the actual protected set. Include the
full tree to preserve if an attempt directory covers only the receipt.
An empty list requires a reviewed inventory establishing no extra objects in
that category. A digest or a boolean does not establish inventory completeness
by itself. Keep apply disabled if the deployment authority cannot prove the
original-event and protection inventories are complete under the managed scan
scope and on the actual host.

Create no business acceptance for the historical transition. Its original
receipt bytes, single-component ordering, image provenance, directory identity,
and the independent deployment journal are checked exactly as for an accepted
pair. If a complete legacy proof qualifies the identical ordered APP and
frontend image pair as a rollback, refuse before making a deletion plan.
Sharing only one component with a different legacy pair remains valid.
The updater verifies protection-only entries through the same locked CAS
and effective protection checks. Old document references remain an exact
suffix; a v3 pin cannot downgrade to v2 or rewrite a prior hold as acceptance.

## Existing site acceptance adapters

`accepted_derived_record` is a deliberately refusing adapter seam. A site that
already has a fixed historical acceptance contract must retain that exact
reviewed validator as a separately reviewed installation delta. It must accept
the keyword `evidence` and read every original through `evidence.read(path)`.
It returns `(derived_record, protected_dirs, report_info)` without mutating
original receipts. Its `historical=True` mode only removes the old live-image
equality assertion; source, host, container/receipt/report bindings and original
acceptance assertions remain enforced. No configured derived pin is silently
ignored if an adapter is absent.

With component mode enabled, the original selector runs against the historical
anchor, and both its frozen original groups and the entire component chain are
protected. All images must still exist with matching revisions; all referenced
rollback directories must still exist below the existing scan roots. Missing
old evidence keeps retention refused rather than reducing the rollback depth.

## Serialized configuration update

The programmatic API is `execute(config_path, state_dir, apply=False)`.
Passing an in-memory config is refused. CLI and programmatic cleanup use
`STATE_DIR/execution.lock`. The update command uses the same lock and never
calls cleanup. Configuration is loaded after acquiring the lease. Every consumed
original (config, receipts, approval documents, reports, source files) is watched
and rechecked before mutation. Before every deletion the mixed selector and
receipt inventory are revalidated as well.

Once separately authorized, update with a root0600 proposed configuration and
the exact digest of the current original configuration:

```sh
python3 /opt/knowhub-retention/knowhub_retention.py \
  --config /etc/knowhub/retention.json \
  --state-dir /var/lib/knowhub-retention \
  --update-config /root/retention-proposed.json \
  --expected-config-sha256 ACTUAL_CURRENT_CONFIG_SHA256
```

This command performs read-only runtime/health admission plus one atomic config
replacement. It is not an offline preflight and is not a cleanup command.
`--apply` cannot be combined with it. All existing config keys remain identical
except the component pin and additions to explicit protections; the evidence
directory can be added at bootstrap and is fixed afterwards. Existing derived
pins, scan roots, policy, component histories and deletion bounds cannot drift.
An existing component chain must be an unchanged suffix of the new chain;
historical groups/directories and actual effective selections cannot shrink.
CAS or original-byte drift fails before replacement. The lock file is never
deleted/replaced. All updaters must use this entry, not edit config beside it.

The update is atomic for the config file, with file and POSIX parent directory
fsync. It cannot atomically install Python code or synchronize another deployment
system. Code installation belongs to the central release queue, with the timer
quiesced, existing service work naturally settled, exact original code digest
CAS, the same execution lease, and both modules installed as one reviewed
version. Preserve all previous code/evidence/config for rollback. An updater must
not run through a sandbox that makes `/etc` read-only; the scheduled cleanup
service's existing read-only system protection need not be relaxed.

## Offline tests and release handoff

Python standard library only, no Go/dependency installation required:

```sh
TMPDIR=/tmp PYTHONDONTWRITEBYTECODE=1 python3 -I -B -m unittest discover \
  -s /src/scripts/ops -p 'test_knowhub_retention*.py' -v
```

Use a disposable Linux container with an **already present pinned Python 3.9+
image**, network disabled, no Docker socket, read-only source mount at `/src`,
read-only rootfs, private writable tmpfs `/tmp` (mode1777) and separate root and non-root test UIDs.
For the full safety workflow, also run discovery with `test_knowhub_*.py` and
`test_capacity_monitor.py`. Non-root synthetic fixtures substitute only the
test UID for file ownership. Production owner rejection runs separately
without that substitution. Both Linux runs must have no skipped tests.
Do not pull images, connect production mounts or run operational main/dry-run.
The tests create only synthetic temporary files; Docker/HTTP/mutations are
mocked. Linux must exercise POSIX modes, symlinks, hardlinks and flock. Windows
explicitly skips unsupported symlink/POSIX cases and cannot certify those checks.

Before release, a different model independently reviews the net patch and the
separate site delta. Join the already approved business reports to immutable
inputs; list missing bindings explicitly without issuing placeholder approvals.
Resolve original-versus-stdout receipt identity and historical rollback inventory
with the existing release owner. Only then merge generic code and schedule the
central installation. Post-install acceptance separately verifies service, timer,
original receipt identity and resulting run receipts; a unit suite or a merge
does not prove production cleanup succeeded. First failures are emitted to stderr
before state writes so read-only state failures do not hide the admission reason.

The updater loads the proposal file under the lease, repeats full admission
after candidate fsync, compares image and receipt inventories, protected path
identities and original bytes, then replaces the config. This protocol assumes
a common state directory and cooperating writers. Keep deployment and manual
edits quiescent throughout maintenance. Independent filesystem and runtime
changes cannot be made atomic with a file rename.

## Installation and deletion boundary

Install the reviewed main script and knowhub_retention_components.py from
the same revision together in the protected program directory. A configured
derived pin additionally requires the reviewed site adapter in the main
script. Keep private site inputs and the adapter outside the repository.
During maintenance, pause the timer, let the existing service finish, and
serialize deployment, archive writers, configuration and cleanup using the
same execution.lock inode. Installer holds the lease for installation and
releases it before invoking the updater, which acquires the lease itself.
Keep other writers quiescent through the dry run and protection review.
Do not allow apply if this coordination cannot be enforced.

Updates and cleanup exclude the same container mounts. Preserve tagged images
for separately coordinated retirement. Only full immutable, untagged IDs can
be removed without force or pruning. Inventory failure aborts reconciliation.
File deletion requires POSIX directory descriptors, a root-controlled parent
and regular file, fresh identity and signature checks after recording intent.
A relative unlink cannot atomically compare an inode against an uncoordinated
writer. Never enable scheduled deletion alongside such writers. After a failed
configuration directory sync, check the actual config digest before retrying.
