# Isolated settlement validation

This workflow accepts only the first creation push of its exact validation
branch, in the fixed repository, with run attempt 1. It has read-only repository
permissions, does not use custom secrets, and performs no deployment.

The 70 required root tests retain their application/test source. Every required
root and named critical child must pass. Any executed skip is a failure. The one
PostgreSQL `bad_json` child is excluded by its exact full name because JSONB
cannot persist that invalid queue payload; a native PostgreSQL rejection check
runs before the suites. SQLite still executes its malformed JSON case.

Three historical regressions are rebuilt from the public main base and checked
source fixtures. They require the exact failure assertions or the expected
bounded pool-wait counterexample. No unpublished commit is fetched or required.

All application subprocesses receive a closed environment with synthetic
loopback PostgreSQL/Redis endpoints. Go version, psql availability, database
identity and input blobs are checked before tests. Both fixture databases exist
only in the ephemeral service container. Do not use this runner with a real DB.

Raw build, SQL and test output stays in temporary runner storage. Only a closed
JSON summary of public commit identity, named test outcomes, regression checks
and vet results is uploaded. It contains no raw logs, local operator paths or
diagnostic records. The Linux runtime result remains unknown until the approved
candidate is actually run.

The exact branch is ci/wiki-settlement-validation-20261227-03. Checkout must
have the single fixed public-main parent and the tree_id from the first push
event. The original 70 roots and 61 required children remain; four strict JSON
null/number/case children are additionally required. Invalid event parsing
preserves the Go exit code. Failure summaries retain closed per-name states.

The revoked selected-source cases first read successfully with the same
generation context, then revoke only the synthetic source. Activation and KB
membership remain checked, a live source query is observed, and the exact
denial must preserve the pending operation, source slot/state and archive count.
The closed diagnostic vocabulary additionally records source_before_revoke.
