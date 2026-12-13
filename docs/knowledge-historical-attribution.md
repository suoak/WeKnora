# Historical attribution supplements

Legacy documents keep their original submitter evidence. An operator may add a
separate `historical_owner` attribution when no verified submitter can be resolved.
It describes responsibility inferred from a knowledge base, not the document's
actual uploader or a sync initiator. OAuth authorizers retain their separate role.

The operator prefers a unique, tenant-scoped `kb.created` audit actor. Otherwise it
uses a valid registered `knowledge_bases.creator_id`, explicitly labeled as a
registered ownership record: historical migrations may have assigned that field
to a workspace owner. Deleted users, compatibility accounts, blank names and
people outside the document's tenant are excluded. Conflicting creation audits
never select an arbitrary audited person.

## Read-only baseline, 2026-12-13

The production snapshot contained 9,002 historical documents: 1,987 with verified
submitters, 5,853 additional documents associated with a unique KB creation actor,
1,145 associated with a valid registered KB person, and 17 with no valid person.
These are pre-apply counts, not a claim that production has been changed.
Person coverage after supplementing all eligible rows would be 8,985/9,002
(99.81%); verified submitter coverage remains 1,987/9,002 (22.07%).
Unresolvable records display the neutral historical-record label. Empty detail
fields display “not recorded”; they do not invent people, triggers or dates.

## Migration and rollout

1. Run the Go attribution/isolation and migration tests, native PostgreSQL operator
   tests, frontend type/build/localization checks and both browser views.
2. Back up current deployment configuration and database using the normal release
   process. Capture hashes of original knowledge rows and publication evidence.
3. Apply migration 3066 on the selected database and deploy the reviewed paired
   APP/Frontend images through the normal queue/model drain and release gates.
   `AUTO_MIGRATE` stays disabled in production.
4. From this exact reviewed repository checkout, create a private plan:

   ```sh
   python3 scripts/ops/knowledge_historical_attribution.py plan \
     --docker-container APPROVED_POSTGRES --plan /private/history-plan.json
   ```

5. Review counts, basis, tenant and original KB per candidate. Bind apply to the
   emitted SHA-256 and private plan path:

   ```sh
   python3 scripts/ops/knowledge_historical_attribution.py apply \
     --docker-container APPROVED_POSTGRES --plan /private/history-plan.json \
     --expected-plan-sha256 REVIEWED_SHA256 --receipt /private/history-receipt.json
   ```

The target cluster/database and native submitter SQL hash must match the plan.
Each batch revalidates all original document columns, current person evidence and
tenant membership. Changed candidates are skipped. The only inserted records are
the sidecar and append-only batch audit events. No knowledge, content, metadata,
ingestion record or publication-proof rows are updated. Each supplement retains
its originating KB, basis, audit IDs, timestamp and batch UUID after a document
move or source deletion. Knowledge deletion cascades to its sidecar.

An interrupted apply may resume with the same plan and receipt. It reconciles
committed rows against the reviewed plan and prior receipt hashes; changed or
missing receipted rows refuse resume. Keep plan and receipt private, outside Git.
There is no HTTP write endpoint or client metadata identity fallback.

After apply, verify exact original-row and publication-proof fingerprints, tenant
isolation, unchanged real submitters, coverage counts and both frontend views.

## Rollback

Prefer an application-only rollback: the prior application ignores the sidecar,
and all original document columns remain unchanged. To remove supplements, use
`revert` with the same plan, expected SHA-256 and receipt. It deletes only rows
whose tenant, document, batch and complete sidecar hash match, and appends rollback
audit events. Changed supplements are retained for review. Do not restore an old
database snapshot over newer business writes.

Migration 3066 down drops only the sidecar and its index. Export supplements first
if using schema rollback; this is unnecessary for an application-only rollback.
