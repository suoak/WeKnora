# Authorized 8c deployment and actual verification PASS

Task task_f85cb522deec; dispatch ctx_a3943111a454. Actual model metadata: UNKNOWN.

Frozen source SHA: 8c4b1c036212582e6075f1f2f88b0f1474ecdb75. Sole authorized existing test stack on 172.30.232.42. Deployment attempt1 completed PASS at 2026-12-15T21:32:12.874999+00:00; independent existing helper --verify for the same SHA/attempt returned PASS at 2026-12-15T21:32:57.996378+00:00. Scope is current runtime identity/readiness, not business E2E acceptance.

## Exact authorized execution

Unchanged resource probe ran 8 times from 2026-12-15T21:22:21.658614+00:00 to 2026-12-15T21:31:16.455718+00:00, no more often than once per60 seconds, with60-second sleeps. The first admitted candidate was 21:31:16 UTC: io_full_avg100.05, active_task_containers0. Earlier samples were blocked solely by I/O pressure; no deployment command was run while blocked.

Exactly one deployment launch was issued in this task:

```powershell
python scripts/ops/knowledge_asset_deploy_application.py 8c4b1c036212582e6075f1f2f88b0f1474ecdb75 --attempt 1 --retry-preflight --replace-source-sha 2dfd17fb42384b63abae228f4383f38f966f89e3
```

The prior settled receipt (21:04:21–21:04:22 UTC) was FAIL RuntimeError with reason BLOCKED resource admission, components{}, stopped_legacy_workers[], and is preserved in prior-deployment-receipt-000.json. The helper also preserves its unique deployment-before-retry receipt remotely. Launch returned RUNNING pid2092935. It was not rerun. One status observation after60 seconds returned finished PASS, followed by the authorized --verify command. No unknown/inflight retry or recovery action occurred.

Full deployment admission was ADMITTED at 2026-12-15T21:31:27.120965+00:00, planned disk8589934592 bytes (8 GiB), peak memory10737418240 bytes (10 GiB), io_full_avg10 0.01, memory_full_avg10 0, active_task_containers0. Helper retained its existing lease, image and backup guards.

## Runtime evidence

| Component | Current container ID | Immutable image | Actual readiness |
|---|---|---|---|
| docreader | 61209afd2d3d77c34d755b66dcf7827e04d7d005f9912e758ab1abcd0be49f0e | sha256:7927716f942a36798b6b5f4e49c73773f793a239b1e4ff29fdb5ef000e022029 | running, healthy |
| app | 56c4ee695e0e4b14c6d1b959d30c4566e0275f70058e8ca8b5f98c151fe3f823 | sha256:939be0a259d26c4ce2a2d72b88ac0576632cf1a043173ce3aee740407336b5d4 | running, Docker health field null |
| frontend | 136937e1c9e0698e827430542f94c08b693ffe135b606784c98b387d94969302 | sha256:c7fe5e1991dab51b847c881050978889fcd0bb88529b1533b05f65e6010edfd6 | running, Docker health field null |

All three verified source revision labels equal the exact frozen8c SHA. API /api/v1/system/info reports version asset-p0-test, commit_id8c4b1c036212582e6075f1f2f88b0f1474ecdb75 and db_version3072, equal to expected schema3072. App entrypoint ./scripts/docker-entrypoint.sh, working directory/app, automatic-host-pid worker identity, Redis DB15. Actual running app binary SHA256:

90d80f026ac25161445dc42e6a3208cfe3ab1dfbb10fb7b7b8cb1a313b0de9f7

It equals the supplied native application attempt2 build hash. App/frontend do not have Docker health-status strings; do not describe them as Docker healthy. Existing deployment readiness and actual API/runtime verification passed.

The three prior2df components are verified stopped with restart_policy=no:
- App759b29195838f6ac2b5936e722d7a6ad219c8c276bc7e15c18a10f7834177247.
- Frontend8300c34feec9244d8bd2244af23fc55b5c40b19319cb69ea8d3d95dd3db35da3.
- Docreader2a167d94957a7ed78d12f8de4cc954fb6ea3f414f840b5c21fb20d256beced14.

Database backup receipt SHA25686f25933befc80d2cef68026e6e3d033fd3ba391c728a5168d8e2710835a7ce9. Backup content was not opened. Existing Redis DB15 was retained as DB15; helper reports89 keys before and89 after. That is a key-count preservation observation, not a proof that every dynamic value stayed byte-identical. MySQL PID before/after and at verification is1518; no manual MySQL operation occurred.

## Preserved evidence and remaining work

Unique outside-repository directory contains exact exported final receipt bytes, actual verification receipt bytes, prior receipt observation, resource snapshots, launch receipt and hashes. Files were exclusive-created and set read-only. receipt-hashes.json records all file hashes. Key hashes:
- raw-application-deployment.json:351a1425006ef6e3eacd5d50238d06e9c1e0360b42c561758b8c56f8a3fbd1da (3223 bytes).
- raw-application-deployment-verification.json:037514271d905c9339d61f5c0269b5b35b7de51bc0bbf0c2d378cd5de257509a (2305 bytes).
- prior-deployment-receipt-000.json:81cd625cdaa9743629d6531016f211ca355de65f01f82e2a986b07834f3eb175.

Root-supplied prior gate/native test success is context, not rerun by this deployment worker. Business E2E remains NOT_RUN by this task and is now root's next step. Historical Feishu/control strategy was not resumed, restored or changed. No extra tests/builds/workers/business API mutations, manual service operations/rollback/resume-stopped, cleanup, source/script/threshold/auth/model changes, production operation or cross-space QA action were performed. All service mutations were solely those of the authorized existing guarded helper.
