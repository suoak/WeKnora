# Continuing an ordinary body after mixed or paged retrieval

Complete-search credit still controls opening a separate forced generation.
It is sticky and is not repaired by this change. A successful mixed read/search
batch or a page with `next_offset` can lose that credit without invalidating the
passages it actually returned. A list's real continuation field is `next_page`.
Neither continuation field proves the whole document, corpus, or task complete.

The additional admission applies only to a still-active retrieval turn wired for
the existing strict pending-input snapshot and carrying the Web knowledge scope.
It inspects already returned, namespaced body rows and rejects failed, malformed,
truncated, omitted, degraded and coverage/ACL-failed results. Scope presence only
classifies the workflow; it does not grant permission or add a namespace query.
The provider receives the unchanged page metadata, original tools and live
transcript. The model must still request any necessary page or other work.

Only the same already admitted provider stream receives the original answer
window. Thinking, empty frames and an unproved candidate cannot reserve time.
A raw tool request before retrieval ends withdraws the candidate and executes
under the original retrieval context. A tool request after that boundary fails
closed without dispatch. No second generation replaces a locked or rejected
stream. Pending instructions, incomplete EOF, transport errors, unknown writes
and real revocation retain their original rejection behavior.

Full live proof and synchronous publication are unchanged. A proof begun before
the retrieval cutoff that returns after it must refresh the strict snapshot and
the complete live proof before its unsubmitted source write. The exact-fresh
signal is not a retry grant for a failed authorization or an attempted write.
The existing 180-second retrieval, 60-second authorized-body idle window,
240-second overall limit and any shorter caller boundary are preserved.

The QA721 fixtures use the eight reported round starts, 13 searches and one
read, a provisional body at 171.077s and synchronous validation crossing 180s
to 181.327s. The actual production payload, timer origin and reason for the
reported Forbidden are unavailable in the three sanitized files. The first
fixture batch is anchored at time zero for a scheduling counterexample, rather
than a claim about the production retrieval clock. The page payload is synthetic
and includes a clear unread-page limitation, not invented complete evidence.

The tests use real `testing/synctest` time and the existing strict queue snapshot,
Web scope validation, Prepare/CommitPublication and exact pre-write refresh path.
They cover required next-page execution, late tools, partial EOF, first-frame
denial, uncited-workspace revocation, denial joined with deadline, unknown append
outcome, pending input, caller stop/deadline and idle/overall limits. They do not
exercise the real Session store/seal, database driver, provider transport, UI or
persisted reconnect path; those remain Home integration checks. No local Go was
run while preparing these commits, so their red/green outcomes remain unverified.
