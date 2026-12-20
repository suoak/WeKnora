# Read-only source review: aec7b9c7c..498de8df2e0954f1ad1a34b38a6644ed69b86e29

## Method and disposition

- Read-only review of committed pinned three-file diff (`asset_grant_authority.go`, `asset_grant_machine_policy_test.go`, `asset_grant_machine_residual_test.go`) and necessary live-policy comparisons at `498de8df2`.
- No edits, builds, tests, installs, workers, config, credentials, DB or queue operations. Runtime personally: `NOT_RUN`. This is a source review, not P0 approval.

## Production change reviewed

- `asset_grant_authority.go:283,291-299,332-345,373-385,420-431` adds `sourceDenial` and `knowledgeOwnerSourceDenied` (`ErrLegacySourceRestricted` or `ErrPrivateKnowledgeBase`). Once an owner-local source/private denial is observed, later non-knowledge (message/temp/system_task) bindings are skipped; later knowledge bindings may still be attempted; the original denial is returned if no knowledge origin succeeds; later dependency/cancellation errors return immediately; `fresh.Err()` is checked at loop entry and end. In-scope held/personal A + independently authorized in-scope B works; later chat/temp is blocked when A's denial is observed; public `ErrAssetNotVisible`/`ErrLegacySourceRestricted` are not normalized to `ErrForbidden`; dependency/cancellation propagation is retained. The new tests cover these paths (`asset_grant_machine_residual_test.go:233-351`).

## Concrete residual defect: excluded-A plus excluded-B chat/temp bypass (also applies to revoked A)

- Reachability is real, not hypothetical. Required rule: restricted knowledge bytes cannot revive solely through historical chat/temp; independently authorized B should still work.
- Setup: resource bound to knowledge A (`grant-doc`, source held or revoked) and knowledge B (`z-source-b-doc`, valid source-b-kb), plus message or temporary_document owner. MCP endpoint `knowledge_base_ids` excludes both A and B (`[]`, or another KB), while tools include `ask`/chat capability.
- Public gate (`resource.go:310-313` and `:581-582`; `repository/asset_resources.go:87-135`) calls `checkAssetFileRead`, which has no endpoint-scope filter. It loops active knowledge bindings and returns nil as soon as B passes `CheckLegacySourceRead` (`:126-129`), even though B is outside this endpoint's allowlist. So the catalog precheck passes on inaccessible B even with A restricted.
- Issuance (`asset_grant_authority.go:291-419`): bindings are sorted `knowledge` then `message`/`temporary_document`. Knowledge A reaches `machineGrantPolicy`; MCP scope check at `asset_grant_machine_policy.go:214-225` rejects A's KB with plain `access.ErrForbidden` before `denyIfResourceNotReadable` (`:300`) can return the source/private sentinel, so `knowledgeOwnerSourceDenied` is false and `sourceDenial` remains nil. B also fails the same scope check with plain `ErrForbidden` and is skipped (`authority.go:381-383`). The new `:297` guard (`sourceDenial != nil && non-knowledge`) is therefore not engaged. The message/temp binding then hits `machineGrantPolicy:244-251`, which returns after `machineGrantOwner` without any source/private check, and mints. This occurs for revoked A as well as held/personal A, not only held A.
- Old chat/temp token redemption (`resource.go:548-584`): `RevalidateIssuedGrantContext` for external machine grants calls `machineGrantPolicy` (`asset_grant_owner_policy.go:41-51`), whose message/temp branch performs no source check; then `ResolveAccessGrantContext` runs `checkAssetResourceRead`, which passes via out-of-scope B. The previously issued chat token thus still resolves after A is restricted.
- Test gap: `TestMachineGrantSourceDenialCannotFallThroughToChatOwner` (`asset_grant_machine_residual_test.go:282-312`) keeps A in scope (`:293-295`), and the older `TestMachineGrantRevokedBytesCannotReviveThroughChatOwner` has no valid B. No test covers both A and B excluded from scope, nor old-token revalidation in that state. Consequently the "chat ownership cannot supersede a source denial" invariant is not closed for this reachable configuration.

## Bounded correction (no code edited)

- Treat a held/revoked/private source denial on a knowledge binding as `sourceDenial` even when that binding's KB is outside the issuer's endpoint allowlist: evaluate the owner-local source/private authority before or alongside the MCP KB-scope rejection, while preserving normal `ErrForbidden` skips for merely out-of-scope, non-denied origins.
- On chat/temp issuance and (especially) redemption, ensure a knowledge binding used to satisfy the public byte gate cannot be an out-of-scope/unreachable origin for this issuer; the historical chat owner must not benefit from B unless B is within the issuer's live scope (or the authorization rule explicitly bounds the public gate per issuer). Keep independently authorized in-scope B working.
- Preserve original `ErrLegacySourceRestricted`/`ErrPrivateKnowledgeBase` on total denial, public `ErrAssetNotVisible` behavior, and immediate propagation of dependency/cancellation/unexpected errors. Add regressions for excluded-A + excluded-B with held and revoked A, for message and temporary owners, covering both new issuance and old chat/token redemption; retain the in-scope A/B and public-error propagation tests.

## Conclusion

- In-scope fallback fix, error preservation, and dependency/cancellation handling are statically sound. The excluded-scope held/revoked A plus valid out-of-scope B case remains a concrete security regression for the required rule, so this review is closure with an open bounded defect, not full P0 approval.
