This is a test-only transaction ownership foundation, gated by
`portal_tx_final_probe`. The default application path and its original fresh
late checks remain unchanged. This is not a bulk SQL or performance qualification.

The dispatch-only workflow accepts an exact reviewed commit. Its disposable
ParadeDB service shares only a Unix socket with the job container. The tests
accept no DSN argument or credential file: a fixed `/work/pgsocket` connection
creates uniquely named synthetic databases and drops only those owned fixtures.
No production/test-host DB, staff identity, DPAPI or external model is used.

`required-tests.json` freezes 17 top-level tests, all ten original G mutation
scenarios, both source-proof modes and eight receipt/source corruption cases.
It also freezes the original predicate and M60dd foundation source bytes.
`audit.py` requires actual passing events; missing tests, skips, compiler failures
and failed subcases cannot be counted as successful PG proof.

The source fixture explicitly seeds synthetic persisted serving state. It uses
real resource registration/binding, local files/manifests, import/resource/attempt
rows, chunks, a stored synthetic vector and receipt fingerprints computed from
those rows. It exercises the original DB verifier, source proof, exact read scope,
transaction-bound readers and model metadata repository, then the original fresh
late fence. It does not claim to run import, a parser, embedding inference or the
atomic publisher. A source capability must actually be present; `UNSUPPORTED`
and a silently omitted document cannot satisfy the positive assertion.

PostgreSQL execution is pending review and authorization. Local Python tests
only validate the completion audit using synthetic events. They do not execute
the Go protocol or establish any SQL/latency result. Single RR verification still
cannot replace the original fresh late checks: no all-writer fence exists, and
filesystem/remote source operations are not atomic with the database snapshot.
