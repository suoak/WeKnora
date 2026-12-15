# Independent core review and dispositions

The Orca read-only reviewer reported configured model `deepseek-v4.1-flash`;
the provider's internal routing was not independently observable. No secrets
were printed. The coordinator implemented the fixes; the reviewer's static
inspection is not counted as an independent test execution.

Review dispatches: `ctx_8f93ed27061f`, `ctx_c09018488ad0`.

| Finding | Disposition |
| --- | --- |
| Missing HTTP admission/catalog wiring | Integrated in f24af1ea9; activation remains deliberately disabled pending end-to-end acceptance. |
| Bare scope can reach service without server proof | fcff30d1c requires both admission proof and matching live workspace grant; malformed/mismatched scope fails closed. |
| Rerank and exact-recovery paths bypass strict candidate proof | Reused strict HybridSearch before rerank, validated recovered sources, wrapped provider rerank input/output and rechecked enriched output. |
| SQL tool uses only session tenant | Each verified owner executes independently with explicit current document IDs; empty grants never become whole-KB SQL. Linux A/B/D/ACL/revocation test passed. |
| Graph and Wiki derived provenance gaps | Graph nodes require every source chunk/document; relation edges and unverified graph text are withheld. Wiki body candidates use source-seal SQL filtering and source closure revalidation. |
| Live document policy can expand an in-flight round | Original selected/none sets now cap fresh grants. Additions apply next round; removing original grants invalidates output. Targeted Linux round-grants tests passed. |
| Graph/Wiki partial errors can appear successful | Strict graph failures invalidate coverage. Wiki reads with mixed verified/unreadable pages withhold the successful subset; unknown/unreadable pages return an opaque tool failure, while service failures invalidate coverage. Linux round-grants tests and the full tools package passed on their recorded snapshots. |
| Graph helper timeout restarts for each selected document | A parent deadline now bounds the complete query, including its document loop. |
| UI evidence is failed | The original failure is retained. Lean fixture dependencies and disabled headless GPU fixed startup and animation stalls. Both isolated Worker and coordinator CJK-workspace browser component runs passed with five screenshots; APIs are mocked, so live backend acceptance remains pending. |
| Historical references can escape full evidence | Added CheckEvidenceReferences: every nested citation must belong to the verified full source closure and pass live reference checks. Targeted access/history regression passed; latest common-policy snapshot passed too. |
| Unscoped history discovery fallback can reuse a checkpoint | Unknown repository adapters now disable checkpoint use and persistence. Production metadata discovery supports PostgreSQL, SQLite and an unexecuted MySQL predicate. Test repositories declare their stored scoped-message state explicitly. |
| Per-service nil document policy can drift | The configured Web workspace resolver supplies one shared policy to read-scope construction and the shared message/body/file authorizer. Fresh history HTTP policy-denial and message source-route regressions passed on Linux. Final independent source/SSE review remains pending. |
| User-authored queries appear in legacy search | Reviewer confirmed no demonstrated source-content leak: those rows contain user input and uploads, not assistant evidence or tool output. This existing ownership behavior is retained; documentation now explicitly distinguishes scoped answer bodies. |
| Knowledge-only contexts can persist an unproven RAG prompt | Persisted rendered prompts are now skipped when either strict Web context key is present. |
| Evidence provider bound before document admission | Provider binding now occurs after every explicit document passes validation; denied admission cannot install a verified-empty proof provider. |

The integrated targeted Linux run at `linux-tool-integration/linux-result.json`
passed before subsequent fixes. Full types/access/Personal MCP regression at
`linux-regression-final/linux-result.json` passed. These dated source manifests
do not certify later commits. Final source routes, browser acceptance, complete
regression, CI and the final source snapshot remain release gates.
