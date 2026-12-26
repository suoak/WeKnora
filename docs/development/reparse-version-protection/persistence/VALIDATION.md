# Source-only isolated CI preflight

The candidate is rebuilt on approved public main `77a1a7db81bda9c289c26a091036623737f5a778` as its single parent. The eleven Go/schema files are byte-identical to the reviewed persistence implementation. The original 18-file source surface is retained with necessary CI documentation/script changes; only the runner, its unit tests and one dedicated workflow are added. Internal review indices and evidence are outside the candidate repository.

## Evidence attribution

`VALIDATION-SUMMARY.json` records the previous reviewed Windows execution of the unchanged Go source: 129 named cases, race/count=10/shuffle with 1,290 passes, 84.3% aggregate coverage and package vet/build. It is a sanitized historical record, not a claim that the new Linux job ran. Raw local evidence and exact per-blob source mappings remain internal.

The current preparation runs Python gate unit tests, source/LF checks, YAML/Bash/Python syntax checks, artifact cleanup probes and fresh Windows package checks. An actual isolated local Go experiment uses an empty module cache and a locally generated synthetic file proxy: Go exits zero, emits the download diagnostic on stderr and valid test JSON on stdout. No network or checksum-policy change is needed. Merging those streams reproduces the old JSON parsing failure; the repaired runner preserves separate streams and statuses. The experiment is not a real-module network download or a Linux/PG run.

## Mandatory future run

After incremental review, the only trigger plan is one explicit SHA push of this clean candidate to the dedicated branch and opening one Draft PR to main. Before that action the repository identity/public status, main object, unused branch and absent same-head PR must be rechecked. Do not push private source history, update PR688, synchronize the branch, dispatch manually, rerun, merge or deploy. If preconditions differ, stop for coordinator disposition.

The workflow accepts only `pull_request: opened`, the fixed repository/branch, Draft status and the first attempt. It has `contents: read`, pinned actions, head-SHA checkout and no persisted credentials. `run_ci.py` checks a single approved-main parent and an exact 21-file source surface, then verifies Linux/amd64 and Go 1.26.0 before tests. It executes:

```sh
go test -json -tags reparseversion_postgres -race -count=10 -shuffle=on ./internal/reparseversion
go vet -tags reparseversion_postgres ./internal/reparseversion
go build ./internal/reparseversion
```

Each subprocess has separate private stdout/stderr and an exit file. The parser must accept every stdout record; it rejects malformed JSON, duplicate keys, nonfinite values, blank records, wrong packages, race/build failures and unknown test names. `expected-tests.json` binds all 140 names, each exactly ten times, including the two-process CAS and commit/rollback recovery paths. Failed commands keep their exit code and cannot be rescued by a passing-looking JSON subset. The auditor CLI also requires the recorded test exit and version files:

```sh
python3 docs/development/reparse-version-protection/persistence/audit-pg-log.py test.stdout --exit-code test.exit --version version.stdout
```

The local Python tests cover download diagnostics on stderr, nonzero test/version/vet/build exits, wrong version/platform, missing case/occurrence, skipped/empty selection, mixed streams, bad JSON, duplicate keys/nonfinite/bad UTF-8 records and hashed raw output. These simulations verify runner behavior, not Go race or PostgreSQL semantics.

## Resource and artifact boundaries

The hosted job alone creates its disposable PostgreSQL container, random password and random loopback port. All `PG*` environment and arbitrary DSN overrides remain forbidden. The fixture creates/drops only its own random schema inside the synthetic database. No shared or existing database may be supplied.

Artifact output is allowlisted: source identities, counts, original command exits, test action/name/elapsed records, output hashes and cleanup status. Raw diagnostic/test output, timestamps, environment and credentials are not uploaded. The cleanup step verifies the container ownership label, removes the private temporary streams and emits an upload-safe signal only after artifact checks. Unsafe or unremovable artifacts are not uploaded. The original local evidence is retained internally; runtime raw streams intentionally expire with the isolated job.

Actual Linux race, PostgreSQL SQL/locking/fault recovery and cross-process PostgreSQL execution remain **NOT_RUN**. No push, CI trigger, real resource, shared machine, formal migration or production integration occurred during this preparation. Final object identity, sanitized patch, source mapping, command exits and the unique trigger plan are supplied separately for independent review.
