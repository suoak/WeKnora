# Isolated test-host retention verification

`scripts/ops/knowledge_asset_retention_test_host.py` stages an exact Git SHA using
the existing pinned SSH/DPAPI operator connection. It archives the lifecycle
packages, actual migrations, Go manifests and the required local SDK replacement.
The worker verifies archive integrity before extracting validated regular files
and directories into a new owned path.

The runner takes the existing process-held host resource lease, checks capacity,
CPU, memory and IO pressure, and creates only its own Docker network and two
containers on an internal Docker network. No host ports are exposed.
PostgreSQL uses the dedicated synthetic
`asset_journal_test` database. The Go runner uses pinned local image IDs, a fresh
module/build cache and `go test -json -race ./internal/assetlifecycle/...`.
The host cannot reach module proxies. It copies only the selected public module
archives from a stopped SDK container with a verified image identity into its
own read-only file proxy. Go checksum verification against the pinned `go.sum`
remains enabled. The donor container is neither started nor modified.
No existing application credentials,
databases, workers, queues or volumes are mounted into either container.

Resource limits are 512 MiB/1 CPU for PostgreSQL and 2 GiB/2 CPUs for Go, with
bounded process counts and no additional swap allocation. Admission reserves
3 GiB each for peak disk and memory, in addition to the established host reserve.
The worker records its source/image identities, admission receipt, exit status
and log digest. It stops only its labelled test containers after testing and
retains them for inspection; it does not remove old instances or tasks.

```powershell
python scripts/ops/knowledge_asset_retention_test_host.py start <40-character-sha> --attempt 1
python scripts/ops/knowledge_asset_retention_test_host.py status <40-character-sha> --attempt 1
```

A rejected admission exits with status 2 before staging. A failed or timed-out
launch must be inspected through `status`; do not replay `start` against the same
path. Each attempt has a new directory/container identity and preserves earlier
receipts. An initial launcher attempt failed before creating any containers
because the host's older Python lacks a newer pathlib API. Extraction now uses
validated members and APIs supported by that host.

On source `2ecd15c79d9e58d4463cd36e114aeaad933d764b`, the first container run
stalled before tests while downloading modules; only its own runner was stopped.
The next offline-cache attempt passed. Source
`699cce8008cddbf25bae795710fb49271e8411b8` then passed on the internal network,
with 52 passing test/subtest events and no failed test events. Its PostgreSQL and
Go containers were stopped and retained.
After the authorized host consolidation, source
`cbdf54e57cc538ce28e590bb3b457a7f24429ab8` passed 71 test/subtest events with no
failures, including exact manifests, retained binding concurrency, permission
snapshot preservation and migration 3070 rollback. Its task containers stopped
normally. See [consolidation and MySQL isolation](TEST_CONSOLIDATION.md).
See [host receipt](evidence/retention-test-host.json),
[case list](evidence/retention-test-cases.json), and
[all attempt receipts](evidence/retention-test-attempts.json).

This verifies real Linux/PostgreSQL transaction behavior on the test host. It
does **not** deploy the application/Worker/frontend/DocReader/MCP stack, verify
office document/provider flows, or constitute the required P0 E2E acceptance.
The full acceptance and merge gates remain in [STATUS.md](STATUS.md).
