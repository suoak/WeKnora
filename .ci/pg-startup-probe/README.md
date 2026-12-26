# Strict disposable PostgreSQL startup experiment

Status: candidate for independent review. Offline unit/mock and syntax checks only; no Docker, PostgreSQL or CI experiment has run.

Only this directory and the separately frozen workflow are publishable. They contain no production channel, identity, target, application table, migration version, business SQL, private path or credential. The two client modules are unchanged allowlisted protocol fragments. All database statements address a fresh synthetic empty `probe_state(marker, flag)` table or generate synthetic messages.

## Fixed image and pre-database gate

IMAGE.json pins the public official Linux amd64 PostgreSQL 17.9 image. The trusted runner anonymously preloads that exact manifest with an empty Docker config. `preflight_image.py` checks the pulled RepoDigest, then saves the image locally and hashes the exact config object from the archive. Manifest digest and configuration digest are different objects. Docker APIs may expose either as Image ID; the script labels the semantics and verifies the saved config independently instead of assuming Image ID must equal the config digest. The archive is read without extracting layers and removed afterwards.

Two short-lived, network-disabled, read-only capability containers use root and postgres respectively; they start no database. They verify absolute `/bin/sh` and `/bin/sleep`, execute sleep 0, check initdb/pg_ctl/psql/postgres lookup, compare actual PATH with image metadata, and require exact 17.9 client/server CLI versions. They test restricted PATH with psql --version. An additional no-service probe targets a path first verified absent inside that new container; it cannot reach a database and sends no SQL. It records only whether the fixed /dev/null password-file setup emits a warning. No raw message is logged or saved.

These independent capabilities select one of four **already frozen** profiles in EXPECTATIONS.json: restricted executable present/absent crossed with warning present/absent. The profile is fixed and logged before any database fixture is created. No database case result is used to change expectations. Unsupported, ambiguous or differing root/postgres capabilities fail the gate; there is no inferred fallback profile.

## Exactly 64 declared observations

Each profile contains all 64 unique keys and explicit contracts: status, finite allowed reasons, first-BEGIN confirmation, current phase, echo count and last confirmed phase, schema/COMMIT/finish confirmations, diagnostic presence, allowed pre-cleanup exit codes and stderr categories. Finite reason/exit-code sets cover declared asynchronous pipe/EOF/exit timing; arbitrary exceptions, generic client exceptions and deadlines are never acceptable negative outcomes.

Three new memory-only PG clusters cover trust, peer and password-required local authentication. No password is set or read. Both protocol adapters run nine orthogonal startup cases per auth fixture, raw empty aggregate controls, and trust-only stdin/message controls: 64 observations total. The fixture default user is explicitly postgres; separate root cases test root behavior without assuming an external default user. The image's actual default metadata is kept separately.

The raw empty aggregate intentionally reaches a SQL-NULL/non-JSON boundary. The framed COALESCE positive control exists only to complete the synthetic protocol over empty data. The two format controls explicitly add -f - in the lab; the primary startup matrix does not. None of these are application SQL changes.

Registry validation precedes accepting each result. Unknown keys, missing fields, wrong status/reason/phase, wrong boolean types, incorrect echoes or confirmations, skips, duplicates, missing observations, invalid exit codes and unexpected diagnostics fail the suite. `PASSED` is emitted only after all 64 contracts and fixture status checks pass. A harness `ProbeFailure` is rethrown; unknown Python, audit, setup, JSON or cleanup exceptions are framework failures, never an expected stopped case. Exception text is not logged.

## Isolation and bounded cleanup

The hosted VM is a trusted orchestrator, not claimed to be disconnected. Test Python receives only a fresh HOME/DOCKER_CONFIG and finite environment; its audit hook prohibits host network/shell operations and Docker access outside newly created, ledgered IDs. Each PG container has network none, private IPC, no host binds/ports, read-only root, no capabilities, no-new-privileges, non-root server, 64 PIDs, 512 MB memory and only fresh tmpfs data/socket/temp storage. Host configuration plus runtime uid/capability checks must pass.

Each protocol case has a 3-second budget. Cleanup waits 0.5 seconds, then kills and waits another 0.5 seconds; a narrow broken-pipe confirmation can wait another 0.5 seconds. Fixture setup/restart commands have explicit bounds. The test process has a 720-second outer deadline with kill after 10 seconds; preflight has 240 seconds, pull has 120 seconds, and the whole job is capped at 25 minutes. These are upper bounds, not delays or retries. Each fixture's sleep 600 lifetime exceeds its own worst declared setup/case/cleanup budget; it is not used as a replacement for forced cleanup.

Python finally blocks remove owned containers. Host EXIT traps and an always-run step invoke the same bounded cleanup helper: only the five possible ledger IDs and the expected synthetic label are eligible. Explicit object absence is idempotent; daemon errors, timeouts, wrong labels and failed removals are unconfirmed failures. Cleanup continues to other IDs and never prints raw errors or identifiers. Host fallback is capped at 45 seconds. Missing final evidence or failed cleanup cannot establish success.

Nonempty stderr still stops immediately, including warnings. Error priority only applies to the same received batch; the code does not wait for later errors. Outputs contain only finite diagnostics and public image/version facts, no raw stdout/stderr or data.

## Execution proposal and limits

The separately pinned workflow checks out the exact push commit, with read-only contents permission, no persisted credentials and a sparse synthetic path. It stages only the eleven manifest files, rejects links and extras, and verifies hashes. Its only proposed trigger is the first branch-creation push to `verify/pg-client-synthetic-v8-20261227`; there is no manual dispatch, PR, deployment or artifact upload. Nothing has been pushed or triggered.

Local unit tests use an audit hook that blocks real processes and network calls:

```sh
python3 -B -m unittest -v test_probe
```

Native success would establish only the public 17.9 synthetic fixture behavior. It cannot prove another image's client version or reconstruct discarded historical errors, and it grants no authority to access another database.
