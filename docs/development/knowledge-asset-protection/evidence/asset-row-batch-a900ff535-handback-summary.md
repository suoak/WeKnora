# Exact-row batching author handback summary

Coordinator summary of task_7365e0943d6d / ctx_04672504c100, its worker_done, and the coordinator's earlier read of the author's report. This is not a byte-identical copy of that report: the external filename was subsequently reused by the independent reviewer. The review is preserved separately as asset-row-batch-a900ff535-review.md.

Commit a900ff5352b127542e045d4feb075a37b1be2a58, based on d1402812bbc5b80ef78b3c105e8e31c4d7e04e4a, was normally merged into f11b70f00. The existing child and all earlier commits were preserved.

The author audited 19 production callbacks. Chunk and embedding mutations now receive disjoint batches of at most 1000 admitted primary keys inside the same existing transaction. Knowledge creation/upsert and empty-selection contracts remain unchanged. All parent locks and source/version/owner admission precede dispatch, and a later error or cancellation rolls back earlier batches. Raw chunk flag parameters and PostgreSQL enabled/tag grouping use only the current batch; returned affected IDs aggregate across batches. No document count limit or schema was introduced.

Three real-PostgreSQL regressions were authored for 14000-row mutations and protected foreign siblings; later-batch failure/cancellation rollback; and knowledge/empty callback contracts. Their runtime was NOT_RUN by the author. Existing partial-owner and dimension-independent assertions were retained.

Author-reported checks: installed Go1.26.11 no-link vet for types/repository/PostgreSQL retriever PASS twice; gofumpt, expanded-tab 120-column checks and diff checks PASS. Actual model UNKNOWN. These checks do not approve runtime, CI, application acceptance or P0.
