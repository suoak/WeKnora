# Exact 8c4b1c036 CI observation

Head: `8c4b1c036212582e6075f1f2f88b0f1474ecdb75`. Final snapshot: 2026-12-15T21:02:33.211597+00:00. Model: UNKNOWN.

All six requested gates have actual completed successful jobs; additional Feishu integrity attempt 2 also passed. This is CI evidence, not overall P0 approval.

| Gate | Result | Actual job evidence |
| --- | --- | --- |
| Personal MCP content validation | PASS | [linux](https://github.com/suoak/WeKnora/actions/runs/49637416753/job/152874968194): success |
| App | PASS | [Format, vet, test, and build](https://github.com/suoak/WeKnora/actions/runs/49637416229/job/152874948848): success; [Docker image and production startup smoke](https://github.com/suoak/WeKnora/actions/runs/49637416229/job/152898574731): success |
| Frontend | PASS | [Docker multi-stage image](https://github.com/suoak/WeKnora/actions/runs/49637416436/job/152874963163): success; [Test, type-check, and build](https://github.com/suoak/WeKnora/actions/runs/49637416436/job/152874963884): success |
| Go Lint | PASS | [detect lint modules](https://github.com/suoak/WeKnora/actions/runs/49637416550/job/152874766221): success; [golangci-lint (.)](https://github.com/suoak/WeKnora/actions/runs/49637416550/job/152876244322): success |
| Knowledge asset protection P0 | PASS | [safety](https://github.com/suoak/WeKnora/actions/runs/49637414492/job/152874758768): success |
| Wiki recovery regressions | PASS | [Wiki recovery and provenance regression](https://github.com/suoak/WeKnora/actions/runs/49637414862/job/152874860075): success |
| Feishu content integrity | PASS | [backend](https://github.com/suoak/WeKnora/actions/runs/49637416433/job/152902052647): success; [parsers](https://github.com/suoak/WeKnora/actions/runs/49637416433/job/152902056960): success |

Safety: fixture preparation, service deletion/reparse, real PG isolation and move/copy handler steps each PASS. Actual completed test logs contain no fail or skip terminal events in the three test steps. Recorded pass terminal events: 400 service, 604 PG isolation, 7 handler (include package and parent/subtest events; not unique-test counts). All nine 14k cases, unindexed body guard and rollback, parent/savepoint/source-order/owner guards and prior Wiki revoked/rejoin cases PASS on this exact SHA.

App: format/vet/test/build PASS; Docker image build, complete migration identity verification, and schema93 startup/migration/health step each PASS. Actual golangci-lint job PASS, independently of workflow continue-on-error.

Additional Feishu integrity:

- Attempt 1 remains FAIL: backend job152874767096 stopped during apt-get update, packages.microsoft.com Ubuntu26.04 resolute InRelease HTTP403, exit100. Backend regression step was skipped/NOT_RUN; parser job152874766471 PASS. This was infrastructure, with no backend test assertions executed.
- Coordinator reran failed work at the same SHA. Attempt 2 backend job152902052647 PASS, including dependency installation and security/checkpoint/scheduler/connector regression step; parser result152902056960 PASS carries original successful timestamps. Observer did not rerun, cancel or modify anything.

Method: exact-head discovery and bounded check-suite event listeners, with actual jobs/steps captured after events. One listener encountered subscription/stream EOF, auto-reconnected and timed out; this was promptly reported and preserved, followed by a recovery snapshot and clean subsequent waits. Final App event61 triggered the completed final snapshot.

Source child remains clean and unchanged at 567b96daa0d768318301bacb6a18f8afa03187fe. Previous failed and partial receipts are preserved without reinterpretation. Root-reported native attempt2 PASS is outside this worker execution/verification scope. Root owns native/E2E/deployment/main; no P0 approval, merge or deployment authority.

Immutable evidence:

- C:\Users\admin\AppData\Roaming\orca\chat-scratch\11cc3c3b8f17f7479ed865851a4a920c\8c4b1c036-ci-observer-20261215T201923Z-51317d-receipt.json
- C:\Users\admin\AppData\Roaming\orca\chat-scratch\11cc3c3b8f17f7479ed865851a4a920c\8c4b1c036-ci-observer-20261215T201923Z-51317d-states014.json
- C:\Users\admin\AppData\Roaming\orca\chat-scratch\11cc3c3b8f17f7479ed865851a4a920c\8c4b1c036-ci-observer-20261215T201923Z-51317d-safety-case-events.json
- C:\Users\admin\AppData\Roaming\orca\chat-scratch\11cc3c3b8f17f7479ed865851a4a920c\8c4b1c036-ci-observer-20261215T201923Z-51317d-feishu-integrity-attempt1-state.json
- C:\Users\admin\AppData\Roaming\orca\chat-scratch\11cc3c3b8f17f7479ed865851a4a920c\8c4b1c036-ci-observer-20261215T201923Z-51317d-feishu-integrity-attempt1-diagnosis.json
- C:\Users\admin\AppData\Roaming\orca\chat-scratch\11cc3c3b8f17f7479ed865851a4a920c\8c4b1c036-ci-observer-20261215T201923Z-51317d-feishu-integrity-attempt2-state.json
- C:\Users\admin\AppData\Roaming\orca\chat-scratch\11cc3c3b8f17f7479ed865851a4a920c\8c4b1c036-ci-observer-20261215T201923Z-51317d-suite061.json
