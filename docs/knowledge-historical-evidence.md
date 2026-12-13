# Historical creator evidence without current membership

Some legacy KB creation actors no longer have a current membership in the
document's workspace. A historical creation relationship does not grant current
access, execution identity or directory access to another workspace.

Migration 3067 adds a separate evidence table linked to the existing historical
attribution primary key. It changes no original document columns and no existing
3066 attribution columns or receipt hashes. Evidence includes the exact tenant,
document, origin KB, canonical account, name snapshot, authenticated KB creation
audit, original audit SHA-256 and capture timestamp. API compatibility actors,
conflicting creators, wrong audit scopes, synthetic/deleted users and creation
events later than the document are rejected.

The read projection uses the captured tenant-local name only for the authorized
document's historical owner. It does not add that person to the shared current
initiator/owner resolver or restore a membership. Current names from another
workspace are not disclosed. The snapshot survives audit retention; account
deletion still suppresses disclosure. Identified acceptance accounts are
explicitly tagged as test accounts.

Use the existing operator connection and checksum helpers through
`scripts/ops/knowledge_historical_evidence.py`. First create a private plan using
`plan --ids-file /private/reviewed-document-ids.json --plan /private/plan.json`.
Use `--test-account-user-id` only for independently identified acceptance accounts.
Review the captured names, scopes and original hashes. Apply requires the exact
plan checksum and a private receipt. It revalidates document, KB, user and live
audit hashes, inserts the supplement and evidence atomically, and appends existing
audit-log events. Interrupted applies recover committed rows without overwriting.

Data-only revert requires exact hashes for both supplement and evidence; changed
evidence is retained for review. Existing 3066 receipts remain valid because their
table is unchanged. Prefer app-only rollback while retaining schema 3067. If
rolling back schema, switch to the previous app first and export evidence before
3067 down; the older app ignores the extra table. Never restore an older database
snapshot over subsequent business writes.
