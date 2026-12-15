# Cross-Workspace Isolated Model Seed Receipt

- Generated UTC: `2026-12-15T08:56:38.034854+00:00`
- Status: `PASS`
- Project: `knowhub-cross-space-live-qa-bc3361b2`
- Source SHA: `bc3361b2f9837d680dcad997f8d31486efc7490b`
- Target App Image ID: `sha256:f8325610bda19a3731d553699927b6652c1689d3a603a79fa347d5db22e12aa0`
- Remote Host / UID: `aqyfzx10` / `1000`
- Synthetic Probes Run: `0` (limit <= 6)
- Knowledge QA / Corpus Ingestion Verified: `false` (out of scope for model seeding)
- Browser / Recall Acceptance Verified: `false` (out of scope for model seeding)

## Workspace Model Mapping

| Space | Tenant ID | Owner | Role | Model ID | Type | Model Name | Dimension | Base URL | Action |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| A | 10001 | subject | chat | `8ed4f860-c38e-43e9-b106-06bf81d31d18` | `KnowledgeQA` | `tx-deepseek-v4-1-flash` | - | `https://uniapi.ruijie.com.cn/v1` | `existing_reused` |
| A | 10001 | subject | embedding_compatible | `e02dec38-13a8-403a-a263-9b0d67b97966` | `Embedding` | `text-embedding-v4` | 1024 | `https://uniapi.ruijie.com.cn/v1` | `existing_reused` |
| A | 10001 | subject | rerank | `566ffbfd-b888-4d59-a868-2e691002c45d` | `Rerank` | `qwen3-rerank` | - | `https://uniapi.ruijie.com.cn/v1` | `created` |
| B | 10002 | admin | chat | `9ebe6c47-2c47-4279-9c43-c6c38a99178c` | `KnowledgeQA` | `tx-deepseek-v4-1-flash` | - | `https://uniapi.ruijie.com.cn/v1` | `existing_reused` |
| B | 10002 | admin | embedding_compatible | `50bfe04b-6a7e-4fbf-9cde-a91074dd4441` | `Embedding` | `text-embedding-v4` | 1024 | `https://uniapi.ruijie.com.cn/v1` | `existing_reused` |
| B | 10002 | admin | rerank | `e46ba6c2-1fa2-4584-bbc9-4296d3ca73fa` | `Rerank` | `qwen3-rerank` | - | `https://uniapi.ruijie.com.cn/v1` | `created` |
| C | 10003 | admin | chat | `5c745ac9-0cc0-4ae8-9d2b-118aa744b7a4` | `KnowledgeQA` | `tx-deepseek-v4-1-flash` | - | `https://uniapi.ruijie.com.cn/v1` | `existing_reused` |
| C | 10003 | admin | embedding_incompatible | `09f41b29-b37e-4d76-83c4-5985ec8181b9` | `Embedding` | `text-embedding-3-small` | 1536 | `https://uniapi.ruijie.com.cn/v1` | `existing_reused` |
| C | 10003 | admin | rerank | `ce4f93f7-c6f7-4718-89a2-f177e808128d` | `Rerank` | `qwen3-rerank` | - | `https://uniapi.ruijie.com.cn/v1` | `created` |
| D | 10004 | admin | chat | `1412b131-1c77-4a01-9399-cd895319eb7e` | `KnowledgeQA` | `tx-deepseek-v4-1-flash` | - | `https://uniapi.ruijie.com.cn/v1` | `existing_reused` |
| D | 10004 | admin | embedding_compatible | `bcb66c21-9523-4207-9266-3e74efae0063` | `Embedding` | `text-embedding-v4` | 1024 | `https://uniapi.ruijie.com.cn/v1` | `existing_reused` |
| D | 10004 | admin | rerank | `14ac41f1-c5a2-4152-904e-488b89a9150f` | `Rerank` | `qwen3-rerank` | - | `https://uniapi.ruijie.com.cn/v1` | `created` |

## Bounded Synthetic Verification Probes

| Space | Model ID | Type | Model Name | OK | Details | Elapsed (ms) |
| --- | --- | --- | --- | --- | --- | --- |
