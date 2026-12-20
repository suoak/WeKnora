# Wiki held-read correction handback

Task task_afb03d6d4f6c / dispatch ctx_662cbbe49937. Model UNKNOWN.
Source base 892994137 preserved; same existing child, no new branch/worktree/workers.

Production commit: 0080f3ed02a40562da02bf5b24b670ef1dde9d00
Test commit: 62ffaf7822f41e3ede909658de4366ce34cbefd0
Worktree clean after both commits.

Three authorized production files only:
- internal/types/asset_lifecycle_read.go:255: alias-validated explicit Wiki serving predicate reuses existing source/lifecycle/hold SQL, includes page private/evaluation/source policies; callback consumes the same predicate.
- internal/application/repository/wiki_published_snapshot.go:92: applies that predicate to the returned canonical row AFTER retained snapshot substitution, BEFORE downstream count/search/pagination/hydration. Original tenant binding, digest/identity selection and AfterFind guards retained. Generic resourceQueryIdentity unchanged.
- internal/handler/wiki_browser_read_retry.go:63/83: only genuine wrapped lifecycle/source/private denials become opaque404/403. Joined operational/cancellation failures remain errors. Existing retry/conflict behavior remains.

Focused tests added:
- TestAssetWikiPublishedProjectionFiltersAfterSnapshotPostgres: real isolated PostgreSQL; LocalSourceContentRead context; A+B/A held denial; healthy B, empty-source manual, current tenant, retained B vs draft A, retained A vs draft B; counts/list/pagination/search before hydration; current source and private revocation and final read-scope rejection; cancellation and injected query dependency propagation.
- TestWikiAssetLocalBrowserHeldProjectionMountedPostgres: actual mounted Gin handler -> real Wiki service -> real PostgreSQL repository/guards with ordinary current KB lookup. Held A+B/A GET404; B GET200; list total1 and healthy page; held search empty; final scope check succeeds.
- TestAssetWikiExplicitProjectionPredicateKeepsCallbackVisibility: SQLite/disposable PostgreSQL callback equivalence; active-source hold, inactive contribution, empty-source manual; filtering before LIMIT/count; alias validation/collision and mixed case; general parameterized subquery parser remains untrusted; cancellation.
- TestWikiAssetHeldReadErrorsAreOpaqueAndKeepOperationalFailures: mounted mapping of wrapped denials; no returned partial body or raw denial text; DB/cancel/deadline/joined failure and textual-lookalike remain500.
- Existing TestWikiBrowserReadRecapturesProofAndDiscardsFailedResults keeps all safety/retry assertions; two expected source-denial statuses change500->403.

PASS local static checks (no linking/runtime):
1. C:/Users/admin/go/pkg/mod/golang.org/toolchain@v0.0.1-go1.26.11.windows-amd64/bin/go.exe vet ./internal/application/repository ./internal/handler ./internal/types
2. C:/Users/admin/go/bin/gofumpt.exe -l <all eight changed Go files>: empty output.
3. Python expanded-tabs(4) column check across all eight changed files: zero lines over120.
4. git diff 892994137..HEAD --check: clean.
5. git status --porcelain: empty.

Runtime NOT_RUN here. Root must run SQLite/real-PG/handler/race/CI/build, independent AG review, then uniformly deploy and repeat actual same-page REST flow. Real-PG repository and mounted tests use SYNC_EXECUTION_POSTGRES_DSN isolated schemas via syncdb; REQUIRE_SYNC_EXECUTION_POSTGRES=1 prevents accidental skip. Types PG fixture uses KNOWHUB_ASSET_JOURNAL_TEST_DSN targeting /asset_journal_test. No service/router/DuckDB Windows links executed.

Live acceptance remains FAIL/PARTIAL pending repeat; immutable HTTP500 receipt and diagnosis are preserved. Original own KB e6b48f74-d3a9-4600-82de-0326f4f7c070 / composite dde8b73b-2063-4ef4-8ba6-e7a951cee10d; A1c01eaae-1f83-499c-80c1-04ba8de2f74b remains trashed. Read-only metadata confirmed automatic B-only v2 publication and relevant hold resolution; this is not REST visibility proof. No restoreA/uploadC/manualpage/requeue/refresh or other live mutation since the failure. No source/config/auth/host/DB/Redis changes, pushes or deployments.

Original immutable failed receipt:
E:/AIData/Codex/tmp/wiki-live-afb03d6d4f6c-026b76c345c7444db7c1faf1115f76e0/report-39d22c5824ac487d8545ffca2b796a3e.json
Read-only diagnosis:
E:/AIData/Codex/tmp/wiki-lifecycle-http500-task_afb03d6d4f6c-a5ce2cb343484cc58efa02e35da72dbd.md

No P0 approval claimed.
