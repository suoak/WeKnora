# Read-only review: faec128f9..052eed038c973949b964e63001b0766145ae871c

Task `task_25a8e2dd20e1` / dispatch `ctx_fdf37a442202`. Pinned committed source only; no repository edits, builds, tests, credentials, data/queue operations, or nested workers. Runtime personally: **NOT_RUN**. Harness-reported model: `deepseek-v4.1-flash`; independently verifiable actual model: **UNKNOWN**. Source review only; **not full P0 approval**.

## Range verified

Six files changed:
- `internal/application/service/asset_grant_machine_origins.go` (new, 78 lines)
- `internal/application/service/asset_grant_machine_policy.go` (source/private gate moved before endpoint scope for knowledge owner; chat branch calls new helper; duplicate late gate removed)
- `internal/application/service/asset_grant_machine_origin_scope_test.go` (new)
- `internal/application/service/asset_grant_machine_policy_test.go` (independent chat resource fixture)
- `internal/application/service/asset_grant_machine_residual_test.go` (independent chat fixture; knowledge binding added after token issuance)
- `internal/application/service/wiki_asset_web_scope_test.go` — confirmed **test-only** parameter reorder (`ctx` before `t`), no production or assertion change. `052eed038` is Wiki lint only.

## Confirmations (bounded)

1. **Original bypass closure is sound.** For a knowledge-owned grant, `machineGrantPolicy` runs `denyIfResourceNotReadable` at `asset_grant_machine_policy.go:215-221`, before the MCP endpoint scope check at `:222-234`. A held/revoked/private A now yields its source/private sentinel even when A is outside the endpoint KB allowlist; issuance `sourceDenial` is therefore set and later message/temp bindings are skipped (`asset_grant_authority.go:297-299, 423-425`).
2. **Chat/temp with formal knowledge origin reuses the same policy.** `machineChatKnowledgeOrigin` (`asset_grant_machine_origins.go:15-78`) synthesizes a knowledge-owner grant and calls `machineGrantPolicy` (`:52`). The knowledge branch does not call the chat helper again, so recursion stops at the knowledge owner. This preserves issuer tenant/scope (`:222-239`), credential pin and content lifecycle hash (`:105-199`, `denyIfResourceNotReadable` at `asset_grant_revalidation.go:406-449` via `machineGrantPolicy:218`), agent constraints (`:236`, `:281-296`), KB share resolution (`:297-309`), and `DocumentReader.Authorize` when enabled (`:310-317`). No independent permission model was introduced.
3. **Standalone chat uploads remain allowed.** `formal` is set only by `knowledge` or `knowledge_asset` bindings; if none exists, helper returns nil (`:71-73`). Existing message fixtures now register an independent resource (`useIndependentMachineChatResource`) without a knowledge binding.
4. **Old chat tokens re-enter the check.** Both redemption (`RevalidateIssuedGrantContext` → `machineGrantPolicy`) and issuance (`issueMachineAuthority` → `machineGrantPolicy`) execute the helper. New tests cover historical token revalidation as well as fresh minting.
5. **Dependency/cancellation propagation.** Helper checks `ctx.Err()` before each binding and after the loop (`:26-28, :68-70`), immediately returns `context.Canceled`/`DeadlineExceeded` (`:57-59`), and immediately returns non-forbidden/non-source/non-`ErrAssetNotVisible` errors (`:60-63`). `freshGrantPolicyContext` preserves parent `Done`/`Err` (`asset_grant_owner_policy.go:88-103`). The new dependency-failure test exercises a failing `knowledges` query.
6. **Relation operation is fail-closed.** `origin.Operation` is set from `grantBindingOperation` (`:39`), which returns `ResourceDownload` for `source_file`/`attachment` (`asset_grant_authority.go:435-445`). `machineGrantPolicy:211` rejects non-read machine operations with `ErrForbidden`, so a chat/temp grant cannot downgrade a knowledge source-file/attachment relation to a derived-image read. This is fail-closed and consistent with issuance skipping machine download bindings (`asset_grant_authority.go:300-306`).

## Bounded defect / regression

### 1. Chat-origin helper can mask a later source/private sentinel with an earlier plain `ErrForbidden`

`internal/application/service/asset_grant_machine_origins.go:64-66` records only the first admissible denial and never upgrades it when a later origin returns `knowledgeOwnerSourceDenied` (`ErrLegacySourceRestricted` or `ErrPrivateKnowledgeBase`). Bindings are ordered by `owner_type,owner_id` (`asset_grant_authority.go:143-148`), so a knowledge origin that fails ordinary policy (for example an out-of-scope/deleted/non-shareable knowledge row, returning `ErrForbidden` or `ErrAssetNotVisible`) can precede a held/revoked/private origin. In that order the helper returns the generic `ErrForbidden` rather than the source/private sentinel. Enforcement remains denied (no access bypass), but public error preservation/observability is weaker than the preceding change, and a caller that distinguishes source denial from ordinary denial loses that signal.

Exact bounded fix: retain both a source-denial error and a generic denial, preferring the source/private sentinel when no origin succeeds, e.g.:

```go
var denied, sourceDenied error
...
if knowledgeOwnerSourceDenied(err) {
    if sourceDenied == nil { sourceDenied = err }
} else if denied == nil {
    denied = err
}
...
if sourceDenied != nil { return sourceDenied }
if denied != nil { return denied }
return access.ErrForbidden
```

(Dependency/cancellation handling stays as-is; `ErrAssetNotVisible` remains a generic denial.)

## Bounded observations / remaining limits (not blockers to the bypass closure)

- **Operation-vs-source ordering:** For a `source_file`/`attachment` knowledge origin, `machineGrantPolicy:211` returns `ErrForbidden` before `denyIfResourceNotReadable` at `:215-221`. Thus a held/revoked source-file origin is denied but its sentinel is not observed. This is fail-closed; confirm it matches the intended "stricter operation" error behavior.
- **Knowledge_asset-only resources:** A `knowledge_asset` binding marks `formal=true` but is never authorized (`:29-33`); a resource with only `knowledge_asset` plus chat/temp is denied with `ErrForbidden`. The inline comment says retention bookkeeping cannot authorize a body read, so this appears intentional, but it does mean such a resource is no longer treated as a standalone chat upload.
- **Binding-snapshot race:** Helper loads `resource_bindings` once (`:19-25`). A formal knowledge binding created concurrently after that snapshot is not seen in the same evaluation; a previously absent formal origin could therefore not deny this call. Each evaluated origin is rechecked by inner policy (including its binding count at `:243-250`). This is a narrow TOCTOU boundary inherent to non-transactional policy evaluation, not a new permission grant.
- **Error-ordering change from moving the gate:** The source/private check now runs before `requireActiveGrantTenants` (`:240`), MCP ask-agent validation (`:236`), and the origin binding count (`:243-250`). A knowledge grant with an inactive tenant or missing binding can now surface a source/private sentinel instead of the later policy error. Fail-closed, but an observable ordering change.
- **Test coverage:** New tests cover held/revoked A + globally valid but out-of-scope B for `message` and `temporary_document`, fresh mint and historical token, in-scope B positive, scope removal retraction, and dependency failure. Not directly covered in this new file: source-file/attachment operation on a chat origin, credential pin mismatch on the synthesized origin, agent/DocumentReader behavior on the origin path, and the multi-origin error-priority ordering above. Root owns integrated Linux/CI validation (including test-only candidate `b90f856b7`); no runtime result is claimed here.

## Verdict

Bounded closure of the reported excluded-A plus excluded-B chat fallback bypass at `052eed038c973949b964e63001b0766145ae871c` is statically supported: formal knowledge/knowledge_asset origins on machine chat/temp grants now require at least one current knowledge origin admitted by the same `machineGrantPolicy`, standalone chat uploads without formal origins remain allowed, and historical tokens re-enter the check. One concrete error-preservation defect remains in `asset_grant_machine_origins.go:64-75` (first-denial masking of source/private sentinels), with the exact bounded fix above. No runtime PASS and no full P0 approval is asserted.
