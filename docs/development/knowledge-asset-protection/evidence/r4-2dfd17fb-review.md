# Read-only review: 2dfd17fb42384b63abae228f4383f38f966f89e3 and 35ca6ee2f

Task `task_f436d7ea6630` / dispatch `ctx_5c88888ffd22`. Pinned committed source only; no edits, builds, tests, config, data/queue operations, or nested agents. Runtime personally: **NOT_RUN**. This is a bounded source-closure review of the **external machine grant policy family** only; it is not approval of every resource entry path and not full P0 approval.

## Diffs verified

- `2dfd17fb42384b63abae228f4383f38f966f89e3` changes exactly two files:
  - `internal/application/service/asset_grant_machine_origins.go:64`: `denied` is now replaced only when it is nil, or when the current denial is generic and the new error is a source/private denial:
    `if denied == nil || !knowledgeOwnerSourceDenied(denied) && knowledgeOwnerSourceDenied(err)`.
    Go operator precedence makes this `denied == nil || (!knowledgeOwnerSourceDenied(denied) && knowledgeOwnerSourceDenied(err))`. First source/private sentinel is retained; an earlier generic `ErrForbidden`/`ErrAssetNotVisible` can no longer mask a later source/private sentinel. Dependency and cancellation handling above this block is unchanged (immediate return at `:57-63`), and the `ctx.Err()` after-loop check and `formal` behavior are unchanged.
  - `internal/application/service/asset_grant_machine_origin_scope_test.go:94-110`: adds `TestMachineGrantHistoricalChatPreservesLaterSourceDenial`, exercising the actual loader `RevalidateIssuedGrant` after a historical message-owner token is issued. Binding order is `knowledge` by owner ID, so ordinary out-of-scope A (`grant-doc` in `grant-kb`, endpoint allowlist `["other"]`) returns generic `ErrForbidden` from endpoint scope first; B (`z-source-b-doc` in `source-b-kb`) is held via `feishu_legacy_resources` state `hold`. `CheckKnowledgeSourceAuthority` resolves the hold row to `ErrLegacySourceRestricted`, which the fixed helper now retains over the earlier `ErrForbidden`; the assertion is `require.ErrorIs(..., types.ErrLegacySourceRestricted)`.
- `35ca6ee2fd63857037353660e4fa7d8223a19ad7` changes only `asset_grant_machine_origin_scope_test.go:89`: removes one `&` before `grant` in the dependency test's `RevalidateIssuedGrant` call. `storedMachineGrant` returns `*types.ResourceAccessGrant` (`asset_grant_machine_policy_test.go:59-64`) and `RevalidateIssuedGrant` takes `*types.ResourceAccessGrant` (`asset_grant_revalidation.go:25-26`), so this is a correct one-character compile correction, test-only.

## Assessment

- The sole bounded error-preservation finding from the prior `052eed038` review is fixed as requested. No other production lines changed; the external-machine origin admission, endpoint scope, credential pin, lifecycle/content hash, agent, share, and DocumentReader checks remain identical to the previously reviewed range.
- No new access expansion: a source/private denial still denies unless another knowledge origin independently succeeds through `machineGrantPolicy`; changing which denial error is retained does not authorize any origin.
- The added regression runs through the real `AssetResourceAccessLoader.RevalidateIssuedGrant` historical-token path rather than a synthetic helper only. Caveat: runtime test execution is coordinator-owned and was not performed here; the prior b90 negative attempt reportedly failed at service build (not a bypass reproduction), with 548 other tests passing, which this review does not re-run or promote to runtime PASS.

## Bounded verdict

The error-preservation fix in `2dfd17f` is correct and minimal, and `35ca6ee2f` is test-only. Source closure is supported for the external machine grant policy family covered by these commits; this does not claim global approval of every resource entry path, runtime verification, or full P0 approval.
