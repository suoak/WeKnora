# Read-only review: 7bd6bf950..39d2c941624cf3d9367824c0f23f46a687d735b4

## Discrete scope and method

- Reviewed committed pinned diff only: `git diff 7bd6bf950 39d2c941624cf3d9367824c0f23f46a687d735b4` (three files: `asset_grant_machine_policy.go`, `asset_grant_machine_policy_test.go`, new `asset_grant_machine_residual_test.go`) plus necessary live-policy comparisons from pinned `39d2c9416`.
- Read-only: no edits, installs, builds, tests, workers, data or config changes. Runtime disposition personally: `NOT_RUN`.
- Model evidence: harness reports `deepseek-v4.1-flash`; independently verified model: `UNKNOWN`.

## Closure summary (static verification)

### B — MCP shared-agent fallback mismatch: closed

- `machineGrantPolicy` now sets `agents = nil` for `PrincipalMCPEndpoint` before `access.ResolveKB` (`asset_grant_machine_policy.go:287-295`), matching live `mcpserver.resolveKB` which passes nil agents (`internal/mcpserver/scope.go:71-76`). IM/embed keep `l.agents`.
- Regression `TestMachineGrantMCPRequiresDirectShareWithLiveAgentService` (`asset_grant_machine_residual_test.go:27-48`) uses a nonnil production-shaped `machineReachableAgent`, moves KB/document/resource/bindings cross-tenant, verifies denial via shared-agent-only access, success with live KB share, retraction after share removal, and `agents.lookups == 0`. Good.

### C — MCP effective ask-agent validation: closed for stated rule

- `requireMachineMCPAskAgent` (`asset_grant_machine_policy.go:62-100`), called for `PrincipalMCPEndpoint` in `machineGrantPolicy` (`:228-232`), resolves `DefaultAgentID` trimmed or `BuiltinQuickAnswerID`, loads the live tenant agent row with `deleted_at IS NULL`, falls back to `GetBuiltinAgentWithContext` only for builtin IDs, and applies `MCPEndpointAgentAllowed` (`internal/types/mcp_endpoint_tools.go:164-181`). This matches live `mcpserver.resolveAskAgent` (`internal/mcpserver/tools_ask.go:129-142`) and `GetAgentByID`'s builtin fallback behavior (`internal/application/service/custom_agent.go:134-160`).
- Knowledge owners bypass the ask-agent requirement only when independent tools (excluding `ask`) retain Retrieve capability (`:69-80`); chat owners always require ask; missing/deleted/foreign/internal builtin agents deny. Tests cover knowledge/message/temp owners, mutations, builtin quick-answer/smart-reasoning, independent `search_knowledge`/`read_document`, and URL retraction when `ask` becomes sole tool (`asset_grant_machine_residual_test.go:50-133`).
- Bounded assumption: "independent" follows the existing MCP tool-group capability mapping, so any Retrieve-group tool (including metadata list tools) counts as independent retrieve capability; this is consistent with `MCPEndpointCapabilitiesForTools` and the requested "only when ask supplies capability" rule.

### D — Owned IM/embed legacy empty KB selection mode: closed

- `machineGrantPolicy` treats empty `KBSelectionMode` as `"selected"` only for owned-agent mode check (`asset_grant_machine_policy.go:277-285`): `all` allows reachable KBs; empty-with-configured list requires the KB in `KnowledgeBases`; `none`, invalid modes, empty configured lists, and other KBs deny. MCP `agentID` remains empty so endpoint KB selectors are not narrowed by this check; shared-agent `ResolveKB` behavior is unchanged.
- Regression `TestMachineGrantOwnedAgentLegacySelection` (`asset_grant_machine_residual_test.go:135-166`) covers IM and Embed legacy selected, all, none, explicit empty selected, empty legacy, other KB, and invalid mode for both redemption and issuance.

### A — Public catalog source-revocation regressions and residual fallback gap

- No source-denial normalization was introduced: grep of `asset_grant*.go`/`resource.go` shows no conversion of `ErrLegacySourceRestricted` or `ErrPrivateKnowledgeBase`; `issueMachineAuthority` still continues only on `errors.Is(err, access.ErrForbidden)` (`asset_grant_authority.go:323-344`, `:358-364`, `:381-387`). Dependency/cancellation propagation is unchanged; `TestMachineGrantOwnerFallbackPropagatesDependencyAndCancellationErrors` remains (`asset_grant_machine_policy_test.go:415-435`).
- Public catalog regressions are statically sound for explicit revocation:
  - `CreateAccessGrant` gates on `CheckAssetResourceRead` before resolution/issuance (`resource.go:310-313`); `ResolveAccessGrantContext` rechecks it after revalidation (`resource.go:581-582`). `checkAssetFileRead` returns `types.ErrAssetNotVisible` when knowledge bindings exist but all fail source/lifecycle checks (`internal/application/repository/asset_resources.go:122-133`).
  - `TestMachineGrantRevokedBytesCannotReviveThroughChatOwner` (`asset_grant_machine_residual_test.go:175-197`) verifies old chat-owner token fails, `CreateAccessGrant` returns `types.ErrAssetNotVisible`, and no replacement grant row is created. This closes the explicit-revocation revival scenario conservatively by denying issuance on the tainted resource (it does not fall back to the independent chat owner; that is a behavioral choice, not escalation).
  - `TestMachineGrantIndependentKnowledgeOriginSurvivesOtherSourceRevocation` (`:199-228`) works because revoked document A is excluded by the `AssetSourceReadPredicate` query filter in `knowledgeBaseForGrant` (via lifecycle plugin), yielding `ErrForbidden`/continue, then source B issues and redeems.
- Residual Finding A remains concretely reachable for non-revoked source denials when the catalog precheck passes via another readable knowledge binding:
  - Example: resource bound to knowledge doc A with `feishu_legacy_resources.state='hold'` (or personal unhanded-off / pending exact receipt), sorted before valid knowledge doc B. `AssetSourceReadPredicate` filters only `state='revoked'` (`internal/types/asset_source_visibility.go:32-36`), so catalog `checkAssetFileRead` passes through B; `knowledgeBaseForGrant` loads A; `machineGrantPolicy` -> `denyIfResourceNotReadable` -> `CheckKnowledgeSourceAuthority` returns `ErrLegacySourceRestricted` for hold/personal/exact-receipt (`internal/types/feishu_legacy_read.go:224-242`, `:281-297`; `asset_grant_revalidation.go:406-449`, `:434`). Issuance returns that error immediately at `asset_grant_authority.go:358-364` instead of continuing to B (or to a valid independent message/temp owner where the catalog precheck allows it). This is a denial-only compatibility inconsistency, not an escalation.
  - Minimal correction: at the owner-local policy boundary in `issueMachineAuthority`/`machineGrantPolicy`, allow continuing to the next independent owner for owner-local source-denial sentinels while preserving propagation of DB errors, cancellation, and unexpected errors; do not normalize public source-denial errors (`ErrLegacySourceRestricted` / `ErrAssetNotVisible` must remain distinct at the public boundary). Add a regression with a held-source first knowledge binding plus a valid second knowledge binding (and an independent message owner case) expecting selection of the valid owner, while keeping the revoked-source catalog denial test.

## Defects / bounded conclusion

- No concrete defect found in the B, C, or D changes or in the new explicit-revocation catalog regressions beyond the residual A fallback gap above.
- Finding A is partially addressed by public catalog source-revocation gating and query filtering, but the underlying non-`ErrForbidden` owner-fallback abort is unchanged and remains observable for held/personal/exact-receipt source denials with multiple owners. Do not issue full P0 approval.
- Runtime: `NOT_RUN` personally; no historical result is represented as runtime PASS here.
